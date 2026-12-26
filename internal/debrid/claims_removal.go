package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/store"
)

// The removal gate's deferred decisions. An inline removal decided while
// its claim's ack or proof write is still queued never waits for them:
// the caller treats the item as handled, exactly as after today's delete,
// and the decision runs again once the writes are known. Before the
// delete leaves, the claim records that a delete may follow (remove_state
// "removing") and that record must commit: a restart can then never send
// a second delete, and a settlement written after it never arms it again.
// The rule is checked once more on what is committed after that record.
// Only the settlement that records the uncached outcome of such a trial
// arms cleanup_due (remove_state "due"); a start after a crash finishes
// those removals through the same rule, once the provider still shows the
// item under its id.

const (
	removeDue      = "due"      // the settlement armed the startup cleanup
	removeStarting = "removing" // a delete may have left
	removeKept     = "kept"     // a removal decision kept the item; never swept
)

// removalTimeout bounds a removal decision and the delete it sends: every
// recorded delete leaves under it (cleanupAdded, deferRemoval,
// finishClaimCleanup, TorBox's queued trial).
const removalTimeout = 10 * time.Second

// A recorded removal's intent (remove_state), with Keep's protection
// installed:
//
//	'' or due --the decision commits its record (markRemoving)--> removing
//	removing --the delete answered--> removed (removed_at)
//	removing --a veto (Keep, another claim, a lease, the last check)--> kept
//	removing --refused before the request was sent--> removing, as without
//	          the protection on a recorded delete
//	removing --interrupted (ctx ended, Close, a crash) at any point--> removing
//	removing --a Keep trial's delete that never left (stillDue)--> due
//	removing --keepRemovingAge after its stamp, a lookup by id--> removed
//	          (gone) or kept (still there, or never decidable, with a
//	          reason): RecoverKeepRemovals
//
// A removing record is never sent again. Only the decision that committed
// removing (its owner) moves the row out of it while that decision could
// still send (within removalTimeout); after keepRemovingAge only
// RecoverKeepRemovals does, from a lookup of the item. The order holds
// under that bound: a process stalled past it between its last check and
// its request could still send after the record was settled. Any other decision moves only '' or due to kept
// (settleKept). Without the protection the rows move as before.

// keepClaimWait is how long Keep work, never Play, may wait for its
// claim's writes before a removal decision.
var keepClaimWait = 100 * time.Millisecond

// issue records that a delete of the attempt's item may leave now, so a
// later settlement does not arm the startup cleanup. A decision made after
// the attempt's settlement may have armed it (a deferred or restarted
// one) first records that the delete may leave and waits for that record:
// false means the delete must not leave.
func (a *claimAttempt) issue(ctx context.Context) bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	a.issued = true
	recorded := a.deferred || a.inline
	a.mu.Unlock()
	if !recorded {
		return true
	}
	if !a.markRemoving(ctx) {
		return false
	}
	a.mu.Lock()
	a.owns = true
	a.mu.Unlock()
	return true
}

// ownsIntent reports a decision, made with Keep's protection installed,
// that committed the item's removing record.
func (a *claimAttempt) ownsIntent() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hookedLocked() && a.owns
}

// interrupted reports a decision, with Keep's protection installed, whose
// ctx ended, or whose Service began closing, before it was answered: it
// stops and leaves its record as it is (a removing record stays removing
// and is never sent again). A take-up is still an answer: the item is
// kept.
func (a *claimAttempt) interrupted(ctx context.Context) bool {
	if a == nil || ctx.Err() == nil && !a.closing() || a.isTaken() {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hookedLocked()
}

// hookedLocked reports Keep's protection installed on the attempt's Service.
func (a *claimAttempt) hookedLocked() bool { return a.scope.svc.keepProtection() != nil }

// waitKnown waits at most d (d <= 0: as long as ctx) for the claim's
// queued writes, reporting whether they are known.
func (a *claimAttempt) waitKnown(ctx context.Context, d time.Duration) bool {
	if a == nil {
		return true
	}
	done := make(chan struct{})
	a.whenKnown(func() { close(done) })
	var timeout <-chan time.Time
	if d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case <-done:
		return true
	case <-timeout:
	case <-ctx.Done():
	}
	return false
}

// deferRemoval decides the removal again once the claim's writes are
// known, off the caller's goroutine.
func (r AcquireRequest) deferRemoval(ctx context.Context, att *claimAttempt, reason claimReason, id string, inUse func(context.Context, string) bool, remove func(context.Context, string) error) {
	s := att.scope
	trial, _ := ctx.Value(playTrialsKey{}).(*PlayTrials)
	att.mu.Lock()
	att.deferred = true
	att.noRestart = trial != nil && trial.protect != nil
	att.mu.Unlock()
	s.removals.Add(1)
	done := att.pend(id)
	att.whenKnown(func() {
		// Once the Service is closing nothing more is sent: the row stays
		// due for the next start, unless the item was taken up meanwhile:
		// that is settled kept before its guard is dropped.
		ctx, end, ok := s.svc.startWork(ctx)
		if !ok {
			if att.isTaken() {
				att.settleKept()
			}
			done()
			s.removals.Done()
			return
		}
		go func() {
			defer s.removals.Done()
			defer end()
			defer done()
			ctx, cancel := context.WithTimeout(ctx, removalTimeout)
			defer cancel()
			snap, err := removeProviderItem(ctx, att, reason, id, r.enabledNow(s.svc), inUse, remove)
			// A later proof write is queued again: the item is kept, and
			// while the Service closes the row stays due for the next start,
			// unless the item was taken up meanwhile (as removeProviderItem).
			if snap.deferred {
				snap.key.Veto = vetoRule
				if !s.svc.closing() || att.isTaken() {
					att.settleKept()
				}
			}
			removed := snap.key.Veto == "" && !snap.deferred && err == nil
			if removed {
				att.removed(reason)
				// The item is gone: a Keep send that made it is answered. A
				// failed or vetoed delete leaves the send held.
				settleDeleted(ctx)
			}
			snap.report(s.kind, removed)
		}()
	})
}

// enabledNow reports whether a deferred delete may still leave: the request
// wanted it, and removal is still switched on, unless the request is a
// private one (whose uncached items are always removed). A switch turned
// on later never turns on a delete the request did not want.
func (r AcquireRequest) enabledNow(svc *Service) bool {
	return r.RemoveUncached && (r.Private || svc == nil || svc.Config().RemoveUncached)
}

// removalKey names an item on an account: the account's fingerprint (as
// the claims record it), not a provider id, since two configured providers
// can share one account's credentials.
type removalKey struct{ account, id string }

// accountOf returns the account fingerprint of a configured provider, ""
// when it is not configured.
func (s *Service) accountOf(providerID string) string {
	if s == nil {
		return ""
	}
	if e := s.entryByID(providerID); e != nil {
		return e.accountFP()
	}
	return ""
}

// adoptionScope returns the configured providers on account (with also
// first), and every configured provider id (with also). Evidence keyed by
// a provider id not configured (removed or disabled) cannot be mapped to
// an account and counts for every one. Without a Service nothing is known
// about the configuration: only also is matched.
func (s *Service) adoptionScope(account, also string) (on, ids []string, known bool) {
	on = []string{also}
	if s == nil {
		return on, nil, false
	}
	ids = []string{also}
	for _, e := range s.active() {
		id := e.config().ID
		if id == also {
			continue
		}
		ids = append(ids, id)
		if e.accountFP() == account {
			on = append(on, id)
		}
	}
	return on, ids, true
}

// pendingRemoval is one item with deletes pending: every registration of
// it shares the taken flag, and the entry lives until the last of them is
// done (refs, under playTrialsMu).
type pendingRemoval struct {
	taken atomic.Bool
	refs  int
	// The rest is guarded by playTrialsMu.
	kind   string          // provider kind
	hash   string          // of the item
	gone   chan struct{}   // set with sent, closed when sent ends
	claims map[string]bool // the claims whose deletes are pending
	owner  bool            // the owner asked: a use through any login stops it
	sent   bool            // the owner's delete left and is not answered yet
	alone  bool            // nobody waits for it: it is a replaced copy's (beginAcquire)
}

// pend marks a delete of id as pending until done is called; a take-up of
// the item meanwhile (takeUp) sets the attempt's taken. done is safe to
// call more than once.
func (a *claimAttempt) pend(id string) (done func()) {
	s := a.scope
	if s.svc == nil {
		return func() {}
	}
	key := removalKey{s.accountFP, id}
	s.svc.playTrialsMu.Lock()
	if s.svc.pendingRemovals == nil {
		s.svc.pendingRemovals = map[removalKey]*pendingRemoval{}
	}
	p := s.svc.pendingRemovals[key]
	if p == nil {
		p = &pendingRemoval{}
		s.svc.pendingRemovals[key] = p
	}
	p.refs++
	p.kind, p.hash = s.kind, torrentKey(s.hash)
	if p.claims == nil {
		p.claims = map[string]bool{}
	}
	p.claims[a.id] = true
	p.owner, p.alone = p.owner || a.anyAccount(), p.alone || a.last != nil
	s.svc.playTrialsMu.Unlock()
	a.mu.Lock()
	a.taken = &p.taken
	a.mu.Unlock()
	return sync.OnceFunc(func() {
		s.svc.playTrialsMu.Lock()
		delete(p.claims, a.id)
		if p.sent && a.left.Load() {
			// The owner's delete is answered or given up, within
			// removalTimeout. Other removals of the item may stay pending.
			p.sent = false
			close(p.gone)
		}
		if p.refs--; p.refs == 0 && s.svc.pendingRemovals[key] == p {
			delete(s.svc.pendingRemovals, key)
		}
		s.svc.playTrialsMu.Unlock()
	})
}

// takeUpLocked marks a pending delete of the item as taken up: a Play, an
// acquisition or a queued download now uses it. The caller holds
// playTrialsMu.
// An unknown account (a provider no longer configured) marks the item's
// id on every account: keeping too much is the safe side.
// So does the owner's removal of an item: another login may be the same
// account.
func (s *Service) takeUpLocked(key removalKey) {
	for k, p := range s.pendingRemovals {
		if k.id == key.id && (key.account == "" || p.owner) {
			p.taken.Store(true)
		}
	}
	if p := s.pendingRemovals[key]; p != nil {
		p.taken.Store(true)
	}
}

// takeUp marks a pending delete of an existing item on account that an
// acquisition adopts (found on the account, remembered, held, or named by
// another node) as taken up, whichever configured provider it came
// through. It never waits for anything but the map's lock.
func (s *Service) takeUp(account, id string) {
	if s == nil || id == "" {
		return
	}
	s.playTrialsMu.Lock()
	s.takeUpLocked(removalKey{account, id})
	s.playTrialsMu.Unlock()
}

// followsQueued reports a queued download on this node that follows the
// item on the account, through any configured provider or one no longer
// configured. It never waits: a
// busy lock counts as one.
func (s *Service) followsQueued(provider, account, hash, id string) bool {
	if s == nil {
		return false
	}
	if !s.queuedMu.TryLock() {
		return true
	}
	q, ok := s.queued[s.queuedByHash[strings.ToLower(hash)]]
	s.queuedMu.Unlock()
	if !ok || q.torrent != id {
		return false
	}
	// A download through a provider no longer configured cannot be mapped
	// to an account: it counts for every one.
	acc := s.accountOf(q.provider)
	return q.provider == provider || acc == "" || acc == account
}

// itemHasher reads the info hash of one item by its id (one request); an
// answer that is not exactly that one item is an error.
type itemHasher interface {
	itemHash(ctx context.Context, id string) (string, error)
}

// sameItem reports whether the provider's read of item id names hash: a
// missing hash on either side, another hash, an unreadable answer or a
// kind without the read is never a match.
func (a *claimAttempt) sameItem(ctx context.Context, p Provider, id, hash string) bool {
	h, ok := p.(itemHasher)
	if !ok || hash == "" {
		return false
	}
	for wait := trialRetry; ; wait = min(2*wait, trialRetryMost) {
		got, err := h.itemHash(ctx, id)
		// A request of Keep's that its window or a Play holds back asked nothing: it
		// waits as the delete does (sendRemoval), and what never got its turn stays due.
		held := core.KeepWork(ctx) && (errors.Is(err, core.ErrWaitingForSlot) || errors.Is(err, ErrRateLimited))
		if !held || trialWait(ctx, wait) != nil {
			return err == nil && got != "" && strings.EqualFold(got, hash)
		}
		if f, _, _, _ := a.snapshotFacts(id); !f.withinWindow || a.isTaken() {
			return false // it is not removed any more, whatever it is
		}
	}
}

// errOtherItem is an answer that is not exactly the one item asked for.
var errOtherItem = errors.New("debrid: the answer names another item")

func (p *realDebrid) itemHash(ctx context.Context, id string) (string, error) {
	i, err := p.info(ctx, id)
	if err != nil {
		return "", err
	}
	if i.ID != id {
		return "", errOtherItem
	}
	return i.Hash, nil
}

func (p *allDebrid) itemHash(ctx context.Context, id string) (string, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status", query: url.Values{"id": {id}}})
	if err != nil {
		return "", err
	}
	ms := adMagnets(data)
	if len(ms) != 1 || ms[0].ID.String() != id {
		return "", errOtherItem
	}
	return ms[0].Hash, nil
}

func (p *torBox) itemHash(ctx context.Context, id string) (string, error) {
	t, err := p.torrent(ctx, id)
	if err != nil {
		return "", err
	}
	if tbID(t.ID) != id {
		return "", errOtherItem
	}
	return t.Hash, nil
}

func (p *torrin) itemHash(ctx context.Context, id string) (string, error) {
	j, err := p.job(ctx, id) // job refuses an answer for another id
	return j.InfoHash, err
}

// markRemoving records that a delete of the item may follow and waits for
// that record to change the row; false means the delete must not leave.
// It also disarms a settlement's cleanup_due written before it.
func (a *claimAttempt) markRemoving(ctx context.Context) bool {
	s := a.scope.svc
	// An intent must be able to wake an idle leader when it commits.
	if s != nil && s.opts.KeepRemovalNotifyTx != nil && !s.claimCleanupReady.Load() {
		return false
	}
	done := make(chan bool, 1)
	var rows int64
	// Recovery compares the stamp with the database clock.
	stamp, args := `?`, []any{removeStarting, a.scope.now().UnixMilli(), a.id, removeDue}
	if a.anyAccount() {
		stamp, args = store.ClockMillisSQL(store.DialectOf(a.scope.w.db)), []any{removeStarting, a.id, removeDue}
	}
	op := claimOp{kind: "removing", query: `UPDATE debrid_claims SET cleanup_due=0, remove_state=?, remove_started_at=` + stamp + `, revision=revision+1 WHERE claim_id=? AND removed_at=0 AND remove_state IN ('', ?)`,
		args: args, rows: func(n int64) { rows = n },
		after: func(err error) {
			if err == nil && rows == 1 && s != nil {
				if wake := s.keepRemovalWake.Load(); wake != nil {
					(*wake)()
				}
			}
			done <- err == nil && rows == 1 && !a.lost.Load()
		},
	}
	if s != nil {
		op.notifyTx = s.opts.KeepRemovalNotifyTx
	}
	a.writeOp(op)
	select {
	case ok := <-done:
		return ok
	case <-ctx.Done():
		return false
	}
}

// mustRecord reports a decision that must be recorded off the caller.
// This covers a cluster, Keep protection, and AllDebrid's final status read.
// With Keep's protection installed a non-joinable caller yielding to Play records
// and decides it on its own goroutine instead, through the same steps: it
// may wait, and a deferred delete at its priority would be refused while
// the account is busy.
func (a *claimAttempt) mustRecord() bool {
	if a == nil || a.scope.svc == nil {
		return false
	}
	if a.scope.kind != config.DebridAllDebrid && a.scope.svc.clusterNode() == nil && a.scope.svc.keepProtection() == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.deferred && !a.inline
}

// recordsHere decides whether to record the removal on the caller.
// A Play can join a preparation even after cleanup starts, so both
// must leave the protection check to deferred cleanup.
func (a *claimAttempt) recordsHere(ctx context.Context) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.inline && !a.deferred && a.scope.svc.keepProtection() != nil && yieldsToPlay(ctx) {
		l := laneOf(ctx).Lane
		a.inline = l != lane.Play && l != lane.Prepare
	}
	return a.inline
}

// recheck runs before the delete is handed to the provider. After the
// delete's own record committed (a deferred, startup or recorded inline
// decision) it makes the reads the rule needs on what is committed now:
// claims other acquisitions or nodes committed naming the item or its
// hash, then leases and Play protection (and at a start the item itself),
// and last Keep's protection. A failed read keeps the item and settles its
// row as kept. The checks that need no read (the window, sharing, a Play's
// use) run last, where the request leaves (lastCheck). An unrecorded
// inline decision (standalone, no Keep protection) has just made them; no
// other node writes claims there.
func (a *claimAttempt) recheck(ctx context.Context, id string, mayRemove func(context.Context, string) bool) bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	recorded := a.deferred || a.inline
	a.mu.Unlock()
	if !recorded {
		return true
	}
	if a.confirmed != nil {
		return a.confirmed(ctx)
	}
	// Retry only an unreadable protection answer, before any delete
	// leaves. Recheck the other conditions under the same intent.
	for _, delay := range [...]time.Duration{0, 25 * time.Millisecond, 50 * time.Millisecond} {
		if delay > 0 && sleep(ctx, delay) != nil {
			return false
		}
		if ctx.Err() != nil || a.isTaken() || a.othersCommitted(ctx, id) || a.adoptionRecorded(ctx, id) || mayRemove != nil && !mayRemove(ctx, id) {
			return false
		}
		held, err := a.keepProtects(ctx, id)
		if held || err == nil {
			return !held
		}
	}
	if l := a.scope.svc.log; l != nil {
		l.Warn("debrid: item kept on the account (Keep protection unreadable)", "provider", a.scope.providerID, "item", id)
	}
	return false
}

// adoptionRecorded reports, from what is committed, that an acquisition on
// any node adopted the item on this account: a provider's recorded torrent
// for the hash naming it (through any configured provider on the account,
// or one no longer configured), or a pending answer naming it for the
// account (a private Play keeps no torrent record). Answers are keyed by
// the account fingerprint, which a disabled or removed alias of the
// account shares. An unreadable answer counts as one.
func (a *claimAttempt) adoptionRecorded(ctx context.Context, id string) bool {
	s := a.scope
	if s.w == nil || s.w.db == nil {
		return true
	}
	q, args := a.adoptionQuery(id)
	var n int
	err := s.w.db.QueryRowContext(ctx, q, args...).Scan(&n)
	return err != nil || n > 0
}

// anyAccount reports a removal that rules out no record by its account: the
// owner's, of an item of unknown history, and that of a replaced copy. Two logins can be one
// account.
func (a *claimAttempt) anyAccount() bool { return removalAlone(a.scope.purpose) }

// adoptionQuery is adoptionRecorded's read: two lookups, the torrents
// searched by hash (every write that stores a torrent id sets checked_at,
// so the partial index on the hash serves it; provider and id are
// filters) and the answers by their primary key.
func (a *claimAttempt) adoptionQuery(id string) (string, []any) {
	s := a.scope
	on, ids, known := s.svc.adoptionScope(s.accountFP, s.providerID)
	hash := strings.ToLower(s.hash)
	providers := `provider_id IN (` + store.Placeholders(len(on)) + `)`
	if known {
		providers = `(` + providers + ` OR provider_id NOT IN (` + store.Placeholders(len(ids)) + `))`
	}
	q := `SELECT CASE WHEN EXISTS (SELECT 1 FROM debrid_torrents WHERE ` + providers + ` AND info_hash IN (?, ?) AND torrent_id=? AND checked_at>0)
 OR EXISTS (SELECT 1 FROM debrid_answers WHERE account=? AND info_hash=? AND file_key='' AND verdict=? AND torrent_id=? AND expires_at>?) THEN 1 ELSE 0 END`
	args := make([]any, 0, len(on)+len(ids)+8)
	for _, p := range on {
		args = append(args, p)
	}
	if known {
		for _, p := range ids {
			args = append(args, p)
		}
	}
	return q, append(args, hash, s.hash, id, s.accountFP, hash, answerPending, id, s.now().Unix())
}

// settleKept makes a decision that kept the item final: the settlement no
// longer arms the row, and a row already armed or recorded as removing is
// settled kept, so a start never reverses the decision. It is the one
// write that ends a decision that sent nothing; with Keep's protection
// installed only the decision that committed a removing record ends it.
func (a *claimAttempt) settleKept() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.kept = true
	recorded := a.deferred || a.inline || a.armed
	from := removeStarting
	if a.hookedLocked() && !a.owns {
		from = removeDue // another decision's removing record is not this one's to end
	}
	a.mu.Unlock()
	if recorded {
		a.write("kept", `UPDATE debrid_claims SET remove_state=?, cleanup_due=0, revision=revision+1 WHERE claim_id=? AND removed_at=0 AND remove_state IN ('', ?, ?)`,
			nil, removeKept, a.id, removeDue, from)
	}
}

// arm has the start-up cleanup take up a Keep trial that is provably this
// add's from its answer on, should the process end before the trial has: the
// row says for that long that it is not cached. The settlement writes how it
// ended.
func (a *claimAttempt) arm() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.armed = !a.ackedAt.IsZero()
	armed, due := a.armed, a.ackedAt.Add(claimCleanupWindow).UnixMilli()
	a.mu.Unlock()
	if armed {
		a.write("arm", `UPDATE debrid_claims SET remove_state=?, cleanup_due=?, outcome='not-cached', revision=revision+1 WHERE claim_id=? AND removed_at=0 AND remove_state=''`,
			nil, removeDue, due, a.id)
	}
}

// ofKeep reports an attempt of Keep's: an admitted add, or at a start its row.
func (a *claimAttempt) ofKeep(ctx context.Context) bool {
	if keepSent(ctx) {
		return true
	}
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.armed
}

// evidenceDate is dated's evidence.
const evidenceDate = "upload_date"

// dated records the date that an armed trial's item had when it was first read.
// The item is removed only while it has that one still (removalLook).
func (a *claimAttempt) dated(date string) {
	if a == nil || date == "" {
		return
	}
	a.mu.Lock()
	first := a.armed && a.itemDate == ""
	if first {
		a.itemDate = date
		a.evidence[evidenceDate] = date
	}
	evidence := encodeEvidence(a.evidence)
	a.mu.Unlock()
	if first {
		a.write("dated", `UPDATE debrid_claims SET evidence=?, revision=revision+1 WHERE claim_id=?`, nil, evidence, a.id)
	}
}

// removalLook is what the look at an item right before its delete compares.
// AllDebrid's deletes have one, and all of Keep's on Real-Debrid: nothing that
// Keep added is removed unseen.
type removalLook struct {
	hash string
	// trial: Keep's. It is asked for again while it says nothing (sendRemoval),
	// and it and the delete take no place in Ether's own window (readAt).
	trial bool
	// byDate: the item goes only while it has the date it was first read with.
	// An upload of a torrent that is there gives others the same item, and moves
	// its date.
	byDate bool
	date   string
	// owner: the owner's removal of an item in the clean-up's preview (shown). It goes
	// only finished, and as it was shown.
	owner bool
	shown *shownItem
}

type removalLookKey struct{}

func removalLookOf(ctx context.Context) (removalLook, bool) {
	l, ok := ctx.Value(removalLookKey{}).(removalLook)
	return l, ok
}

// lookFor is the look that the attempt's delete needs.
func (a *claimAttempt) lookFor(ctx context.Context) (removalLook, bool) {
	keep, ad := a.ofKeep(ctx), a.scope.kind == config.DebridAllDebrid
	a.mu.Lock()
	defer a.mu.Unlock()
	return removalLook{hash: a.scope.hash, trial: keep, byDate: keep && ad, date: a.itemDate, owner: a.anyAccount(), shown: a.shown}, ad || keep && a.scope.kind == config.DebridRealDebrid
}

// errRemovalTouched is a trial that somebody else may use by now, or whose date
// was never read, so that this is not known.
var errRemovalTouched = fmt.Errorf("the item was uploaded again, or may have been: %w", errRemovalKept)

// stops is the rule for what the look found: the item goes only while it is the
// one added and not ready. An answer that names no such item keeps it too.
func (l removalLook) stops(hash, date string, unready bool) error {
	switch {
	case !unready || !strings.EqualFold(hash, l.hash):
		return errRemovalKept
	case l.byDate && date != l.date:
		return errRemovalTouched
	}
	return nil
}

// stopsOwner is that rule for the owner's removal: the item goes only while it is the
// one that was shown, and finished.
func (l removalLook) stopsOwner(hash string, state ObservedState, added ObservedDisplay) error {
	if strings.EqualFold(hash, l.hash) && state == ObservedFinished && (l.shown == nil || added.sameAdded(l.shown.display)) {
		return nil
	}
	if l.shown != nil {
		l.shown.changed.Store(true)
	}
	return errRemovalKept
}

// unread is a look that got no answer about the item: a trial's is asked for
// again, any other keeps the item.
func (l removalLook) unread(err error) error {
	if l.shown != nil {
		l.shown.failed = err
	}
	if l.trial && !keepDefinite(err) {
		return err
	}
	return errors.Join(errRemovalKept, err)
}

// trialRetry is the first wait before a request of a trial that said nothing, or
// was held back, is made again; it doubles up to trialRetryMost.
const (
	trialRetry     = 100 * time.Millisecond
	trialRetryMost = 2 * time.Second
)

var trialWait = sleep // changed only by tests

// errTrialUnread: nothing was said about a trial's item while its polls had time.
// What held them up is named only: the item is followed like any that is pending.
var errTrialUnread = errors.New("debrid: no answer about the item")

// pollTrial is one poll of a trial's item by read. An answer that says nothing
// about the item is none: it is asked for again until polling ends, and then the
// look before the delete tells (errTrialUnread).
func pollTrial[T any](ctx, polling context.Context, wait time.Duration, read func(context.Context) (T, error)) (T, error) {
	for ; ; wait = min(2*wait, trialRetryMost) {
		got, err := read(polling)
		switch {
		case err == nil || keepDefinite(err):
			return got, err
		case ctx.Err() == nil && trialWait(polling, wait) == nil:
		case ctx.Err() != nil:
			return got, ctx.Err()
		default:
			return got, fmt.Errorf("%w (%v)", errTrialUnread, err)
		}
	}
}

// trialPolling bounds a trial's polls from its answer on: the removal has its
// own time within the window that it is allowed in. The choice of the files can
// have used some of it up: they share the rest then.
func trialPolling(ctx context.Context, acked, now time.Time) (context.Context, context.CancelFunc) {
	left := acked.Add(claimCleanupWindow).Sub(now)
	return context.WithTimeout(ctx, max(left-removalTimeout, left/2))
}

// trialMoment passes before a trial goes as not cached, unless one passed since the
// first poll that called it so. A cached item may take it to get ready, whatever that
// poll said and also if nobody waits for it any more. The look before the delete is
// the reading that decides, if there is time for one.
func trialMoment(ctx context.Context, wait time.Duration) {
	_ = trialWait(context.WithoutCancel(ctx), wait)
}

type removalLeftKey struct{}

// noteRemovalLeft records, where a delete leaves, that it did.
func noteRemovalLeft(ctx context.Context) {
	if left, _ := ctx.Value(removalLeftKey{}).(*bool); left != nil {
		*left = true
	}
}

// sendRemoval sends the delete through the last check. A Keep trial's is not
// given up because something held it back, a Play on the account or its own
// pace, or the provider refused it for too many requests: while no delete can
// have been made it is asked for again, with recheck's reads, until ctx ends
// (removalTimeout). left says that one may have been.
func (a *claimAttempt) sendRemoval(ctx context.Context, reason claimReason, id string, mayRemove func(context.Context, string) bool, send func(context.Context) error) (left bool, err error) {
	wire := a.lastCheck(ctx, reason, id)
	if !a.ofKeep(ctx) || a.itemKind == itemPlugin { // no telling what a plugin sent
		return true, send(wire)
	}
	wire = context.WithValue(wire, removalLeftKey{}, &left)
	for wait := trialRetry; ; wait = min(2*wait, trialRetryMost) {
		err = send(wire)
		if errors.Is(err, ErrRateLimited) {
			left = false // refused: nothing was deleted
		}
		if err == nil || left || errors.Is(err, errRemovalKept) || errors.Is(err, ErrGone) || a.closing() || trialWait(ctx, wait) != nil {
			return left, err
		}
		if a.isTaken() || !a.recheck(ctx, id, mayRemove) {
			return false, errRemovalKept
		}
	}
}

// isOwned reports that this decision committed the item's removing record.
func (a *claimAttempt) isOwned() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.owns
}

// stillDue ends a decision whose delete never left: its record is due again
// and not removing, so the next start takes it up while the removal rule
// allows it, and the log names the item.
func (a *claimAttempt) stillDue(err error) {
	if !a.isOwned() {
		return
	}
	a.mu.Lock()
	a.owns, a.due = false, true
	due := a.ackedAt.Add(claimCleanupWindow).UnixMilli()
	a.mu.Unlock()
	a.write("due", `UPDATE debrid_claims SET remove_state=?, cleanup_due=?, revision=revision+1 WHERE claim_id=? AND removed_at=0 AND remove_state=?`,
		nil, removeDue, due, a.id, removeStarting)
	a.logStays(err)
}

// logStays names an uncached item of Keep's that was not removed.
func (a *claimAttempt) logStays(err error) {
	if s := a.scope.svc; s != nil && s.log != nil {
		s.log.Warn("debrid: an uncached item of Keep's stays on the account", "provider", a.scope.providerID, "item", a.itemID, "err", err)
	}
}

// leavesDue reports an acquisition that left an item for the next start to
// remove (AcquireRequest.left).
func (s *claimScope) leavesDue() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.attempts, func(a *claimAttempt) bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.due
	})
}

// removeGuardKey carries the removal rule's last check to the shared
// request path, which calls it where the request leaves: after the
// account's pacing and any retry wait, right before the client sends it.
type removeGuardKey struct{}

// removeGuard is that check (sends: for the delete itself, not a read on
// its way), and leave, which follows it only where the delete is sent.
type removeGuard struct {
	check func(sends bool) bool
	leave func() bool
}

// errRemovalKept is a delete the last check stopped before it was sent.
var errRemovalKept = errors.New("debrid: removal kept at the last check")

// lastCheck carries the window, sharing and take-up checks to the send.
// Only an owner-confirmed removal also reads fresh membership here, once,
// for the delete itself. That of a replaced copy asks all of it within Keep's own last
// question (claimAttempt.last), and not before that.
func (a *claimAttempt) lastCheck(ctx context.Context, reason claimReason, id string) context.Context {
	check := func(ctx context.Context, sends bool) bool {
		if a.ownsIntent() && (ctx.Err() != nil || a.closing()) {
			return false // interrupted: nothing leaves, the record stays
		}
		if a.confirmed != nil && !removalAlone(string(reason)) {
			return false
		}
		if a.confirmed != nil && sends {
			// The account's slot is held meanwhile.
			short, cancel := context.WithTimeout(ctx, lastCheckTimeout)
			defer cancel()
			if !a.confirmed(short) {
				return false
			}
		}
		return snapshotRemoval(ctx, a, reason, id).key.Would() && !a.isTaken() &&
			!a.scope.svc.followsQueued(a.scope.providerID, a.scope.accountFP, a.scope.hash, id)
	}
	wire := context.WithValue(ctx, removeGuardKey{}, removeGuard{func(sends bool) bool { return sends && a.last != nil || check(ctx, sends) }, func() bool {
		if a.last != nil && !a.last(ctx, func(ctx context.Context) bool { return check(ctx, true) }) || a.confirmed != nil && !a.ownerSends(id) {
			return false
		}
		if s := a.scope.svc; s != nil {
			s.deletes.Add(1)
		}
		return true
	}})
	if look, ok := a.lookFor(ctx); ok {
		wire = context.WithValue(wire, removalLookKey{}, look)
	}
	return wire
}

// guardRemove runs a delete's last check, if it carries one.
func guardRemove(ctx context.Context) error {
	if g, ok := ctx.Value(removeGuardKey{}).(removeGuard); ok && (!g.check(true) || !g.leave()) {
		return errRemovalKept
	}
	return nil
}

// guardRemovalRead is the check before a read a delete makes on its way.
func guardRemovalRead(ctx context.Context) error {
	if g, ok := ctx.Value(removeGuardKey{}).(removeGuard); ok && !g.check(false) {
		return errRemovalKept
	}
	return nil
}

func (a *claimAttempt) auditRemoval(ctx context.Context, reason claimReason) {
	s := a.scope
	if s.svc == nil || s.svc.log == nil {
		return
	}
	hash := strings.ToLower(s.hash)
	if !isInfoHashV1(hash) {
		hash = ""
	}
	account := ""
	if s.entry != nil {
		cfg := s.entry.config()
		account = cleanProviderDiagnostic(ctx, displayName(cfg), cfg.APIKey)
	}
	if a.last != nil {
		s.svc.log.InfoContext(ctx, "debrid: old copy removed after a better one was kept", "service", s.kind, "provider", s.providerID)
		return
	}
	if reason == reasonOwnerConfirmed {
		// Whoever may read this log may not be the owner. What it was is in the
		// audit log, for the owner alone.
		s.svc.log.InfoContext(ctx, "debrid: provider item removed by the owner", "service", s.kind, "provider", s.providerID)
		return
	}
	s.svc.log.InfoContext(ctx, "debrid: automatic provider item removed",
		"service", s.kind, "account", account, "infoHash", hash, "reason", string(reason))
}

// offCaller reports a decision made off any caller's path: a deferred
// decision on its own goroutine, or a start's.
func (a *claimAttempt) offCaller() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.deferred
}

// closing reports whether the attempt's Service is closing.
func (a *claimAttempt) closing() bool {
	return a != nil && a.scope != nil && a.scope.svc.closing()
}

func (a *claimAttempt) isTaken() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	t := a.taken
	a.mu.Unlock()
	return t != nil && t.Load()
}

// othersCommitted reports a committed claim of another acquisition naming
// the item (same kind and id), or adding its hash since the window before
// this ack began; an unreadable answer counts as one.
func (a *claimAttempt) othersCommitted(ctx context.Context, id string) bool {
	s := a.scope
	if s.w == nil || s.w.db == nil {
		return true
	}
	a.mu.Lock()
	since := a.ackedAt.Add(-claimCleanupWindow).UnixMilli()
	kind := a.itemKind
	a.mu.Unlock()
	var n int
	err := s.w.db.QueryRowContext(ctx, othersCommittedQuery, othersCommittedArgs(s.accountFP, a.id, kind, id, s.hash, since)...).Scan(&n)
	return err != nil || n > 0
}

// Removals by themselves record no add. They count for recovery only.
// othersCommittedQuery is two lookups, each served by one index of
// debrid_claims, that stop at their first match. The hash lookup takes
// any kind: an add not answered yet names no item. Only a definite
// rejection of the add clears the hash, never an exact item match.
const othersCommittedQuery = `SELECT CASE WHEN EXISTS (SELECT 1 FROM debrid_claims WHERE account_fp=? AND item_kind=? AND item_id=? AND claim_id<>? AND purpose NOT IN ` + removalsAlone + `)
 OR EXISTS (SELECT 1 FROM debrid_claims WHERE account_fp=? AND info_hash=? AND sent_at>=? AND claim_id<>? AND purpose NOT IN ` + removalsAlone + ` AND NOT (state='refused' AND evidence=?)) THEN 1 ELSE 0 END`

func othersCommittedArgs(account, claim, kind, item, hash string, since int64) []any {
	return []any{account, kind, item, claim, account, strings.ToLower(hash), since, claim, claimNoAdd}
}

// claimCleanup is what one startup cleanup reads from the Service, taken
// on the caller's goroutine.
type claimCleanup struct {
	nodeID, install string
	db              *sql.DB
	w               *claimWriter
	start           time.Time
	now             func() time.Time
}

func (s *Service) claimCleanup(nodeID string) (claimCleanup, bool) {
	c := claimCleanup{nodeID: nodeID, install: s.opts.InstallID, db: s.db, w: s.claims, start: s.claimsStart, now: s.now}
	return c, c.w != nil && c.db != nil && c.install != ""
}

func (s *Service) startClaimCleanup(nodeID string) {
	c, ok := s.claimCleanup(nodeID)
	if !ok {
		return
	}
	ctx, end, ok := s.startWork(context.Background())
	if !ok {
		return
	}
	go func() {
		defer end()
		s.finishClaimCleanup(ctx, c)
	}()
}

// StartDeferredClaimCleanup starts the fenced startup cleanup once the
// cluster can deliver removal notifications to an already-running leader.
func (s *Service) StartDeferredClaimCleanup() {
	if s.opts.KeepRemovalNotifyTx == nil || !s.claimCleanupReady.CompareAndSwap(false, true) {
		return
	}
	s.startClaimCleanup("")
	if node := s.clusterNode(); node != nil {
		s.startClaimCleanup(node.NodeID())
	}
}

// startWork registers removal or selection work with parent's
// values and a context Close cancels; ok is false once Close began, and
// then nothing may start. end is called when the work is over. A nil
// Service (a test's scope) registers nothing.
func (s *Service) startWork(parent context.Context) (ctx context.Context, end func(), ok bool) {
	ctx = context.WithoutCancel(parent)
	if s == nil {
		return ctx, func() {}, true
	}
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.lifeClosed {
		return nil, nil, false
	}
	if s.life == nil {
		s.life, s.lifeEnd = context.WithCancel(context.Background())
	}
	s.cleanups.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.life, cancel)
	return ctx, func() {
		stop()
		cancel()
		s.cleanups.Done()
	}, true
}

// endLife stops the removal work at Close: what runs is cancelled and
// nothing more starts. Safe to call more than once.
func (s *Service) endLife() {
	s.lifeMu.Lock()
	s.lifeClosed = true
	if s.lifeEnd != nil {
		s.lifeEnd()
	}
	s.lifeMu.Unlock()
}

// closing reports whether Close began. A veto it causes is not final: the
// row stays due and the next start decides it again.
func (s *Service) closing() bool {
	if s == nil {
		return false
	}
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	return s.lifeClosed
}

// finishClaimCleanup finishes, through the removal rule, the removals a
// crash left between a settlement that armed them and their delete: only
// this installation's rows written by nodeID before this start, still
// inside their window. A row whose delete may already have left
// ("removing") is never sent again.
func (s *Service) finishClaimCleanup(ctx context.Context, c claimCleanup) {
	now := c.now()
	// Oldest first, so the order rows are worked in is fixed.
	rows, err := c.db.QueryContext(ctx, `SELECT claim_id, provider_id, provider_kind, account_fp, info_hash, item_id, item_kind, origin, proof, acked_at, baseline_at, baseline_complete, lane, evidence FROM debrid_claims
WHERE remove_state=? AND removed_at=0 AND state=? AND outcome='not-cached' AND purpose=? AND cached_only=1 AND install_id=? AND node_id=? AND sent_at<? AND cleanup_due>=?
ORDER BY sent_at, claim_id`,
		removeDue, claimAcked, purposeTrial, c.install, c.nodeID, c.start.UnixMilli(), now.UnixMilli())
	if err != nil {
		s.log.Debug("debrid: read unfinished claim cleanup", "err", err)
		return
	}
	type due struct {
		claimID, provider, kind, account, hash, item, itemKind, origin, proof string
		ackedAt, baselineAt                                                   int64
		baselineComplete                                                      int
		lane, evidence                                                        string
	}
	var all []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.claimID, &d.provider, &d.kind, &d.account, &d.hash, &d.item, &d.itemKind, &d.origin, &d.proof, &d.ackedAt, &d.baselineAt, &d.baselineComplete, &d.lane, &d.evidence); err != nil {
			break
		}
		all = append(all, d)
	}
	rows.Close()
	// Every due row is marked pending before any is worked on, so a Play
	// that takes up any of the items meanwhile keeps it.
	type job struct {
		d    due
		e    *entry
		a    *claimAttempt
		done func()
	}
	var jobs []job
	for _, d := range all {
		e := s.entryByID(d.provider)
		if e == nil || e.config().Kind != d.kind || e.accountFP() != d.account {
			continue // another account now: nothing proves the item is ours there
		}
		if d.proof == proofADFresh && (d.baselineComplete != 1 || d.baselineAt <= 0) {
			d.proof = proofNone
		}
		scope := &claimScope{svc: s, w: c.w, now: c.now, providerID: d.provider, kind: d.kind, entry: e, accountFP: d.account, hash: d.hash,
			installID: c.install, purpose: purposeTrial, cachedOnly: true, pacer: e.api}
		a := &claimAttempt{scope: scope, id: d.claimID, sent: true, answered: true, state: claimAcked, itemID: d.item, itemKind: d.itemKind,
			origin: d.origin, proof: d.proof, ackedAt: time.UnixMilli(d.ackedAt), ackCommitted: true, trial: reasonUncachedTrial, deferred: true}
		if d.lane == lane.KeepAdd.String() || d.lane == lane.KeptPutBack.String() {
			a.armed, a.itemDate = true, decodeEvidence(d.evidence)[evidenceDate]
		}
		a.saved.Store(true)
		jobs = append(jobs, job{d, e, a, a.pend(d.item)})
	}
	for _, j := range jobs {
		d, e, a := j.d, j.e, j.a
		if ctx.Err() != nil { // closing: the rest stay due for the next start
			if a.isTaken() { // but a taken item is kept
				a.settleKept()
			}
			j.done()
			continue
		}
		// A lease keeps it, as inline; after its record so does another
		// claim naming the item or its hash (recheck), and the provider must
		// still name the trial's hash for this id: an id reused for another
		// item, gone, an unreadable answer, or a kind without that read keeps
		// it. A running acquisition of the hash and a Play's take-up are
		// checked where the delete leaves (lastCheck).
		inUse := func(ctx context.Context, id string) bool {
			a.mu.Lock()
			issued := a.issued
			a.mu.Unlock()
			// The look before the delete checks id, hash and status after pacing.
			if _, looks := a.lookFor(ctx); issued && !looks && !a.sameItem(ctx, e.p, id, d.hash) {
				return false
			}
			lease := s.mayRemove(d.provider)
			return lease == nil || lease(ctx, id)
		}
		work := ctx
		if a.armed { // Keep's: it is no Play, and is paced and confirmed as the rest of Keep's
			work = core.WithKeptBackground(ctx)
		}
		rctx, cancel := context.WithTimeout(work, removalTimeout)
		snap, err := removeProviderItem(rctx, a, reasonUncachedTrial, d.item, s.Config().RemoveUncached, inUse, e.p.Remove)
		cancel()
		j.done()
		removed := snap.key.Veto == "" && !snap.deferred && err == nil
		if removed {
			a.removed(reasonUncachedTrial)
		}
		snap.report(d.kind, removed)
	}
}

package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// DownloadRecheck is the minimum time a download waits before it is looked at again
// where that may read the whole list of its account, which can be a hundred pages.
const DownloadRecheck = 5 * time.Minute

// Backoff is the wait after elapsed time in a streak of waits: 30 s,
// doubling up to 30 min. Measured from the start of the streak, restarts
// and lease renewals do not reset it. jitter in [0,1) picks the point
// between three and five quarters of the step, inside both bounds.
func Backoff(elapsed time.Duration, jitter float64) time.Duration {
	base := 30 * time.Second
	for elapsed >= base && base < 30*time.Minute {
		elapsed -= base
		base *= 2
	}
	low := max(30*time.Second, base*3/4)
	high := min(30*time.Minute, base*5/4)
	return low + time.Duration(float64(high-low)*jitter)
}

// SlotWait is the wait after elapsed time in a streak of waits for a free slot of an
// account: from 3 s, growing to 15 s. The slot is taken by another request, which has
// 20 s, and not by an allowance, which names its own time.
func SlotWait(elapsed time.Duration, jitter float64) time.Duration {
	most := min(max(elapsed, 4*time.Second), 15*time.Second)
	return most*3/4 + time.Duration(float64(most/4)*jitter)
}

// FollowDelay is the wait after elapsed time of a download: 30 s, 1, 2 and 4 minutes, then
// 8 for as long as it lasts, for most of what a service has already is done within a
// minute. byID: the look asks for this one item. Any other waits a DownloadRecheck at least.
// No look is before the time from which what it shows counts (settleRules).
func FollowDelay(elapsed time.Duration, jitter float64, byID bool) time.Duration {
	wait := Backoff(min(elapsed, 8*time.Minute), jitter)
	if !byID {
		wait = max(wait, DownloadRecheck)
	}
	return wait
}

// Publication is the verified reading of a usable item (its hold, route
// and the job's choice) that a settlement binds. The settlement sets the
// route's account from the dispatch and its origin from the decision.
type Publication struct {
	Hold    Hold
	Route   Route
	Binding Binding
	// Check revalidates local evidence under the publication locks.
	Check func() error
}

// Settlement is the evidence an open dispatch is settled from. Receipts
// are the owner's, from the request it sent: a reconciliation caller passes
// none it did not receive itself, and never a reused one.
type Settlement struct {
	SelectionStop string // the initial selection could not finish on a created item
	// It is also why a selection that has none left ended the add.
	// StopUntil, with a SelectionStop, is when that refusal ends; zero when
	// it has no such time (Dispatch.Stopped).
	StopUntil time.Time
	// FullUntil, with a rejected add: the account has no room, and takes no add
	// before then (noteFull). Once that is kept the add is none: it is not
	// counted, and says nothing of the release.
	FullUntil time.Time
	// No, with a rejected or failed add, is what its account said (NoDeclined,
	// NoUncached, NoBlocked, NoThere, NoTooLarge), at the add or in a later reading. It
	// is about that account alone, and the release is not spent: the next step sees
	// what the others can do for it.
	No string
	// Held: the account answered that it has the torrent already, under an
	// item that is not the add's. Nothing was added; the release is passed
	// over there (HeldUntil), not spent.
	Held bool
	// CanResume is the local eligibility check for the observed selection;
	// ResumeStop is why it failed, when that is known.
	CanResume  bool
	ResumeStop string
	// CachedOnly: the server starts no download now, so no selection of a
	// waiting item is sent again.
	CachedOnly bool
	DispatchID string
	Receipt    Receipt
	Claim      Claim
	Reading    Reading
	// ByID: the next look at the add asks for its item alone, and for no list.
	ByID bool
	// Publication binds a usable item, for the job's owner inline only:
	// reconciliation never publishes, and a settlement by the leader that
	// carries one is refused. Without one, the owner's Bind waits one
	// DownloadRecheck and reconciliation's becomes an adoption (Settled.Adopt).
	Publication *Publication
	// Jitter in [0,1) spreads a retry wait; RetryAt is a later retry time
	// the provider named; SentBy, when known, is the latest the request can
	// have left: no reading before SentBy + DispatchReadAfter shows absence.
	Jitter  float64
	RetryAt time.Time
	SentBy  time.Time
	// Search is the search that led the job's owner here, for the title's
	// history: a bind records it.
	Search *HistorySearch
	// Unusable is what the job's owner says of an add that closes, instead of
	// attemptFailed: the torrent is of no use to this title alone (AttemptNoFile,
	// AttemptUnfit).
	Unusable string
	// Notes are what the step that led here says of releases (NoteAttempts).
	// It met them before this add, so they stand before the add's own note.
	Notes []Attempt
}

// Settler is who settles: the job's owner inline, with Owner the leased
// job as last renewed, or the leader (Owner zero) for reconciliation.
// Epoch fences as in BeginDispatch: an AsLeader view's epoch wins.
type Settler struct {
	Node  string
	Epoch int64
	Owner Job
}

// Settled is what a settlement applied.
type Settled struct {
	// SelectionStopped is set only on entry to an evidence park.
	SelectionStopped string
	// StopUntil, with SelectionStopped, is when the title tries again; zero
	// for an evidence park.
	StopUntil time.Time
	Decision  DispatchDecision
	// Full: it is kept that the account has no room (Settlement.FullUntil). Room:
	// one that had none has one download less.
	Full, Room bool
	// Charged: this settlement counted the send, in the job's adds too.
	Charged bool
	// Bound: the item became the job's choice.
	Bound bool
	// EndedBy is what ended the add, where its attempt does not say it: the
	// selection stop, endUnproven, or what its account said (Settlement.No).
	EndedBy string
	// Current: the job's settings and binding revisions are current.
	Current bool
	// ListOnly, for a row that is released: only lists want the title
	// (NoReleaseWait).
	ListOnly bool
	// ReadAt is the open row's next reading; zero once the row is closed.
	ReadAt time.Time
	// Unreadable: the settlement's account reading failed or was partial.
	Unreadable bool
	// Adopt: reconciliation verified a usable item for a job that can take
	// it; the row follows the item, and the job is due at the settlement's
	// time, ahead of the row's next reading, for the execution step to adopt
	// it.
	Adopt bool
	// Malformed: the row has no authorization time. It may have sent: it
	// waits with backoff, keeps its reserved send and is never released.
	// Reconciliation gives such a row a conservative time before it settles
	// it (RestampDispatch), so only an inline settlement can meet one.
	Malformed bool
}

// errLeaderPublication refuses a publication from reconciliation: only the
// job's owner, inline, publishes.
var errLeaderPublication = errors.New("keep: reconciliation never publishes")

// errInlineLookup refuses lookup evidence from the job's owner: only
// reconciliation looks an add up.
var errInlineLookup = errors.New("keep: lookup evidence is reconciliation's")

// errTwoItems refuses evidence that names two items, or two queue entries,
// for one add: one add has one item, and nothing is written.
var errTwoItems = fmt.Errorf("keep: settlement evidence names two items: %w", ErrStale)

// The settlement's statements, each one row by a unique key or primary key.
// A job that ended is charged without a new revision (settleJobSQL); a
// release deletes only a row that shows no sign of a send.
const (
	settleRowSQL     = `SELECT ` + dispatchColumns + ` FROM keep_dispatches WHERE dispatch_id=?`
	settleChargeSQL  = `UPDATE keep_dispatches SET charged=1 WHERE dispatch_id=? AND charged=0`
	settleDeleteSQL  = `DELETE FROM keep_dispatches WHERE dispatch_id=?`
	settleReleaseSQL = settleDeleteSQL + ` AND state=? AND item_id='' AND queue_id='' AND select_count=0 AND charged=0`
	settleMoveSQL    = `UPDATE keep_dispatches SET state=?,item_id=?,queue_id=?,read_at=?,updated_at=? WHERE dispatch_id=?`
	settleSpentSQL   = `UPDATE keep_dispatches SET select_count=? WHERE dispatch_id=?`
	settleJobSQL     = `UPDATE keep_jobs SET adds=?,tried=?,attempts=?,updated_at=? WHERE id=?`
	settleChargeOnly = `UPDATE keep_jobs SET adds=adds+1,updated_at=? WHERE id=?`
)

// SettleDispatch is the one way an open dispatch is settled and the only
// place a dispatch is charged. In one transaction, with no provider call,
// it locks the rows (titles, job, bindings, then the publication's hold and
// route, the dispatch, the leadership; the database time after the last
// wait, which every write then uses), refuses evidence naming two items,
// decides from the locked row
// (SettleDecision and settleRules) and applies everything or nothing: the
// row's change, at most one charge, the publication when the job may bind,
// and the job's continuation, which next computes under lock from the job
// with the charge applied and is written once. A job that is gone, ended
// or superseded is charged without a new revision and given nothing else;
// its row is settled all the same, also when the job's attempt list is
// unreadable (its adds still count). Inline, the job must be the owner's,
// running here under a live lease with current revisions; reconciliation
// never settles for a running job (its owner settles inline, or lease
// recovery comes first), and never with a publication. Any refusal or error
// leaves every row as it was, for a later settlement: there is nothing to
// undo. A row it cannot decode is refused; DeferDispatch moves it.
func (s *Store) SettleDispatch(ctx context.Context, by Settler, in Settlement, next func(Job, Settled, time.Time) (Job, error)) (Settled, error) {
	epoch := by.Epoch
	if s.epoch != 0 {
		if s.leader != by.Node || epoch != 0 && epoch != s.epoch {
			return Settled{}, ErrNotLeader
		}
		epoch = s.epoch
	}
	if by.Node == "" || epoch < 0 || next == nil {
		return Settled{}, fmt.Errorf("keep: invalid settlement")
	}
	inline := by.Owner.ID != 0
	if !inline && in.Publication != nil {
		return Settled{}, errLeaderPublication
	}
	if inline && in.Reading.State == ReadLookup {
		return Settled{}, errInlineLookup
	}
	var out Settled
	freed := "" // the account that has room again (Settled.Room)
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet = s.quiet || inline
		lock := store.ForUpdate(store.DialectOf(s.pool))
		d, err := scanDispatch(tx.QueryRowContext(ctx, settleRowSQL, in.DispatchID))
		if err != nil {
			return err
		}
		k, err := lockKeep(ctx, tx, d.KeepID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		j, err := s.scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`+lock, d.JobID))
		invalid := errors.Is(err, ErrInvalidJob) && !j.active()
		if err != nil && !errors.Is(err, ErrNotFound) && !invalid {
			return err
		}
		former, binding := choice{}, int64(-1)
		if j.ID != 0 && j.KeepID == k.ID {
			if former, err = st.lockChoices(ctx, j.KeepID, j.TitleKey); err == nil {
				binding = former.revision
			} else if !errors.Is(err, ErrStale) { // there is none
				return err
			}
		}
		var r Route
		described, descriptorPrivate := false, false
		if p := in.Publication; p != nil {
			if p.Hold.Protocol != core.ProtocolTorrent || strings.ToLower(strings.TrimSpace(p.Hold.ContentKey)) != d.ContentKey {
				return fmt.Errorf("keep: publication of other content")
			}
			r = p.Route
			r.ProviderID, r.AccountFP = d.ProviderID, d.AccountFP
			// Whatever origin the decision gives the route later, its live
			// descriptor is locked now, in order.
			if p.Binding.proof != nil || p.Hold.VaultKey != "" {
				if described, descriptorPrivate, err = st.lockLive(ctx, p.Hold, p.Binding); err != nil {
					return err
				}
			}
			held, err := s.lockContent(ctx, tx, former.hold, core.ProtocolTorrent, d.ContentKey)
			if err != nil {
				return err
			}
			if err := st.lockHoldRoutes(ctx, held...); err != nil {
				return err
			}
		}
		_, repairs := j.Repairs()
		if in.Publication != nil || repairs {
			if err := st.lockLosses(ctx, []string{d.ContentKey}, d.KeepID); err != nil {
				return err
			}
		}
		if d, err = scanDispatch(tx.QueryRowContext(ctx, settleRowSQL+lock, in.DispatchID)); err != nil {
			return err
		}
		if !oneItem(d, in) {
			return errTwoItems
		}
		if err := dispatchLeader(ctx, tx, s.pool, by.Node, epoch); err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		// One clock: every write below (row, job, publication) uses at, so
		// the job can take a handoff now while the dispatch waits to be read.
		st.clock = func(context.Context) (time.Time, error) { return at, nil }
		fresh := j.ID != 0 && j.KeepID == k.ID && k.Revision == j.KeepRevision && binding == j.BindingRevision
		// An add that was sent gets its answer recorded, whatever it is. If
		// the title is not wanted any more, nothing goes on from there: no
		// copy is bound or handed on, what is still on its way is not followed,
		// and the job ends.
		asks := j
		asks.KeepID = k.ID // also when the job is gone
		wanted, err := st.permitted(ctx, asks)
		if err != nil {
			return err
		}
		current := fresh && wanted
		dec, adopt := settleRules(d, in, at, !inline, j.active() && current)
		// An adoption reading only binds its item or, proven unusable,
		// closes its add.
		if in.Reading.State == ReadAdoption && (!inline || dec.Action != DispatchBind && (in.Reading.Item != ItemUnusable || dec.Action != DispatchClose)) {
			return ErrStale
		}
		// A selection that stopped on the add's own item: the title waits,
		// tries again, or the add has failed (Dispatch.Stopped).
		stop, until, ended := "", time.Time{}, ""
		// can: the selection of the add's own item can be sent.
		can := dec.Action == DispatchResume && dec.Created && in.CanResume && !(d.SelectCount > 0 && d.ItemID != dec.ItemID)
		why := cmp.Or(in.SelectionStop, j.SelectionStop) // of a job the closed add leaves failed
		notShown := !inline && dec.Action == DispatchWait && in.Reading.State == ReadPartial && in.Reading.Item == ItemAbsent && stamped(ms(d.AuthorizedAt))
		switch {
		case inline:
			if dec.Action == DispatchFollow && dec.Created && in.Receipt.Outcome == ReceiptPending && in.SelectionStop != "" {
				stop = in.SelectionStop
				var failed bool
				if until, failed = d.Stopped(stop, in.StopUntil, in.CachedOnly, at); failed {
					ended = attemptFailed
				}
			}
		case dec.Action == DispatchFollow && in.Reading.Item == ItemUnlisted:
			ended = d.unlisted(at)
		case notShown:
			// By when the reading began: one from before the time was over may be
			// older than the item.
			ended = d.unlisted(in.Reading.At)
			if d.State == DispatchUnlisted { // each such check reads the whole account
				dec.ReadAt = fromMS(max(ms(dec.ReadAt), ms(at.Add(min(at.Sub(d.UpdatedAt), StopRepeat)))))
			}
		case j.active() && dec.Ours && dec.Action == DispatchFollow && in.Reading.Item == ItemTransfer:
			if ended, err = st.stalledAdd(ctx, d, in.Reading, at); err != nil {
				return err
			}
		case j.active() && dec.Ours && in.Reading.Item == ItemSelect && (dec.Action == DispatchFollow || dec.Action == DispatchResume):
			ended = d.unselected(j, in, can, at)
			switch {
			case d.SelectCount >= MaxSelections:
				why = cmp.Or(why, StopSelectionsSpent)
			case !dec.Created:
				why = cmp.Or(why, StopNotOurs)
			}
			why = cmp.Or(why, in.ResumeStop, StopNotResumable)
		}
		if ended != "" {
			dec.Action, dec.Charge, stop = DispatchClose, !d.Charged, ""
		}
		// What happened to the send, before any rewrite below.
		outcome := attemptOutcome(dec, in, d)
		switch {
		case ended != "":
			outcome = ended
		case in.Unusable != "" && dec.Action == DispatchClose:
			outcome = in.Unusable
		}
		closed := dec.Action == DispatchClose
		noRoom := closed && outcome == attemptFull
		if noRoom {
			if noRoom, err = st.applied(ctx, "keep", roomStep); err != nil {
				return err
			}
			if noRoom {
				dec.Charge = false
				j.takeBack()
			}
		}
		// there: the account did not get the torrent done, by its own word or
		// as it stood still. Any other end says nothing about the account.
		no := closed && ended == "" && in.No != "" && (in.Receipt.Outcome == ReceiptRejected || outcome == attemptFailed && in.No != NoThere || outcome == attemptHeld && in.No == NoThere)
		there := no || closed && (ended == attemptStalled || ended == "" && outcome == attemptFailed && failedThere(in))
		if there {
			// Without the step nothing keeps the torrent off that account, so
			// the release is spent.
			if there, err = st.applied(ctx, "keep", stallStep); err != nil {
				return err
			}
		}
		if (!j.active() || !wanted) && (dec.Action == DispatchFollow || dec.Action == DispatchResume) {
			// No job wants the item any more: it stays on the account as a
			// possible match, and the row closes.
			dec.Action = DispatchClose
		}
		// Only a fresh, locally actionable selection can leave a passive
		// wait. Keep blocked items pending so newly available proof or
		// permission can make the same item actionable on a later reading.
		selection := !inline && in.Reading.Item == ItemSelect && (dec.Action == DispatchResume || dec.Action == DispatchFollow)
		resume := selection && dec.Action == DispatchResume && can
		if selection && !resume {
			dec.Action = DispatchFollow
		}
		// An unchanged observation must not replace a selection wait, unless
		// it disproves the reason the selection stopped for. The row's state
		// does not count for a stopped one: a setting that goes off and on
		// moves it. The last turn, after the limit, replaces any wait but the
		// two that go on, and is given once.
		last := resume && d.waited(at) && !d.lastTurn() && !j.held(at)
		selectionState := d.State == DispatchSelecting || d.State == DispatchResumeReady
		same := selectionState
		if j.SelectionStop != "" {
			rule, _ := StopRuleOf(j.SelectionStop)
			same = rule != StopDisprovable
		}
		same = same && d.ItemID == dec.ItemID && !last
		// A stop with a due time waits for it as one without waits for evidence.
		passive := j.Park != "" || j.Status == JobParked && j.SelectionStop != "" && ms(j.WaitUntil) > ms(at)
		if selection && same && passive && j.Park == "" && j.WaitUntil.Before(dec.ReadAt) {
			dec.ReadAt = j.WaitUntil // read when the stop ends: that reading hands the selection back
		}
		unreadable := in.Reading.State == ReadFailed || in.Reading.State == ReadPartial
		out = Settled{Decision: dec, Unreadable: unreadable, Current: current, Adopt: adopt, Malformed: !stamped(ms(d.AuthorizedAt))}
		if dec.Action == DispatchRelease { // the only end that keeps the step's own verdict
			if out.ListOnly, err = st.ListOnly(ctx, d.KeepID); err != nil {
				return err
			}
		}
		if dec.Action == DispatchFollow {
			out.SelectionStopped, out.StopUntil = stop, until
		}
		if closed && (ended == attemptFailed || in.Reading.State == ReadAdoption && in.SelectionStop != "") {
			out.EndedBy = why
		} else if closed && outcome == "not-arrived" && in.Reading.Item == ItemAbsent && !in.Reading.Proven {
			out.EndedBy = endUnproven
		} else if no && there {
			if out.EndedBy = in.No; in.No == NoThere {
				out.EndedBy = NoDeclined
			}
		}
		live := j.Status == JobRunning && ms(j.LeaseUntil) > ms(at)
		if inline && (j.ID != by.Owner.ID || j.Revision != by.Owner.Revision || !live || j.OwnerNode != by.Node || !fresh) || !inline && j.Status == JobRunning {
			return ErrStale
		}
		if dec.Charge && j.ID != 0 {
			n, err := changedRows(tx.ExecContext(ctx, settleChargeSQL, d.ID))
			if err != nil {
				return err
			}
			out.Charged = n == 1
		}
		// A charged add the provider's answer or the account never showed
		// held is a miss; an Unkeep that closes a held item is not.
		s.settledIn(tx, d.ProviderKind, out.Charged, closed && (d.Charged || out.Charged))
		closes := dec.Action == DispatchBind || dec.Action == DispatchClose
		id := d.ReleaseID
		if id == "" {
			id = d.ContentKey
		}
		if j.active() {
			j = NoteAttempts(j, in.Notes, at)
		}
		// A charge records the send; a close on a row charged before
		// records only new information.
		a := Attempt{ReleaseID: id, Outcome: outcome, Content: d.ContentKey}
		if there || outcome == unconfirmedMiss || outcome == unselectedMiss {
			// Another one may have it after that, and is waited for
			// until then (Job.WaitsForOthers).
			a.Account, a.Until = d.AccountFP, ms(at.Add(HeldFor))
		}
		if no = no && there; no {
			// The word is one that an older server does not take for the end of
			// the release either (Attempt.Account).
			a.Outcome, a.No = attemptFailed, in.No
		}
		if a.Outcome == attemptHeld {
			a.Until = ms(at.Add(HeldFor))
		}
		a.Counted = d.Charged || out.Charged
		if a.No == NoTooLarge && !d.sizeOfFile() {
			a.Size = d.ReleaseSize
		}
		known, _ := lastAttempt(j.Attempts, id, d.ContentKey)
		appended := j.ID != 0 && !invalid && !noRoom && (out.Charged || closes && (a.Outcome != known.Outcome || a.Account != known.Account))
		if out.Charged {
			j.Adds++
		}
		if appended {
			j = addAttempt(j, a)
		}
		if dec.Action == DispatchBind && j.active() && out.Current {
			if d.Private && !descriptorPrivate {
				return ErrStale
			}
			if r.ItemID != dec.ItemID {
				return ErrStale // the publication verified another item
			}
			if check := in.Publication.Check; check != nil {
				if err := check(); err != nil {
					return err
				}
			}
			var claimID *string
			r.Origin = OriginMatched
			if in.Publication.Binding.proof != nil && !described {
				return ErrStale
			}
			if dec.Created {
				r.Origin = OriginAdded
				claimID = &d.ClaimID
			} else if in.Publication.Hold.VaultKey != "" && !described {
				return ErrStale // a match needs its live descriptor
			}
			h, err := st.publishLocked(ctx, former.hold, in.Publication.Hold, r, claimID, func(Hold) error { return nil })
			if err != nil {
				return err
			}
			b := in.Publication.Binding
			b.ReleaseID = h.ReleaseID
			b.KeepID, b.TitleKey, b.HoldID, b.KeepRevision, b.Revision = k.ID, j.TitleKey, h.ID, j.KeepRevision, binding
			b.upgrades = j.Kind == JobUpgrade
			if err := st.bindLocked(ctx, k, b, former, nil); err != nil {
				return err
			}
			out.Bound = true
		}
		switch dec.Action {
		case DispatchRelease:
			err = st.releaseRow(ctx, d.ID)
		case DispatchBind, DispatchClose:
			over, err := st.freesRoom(ctx, d, in)
			if err != nil {
				return err
			}
			if err = changed(tx.ExecContext(ctx, settleDeleteSQL, d.ID)); err == nil {
				switch {
				case no && in.No == NoThere: // no other job heard it
				case no:
					err = st.exclude(ctx, d.AccountFP, d.ContentKey, in.No, at)
				case there:
					err = st.exclude(ctx, d.AccountFP, d.ContentKey, outcome, at)
				case out.Bound:
					err = st.endExclusions(ctx, d.ContentKey, []string{d.AccountFP}, at)
				}
			}
			switch {
			case err != nil:
			case noRoom:
				out.Full, err = true, st.noteFull(ctx, d.CredentialFP, in.FullUntil, at)
			case over && ended == "":
				freed = d.AccountFP
				out.Room, err = st.hasRoom(ctx, d.CredentialFP, d.AccountFP)
			}
			if err != nil {
				return err
			}
		default:
			out.ReadAt = dec.ReadAt
			state, item, queue := d.State, d.ItemID, d.QueueID
			switch {
			case notShown:
				state = DispatchUnlisted
			case dec.Action == DispatchWait:
			case dec.ItemID != "":
				item, queue = dec.ItemID, ""
			case item == "" || in.Reading.State == ReadLookup:
				// A lookup may follow a queue entry in place of the row's item:
				// the row records what is followed.
				item, queue = "", dec.QueueID
			}
			if out.SelectionStopped != "" && out.SelectionStopped != StopAddsOff {
				state = DispatchSelecting
			} else if dec.Action == DispatchFollow && in.Reading.Item == ItemUnlisted {
				state = DispatchUnlisted
			} else if dec.Action == DispatchFollow {
				state = DispatchPending
			} else if dec.Action == DispatchResume {
				state = DispatchSelecting
				if resume && (!(same && passive) || d.lastTurn()) {
					// The selection is handed back to the job, which can take
					// it now or at a time of its own; not while its stop stands.
					state = DispatchResumeReady
				}
			}
			updated := at
			if dec.Action == DispatchWait && !stamped(ms(d.AuthorizedAt)) {
				// Its backoff runs from updated_at (settleRules).
				updated = d.UpdatedAt
			}
			if d.State == state && (state == DispatchUnlisted || state == DispatchResumeReady && !last) {
				updated = d.UpdatedAt // since when (unlisted, lastTurn)
			}
			err = changed(tx.ExecContext(ctx, settleMoveSQL, state, item, queue, ms(dec.ReadAt), ms(updated), d.ID))
			if err == nil && dec.Charge && dec.made(in) {
				// This item takes the place of what stood still there once:
				// other titles wait for it (Exclusion.Over).
				err = st.endExclusions(ctx, d.ContentKey, []string{d.AccountFP}, at)
			}
			if err == nil && in.Reading.State == ReadLookup && item != d.ItemID && d.SelectCount > 0 && d.SelectCount < MaxSelections {
				// A lookup found the content under another item than the one
				// the row's selections went to: their authority does not move
				// with it. The row is followed read-only from now on.
				err = changed(tx.ExecContext(ctx, settleSpentSQL, MaxSelections, d.ID))
			}
		}
		if err != nil {
			return err
		}
		switch {
		case j.active():
			n, err := next(j, out, at)
			if err != nil {
				return err
			}
			if n.Status != JobRunning {
				n.OwnerNode = j.OwnerNode
			}
			_, tried := j.Fed()
			_, tries := n.Fed()
			waitsOn := tried && !tries // as before the try, whatever ended (WaitOn)
			if !inline && current && !waitsOn && (n.Status == JobParked || n.Status == JobQueued) {
				// The continuation normally follows the dispatch deadline.
				retry := j.Outcome == JobWaiting && (!j.WaitingSince.IsZero() || !j.RetryAt.IsZero())
				waiting := passive || retry && selectionState
				switch {
				case out.Adopt || dec.Action == DispatchClose || resume && !(same && waiting):
					n.SetSelectionStop("")
					n.Park, n.RetryAt = "", time.Time{}
					if n.Status == JobParked {
						n.WaitUntil = at
					}
				case j.SelectionStop != "" && dec.Action == DispatchFollow && (in.Reading.Item == ItemTransfer || in.Reading.Item == ItemUnlisted):
					// The owner may have selected the files at the provider.
					n.SetSelectionStop("")
					n.Park, n.WaitUntil = "", out.ReadAt
				case passive || waiting && (resume || dec.Action == DispatchWait):
					if selection && j.Status == JobParked && !out.Charged && !appended {
						return st.notify(ctx, tx)
					}
					n = j
				case selection:
					out.SelectionStopped = cmp.Or(in.ResumeStop, StopNotResumable)
					if !dec.Created {
						out.SelectionStopped = StopNotOurs
					}
				}
			}
			if out.SelectionStopped != "" {
				n.StopSelection(out.SelectionStopped, out.StopUntil)
			}
			if dec.Action == DispatchClose && n.Status == JobFailed && n.Kind != JobSeason && n.Kind != JobUpgrade {
				n.SelectionStop = why // a pick, which never moves to another release, says why
			}
			if _, err := st.updateJob(ctx, n); err != nil {
				return err
			}
			if !current && n.Status == JobCancelled {
				if err := st.beginAnew(ctx, j, binding); err != nil {
					return err
				}
			}
		case invalid && out.Charged:
			if err := changed(tx.ExecContext(ctx, settleChargeOnly, ms(at), j.ID)); err != nil {
				return err
			}
		case appended:
			data, err := encodeAttempts(j.Attempts)
			if err != nil {
				return err
			}
			if err := changed(tx.ExecContext(ctx, settleJobSQL, j.Adds, j.Tried, string(data), ms(at), j.ID)); err != nil {
				return err
			}
		}
		switch dec.Action {
		case DispatchRelease:
			if err = st.unsent(ctx, d); err == nil && d.Purpose == purposeRestore {
				err = st.repairSent(ctx, d.ContentKey, d.AccountFP, -1)
			}
		case DispatchBind, DispatchClose:
			if noRoom && d.Purpose == purposeRestore {
				if err := st.repairSent(ctx, d.ContentKey, d.AccountFP, -1); err != nil {
					return err
				}
			} else if closed && d.Purpose == purposeRestore && !strange(d, in) {
				// Also without the job: the others of the torrent go by it. Where
				// the account has it as another item there is nothing to rest for.
				if err := st.torrentRests(ctx, d.KeepID, d.TitleKey, Pick{Content: d.ContentKey, Account: d.AccountFP, Name: d.ReleaseName, Size: d.ReleaseSize}, a, at); err != nil {
					return err
				}
			}
			if in.Search != nil && out.Bound {
				if err := st.record(ctx, at, in.Search.event(d.TitleKey, d.KeepID, "matched")); err != nil {
					return err
				}
			}
			err = st.recordEnded(ctx, d, outcome, out.Bound, at)
		}
		if err != nil {
			return err
		}
		return st.notify(ctx, tx)
	})
	if err != nil {
		return Settled{}, err
	}
	if !inline {
		s.wake(ctx)
	}
	if out.Room {
		s.wakeForRoom(ctx, freed)
	}
	return out, nil
}

// releaseRow deletes a row that shows no sign of a send; any other row is
// refused (ErrStale), whatever decided the release.
func (s *Store) releaseRow(ctx context.Context, id string) error {
	return changed(s.db.ExecContext(ctx, settleReleaseSQL, id, DispatchAuthorized))
}

// settleRules is SettleDecision for the locked row d with the settlement's
// own rules, in one place. recovery: reconciliation settles (Owner zero);
// canBind: the job is active and its settings and choice are current.
//   - a row without an authorization time may have sent: never released;
//   - reconciliation decides nothing from a reading begun before the row's
//     read_at or SentBy + DispatchReadAfter, whatever it shows (Bind, Follow,
//     Resume, a linked failure or a miss): it waits until then; a definite
//     receipt is not delayed;
//   - a miss that would let the same release be sent again (resendable)
//     waits until a reading begun at resendGate (the send window plus
//     DispatchReadAfter after the send);
//   - a Bind for a job that cannot bind closes the row unpublished;
//   - a Bind without a verified publication: reconciliation keeps the item
//     and the charge as a Follow for the execution step to adopt (adopt);
//     the owner inline closes the row if it has proven that the item is of no
//     use to the title (Unusable), and else waits one DownloadRecheck;
//   - inline, a reading begun before the row's read_at, or before SentBy +
//     DispatchReadAfter, never concludes that nothing of ours arrived (a
//     Close from it waits until then); a definite receipt, a bind and a
//     follow are not delayed;
//   - a dispatch whose selections are spent is never resumed: it is
//     followed read-only (FollowDelay);
//   - a wait keeps a deadline still ahead of at; a passed deadline is kept
//     only for a complete reading with a time (merely early: it waits
//     exactly until a fresh reading can decide); a wait with any other
//     passed deadline, with none, or with no evidence at all (no receipt,
//     claim or reading) backs off from authorization, not before
//     authorization + DispatchReadAfter; without an authorization time,
//     from the row's updated_at, which such a wait leaves as it is, and
//     with neither the longest step: never a retry 1 ms after at;
//   - Follow and Resume back off from authorization (FollowDelay);
//   - every transition that leaves the row open (Wait, Follow, Resume) is
//     due no earlier than the row's read_at, the provider's retry time and
//     SentBy + DispatchReadAfter, and always after at.
func settleRules(d Dispatch, in Settlement, at time.Time, recovery, canBind bool) (DispatchDecision, bool) {
	dec := SettleDecision(d, in.Receipt, in.Claim, in.Reading)
	after := DispatchReadAfter.Milliseconds()
	gate := ms(d.ReadAt)
	if recovery && dec.Action == DispatchClose && in.Receipt.Outcome == ReceiptNone && in.Reading.Item == ItemAbsent && !d.AuthorizedAt.IsZero() {
		gate = max(gate, ms(d.AuthorizedAt)+DispatchSendBound.Milliseconds()+after)
	}
	if !in.SentBy.IsZero() {
		gate = max(gate, ms(in.SentBy)+after)
	}
	// The table decides definite receipts before any reading, and a reading
	// never decides without one: so a receipt decided exactly when the same
	// evidence without the reading does not wait.
	byReceipt := SettleDecision(d, in.Receipt, in.Claim, Reading{}).Action != DispatchWait
	receipt := in.Receipt.Outcome == ReceiptRejected || in.Receipt.Outcome == ReceiptFailed
	failed := (in.Reading.Item == ItemFailed || in.Reading.Item == ItemUnusable) && linkOf(d, in.Receipt, in.Claim, in.Reading.ItemID, in.Reading.QueueID) != LinkNone
	adopt := false
	switch {
	case dec.Action == DispatchRelease && !stamped(ms(d.AuthorizedAt)):
		dec = DispatchDecision{Action: DispatchWait}
	case recovery && !byReceipt && dec.Action != DispatchWait && ms(in.Reading.At) < gate:
		dec = DispatchDecision{Action: DispatchWait, ReadAt: fromMS(gate)}
	case dec.Action == DispatchBind && !canBind:
	case dec.Action == DispatchBind && in.Publication == nil && recovery:
		dec.Action, adopt = DispatchFollow, true
	case dec.Action == DispatchBind && in.Publication == nil && in.Unusable != "":
		dec.Action = DispatchClose
	case dec.Action == DispatchBind && in.Publication == nil:
		dec = DispatchDecision{Action: DispatchWait, ReadAt: at.Add(DownloadRecheck)}
	case dec.Action == DispatchClose && !receipt && !failed && ms(in.Reading.At) < gate:
		dec = DispatchDecision{Action: DispatchWait, ReadAt: fromMS(gate)}
	case dec.Action == DispatchClose && !receipt && resendable(d, in) && ms(in.Reading.At) < resendGate(d, in):
		dec = DispatchDecision{Action: DispatchWait, ReadAt: fromMS(resendGate(d, in))}
	case dec.Action == DispatchResume && d.SelectCount >= MaxSelections:
		dec.Action = DispatchFollow
	}
	if dec.Action == DispatchFollow || dec.Action == DispatchResume {
		dec.ReadAt = at.Add(FollowDelay(at.Sub(d.AuthorizedAt), in.Jitter, in.ByID))
	}
	none := in.Receipt.Outcome == ReceiptNone && in.Claim.State == ClaimNone && in.Reading.State == ReadNone
	timed := in.Reading.State == ReadComplete && ms(in.Reading.At) != 0
	if dec.Action == DispatchWait && (ms(dec.ReadAt) == 0 || none || !timed && ms(dec.ReadAt) <= ms(at)) {
		from, floor := d.AuthorizedAt, int64(0)
		if stamped(ms(from)) {
			floor = ms(from) + after
		} else {
			from = d.UpdatedAt
		}
		// With no stamp at all the row's age is unknown: it never waits less
		// than a well-formed row of unknown age.
		elapsed := time.Duration(1<<63 - 1)
		if ms(from) != 0 {
			elapsed = at.Sub(from)
		}
		dec.ReadAt = fromMS(max(ms(at.Add(Backoff(elapsed, in.Jitter))), floor))
	}
	if dec.Action == DispatchWait || dec.Action == DispatchFollow || dec.Action == DispatchResume {
		dec.ReadAt = fromMS(max(ms(dec.ReadAt), gate, ms(in.RetryAt), ms(at)+1))
	}
	return dec, adopt
}

// oneItem reports whether the row, the receipt and the reading name at
// most one item, and at most one queue entry, between them. A lookup with
// no receipt may find the content under another id than the row's: the
// row then follows that item (SettleDispatch spends its selections).
func oneItem(d Dispatch, in Settlement) bool {
	one := func(ids ...string) bool {
		var first string
		for _, id := range ids {
			if id != "" && first != "" && id != first {
				return false
			} else if first == "" {
				first = id
			}
		}
		return true
	}
	item, queue := in.Reading.ItemID, in.Reading.QueueID
	if in.Reading.State == ReadLookup && in.Receipt.ItemID == "" && in.Receipt.QueueID == "" {
		item, queue = "", ""
	}
	return one(d.ItemID, in.Receipt.ItemID, item) && one(d.QueueID, in.Receipt.QueueID, queue)
}

// Spent reports whether the attempts spend the release id of content hash
// ("" when it has none, or it is not known) for this job: its last recorded
// send was refused, failed, never arrived or found no account, or
// UnconfirmedMisses of its sends were never seen on the account before a
// clean reading missed them, or their file selection did not get through
// (unselectedMiss). So does an NZB that was tried (nzbResults). Every release of a spent content is spent
// (Attempt). Matching skips a spent release and found never names one.
// A send that one account did not get done (Attempt.Account) spends nothing:
// that account is asked about on its own (excluded).
func Spent(attempts []Attempt, id, hash string) bool {
	switch last, _ := lastAttempt(attempts, id, hash); {
	case last.Outcome == "refused", last.Outcome == "not-arrived", last.Outcome == "no-account", last.nzb():
		return true
	case last.Outcome == attemptFailed:
		return last.Account == ""
	}
	misses := 0
	for _, a := range attempts {
		if (a.Outcome == unconfirmedMiss || a.Outcome == unselectedMiss) && a.about(id, hash) {
			misses++
		}
	}
	return misses >= UnconfirmedMisses
}

// WrongFile is the attempt record of a release whose file for the title is not
// one to bind.
const WrongFile = "wrong-file"

// unconfirmedMiss is the attempt record of an add that nothing ever showed
// on its account (no item or queue entry recorded, received or named by
// its answered claim, no refusal recorded) and that a reading with the
// provider's own authority to prove absence, begun after the send window
// (resendGate), then missed: the request may never have left. The same release may be sent again until
// UnconfirmedMisses of these spend it.
const unconfirmedMiss = "unconfirmed-miss"

// unselectedMiss is the attempt record of an add whose item waits for its
// file selection on a server that starts no download (Dispatch.unselected):
// the selection did not get through and is not sent again. The item stays on
// the account, claimed as the add's own.
const unselectedMiss = "unselected"

// attemptFailed is the attempt record of an add whose item can never be of
// use or, with an account, that this account declared failed (failedThere).
const attemptFailed = "failed"

// UnconfirmedMisses spends a release for a job: two sends again after the
// first miss, unconfirmed or unselected, then the next candidate.
const UnconfirmedMisses = 3

// AttemptUnfit is the attempt record of a season's release that the title's
// profile, pins or blocks do not take (any more), and of one that a feed brought and
// the title's job does not take for whatever reason (Job.RefuseFed).
const AttemptUnfit = "unfit"

// AttemptNoFile is the attempt record of a season's release whose torrent has no
// file for the title.
const AttemptNoFile = "no-file"

// attemptHeld is the attempt record of a release an account has already
// under an item Keep may not use.
const attemptHeld = "held"

// HeldFor is how long a release is passed over on an account that has its
// torrent already.
const HeldFor = 6 * time.Hour

// HeldNote records that every account that could take the release id of
// content hash has its torrent already, until the given time.
func HeldNote(id, hash string, until time.Time) Attempt {
	return Attempt{ReleaseID: id, Outcome: attemptHeld, Content: hash, Until: ms(until)}
}

// HeldUntil is when a release passed over by a HeldNote may be tried again;
// zero when it is not passed over at now.
func HeldUntil(attempts []Attempt, id, hash string, now time.Time) time.Time {
	if a, ok := lastAttempt(attempts, id, hash); ok && a.Outcome == attemptHeld && a.Until > ms(now) {
		return fromMS(a.Until)
	}
	return time.Time{}
}

// lastAttempt is the attempt last recorded for the release id of content
// hash, if any.
func lastAttempt(attempts []Attempt, id, hash string) (Attempt, bool) {
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].about(id, hash) {
			return attempts[i], true
		}
	}
	return Attempt{}, false
}

// attemptFull is an add that the account had no room for.
const attemptFull = "account-full"

// attemptOutcome is what the job's attempt record says of the send.
func attemptOutcome(dec DispatchDecision, in Settlement, d Dispatch) string {
	// Nothing read is the add's own.
	unlinked := in.Receipt.Outcome == ReceiptNone && (in.Reading.Item == ItemAbsent || strange(d, in))
	switch {
	case dec.Action == DispatchBind:
		return "arrived"
	case dec.Action != DispatchClose:
		return "sent"
	case in.Receipt.Outcome == ReceiptRejected:
		if !in.FullUntil.IsZero() {
			return attemptFull
		}
		if in.Held {
			return attemptHeld
		}
		return "refused"
	case in.Claim.Held && in.Claim.ClaimID == d.ClaimID && unlinked:
		return attemptHeld
	case in.Reading.State == ReadLookup && in.Reading.Item == ItemNoAccount:
		return "no-account"
	case in.Receipt.Outcome == ReceiptFailed || (in.Reading.Item == ItemFailed || in.Reading.Item == ItemUnusable) && linkOf(d, in.Receipt, in.Claim, in.Reading.ItemID, in.Reading.QueueID) != LinkNone:
		return attemptFailed
	case in.Receipt.Outcome == ReceiptNone && strange(d, in), resendable(d, in):
		return unconfirmedMiss
	}
	return "not-arrived"
}

// failedThere reports that a failed add ended by the account's own word about
// its item, and not because the content is of no use.
func failedThere(in Settlement) bool {
	if in.Receipt.Outcome == ReceiptFailed {
		return in.Receipt.Listed
	}
	return in.Reading.Item == ItemFailed
}

// unseen reports whether nothing ever showed the add on its account: the
// row records no item, queue entry, selection or charge, neither
// the receipt nor an answered claim names one, and the claim does not
// record a refusal (the provider answered; the same release again would
// spend adds on another refusal). A wait can drop a receipt's ids, so the
// claim is read too.
func unseen(d Dispatch, in Settlement) bool {
	named := in.Claim.State == ClaimAcked && (in.Claim.ItemID != "" || in.Claim.QueueID != "")
	return d.untouched() && in.Receipt.ItemID == "" && in.Receipt.QueueID == "" && !named && in.Claim.State != ClaimRefused
}

// strange reports that the reading shows the content usable or in transfer
// under an item that is not the add's own (linkOf).
func strange(d Dispatch, in Settlement) bool {
	r := in.Reading
	return (r.State == ReadLookup || r.State == ReadComplete) && (r.Item == ItemUsable || r.Item == ItemTransfer) &&
		linkOf(d, in.Receipt, in.Claim, r.ItemID, r.QueueID) == LinkNone
}

// resendable reports whether closing d on this settlement lets the same
// release be sent again (an unconfirmed miss): nothing ever showed the add
// (unseen), and the reading missed its content with the provider's own
// authority to prove absence (Reading.Proven), or showed it under another
// add's item (strange). A miss without that authority closes as
// "not-arrived", as before.
func resendable(d Dispatch, in Settlement) bool {
	r := in.Reading
	return strange(d, in) || r.Item == ItemAbsent && r.Proven && (r.State == ReadLookup || r.State == ReadComplete) && unseen(d, in)
}

// resendGate is the earliest start of a reading that may close d as an
// unconfirmed miss: the provider layer's send window plus
// DispatchReadAfter after the latest the request can have left. Inline
// that is SentBy (never before authorization); when it is not known (reconciliation, after a restart:
// it is never stored) it is authorization plus DispatchSendBound. The
// provider layer keeps its guard in memory; this keeps a restart from
// sending inside the window.
func resendGate(d Dispatch, in Settlement) int64 {
	sent := ms(d.AuthorizedAt) + DispatchSendBound.Milliseconds()
	if !in.SentBy.IsZero() {
		sent = max(ms(d.AuthorizedAt), ms(in.SentBy))
	}
	return sent + (DispatchSendWindow + DispatchReadAfter).Milliseconds()
}

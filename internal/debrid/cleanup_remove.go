package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// This reason alone never grants permission. Only the preview, with a permit
// for the row, can make the private attempt carrying its exact protection check.
const reasonOwnerConfirmed claimReason = "owner-confirmed"

// reasonBetterCopy is that of a copy that a better one took the place of (RemoveReplaced), and
// grants as little by itself.
const reasonBetterCopy claimReason = "better-copy"

// removalAlone reports the purpose of a record of a removal by itself, and not of an add:
// it says nothing about who made the item or used it, and rules out no login of the account.
func removalAlone(purpose string) bool {
	return purpose == string(reasonOwnerConfirmed) || purpose == string(reasonBetterCopy)
}

// removalsAlone is removalAlone for a query.
const removalsAlone = `('` + string(reasonOwnerConfirmed) + `','` + string(reasonBetterCopy) + `')`

// errCleanupUndecided is a removal its last steps did not allow, without a
// reason the item has: a lock was not free, or the record of the removal
// could not be stored.
var errCleanupUndecided = fmt.Errorf("debrid: the removal was not sent: %w", core.ErrWaitingForSlot)

// errCleanupInUse is one not sent since something under way needs this item.
var errCleanupInUse = fmt.Errorf("debrid: the item is in use at the moment: %w", core.ErrWaitingForSlot)

// CleanupPreview keeps the observation and its result server-side. Rows are
// chosen by their place in it, never by a client-supplied id. It is good for
// cleanupPreviewLife and for one confirmation that is used (cleanup_confirm.go).
type CleanupPreview struct {
	// These never change. A confirmation reads them beside a removal.
	service *Service
	reading Observation
	sources CleanupSources
	uses    []CleanupUse
	unnamed CleanupUnnamed
	expires time.Time
	turn    uint64 // of the switch (Service.cleanupTurn)
	// replaced: no person's, but of the one item that RemoveReplaced is about. It goes by
	// what says that it was replaced, and not by the clean-up's switch.
	replaced *Replaced

	stopped bool // the removals' own: one runs at a time (Service.cleaning)
	// removes is the reading of Kept that the removals share. It is not the preview's:
	// what was learned while a person looked at that counts.
	removes uint64

	mu      sync.Mutex
	results []CleanupResult // of the rows already decided
	asked   *cleanupAsked   // the confirmation the owner was asked for
	used    bool            // one was used: no other is given
}

// Unnamed are the titles whose items may be offered here, because only a record that names
// their hash holds them.
func (p *CleanupPreview) Unnamed() CleanupUnnamed { return p.unnamed }

// result is what became of row index; its Outcome is "" while undecided.
func (p *CleanupPreview) result(index int) CleanupResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	res := p.results[index]
	res.Reasons = slices.Clone(res.Reasons)
	return res
}

// CleanupOutcome is what became of one chosen row.
type CleanupOutcome string

const (
	CleanupRemoved CleanupOutcome = "removed"
	CleanupSkipped CleanupOutcome = "skipped" // for the reasons found now
	CleanupGone    CleanupOutcome = "gone"    // it was no longer on the account
	// CleanupChanged: the id names another item, or one in another state or
	// with another add time.
	CleanupChanged CleanupOutcome = "changed"
	// CleanupUnclear: the delete was sent and its answer does not say what
	// it did. It ends the preview.
	CleanupUnclear CleanupOutcome = "unclear"
	// CleanupLater: something passing was in the way (the account's slot or
	// pace, a Play, a lock) and nothing was sent. The row can be asked again
	// from After on; the preview goes on.
	CleanupLater CleanupOutcome = "later"
	// CleanupLastCopy: the preview showed more copies of the torrent, none
	// of them has all files of this one now, and nothing was sent. It can be
	// asked again with the owner's word that the last copy may go.
	CleanupLastCopy CleanupOutcome = "last_copy"
	// CleanupNotSent: an error ended the preview before a delete was sent.
	CleanupNotSent CleanupOutcome = "not_sent"
)

// CleanupResult is a row's outcome. Reasons is set for CleanupSkipped and
// takes the place of the reasons the preview showed.
type CleanupResult struct {
	Outcome CleanupOutcome
	Reasons []CleanupReason
	After   time.Time // CleanupLater
	// Item: only this item has to wait. Any other CleanupLater is about the
	// account, the service or this server, and the next item would meet it too.
	Item bool
}

// PreviewCleanup reads the account whole and says for each row whether it
// may go. Nothing is removed. Two separate servers on one account do not
// see each other: another program's use shows only in an item's add time.
func (s *Service) PreviewCleanup(ctx context.Context, providerID string, src CleanupSources) (*CleanupPreview, Observation, []CleanupUse, error) {
	turn := s.cleanupTurn.Load()
	if err := s.cleanupReady(ctx); err != nil {
		return nil, Observation{}, nil, err
	}
	e, err := s.cleanupAccount(providerID)
	if err != nil {
		return nil, Observation{}, nil, err
	}
	if src.DatabaseTime == nil {
		return nil, Observation{}, nil, ErrCleanupUnavailable
	}
	private, err := s.noteAllStored(ctx)
	if err != nil {
		return nil, Observation{}, nil, err
	}
	o := s.observeOneAccount(ctx, e, providerID, src.DatabaseTime)
	if o.Err != nil {
		return nil, Observation{}, nil, o.Err
	}
	p, uses, err := s.previewCleanup(ctx, o, src, private, turn)
	return p, o, uses, err
}

// previewCleanup is the preview by this reading. unread are the torrents of which nobody
// can tell whether they are private.
func (s *Service) previewCleanup(ctx context.Context, o Observation, src CleanupSources, private map[string]bool, turn uint64) (*CleanupPreview, []CleanupUse, error) {
	o.Rows = slices.Clone(o.Rows)
	uses, unnamed, err := s.cleanupRows(ctx, o, nil, src, newClaimID(), false, cleanupReading{})
	if err != nil {
		return nil, nil, err
	}
	for i, r := range o.Rows {
		if private[r.Hash] {
			uses[i].add(CleanupPrivate) // for all anybody can tell
		}
	}
	return &CleanupPreview{service: s, reading: o, sources: src, uses: uses, unnamed: unnamed, turn: turn, results: make([]CleanupResult, len(uses)), expires: s.now().Add(cleanupPreviewLife)}, slices.Clone(uses), nil
}

// cleanupFiles reads the selected files of a finished item. ErrListIncomplete is a
// list that hides something or names a file Ether could not ask for: one that cannot
// be read whole, is longer than Ether reads (errKeepNoFile), or has a path it cannot
// record, a file without an id (on AllDebrid that is its link) or two with the same,
// one with no file selected, and TorBox's with an archive in it. A file that was not
// selected on Real-Debrid has no link, but an id: it was left out on purpose.
func cleanupFiles(ctx context.Context, p Provider, item ObservedItem) ([]KeepFile, error) {
	files, err := keepWholeFiles(ctx, p, item.Hash, item.ID)
	if err != nil {
		return nil, err
	}
	_, torbox := p.(*torBox)
	ids := make(map[string]bool, len(files))
	if slices.ContainsFunc(files, func(f File) bool {
		again := ids[f.ID]
		ids[f.ID] = true
		return f.ID == "" || again || torbox && !f.selected
	}) {
		return nil, ErrListIncomplete
	}
	out, err := keepRecorded(p, files)
	if err != nil {
		return nil, err
	}
	if out = slices.DeleteFunc(out, func(f KeepFile) bool { return !f.Selected }); len(out) == 0 {
		return nil, ErrListIncomplete
	}
	return out, nil
}

// RemoveConfirmed removes at most one item the owner confirmed and says what
// became of it. A row is decided once: asked again, it answers the same and
// sends nothing, except after CleanupLater and CleanupLastCopy. An error ends
// this preview, including when the provider might have received the request
// (CleanupUnclear).
//
// The last copy of a torrent of which the preview showed more goes only where
// the permit says so (CleanupAskLast). It is that when no other copy has all files
// of this one.
func (p *CleanupPreview) RemoveConfirmed(ctx context.Context, permit *CleanupPermit, index int) (CleanupResult, error) {
	last := permit.asks(p, index, CleanupAskLast)
	if !last && !permit.asks(p, index, CleanupAskRemove) {
		return CleanupResult{Outcome: CleanupNotSent}, ErrCleanupUnconfirmed
	}
	return p.remove(ctx, permit, index, func(ctx context.Context, e *entry, files []KeepFile) (CleanupResult, error) {
		if last {
			return CleanupResult{}, nil
		}
		is, err := p.lastCopy(ctx, e, index, files)
		if is {
			return CleanupResult{Outcome: CleanupLastCopy}, nil
		}
		return CleanupResult{}, err
	})
}

// RemoveDuplicate is RemoveConfirmed for a spare copy (CleanupAskSpare): one goes
// only while another on the account has every file of it, and is refused otherwise
// (CleanupStays). So copies that each have a file of their own all stay.
func (p *CleanupPreview) RemoveDuplicate(ctx context.Context, permit *CleanupPermit, index int) (CleanupResult, error) {
	if !permit.asks(p, index, CleanupAskSpare) {
		return CleanupResult{Outcome: CleanupNotSent}, ErrCleanupUnconfirmed
	}
	return p.remove(ctx, permit, index, func(ctx context.Context, e *entry, files []KeepFile) (CleanupResult, error) {
		spare, err := p.spare(ctx, e, index, files)
		if err != nil || spare {
			return CleanupResult{}, err
		}
		return CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{CleanupStays}}, nil
	})
}

// remove is one removal of a row the permit names. refuse asks about the other
// copies of the torrent, given the row's own files (none when it is not finished),
// and says why the row stays; an empty result lets it go.
func (p *CleanupPreview) remove(ctx context.Context, permit *CleanupPermit, index int, refuse func(context.Context, *entry, []KeepFile) (CleanupResult, error)) (res CleanupResult, err error) {
	if res := p.result(index); res.Outcome != "" {
		return res, nil
	}
	s, o, used := p.service, p.reading, permit.rows[index].Used
	caller := ctx // read directly too: the work's own cancel follows it a moment later
	later := func(why error) CleanupResult {
		at, _ := RestoreGoesOn(why, s.now())
		return CleanupResult{Outcome: CleanupLater, After: at, Item: errors.Is(why, errCleanupInUse)}
	}
	if !s.cleaning.CompareAndSwap(false, true) {
		return later(errCleanupBusy), nil // another clean-up or a restore runs
	}
	defer s.cleaning.Store(false)
	var a *claimAttempt
	defer func() {
		left := a != nil && a.left.Load()
		if a != nil && err != nil && !left && !s.closing() {
			// It names a delete that never left, and would refuse the next try.
			a.mu.Lock()
			a.owns = true // no other decision uses this claim
			a.mu.Unlock()
			a.settleKept()
		}
		switch {
		case err == nil:
		case !left && passing(err) && caller.Err() == nil && !s.closing():
			res, err = later(err), nil
		case left && res.Outcome != CleanupRemoved:
			res = CleanupResult{Outcome: CleanupUnclear}
		case res.Outcome == "":
			res.Outcome = CleanupNotSent
		}
		p.stopped = p.stopped || err != nil
		if res.Outcome != CleanupNotSent && res.Outcome != CleanupLater && res.Outcome != CleanupLastCopy {
			p.mu.Lock()
			p.results[index] = res
			p.mu.Unlock()
		}
		res.Reasons = slices.Clone(res.Reasons)
	}()
	// Close waits for this work and stops it; the caller can too.
	work, end, ok := s.startWork(ctx)
	if !ok {
		return res, ErrCleanupUnavailable
	}
	defer end()
	work, cancel := context.WithCancel(work)
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	ctx = work
	ready := s.cleanupReady
	if p.replaced != nil {
		ready = s.removalsReady
	}
	if err := ready(ctx); err != nil {
		return res, err
	}
	if !p.sameTurn() {
		return res, ErrCleanupOff
	}
	if !s.now().Before(permit.until) {
		return res, ErrCleanupUnconfirmed
	}
	if p.stopped || s.opts.InstallID == "" || !o.CanShowPresence() {
		return res, ErrCleanupUnavailable
	}
	e, err := s.cleanupAccount(o.ProviderID)
	if errors.Is(err, ErrAccountAmbiguous) {
		return res, err
	}
	if err != nil || e.accountFP() != o.CredentialFP || e.config().Kind != o.Kind {
		return res, ErrRestoreAccount
	}
	item := o.Rows[index]
	skip := func(use CleanupUse) {
		res = CleanupResult{Outcome: CleanupSkipped, Reasons: use.Reasons}
	}
	if res := p.result(index); res.Outcome != "" {
		return res, nil // decided while this call waited for its turn
	}
	use := CleanupUse{Reasons: slices.Clone(p.uses[index].Reasons)}
	if !cleanupTarget(e, item) {
		use.add(CleanupState)
	}
	if use.Protected() && !use.passes() && !(used && use.OnlyUsed()) {
		skip(use)
		return res, nil
	}
	if p.removes == 0 {
		// The first removal reads the names anew. It takes seconds with very many titles,
		// which neither the account nor the last check is to wait for.
		number := s.cleanupReads.Add(1)
		if _, err := p.sources.Kept(ctx, number, []KeptItem{{Hash: item.Hash, Name: o.Display[item].Name, Goes: true}}); err != nil {
			return res, err
		}
		p.removes = number
	}
	current := func() bool {
		now, err := s.cleanupAccount(o.ProviderID)
		return err == nil && now == e && o.Current() && e.accountFP() == o.CredentialFP && !s.closing()
	}
	err = s.readForKeep(ctx, e, current, func(ctx context.Context) error {
		if account, err := keepAccountNow(ctx, e); err != nil {
			return err
		} else if !current() || account != o.AccountFP {
			return ErrRestoreAccount
		}
		// What is asked about its files and its copies comes first, and the item
		// itself last: no other answer of the service is waited for between that
		// one and the attempt.
		var files []KeepFile
		var why CleanupResult
		var beside []ObservedItem
		unreadable := false
		if item.State == ObservedFinished {
			var err error
			files, err = cleanupFiles(ctx, e.p, item)
			unreadable = errors.Is(err, ErrListIncomplete) || errors.Is(err, ErrGone)
			if err != nil && !unreadable {
				return err
			}
		}
		if !unreadable {
			var err error
			if why, err = refuse(ctx, e, files); err != nil {
				return err
			}
			if why.Outcome == "" {
				if beside, err = p.beside(ctx, e, index, files); err != nil {
					return err
				}
			}
		}
		k := e.keepKnown()
		got := keepLookupWhole(ctx, e.p, item.Kind, item.ID)
		if got.Err != nil {
			return got.Err
		}
		if got.Answer == KeepGone {
			s.keepGone(e, k, item.ID)
			res.Outcome = CleanupGone
			return nil
		}
		if got.Answer != KeepPresent || got.Hash != item.Hash || got.State != item.State || !got.added.sameAdded(o.Display[item]) {
			res.Outcome = CleanupChanged
			return nil
		}
		if unreadable { // it may be anything: the item stays
			skip(CleanupUse{Reasons: []CleanupReason{CleanupFiles}})
			return nil
		}
		if why.Outcome != "" {
			res = why
			return nil
		}
		if !current() {
			return ErrRestoreAccount
		}
		ctx, cancel := context.WithTimeout(ctx, removalTimeout)
		defer cancel()
		check := o
		check.Rows = []ObservedItem{item}
		var failed error
		reason := reasonOwnerConfirmed
		if p.replaced != nil {
			reason = reasonBetterCopy
		}
		a = s.cleanupAttempt(e, item, newClaimID(), reason)
		a.shown = &shownItem{display: o.Display[item], turn: p.turn}
		a.confirmed = func(ctx context.Context) bool {
			var private map[string]bool
			var err error
			if p.replaced != nil { // a person's clean-up reads all of it with its list
				private, err = s.noteStoredSince(ctx, p.replaced.stored)
			}
			var uses []CleanupUse
			if err == nil {
				uses, _, err = s.cleanupRows(ctx, check, beside, p.sources, a.id, used, cleanupReading{p.removes, true, files, p.replaced != nil})
			}
			if errors.Is(cmp.Or(ctx.Err(), err), context.DeadlineExceeded) && caller.Err() == nil && !errors.Is(context.Cause(ctx), errKeepReadSlow) {
				failed = ErrCleanupSlow // nothing is asked of the provider there, and it did not take the time before
				return false
			}
			if err != nil {
				failed = cmp.Or(ctx.Err(), err)
				return false
			}
			if uses[0].passes() && p.replaced == nil {
				failed = errCleanupInUse
				return false
			}
			if private[item.Hash] {
				uses[0].add(CleanupPrivate) // for all anybody can tell
			}
			if uses[0].Protected() {
				skip(uses[0])
				return false
			}
			if p.replaced != nil {
				if made, err := s.keepMade(ctx, *p.replaced, a.id); err != nil {
					failed = err
					return false
				} else if !made {
					skip(CleanupUse{Reasons: []CleanupReason{ReplacedNotMade}})
					return false
				}
			}
			return current() && ctx.Err() == nil && caller.Err() == nil
		}
		if p.replaced != nil {
			a.last = func(ctx context.Context, still func(context.Context) bool) bool {
				err := p.replaced.last(ctx, still)
				if err != nil && !errors.Is(err, errStillStays) {
					failed = err
				}
				return err == nil
			}
		}
		if err := a.record(ctx); err != nil {
			return err
		}
		snap, err := removeProviderItem(ctx, a, reason, item.ID, true, nil, e.p.Remove)
		if failed != nil {
			return failed
		}
		if err != nil {
			return err
		}
		if snap.key.Veto == "" && !snap.deferred {
			a.removed(reason)
			res = CleanupResult{Outcome: CleanupRemoved}
		} else if res.Outcome == "" && a.shown.changed.Load() {
			res.Outcome = CleanupChanged
		}
		if err := cmp.Or(caller.Err(), ctx.Err()); err != nil {
			return err
		}
		if !current() {
			return ErrRestoreAccount
		}
		switch {
		case res.Outcome != "":
		case !p.sameTurn():
			return ErrCleanupOff
		case errors.Is(a.shown.failed, ErrAuth) || passing(a.shown.failed):
			return a.shown.failed // a refused login ends the clean-up, and a wait says until when
		case a.isTaken() || s.acquisitions(o.Kind, item.Hash) > 0:
			return errCleanupInUse
		default:
			return errCleanupUndecided
		}
		return nil
	})
	return res, err
}

// cleanupAttempt names one listed item to the removal rules. It claims no
// creation, and nothing is written until record.
func (s *Service) cleanupAttempt(e *entry, item ObservedItem, claim string, reason claimReason) *claimAttempt {
	cfg := e.config()
	scope := &claimScope{svc: s, w: s.claims, now: s.now, providerID: cfg.ID, kind: cfg.Kind, accountFP: e.accountFP(), hash: item.Hash, installID: s.opts.InstallID, pacer: e.api, purpose: string(reason)}
	return &claimAttempt{scope: scope, id: claim, itemID: item.ID, itemKind: itemTorrent, inline: true, extra: true}
}

// record stores the owner's intent without arming startup cleanup. issue
// commits removing through the same writer before the checks run again.
func (a *claimAttempt) record(ctx context.Context) error {
	s := a.scope
	done := make(chan error, 1)
	a.write("cleanup", `INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,sent_at,item_id,item_kind) VALUES(?,?,?,?,?,?,?,?,`+store.ClockMillisSQL(store.DialectOf(s.w.db))+`,?,?)`,
		func(err error) { done <- err }, a.id, s.providerID, s.kind, s.accountFP, s.hash, s.installID, s.purpose, claimNotAdded, a.itemID, a.itemKind)
	select {
	case err := <-done:
		if err != nil {
			return err
		}
		a.ackCommitted = true
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// removalPending reports a removal this process may still be sending.
func (s *Service) removalPending(claim string) bool {
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
	for _, p := range s.pendingRemovals {
		if p.claims[claim] {
			return true
		}
	}
	return false
}

// takeUpOpen marks the item of a file being opened as in use, through any
// login. False means the owner's removal of it was already sent: the item
// is gone, and the open must find another.
func (s *Service) takeUpOpen(kind, provider, id string, held bool) bool {
	if s == nil || id == "" {
		return true
	}
	account := s.accountOf(provider)
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
	return s.takeUpOpenLocked(kind, account, id, held)
}

// A held payload (OpenHeld) takes up the owner's removals only: Keep
// decides about every other.
func (s *Service) takeUpOpenLocked(kind, account, id string, held bool) bool {
	if !held {
		s.takeUpLocked(removalKey{account, id})
	}
	for k, p := range s.pendingRemovals {
		if k.id != id || !p.owner {
			continue
		}
		p.taken.Store(true)
		if p.sent && (kind == "" || kind == p.kind) {
			return false
		}
	}
	return true
}

// shownItem is what the preview showed of an item the owner removes.
type shownItem struct {
	display ObservedDisplay
	turn    uint64      // CleanupPreview.turn
	changed atomic.Bool // the provider's last read before the delete showed another item
	failed  error       // why that read gave no answer; it runs on the removal's own goroutine
}

// CleanupSettled waits until every removal by the owner that has left has its
// answer, or is given up (removalTimeout). After the clean-up was switched off
// nothing leaves any more, so then none is under way.
func (s *Service) CleanupSettled(ctx context.Context) error {
	s.playTrialsMu.Lock()
	var under []chan struct{}
	for _, p := range s.pendingRemovals {
		if p.owner && p.sent {
			under = append(under, p.gone)
		}
	}
	s.playTrialsMu.Unlock()
	for _, answered := range under {
		select {
		case <-answered:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// ownerSends is the last step before the owner's removal leaves: under the
// lock every open and every acquisition takes, either the item was taken up
// or its torrent is being acquired, or later opens are told that it is gone
// and later acquisitions wait. The very last question is whether the clean-up
// was switched off since the preview: once it is, nothing leaves. A replaced copy's
// goes by Keep's last question, asked just before (claimAttempt.last).
func (a *claimAttempt) ownerSends(id string) bool {
	s := a.scope.svc
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
	p := s.pendingRemovals[removalKey{a.scope.accountFP, id}]
	if p == nil || p.taken.Load() || s.acquiring[acquireKey{a.scope.kind, torrentKey(a.scope.hash)}] > 0 || a.last == nil && s.cleanupTurn.Load() != a.shown.turn {
		return false
	}
	p.sent, p.gone = true, make(chan struct{})
	a.left.Store(true)
	return true
}

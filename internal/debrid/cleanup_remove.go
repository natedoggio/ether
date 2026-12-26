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

// This reason alone never grants permission. Only the preview can make
// the private attempt carrying its exact protection check.
const reasonOwnerConfirmed claimReason = "owner-confirmed"

// errCleanupUndecided is a removal its last steps did not allow, without a
// reason the item has: a lock was not free, or the record of the removal
// could not be stored.
var errCleanupUndecided = fmt.Errorf("debrid: the removal was not sent: %w", core.ErrWaitingForSlot)

// CleanupPreview keeps the observation and its result server-side.
// The owner endpoint owns expiry, backup and single-use confirmation.
// It selects rows by preview position, never by a client-supplied id.
type CleanupPreview struct {
	service *Service
	reading Observation
	sources CleanupSources
	uses    []CleanupUse
	stopped bool
	// removes is the reading of Kept that the removals share. It is not the preview's:
	// what was learned while a person looked at that counts.
	removes uint64

	mu      sync.Mutex
	results []CleanupResult // of the rows already decided
}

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
	CleanupUnclear CleanupOutcome = "sent, answer unclear"
	// CleanupLater: something passing was in the way (the account's slot or
	// pace, a Play, a lock) and nothing was sent. The row can be asked again
	// from After on; the preview goes on.
	CleanupLater CleanupOutcome = "try later"
	// CleanupLastCopy: the preview showed more copies of the torrent, none
	// of them has all files of this one now, and nothing was sent. It can be
	// asked again with the owner's word that the last copy may go.
	CleanupLastCopy CleanupOutcome = "the last copy"
	// CleanupNotSent: an error ended the preview before a delete was sent.
	CleanupNotSent CleanupOutcome = "not sent"
)

// CleanupResult is a row's outcome. Reasons is set for CleanupSkipped and
// takes the place of the reasons the preview showed.
type CleanupResult struct {
	Outcome CleanupOutcome
	Reasons []CleanupReason
	After   time.Time // CleanupLater
}

// PreviewCleanup reads the account whole and says for each row whether it
// may go. Nothing is removed. Two separate servers on one account do not
// see each other: another program's use shows only in an item's add time.
func (s *Service) PreviewCleanup(ctx context.Context, providerID string, src CleanupSources) (*CleanupPreview, Observation, []CleanupUse, error) {
	if err := s.cleanupReady(ctx); err != nil {
		return nil, Observation{}, nil, err
	}
	if e := s.entryByID(providerID); e == nil || !cleanupRemoves(e.config().Kind) {
		return nil, Observation{}, nil, ErrUnsupported
	}
	if src.DatabaseTime == nil {
		return nil, Observation{}, nil, ErrCleanupUnavailable
	}
	if err := s.NoteStoredPrivate(ctx); err != nil {
		return nil, Observation{}, nil, err
	}
	o := s.ObserveKeepAccount(ctx, providerID, src.DatabaseTime)
	if o.Err != nil {
		return nil, Observation{}, nil, o.Err
	}
	p, uses, err := s.previewCleanup(ctx, o, src)
	return p, o, uses, err
}

func (s *Service) previewCleanup(ctx context.Context, o Observation, src CleanupSources) (*CleanupPreview, []CleanupUse, error) {
	o.Rows = slices.Clone(o.Rows)
	uses, err := s.cleanupRows(ctx, o, nil, src, newClaimID(), cleanupReading{})
	if err != nil {
		return nil, nil, err
	}
	return &CleanupPreview{service: s, reading: o, sources: src, uses: uses, results: make([]CleanupResult, len(uses))}, slices.Clone(uses), nil
}

// cleanupFilesMax is how many rows one ReadFiles takes.
const cleanupFilesMax = 50

// cleanupFiles reads the selected files of a finished item. ErrListIncomplete
// is a list that hides something: one that cannot be read whole, one that Keep
// cannot record (errKeepNoFile), one with no file selected, or TorBox's with an
// archive in it, which keepFiles names and does not select.
func cleanupFiles(ctx context.Context, p Provider, item ObservedItem) ([]KeepFile, error) {
	files, err := keepFiles(ctx, p, item.Hash, item.ID)
	if err != nil {
		return nil, err
	}
	all := len(files)
	files = slices.DeleteFunc(files, func(f KeepFile) bool { return !f.Selected })
	if _, tb := p.(*torBox); len(files) == 0 || tb && len(files) < all {
		return nil, ErrListIncomplete
	}
	return files, nil
}

// ReadFiles reads the files of the chosen finished rows, one or two
// requests each, and adds CleanupFiles where they cannot be read. A listing
// does not carry them, so the caller asks for the rows it is about to show
// or offer; any other row has not been checked for this reason yet, and the
// page should say so. It returns the reasons of the chosen rows, in their
// order. The removal reads them again.
func (p *CleanupPreview) ReadFiles(ctx context.Context, indexes []int) ([]CleanupUse, error) {
	if p == nil || p.service == nil || len(indexes) > cleanupFilesMax || !p.service.cleaning.CompareAndSwap(false, true) {
		return nil, ErrCleanupUnavailable
	}
	s, o := p.service, p.reading
	defer s.cleaning.Store(false)
	e := s.entryByID(o.ProviderID)
	if e == nil || e.accountFP() != o.CredentialFP || e.config().Kind != o.Kind {
		return nil, errKeepLookupAccount
	}
	current := func() bool { return o.Current() && s.entryByID(o.ProviderID) == e && !s.closing() }
	out := make([]CleanupUse, len(indexes))
	for i, index := range indexes {
		if index < 0 || index >= len(o.Rows) {
			return nil, ErrCleanupUnavailable
		}
		item, use := o.Rows[index], &p.uses[index]
		if item.State == ObservedFinished && !use.Protected() {
			err := s.readForKeep(ctx, e, current, func(ctx context.Context) error {
				_, err := cleanupFiles(ctx, e.p, item)
				return err
			})
			if errors.Is(err, ErrGone) || errors.Is(err, ErrListIncomplete) && current() && !core.ExplicitPlay(ctx) {
				use.add(CleanupFiles)
			} else if err != nil {
				return nil, err
			}
		}
		out[i] = CleanupUse{Reasons: slices.Clone(use.Reasons)}
	}
	return out, nil
}

// RemoveConfirmed removes at most one item selected by the owner and says
// what became of it. A row is decided once: asked again, it answers the
// same and sends nothing, except after CleanupLater and CleanupLastCopy. An
// error ends this preview, including when the provider might have received
// the request (CleanupUnclear).
//
// last is the owner's word that the last copy of the torrent may go. It is
// needed only where the preview showed more than one, and no other copy has
// all files of this one.
func (p *CleanupPreview) RemoveConfirmed(ctx context.Context, index int, last bool) (CleanupResult, error) {
	return p.remove(ctx, index, func(ctx context.Context, e *entry, files []KeepFile) (CleanupResult, error) {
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

// RemoveDuplicate is RemoveConfirmed for a spare copy: one goes only while
// another on the account has every file of it, and is refused otherwise
// (CleanupStays). So copies that each have a file of their own all stay.
func (p *CleanupPreview) RemoveDuplicate(ctx context.Context, index int) (CleanupResult, error) {
	return p.remove(ctx, index, func(ctx context.Context, e *entry, files []KeepFile) (CleanupResult, error) {
		spare, err := p.spare(ctx, e, index, files)
		if err != nil || spare {
			return CleanupResult{}, err
		}
		return CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{CleanupStays}}, nil
	})
}

// remove is one removal. refuse asks about the other copies of the torrent,
// given the row's own files (none when it is not finished), and says why the
// row stays; an empty result lets it go.
func (p *CleanupPreview) remove(ctx context.Context, index int, refuse func(context.Context, *entry, []KeepFile) (CleanupResult, error)) (res CleanupResult, err error) {
	if p == nil || p.service == nil || index < 0 || index >= len(p.uses) {
		return CleanupResult{Outcome: CleanupNotSent}, ErrCleanupUnavailable
	}
	if res := p.result(index); res.Outcome != "" {
		return res, nil
	}
	s, o := p.service, p.reading
	caller := ctx // read directly too: the work's own cancel follows it a moment later
	later := func(why error) CleanupResult {
		at, _ := RestoreGoesOn(why, s.now())
		return CleanupResult{Outcome: CleanupLater, After: at}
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
	if err := s.cleanupReady(ctx); err != nil {
		return res, err
	}
	if p.stopped || s.opts.InstallID == "" || !o.CanShowPresence() {
		return res, ErrCleanupUnavailable
	}
	e := s.entryByID(o.ProviderID)
	if e == nil || e.accountFP() != o.CredentialFP || e.config().Kind != o.Kind {
		return res, errKeepLookupAccount
	}
	if !cleanupRemoves(o.Kind) {
		return res, ErrUnsupported
	}
	item := o.Rows[index]
	skip := func(use CleanupUse) {
		p.uses[index] = use
		res = CleanupResult{Outcome: CleanupSkipped, Reasons: use.Reasons}
	}
	if res := p.result(index); res.Outcome != "" {
		return res, nil // decided while this call waited for its turn
	}
	if !cleanupTarget(e, item) {
		p.uses[index].add(CleanupState)
	}
	if use := p.uses[index]; use.Protected() && !use.passes() {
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
		return o.Current() && s.entryByID(o.ProviderID) == e && e.accountFP() == o.CredentialFP && !s.closing()
	}
	err = s.readForKeep(ctx, e, current, func(ctx context.Context) error {
		if account, err := keepAccountNow(ctx, e); err != nil {
			return err
		} else if !current() || account != o.AccountFP {
			return errKeepLookupAccount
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
		var files []KeepFile
		if item.State == ObservedFinished {
			// What cannot be read may be anything: the item stays.
			var err error
			if files, err = cleanupFiles(ctx, e.p, item); errors.Is(err, ErrListIncomplete) {
				skip(CleanupUse{Reasons: []CleanupReason{CleanupFiles}})
				return nil
			} else if err != nil {
				return err
			}
		}
		if why, err := refuse(ctx, e, files); err != nil || why.Outcome != "" {
			res = why
			return err
		}
		beside, err := p.beside(ctx, e, index, files)
		if err != nil {
			return err
		}
		if !current() {
			return errKeepLookupAccount
		}
		ctx, cancel := context.WithTimeout(ctx, removalTimeout)
		defer cancel()
		check := o
		check.Rows = []ObservedItem{item}
		paths := make([]string, len(files))
		for i, f := range files {
			paths[i] = f.Path
		}
		var failed error
		a = s.cleanupAttempt(e, item, newClaimID())
		a.shown = &shownItem{display: o.Display[item]}
		a.confirmed = func(ctx context.Context) bool {
			uses, err := s.cleanupRows(ctx, check, beside, p.sources, a.id, cleanupReading{p.removes, true, paths})
			if errors.Is(cmp.Or(ctx.Err(), err), context.DeadlineExceeded) && caller.Err() == nil && !errors.Is(context.Cause(ctx), errKeepReadSlow) {
				failed = ErrCleanupSlow // nothing is asked of the provider there, and it did not take the time before
				return false
			}
			if err != nil {
				failed = cmp.Or(ctx.Err(), err)
				return false
			}
			if uses[0].passes() {
				failed = errCleanupUndecided
				return false
			}
			if uses[0].Protected() {
				skip(uses[0])
				return false
			}
			return current() && ctx.Err() == nil && caller.Err() == nil
		}
		if err := a.record(ctx); err != nil {
			return err
		}
		snap, err := removeProviderItem(ctx, a, reasonOwnerConfirmed, item.ID, true, nil, e.p.Remove)
		if failed != nil {
			return failed
		}
		if err != nil {
			return err
		}
		if snap.key.Veto == "" && !snap.deferred {
			a.removed(reasonOwnerConfirmed)
			res = CleanupResult{Outcome: CleanupRemoved}
		} else if res.Outcome == "" && a.shown.changed.Load() {
			res.Outcome = CleanupChanged
		}
		if err := cmp.Or(caller.Err(), ctx.Err()); err != nil {
			return err
		}
		if !current() {
			return errKeepLookupAccount
		}
		if res.Outcome == "" {
			if err := a.shown.failed; errors.Is(err, ErrAuth) || passing(err) {
				return err // a refused login ends the clean-up, and a wait says until when
			}
			return errCleanupUndecided
		}
		return nil
	})
	return res, err
}

// cleanupAttempt names one listed item to the removal rules. It claims no
// creation, and nothing is written until record.
func (s *Service) cleanupAttempt(e *entry, item ObservedItem, claim string) *claimAttempt {
	cfg := e.config()
	scope := &claimScope{svc: s, w: s.claims, now: s.now, providerID: cfg.ID, kind: cfg.Kind, accountFP: e.accountFP(), hash: item.Hash, installID: s.opts.InstallID, pacer: e.api, purpose: string(reasonOwnerConfirmed)}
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
	changed atomic.Bool // the provider's last read before the delete showed another item
	failed  error       // why that read gave no answer; it runs on the removal's own goroutine
}

// ownerSends is the last step before the owner's removal leaves: under the
// lock every open and every acquisition takes, either the item was taken up
// or its torrent is being acquired, or later opens are told that it is gone
// and later acquisitions wait.
func (a *claimAttempt) ownerSends(id string) bool {
	s := a.scope.svc
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
	p := s.pendingRemovals[removalKey{a.scope.accountFP, id}]
	if p == nil || p.taken.Load() || s.acquiring[acquireKey{a.scope.kind, torrentKey(a.scope.hash)}] > 0 {
		return false
	}
	p.sent, p.gone = true, make(chan struct{})
	a.left.Store(true)
	return true
}

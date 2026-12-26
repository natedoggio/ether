package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Coverage says how much of an account one Keep reading walked. The zero
// value grants no authority.
type Coverage uint8

const (
	// CoverageUnsupported: the provider has no listing Keep can read. No
	// request was made.
	CoverageUnsupported Coverage = iota
	// CoverageFailed: nothing usable was read (refusal, lookup or transport
	// failure, no account identity, clock error).
	CoverageFailed
	// CoveragePartial: the rows are positive evidence; what is missing
	// proves nothing.
	CoveragePartial
	// CoverageComplete: the walk the provider offers finished cleanly.
	CoverageComplete
)

// ItemKind separates provider namespaces: a torrent id and a queue id are
// never compared. The zero value is no kind.
type ItemKind uint8

const (
	ObservedTorrent ItemKind = iota + 1
	ObservedQueue            // TorBox: an entry of the queue, not yet a torrent
)

// ObservedState is a row's provider state. The zero value is Unknown.
type ObservedState uint8

const (
	// ObservedUnknown: a state Ether does not recognize. With a valid id and
	// hash it blocks a decision about that hash only.
	ObservedUnknown ObservedState = iota
	ObservedTransfer
	ObservedAwaitSelection // Real-Debrid waiting_files_selection
	// ObservedFinished: the provider reports completion. It asserts nothing
	// about usability, ownership or deletion rights.
	ObservedFinished
	ObservedFailed
	// ObservedTooLarge: it failed because the torrent is larger than the account
	// takes. That is this account's no, not one of the torrent.
	ObservedTooLarge
)

// Failed reports an item that ended without its files.
func (s ObservedState) Failed() bool { return s == ObservedFailed || s == ObservedTooLarge }

// ObservedItem is one identifiable row of a Keep account reading.
type ObservedItem struct {
	Kind  ItemKind
	ID    string
	Hash  string // lowercase 40-hex v1 info hash
	State ObservedState
}

// Observation is one Keep reading of one account. Rows hold every row with
// a usable id and a v1 hash, failed and unknown ones included; only a row whose identity cannot be read
// (a missing or corrupt hash, an unusable id, an id seen twice in its
// namespace, the row cap) makes the reading incomplete, and a valid v2-only
// hash is skipped. Zero values grant no authority: CanShowPresence and
// CanProveAbsence are false for the zero Observation.
type Observation struct {
	refresh          func(context.Context) KeepInventory
	known            *atomic.Pointer[keepKnown] // whose user's it is
	ProviderID, Kind string
	// AccountFP is Keep's user fingerprint; CredentialFP the credential
	// fingerprint a Keep add's receipt names.
	AccountFP, CredentialFP string
	// At is the caller's clock, read before the first provider request of
	// the reading. Zero when the caller supplied no clock.
	At       time.Time
	Coverage Coverage
	// Absence: the provider's listing can prove that an item is not held,
	// when the walk was complete.
	Absence bool
	Rows    []ObservedItem
	Display map[ObservedItem]ObservedDisplay `json:"-"`
	Err     error                            // the original error, retry time included
	// Current: the entry is there, and no other user was named behind its key since.
	// The reading is nobody's otherwise.
	Current func() bool
	Files   func(context.Context, string, string) ([]KeepFile, error)
	// QueueRead: TorBox's queue was read cleanly and every queue row was
	// identified and admitted. Only then may a queue entry's absence suggest
	// a promotion. Always false when Coverage is Failed.
	QueueRead bool
	// byID: the listing was read whole and does not prove an absence alone, so
	// a missing item is asked for by its id: a long one of AllDebrid's, and
	// Offcloud's history.
	byID          bool
	lookupMissing func(context.Context, string) KeepLookup
	copyFacts     func(context.Context, string, string, []KeepFile) ([]KeepCopyFact, error)
	whole         *keepWhole
	reach         keepReach
	// held: Ether itself kept the reading from being made (the caller left, a
	// Play goes first, a pause or a full slot), or the entry it was made for is
	// not there any more, so it says nothing about the account.
	held         bool
	contradicted map[keepRowKey]bool // ids with rows that differ
	deadline     time.Time           // of every request of a scheduled reading
	omitted      bool                // the account has rows outside the v1 inventory

	// Asked: the account has no list. It was asked for the torrents that Keep has there, and
	// Unanswered are those that it said nothing of that counts (AskKeepAccount).
	// SaidYes is when somebody else had a yes for one that has none here, by
	// the clock of At.
	Asked      bool
	Unanswered []string
	SaidYes    map[string]time.Time
	silent     bool // it said nothing of too many of them for a whole list
}

// keepReach is how far a walk of the list got, told by the code that reads the
// pages. It ended only when every answer was a whole one and a list, its count
// and its rows did not contradict each other (keepForm), and each page was
// joined to the one before.
type keepReach struct {
	page  []ObservedItem    // the rows of the newest page
	ended bool              // at the list's end or at Ether's own limit
	limit map[ItemKind]bool // of these kinds the list goes on after that
}

func (r *keepReach) limits(kind ItemKind) {
	if r.limit == nil {
		r.limit = map[ItemKind]bool{}
	}
	r.limit[kind] = true
}

// Identified reports whether the current entry resolved its account,
// even if the first library page failed.
func (o Observation) Identified() bool {
	return o.ProviderID != "" && o.Kind != "" && o.AccountFP != "" && o.CredentialFP != "" && !o.At.IsZero() && o.Current != nil && o.Current()
}

// CanShowPresence reports whether the rows may be used as positive
// evidence: a named, current account read at a known time.
func (o Observation) CanShowPresence() bool {
	return o.Identified() && (o.Coverage == CoveragePartial || o.Coverage == CoverageComplete)
}

// ListAnswered reports that the provider gave its list, whole or not: a reading
// that was refused, told to wait or out of time did not look for an item it does
// not show, whatever else it read.
func (o Observation) ListAnswered() bool {
	return o.Err == nil || errors.Is(o.Err, ErrListIncomplete) || IsListLookupDeferred(o.Err)
}

// CanProveAbsence reports whether a hash missing from Rows is not held:
// only after a complete, error-free walk of a listing that can prove it.
// An Unknown row still blocks a decision about its own hash.
func (o Observation) CanProveAbsence() bool {
	return o.Identified() && o.Coverage == CoverageComplete && o.Absence && o.Err == nil
}

// Answered reports a reading whose every list request got a whole, proper
// answer: none was refused, failed or cut. What a row of it says about its own
// item can be relied on, whatever other rows, the queue or the end of the walk
// leave open. An exact question ends that only when the account refuses it
// (exactRefused); any other bad answer is about its one item. Ask again after
// one.
func (o Observation) Answered() bool {
	return o.CanShowPresence() && o.whole.complete() && (o.whole == nil || !o.whole.failed.Load()) &&
		(o.Err == nil || errors.Is(o.Err, errListOpen) || errors.Is(o.Err, errListUnsettled) || IsListBudgetStop(o.Err))
}

// Whole reports an answered reading walked to its end with nothing left out:
// an item without a row is not listed. Whether it is gone then is
// CanProveAbsence's question.
func (o Observation) Whole() bool {
	return o.Answered() && o.Coverage == CoverageComplete && o.Err == nil
}

// ShowsFailed reports that row says its item failed.
func (o Observation) ShowsFailed(row ObservedItem) bool {
	return row.Kind == ObservedTorrent && row.State.Failed() && o.Answered() && !o.Contradicted(row)
}

// Contradicted reports that the walk showed the row's id again, on the same
// page or another, with another hash or state, or with one it could not read.
// Then no row of it says anything but that the item is there. The same row
// twice is one row: a list can move while its pages are read.
func (o Observation) Contradicted(row ObservedItem) bool {
	return o.contradicted[keepRowKey{row.Kind, row.ID}]
}

// Over reports that the time for the reading's requests is up: what was not
// asked yet will not be.
func (o Observation) Over() bool { return !o.deadline.IsZero() && !time.Now().Before(o.deadline) }

// MissingLookup returns an exact torrent check only for a scheduled
// reading with a complete walk that cannot prove loss alone: TorBox's queue
// and torrents, an AllDebrid list above adListAlone rows, and Offcloud's
// history.
func (o Observation) MissingLookup() func(context.Context, string) KeepLookup {
	if !o.QueueRead && !o.byID || !o.Whole() {
		return nil
	}
	return o.lookupMissing
}

// CopyFacts asks a finished item (hash, then id) that the reading listed
// for the bound files of a kept torrent (keepCopyFacts), whose recorded item
// cannot be used: it failed, or it is missing from a reading that can prove
// it gone. The reader decides which (keep.Listing).
func (o Observation) CopyFacts() func(context.Context, string, string, []KeepFile) ([]KeepCopyFact, error) {
	if !o.Answered() || o.Asked {
		return nil
	}
	return o.copyFacts
}

// CompleteForBackup reports whether the copied rows cover the whole
// account.
func (o Observation) CompleteForBackup(copied int) bool {
	return o.CompleteForRestore() && !o.omitted && copied == len(o.Rows)
}

// CompleteForRestore reports whether a hash that is not in Rows is missing
// from the account. A row that plainly is something else (another kind of
// download, a torrent with only a v2 hash) is not in Rows and hides none; a
// row whose kind or hash cannot be read does. The listing need not be
// stable enough to prove a loss, but a rolling history never says what is
// missing. Of AllDebrid's list above adListAlone rows it is not certain: it can
// leave rows out without saying so. At worst a restore adds a torrent that the
// account has already.
func (o Observation) CompleteForRestore() bool {
	policy := keepPolicies[o.Kind]
	return policy.lists && !policy.history && o.CanShowPresence() && o.Coverage == CoverageComplete && o.Err == nil
}

// keepPolicy is what Keep may do on a provider kind, and the one place that
// says so. Every kind in config.DebridKinds has a row; a kind without one
// (plugins, a new kind) may nothing and gets no request. A kind either holds items
// (lists) or serves what it has cached (serves).
type keepPolicy struct {
	// on: Keep gets new copies there on a standalone server (ActivateKeep), once
	// all that needs is there too (keepGap).
	on bool
	// serves: it has no items. A file is cached there or not: Keep asks for that, and
	// opens it from there. Nothing is sent to it and nothing removed. It is how many
	// torrents one question takes, so that it can say no of each of them, 0 of a service
	// with items. Below keepServesLeast the kind has a gap (keepGap).
	serves int
	// restores: the backup of an account can be put back there (AccountRestore).
	restores bool
	// lists: its library has a listing (Observation.walk). Every such kind can
	// also confirm by its id that an item is there.
	lists bool
	// absence: its whole list proves that an item it does not name is not held.
	absence bool
	// gone: the answer to an item's id can say that the item is gone.
	gone bool
	// adds: Keep adds there, and searches the account itself before (keepFind).
	adds bool
	// settles: an add settles by itself whether the account holds the hash.
	// AllDebrid reads the account inside its upload, and TorBox answers
	// "duplicate". Neither is listed before the add as well.
	settles bool
	// saysCached: the service answers whether it holds a torrent cached, without an add.
	saysCached bool
	// places: whether anybody can know that a download place is free there.
	places keepPlaces
	// starts: an add of what is not cached there downloads it, by itself
	// (AllDebrid) or by the file selection it needs (Real-Debrid). TorBox can
	// be told to add only what is cached, and Offcloud is asked before the add.
	starts bool
	// opens: Play opens the recorded file of a recorded item (OpenHeld).
	opens bool
	// partial: its listing never shows all of what it has, or not by the names that
	// torrents have there.
	partial bool
	// history: its listing is a rolling history, which never says what is missing.
	history bool
}

// keepPlaces is what a service says of its download places (keep_place.go). A kind that takes
// Keep's adds has to have one of these (keepGap).
type keepPlaces int

const (
	placesCounted keepPlaces = iota + 1 // keepCounted counts its downloads
	placesUntold                        // it names neither how many there are nor how many are taken
)

var keepPolicies = map[string]keepPolicy{
	config.DebridRealDebrid: {on: true, restores: true, lists: true, absence: true, gone: true, adds: true, places: placesCounted, starts: true, opens: true},
	config.DebridAllDebrid:  {on: true, restores: true, lists: true, absence: true, gone: true, adds: true, places: placesCounted, settles: true, starts: true, opens: true},
	// Presence only until their walks are shown stable.
	config.DebridTorrin: {lists: true, gone: true, opens: true, partial: true},
	config.DebridTorBox: {on: true, restores: true, lists: true, gone: true, adds: true, places: placesCounted, settles: true, saysCached: true, opens: true},
	// Its answer to an unknown id is not measured: the ids= list can answer
	// with the whole account, so an empty answer proves nothing.
	config.DebridDebridLink: {lists: true, opens: true},
	// A rolling history: no proof that an item is gone, so it is asked for.
	config.DebridOffcloud: {on: true, lists: true, gone: true, adds: true, places: placesUntold, opens: true, partial: true, history: true},
	// Without items: they say what they have cached (KeepServer). The empty rows have
	// nothing yet that asks them for Keep.
	config.DebridPremiumize: {on: true, serves: pmCacheBatch, opens: true},
	config.DebridDebridge:   {on: true, serves: debridgeKeepBatch, opens: true},
	config.DebridEasyDebrid: {on: true, serves: easyDebridBatch, opens: true},
	// To a question for several it names those that it has, and never one that it has not.
	// So only a question for a single torrent can say no, and nobody reads an account of
	// some thousand kept titles with that.
	config.DebridDebrider: {serves: 1},
}

// KeepAnswersCached reports whether a service says itself, when it is asked, what it holds cached.
func KeepAnswersCached(kind string) bool { return keepPolicies[kind].saysCached }

// keepPolicyOf is the row of an adapter whose account's kind was asked for
// before.
func keepPolicyOf(p Provider) keepPolicy {
	switch p.(type) {
	case nil:
		return keepPolicy{}
	case *keepServing:
		return keepServingPolicy
	}
	return keepPolicies[p.Kind()]
}

// keepsOn is the one rule for whether Keep gets new copies on accounts of a kind now, by
// an add or as they serve them.
func (s *Service) keepsOn(kind string) bool {
	return keepPolicies[kind].lists && s.keepAdds.enabled(keepClass(kind)) || s.keepAdds.serves(kind)
}

// KeepTakes reports whether Keep gets new copies on a configured account now, one that
// cannot be read too (KeepTakers).
func (s *Service) KeepTakes(providerID string) bool {
	return slices.ContainsFunc(s.keepAccounts(), func(e *entry) bool {
		cfg := e.config()
		return cfg.ID == providerID && s.keepsOn(cfg.Kind)
	})
}

// KeepProvesAbsence reports whether the whole list of a configured account proves
// that an item it does not name is not there.
func (s *Service) KeepProvesAbsence(providerID string) bool {
	e := s.entryByID(providerID)
	return e != nil && keepPolicies[e.config().Kind].absence
}

func keepFinds(p Provider) bool { return keepPolicyOf(p).adds }

func keepListsAtAdd(p Provider) bool { return keepPolicyOf(p).settles }

// ObserveKeepAccounts reads every active account once for Keep, in
// priority order, on the kept background lane, refusing during explicit
// Play; the listing writes nothing Play reads. clock is read after those
// refusals and before the slot and the first provider request of each
// reading; its error ends that reading before any request. Without a clock or
// a reading hook At stays zero (no authority). Errors are the provider path's own,
// pauses included: the breaker's own check refuses a paused account. Files
// reads details on the same lane with the same refusals; it writes nothing
// Play reads either.
func (s *Service) ObserveKeepAccounts(ctx context.Context, clock func(context.Context) (time.Time, error)) []Observation {
	return s.eachKeepAccount(ctx, func(e *entry, cfg config.DebridProvider) Observation { return s.observeKeepAccount(ctx, e, cfg, clock) })
}

// eachKeepAccount is read for every active account whose list Keep reads.
func (s *Service) eachKeepAccount(ctx context.Context, read func(*entry, config.DebridProvider) Observation) []Observation {
	var out []Observation
	ours := s.keepAccounts()
	for _, e := range s.active() {
		cfg := e.config()
		o := Observation{ProviderID: cfg.ID, Kind: cfg.Kind, CredentialFP: e.accountFP()}
		if !keepPolicies[cfg.Kind].lists {
			o.Err = ErrUnsupported
			out = append(out, o)
			continue
		}
		if ctx.Err() != nil || !slices.Contains(ours, e) {
			return append(out, Observation{Coverage: CoverageFailed, Err: ErrListIncomplete})
		}
		out = append(out, read(e, cfg))
	}
	return out
}

// observeKeepAccount is one reading of e's account, one at a time: the matcher
// waits for a scheduled one and uses it (keepInventory).
func (s *Service) observeKeepAccount(ctx context.Context, e *entry, cfg config.DebridProvider, clock func(context.Context) (time.Time, error)) Observation {
	failed := Observation{ProviderID: cfg.ID, Kind: cfg.Kind, CredentialFP: e.accountFP(), Coverage: CoverageFailed}
	k, release, err := e.readingTurn(ctx)
	if err != nil {
		failed.Err = err
		return failed
	}
	defer release()
	o, taken := s.readKeepAccount(ctx, e, cfg, k, clock)
	if failed.Err = noteKeepReading(ctx, e, o, taken); failed.Err != nil {
		return failed
	}
	return o
}

// readKeepAccount is observeKeepAccount with the reading permit held, and
// before the leader notes the reading. taken is what the matcher may use of it
// (keepKnown.took), once it is noted.
func (s *Service) readKeepAccount(ctx context.Context, e *entry, cfg config.DebridProvider, k *keepKnown, clock func(context.Context) (time.Time, error)) (o Observation, taken *keepSnapshot) {
	o = s.keepView(e, cfg, k)
	current, caller := o.Current, ctx
	read := func(ctx context.Context, fn func(context.Context) error) error {
		return s.readWithin(ctx, e, keepWalkTimeout, current, fn)
	}
	hook, _ := ctx.Value(keepReadKey{}).(keepReadHook)
	if clock == nil {
		clock = hook.clock
	}
	started, began := false, s.now()
	switch {
	case !current() || core.ExplicitPlay(ctx):
		o.Err = ErrListIncomplete // refused before the clock is read
	case clock != nil:
		o.At, o.Err = clock(ctx)
	}
	ctx, o.whole = withKeepWhole(keepShared(ctx))
	if o.Err == nil {
		o.Err = read(ctx, func(ctx context.Context) error {
			account, err := readProviderAccount(ctx, e.p, cfg.APIKey)
			serves := keepServerOf(e.p) != nil
			if serves {
				_ = keepServed(ctx, err)
			}
			if err != nil {
				return err
			}
			o.AccountFP = account.KeepFingerprint(cfg, nil)
			if o.AccountFP == "" {
				return ErrListIncomplete
			}
			k = e.belongs(k, o.AccountFP)
			o.known.Store(k)
			k.notePlan(account.places)
			started = true
			if serves {
				if !account.Premium {
					// It can still say what is cached, and gives none of it.
					return fmt.Errorf("%s: the account's subscription has ended: %w", cfg.Kind, ErrAuth)
				}
				return o.ask(ctx, e, k, cfg.APIKey, began, s.now)
			}
			err = o.list(ctx, e.p)
			scrubProviderError(ctx, &err, cfg.APIKey)
			if slices.ContainsFunc(slices.Concat(o.Rows, o.reach.page), func(row ObservedItem) bool {
				return providerCredentialEcho(cfg.APIKey, row.ID) || providerCredentialEcho(cfg.APIKey, row.Hash)
			}) {
				o.Rows, o.Display, o.reach = nil, nil, keepReach{}
				return errProviderCredentialEcho
			}
			o.guardDisplay(cfg.APIKey)
			return err
		})
	}
	if o.Err == nil {
		o.Err = caller.Err() // it is nobody's answer
	}
	if o.Err == nil && !o.whole.complete() {
		o.Err = ErrListIncomplete
		o.QueueRead = false
	}
	switch {
	case o.Err == nil:
		o.Coverage = CoverageComplete
	case started && (len(o.Rows) > 0 || errors.Is(o.Err, ErrListIncomplete) || IsListLookupDeferred(o.Err)):
		o.Coverage = CoveragePartial
	default:
		o.Coverage = CoverageFailed
		o.QueueRead = false
	}
	o.held = keepHeldBack(caller, o.whole, o.Err) || !current()
	known := o
	if o.Asked {
		known.Rows = nil // they are its answers, for this reading alone, and no list
	}
	if o.silent {
		o.Coverage, o.Err = CoveragePartial, ErrListIncomplete // of these torrents, not of the account
	}
	return o, k.took(e.p, known, began, s.now())
}

// keepHeldBack reports a read Ether itself kept from being made, or from being
// finished: its last request never left, the caller left, or Play goes first, also between
// two pages. An account that takes longer than its time is not that, nor is one that
// answers Ether to slow down.
func keepHeldBack(caller context.Context, whole *keepWhole, err error) bool {
	return !whole.asked.Load() || caller.Err() != nil && !errors.Is(context.Cause(caller), errKeepReadSlow) || errors.Is(err, core.ErrForegroundOnly) || errors.Is(err, core.ErrWaitingForSlot)
}

// keepView is an account with its by-id reads and no listing, k what is known of it.
func (s *Service) keepView(e *entry, cfg config.DebridProvider, k *keepKnown) Observation {
	o := Observation{ProviderID: cfg.ID, Kind: cfg.Kind, CredentialFP: e.accountFP(), Absence: keepPolicies[cfg.Kind].absence || keepServerOf(e.p) != nil}
	o.refresh = func(ctx context.Context) KeepInventory { return s.keepInventory(ctx, e, cfg, true) }
	known := new(atomic.Pointer[keepKnown])
	known.Store(k)
	o.known, o.Current = known, func() bool { return s.entryByID(cfg.ID) == e && e.knows(known.Load()) }
	read := func(ctx context.Context, fn func(context.Context) error) error {
		return s.readForKeep(ctx, e, o.Current, fn)
	}
	o.Files = func(ctx context.Context, hash, id string) (files []KeepFile, err error) {
		err = read(ctx, func(ctx context.Context) error {
			var err error
			if files, err = keepFiles(ctx, e.p, hash, id); errors.Is(err, errKeepNoFile) {
				files, err = keepNoFile(), nil
			}
			scrubProviderError(ctx, &err, cfg.APIKey)
			if slices.ContainsFunc(files, func(f KeepFile) bool {
				return providerCredentialEcho(cfg.APIKey, f.Path)
			}) {
				files = nil
				return errProviderCredentialEcho
			}
			return err
		})
		return
	}
	o.copyFacts = func(ctx context.Context, hash, id string, bound []KeepFile) (facts []KeepCopyFact, err error) {
		err = read(ctx, func(ctx context.Context) error {
			var err error
			facts, err = keepCopyFacts(ctx, e.p, hash, id, bound)
			scrubProviderError(ctx, &err, cfg.APIKey)
			return err
		})
		return
	}
	return o
}

const keepReadTimeout = 20 * time.Second

// keepWalkTimeout is the time of a reading of a whole account, which can take many
// requests. Each of them has 20 s (newProviderAPIClient), and between two of them it gives
// way to a Play that waits for the account's slot.
const keepWalkTimeout = 3 * time.Minute

// keepGivesWayKey holds whether a Play waits for what a Keep reading has.
type keepGivesWayKey struct{}

func keepGivesWay(ctx context.Context) bool {
	waits, _ := ctx.Value(keepGivesWayKey{}).(func() bool)
	return waits != nil && waits()
}

var errKeepReadSlow = errors.New("debrid: the account did not answer in time")

// readForKeep runs fn on e under a Keep reading's refusals (e no longer
// current, explicit Play, the breaker's pause, a busy account), on the kept
// background lane, within 20 s.
func (s *Service) readForKeep(ctx context.Context, e *entry, current func() bool, fn func(context.Context) error) error {
	return s.readWithin(ctx, e, keepReadTimeout, current, fn)
}

// readWithin is readForKeep with another time.
func (s *Service) readWithin(ctx context.Context, e *entry, most time.Duration, current func() bool, fn func(context.Context) error) error {
	if !current() || core.ExplicitPlay(ctx) {
		return keepUnsent{ErrListIncomplete}
	}
	ctx, cancel := context.WithTimeoutCause(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep), most, errKeepReadSlow)
	defer cancel()
	if err := e.blocked(s.now()); err != nil {
		return keepUnsent{err}
	}
	if err := e.acquire(ctx); err != nil {
		return keepUnsent{err}
	}
	defer e.release()
	return e.withCooldown(fn(context.WithValue(ctx, keepGivesWayKey{}, e.sem.wanted)))
}

// keepUnsent is why a Keep reading sent nothing.
type keepUnsent struct{ error }

func (e keepUnsent) Unwrap() error { return e.error }

// exactRefused reports that the service refused the account and not the one
// item it was asked about: its key, its plan, its rate limit, also as the
// pause that follows one. Then nothing of the reading counts.
func exactRefused(err error) bool {
	return errors.Is(err, ErrAuth) || errors.Is(err, ErrRateLimited) || errors.Is(err, core.ErrDebridThrottled) ||
		!exactHeld(err) && !core.SourceRetryAt(err).IsZero()
}

// exactHeld reports that Ether itself sent nothing: Play goes first, there is
// no free slot, its own budget is used up, or it pauses a service that fails.
// That is no answer, so what was answered before it stands.
func exactHeld(err error) bool {
	return errors.As(err, &keepUnsent{}) || slices.ContainsFunc([]error{core.ErrBudgetExhausted, core.ErrForegroundOnly, errKeepLookupAccount},
		func(own error) bool { return errors.Is(err, own) })
}

// KeepUnasked reports that an exact question was never put to its item: it was
// refused or held back, or the time was up before it could leave. The next one
// would get no further.
func KeepUnasked(err error) bool {
	return exactRefused(err) || exactHeld(err) || errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrTransport)
}

const keepQueuedPrefix = "queued:"

// KeepQueued is the queue entry that a KeepItem's id names, if it names one.
func KeepQueued(id string) (string, bool) { return strings.CutPrefix(id, keepQueuedPrefix) }

// inventory is the matcher's view. It omits failed rows (the matcher would
// probe their details), names the hash of a row nobody can ask for as
// uncertain, and spells a queue id "queued:<id>".
func (o Observation) inventory() KeepInventory {
	inv := KeepInventory{Refresh: o.refresh, ProviderID: o.ProviderID, Kind: o.Kind, Fingerprint: o.AccountFP, CredentialFP: o.CredentialFP,
		Items: make(map[string][]KeepItem), Err: o.Err, Current: o.Current, Files: o.Files}
	for _, r := range o.Rows {
		switch {
		case r.State.Failed():
			continue
		case r.State == ObservedUnknown && r.ID == "":
			if inv.Uncertain == nil {
				inv.Uncertain = map[string]bool{}
			}
			inv.Uncertain[r.Hash] = true
			continue
		}
		id := r.ID
		if r.Kind == ObservedQueue {
			id = keepQueuedPrefix + id
		}
		inv.Items[r.Hash] = append(inv.Items[r.Hash], KeepItem{id, r.State})
	}
	return inv
}

// adStatusLastError is the last of AllDebrid's documented error codes (5-15).
const (
	adStatusTooLarge  = 8
	adStatusLastError = 15
)

// reKeepNumericID is an exact AllDebrid or TorBox id: a positive decimal integer
// written exactly (no sign, leading zero, fraction or exponent), compared as
// text and never rounded through a float. The id cap bounds its length.
var reKeepNumericID = regexp.MustCompile(`^[1-9][0-9]*$`)

// keepADRows decodes AllDebrid's magnets for Keep only (Play's decoder is
// unchanged). one reports a single magnet written as a bare object: the
// answer about one id, but only a sighting in a listing, where nothing but
// an array is the account's list.
func keepADRows(data json.RawMessage) (rows []keepListed[adListed], one bool, err error) {
	var wrap struct {
		Magnets json.RawMessage `json:"magnets"`
	}
	if json.Unmarshal(data, &wrap) != nil {
		return nil, false, ErrListIncomplete
	}
	raw := wrap.Magnets
	if one = bytes.HasPrefix(raw, []byte("{")); one {
		raw = slices.Concat([]byte("["), raw, []byte("]"))
	}
	rows, err = keepListedRows(raw, func(m *adListed) bool { return m.ID != "" })
	return rows, one, err
}

var reKeepV2Hash = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// keepADHeld decodes the listing a Keep add reads before its upload. unread
// reports a row whose hash cannot be read: it may be the release, so its
// absence is not known. A row that names its hash is judged by it alone:
// whatever else of the row cannot be read is left out, and an odd old
// magnet does not stop every add.
func keepADHeld(data json.RawMessage) (ms []adListed, unread bool, err error) {
	rows, err := adMagnetRows(data)
	for _, row := range rows {
		var m adListed
		if json.Unmarshal(row, &m) != nil {
			var named struct {
				Hash string `json:"hash"`
			}
			_ = json.Unmarshal(row, &named)
			m = adListed{Hash: named.Hash}
		}
		if !reInfoHash.MatchString(m.Hash) && !reKeepV2Hash.MatchString(m.Hash) {
			unread = true
			continue
		}
		ms = append(ms, m)
	}
	return ms, unread, err
}

// keepWhole grades the answers of one Keep reading. Only a reading whose
// every answer was a whole one may say that something is not there; any
// other shows only what it holds. Every Keep reading of an account, an item
// or an item's files carries one (withKeepWhole).
type keepWhole struct {
	// part: an answer was cut, was not JSON (no body is not), or was a
	// success other than 200. A 204 whose headers state an empty list is a
	// whole answer: each provider says itself when its 204 is one
	// (apiRequest.statesEmpty).
	part atomic.Bool
	// failed: a request got no answer, or the provider's server failed, or
	// the account refused an exact question.
	failed atomic.Bool
	asked  atomic.Bool // the last request was answered or failed, not held back here
	outer  *keepWhole
}

type keepWholeKey struct{}

// withKeepWhole starts a grade; an enclosing reading's gets the same marks.
func withKeepWhole(ctx context.Context) (context.Context, *keepWhole) {
	w := &keepWhole{outer: keepWholeOf(ctx)}
	return context.WithValue(ctx, keepWholeKey{}, w), w
}

func keepWholeOf(ctx context.Context) *keepWhole {
	w, _ := ctx.Value(keepWholeKey{}).(*keepWhole)
	return w
}

// keepUnread reports a request of Keep's whose answer in part (206) says
// nothing, whatever its body reads: every request of an admitted add, and
// every read of a Keep reading but a listing. A listing's rows are sightings;
// the reading stays incomplete (keepWhole).
func keepUnread(ctx context.Context, r apiRequest, class string) bool {
	return keepSent(ctx) || keepWholeOf(ctx) != nil && class != "list" && r.path != "/queued/getqueued"
}

// ask begins a request, before anything here can hold it back.
func (w *keepWhole) ask() {
	for ; w != nil; w = w.outer {
		w.asked.Store(false)
	}
}

func (w *keepWhole) grade(status int, body []byte, cut, stated bool) {
	part := !stated && (cut || !json.Valid(body) || status/100 == 2 && status != http.StatusOK)
	for ; w != nil; w = w.outer {
		w.asked.Store(true)
		if part {
			w.part.Store(true)
		}
	}
}

func (w *keepWhole) fail() {
	for ; w != nil; w = w.outer {
		w.asked.Store(true)
		w.failed.Store(true)
	}
}

// complete reports that every answer so far was a whole one. A nil grade
// belongs to no reading and has seen none.
func (w *keepWhole) complete() bool { return w == nil || !w.part.Load() }

// LastKeepReading is the last whole reading of an account, with the account's
// by-id reads and no request, for an open add (its id) that has been looked for
// a while. ok is false when that add is to have the account read again: once in
// keepReadingLife, whatever is read for others in between. Without an add it is any that
// still counts.
func (s *Service) LastKeepReading(providerID, add string) (o Observation, ok bool) {
	e := s.entryByID(providerID)
	if e == nil {
		return o, false
	}
	k := e.keepKnown()
	last := k.lastFor(add, s.now())
	if last == nil {
		return o, false
	}
	o = s.keepView(e, e.config(), k)
	o.take(last.Observation)
	return o, true
}

// ObserveKeepAccount reads just the scheduled listing, under the same
// policy and background limits as the full account walk.
func (s *Service) ObserveKeepAccount(ctx context.Context, providerID string, clock func(context.Context) (time.Time, error)) Observation {
	return s.observeOneAccount(ctx, s.entryByID(providerID), providerID, clock)
}

func (s *Service) observeOneAccount(ctx context.Context, e *entry, providerID string, clock func(context.Context) (time.Time, error)) Observation {
	if e == nil || !keepPolicies[e.config().Kind].lists {
		return Observation{ProviderID: providerID, Err: ErrUnsupported}
	}
	deadline := time.Now().Add(keepWalkTimeout)
	o := s.observeKeepAccount(ctx, e, e.config(), clock)
	o.deadline = deadline
	if facts := o.copyFacts; facts != nil {
		o.copyFacts = func(ctx context.Context, hash, id string, bound []KeepFile) ([]KeepCopyFact, error) {
			// Share the walk's timeout, as the exact lookups do.
			ctx, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			got, err := facts(ctx, hash, id, bound)
			if exactRefused(err) {
				o.whole.fail()
			}
			return got, err
		}
	}
	if o.QueueRead || o.byID {
		whole := o.whole
		current, credential := o.Current, o.CredentialFP
		o.lookupMissing = func(ctx context.Context, id string) KeepLookup {
			if !current() {
				return KeepLookup{Err: errKeepLookupAccount}
			}
			// Release the slot between requests and share the walk's timeout.
			ctx, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			k := s.LookupKeepItem(ctx, providerID, credential, ObservedTorrent, id)
			if exactRefused(k.Err) {
				whole.fail()
			}
			return k
		}
	}
	return o
}

type keepReadHook struct {
	clock  func(context.Context) (time.Time, error)
	record func(context.Context, Observation) error
}
type keepReadKey struct{}

// WithKeepReadings lets the Keep leader retain identity and listing evidence
// from matching (including refresh) and reconciliation.
// A by-id lookup never passes through this hook.
func WithKeepReadings(ctx context.Context, clock func(context.Context) (time.Time, error), record func(context.Context, Observation) error) context.Context {
	return context.WithValue(ctx, keepReadKey{}, keepReadHook{clock, record})
}

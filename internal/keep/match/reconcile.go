package match

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Reconciliation of open Keep adds: what one pass finds for a due dispatch
// (Accounts.Evidence) and the pure reducer from it to the settlement's
// input (Reduce). The rule: if the add's own content is on its account, it
// is there; a clean miss or an account removed from configuration closes
// this add attempt only. Other answers wait.

// reconcileRequests bounds the by-id lookups and detail reads one pass
// sends to one account, beside its one shared reading.
const reconcileRequests = 16

// reconcileReadings bounds the accounts one pass reads. Only accounts with
// a due row that needs a reading are read, in the order of the due rows,
// so an account's place in the configuration never strands its rows.
const reconcileReadings = 16

var errLookupBudget = errors.New("keep: the account's lookups for this pass are spent")

// reconcileFresh is how long after its send an add without a known item is looked for in
// a new reading of the whole account at every check that needs one. Later
// ReconcileSources.Last says when it has another.
const reconcileFresh = time.Hour

var unnamed = debrid.IsKeepUnnamed

// ReconcileSources supplies a pass's reads: debrid.Service's
// ObserveKeepAccount (one account's scheduled reading, which tracks
// incomplete HTTP successes), LookupKeepItem, ReadKeepClaim,
// KeepAccountConfigured, KeepResumeStop and the database clock
// (keep.Store.DatabaseTime). Last is LastKeepReading, with no add for whatever was
// read last; without it every reading is a new one. Download says whether the server starts
// downloads; without it, it does.
type ReconcileSources struct {
	ResumeStop func(claim debrid.KeepClaim, item, hash string, known debrid.KeepContent) string
	Download   func() bool
	// Takers are the credentials of the accounts that Keep's adds can go to
	// (debrid.Service.KeepTakers). Without it there is one.
	Takers     func() []string
	Content    func(ctx context.Context, hash, releaseID string) (debrid.KeepContent, error) // the vault's (Content)
	Configured func(providerID, kind, credentialFP string) bool
	Observe    func(ctx context.Context, providerID string, clock func(context.Context) (time.Time, error)) debrid.Observation
	Last       func(providerID, add string) (debrid.Observation, bool)
	Lookup     func(ctx context.Context, providerID, credentialFP string, kind debrid.ItemKind, id string) debrid.KeepLookup
	Claim      func(ctx context.Context, claimID, installID, providerID, credentialFP, hash string) (debrid.KeepClaim, bool, error)
	Clock      func(context.Context) (time.Time, error)
}

// Accounts is one pass's view of the accounts: one reading of each
// provider account a due dispatch needs, taken when the first such
// dispatch needs it and kept, failed ones included (at most
// reconcileReadings), and a request budget per account that a failed
// lookup spends. A new pass starts a new one.
type Accounts struct {
	src      ReconcileSources
	readings map[string]debrid.Observation // by provider id
	listed   int                           // readings that could send a request
	asked    map[account]int
}

type account struct{ provider, credential string }

func (s ReconcileSources) NewAccounts() *Accounts {
	return &Accounts{src: s, readings: make(map[string]debrid.Observation), asked: make(map[account]int)}
}

func accountOf(d keep.Dispatch) account { return account{d.ProviderID, d.CredentialFP} }

// reading is the pass's reading of d's provider account, read on first
// need; the zero Observation (no authority) past the pass's bound. Whether
// it is d's account (credential, Keep account) is own's test. there: its item was asked
// for by its id and is there, so that no list is read for it if there was one before.
func (a *Accounts) reading(ctx context.Context, d keep.Dispatch, there bool) debrid.Observation {
	if o, ok := a.readings[d.ProviderID]; ok {
		return o
	}
	if a.src.Last != nil && there {
		if o, ok := a.src.Last(d.ProviderID, ""); ok {
			return o
		}
	} else if a.src.Last != nil {
		if now, err := a.src.Clock(ctx); err == nil && !now.Before(d.AuthorizedAt.Add(reconcileFresh)) {
			// One begun before this check was due shows its item, whose files
			// can be asked for, and decides nothing else (keep.SettleDispatch).
			if o, ok := a.src.Last(d.ProviderID, d.ID); ok {
				return o
			}
		}
	}
	if a.listed >= reconcileReadings {
		return debrid.Observation{}
	}
	o := a.src.Observe(ctx, d.ProviderID, a.src.Clock)
	a.readings[d.ProviderID] = o
	if !errors.Is(o.Err, debrid.ErrUnsupported) { // no request: not counted
		a.listed++
	}
	return o
}

// read reports whether the pass already holds a reading of d's provider.
func (a *Accounts) read(d keep.Dispatch) bool {
	_, ok := a.readings[d.ProviderID]
	return ok
}

// spend takes one request from the account's budget.
func (a *Accounts) spend(k account) bool {
	if a.asked[k] >= reconcileRequests {
		return false
	}
	a.asked[k]++
	return true
}

// Evidence reads what reconciliation settles d from: its claim, the by-id
// lookup of its recorded item or queue entry, the shared reading of its
// account when the lookup does not decide (or, already read, when the item
// is gone or failed by id), and the detail check of a finished item. A row that does not decode reads nothing (the caller
// defers it).
func (a *Accounts) Evidence(ctx context.Context, d keep.Dispatch) Evidence {
	var ev Evidence
	if d.Unreadable {
		return ev
	}
	if d.ClaimID != "" {
		ev.Claim, ev.ClaimFound, ev.ClaimErr = a.src.Claim(ctx, d.ClaimID, d.InstallID, d.ProviderID, d.CredentialFP, d.ContentKey)
		if ev.ClaimErr != nil {
			return ev
		}
	}
	// A missing observation alone says nothing about configuration.
	if !a.src.Configured(d.ProviderID, d.ProviderKind, d.CredentialFP) {
		if at, err := a.src.Clock(ctx); err == nil {
			ev.NoAccountAt = at
		}
		return ev
	}
	k := accountOf(d)
	if kind, id := recorded(d); id != "" {
		ev.Asked = true
		ev.Lookup = debrid.KeepLookup{Err: errLookupBudget}
		if a.spend(k) {
			if ev.LookupAt, ev.Lookup.Err = a.src.Clock(ctx); ev.Lookup.Err == nil {
				ev.Lookup = a.src.Lookup(ctx, d.ProviderID, d.CredentialFP, kind, id)
			}
			if ev.Lookup.Answer == debrid.KeepUnknown && !unnamed(ev.Lookup.Err) {
				// A failed lookup: the account gets no more requests this pass.
				a.asked[k] = reconcileRequests
			}
		}
	}
	f := find(d, ev)
	// A by-id answer that would close (gone, failed) also looks at the
	// reading when the pass already holds one (no request is made for it).
	if f.verdict == readNeeded || f.verdict == present && f.finished || closes(f) && a.read(d) {
		ev.Reading = a.reading(ctx, d, f.verdict == present && f.finished)
		// Whether the account is still the one read, as of now: Reduce reads
		// no live state.
		current := ev.Reading.Current != nil && ev.Reading.Current()
		ev.Reading.Current = func() bool { return current }
		f = find(d, ev)
	}
	if f.verdict == present && a.src.Content != nil {
		if ev.Content, ev.ContentErr = a.src.Content(ctx, d.ContentKey, d.ReleaseID); ev.ContentErr != nil || ev.Content.Dead {
			return ev
		}
	}
	if o := ev.Reading; f.verdict == present && f.finished && !f.stranger && own(d, o) && o.Files != nil && a.spend(k) {
		var files []debrid.KeepFile
		if ev.DetailAt, ev.DetailErr = a.src.Clock(ctx); ev.DetailErr != nil {
			return ev
		}
		files, ev.DetailErr = o.Files(ctx, d.ContentKey, f.id)
		if ev.DetailErr == nil && len(files) > 0 {
			ev.Verified = f.id
		}
	}
	return ev
}

// Pass is one reconciliation pass's reader (the runner's
// Reconcile.Evidence): one Accounts for the pass, then for each due open
// add the settlement Reduce gives from its Evidence, and the read that
// failed when that left it undecided (Evidence.Failure).
func (s ReconcileSources) Pass() func(context.Context, keep.Dispatch) (keep.Settlement, error) {
	a := s.NewAccounts()
	return func(ctx context.Context, d keep.Dispatch) (keep.Settlement, error) {
		ev := a.Evidence(ctx, d)
		in := Reduce(d, ev)
		in.CachedOnly = s.Download != nil && !s.Download()
		if in.Claim.Held && in.No == "" && d.Purpose != debrid.KeepPurposeRestore && s.Takers != nil &&
			slices.ContainsFunc(s.Takers(), func(fp string) bool { return fp != d.CredentialFP }) {
			in.No = keep.NoThere // as at the add's own answer (saidNo): another account may take it
		}
		if in.Reading.Item == keep.ItemSelect && d.ProviderKind == config.DebridRealDebrid && ev.ClaimFound && s.ResumeStop != nil {
			known := ev.Content
			known.Private = known.Private || d.Private
			in.ResumeStop = s.ResumeStop(ev.Claim, in.Reading.ItemID, d.ContentKey, known)
			in.CanResume = in.ResumeStop == ""
		}
		for _, err := range []error{ev.ClaimErr, ev.ContentErr, ev.Lookup.Err, ev.Reading.Err, ev.DetailErr} {
			if at := core.SourceRetryAt(err); at.After(in.RetryAt) {
				in.RetryAt = at
			}
		}
		if in.Reading.State != keep.ReadFailed && in.Reading.State != keep.ReadPartial {
			return in, nil
		}
		return in, ev.Failure()
	}
}

// errNoReading: the account's reading was needed and did not show it
// (failed, not named, or no longer the account read).
var errNoReading = errors.New("keep: no usable reading of the account")

// Failure is the read that failed in ev: the claims record, the by-id
// lookup (not a spent budget, not a whole answer without the item), or the
// account's reading when it was needed. Nil when every read answered.
func (ev Evidence) Failure() error {
	l := ev.Lookup
	switch {
	case ev.ClaimErr != nil:
		return ev.ClaimErr
	case ev.ContentErr != nil:
		return ev.ContentErr
	case ev.Asked && l.Answer == debrid.KeepUnknown && l.Err != nil && !unnamed(l.Err) && !errors.Is(l.Err, errLookupBudget):
		return l.Err
	case ev.DetailErr != nil:
		return ev.DetailErr
	case ev.Reading.Current == nil: // not read
		return nil
	case ev.Reading.Err != nil:
		return ev.Reading.Err
	case !ev.Reading.CanShowPresence():
		return errNoReading
	}
	return nil
}

// Evidence is what one pass found for one open dispatch.
type Evidence struct {
	// NoAccountAt is the database time of a confirmed configuration mismatch.
	NoAccountAt time.Time
	// Asked: the row records an item or queue entry and the lookup was
	// asked (or refused by the budget); LookupAt is the database time read
	// before it.
	Asked    bool
	Lookup   debrid.KeepLookup
	LookupAt time.Time
	// Reading is the pass's reading of the account; zero when not needed.
	Reading debrid.Observation
	// The add's claims record: ClaimFound false with no error when there is
	// none; an error waits.
	Claim      debrid.KeepClaim
	ClaimFound bool
	ClaimErr   error
	// Content is what the vault says of the add's content, read when its
	// item is on the account.
	Content    debrid.KeepContent
	ContentErr error
	// Verified is the finished item whose detail check passed (files read,
	// id and hash checked by the provider's detail read).
	Verified  string
	DetailErr error
	// DetailAt is the database time read before that check: when the item was
	// last seen there, however old the reading is that shows it.
	DetailAt time.Time
}

// Reduce is the settlement input for d from ev: reconciliation's own, with
// no receipt and no publication. Present by id or by hash (any coverage):
// the item, linked or not, with Reading state ReadLookup; a finished item
// only when its detail check passed (Usable), else a wait. A clean miss
// (by-id Gone with no viable row of the hash under another id in the pass's
// reading, or no such hash in a reading that walked cleanly within its
// bound): Absent, and a failed item by id under the same proviso: Failed; which
// closes this add attempt and nothing else. A reading that shows no such hash
// and cannot show a miss, though the list was answered, is ReadPartial: it waits, but not for ever. Anything
// else waits (ReadFailed), except a confirmed account change (ItemNoAccount).
func Reduce(d keep.Dispatch, ev Evidence) keep.Settlement {
	in := keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: keep.ReadFailed}}
	if ev.ClaimErr != nil || ev.ContentErr != nil || d.Unreadable {
		return in
	}
	if !ev.NoAccountAt.IsZero() {
		in.Reading = keep.Reading{State: keep.ReadLookup, At: ev.NoAccountAt, Item: keep.ItemNoAccount}
		return in
	}
	if ev.ClaimFound {
		in.Claim = claimEvidence(ev.Claim)
	}
	in.ByID = ev.Asked && ev.Reading.ProviderID == ""
	f := find(d, ev)
	if f.verdict == present && !f.stranger && ev.Content.Dead {
		// Whatever its state, the add's item can never be bound.
		f.item = keep.ItemUnusable
	} else if f.verdict == present && f.finished {
		f.item = keep.ItemUsable
		// Another add's item closes this one; the matcher reads its files.
		if !f.stranger && (ev.Verified == "" || ev.Verified != f.id) {
			if errors.Is(ev.DetailErr, debrid.ErrFilesIncomplete) {
				f.item = keep.ItemUnlisted
			} else {
				f.verdict = unknown
			}
		}
		if f.verdict == present && !f.stranger && ev.DetailAt.After(f.at) {
			f.at = ev.DetailAt
		}
	}
	in.Reading.At = f.at
	switch {
	case f.at.IsZero():
	case f.verdict == present:
		in.Reading = keep.Reading{State: keep.ReadLookup, At: f.at, Item: f.item, ItemID: f.id, QueueID: f.queue, Motion: f.motion}
		if f.tooLarge && f.item == keep.ItemFailed {
			in.No = keep.NoTooLarge // as at the add's own answer (saidNo)
		}
	case f.verdict == missing:
		in.Reading = keep.Reading{State: keep.ReadLookup, At: f.at, Item: keep.ItemAbsent, Proven: f.proven}
	case f.verdict == unseen:
		in.Reading.State = keep.ReadPartial
	}
	return in
}

type verdict uint8

const (
	unknown    verdict = iota // not an answer: wait
	present                   // the content is on the account
	missing                   // a clean miss
	readNeeded                // the by-id answer does not decide: read the account
	unseen                    // a reading that cannot show a miss does not show the content
)

type found struct {
	verdict   verdict
	at        time.Time
	item      keep.ItemState
	id, queue string
	finished  bool
	motion    keep.Motion // of an item in transfer, asked for by its id
	stranger  bool        // another add's item (keep.Dispatch.Owns)
	blocked   bool        // a row of a state Ether does not know carries the hash
	tooLarge  bool        // it failed because the account takes none so large
	// skip: a readNeeded whose recorded id now names other content; the
	// reading decides without that id's row.
	skip bool
	// proven: a miss the reading proves with the provider's own authority
	// (keep.Reading.Proven).
	proven bool
}

// recorded is the row's item (preferred) or queue entry for the by-id lookup.
func recorded(d keep.Dispatch) (debrid.ItemKind, string) {
	if d.ItemID != "" {
		return debrid.ObservedTorrent, d.ItemID
	}
	if d.QueueID != "" {
		return debrid.ObservedQueue, d.QueueID
	}
	return 0, ""
}

// closes reports a by-id answer that would close the add: gone, or failed.
func closes(f found) bool {
	return f.verdict == missing || f.verdict == present && f.ended()
}

// ended reports an item that the provider says will never be finished.
func (f found) ended() bool { return f.item == keep.ItemFailed || f.item == keep.ItemUnusable }

// find applies the evidence in its order: the by-id answer, then the hash
// in the reading. Content gone or failed by id is still there when the
// reading shows a viable row of its hash under another id (a row of unknown
// state there: wait).
func find(d keep.Dispatch, ev Evidence) found {
	if ev.Asked {
		f := byID(d, ev)
		if closes(f) && ev.Reading.ProviderID != "" {
			kind, id := recorded(d)
			if h := byHash(d, ev, kind, id); h.blocked || h.verdict == present && !h.ended() {
				return h
			}
		}
		if f.verdict != readNeeded {
			return f
		}
		if f.skip && ev.Reading.ProviderID != "" {
			kind, id := recorded(d)
			return byHash(d, ev, kind, id)
		}
	}
	if ev.Reading.ProviderID == "" {
		// Not read, or the reading did not name the account: Reduce waits.
		return found{verdict: readNeeded}
	}
	return byHash(d, ev, 0, "")
}

// sameHash is the one comparison of an info hash with the row's content
// key (case-insensitive: providers differ in case).
func sameHash(hash string, d keep.Dispatch) bool { return strings.EqualFold(hash, d.ContentKey) }

// byID: an item named with another hash says nothing of the add (the
// reading decides without that id's row), and a whole answer that does not
// name the item, or a queue without the entry (it may have become a torrent),
// decides nothing, so the reading does; a provider without a lookup is read.
// A lookup that failed (throttle, transport, budget) waits: it never falls
// through.
func byID(d keep.Dispatch, ev Evidence) found {
	kind, id := recorded(d)
	l := ev.Lookup
	switch {
	case l.Answer == debrid.KeepPresent && !l.Names(d.ContentKey):
		return found{verdict: readNeeded, skip: true}
	case l.Answer == debrid.KeepUnsupported, l.Answer == debrid.KeepUnknown && unnamed(l.Err):
		return found{verdict: readNeeded}
	case l.Answer == debrid.KeepGone && kind == debrid.ObservedTorrent:
		return found{verdict: missing, at: ev.LookupAt}
	case l.Answer != debrid.KeepPresent:
		return found{}
	}
	f := row(debrid.ObservedItem{Kind: kind, ID: id, Hash: d.ContentKey, State: l.State})
	if f.verdict == present {
		f.at = ev.LookupAt
	}
	if f.item == keep.ItemTransfer {
		f.motion = motion(l)
	}
	return f
}

// motion is how far the account says its unfinished item is.
func motion(l debrid.KeepLookup) keep.Motion {
	m := keep.Motion{State: keep.MotionUnknown}
	switch l.Phase {
	case debrid.KeepPhaseWaits:
		m.State = keep.MotionWaiting
	case debrid.KeepPhaseTransfer:
		m.State = keep.MotionTransferring
	}
	if l.Progress >= 0 {
		m.Told, m.Progress = true, int64(l.Progress*1e6)
	}
	return m
}

// row is a present item as the settlement names it; a state Ether does not
// know is not an answer.
func row(r debrid.ObservedItem) found {
	f := found{verdict: present}
	switch r.State {
	case debrid.ObservedFailed:
		f.item = keep.ItemFailed
	case debrid.ObservedTooLarge:
		f.item, f.tooLarge = keep.ItemFailed, true
	case debrid.ObservedTransfer:
		f.item = keep.ItemTransfer
	case debrid.ObservedAwaitSelection:
		f.item = keep.ItemSelect
	case debrid.ObservedFinished:
		f.finished = true
	default:
		return found{}
	}
	if r.Kind == debrid.ObservedQueue {
		if !f.ended() {
			f.item, f.finished = keep.ItemTransfer, false
		}
		f.queue = r.ID
	} else {
		f.id = r.ID
	}
	return f
}

// own reports whether o is a usable reading of d's own account.
func own(d keep.Dispatch, o debrid.Observation) bool {
	return o.CanShowPresence() && o.ProviderID == d.ProviderID && o.Kind == d.ProviderKind && o.AccountFP == d.AccountFP && o.CredentialFP == d.CredentialFP
}

// byHash finds the add in the account's reading. Its own item (the row or
// its claim names it, keep.Dispatch.Owns) comes first: finished, on its way,
// failed. Another add's item says something only when it is finished or in
// transfer, and more than an own failed one; one that waits for its
// selection, or failed, is as if it were not there. So is an own failed one
// in a reading that is not whole: such a one can show that an item is there,
// and not that it has come to an end. A row of a state Ether
// does not know blocks its hash. No row: a miss only after a clean walk of
// the full listing. The row of the recorded item or entry answered by id
// (skipKind, skipID), if any, does not count.
func byHash(d keep.Dispatch, ev Evidence, skipKind debrid.ItemKind, skipID string) found {
	o := ev.Reading
	var claim keep.Claim
	if ev.ClaimFound {
		claim = claimEvidence(ev.Claim)
	}
	if !own(d, o) {
		return found{at: o.At}
	}
	// The entry the add was given, once it is no longer queued under it:
	// the torrent of the content is what became of it.
	entry := cmp.Or(d.QueueID, claim.QueueID)
	if d.ItemID != "" || skipKind == debrid.ObservedQueue && skipID == entry || entry != "" && !d.Owns(claim, "", entry) ||
		slices.ContainsFunc(o.Rows, func(r debrid.ObservedItem) bool { return r.Kind == debrid.ObservedQueue && r.ID == entry }) {
		entry = ""
	}
	whole := o.Coverage == debrid.CoverageComplete && o.Err == nil
	best, rank := found{}, 0
	for _, r := range o.Rows {
		if !sameHash(r.Hash, d) || skipID != "" && r.Kind == skipKind && r.ID == skipID {
			continue
		}
		f := row(r)
		if f.verdict != present {
			return found{at: o.At, blocked: true}
		}
		if f.queue == "" {
			f.queue = entry
		}
		f.stranger = !d.Owns(claim, f.id, f.queue)
		var n int
		switch {
		case f.stranger && (f.ended() || f.item == keep.ItemSelect), f.ended() && !whole:
			continue
		case f.ended():
			n = 6
		case f.finished:
			n = 0
		case f.id != "":
			n = 1
		default:
			n = 2
		}
		if f.stranger {
			n += 3
		}
		if best.verdict == unknown || n < rank {
			best, rank = f, n
		}
	}
	best.at = o.At
	if best.verdict == present {
		return best
	}
	// A bounded prefix has no reliable time horizon for this dispatch: only
	// a complete, clean walk shows a miss, and only the provider's own
	// absence authority proves it. A row of a state Ether does not know
	// decides its own hash alone, above.
	if whole {
		return found{verdict: missing, at: o.At, proven: o.CanProveAbsence()}
	}
	if !o.ListAnswered() {
		return found{at: o.At}
	}
	return found{verdict: unseen, at: o.At}
}

func claimEvidence(c debrid.KeepClaim) keep.Claim {
	return keep.Claim{State: keep.ClaimState(c.State), Origin: keep.ClaimOrigin(c.Origin), Proof: keep.ClaimProof(c.Proof),
		KeepLane: c.Lane == "keep-add" || c.Lane == "kept-put-back", ClaimID: c.ClaimID, InstallID: c.InstallID, ItemID: c.ItemID, QueueID: c.QueueID, Held: c.Held}
}

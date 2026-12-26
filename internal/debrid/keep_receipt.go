package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Keep add receipts and the mutation boundary.
//
// AcquireForKeep reports what it did on every path (KeepReceipt): whether
// an add request left, how the acquisition ended, the item it made or
// used and the file the adapter returned. Nothing in production calls it
// yet.
//
// The boundary: one admitted Keep add (one ticket) sends at most one add
// request, for its own account and hash only, and selects files only on
// the item that add created. Once admitted, the ticket decides the lane:
// the ticketed context is Keep work for the life of the ticket (it carries
// no explicit-Play mark and no inherited add permission, keepOwnLane). A request for another account or
// hash is refused, never waved through. The rules are checked where every
// provider mutation leaves (lastCheck in call(), and the plugin wrapper),
// after pacing. The caller's Authorize runs once, after the checks and
// before the add's sent claim is written; AuthorizeSelect runs before each
// selection request. The last database work (the cluster read, the sent
// claim) and both callbacks come before the final checks (finalCheck),
// which read memory only; an add commits when the hash lock marks it
// dispatched (beginDispatch). A refusal sends nothing.

// KeepOutcome is how a Keep add ended.
type KeepOutcome string

const (
	// KeepUnsent: no add request left. An item the request looked at,
	// if any, was on the account before.
	KeepUnsent KeepOutcome = "unsent"
	// KeepReused: no add request left; an item already on the account is
	// ready and the adapter returned its file.
	KeepReused KeepOutcome = "reused"
	// KeepRejected: the add left and the provider answered that it made
	// nothing.
	KeepRejected KeepOutcome = "rejected"
	// KeepUncertain: the add left and its outcome was not settled (no
	// answer, an answer that could not be read, or a stop before any item
	// was known), or the acquisition ended on an item it names by no id or
	// by a link, whether or not an add left. The error is then the
	// adapter's own (nil where the adapter succeeded).
	KeepUncertain KeepOutcome = "uncertain"
	// KeepInterrupted: the add left, the item is known, and this side
	// stopped following it (a dispatch guard or the lane refused a later
	// request, the caller stopped waiting, a Play took the hash over). The
	// provider said nothing against the item.
	KeepInterrupted KeepOutcome = "interrupted"
	// KeepPending: an item (or a provider queue entry) holds the release
	// and is not ready yet.
	KeepPending KeepOutcome = "pending"
	// KeepReady: the add left, the item is ready and the adapter returned
	// its file.
	KeepReady KeepOutcome = "ready"
	// KeepFailed: the add left, the item is known, and the provider gave a
	// definite failure for it (dead, failed, wrong content, a refused
	// file). The item may still be on the account.
	KeepFailed KeepOutcome = "failed"
)

// KeepDispatch describes the add request about to leave, for Authorize:
// the admitted account, hash and purpose, and the operation's own claim
// and cached-only mode.
type KeepDispatch struct {
	ProviderID   string
	CredentialFP string // the account's credential fingerprint (KeepReceipt.CredentialFP)
	ClaimID      string // the claims record row of this request; "" without one
	InfoHash     string
	Purpose      string
	CachedOnly   bool // the request adds only what the provider holds cached
	Private      bool // the request was built for private content
}

// KeepSelection describes the selection request about to leave, for
// AuthorizeSelect: the item and the exact file ids it selects.
type KeepSelection struct {
	ProviderID   string
	CredentialFP string
	InfoHash     string
	ItemID       string
	FileIDs      []string
}

// KeepReceiptFile is the file the adapter returned: its path normalized
// as Keep's inventory normalizes paths ("" when that reads as a link or is
// the payload's own link), and its size.
type KeepReceiptFile struct {
	Path string
	Size int64
}

// KeepReceipt is what one Keep add did. It carries no payload.
type KeepReceipt struct {
	// Sent: an add request passed the dispatch guard and was handed to
	// the HTTP client. It does not confirm the provider received it.
	Sent    bool
	Outcome KeepOutcome
	// ProviderID and Kind name the configured account; CredentialFP is the
	// account's credential fingerprint (the claims record's account_fp),
	// not Keep's user fingerprint. The two are never equal by assumption.
	ProviderID, Kind, CredentialFP string
	InfoHash                       string
	// Purpose is the add's purpose, as the request gave it.
	Purpose string
	// ClaimID is the claims record row of the add request that left; ""
	// when none left.
	ClaimID string
	// ItemKind is "torrent" or "queued" (a TorBox queue entry, QueueID).
	// ItemID and QueueID are the ids the adapter used, in different
	// namespaces and never mixed.
	ItemKind, ItemID, QueueID string
	// Origin and Proof are the add answer's provenance on its claim
	// ("created", "reconciled", "reused", "unknown"); empty when no add
	// left.
	Origin, Proof string
	// Chosen is the file the adapter returned in its payload; zero when
	// the acquisition returned none.
	Chosen        KeepReceiptFile
	SelectionStop string // a definite stop on the item still awaiting selection
	// ItemFailed, with KeepFailed: the provider itself says that the item
	// failed. Another account may get the torrent done. False when the content
	// is of no use anywhere, or too large.
	ItemFailed bool
	// StopUntil, with a SelectionStop, is when that refusal ends (KeepStopUntil).
	StopUntil time.Time
}

var (
	// ErrKeepInvalid is a Keep add request that cannot be admitted as
	// asked (no authorization, a hash that is not a v1 info hash, an
	// explicit Play context). Nothing was sent.
	ErrKeepInvalid = errors.New("debrid: invalid Keep add")
	// ErrKeepDenied is a mutation the boundary refused: the caller's
	// Authorize or AuthorizeSelect said no (or panicked), a second add of
	// one ticket, a request for another account or hash, a selection on an
	// item the add did not create, or the Service closing. That request was
	// not sent. AcquireForKeep's error carries it with its cause.
	ErrKeepDenied = errors.New("debrid: Keep mutation not authorized")

	errKeepSecondAdd   = errors.New("debrid: this Keep add already sent its add")
	errKeepSelectOwner = errors.New("debrid: Keep selects files only on the item its add created")
	errKeepSelectCap   = errors.New("debrid: this Keep add already sent its selections")
	errKeepOtherOp     = errors.New("debrid: the request is not the admitted Keep add's (another account or hash)")
	errKeepUnbound     = errors.New("debrid: a Keep ticket that names no account or hash")
	errKeepNoClaim     = errors.New("debrid: a Keep add without its cluster add claim")
	errKeepUnadmitted  = fmt.Errorf("debrid: a Keep add that was not admitted: %w", core.ErrNotAvailable)
)

// keepSelectCap is the most selection requests one Keep add may send on
// its created item: the pack, then the chosen file alone after a denied
// pack (realdebrid.go).
const keepSelectCap = 2

// Add slot states of a ticket (keepTicket.slot).
const (
	keepSlotFree  = iota
	keepSlotHeld  // a request holds it, before its Authorize
	keepSlotSpent // Authorize was called: the ticket's one add is used
)

// deny records why the boundary refused a mutation (the first cause) and
// returns ErrKeepDenied. The cause stays on the ticket: the error that
// travels back through the adapters and the answer cache wraps none of
// their sentinels (a caller's cause might).
func (t *keepTicket) deny(cause error) error {
	t.mu.Lock()
	if t.denied == nil {
		t.denied = cause
	}
	t.mu.Unlock()
	return ErrKeepDenied
}

// keepCallbackCtx is ctx as a caller's callback (Recheck, Authorize,
// AuthorizeSelect) receives it: without the ticket, so nothing the
// callback starts with it is the admitted add's own operation.
func keepCallbackCtx(ctx context.Context) context.Context {
	return context.WithValue(ctx, keepTicketKey{}, (*keepTicket)(nil))
}

// admittedHere checks that ctx is still the admitted add's own operation:
// made by newKeepTicket for an account and a hash, and on that account and
// hash (and cached-only mode) as the operation's own hash lock, claim and
// cluster guard name them.
func (t *keepTicket) admittedHere(ctx context.Context) error {
	if t.providerID == "" || t.hash == "" {
		return errKeepUnbound
	}
	if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil && (o.p != t.pacer || o.hash != t.hash) {
		return errKeepOtherOp
	}
	if a := claimFrom(ctx); a != nil && a.scope != nil {
		s := a.scope
		if s.providerID != t.providerID || s.accountFP != t.credentialFP || s.hash != t.hash || t.cachedOnly && !s.cachedOnly {
			return errKeepOtherOp
		}
	}
	if g := clusterGuard(ctx); g != nil && (g.provider != t.providerID || g.hash != t.hash) {
		return errKeepOtherOp
	}
	return nil
}

// claimAdd takes the ticket's one add slot for this request, atomically:
// of two requests holding one ticket, one proceeds. A request refused
// before Authorize gives the slot back (releaseAdd).
func (t *keepTicket) claimAdd(ctx context.Context) error {
	if err := t.admittedHere(ctx); err != nil {
		return t.deny(err)
	}
	t.mu.Lock()
	if t.slot != keepSlotFree {
		t.mu.Unlock()
		return t.deny(errKeepSecondAdd)
	}
	t.slot = keepSlotHeld
	t.mu.Unlock()
	return nil
}

func (t *keepTicket) releaseAdd() {
	t.mu.Lock()
	if t.slot == keepSlotHeld {
		t.slot = keepSlotFree
	}
	t.mu.Unlock()
}

// localChecks are the checks before a callback, and a selection's checks
// after it: the cluster claim is still this node's and what the records say
// of the content (reads, so first), then finalCheck.
func (t *keepTicket) localChecks(ctx context.Context) error {
	if g := clusterGuard(ctx); g != nil && strings.HasPrefix(g.token, "keep/") && !g.current(ctx) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return core.ErrBudgetExhausted
	}
	if err := t.readContent(ctx); err != nil {
		return err
	}
	return t.finalCheck(ctx)
}

// trialRemoved reports a cached-only add whose item, when it is not
// cached, is removed again as things are now.
func (t *keepTicket) trialRemoved() bool { return t.cachedOnly && t.removes != nil && t.removes() }

// readContent reads what the caller's records say of the content now, for
// the finalCheck that follows.
func (t *keepTicket) readContent(ctx context.Context) error {
	if t.content == nil {
		return nil
	}
	c, err := t.content(ctx)
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.known = c
	t.mu.Unlock()
	return nil
}

// finalCheck is the mutation's last check, after its last database work
// and its callbacks: the caller still waits, the Service is not closing,
// the request may still leave (keepMayLeave), no Play waits on the account
// and the hash lock is still this add's. It reads memory only (the Play
// check takes the account's locks, so the switch is read after it). An add
// then commits at beginDispatch, which may still refuse a Play's takeover;
// a Close after finalCheck does not stop the request.
func (t *keepTicket) finalCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := t.closed(); err != nil {
		return err
	}
	waiting := t.waiting != nil && t.waiting()
	if err := t.allowed(); err != nil {
		return err
	}
	if waiting {
		return errKeepPlayWaiting
	}
	if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil && !o.holds() {
		return core.ErrBudgetExhausted
	}
	return ctx.Err()
}

// keepMayLeave is the one rule for a request that can start a download: an
// add, a file selection (the chosen file alone too) and a resumed
// selection. The account's class takes Keep adds (adds), no record says
// the content of hash is dead, it is not private (what known says, or any
// source this process saw it from), and the server allows the download
// (download: why it does not). bare: an add built for private content, a
// bare hash that adds only what is cached; it alone may leave for private
// content.
func keepMayLeave(adds bool, hash string, known KeepContent, bare bool, download error) error {
	switch {
	case !adds:
		return ErrKeepAddsOff
	case known.Dead:
		return errKeepDead
	case !bare && (known.Private || core.PrivateHashSeen(hash)):
		return errKeepPrivate
	}
	return download
}

// allowed asks keepMayLeave for the request about to leave, with the values
// of this moment. Where an add starts a download, by itself or by the file
// selection it needs (keepPolicy.starts), it is asked for that too: one that
// the rule would refuse could only leave an item on the account.
func (t *keepTicket) allowed() error {
	t.mu.Lock()
	adding, known := !t.sent && t.resumeItem == "", t.known
	t.mu.Unlock()
	known.Private = known.Private || t.private
	ask := func(add bool) error {
		return keepMayLeave(t.sw.enabled(t.class), t.hash, known, add && t.private, t.downloadOff(add))
	}
	if !adding {
		return ask(false)
	}
	if err := ask(true); err != nil || !keepPolicies[t.class].starts {
		return err
	}
	err := ask(false)
	if t.private && errors.Is(err, errKeepPrivate) {
		return errKeepPrivateSelect
	}
	return err
}

// downloadOff is why the server does not allow the download a request can
// start, nil when it does. A cached-only add needs no permission as such. What
// it starts where the content is not cached after all does: with downloads off
// it leaves only while such an item is removed again, which it is only if it can
// be told for the add's own (unproven).
func (t *keepTicket) downloadOff(add bool) error {
	switch on := t.allow != nil && t.allow() || t.allow == nil && !t.cachedOnly; {
	case on, add && t.cachedOnly:
		return nil
	case !t.cachedOnly:
		return errKeepDownloadOff
	case !t.trialRemoved():
		return errKeepTrialStays
	}
	t.mu.Lock()
	unproven := t.unproven
	t.mu.Unlock()
	if unproven == nil {
		return nil
	}
	return unproven()
}

// keepUnprovenBy has a Keep add ask unproven from here on, up to its last
// check, whether the item it makes could be told from one already there.
func keepUnprovenBy(ctx context.Context, unproven func() error) {
	if t := keepTicketOf(ctx); t != nil {
		t.mu.Lock()
		t.unproven = unproven
		t.mu.Unlock()
	}
}

// authorizeAdd runs the caller's Authorize, once per ticket: it is spent
// even when it refuses. A panic is a refusal. The caller's context is
// checked again after it.
func (t *keepTicket) authorizeAdd(ctx context.Context, d KeepDispatch) error {
	t.mu.Lock()
	if t.slot != keepSlotHeld {
		t.mu.Unlock()
		return t.deny(errKeepSecondAdd)
	}
	t.slot = keepSlotSpent
	authorize := t.authorize
	t.mu.Unlock()
	if authorize == nil {
		return t.deny(ErrKeepInvalid)
	}
	err := callGuarded(func() error { return authorize(keepCallbackCtx(ctx), d) })
	if cerr := ctx.Err(); cerr != nil {
		return cerr // the caller stopped waiting: a cancel, as before the request
	}
	if err != nil {
		return t.deny(err)
	}
	return t.closed()
}

// closed refuses a mutation once the Service is closing (checked after
// each callback, which may have waited across Close).
func (t *keepTicket) closed() error {
	if t.closing != nil && t.closing() {
		return t.deny(errKeepClosed)
	}
	return nil
}

// callGuarded runs a caller's callback; a panic becomes its error.
func callGuarded(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("debrid: Keep callback panicked: %v", r)
		}
	}()
	return fn()
}

// dispatch describes the add request in ctx for Authorize.
func (t *keepTicket) dispatch(ctx context.Context) KeepDispatch {
	d := KeepDispatch{ProviderID: t.providerID, CredentialFP: t.credentialFP, InfoHash: t.hash, Purpose: t.purpose, CachedOnly: t.cachedOnly, Private: t.private}
	if a := claimFrom(ctx); a != nil {
		d.ClaimID = a.id
		if a.scope != nil {
			d.CachedOnly = a.scope.cachedOnly
		}
	}
	return d
}

// guardSelect is a selection request's last check for a Keep add: only on
// the admitted add's account and hash, only on the item this add's own
// answer created, at most keepSelectCap times, each after the caller's
// AuthorizeSelect, then the cluster read and finalCheck (localChecks)
// after it. A Play (no ticket) passes.
func guardSelect(ctx context.Context, r apiRequest) error {
	t := keepTicketOf(ctx)
	if t == nil {
		return nil
	}
	if err := t.admittedHere(ctx); err != nil {
		return t.deny(err)
	}
	id, err := url.PathUnescape(strings.TrimPrefix(r.path, "/torrents/selectFiles/"))
	if err != nil || id == "" {
		return t.deny(errKeepSelectOwner)
	}
	if !t.ownsItem(id) {
		return t.deny(errKeepSelectOwner)
	}
	if err := t.localChecks(ctx); err != nil {
		return keepSelectRefusal(ctx, t, err)
	}
	t.mu.Lock()
	n, authorize := t.selects, t.authorizeSelect
	if n < keepSelectCap {
		t.selects++
	}
	t.mu.Unlock()
	switch {
	case n >= keepSelectCap:
		return t.deny(errKeepSelectCap)
	case authorize == nil:
		return t.deny(ErrKeepInvalid)
	}
	sel := KeepSelection{ProviderID: t.providerID, CredentialFP: t.credentialFP, InfoHash: t.hash, ItemID: id}
	if ids := r.form.Get("files"); ids != "" {
		sel.FileIDs = strings.Split(ids, ",")
	}
	err = callGuarded(func() error { return authorize(keepCallbackCtx(ctx), sel) })
	if cerr := ctx.Err(); cerr != nil {
		return cerr // a cancel, as at the selection request itself
	}
	if err != nil {
		return t.deny(err)
	}
	if err := t.localChecks(ctx); err != nil {
		return keepSelectRefusal(ctx, t, err)
	}
	return nil
}

// ownsItem reports that the ticket may select on item id: the one its own
// add created, or the one ResumeKeepSelection proved.
func (t *keepTicket) ownsItem(id string) bool {
	t.mu.Lock()
	var add *claimAttempt
	if n := len(t.adds); n > 0 {
		add = t.adds[n-1] // the ticket's one add
	}
	t.mu.Unlock()
	return id == t.resumeItem || createdBy(add, id)
}

// errKeepLeftover: the listed item waits for a selection a Keep add may not
// make, because another add made it. The acquisition adds anew. The item is
// not gone: nothing remembered about it changes.
var errKeepLeftover = errors.New("debrid: the listed item waits for a file selection of another add")

// errKeepHeld: the provider answered a Keep add that it has the torrent
// already, and added nothing.
var errKeepHeld = errors.New("debrid: the account already has this torrent")

// KeepHeld reports that the account already has the torrent of a Keep add
// under an item the add does not own, and that nothing was added for it.
func KeepHeld(err error) bool { return errors.Is(err, errKeepHeld) }

// keepUnnamed ends a Keep add whose request got no answer, or an answer
// that names no item (cause; nil for a success without an id). An item is
// the add's own only by the id the provider gave it, or by its claim, so
// whatever else has its hash on the account is not looked up and never
// recorded for it. "Already there" is an answer: nothing was added.
// Otherwise the add stays unconfirmed. nil for a Play.
func keepUnnamed(ctx context.Context, cause error) error {
	t := keepTicketOf(ctx)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	sent := t.sent
	t.mu.Unlock()
	switch {
	case !sent && cause != nil:
		return cause
	case !errors.Is(cause, errDuplicateTorrent):
		return errRDAddUnconfirmed
	}
	if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil {
		o.noItem = true
	}
	keepNoteNoItem(ctx)
	return errKeepHeld
}

// keepLeftover reports that item id, found on the account, waits for a
// selection the Keep add in ctx may not make and that no add was sent yet.
// A Play selects on any waiting item.
func keepLeftover(ctx context.Context, id string) bool {
	t := keepTicketOf(ctx)
	if t == nil {
		return false
	}
	t.mu.Lock()
	sent := t.sent
	t.mu.Unlock()
	return !sent && !t.ownsItem(id)
}

// keepSelectRefusal is a selection's refusal at a local check: a cancel
// stays a cancel (the adapter settles it as a cancel at the request); any
// other cause is the boundary's.
func keepSelectRefusal(ctx context.Context, t *keepTicket, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if errors.Is(err, ErrKeepDenied) {
		return err
	}
	for _, rule := range []error{ErrKeepAddsOff, errKeepDownloadOff, errKeepDead, errKeepTrialStays} {
		if errors.Is(err, rule) {
			return errors.Join(t.deny(err), err)
		}
	}
	return t.deny(err)
}

// createdBy reports that a's answer named id as an item the add created.
func createdBy(a *claimAttempt, id string) bool {
	if a == nil || id == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.itemID == id && a.itemKind == itemTorrent && a.origin == originCreated
}

// keepNoteResult ends one acquisition attempt of the admitted Keep add in
// ctx (acquireUnderHash): it records the attempt's innermost result, before
// a takeover or a later step (the link, the answer cache) converts or
// drops it, with the adds the attempt sent. A re-add is a new attempt.
func keepNoteResult(ctx context.Context, got *Acquired, err error) {
	t := keepTicketOf(ctx)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.result = keepResult{err: err, from: t.mark, to: len(t.adds)}
	t.mark = len(t.adds)
	if got != nil {
		t.result.itemID = got.TorrentID
	}
	if id := pendingTorrent(err); id != "" {
		t.result.itemID = id
	}
	if q, ok := pendingQueue(err); ok {
		t.result.queueID = q.queuedID
	}
}

// A denied file at the later link request is a different answer.
func keepSelectionStopped(ctx context.Context, id string, err error) {
	if t := keepTicketOf(ctx); t != nil {
		if errors.Is(err, errBackgroundUndecided) && !t.sw.enabled(t.class) {
			err = ErrKeepAddsOff
		}
		t.mu.Lock()
		if errors.Is(err, ErrKeepDenied) {
			err = t.denied
		}
		t.stoppedItem, t.selectionStop = id, KeepSelectionStop(err, t.selects > 0 && t.denied == nil)
		if t.stopUntil = KeepStopUntil(err, t.pacer.now()); !t.stopUntil.IsZero() && !t.blockedUntil.IsZero() {
			t.stopUntil = t.blockedUntil
		}
		t.mu.Unlock()
	}
}

// keepNoteBlocked records when the remembered block of the file the add
// chose ends.
func keepNoteBlocked(ctx context.Context, until time.Time) {
	if t := keepTicketOf(ctx); t != nil {
		t.mu.Lock()
		t.blockedUntil = until
		t.mu.Unlock()
	}
}

// keepNoteNoItem records that the provider answered the add and its answer
// proves it made nothing (keepAddRejected's classification).
func keepNoteNoItem(ctx context.Context) {
	if t := keepTicketOf(ctx); t != nil {
		t.mu.Lock()
		t.noItem = true
		t.mu.Unlock()
	}
}

// keepLinkLike reports v, an id or a path, as one the receipt does not
// carry. It is judged in every form it can be carried in, trimmed as given
// and trimmed again after Keep's inventory normalizes it as a path: in
// either it reads as a link (an absolute or scheme-relative URL), or it is
// the payload's own link or URL, normalized the same way.
func keepLinkLike(v string, p Payload) bool {
	norm := func(s string) string { return strings.TrimSpace(keepPath(strings.TrimSpace(s))) }
	for _, f := range []string{strings.TrimSpace(v), norm(v)} {
		if strings.Contains(f, "://") || strings.HasPrefix(f, "//") {
			return true
		}
	}
	for _, l := range []string{p.Link, p.URL} {
		if l := norm(l); l != "" && norm(v) == l {
			return true
		}
	}
	return false
}

// keepResult is one acquisition attempt's innermost result: the item or
// the queue entry, the error as the provider returned it and the adds the
// attempt sent (the ticket's adds[from:to]).
type keepResult struct {
	itemID, queueID string
	err             error
	from, to        int
}

// keepAddAnswer is an add's claim and answer, read under its lock.
type keepAddAnswer struct {
	claimID, origin, proof string
	acked, removed         bool
	kind, itemID, altID    string
}

func keepAnswerOf(a *claimAttempt) keepAddAnswer {
	a.mu.Lock()
	defer a.mu.Unlock()
	return keepAddAnswer{claimID: a.id, origin: a.origin, proof: a.proof, acked: a.state == claimAcked, removed: a.removedOK,
		kind: a.itemKind, itemID: a.itemID, altID: a.altID}
}

// receipt builds the add's receipt from the ticket and how the acquisition
// ended. err is the final error; stopped reports that the caller's context
// ended.
//
// The receipt reports the item the last attempt ended on: its id from the
// attempt's result, else from the last add the attempt sent that the
// provider answered. Its claim is the claim of the add whose answer named
// that item; with no item named, the last add's. Chosen is the file of the
// payload the adapter returned. Every id and the path pass keepLinkLike
// here.
func (t *keepTicket) receipt(r KeepReceipt, p Payload, err error, stopped bool) KeepReceipt {
	t.mu.Lock()
	adds, res, noItem := slices.Clone(t.adds), t.result, t.noItem
	r.Sent, r.Purpose = t.sent, t.purpose
	stoppedItem, stop, stopUntil := t.stoppedItem, t.selectionStop, t.stopUntil
	t.mu.Unlock()
	answers := make([]keepAddAnswer, len(adds))
	for i, a := range adds {
		answers[i] = keepAnswerOf(a)
	}
	attempt := answers[res.from:res.to]
	r.ItemID, r.QueueID = res.itemID, res.queueID
	for i := len(attempt) - 1; i >= 0 && r.ItemID == "" && r.QueueID == ""; i-- {
		switch a := attempt[i]; {
		case !a.acked:
		case a.kind == itemQueued:
			r.QueueID = a.altID
		default:
			r.ItemID = a.itemID
		}
	}
	if err == nil {
		r.ItemID = p.TorrentID
		if r.Chosen = (KeepReceiptFile{Path: keepPath(p.Path), Size: p.Size}); keepLinkLike(p.Path, p) {
			r.Chosen.Path = ""
		}
	}
	unsafeID := keepLinkLike(r.ItemID, p) || keepLinkLike(r.QueueID, p)
	// The claim of the add whose answer named the reported item; with none
	// named, the last add's.
	claim := -1
	for i := len(answers) - 1; i >= 0; i-- {
		a := answers[i]
		if a.acked && (a.kind == itemQueued && a.altID != "" && a.altID == r.QueueID || a.kind != itemQueued && a.itemID != "" && a.itemID == r.ItemID) {
			claim = i
			break
		}
	}
	if claim < 0 && r.ItemID == "" && r.QueueID == "" && len(answers) > 0 {
		claim = len(answers) - 1
	}
	removed := false
	if claim >= 0 {
		a := answers[claim]
		r.ClaimID, r.Origin, r.Proof, removed = a.claimID, a.origin, a.proof, a.removed
	}
	switch {
	case r.ItemID != "":
		r.ItemKind = itemTorrent
	case r.QueueID != "":
		r.ItemKind = itemQueued
	}
	// Pending only as the add answers the caller: an answer turned into
	// another (a private torrent that can never download, a Play that took
	// the hash over) is not pending.
	// An item that has finished is pending too while its files are not
	// known: its id is recorded, and it is read again.
	_, queued := pendingQueue(err)
	unlisted := errors.Is(err, ErrFilesIncomplete)
	pendingNow := pendingTorrent(err) != "" || queued || r.ItemID != "" && stop == "" && unlisted
	known := r.ItemID != "" || r.QueueID != ""
	switch {
	case err == nil && r.Sent:
		r.Outcome = KeepReady
	case err == nil:
		r.Outcome = KeepReused
	case pendingNow && !keepStoppedHere(err, stopped):
		r.Outcome = KeepPending
	case !r.Sent:
		r.Outcome = KeepUnsent
	case noItem:
		r.Outcome = KeepRejected
	case known && errors.Is(err, errKeepDead):
		r.Outcome = KeepFailed // it can never be bound
	case known && keepStoppedHere(err, stopped):
		r.Outcome = KeepInterrupted
	case r.QueueID != "" && r.ItemID == "" && !removed && keepQueuedUncached(err):
		// A queue entry this add made starts on its own: it is followed
		// until it binds or is gone, never settled as nothing made.
		r.Outcome = KeepPending
	case known && (keepDefinite(err) || stop != "" && unlisted):
		r.Outcome = KeepFailed
		r.ItemFailed = errors.Is(err, errKeepItemFailed) && !refusal(err)
	default:
		r.Outcome = KeepUncertain
	}
	if err != nil && r.Sent && !unsafeID && r.ItemID != "" && r.ItemID == stoppedItem && r.Origin == originCreated && r.Proof == proofStrong {
		r.SelectionStop, r.StopUntil = stop, stopUntil
	}
	// The ids are the ones the adapter used. One that reads as a link is
	// not carried: an unsent or rejected outcome stays, any other is open.
	// An outcome that names an item (ready, reused, pending) with no id
	// left is open.
	if unsafeID {
		r.ItemID, r.QueueID, r.ItemKind = "", "", ""
		if r.Outcome != KeepUnsent && r.Outcome != KeepRejected {
			r.Outcome = KeepUncertain
		}
	}
	if (r.Outcome == KeepReady || r.Outcome == KeepReused) && r.ItemID == "" ||
		r.Outcome == KeepPending && r.ItemID == "" && r.QueueID == "" {
		r.Outcome = KeepUncertain
	}
	return r
}

// keepQueuedUncached reports a definite answer that only says the content
// is not cached (core.ErrNotCached, which ErrPrivateUncached wraps): the
// queue entry it left can still become the content. A refusal, which also
// reads as not cached, is a failure even with an entry, as are a block, an
// item gone or failed, and unusable content, none of which reads as not
// cached.
func keepQueuedUncached(err error) bool {
	return keepDefinite(err) && errors.Is(err, core.ErrNotCached) && !keepRefused(err)
}

// keepStoppedHere reports an acquisition this side stopped: a dispatch
// guard or the lane refused a request, the caller stopped waiting, or a
// Play took the hash over.
func keepStoppedHere(err error, stopped bool) bool {
	return errors.Is(err, ErrKeepDenied) || errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, errBackgroundUndecided) ||
		stopped && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// keepDefinite reports err as a definite failure of a known item: the
// provider answered about it. An interrupted, unanswered, unreadable or
// throttled request is not.
func keepDefinite(err error) bool {
	for _, open := range []error{context.Canceled, context.DeadlineExceeded, core.ErrBudgetExhausted, ErrTransport,
		ErrRateLimited, ErrTransient, errKeepUnconfirmed, errRDAddUnconfirmed, core.ErrSourceUnavailable, ErrKeepDenied} {
		if errors.Is(err, open) {
			return false
		}
	}
	for _, definite := range []error{core.ErrNotCached, core.ErrPrivateUncached, ErrGone, ErrBlocked, ErrTooLarge, errNoVideo,
		core.ErrWrongContent, core.ErrReleaseRejected, errKeepItemFailed} {
		if errors.Is(err, definite) {
			return true
		}
	}
	return false
}

// isInfoHashV1 reports a lowercase 40-character hex BitTorrent v1 info hash.
func isInfoHashV1(hash string) bool {
	if len(hash) != 40 {
		return false
	}
	for _, c := range hash {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// keepInvalid is ErrKeepInvalid with its reason.
func keepInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrKeepInvalid, fmt.Sprintf(format, args...))
}

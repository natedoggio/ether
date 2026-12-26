package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// Keep add admission.
//
// AcquireForKeep is the one way a Keep add reaches a provider account: a
// title kept at keep time (keep-new) and a kept item put back after it was
// lost (restore). Only the provider kinds ActivateKeep switches on for adds add.
//
// The rules it holds:
//   - A Keep refusal is Keep's alone. It never pauses Play's adds on the
//     account, never marks a release for Play and never moves Play's
//     Real-Debrid refusal ladder; Keep keeps its own marks and its own
//     waits (keepRefusals).
//   - A Keep refusal is classified where the provider answered, before
//     any conversion on the way back (keepNoteAnswer), and a Keep add's
//     failure never counts toward Play's provider health; only a real
//     success may reset it.
//   - A Keep add waits while anyone plays on the account: it makes no
//     request while a Play waits there.
//   - The add gate itself refuses a Keep add that did not come through
//     here, or whose provider class is switched off.
//   - A Keep caller may re-check its job once, at the first gate, before
//     any add request; a refusal there sends nothing.
//   - The checks (the class still on, no Play waiting, the hash and the
//     claim still this add's) run before the caller's Authorize, and the
//     memory-only part again after the sent claim is written, right before
//     the add request leaves, on every kind (guardDispatch). The add then
//     commits when the hash lock marks it dispatched (beginDispatch, which
//     refuses a Play that took the hash meanwhile); a Close after the last
//     check does not stop it.

// Keep add purposes.
const (
	KeepPurposeNew     = "keep-new"
	KeepPurposeRestore = "restore"
)

// keepSendCap is the most adds one Keep job may send, backup copies
// included.
const keepSendCap = 50

var (
	// ErrKeepAddsOff is a Keep add on a provider class whose Keep adds are
	// switched off. Nothing was sent.
	ErrKeepAddsOff = fmt.Errorf("debrid: Keep adds are off for this provider: %w", core.ErrNotAvailable)
	// ErrKeepSendCap is a Keep job that already sent keepSendCap adds.
	ErrKeepSendCap = fmt.Errorf("debrid: this Keep job sent its %d adds: %w", keepSendCap, core.ErrNotAvailable)
	// ErrKeepBackupRefused is a backup copy the backup rule does not allow.
	ErrKeepBackupRefused = fmt.Errorf("debrid: a backup copy is not allowed here: %w", core.ErrNotAvailable)
	// ErrKeepVetoed is a Keep add its job withdrew (its Recheck said no)
	// before any add request. Nothing was sent.
	ErrKeepVetoed = errors.New("debrid: Keep add withdrawn before sending")
	// errKeepClosed is a Keep add refused because the Service is closing:
	// at entry, or at a check before the request leaves.
	errKeepClosed = fmt.Errorf("debrid: the service is closing: %w", core.ErrNotAvailable)
)

// KeepContent is what a caller's records say of a release's content.
type KeepContent struct {
	Private bool // it is on a private tracker
	Dead    bool // it does not play: nothing downloads it
}

// KeepAdd is one Keep add request.
type KeepAdd struct {
	Purpose string
	Release core.Release
	// Title is the title the add is for: the file choice of its binding
	// (KeepChoose) needs it. Nil chooses by the release's target alone.
	Title *core.Title
	// Picked says that a person picked the release for the title (KeepChoosePicked).
	Picked bool
	// Download allows an uncached add (the server's uncached setting,
	// decided by the caller).
	Download bool
	// AllowDownload is Download's setting as it is now, read from memory at
	// every last check. Nil leaves it as Download says.
	AllowDownload func() bool
	// Content reads what the caller's records say of the release's content.
	// It runs before the add is built and at every last check. Nil: nothing
	// is recorded.
	Content func(context.Context) (KeepContent, error)
	// Hinted is a release that the caller knows a hint of. AcquireForKeep adds what
	// this server knows (keepHinted).
	Hinted bool
	// Also are the info hashes that the caller may ask for next. Where the account has to
	// be asked what it holds cached, it is asked for all of them at once.
	Also []string
	// Unattended is an add that nobody waits for. One that may download leaves a place of
	// the account free for people (keep_place.go).
	Unattended bool
	// Backup is a second copy of a title already held on another account.
	Backup bool
	// Sends is how many adds the job already sent, backups included.
	Sends int
	// Recheck runs once, at the first add gate the add reaches, before
	// any add request. An error sends nothing and is returned; a panic in
	// it is its refusal (ErrKeepVetoed). Its context cannot run a Keep add.
	Recheck func(context.Context) error
	// Authorize is required. It runs once, for the one add request this
	// add may send, after the checks and before the add's sent claim is
	// written (guardDispatch), with the account's request slot, its pacing
	// slot and the hash held, so it should be bounded and honour ctx. The
	// context it receives cannot run a Keep add; calling no provider is the
	// caller's contract. It is given the request as the operation describes
	// it. An error or a panic sends nothing and is returned with
	// ErrKeepDenied. It is spent once called.
	Authorize func(context.Context, KeepDispatch) error
	// AuthorizeSelect is required on Real-Debrid. It runs before each file
	// selection request (at most two: the pack, then the chosen file
	// alone), only on the item this add's own answer created, and is given
	// the item and the exact file ids. An error or a panic sends nothing.
	AuthorizeSelect func(context.Context, KeepSelection) error
	// run is the account restore this add belongs to; required for its
	// purpose, which nothing outside the package can therefore use.
	run *AccountRestore
}

// keepClass is the Keep class of a provider kind: one per provider, the
// plugins together.
func keepClass(kind string) string {
	if strings.HasPrefix(kind, "plugin:") {
		return "plugin"
	}
	return kind
}

// keepSwitch holds where Keep gets new copies: the classes that take its adds, and those
// that serve what they have cached. All are off until ActivateKeep switches them as their
// rows say (keepPolicy.on). No class is in both: a served one never lets an add through.
type keepSwitch struct {
	mu     sync.RWMutex
	on     map[string]bool // for adds
	served map[string]bool
	backup bool // the backup-copy setting
}

// enabled reports whether Keep's adds are on for the class.
func (k *keepSwitch) enabled(class string) bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.on[class]
}

func (k *keepSwitch) set(on bool, classes ...string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.on == nil {
		k.on = map[string]bool{}
	}
	for _, c := range classes {
		k.on[c] = on
	}
}

func (k *keepSwitch) serves(kind string) bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.served[kind]
}

func (k *keepSwitch) serve(on bool, kind string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.served == nil {
		k.served = map[string]bool{}
	}
	k.served[kind] = on
}

// keepServesLeast is how many torrents a question to a service without items has to take.
const keepServesLeast = 50

// keepGap is what a provider kind lacks of all that has to be there before Keep gets a copy
// on it. Behind an add: a pace of its own, a rule for what an add of it may start and one for
// its download places, and the provider's word on an item that is gone. Behind a service
// without items: questions that take enough torrents to ask for all of them in each reading.
// Behind both ways: a Play that opens what is recorded. nil if nothing.
func keepGap(kind string, policy keepPolicy) error {
	_, paced := keepPaceFor(kind, false)
	switch {
	case policy.serves > 0 && (policy.adds || policy.lists):
		return errors.New("debrid: this provider cannot both hold items and serve without them")
	case policy.serves > 0 && policy.serves < keepServesLeast:
		return errors.New("debrid: a question to this provider takes too few torrents to ask for all that Keep has there")
	case policy.serves > 0 && !policy.opens:
		return errors.New("debrid: Play cannot open what this provider serves")
	case policy.serves > 0:
		return nil
	case !paced:
		return ErrKeepUnmeasured
	case !policy.adds:
		return errors.New("debrid: no rule for Keep's adds on this provider")
	case policy.places == 0:
		return errors.New("debrid: nobody has said whether this provider's downloads can be counted")
	case !policy.gone:
		return errors.New("debrid: this provider never says that an item is gone")
	case !policy.opens:
		return errors.New("debrid: Play cannot open a recorded item of this provider")
	}
	return nil
}

// ActivateKeep switches Keep on per provider kind as the kinds' rows say
// (keepPolicy.on) for this server's topology: on for those on a
// standalone server, off for every other kind, and off for every kind on
// a cluster, until every node that can delete is known to protect Keep's
// items. The topology is fixed for the life of the process, so it is
// called once, when the Service is built; account edits need no call (the
// switch is per kind, not per account).
func (s *Service) ActivateKeep(clustered bool) {
	for _, kind := range config.DebridKinds {
		policy := keepPolicies[kind]
		if slices.Contains(s.opts.KeepServes, kind) {
			policy = keepServingPolicy
		}
		on := policy.on && keepGap(kind, policy) == nil && !clustered
		// Only kinds without a gap are switched on, so this never fails.
		_ = s.SetKeepAdds(on && policy.serves == 0, kind)
		s.keepAdds.serve(on && policy.serves > 0, kind)
	}
}

// KeepAvailable reports whether Keep can get a copy on any account here
// now: an account the service uses (active: enabled, built and allowed,
// the accounts a send looks up) whose provider kind is switched on.
func (s *Service) KeepAvailable() bool {
	return slices.ContainsFunc(s.keepAccounts(), func(e *entry) bool { return s.keepsOn(e.config().Kind) })
}

// KeepTakers are the credential fingerprints of the accounts that Keep gets
// copies on now, by an add or as they serve them, and that can be read: those the
// matcher waits for (KeepInventory.NoAdds, Left).
func (s *Service) KeepTakers() (out []string) {
	for _, e := range s.keepAccounts() {
		if s.keepsOn(e.config().Kind) && !e.keepKnown().leftNow(e.p, s.now()) {
			out = append(out, e.accountFP())
		}
	}
	return out
}

// KeepPauses is which of KeepTakers take no add now that need not be downloaded, for all that
// KeepAddIn knows of, and until when. No request is made for that.
func (s *Service) KeepPauses(ctx context.Context) map[string]time.Time {
	out := map[string]time.Time{}
	for _, e := range s.keepAccounts() {
		if s.keepsOn(e.config().Kind) && !e.keepKnown().leftNow(e.p, s.now()) {
			if in := s.KeepAddIn(ctx, e.config().ID, KeepNeed{}); in > 0 {
				out[e.accountFP()] = s.now().Add(in)
			}
		}
	}
	return out
}

// KeepUnread reports whether an account that Keep gets copies on cannot be read now and is
// still waited for, as one of KeepTakers.
func (s *Service) KeepUnread() bool {
	return slices.ContainsFunc(s.keepAccounts(), func(e *entry) bool {
		failed, left := e.keepKnown().failing(e.p, s.now())
		return s.keepsOn(e.config().Kind) && failed && !left
	})
}

// KeepKinds lists the provider kinds that Keep gets copies on, in
// config.DebridKinds order.
func (s *Service) KeepKinds() []string {
	out := []string{}
	for _, kind := range config.DebridKinds {
		if s.keepsOn(kind) {
			out = append(out, kind)
		}
	}
	return out
}

// SetKeepAdds switches Keep adds on or off for provider kinds. All
// plugins are one class: "plugin" and any plugin's own kind
// ("plugin:<name>") switch it alike. Production switches kinds through
// ActivateKeep only. A kind without measured numbers for Keep
// (keepPaceFor) cannot be switched on.
func (s *Service) SetKeepAdds(on bool, kinds ...string) error {
	classes := make([]string, len(kinds))
	for i, kind := range kinds {
		classes[i] = keepClass(kind)
		if _, measured := keepPaceFor(classes[i], false); on && !measured {
			return fmt.Errorf("%w: %s", ErrKeepUnmeasured, kind)
		}
	}
	s.keepAdds.set(on, classes...)
	return nil
}

// SetKeepBackup turns the backup-copy rule on or off (off by default).
func (s *Service) SetKeepBackup(on bool) {
	s.keepAdds.mu.Lock()
	s.keepAdds.backup = on
	s.keepAdds.mu.Unlock()
}

// keepTicket travels with an admitted Keep add. It is the only thing that
// lets a Keep add pass the add gate, and it tells the refusal sites that
// the request is Keep's.
type keepTicket struct {
	class   string
	purpose string
	sw      *keepSwitch // read again at the gate: a class switched off stops sends at once
	recheck func(context.Context) error
	mu      sync.Mutex
	vetoed  error
	granted bool  // an add request of this add left (keepDispatched)
	refused error // the provider's refusal, as it answered (keepNoteAnswer)
	// waiting reports a Play waiting at the account; beforeSend is a
	// test seam run at the last check.
	waiting    func() bool
	beforeSend func()

	// What the ticket was admitted for (newKeepTicket): every boundary
	// compares the operation in hand with it (admittedHere).
	providerID, credentialFP, hash string
	pacer                          *accountPacer // the account's pacer (e.api)
	cachedOnly                     bool
	closing                        func() bool // the Service is closing: checked after each callback
	private                        bool        // built for private content: a bare hash, cached only
	allow                          func() bool // the permission now; nil: it was decided once
	content                        func(context.Context) (KeepContent, error)
	stays                          bool        // a cached-only add that the settings would allow as a download: nothing of it is removed
	removes                        func() bool // an uncached item of a cached-only add is removed again, now

	// What the account said of its places, under mu (keep_place.go).
	places  int
	noPlace bool

	// The mutation boundary (keep_receipt.go), under mu.
	authorize       func(context.Context, KeepDispatch) error
	authorizeSelect func(context.Context, KeepSelection) error
	// lastLook asks again, once the add's claim (its id) is stored; an
	// account restore only.
	lastLook   func(ctx context.Context, claim string) error
	everyFile  bool         // the restored item has no main video: every file is wanted
	slot       int          // the one add: free, held or spent (keepSlot*)
	selects    int          // selection requests on the created item
	resumeItem string       // exact item proved by ResumeKeepSelection, with the add slot spent
	known      KeepContent  // what content said last
	unproven   func() error // why the add's item could not be told from one already there, now
	denied     error        // why the boundary refused a mutation (the first cause)

	// The receipt (keep_receipt.go), under mu.
	sent                       bool            // an add request left, in whatever lane
	adds                       []*claimAttempt // the claim attempts of the add requests that left, in order
	mark                       int             // adds before the attempt under way
	noItem                     bool            // the provider answered the add and made nothing
	result                     keepResult      // the last acquisition attempt's result
	stoppedItem, selectionStop string          // before a selection succeeded
	stopUntil                  time.Time       // when that refusal ends (KeepStopUntil)
	blockedUntil               time.Time       // when the remembered block of the chosen file ends
}

// errKeepPlayWaiting is a Keep add held back at its last check because a
// Play waits on the account. Nothing was sent.
var errKeepPlayWaiting = fmt.Errorf("debrid: a Play waits on the account: %w", core.ErrWaitingForSlot)

// keepLastCheck is the last check before a Keep add request leaves, run
// after Authorize and the sent claim write: what the records say of the
// content now, then finalCheck, memory only.
// It does not run the job's re-check again.
func keepLastCheck(ctx context.Context) error {
	t := keepTicketOf(ctx)
	if t == nil {
		return nil
	}
	if t.beforeSend != nil {
		t.beforeSend()
	}
	if err := t.readContent(ctx); err != nil {
		return err
	}
	return t.finalCheck(ctx)
}

// keepDispatched marks the admitted Keep add in ctx as sent: its request
// passed every check and leaves now. The receipt notes the request and its
// claim attempt.
func keepDispatched(ctx context.Context) {
	t := keepTicketOf(ctx)
	if t == nil {
		return
	}
	t.mu.Lock()
	if core.KeepWork(ctx) {
		t.granted = true
	}
	t.sent = true
	if a := claimFrom(ctx); a != nil {
		t.adds = append(t.adds, a)
	}
	t.mu.Unlock()
}

// keepNoteAnswer records a provider's refusal of an admitted Keep add
// where the provider answered, before any conversion of the error on the
// way back (a private release's not-cached conversion, the answer
// cache's rewrites).
func keepNoteAnswer(ctx context.Context, err error) {
	if err == nil || !keepRefused(err) || !keepSent(ctx) {
		return
	}
	t := keepTicketOf(ctx)
	t.mu.Lock()
	if t.refused == nil {
		t.refused = err
	}
	t.mu.Unlock()
}

// keepRefusedHere reports err as the refusal of the admitted Keep add in
// ctx: recorded where it was answered, or a refusal as it stands.
func keepRefusedHere(ctx context.Context, err error) bool {
	return err != nil && keepSent(ctx) && (keepRefusal(ctx) != nil || keepRefused(err))
}

// keepTellsPlayNothing reports err as an outcome of the admitted Keep add
// in ctx that says nothing true for a Play of the torrent: a refusal, which
// Keep remembers on its own, or an item that ended or was taken off the
// account as private before the provider showed whether it has the torrent
// cached.
func keepTellsPlayNothing(ctx context.Context, err error) bool {
	return keepRefusedHere(ctx, err) || keepSent(ctx) && (errors.Is(err, errItemEnded) || errors.Is(err, errKeepPrivateSelect))
}

// keepRefusal reports the provider's refusal of the admitted Keep add in
// ctx, as the provider answered it; nil when there was none.
func keepRefusal(ctx context.Context) error {
	if !keepSent(ctx) {
		return nil
	}
	t := keepTicketOf(ctx)
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refused
}

type keepTicketKey struct{}

// keepOwnLane is ctx with no lane but the ticket's: no explicit-Play mark,
// and no add permission inherited from another request (a detached
// reader's), either of which a Play could promote later.
func keepOwnLane(ctx context.Context) context.Context {
	return context.WithValue(core.WithoutExplicitPlay(ctx), inheritedAddPermissionKey{}, nil)
}

// newKeepTicket makes the ticket of one admitted Keep add, bound to the
// account (provider id, credential fingerprint, pacer), the hash and
// whether the add is cached-only. A ticket without an account and a hash
// is refused at every boundary.
func newKeepTicket(providerID, credentialFP, hash string, pacer *accountPacer, cachedOnly bool) *keepTicket {
	return &keepTicket{providerID: providerID, credentialFP: credentialFP, hash: strings.ToLower(hash), pacer: pacer, cachedOnly: cachedOnly}
}

func keepTicketOf(ctx context.Context) *keepTicket {
	t, _ := ctx.Value(keepTicketKey{}).(*keepTicket)
	return t
}

// keepSent reports a request sent for an admitted Keep add: its refusals
// are Keep's alone. The ticket decides, whatever marks the context gained
// later: a Keep add never becomes Play's.
func keepSent(ctx context.Context) bool {
	return keepTicketOf(ctx) != nil
}

// keepAddGate is the add gate's answer for a Keep add (core.KeepAdd
// without explicit Play): the lane table's keep-add or kept-put-back cell,
// granted only to an admitted add whose job still wants it and whose class
// is switched on. The job's re-check runs once, at the first gate the add
// reaches, before any add request; the switch is read at every gate, after
// the re-check, and again at the last check (keepLastCheck). A Keep add
// that did not come through AcquireForKeep is in the ask lane and refused.
func keepAddGate(ctx context.Context, r *lane.Read, c lane.Class) lane.Cell {
	t := keepTicketOf(ctx)
	if t == nil {
		return lane.No
	}
	t.mu.Lock()
	recheck := t.recheck
	t.recheck = nil
	t.mu.Unlock()
	if recheck != nil {
		err := callGuarded(func() error { return recheck(keepCallbackCtx(ctx)) })
		if err == nil && t.closing != nil && t.closing() {
			err = errKeepClosed
		}
		if err != nil {
			t.mu.Lock()
			t.vetoed = err
			t.mu.Unlock()
		}
	}
	t.mu.Lock()
	vetoed := t.vetoed != nil
	t.mu.Unlock()
	r.Granted = !vetoed && t.sw.enabled(t.class)
	return lane.Decide(*r, lane.Add, c)
}

// keepGateRefusal is why the add gate refused the admitted Keep add in
// ctx: the job's re-check vetoed it, or its class is switched off.
func keepGateRefusal(ctx context.Context) error {
	t := keepTicketOf(ctx)
	t.mu.Lock()
	vetoed := t.vetoed
	t.mu.Unlock()
	switch {
	case vetoed != nil:
		return fmt.Errorf("%w: %w", ErrKeepVetoed, vetoed)
	case !t.sw.enabled(t.class):
		return ErrKeepAddsOff
	}
	return errBackgroundUndecided // the lane refused it
}

// AcquireForKeep admits one Keep add on the provider account providerID
// and runs it. Its receipt says what it did on every path; the error says
// why nothing was added or the add did not finish: switched off, over the
// job's cap, a Play waiting, Keep's own wait or mark, the job's re-check,
// the boundary's refusal (ErrKeepDenied), or the provider's answer.
func (s *Service) AcquireForKeep(ctx context.Context, providerID string, req KeepAdd) (KeepReceipt, error) {
	rcpt, err := s.acquireForKeep(ctx, providerID, req)
	if ctx.Err() == nil {
		s.noteTurned(ctx, providerID, req, rcpt, err)
	}
	return rcpt, err
}

func (s *Service) acquireForKeep(ctx context.Context, providerID string, req KeepAdd) (KeepReceipt, error) {
	rcpt := KeepReceipt{ProviderID: providerID, Purpose: req.Purpose, Outcome: KeepUnsent}
	if req.Purpose != KeepPurposeNew && req.Purpose != KeepPurposeRestore && (req.Purpose != purposeAccountRestore || req.run == nil) {
		return rcpt, fmt.Errorf("debrid: unknown Keep purpose %q", req.Purpose)
	}
	switch {
	case req.Authorize == nil:
		return rcpt, keepInvalid("no authorization")
	case core.ExplicitPlay(ctx):
		// Explicit Play outranks a Keep mark in the lane table: its add
		// would leave as Play's, outside the one-add boundary.
		return rcpt, keepInvalid("an explicit Play context")
	}
	if req.Sends >= keepSendCap {
		return rcpt, ErrKeepSendCap
	}
	e := s.entryByID(providerID)
	if e == nil {
		return rcpt, ErrNoProvider
	}
	account := e.keepKnown() // of the user there now, to the end
	kind := e.config().Kind
	rcpt.Kind, rcpt.CredentialFP = kind, e.accountFP()
	if kind == config.DebridRealDebrid && req.AuthorizeSelect == nil {
		return rcpt, keepInvalid("no selection authorization")
	}
	rel := req.Release
	hash := strings.ToLower(strings.TrimSpace(rel.InfoHash))
	if rel.Protocol != core.ProtocolTorrent || releaseparse.HasExecutableName(rel) {
		return rcpt, fmt.Errorf("debrid: not a torrent release: %w", core.ErrReleaseRejected)
	}
	if !isInfoHashV1(hash) {
		return rcpt, fmt.Errorf("debrid: not a v1 info hash: %w", errors.Join(ErrKeepInvalid, core.ErrReleaseRejected))
	}
	rcpt.InfoHash = hash
	class := keepClass(kind)
	if !s.keepAdds.enabled(class) {
		return rcpt, ErrKeepAddsOff
	}
	req.Hinted = s.keepHinted(ctx, e, rel, req.Hinted)
	if req.Backup {
		s.keepAdds.mu.RLock()
		on := s.keepAdds.backup
		s.keepAdds.mu.RUnlock()
		if !keepBackupAllowed(on, kind, req.Hinted, req.Download) {
			return rcpt, ErrKeepBackupRefused
		}
	}
	if e.playWaiting() {
		return rcpt, core.ErrWaitingForSlot
	}
	now := s.now()
	// A pause the provider asked for, or a login it refused, stops the look
	// at a known item too.
	if err := e.blocked(now); err != nil {
		return rcpt, e.keepPaused(err)
	}
	if err := s.keepRefusalWait(ctx, e, hash, now); err != nil {
		return rcpt, err
	}
	if err := ctx.Err(); err != nil {
		return rcpt, err // nothing reserved for an add that cannot run
	}
	var known KeepContent
	if req.Content != nil {
		var err error
		if known, err = req.Content(ctx); err != nil {
			return rcpt, err
		}
	}
	rel.Private = rel.Private || known.Private
	base, download, err := keepPayload(rel, hash, req.Download)
	if err != nil {
		return rcpt, err
	}
	pace, _ := keepPaceFor(kind, req.Hinted)
	if s.closing() {
		return rcpt, errKeepClosed
	}
	var reserved time.Time
	var starts bool // the minute has a place, and what is missing is one for a download
	if req.Unattended && download {
		pace = pace.unattended()
		if until := s.keepWaitsForPlace(ctx, e, account); !until.IsZero() && !s.keepSaysCached(ctx, e, account, hash, req.Also) {
			err = &core.SourceCooldownError{Account: kind, Until: until, Cause: ErrKeepNoPlace}
		}
	}
	if err == nil {
		reserved, starts, err = s.reserveKeepAdd(ctx, e, pace, download, now)
	}
	// The hour may have no room for a download. What the account holds cached is none
	// (keepSaysCached).
	var hour time.Time
	if starts && download && pace.uncachedShare > 0 && s.keepSaysCached(ctx, e, account, hash, req.Also) {
		hour, download = core.SourceRetryAt(err), false
		reserved, _, err = s.reserveKeepAdd(ctx, e, pace, download, s.now())
	}
	if err != nil && !errors.Is(err, errKeepPaced) {
		err = fmt.Errorf("%w: %w", ErrKeepRecord, err)
	}
	if err != nil {
		if !req.Hinted && errors.Is(err, errKeepPaced) {
			account.lastWas(false)
		}
		return rcpt, err
	}
	t := newKeepTicket(providerID, rcpt.CredentialFP, hash, e.api, !download)
	if download {
		account.adds()
		defer func() {
			t.mu.Lock()
			left := t.granted
			t.mu.Unlock()
			account.addEnds(left, rcpt.Outcome == KeepReady || rcpt.Outcome == KeepReused)
		}()
	}
	t.class, t.purpose, t.sw, t.recheck, t.waiting, t.beforeSend = class, req.Purpose, &s.keepAdds, req.Recheck, e.playWaiting, s.keepBeforeSend
	t.authorize, t.authorizeSelect = req.Authorize, req.AuthorizeSelect
	t.closing, t.stays = s.keepEntryClosing(providerID, e, account), !hour.IsZero()
	t.private, t.allow, t.content, t.known = base.Private, req.AllowDownload, req.Content, known
	parent := ctx
	// Once admitted, the ticket decides the lane: the add is Keep work for
	// the life of the ticket, whatever the caller's context does later (a
	// latch an explicit Play fires). A caller that wants Play cancels and
	// plays; Play takes the hash over as before.
	ctx = context.WithValue(core.WithKeepAdd(keepOwnLane(ctx)), keepTicketKey{}, t)
	if pace.own {
		ctx = context.WithValue(ctx, keepOwnPaceKey{}, true)
	}
	choose := func(files []File) (File, error) { return keepChooser(req.Picked)(files, rel, req.Title) }
	if req.run != nil {
		choose = t.chooseRestored(choose)
		t.lastLook = func(ctx context.Context, claim string) error { return req.run.lastLook(ctx, hash, claim) }
	}
	p, err := s.acquireOn(hintedAdd(ctx, req.Hinted), e, base, choose, download, false)
	t.mu.Lock()
	vetoed, granted, refused, denied := t.vetoed, t.granted, t.refused, t.denied
	t.mu.Unlock()
	if err != nil && refused != nil {
		err = refused // as the provider answered
	}
	rcpt = t.receipt(rcpt, p, err, parent.Err() != nil)
	account.answered(rcpt, s.now())
	account.notePlaces(t, err, s.now())
	if KeepHeld(err) {
		account.missed(hash)
	}
	// Settlement does not depend on the caller still waiting.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(parent), keepSettleTimeout)
	defer cancel()
	if granted || !req.Hinted && slices.ContainsFunc([]error{errKeepPaced, core.ErrDebridAddPaced, core.ErrBudgetExhausted}, func(paced error) bool { return errors.Is(err, paced) }) {
		account.lastWas(req.Hinted)
	}
	var rerr error
	if !granted {
		// No add request went out: the allowance is given back.
		if rerr = s.refundKeepAdd(wctx, e, reserved); rerr != nil {
			rerr = fmt.Errorf("%w: %w", ErrKeepRecord, rerr)
		}
	}
	switch {
	case !granted:
	case download && pace.uncachedShare > 0 && (rcpt.Outcome == KeepReady || rcpt.Outcome == KeepReused):
		rerr = s.keepUncachedHour(wctx, e, reserved, false)
	case t.stays && rcpt.Outcome == KeepPending:
		rerr = s.keepUncachedHour(wctx, e, reserved, true) // it is a download after all
	}
	if vetoed != nil {
		return rcpt, errors.Join(fmt.Errorf("%w: %w", ErrKeepVetoed, vetoed), rerr)
	}
	err = errors.Join(err, rerr)
	if rcpt.Outcome == KeepRejected && errors.Is(err, ErrAuth) {
		// The add itself, not a later request of it. As long as such an answer
		// to Play pauses the account; Play does not see this one
		// (keepCountsForPlay).
		e.mu.Lock()
		e.keepLogin = s.now().Add(authBackoff)
		e.mu.Unlock()
	}
	// Only an add that was sent can reset Keep's ladder; a refusal is
	// recorded even when nothing was sent (a remembered answer).
	if granted || err != nil && refused != nil {
		if rerr := s.noteKeepOutcome(wctx, e, hash, err); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}
	if t.stays && rcpt.Outcome == KeepRejected && errors.Is(err, core.ErrNotCached) {
		// It holds it no more, and made nothing. That is no word on the release: it may
		// be downloaded there once the hour has room.
		s.noteCached(wctx, e, hash, false)
		rcpt.Sent, rcpt.Outcome = false, KeepUnsent
		err = keepDownloadUntil(kind, hour)
	}
	if denied != nil {
		// The boundary's refusal wins over how the acquisition classified
		// it later (a takeover check's wait, say): the error always carries
		// ErrKeepDenied and the cause, joined only past every classifier.
		if errors.Is(err, ErrKeepDenied) {
			err = fmt.Errorf("%w: %w", err, denied)
		} else {
			err = errors.Join(fmt.Errorf("%w: %w", ErrKeepDenied, denied), err)
		}
	}
	return rcpt, err
}

// keepHinted reports whether rel is hinted as cached on e, and nothing newer says that it
// is not: then a Real-Debrid add has the pace of cached ones (keepPaceFor). An add that
// found it uncached is remembered, and the next one is not taken for a cached one, whatever
// the source still says.
func (s *Service) keepHinted(ctx context.Context, e *entry, rel core.Release, hinted bool) bool {
	if !hinted && !s.hintsCached(e, rel) {
		return false
	}
	cached, known, _ := s.knownFor(ctx, e.serviceRef().ID, rel.InfoHash)
	return cached || !known
}

// keepPaused is err of blocked for a Keep add, with the time at which the account
// is asked again. One that names its own cause is as it is.
func (e *entry) keepPaused(err error) error {
	if errors.Is(err, ErrAuth) || !core.SourceRetryAt(err).IsZero() {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return &core.SourceCooldownError{Account: e.config().Kind, Until: e.until, Cause: fmt.Errorf("%w: %w", errKeepAccountPaused, err)}
}

// keepEntryClosing is a Keep mutation's closing check on the account entry
// e it was admitted on as providerID, with k known of it: the Service is
// closing, or providerID no longer names e (disabled, removed or given other
// credentials, as an UpdateConfig rebuilds it), or another user was named
// behind its key. Read again at the last check, after the mutation's database
// work, so an account changed while that waited sends nothing. The add and the
// selection resume use it alike.
func (s *Service) keepEntryClosing(providerID string, e *entry, k *keepKnown) func() bool {
	return func() bool { return s.closing() || s.entryByID(providerID) != e || !e.knows(k) }
}

// keepSettleTimeout bounds a Keep add's settlement writes.
const keepSettleTimeout = 5 * time.Second

// keepPayload is the release as Keep sends it. A private torrent (marked
// so by the release or by any source this process saw it from) is sent
// unattended only as a bare info hash and only where it is already cached:
// no tracker data is copied and nothing is downloaded.
//
// What it sends is only what it verified to be the content Keep
// authorized. A magnet is never sent as given: Keep sends one it builds
// from the verified hash (the only topic) and the given magnet's name and
// trackers. A magnet that reads strictly must name hash in a v1 topic and
// no other content in any (xt or numbered xt.N, any key case, duplicates
// included); one that does not read strictly gives nothing but the hash.
// A torrent file is sent as the bytes whose info dictionary was checked
// to be hash, and only when it is one canonical bencoded dictionary
// (keepCanonicalTorrent); any other file gives nothing but the hash. A
// private release never sends its file. A release whose source is other content (one hash and
// another magnet from an indexer) or cannot be read is refused for Keep,
// before anything is reserved, authorized or sent.
func keepPayload(rel core.Release, hash string, download bool) (Payload, bool, error) {
	base := Payload{Key: payloadKey(rel), ReleaseID: rel.ID, InfoHash: hash, Private: rel.Private || core.PrivateHashSeen(hash), Target: rel.Target, Release: rel.Name}
	magnet, data := rel.TorrentMagnet(), bytes.Clone(rel.TorrentData())
	if base.Private {
		magnet, data, download = "", nil, false
	}
	var ok bool
	if base.Magnet, ok = keepMagnet(magnet, hash); ok && len(data) > 0 && !keepCanonicalTorrent(data) {
		// Not one canonical dictionary (a second info value, data after
		// the end): a reader may see other content. Only the hash is sent.
		base.Magnet, data = bareMagnet(hash), nil
	}
	if ok && len(data) > 0 {
		meta, err := newznab.ParseTorrent(data)
		ok = err == nil && meta.InfoHash == hash
		base.torrentData = data
	}
	if !ok {
		return Payload{}, false, fmt.Errorf("debrid: the release's torrent is not its info hash: %w", errors.Join(ErrKeepInvalid, core.ErrReleaseRejected))
	}
	return base, download, nil
}

// keepMagnet is the magnet Keep sends for magnet and the authorized v1
// info hash hash, or false when magnet is other content or no magnet.
func keepMagnet(magnet, hash string) (string, bool) {
	if magnet == "" {
		return bareMagnet(hash), true
	}
	if !newznab.IsMagnetLink(magnet) {
		return "", false
	}
	query := strings.TrimPrefix(magnet[strings.IndexByte(magnet, ':')+1:], "?")
	values, err := url.ParseQuery(query)
	if err != nil {
		return bareMagnet(hash), true // not read strictly: nothing in it is trusted
	}
	named := false
	for key, topics := range values {
		// Exact topics: xt, and the numbered xt.1, xt.2 of a multi-topic link.
		if k := strings.ToLower(key); k != "xt" && !strings.HasPrefix(k, "xt.") {
			continue
		}
		for _, xt := range topics {
			v, isV1 := strings.CutPrefix(strings.ToLower(xt), "urn:btih:")
			if !isV1 {
				continue
			}
			if newznab.NormalizeInfoHash(v) != hash {
				return "", false
			}
			named = true
		}
	}
	if !named {
		return "", false
	}
	return newznab.MagnetFor(hash, values.Get("dn"), values["tr"]), true
}

// keepBackupAllowed is the backup-copy rule (owner T91): only with the
// setting on, and only a copy that downloads nothing: a TorBox cached-only
// add or a Real-Debrid add with a cached hint. Never AllDebrid, never any
// other provider, never Usenet.
func keepBackupAllowed(setting bool, kind string, hinted, download bool) bool {
	if !setting || download {
		return false
	}
	switch kind {
	case config.DebridTorBox:
		return true
	case config.DebridRealDebrid:
		return hinted
	}
	return false
}

// playWaiting reports a Play queued at the account: at its request slots
// or its pacer. A Keep add then sends nothing.
func (e *entry) playWaiting() bool {
	waiting := e.sem.wanted()
	if waiting || e.api == nil {
		return waiting
	}
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	return e.api.waiting > 0 || e.api.foreground > 0 || e.api.reads.ordinary > 0
}

// keepWaitError is Keep's own wait on an account: retryable at until.
func keepWaitError(kind string, until time.Time) error {
	return &core.SourceCooldownError{Account: kind, Until: until, Cause: errKeepRefusalWait}
}

var errKeepRefusalWait = fmt.Errorf("debrid: Keep waits after refused adds: %w", core.ErrWaitingForSlot)

// errKeepRDDeclined is Real-Debrid's add decline (451 or code 35) of a
// Keep add. It is a refusal of the add, not evidence about the torrent.
var errKeepRDDeclined = fmt.Errorf("real-debrid: add declined: %w", ErrAddRefused)

// keepRefused is an answer to a Keep add that Keep remembers on its own
// and Play's marks never see: the provider refused the add or blocked
// the torrent or its file, or the torrent is too large there.
func keepRefused(err error) bool {
	return errors.Is(err, ErrAddRefused) || errors.Is(err, ErrBlocked) || errors.Is(err, ErrTooLarge)
}

// keepCountsForPlay is a Keep add's outcome that the provider health Play
// reads may see: a real success (which may reset the failure count), or
// the provider's throttle (a limit on the account whoever sent; accepted
// as shared). Every other outcome of a Keep add, a refusal, a release-level
// answer or a failure, is Keep's alone and never moves Play's health.
func keepCountsForPlay(err error) bool {
	var rl *rateLimitError
	return err == nil || errors.As(err, &rl) || errors.Is(err, ErrRateLimited)
}

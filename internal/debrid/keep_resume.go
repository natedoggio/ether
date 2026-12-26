package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// KeepResume describes a selection left open by a Keep add.
type KeepResume struct {
	Sent                          *bool // set when a selection passes the last wire check
	ClaimID, CredentialFP, ItemID string
	Release                       core.Release
	Title                         *core.Title // as KeepAdd.Title
	Picked                        bool        // as KeepAdd.Picked
	SelectCount                   int
	Restore                       bool // the item is of an add that put a lost one back (KeepPurposeRestore)
	AllowDownload                 func() bool
	Content                       func(context.Context) (KeepContent, error) // as KeepAdd.Content
	AuthorizeSelect               func(context.Context, KeepSelection) error
	run                           *AccountRestore // set by the account restore only
}

// KeepResumeStop is why the selection of item's files may not be sent now,
// "" when it may: this installation's claim c, as reconciliation read it,
// says the add created the item, and the rule for a request that can start a
// download allows it (keepMayLeave). ResumeKeepSelection checks both again.
func (s *Service) KeepResumeStop(c KeepClaim, item, hash string, known KeepContent, downloads bool) string {
	switch {
	case c.InstallID != "" && c.InstallID != s.opts.InstallID:
		return "another installation"
	case !s.keepSelectable(c, item, lane.KeepAdd) && !s.keepSelectable(c, item, lane.KeptPutBack):
		return KeepSelectionStop(errKeepSelectOwner, false)
	}
	var off error
	if !downloads {
		off = errKeepDownloadOff
	}
	err := keepMayLeave(s.keepAdds.enabled(config.DebridRealDebrid), strings.ToLower(hash), known, false, off)
	if err == nil {
		return ""
	}
	return cmp.Or(KeepSelectionStop(err, false), "selection unavailable on this installation")
}

// keepSelectable reports that this installation's add in lane l made the item c
// names.
func (s *Service) keepSelectable(c KeepClaim, item string, l lane.Lane) bool {
	return s.opts.InstallID != "" && c.InstallID == s.opts.InstallID &&
		c.Lane == l.String() && c.State == claimAcked && c.Origin == originCreated && c.Proof == proofStrong && c.ItemKind == itemTorrent && item != "" && c.ItemID == item
}

var (
	errKeepNoSelection = errors.New("debrid: no selectable file")
	errKeepDownloadOff = errors.New("debrid: download permission unavailable")
	errKeepDead        = errors.New("debrid: the content is recorded as dead")
	// errKeepPrivate: private content is never downloaded unattended.
	errKeepPrivate = fmt.Errorf("debrid: the content is private: %w", errKeepDownloadOff)
	// errKeepPrivateSelect: private content on an account that serves a
	// torrent only once its files are selected. No add is sent.
	errKeepPrivateSelect = fmt.Errorf("debrid: private content needs a file selection on this account: %w", core.ErrPrivateUncached)
	// errKeepTrialStays: with downloads off, a file selection of an uncached
	// torrent would start a download that nothing removes.
	errKeepTrialStays = errors.New("debrid: downloads and the removal of uncached torrents are off")
)

// errKeepCacheUnread: with downloads off, an add whose account gave no answer
// that says whether it has the torrent cached.
var errKeepCacheUnread = errors.New("debrid: the account's cache check cannot be read")

// errKeepUnproven: with downloads off, an add whose item could not be told from
// one that was there before, so that it would stay when it is not cached.
var errKeepUnproven = fmt.Errorf("debrid: the account's list is not whole or too old to tell a new item by: %w", ErrListIncomplete)

// KeepStopTrial is the reason a title waits for errKeepTrialStays.
const KeepStopTrial = "cached only without removal of uncached torrents"

// KeepTrialStays reports a Keep add not sent, or a selection stopped,
// because the server allows no download and would not remove the torrent
// if it turned out not to be cached.
func KeepTrialStays(err error) bool { return errors.Is(err, errKeepTrialStays) }

// keepStops are the reasons a file selection stops with, first match wins.
// Any other error can be retried, respecting the provider's deadline.
var keepStops = []struct {
	err    error
	reason string
}{
	{ErrAuth, "permission denied"}, // only the answer to a selection that was sent
	{ErrKeepAddsOff, "adds disabled"},
	{errKeepTrialStays, KeepStopTrial},
	{errKeepPrivate, "a private item on the account waits for a file selection"},
	{errKeepDownloadOff, "download permission unavailable"},
	{ErrNoProvider, "account unavailable"},
	{errKeepClaimOther, "creation or item identity not confirmed"},
	{errKeepSelectOwner, "creation or item identity not confirmed"},
	{errKeepNoSelection, "no selectable file"},
	{ErrBlockedFile, "file blocked by the provider"},
	{ErrKeepInvalid, "invalid selection"},
}

// KeepSelectionStop is the safe reason a file selection stopped with err;
// "" for an error that can be retried. What ends the stop is Keep's to
// decide, by its reason.
func KeepSelectionStop(err error, sent bool) string {
	for _, s := range keepStops {
		if errors.Is(err, s.err) && (sent || s.err != ErrAuth) {
			return s.reason
		}
	}
	return ""
}

// KeepSelectionStops are the reasons KeepSelectionStop can give.
func KeepSelectionStops() []string {
	var out []string
	for _, s := range keepStops {
		if !slices.Contains(out, s.reason) {
			out = append(out, s.reason)
		}
	}
	return out
}

// KeepStopUntil is when the refusal err that stopped a selection at now
// ends: a file the provider blocks is remembered for so long. Zero for one
// that has no such time.
func KeepStopUntil(err error, now time.Time) time.Time {
	var known rememberedBlock
	if errors.As(err, &known) {
		return known.until
	}
	if errors.Is(err, ErrBlockedFile) {
		return now.Add(answerBlockedTTL)
	}
	return time.Time{}
}

// rememberedBlock is ErrBlockedFile from memory, with the time it ends.
type rememberedBlock struct{ until time.Time }

func (rememberedBlock) Error() string { return ErrBlockedFile.Error() }
func (rememberedBlock) Unwrap() error { return ErrBlockedFile }

// keepChoiceRefused is why the choice of a file of a waiting item failed
// with err. A list of files Keep's chooser refuses proves the item holds
// other content: the add has failed (KeepContentRefused) and there is no
// selection to wait for. An incomplete list proves nothing, so the selection
// stops and waits. A file the provider is remembered to block is the
// provider's answer, not the chooser's.
func keepChoiceRefused(files []File, err error) error {
	switch {
	case errors.Is(err, ErrBlockedFile):
		return err
	case keepUnlisted(files):
		return errKeepNoSelection
	}
	return errKeepNotChosen
}

// KeepContentRefused reports that a resumed selection can never be of use:
// Keep's chooser refused the item's own files, or the content is recorded
// as dead. A provider's refusal of the selection and a missing permission
// are never this.
func KeepContentRefused(err error) bool {
	return errors.Is(err, errKeepNotChosen) || errors.Is(err, errKeepDead)
}

// KeepNo is what a provider's no to an add that was sent is about.
type KeepNo uint8

const (
	KeepNoUse      KeepNo = iota // the content, on any account; or it is no such answer
	KeepNoBlocked                // the account blocks the torrent, or says that its item failed
	KeepNoDeclined               // the account does not take the torrent now: declined, there already, gone again
	KeepNoUncached               // the account does not have it, and nothing may be downloaded
	KeepNoTooLarge               // the torrent is larger than the account takes
)

// KeepNoOf classifies the error of an add that was rejected or failed.
func KeepNoOf(err error) KeepNo {
	is := func(of ...error) bool {
		return slices.ContainsFunc(of, func(e error) bool { return errors.Is(err, e) })
	}
	switch {
	case is(errKeepDead, core.ErrWrongContent, errNoVideo, core.ErrReleaseRejected, core.ErrNoUsableFile, core.ErrNoMatchingReleaseFile, core.ErrNotMediaFile):
		return KeepNoUse
	case is(ErrTooLarge): // also when an item was made and failed for it
		return KeepNoTooLarge
	case is(ErrBlocked, errKeepItemFailed):
		return KeepNoBlocked
	case is(ErrAddRefused, ErrGone, errKeepHeld, core.ErrDownloadRefused):
		return KeepNoDeclined
	case is(core.ErrNotCached): // the ones above say so too, and it wraps ErrPrivateUncached
		return KeepNoUncached
	}
	return KeepNoUse
}

// KeepFileMissing reports that an add or a selection ended because the torrent
// has no file for the title, or none to tell from others: that says nothing of
// the torrent for another title.
func KeepFileMissing(err error) bool {
	return errors.Is(err, core.ErrWrongContent) && !errors.Is(err, errKeepDead)
}

// ResumeKeepSelection sends only a missing file selection. Reconciliation
// can follow another installation's claim, but only the creating installation
// may select. The caller records each attempt before it leaves.
func (s *Service) ResumeKeepSelection(ctx context.Context, providerID string, q KeepResume) error {
	const kind = config.DebridRealDebrid
	if !s.keepAdds.enabled(kind) {
		return ErrKeepAddsOff
	}
	work, end, ok := s.startWork(ctx)
	if !ok {
		return errKeepClosed
	}
	defer end()
	// Keep the job's cancellation and deadline as well as Close's.
	ctx, cancel := context.WithTimeout(ctx, core.DebridProviderTimeout)
	defer cancel()
	stop := context.AfterFunc(work, cancel)
	defer stop()

	hash := strings.ToLower(q.Release.InfoHash)
	if core.ExplicitPlay(ctx) || q.AuthorizeSelect == nil || q.SelectCount < 0 || q.SelectCount >= keepSelectCap || !isInfoHashV1(hash) {
		return ErrKeepInvalid
	}
	e := s.entryByID(providerID)
	if e == nil || e.config().Kind != kind || e.accountFP() != q.CredentialFP {
		return ErrNoProvider
	}
	p, ok := e.p.(*realDebrid)
	if !ok || !keepAddressable(p, q.ItemID) || len(q.ItemID) > 256 {
		return ErrKeepInvalid
	}
	c, found, err := s.ReadKeepClaim(ctx, q.ClaimID, s.opts.InstallID, providerID, q.CredentialFP, hash)
	if err != nil {
		return err
	}
	made, purpose := lane.KeepAdd, KeepPurposeNew
	switch {
	case q.run != nil:
		made, purpose = lane.KeptPutBack, purposeAccountRestore
	case q.Restore:
		made, purpose = lane.KeptPutBack, KeepPurposeRestore
	}
	if !found || !s.keepSelectable(c, q.ItemID, made) {
		return errKeepSelectOwner
	}
	t := newKeepTicket(providerID, q.CredentialFP, hash, e.api, false)
	t.purpose, t.private, t.content = purpose, q.Release.Private, q.Content
	t.allow = func() bool { return q.AllowDownload != nil && q.AllowDownload() }
	t.class, t.sw, t.waiting = kind, &s.keepAdds, e.playWaiting
	t.closing = s.keepEntryClosing(providerID, e, e.keepKnown())
	t.slot, t.resumeItem, t.selects, t.authorizeSelect = keepSlotSpent, c.ItemID, q.SelectCount, q.AuthorizeSelect
	ctx = context.WithValue(core.WithKeepAdd(keepOwnLane(ctx)), keepTicketKey{}, t)
	if err := t.localChecks(ctx); err != nil {
		return err
	}
	if err := e.blocked(s.now()); err != nil {
		return err
	}
	if err := e.acquire(ctx); err != nil {
		return err
	}
	defer e.release()
	info, err := p.addedInfo(ctx, c.ItemID, hash)
	if err != nil {
		return e.withCooldown(err)
	}
	switch classifyKeepRow(rdListItem{Status: info.Status}) {
	case ObservedTransfer, ObservedFinished:
		return nil // the owner already selected files
	case ObservedAwaitSelection:
	default:
		return errKeepSelectOwner
	}
	files := rdFiles(info)
	choose := func(files []File) (File, error) { return keepChooser(q.Picked)(files, q.Release, q.Title) }
	if q.run != nil {
		choose = t.chooseRestored(choose)
	}
	chosen, err := choose(files)
	if err != nil {
		return fmt.Errorf("%w: %w", keepChoiceRefused(files, err), err)
	}
	// What the first selection asks before it goes out (accountPacer.acquire).
	if a := e.api.answer(ctx, fileAnswerKey(hash, chosen.Path, chosen.Size, chosen.ID), s.now()); a.verdict == answerBlockedFile {
		return rememberedBlock{a.expires}
	}
	send := func(ids string) error {
		var sent bool
		err := p.send(ctx, apiRequest{method: http.MethodPost, path: "/torrents/selectFiles/" + url.PathEscape(c.ItemID), form: url.Values{"files": {ids}}, dispatched: &sent}, nil)
		if sent && q.Sent != nil {
			*q.Sent = true
		}
		return err
	}
	if t.wantsEveryFile() {
		return e.withCooldown(send(rdEveryFile(files)))
	}
	if q.run != nil {
		// A restore puts the item back, which one file of it is not.
		return e.withCooldown(send(rdSelection(files, chosen)))
	}
	// A recorded pack attempt leaves only the chosen file to try.
	if ids := rdSelection(files, chosen); q.SelectCount == 0 && ids != chosen.ID {
		if err := send(ids); !errors.Is(err, ErrBlockedFile) {
			return e.withCooldown(err)
		}
	}
	err = send(chosen.ID)
	if errors.Is(err, ErrBlockedFile) {
		// Remembered as any refusal of a Keep add is.
		if rerr := s.noteKeepOutcome(ctx, e, hash, err); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}
	return e.withCooldown(err)
}

package debrid

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The account restore puts back items a backup names by hash.
//
// It only ever adds: its purpose is stored with each claim, and
// removeProviderItem refuses every removal for it. A hash is sent at most
// once a run, only after a whole listing shows it missing, and its claim is
// stored before the request leaves, so a run after a crash knows of it.
//
// With a main video an item is selected as Keep selects it. Without one,
// Real-Debrid is asked for every file, and may then deliver some of them as
// one archive; AllDebrid and TorBox always hold the whole torrent.

// RestoreOutcome is what one row of a restore came to.
type RestoreOutcome string

const (
	RestoreSkipped RestoreOutcome = "skipped" // the run ended before this row
	// RestoreRefused: the torrent is not taken, for its name or hash.
	RestoreRefused RestoreOutcome = "refused"
	// RestorePresent: the account already holds the hash, finished.
	RestorePresent RestoreOutcome = "present"
	// RestorePartial: the item is there and finished, and a file is not
	// selected that a restore would have asked for. The restore reads the
	// item's files to say so, where the plan goes by its size
	// (RestoreActPartial). Nothing is sent: Real-Debrid takes no second
	// choice of files, and a restore adds no second copy. Files that cannot
	// be read say nothing, and the item is present.
	RestorePartial RestoreOutcome = "partial"
	// RestoreWaiting: the item waits for its files to be chosen, and a
	// restore may not choose them: somebody else added it, or it is private.
	RestoreWaiting RestoreOutcome = "waiting for its files"
	// RestoreChoosing: a restore added the item, and no choice of its files
	// was accepted yet. It is never final: the next run goes on with it.
	RestoreChoosing RestoreOutcome = "files still to be chosen"
	// RestoreFailed: the account holds the hash as a failed item.
	RestoreFailed RestoreOutcome = "failed"
	// RestoreAdded: the item answers to the hash and is finished.
	RestoreAdded RestoreOutcome = "added"
	// RestoreUnfinished: the item is on the account and not finished. It
	// stays there.
	RestoreUnfinished RestoreOutcome = "unfinished"
	// RestoreUnread: the add was answered with an item, and the item could
	// not be read since. The next run reads it and goes on with it.
	RestoreUnread RestoreOutcome = "added, not read yet"
	// RestoreGone: the item that was to be gone on with is not there any
	// more. Nothing is added in its place.
	RestoreGone RestoreOutcome = "not there any more"
	// RestorePrivate: the torrent is known as private; its hash alone does
	// not bring it back, so nothing was sent.
	RestorePrivate RestoreOutcome = "private"
	// RestoreUnavailable: the provider does not have it and made no item.
	RestoreUnavailable RestoreOutcome = "unavailable"
	// RestoreUnclear: an add of the hash was sent and what it made is not
	// known. It is sent again only once a whole listing read later shows the
	// hash missing.
	RestoreUnclear RestoreOutcome = "unclear"
	// RestoreAsked: the hash was sent, by this restore or by anybody else, and
	// the account answered something about itself (a limit, a pause), or the
	// listing is too early to show it. The row stays open: a listing read
	// later says whether it is there, and one that is not is sent again.
	RestoreAsked RestoreOutcome = "asked, not clear yet"
)

// OpenAfter reports a row that is not decided when a run ends, stopped by
// stop or not: the next run goes on with it. A row on whose item something
// is still to be done does not hold up the rows after it.
func (o RestoreOutcome) OpenAfter(stop error) bool {
	return o == RestoreChoosing || o == RestoreUnread || o == RestoreAsked || o == RestoreSkipped && stop != nil
}

// RestoreAction is what a restore would do about a hash the account lists.
type RestoreAction string

const (
	RestoreActPresent RestoreAction = "present" // finished
	// RestoreActPartial: finished, and smaller than the backup says
	// (Observation.InPart). It is only shown.
	RestoreActPartial RestoreAction = "partial"
	// RestoreActSelect: an earlier restore of this server added the item
	// and its files were not chosen; a restore goes on there.
	RestoreActSelect RestoreAction = "choose its files"
	// RestoreActWaiting: somebody else's item waits for its files. It is
	// only shown.
	RestoreActWaiting     RestoreAction = "waiting for its files"
	RestoreActDownloading RestoreAction = "downloading"
	RestoreActFailed      RestoreAction = "failed"
	RestoreActUnknown     RestoreAction = "state unknown"
)

// listedRows is one row per hash of a listing: the copy that is furthest,
// and of several the largest, which has the most files. The state of one the
// listing contradicts itself about is unknown (Contradicted).
func listedRows(o Observation) map[string]ObservedItem {
	rank := map[ObservedState]int{ObservedFailed: 1, ObservedTooLarge: 1, ObservedUnknown: 2, ObservedTransfer: 3, ObservedAwaitSelection: 4, ObservedFinished: 5}
	out := make(map[string]ObservedItem, len(o.Rows))
	for _, row := range o.Rows {
		if o.Contradicted(row) {
			row.State = ObservedUnknown
		}
		if have, ok := out[row.Hash]; !ok || cmp.Or(cmp.Compare(rank[row.State], rank[have.State]), cmp.Compare(o.Display[row].Size, o.Display[have].Size)) > 0 {
			out[row.Hash] = row
		}
	}
	return out
}

// restoreSizeSlack is how much smaller than in the backup, in percent, an
// item may be and still count as the same: one chosen with its nfo and its
// samples is a little larger than the same pack without them. A pack of 24
// that lacks an episode is smaller by four.
const restoreSizeSlack = 2

// InPart says for a finished item of the listing whether it holds less than
// a backup of the same kind of account says (size). Only Real-Debrid can: the
// size it lists is that of the selected files. The files themselves are not in
// a listing, and reading them is a request for each item.
func (o Observation) InPart() func(hash string, size int64) bool {
	if o.Kind != config.DebridRealDebrid {
		return func(string, int64) bool { return false }
	}
	rows := listedRows(o)
	return func(hash string, size int64) bool {
		row, ok := rows[hash]
		has := o.Display[row].Size
		return ok && row.State == ObservedFinished && has > 0 && size-has > size/100*restoreSizeSlack
	}
}

// RestoreActions says for every hash of a listing what a restore would do.
func (s *Service) RestoreActions(ctx context.Context, o Observation) (map[string]RestoreAction, error) {
	out := map[string]RestoreAction{}
	for hash, row := range listedRows(o) {
		converting := o.Display[row].converting
		switch {
		case row.State == ObservedFinished:
			out[hash] = RestoreActPresent
		case row.State == ObservedAwaitSelection, converting:
			out[hash] = RestoreActWaiting
			if converting {
				out[hash] = RestoreActDownloading
			}
			claim, err := s.restoreClaim(ctx, o.CredentialFP, row)
			if err != nil {
				return nil, err
			}
			if claim != "" {
				out[hash] = RestoreActSelect
			}
		case row.State.Failed():
			out[hash] = RestoreActFailed
		case row.State == ObservedUnknown:
			out[hash] = RestoreActUnknown
		default:
			out[hash] = RestoreActDownloading
		}
	}
	return out, nil
}

// restoreClaim is the claim of a restore's own add that made the item, ""
// when it made none.
func (s *Service) restoreClaim(ctx context.Context, credential string, row ObservedItem) (string, error) {
	if s.db == nil || row.Kind != ObservedTorrent {
		return "", nil
	}
	var claim string
	err := s.db.QueryRowContext(ctx, `SELECT claim_id FROM debrid_claims WHERE account_fp=? AND info_hash=? AND purpose=? AND state=? AND origin=? AND item_kind=? AND item_id=? AND removed_at=0
 ORDER BY sent_at DESC LIMIT 1`, credential, row.Hash, purposeAccountRestore, claimAcked, originCreated, itemTorrent, row.ID).Scan(&claim)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return claim, err
}

// One listing decides at most this many rows, for at most this long. What
// another program adds meanwhile may be added a second time.
const (
	restoreListingRows = 50
	restoreListingAge  = 10 * time.Minute
)

// RestoreListing is a reading of the account that a restore which waited
// goes on with, so that a wait after every row costs no new reading. It
// holds nothing on the account.
type RestoreListing struct {
	e       *entry
	items   map[string]ObservedItem // one per hash, with what this restore added
	unread  map[string]bool         // hashes whose added item is still to be read
	read    time.Time               // the start less keepSendWindow, database time
	at      time.Time
	rows    int   // decided on it
	deletes int64 // Service.deletes at its start
}

// restoreClaimTimers bounds the wait for an add's claim to be stored (late)
// and paces the looks for a waiting Play meanwhile. Tests replace it.
var restoreClaimTimers = func() (late, look <-chan time.Time, stop func()) {
	end, tick := time.NewTimer(5*time.Second), time.NewTicker(10*time.Millisecond)
	return end.C, tick.C, func() { end.Stop(); tick.Stop() }
}

var (
	// ErrRestoreAccount ends a restore: the account is not the one it was
	// started for.
	ErrRestoreAccount = errors.New("debrid: the account changed meanwhile")
	// ErrRestoreUnavailable is a restore that cannot run now: another
	// restore or a clean-up runs, or nothing can be recorded.
	ErrRestoreUnavailable = errors.New("debrid: the account restore cannot run now")
	// ErrRestoreCluster refuses a restore in a cluster.
	ErrRestoreCluster = errors.New("debrid: the account restore is not available in a cluster")
	// ErrRestoreListing is a provider that cannot say which hashes are
	// missing: it has no listing, or only a history.
	ErrRestoreListing = fmt.Errorf("debrid: a restore is not possible on this provider, which does not list everything the account holds: %w", ErrUnsupported)
	// ErrRestoreDownloads is a restore that may start downloads while the
	// server's downloads are off and nobody agreed. Nothing was sent.
	ErrRestoreDownloads = errors.New("debrid: this account downloads what is no longer cached; downloads are off, so the restore needs an agreement")
	// ErrRestorePartial is why an item that is there is not present.
	ErrRestorePartial = errors.New("debrid: the account holds the item with only part of its files")
	// ErrRestorePrivate is why a private torrent is not sent.
	ErrRestorePrivate    = errors.New("debrid: the torrent is private: its hash alone does not bring it back")
	errRestoreUnfinished = errors.New("debrid: the account holds the item and has not finished it")
	errRestoreFailed     = errors.New("debrid: the account holds the item as failed")
	errRestoreNotOurs    = errors.New("debrid: the item waits for its files and was not added by this restore")
	errRestoreSentLately = errors.New("debrid: the torrent was sent shortly before, and the listing may be too early to show it")
	errRestoreConverting = errors.New("debrid: the provider still reads the torrent, so its files cannot be chosen yet")
	errRestoreChoice     = errors.New("debrid: the choice of the item's files was not taken yet")
	errRestoreTaken      = fmt.Errorf("debrid: a Play took the torrent over before the restore sent it: %w", core.ErrWaitingForSlot)
	errRestoreRecord     = errors.New("debrid: the add could not be recorded, so it was not sent")
)

// restoredRow is what this run said about a hash.
type restoredRow struct {
	outcome RestoreOutcome
	reason  error
}

// AccountRestore is one restore run on one account. It shares its turn with
// the clean-up: one of them runs at a time on the server. Close ends it.
// It is not safe for concurrent use.
type AccountRestore struct {
	s       *Service
	e       *entry
	ctx     context.Context
	caller  context.Context
	end     func()
	account string // Keep's user fingerprint
	listing *RestoreListing
	done    map[string]restoredRow
	reread  map[string]bool // hashes the account was read again for
	sent    int             // Sent
	asked   int             // Asked
	chosen  int             // file selections that may have left
	agreed  bool
}

// RestoreStart names the account a restore is for, as its plan saw it.
type RestoreStart struct {
	ProviderID, AccountFP, CredentialFP string
	// MayDownload: the person agreed that this restore may start downloads.
	MayDownload bool
	// Listing is what the run before this one left (AccountRestore.Listing),
	// nil at first. The account is read when it is used up.
	Listing *RestoreListing
}

// RestoreMayDownload reports an account where a torrent that is no longer
// cached starts to download when it is put back, and stays: only TorBox can
// be asked for cached content alone.
func (s *Service) RestoreMayDownload(providerID string) bool {
	e := s.entryByID(providerID)
	return e == nil || e.config().Kind != config.DebridTorBox
}

// mayDownload asks for the server's downloads or the person's agreement,
// with the setting of this moment.
func (r *AccountRestore) mayDownload() error {
	if r.agreed || !r.s.RestoreMayDownload(r.e.config().ID) || !r.s.Config().CachedOnly {
		return nil
	}
	return ErrRestoreDownloads
}

// CanRestore says why an account's provider allows no restore at all: it
// cannot say what is missing, or Ether has no measured pace for adds there.
func (s *Service) CanRestore(providerID string) error {
	e, err := s.oneAccount(providerID)
	if err != nil {
		return err
	}
	return e.canRestore()
}

func (e *entry) canRestore() error {
	kind := e.config().Kind
	policy := keepPolicies[kind]
	if !policy.lists || policy.history {
		return ErrRestoreListing
	}
	if _, measured := keepPaceFor(kind, false); !measured || !policy.restores {
		return fmt.Errorf("%w: %s", ErrKeepUnmeasured, kind)
	}
	return nil
}

// ErrAccountAmbiguous: two accounts in use answer to the same id.
var ErrAccountAmbiguous = errors.New("debrid: two accounts have the same id")

// oneAccount is the account in use with that id, when it is the only one.
func (s *Service) oneAccount(id string) (*entry, error) {
	var found *entry
	for _, e := range s.active() {
		if e.config().ID != id {
			continue
		}
		if found != nil {
			return nil, ErrAccountAmbiguous
		}
		found = e
	}
	if found == nil {
		return nil, ErrNoProvider
	}
	return found, nil
}

// AccountRef names an account in use by the id it is asked for with.
type AccountRef struct{ ID, Name, Kind string }

// Accounts are the accounts in use. A name that holds the account's key is
// not repeated.
func (s *Service) Accounts() []AccountRef {
	var out []AccountRef
	for _, e := range s.active() {
		c := e.config()
		if providerCredentialEcho(c.APIKey, c.Name) {
			c.Name = ""
		}
		out = append(out, AccountRef{ID: c.ID, Name: displayName(c), Kind: c.Kind})
	}
	return out
}

// ObserveForBackup is ObserveKeepAccount for the only account in use with
// that id. For any other the reading is unsupported, with the reason in Err.
func (s *Service) ObserveForBackup(ctx context.Context, providerID string, clock func(context.Context) (time.Time, error)) Observation {
	e, err := s.oneAccount(providerID)
	if err != nil {
		return Observation{ProviderID: providerID, Err: err}
	}
	return s.observeOneAccount(ctx, e, providerID, clock)
}

// CanList says why nothing on an account can be backed up: it is not in use,
// or its provider has no listing by hash.
func (s *Service) CanList(providerID string) error {
	e, err := s.oneAccount(providerID)
	if err != nil {
		return err
	}
	if !keepPolicies[e.config().Kind].lists {
		return ErrUnsupported
	}
	return nil
}

// RestoreReady says why a restore to the account would be refused now. It is
// for showing: BeginRestore asks again.
func (s *Service) RestoreReady(providerID string) error {
	if s.clusterNode() != nil {
		return ErrRestoreCluster
	}
	e, err := s.oneAccount(providerID)
	if err != nil {
		return err
	}
	if err := e.canRestore(); err != nil {
		return err
	}
	if !s.keepAdds.enabled(keepClass(e.config().Kind)) {
		return ErrKeepAddsOff
	}
	return nil
}

// RestoreNeedsAgreement reports that a restore to the account ends in
// ErrRestoreDownloads unless the person agrees to downloads.
func (s *Service) RestoreNeedsAgreement(providerID string) bool {
	return s.RestoreMayDownload(providerID) && s.Config().CachedOnly
}

// BeginRestore starts a restore on the provider, which must still be the
// account and the login the caller names, and reads it whole unless the
// caller has a listing to go on with.
func (s *Service) BeginRestore(ctx context.Context, q RestoreStart) (*AccountRestore, error) {
	if s.clusterNode() != nil {
		return nil, ErrRestoreCluster
	}
	if s.db == nil || s.claims == nil || q.AccountFP == "" {
		return nil, ErrRestoreUnavailable
	}
	e, err := s.oneAccount(q.ProviderID)
	if errors.Is(err, ErrAccountAmbiguous) {
		return nil, err
	}
	if err != nil || e.accountFP() != q.CredentialFP {
		return nil, ErrRestoreAccount
	}
	if err := e.canRestore(); err != nil {
		return nil, err
	}
	r := &AccountRestore{s: s, e: e, caller: ctx, account: q.AccountFP, agreed: q.MayDownload, listing: q.Listing, done: map[string]restoredRow{}, reread: map[string]bool{}}
	if err := r.mayDownload(); err != nil {
		return nil, err
	}
	if !s.keepAdds.enabled(keepClass(e.config().Kind)) {
		return nil, ErrKeepAddsOff
	}
	if !s.cleaning.CompareAndSwap(false, true) {
		return nil, ErrRestoreUnavailable
	}
	work, end, ok := s.startWork(ctx)
	if !ok {
		s.cleaning.Store(false)
		return nil, ErrRestoreUnavailable
	}
	work, cancel := context.WithCancel(work)
	stop := context.AfterFunc(ctx, cancel)
	begun := false
	defer func() {
		if !begun {
			r.Close() // also when the reading panics
		}
	}()
	r.ctx = work
	r.end = func() {
		stop()
		cancel()
		end()
		s.cleaning.Store(false)
	}
	if err := r.haveListing(); err != nil {
		return nil, err
	}
	begun = true
	return r, nil
}

// Close ends the run.
func (r *AccountRestore) Close() {
	if r != nil && r.end != nil {
		r.end()
		r.end = nil
	}
}

// Listing is the reading in hand, for the run that goes on after a wait.
func (r *AccountRestore) Listing() *RestoreListing { return r.listing }

// Sent is how many adds this run sent, without those that ended with an answer
// about the account: their rows are open, and an add may be sent for them again.
func (r *AccountRestore) Sent() int { return r.sent }

// Asked is how many adds this run sent that ended as RestoreAsked: the account may
// have taken them.
func (r *AccountRestore) Asked() int { return r.asked }

// Selected is how often this run chose an item's files, or may have.
func (r *AccountRestore) Selected() int { return r.chosen }

func (r *AccountRestore) current() bool {
	return r.end != nil && !r.s.closing() && r.s.entryByID(r.e.config().ID) == r.e
}

func (r *AccountRestore) stopped() error {
	if err := cmp.Or(r.caller.Err(), r.ctx.Err()); err != nil {
		return err
	}
	if !r.current() {
		return ErrRestoreAccount
	}
	return nil
}

// haveListing reads the account unless the listing in hand still counts:
// not after an item was deleted. What it calls present is asked for again
// (present).
func (r *AccountRestore) haveListing() error {
	if l := r.listing; l != nil && l.e == r.e && l.rows < restoreListingRows && l.deletes == r.s.deletes.Load() {
		if age := r.s.now().Sub(l.at); age >= 0 && age < restoreListingAge {
			return nil
		}
	}
	r.listing = nil
	return r.list()
}

// list reads the account whole. What was sent shortly before is not
// expected in it yet (keepSendWindow).
func (r *AccountRestore) list() error {
	if err := r.s.NoteStoredPrivate(r.ctx); err != nil {
		return err
	}
	began, deletes := r.s.now(), r.s.deletes.Load()
	var ms int64
	if err := r.s.db.QueryRowContext(r.ctx, `SELECT `+store.ClockMillisSQL(store.DialectOf(r.s.db))).Scan(&ms); err != nil {
		return err
	}
	at := time.UnixMilli(ms)
	if now := r.s.now(); now.Before(at) {
		at = now // claims of a Play carry this clock
	}
	o := r.s.ObserveKeepAccount(r.ctx, r.e.config().ID, func(context.Context) (time.Time, error) { return at, nil })
	if err := r.stopped(); err != nil {
		return err
	}
	if !o.CompleteForRestore() {
		return errors.Join(ErrListIncomplete, o.Err)
	}
	if o.AccountFP != r.account {
		return ErrRestoreAccount
	}
	r.listing = &RestoreListing{e: r.e, items: listedRows(o), unread: map[string]bool{}, read: at.Add(-keepSendWindow), at: began, deletes: deletes}
	return nil
}

// sentLately reports an add of hash, other than claim own, through any
// login that may be this account, that the listing in hand may be too early
// to show. The logins are those with adds by now.
func (r *AccountRestore) sentLately(ctx context.Context, hash, own string) error {
	logins, err := r.s.claimAccounts(ctx, r.e.config().Kind)
	if err != nil {
		return err
	}
	for _, login := range logins {
		var found int
		if err := r.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM debrid_claims WHERE account_fp=? AND info_hash=? AND sent_at>=? AND state<>? AND claim_id<>?`,
			login, hash, r.listing.read.UnixMilli(), claimNotAdded, own).Scan(&found); err != nil {
			return err
		}
		if found > 0 {
			return errRestoreSentLately
		}
	}
	return nil
}

// lastLook asks again what allows an add, after its claim was stored and
// directly before it leaves: the run, the account, the setting for
// downloads and what is known of the torrent, which could all change while
// the add waited; and whether another login sent it or is about to.
func (r *AccountRestore) lastLook(ctx context.Context, hash, claim string) error {
	// The account's slot is held meanwhile.
	ctx, cancel := context.WithTimeout(ctx, lastCheckTimeout)
	defer cancel()
	if err := r.mine(ctx, hash, r.e.config().ID, r.e.accountFP(), hash); err != nil {
		return err
	}
	if r.s.acquisitions(r.e.config().Kind, hash) > 1 {
		return errRestoreTaken
	}
	return r.sentLately(ctx, hash, claim)
}

// public refuses a hash known as private by now.
func (r *AccountRestore) public(ctx context.Context, hash string) error {
	private, err := r.s.PrivateHashes(ctx, []string{hash})
	if err == nil && private[hash] {
		err = ErrRestorePrivate
	}
	return err
}

// sameAccount asks the provider whose account this is.
func (r *AccountRestore) sameAccount() error {
	return r.s.readForKeep(r.ctx, r.e, r.current, func(ctx context.Context) error {
		account, err := keepAccountNow(ctx, r.e)
		if err != nil {
			return err
		}
		if !r.current() || account != r.account {
			return ErrRestoreAccount
		}
		return nil
	})
}

// Restore puts hash back unless the account holds it. Without add it only
// goes on with an item that is there: nobody agreed to an add, or a restore
// has added the item already and it was taken away since. reason says why a row
// was not restored; stop, when set, ends the run: the account or this
// server cannot go on, whatever the row.
func (r *AccountRestore) Restore(hash, name string, add bool) (outcome RestoreOutcome, reason, stop error) {
	hash = strings.ToLower(hash)
	if err := r.stopped(); err != nil {
		return RestoreSkipped, nil, err
	}
	if out, ok := r.done[hash]; ok {
		return out.outcome, out.reason, nil
	}
	if err := r.haveListing(); err != nil {
		return RestoreSkipped, nil, err
	}
	defer func() {
		if !outcome.OpenAfter(stop) {
			r.listing.rows++
		}
	}()
	if row, ok := r.listing.items[hash]; ok {
		return r.onAccount(row, name, add)
	}
	if !add {
		return RestoreGone, errKeepItemGone, nil
	}
	lately := r.sentLately(r.ctx, hash, "")
	if errors.Is(lately, errRestoreSentLately) && r.s.now().Sub(r.listing.at) >= keepSendWindow {
		// A new listing can show by now what this one is too early for.
		r.listing = nil
		if err := r.haveListing(); err != nil {
			return RestoreSkipped, nil, err
		}
		if row, ok := r.listing.items[hash]; ok {
			return r.onAccount(row, name, add)
		}
		lately = r.sentLately(r.ctx, hash, "")
	}
	if errors.Is(lately, errRestoreSentLately) {
		return RestoreAsked, lately, nil
	} else if lately != nil {
		return RestoreSkipped, nil, lately
	}
	if err := r.public(r.ctx, hash); errors.Is(err, ErrRestorePrivate) {
		return RestorePrivate, err, nil
	} else if err != nil {
		return RestoreSkipped, nil, err
	}
	if err := r.sameAccount(); err != nil {
		return RestoreSkipped, nil, err
	}
	selected := false
	rcpt, err := r.s.AcquireForKeep(r.ctx, r.e.config().ID, KeepAdd{
		Purpose: purposeAccountRestore,
		Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: hash, Name: name},
		run:     r,
		// The item stays whether it is cached or not: this agreement decides,
		// not whether an uncached trial would be removed again.
		AllowDownload: func() bool { return r.mayDownload() == nil },
		Authorize: func(ctx context.Context, d KeepDispatch) error {
			if !d.CachedOnly || d.ClaimID == "" {
				return errRestoreRecord
			}
			return r.mine(ctx, hash, d.ProviderID, d.CredentialFP, d.InfoHash)
		},
		AuthorizeSelect: r.maySelect(hash, &selected),
	})
	if selected {
		r.chosen++
	}
	defer func() {
		if !rcpt.Sent {
			return
		}
		if KeepHeld(err) && outcome == RestoreSkipped {
			outcome = RestoreUnread // the account has it, whatever could not be read
		}
		if outcome == RestoreAsked {
			r.asked++
		} else if outcome != RestoreSkipped {
			r.sent++
		}
	}()
	if KeepHeld(err) && !r.reread[hash] {
		// The account has it after all: added since the listing, or under an
		// item an earlier answer meant. A new listing names it.
		r.reread[hash], r.listing = true, nil
		if err := r.haveListing(); err != nil {
			return RestoreSkipped, err, err
		}
		if row, ok := r.listing.items[hash]; ok {
			return r.onAccount(row, name, !rcpt.Sent)
		}
	}
	outcome, reason, stop = r.result(r.outcome(hash, name, rcpt, selected, err))
	if (rcpt.Sent || rcpt.ItemID != "") && !outcome.OpenAfter(stop) {
		r.done[hash] = restoredRow{outcome, reason}
	}
	return outcome, reason, stop
}

// mine allows a request of the row's own add: the run goes on, the account
// is the same, it may download, and the torrent is not known as private.
func (r *AccountRestore) mine(ctx context.Context, hash, provider, login, asked string) error {
	if err := r.stopped(); err != nil {
		return err
	}
	if provider != r.e.config().ID || login != r.e.accountFP() || asked != hash {
		return ErrRestoreAccount
	}
	if err := r.mayDownload(); err != nil {
		return err
	}
	return r.public(ctx, hash)
}

// maySelect is mine for a file selection; selected says that one may have
// left.
func (r *AccountRestore) maySelect(hash string, selected *bool) func(context.Context, KeepSelection) error {
	return func(ctx context.Context, d KeepSelection) error {
		err := r.mine(ctx, hash, d.ProviderID, d.CredentialFP, d.InfoHash)
		*selected = *selected || err == nil
		return err
	}
}

// onAccount answers for a hash the account lists. An item a restore added
// is read now, and gets its files chosen when they are not; anybody else's
// is left as it is, and read only when the listing does not know its state.
func (r *AccountRestore) onAccount(row ObservedItem, name string, add bool) (RestoreOutcome, error, error) {
	claim := ""
	if r.selects() && row.State != ObservedFinished && !row.State.Failed() {
		var err error
		if claim, err = r.s.restoreClaim(r.ctx, r.e.accountFP(), row); err != nil {
			return RestoreSkipped, err, err
		}
	}
	sent := claim != "" || r.listing.unread[row.Hash]
	if !sent && row.State != ObservedUnknown {
		switch {
		case row.State == ObservedFinished:
			return r.present(row, name, add)
		case row.State.Failed():
			return RestoreFailed, errRestoreFailed, nil
		case row.State == ObservedAwaitSelection:
			return RestoreWaiting, errRestoreNotOurs, nil
		}
		return RestoreUnfinished, errRestoreUnfinished, nil
	}
	gone := func(outcome RestoreOutcome, err error) (RestoreOutcome, error) {
		if outcome == RestoreUnclear && errors.Is(err, errKeepItemGone) && !add {
			outcome = RestoreGone
		}
		return outcome, err
	}
	outcome, err := gone(r.judge(row, name, sent, false, nil))
	if claim == "" || outcome != RestoreChoosing || r.listing.items[row.Hash].State != ObservedAwaitSelection {
		return r.result(outcome, err)
	}
	if err := r.public(r.ctx, row.Hash); errors.Is(err, ErrRestorePrivate) {
		return RestoreWaiting, err, nil
	} else if err != nil {
		return RestoreChoosing, err, err
	}
	if err := r.sameAccount(); err != nil {
		return RestoreChoosing, err, err
	}
	selected := false
	err = r.s.ResumeKeepSelection(r.ctx, r.e.config().ID, KeepResume{
		ClaimID: claim, CredentialFP: r.e.accountFP(), ItemID: row.ID, run: r,
		Release:         core.Release{Protocol: core.ProtocolTorrent, InfoHash: row.Hash, Name: name},
		AllowDownload:   func() bool { return r.mayDownload() == nil },
		AuthorizeSelect: r.maySelect(row.Hash, &selected),
	})
	if selected {
		r.chosen++
	}
	outcome, reason, stop := r.result(gone(r.judge(row, name, true, selected, err)))
	if !outcome.OpenAfter(stop) {
		r.done[row.Hash] = restoredRow{outcome, reason}
	}
	return outcome, reason, stop
}

// selects reports a provider where an added item waits for its files to be
// chosen.
func (r *AccountRestore) selects() bool { return keepSelects(r.e.config().Kind) }

// keepSelects reports that an item there can have a part of its torrent's files.
func keepSelects(kind string) bool { return kind == config.DebridRealDebrid }

// present answers for an item the listing shows as finished, by the item as
// it is now. Where it is not, the account is read once more.
func (r *AccountRestore) present(row ObservedItem, name string, add bool) (RestoreOutcome, error, error) {
	got := r.s.LookupKeepItem(r.ctx, r.e.config().ID, r.e.accountFP(), ObservedTorrent, row.ID)
	switch {
	case got.Answer == KeepPresent && got.Hash == row.Hash && got.State == ObservedFinished:
		if inPart(got.files, row.Hash, name) {
			return RestorePartial, ErrRestorePartial, nil
		}
		return RestorePresent, nil, nil
	case got.Answer == KeepUnknown && (passing(got.Err) || restoreStops(got.Err) || r.stopped() != nil):
		return RestoreSkipped, got.Err, cmp.Or(r.stopped(), got.Err)
	case got.Answer == KeepUnknown || r.reread[row.Hash]:
		return RestoreUnclear, cmp.Or(got.Err, errKeepLookupAnswer), nil
	}
	r.reread[row.Hash], r.listing = true, nil
	if err := r.haveListing(); err != nil {
		return RestoreSkipped, err, err
	}
	return r.Restore(row.Hash, name, add)
}

// result settles a row's outcome with the error its steps ended with. It is the
// one table of what an error means. An answer about the account (a limit, a login, no
// room) leaves the row open, also of an add that was sent. One that was refused
// (RestoreUnavailable) made no item: it is as if it had not been sent, except that an
// error without a place here is then an answer about the torrent.
func (r *AccountRestore) result(outcome RestoreOutcome, err error) (RestoreOutcome, error, error) {
	if needsAgreement(err) {
		err = fmt.Errorf("%w: %w", ErrRestoreDownloads, err)
	}
	refused := outcome == RestoreUnavailable
	if refused {
		outcome = RestoreSkipped
	}
	restored := outcome == RestoreAdded || outcome == RestorePresent
	if !restored && err == nil {
		err = errKeepLookupAnswer
	}
	switch {
	case restored && !restoreStops(err):
		err = nil // the item is there, whatever a later step made of it
	case outcome == RestoreUnread, outcome == RestoreChoosing, outcome == RestoreAsked:
		stop := r.stopped()
		if stop == nil && (passing(err) || restoreStops(err)) {
			stop = err
		} else if stop == nil && takesNothing(err) {
			stop = restoreWait{err}
		}
		return outcome, err, stop
	case outcome != RestoreSkipped || restoreStops(err):
	case errors.Is(err, context.Canceled) && r.stopped() == nil:
		return outcome, errRestoreTaken, errRestoreTaken
	case passing(err):
		return outcome, err, err // nothing was sent: the run waits, the row stays open
	case errors.Is(err, ErrRestorePrivate), errors.Is(err, errKeepPrivate), errors.Is(err, core.ErrPrivateUncached):
		outcome, err = RestorePrivate, ErrRestorePrivate
	case errors.Is(err, errKeepUnconfirmed), errors.Is(err, errRDAddUnconfirmed), errors.Is(err, errRestoreSentLately):
		outcome = RestoreAsked
	case KeepHeld(err):
		outcome = RestoreUnclear
	case takesNothing(err), !refused && obstructed(err):
		return outcome, err, cmp.Or[error](r.stopped(), restoreWait{err})
	case errors.Is(err, core.ErrNotCached):
		outcome = RestoreUnavailable
	case errors.Is(err, core.ErrReleaseRejected):
		outcome = RestoreRefused
	case refused:
		outcome = RestoreUnavailable
	default:
		return outcome, err, cmp.Or(r.stopped(), err) // no answer about the torrent: the row stays open
	}
	if serr := r.stopped(); serr != nil {
		return outcome, err, serr
	}
	if restoreStops(err) {
		return outcome, err, err
	}
	return outcome, err, nil
}

// judge says what became of an item of the account, by the item itself, whatever
// the add's own steps (err) made of it: a finished item that answers to the
// hash is restored, unless somebody chose only part of its files. sent: this
// restore added it, or may have. Anybody else's is left as it is. selected:
// a file selection may have left. The error is err, or why the item could not
// be read.
//
// Where files of its own item have to be chosen, nothing is final as long as
// no choice was sent: a reading that failed, a provider that still reads the
// torrent and a selection that something held back all leave the row open.
func (r *AccountRestore) judge(row ObservedItem, name string, sent, selected bool, err error) (RestoreOutcome, error) {
	hash := row.Hash
	got := r.s.LookupKeepItem(r.ctx, r.e.config().ID, r.e.accountFP(), row.Kind, row.ID)
	known := got.Answer == KeepPresent && got.Hash == hash
	state := ObservedUnknown
	if known {
		state = got.State
	}
	if known || got.Answer == KeepUnknown {
		r.listing.items[hash] = ObservedItem{Kind: row.Kind, Hash: hash, ID: row.ID, State: state}
	}
	delete(r.listing.unread, hash)
	unsent := sent && r.selects() && !selected
	switch {
	case known && state == ObservedFinished:
		if inPart(got.files, hash, name) {
			if !restoreStops(err) {
				err = ErrRestorePartial
			}
			return RestorePartial, err
		}
		if sent {
			return RestoreAdded, err
		}
		return RestorePresent, err
	case known && state.Failed():
		return RestoreFailed, cmp.Or(err, errRestoreFailed)
	case known && state == ObservedAwaitSelection && !sent:
		return RestoreWaiting, cmp.Or(err, errRestoreNotOurs)
	case known && state == ObservedAwaitSelection && errors.Is(err, ErrRestorePrivate):
		return RestoreWaiting, ErrRestorePrivate
	case known && state == ObservedAwaitSelection && !errors.Is(err, ErrBlockedFile) && (unsent || err == nil || passing(err) || restoreStops(err) || r.stopped() != nil):
		return RestoreChoosing, cmp.Or(err, errRestoreChoice)
	case known && got.converting && unsent:
		return RestoreChoosing, errRestoreConverting
	case known:
		return RestoreUnfinished, cmp.Or(err, errRestoreUnfinished)
	case got.Answer == KeepUnknown && !sent && (passing(got.Err) || restoreStops(got.Err) || r.stopped() != nil):
		return RestoreSkipped, got.Err // as present says it
	case got.Answer == KeepUnknown && !sent:
		return RestoreUnclear, cmp.Or(err, got.Err)
	case got.Answer == KeepUnknown && (unsent || passing(got.Err) || restoreStops(got.Err) || r.stopped() != nil):
		r.listing.unread[hash] = true
		return RestoreUnread, got.Err
	case got.Answer == KeepGone:
		if err != nil {
			return RestoreUnclear, fmt.Errorf("%w: %w", errKeepItemGone, err)
		}
		return RestoreUnclear, errKeepItemGone
	}
	return RestoreUnclear, err
}

func (r *AccountRestore) outcome(hash, name string, rcpt KeepReceipt, selected bool, err error) (RestoreOutcome, error) {
	switch {
	case rcpt.ItemID != "":
		return r.judge(ObservedItem{Kind: ObservedTorrent, Hash: hash, ID: rcpt.ItemID}, name, rcpt.Sent, selected, err)
	case rcpt.QueueID != "":
		return RestoreUnfinished, err
	case KeepHeld(err):
		return RestoreUnclear, err // it is there, and no listing shows it
	case !rcpt.Sent:
		return RestoreSkipped, err
	case rcpt.Outcome == KeepRejected:
		return RestoreUnavailable, err
	case !unanswered(err) && (passing(err) || restoreStops(err) || takesNothing(err) || needsAgreement(err)):
		return RestoreAsked, err
	}
	return RestoreUnclear, err
}

// unanswered reports a request whose answer never came.
func unanswered(err error) bool {
	return errors.Is(err, ErrTransport) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// restoreStops reports an error of the account or of this server. Any
// other is the row's own.
func restoreStops(err error) bool {
	if errors.Is(err, errKeepMarked) || KeepHeld(err) {
		return false
	}
	var wait *core.SourceCooldownError
	for _, stop := range []error{ErrAuth, ErrRateLimited, core.ErrDebridThrottled, core.ErrDebridAddPaced, core.ErrStoredLimit,
		core.ErrWaitingForSlot, ErrKeepAddsOff, errAddsPaused, errKeepClosed, ErrRestoreAccount, ErrRestoreDownloads, errRestoreRecord} {
		if errors.Is(err, stop) {
			return true
		}
	}
	return errors.As(err, &wait)
}

// needsAgreement reports downloads that nobody allowed.
func needsAgreement(err error) bool {
	return errors.Is(err, errKeepTrialStays) || errors.Is(err, errKeepDownloadOff) && !errors.Is(err, errKeepPrivate)
}

// takesNothing reports an account that takes nothing at the moment.
func takesNothing(err error) bool {
	return errors.Is(err, core.ErrDownloadLimit) || errors.Is(err, core.ErrDownloadPaused) || errors.Is(err, errRDAddPaused)
}

// obstructed reports an add that sent nothing for a reason that is not the
// torrent's and may be gone soon: the account or an item could not be read.
func obstructed(err error) bool {
	for _, w := range []error{ErrListIncomplete, errListUnsettled, errKeepLookupAnswer, core.ErrForegroundOnly, core.ErrSourceUnavailable,
		errClaimBusy, ErrGone, errKeepItemGone, errKeepItemFailed} {
		if errors.Is(err, w) {
			return true
		}
	}
	return false
}

// restoreWait is an error that only makes the run wait. The same error can
// mean more elsewhere: a listing that cannot be read ends the run.
type restoreWait struct{ error }

func (w restoreWait) Unwrap() error { return w.error }

// RestoreRetry is when to go on after a wait that names no time.
const RestoreRetry = 30 * time.Second

// passing reports an error that says nothing about an item or an account
// and goes by itself: a pause or a pace, the provider's or Ether's own, a
// Play on the account, or a request that got no answer. The caller must
// know that nothing was sent.
func passing(err error) bool {
	if err == nil || errors.Is(err, errKeepMarked) || KeepHeld(err) || errors.Is(err, ErrAuth) || errors.Is(err, context.Canceled) {
		return false
	}
	for _, w := range []error{ErrRateLimited, core.ErrBudgetExhausted, core.ErrDebridThrottled, core.ErrDebridAddPaced, core.ErrWaitingForSlot,
		errBackgroundUndecided, ErrTransport, context.DeadlineExceeded} {
		if errors.Is(err, w) {
			return true
		}
	}
	var paused *entryPausedError
	return errors.As(err, &paused) || !core.SourceRetryAt(err).IsZero()
}

// RestoreGoesOn reports an error that only makes a restore wait, and until
// when.
func RestoreGoesOn(err error, now time.Time) (time.Time, bool) {
	var wait restoreWait
	if !passing(err) && !errors.As(err, &wait) {
		return time.Time{}, false
	}
	at := core.SourceRetryAt(err)
	var paused *entryPausedError
	if errors.As(err, &paused) {
		at = paused.until
	}
	var limited *rateLimitError
	if at.IsZero() && errors.As(err, &limited) && limited.retryAfter > 0 {
		at = now.Add(limited.retryAfter)
	}
	if !at.After(now) {
		at = now.Add(RestoreRetry)
	}
	return at, true
}

// restoresAccount reports work of the account restore, by the claim it is
// done for or by the add under way.
func restoresAccount(ctx context.Context, a *claimAttempt) bool {
	if a != nil && a.scope != nil && a.scope.purpose == purposeAccountRestore {
		return true
	}
	t := keepTicketOf(ctx)
	return t != nil && t.purpose == purposeAccountRestore
}

// chooseRestored is choose, except that an item without a main video is
// wanted whole. Of a list that is not complete nobody can say that.
func (t *keepTicket) chooseRestored(choose func([]File) (File, error)) func([]File) (File, error) {
	return func(files []File) (File, error) {
		f, err := choose(files)
		if err == nil || len(files) == 0 || errors.Is(err, ErrFilesIncomplete) {
			return f, err
		}
		t.mu.Lock()
		t.everyFile = true
		t.mu.Unlock()
		for _, f := range files {
			if f.selected {
				return f, nil
			}
		}
		return files[0], nil
	}
}

func (t *keepTicket) wantsEveryFile() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.everyFile
}

// inPart reports a finished Real-Debrid item of which a file is not selected
// that a restore under this name would ask for. No files, or none selected,
// are files that could not be read, which says nothing.
func inPart(files []File, hash, name string) bool {
	if !slices.ContainsFunc(files, func(f File) bool { return f.selected }) {
		return false
	}
	wanted := rdEveryFile(files)
	if chosen, err := KeepChoose(files, core.Release{Protocol: core.ProtocolTorrent, InfoHash: hash, Name: name}, nil); err == nil {
		wanted = rdSelection(files, chosen)
	}
	ids := strings.Split(wanted, ",")
	return slices.ContainsFunc(files, func(f File) bool { return !f.selected && slices.Contains(ids, f.ID) })
}

func rdEveryFile(files []File) string {
	ids := make([]string, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	return strings.Join(ids, ",")
}

// sendStored is send for the account restore: the row is stored, with the
// database's time, before the add may leave. No row, no add. It holds the
// account's slot meanwhile, so it gives up as soon as a Play waits there.
func (a *claimAttempt) sendStored(ctx context.Context, waiting func() bool) error {
	if a == nil || a.scope.w == nil {
		return errRestoreRecord
	}
	s := a.scope
	a.mu.Lock()
	if a.sent {
		a.mu.Unlock()
		return errRestoreRecord
	}
	a.sent = true
	a.state = claimSent
	a.sentAt = s.now()
	a.lane = laneOf(ctx).Lane.String()
	args := []any{a.id, s.providerID, s.kind, s.accountFP, s.hash, s.nodeID, s.installID,
		a.lane, a.site, s.purpose, boolInt(s.cachedOnly), claimSent}
	a.mu.Unlock()
	done := make(chan error, 1)
	query := strings.TrimSuffix(claimInsert, "?)") + store.ClockMillisSQL(store.DialectOf(s.w.db)) + ")"
	a.write("insert", query, func(err error) {
		a.inserted(err)
		done <- err
	}, args...)
	late, look, stop := restoreClaimTimers()
	defer stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("%w: %w", errRestoreRecord, err)
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-late:
			return errRestoreRecord
		case <-look:
			if waiting != nil && waiting() {
				return errKeepPlayWaiting
			}
		}
	}
}

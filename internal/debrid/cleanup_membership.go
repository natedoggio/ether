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

// CleanupReason names why an account item may not go, as a code. Every reason
// keeps the item, but for CleanupUsedBefore where the owner set it aside.
type CleanupReason string

const (
	CleanupPlaying     CleanupReason = "open"
	CleanupLeased      CleanupReason = "lease"
	CleanupAcquiring   CleanupReason = "being_added"
	CleanupPending     CleanupReason = "download_pending"
	CleanupOpenClaim   CleanupReason = "not_settled"
	CleanupUnclearSend CleanupReason = "unclear_send"
	CleanupRemoving    CleanupReason = "being_removed"
	CleanupKept        CleanupReason = "kept"
	CleanupPinned      CleanupReason = "pinned"
	CleanupChosen      CleanupReason = "chosen"
	CleanupImport      CleanupReason = "import_pending"
	// CleanupWanted: Keep is about to take it for a title.
	CleanupWanted CleanupReason = "wanted"
	// CleanupSeen: a search of a job that is still open looked at it and could not use it. By
	// its record it may be of the title in a way that no name tells.
	CleanupSeen CleanupReason = "seen_by_search"
	// CleanupLooking: by its name it may be of a title that Keep has no ready copy of.
	CleanupLooking CleanupReason = "looked_for"
	// CleanupUnread: any item may be of a title whose names are being loaded.
	CleanupUnread CleanupReason = "names_unread"
	// CleanupPrivate: its hash alone would not bring it back.
	CleanupPrivate CleanupReason = "private"
	CleanupRecent  CleanupReason = "too_new"
	CleanupUndated CleanupReason = "no_add_time"
	CleanupState   CleanupReason = "not_finished"
	// CleanupFiles: found by the removal, never by the listing. A previewed
	// row has not been checked for it.
	CleanupFiles CleanupReason = "files_unreadable"
	// CleanupStays: found by RemoveDuplicate only: no other copy makes up
	// for this one.
	CleanupStays CleanupReason = "copy_that_stays"
	// CleanupKeptCopy: Keep holds this hash as another item, which is there and
	// finished as well. Without that one this is what the title has: CleanupKept.
	CleanupKeptCopy CleanupReason = "copy_of_kept"
	// CleanupKeptUnread: as CleanupKeptCopy, by a listing of an account whose items can
	// have a part of their torrent's files each. This one may have files that the kept one
	// lacks, and nobody has read them, so it stays.
	CleanupKeptUnread CleanupReason = "copy_of_kept_unread"
	// CleanupUsedBefore: Ether added or opened the item once and nothing of
	// that is still open. Where nothing else keeps an item, the owner can set
	// this aside for it (CleanupChoice.Used).
	CleanupUsedBefore CleanupReason = "used_before"
	// CleanupKeptBefore: a kept title had it once and none has it now. It may
	// go back to it. The owner sets it aside in the same way.
	CleanupKeptBefore CleanupReason = "kept_before"
)

// Liftable reports a reason that is looked for only where no other keeps the
// item. All others are final.
func (r CleanupReason) Liftable() bool {
	return r == CleanupKeptCopy || r == CleanupUsedBefore || r == CleanupKeptBefore
}

// CleanupUse is every reason found for one item; none means it may go. The
// liftable reasons are looked for only where no final one was found; that
// Keep holds the item is always said.
type CleanupUse struct{ Reasons []CleanupReason }

func (u CleanupUse) Protected() bool { return len(u.Reasons) > 0 }

// passes reports a row that is protected only by something under way: a
// removal (as right after another copy was removed), an add or a use, with
// the records an add leaves until it is settled. That ends by itself, so it
// decides nothing: the row can be asked for again.
func (u CleanupUse) passes() bool {
	under := false
	for _, why := range u.Reasons {
		switch why {
		case CleanupRemoving, CleanupAcquiring, CleanupPlaying:
			under = true
		case CleanupOpenClaim, CleanupPending:
		default:
			return false
		}
	}
	return under
}

// OnlyUsed reports an item that nothing keeps but that it was used or kept before.
func (u CleanupUse) OnlyUsed() bool {
	return u.Protected() && !slices.ContainsFunc(u.Reasons, func(r CleanupReason) bool { return r != CleanupUsedBefore && r != CleanupKeptBefore })
}

func (u *CleanupUse) add(why CleanupReason) {
	if !slices.Contains(u.Reasons, why) {
		u.Reasons = append(u.Reasons, why)
	}
}

func (u CleanupUse) final() bool {
	return slices.ContainsFunc(u.Reasons, func(r CleanupReason) bool { return !r.Liftable() })
}

// cleanupIndex collects reasons by torrent id and by hash, for the listed
// items only. A record that names both protects both: a stored id can be
// out of date and must not hide its hash. No record is ruled out by its
// account, since two logins can open the same one.
type cleanupIndex struct{ ids, hashes map[string]*CleanupUse }

func newCleanupIndex(rows []ObservedItem) cleanupIndex {
	x := cleanupIndex{map[string]*CleanupUse{}, map[string]*CleanupUse{}}
	for _, r := range rows {
		if r.Kind == ObservedTorrent {
			x.ids[r.ID] = &CleanupUse{}
		}
		x.hashes[r.Hash] = &CleanupUse{}
	}
	return x
}

func (x cleanupIndex) add(id, hash string, why CleanupReason) {
	if u := x.ids[id]; u != nil {
		u.add(why)
	}
	if u := x.hashes[normalizeBareHash(hash)]; u != nil {
		u.add(why)
	}
}

func (x cleanupIndex) use(r ObservedItem) (out CleanupUse) {
	if r.Kind == ObservedTorrent {
		for _, why := range x.ids[r.ID].Reasons {
			out.add(why)
		}
	}
	for _, why := range x.hashes[r.Hash].Reasons {
		out.add(why)
	}
	return out
}

// CleanupImportError is ErrCleanupImport with the imports it is about, so that a person
// can finish or stop them.
type CleanupImportError struct{ Imports []ImportUnderWay }

// ImportUnderWay is an import of titles: the connection's id and name, and its state
// "reading", "ready" (for a person's confirmation), "running" or "ending" (it was stopped).
type ImportUnderWay struct{ Connection, Name, State string }

func (e *CleanupImportError) Error() string { return ErrCleanupImport.Error() + ": " + e.Words() }

// Words says of each import where it stands and what ends it.
func (e *CleanupImportError) Words() string {
	var each []string
	for _, i := range e.Imports {
		what := map[string]string{
			"reading": "is being read and can be stopped",
			"ready":   "waits to be confirmed or stopped",
			"running": "looks for its titles' copies and can be stopped",
			"ending":  "was stopped and binds what it has kept, which needs Keep switched on",
		}[i.State]
		each = append(each, fmt.Sprintf("The one from %q %s.", cmp.Or(i.Name, i.Connection), cmp.Or(what, "is under way")))
	}
	return strings.Join(each, " ")
}

func (e *CleanupImportError) Unwrap() error { return ErrCleanupImport }

// CleanupSources must supply fresh records on every call. DatabaseTime is
// the shared Keep store clock. No callback may use a snapshot from before
// the removal record. A removal asks about its one item while it holds the
// account's slot and has two seconds for all of it (ErrCleanupSlow), so for
// one hash each has the database find the item and reads nothing of the
// others. Whole tables are read for a preview alone.
type CleanupSources struct {
	DatabaseTime func(context.Context) (time.Time, error)
	// Choices supplies the current cache and resolver pins (strict and
	// preferred) and owner choices that name one of the hashes, and every one
	// that names no torrent hash. A version that a viewer remembers gives way
	// by itself, so one that names no hash is left out on purpose: it stops no
	// clean-up.
	Choices func(ctx context.Context, hashes []string) (pins, choices []core.Release, err error)
	// Kept says what Keep knows of torrents without an item. While it cannot tell (an
	// import is under way) it is an error. What takes long to read may be kept from one
	// question to the next of the same reading, and no longer. Reading 0 is a preview's
	// one question: nothing is kept of it, and it holds up no other.
	Kept func(ctx context.Context, reading uint64, items []KeptItem) (KeptNames, error)
	// Held is Keep's protection (KeepProtected) for many items at once, in
	// their order.
	Held func(ctx context.Context, items []KeepRemoval) ([]bool, error)
}

// KeptItem is an item that Keep is asked about by its hash and names.
type KeptItem struct {
	Hash, Name string
	Files      []KeepFile // where they were read
	// Goes: it is about to be removed. Its names are asked in the way that finds most, which
	// is too slow for a whole list.
	Goes bool
}

// cleanupReading is one reading of CleanupSources.Kept: a preview, which is 0, or all removals
// that follow it. goes: this is a removal, and files are those of the only row that is asked about.
type cleanupReading struct {
	number uint64
	goes   bool
	files  []KeepFile
	// replaced: it is the removal of a replaced copy, which no switch of the clean-up is about.
	replaced bool
}

// KeptNames is what Keep knows of torrents without an item.
type KeptNames struct {
	Wanted  map[string]bool // by hash: named for a title that is to have it
	Seen    map[string]bool // by hash: a search that is not over looked at it
	Left    map[string]bool // by hash: left by the last title that had it
	Looking []bool          // by place: named as a title that has no ready copy
	Unread  bool            // not all names of those titles are known yet
	Unnamed CleanupUnnamed
}

// CleanupUnnamed counts the titles that Keep still looks for and that their names do not
// protect in full: what belongs to one under a name nobody here knows is found by its hash
// alone.
type CleanupUnnamed struct {
	Nameless    int // of these no name is known
	PartlyNamed int // these may have more than are known
}

var (
	ErrCleanupUnavailable = errors.New("debrid: account clean-up unavailable")
	// ErrCleanupCluster: a node sees only its own open files.
	ErrCleanupCluster = fmt.Errorf("%w: not available in a cluster, where another node may be using an item", ErrCleanupUnavailable)
	// ErrCleanupOff: the owner has not turned the clean-up on, or turned it off.
	ErrCleanupOff = fmt.Errorf("%w: it is switched off", ErrCleanupUnavailable)
	// ErrCleanupNotReady: an index the checks read is still being built.
	ErrCleanupNotReady = fmt.Errorf("%w: the database upgrade is not finished", ErrCleanupUnavailable)
	// ErrCleanupNoKeep: nothing can say what Keep holds.
	ErrCleanupNoKeep = fmt.Errorf("%w: kept items cannot be checked", ErrCleanupUnavailable)
	// ErrCleanupPins: the pins of the disk cache cannot all be read.
	ErrCleanupPins = fmt.Errorf("%w: the pins of the disk cache cannot be read", ErrCleanupUnavailable)
	// ErrCleanupSlow: the records of what is in use were not read in time. It is
	// no wait: with as many records the next try takes as long.
	ErrCleanupSlow = fmt.Errorf("%w: what is in use could not be read in time", ErrCleanupUnavailable)
	// ErrCleanupImport: an import may still find any item to be a title's copy.
	ErrCleanupImport = fmt.Errorf("%w: an import of titles is under way", ErrCleanupUnavailable)
	// errCleanupBusy: a lock the checks take was not free, or another
	// clean-up or a restore runs. It passes by itself.
	errCleanupBusy = fmt.Errorf("%w: in use at the moment: %w", ErrCleanupUnavailable, core.ErrWaitingForSlot)
	// ErrCleanupUnsupported: no clean-up can be made of this service's accounts.
	ErrCleanupUnsupported = fmt.Errorf("debrid: no account clean-up for this service: %w", ErrUnsupported)
	// ErrCleanupUnknownPin: a pin or choice names no torrent that can be compared.
	ErrCleanupUnknownPin = fmt.Errorf("%w: a pinned release names no torrent hash", ErrCleanupUnavailable)
)

// CleanupPinError names the release behind ErrCleanupUnknownPin.
type CleanupPinError struct{ Name string }

func (e *CleanupPinError) Error() string { return ErrCleanupUnknownPin.Error() + ": " + e.Name }

func (e *CleanupPinError) Unwrap() error { return ErrCleanupUnknownPin }

const (
	// Until an add settles, the listing can disagree with the requested
	// hash. Allow the full queued download window for the item to appear.
	cleanupMinAge = queuedTTL
	// cleanupClockMargin covers clocks that disagree: the provider's, the
	// database's and this server's.
	cleanupClockMargin = 5 * time.Minute
)

// CanCleanup says why no clean-up of an account can be made now, nil when one
// can. Without an account it says why none can be made at all.
func (s *Service) CanCleanup(ctx context.Context, providerID string) error {
	if err := s.cleanupReady(ctx); err != nil || providerID == "" {
		return err
	}
	_, err := s.cleanupAccount(providerID)
	return err
}

// cleanupAccount is the only account in use with this id, if its items can be
// removed.
func (s *Service) cleanupAccount(providerID string) (*entry, error) {
	e, err := s.oneAccount(providerID)
	if err == nil && !cleanupRemoves(e.config().Kind) {
		err = ErrCleanupUnsupported
	}
	return e, err
}

// cleanupReady refuses a clean-up the owner did not turn on, and one that
// could not see every use. The preview asks it, and every removal before each
// of its checks. Whether it is still the same switching on, a preview knows
// (CleanupPreview.turn) and the last step before a delete asks (ownerSends).
func (s *Service) cleanupReady(ctx context.Context) error {
	if s.cleanupTurn.Load()%2 == 0 {
		return ErrCleanupOff
	}
	return s.removalsReady(ctx)
}

// removalsReady refuses a removal that could not see every use of its item.
func (s *Service) removalsReady(ctx context.Context) error {
	if s.clusterNode() != nil {
		return ErrCleanupCluster
	}
	if s.db == nil || s.claims == nil {
		return ErrCleanupUnavailable
	}
	if s.keepProtection() == nil {
		return ErrCleanupNoKeep
	}
	for _, version := range []int{12, 14, 15} {
		ready, err := store.Applied(ctx, s.db, "debrid", version)
		if err != nil {
			return err
		}
		if !ready {
			return ErrCleanupNotReady
		}
	}
	return nil
}

// cleanupRows is the one rule for a removal the owner asked for, and for that of
// a replaced copy: the preview, and both checks of a removal, ask it. It returns one result per
// row, in order, and an error when anything could not be read. claim is the
// removal's own record, which is no reason. beside are finished copies of the
// rows' torrents that are on the account now and are not among the rows. No
// provider reads.
//
// It asks what automatic removal asks (claims of others, recorded
// adoptions, Keep's protection), of every account, and adds what matters
// for an item of unknown history. Every question about the rows is asked in
// batches, by hash or id. A removal asks twice: after its record committed
// and where the delete leaves.
//
// used is the owner's word, from the confirmation of this very row, that it may
// go although it was used or kept before (CleanupUse.OnlyUsed). It sets nothing else
// aside.
//
// What Keep has, the pins and the choices are read last. One written between that
// read and the delete is not locked out.
func (s *Service) cleanupRows(ctx context.Context, o Observation, beside []ObservedItem, src CleanupSources, claim string, used bool, reading cleanupReading) (uses []CleanupUse, unnamed CleanupUnnamed, err error) {
	ready := s.cleanupReady
	if reading.replaced {
		ready = s.removalsReady
	}
	if err := ready(ctx); err != nil {
		return nil, unnamed, err
	}
	e, err := s.cleanupAccount(o.ProviderID)
	if errors.Is(err, ErrAccountAmbiguous) {
		return nil, unnamed, err
	}
	if err != nil || o.Err != nil || o.Coverage != CoverageComplete || !o.CanShowPresence() || o.whole == nil || !o.whole.complete() ||
		e.accountFP() != o.CredentialFP || e.config().Kind != o.Kind || claim == "" ||
		src.DatabaseTime == nil || src.Choices == nil || src.Kept == nil || src.Held == nil || len(o.Rows) > keepListMaxRows {
		return nil, unnamed, ErrCleanupUnavailable
	}
	at, err := src.DatabaseTime(ctx)
	if err != nil {
		return nil, unnamed, err
	}
	if at.IsZero() {
		return nil, unnamed, ErrCleanupUnavailable
	}
	// The earlier clock, less a margin: a use ends late, an add ages late.
	if local := s.now(); local.Before(at) {
		at = local
	}
	at = at.Add(-cleanupClockMargin)
	x := newCleanupIndex(o.Rows)
	hashes, items := make([]string, len(o.Rows)), make([]KeptItem, len(o.Rows))
	for i, r := range o.Rows {
		hashes[i], items[i] = r.Hash, KeptItem{r.Hash, o.Display[r].Name, reading.files, reading.goes}
	}
	if err := s.cleanupPacers(x, at); err != nil {
		return nil, unnamed, err
	}
	if err := s.cleanupStored(ctx, o.Rows, x, at, claim); err != nil {
		return nil, unnamed, err
	}
	private, err := s.PrivateHashes(ctx, hashes)
	if err != nil {
		return nil, unnamed, err
	}
	for hash := range private {
		x.add("", hash, CleanupPrivate)
	}
	if !s.cleanupLocal(x) {
		return nil, unnamed, errCleanupBusy
	}
	known, err := src.Kept(ctx, reading.number, items)
	if err != nil {
		return nil, unnamed, err
	}
	if len(known.Looking) != len(items) {
		return nil, unnamed, ErrCleanupUnavailable
	}
	for hash := range known.Wanted {
		x.add("", hash, CleanupWanted)
	}
	for hash := range known.Seen {
		x.add("", hash, CleanupSeen)
	}
	past := newCleanupIndex(o.Rows)
	if !used {
		for hash := range known.Left {
			past.add("", hash, CleanupKeptBefore)
		}
		if err := s.cleanupPast(ctx, o, past); err != nil {
			return nil, unnamed, err
		}
	}
	there := slices.Concat(o.Rows, beside)
	kept, err := s.cleanupKept(ctx, e, there, src, claim)
	if err != nil {
		return nil, unnamed, err
	}
	if err := x.choices(ctx, src, hashes); err != nil {
		return nil, unnamed, err
	}
	// What another item is beside the kept one, if that is there and finished. Where an
	// item can have a part of the files only a removal has read both (beside).
	copies := map[string]CleanupReason{}
	for i, r := range there {
		if kept[i] == CleanupKept && r.State == ObservedFinished && !o.Contradicted(r) {
			if copies[r.Hash] = CleanupKeptCopy; i < len(o.Rows) && keepSelects(e.config().Kind) {
				copies[r.Hash] = CleanupKeptUnread
			}
		}
	}
	out := make([]CleanupUse, len(o.Rows))
	for i, r := range o.Rows {
		out[i] = x.use(r)
		if known.Looking[i] {
			out[i].add(CleanupLooking)
		} else if known.Unread {
			out[i].add(CleanupUnread)
		}
		if !cleanupTarget(e, r) || o.Contradicted(r) {
			out[i].add(CleanupState)
		}
		switch added := o.Display[r].Added; {
		case added.Unix() <= 0:
			out[i].add(CleanupUndated)
		case added.After(at.Add(-cleanupMinAge)):
			out[i].add(CleanupRecent)
		}
		if kept[i] == CleanupKeptCopy {
			kept[i] = cmp.Or(copies[r.Hash], CleanupKept)
		}
		if kept[i] == CleanupKept || kept[i] == CleanupKeptUnread {
			out[i].add(kept[i])
		}
		if out[i].final() {
			continue
		}
		for _, why := range past.use(r).Reasons {
			out[i].add(why)
		}
		if kept[i] != "" {
			out[i].add(kept[i])
		}
	}
	if !o.Current() || ctx.Err() != nil {
		return nil, unnamed, ErrCleanupUnavailable
	}
	return out, known.Unnamed, nil
}

// cleanupPast finds what Ether once added, opened or remembered: every
// claim under any credential of this kind, whatever the item was then, and
// every torrent record of the hash, whatever id it names. What is still
// open has its own reason; what is found beyond it is past.
func (s *Service) cleanupPast(ctx context.Context, o Observation, past cleanupIndex) error {
	accounts, err := s.claimAccounts(ctx, o.Kind)
	if err != nil {
		return err
	}
	read := func(byID bool, query string, args []any) error {
		return s.readStored(ctx, func(rows *sql.Rows) error {
			var found string
			if err := rows.Scan(&found); err != nil {
				return err
			}
			if byID {
				past.add(found, "", CleanupUsedBefore)
			} else {
				past.add("", found, CleanupUsedBefore)
			}
			return nil
		}, query, args...)
	}
	for chunk := range store.Chunks(o.Rows, 128) {
		var ids, hashes []any
		for _, r := range chunk {
			ids = append(ids, r.ID)
			for _, spelled := range hashSpellings(r.Hash) {
				hashes = append(hashes, spelled)
			}
		}
		if err := read(false, cleanupTorrentsSQL(len(hashes)), hashes); err != nil {
			return err
		}
		for logins := range store.Chunks(accounts, 16) {
			if err := read(true, cleanupItemClaimsSQL(len(logins), len(chunk)), slices.Concat(logins, ids)); err != nil {
				return err
			}
			if err := read(false, cleanupHashClaimsSQL(len(logins), len(hashes)), append(slices.Concat(logins, hashes), claimNoAdd)); err != nil {
				return err
			}
		}
	}
	return nil
}

func cleanupTorrentsSQL(n int) string {
	return `SELECT DISTINCT info_hash FROM debrid_torrents WHERE info_hash IN (` + store.Placeholders(n) + `) AND torrent_id<>'' AND checked_at>0`
}

// Removals by themselves record no use.
func cleanupItemClaimsSQL(accounts, n int) string {
	return `SELECT DISTINCT item_id FROM debrid_claims WHERE account_fp IN (` + store.Placeholders(accounts) + `) AND item_kind='torrent' AND item_id IN (` + store.Placeholders(n) + `) AND purpose NOT IN ` + removalsAlone
}

func cleanupHashClaimsSQL(accounts, n int) string {
	return `SELECT DISTINCT info_hash FROM debrid_claims WHERE account_fp IN (` + store.Placeholders(accounts) + `) AND info_hash IN (` + store.Placeholders(n) + `) AND purpose NOT IN ` + removalsAlone + ` AND NOT (state='refused' AND evidence=?)`
}

// cleanupKept asks Keep about every row: CleanupKept for the item it
// holds, CleanupKeptCopy where it holds the hash as another item, wherever
// that is (cleanupRows decides by it), "" for neither. No record of Keep is ruled out by its account.
func (s *Service) cleanupKept(ctx context.Context, e *entry, items []ObservedItem, src CleanupSources, claim string) ([]CleanupReason, error) {
	out := make([]CleanupReason, len(items))
	each := make([]KeepRemoval, len(items))
	all := s.keepRemoval(claim, e.config().Kind, e.config().ID, e.accountFP())
	all.Configured = nil
	index := make([]int, len(items))
	for i, r := range items {
		index[i], each[i] = i, all
		each[i].InfoHash, each[i].ItemID = r.Hash, r.ID
	}
	for _, why := range []CleanupReason{CleanupKeptCopy, CleanupKept} {
		if len(each) == 0 {
			break
		}
		var held []bool
		if err := callGuarded(func() (err error) {
			held, err = src.Held(ctx, each)
			return err
		}); err != nil {
			return nil, err
		}
		if len(held) != len(each) || ctx.Err() != nil {
			return nil, ErrCleanupUnavailable
		}
		// Of the held ones: is it this very item?
		var next []KeepRemoval
		var at []int
		for i, item := range each {
			if held[i] {
				out[index[i]] = why
				item.ThisItem = true
				next, at = append(next, item), append(at, index[i])
			}
		}
		each, index = next, at
	}
	return out, nil
}

// choices adds pins and owner choices. One that names no torrent, and is
// not known to be Usenet, could be any item.
func (x cleanupIndex) choices(ctx context.Context, src CleanupSources, hashes []string) error {
	pins, choices, err := src.Choices(ctx, hashes)
	if err != nil {
		return err
	}
	for _, group := range []struct {
		releases []core.Release
		why      CleanupReason
	}{{pins, CleanupPinned}, {choices, CleanupChosen}} {
		for _, rel := range group.releases {
			hash := normalizeBareHash(rel.TorrentInfoHash())
			if hash == "" {
				hash, _ = keepCloudHash(rel.MagnetURL)
			}
			switch {
			case isInfoHashV1(hash):
				x.add("", hash, group.why)
			case rel.PlaybackSourceKind() != core.PlaybackSourceUsenet:
				return &CleanupPinError{rel.Name}
			}
		}
	}
	return nil
}

func (s *Service) cleanupPacers(x cleanupIndex, at time.Time) error {
	pacers := map[*accountPacer]bool{}
	for _, e := range s.keepRemovalEntries() {
		if e.api != nil {
			pacers[e.api] = true
		}
	}
	// Replacing an entry does not end its in-flight or pending work.
	if p := s.opts.ProviderOptions.paces; p != nil {
		if !p.mu.TryLock() {
			return errCleanupBusy
		}
		if len(p.accounts) > keepListMaxRows {
			p.mu.Unlock()
			return ErrCleanupUnavailable
		}
		for _, pace := range p.accounts {
			pacers[pace] = true
		}
		p.mu.Unlock()
	}
	for pace := range pacers {
		if !x.samplePacer(pace, at) {
			return errCleanupBusy
		}
	}
	return nil
}

func (x cleanupIndex) samplePacer(p *accountPacer, at time.Time) bool {
	if !p.mu.TryLock() {
		return false
	}
	defer p.mu.Unlock()
	for hash := range p.acquiring {
		x.add("", hash, CleanupAcquiring)
	}
	if p.learned != nil {
		for key, a := range p.learned.All() {
			if key.file == "" && at.Before(a.expires) && (a.needsReconciliation() || a.verdict == answerPending) {
				x.add(a.torrentID, key.hash, CleanupPending)
			}
		}
	}
	return true
}

func (s *Service) cleanupLocal(x cleanupIndex) bool {
	s.mediaPausedMu.RLock()
	engine := s.mediaEngine
	s.mediaPausedMu.RUnlock()
	if engine != nil {
		for _, f := range engine.knownFiles() {
			p, _ := f.payload()
			x.add(p.TorrentID, p.InfoHash, CleanupPlaying)
		}
	}
	if !s.playTrialsMu.TryLock() {
		return false
	}
	for k, t := range s.playTrials {
		x.add(k.torrent, t.p.InfoHash, CleanupPlaying)
	}
	s.playTrialsMu.Unlock()
	if !s.queuedMu.TryLock() {
		return false
	}
	for _, q := range s.queued {
		x.add(q.torrent, q.hash, CleanupPending)
		x.add("", q.queuedHash, CleanupPending)
	}
	s.queuedMu.Unlock()
	return true
}

// These indexes are built after readiness: a clean-up is refused until then.
func init() {
	store.Register("debrid", 15, `CREATE INDEX debrid_claimed_hash ON debrid_torrents(info_hash) WHERE claimed_by<>'';
CREATE INDEX debrid_claimed_item ON debrid_torrents(torrent_id) WHERE claimed_by<>'';
CREATE INDEX debrid_claims_open_hash ON debrid_claims(info_hash) WHERE `+cleanupOpenRows+`;
CREATE INDEX debrid_claims_open_item ON debrid_claims(item_id) WHERE `+cleanupOpenRows+`;
CREATE INDEX debrid_answers_pending_hash ON debrid_answers(info_hash) WHERE `+cleanupPendingRows+`;
CREATE INDEX debrid_answers_pending_item ON debrid_answers(torrent_id) WHERE `+cleanupPendingRows+`;
CREATE INDEX debrid_leases_torrent ON debrid_leases(torrent_id);`)
}

// The open rows, spelled with literals as the partial indexes and every
// read of them must be.
const (
	cleanupOpenRows    = `removed_at=0 AND (state IN ('sent','unclear') OR (state='acked' AND outcome='') OR remove_state IN ('due','removing'))`
	cleanupPendingRows = `file_key='' AND verdict IN ('pending','reconcile','reconcile_wait')`
)

// The plus keeps the planner off the index of all leases by time.
func cleanupLeasesSQL(n int) string {
	return `SELECT torrent_id,'' FROM debrid_leases WHERE torrent_id IN (` + store.Placeholders(n) + `) AND +expires_at>?`
}

// cleanupClaimsSQL finds adds under way. A claim counts at any age: only
// its holder, or whoever takes it over, knows whether its add left.
func cleanupClaimsSQL(column string, n int) string {
	return `SELECT torrent_id,info_hash FROM debrid_torrents WHERE ` + column + ` IN (` + store.Placeholders(n) + `) AND claimed_by<>''`
}

// An answer can carry the listed id under a different hash, so both are
// asked.
func cleanupAnswersSQL(column string, n int) string {
	return `SELECT torrent_id,info_hash FROM debrid_answers WHERE ` + column + ` IN (` + store.Placeholders(n) + `) AND ` + cleanupPendingRows + ` AND expires_at>?`
}

// cleanupOpenSQL finds every claim record something may still act on, of
// any account and at any age: an add not answered or not settled, a send
// whose answer never came, and a removal not settled, the owner's included.
// Among them is a removal that was due and never left. Nothing sends it once its
// time is over, and nothing settles it either: cleanupStored passes it by then.
func cleanupOpenSQL(column string, n int) string {
	return `SELECT claim_id,item_id,info_hash,state,outcome,remove_state,cleanup_due FROM debrid_claims WHERE ` + column + ` IN (` + store.Placeholders(n) + `) AND ` + cleanupOpenRows
}

// cleanupStored adds what the database says is in use, asked by the items'
// ids and hashes.
func (s *Service) cleanupStored(ctx context.Context, items []ObservedItem, x cleanupIndex, at time.Time, claim string) error {
	use := func(why CleanupReason, query string, args []any) error {
		return s.readStored(ctx, func(rows *sql.Rows) error {
			var id, hash string
			if err := rows.Scan(&id, &hash); err != nil {
				return err
			}
			x.add(id, hash, why)
			return nil
		}, query, args...)
	}
	open := func(query string, args []any) error {
		return s.readStored(ctx, func(rows *sql.Rows) error {
			var record, id, hash, state, outcome, remove string
			var due int64
			if err := rows.Scan(&record, &id, &hash, &state, &outcome, &remove, &due); err != nil {
				return err
			}
			why := CleanupOpenClaim
			switch {
			case record == claim:
				return nil
			case remove == removeStarting || remove == removeDue && at.UnixMilli() <= due:
				why = CleanupRemoving
			case state == claimUnclear:
				why = CleanupUnclearSend
			case state == claimAcked && outcome != "":
				return nil // an earlier add like any other
			}
			x.add(id, hash, why)
			return nil
		}, query, args...)
	}
	for chunk := range store.Chunks(items, 128) {
		var ids, hashes, vault []any
		for _, r := range chunk {
			ids = append(ids, r.ID)
			for _, spelled := range hashSpellings(r.Hash) {
				hashes, vault = append(hashes, spelled), append(vault, "bt:"+spelled)
			}
		}
		if err := use(CleanupLeased, cleanupLeasesSQL(len(ids)), append(slices.Clone(ids), at.Unix())); err != nil {
			return err
		}
		for _, by := range []struct {
			column, record string
			args           []any
		}{{"torrent_id", "item_id", ids}, {"info_hash", "info_hash", hashes}} {
			if err := use(CleanupAcquiring, cleanupClaimsSQL(by.column, len(by.args)), by.args); err != nil {
				return err
			}
			if err := use(CleanupPending, cleanupAnswersSQL(by.column, len(by.args)), append(slices.Clone(by.args), at.Unix())); err != nil {
				return err
			}
			if err := open(cleanupOpenSQL(by.record, len(by.args)), by.args); err != nil {
				return err
			}
		}
		if err := s.readStored(ctx, func(rows *sql.Rows) error {
			var key, why string
			if err := rows.Scan(&key, &why); err != nil {
				return err
			}
			x.add("", strings.TrimPrefix(key, "bt:"), CleanupReason(why))
			return nil
		}, cleanupVaultSQL(len(vault)), vault...); err != nil {
			return err
		}
	}
	return nil
}

func cleanupVaultSQL(n int) string {
	return `SELECT key, CASE WHEN owner_match=1 THEN '` + string(CleanupChosen) + `' ELSE '` + string(CleanupImport) + `' END
 FROM vault_releases WHERE key IN (` + store.Placeholders(n) + `) AND dead=0 AND (owner_match=1 OR source='import:arr-pending')`
}

// cleanupTarget reports an item a removal can name exactly. AllDebrid
// confirms only a finished item right before its delete.
func cleanupTarget(e *entry, r ObservedItem) bool {
	if r.Kind != ObservedTorrent || !isInfoHashV1(r.Hash) || len(r.ID) > 256 || !keepAddressable(e.p, r.ID) || r.State != ObservedFinished && !r.State.Failed() {
		return false
	}
	switch e.p.(type) {
	case *torBox:
		return reKeepNumericID.MatchString(r.ID)
	case *allDebrid:
		return reKeepNumericID.MatchString(r.ID) && r.State == ObservedFinished
	case *realDebrid:
		return true
	}
	return false
}

// cleanupRemoves reports a provider kind whose items a clean-up can remove:
// those whose answers and deletes were measured.
func cleanupRemoves(kind string) bool {
	switch kind {
	case config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox:
		return true
	}
	return false
}

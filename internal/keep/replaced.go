package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// When a better copy has taken the place of a title's own, the old one is removed from its
// account: once, by the leader, at the end of the turn (runner.Replaced), and only if three
// questions are answered with yes. Did an add of Keep's make that very item, for the user the
// account has now? Is everything that it was the copy of replaced by one and the same new
// torrent or NZB? Is that there now? AskReplaced asks what Keep's records say to them, and
// debrid.RemoveReplaced the service. That only spares requests: what decides is the last
// question, where the delete leaves. There TakeReplaced asks everything that is stored once
// more, all in one transaction. In any doubt the old copy stays, and the history says why.
//
// What waits to be removed is only in the leader's memory. A pack is replaced one episode
// after the other, so it waits for the last of them; so does a copy that somebody watches.
// After a day, or with the server, that is over and the copy stays.

// attachedStep counts in keep_holds how many times a title was ever bound to the copy, and
// never down. A copy leaves only if those are all titles that the new one has now: another
// one that had it once, or can go back to it, is one too many. NULL is not known, for a copy
// from before this step or a restored one: it stays. The database counts by itself, so no way
// to bind a title can forget it, nor an older version that runs in between. It counts changes: a
// row of keep_bindings is always made without a copy. The trigger writes to the hold, so whoever
// gives a title a copy has that hold locked before, and several by their IDs (lockHolds); one
// statement that does it for many rows has them from lockTitles (standUp).
const attachedStep = replacedStep

func init() {
	store.Register("keep", attachedStep, `ALTER TABLE keep_holds ADD COLUMN attached BIGINT;
CREATE TRIGGER keep_count_attached AFTER UPDATE OF hold_id ON keep_bindings
WHEN NEW.hold_id IS NOT NULL AND NEW.hold_id IS NOT OLD.hold_id BEGIN
 UPDATE keep_holds SET attached=attached+1 WHERE id=NEW.hold_id;
END;`)
	store.RegisterDialect("keep", attachedStep, store.Postgres, `ALTER TABLE keep_holds ADD COLUMN attached BIGINT;
CREATE FUNCTION keep_count_attached() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE keep_holds SET attached=attached+1 WHERE id=NEW.hold_id;
 RETURN NULL;
END;
$$;
CREATE TRIGGER keep_count_attached AFTER UPDATE OF hold_id ON keep_bindings FOR EACH ROW WHEN (NEW.hold_id IS NOT NULL AND NEW.hold_id IS DISTINCT FROM OLD.hold_id) EXECUTE FUNCTION keep_count_attached();`)
	// A dump forgets it in the transaction that imports it (ForgetAttached).
	store.RegisterRestore("keep_attached", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if !store.BackupRestore(ctx) { // a copy of a database that is in use, to form a cluster
				return nil
			}
			_, err := tx.ExecContext(ctx, forgetAttachedSQL)
			return err
		}, nil
	})
}

const forgetAttachedSQL = `UPDATE keep_holds SET attached=NULL WHERE attached IS NOT NULL`

// ForgetAttached is for a restored database: what was bound since the backup nobody knows, and
// another server can have been made of the same one. No copy that it knows of is removed.
func ForgetAttached(ctx context.Context, db *sql.DB) error {
	if ok, err := store.Applied(ctx, db, "keep", attachedStep); err != nil || !ok {
		return err
	}
	_, err := db.ExecContext(ctx, forgetAttachedSQL)
	return err
}

// Why a replaced copy stays (HistoryEvent.Result). What the service or the clean-up's rule
// says has words of its own (debrid.CleanupReason).
const (
	StaysKeepOff   = "keep-off"         // Keep was switched off meanwhile
	StaysOff       = "account-off"      // its account is switched off or was taken out
	StaysShared    = "shared-item"      // its service gives everybody who adds the torrent the same item
	StaysNotMade   = "not-by-keep"      // nothing shows that Keep's add made it
	StaysUncounted = "from-before"      // nobody counted who had it
	StaysChosen    = "chosen"           // a person chose it
	StaysUsed      = "still-used"       // another kept title has it
	StaysElse      = "had-by-others"    // another one had it, or got another copy in its place
	StaysNotKept   = "not-wanted"       // the title was stopped: it goes back to nothing, and nothing goes for it
	StaysNewGone   = "new-copy-gone"    // the title has not got the new copy any more, or not surely
	StaysNewOpen   = "new-copy-unread"  // nobody can say whether that is there
	StaysNewLent   = "new-copy-cached"  // a service without items has that cached, and no account holds it
	StaysAccount   = "account-frozen"   // the account of the new copy is not believed now
	StaysWatched   = "somebody-watches" // somebody watches something
	StaysUser      = "another-user"     // its account has another user by now
	StaysCluster   = "cluster"          // another server could be using it
	StaysBusy      = "busy"             // the account was
	StaysWaited    = "waited"           // a day went by, and nobody came to ask
	StaysUnclear   = "unclear"          // the service was asked and did not say what became of it
	StaysFailed    = "failed"           // it could not be asked
)

// Displaced is a title's copy that a better one took the place of.
type Displaced struct {
	Keep     int64
	Title    core.RatingKey
	Hold, By int64 // the holds of the old copy and of the new one
	Name     string
	File     string // of the old copy
	Size     int64
	NewFile  string
	NewSize  int64
	Chosen   bool // by a person
	At       time.Time
}

// ReplacedCopy is an old copy and the titles that got one and the same new copy for it.
type ReplacedCopy struct {
	Old, New int64
	Titles   []Displaced
	Since    time.Time

	// Why each of its items that was asked about has waited until now.
	Why map[routeKey]string

	next  time.Time      // it is asked about then; zero: now
	taken routeKey       // the item that TakeReplaced gave out
	done  []routeKey     // the items that have their end
	ends  []HistoryEvent // of those, what the history does not have yet, as it will stand there
	over  bool           // nothing is asked about it any more
}

// Owes reports an end that the history does not have yet: it is written before anything else is
// asked (SettleReplaced).
func (c ReplacedCopy) Owes() bool { return len(c.ends) > 0 || c.over }

// ReplacedFor is how long an old copy waits in all.
const ReplacedFor = 24 * time.Hour

// Over reports that its day is over.
func (c ReplacedCopy) Over(now time.Time) bool { return !now.Before(c.Since.Add(ReplacedFor)) }

// replacement marks what the history says of one old copy of a title and the new one.
func replacement(old, by int64, at time.Time) string {
	return fmt.Sprintf("%d-%d-%d", old, by, ms(at))
}

type routeKey struct{ provider, account, item string }

// replacedCopies are those that wait, of this process.
type replacedCopies struct {
	mu   sync.Mutex
	list []*ReplacedCopy
}

// replacedMost is how many wait at most: more than a season's worth of packs. What comes
// after them stays where it is.
const replacedMost = 1000

func (r *replacedCopies) add(all []Displaced) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range all {
		i := slices.IndexFunc(r.list, func(c *ReplacedCopy) bool { return c.Old == d.Hold && c.New == d.By })
		if i < 0 {
			if len(r.list) >= replacedMost {
				continue
			}
			i, r.list = len(r.list), append(r.list, &ReplacedCopy{Old: d.Hold, New: d.By, Since: d.At})
		}
		c := r.list[i]
		c.Titles, c.next = append(slices.DeleteFunc(c.Titles, func(was Displaced) bool { return was.Keep == d.Keep }), d), time.Time{}
	}
}

func (r *replacedCopies) change(c ReplacedCopy, fn func(*ReplacedCopy) (stays bool)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = slices.DeleteFunc(r.list, func(is *ReplacedCopy) bool { return is.Old == c.Old && is.New == c.New && !fn(is) })
}

func (c *ReplacedCopy) copied() ReplacedCopy {
	is := *c
	is.Titles, is.Why, is.done, is.ends = slices.Clone(c.Titles), maps.Clone(c.Why), slices.Clone(c.done), slices.Clone(c.ends)
	return is
}

// NextReplaced is the old copy to ask about now, the one that waits longest. Without one, at is
// when to ask again; zero: there is none.
func (s *Store) NextReplaced(now time.Time) (c ReplacedCopy, ok bool, at time.Time) {
	r := &s.changes.replaced
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, is := range r.list {
		if !is.next.After(now) {
			return is.copied(), true, time.Time{}
		}
		if at.IsZero() || is.next.Before(at) {
			at = is.next
		}
	}
	return c, false, at
}

// ReplacedLater has c asked about again at that time, for why its item has to wait, or as soon as
// one more title got the new copy.
func (s *Store) ReplacedLater(c ReplacedCopy, item Route, why string, at time.Time) {
	s.changes.replaced.change(c, func(is *ReplacedCopy) bool {
		if is.Why == nil {
			is.Why = map[routeKey]string{}
		}
		if is.Why[item.replacedKey()] = why; len(is.Titles) == len(c.Titles) {
			is.next = at
		}
		return true
	})
}

// ForgetReplaced ends the wait of all: another leader can have done anything meanwhile.
func (s *Store) ForgetReplaced() {
	r := &s.changes.replaced
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = nil
}

// EndReplaced has the old copy stay for why: each of its items that has no end yet, or for its
// own reason if there is one. If the day is over (StaysWaited) that is why it waited, if it was
// ever asked about. Without such an item there is nothing to tell.
func (s *Store) EndReplaced(ctx context.Context, c ReplacedCopy, why string, goes ReplacedGoes) error {
	s.changes.replaced.change(c, func(is *ReplacedCopy) bool { // the turn itself can have changed these
		now := is.copied()
		c.taken, c.done, c.Why = now.taken, now.done, now.Why
		return true
	})
	items, err := s.replacedItems(ctx, c, goes)
	if err != nil {
		return err
	}
	var done []routeKey
	var ends []HistoryEvent
	for _, i := range items {
		key, waited := i.route.replacedKey(), ""
		if why == StaysWaited {
			waited = c.Why[key]
		}
		done, ends = append(done, key), append(ends, c.end(i.route, EventOldStays, cmp.Or(i.why, waited, why))...)
	}
	return s.endReplaced(ctx, c, done, ends, true)
}

// EndReplacedItem is the end of one item, event "" if there is nothing to tell of it. Where the
// old copy has another item it is asked about next.
func (s *Store) EndReplacedItem(ctx context.Context, c ReplacedCopy, item Route, event, why string) error {
	var ends []HistoryEvent
	if event != "" {
		ends = c.end(item, event, why)
	}
	return s.endReplaced(ctx, c, []routeKey{item.replacedKey()}, ends, false)
}

// end is the end of an item as the history tells it to each title that had the old copy.
func (c ReplacedCopy) end(item Route, event, why string) (ends []HistoryEvent) {
	for _, d := range c.Titles {
		ends = append(ends, HistoryEvent{Title: d.Title, Keep: d.Keep, Event: event, Result: why, Name: d.Name, Size: d.Size, Account: item.ProviderID,
			Detail: HistoryDetail{Replacement: replacement(d.Hold, d.By, d.At)}})
	}
	return ends
}

// endReplaced keeps ends in memory before it writes them down. What could not be written is
// written with the next turn, and nobody is asked again.
func (s *Store) endReplaced(ctx context.Context, c ReplacedCopy, done []routeKey, ends []HistoryEvent, over bool) error {
	s.changes.replaced.change(c, func(is *ReplacedCopy) bool {
		is.done, is.ends, is.over, is.next = append(is.done, done...), append(is.ends, ends...), is.over || over, time.Time{}
		c = is.copied()
		return true
	})
	return s.SettleReplaced(ctx, c)
}

// SettleReplaced writes the ends of c that the history does not have yet, as they are, and
// forgets them then.
func (s *Store) SettleReplaced(ctx context.Context, c ReplacedCopy) error {
	if len(c.ends) > 0 {
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			st := s.WithTx(tx)
			now, err := st.DatabaseTime(ctx)
			if err != nil {
				return err
			}
			return st.record(ctx, now, slices.Clone(c.ends)...)
		}); err != nil {
			return err
		}
	}
	s.changes.replaced.change(c, func(is *ReplacedCopy) bool {
		is.ends = is.ends[min(len(c.ends), len(is.ends)):]
		return !is.over
	})
	return nil
}

// ReplacedDone ends the wait of c, which has no item any more to ask about.
func (s *Store) ReplacedDone(c ReplacedCopy) {
	s.changes.replaced.change(c, func(*ReplacedCopy) bool { return false })
}

// displaced hands on that the binding b takes the place of was, once that is committed.
// Whatever replaces a copy with a better one comes here by noteReplaced: a job that publishes or
// settles, and bindPage for each torrent. Nobody else who takes a copy from a title does, for
// nothing better took its place: a copy that was lost, or that a person picked another for
// (Publish without upgrades), Unbind, a version that is switched off (standDown), a title that is
// given up (endRows). Rekey is of NZBs, and another number of an episode leaves its copy as it is.
// That another version has the copy, or can go back to it, AskReplaced sees by the bindings and
// by the count.
func (s *Store) displaced(ctx context.Context, b Binding, was BoundCopy, at time.Time) error {
	tx, ok := s.db.(*sql.Tx)
	if !ok || was.Hold.Protocol != core.ProtocolTorrent || was.Hold.ID == b.HoldID {
		return nil // an NZB is on no account, and another file of the same torrent leaves it there
	}
	if ok, err := s.applied(ctx, "keep", attachedStep); err != nil || !ok {
		return err
	}
	had, err := s.keptCopies(ctx, `b.keep_id=? AND b.title_key=?`, b.KeepID, b.TitleKey)
	if err != nil {
		return err
	}
	d := Displaced{Keep: b.KeepID, Title: b.TitleKey, Hold: was.Hold.ID, By: b.HoldID, Name: was.Name, File: was.File, Size: was.FileSize, NewFile: b.FilePath, NewSize: b.FileSize,
		Chosen: was.BoundBy == BoundByPick || len(had) != 1 || had[0].chosenAt != 0, At: at}
	s.measure(tx, func(m *measures) { m.replaced = append(m.replaced, d) })
	return nil
}

// ReplacedAsk is what is to be asked of the services about an old copy.
type ReplacedAsk struct {
	Old     Route  // the item that Keep's add made
	OldHash string // its torrent
	Claim   string // of the add
	New     Route  // where the new copy is; none (HoldID 0) for an NZB, whose check says it
	NewHash string
	OfItem  bool // the reason is one of the item Old alone
}

// ReplacedGoes reports an account in use, and whether its service gives each add an item of its
// own.
type ReplacedGoes func(provider string) (goes, known bool)

// replacedItem is an item of an old copy that has no end yet. why is the reason of its own to
// stay, and claim the add that made it. unknown: its account has another key, and nobody has read
// yet whose that is.
type replacedItem struct {
	route      Route
	claim, why string
	unknown    bool
}

func (r Route) replacedKey() routeKey { return routeKey{r.ProviderID, r.AccountFP, r.ItemID} }

func (s *Store) replacedItems(ctx context.Context, c ReplacedCopy, goes ReplacedGoes) (items []replacedItem, err error) {
	configured, _ := s.configuredNow()
	accounts, err := s.accountsNow(ctx, Evidence{Configured: configured}, ``)
	if err != nil {
		return nil, err
	}
	return items, s.each(ctx, `SELECT provider_id,account_fp,item_id,origin,status,COALESCE(claim_id,'') FROM keep_routes WHERE hold_id=? AND item_id<>'' ORDER BY provider_id,account_fp,item_id`, func(rows *sql.Rows) error {
		i := replacedItem{route: Route{HoldID: c.Old}}
		r := &i.route
		if err := rows.Scan(&r.ProviderID, &r.AccountFP, &r.ItemID, &r.Origin, &r.Status, &i.claim); err != nil {
			return err
		}
		if key := r.replacedKey(); core.IsServedItem(r.ItemID) || r.Status == RouteGone && c.taken != key || slices.Contains(c.done, key) {
			return nil // nothing is at a service without items, and nothing is told of that
		}
		switch may, known := goes(r.ProviderID); {
		case !known:
			i.why = StaysOff
		case !may:
			i.why = StaysShared
		case r.Origin != OriginAdded || i.claim == "":
			i.why = StaysNotMade
		case accounts[r.ProviderID] == "":
			i.unknown = true
		case !r.onAccount(accounts):
			i.why = StaysUser
		}
		items = append(items, i)
		return nil
	}, c.Old)
}

// AskReplaced answers the three questions by what Keep has written down. why is why the old copy
// stays, "" if nothing speaks against its removal, and waits that this passes; none that it
// has no item on an account left to ask about. set is the present set of Usenet providers.
func (s *Store) AskReplaced(ctx context.Context, c ReplacedCopy, set string, goes ReplacedGoes) (ask ReplacedAsk, why string, waits, none bool, err error) {
	no := func(why string) (ReplacedAsk, string, bool, bool, error) {
		return ReplacedAsk{}, why, false, false, nil
	}
	fail := func(err error) (ReplacedAsk, string, bool, bool, error) {
		return ReplacedAsk{}, StaysFailed, false, false, err
	}
	var count sql.NullInt64
	switch err := s.db.QueryRowContext(ctx, `SELECT content_key,attached FROM keep_holds WHERE id=? AND protocol=?`, c.Old, core.ProtocolTorrent).Scan(&ask.OldHash, &count); {
	case errors.Is(err, sql.ErrNoRows):
		return ask, "", false, true, nil
	case err != nil:
		return fail(err)
	}
	// One of its items that may go comes first: while the others wait for their word nothing of
	// them can change any more.
	items, err := s.replacedItems(ctx, c, goes)
	if err != nil {
		return fail(err)
	}
	may := slices.IndexFunc(items, func(i replacedItem) bool { return i.why == "" && !i.unknown })
	unknown := slices.IndexFunc(items, func(i replacedItem) bool { return i.unknown })
	switch {
	case len(items) == 0:
		return ask, "", false, true, nil
	case may >= 0:
		ask.Old, ask.Claim = items[may].route, items[may].claim
	case unknown >= 0:
		ask.Old = items[unknown].route
		return ask, StaysBusy, true, false, nil
	default:
		ask.Old, ask.OfItem = items[0].route, true
		return ask, items[0].why, false, false, nil
	}
	switch {
	case !count.Valid:
		return no(StaysUncounted)
	case slices.ContainsFunc(c.Titles, func(d Displaced) bool { return d.Chosen }):
		return no(StaysChosen)
	}
	// Who has it, and had it.
	var bound int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_bindings WHERE hold_id=?`, c.Old).Scan(&bound); err != nil {
		return fail(err)
	}
	if bound > 0 {
		return ask, StaysUsed, true, false, nil // they may get the new copy too
	}
	if count.Int64 != int64(len(c.Titles)) {
		return no(StaysElse)
	}
	// What each of them has now.
	why, waits, err = s.haveNew(ctx, c)
	if err != nil || why != "" {
		return ask, why, waits, false, err
	}
	var protocol string
	if err := s.db.QueryRowContext(ctx, `SELECT protocol,content_key FROM keep_holds WHERE id=?`, c.New).Scan(&protocol, &ask.NewHash); err != nil {
		return fail(err)
	}
	if protocol == UsenetProtocol {
		ask.NewHash = ""
		if ok, err := s.checkedNow(ctx, c, set); err != nil {
			return fail(err)
		} else if !ok {
			return no(StaysNewOpen)
		}
		return ask, "", false, false, nil
	}
	frozen, err := s.frozenNow(ctx)
	if err != nil {
		return fail(err)
	}
	configured, _ := s.configuredNow()
	accounts, err := s.accountsNow(ctx, Evidence{Configured: configured}, ``)
	if err != nil {
		return fail(err)
	}
	routes, err := s.Routes(ctx, c.New, accounts)
	if err != nil {
		return fail(err)
	}
	lent := false
	for _, r := range routes {
		if r.ItemID == "" || r.Status != RoutePresent || frozen[r.AccountFP] || slices.ContainsFunc(c.Titles, func(d Displaced) bool { return !r.Selection.Covers(d.NewFile) }) {
			continue
		}
		if core.IsServedItem(r.ItemID) {
			lent = true // it can be gone tomorrow: nothing that is held goes for it
			continue
		}
		ask.New = r
		return ask, "", false, false, nil
	}
	if lent {
		return no(StaysNewLent)
	}
	return no(StaysNewOpen)
}

// haveNew reports why one of c's titles does not have the new copy as it was bound to it: by its
// row it is Ready with it, and no person blocks it. "" is that all have.
func (s *Store) haveNew(ctx context.Context, c ReplacedCopy) (why string, waits bool, err error) {
	keeps := make([]int64, len(c.Titles))
	for i, d := range c.Titles {
		keeps[i] = d.Keep
	}
	// By the rules that hold now, which the row's state follows only later.
	if not, err := s.startable(ctx, keeps); err != nil {
		return StaysFailed, false, err
	} else if slices.ContainsFunc(keeps, func(id int64) bool { return not[id] == lossNotWanted }) {
		return StaysNotKept, false, nil
	}
	for part := range slices.Chunk(keeps, 500) {
		if gone, err := s.readIDs(ctx, unwishedSQL(len(part)), anys(part)...); err != nil {
			return StaysFailed, false, err
		} else if len(gone) > 0 {
			return StaysNotKept, false, nil
		}
	}
	have := map[int64]bool{}
	for part := range slices.Chunk(keeps, 500) {
		all, err := s.keptCopies(ctx, `b.keep_id IN (`+marks(len(part))+`)`, anys(part)...)
		if err != nil {
			return StaysFailed, false, err
		}
		for _, is := range all {
			refused := s.changes.repairs.Refused
			have[is.keep] = is.hold == c.New && !is.refused() && (refused == nil || !refused(is.title, is.asRelease(), is.chosen()))
		}
	}
	for _, d := range c.Titles {
		is, err := s.BoundCopy(ctx, d.Keep, d.Title)
		if errors.Is(err, ErrNotFound) || err == nil && (!have[d.Keep] || is.Hold.ID != c.New || is.File != d.NewFile || is.FileSize != d.NewSize) {
			return StaysNewGone, false, nil
		} else if err != nil {
			return StaysFailed, false, err
		}
		notes, err := s.openFailedNotes(ctx, ` WHERE b.keep_id=? AND b.title_key=?`, d.Keep, int64(d.Title))
		if err != nil {
			return StaysFailed, false, err
		}
		if len(notes) > 0 {
			return StaysNewOpen, false, nil // a play did not open it
		}
		switch err := s.replaceable(ctx, d.Keep, d.Title); {
		case errors.Is(err, ErrAccountFrozen):
			return StaysAccount, true, nil
		case errors.Is(err, errNoCopy):
			return StaysNewGone, false, nil
		case err != nil:
			return StaysFailed, false, err
		}
	}
	return "", false, nil
}

// unwishedSQL finds those of n kept titles that no person wants, and no list but one that wants
// them no more. That one still has its reason until the leader comes to it (listLeaves), and
// begins nothing new, so only who removes something has to ask.
func unwishedSQL(n int) string {
	return `SELECT k.id FROM keep_titles k WHERE k.id IN (` + marks(n) + `) AND NOT EXISTS(
 SELECT 1 FROM keep_reasons w JOIN keep_titles t ON t.id=w.keep_id
 WHERE (w.keep_id=COALESCE(k.version_of,k.id) OR w.keep_id IN (SELECT CASE WHEN m.reason='` + ReasonMonitor + `' THEN CAST(m.source AS BIGINT) END FROM keep_reasons m WHERE m.keep_id=COALESCE(k.version_of,k.id)))
 AND (w.reason IN (` + peopleReasons + `) OR w.reason IN (` + listReasons + `) AND NOT EXISTS(SELECT 1 FROM keep_list_titles l
  WHERE l.list_id=CASE WHEN w.reason IN (` + listReasons + `) THEN CAST(w.source AS BIGINT) END AND l.title_key=t.title_key AND l.state='` + string(ListLeaving) + `')))`
}

// checkMargin is how much earlier than the binding the check began that led to it, at most.
const checkMargin = time.Hour

// checkedNow reports that every file of an NZB that c's titles have now was found whole when they
// got it, on the present set of providers, and that nothing was heard of it since. The service
// is not asked again: a check of all its articles takes minutes.
func (s *Store) checkedNow(ctx context.Context, c ReplacedCopy, set string) (bool, error) {
	if set == "" {
		return false, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, err
	}
	for _, d := range c.Titles {
		var raw string
		if err := s.db.QueryRowContext(ctx, `SELECT r.check_state FROM keep_routes r WHERE r.hold_id=? AND r.provider_id=? AND r.item_id=? AND `+nzbWhole+` AND r.next_due>?`,
			c.New, UsenetProvider, NZBItem(d.NewFile), set, ms(now)).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		if state := parseNZBState(raw); state.open() || state.Found < ms(d.At.Add(-checkMargin)) {
			return false, nil
		}
	}
	return true, nil
}

// ErrReplacedStays is the answer of TakeReplaced where something has changed since ask. Without
// Why the old copy has no such item any more.
type ErrReplacedStays struct {
	Why   string
	Waits bool
}

func (e *ErrReplacedStays) Error() string { return "keep: the old copy stays: " + e.Why }

// TakeReplaced is the one last question before the delete of an old copy leaves. In one
// transaction, with the old and the new hold and the bindings of the titles locked, it asks all
// of AskReplaced again, then still, which is what everybody but Keep has stored or in use, and at
// the end whether the day is over. still reads beside this transaction and writes nothing. Then
// the item is no copy of the hold any more, so that no title that comes back to it is given an
// item that is about to go.
//
// Only without an error, and in time, may the delete leave. If the answer to the commit was lost,
// or came too late, the item is there and Keep takes it for gone. It is asked about again then. No
// title has the copy meanwhile, so no reading of the account looks for it; once one has, the next
// reading finds it (trackHold).
func (s *Store) TakeReplaced(ctx context.Context, c ReplacedCopy, ask ReplacedAsk, set string, goes ReplacedGoes, still func(context.Context) error) error {
	key := ask.Old.replacedKey()
	err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		keeps := make([]int64, len(c.Titles))
		for i, d := range c.Titles {
			keeps[i] = d.Keep
		}
		if err := st.lockBindings(ctx, keeps); err != nil {
			return err
		}
		if err := st.lockHolds(ctx, c.Old, c.New); err != nil {
			return err
		}
		if err := st.lockHoldRoutes(ctx, c.Old, c.New); err != nil {
			return err
		}
		now, why, waits, none, err := st.AskReplaced(ctx, c, set, goes)
		switch {
		case err != nil:
			return err
		case none:
			return &ErrReplacedStays{}
		case why != "" && !now.OfItem:
			return &ErrReplacedStays{Why: why, Waits: waits}
		case why != "" || now.Claim != ask.Claim || key != now.Old.replacedKey() || now.New.ItemID != ask.New.ItemID || now.New.AccountFP != ask.New.AccountFP || now.NewHash != ask.NewHash:
			return &ErrReplacedStays{Why: StaysBusy, Waits: true} // it is asked about anew
		}
		if err := still(ctx); err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if c.Over(at) {
			return &ErrReplacedStays{Why: StaysWaited}
		}
		_, err = tx.ExecContext(ctx, `UPDATE keep_routes SET status=?,gone_at=?,next_due=NULL,updated_at=? WHERE hold_id=? AND provider_id=? AND account_fp=? AND item_id=?`,
			RouteGone, ms(at), ms(at), c.Old, key.provider, key.account, key.item)
		return err
	})
	if stays := (*ErrReplacedStays)(nil); !errors.As(err, &stays) { // it is taken, or can be
		s.changes.replaced.change(c, func(is *ReplacedCopy) bool { is.taken = key; return true })
	}
	return err
}

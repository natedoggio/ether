package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Lock order. A writer takes only the rows it needs, tables in this order:
//
//	titles -> jobs -> bindings -> holds -> routes -> losses -> dispatches -> cluster_leader
//
// A download of an NZB locks keep_grabs, then cluster_leader, and the
// indexer's client then the indexer's budget.
//
// and the rows of one table in ascending key order. Several jobs are locked
// only through lockIDs (ascending ID), and an update of several jobs then
// changes only the IDs it locked (byIDs). A writer that changes several
// routes locks them first (lockRoutes). SQLite serializes writers at BEGIN.
//
// This order avoids nearly all cases in which two transactions wait for each other, and not
// all: with several versions of a title, with hundreds of shows at once, or where a row
// takes others along as it is deleted. PostgreSQL ends one of the two then. What a person
// starts is run once more (Store.personTx), and a turn of the leader comes again.
//
// A list (keep_lists) is locked before every title, by whoever changes what became
// of its titles: by a reading, by the leader for one title at a time, by a person
// for the lists that have a title in ID order (Service.Stop). The rows of
// keep_list_titles are written under that lock alone, after those of the titles.
//
// An import (keep_imports) is locked before every title too, all rows of a server by
// one key (lockImport): by a person's change of it, and by the leader for what becomes
// of a row (importTx). It comes before a list too, for a row can switch one on,
// and takes those that have its title, so that nobody stops that meanwhile (lockListsOf). The
// collection that is switched on is locked right after the import (ImportList.Still): whoever
// changes one takes none of these locks with it. So whoever has a list or a title
// locked never waits for an import.
//
// A list of titles that are searched for (keep_walks and the rows of keep_walk_titles) is
// locked before every title by one key (lockWalk): by a person's change of it, and by the
// leader when the turn of a title begins, with the title, or ends.
//
// What people ask for (keep_requests, keep_request_people, keep_ask_lists,
// keep_ask_titles) is changed under one lock
// (lockRequests), after a list's and before every title: an answer keeps the title with
// it held. The transactions that remove or merge a viewer, or give a title another key,
// take it after their own locks, and nobody who has it waits for one of those.
//
// The first rows of titles are locked by their IDs, and then their further versions by
// theirs (rowOrder), whatever the IDs: whoever ends or renumbers titles takes all rows of
// each, and one kept later can have a version with the lower one. Whoever has a further
// row locked and asks who wants it reads the first without a lock, as it does a show.
// Whoever gives one row a copy, or takes it away, locks the bindings of all the title's rows
// with its own, by their IDs, for they are told whom the title is for (lockStories). It
// needs no other lock on those rows.
//
// A write that goes from one row of a title to the next, or from one title to the next, takes
// all rows it can come to need of all of them at its beginning, in this order, and none of
// another title or version after that (lockTitles). A title in one version needs no such
// thing: its write goes through the tables once.
//
// A show is locked before the films and episodes, whatever its ID: an episode
// kept before its show has the lower one. A further version of a show comes with the
// other further rows, for its first row is locked by whoever takes it. A show has no binding and no job of
// its own, so no writer comes to it from a hold or a job (Keep.covers). Whoever
// has an episode locked and asks what its show wants reads the show without a
// lock (wanted). keep_members and keep_show_choices are written under their
// show's lock alone, and keep_replaced under its title's.
//
// A scheduled reading takes its account's rows of keep_account_reads
// (lockReading) and the confirmation of a loss all of them (lockReadings),
// before they read anything else; the confirmation then takes its provider's
// row of keep_identities. Then come keep_account_freezes, their holds and their
// routes, and no title, job or binding. keep_copy_turns is written after
// the routes of its account, by a reading alone.
//
// keep_losses is written after the routes, by whoever has the hold locked that a
// loss is of, or its title. A reading and a confirmation open rows and make them
// due; they take no title for it. Its rows have no foreign key, or that would.
// Every row a transaction can change is locked at once, by ID, before the first
// is written (changeLosses, lockLosses), and before any row of a season's.
// keep_repairs comes last, after
// cluster_leader for the leader's writers; whoever has one of its rows waits for
// nothing more.
//
// The owner's confirmation makes losses due of titles whose holds it has not
// locked (thawed). Beside a settlement that binds such a title to another torrent
// PostgreSQL can therefore end one of the two; nothing of it is written then, and
// it is made again.
//
// The leader's transactions about the owner's alerts (alerts.go) lock rows of
// keep_alerts alone, then those of the notification, then cluster_leader.
//
// The rows of keep_exclusions are written after cluster_leader, and only by a
// writer that holds it. BeginDispatch reads them and locks none. So is
// keep_account_full, after them, and nobody locks it to read it. Whom an account
// with room wakes is told in a transaction after that one (wakeForRoom): jobs come
// before the leadership.
//
// A season search (seasons.go) locks titles and then its own rows, the season's
// before its episodes'; a pick writes its episode's row under the title's lock.
// The daily walk deletes unused seasons before it takes the leadership, so a
// writer that needs both takes the leadership last. A season's turn
// (keep_seasons) comes after those rows and before the leadership. So does the turn of
// a lost copy whose season gets another release (repairTorrent), after its losses: it
// makes the rows that are missing there, in order. A person's press
// takes the episode's own row and then the season's after its title (seasonTaken), a
// page of bindings the season's after its routes.
//
// Whoever changes or deletes several rows of keep_season_searches,
// keep_season_candidates or keep_seasons, by a cascade too, locks them first in
// the order of their primary key (lockRows): a new source and an edit of a show
// change them without a lock on the titles. A title's own list (keep_candidates) comes
// after that of its season: a renamed profile changes both by its name, also of titles
// that have another one by now.
//
// After all of them comes keep_list, whose rows a transaction locks once,
// near its end (listFlush). keep_history is never waited for, so an event can
// be written at any point, and last of all what changed of a title's copies
// (tellCopies). PruneHistory locks the requests, old candidate reviews, the losses
// that count no more, the seasons nobody uses, the leadership and then the records of
// repairs, and nothing else.
func (s *Store) lockChoice(ctx context.Context, keepID int64, title core.RatingKey) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(hold_id,0) FROM keep_bindings WHERE keep_id=? AND title_key=?`+store.ForUpdate(store.DialectOf(s.pool)), keepID, title).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrStale
	}
	return id, err
}

// choice is what a row's binding has, locked: its hold and revision, and whether the title
// has more rows, whose bindings are locked with it then.
type choice struct {
	hold, revision int64
	several        bool
	beside         []int64 // the holds of the others, 0 for none
}

// lockChoices is lockChoice for who gives the row a copy or takes it away, for all rows of
// the title are told whom it is for then (tellStories).
func (s *Store) lockChoices(ctx context.Context, keepID int64, title core.RatingKey) (choice, error) {
	rows, err := s.lockStories(ctx, keepID)
	if err != nil {
		return choice{}, err
	}
	c, there := choicesOf(rows)[keepID]
	if !there || !slices.ContainsFunc(rows, func(r storyRow) bool { return r.keep == keepID && r.key == title }) {
		return choice{}, ErrStale
	}
	return c, nil
}

// choicesOf are the choices of rows, which are all of their titles, by row.
func choicesOf(rows []storyRow) map[int64]choice {
	of, out := map[int64][]storyRow{}, map[int64]choice{}
	for _, r := range rows {
		of[r.title] = append(of[r.title], r)
	}
	for _, r := range rows {
		c := choice{hold: r.hold, revision: r.revision, several: len(of[r.title]) > 1}
		for _, o := range of[r.title] {
			if o.keep != r.keep {
				c.beside = append(c.beside, o.hold)
			}
		}
		out[r.keep] = c
	}
	return out
}

// lockBindings locks the bindings of rows, in the order of locks.go.
func (s *Store) lockBindings(ctx context.Context, ids []int64) error {
	if store.DialectOf(s.pool) != store.Postgres {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `SELECT 1 FROM keep_bindings WHERE keep_id IN (`+marks(len(ids))+`) ORDER BY keep_id,title_key FOR UPDATE`, anys(ids)...)
	return err
}

func (s *Store) lockHolds(ctx context.Context, ids ...int64) error {
	if store.DialectOf(s.pool) != store.Postgres || len(ids) == 0 {
		return nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	_, err := s.db.ExecContext(ctx, `SELECT id FROM keep_holds WHERE id IN (`+store.Placeholders(len(ids))+`) ORDER BY id FOR UPDATE`, args...)
	return err
}

// lockRoutes locks the routes a statement or several are about to change, in
// key order: an UPDATE alone takes them in the order it finds them.
func (s *Store) lockRoutes(ctx context.Context, where string, args ...any) error {
	if store.DialectOf(s.pool) != store.Postgres {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `SELECT 1 FROM keep_routes WHERE `+where+` ORDER BY hold_id,provider_id,account_fp,item_id FOR UPDATE`, args...)
	return err
}

// lockHoldRoutes locks the routes of the holds a writer changes, all at once:
// a rebinding and an unkeep change those of more than one.
func (s *Store) lockHoldRoutes(ctx context.Context, holds ...int64) error {
	if len(holds) == 0 {
		return nil
	}
	args := make([]any, len(holds))
	for i, id := range holds {
		args[i] = id
	}
	return s.lockRoutes(ctx, `hold_id IN (`+store.Placeholders(len(holds))+`)`, args...)
}

// lockRead locks every route an account's reading may change: those it
// follows, and all of a hold it records a copy of (trackHold).
func (s *Store) lockRead(ctx context.Context, account string, tied []Route) error {
	where, args := `account_fp=? AND next_due IS NOT NULL`, []any{account}
	for _, r := range tied {
		args = append(args, r.HoldID)
	}
	if len(tied) > 0 {
		where += ` OR hold_id IN (` + store.Placeholders(len(tied)) + `)`
	}
	return s.lockRoutes(ctx, where, args...)
}

// Serialize creation of the destination key too. A missing destination
// has no row to lock and can otherwise appear between lookup and upsert.
// held are the holds it locked, for their routes (lockHoldRoutes): former and that of
// the content, as far as there are any.
func (s *Store) lockContent(ctx context.Context, tx *sql.Tx, former int64, protocol, key string) (held []int64, err error) {
	d := store.DialectOf(s.pool)
	if d != store.Postgres {
		return nil, nil
	}
	if err := s.lockContentKey(ctx, tx, protocol, key); err != nil {
		return nil, err
	}
	return s.WithTx(tx).readIDs(ctx, `SELECT id FROM keep_holds WHERE id=? OR (protocol=? AND content_key=?) ORDER BY id FOR UPDATE`, former, protocol, key)
}

func (s *Store) lockContentKey(ctx context.Context, tx *sql.Tx, protocol, key string) error {
	return store.LockKey(ctx, store.DialectOf(s.pool), tx, "keep/hold/"+protocol+"/"+key)
}

// lockRekey locks the titles bound to hold id, their permanent parks (whose
// IDs it returns), the bindings and the content key, in that order.
func (s *Store) lockRekey(ctx context.Context, tx *sql.Tx, id int64, key string) ([]int64, error) {
	pg := store.DialectOf(s.pool) == store.Postgres
	if pg {
		if _, err := tx.ExecContext(ctx, `SELECT id FROM keep_titles WHERE id IN (SELECT keep_id FROM keep_bindings WHERE hold_id=?)`+rowOrder+` FOR UPDATE`, id); err != nil {
			return nil, err
		}
	}
	parked, err := s.WithTx(tx).lockParked(ctx, releaseHold, id)
	if err != nil || !pg {
		return parked, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT keep_id FROM keep_bindings WHERE hold_id=? ORDER BY keep_id,title_key FOR UPDATE`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	locked := 0
	for rows.Next() {
		locked++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := s.lockContent(ctx, tx, id, "usenet", key); err != nil {
		return nil, err
	}
	// A new binding could have committed while we waited for the source.
	// Retry from the top instead of acquiring another binding out of order.
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_bindings WHERE hold_id=?`, id).Scan(&count); err != nil {
		return nil, err
	}
	if count != locked {
		return nil, ErrStale
	}
	return parked, nil
}

// lockRows locks the rows of a table that a condition selects, in the order of
// its primary key.
func (s *Store) lockRows(ctx context.Context, table, key, where string, args ...any) error {
	if store.DialectOf(s.pool) != store.Postgres {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `SELECT 1 FROM `+table+` WHERE `+where+` ORDER BY `+key+` FOR UPDATE`, args...)
	return err
}

func (s *Store) lockSearches(ctx context.Context, where string, args ...any) error {
	return s.lockRows(ctx, `keep_season_searches`, `show_key,season`, where, args...)
}

func (s *Store) lockSeasonEpisodes(ctx context.Context, where string, args ...any) error {
	return s.lockRows(ctx, `keep_season_candidates`, `keep_id,title_key`, where, args...)
}

func (s *Store) lockSeasons(ctx context.Context, where string, args ...any) error {
	return s.lockRows(ctx, `keep_seasons`, `show_key,season`, where, args...)
}

// titleLocks is what lockTitles is told of a write.
type titleLocks struct {
	rows     []int64         // all rows of the titles, if those are locked already
	back     []int64         // the first rows that can have the copy again that they had (standUp)
	oneByOne bool            // it changes one title after another
	found    []ImportBinding // copies that they are bound to after it (bindFound)
}

// lockTitles locks what a write can come to need of titles, films or episodes, whose first
// rows are locked in the order of their IDs: their further rows, and of all rows the jobs,
// bindings, holds, routes and open losses, each table for all of them before the next
// (locks.go). Is there a title in several versions, or does the write go from title to title,
// it is also the open adds, the rows among a season's episodes and the turns of all seasons of
// the shows that keep the titles: a search that begins for one goes on to those. It returns the
// rows. A row that the write makes after that is nobody else's to wait for.
func (s *Store) lockTitles(ctx context.Context, titles []int64, w titleLocks) (all []int64, err error) {
	if len(titles) == 0 {
		return nil, nil
	}
	if all = w.rows; all == nil {
		if all, err = s.allRows(ctx, titles); err != nil {
			return nil, err
		}
		if err := s.lockKeeps(ctx, all[len(titles):]); err != nil {
			return nil, err
		}
	}
	if store.DialectOf(s.pool) != store.Postgres {
		return all, nil
	}
	in, args := ` IN (`+marks(len(all))+`)`, anys(all)
	if _, err := s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE keep_id`+in, args...); err != nil {
		return nil, err
	}
	if err := s.lockBindings(ctx, all); err != nil {
		return nil, err
	}
	held, losses, of := `SELECT hold_id FROM keep_bindings WHERE hold_id IS NOT NULL AND keep_id`+in, `keep_id`+in, args
	if len(w.back) > 0 {
		// Whoever has such a copy too can have lost it.
		former := `SELECT named_hold FROM keep_bindings WHERE hold_id IS NULL AND named_hold<>0 AND keep_id IN (` + marks(len(w.back)) + `)`
		held, losses = held+` UNION `+former, losses+` OR keep_id IN (SELECT keep_id FROM keep_bindings WHERE hold_id IN (`+former+`))`
		of = append(slices.Clone(args), anys(w.back)...)
	}
	holds, err := s.readIDs(ctx, held, of...)
	if err != nil {
		return nil, err
	}
	for _, b := range w.found { // as bindPage takes them
		if live, _, err := s.lockLive(ctx, b.Hold); err != nil || !live {
			return nil, cmp.Or(err, ErrStale)
		}
		if err := s.tx(ctx, func(tx *sql.Tx) error {
			return s.lockContentKey(ctx, tx, b.Hold.protocol(), b.Hold.ContentKey)
		}); err != nil {
			return nil, err
		}
		if h, err := s.holdOf(ctx, b.Hold); err == nil {
			holds = append(holds, h.ID)
			losses, of = losses+` OR hold_id=? OR keep_id IN (SELECT keep_id FROM keep_bindings WHERE hold_id=?)`, append(slices.Clone(of), h.ID, h.ID)
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	slices.Sort(holds)
	holds = slices.Compact(holds)
	if err := s.lockHolds(ctx, holds...); err != nil {
		return nil, err
	}
	if err := s.lockHoldRoutes(ctx, holds...); err != nil {
		return nil, err
	}
	if ok, err := s.lossesKnown(ctx); err != nil {
		return nil, err
	} else if ok {
		if _, err := s.lockIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND (`+losses+`)`, of...); err != nil {
			return nil, err
		}
	}
	if len(all) == len(titles) && !w.oneByOne {
		return all, nil
	}
	if _, err := s.lockIDs(ctx, `SELECT id FROM keep_dispatches WHERE keep_id`+in, args...); err != nil {
		return nil, err
	}
	if ok, err := s.applied(ctx, "keep", showReasonsStep, showPassStep, seasonStep, seasonTurnStep); err != nil || !ok {
		return all, err
	}
	if err := s.lockSeasonEpisodes(ctx, `keep_id`+in, args...); err != nil {
		return nil, err
	}
	var shows []any
	if err := s.each(ctx, `SELECT DISTINCT source FROM keep_reasons WHERE reason='`+ReasonMonitor+`' AND keep_id IN (`+marks(len(titles))+`)`, func(rows *sql.Rows) error {
		r := Reason{Reason: ReasonMonitor}
		err := rows.Scan(&r.Source)
		shows = append(shows, ShowOf([]Reason{r}))
		return err
	}, anys(titles)...); err != nil || len(shows) == 0 {
		return all, err
	}
	return all, s.lockSeasons(ctx, `show_key IN (SELECT title_key FROM keep_titles WHERE scope='show' AND id IN (`+marks(len(shows))+`))`, shows...)
}

// lockShowWrite locks what a write takes that changes a show's reasons, policy and versions one
// after the other, for one that is locked: its further rows, the jobs, bindings and losses
// of its episodes, and its seasons with their searches.
func (s *Store) lockShowWrite(ctx context.Context, sh showRow) error {
	if store.DialectOf(s.pool) != store.Postgres {
		return nil
	}
	all, err := s.allRows(ctx, []int64{sh.id})
	if err == nil {
		err = s.lockKeeps(ctx, all[1:])
	}
	if err != nil {
		return err
	}
	of := `keep_id IN (` + showRowsSQL + `)`
	source := showReason(sh.id).Source
	if _, err := s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE status IN ('queued','running','waiting') AND `+of, source); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `SELECT 1 FROM keep_bindings WHERE `+of+` ORDER BY keep_id,title_key FOR UPDATE`, source); err != nil {
		return err
	}
	if ok, err := s.lossesKnown(ctx); err != nil {
		return err
	} else if ok {
		if _, err := s.lockIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND `+of, source); err != nil {
			return err
		}
	}
	const seasons = `show_key=?`
	if err := s.lockSearches(ctx, seasons, sh.key); err != nil {
		return err
	}
	if err := s.lockSeasonEpisodes(ctx, seasons, sh.key); err != nil {
		return err
	}
	return s.lockSeasons(ctx, seasons, sh.key)
}

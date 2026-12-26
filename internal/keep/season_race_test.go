package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// raceWorld is for two writers at one lock, which only PostgreSQL has: on SQLite
// they take turns from their beginning.
type raceWorld struct {
	*showWorld
	ctx context.Context
}

func newRaceWorld(t *testing.T, w *showWorld) raceWorld {
	t.Helper()
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("on SQLite writers take turns from their beginning")
	}
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(stop)
	return raceWorld{w, ctx}
}

// begin is do in a transaction of its own, which ends when the test says so.
func (w raceWorld) begin(do func(ctx context.Context, tx *sql.Tx) error) *sql.Tx {
	w.t.Helper()
	tx := must(w.db.BeginTx(w.ctx, nil))
	w.t.Cleanup(func() { _ = tx.Rollback() })
	check(w.t, do(w.ctx, tx))
	return tx
}

// start runs do on another connection and returns once it waits for a lock, beside
// those that wait already.
func (w raceWorld) start(do func(ctx context.Context) error) chan error {
	w.t.Helper()
	const waits = `SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0`
	before := 0
	check(w.t, w.db.QueryRowContext(w.ctx, waits).Scan(&before))
	done := make(chan error, 1)
	go func() { done <- do(w.ctx) }()
	for waiting := before; waiting <= before; time.Sleep(time.Millisecond) {
		select {
		case err := <-done:
			w.t.Fatalf("it did not wait: %v", err)
		default:
		}
		check(w.t, w.db.QueryRowContext(w.ctx, waits).Scan(&waiting))
	}
	return done
}

func (w raceWorld) lead(node string, epoch int64) {
	w.t.Helper()
	w.exec(`INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,?,?,0) ON CONFLICT(id) DO UPDATE SET epoch=excluded.epoch,node_id=excluded.node_id`, epoch, node)
}

func (w raceWorld) dispatches(keep Keep) []Dispatch {
	w.t.Helper()
	return must(w.s.TitleDispatches(w.ctx, keep.ID, keep.TitleKey))
}

// A page of bindings beside "does nothing by itself": whichever has the show
// first, nothing is bound after the edit was made, and none of the two fails.
func TestSeasonPageBesideAutoOff(t *testing.T) {
	off := false
	setup := func(t *testing.T) (raceWorld, []Fill, func(context.Context) error) {
		w, fills := heldShow(t, 5)
		r := newRaceWorld(t, w)
		revision := w.read().revision
		return r, fills, func(ctx context.Context) error {
			_, err := Service{Store: w.s}.EditShow(ctx, actor(2, "sources.manage"), w.show.ID, revision, ShowEdit{Auto: &off})
			return err
		}
	}
	t.Run("the edit first", func(t *testing.T) {
		w, fills, _ := setup(t)
		revision := w.read().revision
		edit := w.begin(func(ctx context.Context, tx *sql.Tx) error {
			_, err := Service{Store: w.s.WithTx(tx)}.EditShow(ctx, actor(2, "sources.manage"), w.show.ID, revision, ShowEdit{Auto: &off})
			return err
		})
		var bound []int64
		page := w.start(func(ctx context.Context) (err error) {
			bound, err = w.s.BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)
			return err
		})
		check(t, edit.Commit())
		if err := <-page; err != nil || len(bound) != 0 {
			t.Errorf("bound %v after the edit, %v", bound, err)
		}
	})
	t.Run("the page first", func(t *testing.T) {
		w, fills, edit := setup(t)
		// check runs under all locks of the page: the edit starts there and waits.
		var edited chan error
		bound, err := w.s.BindHeld(w.ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, func() error {
			edited = w.start(edit)
			return nil
		})
		if err != nil || len(bound) != len(fills) {
			t.Errorf("bound %v, %v", bound, err)
		}
		if err := <-edited; err != nil || w.read().policy.Auto {
			t.Errorf("the edit: %v", err)
		}
	})
}

// A person's press beside the send of the season's job: the add is made once and
// becomes the person's, or it is not made and the person's search starts.
func TestSeasonTakeOverBesideSend(t *testing.T) {
	setup := func(t *testing.T) (raceWorld, Job, func(context.Context) error) {
		w := newRaceWorld(t, newShowWorld(t, Policy{All: true}, 1))
		w.pass(20)
		j := w.season(Job{Status: JobRunning})
		return w, j, func(ctx context.Context) error {
			_, err := wishes(w.s).Keep(ctx, actor(1, "sources.manage"), j.TitleKey)
			return err
		}
	}
	t.Run("the send first", func(t *testing.T) {
		w, j, press := setup(t)
		var d Dispatch
		send := w.begin(func(ctx context.Context, tx *sql.Tx) (err error) {
			d, err = w.s.WithTx(tx).BeginDispatch(ctx, dispatchFor(j, "acct", hashA))
			return err
		})
		pressed := w.start(press)
		check(t, send.Commit())
		check(t, <-pressed)
		got := must(w.s.Job(w.ctx, j.ID))
		if got.Kind != JobAdd || got.Status != JobParked || got.Outcome != JobDownloading || !got.WaitUntil.Equal(d.ReadAt) || len(w.dispatches(w.find(j.TitleKey))) != 1 {
			t.Fatalf("job %+v", got)
		}
		// The step that sent has lost the job; its answer is for the reading.
		if _, err := w.s.SettleDispatch(w.ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, park); !errors.Is(err, ErrStale) {
			t.Errorf("settled by the step that lost it: %v", err)
		}
	})
	t.Run("the press first", func(t *testing.T) {
		w, j, _ := setup(t)
		press := w.begin(func(ctx context.Context, tx *sql.Tx) error {
			_, err := wishes(w.s.WithTx(tx)).Keep(ctx, actor(1, "sources.manage"), j.TitleKey)
			return err
		})
		send := w.start(func(ctx context.Context) error {
			_, err := w.s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA))
			return err
		})
		check(t, press.Commit())
		if err := <-send; !errors.Is(err, ErrStale) {
			t.Errorf("sent after the press: %v", err)
		}
		if got := must(w.s.Job(w.ctx, j.ID)); got.Kind != JobAdd || got.Status != JobQueued || len(w.dispatches(w.find(j.TitleKey))) != 0 {
			t.Errorf("job %+v", got)
		}
	})
}

// A leader that is replaced while it waits, at an add and at a page: it writes
// nothing, and the next one does both, once.
func TestSeasonTwoLeaders(t *testing.T) {
	handOver := func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE cluster_leader SET epoch=2,node_id='b' WHERE id=1`)
		return err
	}
	t.Run("add", func(t *testing.T) {
		w := newRaceWorld(t, newShowWorld(t, Policy{All: true}, 1))
		w.pass(20)
		w.lead("a", 1)
		j := w.season(Job{Status: JobRunning})
		next := w.begin(handOver)
		send := w.start(func(ctx context.Context) error {
			_, err := w.s.AsLeader("a", 1).BeginDispatch(ctx, dispatchFor(j, "acct", hashA))
			return err
		})
		check(t, next.Commit())
		if err := <-send; !errors.Is(err, ErrNotLeader) || len(w.dispatches(w.find(j.TitleKey))) != 0 {
			t.Fatalf("the former leader sent: %v", err)
		}
		// The next one takes the job over and sends, and nobody does again.
		w.exec(`UPDATE keep_jobs SET owner_node='b' WHERE id=?`, j.ID)
		d := dispatchFor(j, "acct", hashA)
		d.Node = "b"
		b := w.s.AsLeader("b", 2)
		must(b.BeginDispatch(w.ctx, d))
		d.AccountFP = "other"
		if _, err := b.BeginDispatch(w.ctx, d); !errors.Is(err, ErrSendsSpent) {
			t.Errorf("a second send: %v", err)
		}
	})
	t.Run("page", func(t *testing.T) {
		shows, fills := heldShow(t, 5)
		w := newRaceWorld(t, shows)
		w.lead("a", 1)
		next := w.begin(handOver)
		page := w.start(func(ctx context.Context) error {
			_, err := w.s.AsLeader("a", 1).BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)
			return err
		})
		check(t, next.Commit())
		if err := <-page; !errors.Is(err, ErrNotLeader) {
			t.Fatalf("the former leader's page: %v", err)
		}
		if bound := must(w.s.AsLeader("b", 2).BindHeld(w.ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)); len(bound) != len(fills) {
			t.Errorf("the next leader bound %v", bound)
		}
	})
}

// A season's search writes the rows of all versions in the order in which everybody locks
// them, by their keeps, though it has the first rows of all titles before the further ones.
// The second episode was kept after the first had its two versions. Here the other writer
// has the further version of the first episode and goes on to the second.
func TestSeasonOfVersionsBesideAnotherWriter(t *testing.T) {
	w := newRaceWorld(t, newShowWorld(t, Policy{}, 2))
	for n := 1; n <= 2; n++ {
		must(w.s.add(w.ctx, Keep{TitleKey: sxe(1, n), Profile: "HD", Versions: []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}}, owner, "press"))
	}
	season, first := seasonKey{w.show.TitleKey, 1}, &core.Title{Key: sxe(1, 1), Type: core.TypeEpisode, ShowKey: w.show.TitleKey, Season: 1, Episode: 1}
	search := func(ctx context.Context) error {
		kept, reserved, err := w.s.startSeason(ctx, season, "search", first, nil, nil, nil)
		if err == nil && (len(kept) != 4 || !reserved) {
			err = fmt.Errorf("%d episodes, %v", len(kept), reserved)
		}
		return err
	}
	check(t, search(w.ctx))
	w.clock.db = w.clock.db.Add(time.Hour)
	lock := func(ctx context.Context, tx *sql.Tx, k Keep) error {
		return w.s.WithTx(tx).lockSeasonEpisodes(ctx, `keep_id=?`, k.ID)
	}
	other := w.begin(func(ctx context.Context, tx *sql.Tx) error {
		return lock(ctx, tx, versionRow(t, w.s, sxe(1, 1), "uhd"))
	})
	searched := w.start(search)
	check(t, lock(w.ctx, other, versionRow(t, w.s, sxe(1, 2), AutoSlot)))
	check(t, other.Commit())
	check(t, <-searched)
}

// Titles that get another profile are locked in the order of all, a further version of a show
// after the first rows of films and episodes too, though the seasons of that show are looked
// at. Here the other writer has a film and goes on to that version.
func TestMovedProfileBesideAnotherWriter(t *testing.T) {
	w := newRaceWorld(t, newShowWorld(t, Policy{}, 1))
	film := core.MovieKey(1)
	must(w.s.Add(w.ctx, Keep{TitleKey: film, Profile: "Old"}, owner))
	keptIn(t, w.s, w.show.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "Old"}})
	lock := func(ctx context.Context, tx *sql.Tx, title core.RatingKey, slot string) error {
		_, err := tx.ExecContext(ctx, `SELECT 1 FROM keep_titles WHERE title_key=? AND slot=? FOR UPDATE`, title, slot)
		return err
	}
	other := w.begin(func(ctx context.Context, tx *sql.Tx) error { return lock(ctx, tx, film, AutoSlot) })
	moved := w.start(func(ctx context.Context) error { return w.s.MoveProfiles(ctx, []ProfileMove{{From: "Old", To: "New"}}) })
	check(t, lock(w.ctx, other, w.show.TitleKey, "uhd"))
	check(t, other.Commit())
	check(t, <-moved)
}

// An edit of the accounts wakes all who wait for one in the order of their jobs, whatever
// each waits for. The other writer has the first of them and goes on to the last.
func TestAccountsEditedBesideAnotherWriter(t *testing.T) {
	w := newRaceWorld(t, newShowWorld(t, Policy{}, 1))
	var jobs []int64
	for i, waits := range []string{`adds=10`, `wait_account_fp='a'`} {
		k := must(w.s.Add(w.ctx, Keep{TitleKey: core.MovieKey(int64(i + 1))}, owner))
		j := must(w.s.AddJob(w.ctx, Job{KeepID: k.ID, Kind: JobAdd}))
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome='waiting',wait_until=9,due_at=9,`+waits+` WHERE id=?`, j.ID)
		jobs = append(jobs, j.ID)
	}
	lock := func(ctx context.Context, tx *sql.Tx, id int64) error {
		_, err := tx.ExecContext(ctx, `SELECT 1 FROM keep_jobs WHERE id=? FOR UPDATE`, id)
		return err
	}
	other := w.begin(func(ctx context.Context, tx *sql.Tx) error { return lock(ctx, tx, jobs[0]) })
	edited := w.start(func(ctx context.Context) error {
		n, err := w.s.AccountsEdited(ctx)
		if err == nil && n != 2 {
			return fmt.Errorf("it told %d", n)
		}
		return err
	})
	check(t, lock(w.ctx, other, jobs[1]))
	check(t, other.Commit())
	check(t, <-edited)
}

// The show is set to do nothing by itself while the add waits for the
// leadership: it is not sent.
func TestSeasonAddWaitsForTheLeader(t *testing.T) {
	w := newRaceWorld(t, newShowWorld(t, Policy{All: true}, 1))
	w.pass(20)
	w.lead("a", 1)
	j := w.season(Job{Status: JobRunning})
	busy := w.begin(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `SELECT 1 FROM cluster_leader WHERE id=1 FOR UPDATE`)
		return err
	})
	send := w.start(func(ctx context.Context) error {
		_, err := w.s.AsLeader("a", 1).BeginDispatch(ctx, dispatchFor(j, "acct", hashA))
		return err
	})
	off := false
	w.change(ShowEdit{Auto: &off})
	check(t, busy.Rollback())
	if err := <-send; !errors.Is(err, ErrStale) || len(w.dispatches(w.find(j.TitleKey))) != 0 {
		t.Errorf("sent: %v", err)
	}
}

// seasonWriter changes or deletes several rows of one of the seasons' tables.
type seasonWriter struct {
	name, table string
	prepare     func(*showWorld) // nil: nothing
	do          func(*showWorld, context.Context) error
}

// seasonTables says for each table which rows a writer has not reached yet, and
// the first and the last by its primary key.
var seasonTables = map[string]struct{ untouched, first, last string }{
	"keep_season_candidates": {`searches=3 AND ranked='x' AND unasked_until=5`, `keep_id=(SELECT MIN(keep_id) FROM keep_season_candidates)`, `keep_id=(SELECT MAX(keep_id) FROM keep_season_candidates)`},
	"keep_season_searches":   {`state='searching'`, `season=1`, `season=2`},
	"keep_seasons":           {`marks=77 AND seen_at=7`, `season=1`, `season=2`},
}

func seasonWriters() []seasonWriter {
	source := func(w *showWorld, ctx context.Context) error {
		return w.s.askSources(ctx, testEpoch, showAskers(w.t, w.s), kinds{torrents: true})
	}
	edit := func(w *showWorld, ctx context.Context) error {
		return w.s.tx(ctx, func(tx *sql.Tx) error { return w.s.WithTx(tx).startOver(ctx, w.show.TitleKey, testEpoch, true, nil) })
	}
	daily := func(prune func(*Store, context.Context, time.Time) error) func(*showWorld, context.Context) error {
		return func(w *showWorld, ctx context.Context) error {
			return w.s.WithLeaderTx(ctx, func(tx *sql.Tx) error { return prune(w.s.WithTx(tx), ctx, testEpoch) })
		}
	}
	const episodes, searches, seasons = "keep_season_candidates", "keep_season_searches", "keep_seasons"
	return []seasonWriter{
		{"an edit", episodes, nil, edit},
		{"a search that ends", episodes, nil, func(w *showWorld, ctx context.Context) error {
			return w.s.finishSeason(ctx, seasonKey{w.show.TitleKey, 1}, "a", seasonEnd{releases: "[]"})
		}},
		{"a stop", episodes, nil, func(w *showWorld, ctx context.Context) error {
			return w.s.tx(ctx, func(tx *sql.Tx) error {
				ids, err := w.s.WithTx(tx).lockIDs(ctx, `SELECT id FROM keep_titles WHERE title_key IN (?,?)`, sxe(1, 1), sxe(1, 2))
				if err != nil {
					return err
				}
				return w.s.WithTx(tx).endKeeps(ctx, ids, showReason(w.show.ID))
			})
		}},
		{"other numbers", episodes, nil, func(w *showWorld, ctx context.Context) error {
			rows, err := w.s.rowsAt(ctx, []core.RatingKey{sxe(1, 1), sxe(1, 2)})
			if err != nil || len(rows) != 2 {
				return errors.Join(err, fmt.Errorf("%d rows", len(rows)))
			}
			a, b := rows[0].stays(), rows[1].stays()
			a.to, b.to = b.key, a.key
			return w.s.apply(ctx, []step{a, b}, testEpoch)
		}},
		{"a new source", episodes, nil, source},
		{"the daily walk", searches, func(w *showWorld) { w.exec(`DELETE FROM keep_season_candidates`) }, daily((*Store).pruneSeasons)},
		{"a new source", seasons, func(w *showWorld) { w.exec(`UPDATE keep_seasons SET waits=?`, SeasonWaitsNoSource) }, source},
		{"an edit", seasons, nil, edit},
		{"a profile whose titles get another", episodes, nil, func(w *showWorld, ctx context.Context) error {
			return w.s.MoveProfiles(ctx, []ProfileMove{{From: w.read().profile, To: "Other"}})
		}},
		{"a profile whose titles get another", seasons, func(w *showWorld) { w.exec(`UPDATE keep_seasons SET waits=?`, SeasonWaitsNoSource) }, func(w *showWorld, ctx context.Context) error {
			return w.s.MoveProfiles(ctx, []ProfileMove{{From: w.read().profile, To: "Other"}})
		}},
		// It misses only the second, which it would lock first.
		{"a pass", seasons, func(w *showWorld) { w.hold(sxe(1, 1), sxe(1, 2)) }, func(w *showWorld, ctx context.Context) error {
			show := w.read()
			return w.s.WithLeaderTx(ctx, func(tx *sql.Tx) error { return w.s.WithTx(tx).askMissing(ctx, show, testEpoch) })
		}},
		{"other accounts", seasons, func(w *showWorld) {
			w.exec(`UPDATE keep_seasons SET sends='[{"content":"a","until":9,"account":true}]'`)
		}, func(w *showWorld, ctx context.Context) error { return w.s.askAccounts(ctx) }},
		{"the daily walk", seasons, func(w *showWorld) { w.exec(`UPDATE keep_seasons SET show_key=show_key+1`) }, daily((*Store).pruneSeasonTurns)},
	}
}

// seasonRows is a show with rows in all three tables, of which the first by its
// key was written last, so that an update meets it last if nobody sorts.
func seasonRows(t *testing.T, writers ...seasonWriter) *showWorld {
	t.Helper()
	w := newShowWorld(t, Policy{All: true}, 2, 2)
	w.pass(50)
	for season := 1; season <= 2; season++ {
		w.exec(`INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) VALUES(?,?,'a',1,?)`, w.show.TitleKey, season, SeasonSearching)
		k := w.find(sxe(1, season))
		w.exec(`INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile,ranked,searches,unasked_until) VALUES(?,?,?,1,1,1,'HD','x',3,5)`, k.ID, k.TitleKey, w.show.TitleKey)
	}
	w.exec(`UPDATE keep_seasons SET look_at=NULL,waits='release',marks=77,seen_at=7`)
	for _, by := range writers {
		if by.prepare != nil {
			by.prepare(w)
		}
	}
	for table, rows := range seasonTables {
		w.exec(`UPDATE ` + table + ` SET season=season+100 WHERE ` + rows.first)
		w.exec(`UPDATE ` + table + ` SET season=season-100 WHERE season>100`)
	}
	return w
}

func (w *showWorld) untouched(table string) (n int) {
	w.t.Helper()
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT COUNT(*) FROM `+table+` WHERE `+seasonTables[table].untouched).Scan(&n))
	return n
}

// Each of the writers below reaches both rows of its table.
func TestSeasonWriters(t *testing.T) {
	for _, by := range seasonWriters() {
		t.Run(by.name+", "+by.table, func(t *testing.T) {
			w := seasonRows(t, by)
			if n := w.untouched(by.table); n != 2 {
				t.Fatalf("%d rows to begin with", n)
			}
			check(t, by.do(w, t.Context()))
			if n := w.untouched(by.table); n != 0 {
				t.Errorf("%d rows left as they were", n)
			}
		})
	}
}

// A writer of several rows of a season's table takes them in the order of their
// key: while it waits for the first it has not locked the last.
func TestSeasonRowsAreLockedInOrder(t *testing.T) {
	for _, by := range seasonWriters() {
		t.Run(by.name+", "+by.table, func(t *testing.T) {
			w, rows := newRaceWorld(t, seasonRows(t, by)), seasonTables[by.table]
			lock := func(where, or string) *sql.Tx {
				return w.begin(func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `SELECT 1 FROM `+by.table+` WHERE `+where+` FOR UPDATE`+or)
					return err
				})
			}
			first := lock(rows.first, "")
			done := w.start(func(ctx context.Context) error { return by.do(w.showWorld, ctx) })
			check(t, lock(rows.last, " NOWAIT").Rollback())
			check(t, first.Commit())
			check(t, <-done)
			if n := w.untouched(by.table); n != 0 {
				t.Errorf("%d rows left as they were", n)
			}
		})
	}
}

// A new source beside every other writer of a season's rows, whichever is first: both
// end. It waits for a row that it writes. That of a season's search it leaves as
// it is, and does not wait for. The seasons that the daily walk deletes are of no show
// that is kept, so it has none of them looked at.
func TestNewSourceBesideSeasonWriters(t *testing.T) {
	source := func(w *showWorld, ctx context.Context) error {
		return w.s.askSources(ctx, testEpoch, showAskers(w.t, w.s), kinds{torrents: true})
	}
	for _, by := range seasonWriters() {
		if by.name == "a new source" || by.name == "the daily walk" && by.table == "keep_seasons" {
			continue
		}
		writes := by.table != "keep_season_searches"
		for _, sourceFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, %s, source first %t", by.name, by.table, sourceFirst), func(t *testing.T) {
				w := newRaceWorld(t, seasonRows(t, by))
				w.exec(`UPDATE keep_seasons SET waits=?`, SeasonWaitsNoSource)
				held := w.begin(func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `SELECT 1 FROM `+by.table+` WHERE `+seasonTables[by.table].first+` FOR UPDATE`)
					return err
				})
				other := func(ctx context.Context) error { return by.do(w.showWorld, ctx) }
				added := func(ctx context.Context) error { return source(w.showWorld, ctx) }
				var ends []chan error
				switch {
				case writes && sourceFirst:
					ends = append(ends, w.start(added), w.start(other))
				case writes:
					ends = append(ends, w.start(other), w.start(added))
				case sourceFirst:
					check(t, added(w.ctx)) // though the row is locked
					if n := w.untouched(by.table); n != 2 {
						t.Errorf("%d rows are as they were", n)
					}
					ends = append(ends, w.start(other))
				default:
					// It may wait for what the other has locked besides.
					ends = append(ends, w.start(other), make(chan error, 1))
					go func() { ends[1] <- added(w.ctx) }()
				}
				check(t, held.Commit())
				for i, end := range ends {
					if err := <-end; err != nil {
						t.Errorf("writer %d: %v", i, err)
					}
				}
			})
		}
	}
}

// A person's press on an episode and a page of others bound from a held pack,
// beside each other, the end of a search and a pass, whichever has the season's
// row first: both end. The page is bound if it was first, and else is not, for
// the season is not as it was seen any more.
func TestSeasonPressAndPage(t *testing.T) {
	type writer struct {
		name string
		do   func(*showWorld, context.Context, SeasonSeen, []Fill) error
	}
	press := writer{"a press", func(w *showWorld, ctx context.Context, _ SeasonSeen, _ []Fill) error {
		_, err := w.s.AddJob(ctx, Job{KeepID: w.find(sxe(1, 2)).ID, Kind: JobAdd})
		return err
	}}
	page := writer{"a page", func(w *showWorld, ctx context.Context, seen SeasonSeen, fills []Fill) error {
		bound, err := w.s.BindHeld(ctx, w.show.ID, seen, hashOf(1), fills, fine)
		if err == nil && len(bound) != len(fills) {
			err = fmt.Errorf("bound %v", bound)
		}
		return err
	}}
	search := writer{"a search that ends", func(w *showWorld, ctx context.Context, _ SeasonSeen, _ []Fill) error {
		end := seasonEnd{releases: "[]"}
		for n := 2; n <= 5; n++ {
			end.episodes = append(end.episodes, seasonEpisode{keep: w.find(sxe(1, n)), revision: 1})
		}
		return w.s.finishSeason(ctx, seasonKey{w.show.TitleKey, 1}, "a", end)
	}}
	pass := writer{"a pass", func(w *showWorld, ctx context.Context, _ SeasonSeen, _ []Fill) error {
		show := w.read()
		return w.s.showTx(ctx, show, func(st *Store) error { return st.askMissing(ctx, show, testEpoch) })
	}}
	for _, pair := range [][2]writer{{press, page}, {press, search}, {press, pass}, {page, search}, {page, pass}} {
		for range 2 {
			pair[0], pair[1] = pair[1], pair[0]
			t.Run(pair[0].name+", then "+pair[1].name, func(t *testing.T) {
				w, all := heldShow(t, 5)
				w.exec(pinsTable)
				w.exec(`INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) VALUES(?,1,'a',1,?)`, w.show.TitleKey, SeasonSearching)
				for n := 2; n <= 5; n++ {
					k := w.find(sxe(1, n))
					w.exec(`INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile) VALUES(?,?,?,1,1,1,'HD')`, k.ID, k.TitleKey, w.show.TitleKey)
				}
				var fills []Fill // of the third and the fourth
				for _, f := range all {
					if n := f.TitleKey.Episode(); n == 3 || n == 4 {
						fills = append(fills, f)
					}
				}
				seen := SeasonSeen{1, must(w.s.readSeason(t.Context(), seasonKey{w.show.TitleKey, 1})).marks}
				var errs [2]error
				if store.DialectOf(w.db) == store.Postgres {
					r := newRaceWorld(t, w)
					held := r.begin(func(ctx context.Context, tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, `SELECT 1 FROM keep_seasons WHERE season=1 FOR UPDATE`)
						return err
					})
					var ends []chan error
					for _, one := range pair {
						ends = append(ends, r.start(func(ctx context.Context) error { return one.do(w, ctx, seen, fills) }))
					}
					check(t, held.Commit())
					errs = [2]error{<-ends[0], <-ends[1]}
				} else {
					for i, one := range pair {
						errs[i] = one.do(w, t.Context(), seen, fills)
					}
				}
				for i, err := range errs {
					if late := i == 1 && pair[i].name == page.name; late && !errors.Is(err, ErrStale) || !late && err != nil {
						t.Errorf("%s: %v", pair[i].name, err)
					}
				}
			})
		}
	}
}

// A press goes by the versions that the title has once it has the title: here another person
// chooses other ones while it waits.
func TestPressWhileVersionsChange(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []Version
		do   string // the jobs that a Search begins
		pick int    // the versions that a pick is given, of which it is for the first that stands
	}{
		{"one more", []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}, "auto retry, uhd retry", 2},
		{"another one", []Version{{"uhd", "4K"}}, "uhd retry", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, film := newRaceWorld(t, newShowWorld(t, Policy{}, 1)), core.MovieKey(1)
			k := must(w.s.Add(w.ctx, Keep{TitleKey: film, Profile: "HD"}, owner))
			w.exec(pinsTable)
			w.exec(`UPDATE keep_jobs SET status='cancelled',due_at=NULL`)
			meanwhile := func(press func(context.Context) error) error {
				w.exec(`DELETE FROM keep_titles WHERE id<>? AND title_key=?`, k.ID, film)
				w.exec(`UPDATE keep_titles SET has_version=1 WHERE id=?`, k.ID)
				other := w.begin(func(ctx context.Context, tx *sql.Tx) error {
					if _, err := lockKeep(ctx, tx, k.ID); err != nil {
						return err
					}
					_, err := w.s.WithTx(tx).setVersions(ctx, []int64{k.ID}, tc.want)
					return err
				})
				pressed := w.start(press)
				check(t, other.Commit())
				return <-pressed
			}
			svc, got, first := Service{Store: w.s}, 0, ""
			err := meanwhile(func(ctx context.Context) error {
				return svc.pickTx(ctx, film, false, func(_ *Store, _ *sql.Tx, k Keep, versions []Keep, _ *Job) error {
					got, first = len(versions), k.Slot
					return nil
				})
			})
			if err != nil || got != tc.pick || first != tc.want[0].ID {
				t.Errorf("a pick is given %d versions and is for %q: %v", got, first, err)
			}
			check(t, meanwhile(func(ctx context.Context) error {
				_, err := svc.Act(ctx, keeper, film, ActionSearch)
				return err
			}))
			if got := began(t, w.s, film, 0); got != tc.do {
				t.Errorf("began %q, want %q", got, tc.do)
			}
		})
	}
}

// Whoever changes the lists offered for a title takes that of its season first and then its
// own. A renamed profile finds them by its name, and the title can have another one by then:
// so no lock of a title comes before.
func TestListsOfATitleAreLockedInOneOrder(t *testing.T) {
	for name, do := range map[string]func(raceWorld, Keep, context.Context) error{
		"a renamed profile": func(w raceWorld, _ Keep, ctx context.Context) error {
			return w.s.MoveProfiles(ctx, []ProfileMove{{From: "HD", To: "New", Renamed: true}})
		},
		"another order": func(w raceWorld, _ Keep, ctx context.Context) error {
			_, _, _, err := w.follower().Check(ctx, 0)
			return err
		},
		"a pick": func(w raceWorld, k Keep, ctx context.Context) error {
			return w.s.tx(ctx, func(tx *sql.Tx) error { return w.s.WithTx(tx).revokeChoices(ctx, k.ID, k.TitleKey) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newRaceWorld(t, newShowWorld(t, Policy{All: true}, 1))
			w.pass(20)
			k := w.find(sxe(1, 1))
			w.exec(`INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates,choices) VALUES(?,?,1,1,'HD',1,'{}','[1]')`, k.ID, k.TitleKey)
			w.exec(`INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile,choices) VALUES(?,?,?,1,1,1,'HD','[1]')`, k.ID, k.TitleKey, w.show.TitleKey)
			w.exec(`UPDATE keep_titles SET profile='Other' WHERE id=?`, k.ID)
			w.tvdb(numbered(1), true)
			lock := func(table, or string) *sql.Tx {
				return w.begin(func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `SELECT 1 FROM `+table+` WHERE keep_id=? FOR UPDATE`+or, k.ID)
					return err
				})
			}
			season := lock("keep_season_candidates", "")
			done := w.start(func(ctx context.Context) error { return do(w, k, ctx) })
			check(t, lock("keep_candidates", " NOWAIT").Rollback())
			check(t, season.Commit())
			check(t, <-done)
		})
	}
}

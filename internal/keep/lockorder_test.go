package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// parkFixture is four kept episodes, all bound to one provisional Usenet
// hold and parked permanently. The jobs' IDs run against both the index
// order (keep, title) and the heap order: the lowest ID is of the last keep
// and its row was rewritten last.
type parkFixture struct {
	hold Hold
	jobs []Job // ascending ID
}

func newParkFixture(t *testing.T, s *Store, db *sql.DB) parkFixture {
	t.Helper()
	ctx := t.Context()
	f := parkFixture{hold: must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:pack"}))}
	for e := 1; e <= 4; e++ {
		k := keptEpisode(t, s, 1, e)
		check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: f.hold.ID, BoundBy: BoundByMatch}))
	}
	for e := 4; e > 0; e-- {
		f.jobs = append(f.jobs, episodeJob(t, s, 1, e, Job{Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
	}
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET updated_at=updated_at+1 WHERE id=?`, f.jobs[0].ID))
	return f
}

// Every writer that locks several jobs takes them in ascending ID order
// (lockIDs, the order in locks.go): stopped at the lowest job it needs, it
// holds none of the others yet. Each writer's outcome is the same on SQLite,
// where writers serialize at BEGIN and the probe does not apply.
func TestJobLocksAscend(t *testing.T) {
	for _, tc := range []struct {
		name string
		jobs func(parkFixture) []Job // the jobs the writer locks
		run  func(context.Context, *Store, parkFixture) (int, error)
		want func(parkFixture) map[int64]string // each job's park after it
	}{
		{"leadership start", func(f parkFixture) []Job { return f.jobs }, func(ctx context.Context, s *Store, _ parkFixture) (int, error) {
			return s.RequeueParked(ctx)
		}, nil},
		{"settings", func(f parkFixture) []Job { return f.jobs[2:3] }, func(ctx context.Context, s *Store, f parkFixture) (int, error) {
			_, err := s.Update(ctx, must(s.Get(ctx, f.jobs[2].KeepID)))
			return 1, err
		}, nil},
		{"rekey", func(f parkFixture) []Job { return f.jobs }, func(ctx context.Context, s *Store, f parkFixture) (int, error) {
			_, err := s.RekeyUsenet(ctx, f.hold.ID, "nzb:pack")
			return 4, err
		}, nil},
		{"unkeep", func(f parkFixture) []Job { return f.jobs[2:3] }, func(ctx context.Context, s *Store, f parkFixture) (int, error) {
			_, err := s.RemoveReason(ctx, f.jobs[2].KeepID, owner)
			return 0, err
		}, func(f parkFixture) map[int64]string {
			return map[int64]string{f.jobs[0].ID: ParkPermanent, f.jobs[1].ID: ParkPermanent, f.jobs[3].ID: ParkPermanent}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, _ := newTestStore(t)
			ctx := t.Context()
			f := newParkFixture(t, s, db)
			locked := tc.jobs(f)
			want := map[int64]string{}
			for _, j := range f.jobs {
				want[j.ID] = ParkPermanent
			}
			for _, j := range locked {
				want[j.ID] = ""
			}
			if tc.want != nil {
				want = tc.want(f)
			}
			var n int
			run := func(ctx context.Context, tx *sql.Tx) (err error) {
				n, err = tc.run(ctx, s.WithTx(tx), f)
				return err
			}
			if store.DialectOf(db) == store.Postgres {
				blocker, done := blockedWriter(t, db, `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE`, locked[0].ID, run)
				for _, j := range locked[1:] {
					if !free(t, blocker, j.ID) {
						t.Errorf("job %d was locked before job %d", j.ID, locked[0].ID)
					}
				}
				check(t, blocker.Rollback())
				check(t, <-done)
			} else {
				tx := must(db.BeginTx(ctx, nil))
				check(t, run(ctx, tx))
				check(t, tx.Commit())
			}
			if tc.want == nil && n != len(locked) {
				t.Errorf("changed %d jobs, want %d", n, len(locked))
			}
			got := map[int64]string{}
			rows := must(db.QueryContext(ctx, `SELECT id,park FROM keep_jobs`))
			defer rows.Close()
			for rows.Next() {
				var id int64
				var park string
				check(t, rows.Scan(&id, &park))
				got[id] = park
			}
			check(t, rows.Err())
			if !maps.Equal(got, want) {
				t.Errorf("jobs after: %v, want %v", got, want)
			}
		})
	}
}

// free locks job id in tx unless another transaction holds it.
func free(t *testing.T, tx *sql.Tx, id int64) bool {
	t.Helper()
	var got int64
	err := tx.QueryRowContext(t.Context(), `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE SKIP LOCKED`, id).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	check(t, err)
	return true
}

// A page of keeps that end waits for a job of its last one before it holds
// anything of the first: a hold, or a binding.
func TestEndKeepsLocksByTable(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	var ids []int64
	var last Job
	for n := 1; n <= 2; n++ {
		k := keptEpisode(t, s, 1, n)
		h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashOf(n)}))
		check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch}))
		last = episodeJob(t, s, 1, n, Job{})
		ids = append(ids, k.ID)
	}
	blocker, done := blockedWriter(t, db, `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE`, last.ID, func(ctx context.Context, tx *sql.Tx) error {
		return s.WithTx(tx).endKeeps(ctx, ids, owner)
	})
	for table, want := range map[string]int{"keep_holds": 2, "keep_bindings": 2} {
		rows := 0
		check(t, s.WithTx(blocker).each(ctx, `SELECT 1 FROM `+table+` FOR UPDATE SKIP LOCKED`, func(*sql.Rows) error { rows++; return nil }))
		if rows != want {
			t.Errorf("%d rows of %s are free, want %d", rows, table, want)
		}
	}
	check(t, blocker.Rollback())
	check(t, <-done)
	if left := must(s.List(ctx)); len(left) != 0 {
		t.Fatalf("%d keeps left", len(left))
	}
}

// The maintainer's case: a rekey of a hold several keeps bind races the
// leadership start's release of every permanent park. Both queue at the
// lowest job holding no other, and both finish once it is free.
func TestRekeyRacesStartupRelease(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newParkFixture(t, s, db)
	blocker, start := blockedWriter(t, db, `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE`, f.jobs[0].ID, func(ctx context.Context, tx *sql.Tx) error {
		_, err := s.WithTx(tx).RequeueParked(ctx)
		return err
	})
	tx := must(db.BeginTx(ctx, nil))
	defer tx.Rollback()
	var pid int
	check(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	rekey := make(chan error, 1)
	go func() {
		_, err := s.WithTx(tx).RekeyUsenet(ctx, f.hold.ID, "nzb:pack")
		if err == nil {
			err = tx.Commit()
		}
		rekey <- err
	}()
	for {
		var waiting bool
		check(t, blocker.QueryRowContext(ctx, "SELECT cardinality(pg_blocking_pids(CAST(? AS INTEGER)))>0", pid).Scan(&waiting))
		if waiting {
			break
		}
	}
	for _, j := range f.jobs[1:] {
		if !free(t, blocker, j.ID) {
			t.Errorf("job %d held while both wait", j.ID)
		}
	}
	check(t, blocker.Rollback())
	check(t, <-start)
	check(t, <-rekey)
	for _, j := range f.jobs {
		if got := must(s.Job(ctx, j.ID)); got.Park != "" || !got.WaitUntil.IsZero() {
			t.Errorf("job %d still parked: %+v", j.ID, got)
		}
	}
}

// lockedRows are the rows of Keep's tables that writers wait for each other at, in the order
// of locks.go: the tables, and in each its rows.
var lockedRows = []struct{ table, order string }{
	{"keep_titles", rowOrder},
	{"keep_jobs", ` ORDER BY id`},
	{"keep_bindings", ` ORDER BY keep_id,title_key`},
	{"keep_holds", ` ORDER BY id`},
	{"keep_routes", ` ORDER BY hold_id,provider_id,account_fp,item_id`},
	{"keep_losses", ` ORDER BY id`},
	{"keep_dispatches", ` ORDER BY id`},
	{"keep_season_searches", ` ORDER BY show_key,season`},
	{"keep_season_candidates", ` ORDER BY keep_id,title_key`},
	{"keep_seasons", ` ORDER BY show_key,season`},
}

type lockedRow struct{ table, at string }

// freeRows are those that nobody else has locked, in their order.
func freeRows(ctx context.Context, t *testing.T, tx *sql.Tx) (out []lockedRow) {
	t.Helper()
	for _, of := range lockedRows {
		rows := must(tx.QueryContext(ctx, `SELECT CAST(ctid AS TEXT) FROM `+of.table+of.order+` FOR UPDATE SKIP LOCKED`))
		for rows.Next() {
			r := lockedRow{table: of.table}
			check(t, rows.Scan(&r.at))
			out = append(out, r)
		}
		check(t, errors.Join(rows.Err(), rows.Close()))
	}
	return out
}

// locksInOrder runs a writer again and again, each time with another of the rows that it takes
// held by somebody else, and looks at what it has by the time it waits for that one: nothing
// that comes after it. Whatever it writes is rolled back. It returns the tables it goes to.
func locksInOrder(t *testing.T, db *sql.DB, run func(context.Context, *sql.Tx) error) map[string]int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	begin := func() *sql.Tx {
		tx := must(db.BeginTx(ctx, nil))
		t.Cleanup(func() { tx.Rollback() })
		return tx
	}
	all := begin()
	order := freeRows(ctx, t, all)
	check(t, all.Rollback())
	writer := begin()
	if err := run(ctx, writer); err != nil {
		t.Fatal(err)
	}
	beside := begin()
	free := freeRows(ctx, t, beside)
	check(t, errors.Join(beside.Rollback(), writer.Rollback()))
	tables := map[string]int{}
	for i, row := range order {
		if slices.Contains(free, row) {
			continue // it does not need that
		}
		tables[row.table]++
		blocker := begin()
		must(blocker.ExecContext(ctx, `SELECT 1 FROM `+row.table+` WHERE ctid=CAST(? AS TID) FOR UPDATE`, row.at))
		writer := begin()
		var pid int
		check(t, writer.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
		done := make(chan error, 1)
		go func() { done <- run(ctx, writer) }()
		for waits := false; !waits; {
			select {
			case err := <-done:
				t.Fatalf("it does not wait for %v: %v", row, err)
			default:
			}
			check(t, blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()=ANY(pg_blocking_pids(CAST(? AS INTEGER)))`, pid).Scan(&waits))
		}
		free := freeRows(ctx, t, blocker)
		for _, later := range order[i+1:] {
			if !slices.Contains(free, later) {
				t.Errorf("it has %v, %d of its table, while it waits for %v", later, slices.IndexFunc(order, func(r lockedRow) bool { return r == later })-slices.IndexFunc(order, func(r lockedRow) bool { return r.table == later.table }), row)
			}
		}
		check(t, blocker.Rollback())
		check(t, <-done)
		check(t, writer.Rollback())
	}
	return tables
}

// Whoever changes several versions of a title, or several titles, takes all rows that it can
// come to need in one order, and so waits for nobody who waits for it. Here each of the ways
// in, for two episodes in two versions whose rows, losses and torrents have their IDs in turn.
func TestWritersOfVersionsLockInOrder(t *testing.T) {
	w := newTellWorld(t)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx, both, first := t.Context(), []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}, []Version{{AutoSlot, "HD"}}
	service, _ := w.service()
	w.season(1, 2, 10, 11)
	one := must(w.s.Add(ctx, Keep{TitleKey: ep(1), Profile: "HD"}, owner))
	two := must(w.s.Add(ctx, Keep{TitleKey: ep(2), Profile: "HD"}, owner))
	show := must(w.s.Add(ctx, Keep{TitleKey: core.ShowKey(1), Scope: ScopeShow, Profile: "HD", Monitor: must(json.Marshal(ShowPolicy{Policy: Policy{All: true}}))}, owner))
	keptIn(t, w.s, ep(1), both)
	keptIn(t, w.s, ep(2), both)
	rows := []Keep{one, two, versionRow(t, w.s, ep(1), "uhd"), versionRow(t, w.s, ep(2), "uhd")}
	for n, k := range rows {
		h := must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(n + 1), VaultKey: w.descriptor(n+1, 5)}))
		check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("item", n), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
		w.exec(`UPDATE keep_bindings SET hold_id=?,named_hold=?,bound_by='match',file_path='e',payload_crc=5,ever_held=1 WHERE keep_id=?`, h.ID, h.ID, k.ID)
		w.exec(`INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile) VALUES(?,?,?,2,1,1,'HD') ON CONFLICT DO NOTHING`, k.ID, k.TitleKey, show.TitleKey)
	}
	for n, k := range slices.Backward(rows) {
		w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,due,why) VALUES(?,?,'a','gone',1,1,?,'no-release')`, k.ID, n+1, ms(w.clock.db.Add(time.Hour)))
	}
	for n := 1; n <= 2; n++ {
		w.exec(`INSERT INTO keep_members(show_id,title_key,external_id,season,episode,out) VALUES(?,?,?,2,?,1)`, show.ID, int64(ep(n)), fmt.Sprint("tmdb:", 9+n), n)
		w.exec(`INSERT INTO keep_seasons(show_key,season) VALUES(?,?) ON CONFLICT DO NOTHING`, show.TitleKey, n)
	}
	w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT id,'monitor',?,0 FROM keep_titles WHERE scope='title' AND version_of IS NULL`, fmt.Sprint(show.ID))
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',park='',wait_until=?,due_at=?`, ms(w.clock.db.Add(time.Hour)), ms(w.clock.db.Add(time.Hour)))
	w.exec(`UPDATE keep_bindings SET story=(SELECT external_id FROM keep_members m WHERE m.title_key=keep_bindings.title_key)`)
	missing := `UPDATE keep_bindings SET hold_id=NULL`
	in := func(tx *sql.Tx) Service {
		s := service
		s.Store = w.s.WithTx(tx)
		return s
	}
	listed := core.EpisodeList{Listed: true, Episodes: []core.ListedEpisode{{Key: ep(1), IDs: core.IDs{TMDB: 10}, Season: 2, Episode: 1, AirDate: day(1)}, {Key: ep(2), IDs: core.IDs{TMDB: 11}, Season: 2, Episode: 2, AirDate: day(1)}}}
	found := w.foundTorrent(4, ep(1))
	w.descriptor(4, 5) // as it is held
	found.Routes[0].ItemID, found.Fills[0].Route.ItemID, found.Fills[0].Binding.proof.crc = "item3", "item3", 5
	copies := []ImportCopy{{File: 1}, {File: 2}}
	unwanted := []ImportEpisode{{Key: ep(1), Season: 2, Episode: 1, File: 1}, {Key: ep(2), Season: 2, Episode: 2, File: 2}}
	const chosen = `INSERT INTO keep_show_choices(show_id,episode,choice,import_id) SELECT show_id,external_id,'on',9 FROM keep_members ON CONFLICT(show_id,episode) DO UPDATE SET choice='on',import_id=9`
	const further = `(SELECT id FROM keep_titles WHERE version_of IS NOT NULL)`
	for _, tc := range []struct {
		name   string
		before []string // they stay for what comes after
		run    func(context.Context, *sql.Tx) error
		tables []string // some that it goes to, else the test says nothing
	}{
		{"the versions of a page", nil, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).setVersions(ctx, []int64{one.ID, two.ID}, first)
			return err
		}, []string{"keep_jobs", "keep_routes", "keep_losses", "keep_season_candidates"}},
		// To the end, onto a torrent that another title has and has lost.
		{"an import binds a third one", nil, func(ctx context.Context, tx *sql.Tx) error {
			st := w.s.WithTx(tx)
			row, err := st.keepImportedFilm(ctx, importRow{key: ep(1), by: 7, version: "sd", profile: "SD"}, []ImportBinding{found})
			if err != nil {
				return err
			}
			bound, err := st.bindFound(ctx, 0, found, must(st.Vacancies(ctx, []int64{row})), nil)
			if err == nil && len(bound) != 1 {
				err = errors.New("nothing is bound")
			}
			return err
		}, []string{"keep_holds", "keep_routes", "keep_losses", "keep_season_candidates"}},
		{"an import binds a copy that another title lost", []string{`UPDATE keep_bindings SET hold_id=NULL WHERE keep_id=` + fmt.Sprint(rows[3].ID)}, func(ctx context.Context, tx *sql.Tx) error {
			st := w.s.WithTx(tx)
			row, err := st.keepImportedFilm(ctx, importRow{key: ep(1), by: 7, version: "sd", profile: "SD"}, []ImportBinding{found})
			if err != nil {
				return err
			}
			bound, err := st.bindFound(ctx, 0, found, must(st.Vacancies(ctx, []int64{row})), nil)
			if err == nil && len(bound) != 1 {
				err = errors.New("nothing is bound")
			}
			return err
		}, []string{"keep_holds", "keep_routes", "keep_losses", "keep_season_candidates"}},
		{"an import joins a show", []string{`UPDATE keep_bindings SET hold_id=named_hold`}, func(ctx context.Context, tx *sql.Tx) error {
			r := importRow{ImportTitle: ImportTitle{Show: true, Wanted: true, Shows: Policy{All: true, Specials: true}, Beside: &ImportBeside{was: map[core.RatingKey]bool{ep(1): true, ep(2): true}}}, key: show.TitleKey, by: 7, version: "sd", profile: "SD"}
			return w.s.WithTx(tx).keepImported(ctx, &r, listed, map[core.RatingKey]bool{ep(1): true, ep(2): true}, nil, false, w.clock.db)
		}, []string{"keep_jobs", "keep_losses", "keep_season_candidates", "keep_seasons"}},
		{"an import ends a show", []string{chosen, missing}, func(ctx context.Context, tx *sql.Tx) error {
			r := importRow{id: 9, ImportTitle: ImportTitle{Show: true, Began: true, Wanted: true, Copies: copies, Episodes: unwanted}, key: show.TitleKey, by: 7, version: "sd", profile: "SD"}
			return w.s.WithTx(tx).endShowImport(ctx, r)
		}, []string{"keep_jobs", "keep_losses", "keep_season_candidates", "keep_seasons"}},
		{"an import lets go of a show", []string{chosen, `UPDATE keep_titles SET monitor='{"seasons":[],"future":false}' WHERE scope='show'`, `UPDATE keep_reasons SET source='7' WHERE keep_id=` + fmt.Sprint(show.ID)}, func(ctx context.Context, tx *sql.Tx) error {
			r := importRow{id: 9, ImportTitle: ImportTitle{Show: true, Began: true, Copies: copies, Episodes: unwanted}, key: show.TitleKey, by: 7, version: "sd", profile: "SD"}
			st := w.s.WithTx(tx)
			if err := st.endShowImport(ctx, r); err != nil {
				return err
			}
			if left := must(st.Reasons(ctx, show.ID)); len(left) != 0 {
				return fmt.Errorf("kept by %+v", left)
			}
			return nil
		}, []string{"keep_seasons"}},
		{"an episode is switched off", []string{`UPDATE keep_titles SET monitor='` + string(show.Monitor) + `' WHERE scope='show'`, `UPDATE keep_reasons SET source='' WHERE keep_id=` + fmt.Sprint(show.ID), `UPDATE keep_bindings SET story='tmdb:10',hold_id=named_hold`}, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).chooseEpisode(ctx, keeper, show.TitleKey, ep(1), "tmdb:10", false, nil)
			return err
		}, []string{"keep_losses", "keep_season_candidates", "keep_seasons"}},
		{"a show lets go", nil, func(ctx context.Context, tx *sql.Tx) error {
			st := w.s.WithTx(tx)
			return st.letGo(ctx, must(st.readShow(ctx, show.ID)), []int64{one.ID, two.ID}, false)
		}, []string{"keep_jobs"}},
		{"one that wished goes", nil, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).RemoveReason(ctx, one.ID, owner)
			return err
		}, []string{"keep_jobs"}},
		{"a search", []string{missing}, func(ctx context.Context, tx *sql.Tx) error {
			_, err := in(tx).Act(ctx, keeper, ep(1), ActionSearch)
			return err
		}, []string{"keep_season_candidates", "keep_seasons"}},
		{"a pick", []string{`INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates,choices)
 SELECT k.id,k.title_key,k.revision,b.revision,k.profile,` + fmt.Sprint(ms(w.clock.db)) + `,'{"episode":"tmdb:10","eligible":[{"name":"Signal"}],"ruledOut":[]}','[{"token":"t","row":0,"choice":{"v":1,"source":"s","release":"r","content":"` + hashA + `"}}]'
 FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id WHERE k.id=` + fmt.Sprint(rows[2].ID)}, func(ctx context.Context, tx *sql.Tx) error {
			_, err := in(tx).OfVersion("uhd").Pick(ctx, keeper, ep(1), "t")
			return err
		}, []string{"keep_season_candidates", "keep_seasons"}},
		// The second version goes on with its own add, after the first has a new job.
		{"a retry with a stop", []string{`UPDATE keep_jobs SET selection_stop='permission denied' WHERE keep_id IN ` + further,
			`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 SELECT CAST(id AS TEXT),'p','torbox','a','c',CAST(id AS TEXT),'keep-new',id,keep_id,title_key,'','','a','authorized',0,0,0 FROM keep_jobs WHERE keep_id IN ` + further}, func(ctx context.Context, tx *sql.Tx) error {
			_, err := in(tx).Act(ctx, keeper, ep(1), ActionRetry)
			return err
		}, []string{"keep_dispatches", "keep_season_candidates", "keep_seasons"}},
		{"a wish", []string{`DELETE FROM keep_dispatches`, `DELETE FROM keep_jobs`, `UPDATE keep_bindings SET ever_held=0`, `DELETE FROM keep_reasons WHERE reason='owner' AND keep_id<>` + fmt.Sprint(show.ID)}, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).addExisting(ctx, Keep{TitleKey: ep(1), Scope: ScopeTitle, Slot: AutoSlot, Profile: "HD"}, owner)
			return err
		}, []string{"keep_losses", "keep_season_candidates", "keep_seasons"}},
		// A requested film goes this way too. Versions that are named count only for a title without
		// rows, which nobody can wait for: one that has rows keeps those it has.
		{"one that somebody asked for, in versions that are named", nil, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).add(ctx, Keep{TitleKey: two.TitleKey, Profile: "HD", Versions: both, chosen: true}, Reason{ReasonRequest, "7"}, "a press")
			return err
		}, []string{"keep_losses", "keep_season_candidates", "keep_seasons"}},
		{"an episode is switched on", []string{`UPDATE keep_reasons SET reason='list' WHERE reason='owner'`}, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).chooseEpisode(ctx, keeper, show.TitleKey, ep(1), "tmdb:10", true, nil)
			return err
		}, []string{"keep_losses", "keep_season_candidates", "keep_seasons"}},
		// The first stands again, and is searched for, as the other one ends.
		{"another version for the first", []string{`UPDATE keep_bindings SET bound_by='' WHERE keep_id NOT IN ` + further, `UPDATE keep_titles SET has_version=0 WHERE scope='title' AND version_of IS NULL`,
			`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(` + fmt.Sprint(one.ID) + `,'owner','',0)`}, func(ctx context.Context, tx *sql.Tx) error {
			return in(tx).SetVersions(ctx, keeper, ep(1), first, nil)
		}, []string{"keep_losses", "keep_season_candidates", "keep_seasons"}},
		// With the copy it had, which another title has too and has lost.
		{"the first one again", []string{`UPDATE keep_bindings SET bound_by='match' WHERE keep_id NOT IN ` + further,
			`UPDATE keep_bindings SET hold_id=(SELECT f.named_hold FROM keep_bindings f WHERE f.title_key<>keep_bindings.title_key AND f.keep_id NOT IN ` + further + `) WHERE keep_id IN ` + further}, func(ctx context.Context, tx *sql.Tx) error {
			did, err := w.s.WithTx(tx).setVersions(ctx, []int64{one.ID}, both)
			if err == nil && len(did.missing) > 0 {
				err = errors.New("without its copy")
			}
			return err
		}, []string{"keep_holds", "keep_routes", "keep_losses"}},
		{"an import has the first one again", nil, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).keepImportedFilm(ctx, importRow{key: ep(1), by: 7, version: AutoSlot, profile: "HD"}, nil)
			return err
		}, []string{"keep_holds", "keep_routes", "keep_losses"}},
		{"an import brings a third one", nil, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).keepImportedFilm(ctx, importRow{key: ep(1), by: 7, version: "sd", profile: "SD"}, nil)
			return err
		}, []string{"keep_holds", "keep_routes", "keep_losses", "keep_season_candidates"}},
		{"nobody keeps it", []string{`DELETE FROM keep_reasons WHERE keep_id=` + fmt.Sprint(two.ID),
			`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(` + fmt.Sprint(two.ID) + `,'left','3',0),(` + fmt.Sprint(two.ID) + `,'request','7',0)`}, func(ctx context.Context, tx *sql.Tx) error {
			_, err := in(tx).Stop(ctx, keeper, ep(2))
			return err
		}, []string{"keep_bindings", "keep_losses", "keep_season_candidates"}},
		{"an episode kept twice is switched on", []string{`DELETE FROM keep_titles WHERE version_of IS NOT NULL`, `UPDATE keep_titles SET has_version=1`, missing, `DELETE FROM keep_reasons WHERE reason NOT IN ('monitor','list') OR keep_id=` + fmt.Sprint(two.ID),
			`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(` + fmt.Sprint(two.ID) + `,'monitor','` + fmt.Sprint(show.ID) + `',0)`}, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).chooseEpisode(ctx, keeper, show.TitleKey, ep(1), "tmdb:10", true, nil)
			return err
		}, []string{"keep_losses", "keep_season_candidates", "keep_seasons"}},
		// As a list does that names them. A title that nobody has kept has no rows yet that anybody
		// waits for; a show has those of before, and its episodes.
		{"a show again in versions that are named", []string{`DELETE FROM keep_reasons WHERE keep_id=` + fmt.Sprint(show.ID)}, func(ctx context.Context, tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).keepShow(ctx, Keep{TitleKey: show.TitleKey, Scope: ScopeShow, Profile: "HD", Versions: both, chosen: true}, ShowPolicy{Policy: Policy{All: true}}, Reason{ReasonList, "1"}, nil)
			if err != nil {
				return err
			}
			var set int
			if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_titles WHERE COALESCE(version_of,id)=? AND (version_of IS NOT NULL OR versions_set=1)`, show.ID).Scan(&set); err == nil && set != 2 {
				err = errors.New("not in both, as somebody chose")
			}
			return err
		}, []string{"keep_titles", "keep_seasons"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, q := range tc.before {
				w.exec(q)
			}
			tables := locksInOrder(t, w.db, tc.run)
			t.Log(tables)
			for _, table := range tc.tables {
				if tables[table] == 0 {
					t.Errorf("it takes none of %s", table)
				}
			}
		})
	}
}

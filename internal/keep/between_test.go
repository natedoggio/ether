package keep

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What a person presses waits for one job of those that are due by themselves, whatever
// these are and whenever it is pressed, and the next release of it is tried at once.
// Without a change nobody looks for one again.
func TestPressWaitsForOneJob(t *testing.T) {
	const own = 20
	for _, tc := range []struct {
		name   string
		own    string // what is due by itself
		during int    // the job at which the press comes, 0 for before
		want   int    // the place of the press
		looks  int
	}{
		{"before searches that are due again", `status='waiting',outcome='no-release',wait_until=1,due_at=1`, 0, 0, 1},
		{"before what a show brought", `batch=''`, 0, 0, 1},
		{"while they are searched for", `status='waiting',outcome='no-release',wait_until=1,due_at=1`, 5, 5, 2},
		{"while what a show brought is", `batch=''`, 5, 5, 2},
	} {
		s, db, clock := newTestStore(t)
		ctx := t.Context()
		svc := wishes(s)
		one := actor(1, "sources.manage")
		for n := range int64(own) {
			must(svc.Keep(ctx, one, core.MovieKey(100+n)))
		}
		must(db.ExecContext(ctx, `UPDATE keep_jobs SET `+tc.own))
		var pressed int64
		press := func() { pressed = must(s.Jobs(ctx, must(svc.Keep(ctx, one, core.MovieKey(1))).ID))[0].ID }
		if tc.during == 0 {
			press()
		}
		var got []int64
		steps, looks, changed := 0, 0, false
		first := Between{Changed: func() bool {
			if looks == 0 || changed {
				looks++
			}
			defer func() { changed = false }()
			return changed
		}}
		must(s.WalkDueJobs(ctx, 8, first, func(j Job) (bool, error) {
			if j.ID == pressed {
				if steps++; steps < 4 { // the first three releases are refused
					must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting',due_at=?,revision=revision+1 WHERE id=?`, ms(clock.db), j.ID))
					return true, nil
				}
			}
			got = append(got, j.ID)
			must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL,revision=revision+1 WHERE id=?`, j.ID))
			if len(got) == tc.during {
				press()
				changed = true
			}
			return true, nil
		}))
		if at := slices.Index(got, pressed); at != tc.want || len(got) != own+1 || steps != 4 || looks != tc.looks {
			t.Errorf("%s: job %d of %d, %d steps, %d looks", tc.name, at, len(got), steps, looks)
		}
	}
}

// A press that no claim takes, or whose step changes nothing, has one turn in a pass.
func TestPressThatStaysDue(t *testing.T) {
	for _, claims := range []bool{false, true} {
		s, _, clock := newTestStore(t)
		ctx := t.Context()
		k := must(wishes(s).Keep(ctx, actor(1, "sources.manage"), core.MovieKey(1)))
		n := 0
		must(s.WalkDueJobs(ctx, 8, Between{}, func(j Job) (bool, error) {
			clock.db = clock.db.Add(time.Second)
			if n++; j.KeepID != k.ID {
				t.Errorf("job %+v", j)
			}
			return claims, nil
		}))
		if n != 1 {
			t.Errorf("claimed %v: %d turns", claims, n)
		}
	}
}

// What is pressed for has its turn after every step: of one title of the list, however many
// it takes at once, of the last job of a pass and of an upgrade that nobody asked for. So
// has a press on a title that only lists want; what these add by themselves has not.
func TestPressAfterEveryStep(t *testing.T) {
	const other, pressed = 300, 9000
	for _, tc := range []struct {
		name  string
		begin func(w *walkWorld) // what is due
		press func(w *walkWorld) int64
		steps int // of the others before it
	}{
		{"a title of the list", func(w *walkWorld) { w.search(w.films(1, 1)) }, nil, 1},
		{"a job of Keep's own", func(w *walkWorld) { w.films(1, 1); w.exec(`UPDATE keep_jobs SET due_at=1`) }, nil, 1},
		{"an upgrade", func(w *walkWorld) {
			k, _ := w.readyFilm(1, "p", "a")
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			must(w.s.addJob(w.t.Context(), Job{KeepID: k.ID, Kind: JobUpgrade, RetryAt: w.clock.db, ResumeRelease: `{"answer":[{"v":1,"source":"s","release":"r","content":"` + hashB + `"}]}`}))
		}, nil, 1},
		{"of a title that only a list wants", func(w *walkWorld) {
			k := must(w.s.add(w.t.Context(), Keep{TitleKey: core.MovieKey(other), Profile: "HD"}, byList, "b"))
			w.waits(k.ID, JobNoRelease, 6*time.Hour)
			must(w.s.add(w.t.Context(), Keep{TitleKey: core.MovieKey(other + 1), Profile: "HD"}, byList, "b"))
			w.search(w.films(1, 5))
		}, func(w *walkWorld) int64 {
			must(w.svc.Act(w.t.Context(), w.one, core.MovieKey(other), ActionSearch))
			return other
		}, 1},
		{"of such a title, before a pass that has only jobs of lists", func(w *walkWorld) {
			k := must(w.s.add(w.t.Context(), Keep{TitleKey: core.MovieKey(other), Profile: "HD"}, byList, "b"))
			w.waits(k.ID, JobNoRelease, 6*time.Hour)
			must(w.s.add(w.t.Context(), Keep{TitleKey: core.MovieKey(other - 1), Profile: "HD"}, byList, "b"))
			must(w.svc.Act(w.t.Context(), w.one, core.MovieKey(other), ActionSearch))
		}, func(*walkWorld) int64 { return other }, 0},
		{"of such a title, while only jobs of lists are due", func(w *walkWorld) {
			for n := range int64(4) {
				k := must(w.s.add(w.t.Context(), Keep{TitleKey: core.MovieKey(other - n), Profile: "HD"}, byList, "b"))
				if n == 0 {
					w.waits(k.ID, JobNoRelease, 6*time.Hour)
				}
			}
		}, func(w *walkWorld) int64 {
			must(w.svc.Act(w.t.Context(), w.one, core.MovieKey(other), ActionSearch))
			return other
		}, 1},
	} {
		w := newWalkWorld(t)
		ctx := t.Context()
		tc.begin(w)
		var order []int64
		want := int64(pressed)
		step := func(j Job) (bool, error) {
			key := must(w.s.Job(ctx, j.ID)).TitleKey.TMDB()
			if order = append(order, key); len(order) == 1 {
				if tc.press != nil {
					want = tc.press(w)
				} else {
					must(w.svc.Keep(ctx, w.one, core.MovieKey(pressed)))
				}
			}
			wait := time.Duration(0) // it takes all the steps it can
			if key == want || key == other+1 {
				wait = 6 * time.Hour
			}
			w.waits(j.KeepID, JobWaiting, wait)
			return true, nil
		}
		for range 2 { // a press ends a pass that has only jobs of lists, and the next one begins with it
			if !slices.Contains(order, want) {
				must(w.s.WalkDueJobs(ctx, 64, Between{Title: w.walks.Next, More: func() bool { now, _ := w.walks.More(); return now }, Search: step}, step))
			}
		}
		if at := slices.Index(order, want); at != tc.steps {
			t.Errorf("%s: the press is step %d of %v", tc.name, at, order)
		}
	}
}

// The list and the jobs of people that run take turns. One that is only put off had none, so
// the list has none for it either. What the list has in vain costs nothing, and it goes on
// in the same pass until it pauses, with a look for presses after each.
func TestTurnsOfTheListInOnePass(t *testing.T) {
	const due = 5
	for _, tc := range []struct {
		name       string
		runs, vain bool
		list       int // its titles in the pass
	}{
		{"jobs that run", true, false, due},
		{"jobs that are put off", false, false, 1},
		{"turns in vain", false, true, walkVain},
	} {
		w := newWalkWorld(t)
		titles := w.films(1, due+walkVain+10)
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=1,due_at=1 WHERE title_key<=?`, int64(titles[due-1].Key))
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=?,due_at=? WHERE title_key>?`, ms(w.clock.db.Add(time.Hour)), ms(w.clock.db.Add(time.Hour)), int64(titles[due-1].Key))
		w.search(titles[due:])
		var list, looks int
		must(w.s.WalkDueJobs(t.Context(), 64, Between{
			Changed: func() bool { looks++; return false },
			Title:   w.walks.Next, Vain: w.walks.Vain,
			More: func() bool { now, _ := w.walks.More(); return now },
			Search: func(j Job) (bool, error) {
				list++
				ctx, a := core.WithSourceAnswers(t.Context())
				if tc.vain {
					core.NoteSourceAnswer(ctx, core.SourceHeld, w.clock.db.Add(20*time.Hour), core.KeepCoverageIndexerShare)
				} else {
					core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
				}
				w.walks.Stepped(j, a, false, "")
				w.waits(j.KeepID, JobNoRelease, 6*time.Hour)
				return true, nil
			},
		}, func(j Job) (bool, error) {
			w.waits(j.KeepID, JobNoRelease, 24*time.Hour)
			return tc.runs, nil
		}))
		if list != tc.list || looks < list {
			t.Errorf("%s: %d titles of the list, and %d looks for presses", tc.name, list, looks)
		}
	}
}

// Whatever Keep does by itself for a title that only followed lists want is no press
// (pressedSQL), in no state of its job: neither what a list adds or adds again, nor an
// episode of its show, a copy put back, a better one or a pack for its season. Every way
// is the real one, so one that begins another kind of job, or gives it a batch, fails here.
func TestNothingOfAFollowedListIsAPress(t *testing.T) {
	film, show := core.MovieKey(1), core.ShowKey(showNumber)
	listed := func(s *Store) {
		must(s.db.ExecContext(t.Context(), `UPDATE keep_reasons SET reason=?,source=? WHERE reason<>?`, byList.Reason, byList.Source, ReasonMonitor))
	}
	for _, tc := range []struct {
		name string
		kind JobKind // of its job; an episode that only a show keeps has none (JobSeason)
		do   func(t *testing.T) *Store
	}{
		{"a list's film", JobAdd, func(t *testing.T) *Store {
			w := newListsWorld(t, ListChoice{}, film)
			w.feed()
			return w.s
		}},
		{"a list's show", "", func(t *testing.T) *Store {
			w := newListsWorld(t, ListChoice{Shows: &Policy{Seasons: []int{1}}}, show)
			w.feed()
			w.show, _ = w.keep(show)
			w.pass(20)
			return w.s
		}},
		{"a film that came back", JobAdd, func(t *testing.T) *Store {
			w := newListsWorld(t, ListChoice{}, film)
			w.feed()
			w.finish()
			w.read()
			must(w.db.ExecContext(t.Context(), `DELETE FROM keep_jobs`))
			w.read(film)
			return w.s
		}},
		{"a film that a person let go of", JobAdd, func(t *testing.T) *Store {
			w := newListsWorld(t, ListChoice{}, film)
			k := must(w.svc.Keep(t.Context(), keeper, film))
			w.feed()
			must(w.svc.Unkeep(t.Context(), keeper, k.ID))
			return w.s
		}},
		{"a film found under another number", JobAdd, func(t *testing.T) *Store {
			w := newListsWorld(t, ListChoice{}, film)
			w.feed()
			k, _ := w.keep(film)
			must(w.db.ExecContext(t.Context(), `DELETE FROM keep_jobs`))
			check(t, w.s.tx(t.Context(), func(tx *sql.Tx) error {
				return w.s.WithTx(tx).searchFound(t.Context(), []step{{keptRow: keptRow{keep: k.ID}, to: film}})
			}))
			return w.s
		}},
		{"a lost copy", JobPutBack, func(t *testing.T) *Store {
			w, _ := lossWorld(t, 1)
			listed(w.s)
			w.lose(1)
			w.repairs(RepairEnv{})
			return w.s
		}},
		{"a better copy from a feed", JobUpgrade, func(t *testing.T) *Store {
			w, _ := lossWorld(t, 1)
			listed(w.s)
			w.offered(1)
			return w.s
		}},
		{"a pack for a season", JobSeason, func(t *testing.T) *Store {
			h := newHousehold(t)
			h.keep(1, 2)
			listed(h.s)
			h.work()
			return h.s
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.do(t)
			made := map[JobKind]int{}
			check(t, s.each(t.Context(), `SELECT id,kind,batch FROM keep_jobs WHERE rank=1`, func(rows *sql.Rows) error {
				var id int64
				var kind JobKind
				var batch string
				err := rows.Scan(&id, &kind, &batch)
				made[kind]++
				if batch != "" && kind != JobAdd {
					t.Errorf("job %d, %s with batch %q, would count as a press", id, kind, batch)
				}
				return err
			}))
			if (len(made) == 0) != (tc.kind == "") || tc.kind != "" && made[tc.kind] == 0 {
				t.Errorf("jobs for a list %v, want of kind %q", made, tc.kind)
			}
			must(s.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='queued',due_at=0 WHERE rank=1 AND id IN (SELECT MAX(id) FROM keep_jobs GROUP BY keep_id)`))
			if ids := pressedIDs(t, s); len(ids) != 0 {
				t.Errorf("taken for presses: %v", ids)
			}
		})
	}
}

func pressedIDs(t *testing.T, s *Store) (ids []int64) {
	t.Helper()
	check(t, s.each(t.Context(), pressedSQL(store.DialectOf(s.pool)), func(rows *sql.Rows) error {
		var j Job
		err := rows.Scan(&j.ID, &j.KeepID, &j.Revision, &j.Batch)
		ids = append(ids, j.ID)
		return err
	}, 0))
	return ids
}

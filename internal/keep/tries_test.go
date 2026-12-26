package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What takes a try and what does not, by the notes of a step. An NZB takes one, however often
// the job comes back to it, and a season's job and an upgrade have counts of their own.
func TestNotesThatTakeATry(t *testing.T) {
	nzb := func(id, outcome string) Attempt { return Attempt{ReleaseID: id, Outcome: outcome} }
	torrent := func(outcome string) Attempt { return Attempt{ReleaseID: "t", Content: hashA, Outcome: outcome} }
	undecided := HeldNote("n", "", testEpoch.Add(time.Hour))
	undecided.Account = UsenetProvider
	for _, tc := range []struct {
		name  string
		kind  JobKind
		notes []Attempt
		want  int
	}{
		{"articles are missing", JobAdd, []Attempt{nzb("n", NZBIncomplete)}, 1},
		{"not the title's file", JobAdd, []Attempt{nzb("n", NZBWrongFile)}, 1},
		{"no video", JobAdd, []Attempt{nzb("n", NZBNotMedia)}, 1},
		{"cut short", JobAdd, []Attempt{nzb("n", NZBUnclear)}, 1},
		{"not handed over", JobAdd, []Attempt{nzb("n", NZBRefused)}, 0},
		{"nobody knows yet", JobAdd, []Attempt{undecided}, 0},
		{"put behind the others, and then missing", JobAdd, []Attempt{nzb("n", NZBUnproven), nzb("n", NZBIncomplete)}, 1},
		{"said twice", JobAdd, []Attempt{nzb("n", NZBIncomplete), nzb("n", NZBIncomplete)}, 1},
		{"two of them", JobRetry, []Attempt{nzb("n", NZBIncomplete), nzb("m", NZBNotMedia)}, 2},
		{"a torrent that a search left out", JobAdd, []Attempt{torrent(WrongFile), torrent("not-held")}, 0},
		{"a copy that was there", JobAdd, []Attempt{torrent("matched")}, 0},
		{"of a season", JobSeason, []Attempt{nzb("n", NZBIncomplete)}, 0},
		{"of an upgrade", JobUpgrade, []Attempt{nzb("n", NZBIncomplete), undecided}, 1},
	} {
		j := Job{Kind: tc.kind}
		for range 2 { // a step that is repeated says it again
			j = NoteAttempts(j, tc.notes, testEpoch)
		}
		if got := j.TriesUsed(); got != tc.want {
			t.Errorf("%s: %d tries, want %d", tc.name, got, tc.want)
		}
	}
}

// Whether a try is left, by the number, what is used and the adds that are open.
func TestTriesLeft(t *testing.T) {
	for _, tc := range []struct {
		j    Job
		open int
		want bool
	}{
		{Job{Adds: 9}, 0, true},
		{Job{Adds: 9}, 1, false},
		{Job{Adds: 10}, 0, false},
		{Job{Adds: 10, tries: 12}, 1, true},
		{Job{Adds: 10, tries: 12}, 2, false},
		{Job{Adds: 1, tries: 1}, 0, false},
		{Job{Kind: JobUpgrade, Adds: 2, tries: 50}, 0, true},
		{Job{Kind: JobUpgrade, Adds: 3, tries: 50}, 0, false},
	} {
		if got := tc.j.TriesLeft(tc.open); got != tc.want {
			t.Errorf("%d of %d used, %d open: %t", tc.j.TriesUsed(), tc.j.tries, tc.open, got)
		}
	}
}

// triesOf is a setting that a test changes, with servers that know it or not.
type triesOf struct {
	n     int
	known bool
	asked int
}

func (o *triesOf) of(s *Store) *Store {
	s.SetTries(func() int { return o.n }, func(context.Context) (bool, error) { o.asked++; return o.known, nil })
	return s
}

// A number that is not one is the first, none is past the most, and more than ten counts only
// once every server knows it. They are asked no more after that.
func TestTriesSetting(t *testing.T) {
	s, _, _ := newTestStore(t)
	if s.tries() != FirstTries {
		t.Error("without a setting:", s.tries())
	}
	o := &triesOf{}
	o.of(s)
	for _, tc := range []struct {
		set   int
		known bool
		want  int
		asked int
	}{{0, false, 10, 0}, {-3, false, 10, 0}, {4, false, 4, 0}, {30, false, 10, 1}, {30, true, 30, 1}, {99, true, 50, 0}, {7, true, 7, 0}} {
		o.n, o.known, o.asked = tc.set, tc.known, 0
		if n, _, err := s.FollowTries(t.Context(), 0); err != nil || n != tc.want || s.tries() != tc.want || o.asked != tc.asked {
			t.Errorf("%+v: %d, %d, asked %d, %v", tc, n, s.tries(), o.asked, err)
		}
	}
	failed := errors.New("no answer")
	s, _, _ = newTestStore(t)
	s.SetTries(func() int { return 30 }, func(context.Context) (bool, error) { return false, failed })
	if n, _, err := s.FollowTries(t.Context(), 7); !errors.Is(err, failed) || n != 7 {
		t.Errorf("when nobody knows: %d, %v", n, err)
	}
}

// A raised number has the titles go on that have stopped with fewer tries, once, with what they
// know and behind what people wait for. Nothing else is touched, and a lower number writes nothing.
func TestMoreTries(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	o := &triesOf{n: 5, known: true}
	o.of(s)
	stopped := func(key int64, set func(*Job)) Job {
		t.Helper()
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(key), Profile: "HD"}, owner))
		j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Batch: "a press"}))
		must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='running',owner_node='n',lease_until=? WHERE id=?`, ms(clock.db.Add(time.Hour)), j.ID))
		j = must(s.Job(ctx, j.ID))
		j.Status, j.Outcome, j.Adds, j.Attempts = JobFailed, JobExhausted, 5, []Attempt{{ReleaseID: "r", Content: hashA, Outcome: "refused"}}
		if set != nil {
			set(&j)
		}
		j = must(s.UpdateJob(ctx, j))
		return j
	}
	five := stopped(1, nil)
	stopped(2, func(j *Job) { j.Reason = ReasonFull })
	stopped(3, func(j *Job) { j.Reason = ReasonPicked })
	stopped(4, func(j *Job) { j.Outcome = JobNoRelease })
	stopped(5, func(j *Job) { j.Adds = 0 })
	stopped(6, func(j *Job) { j.Status, j.Outcome = JobDone, "" })
	stopped(7, func(j *Job) { j.Status = JobCancelled })
	eight := stopped(8, func(j *Job) { j.Adds = 8 })
	again := stopped(9, nil) // which somebody searched again
	must(s.AddJob(ctx, Job{KeepID: again.KeepID, Kind: JobRetry}))
	edited := stopped(10, func(j *Job) { j.Adds = 8 }) // whose title was changed since
	must(db.ExecContext(ctx, `UPDATE keep_titles SET revision=revision+1 WHERE id=?`, edited.KeepID))
	repair := stopped(11, nil)
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET kind='put-back',adds=1,resume_release=? WHERE id=?`, Pick{Version: 1, Release: "r", Content: hashA, By: "x", Account: "a"}.Encode(), repair.ID))

	all := func() (out string) {
		t.Helper()
		check(t, s.each(ctx, `SELECT id,status,revision FROM keep_jobs ORDER BY id`, func(rows *sql.Rows) error {
			var id, revision int64
			var status string
			err := rows.Scan(&id, &status, &revision)
			out += fmt.Sprint(id, status, revision, " ")
			return err
		}))
		return out
	}
	follow := func(last, want, woken int) {
		t.Helper()
		if n, went, err := s.FollowTries(ctx, last); err != nil || n != want || went != woken {
			t.Fatalf("the number is %d after %d, %d go on, %v; want %d and %d", n, last, went, err, want, woken)
		}
	}
	before := all()
	follow(0, 5, 0) // a leader that begins: nothing has changed
	o.n = 3
	follow(5, 3, 0)
	o.n = 5
	follow(3, 5, 0)
	if all() != before {
		t.Errorf("then %s, before %s", all(), before)
	}
	o.n = 8
	follow(5, 8, 1)
	got := must(s.Job(ctx, five.ID))
	if got.Status != JobQueued || got.Outcome != "" || got.Adds != 5 || !slices.Equal(got.Attempts, five.Attempts) || !got.OfList() || !got.Unattended(false) || !got.Due(clock.db) || !got.TriesLeft(2) || got.TriesLeft(3) {
		t.Errorf("%+v", got)
	}
	var rank, right int
	if check(t, db.QueryRowContext(ctx, `SELECT rank,`+jobRankSQL+` FROM keep_jobs WHERE id=?`, five.ID).Scan(&rank, &right)); rank != 1 || right != 1 {
		t.Errorf("its rank is %d, and should be %d", rank, right)
	}
	before = all()
	follow(0, 8, 0) // the next leader
	if all() != before {
		t.Errorf("once more: %s, before %s", all(), before)
	}
	o.n = 9
	follow(8, 9, 2) // and not the one that is at work
	if got := must(s.Job(ctx, eight.ID)); got.Status != JobQueued {
		t.Errorf("%+v", got)
	}
	// One whose title was changed is not for what is wanted now. It is another that goes on, with
	// all its tries, behind what people wait for as well.
	looksAt(t, s, edited.ID)
	if next := atWork(t, s, edited.KeepID); next.ID == edited.ID || next.Status != JobQueued || next.TriesUsed() != 0 || !next.Unattended(false) {
		t.Errorf("then %+v", next)
	}

	plan := explain(t, db, stoppedSQL+` ORDER BY id`, []any{10})
	if strings.Contains(plan, "SCAN j") || strings.Contains(plan, "Seq Scan on keep_jobs") && store.DialectOf(db) != store.Postgres {
		t.Errorf("it reads all jobs:\n%s", plan)
	}
}

// looksAt is the runner's look at a job whose title was changed since: it ends there.
func looksAt(t *testing.T, s *Store, job int64) {
	t.Helper()
	got := must(s.Advance(t.Context(), must(s.Job(t.Context(), job)), "n", 0, func(_ *Store, j Job, _ time.Time, current bool) (Job, error) {
		if current {
			t.Errorf("it is for what is wanted now: %+v", j)
		}
		j.Status = JobCancelled
		return j, nil
	}))
	if got.Status != JobCancelled {
		t.Errorf("%+v", got)
	}
}

// A title that lost its copy and stopped in the search for another goes on after more tries as
// well, also when it was changed since: what follows is its loss's to say, which has another begin.
func TestMoreTriesForALostCopy(t *testing.T) {
	for _, changed := range []bool{false, true} {
		w, hashes := lossWorld(t, 5)
		ctx := t.Context()
		o := &triesOf{n: 5, known: true}
		o.of(w.s)
		for range 2 {
			w.outageReading("1! 4+", hashes)
		}
		w.repairs(RepairEnv{})
		j := atWork(t, w.s, 1)
		j.Status, j.Outcome, j.Adds = JobFailed, JobExhausted, 5
		j = must(w.s.UpdateJob(ctx, j))
		if changed {
			must(w.db.ExecContext(ctx, `UPDATE keep_titles SET revision=revision+1 WHERE id=1`))
		}
		o.n = 8
		if n, woken, err := w.s.FollowTries(ctx, 5); err != nil || n != 8 || woken != 1 {
			t.Fatalf("changed %t: %d, %d go on, %v", changed, n, woken, err)
		}
		if got := atWork(t, w.s, 1); got.ID != j.ID || got.Status != JobQueued || got.Adds != 5 {
			t.Fatalf("changed %t: %+v", changed, got)
		}
		if !changed {
			continue
		}
		looksAt(t, w.s, j.ID)
		w.clock.db = w.clock.db.Add(25 * time.Hour)
		w.repairs(RepairEnv{})
		if next := atWork(t, w.s, 1); next.ID == j.ID || next.Kind != JobPutBack || next.TriesUsed() != 0 {
			t.Errorf("then %+v", next)
		}
	}
}

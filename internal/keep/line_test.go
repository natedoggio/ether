package keep

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// lineOf are jobs that wait for an account since a minute, the first of them the longest, and
// look by themselves tomorrow.
func lineOf(t *testing.T, s *Store, db *sql.DB, now time.Time, n int) (ids []int64) {
	t.Helper()
	for i := range n {
		j := episodeJob(t, s, int64(i+1), 1, Job{})
		at := ms(now.Add(lineDay))
		must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',outcome='waiting',wait_provider_id='p',wait_account_fp='a',wait_need='add',waiting_since=?,due_at=?,wait_until=? WHERE id=?`, ms(now.Add(time.Duration(i-60)*time.Second)), at, at, j.ID))
		ids = append(ids, j.ID)
	}
	return ids
}

// Which title an account serves first: the one of its rank and need that has waited longest and
// that it did not say no to. What waits for something else has no place in line.
func TestFirstInLine(t *testing.T) {
	any := func(string, time.Time) bool { return true }
	past := func(account string) func(string, time.Time) bool {
		return func(skip string, _ time.Time) bool { return !Skips(skip, account) }
	}
	for _, tc := range []struct {
		name   string
		set    map[int]string
		rank   int
		need   string
		serves func(string, time.Time) bool
		want   int // -1: none
	}{
		{"the first", nil, 0, NeedAdd, any, 0},
		{"of lists", map[int]string{3: `rank=1`}, 1, NeedAdd, any, 3},
		{"a download", map[int]string{2: `wait_need='download'`}, 0, NeedDownload, any, 2},
		{"past those that it said no to", map[int]string{0: `wait_skip='a'`, 1: `wait_skip='a,b'`}, 0, NeedAdd, past("a"), 2},
		{"for another it is as before", map[int]string{0: `wait_skip='a'`}, 0, NeedAdd, past("b"), 0},
		{"the longest of all", map[int]string{0: `wait_skip='b',waiting_since=waiting_since+2500`}, 0, NeedAdd, any, 1},
		{"who has waited too short a time", nil, 0, NeedAdd, func(string, time.Time) bool { return false }, -1},
		{"what waits for something else", map[int]string{0: `wait_need=''`, 1: `outcome='no-release'`, 2: `kind='upgrade'`, 3: `status='queued'`, 4: `park='evidence'`}, 0, NeedAdd, any, 5},
	} {
		s, db, clock := newTestStore(t)
		ids := lineOf(t, s, db, clock.db, 6)
		for i, set := range tc.set {
			must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET `+set+` WHERE id=?`, ids[i]))
		}
		j, ok, _, err := s.FirstInLine(t.Context(), tc.rank, tc.need, nil, tc.serves)
		check(t, err)
		if got := slices.Index(ids, j.ID); ok != (tc.want >= 0) || got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

// However many wait for the same, and since the same moment, the line reads its index and sorts
// nothing.
func TestLineReadsItsIndex(t *testing.T) {
	s, db, clock := newTestStore(t)
	lineOf(t, s, db, clock.db, 4)
	must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET waiting_since=1`))
	for n := range 10 { // each time twice as many, of the next episodes
		shift := 1 << n
		must(db.ExecContext(t.Context(), `INSERT INTO keep_bindings(keep_id,title_key) SELECT keep_id,title_key+? FROM keep_bindings`, shift))
		must(db.ExecContext(t.Context(), `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,wait_provider_id,wait_account_fp,wait_need,waiting_since,wait_until,due_at,created_at,updated_at)
 SELECT keep_id,title_key+?,keep_revision,binding_revision,kind,status,outcome,wait_provider_id,wait_account_fp,wait_need,waiting_since,wait_until,due_at,created_at,updated_at FROM keep_jobs`, shift))
	}
	must(db.ExecContext(t.Context(), `ANALYZE keep_jobs`))
	d := store.DialectOf(db)
	for name, q := range map[string]struct {
		query string
		args  []any
	}{"first": {firstInLineSQL(d), []any{0, NeedAdd}}, "next set": {nextInLineSQL(d), []any{0, NeedAdd, ""}}, "behind one": {behindInLineSQL(d), []any{0, NeedAdd, "", 1, 5}}} {
		if plan := explain(t, db, q.query, q.args); !strings.Contains(plan, "keep_jobs_line") || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "Sort") {
			t.Errorf("%s:\n%s", name, plan)
		}
	}
}

// Those that had their turn hold nobody up, in whatever set of the line they stand.
func TestPastThoseThatHadTheirTurn(t *testing.T) {
	s, db, clock := newTestStore(t)
	ids := lineOf(t, s, db, clock.db, 5)
	for _, i := range []int{1, 3} {
		must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET wait_skip='a' WHERE id=?`, ids[i]))
	}
	had := map[int64]bool{}
	for want := range 6 {
		j, ok, passed, err := s.FirstInLine(t.Context(), 0, NeedAdd, had, func(string, time.Time) bool { return true })
		check(t, err)
		if passed != (want > 0) || ok != (want < 5) || ok && j.ID != ids[want] {
			t.Errorf("turn %d: job %d, %t, past one %t", want, slices.Index(ids, j.ID), ok, passed)
		}
		had[j.ID] = true
	}
	if _, ok, passed, err := s.FirstInLine(t.Context(), 0, NeedAdd, had, func(string, time.Time) bool { return false }); ok || passed || err != nil {
		t.Errorf("no account takes anything: %t, past one %t, %v", ok, passed, err)
	}
}

// The walk goes on with the first of the line as long as an account takes something, whatever
// became of the one before it, people before lists, and before each it does what came due for
// people. It has an end, also if a title that had its turn is still the first.
func TestWalkInLine(t *testing.T) {
	leave := func(set string) string { return `UPDATE keep_jobs SET ` + set + `,revision=revision+1 WHERE id=?` }
	for _, tc := range []struct {
		name   string
		places int
		lists  []int
		left   string // what becomes of the first one before the walk; it takes no place then
		press  bool   // something comes due for a person while the first has its turn
		stuck  bool
		want   []int // -1: that
		again  bool
	}{
		{name: "two places", places: 2, want: []int{0, 1}},
		{name: "the first was let go", places: 2, left: leave(`status='cancelled',due_at=NULL`), want: []int{1, 2}},
		{name: "it is a list's now", places: 2, left: leave(`rank=1`), want: []int{1, 2}},
		{name: "it failed", places: 2, left: leave(`status='failed',due_at=NULL`), want: []int{1, 2}},
		{name: "it waits for a source", places: 2, left: leave(`wait_account_fp='',wait_need=''`), want: []int{1, 2}},
		{name: "people before lists", places: 4, lists: []int{0, 2}, want: []int{1, 3, 0, 2}},
		{name: "a press goes first", places: 4, press: true, want: []int{0}},
		{name: "it stays the first", places: 4, stuck: true, want: []int{0, 1, 2, 3}},
		{name: "enough for one walk", places: 100, want: nil, again: true},
	} {
		s, db, clock := newTestStore(t)
		n := 4
		if tc.again {
			n = lineMost + 2
		}
		ids, places := lineOf(t, s, db, clock.db, n), tc.places
		for _, i := range tc.lists {
			must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET rank=1 WHERE id=?`, ids[i]))
		}
		if tc.left != "" {
			must(db.ExecContext(t.Context(), tc.left, ids[0]))
		}
		line := func(ctx context.Context, rank int, had map[int64]bool) (Job, bool, time.Duration, error) {
			if places == 0 {
				return Job{}, false, time.Hour, nil
			}
			j, ok, passed, err := s.FirstInLine(ctx, rank, NeedAdd, had, func(string, time.Time) bool { return true })
			if passed {
				return j, ok, time.Minute, err
			}
			return j, ok, 0, err
		}
		var order []int
		_, left, err := s.WalkJobs(t.Context(), 8, Between{}, func(j Job, inLine bool) (bool, error) {
			i := slices.Index(ids, j.ID)
			order = append(order, i)
			if inLine != (i >= 0) {
				t.Errorf("%s: %d in line %t", tc.name, i, inLine)
			}
			if tc.press {
				episodeJob(t, s, 500, 1, Job{})
			}
			if !tc.stuck {
				must(db.ExecContext(t.Context(), leave(`status='failed',due_at=NULL`), j.ID))
				places--
			}
			return true, nil
		}, line)
		check(t, err)
		if tc.want != nil && !slices.Equal(order, tc.want) || tc.want == nil && len(order) != lineMost {
			t.Errorf("%s: visited %v, want %v", tc.name, order, tc.want)
		}
		if left.Again != tc.again || places == 0 && left.In != time.Hour || tc.stuck && left.In <= 0 {
			t.Errorf("%s: left %+v", tc.name, left)
		}
	}
}

// A list of titles that are searched for and what is pressed for have their turns beside the
// line too, and with nobody to serve nothing is looked for.
func TestBesideTheLine(t *testing.T) {
	s, db, clock := newTestStore(t)
	ids := lineOf(t, s, db, clock.db, 3)
	var list []Job
	for n := range 3 {
		j := episodeJob(t, s, 600, n+1, Job{})
		must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',due_at=NULL WHERE id=?`, j.ID))
		list = append(list, must(s.Job(t.Context(), j.ID)))
	}
	names, asked := map[int64]string{}, 0
	for i := range ids {
		names[ids[i]], names[list[i].ID] = fmt.Sprint("line ", i), fmt.Sprint("list ", i)
	}
	for _, serves := range []bool{false, true} {
		var order []string
		looks := 0
		visit := func(j Job) (bool, error) {
			order = append(order, cmp.Or(names[j.ID], "press"))
			if j.ID == ids[0] {
				episodeJob(t, s, 700, 1, Job{Kind: JobRetry, Batch: "b"})
			}
			must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='failed',due_at=NULL,revision=revision+1 WHERE id=?`, j.ID))
			return true, nil
		}
		_, _, err := s.WalkJobs(t.Context(), 8, Between{Changed: func() bool { looks++; return true }, Search: visit, Title: func(context.Context) (Job, bool, error) {
			if asked++; !serves || len(list) == 0 {
				return Job{}, false, nil
			}
			j := list[0]
			list = list[1:]
			return j, true, nil
		}}, func(j Job, _ bool) (bool, error) { return visit(j) }, func(ctx context.Context, rank int, had map[int64]bool) (Job, bool, time.Duration, error) {
			if !serves {
				return Job{}, false, time.Hour, nil
			}
			j, ok, _, err := s.FirstInLine(ctx, rank, NeedAdd, had, func(string, time.Time) bool { return true })
			return j, ok, 0, err
		})
		check(t, err)
		if !serves && (len(order) != 0 || looks != 0 || asked != 1) {
			t.Errorf("nobody is served: %v, %d looks, the list asked %d times", order, looks, asked)
		}
		if want := []string{"list 0", "line 0", "press", "list 1", "line 1", "list 2", "line 2"}; serves && !slices.Equal(order, want) {
			t.Errorf("%v, want %v", order, want)
		}
	}
}

// A title in line looks by itself once a day, and before that when something else ends that it
// waits for.
func TestStand(t *testing.T) {
	since := time.UnixMilli(1_900_000_000_000)
	no := Attempt{ReleaseID: "r", Outcome: attemptFailed, Account: "b", Counted: true, No: NoUncached}
	for _, tc := range []struct {
		name  string
		kind  JobKind
		ends  time.Duration   // of something else
		said  map[string]bool // whether to an add
		after time.Duration
		skip  string
		looks time.Duration
	}{
		{"new", JobAdd, 0, nil, 0, "", 24 * time.Hour},
		{"for a day", JobAdd, 0, nil, 41 * time.Hour, "", 48 * time.Hour},
		{"after a no", JobRetry, 0, map[string]bool{"b": true}, time.Hour, "!b", 24 * time.Hour},
		{"a no of before", JobRetry, 0, nil, time.Hour, "", 24 * time.Hour},
		{"something ends before", JobAdd, 6 * time.Hour, map[string]bool{"b": false, "a": true}, time.Hour, "!a,b", 6 * time.Hour},
		{"it has ended", JobAdd, 6 * time.Hour, map[string]bool{"b": true, "a": true}, 7 * time.Hour, "!a,!b", 24 * time.Hour},
		{"an account has the torrent", JobAdd, 0, map[string]bool{"b": true}, 30 * time.Hour, "!b", 40 * time.Hour},
		{"an upgrade has its own time", JobUpgrade, 0, nil, 0, "", time.Minute},
	} {
		j := Job{Kind: tc.kind, Status: JobParked, Outcome: JobWaiting, WaitAccountFP: "c", WaitNeed: NeedAdd, WaitingSince: since, WaitUntil: since.Add(time.Minute), Attempts: []Attempt{no, {ReleaseID: "r", Outcome: attemptFailed, Account: "a", No: NoThere, Until: ms(since.Add(40 * time.Hour))}}}
		if j.Stand(SkipOf(tc.said), since.Add(tc.ends), since.Add(tc.after)); j.WaitSkip != tc.skip || !j.WaitUntil.Equal(since.Add(tc.looks)) || !j.RetryAt.IsZero() {
			t.Errorf("%s: %q, looks after %s", tc.name, j.WaitSkip, j.WaitUntil.Sub(since))
		}
	}
}

// Room at an account, an edit of the accounts and another rank change no row of the line but
// the one that moved. A press on a title in line keeps its place, and is a person's.
func TestNobodyInLineIsWoken(t *testing.T) {
	s, db, clock := newTestStore(t)
	ids := lineOf(t, s, db, clock.db, 5)
	must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET rank=1`))
	must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET wait_need='' WHERE id=?`, ids[4])) // it waits for something else too
	before := map[int64]Job{}
	for _, id := range ids {
		before[id] = must(s.Job(t.Context(), id))
	}
	changed := func(what string, want ...int) {
		t.Helper()
		var got []int
		for i, id := range ids {
			if j := must(s.Job(t.Context(), id)); j.Revision != before[id].Revision {
				got, before[id] = append(got, i), j
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s changed %v, want %v", what, got, want)
		}
	}
	s.wakeForRoom(t.Context(), "a")
	changed("room", 4)
	check(t, s.tx(t.Context(), func(tx *sql.Tx) error {
		_, err := s.WithTx(tx).rerank(t.Context(), `keep_id=?`, before[ids[1]].KeepID)
		return err
	}))
	changed("a person who wants it", 1)
	if j := before[ids[1]]; !j.InLine() || j.Due(clock.db) || !j.WaitingSince.Equal(clock.db.Add(-59*time.Second)) {
		t.Errorf("it left the line: %+v", j)
	}
	old := before[ids[2]]
	next := must(s.supersede(t.Context(), old, Job{Kind: JobRetry, Batch: "b"}))
	var rank int
	check(t, db.QueryRowContext(t.Context(), `SELECT rank FROM keep_jobs WHERE id=?`, next.ID).Scan(&rank))
	if !next.WaitsSince().Equal(old.WaitingSince) || rank != 0 {
		t.Errorf("a press: rank %d, waits since %s, want %s", rank, next.WaitsSince(), old.WaitingSince)
	}
}

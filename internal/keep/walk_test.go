package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// walkWorld is a household whose leader goes through a list of titles.
type walkWorld struct {
	*readyWorld
	svc   Service
	walks *Walks
	one   Principal
}

func newWalkWorld(t *testing.T) *walkWorld {
	t.Helper()
	w := &walkWorld{readyWorld: newReadyWorld(t), one: actor(1, "sources.manage")}
	nameTables(t, w.db)
	w.account("p", "c", "a")
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.configured()} })
	w.svc = w.upgrades()
	w.svc.ProfileFor = wishes(w.s).ProfileFor
	w.term()
	return w
}

// term begins a new term of the leader.
func (w *walkWorld) term() { w.walks = &Walks{Service: w.svc} }

// anew leaves nothing of the last list to the next one, which has other titles.
func (w *walkWorld) anew() {
	w.t.Helper()
	if err := w.svc.StopWalk(w.t.Context(), w.one, SearchMany); !errors.Is(err, ErrNotFound) {
		check(w.t, err)
	}
	w.exec(`UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE due_at IS NOT NULL`)
	w.term()
}

// films keeps the films from first on, each waiting because nothing was found.
func (w *walkWorld) films(first, n int64) (out []WalkTitle) {
	w.t.Helper()
	for i := range n {
		k := must(w.svc.Keep(w.t.Context(), w.one, core.MovieKey(first+i)))
		w.waits(k.ID, JobNoRelease, 6*time.Hour)
		out = append(out, WalkTitle{Key: k.TitleKey})
	}
	return out
}

// waits has the active job of a title wait that long.
func (w *walkWorld) waits(keep int64, outcome JobOutcome, d time.Duration) {
	w.t.Helper()
	at := ms(w.clock.db.Add(d))
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome=?,owner_node='',waiting_since=CASE WHEN waiting_since=0 THEN ? ELSE waiting_since END,wait_until=?,due_at=?,revision=revision+1 WHERE keep_id=? AND status IN ('queued','running','waiting')`, string(outcome), ms(w.clock.db), at, at, keep)
}

func (w *walkWorld) count(query string) (n int) {
	w.t.Helper()
	check(w.t, w.db.QueryRowContext(w.t.Context(), query).Scan(&n))
	return n
}

// search has a person search for titles.
func (w *walkWorld) search(titles []WalkTitle) Walk {
	w.t.Helper()
	l, _, err := w.svc.SearchTitles(w.t.Context(), w.one, SearchMany, titles)
	check(w.t, err)
	return l
}

func (w *walkWorld) list() Walk {
	w.t.Helper()
	return must(w.s.walk(w.t.Context(), SearchMany))
}

// next is the film that the list has at work, 0 for none.
func (w *walkWorld) next() int64 {
	w.t.Helper()
	j, ok, err := w.walks.Next(w.t.Context())
	check(w.t, err)
	if !ok {
		return 0
	}
	return must(w.s.Job(w.t.Context(), j.ID)).TitleKey.TMDB()
}

// putsOff has the job wait another day if the list says so, as the runner does before it
// claims one.
func (w *walkWorld) putsOff(id int64) (off bool) {
	w.t.Helper()
	ctx := w.t.Context()
	j := must(w.s.Job(ctx, id))
	if off = must(w.walks.PutsOff(ctx, w.s, &j, w.clock.db)); off {
		must(w.s.UpdateJob(ctx, j))
	}
	return off
}

// asked says that a source answered the step of the title at work, as the runner does.
func (w *walkWorld) asked() {
	ctx, a := core.WithSourceAnswers(w.t.Context())
	core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
	w.walks.Stepped(Job{}, a, false, "")
}

// vain is a turn in which every source is held by its day, 0 for the film of none.
func (w *walkWorld) vain() int64 {
	w.t.Helper()
	j, ok, err := w.walks.Next(w.t.Context())
	if check(w.t, err); !ok {
		return 0
	}
	ctx, a := core.WithSourceAnswers(w.t.Context())
	core.NoteSourceAnswer(ctx, core.SourceHeld, w.clock.db.Add(20*time.Hour), core.KeepCoverageIndexerShare)
	w.walks.Stepped(j, a, false, "")
	w.waits(j.KeepID, JobNoRelease, 6*time.Hour)
	return must(w.s.Job(w.t.Context(), j.ID)).TitleKey.TMDB()
}

// Everything that is due moves on, however long a list is: a press waits for one job,
// Keep's own searches and the list take turns, and the jobs of lists and the upgrades
// that nobody asked for come in every pass that has none of a person's before them.
func TestEverythingMovesBesideAList(t *testing.T) {
	const own, many, perPass = 200, 500, 5
	for _, queued := range []bool{true, false} { // the own ones wait for their first search, or are due again
		for _, during := range []int{7, 0} { // the press comes after so many jobs, or before the first
			if !queued && during > 0 {
				continue
			}
			w := newWalkWorld(t)
			ctx := t.Context()
			k, _ := w.readyFilm(1, "p", "a")
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			upgrade := must(w.s.addJob(ctx, Job{KeepID: k.ID, Kind: JobUpgrade, RetryAt: w.clock.db, ResumeRelease: `{"answer":[{"v":1,"source":"s","release":"r","content":"` + hashB + `"}]}`})).ID
			listed := map[int64]bool{}
			for n := range int64(10) {
				l := must(w.s.add(ctx, Keep{TitleKey: core.MovieKey(300 + n), Profile: "HD"}, byList, "b"))
				listed[must(w.s.Jobs(ctx, l.ID))[0].ID] = true
			}
			titles := w.films(5000, many)
			owned := map[int64]bool{}
			for n := range int64(own) {
				k := must(w.svc.Keep(ctx, w.one, core.MovieKey(1000+n)))
				owned[must(w.s.Jobs(ctx, k.ID))[0].ID] = true
				if queued {
					w.exec(`UPDATE keep_jobs SET batch='' WHERE keep_id=?`, k.ID) // as what a show brought
				} else {
					w.waits(k.ID, JobNoRelease, -time.Hour)
				}
			}
			w.search(titles)
			var pressed int64
			press := func() {
				pressed = must(w.s.Jobs(ctx, must(w.svc.Keep(ctx, w.one, core.MovieKey(9000))).ID))[0].ID
			}
			if during == 0 {
				press()
			}
			var order []string
			step := func(kind string) func(Job) (bool, error) {
				return func(j Job) (bool, error) {
					switch {
					case j.ID == pressed:
						kind = "press"
					case j.ID == upgrade:
						kind = "upgrade"
					case listed[j.ID]:
						kind = "listed"
					}
					order = append(order, kind)
					w.waits(j.KeepID, JobNoRelease, 6*time.Hour)
					if len(order) == during {
						press()
					}
					return true, nil
				}
			}
			passes := 0
			pass := func() {
				passes++
				must(w.s.WalkDueJobs(ctx, 64, Between{Title: w.walks.Next, More: func() bool { now, _ := w.walks.More(); return now },
					Search: func(j Job) (bool, error) { w.asked(); return step("list")(j) }}, func(j Job) (bool, error) {
					return step("own")(j)
				}))
			}
			pass()
			first := order
			if at := slices.Index(first, "press"); at != during {
				t.Errorf("queued %v: the press is job %d, pressed after %d: %v", queued, at, during, first[:during+2])
			}
			for i, kind := range first[during+1:] {
				if i > 0 && i < 2*own-2*during-2 && kind == first[during+i] {
					t.Errorf("queued %v: twice %s at %d", queued, kind, during+i)
					break
				}
			}
			if n := len(slices.DeleteFunc(slices.Clone(first), func(k string) bool { return k != "listed" })); n != 1 {
				t.Errorf("queued %v: %d jobs of lists in the first pass", queued, n)
			}
			for passes < 10+perPass {
				pass()
			}
			count := map[string]int{}
			for _, k := range order {
				count[k]++
			}
			if want := (map[string]int{"own": own, "press": 1, "listed": 10, "upgrade": 1}); count["own"] != own || count["press"] != 1 || count["listed"] != 10 || count["upgrade"] != 1 || count["list"] <= own {
				t.Errorf("queued %v, pressed after %d: %v after %d passes, want %v and the list", queued, during, count, passes, want)
			}
			for w.list().Ended.IsZero() {
				pass()
			}
			if l := w.list(); l.Searched != many || l.Left() != 0 || len(l.Passed) != 0 {
				t.Errorf("the list ends with %+v", l)
			}
		}
	}
}

// One title of a list is at work at a time, until its job has asked: also when a release
// was refused and the next one is due, when it looks again in a moment for a source whose
// turn is near, and when another server leads.
func TestOneTitleAtATime(t *testing.T) {
	w := newWalkWorld(t)
	ctx := t.Context()
	titles := w.films(1, 3)
	w.search(titles)
	if got := w.next(); got != 1 {
		t.Fatalf("first %d", got)
	}
	id := must(w.s.Find(ctx, titles[0].Key, ScopeTitle, AutoSlot)).ID
	for _, tc := range []struct {
		name string
		do   func()
		want int64
		at   time.Duration // when the list goes on, if it does not at once
	}{
		{"it is queued", func() {}, 1, 0},
		{"another server leads", w.term, 1, 0},
		{"the next release is due", func() { w.waits(id, JobWaiting, 0) }, 1, 0},
		{"it is at work", func() {
			w.exec(`UPDATE keep_jobs SET status='running',owner_node='x',lease_until=?,due_at=NULL WHERE keep_id=? AND status='waiting'`, ms(w.clock.db.Add(time.Minute)), id)
		}, 0, 0},
		{"it looks again in a moment", func() {
			w.waits(id, JobNoRelease, 20*time.Second)
			w.exec(`UPDATE keep_jobs SET resume_release=? WHERE keep_id=? AND status='waiting'`, WithAgainAt("", w.clock.db.Add(20*time.Second)), id)
		}, 0, 20 * time.Second},
		{"and then", func() { w.clock.db = w.clock.db.Add(20 * time.Second) }, 1, 0},
		{"it has another turn", func() {
			w.waits(id, JobNoRelease, time.Hour)
			w.exec(`UPDATE keep_walk_titles SET begun_at=0 WHERE title_key=?`, int64(titles[0].Key))
		}, 1, 0},
		{"it looks again in a moment, as in the first", func() {
			w.waits(id, JobNoRelease, 50*time.Second)
			w.exec(`UPDATE keep_jobs SET resume_release=? WHERE keep_id=? AND status='waiting'`, WithAgainAt("", w.clock.db.Add(50*time.Second)), id)
		}, 0, 50 * time.Second},
		{"it has asked", func() { w.asked(); w.waits(id, JobNoRelease, 12*time.Hour) }, 2, 0},
	} {
		tc.do()
		got := w.next()
		now, at := w.walks.More()
		if got != tc.want || now != (tc.want != 0) || tc.at != 0 != !at.IsZero() || tc.at != 0 && at.Sub(w.clock.db) != tc.at {
			t.Errorf("%s: film %d, goes on %v, at %v", tc.name, got, now, at)
		}
	}
	// A press on the title at work is a person's: the list goes on.
	second := must(w.s.Find(ctx, titles[1].Key, ScopeTitle, AutoSlot)).ID
	w.asked()
	w.waits(second, JobNoRelease, time.Hour)
	must(w.svc.Act(ctx, w.one, titles[1].Key, ActionSearch))
	if got := w.next(); got != 3 {
		t.Errorf("after a press on the second: film %d", got)
	}
	w.waits(must(w.s.Find(ctx, titles[2].Key, ScopeTitle, AutoSlot)).ID, JobDownloading, time.Hour)
	if got, l := w.next(), w.list(); got != 0 || l.Ended.IsZero() || l.Searched != 3 || l.Began != 1 {
		t.Errorf("the end: film %d, %+v", got, l)
	}
}

// What a press on a title would be refused, a list passes over and says why. What cannot
// be read of one title is tried again, and holds up no other.
func TestListPassesOver(t *testing.T) {
	w := newWalkWorld(t)
	ctx := t.Context()
	missing := w.films(1, 1)[0]
	held := func(n int, change string, args ...any) WalkTitle {
		k, _ := w.readyFilm(n, "p", "a")
		w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE keep_id=?`, k.ID)
		if change != "" {
			w.exec(change+` WHERE keep_id=`+fmt.Sprint(k.ID), args...)
		}
		return WalkTitle{Key: k.TitleKey}
	}
	target := map[int64]core.KeepTargetState{10: core.KeepTargetReached, 11: core.KeepTargetOff, 12: core.KeepTargetBelow, 13: core.KeepTargetBelow, 14: core.KeepTargetUnknown}
	w.svc.Target = func(title *core.Title, _ string, _ core.KeepCopy) (core.KeepTarget, error) {
		return core.KeepTarget{State: target[title.Key.TMDB()]}, nil
	}
	must(w.svc.Keep(ctx, w.one, core.EpisodeKey(7, 1, 1)))
	broken := errors.New("the catalogue cannot be read")
	stored := w.svc.StoredTitle
	w.svc.StoredTitle = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		if key == core.EpisodeKey(7, 1, 1) {
			return nil, broken
		}
		return stored(ctx, key)
	}
	busy := WalkTitle{Key: must(w.svc.Keep(ctx, w.one, core.MovieKey(20))).TitleKey}
	w.term()
	w.search([]WalkTitle{
		{Key: core.MovieKey(99)}, held(10, ""), held(11, ""), held(12, `UPDATE keep_bindings SET bound_by='pick'`), held(14, ""), busy, {Key: core.EpisodeKey(7, 1, 1)}, held(13, ""), missing})
	failures := 0
	var got []int64
	for w.list().Ended.IsZero() {
		j, ok, err := w.walks.Next(ctx)
		if errors.Is(err, broken) {
			if now, _ := w.walks.More(); !now {
				t.Error("after a failure the others wait")
			}
			failures++
			continue
		}
		check(t, err)
		if _, at := w.walks.More(); !at.IsZero() {
			w.clock.db = at // for the one that could not be read
		}
		if ok {
			w.asked()
			got = append(got, must(w.s.Job(ctx, j.ID)).TitleKey.TMDB())
			if j.Kind == JobUpgrade {
				w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',due_at=NULL WHERE id=?`, j.ID)
			} else {
				w.waits(j.KeepID, JobNoRelease, time.Hour)
			}
		}
	}
	want := map[Passed]int{PassedTarget: 1, PassedOff: 1, PassedChosen: 1, PassedUnknown: 1, PassedFailed: 1, PassedBusy: 1, PassedUnwanted: 1}
	if l := w.list(); !maps.Equal(l.Passed, want) || l.Total != 9 || l.Searched != 2 || l.Began != 0 || failures != walkTries || !slices.Equal(got, []int64{13, 1}) {
		t.Errorf("searched for %v, %d failures, %+v", got, failures, l)
	}
}

// People add to a list that is under way, a title is in it once, and Stop takes out what
// is left. A list that has ended is a new one with the next title.
func TestListIsAddedToAndStopped(t *testing.T) {
	w := newWalkWorld(t)
	ctx := t.Context()
	titles := w.films(1, 250) // more than two parts
	viewer := actor(2, "sources.view")
	if _, _, err := w.svc.SearchTitles(ctx, viewer, SearchMany, titles); !errors.Is(err, ErrForbidden) {
		t.Errorf("a viewer: %v", err)
	}
	if _, _, err := w.svc.SearchTitles(ctx, w.one, SearchMany, nil); !errors.Is(err, ErrWalkEmpty) {
		t.Errorf("nothing: %v", err)
	}
	w.svc.WalksKnown = func(context.Context) (bool, error) { return false, nil }
	if _, _, err := w.svc.SearchTitles(ctx, w.one, SearchMany, titles); !errors.Is(err, ErrOlderServer) {
		t.Errorf("beside an older server: %v", err)
	}
	w.svc.WalksKnown = nil
	if l := w.search(append(titles[:2:2], titles[0])); l.Total != 2 {
		t.Errorf("a title twice: %+v", l)
	}
	if got := w.next(); got != 1 {
		t.Fatalf("film %d", got)
	}
	if l := w.search(titles); l.Total != 250 || l.Left() != 250 {
		t.Errorf("more: %+v", l)
	}
	if l, added, err := w.svc.SearchTitles(ctx, w.one, SearchMany, titles); err != nil || added != 0 || l.Total != 250 {
		t.Errorf("all are in it: %+v, %d, %v", l, added, err)
	}
	if err := w.svc.StopWalk(ctx, viewer, SearchMany); !errors.Is(err, ErrForbidden) {
		t.Errorf("a viewer stops it: %v", err)
	}
	w.asked()
	w.waits(must(w.s.Find(ctx, titles[0].Key, ScopeTitle, AutoSlot)).ID, JobNoRelease, time.Hour)
	if got := w.next(); got != 2 {
		t.Fatalf("film %d", got)
	}
	check(t, w.svc.StopWalk(ctx, w.one, SearchMany))
	if n := w.count(`SELECT COUNT(*) FROM keep_walk_titles`); n != 0 || w.next() != 0 {
		t.Errorf("%d are left", n)
	}
	// The first one was asked for again in its turn, so it had another one to come.
	if l := w.list(); l.Searched != 1 || l.Total != 251 || l.Left() != 0 || l.Ended.IsZero() {
		t.Errorf("stopped: %+v", l)
	}
	if jobs := activeJobs(t, w.s, must(w.s.Find(ctx, titles[1].Key, ScopeTitle, AutoSlot))); len(jobs) != 1 || !jobs[0].OfList() {
		t.Errorf("what was begun: %+v", jobs)
	}
	if l := w.search(titles[5:7]); l.Total != 2 || l.Searched != 0 {
		t.Errorf("the next one: %+v", l)
	}
	w.term()
	if got := w.next(); got != 6 {
		t.Errorf("film %d", got)
	}
	// Stopped while its turn is just beginning: nothing begins.
	next := must(w.s.walkTitle(ctx, SearchMany, false))
	check(t, w.svc.StopWalk(ctx, w.one, SearchMany))
	if _, err := w.walks.begin(ctx, next, Walk{By: 1}, w.clock.db); !errors.Is(err, errWalkChanged) || len(must(w.s.Jobs(ctx, must(w.s.Find(ctx, titles[6].Key, ScopeTitle, AutoSlot)).ID))) != 1 {
		t.Errorf("begun after Stop: %v", err)
	}
	if err := w.svc.StopWalk(ctx, w.one, "other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("another list: %v", err)
	}
}

// The list rests while nothing takes adds, beside an older server, and while many of its
// titles wait for room, if a source has only so many searches in a day.
func TestListRests(t *testing.T) {
	w := newWalkWorld(t)
	ctx := t.Context()
	titles := w.films(1, 30)
	w.search(titles)
	off, older := false, false
	w.svc.AddsOn = func() bool { return !off }
	w.svc.WalksKnown = func(context.Context) (bool, error) { return !older, nil }
	w.term()
	rests := func(what string, d time.Duration) {
		t.Helper()
		if got := w.next(); got != 0 {
			t.Errorf("%s: film %d", what, got)
		}
		if now, at := w.walks.More(); now || at.Sub(w.clock.db) != d {
			t.Errorf("%s: goes on %v, at %v", what, now, at.Sub(w.clock.db))
		}
	}
	off = true
	rests("adds are off", walkRest)
	off, older = false, true
	rests("beside an older server", knownRetry)
	older = false
	limited := true
	w.svc.ListShares = func(context.Context, ...core.KeepAsker) ([]SourceShare, error) {
		if !limited {
			return nil, nil
		}
		return []SourceShare{{ID: "one", Day: 40}}, nil
	}
	w.term()
	turn := func(n int64) int64 { return must(w.s.Find(ctx, core.MovieKey(n), ScopeTitle, AutoSlot)).ID }
	for n := range int64(walkWaiting) {
		if got := w.next(); got != n+1 {
			t.Fatalf("while %d wait: film %d", n, got)
		}
		w.waits(turn(n+1), JobWaiting, 3*time.Hour)
		w.exec(`UPDATE keep_jobs SET wait_account_fp='a',wait_provider_id='p' WHERE keep_id=? AND status='waiting'`, turn(n+1))
		if n%2 == 0 { // these are only on somebody's list
			w.exec(`UPDATE keep_jobs SET rank=1 WHERE keep_id=?`, turn(n+1))
		}
	}
	rests("many wait", walkRest)
	limited = false
	if got := w.next(); got != walkWaiting+1 {
		t.Errorf("where no source has a limit: film %d", got)
	}
	limited = true
	w.term()
	w.waits(turn(walkWaiting+1), JobNoRelease, time.Hour)
	rests("many wait still", walkRest)
	// One that waits for the day of its NZB waits for no room.
	w.exec(`UPDATE keep_jobs SET wait_account_fp='',found=1 WHERE keep_id=? AND status='waiting'`, turn(1))
	if got := w.next(); got != walkWaiting+2 {
		t.Errorf("with one less: film %d", got)
	}
}

// While no account takes a new title the list has none begun, for that would only stand in
// line, unless Usenet may have it. While one takes them, what waits for a download, or for an
// account past those that said no, holds up nothing; what is in line for the same add, or for
// its turn, does.
func TestListRestsForRoom(t *testing.T) {
	one, both := []string{"a"}, []string{"a", "b"}
	hour, soon := time.Hour, 2*time.Minute
	for _, tc := range []struct {
		name string
		// Who takes adds and who is full, or what the leader knows: until when none takes one.
		takers, full []string
		until        *time.Duration
		usenet       bool
		free         bool // no source has a limit
		need, skip   string
		waiting      int
		rests        time.Duration // 0 for not
		two          bool          // each of them in two versions, that both wait
	}{ // they wait for a
		{name: "one is full", takers: one, full: one, need: NeedAdd, waiting: walkWaiting, rests: walkRest},
		{name: "both are full", takers: both, full: both, need: NeedAdd, waiting: walkWaiting, rests: walkRest},
		{name: "none takes adds that can be read", full: one, need: NeedAdd, waiting: walkWaiting, rests: walkRest},
		{name: "it is full, the other has room, and they are in line for an add", takers: both, full: one, need: NeedAdd, waiting: walkWaiting, rests: walkRest},
		{name: "and no source has a limit", takers: both, full: one, free: true, need: NeedAdd, waiting: walkWaiting, rests: walkRest},
		{name: "one less", takers: both, full: one, need: NeedAdd, waiting: walkWaiting - 1},
		{name: "in line for a download", takers: both, full: one, need: NeedDownload, waiting: walkWaiting},
		{name: "in line past one that said no", takers: both, full: one, need: NeedAdd, skip: "account b", waiting: walkWaiting},
		{name: "one less, in two versions", takers: both, full: one, need: NeedAdd, waiting: walkWaiting - 1, two: true},
		{name: "in two versions", takers: both, full: one, need: NeedAdd, waiting: walkWaiting, two: true, rests: walkRest},
		{name: "their turn is to come", takers: both, waiting: walkWaiting, rests: walkRest},
		{name: "the leader knows of one", until: new(time.Duration), need: NeedDownload, waiting: walkWaiting},
		{name: "but they are in line for it", until: new(time.Duration), need: NeedAdd, waiting: walkWaiting, rests: walkRest},
		{name: "none for two minutes", until: &soon, rests: soon},
		{name: "none for an hour", until: &hour, rests: walkRest},
		{name: "and no source has a limit then", until: &hour, free: true, rests: walkRest},
		{name: "Usenet may have it", until: &hour, usenet: true},
		{name: "and they wait", until: &hour, usenet: true, need: NeedDownload, waiting: walkWaiting, rests: walkRest},
		{name: "and wait where no source has a limit", until: &hour, usenet: true, free: true, need: NeedDownload, waiting: walkWaiting},
	} {
		w := newWalkWorld(t)
		titles := w.films(1, walkWaiting+1)
		w.svc.ListShares = func(context.Context, ...core.KeepAsker) (shares []SourceShare, err error) {
			if !tc.free {
				shares = []SourceShare{{ID: "one", Day: 40}}
			}
			return shares, nil
		}
		w.svc.Takers = func() []string { return tc.takers }
		for _, title := range titles[:tc.waiting] {
			if tc.two {
				keptIn(t, w.s, title.Key, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
			}
		}
		if tc.until != nil {
			w.svc.Takes = func(_ context.Context, now time.Time) (until time.Time, usenet bool, err error) {
				if *tc.until > 0 {
					until = now.Add(*tc.until)
				}
				return until, tc.usenet, nil
			}
		}
		w.term()
		w.search(titles[walkWaiting:])
		waiting := int64(titles[tc.waiting].Key)
		w.exec(`UPDATE keep_jobs SET batch='list-X',outcome='waiting',wait_account_fp='account a',wait_provider_id='room a',wait_need=?,wait_skip=? WHERE title_key<?`, tc.need, tc.skip, waiting)
		if tc.need == "" {
			w.exec(`UPDATE keep_jobs SET status='queued',wait_account_fp='',wait_provider_id='' WHERE title_key<?`, waiting)
		}
		for _, a := range tc.full {
			w.exec(`INSERT INTO keep_account_full(credential_fp,until) VALUES(?,?)`, a, ms(w.clock.db.Add(time.Hour)))
		}
		got := w.next()
		if (got == 0) != (tc.rests > 0) {
			t.Errorf("%s: film %d", tc.name, got)
		}
		if _, at := w.walks.More(); tc.rests > 0 && at.Sub(w.clock.db) != tc.rests {
			t.Errorf("%s: until %v", tc.name, at.Sub(w.clock.db))
		}
	}
}

// While a list goes on it says when its titles are searched for: a job that only waits for a
// release does not look by itself if its title is in line or had its turn in this list. All
// others do, and all while the list rests for another reason than its sources.
func TestListPutsOff(t *testing.T) {
	film, episode := core.MovieKey(1), core.EpisodeKey(1, 2, 3)
	line := func(key core.RatingKey, season int, begun int64) func(w *walkWorld, j Job) {
		return func(w *walkWorld, _ Job) {
			w.exec(`INSERT INTO keep_walk_titles(source,title_key,season,begun_at,due_at) VALUES('',?,?,?,?)`, int64(key), season, begun, ms(w.clock.db.Add(time.Hour)))
		}
	}
	job := func(set string, args ...any) func(w *walkWorld, j Job) {
		return func(w *walkWorld, j Job) {
			w.exec(`UPDATE keep_jobs SET `+set+` WHERE id=`+fmt.Sprint(j.ID), args...)
		}
	}
	searched := func(id string, after time.Duration) func(w *walkWorld, j Job) {
		return func(w *walkWorld, _ Job) {
			w.exec(`INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) VALUES(?,2,?,?,'done')`, int64(core.ShowKey(1)), id, ms(w.list().At.Add(after)))
		}
	}
	both := func(of ...func(w *walkWorld, j Job)) func(w *walkWorld, j Job) {
		return func(w *walkWorld, j Job) {
			for _, f := range of {
				f(w, j)
			}
		}
	}
	for _, tc := range []struct {
		name string
		key  core.RatingKey
		do   func(w *walkWorld, j Job)
		off  bool
	}{
		{"it is none of the list's", film, func(*walkWorld, Job) {}, false},
		{"it is in line", film, line(film, 0, 0), true},
		{"it has its turn", film, both(job(`batch='list-X'`), line(film, 0, 5)), false},
		{"it had its turn", film, job(`batch='list-X'`), true},
		{"an earlier list had it", film, job(`batch='list-X',created_at=created_at-1`), false},
		{"somebody pressed for it", film, both(job(`status='queued',outcome='',wait_until=0`), line(film, 0, 0)), false},
		{"it is to be tried at once", film, both(job(`wait_until=0`), line(film, 0, 0)), false},
		{"it has another release to try", film, job(`batch='list-X',outcome='waiting'`), false},
		{"it follows a download", film, job(`batch='list-X',outcome='downloading'`), false},
		{"an episode is in line", episode, line(episode, 0, 0), true},
		{"its season is", episode, line(core.ShowKey(1), 2, 0), true},
		{"its season has its turn", episode, line(core.ShowKey(1), 2, 5), true},
		{"another season is", episode, line(core.ShowKey(1), 3, 0), false},
		{"its season had its turn", episode, searched("list-X", 1), true},
		{"in an earlier list", episode, searched("list-X", -time.Millisecond), false},
		{"somebody searched its season", episode, searched("X", 1), false},
		{"the list was stopped since", film, both(job(`batch='list-X'`), func(w *walkWorld, _ Job) { check(t, w.svc.StopWalk(t.Context(), w.one, SearchMany)) }), false},
		{"and another begun", film, both(job(`batch='list-X'`), func(w *walkWorld, _ Job) {
			check(t, w.svc.StopWalk(t.Context(), w.one, SearchMany))
			w.clock.db = w.clock.db.Add(time.Second)
			w.search(w.films(95, 1))
		}), false},
	} {
		w := newWalkWorld(t)
		off := false
		w.svc.AddsOn = func() bool { return !off }
		w.term()
		w.search(w.films(90, 2))
		k := must(w.svc.Keep(t.Context(), w.one, tc.key))
		w.waits(k.ID, JobNoRelease, 6*time.Hour)
		j := activeJobs(t, w.s, k)[0]
		w.exec(`UPDATE keep_jobs SET created_at=? WHERE id=?`, ms(w.list().At), j.ID)
		w.next()
		tc.do(w, j)
		if got := w.putsOff(j.ID); got != tc.off {
			t.Errorf("%s: put off %v, want %v", tc.name, got, tc.off)
		} else if at := must(w.s.Job(t.Context(), j.ID)).WaitUntil; got && at.Sub(w.clock.db) != maxNoRelease {
			t.Errorf("%s: until %v", tc.name, at.Sub(w.clock.db))
		}
		off = true
		for _, begun := range []int{1, 0} { // a title of it has its turn, or none
			w.exec(`UPDATE keep_walk_titles SET begun_at=? WHERE title_key=?`, begun, int64(core.MovieKey(90)))
			if w.next(); w.putsOff(j.ID) {
				t.Errorf("%s: put off while the list rests, begun %d", tc.name, begun)
			}
		}
	}
}

// Presses and what the list puts off meet at the same jobs, and neither is refused for it.
func TestPressWhileAListPutsOff(t *testing.T) {
	w := newWalkWorld(t)
	ctx := t.Context()
	titles := w.films(1, 40)
	w.search(append(w.films(90, 1), titles...))
	w.next()
	w.exec(`UPDATE keep_jobs SET due_at=?,wait_until=?`, ms(w.clock.db), ms(w.clock.db))
	var jobs []Job
	for _, id := range must(w.s.readIDs(ctx, `SELECT id FROM keep_jobs WHERE status='waiting' ORDER BY id DESC`)) {
		jobs = append(jobs, must(w.s.Job(ctx, id)))
	}
	done := make(chan error, 1)
	go func() {
		var err error
		for _, j := range jobs {
			_, uerr := w.s.Advance(ctx, j, "n", 1, func(st *Store, j Job, now time.Time, _ bool) (Job, error) {
				_, err := w.walks.PutsOff(ctx, st, &j, now)
				return j, err
			})
			if !errors.Is(uerr, ErrStale) { // the press came first
				err = errors.Join(err, uerr)
			}
		}
		done <- err
	}()
	for _, f := range titles {
		if _, err := w.svc.Act(ctx, w.one, f.Key, ActionSearch); err != nil {
			t.Errorf("a press: %v", err)
		}
	}
	check(t, <-done)
	if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE status='queued' AND substr(batch,1,5)<>'list-'`); n != len(titles) {
		t.Errorf("%d of the presses have their job", n)
	}
}

// A list pauses after so many turns in a row without an answer, and then goes on where it was.
// One answer in between, and it does not.
func TestListPausesAfterTurnsInVain(t *testing.T) {
	for _, answered := range []int{0, 30} {
		w := newWalkWorld(t)
		w.search(w.films(1, walkVain+20))
		w.svc.Enabled = func() bool { return true }
		began, turns := w.clock.db, 0
		for {
			j, ok, err := w.walks.Next(t.Context())
			if check(t, err); !ok {
				break
			}
			turns++
			ctx, a := core.WithSourceAnswers(t.Context())
			if turns == answered {
				core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
			} else {
				core.NoteSourceAnswer(ctx, core.SourceHeld, w.clock.db.Add(20*time.Hour), core.KeepCoverageIndexerShare)
			}
			w.walks.Stepped(j, a, false, "")
			w.waits(j.KeepID, JobNoRelease, 6*time.Hour)
		}
		want, wait := walkVain, walkPause
		if answered != 0 {
			want, wait = walkVain+20, 20*time.Hour
		}
		if now, at := w.walks.More(); now || at.Sub(began) != wait || turns != want {
			t.Errorf("answered %d: %d turns, then a wait of %v", answered, turns, at.Sub(began))
		}
		if l := must(w.svc.Walks(t.Context(), w.one))[0]; (l.State == WalkRunning) != (answered == 0) {
			t.Errorf("answered %d: said to be %+v", answered, l)
		}
		if w.next() != 0 {
			t.Error("a wake ends the pause")
		}
		if w.clock.db = began.Add(walkPause); (w.next() == walkVain+1) != (answered == 0) {
			t.Errorf("answered %d: it does not go on where it was", answered)
		}
	}
}

// Whoever changes the list or a source ends the pause, and the count that leads to it.
func TestAPersonEndsThePause(t *testing.T) {
	for name, change := range map[string]func(w *walkWorld, more []WalkTitle){
		"nobody":           func(*walkWorld, []WalkTitle) {},
		"more titles":      func(w *walkWorld, more []WalkTitle) { w.search(more) },
		"an edited source": func(w *walkWorld, _ []WalkTitle) { check(t, w.s.SourcesEdited(t.Context())) },
		"another list": func(w *walkWorld, more []WalkTitle) {
			check(t, w.svc.StopWalk(t.Context(), w.one, SearchMany))
			w.search(more)
		},
	} {
		for _, turns := range []int{walkVain, walkVain - 1} { // it pauses, or nearly
			w := newWalkWorld(t)
			titles := w.films(1, 2*walkVain+10)
			w.search(titles[:walkVain+5])
			for range turns {
				w.vain()
			}
			if turns == walkVain && w.next() != 0 {
				t.Fatalf("%s: no pause", name)
			}
			w.clock.db = w.clock.db.Add(time.Second)
			change(w, titles[walkVain+5:])
			on := 0
			for on < 3 && w.vain() != 0 {
				on++
			}
			want := 3
			if name == "nobody" {
				want = walkVain - turns
			}
			if on != want {
				t.Errorf("%s, after %d turns in vain: %d more, want %d", name, turns, on, want)
			}
		}
	}
}

// A turn in vain is settled with what is there then: a person can have edited a source,
// stopped the list or begun another in the middle of it, though the week was nearly over.
func TestTurnInVainOfWhatIsThere(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(w *walkWorld, more []WalkTitle)
		left   int // titles
		ended  bool
		week   bool // what is there has gone on without an answer
	}{
		"nothing changed":  {func(*walkWorld, []WalkTitle) {}, 0, true, true},
		"an edited source": {func(w *walkWorld, _ []WalkTitle) { check(t, w.s.SourcesEdited(t.Context())) }, 3, false, false},
		"more titles":      {func(w *walkWorld, more []WalkTitle) { w.search(more) }, 5, false, false},
		"it was stopped":   {func(w *walkWorld, _ []WalkTitle) { check(t, w.svc.StopWalk(t.Context(), w.one, SearchMany)) }, 0, true, false},
		"another began": {func(w *walkWorld, more []WalkTitle) {
			check(t, w.svc.StopWalk(t.Context(), w.one, SearchMany))
			w.search(more)
		}, 2, false, false},
	} {
		w := newWalkWorld(t)
		titles := w.films(1, 5)
		w.search(titles[:3])
		w.exec(`UPDATE keep_walks SET silent_for=?`, walkSilent.Milliseconds()-1)
		w.vain()
		w.clock.db = w.clock.db.Add(time.Second)
		turn := must(w.s.walkTitle(t.Context(), SearchMany, true))
		tc.change(w, titles[3:])
		before := w.list()
		w.clock.db = w.clock.db.Add(time.Second)
		check(t, w.walks.silentTurn(t.Context(), turn, w.walks.turn.silent, false, w.clock.db))
		l := w.list()
		if n := w.count(`SELECT COUNT(*) FROM keep_walk_titles`); n != tc.left || l.Ended.IsZero() == tc.ended || (l.Passed[PassedSilent] == 3) != tc.week {
			t.Errorf("%s: %d titles are left, %+v", name, n, l)
		}
		if gone := name == "it was stopped" || name == "another began"; gone && (l.Silent != before.Silent || !l.Turned.Equal(before.Turned)) {
			t.Errorf("%s: %+v, before %+v", name, l, before)
		}
	}
}

// An edited source begins the week of the list anew, whether a title waits just then or not.
func TestEditedSourceBeginsTheWeekAnew(t *testing.T) {
	w := newWalkWorld(t)
	w.search(w.films(1, 1))
	w.vain() // it has its turn
	w.exec(`UPDATE keep_walks SET silent_for=5`)
	w.clock.db = w.clock.db.Add(time.Hour)
	check(t, w.s.SourcesEdited(t.Context()))
	if l := w.list(); l.Silent != 0 || !l.Turned.Equal(w.clock.db) {
		t.Errorf("%+v", l)
	}
}

// What an account has of a title, and Keep may still bind, stays written down while a list has
// the title searched for: a clean-up of the account asks for it.
func TestListKeepsWhatATitleWaitsFor(t *testing.T) {
	w := newWalkWorld(t)
	titles := w.films(1, 1)
	hash := strings.Repeat("ab", 20)
	waits := func(when string) {
		t.Helper()
		if wanted, _, err := w.s.WantedTorrents(t.Context(), []string{hash}); err != nil || !wanted[hash] {
			t.Errorf("%s: %v, %v", when, wanted, err)
		}
	}
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=1,due_at=1,resume_release=?`, `{"v":1,"release":"r","waits":"`+hash+`"}`)
	waits("before")
	w.search(titles)
	first := w.vain()
	w.next()
	waits("after its first turn")
	w.clock.db = w.clock.db.Add(20 * time.Hour)
	if w.next(); first != 1 || w.count(`SELECT COUNT(*) FROM keep_jobs WHERE status='waiting' AND due_at=0`) != 1 {
		t.Fatal("its job is not made due again")
	}
	waits("and in the next one")
	if w.count(`SELECT COUNT(*) FROM keep_jobs WHERE resume_release LIKE '%release%'`) != 1 {
		t.Error("what the search before found is not left out") // but in the job that was cancelled
	}
}

// A time in which the list rested, or no server went on with it, is no silence of its sources.
func TestARestIsNoSilence(t *testing.T) {
	w := newWalkWorld(t)
	off := false
	w.svc.AddsOn = func() bool { return !off }
	w.term()
	w.search(w.films(1, 2))
	vain := func() {
		t.Helper()
		j, ok, err := w.walks.Next(t.Context())
		if check(t, err); !ok {
			t.Fatalf("it is no title's turn: %+v", w.list())
		}
		ctx, a := core.WithSourceAnswers(t.Context())
		core.NoteSourceNear(ctx)
		core.NoteSourceAnswer(ctx, core.SourceHeld, w.clock.db.Add(5*time.Second))
		w.walks.Stepped(j, a, false, "")
		w.waits(j.KeepID, JobNoRelease, 6*time.Hour)
	}
	vain()
	for _, rest := range []func(){
		func() { off = true; w.next(); w.clock.db = w.clock.db.Add(8 * 24 * time.Hour); off = false }, // nothing took adds
		func() { w.clock.db = w.clock.db.Add(8 * 24 * time.Hour); w.term() },                          // no server was there
	} {
		rest()
		vain()
		if w.next(); w.list().Left() != 2 {
			t.Fatalf("after a rest: %+v", w.list())
		}
	}
}

// The turn of a title is over for a version only once a source that it may use has answered. One that
// heard nothing beside another one keeps its question, and asks again by itself while the list
// goes on: the title does not come again. If nobody was heard at all it does, and no job asks.
func TestVersionThatHeardNothingAsksOn(t *testing.T) {
	for _, heard := range []bool{true, false} {
		w := newWalkWorld(t)
		w.term()
		films := w.films(1, 2)
		w.search(films)
		of := must(w.s.Find(t.Context(), films[0].Key, ScopeTitle, AutoSlot)).ID
		check(t, w.s.tx(t.Context(), func(tx *sql.Tx) error {
			_, err := w.s.WithTx(tx).setVersions(t.Context(), []int64{of}, []Version{{ID: AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "HD"}})
			return err
		}))
		var second Job
		for range 2 {
			j, ok, err := w.walks.Next(t.Context())
			if check(t, err); !ok || j.TitleKey != 0 && j.TitleKey != films[0].Key {
				t.Fatalf("no step for the title: %+v", j)
			}
			j = must(w.s.Job(t.Context(), j.ID))
			ctx, a := core.WithSourceAnswers(t.Context())
			if first := j.KeepID == of; first && heard {
				core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
			} else {
				core.NoteSourceAnswer(ctx, core.SourceHeld, w.clock.db.Add(3*time.Hour), core.KeepCoverageIndexerShare)
				w.exec(`UPDATE keep_jobs SET resume_release=? WHERE id=?`, WithUnheard(j.ResumeRelease, j.AsksAgain(a, w.clock.db)), j.ID)
				if !first {
					second = j
				}
			}
			w.walks.Stepped(j, a, false, "")
			w.waits(j.KeepID, JobNoRelease, 6*time.Hour)
		}
		w.next() // the turn is over
		j := must(w.s.Job(t.Context(), second.ID))
		wait, left := j.WaitUntil.Sub(w.clock.db), w.count(`SELECT COUNT(*) FROM keep_walk_titles WHERE title_key=`+fmt.Sprint(int64(films[0].Key)))
		if want := map[bool]time.Duration{true: 3 * time.Hour, false: 6 * time.Hour}[heard]; wait != want || left != store.BoolInt(!heard) {
			t.Errorf("heard %t: it looks again in %v, want %v, and the title is %d times in the list", heard, wait, want, left)
		}
		w.clock.db = j.WaitUntil
		if off := w.putsOff(j.ID); off == heard {
			t.Errorf("heard %t: put off %t", heard, off)
		}
	}
}

// The search for a better copy leaves no job behind either if nobody could be asked.
func TestUpgradeInVainLeavesNoJob(t *testing.T) {
	w := newWalkWorld(t)
	k, _ := w.readyFilm(13, "p", "a")
	w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE keep_id=?`, k.ID)
	w.svc.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
		return core.KeepTarget{State: core.KeepTargetBelow}, nil
	}
	w.term()
	before := w.count(`SELECT COUNT(*) FROM keep_jobs`)
	w.search([]WalkTitle{{Key: k.TitleKey}})
	for day := range 4 {
		j, ok, err := w.walks.Next(t.Context())
		if check(t, err); !ok || j.Kind != JobUpgrade {
			t.Fatalf("day %d: %v, %+v", day, ok, j)
		}
		ctx, a := core.WithSourceAnswers(t.Context())
		if day < 3 {
			core.NoteSourceAnswer(ctx, core.SourceHeld, w.clock.db.Add(20*time.Hour), core.KeepCoverageIndexerShare)
		} else {
			core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		}
		w.walks.Stepped(j, a, false, "")
		w.exec(`UPDATE keep_jobs SET status='failed',outcome='no-release',due_at=NULL,revision=revision+1 WHERE id=?`, j.ID)
		w.next()
		if n, want := w.count(`SELECT COUNT(*) FROM keep_jobs`)-before, day/3; n != want {
			t.Errorf("day %d: %d jobs are left, want %d", day, n, want)
		}
		w.clock.db = w.clock.db.Add(20 * time.Hour)
	}
	if l := w.list(); l.Searched != 1 || l.Ended.IsZero() {
		t.Errorf("%+v", l)
	}
}

// silences is what a search can say of the sources of which none answered, and what becomes
// of the title: how long it waits after each such turn, and why it is passed over after the
// last. It is one rule for a film, an episode and a season (silentTurn).
var silences = []struct {
	name   string
	note   func(ctx context.Context, now time.Time)
	waits  []time.Duration
	passed Passed // after these; empty for one that waits until the week is over (walkSilent)
}{
	{"the share of the day is spent", func(ctx context.Context, now time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceHeld, now.Add(20*time.Hour), core.KeepCoverageIndexerShare)
	}, []time.Duration{20 * time.Hour, 20 * time.Hour, 20 * time.Hour, 20 * time.Hour}, ""},
	{"it is spent in the middle", func(ctx context.Context, now time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceFailed, now.Add(20*time.Hour), core.KeepCoverageIndexerShare)
	}, []time.Duration{20 * time.Hour, 20 * time.Hour, 20 * time.Hour, 20 * time.Hour}, ""},
	{"it is spent, and another source is down", func(ctx context.Context, now time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceHeld, now.Add(time.Minute))
		core.NoteSourceAnswer(ctx, core.SourceHeld, now.Add(20*time.Hour), core.KeepCoverageSourceShare)
		core.NoteSourceAnswer(ctx, core.SourceFailed, time.Time{})
	}, []time.Duration{20 * time.Hour, 20 * time.Hour, 20 * time.Hour, 20 * time.Hour}, ""},
	{"it is spent for days", func(ctx context.Context, now time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceHeld, now.Add(90*time.Hour), core.KeepCoverageIndexerShare)
	}, slices.Repeat([]time.Duration{walkLongest}, 6), ""},
	{"it said when it can be asked", func(ctx context.Context, now time.Time) {
		core.NoteSourceNamed(ctx, core.SourceFailed, now.Add(time.Hour))
	}, slices.Repeat([]time.Duration{time.Hour}, 10), ""},
	{"it said that its day is used up", func(ctx context.Context, now time.Time) {
		core.NoteSourceNamed(ctx, core.SourceHeld, now.Add(24*time.Hour))
	}, slices.Repeat([]time.Duration{24 * time.Hour}, 6), ""},
	{"its turn is near", func(ctx context.Context, now time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceHeld, now.Add(20*time.Second))
		core.NoteSourceNear(ctx)
	}, []time.Duration{walkRetry, walkRetry, walkRetry, walkRetry}, ""},
	{"it is down, and the turn of another is near", func(ctx context.Context, now time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceFailed, time.Time{})
		core.NoteSourceAnswer(ctx, core.SourceHeld, now.Add(20*time.Second))
		core.NoteSourceNear(ctx)
	}, walkSilences, PassedSilent},
	{"it is down", func(ctx context.Context, _ time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceFailed, time.Time{})
	}, walkSilences, PassedSilent},
	{"it is left alone after errors", func(ctx context.Context, now time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceHeld, now.Add(2*time.Hour))
	}, []time.Duration{2 * time.Hour, 6 * time.Hour}, PassedSilent},
	{"its limit leaves nothing on any day", func(ctx context.Context, _ time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceRefused, time.Time{}, core.KeepCoverageSourceLimit)
	}, nil, PassedNoSource},
	{"it has nothing to be asked", func(ctx context.Context, _ time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceUnused, time.Time{})
	}, nil, PassedNoSource},
}

// A film or an episode for which no source answered waits by itself, and the next title,
// whose sources are there, has its turn at once. Those that only wait for a share or for
// their turn, or for the time that a source named, wait for up to a week; others are passed
// over before.
func TestSilenceIsTheTitles(t *testing.T) {
	w := newWalkWorld(t)
	w.svc.Enabled = func() bool { return true }
	ctx := t.Context()
	for n, tc := range silences {
		n := int64(n + 1)
		for _, key := range []core.RatingKey{core.MovieKey(n), core.EpisodeKey(n, 1, 1)} {
			other := core.MovieKey(100 + 2*n)
			if key.Kind() == core.KindMovie {
				other++
			}
			w.anew()
			id := must(w.svc.Keep(ctx, w.one, key)).ID
			w.waits(id, JobNoRelease, 90*24*time.Hour)
			w.search(append([]WalkTitle{{Key: key}}, w.films(other.TMDB(), 1)...))
			began := w.clock.db
			step := func(of core.RatingKey, note func(context.Context, time.Time)) {
				t.Helper()
				j, ok, err := w.walks.Next(ctx)
				if _, at := w.walks.More(); !ok && w.walks.pause.Equal(w.clock.db) { // after so many turns
					w.clock.db = at
					j, ok, err = w.walks.Next(ctx)
				}
				if check(t, err); !ok || must(w.s.Job(ctx, j.ID)).TitleKey != of {
					t.Fatalf("%v, %s: it is not the turn of %v", key, tc.name, of)
				}
				said, a := core.WithSourceAnswers(ctx)
				note(said, w.clock.db)
				w.walks.Stepped(j, a, false, PassedUnwanted)
				w.waits(j.KeepID, JobNoRelease, 90*24*time.Hour)
			}
			for n, wait := range tc.waits {
				if step(key, tc.note); n == 0 {
					step(other, func(ctx context.Context, _ time.Time) { core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{}) })
				}
				if _, ok, err := w.walks.Next(ctx); ok || err != nil {
					t.Fatalf("%v, %s: it goes on at once: %v", key, tc.name, err)
				}
				if now, at := w.walks.More(); now || at.Sub(w.clock.db) != wait {
					t.Errorf("%v, %s: waits %v after turn %d, want %v", key, tc.name, at.Sub(w.clock.db), n+1, wait)
				}
				if l := must(w.walks.Service.Walks(ctx, w.one))[0]; l.State != WalkResting || l.Until.Sub(w.clock.db) != wait || l.Waits != 1 || l.Searched != 1 {
					t.Errorf("%v, %s: said to be %+v", key, tc.name, l)
				}
				w.clock.db = w.clock.db.Add(wait)
			}
			for tc.passed == "" && w.clock.db.Sub(began) < walkSilent { // it waits until the week is over
				step(key, tc.note)
				if w.next(); w.list().Left() != 1 {
					t.Fatalf("%v, %s: passed over within a week", key, tc.name)
				}
				_, at := w.walks.More()
				w.clock.db = latest(at, w.clock.db.Add(6*time.Hour)) // it need not look each minute
			}
			step(key, tc.note)
			w.next()
			if l := w.list(); !maps.Equal(l.Passed, map[Passed]int{cmp.Or(tc.passed, PassedSilent): 1}) {
				t.Errorf("%v, %s: %+v", key, tc.name, l)
			}
		}
	}
}

// A list ends, however its sources are, and none of its titles is lost only because it stands
// in line: that each has its share spent day after day is no silence while the list goes on.
// So it is after a restart, and when another server leads from one day to the next. Its jobs
// wait as they do, and none looks by itself while the list goes on. Each title finds out once
// in each wait that a share is spent, with the one job that it has in the list.
func TestLongList(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name         string
		films, share int
		away         bool // the source of the first film names its return, every day
		days         int  // after which the list ends
		silent       int
		pause        time.Duration // of a source that refuses each request and names such a time
		vain         int           // turns that asked nobody, or were refused
	}{
		{"it takes weeks", 75, 5, false, 14, 0, 0, 5 * 14 * 15 / 2},
		{"every source stays away", 3, 0, false, 7, 3, 0, 7*3 + 1},
		{"the source of one stays away", 50, 5, true, 9 + 7, 1, 0, 9*(44+4)/2 + 17}, // 5 on each of ten days, with that one in line
		{"it refuses each time", 10, 0, false, 7, 10, 3 * time.Hour, 7*8*10 + 1},
	} {
		for name, next := range map[string]func(w *walkWorld){
			"one server": func(*walkWorld) {}, "it starts anew": (*walkWorld).term,
			"another one leads": func(w *walkWorld) {
				w.svc.Store = w.clock.store(w.db)
				w.svc.Store.IndexList(func() ListAccounts { return ListAccounts{Configured: w.configured()} })
				w.term()
			},
		} {
			if tc.films > 60 && name == "it starts anew" {
				continue // the next one is that too
			}
			w := newWalkWorld(t)
			ctx := t.Context()
			w.svc.ListShares = func(context.Context, ...core.KeepAsker) ([]SourceShare, error) {
				if tc.share == 0 {
					return nil, nil
				}
				return []SourceShare{{ID: "one", Day: tc.share}}, nil
			}
			w.term()
			titles := w.films(1, int64(tc.films))
			var keys []core.RatingKey
			for _, t := range titles {
				keys = append(keys, t.Key)
			}
			preview := must(w.svc.PreviewSearch(ctx, w.one, SearchFor{Titles: keys}))
			w.clock.db = w.clock.db.Truncate(day)
			w.search(titles)
			began, today, used, turns, before := w.clock.db, w.clock.db, 0, 0, w.count(`SELECT COUNT(*) FROM keep_jobs`)
			for w.list().Ended.IsZero() {
				j, ok, err := w.walks.Next(ctx)
				if check(t, err); w.list().Ended.IsZero() {
					due := must(w.s.readIDs(ctx, `SELECT id FROM keep_jobs WHERE due_at<=? AND status='waiting' AND id<>?`, ms(w.clock.db), j.ID))
					for _, id := range due {
						if !w.putsOff(id) {
							t.Fatalf("%s, %s: a job looks by itself after %v", tc.name, name, w.clock.db.Sub(began))
						}
					}
				}
				if !ok {
					if now, at := w.walks.More(); !now && !at.IsZero() {
						w.clock.db = at
					}
					if d := w.clock.db.Truncate(day); !d.Equal(today) {
						today, used = d, 0
						next(w)
					}
					if w.clock.db.Sub(began) > 60*day {
						t.Fatalf("%s, %s: it does not end: %+v", tc.name, name, w.list())
					}
					continue
				}
				turns++
				heard, a := core.WithSourceAnswers(ctx)
				switch film := must(w.s.Job(ctx, j.ID)).TitleKey.TMDB(); {
				case tc.pause != 0:
					core.NoteSourceNamed(heard, core.SourceFailed, w.clock.db.Add(tc.pause))
				case tc.away && film == 1:
					core.NoteSourceNamed(heard, core.SourceHeld, today.Add(day))
				case used >= tc.share:
					core.NoteSourceAnswer(heard, core.SourceHeld, today.Add(day), core.KeepCoverageIndexerShare)
				default:
					used++
					core.NoteSourceAnswer(heard, core.SourceAnswered, time.Time{})
				}
				w.walks.Stepped(j, a, false, "")
				w.waits(j.KeepID, JobNoRelease, 6*time.Hour)
			}
			l := w.list()
			if rows := w.count(`SELECT COUNT(*) FROM keep_jobs`) - before; rows != tc.films || turns != l.Searched+tc.vain {
				t.Errorf("%s, %s: %d turns with %d jobs", tc.name, name, turns, rows)
			}
			if w.putsOff(activeJobs(t, w.s, must(w.s.Find(ctx, titles[0].Key, ScopeTitle, AutoSlot)))[0].ID) {
				t.Errorf("%s, %s: its jobs do not look by themselves after the end", tc.name, name)
			}
			if l.Searched != tc.films-tc.silent || l.Passed[PassedSilent] != tc.silent || l.Searched+tc.silent != l.Total || !l.Ended.Truncate(day).Equal(began.Add(time.Duration(tc.days)*day)) {
				t.Errorf("%s, %s: %+v after %v", tc.name, name, l, l.Ended.Sub(began))
			}
			if tc.silent == 0 && preview.Days(preview.Sources[0]) != tc.days+1 {
				t.Errorf("%s: the preview said %d days", tc.name, preview.Days(preview.Sources[0]))
			}
		}
	}
}

// A title in several versions waits only if the sources of none answered, whichever has its
// step first. If they are away for different reasons, it goes by all of them.
func TestVersionsWaitTogether(t *testing.T) {
	type note = func(context.Context, time.Time)
	answers := func(ctx context.Context, _ time.Time) { core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{}) }
	down := func(ctx context.Context, _ time.Time) { core.NoteSourceAnswer(ctx, core.SourceFailed, time.Time{}) }
	spent := func(ctx context.Context, now time.Time) {
		core.NoteSourceAnswer(ctx, core.SourceHeld, now.Add(20*time.Hour), core.KeepCoverageIndexerShare)
	}
	for _, tc := range []struct {
		name  string
		steps [2]note
		wait  time.Duration // 0: it was searched for
	}{
		{"one answers", [2]note{spent, answers}, 0},
		{"one is down", [2]note{down, answers}, 0},
		{"one has spent its share, one is down", [2]note{spent, down}, 20 * time.Hour},
	} {
		for _, first := range []int{0, 1} {
			w := newWalkWorld(t)
			ctx := t.Context()
			title := w.films(1, 1)[0].Key
			check(t, w.svc.SetVersions(ctx, w.one, title, []Version{{ID: AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
			for _, id := range must(w.s.readIDs(ctx, `SELECT id FROM keep_titles WHERE title_key=?`, int64(title))) {
				w.waits(id, JobNoRelease, 6*time.Hour)
			}
			w.search([]WalkTitle{{Key: title}})
			for n := range 2 {
				j, ok, err := w.walks.Next(ctx)
				if check(t, err); !ok {
					t.Fatalf("%s: no step %d", tc.name, n+1)
				}
				heard, a := core.WithSourceAnswers(ctx)
				tc.steps[(first+n)%2](heard, w.clock.db)
				w.walks.Stepped(j, a, false, PassedUnwanted)
				w.waits(j.KeepID, JobNoRelease, 90*24*time.Hour)
			}
			if _, ok, err := w.walks.Next(ctx); ok || err != nil {
				t.Fatalf("%s: a third step, %v", tc.name, err)
			}
			_, at := w.walks.More()
			if l := w.list(); tc.wait == 0 && l.Searched != 1 || tc.wait != 0 && (l.Left() != 1 || at.Sub(w.clock.db) != tc.wait) {
				t.Errorf("%s, first %d: %+v, until %v", tc.name, first, l, at)
			}
		}
	}
}

// What a step says that did not come to a source, and what becomes of a turn that nobody
// saw the end of.
func TestTurnWithoutASource(t *testing.T) {
	step := func(w *walkWorld, did bool, why Passed) {
		_, a := core.WithSourceAnswers(t.Context())
		w.walks.Stepped(Job{}, a, did, why)
	}
	film := core.MovieKey(1)
	for _, tc := range []struct {
		name   string
		do     func(w *walkWorld)
		passed Passed
		left   int
	}{
		{"an error", func(w *walkWorld) { step(w, false, PassedFailed) }, PassedFailed, 0},
		{"it is not out yet", func(w *walkWorld) { step(w, false, PassedUnwanted) }, PassedUnwanted, 0},
		{"it stands in line for an account", func(w *walkWorld) { step(w, false, PassedLine) }, PassedLine, 0},
		{"it is another episode now", func(w *walkWorld) { step(w, false, PassedUnknown) }, PassedUnknown, 0},
		{"nobody keeps it any more, before its step", func(w *walkWorld) { must(w.svc.UnkeepTitle(t.Context(), w.one, film)) }, PassedUnwanted, 0},
		{"a person's job took the place of its own, before its step", func(w *walkWorld) { w.exec(`UPDATE keep_jobs SET batch='X' WHERE status='queued'`) }, PassedBusy, 0},
		{"nobody may be asked", func(w *walkWorld) {
			w.walks.Service.NoSources = func(core.KeepAsker) bool { return true }
			step(w, false, PassedUnwanted)
		}, PassedNoSource, 0},
		{"a copy without a search", func(w *walkWorld) {
			w.walks.Service.NoSources = func(core.KeepAsker) bool { return true }
			step(w, true, "")
		}, "", 0},
		{"the server stopped", func(w *walkWorld) { w.term() }, "", 1},
	} {
		w := newWalkWorld(t)
		titles := w.films(1, 1)
		w.search(titles)
		if got := w.next(); got != 1 {
			t.Fatalf("film %d", got)
		}
		tc.do(w)
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome=?,due_at=?,wait_until=due_at WHERE status='queued'`, string(JobNoRelease), ms(w.clock.db.Add(time.Hour)))
		if got := w.next(); got != 0 {
			t.Errorf("%s: film %d", tc.name, got)
		}
		l := w.list()
		if l.Left() != tc.left || l.Passed[tc.passed] != 1 && tc.passed != "" || tc.left+l.Passed[tc.passed]+l.Searched != 1 {
			t.Errorf("%s: %+v", tc.name, l)
		}
		if _, at := w.walks.More(); tc.left == 1 && at.Sub(w.clock.db) != walkRetry {
			t.Errorf("%s: at %v", tc.name, at)
		}
	}
}

// What an earlier list got for one version of a title is not what this one began: that another
// version stands in line now is no search.
func TestTurnGoesByItsOwnList(t *testing.T) {
	for _, earlier := range []bool{true, false} {
		w := newWalkWorld(t)
		ctx, title := t.Context(), w.films(1, 1)[0]
		check(t, w.svc.SetVersions(ctx, w.one, title.Key, []Version{{ID: AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
		at := w.clock.db
		if earlier {
			at = at.Add(-time.Hour)
		}
		for _, id := range must(w.s.readIDs(ctx, `SELECT id FROM keep_titles WHERE title_key=? ORDER BY id`, int64(title.Key))) {
			w.waits(id, JobNoRelease, 6*time.Hour)
		}
		w.search([]WalkTitle{title})
		j, ok, err := w.walks.Next(ctx)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		_, a := core.WithSourceAnswers(ctx)
		w.walks.Stepped(j, a, false, PassedLine)
		first := must(w.s.Find(ctx, title.Key, ScopeTitle, AutoSlot)).ID
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',due_at=?,wait_until=due_at WHERE status='queued'`, ms(w.clock.db.Add(time.Hour)))
		w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL,batch='list-X',created_at=? WHERE id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=?)`, ms(at), first)
		w.next()
		if l := w.list(); (l.Passed[PassedLine] == 1) != earlier || (l.Searched == 1) == earlier || (l.Began == 1) == earlier {
			t.Errorf("made by an earlier list %v: %+v", earlier, l)
		}
	}
}

// No title holds up the others for longer than walkHold, whatever its steps say and however
// soon its jobs look again: one that has nothing wrong has its turn at once, or after that.
func TestNoTitleHoldsUpTheOthers(t *testing.T) {
	type note = func(context.Context, time.Time)
	says := map[string]note{
		"nothing": func(context.Context, time.Time) {},
		"it answered": func(ctx context.Context, _ time.Time) {
			core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		},
		"one answered, one is down": func(ctx context.Context, _ time.Time) {
			core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
			core.NoteSourceAnswer(ctx, core.SourceFailed, time.Time{})
		},
	}
	for _, s := range silences {
		says[s.name] = s.note
	}
	w, n := newWalkWorld(t), int64(0)
	ctx := t.Context()
	for name, note := range says {
		for _, versions := range []int{1, 2} {
			for _, again := range []time.Duration{20 * time.Second, walkHold, walkHold + time.Second, 30 * time.Minute, 6 * time.Hour} {
				n++
				w.anew()
				title := w.films(n, 1)[0]
				if versions == 2 {
					check(t, w.svc.SetVersions(ctx, w.one, title.Key, []Version{{ID: AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
					for _, id := range must(w.s.readIDs(ctx, `SELECT id FROM keep_titles WHERE title_key=?`, int64(title.Key))) {
						w.waits(id, JobNoRelease, 6*time.Hour)
					}
				}
				w.search(append([]WalkTitle{title}, w.films(1000+n, 1)...))
				began, steps := w.clock.db, 0
				for ; steps < 20; steps++ {
					j, ok, err := w.walks.Next(ctx)
					check(t, err)
					if !ok {
						now, at := w.walks.More()
						if now || !at.After(w.clock.db) || at.Sub(began) > walkHold {
							t.Fatalf("%s, %d versions, again in %v: the others wait until %v", name, versions, again, at.Sub(began))
						}
						w.clock.db = at
						continue
					}
					if must(w.s.Job(ctx, j.ID)).TitleKey != title.Key {
						break
					}
					heard, a := core.WithSourceAnswers(ctx)
					note(heard, w.clock.db)
					w.walks.Stepped(j, a, false, PassedUnwanted)
					at := w.clock.db.Add(again)
					w.waits(j.KeepID, JobNoRelease, again)
					w.exec(`UPDATE keep_jobs SET resume_release=? WHERE id=?`, WithAgainAt("", at), j.ID)
					if one := must(w.s.Job(ctx, j.ID)); !one.LooksAgain() {
						t.Fatalf("the job does not look again: %+v", one)
					}
				}
				if waited := w.clock.db.Sub(began); steps < versions || steps == 20 || waited > walkHold || again > walkHold && waited != 0 {
					t.Errorf("%s, %d versions, again in %v: %d steps, the other one waited %v", name, versions, again, steps, waited)
				}
			}
		}
	}
}

// What waits for a source is due when somebody presses for more titles, and when a source
// was changed; after those that had no turn yet, and with its turns counted anew.
func TestWaitForASourceIsOver(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(w *walkWorld)
		want []int64
	}{
		{"titles are added", func(w *walkWorld) { w.search(w.films(9, 1)) }, []int64{9, 1}},
		{"the same are pressed for", func(w *walkWorld) { w.search([]WalkTitle{{Key: core.MovieKey(1)}}) }, []int64{1}},
		{"a source is another", func(w *walkWorld) { check(t, w.s.SourcesEdited(t.Context())) }, []int64{1}},
		{"nothing", func(*walkWorld) {}, nil},
	} {
		w := newWalkWorld(t)
		w.search(w.films(1, 1))
		w.exec(`UPDATE keep_walk_titles SET due_at=?,silent=2`, ms(w.clock.db.Add(6*time.Hour)))
		tc.do(w)
		if n := w.count(`SELECT COUNT(*) FROM keep_walk_titles WHERE silent>0`); (n > 0) != (tc.want == nil) {
			t.Errorf("%s: %d are counted still", tc.name, n)
		}
		var got []int64
		for n := w.next(); n != 0; n = w.next() {
			got = append(got, n)
			w.waits(must(w.s.Find(t.Context(), core.MovieKey(n), ScopeTitle, AutoSlot)).ID, JobNoRelease, time.Hour)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: films %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Without a list nothing is read, but one look after a change.
func TestNoListCostsNothing(t *testing.T) {
	w := newWalkWorld(t)
	changed := true
	w.walks.Changed = func() bool { defer func() { changed = false }(); return changed }
	w.next()
	check(t, w.db.Close())
	for range 3 {
		if _, ok, err := w.walks.Next(t.Context()); ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	changed = true
	if _, _, err := w.walks.Next(t.Context()); err == nil {
		t.Error("nobody looked after a change")
	}
}

// The statements of a list find what they need by an index with 20,000 titles in it, also
// where the statistics are from before.
func TestWalkPlans(t *testing.T) {
	for _, old := range []bool{false, true} {
		w := newWalkWorld(t)
		ctx := t.Context()
		if old {
			w.exec(`ANALYZE`)
		}
		w.films(1, 1)
		w.exec(`WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<20000)
 INSERT INTO keep_walk_titles(source,title_key,season) SELECT CASE WHEN n%4=0 THEN 'x' ELSE '' END,n,0 FROM n`)
		w.exec(`WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<20000)
 INSERT INTO keep_titles(title_key,scope,profile,created_at,updated_at,revision) SELECT 1000000+n,'title','HD',0,0,1 FROM n`)
		w.exec(`INSERT INTO keep_bindings(keep_id,title_key) SELECT id,title_key FROM keep_titles WHERE title_key>1000000 AND title_key<=1020000`)
		w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,batch,due_at,wait_until,created_at,updated_at)
 SELECT id,title_key,1,1,'retry','waiting','list-X',9,9,0,0 FROM keep_titles WHERE title_key>1000000 AND title_key<=1020000`)
		if !old {
			w.exec(`ANALYZE`)
		}
		w.exec(`WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<20000)
 INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) SELECT n,1,'list-X',5,'done' FROM n`)
		if !old {
			w.exec(`ANALYZE`)
		}
		// These have a few rows at most: one for each list, or for each account.
		small := strings.NewReplacer("Seq Scan on keep_walks ", "", "Seq Scan on keep_identities ", "", "Seq Scan on keep_account_full ", "")
		pg := store.DialectOf(w.db) == store.Postgres
		for _, q := range []struct {
			name, index, query string
			args               []any
		}{
			{"at work", "keep_walk_titles", walkBegunSQL, []any{""}},
			{"next", "keep_walk_titles_next", walkNextSQL, []any{""}},
			{"its jobs", "keep_jobs", walkJobsSQL, []any{1000005}},
			{"what came of it", "keep_jobs", walkBeganSQL, []any{1000005, SearchMany}},
			{"how many wait", "keep_jobs_walk", `SELECT j.title_key FROM ` + walkWaitingSQL + ` LIMIT 80`, nil},
			{"how many while an account takes one", "keep_jobs_walk", `SELECT j.title_key FROM ` + walkWaitingSQL + behindSQL + ` LIMIT 80`, []any{1}},
			{"what is put off", "keep_walk_titles", putsOffSQL, []any{SearchMany, 1, SearchMany, 1}},
			{"or for its season", "keep_season_searches", putsOffSeasonSQL, []any{SearchMany, 2, 3, 2, 3, 4}},
			{"an upgrade in vain", "keep_jobs_", vainUpgradeSQL, []any{1, 1}},
			{"what nobody was heard for", "keep_jobs_", unheardSQL, []any{1000005}},
		} {
			plans := []string{explain(t, w.db, q.query, q.args)}
			if pg {
				plans = append(plans, genericPlan(t, w.db, q.query))
			}
			for _, plan := range plans {
				t.Logf("%s, old statistics %v:\n%s", q.name, old, plan)
				if (q.query == putsOffSQL || q.query == putsOffSeasonSQL) && (strings.Contains(plan, "keep_walk_titles_next") || !strings.Contains(plan, "title_key")) {
					t.Errorf("%s, old statistics %v, reads the list for each:\n%s", q.name, old, plan)
				}
				if !strings.Contains(plan, q.index) || strings.Contains(plan, "SCAN keep_walk_titles") || strings.Contains(plan, "SCAN k\n") || strings.Contains(plan, "SCAN j\n") || strings.Contains(small.Replace(plan), "Seq Scan on") || strings.HasPrefix(q.name, "how many") && (strings.Contains(plan, "Aggregate") || strings.Contains(plan, "Sort") || strings.Contains(plan, "TEMP B-TREE")) {
					t.Errorf("%s, old statistics %v, reads all:\n%s", q.name, old, plan)
				}
			}
		}
		if n := must(w.s.walkTitle(ctx, SearchMany, false)); n.Key != 1 {
			t.Errorf("the next is %+v", n)
		}
	}
}

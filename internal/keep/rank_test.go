package keep

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// byList is the reason of a list.
var byList = Reason{Reason: ReasonList, Source: "5"}

func (s *Store) rankNow(t *testing.T, j Job) (rank int, due bool) {
	t.Helper()
	at := must(s.DatabaseTime(t.Context()))
	check(t, s.db.QueryRowContext(t.Context(), `SELECT rank,CASE WHEN due_at<=? THEN 1 ELSE 0 END FROM keep_jobs WHERE id=?`, ms(at), j.ID).Scan(&rank, &due))
	return rank, due
}

func TestNoReleaseWait(t *testing.T) {
	since := testEpoch
	for _, c := range []struct {
		lists       bool
		since       time.Time
		after, want time.Duration
	}{
		{false, time.Time{}, 0, 6 * time.Hour},
		{false, since, 0, 6 * time.Hour},
		{false, since, 6*time.Hour + time.Minute, 12 * time.Hour},
		{false, since, 18*time.Hour + time.Minute, 24 * time.Hour},
		{false, since, 1000 * time.Hour, 24 * time.Hour},
		{true, time.Time{}, 0, 6 * time.Hour},
		{true, since, 0, 6 * time.Hour},
		{true, since, 6*time.Hour + time.Minute, 12 * time.Hour},
		{true, since, 18*time.Hour + time.Minute, 24 * time.Hour},
		{true, since, 42*time.Hour + time.Minute, 48 * time.Hour},
		{true, since, 90*time.Hour + time.Minute, 72 * time.Hour},
		{true, since, 10000 * time.Hour, 72 * time.Hour},
	} {
		if got := NoReleaseWait(c.lists, c.since, since.Add(c.after)); got != c.want {
			t.Errorf("lists %v, %v after the first: %v, want %v", c.lists, c.after, got, c.want)
		}
	}
}

// The rank of a title's job is that of its reasons after every way they change.
func TestRankFollowsReasons(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	want := func(what string, j Job, rank int, due bool) {
		t.Helper()
		if r, d := s.rankNow(t, j); r != rank || d != due {
			t.Errorf("%s: rank %d, due %v; want %d, %v", what, r, d, rank, due)
		}
	}
	// rest leaves the job waiting for its next search.
	rest := func(j Job) {
		t.Helper()
		j = must(s.Job(ctx, j.ID))
		j.Status, j.Outcome, j.WaitUntil, j.WaitingSince = JobParked, JobNoRelease, testEpoch.Add(24*time.Hour), testEpoch
		must(s.UpdateJob(ctx, j))
	}
	svc := wishes(s)
	one, two := actor(1, "sources.manage"), actor(2, "sources.manage")

	film := core.MovieKey(3)
	k := must(s.add(ctx, Keep{TitleKey: film, Profile: "HD"}, byList, "b"))
	j := must(s.Jobs(ctx, k.ID))[0]
	want("a list's film", j, 1, true)
	if n := s.AddStatus().Presses; n != 0 {
		t.Errorf("%d presses, but nobody pressed", n)
	}
	rest(j)
	woken := 0
	defer s.OnChange(func(context.Context) { woken++ })()
	must(svc.Keep(ctx, one, film))
	want("a press on it", j, 0, true)
	if woken != 1 {
		t.Errorf("the press woke the leader %d times", woken)
	}
	if got := must(s.Job(ctx, j.ID)); !got.WaitingSince.IsZero() || got.Outcome != JobNoRelease {
		t.Errorf("the job after the press: %+v", got)
	}
	must(svc.Keep(ctx, two, film))
	must(svc.Unkeep(ctx, one, k.ID))
	want("another person still", j, 0, true)
	must(svc.Unkeep(ctx, two, k.ID))
	want("nobody but the list", j, 1, true)
	must(s.Add(ctx, k, Reason{Reason: "request", Source: "7"}))
	want("a request", j, 0, true)
	must(s.RemoveReason(ctx, k.ID, Reason{Reason: "request", Source: "7"}))
	must(s.add(ctx, k, Reason{Reason: ReasonList, Source: "6"}, ""))
	want("two lists", j, 1, true)
	must(s.SupersedeJob(ctx, must(s.Job(ctx, j.ID)), JobRetry))
	want("a new job", activeJobs(t, s, k)[0], 1, true)

	// What puts a lost copy back goes behind people, whoever wants the title.
	lost := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(5), Profile: "HD"}, Reason{Reason: "owner"}))
	back := must(s.AddJob(ctx, Job{KeepID: lost.ID, Kind: JobPutBack}))
	want("a repair for a person", back, 1, true)
	must(s.Add(ctx, lost, Reason{Reason: "request", Source: "7"}))
	must(s.RemoveReason(ctx, lost.ID, Reason{Reason: "request", Source: "7"}))
	want("and after a change of reasons", back, 1, true)

	// What an open wait is about is not hurried.
	other := must(s.add(ctx, Keep{TitleKey: core.MovieKey(4), Profile: "HD"}, byList, "b"))
	full := must(s.Jobs(ctx, other.ID))[0]
	full.Status, full.Outcome, full.WaitUntil = JobParked, JobWaiting, testEpoch.Add(time.Hour)
	full = must(s.UpdateJob(ctx, full))
	must(svc.Keep(ctx, one, other.TitleKey))
	want("a wait for an account", full, 0, false)
	if got := must(s.Job(ctx, full.ID)); !got.WaitUntil.Equal(full.WaitUntil) || got.Outcome != full.Outcome {
		t.Errorf("its job is another one now: %+v", got)
	}

	// But the last download place is for this title from now on.
	place := must(s.add(ctx, Keep{TitleKey: core.MovieKey(6), Profile: "HD"}, byList, "b"))
	held := must(s.Jobs(ctx, place.ID))[0]
	held.Status, held.Outcome, held.Reason = JobParked, JobWaiting, ReasonWaitingForSlot
	held.WaitUntil, held.RetryAt, held.WaitingSince = testEpoch.Add(time.Hour), testEpoch.Add(time.Hour), testEpoch
	held.WaitProviderID, held.WaitAccountFP, held.FlagAt = "p", "user", testEpoch.Add(24*time.Hour)
	held = must(s.UpdateJob(ctx, held))
	want("a list's film that waits for a place", held, 1, false)
	must(svc.Keep(ctx, one, place.TitleKey))
	want("a press on it", held, 0, true)

	// An episode is as urgent as the shows that keep it.
	show := must(s.add(ctx, Keep{TitleKey: core.ShowKey(9), Scope: ScopeShow, Profile: "4K"}, byList, ""))
	e := byShow(t, s, show, 1)
	ej := must(s.AddJob(ctx, Job{KeepID: e.ID, Kind: JobAdd}))
	want("an episode of a list's show", ej, 1, true)
	rest(ej)
	woken = 0
	must(s.Add(ctx, Keep{TitleKey: show.TitleKey, Scope: ScopeShow, Profile: "4K"}, owner))
	want("a press on the show", ej, 0, true)
	if woken == 0 {
		t.Error("the press on the show woke nobody")
	}
	must(s.RemoveReason(ctx, show.ID, owner))
	want("the show without the person", ej, 1, true)

	// A pass that adds the show to what is kept, or takes it away.
	w := newShowWorld(t, Policy{All: true}, 2)
	e1 := must(w.s.add(ctx, Keep{TitleKey: sxe(1, 1), Profile: "HD"}, byList, "b"))
	j1 := must(w.s.Jobs(ctx, e1.ID))[0]
	if r, _ := w.s.rankNow(t, j1); r != 1 {
		t.Error("before the pass", r)
	}
	w.pass(20)
	if r, _ := w.s.rankNow(t, j1); r != 0 {
		t.Error("the show of a person keeps it too, but rank", r)
	}
	w.stop()
	w.pass(20)
	if r, _ := w.s.rankNow(t, j1); r != 1 {
		t.Error("the show let go of it, but rank", r)
	}
}

// All jobs of people come before those of lists. One that becomes due in the middle
// of these ends the pass, after one job of a list at most, and the next begins with
// it. A job of a person that no claim can take holds up no list.
func TestPeopleBeforeLists(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	one := actor(1, "sources.manage")
	var lists []int64
	for n := range int64(70) { // more than a page
		lists = append(lists, must(s.add(ctx, Keep{TitleKey: core.MovieKey(100 + n), Profile: "HD"}, byList, "b")).ID)
	}
	stuck := must(svc.Keep(ctx, one, core.MovieKey(1)))
	later := must(svc.Keep(ctx, one, core.MovieKey(2)))
	lj := must(s.Jobs(ctx, later.ID))[0]
	lj.Status, lj.Outcome, lj.WaitUntil = JobParked, JobWaiting, testEpoch.Add(time.Minute)
	must(s.UpdateJob(ctx, lj))
	done := func(j Job) {
		must(s.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL WHERE id=?`, j.ID))
	}
	pass := func(during func(n int)) (got []int64) {
		t.Helper()
		must(s.WalkDueJobs(ctx, 8, func(j Job) (bool, error) {
			got = append(got, j.KeepID)
			if j.KeepID != stuck.ID {
				done(j)
			}
			during(len(got))
			return true, nil
		}))
		return got
	}
	var pressed Keep
	got := pass(func(n int) {
		if n == 3 { // while the second film of the lists is searched for
			pressed = must(svc.Keep(ctx, one, core.MovieKey(3)))
			must(svc.Keep(ctx, one, core.MovieKey(169))) // the last one of the list
			must(svc.Keep(ctx, one, core.MovieKey(104))) // one of the page that is under way
			clock.db = clock.db.Add(2 * time.Minute)
		}
	})
	if want := []int64{stuck.ID, lists[0], lists[1]}; !slices.Equal(got, want) {
		t.Errorf("the first pass %v, want %v", got, want)
	}
	// People go on pressing: each pass does one job of a list all the same.
	n := int64(10)
	got = pass(func(int) { n++; must(svc.Keep(ctx, one, core.MovieKey(n))) })
	if want := []int64{lists[4], lists[69], stuck.ID, pressed.ID, later.ID, lists[2]}; !slices.Equal(got, want) {
		t.Errorf("the second pass %v, want %v", got, want)
	}
	pass(func(int) {})
	if got = pass(func(int) {}); len(got) != 1 || got[0] != stuck.ID {
		t.Errorf("not all was done: %v", got)
	}
}

// A person's job that was visited and is another one now goes before the next job of
// a list, and a job of a list that could not be claimed is not the one of its pass.
func TestWalkVisitsWhatChanged(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	one := actor(1, "sources.manage")
	shared := must(s.add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, byList, "b"))
	must(svc.Keep(ctx, one, shared.TitleKey))
	var lists []int64
	for n := range int64(4) {
		lists = append(lists, must(s.add(ctx, Keep{TitleKey: core.MovieKey(100 + n), Profile: "HD"}, byList, "b")).ID)
	}
	var got []int64
	must(s.WalkDueJobs(ctx, 8, func(j Job) (bool, error) {
		got = append(got, j.KeepID)
		switch j.KeepID {
		case shared.ID:
			j = must(s.Job(ctx, j.ID))
			j.Status, j.Outcome, j.WaitUntil, j.WaitingSince = JobParked, JobNoRelease, testEpoch.Add(24*time.Hour), testEpoch
			must(s.UpdateJob(ctx, j))
		case lists[0], lists[1]:
			return false, nil // and it stays due
		case lists[2]:
			must(svc.Unkeep(ctx, one, shared.ID))
			must(svc.Keep(ctx, one, shared.TitleKey))
		}
		return true, nil
	}))
	if want := []int64{shared.ID, lists[0], lists[1], lists[2]}; !slices.Equal(got, want) {
		t.Errorf("visited %v, want %v", got, want)
	}
}

// A page of jobs that was read before their rank changed does not claim them any
// more, whichever way it changed. A job at work goes on.
func TestRankChangeIsAnotherJob(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	one := actor(1, "sources.manage")
	k := must(s.add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, byList, "b"))
	id := must(s.Jobs(ctx, k.ID))[0].ID
	press := func() { must(svc.Keep(ctx, one, k.TitleKey)) }
	unkeep := func() { must(svc.Unkeep(ctx, one, k.ID)) }
	for i, change := range []func(){press, unkeep} {
		before := must(s.Job(ctx, id))
		change()
		if _, err := s.UpdateJob(ctx, before); !errors.Is(err, ErrStale) {
			t.Errorf("change %d: the job as it was before: %v", i, err)
		}
	}
	j := must(s.Job(ctx, id))
	j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", testEpoch.Add(time.Hour)
	j = must(s.UpdateJob(ctx, j))
	press()
	if now := must(s.Job(ctx, id)); now.Revision != j.Revision || now.Status != JobRunning {
		t.Errorf("at work: %+v", now)
	}
}

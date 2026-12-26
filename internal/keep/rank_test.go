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
		{false, time.Time{}, 0, 24 * time.Hour},
		{false, since, 0, 24 * time.Hour},
		{false, since, 24*time.Hour + time.Minute, 24 * time.Hour},
		{false, since, 1000 * time.Hour, 24 * time.Hour},
		{true, time.Time{}, 0, 24 * time.Hour},
		{true, since, 0, 24 * time.Hour},
		{true, since, 23 * time.Hour, 24 * time.Hour},
		{true, since, 24*time.Hour + time.Minute, 48 * time.Hour},
		{true, since, 72*time.Hour + time.Minute, 72 * time.Hour},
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
	want("somebody presses", activeJobs(t, s, k)[0], 0, true)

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
		must(s.WalkDueJobs(ctx, 8, Between{}, func(j Job) (bool, error) {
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
	// People go on pressing: each pass does one job of a list all the same. What was pressed
	// for up to the last job of people goes before that, and then once more.
	n := int64(10)
	var more []int64
	got = pass(func(int) { n++; more = append(more, must(svc.Keep(ctx, one, core.MovieKey(n))).ID) })
	if want := append([]int64{lists[4], lists[69], stuck.ID, pressed.ID}, slices.Concat(more[:4], []int64{later.ID}, more[4:9], lists[2:3])...); !slices.Equal(got, want) {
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
	must(s.WalkDueJobs(ctx, 8, Between{}, func(j Job) (bool, error) {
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
// more, whichever way it changed. A job at work that was a list's leaves its step too.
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
	if now := must(s.Job(ctx, id)); now.Revision == j.Revision || now.Status != JobQueued {
		t.Errorf("at work: %+v", now)
	}
}

// What the database says of a job's rank is what Job.behind says, so that a job keeps the
// rank it began with as long as its title is wanted by the same.
func TestRankIsWhoWaits(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	person := must(s.add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, Reason{Reason: ReasonOwner, Source: "1"}, ""))
	list := must(s.add(ctx, Keep{TitleKey: core.MovieKey(2), Profile: "HD"}, Reason{Reason: ReasonList, Source: "1"}, "b"))
	two := must(s.add(ctx, Keep{TitleKey: core.MovieKey(3), Profile: "HD"}, Reason{Reason: ReasonOwner, Source: "1"}, ""))
	must(s.add(ctx, Keep{TitleKey: two.TitleKey, Profile: "HD"}, Reason{Reason: ReasonRequest, Source: "2"}, ""))
	for _, k := range []Keep{person, list, two} {
		must(s.db.ExecContext(ctx, `DELETE FROM keep_jobs WHERE keep_id=?`, k.ID))
		id := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Batch: "b"})).ID
		for _, kind := range []JobKind{JobAdd, JobRetry, JobUpgrade, JobPutBack, JobSeason} {
			for _, batch := range []string{"", "B", listBatch + "B", pressBatch + "B", importBatch + "B"} {
				must(s.db.ExecContext(ctx, `UPDATE keep_jobs SET kind=?,batch=? WHERE id=?`, kind, batch, id))
				var rank int
				check(t, s.db.QueryRowContext(ctx, `SELECT `+jobRankSQL+` FROM keep_jobs WHERE id=?`, id).Scan(&rank))
				// One person has said that an import's title is to be there, by the import itself.
				job := Job{Kind: kind, Batch: batch}
				if nobody := job.behind(k.ID == list.ID || job.Imported() && k.ID != two.ID); (rank == 1) != nobody {
					t.Errorf("%s of %q, wanted by lists alone %t: rank %d, nobody waits %t", kind, batch, k.ID == list.ID, rank, nobody)
				}
				// The rank follows every change of the reasons, by the statement that WalkDueJobs reads too.
				must(s.rerankKeep(ctx, k.ID, ScopeTitle))
				if stored, _ := s.rankNow(t, Job{ID: id}); stored != rank {
					t.Errorf("%s of %q: stored as %d, want %d", kind, batch, stored, rank)
				}
			}
		}
	}
}

// A person who has a list's title kept in one more version waits for that: its job goes before
// those of lists, and uses the part of a day that is for people.
func TestOneMoreVersionIsAPersons(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx, film := t.Context(), core.MovieKey(3)
	must(s.add(ctx, Keep{TitleKey: film, Profile: "HD"}, byList, "b"))
	check(t, wishes(s).SetVersions(ctx, Principal{ID: 1, Owner: true}, film, []Version{{ID: AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
	for version, person := range map[string]bool{AutoSlot: false, "uhd": true} {
		k := must(s.Find(ctx, film, ScopeTitle, version))
		j := must(s.Jobs(ctx, k.ID))[0]
		if rank, _ := s.rankNow(t, j); (rank == 0) != person || j.Unattended(must(s.ListOnly(ctx, k.ID))) == person {
			t.Errorf("%s: rank %d, %+v", version, rank, j)
		}
	}
}

// What was found for a list of titles is somebody's once a person presses for the title, whether
// a person or a list wanted it before, and whether the job has begun with it or not.
func TestPressTakesAnOfferFromTheList(t *testing.T) {
	for _, by := range []Reason{byList, {Reason: ReasonOwner, Source: "2"}} {
		for _, press := range []string{"keep", "search"} {
			s, _, _ := newTestStore(t)
			ctx, film := t.Context(), core.MovieKey(3)
			k := must(s.add(ctx, Keep{TitleKey: film, Profile: "HD"}, by, "b"))
			j := must(s.Jobs(ctx, k.ID))[0]
			j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, testEpoch.Add(time.Hour)
			j = must(s.UpdateJob(ctx, j))
			if ok, err := s.offerFed(ctx, j, []Pick{{Version: 1, Source: "idx", Release: "r"}}, true); !ok || err != nil {
				t.Fatal(ok, err)
			}
			if j = must(s.Job(ctx, j.ID)); !j.triesListed() {
				t.Fatalf("%+v", j)
			}
			if press == "keep" {
				must(wishes(s).Keep(ctx, actor(1, "sources.manage"), film))
			} else {
				must(wishes(s).Act(ctx, Principal{ID: 1, Owner: true}, film, ActionSearch))
			}
			jobs := must(s.Jobs(ctx, k.ID))
			now := jobs[len(jobs)-1]
			if now.Unattended(must(s.ListOnly(ctx, k.ID))) || press == "keep" && (now.ID != j.ID || now.fedOffer() == nil) {
				t.Errorf("%s of what %s wanted: %+v", press, by.Reason, now)
			}
		}
	}
}

// Who presses Keep on a title that a list has in work makes its job their own, as if it was made
// now: whatever the list was, whatever the job waits for and whether they keep the title already.
// It keeps its place in line. A step that is at it ends without a word in it. What is a person's
// already stays as it is.
func TestKeepTakesTheJobFromTheList(t *testing.T) {
	person := Reason{Reason: ReasonOwner, Source: "1"}
	for _, tc := range []struct {
		name  string
		by    Reason
		batch string
		takes bool
	}{
		{"of a list", byList, "b", true},
		{"of a list of titles, the same person's", person, listBatch + "b", true},
		{"of a list of titles, another's", Reason{Reason: ReasonOwner, Source: "2"}, listBatch + "b", true},
		{"a person's", person, "b", false},
		{"another's", Reason{Reason: ReasonOwner, Source: "2"}, "b", false},
	} {
		for _, state := range []string{"queued", "looks tomorrow", "in line", "at work"} {
			t.Run(tc.name+", "+state, func(t *testing.T) {
				s, _, clock := newTestStore(t)
				ctx, film := t.Context(), core.MovieKey(3)
				k := must(s.add(ctx, Keep{TitleKey: film, Profile: "HD"}, tc.by, ""))
				var j Job
				if jobs := must(s.Jobs(ctx, k.ID)); len(jobs) == 0 {
					j = must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Batch: tc.batch}))
				} else {
					j = must(s.supersede(ctx, jobs[0], Job{Kind: JobRetry, Batch: tc.batch}))
				}
				tomorrow, since := clock.db.Add(24*time.Hour), clock.db.Add(-time.Hour)
				switch state {
				case "looks tomorrow":
					j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, tomorrow
				case "in line":
					j.Status, j.Outcome, j.WaitUntil, j.WaitingSince = JobParked, JobWaiting, tomorrow, since
					j.WaitProviderID, j.WaitAccountFP, j.WaitNeed = "p", "a", NeedAdd
				case "at work":
					j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "node", clock.db.Add(time.Hour)
				}
				if state != "queued" {
					j = must(s.UpdateJob(ctx, j))
				}
				clock.db = clock.db.Add(time.Minute)
				must(wishes(s).Keep(ctx, actor(1, "sources.manage"), film))
				now := must(s.Job(ctx, j.ID))
				rank, due := s.rankNow(t, now)
				if rank != 0 || now.Unattended(must(s.ListOnly(ctx, k.ID))) {
					t.Errorf("rank %d: %+v", rank, now)
				}
				if new := now.CreatedAt.Equal(clock.db) && now.Revision > j.Revision && now.Batch != j.Batch; new != tc.takes || now.Status == JobRunning != (state == "at work" && !tc.takes) {
					t.Errorf("made anew %t: %+v", new, now)
				}
				if waits := state == "in line" || state == "looks tomorrow" && !tc.takes || state == "at work" && !tc.takes; due == waits {
					t.Errorf("due %t: %+v", due, now)
				}
				if state == "in line" && (!now.InLine() || !now.WaitingSince.Equal(since)) {
					t.Errorf("not in its place: %+v", now)
				}
				if state != "at work" {
					return
				}
				_, err := s.Advance(ctx, j, "node", 0, func(_ *Store, j Job, _ time.Time, _ bool) (Job, error) {
					j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, tomorrow
					return j, nil
				})
				if errors.Is(err, ErrStale) != tc.takes {
					t.Errorf("the step ends with %v", err)
				}
			})
		}
	}
}

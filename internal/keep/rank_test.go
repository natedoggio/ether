package keep

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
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

	// Whatever it waits for, it can be something that there is for people: a part of an
	// indexer's day. What it waits for with an add of its own, or for its date, is not hurried.
	for i, tc := range []struct {
		name    string
		outcome JobOutcome
		reason  string
		due     bool
	}{
		{"its next try", JobWaiting, "", true},
		{"after all it had", JobExhausted, "", true},
		{"for its title to be out", JobUnreleased, "", false}, // that is so for everybody
		{"for its add", JobWaiting, ReasonAwaitingAdd, false},
	} {
		other := must(s.add(ctx, Keep{TitleKey: core.MovieKey(40 + int64(i)), Profile: "HD"}, byList, "b"))
		j := must(s.Jobs(ctx, other.ID))[0]
		j.Status, j.Outcome, j.Reason, j.WaitUntil, j.RetryAt = JobParked, tc.outcome, tc.reason, testEpoch.Add(time.Hour), testEpoch.Add(time.Hour)
		j = must(s.UpdateJob(ctx, j))
		must(svc.Keep(ctx, one, other.TitleKey))
		want(tc.name, j, 0, tc.due)
		if got := must(s.Job(ctx, j.ID)); got.WaitUntil.IsZero() != tc.due || got.Outcome != j.Outcome {
			t.Errorf("%s: %+v", tc.name, got)
		}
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
// rank it began with as long as its title is wanted by the same. What an import says is for the
// rank as what a list says, until somebody presses for the title; and one person alone does not
// put an import's own job before others.
func TestRankIsWhoWaits(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	of := s.WithTx(nil)
	of.db, of.ofImport = s.db, true
	one, two := Reason{Reason: ReasonOwner, Source: "1"}, Reason{Reason: ReasonRequest, Source: "2"}
	for i, tc := range []struct {
		name           string
		by             []Reason
		imports        int  // which of these an import wrote, 0 for none
		waits, import2 bool // somebody waits for the title, and for the import's own job for it
	}{
		{"a list", []Reason{byList}, 0, false, false},
		{"an import", []Reason{one}, 1, false, false},
		{"a person", []Reason{one}, 0, true, false},
		{"a list, then an import", []Reason{byList, one}, 2, false, false},
		{"an import, then a list", []Reason{one, byList}, 1, false, false},
		{"a list, then a person", []Reason{byList, one}, 0, true, false},
		{"an import, then a second person", []Reason{one, two}, 1, true, true},
		{"a second person, then an import", []Reason{two, one}, 2, true, true},
		{"two persons", []Reason{one, two}, 0, true, true},
		{"an import, then a press of the same person", []Reason{one, one}, 1, true, false},
		{"a person, then their import", []Reason{one, one}, 2, true, false},
	} {
		for _, scope := range []Scope{ScopeTitle, ScopeShow} {
			film := Keep{TitleKey: core.MovieKey(int64(i + 1)), Profile: "HD"}
			first := film
			if scope == ScopeShow {
				first = Keep{TitleKey: core.ShowKey(int64(i + 1)), Profile: "HD", Scope: ScopeShow}
				film.TitleKey = core.EpisodeKey(int64(i+1), 1, 1)
			}
			var k Keep
			for n, by := range tc.by {
				from := s
				if n+1 == tc.imports {
					from = of
				}
				got := must(from.add(ctx, first, by, ""))
				if k = got; scope == ScopeShow {
					k = must(s.add(ctx, film, showReason(got.ID), ""))
				}
			}
			must(s.db.ExecContext(ctx, `DELETE FROM keep_jobs WHERE keep_id=?`, k.ID))
			id := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Batch: "b"})).ID
			if lists := must(s.ListOnly(ctx, k.ID)); lists == tc.waits {
				t.Errorf("%s, %s: only lists want it %t", tc.name, scope, lists)
			}
			for _, kind := range []JobKind{JobAdd, JobRetry, JobUpgrade, JobPutBack, JobSeason} {
				for _, batch := range []string{"", "B", listBatch + "B", pressBatch + "B", importBatch + "B"} {
					must(s.db.ExecContext(ctx, `UPDATE keep_jobs SET kind=?,batch=? WHERE id=?`, kind, batch, id))
					var rank int
					check(t, s.db.QueryRowContext(ctx, `SELECT `+jobRankSQL+` FROM keep_jobs WHERE id=?`, id).Scan(&rank))
					job, waits := Job{KeepID: k.ID, Kind: kind, Batch: batch}, tc.waits
					if job.Imported() {
						waits = tc.import2
					}
					if nobody := job.behind(!waits); (rank == 1) != nobody {
						t.Errorf("%s, %s, %s of %q: rank %d, nobody waits %t", tc.name, scope, kind, batch, rank, nobody)
					}
					if nobody := must(s.Unattended(ctx, job)); nobody != job.Unattended(!waits) {
						t.Errorf("%s, %s, %s of %q: unattended %t", tc.name, scope, kind, batch, nobody)
					}
					// The rank follows every change of the reasons, by the statement that WalkDueJobs reads too.
					must(s.rerankKeep(ctx, k.ID, ScopeTitle))
					if stored, _ := s.rankNow(t, Job{ID: id}); stored != rank {
						t.Errorf("%s, %s, %s of %q: stored as %d, want %d", tc.name, scope, kind, batch, stored, rank)
					}
				}
			}
		}
	}
}

// An episode that was out when its show was imported is of the import, whenever the show brings it.
// One that comes out later is the person's, as with a show that they kept by hand. Imported once
// more, a show has what is out by then behind.
func TestRankOfAnEpisodeAfterItsImport(t *testing.T) {
	const day = 24 * time.Hour
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	one, other := Reason{Reason: ReasonOwner, Source: "1"}, Reason{Reason: ReasonOwner, Source: "2"}
	at := testEpoch.Truncate(day).Add(15 * time.Hour) // the show is kept in the afternoon
	today := at.Truncate(day)
	aired := func(airs time.Time) memberRow { return memberRow{airsAt: ms(airs), dated: true} }
	for i, tc := range []struct {
		name     string
		by       []Reason
		imported bool // an import wrote the last of these
		episode  memberRow
		brought  time.Duration // by its show, after that was kept
		again    *Reason       // who imports the show once more, thirty days after
		waits    bool
	}{
		{"out before", []Reason{one}, true, aired(today.Add(-day)), 0, nil, false},
		{"out before, and brought ten days later", []Reason{one}, true, aired(today.Add(-day)), 10 * day, nil, false},
		{"out on the day", []Reason{one}, true, aired(today), 0, nil, true},
		{"out after", []Reason{one}, true, aired(today.Add(day)), day, nil, true},
		{"without a date", []Reason{one}, true, memberRow{}, day, nil, false},
		{"without a date of its own, before one with a date", []Reason{one}, true, memberRow{airsAt: ms(today.Add(day))}, day, nil, false},
		{"without a date, of a show that ended", []Reason{one}, true, memberRow{airsAt: ms(today.Add(day)), dated: true, out: true}, day, nil, false},
		{"imported again, out in between", []Reason{one}, true, aired(today.Add(20 * day)), 20 * day, &one, false},
		{"imported again by another, out in between", []Reason{one}, true, aired(today.Add(20 * day)), 20 * day, &other, false},
		{"imported again, out after that", []Reason{one}, true, aired(today.Add(40 * day)), 40 * day, &one, true},
		{"of a list's show too, out before", []Reason{byList, one}, true, aired(today.Add(-day)), 0, nil, false},
		{"of a list's show too, out after", []Reason{byList, one}, true, aired(today.Add(day)), day, nil, true},
		{"of a list alone, out after", []Reason{byList}, false, aired(today.Add(day)), day, nil, false},
		{"kept by hand, out before", []Reason{one}, false, aired(today.Add(-day)), 0, nil, true},
		{"kept by hand, then imported", []Reason{one}, false, aired(today.Add(-day)), 0, &one, true},
	} {
		of := s.WithTx(nil)
		of.db, of.ofImport = s.db, true
		show := Keep{TitleKey: core.ShowKey(int64(i + 1)), Profile: "HD", Scope: ScopeShow}
		clock.t = at
		var kept Keep
		for n, by := range tc.by {
			from := s
			if tc.imported && n == len(tc.by)-1 {
				from = of
			}
			kept = must(from.add(ctx, show, by, ""))
		}
		key := core.EpisodeKey(int64(i+1), 1, 1)
		must(s.db.ExecContext(ctx, `INSERT INTO keep_members(show_id,title_key,season,episode,airs_at,dated,out) VALUES(?,?,1,1,?,?,?)`,
			kept.ID, key, tc.episode.airsAt, store.BoolInt(tc.episode.dated), store.BoolInt(tc.episode.out)))
		bring := func() Keep {
			clock.t = at.Add(tc.brought)
			return must(s.add(ctx, Keep{TitleKey: key, Profile: "HD"}, showReason(kept.ID), "b"))
		}
		var k Keep
		first := tc.brought < 30*day
		if first {
			k = bring()
		}
		if tc.again != nil {
			clock.t = at.Add(30 * day)
			must(of.add(ctx, show, *tc.again, ""))
		}
		if !first {
			k = bring()
		}
		must(s.db.ExecContext(ctx, `DELETE FROM keep_jobs WHERE keep_id=?`, k.ID))
		j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
		var rank int
		check(t, s.db.QueryRowContext(ctx, `SELECT `+jobRankSQL+` FROM keep_jobs WHERE id=?`, j.ID).Scan(&rank))
		lists, nobody := must(s.ListOnly(ctx, k.ID)), must(s.Unattended(ctx, j))
		if stored, _ := s.rankNow(t, j); (rank == 0) != tc.waits || stored != rank || lists == tc.waits || nobody == tc.waits {
			t.Errorf("%s: rank %d, stored %d, only lists %t, unattended %t", tc.name, rank, stored, lists, nobody)
		}
	}
}

// The pass writes the date of an episode down before it brings it, so that its first job has the
// right rank.
func TestShowBringsWhatCameOutAfterItsImport(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	next := core.ListedEpisode{Key: sxe(1, 3), Season: 1, Episode: 3, IDs: core.IDs{TMDB: 1003}, AirDate: w.clock.t.Truncate(24 * time.Hour).Add(48 * time.Hour)}
	w.list.Episodes = append(w.list.Episodes, next)
	w.list.Seasons[0].Count = 3
	w.exec(`UPDATE keep_reasons SET imported=? WHERE keep_id=?`, ms(w.clock.t), w.show.ID)
	w.pass(20)
	w.clock.t, w.clock.db = w.clock.t.Add(72*time.Hour), w.clock.db.Add(72*time.Hour)
	check(t, w.s.LookAt(t.Context(), w.show.TitleKey))
	w.pass(20)
	for e, lists := range map[int]bool{1: true, 2: true, 3: false} {
		if got := must(w.s.ListOnly(t.Context(), w.find(sxe(1, e)).ID)); got != lists {
			t.Errorf("episode %d: only lists want it %t", e, got)
		}
	}
}

// Before the step has run that marks an import's reasons there are none, and every statement
// about ranks is asked without the mark. The person's reasons are written as ever.
func TestRanksBeforeImportsAreMarked(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	must(db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='keep' AND version=?`, importedStep))
	must(db.ExecContext(ctx, `ALTER TABLE keep_reasons DROP COLUMN imported`))
	appliedSteps.Clear()
	defer appliedSteps.Clear()
	list := must(s.add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, byList, "b"))
	if j := must(s.Jobs(ctx, list.ID))[0]; !must(s.Unattended(ctx, j)) {
		t.Error("a list's title is somebody's")
	}
	must(wishes(s).Keep(ctx, keeper, list.TitleKey))
	must(wishes(s).Keep(ctx, keeper, list.TitleKey))
	if must(s.ListOnly(ctx, list.ID)) {
		t.Error("a person's title is nobody's")
	}
	must(s.listWork(ctx, false, testEpoch))
	must(s.allWork(ctx, true, testEpoch))
	for name, query := range map[string]string{"shows": keptShowRankSQL, "titles": titleRankSQL, "hints": hintRankSQL} {
		query, err := s.ranked(ctx, query+` IN (1)`)
		check(t, err)
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.importReady(ctx); !errors.Is(err, ErrPending) {
		t.Errorf("an import can begin: %v", err)
	}
}

// An import gives a list's title one more version, and the person's reason. Nobody waits for it all
// the same, neither for the version that was there nor for the new one, until the person presses.
func TestImportLeavesAListsTitleToTheList(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx, film := t.Context(), core.MovieKey(1)
	must(s.add(ctx, Keep{TitleKey: film, Profile: "HD"}, byList, "batch"))
	svc := wishes(s)
	svc.FurtherVersion = func(id string) (Version, bool) { return Version{ID: id, Profile: "4K"}, true }
	i := importsOf(s)
	i.Version = svc.FurtherVersion
	check(t, svc.BeginImport(ctx, keeper, "radarr", "v_1", []ImportItem{importFilm(1)}))
	turnImports(t, i)
	check(t, svc.ConfirmImport(ctx, keeper, "radarr", ImportConfirm{}))
	turnImports(t, i)
	ranks := func(what string, want int) {
		t.Helper()
		for _, slot := range []string{AutoSlot, "v_1"} {
			k := must(s.Find(ctx, film, ScopeTitle, slot))
			j := must(s.Jobs(ctx, k.ID))[0]
			if rank, _ := s.rankNow(t, j); rank != want || must(s.Unattended(ctx, j)) != (want == 1) {
				t.Errorf("%s, version %q: rank %d, unattended %t", what, slot, rank, must(s.Unattended(ctx, j)))
			}
		}
	}
	ranks("imported", 1)
	if got := len(must(s.Reasons(ctx, must(s.Find(ctx, film, ScopeTitle, AutoSlot)).ID))); got != 2 {
		t.Errorf("%d reasons, want the list's and the person's", got)
	}
	must(svc.Keep(ctx, keeper, film))
	ranks("pressed", 0)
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

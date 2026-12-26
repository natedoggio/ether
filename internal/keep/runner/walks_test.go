package runner

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

func search(t *testing.T, svc keep.Service, person keep.Principal, titles []keep.WalkTitle) {
	t.Helper()
	_, _, err := svc.SearchTitles(t.Context(), person, keep.SearchMany, titles)
	check(t, err)
}

// A list of titles is worked off without anybody's help: one title after the other, each
// marked as one of a list, and one for which there is no source to ask waits by itself until
// one can be. What the job of such a title does later, as one of Keep's own, is marked too.
func TestListIsWorkedOff(t *testing.T) {
	h := newHarness(t)
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	svc, person := keep.Service{Store: h.s, ProfileFor: profile, Enabled: func() bool { return true }}, keep.Principal{ID: 1, Owner: true}
	h.walks = func(leader *keep.Store) *keep.Walks {
		s := svc
		s.Store = leader
		return &keep.Walks{Service: s}
	}
	var titles []keep.WalkTitle
	for n := range int64(5) {
		k := must(svc.Keep(t.Context(), person, core.MovieKey(n+1)))
		titles = append(titles, keep.WalkTitle{Key: k.TitleKey})
	}
	var mu sync.Mutex
	var order []int64
	listed, silent := 0, false
	h.step = func(ctx context.Context, j keep.Job) Result {
		mu.Lock()
		defer mu.Unlock()
		n := j.TitleKey.TMDB()
		order = append(order, n)
		if j.OfList() {
			listed++
			if n == 2 && !silent {
				silent = true
				core.NoteSourceAnswer(ctx, core.SourceHeld, h.clock.now().Add(3*time.Hour), core.KeepCoverageIndexerShare)
				return Result{Verdict: NoRelease, Nobody: true, Source: h.clock.now().Add(3 * time.Hour), Holds: true}
			}
			if n == 5 {
				return Result{Verdict: Unreleased}
			}
			core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		}
		return Result{Verdict: NoRelease}
	}
	took := func() (int, []int64) {
		mu.Lock()
		defer mu.Unlock()
		l, o := listed, order
		listed, order = 0, nil
		return l, o
	}
	h.start()
	h.settle()
	if n, order := took(); n != 0 || len(order) != 5 {
		t.Fatalf("before the list: %d, %v", n, order)
	}
	search(t, svc, person, titles)
	s := h.settle()
	if n, order := took(); n != 5 || !slices.Equal(order, []int64{1, 2, 3, 4, 5}) {
		t.Errorf("until nobody could be asked: %d, %v", n, order)
	}
	if l := must(svc.Walks(t.Context(), person))[0]; l.Searched != 3 || l.Waits != 1 || l.Passed[keep.PassedUnwanted] != 1 {
		t.Errorf("then the list is %+v", l)
	}
	if !s.armed || s.wait != 3*time.Hour {
		t.Errorf("the list rests for %v (%v)", s.wait, s.armed)
	}
	// Pressed for once more, it does not wait.
	search(t, svc, person, titles[1:2])
	s = h.settle()
	if n, order := took(); n != 1 || !slices.Equal(order, []int64{2}) {
		t.Errorf("then: %d, %v", n, order)
	}
	h.elapse(s)
	h.settle()
	if n, order := took(); n != len(order) || n == 0 {
		t.Errorf("later, by themselves: %d are marked of %v", n, order)
	}
}

// While a list goes on, it alone is the clock of its titles: each is searched for once, and the
// day's share is for those that had no turn yet. So it takes the days that its preview names.
// When it has ended, its jobs look by themselves again.
func TestListIsTheClockOfItsTitles(t *testing.T) {
	const films, share, keeps = 100, 20, 25
	h := newHarness(t)
	svc, person := keep.Service{Store: h.s, Enabled: func() bool { return true }, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }}, keep.Principal{ID: 1, Owner: true}
	h.walks = func(leader *keep.Store) *keep.Walks {
		s := svc
		s.Store = leader
		return &keep.Walks{Service: s}
	}
	var titles []keep.WalkTitle
	for n := range int64(films) {
		titles = append(titles, keep.WalkTitle{Key: must(svc.Keep(t.Context(), person, core.MovieKey(n+1))).TitleKey})
	}
	var mu sync.Mutex
	var day time.Time
	used, vain, searches := 0, 0, map[int64]int{}
	h.step = func(ctx context.Context, j keep.Job) Result {
		mu.Lock()
		defer mu.Unlock()
		now, most := h.clock.now().UTC(), keeps
		if d := now.Truncate(24 * time.Hour); !d.Equal(day) {
			day, used = d, 0
		}
		list := j.OfList()
		if list {
			most = share
		}
		if used >= most {
			if list && len(searches) < films { // else the list has ended
				vain++
			}
			core.NoteSourceAnswer(ctx, core.SourceHeld, day.Add(24*time.Hour), core.KeepCoverageIndexerShare)
			return Result{Verdict: NoRelease, Nobody: true, Source: day.Add(24 * time.Hour)}
		}
		used++
		if h.clock.add(5 * time.Second); list {
			searches[j.TitleKey.TMDB()]++
		}
		core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		return Result{Verdict: NoRelease}
	}
	h.start()
	h.settle()
	h.clock.add(h.clock.now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(h.clock.now())) // a day begins
	began := h.clock.now()
	search(t, svc, person, titles)
	s := h.settle()
	for ; must(svc.Walks(t.Context(), person))[0].Ended.IsZero(); s = h.settle() {
		h.elapse(s)
	}
	took, jobs := h.clock.now().Sub(began), 0
	check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs`).Scan(&jobs))
	mu.Lock()
	twice := 0
	for _, n := range searches {
		if n > 1 {
			twice++
		}
	}
	if len(searches) != films || twice != 0 || vain != 80+60+40+20 || took < 4*24*time.Hour || took >= 5*24*time.Hour {
		t.Errorf("%d films in %v, %d of them more than once, %d turns in vain", len(searches), took, twice, vain)
	}
	if jobs != 2*films { // the one that each had, and the list's
		t.Errorf("%d jobs", jobs)
	}
	clear(searches)
	mu.Unlock()
	for range 200 {
		if h.clock.now().Sub(began) > took+2*24*time.Hour {
			break
		}
		h.elapse(s)
		s = h.settle()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(searches) == 0 {
		t.Error("none looks again after the end")
	}
}

// Every end of a step that asked nobody has a reason to pass its title over.
func TestWhyNobodyWasAsked(t *testing.T) {
	want := map[Verdict]keep.Passed{Retry: keep.PassedFailed, AccountUnreadable: keep.PassedFailed, Unreleased: keep.PassedUnwanted, NoRelease: keep.PassedUnwanted, Renumbered: keep.PassedUnknown}
	for v := range verdicts {
		if got := unasked(keep.Job{Kind: keep.JobRetry}, Result{Verdict: v}); got != cmp.Or(want[v], keep.PassedBusy) {
			t.Errorf("verdict %d: %q", v, got)
		}
	}
	for _, tc := range []struct {
		name  string
		kind  keep.JobKind
		need  string
		rests bool
		want  keep.Passed
	}{
		{"it stands in line", keep.JobRetry, keep.NeedAdd, true, keep.PassedLine},
		{"it has a release already", keep.JobRetry, keep.NeedAdd, false, keep.PassedBusy},
		{"an upgrade", keep.JobUpgrade, keep.NeedAdd, true, keep.PassedBusy},
		{"it was searched for in vain, and stands in none", keep.JobRetry, "", true, keep.PassedBusy},
	} {
		if got := unasked(keep.Job{Kind: tc.kind}, Result{Verdict: Retry, WaitAccountFP: "a", WaitNeed: tc.need, Rests: tc.rests}); got != tc.want {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}

// A title that was searched for in vain twice within the hour is left alone for the rest of it,
// also when a list has its turn: nobody presses for that one title (Vain).
func TestListLeavesWhatWasInVain(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	svc, person := keep.Service{Store: h.s, ProfileFor: profile, Enabled: func() bool { return true }}, keep.Principal{ID: 1, Owner: true}
	h.walks = func(leader *keep.Store) *keep.Walks {
		s := svc
		s.Store = leader
		return &keep.Walks{Service: s}
	}
	var mu sync.Mutex
	searches := map[int64]int{}
	h.step = func(ctx context.Context, j keep.Job) Result {
		mu.Lock()
		defer mu.Unlock()
		searches[j.ID]++
		core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		return Result{Round: &Round{}, WaitProviderID: "p", WaitAccountFP: "a", Err: &core.SourceCooldownError{Until: h.clock.now().Add(time.Minute), Cause: core.ErrDownloadLimit}}
	}
	job := func(key core.RatingKey) keep.Job {
		k := must(h.view.Find(ctx, key, keep.ScopeTitle, keep.AutoSlot))
		jobs := must(h.view.Jobs(ctx, k.ID))
		return slices.MaxFunc(jobs, func(a, b keep.Job) int { return cmp.Compare(a.ID, b.ID) })
	}
	n := func(j keep.Job) int {
		mu.Lock()
		defer mu.Unlock()
		return searches[j.ID]
	}
	key := must(svc.Keep(ctx, person, core.MovieKey(1))).TitleKey
	h.start()
	s := h.settle()
	// goes has all their turns that are due in the next 50 minutes.
	goes := func() {
		for end := h.clock.now().Add(50 * time.Minute); s.armed && h.clock.now().Add(s.wait).Before(end); s = h.settle() {
			h.elapse(s)
		}
	}
	first := job(key)
	if goes(); n(first) != 2 {
		t.Errorf("in most of an hour: %d searches", n(first))
	}
	search(t, svc, person, []keep.WalkTitle{{Key: key}})
	s = h.settle()
	listed := job(key)
	if listed.ID == first.ID || !listed.OfList() || n(listed) != 0 {
		t.Errorf("the turn of the list: job %d after %d, of a list %t, %d searches", listed.ID, first.ID, listed.OfList(), n(listed))
	}
	h.elapse(s) // the hour is over
	s = h.settle()
	if goes(); n(listed) != 2 || n(first) != 2 {
		t.Errorf("in the hour after it: %d searches, and %d of the job before", n(listed), n(first))
	}
}

// A season of a list is searched in the loop of the seasons, and the next title of the
// list follows when that has ended. Meanwhile the jobs go on.
func TestSeasonOfAListIsWorkedOff(t *testing.T) {
	h := newHarness(t)
	src := h.season(0)
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	svc, person := keep.Service{Store: h.s, ProfileFor: profile}, keep.Principal{ID: 1, Owner: true}
	h.walks = func(leader *keep.Store) *keep.Walks { return &keep.Walks{Service: src.service(leader)} }
	films := make(chan int64, 9)
	h.step = func(_ context.Context, j keep.Job) Result {
		films <- j.TitleKey.TMDB()
		return Result{Verdict: NoRelease}
	}
	film := func(want int64) {
		t.Helper()
		select {
		case n := <-films:
			if n != want {
				t.Errorf("film %d, want %d", n, want)
			}
		case <-time.After(hang):
			t.Fatalf("no job for film %d", want)
		}
	}
	listed := must(svc.Keep(t.Context(), person, core.MovieKey(901))).TitleKey
	h.start()
	film(901)
	<-src.begun // Keep's own search of the season
	for wait := src.sleeps(); wait != 3*24*time.Hour; wait = src.sleeps() {
	}
	src.hold = make(chan struct{})
	search(t, svc, person, []keep.WalkTitle{{Key: core.ShowKey(1), Season: 1}, {Key: listed}})
	select {
	case <-src.begun:
	case <-time.After(hang):
		t.Fatal("the season is not searched")
	}
	must(svc.Keep(t.Context(), person, core.MovieKey(902)))
	film(902)
	select {
	case n := <-films:
		t.Errorf("film %d has its turn while the season is searched", n)
	default:
	}
	close(src.hold)
	film(901)
	if n := src.searches.Load(); n != 2 {
		t.Errorf("%d searches", n)
	}
}

package runner

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A list with many films and shows is imported by the leader without a wake in
// between, in its order, and a film that a person presses meanwhile is searched
// for next. Then the loop sleeps until the list is read again.
func TestListsTurn(t *testing.T) {
	h := newHarness(t)
	l := h.library()
	const films = 100
	var in keep.ListReading
	in.Stamp = keep.ListStamp{"a": "1"}
	for n := int64(1); n <= films; n++ {
		in.Titles = append(in.Titles, core.MovieKey(n))
		if n%10 == 0 {
			l.episodes[core.ShowKey(n)] = []time.Time{longAgo}
			in.Titles = append(in.Titles, core.ShowKey(n))
		}
	}
	// Their seasons rest as soon as they were looked at.
	h.sources(0)
	h.noSource()
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	h.lists = func(s *keep.Store) *keep.Lists {
		return &keep.Lists{Store: s, Profile: profile, Known: h.shows.Known, Read: func(context.Context, string) (keep.ListReading, error) { return in, nil }}
	}
	svc := keep.Service{Store: h.s, ProfileFor: profile, ListNeeds: nothingMissing}
	person := keep.Principal{ID: 2, Role: admins.Role{Permissions: []string{"sources.manage"}}}
	var mu sync.Mutex
	var order []int64
	most := 0
	h.step = func(ctx context.Context, j keep.Job) Result {
		mu.Lock()
		order = append(order, j.TitleKey.TMDB())
		done := len(order)
		mu.Unlock()
		if done == 30 {
			must(svc.Keep(ctx, person, core.MovieKey(1000)))
		}
		var kept int
		check(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE status IN ('queued','running')`).Scan(&kept))
		most = max(most, kept)
		return Result{Verdict: NoRelease}
	}
	h.start()
	h.idle()
	l.old.Store(true) // an older server is there: nothing is begun
	must(svc.SwitchOnList(t.Context(), person, keep.ListChoice{Source: "a:1"}))
	if s := h.settle(); len(order) != 0 || !s.armed || s.wait > 10*time.Minute {
		t.Fatalf("%d searched for beside an older server, sleeps %+v", len(order), s)
	} else {
		l.old.Store(false)
		h.elapse(s)
	}
	s := h.settle()
	for h.keptOfScope("show") < films/10 || h.keptOfScope("title") < films+films/10+1 { // a turn for each time the seasons were looked at
		s = h.settle()
	}
	mu.Lock()
	defer mu.Unlock()
	want := make([]int64, 0, films+1)
	for n := int64(1); n <= films; n++ {
		if want = append(want, n); n == 30 {
			want = append(want, 1000)
		}
	}
	if !slices.Equal(order, want) {
		t.Errorf("searched for %v", order)
	}
	if most > 21 {
		t.Errorf("%d jobs at a time", most)
	}
	var shows, episodes int
	check(t, h.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM keep_titles WHERE scope='show'),(SELECT COUNT(*) FROM keep_reasons WHERE reason='monitor')`).Scan(&shows, &episodes))
	if shows != films/10 || episodes != films/10 {
		t.Errorf("%d shows with %d episodes", shows, episodes)
	}
	if !s.armed || s.wait != time.Hour {
		t.Errorf("sleeps %+v", s)
	}
}

// Lists have their turn however often somebody does something: one piece of it when
// a wake has come already, and more when none has.
func TestListsTurnBesideWakes(t *testing.T) {
	h := newHarness(t)
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	in := keep.ListReading{Titles: []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)}, Stamp: keep.ListStamp{"a": "1"}}
	svc := keep.Service{Store: h.s, ProfileFor: profile, ListNeeds: nothingMissing}
	must(svc.SwitchOnList(t.Context(), keep.Principal{ID: 1, Owner: true}, keep.ListChoice{Source: "a:1"}))
	w := worker{store: h.s, lists: &keep.Lists{Store: h.s, Profile: profile, Read: func(context.Context, string) (keep.ListReading, error) { return in, nil }}}
	woken := make(chan struct{})
	close(woken)
	for turn, want := range []int{1, 1} {
		if did, wait, err := w.listsTurn(t.Context(), woken, w.lists.Next); did != want || wait <= 0 || err != nil {
			t.Errorf("turn %d: %d pieces, again in %v, %v", turn, did, wait, err)
		}
	}
	if did, wait, err := w.listsTurn(t.Context(), make(chan struct{}), w.lists.Next); did != 2 || wait != time.Hour || err != nil {
		t.Errorf("without a wake: %d pieces, again in %v, %v", did, wait, err)
	}
}

// Nothing begins for a list that was switched off, although its jobs are due: the
// leader lets go of its titles first. What a person pressed is searched for.
func TestListsOffBeginNothing(t *testing.T) {
	h := newHarness(t)
	in := keep.ListReading{Stamp: keep.ListStamp{"a": "1"}}
	for n := int64(1); n <= 90; n++ { // more than one turn lets go of
		in.Titles = append(in.Titles, core.MovieKey(n))
	}
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	h.lists = func(s *keep.Store) *keep.Lists {
		return &keep.Lists{Store: s, Profile: profile, Read: func(context.Context, string) (keep.ListReading, error) { return in, nil }}
	}
	svc := keep.Service{Store: h.s, ProfileFor: profile, ListNeeds: nothingMissing}
	person := keep.Principal{ID: 2, Role: admins.Role{Permissions: []string{"sources.manage"}}}
	var mu sync.Mutex
	var order []int64
	h.step = func(ctx context.Context, j keep.Job) Result {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, j.TitleKey.TMDB())
		return Result{Verdict: NoRelease}
	}
	h.start()
	h.idle()
	l := must(svc.SwitchOnList(t.Context(), person, keep.ListChoice{Source: "a:1"}))
	h.settle()
	mu.Lock()
	if len(order) != 90 {
		t.Fatalf("%d were searched for at first", len(order))
	}
	order = nil
	mu.Unlock()
	must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=0,due_at=0`))
	check(t, svc.SwitchOffList(t.Context(), person, l.ID))
	must(svc.Keep(t.Context(), person, core.MovieKey(1000)))
	h.settle()
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(order, []int64{1000}) {
		t.Errorf("searched for %v", order)
	}
	var kept int
	check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_titles`).Scan(&kept))
	if kept != 1 {
		t.Errorf("%d titles are kept", kept)
	}
}

// keptOfScope is how many shows, or films and episodes, are kept.
func (h *harness) keptOfScope(scope string) (n int) {
	h.t.Helper()
	check(h.t, h.db.QueryRowContext(h.t.Context(), `SELECT COUNT(*) FROM keep_titles WHERE scope=?`, scope).Scan(&n))
	return n
}

// listOfShows has a list with so many shows, each with an episode that is out. calm
// waits, in a bubble, until both loops of the leader sleep and nobody wakes them.
func (h *harness) listOfShows(shows int64) (src *seasonSource, calm func() sleep) {
	l := h.library()
	src = h.sources(0)
	in := keep.ListReading{Stamp: keep.ListStamp{"a": "1"}}
	for n := int64(1); n <= shows; n++ {
		l.episodes[core.ShowKey(n)] = []time.Time{longAgo}
		in.Titles = append(in.Titles, core.ShowKey(n))
	}
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	h.lists = func(s *keep.Store) *keep.Lists {
		return &keep.Lists{Store: s, Profile: profile, Read: func(context.Context, string) (keep.ListReading, error) { return in, nil }}
	}
	must(keep.Service{Store: h.s, ProfileFor: profile, ListNeeds: nothingMissing}.SwitchOnList(h.t.Context(), keep.Principal{ID: 1, Owner: true}, keep.ListChoice{Source: "a:1"}))
	h.onRead = func(n int) {
		if n > 100000 { // of all that they ask
			h.t.Errorf("the loops do not sleep, after %d rounds", h.turns())
			h.cancel()
		}
	}
	return src, func() (s sleep) {
		h.t.Helper()
		synctest.Wait()
		for {
			select {
			case s = <-h.slept:
			case <-h.waits:
			case <-src.begun:
			default:
				return s
			}
		}
	}
}

// turns is how often the two loops went round.
func (h *harness) turns() (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, name := range h.reads {
		if name == "walk" || name == "seasons" {
			n++
		}
	}
	return n
}

// The loop of the seasons tells that of the lists that the seasons of the shows
// before were looked at, so the next shows come without a timer.
func TestListsGoOnAfterSeasons(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		_, calm := h.listOfShows(40)
		h.noSource() // the seasons rest once they are looked at
		h.start()
		calm()
		if n := h.keptOfScope("show"); n != 40 {
			t.Errorf("%d of 40 shows are kept", n)
		}
	})
}

// The two loops do not keep each other awake, neither with nothing to do nor with a
// list whose seasons wait in line for the turn of their source: in an hour the list is read
// once, and one season is searched if the source had one turn.
func TestListsAndSeasonsSleep(t *testing.T) {
	for _, c := range []struct {
		name  string
		shows int64
		line  bool
		most  int // rounds of both loops in an hour
	}{{"nothing to do", 3, false, 1}, {"seasons in line", 100, true, 9}} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t)
				h.due = make(chan time.Time)
				src, calm := h.listOfShows(c.shows)
				if src.paced = true; !c.line {
					h.noSource()
				}
				h.start()
				s := calm()
				for hour := range 6 {
					before, kept, searches := h.turns(), h.keptOfScope("show"), src.searches.Load()
					if !s.armed || s.wait <= 0 || s.wait > time.Hour {
						t.Fatalf("hour %d: sleeps %+v", hour, s)
					}
					h.elapse(s)
					if c.line {
						src.rested()
						h.due <- time.Time{}
					}
					s = calm()
					// New shows are taken in, looked at, and their seasons too.
					if n, anew := h.turns()-before, h.keptOfScope("show")-kept; n > c.most+4*anew {
						t.Errorf("hour %d: the loops went round %d times, with %d more shows", hour, n, anew)
					}
					if n := src.searches.Load() - searches; n > 1 || (n == 1) != c.line {
						t.Errorf("hour %d: %d searches", hour, n)
					}
				}
				if n := h.keptOfScope("show"); n < min(5, int(c.shows)) || n > 20 {
					t.Errorf("%d shows are kept", n)
				}
			})
		})
	}
}

// Seasons that cannot be looked at, beside an older server, hold the next shows back,
// but only until it is gone.
func TestListsAfterSeasonsStoodStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.due = make(chan time.Time)
		src, calm := h.listOfShows(40)
		h.noSource()
		src.known.Store(false)
		h.start()
		calm()
		if n := h.keptOfScope("show"); n == 0 || n > 20 {
			t.Fatalf("%d shows are kept meanwhile", n)
		}
		src.known.Store(true)
		h.due <- time.Time{}
		calm()
		if n := h.keptOfScope("show"); n != 40 {
			t.Errorf("%d of 40 shows are kept", n)
		}
	})
}

// A source of which somebody tells a change during each reading has its list read again
// and again. That is a piece of a turn as any other: a film that is pressed meanwhile
// is searched for, with a wake or, pressed on another server, without.
func TestListsReadAgainAndAgain(t *testing.T) {
	for _, wake := range []bool{true, false} {
		h := newHarness(t)
		profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
		person := keep.Principal{ID: 1, Owner: true}
		reads, searched := 0, make(chan int64, 9)
		h.lists = func(s *keep.Store) *keep.Lists {
			return &keep.Lists{Store: s, Profile: profile, Read: func(ctx context.Context, source string) (keep.ListReading, error) {
				if reads++; reads == 5 {
					s := h.other
					if wake {
						s = h.s
					}
					must(keep.Service{Store: s, ProfileFor: profile}.Keep(ctx, person, core.MovieKey(1000)))
				}
				if reads > 2000 {
					return keep.ListReading{}, errors.New("read too often")
				}
				return keep.ListReading{Titles: []core.RatingKey{core.MovieKey(1)}, Stamp: keep.ListStamp{"a": "1"}}, h.other.LookAtList(ctx, source)
			}}
		}
		h.step = func(_ context.Context, j keep.Job) Result {
			if n := j.TitleKey.TMDB(); n == 1000 {
				searched <- int64(reads)
			}
			return Result{Verdict: NoRelease}
		}
		must(keep.Service{Store: h.s, ProfileFor: profile, ListNeeds: nothingMissing}.SwitchOnList(t.Context(), person, keep.ListChoice{Source: "a:1"}))
		h.start()
		select {
		case after := <-searched:
			if after > 5+2*listsATurn {
				t.Errorf("wake %t: searched for after %d readings", wake, after)
			}
		case <-time.After(hang):
			t.Errorf("wake %t: never searched for", wake)
		}
		h.stop()
	}
}

func nothingMissing(context.Context) ([]keep.ListNeed, error) { return nil, nil }

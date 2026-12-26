package keep

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// testSource is a source as a search with few requests finds it: it can be asked from open
// on, and then again after every.
type testSource struct {
	id     string
	open   time.Time
	every  time.Duration
	silent bool // it gives no answer, and is left alone after each time
	near   bool // its turn is always half a minute away, for others take it
	kept   int  // how often it was told to keep its turn
	failed bool
}

// ask is the part of the source in a search at now.
func (s *testSource) ask(now time.Time) *core.SourceAnswers {
	ctx, part := core.WithSourceAnswers(context.Background())
	switch {
	case s.near:
		core.NoteSourceAnswer(ctx, core.SourceHeld, now.Add(30*time.Second))
	case now.Before(s.open) && s.failed:
		core.NoteSourceAnswer(ctx, core.SourceHeld, time.Time{})
	case now.Before(s.open):
		core.NoteSourceAnswer(ctx, core.SourceHeld, s.open)
	case s.silent:
		core.NoteSourceAnswer(ctx, core.SourceFailed, time.Time{})
		s.open, s.failed = now.Add(s.every), true
	default:
		core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		s.open = now.Add(s.every)
	}
	return part
}

// goes has the loop go on for a while, woken only when it says so.
func (h *household) goes(d time.Duration) {
	h.t.Helper()
	for end := h.clock.db.Add(d); ; {
		at := end
		if wait := h.work(); wait > 0 && h.clock.db.Add(wait).Before(at) {
			at = h.clock.db.Add(wait)
		}
		h.clock.db, h.clock.t = at, at
		if at.Equal(end) {
			return
		}
	}
}

// A search that can ask nobody is not begun, however many seasons are in line, and one that
// found nothing without a source that is only held back is none: the season is due again when
// that source is open, and only then. One that failed holds nothing up and counts as ever.
func TestSeasonsWaitForASource(t *testing.T) {
	type in struct{ begun, counted, tried int }
	for _, tc := range []struct {
		name        string
		source      func(now time.Time) testSource
		one, many   in // in an hour less a second, with one season and with 200
		oneB, manyB in // beside a source that is always free
	}{
		{"free", func(time.Time) testSource { return testSource{} },
			in{1, 1, 0}, in{200, 200, 0}, in{1, 1, 0}, in{200, 200, 0}},
		{"paced, a turn every 90 seconds", func(time.Time) testSource { return testSource{every: 90 * time.Second} },
			in{1, 1, 0}, in{40, 40, 0}, in{1, 1, 0}, in{200 + 39, 40, 0}},
		{"paced, its turn is near", func(now time.Time) testSource { return testSource{open: now.Add(30 * time.Second)} },
			in{1, 1, 0}, in{200, 200, 0}, in{1, 1, 0}, in{200, 200, 0}},
		{"its share of the day is spent", func(now time.Time) testSource { return testSource{open: now.Add(5 * time.Hour)} },
			in{}, in{}, in{1, 0, 0}, in{200, 0, 0}},
		{"it asked for a pause", func(now time.Time) testSource { return testSource{open: now.Add(30 * time.Minute)} },
			in{1, 1, 0}, in{200, 200, 0}, in{2, 1, 0}, in{400, 200, 0}},
		{"silent", func(time.Time) testSource { return testSource{silent: true, every: 2 * time.Minute} },
			in{1, 0, 1}, in{30, 0, 30}, in{1, 0, 1}, in{200, 0, 200}},
	} {
		for _, run := range []struct {
			seasons int
			beside  bool
			want    in
		}{{1, false, tc.one}, {200, false, tc.many}, {1, true, tc.oneB}, {200, true, tc.manyB}} {
			t.Run(fmt.Sprintf("%s, %d, %v", tc.name, run.seasons, run.beside), func(t *testing.T) {
				h := newHousehold(t)
				h.offers = func(core.ListedEpisode) string { return "" }
				s := tc.source(h.clock.db)
				s.id = "a"
				if h.world = []*testSource{&s}; run.beside {
					h.world = append(h.world, &testSource{id: "b"})
				}
				for n := range int64(run.seasons) {
					h.keep(n+1, 1)
				}
				h.goes(time.Hour - time.Second)
				var got in
				var said, unasked int
				check(t, h.db.QueryRow(`SELECT COALESCE(SUM(searches),0),COALESCE(SUM(tries),0) FROM keep_season_candidates`).Scan(&got.counted, &got.tried))
				check(t, h.db.QueryRow(`SELECT COUNT(*),COUNT(CASE WHEN result='unasked' THEN 1 END) FROM keep_history WHERE event=?`, EventSeasonSearched).Scan(&said, &unasked))
				if got.begun = len(h.searches); got != run.want || said != got.begun || unasked != 0 {
					t.Errorf("%+v, want %+v; %d rows of history, %d of them asked nobody", got, run.want, said, unasked)
				}
			})
		}
	}
}

// A source whose turn is always near, for others take each one, is waited for a minute in all.
// Then the seasons begin with the source that can be asked.
func TestSeasonsGoOnWithoutANearSource(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "" }
	h.world = []*testSource{{id: "a", near: true}, {id: "b"}}
	for n := range int64(10) {
		h.keep(n+1, 1)
	}
	h.goes(seasonNear - time.Second)
	if len(h.searches) != 0 {
		t.Errorf("%d seasons did not wait", len(h.searches))
	}
	h.goes(11 * time.Minute)
	if len(h.searches) != 10 {
		t.Errorf("%d of 10 seasons were searched for", len(h.searches))
	}
}

// Only a source that a season waits for keeps its turn for it.
func TestOnlyTheSourceWaitedForKeepsItsTurn(t *testing.T) {
	now := testEpoch
	in := func(d time.Duration) time.Time { return now.Add(d) }
	for _, tc := range []struct {
		name    string
		without []string
		a, b    testSource
		want    [2]bool
	}{
		{"both can be asked", nil, testSource{}, testSource{}, [2]bool{}},
		{"one is near", nil, testSource{open: in(30 * time.Second)}, testSource{}, [2]bool{true, false}},
		{"one is far", nil, testSource{open: in(5 * time.Minute)}, testSource{}, [2]bool{}},
		{"none can be asked", nil, testSource{open: in(5 * time.Minute)}, testSource{open: in(time.Hour)}, [2]bool{true, false}},
		{"the last search went without the other", []string{"b"}, testSource{open: in(30 * time.Second)}, testSource{open: in(6 * time.Hour)}, [2]bool{false, true}},
		{"it failed", nil, testSource{open: in(30 * time.Second), failed: true}, testSource{open: in(time.Minute)}, [2]bool{false, true}},
	} {
		h := newHousehold(t)
		h.clock.db, h.clock.t = now, now
		tc.a.id, tc.b.id = "a", "b"
		h.world = []*testSource{&tc.a, &tc.b}
		h.seasons.canAsk(t.Context(), seasonAsk{versions: []core.KeepAsker{{Profile: "HD"}}, without: tc.without, of: []string{"a", "b"}}, now)
		if got := [2]bool{tc.a.kept > 0, tc.b.kept > 0}; got != tc.want {
			t.Errorf("%s: kept %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A season that waits for a source that was held back does not hold up an episode of it
// that came out since: the other sources were never asked for that one.
func TestSeasonsWaitNotForANewEpisode(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "" }
	h.world = []*testSource{{id: "a", open: h.clock.db.Add(20 * 24 * time.Hour)}, {id: "b"}}
	k := h.keep(1, 2)
	h.days(3, k)
	if len(h.searches) != 1 {
		t.Fatal(h.searches)
	}
	h.airs(1, 1, 3, h.clock.db)
	h.pass(k)
	h.days(3, k)
	if len(h.searches) != 2 {
		t.Fatal(h.searches)
	}
	// Which source it waits for is known to one term of the leader alone.
	h.term()
	h.goes(14*24*time.Hour + time.Hour) // the source is open by then
	if len(h.searches) != 4 {
		t.Fatal(h.searches)
	}
}

// What a season went without counts only while the sources that it is to be asked at are the
// ones of that search, and its episodes and profiles too: nobody has to tell the loop.
func TestSeasonsWaitForTheSourcesOfTheirSearch(t *testing.T) {
	for _, tc := range []struct {
		name string
		then func(h *household)
		more int // searches in the day after it
	}{
		{"nothing", func(*household) {}, 0},
		{"told of a change, and there is none", func(h *household) { h.gains() }, 0},
		{"a new source", func(h *household) { h.world = append(h.world, &testSource{id: "c"}); h.gains() }, 1},
		{"the free one is off and on again", func(h *household) {
			was := h.world
			h.world = was[:1]
			h.work()
			h.world = was
			h.gains()
		}, 0},
		{"the one it waits for is off", func(h *household) { h.world = h.world[1:]; h.gains() }, 1},
		{"a second version, whose source is another one", func(h *household) {
			h.world = append(h.world, &testSource{id: "c"})
			k := must(h.s.Find(h.t.Context(), core.ShowKey(1), ScopeShow, AutoSlot))
			h.versions(k, Version{AutoSlot, "tv"}, Version{"uhd", "4K"})
			h.pass(k)
		}, 1},
		{"another profile of the same sources", func(h *household) {
			check(h.t, h.s.MoveProfiles(h.t.Context(), []ProfileMove{{From: "tv", To: "other"}}))
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			h.offers = func(core.ListedEpisode) string { return "" }
			h.world = []*testSource{{id: "a", open: h.clock.db.Add(20 * 24 * time.Hour)}, {id: "b"}}
			k := h.keep(1, 2)
			h.days(2, k)
			if len(h.searches) != 1 {
				t.Fatal(h.searches)
			}
			tc.then(h)
			if h.goes(23 * time.Hour); len(h.searches) != 1+tc.more {
				t.Errorf("%d more searches, want %d", len(h.searches)-1, tc.more)
			}
		})
	}
}

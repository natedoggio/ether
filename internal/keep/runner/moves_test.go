package runner

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// catalogued is what the runner's catalogue has: the episodes of whole shows.
func (h *harness) catalogued() func(show int64, ids ...int64) {
	shows := map[core.RatingKey]map[core.RatingKey]keep.Story{}
	h.titles = &keep.Catalogue{
		Stories: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]keep.CatalogueStory, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			out := map[core.RatingKey]keep.CatalogueStory{}
			for show, episodes := range shows {
				for _, key := range keys {
					if s, ok := episodes[key]; ok {
						out[key] = keep.CatalogueStory{Show: show, Story: s}
					}
				}
			}
			return out, nil
		},
		Show: func(_ context.Context, show core.RatingKey) (keep.Layout, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return keep.Layout{By: core.MetadataTMDB, Episodes: shows[show], Whole: map[int]bool{1: true}, All: true, Keyed: true}, nil
		},
	}
	return func(show int64, ids ...int64) {
		episodes := map[core.RatingKey]keep.Story{}
		for i, id := range ids {
			episodes[core.EpisodeKey(show, 1, i+1)] = keep.Story{By: core.MetadataTMDB, ID: id, Season: 1, Episode: i + 1}
		}
		h.mu.Lock()
		shows[core.ShowKey(show)] = episodes
		h.mu.Unlock()
	}
}

func (h *harness) episode(n int, story string) keep.Keep {
	h.t.Helper()
	ctx := h.t.Context()
	k := must(h.view.Add(ctx, keep.Keep{TitleKey: core.EpisodeKey(1, 1, n)}, reason))
	must(h.db.ExecContext(ctx, `UPDATE keep_bindings SET story=? WHERE keep_id=?`, story, k.ID))
	return k
}

func (h *harness) keyOf(k keep.Keep) core.RatingKey {
	return must(h.view.Get(h.t.Context(), k.ID)).TitleKey
}

// On a quiet server nobody wakes the runner: its own timer has it compare
// what is kept with the catalogue ten minutes into a term, look a second time
// an hour later, and then once a day.
func TestQuietServerComparesWhatIsKept(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	set := h.catalogued()
	set(1, 5, 6)
	moves, goes := h.episode(1, "tmdb:5"), h.episode(2, "tmdb:6")
	must(h.db.ExecContext(ctx, `INSERT INTO keep_holds(id,protocol,content_key,created_at) VALUES(1,'torrent','h',1)`))
	must(h.db.ExecContext(ctx, `UPDATE keep_bindings SET hold_id=1 WHERE keep_id=?`, goes.ID))
	marked := func() (yes bool) {
		check(t, h.db.QueryRowContext(ctx, `SELECT COALESCE(renumbered_at,0)>0 FROM keep_bindings WHERE keep_id=?`, goes.ID).Scan(&yes))
		return yes
	}
	h.start()
	s := h.settle()
	next := func(want time.Duration) {
		t.Helper()
		if !s.armed || s.wait < want || s.wait > want+2*time.Second {
			t.Fatalf("sleeps for %s, armed %v, want %s", s.wait, s.armed, want)
		}
		h.elapse(s)
		s = h.settle()
	}
	next(storyFirst)
	set(1, 77, 5) // one in front, and the second is nowhere
	next(storyEvery)
	if h.keyOf(moves) != core.EpisodeKey(1, 1, 1) || marked() {
		t.Error("something happened at the first look")
	}
	next(keep.SecondLook)
	if !marked() {
		t.Error("the second look did not mark it")
	}
	must(h.db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=?`, goes.ID))
	next(storyEvery)
	if h.keyOf(moves) != core.EpisodeKey(1, 1, 2) {
		t.Errorf("at %d with the place free", h.keyOf(moves))
	}
	if !s.armed || s.wait != storyEvery {
		t.Errorf("sleeps for %s then", s.wait)
	}
}

// A job that finds another episode at its title's key waits, says why, and
// has what is kept compared at once: the title goes to its episode, and the
// job runs for it there.
func TestJobAtAnotherEpisodesKey(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	set := h.catalogued()
	set(1, 99, 5)
	k := h.episode(1, "tmdb:5")
	j := must(h.view.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
	h.step = func(_ context.Context, j keep.Job) Result {
		if j.TitleKey == core.EpisodeKey(1, 1, 1) {
			return Result{Verdict: Renumbered}
		}
		return Result{Verdict: NoRelease}
	}
	h.start()
	h.settle()
	if got := must(h.view.Job(ctx, j.ID)); h.keyOf(k) != core.EpisodeKey(1, 1, 2) || got.Outcome != keep.JobNoRelease || h.visited(j.ID) != 2 {
		t.Errorf("at %d after %d runs: %+v", h.keyOf(k), h.visited(j.ID), got)
	}

	// Its episode is nowhere: a wait that a server from before keep/30 can take over too (it knows no
	// reason of its own for it), no loop, and a second
	// look an hour after the first.
	set(1, 99)
	must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET status='queued',due_at=0,retry_at=0,wait_until=0`))
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: Renumbered} }
	check(t, h.c.Publish(ctx, Topic, nil))
	s := h.settle()
	got := must(h.view.Job(ctx, j.ID))
	if got.Reason != "" || got.Outcome != keep.JobWaiting || got.Status != keep.JobParked || !got.WaitUntil.Equal(h.now().Add(6*time.Hour)) || h.visited(j.ID) != 3 {
		t.Errorf("after %d runs: %+v", h.visited(j.ID), got)
	}
	if s.wait != storyFirst { // the first walk of the term
		t.Errorf("sleeps for %s", s.wait)
	}
	h.elapse(s)
	if s = h.settle(); s.wait != keep.SecondLook-storyFirst+time.Second || h.visited(j.ID) != 3 {
		t.Errorf("sleeps for %s after %d runs", s.wait, h.visited(j.ID))
	}
}

// A request that found another episode at a kept title's key has only that
// show compared, at once and on the node that leads; an ordinary wake compares
// nothing. Past a bound of such requests everything is compared.
func TestCompareOneShow(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	set := h.catalogued()
	set(1, 5)
	k := h.episode(1, "tmdb:5")
	h.start()
	h.settle()
	set(1, 99, 5)
	check(t, h.c.Publish(ctx, Topic, nil))
	h.settle()
	if at := h.keyOf(k); at != core.EpisodeKey(1, 1, 1) {
		t.Errorf("an ordinary wake moved it to %d", at)
	}
	Compare(ctx, h.c, core.EpisodeKey(1, 1, 1))
	h.settle()
	if at := h.keyOf(k); at != core.EpisodeKey(1, 1, 2) {
		t.Errorf("at %d", at)
	}
	var l looks
	for n := range 2 * maxLooks {
		l.add(core.EpisodeKey(1, 1, 1+n))
		l.add(core.EpisodeKey(1, 1, 1))
	}
	if keys, all := l.take(); !all || len(keys) != maxLooks+1 {
		t.Errorf("%d keys, all %v", len(keys), all)
	}
	if keys, all := l.take(); all || len(keys) != 0 {
		t.Errorf("%d keys are left", len(keys))
	}
}

// While one show wants another look, an order that is not all there is not loaded again and
// again for what is marked in it: once a day, and each time for what is still open.
func TestOrderIsLoadedOnceADayForAMarkedOne(t *testing.T) {
	for _, marked := range []bool{true, false} {
		h := newHarness(t)
		ctx := t.Context()
		h.catalogued()(2, 77)
		loads, show := 0, h.titles.Show
		h.titles.Show = func(ctx context.Context, key core.RatingKey) (keep.Layout, error) {
			l, err := show(ctx, key)
			if key == core.ShowKey(1) {
				l = keep.Layout{By: core.MetadataTVDB, Episodes: map[core.RatingKey]keep.Story{core.EpisodeKey(1, 1, 1): {By: core.MetadataTVDB, ID: 9}}}
			}
			return l, err
		}
		h.titles.Load = func(core.RatingKey) { loads++ }
		k := h.episode(1, "tmdb:5")
		if marked {
			must(h.db.ExecContext(ctx, `UPDATE keep_bindings SET renumbered_at=1,renumbered_revision=revision WHERE keep_id=?`, k.ID))
		}
		other := must(h.view.Add(ctx, keep.Keep{TitleKey: core.EpisodeKey(2, 1, 1)}, reason)) // it is nowhere: a second look
		must(h.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:6' WHERE keep_id=?`, other.ID))
		h.start()
		s := h.settle()
		var got []int
		for range 3 {
			h.elapse(s)
			s = h.settle()
			got = append(got, loads)
		}
		if want := []int{1, 1, 2}; marked != slices.Equal(got, want) {
			t.Errorf("marked %t: loaded %v", marked, got)
		}
		h.stop()
	}
}

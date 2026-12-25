package runner

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// seasonSource answers the season searches of a harness with releases of an
// episode, best first. It waits on hold, if that is set.
type seasonSource struct {
	*harness
	searches atomic.Int32
	releases int
	begun    chan struct{}
	hold     chan struct{}
	known    atomic.Bool
}

func (h *harness) season(releases int) *seasonSource {
	h.t.Helper()
	l, src := h.library(), h.sources(releases)
	show := h.show(l, 1, longAgo)
	must(h.db.ExecContext(h.t.Context(), `UPDATE keep_titles SET monitor='{"seasons":"all"}',look_at=0 WHERE id=?`, show.ID))
	return src
}

// noSource has no profile have a source to ask.
func (h *harness) noSource() {
	h.seasons.sources = map[string][]string{}
	h.s.SetSeasonSources(func(string) (bool, bool) { return false, true })
}

// sources is season without a show.
func (h *harness) sources(releases int) *seasonSource {
	h.t.Helper()
	src := &seasonSource{harness: h, releases: releases, begun: make(chan struct{}, 9)}
	src.known.Store(true)
	must(h.db.ExecContext(h.t.Context(), `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	h.waits = make(chan time.Duration, 256)
	h.seasons = &Seasons{Term: func(leader *keep.Store) *keep.Seasons {
		svc := keep.Service{Store: leader, Season: func(t *core.Title) (int, bool) { return t.Season, true }, ReviewSeason: src.review,
			CatalogTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: key, Type: core.TypeEpisode, Season: key.Season(), Episode: key.Episode(), Released: longAgo}, nil
			}}
		return &keep.Seasons{Store: leader, Search: svc.SearchSeasonAuto, AddsOn: func() bool { return true },
			Known:      func(context.Context) (bool, error) { return src.known.Load(), nil },
			Searchable: func(context.Context, core.RatingKey) (bool, error) { return true, nil }}
	}}
	return src
}

func (s *seasonSource) review(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
	s.searches.Add(1)
	s.begun <- struct{}{}
	if s.hold != nil {
		select {
		case <-s.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
	for range of {
		r := core.KeepReview{Ranked: true}
		for i := range s.releases {
			r.Eligible, r.Steps = append(r.Eligible, core.Release{ID: fmt.Sprint("r", i), Name: "Show.S01E01", IndexerID: "ix", Protocol: core.ProtocolTorrent, InfoHash: fmt.Sprintf("%040x", i+1), Size: 9}), append(r.Steps, 1)
		}
		if err := use(core.KeepSeasonReview{KeepReview: r}); err != nil {
			return err
		}
	}
	return nil
}

func (s *seasonSource) sleeps() time.Duration {
	s.t.Helper()
	select {
	case d := <-s.waits:
		return d
	case <-time.After(hang):
		s.t.Fatal("the seasons do not sleep")
		return 0
	}
}

// A search is made, each release gets its job, and its end brings the next one
// at once. Then the season sleeps until its next search.
func TestSeasonGoesOnWhenALeadEnds(t *testing.T) {
	h := newHarness(t)
	src := h.season(3)
	var leads atomic.Int32
	h.step = func(_ context.Context, j keep.Job) Result {
		if j.Kind != keep.JobSeason {
			t.Errorf("job %+v", j)
		}
		leads.Add(1)
		p, _ := keep.ParsePick(j.ResumeRelease)
		return Result{Verdict: NoRelease, Attempts: []keep.Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: "refused"}}}
	}
	h.start()
	for wait := src.sleeps(); leads.Load() < 3 || wait != 3*24*time.Hour; wait = src.sleeps() {
	}
	if leads.Load() != 3 || src.searches.Load() != 1 {
		t.Errorf("%d leads, %d searches", leads.Load(), src.searches.Load())
	}
}

// A film that is pressed while a season is searched has its job run meanwhile,
// and a term that ends does not wait for the search.
func TestPressBesideSeasonSearch(t *testing.T) {
	h := newHarness(t)
	src := h.season(0)
	src.hold = make(chan struct{})
	ran := make(chan int64, 9)
	h.step = func(_ context.Context, j keep.Job) Result {
		ran <- j.TitleKey.TMDB()
		return Result{Verdict: Matched}
	}
	h.start()
	select {
	case <-src.begun:
	case <-time.After(hang):
		t.Fatal("no search")
	}
	h.job(7, keep.Job{})
	select {
	case n := <-ran:
		if n != 7 {
			t.Errorf("film %d", n)
		}
	case <-time.After(hang):
		t.Fatal("the film waits for the search")
	}
	h.stop()
}

// seasonsOff switches Keep off. What it returns waits until the loop of the seasons
// has found it off once more, and so does nothing until the next wake.
func (h *harness) seasonsOff() func() {
	h.off.Store(true)
	found := make(chan struct{}, 256)
	h.onRead = func(n int) {
		h.mu.Lock()
		name := h.reads[n-1]
		h.mu.Unlock()
		if name == "seasons-off" {
			found <- struct{}{}
		}
	}
	return func() {
		h.t.Helper()
		select {
		case <-found:
		case <-time.After(hang):
			h.t.Fatal("the loop of the seasons did not find Keep off")
		}
	}
}

// With Keep off no season is searched. Switching it on wakes the loop.
func TestSeasonsOff(t *testing.T) {
	h := newHarness(t)
	src := h.season(0)
	off := h.seasonsOff()
	h.start()
	off()
	h.s.Changed(t.Context()) // a wake is not enough
	off()
	if n := src.searches.Load(); n != 0 {
		t.Fatalf("%d searches", n)
	}
	h.off.Store(false)
	h.s.Changed(t.Context())
	select {
	case <-src.begun:
	case <-time.After(hang):
		t.Fatal("no search")
	}
}

// While an older server is there the seasons only ask for it again, every five
// minutes.
func TestSeasonsWaitForOlderServer(t *testing.T) {
	h := newHarness(t)
	src := h.season(1)
	src.known.Store(false)
	h.start()
	if d := src.sleeps(); d != 5*time.Minute {
		t.Errorf("sleeps %s", d)
	}
	if src.searches.Load() != 0 {
		t.Error("searched")
	}
}

// Only a source that a profile could not use before is told of, and none is at the start. A
// profile with another name can use what one could before, and one with fewer has none that
// is new.
func TestSourcesChanged(t *testing.T) {
	h := newHarness(t)
	woken := 0
	defer h.s.OnChange(func(context.Context) { woken++ })()
	r := Runner{Store: h.s, Seasons: &Seasons{}}
	type of = map[string][]string
	for i, step := range []struct {
		on         of
		added, any bool
	}{
		{of{"HD": {"a"}}, false, true},
		{of{"HD": {"a", "b"}}, true, true},
		{of{"HD": {"b"}}, false, true},
		{of{"HD": nil}, false, false},
		{of{"HD": {"b"}}, true, true},
		{of{"HD": {"b"}, "4K": nil}, false, true},
		{of{"HD": {"b"}, "4K": {"b"}}, true, true}, // though HD had it
		{of{"HD": {"b"}, "UHD": {"b"}}, false, true},
		{of{"HD": {"b"}}, false, true},
		{of{"HD": {"b"}, "4K": {"b"}}, false, true}, // no title had it yet
		{of{"HD": {"b"}, "UHD": {"b", "c"}}, true, true},
	} {
		before := woken
		r.SourcesChanged(t.Context(), step.on)
		if got := r.Seasons.source.Swap(false); got != step.added || (woken > before) != step.added {
			t.Errorf("%d: added %t, woken %d", i, got, woken-before)
		}
		if got := r.Seasons.anySource(); got != step.any {
			t.Errorf("%d: any %t", i, got)
		}
	}
}

// What the catalogue knows of the shows is brought up to date when no season has
// anything to do. A show that changes during a search is seen to after it, once
// the pause since the last one is over. With Keep off nobody is asked.
func TestShowUpdatesBesideSeasons(t *testing.T) {
	h := newHarness(t)
	src := h.season(0)
	src.hold = make(chan struct{})
	asked := make(chan int64, 9)
	h.seasons.Updates = func(leader *keep.Store) *keep.ShowUpdates {
		return &keep.ShowUpdates{Store: leader,
			Episodes: func(_ context.Context, show core.RatingKey) (core.EpisodeList, error) {
				return core.EpisodeList{Show: show}, nil
			},
			Refresh: func(_ context.Context, show core.RatingKey) (time.Time, error) {
				asked <- show.TMDB()
				return time.Time{}, nil
			}}
	}
	off := h.seasonsOff()
	h.start()
	off()
	h.s.Changed(t.Context())
	off()
	if len(asked) != 0 {
		t.Fatal("asked with Keep off")
	}
	h.off.Store(false)
	h.s.Changed(t.Context())
	select {
	case n := <-asked:
		if n != 1 {
			t.Errorf("show %d", n)
		}
	case <-time.After(hang):
		t.Fatal("no refresh")
	}
	select {
	case <-src.begun:
	case <-time.After(hang):
		t.Fatal("no search")
	}
	must(0, h.s.LookAt(t.Context(), core.ShowKey(1)))
	close(src.hold)
	for src.sleeps() != 5*time.Second {
	}
	if len(asked) != 0 {
		t.Error("asked again")
	}
}

// The word that feeds brought rows wakes the seasons of the leader alone, and a
// term that begins asks by itself.
func TestFeedsWakeTheSeasons(t *testing.T) {
	h := newHarness(t)
	h.season(0)
	asked := make(chan core.FeedMark, 9)
	term := h.seasons.Term
	h.seasons.Term = func(leader *keep.Store) *keep.Seasons {
		s := term(leader)
		feeds := &keep.Feeds{
			Titles: func(context.Context, []core.RatingKey) ([]core.Title, error) { return nil, nil },
			Title:  func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrNotFound },
			Since: func(_ context.Context, after core.FeedMark, _ int) ([]core.FeedNews, error) {
				asked <- after
				return nil, nil
			}}
		s.Feeds = func() *keep.Feeds { return feeds }
		return s
	}
	hears := func(what string) {
		t.Helper()
		select {
		case <-asked:
		case <-time.After(hang):
			t.Fatalf("%s: nobody asks for the rows", what)
		}
	}
	h.start()
	hears("a new term")
	check(t, h.c.Publish(t.Context(), FeedTopic, nil))
	hears("after a page")
	h.s.Changed(t.Context())
	h.settle()
	select {
	case <-asked:
		t.Error("asked again without a page")
	default:
	}
}

// Seasons rest for want of a source, and their profile is removed: the leader goes on with
// them for the other profile at once, though nothing else happens.
func TestSeasonGoesOnWithAnotherProfile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		src := h.season(0)
		must(h.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='Old'`))
		h.s.SetSeasonSources(func(profile string) (bool, bool) { return profile != "Old", true })
		h.start()
		synctest.Wait() // until everybody sleeps
		var waits string
		if err := h.db.QueryRowContext(t.Context(), `SELECT waits FROM keep_seasons`).Scan(&waits); err != nil || waits != keep.SeasonWaitsNoSource || src.searches.Load() != 0 {
			t.Fatalf("waits for %q after %d searches, %v", waits, src.searches.Load(), err)
		}
		if err := h.s.MoveProfiles(t.Context(), []keep.ProfileMove{{From: "Old", To: "HD"}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-src.begun:
		case <-time.After(hang):
			t.Fatal("no search")
		}
	})
}

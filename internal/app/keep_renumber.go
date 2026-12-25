package app

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// keptCatalogue answers Keep's questions about where a kept episode is now
// from what the catalogue holds: no provider is asked, but by Load.
func (a *App) keptCatalogue() keep.Catalogue {
	return keep.Catalogue{
		Stories: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]keep.CatalogueStory, error) {
			titles, err := a.catalog.StoredStories(ctx, keys)
			out := make(map[core.RatingKey]keep.CatalogueStory, len(titles))
			for i := range titles {
				out[titles[i].Key] = keep.CatalogueStory{Show: titles[i].ShowKey, Story: keep.StoryOf(&titles[i])}
			}
			return out, err
		},
		Show: func(ctx context.Context, show core.RatingKey) (keep.Layout, error) {
			l, err := a.catalog.StoredLayout(ctx, show)
			if errors.Is(err, core.ErrNotFound) {
				err = nil // it has nothing of the show, so nothing is told
			}
			if err != nil || len(l.Episodes) == 0 {
				return keep.Layout{}, err
			}
			out := keep.Layout{By: l.Order.Normalized().Source, Episodes: make(map[core.RatingKey]keep.Story, len(l.Episodes)), Whole: map[int]bool{}, All: l.All, Keyed: l.Keyed, Same: l.Same}
			for _, s := range l.Listed {
				out.Whole[s.Season] = s.Whole
			}
			for _, e := range l.Episodes {
				out.Episodes[e.Key] = keep.StoryOf(&core.Title{Type: core.TypeEpisode, Beside: e.Beside, IDs: e.IDs, Season: e.Season, Episode: e.Episode, AbsoluteEpisode: e.Absolute, EpisodeOrder: l.Order})
			}
			return out, nil
		},
		Load: func(show core.RatingKey) { a.reorderKept(show, false) },
	}
}

// compareKept has the leader compare the show of a kept title with the
// catalogue. Nobody waits for the notification; the daily walk makes up for
// one that is lost.
func (a *App) compareKept(key core.RatingKey) {
	ctx, done, ok := a.workers.Enter(context.Background())
	if !ok {
		return
	}
	go func() {
		defer done()
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		runner.Compare(ctx, a.cluster, key)
	}()
}

// lookAtKeptShows has all kept shows looked at after a library got another order, one
// after the other (keep.ShowUpdates).
func (a *App) lookAtKeptShows(ctx context.Context) {
	if s := a.keepRunner.Store; s != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.LookAtShows(ctx); err != nil {
			slog.Warn("keep: the shows of a library whose order changed are looked at within a day", "error", err)
		}
	}
}

// reorderLoads is the longest a show's new order may take to load.
const reorderLoads = time.Minute

// keptOrders are the shows whose order is to be loaded, one after the other.
type keptOrders struct {
	mu    sync.Mutex
	shows []core.RatingKey
	busy  bool
}

// add takes a show in, before all others if somebody waits for it, and reports whether
// nobody is at work on them.
func (q *keptOrders) add(show core.RatingKey, first bool) (idle bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if i := slices.Index(q.shows, show); i >= 0 {
		if !first {
			return false
		}
		q.shows = slices.Delete(q.shows, i, i+1)
	}
	if first {
		q.shows = slices.Insert(q.shows, 0, show)
	} else {
		q.shows = append(q.shows, show)
	}
	idle, q.busy = !q.busy, true
	return idle
}

func (q *keptOrders) next(ctx context.Context) (show core.RatingKey, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ctx.Err() != nil || len(q.shows) == 0 {
		q.shows, q.busy = nil, false
		return 0, false
	}
	show, q.shows = q.shows[0], q.shows[1:]
	return show, true
}

// reorderKept has what is kept of a show follow its episodes into the order it has now.
// All of that has to be there first, to tell which episode is which: it is loaded, behind
// the request, if anything is kept. Who has the page of the show open loads the same.
// first: somebody has just chosen the order.
func (a *App) reorderKept(show core.RatingKey, first bool) {
	if !a.keepOn() {
		return
	}
	ctx, done, ok := a.workers.Enter(context.Background())
	if !ok {
		return
	}
	if !a.keptOrders.add(show, first) {
		done()
		return
	}
	go func() {
		defer done()
		for {
			show, ok := a.keptOrders.next(ctx)
			if !ok {
				return
			}
			a.reorder(ctx, show)
		}
	}()
}

func (a *App) reorder(ctx context.Context, show core.RatingKey) {
	s := a.keepRunner.Store
	if kept, err := s.Keeps(ctx, show); err != nil || !kept {
		return
	}
	loading, cancel := context.WithTimeout(ctx, reorderLoads)
	_, err := a.catalog.HydrateEpisodeLayout(behind(loading), show)
	cancel()
	if err != nil {
		slog.Debug("keep: a show's order could not be loaded", "show", int64(show), "error", err)
	}
	ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.LookAt(ctx, show); err != nil {
		slog.Debug("keep: a show whose order changed is looked at within a day", "show", int64(show), "error", err)
	}
	runner.Compare(ctx, a.cluster, show)
}

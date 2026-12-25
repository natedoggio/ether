package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// keptCatalogue answers Keep's questions about where a kept episode is now
// from what the catalogue holds: no provider is asked.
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
			l, whole, keyed, err := a.catalog.StoredLayout(ctx, show)
			if errors.Is(err, core.ErrNotFound) {
				err = nil // it has nothing of the show, so nothing is told
			}
			if err != nil || len(l.Episodes) == 0 {
				return keep.Layout{}, err
			}
			out := keep.Layout{By: l.Order.Normalized().Source, Episodes: make(map[core.RatingKey]keep.Story, len(l.Episodes)), Whole: whole, Keyed: keyed, Same: l.Same}
			for _, e := range l.Episodes {
				out.Episodes[e.Key] = keep.StoryOf(&core.Title{Type: core.TypeEpisode, IDs: e.IDs, Season: e.Season, Episode: e.Episode, AbsoluteEpisode: e.Absolute, EpisodeOrder: l.Order})
			}
			return out, nil
		},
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

// reorderLoads is the longest a show's new order may take to load.
const reorderLoads = time.Minute

// reorderKept has what is kept of a show follow its episodes into the order that was
// just chosen. All of that has to be there first, to tell which episode is which: it
// is loaded, behind the request, if anything is kept. Who has the page of the show
// open loads the same.
func (a *App) reorderKept(show core.RatingKey) {
	if !a.keepOn() {
		return
	}
	ctx, done, ok := a.workers.Enter(context.Background())
	if !ok {
		return
	}
	go func() {
		defer done()
		s := a.keepRunner.Store
		if kept, err := s.Keeps(ctx, show); err != nil || !kept {
			return
		}
		loading, cancel := context.WithTimeout(ctx, reorderLoads)
		_, err := a.catalog.HydrateEpisodeLayout(loading, show)
		cancel()
		if err != nil {
			slog.Debug("keep: a show's new order could not be loaded", "show", int64(show), "error", err)
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := s.LookAt(ctx, show); err != nil {
			slog.Debug("keep: a show whose order changed is looked at within a day", "show", int64(show), "error", err)
		}
		runner.Compare(ctx, a.cluster, show)
	}()
}

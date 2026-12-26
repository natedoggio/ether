package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
)

// keptTitle is the title a Keep job works for: as the catalogue shows it, or as
// it has a film that it hides for its dates, none known among them. The job waits
// for such a film; only one the catalogue does not have is gone.
func (a *App) keptTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return keptTitle(ctx, key, a.catalog.Get, a.catalog.CachedTitle)
}

func keptTitle(ctx context.Context, key core.RatingKey, shown, cached func(context.Context, core.RatingKey) (*core.Title, error)) (*core.Title, error) {
	t, err := shown(ctx, key)
	if !errors.Is(err, core.ErrNotFound) || key.Kind() != core.KindMovie {
		return t, err
	}
	stored, serr := cached(ctx, key)
	if serr != nil {
		return nil, serr
	}
	if stored.Adult {
		return t, err
	}
	return stored, nil
}

// homeRules is what decides, besides its dates, when Keep searches for a film.
func (a *App) homeRules(ctx context.Context, t *core.Title) (match.HomeRules, error) {
	out := a.homeSettings()
	pin, pinned := a.resolver.PinFor(t.Key)
	out.Pinned = pinned && !pin.Fallback && !a.resolver.PinBlocked(t.Key) // as the search has it
	var err error
	if s := a.availabilityLive.Load(); s != nil {
		out.Seen, err = s.HomeReleaseSeen(ctx, t.Key)
	}
	return out, err
}

// fedNow is keep.Feeds.When: whoever Keep looks for now, and a film shortly before
// its home release.
func (a *App) fedNow(ctx context.Context, t *core.Title) (since time.Time, takes func(core.Release) bool, err error) {
	var rules match.HomeRules
	if t.Type == core.TypeMovie {
		if rules, err = a.homeRules(ctx, t); err != nil {
			return since, nil, err
		}
	}
	since, takes = match.SearchFrom(t, rules, time.Now()).Fed(t)
	return since, takes, nil
}

func (a *App) homeSettings() match.HomeRules {
	c := a.cfg.Read().Availability
	return match.HomeRules{Mode: c.ModeFor("movie"), OffsetDays: c.HomeReleaseOffsetDays}
}

// homeWaits are the films in cinemas that wait for their home release.
func (a *App) homeWaits(ctx context.Context, films []core.Title) (map[core.RatingKey]keep.HomeWait, error) {
	return a.homeWaitsAt(ctx, films, time.Now())
}

func (a *App) homeWaitsAt(ctx context.Context, films []core.Title, now time.Time) (map[core.RatingKey]keep.HomeWait, error) {
	keys := make([]core.RatingKey, len(films))
	for i, t := range films {
		keys[i] = t.Key
	}
	home, err := a.catalog.HomeReleases(ctx, keys)
	if err != nil {
		return nil, err
	}
	video, err := a.catalog.HomeVideoReleases(ctx, keys)
	if err != nil {
		return nil, err
	}
	out, rules := map[core.RatingKey]keep.HomeWait{}, a.homeSettings()
	for _, t := range films {
		t.HomeReleased, t.HomeVideoReleased, t.HomeReleaseChecked = home[t.Key], video[t.Key], true
		if f := match.SearchFrom(&t, rules, now); f.Out && !f.Search {
			out[t.Key] = keep.HomeWait{Date: f.Date, From: f.From}
		}
	}
	return out, nil
}

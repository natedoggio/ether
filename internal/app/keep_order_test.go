package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// orderedEpisode is an episode of a listedOrder, in the order of its season.
type orderedEpisode struct {
	id          int64 // TVDB's
	title, date string
}

// listedOrder is TVDB's order of a show, as it is at the moment.
type listedOrder struct {
	toggleTestPluginMetadataSource
	seasons [][]orderedEpisode
}

func (o *listedOrder) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) (out []core.SeasonSummary, err error) {
	for i, s := range o.seasons {
		out = append(out, core.SeasonSummary{Season: i + 1, Title: fmt.Sprint("Season ", i+1), EpisodeCount: len(s)})
	}
	return out, nil
}

func (o *listedOrder) Episodes(_ context.Context, _ core.ProviderRef, _ core.EpisodeOrder, season int) (out []core.EpisodeDetail, err error) {
	for i, e := range o.seasons[season-1] {
		out = append(out, core.EpisodeDetail{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: fmt.Sprint(e.id), Type: core.TypeEpisode},
			IDs: core.IDs{TVDB: e.id}, Season: season, Episode: i + 1, Title: e.title, AirDate: e.date})
	}
	return out, nil
}

// ordered has a show shown in TVDB's order, which set changes.
func (a *keptApp) ordered(show core.RatingKey, first ...[]orderedEpisode) (set func(seasons ...[]orderedEpisode)) {
	a.t.Helper()
	source := &listedOrder{toggleTestPluginMetadataSource: toggleTestPluginMetadataSource{id: core.MetadataTVDB, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderAired}}}
	source.enabled.Store(true)
	source.seasons = first
	a.catalog.MetadataSources().Register(source)
	set = func(seasons ...[]orderedEpisode) {
		a.t.Helper()
		source.seasons = seasons
		for _, table := range []string{"catalog_order_manifest", "catalog_order_seasons"} {
			if _, err := a.db.ExecContext(a.t.Context(), `UPDATE `+table+` SET fetched_at=1 WHERE show_key=? AND fetched_at>0`, show); err != nil {
				a.t.Fatal(err)
			}
		}
		if _, err := a.catalog.HydrateEpisodeLayout(a.t.Context(), show); err != nil {
			a.t.Fatal(err)
		}
	}
	if err := a.SetTitleEpisodeOrder(a.t.Context(), show, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}); err != nil {
		a.t.Fatal(err)
	}
	set(first...)
	return set
}

// special stores a special that only TMDB has.
func (a *keptApp) special(show *core.Title, id int64) core.RatingKey {
	a.t.Helper()
	key, past := core.EpisodeKey(show.IDs.TMDB, 0, 1), time.Date(2020, 2, 2, 0, 0, 0, 0, time.UTC)
	if err := a.catalog.UpsertDetailedTitles(a.t.Context(), []core.Title{
		{Key: core.SeasonKey(show.IDs.TMDB, 0), Type: core.TypeSeason, ShowKey: show.Key, ShowIDs: show.IDs, ChildCount: 1, Title: "Specials", Released: past},
		{Key: key, Type: core.TypeEpisode, IDs: core.IDs{TMDB: id}, ShowKey: show.Key, ShowIDs: show.IDs, ShowTitle: show.Title, Episode: 1, Title: fmt.Sprint("Special ", id), Released: past},
	}); err != nil {
		a.t.Fatal(err)
	}
	return key
}

// looks is the daily check, and a second one an hour later.
func (a *keptApp) looks() {
	a.t.Helper()
	for range 2 {
		if _, _, _, err := a.follower().Check(a.t.Context(), 0); err != nil {
			a.t.Fatal(err)
		}
		if _, err := a.db.ExecContext(a.t.Context(), `UPDATE keep_bindings SET renumbered_at=renumbered_at+? WHERE renumbered_at<0`, 61*time.Minute.Milliseconds()); err != nil {
			a.t.Fatal(err)
		}
	}
}

// A kept episode that left another provider's order is marked, with a key of the
// catalogue's numbers as with one that was given out, and also in a show whose
// specials nobody counts. One of those specials stays as it is.
func TestKeptEpisodeLeavesAnotherOrder(t *testing.T) {
	for _, specials := range []bool{false, true} {
		t.Run(fmt.Sprint("specials ", specials), func(t *testing.T) {
			a := newKeptApp(t)
			show := a.show(81, "Signal", 11, 12)
			var special core.RatingKey
			if specials {
				special = a.special(show, 500)
			}
			first, second, bonus := orderedEpisode{7011, "Episode 11", "2020-01-01"}, orderedEpisode{7012, "Episode 12", "2020-01-01"}, orderedEpisode{7099, "Bonus", "2020-01-03"}
			set := a.ordered(show.Key, []orderedEpisode{first, second, bonus})
			var given core.RatingKey
			l, err := a.keptCatalogue().Show(t.Context(), show.Key)
			if err != nil {
				t.Fatal(err)
			}
			for key := range l.Episodes {
				if key.Allocated() {
					given = key
				}
			}
			if given == 0 || specials != (l.Episodes[special].Episode != 0) {
				t.Fatalf("the show has %+v", l)
			}
			one, two, three := a.keep(core.EpisodeKey(81, 1, 1), "Signal.S01E01.1080p"), a.keep(core.EpisodeKey(81, 1, 2), "Signal.S01E02.1080p"), a.keep(given, "Signal.S01E03.1080p")
			a.looks()
			a.want("there", one, one.TitleKey, false)
			a.want("there", two, two.TitleKey, false)
			a.want("there", three, given, false)
			set([]orderedEpisode{first})
			a.looks()
			a.want("the one that stays", one, one.TitleKey, false)
			a.want("the one that left", two, two.TitleKey, true)
			a.want("the one that left, by its own key", three, given, true)
			set([]orderedEpisode{first, bonus, second})
			a.looks()
			a.want("back", two, two.TitleKey, false)
			a.want("back, by its own key", three, given, false)
		})
	}
}

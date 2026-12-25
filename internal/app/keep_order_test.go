package app

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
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
			first, second, bonus := orderedEpisode{7011, ownTitle(11), "2020-01-01"}, orderedEpisode{7012, ownTitle(12), "2020-01-01"}, orderedEpisode{7099, "Bonus", "2020-01-03"}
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

// tmdb stores a show in the catalogue's own numbers, a season for each list.
func (a *keptApp) tmdb(id int64, title string, seasons ...[]orderedEpisode) *core.Title {
	a.t.Helper()
	at := func(date string) time.Time {
		day, err := time.Parse(time.DateOnly, date)
		if err != nil {
			a.t.Fatal(err)
		}
		return day
	}
	show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, IDs: core.IDs{TMDB: id, TVDB: id}, Title: title, Released: at(seasons[0][0].date), ChildCount: len(seasons)}
	var items []core.Title
	for n, season := range seasons {
		show.LeafCount += len(season)
		items = append(items, core.Title{Key: core.SeasonKey(id, n+1), Type: core.TypeSeason, IDs: core.IDs{TMDB: 9000 + int64(n)}, ShowKey: show.Key, ShowIDs: show.IDs, Season: n + 1, ChildCount: len(season), Title: fmt.Sprint("Season ", n+1), Released: at(season[0].date)})
		for i, e := range season {
			items = append(items, core.Title{Key: core.EpisodeKey(id, n+1, i+1), Type: core.TypeEpisode, IDs: core.IDs{TMDB: e.id}, ShowKey: show.Key, ShowIDs: show.IDs,
				ShowTitle: title, Season: n + 1, Episode: i + 1, Title: e.title, Released: at(e.date)})
		}
	}
	if err := a.catalog.UpsertDetailedTitles(a.t.Context(), append([]core.Title{show}, items...)); err != nil {
		a.t.Fatal(err)
	}
	return &show
}

// story is whom a keep is for.
func (a *keptApp) story(k keep.Keep) (id string) {
	a.t.Helper()
	if err := a.db.QueryRowContext(a.t.Context(), `SELECT story FROM keep_bindings WHERE keep_id=?`, k.ID).Scan(&id); err != nil {
		a.t.Fatal(err)
	}
	return id
}

// A show is put into another provider's order, which the catalogue matches by the
// numbers where neither an id nor date and title do: then a key is another episode's.
// What is kept goes to its episode where that is proven, and else stays for the
// episode it was kept for and is marked; back in the first order it is right again.
func TestKeptEpisodesAfterTheOrderChanged(t *testing.T) {
	ep := func(n int) core.RatingKey { return core.EpisodeKey(81, 1, n) }
	first := []orderedEpisode{{11, "Pilot", "2020-01-01"}, {12, "Second", "2020-01-08"}, {13, "Third", "2020-01-15"}}
	for _, tc := range []struct {
		name string
		tmdb []orderedEpisode
		tvdb []orderedEpisode
		goes []int64 // the TVDB ids the three are kept for in the new order, 0 for none
	}{
		{"by date and title", first, []orderedEpisode{{7012, "Second", "2020-01-08"}, {7011, "Pilot", "2020-01-01"}, {7013, "Third", "2020-01-15"}}, []int64{7011, 7012, 7013}},
		{"by the dates of the season", []orderedEpisode{{11, "Folge 1", "2020-01-01"}, {12, "Folge 2", "2020-01-08"}, {13, "Folge 3", "2020-01-15"}},
			[]orderedEpisode{{7011, "Pilot", "2020-01-01"}, {7012, "Second", "2020-01-08"}, {7013, "Third", "2020-01-15"}}, []int64{7011, 7012, 7013}},
		// TVDB has one more in front, of which TMDB knows nothing, and dates a day off:
		// by the numbers its first is TMDB's first.
		{"by the numbers alone", first, []orderedEpisode{{7010, "Preview", "2019-12-26"}, {7011, "The Beginning", "2020-01-02"}, {7012, "The Next", "2020-01-09"}}, []int64{0, 0, 0}},
		{"by titles that only say the number", []orderedEpisode{{11, "Episode 1", "2020-01-01"}, {12, "Episode 2", "2020-01-01"}, {13, "Episode 3", "2020-01-01"}},
			[]orderedEpisode{{7012, "Episode 1", "2020-01-01"}, {7013, "Episode 2", "2020-01-01"}}, []int64{0, 0, 0}},
		{"by the one left over", []orderedEpisode{{11, "Pilot", "2020-01-01"}, {12, "Second", "2020-01-01"}, {13, "Third", "2020-01-01"}},
			[]orderedEpisode{{7011, "Pilot", "2020-01-01"}, {7012, "The Next", "2020-01-01"}, {7013, "Third", "2020-01-01"}}, []int64{7011, 7012, 7013}},
		{"one of them", first, []orderedEpisode{{7010, "Preview", "2019-12-26"}, {7012, "Second", "2020-01-08"}, {7019, "Other", "2020-02-15"}}, []int64{0, 7012, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newKeptApp(t)
			show := a.tmdb(81, "Signal", tc.tmdb)
			kept := []keep.Keep{a.keep(ep(1), "Signal.S01E01.1080p"), a.keep(ep(2), "Signal.S01E02.1080p"), a.keep(ep(3), "Signal.S01E03.1080p")}
			a.ordered(show.Key, tc.tvdb)
			// Before anybody has compared: Play takes a copy only for its episode.
			for i, k := range kept {
				now, err := a.catalog.Get(t.Context(), k.TitleKey)
				if err != nil {
					t.Fatal(err)
				}
				if about, _, err := a.keepRunner.Store.About(t.Context(), k.ID, k.TitleKey); err != nil || !about.Other(keep.StoryOf(now)) {
					t.Errorf("the copy of %q plays as %q", tc.tmdb[i].title, now.Title)
				}
			}
			a.looks()
			for i, k := range kept {
				want := fmt.Sprint("tvdb:", tc.goes[i])
				if tc.goes[i] == 0 {
					want = fmt.Sprint("tmdb:", tc.tmdb[i].id)
				}
				a.want(tc.tmdb[i].title, k, k.TitleKey, tc.goes[i] == 0)
				if got := a.story(k); got != want {
					t.Errorf("%q is kept for %s, want %s", tc.tmdb[i].title, got, want)
				}
				if tc.goes[i] != 0 {
					if now, err := a.catalog.Get(t.Context(), k.TitleKey); err != nil || now.IDs.TVDB != tc.goes[i] {
						t.Errorf("%q is at the key of %+v, %v", tc.tmdb[i].title, now, err)
					}
				}
			}
			if err := a.SetTitleEpisodeOrder(t.Context(), show.Key, core.EpisodeOrder{}); err != nil {
				t.Fatal(err)
			}
			a.looks()
			for i, k := range kept {
				a.want(tc.tmdb[i].title+", back", k, k.TitleKey, false)
				if got, want := a.story(k), fmt.Sprint("tmdb:", tc.tmdb[i].id); got != want {
					t.Errorf("%q, back, is kept for %s, want %s", tc.tmdb[i].title, got, want)
				}
			}
		})
	}
}

// Choosing an order has the show compared at once, whoever keeps the episode: the
// show itself, or a person that one alone.
func TestOrderChangeComparesWhatIsKept(t *testing.T) {
	a := newKeptApp(t)
	if err := a.cfg.Update(func(c *config.Config) error { c.Keep.Enabled = true; return nil }); err != nil {
		t.Fatal(err)
	}
	first := []orderedEpisode{{11, "Pilot", "2020-01-01"}, {12, "Second", "2020-01-08"}}
	show := a.tmdb(81, "Signal", first)
	other := a.tmdb(82, "Noise", first)
	a.keep(core.EpisodeKey(81, 1, 1), "Signal.S01E01.1080p")
	asked := make(chan string, 8)
	defer a.cluster.Subscribe(runner.Topic, func(key []byte) { asked <- string(key) })()
	source := &listedOrder{toggleTestPluginMetadataSource: toggleTestPluginMetadataSource{id: core.MetadataTVDB, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderAired}},
		seasons: [][]orderedEpisode{{{7011, "Pilot", "2020-01-01"}, {7012, "Second", "2020-01-08"}}}}
	source.enabled.Store(true)
	a.catalog.MetadataSources().Register(source)
	for _, s := range []*core.Title{other, show} {
		if err := a.SetTitleEpisodeOrder(t.Context(), s.Key, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}); err != nil {
			t.Fatal(err)
		}
	}
	for {
		select {
		case key := <-asked:
			switch key {
			case "":
				continue // a change of its own
			case show.Key.String():
			default:
				t.Fatalf("%s was compared", key)
			}
		case <-time.After(time.Minute):
			t.Fatal("nothing was compared")
		}
		break
	}
	// The order is loaded by then.
	if _, err := a.follower().Look(t.Context(), []core.RatingKey{show.Key}); err != nil {
		t.Fatal(err)
	}
	var story string
	if err := a.db.QueryRowContext(t.Context(), `SELECT story FROM keep_bindings`).Scan(&story); err != nil || story != "tvdb:7011" {
		t.Errorf("kept for %q, %v", story, err)
	}
}

// What a person wrote over an episode stands in both orders: it proves nothing.
func TestOwnTitleIsNoProof(t *testing.T) {
	a := newKeptApp(t)
	show := a.tmdb(81, "Signal", []orderedEpisode{{11, "Pilot", "2020-01-01"}, {12, "Second", "2020-01-01"}})
	if _, err := a.db.ExecContext(t.Context(), `INSERT INTO catalog_title_overrides(key,field,source_value,value) VALUES(?,'title','Pilot','Mine')`, int64(core.EpisodeKey(81, 1, 1))); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(t.Context(), `UPDATE catalog_titles SET title='Mine' WHERE key=?`, int64(core.EpisodeKey(81, 1, 1))); err != nil {
		t.Fatal(err)
	}
	a.ordered(show.Key, []orderedEpisode{{7019, "Mine", "2020-01-01"}, {7012, "Second", "2020-01-01"}})
	list, err := a.catalog.StoredEpisodeList(t.Context(), show.Key)
	if want := []core.SameEpisode{{By: core.MetadataTMDB, ID: 12, Key: core.EpisodeKey(81, 1, 2)}}; err != nil || !slices.Equal(list.Same, want) {
		t.Errorf("proven %+v, want %+v, %v", list.Same, want, err)
	}
}

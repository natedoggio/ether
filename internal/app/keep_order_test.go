package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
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
	failing atomic.Bool
}

func (o *listedOrder) FindByExternal(context.Context, core.IDs, core.MediaType) ([]core.ProviderRef, error) {
	return []core.ProviderRef{{Source: o.id, ID: "81", Type: core.TypeShow}}, nil
}

func (o *listedOrder) Lookup(context.Context, core.ProviderRef) (*core.Title, error) {
	return &core.Title{Type: core.TypeShow, IDs: core.IDs{TMDB: 81, TVDB: 81}, Title: "Signal", Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
}

func (o *listedOrder) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) (out []core.SeasonSummary, err error) {
	for i, s := range o.seasons {
		out = append(out, core.SeasonSummary{Season: i + 1, Title: fmt.Sprint("Season ", i+1), EpisodeCount: len(s)})
	}
	return out, nil
}

func (o *listedOrder) Episodes(_ context.Context, _ core.ProviderRef, _ core.EpisodeOrder, season int) (out []core.EpisodeDetail, err error) {
	if o.failing.Load() {
		return nil, errors.New("fixture: the provider does not answer")
	}
	for i, e := range o.seasons[season-1] {
		var ids core.IDs
		if o.id == core.MetadataTVDB {
			ids.TVDB = e.id
		}
		out = append(out, core.EpisodeDetail{Ref: core.ProviderRef{Source: o.id, ID: fmt.Sprint(e.id), Type: core.TypeEpisode},
			IDs: ids, Season: season, Episode: i + 1, Title: e.title, AirDate: e.date})
	}
	return out, nil
}

// ordered has a show shown in TVDB's order, which set changes.
func (a *keptApp) ordered(show core.RatingKey, first ...[]orderedEpisode) (set func(seasons ...[]orderedEpisode)) {
	a.t.Helper()
	return a.orderedBy(core.MetadataTVDB, show, first...)
}

// orderedBy is ordered for any source; only TVDB gives its episodes ids.
func (a *keptApp) orderedBy(by core.MetadataSourceID, show core.RatingKey, first ...[]orderedEpisode) (set func(seasons ...[]orderedEpisode)) {
	a.t.Helper()
	source := &listedOrder{toggleTestPluginMetadataSource: toggleTestPluginMetadataSource{id: by, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderAired}}}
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
	if err := a.SetTitleEpisodeOrder(a.t.Context(), show, core.EpisodeOrder{Source: by, Kind: core.OrderAired}); err != nil {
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
	first := []orderedEpisode{{11, "Arrival", "2020-01-01"}, {12, "Harbour", "2020-01-08"}, {13, "Storm", "2020-01-15"}}
	for _, tc := range []struct {
		name string
		tmdb []orderedEpisode
		tvdb []orderedEpisode
		goes []int64 // the TVDB ids the three are kept for in the new order, 0 for none
		next bool    // TVDB has announced a second season
	}{
		{"by date and title", first, []orderedEpisode{{7012, "Harbour", "2020-01-08"}, {7011, "Arrival", "2020-01-01"}, {7013, "Storm", "2020-01-15"}}, []int64{7011, 7012, 7013}, false},
		{"by the dates of the season", []orderedEpisode{{11, "Folge 1", "2020-01-01"}, {12, "Folge 2", "2020-01-08"}, {13, "Folge 3", "2020-01-15"}},
			[]orderedEpisode{{7011, "Arrival", "2020-01-01"}, {7012, "Harbour", "2020-01-08"}, {7013, "Storm", "2020-01-15"}}, []int64{7011, 7012, 7013}, true},
		{"by the titles, a day off", first, []orderedEpisode{{7011, "Arrival", "2020-01-02"}, {7012, "Harbour", "2020-01-09"}, {7013, "Storm", "2020-01-16"}}, []int64{7011, 7012, 7013}, false},
		// TVDB has one more in front, of which TMDB knows nothing, and dates a day off:
		// by the numbers its first is TMDB's first.
		{"by the numbers alone", first, []orderedEpisode{{7010, "Preview", "2019-12-26"}, {7011, "The Beginning", "2020-01-02"}, {7012, "The Next", "2020-01-09"}}, []int64{0, 0, 0}, true},
		{"by titles that only say the number", []orderedEpisode{{11, "Episode 1", "2020-01-01"}, {12, "Episode 2", "2020-01-01"}, {13, "Episode 3", "2020-01-01"}},
			[]orderedEpisode{{7012, "Episode 1", "2020-01-01"}, {7013, "Episode 2", "2020-01-01"}}, []int64{0, 0, 0}, false},
		{"on one day, one with another title", []orderedEpisode{{11, "Arrival", "2020-01-01"}, {12, "Harbour", "2020-01-01"}, {13, "Storm", "2020-01-01"}},
			[]orderedEpisode{{7011, "Arrival", "2020-01-01"}, {7012, "The Next", "2020-01-01"}, {7013, "Storm", "2020-01-01"}}, []int64{7011, 0, 7013}, false},
		{"one of them", first, []orderedEpisode{{7010, "Preview", "2019-12-26"}, {7012, "Harbour", "2020-01-08"}, {7019, "Other", "2020-02-15"}}, []int64{0, 7012, 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newKeptApp(t)
			show := a.tmdb(81, "Signal", tc.tmdb)
			kept := []keep.Keep{a.keep(ep(1), "Signal.S01E01.1080p"), a.keep(ep(2), "Signal.S01E02.1080p"), a.keep(ep(3), "Signal.S01E03.1080p")}
			tvdb := [][]orderedEpisode{tc.tvdb}
			if tc.next {
				tvdb = append(tvdb, nil)
			}
			a.ordered(show.Key, tvdb...)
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
	first := []orderedEpisode{{11, "Arrival", "2020-01-01"}, {12, "Harbour", "2020-01-08"}}
	show := a.tmdb(81, "Signal", first)
	other := a.tmdb(82, "Noise", first)
	a.keep(core.EpisodeKey(81, 1, 1), "Signal.S01E01.1080p")
	asked := make(chan string, 8)
	defer a.cluster.Subscribe(runner.Topic, func(key []byte) { asked <- string(key) })()
	source := &listedOrder{toggleTestPluginMetadataSource: toggleTestPluginMetadataSource{id: core.MetadataTVDB, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderAired}},
		seasons: [][]orderedEpisode{{{7011, "Arrival", "2020-01-01"}, {7012, "Harbour", "2020-01-08"}}}}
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
	show := a.tmdb(81, "Signal", []orderedEpisode{{11, "Arrival", "2020-01-01"}, {12, "Harbour", "2020-01-01"}})
	if _, err := a.db.ExecContext(t.Context(), `INSERT INTO catalog_title_overrides(key,field,source_value,value) VALUES(?,'title','Arrival','Mine')`, int64(core.EpisodeKey(81, 1, 1))); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(t.Context(), `UPDATE catalog_titles SET title='Mine' WHERE key=?`, int64(core.EpisodeKey(81, 1, 1))); err != nil {
		t.Fatal(err)
	}
	a.ordered(show.Key, []orderedEpisode{{7019, "Mine", "2020-01-01"}, {7012, "Harbour", "2020-01-01"}})
	list, err := a.catalog.StoredEpisodeList(t.Context(), show.Key)
	if want := []core.SameEpisode{{By: core.MetadataTMDB, ID: 12, Is: 7012, Key: core.EpisodeKey(81, 1, 2)}}; err != nil || !slices.Equal(list.Same, want) {
		t.Errorf("proven %+v, want %+v, %v", list.Same, want, err)
	}
}

// plays reports whether Play may take a keep's copy for what is at a key now.
func (a *keptApp) plays(k keep.Keep, key core.RatingKey) bool {
	a.t.Helper()
	now, err := a.catalog.Get(a.t.Context(), key)
	if err != nil {
		a.t.Fatal(err)
	}
	about, _, err := a.keepRunner.Store.About(a.t.Context(), k.ID, key)
	if err != nil {
		a.t.Fatal(err)
	}
	return !about.Other(keep.StoryOf(now))
}

// back puts a show in the catalogue's own order again.
func (a *keptApp) back(show core.RatingKey) {
	a.t.Helper()
	if err := a.SetTitleEpisodeOrder(a.t.Context(), show, core.EpisodeOrder{}); err != nil {
		a.t.Fatal(err)
	}
}

// A special that only TMDB has is shown beside another order, and is TMDB's there as
// well, whatever ids of others are beside its own: it needs no proof, and loses nothing.
func TestKeptSpecialStaysTMDBs(t *testing.T) {
	for _, by := range []core.MetadataSourceID{core.MetadataTVDB, "fixture"} {
		a := newKeptApp(t)
		show := a.show(81, "Signal", 11, 12)
		key := a.special(show, 500)
		k := a.keep(key, "Signal.S00E01.1080p")
		expect := func(name string) {
			t.Helper()
			if a.looks(); a.story(k) != "tmdb:500" || !a.plays(k, key) {
				t.Errorf("%s, %s: kept for %q, plays: %t", by, name, a.story(k), a.plays(k, key))
			}
			a.want(string(by)+", "+name, k, key, false)
		}
		expect("before")
		a.orderedBy(by, show.Key, []orderedEpisode{{7011, ownTitle(11), "2020-01-01"}, {7012, ownTitle(12), "2020-01-01"}})
		if !a.plays(k, key) {
			t.Errorf("%s: it does not play before the first look", by)
		}
		expect("in the other order")
		list, err := a.catalog.StoredEpisodeList(t.Context(), show.Key)
		if i := slices.IndexFunc(list.Episodes, func(e core.ListedEpisode) bool { return e.Key == key }); err != nil || i < 0 || !list.Episodes[i].Beside {
			t.Errorf("%s: the list has %+v, %v", by, list.Episodes, err)
		}
		a.outside(key, 7500)
		expect("with an id of another beside")
		a.back(show.Key)
		expect("back")
	}
}

// An order whose provider gives no ids: nobody could tell later who an episode was
// there. What is kept stays who it was, plays for nobody, and is right after the way back.
func TestOrderWithoutIDs(t *testing.T) {
	a := newKeptApp(t)
	first := []orderedEpisode{{11, "Folge 1", "2020-01-01"}, {12, "Folge 2", "2020-01-08"}, {13, "Folge 3", "2020-01-15"}}
	show := a.tmdb(81, "Signal", first)
	var kept []keep.Keep
	for n := range first {
		kept = append(kept, a.keep(core.EpisodeKey(81, 1, n+1), fmt.Sprintf("Signal.S01E%02d.1080p", n+1)))
	}
	a.orderedBy("fixture", show.Key, []orderedEpisode{{1, "Preview", "2019-12-26"}, {2, "Arrival", "2020-01-01"}, {3, "Harbour", "2020-01-08"}, {4, "Storm", "2020-01-15"}})
	a.looks()
	for i, k := range kept {
		a.want("there", k, k.TitleKey, true)
		if a.plays(k, k.TitleKey) || a.story(k) != fmt.Sprint("tmdb:", first[i].id) {
			t.Errorf("the copy of %q plays, or is kept for %q", first[i].title, a.story(k))
		}
	}
	a.back(show.Key)
	a.looks()
	for i, k := range kept {
		a.want("back", k, k.TitleKey, false)
		if !a.plays(k, k.TitleKey) || a.story(k) != fmt.Sprint("tmdb:", first[i].id) {
			t.Errorf("back, the copy of %q does not play, or is kept for %q", first[i].title, a.story(k))
		}
	}
}

// TMDB counts more seasons than are stored: nobody can say what they have, so nothing
// is marked within the hour, and no title proves anything.
func TestSeasonsNobodyLoaded(t *testing.T) {
	a := newKeptApp(t)
	show := a.tmdb(81, "Signal", []orderedEpisode{{11, "Arrival", "2020-01-01"}, {12, "Harbour", "2020-01-08"}, {13, "Storm", "2020-01-15"}})
	a.ordered(show.Key, []orderedEpisode{{7011, "Arrival", "2020-01-03"}, {7012, "Harbour", "2020-01-10"}, {7013, "Storm", "2020-01-17"}})
	k := a.keep(core.EpisodeKey(81, 1, 1), "Signal.S01E01.1080p")
	count := func(seasons int) {
		if _, err := a.db.ExecContext(t.Context(), `UPDATE catalog_titles SET child_count=? WHERE key=?`, seasons, show.Key); err != nil {
			t.Fatal(err)
		}
	}
	count(5)
	a.back(show.Key)
	a.looks()
	a.want("one of five seasons", k, k.TitleKey, false)
	if got := a.story(k); got != "tvdb:7011" || a.plays(k, k.TitleKey) {
		t.Errorf("one of five seasons: kept for %q", got)
	}
	count(1)
	a.looks()
	a.want("all of it", k, k.TitleKey, false)
	if got := a.story(k); got != "tmdb:11" {
		t.Errorf("all of it: kept for %q", got)
	}
}

// What the catalogue does not know as a provider's own word proves nothing: an episode
// that two of its orders do not agree about, one whose id is not the one its order gave,
// and a date that a person wrote.
func TestFactsThatProveNothing(t *testing.T) {
	first := []orderedEpisode{{11, "Arrival", "2020-01-01"}, {12, "Harbour", "2020-01-01"}, {13, "Storm", "2020-01-01"}}
	tvdb := []orderedEpisode{{7011, "Arrival", "2020-01-01"}, {7012, "Harbour", "2020-01-01"}, {7013, "Other", "2020-01-01"}}
	proven := func(a *keptApp, show core.RatingKey, by core.MetadataSourceID) (ids []int64) {
		t.Helper()
		list, err := a.catalog.StoredEpisodeList(t.Context(), show)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list.Same {
			if e.By == by {
				ids = append(ids, e.ID)
			}
		}
		return ids
	}

	a := newKeptApp(t)
	show := a.tmdb(81, "Signal", first)
	if _, err := a.db.ExecContext(t.Context(), `INSERT INTO catalog_title_overrides(key,field,source_value,value) VALUES(?,'releaseDate','[0]','[1577836800]')`, int64(core.EpisodeKey(81, 1, 1))); err != nil {
		t.Fatal(err)
	}
	a.ordered(show.Key, tvdb)
	if got := proven(a, show.Key, core.MetadataTMDB); !slices.Equal(got, []int64{12}) {
		t.Errorf("with a person's date: %v", got)
	}

	a = newKeptApp(t)
	show = a.tmdb(81, "Signal", first)
	a.ordered(show.Key, tvdb)
	a.back(show.Key)
	if got := proven(a, show.Key, core.MetadataTVDB); !slices.Equal(got, []int64{7011, 7012}) {
		t.Errorf("before: %v", got)
	}
	// The same episode, by its id, is TMDB's third in another order of TVDB's.
	for _, query := range []string{
		`INSERT INTO catalog_order_manifest(show_key,provider,order_kind,fetched_at) VALUES(?,'tvdb','dvd',1)`,
		`INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count,fetched_at) VALUES(?,'tvdb','dvd',1,0,'','','','',1,1)`,
		`INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,absolute,episode_key,title,air_date)
 SELECT show_key,provider,'dvd',season,episode,absolute,episode_key,'Storm',air_date FROM catalog_order_episodes WHERE show_key=? AND provider='tvdb' AND title='Harbour'`,
	} {
		if _, err := a.db.ExecContext(t.Context(), query, int64(show.Key)); err != nil {
			t.Fatal(err)
		}
	}
	if got := proven(a, show.Key, core.MetadataTVDB); !slices.Equal(got, []int64{7011}) {
		t.Errorf("with two orders that do not agree: %v", got)
	}
	if _, err := a.db.ExecContext(t.Context(), `DELETE FROM catalog_order_episodes WHERE order_kind='dvd'`); err != nil {
		t.Fatal(err)
	}
	a.outside(core.EpisodeKey(81, 1, 1), 9999)
	if got := proven(a, show.Key, core.MetadataTVDB); len(got) != 0 {
		t.Errorf("with an id that the order did not give: %v", got)
	}
}

// A provider that does not answer when the order is chosen: the daily look asks for the
// order again, also for an episode that is kept by itself.
func TestOrderThatWasNotLoaded(t *testing.T) {
	a := newKeptApp(t)
	if err := a.cfg.Update(func(c *config.Config) error { c.Keep.Enabled = true; return nil }); err != nil {
		t.Fatal(err)
	}
	show := a.tmdb(81, "Signal", []orderedEpisode{{11, "Arrival", "2020-01-01"}, {12, "Harbour", "2020-01-08"}})
	k := a.keep(core.EpisodeKey(81, 1, 1), "Signal.S01E01.1080p")
	asked := make(chan string, 16)
	defer a.cluster.Subscribe(runner.Topic, func(key []byte) { asked <- string(key) })()
	compared := func() {
		t.Helper()
		for late := time.After(time.Minute); ; {
			select {
			case key := <-asked:
				if key == show.Key.String() {
					if _, err := a.follower().Look(t.Context(), []core.RatingKey{show.Key}); err != nil {
						t.Fatal(err)
					}
					return
				}
			case <-late:
				t.Fatal("nothing was compared")
			}
		}
	}
	source := &listedOrder{toggleTestPluginMetadataSource: toggleTestPluginMetadataSource{id: core.MetadataTVDB, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderAired}},
		seasons: [][]orderedEpisode{{{7011, "Arrival", "2020-01-01"}, {7012, "Harbour", "2020-01-08"}}}}
	source.enabled.Store(true)
	source.failing.Store(true)
	a.catalog.MetadataSources().Register(source)
	if err := a.SetTitleEpisodeOrder(t.Context(), show.Key, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}); err != nil {
		t.Fatal(err)
	}
	compared()
	a.want("not loaded", k, k.TitleKey, false)
	if got := a.story(k); got != "tmdb:11" {
		t.Fatalf("not loaded: kept for %q", got)
	}
	source.failing.Store(false)
	if _, _, _, err := a.follower().Check(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	compared()
	a.want("loaded", k, k.TitleKey, false)
	if got := a.story(k); got != "tvdb:7011" {
		t.Errorf("loaded: kept for %q", got)
	}
}

// Whatever a change of the libraries does to the source that numbers a show: the kept
// ones are looked at. One that can do nothing to it wakes none.
func TestLibraryChangeWakesKeptShows(t *testing.T) {
	a := setupTestApp(t, true)
	s, ctx, show := a.keepRunner.Store, t.Context(), core.ShowKey(810)
	if _, err := s.Add(ctx, keep.Keep{TitleKey: show, Scope: keep.ScopeShow}, keep.Reason{Reason: keep.ReasonOwner, Source: "1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.LookAt(ctx, show); err != nil {
		t.Fatal(err)
	}
	h, before := (&librariesConsole{app: a}).handler(), int64(1)
	call := func(method, path, body string, wakes bool) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		var looks int64
		if err := a.db.QueryRowContext(ctx, `SELECT looks FROM keep_titles WHERE title_key=?`, show).Scan(&looks); err != nil || w.Code >= 300 {
			t.Fatalf("%s %s %s: %d %s, %v", method, path, body, w.Code, w.Body, err)
		}
		if (looks != before) != wakes {
			t.Errorf("%s %s %s: looked at %d times", method, path, body, looks-before)
		}
		before = looks
		return w
	}
	var made libraryDTO
	if err := json.Unmarshal(call("POST", "/", `{"name":"Mine","mediaType":"show"}`, true).Body.Bytes(), &made); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/%d", made.ID)
	call("PATCH", path, `{"name":"Ours"}`, false)
	call("PATCH", path, `{"sort":3}`, true)
	call("PATCH", path, `{"rules":[]}`, true)
	call("PATCH", path, `{"metadataSource":""}`, true)
	call("DELETE", path, "", true)
}

// An order whose seasons are known and none of its episodes says by whom the show is
// numbered now, and nothing of an episode: what is kept waits, and is marked after a day.
func TestOrderWithoutEpisodesIsNoLayout(t *testing.T) {
	a := newKeptApp(t)
	first := []orderedEpisode{{11, "Arrival", "2020-01-01"}, {12, "Harbour", "2020-01-08"}}
	show := a.tmdb(81, "Signal", first)
	k := a.keep(core.EpisodeKey(81, 1, 1), "Signal.S01E01.1080p")
	a.ordered(show.Key, []orderedEpisode{{7011, "Arrival", "2020-01-01"}, {7012, "Harbour", "2020-01-08"}})
	full, err := a.catalog.StoredEpisodeList(t.Context(), show.Key)
	if err != nil || len(full.Same) != 2 {
		t.Fatalf("the list has %+v, %v", full, err)
	}
	plain, err := a.catalog.PlainEpisodeList(t.Context(), show.Key)
	if full.Same = nil; err != nil || !reflect.DeepEqual(plain, full) {
		t.Errorf("without the other orders %+v, want %+v, %v", plain, full, err)
	}
	if _, err := a.db.ExecContext(t.Context(), `DELETE FROM catalog_order_episodes WHERE show_key=?`, int64(show.Key)); err != nil {
		t.Fatal(err)
	}
	if l, err := a.keptCatalogue().Show(t.Context(), show.Key); err != nil || l.By != core.MetadataTVDB || len(l.Episodes) != 0 || l.All {
		t.Fatalf("%+v, %v", l, err)
	}
	a.looks()
	a.want("an hour later", k, k.TitleKey, false)
	if _, err := a.db.ExecContext(t.Context(), `UPDATE keep_bindings SET renumbered_at=renumbered_at+?`, (24 * time.Hour).Milliseconds()); err != nil {
		t.Fatal(err)
	}
	a.looks()
	a.want("a day later", k, k.TitleKey, true)
}

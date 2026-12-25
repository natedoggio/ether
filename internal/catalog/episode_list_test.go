package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// silentSource is a metadata provider that must not be asked.
type silentSource struct {
	layoutSource
	t *testing.T
}

func (s silentSource) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	s.t.Error("asked the provider for seasons")
	return nil, errors.New("asked")
}

func (s silentSource) Episodes(context.Context, core.ProviderRef, core.EpisodeOrder, int) ([]core.EpisodeDetail, error) {
	s.t.Error("asked the provider for episodes")
	return nil, errors.New("asked")
}

// keptStore is a Keep store on the catalogue's database, with the part it
// reads of the resolver's pins, whose package these tests do not load.
func keptStore(t *testing.T, c *Catalog) *keep.Store {
	t.Helper()
	if _, err := c.db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	return keep.NewStore(c.db, nil)
}

func listShow(t *testing.T, c *Catalog, titles ...core.Title) {
	t.Helper()
	if err := c.UpsertDetailedTitles(t.Context(), titles); err != nil {
		t.Fatal(err)
	}
}

// storedSeason is a season as a provider left it in the store: the episodes
// it says there are, those that are stored, and whether it was published.
type storedSeason struct {
	season, count, episodes int
	published               bool
}

// listFixture writes shows as the readers find them, half written ones too.
type listFixture struct {
	*Catalog
	t         *testing.T
	orders    map[core.RatingKey]core.EpisodeOrder
	allocated int64
}

func newListFixture(t *testing.T) *listFixture {
	f := &listFixture{Catalog: newChunkTestCatalog(t), t: t, orders: map[core.RatingKey]core.EpisodeOrder{}}
	t.Cleanup(func() { f.Close() })
	f.MetadataSources().Register(silentSource{t: t})
	f.SetEpisodeOrderDefault(func(_ context.Context, show *core.Title) (EffectiveEpisodeOrder, error) {
		return EffectiveEpisodeOrder{LibraryDefault: f.orders[show.Key], LibraryID: 2}, nil
	})
	return f
}

func (f *listFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
	f.writeGen.Add(1)
}

func (f *listFixture) list(show core.RatingKey) core.EpisodeList {
	f.t.Helper()
	l, err := f.StoredEpisodeList(f.t.Context(), show)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

// show stores a show that the household sees in order. seasons is how many its
// own details count, -1 if they were never loaded.
func (f *listFixture) show(id int64, order core.EpisodeOrder, seasons int) core.RatingKey {
	f.t.Helper()
	if order == manualAired {
		t, err := f.CreateManualTitle(f.t.Context(), ManualTitleInput{Type: "show", Title: "Family films"}, nil, nil)
		if err != nil {
			f.t.Fatal(err)
		}
		f.exec(`DELETE FROM catalog_order_manifest WHERE show_key=?`, t.Key)
		return t.Key
	}
	show := core.ShowKey(id)
	f.orders[show] = order
	listShow(f.t, f.Catalog, core.Title{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: id, TVDB: 9000 + id}, Title: "Harbour Lane", Year: 2025})
	f.exec(`UPDATE catalog_titles SET detail=?,child_count=? WHERE key=?`, min(seasons, 0)+1, max(seasons, 0), show)
	return show
}

// canonical stores seasons as the catalogue's own, in any order the show is in.
func (f *listFixture) canonical(id int64, seasons ...storedSeason) {
	f.t.Helper()
	show := core.ShowKey(id)
	for _, s := range seasons {
		titles := []core.Title{{Key: core.SeasonKey(id, s.season), Type: core.TypeSeason, IDs: core.IDs{TMDB: id*100 + int64(s.season)}, ShowKey: show, Season: s.season, ChildCount: s.count}}
		for n := 1; n <= s.episodes; n++ {
			titles = append(titles, core.Title{Key: core.EpisodeKey(id, s.season, n), Type: core.TypeEpisode, ShowKey: show, Season: s.season, Episode: n, Released: metadataDate("2025-01-02")})
		}
		listShow(f.t, f.Catalog, titles...)
		published := 0
		if s.published {
			published = 1
		}
		f.exec(`UPDATE catalog_titles SET detail=? WHERE key=?`, published, core.SeasonKey(id, s.season))
	}
}

// provided stores seasons as the given order's.
func (f *listFixture) provided(show core.RatingKey, order core.EpisodeOrder, seasons ...storedSeason) {
	f.t.Helper()
	f.exec(`INSERT INTO catalog_order_manifest(show_key,provider,order_kind,fetched_at) VALUES(?,?,?,1)`, show, order.Source, order.Kind)
	for _, s := range seasons {
		published := 0
		if s.published {
			published = 1
		}
		f.exec(`INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count,fetched_at)
 VALUES(?,?,?,?,0,'','','','',?,?)`, show, order.Source, order.Kind, s.season, s.count, published)
		for n := 1; n <= s.episodes; n++ {
			f.allocated++
			f.place(show, order, s.season, n, core.RatingKey(core.AllocatedEpisodeBase+f.allocated), "2025-01-02")
		}
	}
}

// place gives an episode its number in an order, and stores it if it is new.
func (f *listFixture) place(show core.RatingKey, order core.EpisodeOrder, season, episode int, key core.RatingKey, date string) {
	f.t.Helper()
	if key.Allocated() {
		kind := ""
		if order == manualAired {
			kind = "episode"
		}
		listShow(f.t, f.Catalog, core.Title{Key: key, Type: core.TypeEpisode, ShowKey: show, Season: season, Episode: episode, Title: "Stored", Released: manualEpisodeAirDate(date)})
		f.exec(`UPDATE catalog_titles SET manual_type=? WHERE key=?`, kind, key)
	}
	f.exec(`INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date,title) VALUES(?,?,?,?,?,?,0,?,'Placed')`,
		show, order.Source, order.Kind, season, episode, key, date)
}

// What is stored of a show counts as all there is only with proof: its list of
// seasons was loaded and lacks none, and a season was published and has the
// episodes its own provider counts. Every order, every way it can fall short.
func TestStoredEpisodeListIsWholeOnlyWithProof(t *testing.T) {
	f := newListFixture(t)
	group := core.EpisodeOrder{Source: core.MetadataTMDB, Kind: "group:arcs"}
	tvdb := func(kind string) core.EpisodeOrder { return core.EpisodeOrder{Source: core.MetadataTVDB, Kind: kind} }
	orders := []core.EpisodeOrder{tmdbAired, group, tvdb(core.OrderAired), tvdb(core.OrderDVD), tvdb(core.OrderAbsolute), manualAired}
	id := int64(100)
	check := func(name string, show core.RatingKey, listed bool, want ...core.ListedSeason) {
		t.Helper()
		l := f.list(show)
		if l.Listed != listed || !slices.Equal(l.Seasons, want) {
			t.Errorf("%s: listed %v %+v, want %v %+v", name, l.Listed, l.Seasons, listed, want)
		}
	}
	for _, order := range orders {
		for _, tc := range []struct {
			name    string
			listed  bool // the order's list of seasons was loaded
			seasons []storedSeason
			want    []core.ListedSeason
		}{
			{"never loaded", false, nil, nil},
			{"half written, with as many episodes as counted", true, []storedSeason{{1, 2, 2, false}}, []core.ListedSeason{{Season: 1, Count: 2}}},
			{"published, an episode short", true, []storedSeason{{1, 3, 2, true}}, []core.ListedSeason{{Season: 1, Count: 3}}},
			{"whole", true, []storedSeason{{1, 2, 2, true}, {2, 1, 1, true}}, []core.ListedSeason{{Season: 1, Count: 2, Whole: true}, {Season: 2, Count: 1, Whole: true}}},
			{"more than counted", true, []storedSeason{{1, 1, 2, true}}, []core.ListedSeason{{Season: 1, Count: 1, Whole: true}}},
			{"announced, without an episode", true, []storedSeason{{1, 2, 2, true}, {2, 0, 0, true}}, []core.ListedSeason{{Season: 1, Count: 2, Whole: true}, {Season: 2, Empty: true}}},
			{"no count", true, []storedSeason{{1, 0, 0, false}}, []core.ListedSeason{{Season: 1}}},
			{"specials", true, []storedSeason{{0, 2, 2, true}, {1, 2, 2, true}}, []core.ListedSeason{{Season: 0, Count: 2, Whole: true}, {Season: 1, Count: 2, Whole: true}}},
		} {
			id++
			seasons, regular := -1, 0
			for _, s := range tc.seasons {
				if s.season > 0 {
					regular++
				}
			}
			if tc.listed && order == tmdbAired {
				seasons = regular
			}
			show := f.show(id, order, seasons)
			if order == tmdbAired {
				f.canonical(id, tc.seasons...)
			} else if tc.listed {
				f.provided(show, order, tc.seasons...)
			}
			want := tc.want
			if tc.listed && order.Source == core.MetadataTVDB {
				// TMDB may have specials beside these: nobody counts them all.
				want = append([]core.ListedSeason{{Season: 0}}, slices.DeleteFunc(slices.Clone(want), func(s core.ListedSeason) bool { return s.Season == 0 })...)
			}
			check(fmt.Sprintf("%v, %s", order, tc.name), show, tc.listed, want...)
		}
	}

	whole := storedSeason{1, 2, 2, true}
	one := core.ListedSeason{Season: 1, Count: 2, Whole: true}
	id++
	show := f.show(id, tmdbAired, 2)
	f.canonical(id, whole)
	check("a season counted and not stored", show, false, one)
	id++
	show = f.show(id, tmdbAired, -1)
	f.canonical(id, whole)
	check("a season opened before the show", show, false, one)
	id++
	show = f.show(id, tmdbAired, 0)
	check("a show whose seasons nobody counted", show, false)
	id++
	show = f.show(id, tmdbAired, 1)
	f.canonical(id, whole)
	f.exec(`DELETE FROM catalog_titles WHERE key=?`, core.SeasonKey(id, 1))
	check("episodes without their season", show, false, core.ListedSeason{Season: 1})

	// The catalogue's own specials: a TVDB order adds them to its own once it
	// is loaded, and has no count for season 0 then. No other order does.
	for _, order := range orders[1:5] {
		tvdb := order.Source == core.MetadataTVDB
		id++
		show = f.show(id, order, 1)
		f.canonical(id, storedSeason{0, 2, 2, true}, whole)
		check(fmt.Sprintf("%v, never loaded, beside the catalogue's", order), show, false)
		if l := f.list(show); len(l.Episodes) != 0 {
			t.Errorf("%v, never loaded: %+v", order, l.Episodes)
		}
		f.provided(show, order, whole)
		want, episodes := []core.ListedSeason{one}, 2
		if tvdb {
			want, episodes = []core.ListedSeason{{}, one}, 4
		}
		check(fmt.Sprintf("%v, beside the catalogue's", order), show, true, want...)
		if l := f.list(show); len(l.Episodes) != episodes {
			t.Errorf("%v: %+v", order, l.Episodes)
		}
	}
}

// A TVDB order leaves the headers of its seasons behind. Those TMDB does not
// have are no seasons of its order.
func TestStoredEpisodeListBackFromTVDB(t *testing.T) {
	f := newListFixture(t)
	show := f.show(70, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}, 1)
	f.canonical(70, storedSeason{1, 2, 2, true})
	f.MetadataSources().Register(fourthSeason{})
	if _, err := f.HydrateEpisodeLayout(t.Context(), show); err != nil {
		t.Fatal(err)
	}
	var stubs int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM catalog_titles WHERE key=?`, core.SeasonKey(70, 4)).Scan(&stubs); err != nil || stubs != 1 {
		t.Fatal(stubs, err)
	}
	f.MetadataSources().Register(silentSource{t: t})
	f.orders[show] = tmdbAired
	f.writeGen.Add(1)
	if l := f.list(show); !l.Listed || !slices.Equal(l.Seasons, []core.ListedSeason{{Season: 1, Count: 2, Whole: true}}) {
		t.Fatalf("listed %v %+v", l.Listed, l.Seasons)
	}
}

type fourthSeason struct{ layoutSource }

func (fourthSeason) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	return []core.SeasonSummary{{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "44", Type: core.TypeSeason}, Season: 4, Title: "Season", EpisodeCount: -1}}, nil
}

// An episode has the date the title page shows: the owner's first, then what
// its order says, to the second if it was entered so. A recorded release is
// told apart from it, and a date that cannot be read from none.
func TestStoredEpisodeListDates(t *testing.T) {
	f := newListFixture(t)
	ctx := t.Context()
	locked := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	seen := time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)
	exact := time.Date(2030, 1, 1, 4, 0, 0, 0, time.UTC)
	aired := metadataDate("2025-01-02")
	lock := func(key core.RatingKey, date string) {
		t.Helper()
		if err := f.EditTitle(ctx, key, TitleEdit{Fields: map[string]json.RawMessage{"releaseDate": json.RawMessage(strconv.Quote(date))}}); err != nil {
			t.Fatal(err)
		}
	}
	release := func(key core.RatingKey) {
		if err := f.RecordPlayableEpisode(ctx, key, seen); err != nil {
			t.Fatal(err)
		}
	}
	type row struct {
		date, playable time.Time
		unread, manual bool
	}
	check := func(name string, show core.RatingKey, drawer drawerEpisodes, want ...row) {
		t.Helper()
		l := f.list(show)
		if len(l.Episodes) != len(want) {
			t.Fatalf("%s: %+v", name, l.Episodes)
		}
		for i, e := range l.Episodes {
			if got := (row{e.AirDate, e.PlayableAt, e.Unread, e.Manual}); got != want[i] {
				t.Errorf("%s, episode %d: %+v, want %+v", name, e.Episode, got, want[i])
			}
		}
		if drawer.scope == "" {
			return
		}
		shown, err := f.drawerScheduleRows(ctx, drawer, `SELECT `+scheduleEpisodeCols+` FROM drawer_episodes ORDER BY season,episode`, false)
		if err != nil || len(shown) != len(want) {
			t.Fatalf("%s: %d shown, %v", name, len(shown), err)
		}
		for i, e := range l.Episodes {
			date := e.AirDate
			if date.IsZero() {
				date = e.PlayableAt // the title page shows it as the date
			}
			if !shown[i].Released.IsZero() && !shown[i].Released.Equal(date) || shown[i].Released.IsZero() && !e.AirDate.IsZero() || shown[i].Title != e.Title {
				t.Errorf("%s, episode %d: %v %q, the title page shows %v %q", name, e.Episode, date, e.Title, shown[i].Released, shown[i].Title)
			}
		}
	}

	show := f.show(70, tmdbAired, 1)
	var titles []core.Title
	for n, at := range []time.Time{aired, aired, {}, time.Unix(0, 0).UTC(), {}, aired, aired} {
		titles = append(titles, core.Title{Key: core.EpisodeKey(70, 1, n+1), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: n + 1, Title: "Part", Released: at})
	}
	listShow(t, f.Catalog, titles...)
	f.exec(`INSERT INTO catalog_episode_provider_air(key,air_ts) VALUES(?,?)`, core.EpisodeKey(70, 1, 2), aired.Unix())
	lock(core.EpisodeKey(70, 1, 2), "2030-01-01")
	release(core.EpisodeKey(70, 1, 5))
	if err := f.RecordPlayableEpisode(ctx, core.EpisodeKey(70, 1, 6), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, core.EpisodeKey(70, 1, 7))
	check("TMDB", show, f.canonicalDrawerEpisodes(show), row{date: aired}, row{date: locked}, row{}, row{date: time.Unix(0, 0).UTC()}, row{playable: seen}, row{playable: time.Unix(0, 0).UTC()})
	if e := f.list(show).Episodes[0]; e.Title != "Part" || e.Absolute != 0 {
		t.Errorf("%+v", e)
	}

	dvd := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}
	show = f.show(71, dvd, 1)
	f.provided(show, dvd, storedSeason{1, 4, 0, true})
	for n, date := range []string{"2025-01-02", "2025-01-02", "", ""} {
		f.place(show, dvd, 1, n+1, core.RatingKey(core.AllocatedEpisodeBase+100+int64(n)), date)
	}
	lock(core.RatingKey(core.AllocatedEpisodeBase+101), "2030-01-01")
	release(core.RatingKey(core.AllocatedEpisodeBase + 103))
	l := f.list(show)
	if l.Episodes[0].Title != "Placed" {
		t.Errorf("name %q", l.Episodes[0].Title)
	}
	check("DVD", show, f.providerDrawerEpisodes(show, dvd), row{date: aired}, row{date: locked}, row{}, row{playable: seen})
	f.place(show, dvd, 1, 5, core.RatingKey(core.AllocatedEpisodeBase+110), "2025-13-40")
	// The title page itself fails on this one on PostgreSQL.
	check("DVD, a wrong date", show, drawerEpisodes{}, row{date: aired}, row{date: locked}, row{}, row{playable: seen}, row{unread: true})

	made, err := f.CreateManualTitle(ctx, ManualTitleInput{Type: "show", Title: "Family films", Seasons: []ManualSeasonInput{{
		Number: 1, Title: "Trips", Episodes: []ManualEpisodeInput{{Number: 1, Title: "Train", AirDate: "2030-01-01T04:00:00Z"}, {Number: 2, Title: "Ferry", AirDate: "2025-01-02"}, {Number: 3, Title: "Bus"}},
	}}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("by hand", made.Key, f.providerDrawerEpisodes(made.Key, manualAired), row{date: exact, manual: true}, row{date: aired, manual: true}, row{manual: true})
	if l := f.list(made.Key); !l.Listed || !slices.Equal(l.Seasons, []core.ListedSeason{{Season: 1, Count: 3, Whole: true}}) {
		t.Errorf("by hand: %+v", l.Seasons)
	}
}

// A date the owner locked stays what the owner said, whenever a release is
// recorded and the metadata is loaded again, and so does the lack of one.
func TestStoredEpisodeListKeepsALockedDate(t *testing.T) {
	f := newListFixture(t)
	ctx := t.Context()
	aired := metadataDate("2025-01-02")
	dvd := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}
	id := int64(70)
	for _, order := range []core.EpisodeOrder{tmdbAired, dvd} {
		for _, locked := range []string{"2026-05-04", "1970-01-01", ""} {
			for _, seen := range []time.Time{metadataDate("2026-01-05"), metadataDate("2026-05-04"), metadataDate("2026-09-01")} {
				id++
				show, key := f.show(id, order, 1), core.EpisodeKey(id, 1, 1)
				episode := core.Title{Key: key, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Title: "Part", Released: aired}
				listShow(t, f.Catalog, episode)
				if order == dvd {
					f.provided(show, dvd, storedSeason{1, 1, 0, true})
					f.place(show, dvd, 1, 1, key, "2025-01-02")
				}
				for _, step := range []struct {
					name string
					do   func() error
				}{
					{"locked", func() error {
						return f.EditTitle(ctx, key, TitleEdit{Fields: map[string]json.RawMessage{"releaseDate": json.RawMessage(strconv.Quote(locked))}})
					}},
					{"released", func() error { return f.RecordPlayableEpisode(ctx, key, seen) }},
					{"loaded again", func() error { return f.UpsertDetailedTitles(ctx, []core.Title{episode}) }},
				} {
					if err := step.do(); err != nil {
						t.Fatal(err)
					}
					if e := f.list(show).Episodes[0]; !e.AirDate.Equal(metadataDate(locked)) || e.Unread || step.name != "locked" && !e.PlayableAt.Equal(seen) {
						t.Errorf("%v, locked to %q, seen %v, %s: %+v", order, locked, seen, step.name, e)
					}
				}
			}
		}
	}
}

// The show itself: its facts, and none for one that is not there or that the
// title page would not show.
func TestStoredEpisodeListOfWhichShow(t *testing.T) {
	f := newListFixture(t)
	show := f.show(70, tmdbAired, 1)
	f.exec(`UPDATE catalog_titles SET status='Ended' WHERE key=?`, show)
	if l := f.list(show); l.Show != show || l.Title != "Harbour Lane" || l.Year != 2025 || !l.Ended || l.Order != tmdbAired {
		t.Fatalf("%+v", l)
	}
	f.exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, show)
	for _, key := range []core.RatingKey{show, core.ShowKey(71), core.SeasonKey(70, 1)} {
		if _, err := f.StoredEpisodeList(t.Context(), key); !errors.Is(err, core.ErrNotFound) {
			t.Errorf("%v: %v", key, err)
		}
	}
}

// The list is in the household's order, with the keys that order gives; an
// order nothing was loaded of has no episodes and no seasons. Neither asks
// the provider. A keep of an episode only that order has is found.
func TestStoredEpisodeListFollowsTheOrder(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	c.MetadataSources().Register(silentSource{t: t})
	ctx, show, matched := t.Context(), core.ShowKey(70), core.EpisodeKey(70, 1, 1)
	listShow(t, c, core.Title{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 70, TVDB: 300}, Title: "Harbour Lane"},
		core.Title{Key: core.SeasonKey(70, 1), Type: core.TypeSeason, ShowKey: show, Season: 1, LeafCount: 1, ChildCount: 1},
		core.Title{Key: matched, Type: core.TypeEpisode, IDs: core.IDs{TMDB: 7001}, ShowKey: show, Season: 1, Episode: 1, Released: metadataDate("2025-01-02")})
	dvd := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}
	c.SetEpisodeOrderDefault(func(context.Context, *core.Title) (EffectiveEpisodeOrder, error) {
		return EffectiveEpisodeOrder{LibraryDefault: dvd, LibraryID: 2}, nil
	})
	l, err := c.StoredEpisodeList(ctx, show)
	if err != nil || l.Order != dvd || len(l.Episodes) != 0 || len(l.Seasons) != 0 {
		t.Fatalf("an order that was not loaded: %+v %v", l, err)
	}
	c.MetadataSources().Register(layoutSource{})
	if _, err := c.HydrateEpisodeLayout(ctx, show); err != nil {
		t.Fatal(err)
	}
	c.MetadataSources().Register(silentSource{t: t})
	l, err = c.StoredEpisodeList(ctx, show)
	if err != nil || len(l.Episodes) != 2 || l.Episodes[0].Key != matched || !l.Episodes[1].Key.Allocated() {
		t.Fatalf("%+v %v", l, err)
	}
	if a, b := l.Episodes[0].IDs, l.Episodes[1].IDs; a.TMDB != 7001 || b.TVDB == 0 {
		t.Fatalf("ids %+v, %+v", a, b)
	}
	if !slices.Equal(l.Seasons, []core.ListedSeason{{}, {Season: 1, Count: 2, Whole: true}}) {
		t.Fatalf("seasons %+v", l.Seasons)
	}
	st := keptStore(t, c)
	if _, err := st.Add(ctx, keep.Keep{TitleKey: l.Episodes[1].Key}, keep.Reason{Reason: "owner", Source: "1"}); err != nil {
		t.Fatal(err)
	}
	got, err := keep.Service{Store: st, Episodes: c.StoredEpisodeList}.Preview(ctx, keep.Principal{Owner: true}, show, &keep.Policy{All: true}, nil, 1, 50)
	if err != nil || got.Kept != 1 || got.Episodes[1].Kept == nil || got.Episodes[0].Kept != nil {
		t.Fatalf("%+v %v", got, err)
	}
	// A pass keeps both for the show, by the keys and the numbers of its order.
	kept, err := st.Add(ctx, keep.Keep{TitleKey: show, Scope: keep.ScopeShow, Monitor: []byte(`{"seasons":[1],"future":false}`)}, keep.Reason{Reason: "owner", Source: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if used, done, err := st.ReconcileShow(ctx, kept.ID, c.StoredEpisodeList, 20); err != nil || !done || used != 2 {
		t.Fatalf("%d pages, done %t, %v", used, done, err)
	}
	for i, e := range l.Episodes {
		k, err := st.Find(ctx, e.Key, keep.ScopeTitle, keep.AutoSlot)
		if err != nil {
			t.Fatal(err)
		}
		if reasons, err := st.Reasons(ctx, k.ID); err != nil || keep.ShowOf(reasons) != kept.ID || keep.Listed(reasons) != (i == 1) {
			t.Fatalf("episode %d: %+v %v", i, reasons, err)
		}
	}
}

// between has another connection change the catalogue after the first read.
type between struct {
	identityQueryDB
	change func()
}

func (b *between) after() {
	if b.change != nil {
		b.change()
		b.change = nil
	}
}

func (b *between) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	defer b.after()
	return b.identityQueryDB.QueryRowContext(ctx, query, args...)
}

// A season that is written while the list is read is as it was before: its old
// count beside its new episodes would look whole.
func TestStoredEpisodeListIsOneSnapshot(t *testing.T) {
	var db *sql.DB
	var err error
	if os.Getenv(store.TestPostgresEnv) != "" {
		db = store.OpenTest(t)
	} else if db, err = store.Open(t.Context(), t.TempDir()); err != nil { // several connections
		t.Fatal(err)
	}
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); db.Close() })
	f := &listFixture{Catalog: c, t: t, orders: map[core.RatingKey]core.EpisodeOrder{}}
	show := f.show(1, tmdbAired, 1)
	f.canonical(1, storedSeason{1, 3, 2, true}) // the third is still to come
	title, err := c.bareStoredTitle(t.Context(), show)
	if err != nil {
		t.Fatal(err)
	}
	read := func(db identityQueryDB, change func()) core.EpisodeList {
		t.Helper()
		l, err := c.readEpisodeList(t.Context(), &between{db, change}, title, core.EpisodeList{Show: show, Order: tmdbAired}, true)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	grow := func(episodes int) func() {
		return func() { f.canonical(1, storedSeason{1, episodes, episodes, true}) }
	}
	tx, err := c.beginEpisodeList(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if l := read(tx, grow(4)); len(l.Episodes) != 2 || !slices.Equal(l.Seasons, []core.ListedSeason{{Season: 1, Count: 3}}) {
		t.Fatalf("%d episodes, %+v", len(l.Episodes), l.Seasons)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if l := f.list(show); len(l.Episodes) != 4 || !slices.Equal(l.Seasons, []core.ListedSeason{{Season: 1, Count: 4, Whole: true}}) {
		t.Fatalf("afterwards %d episodes, %+v", len(l.Episodes), l.Seasons)
	}
	// Read one by one they do mix, or this test would show nothing.
	f.exec(`UPDATE catalog_titles SET child_count=5 WHERE key=?`, core.SeasonKey(1, 1))
	if l := read(c.db, grow(6)); len(l.Episodes) != 6 {
		t.Fatalf("without a snapshot %d episodes, %+v", len(l.Episodes), l.Seasons)
	}
}

// A season the provider withdrew leaves episodes without a header behind. The
// title page no longer shows them once the show's own seasons are all there,
// so the list has none of them either; their specials and attached ones stay.
func TestStoredEpisodeListLeavesOutAWithdrawnSeason(t *testing.T) {
	f := newListFixture(t)
	numbers := func(show core.RatingKey) (out []string) {
		for _, e := range f.list(show).Episodes {
			out = append(out, fmt.Sprintf("%dx%d", e.Season, e.Episode))
		}
		return out
	}
	show := f.show(21, tmdbAired, 3)
	f.canonical(21, storedSeason{0, 1, 1, true}, storedSeason{1, 2, 2, true}, storedSeason{2, 1, 1, true}, storedSeason{3, 2, 2, true})
	f.exec(`DELETE FROM catalog_titles WHERE key IN (?,?)`, core.SeasonKey(21, 0), core.SeasonKey(21, 3))
	if got, want := numbers(show), []string{"0x1", "1x1", "1x2", "2x1", "3x1", "3x2"}; !slices.Equal(got, want) {
		t.Errorf("a season short of the show's three: %v, want %v", got, want)
	}

	f.exec(`UPDATE catalog_titles SET child_count=2 WHERE key=?`, show)
	f.exec(`UPDATE catalog_titles SET attached_source=1 WHERE key=?`, core.EpisodeKey(21, 3, 2))
	want := []string{"0x1", "1x1", "1x2", "2x1", "3x2"}
	if got := numbers(show); !slices.Equal(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
	page, err := f.storedShowEpisodes(t.Context(), show)
	if err != nil {
		t.Fatal(err)
	}
	var shown []string
	for _, e := range page {
		shown = append(shown, fmt.Sprintf("%dx%d", e.Season, e.Episode))
	}
	if !slices.Equal(shown, want) {
		t.Errorf("the title page shows %v, want %v", shown, want)
	}
}

// A preview costs the same queries for ten episodes as for a thousand, kept
// ones among them, and writes nothing.
func TestPreviewCostsTheSameForALongShow(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	c.MetadataSources().Register(silentSource{t: t})
	st := keptStore(t, c)
	s := keep.Service{Store: st, Episodes: c.StoredEpisodeList}
	manager := keep.Principal{ID: 3, Role: admins.Role{Permissions: []string{"sources.manage"}}}
	read := func(id int64, episodes int) int64 {
		show := core.ShowKey(id)
		titles := []core.Title{{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: id}, Title: "Harbour Lane", ChildCount: 1},
			{Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ShowKey: show, Season: 1, LeafCount: episodes, ChildCount: episodes}}
		for n := 1; n <= episodes; n++ {
			titles = append(titles, core.Title{Key: core.EpisodeKey(id, 1, n), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: n,
				Title: "Part", Released: metadataDate("2020-01-01")})
		}
		listShow(t, c, titles...)
		for n := 1; n <= episodes; n += 3 {
			if _, err := st.Add(t.Context(), keep.Keep{TitleKey: core.EpisodeKey(id, 1, n)}, keep.Reason{Reason: "owner", Source: "3"}); err != nil {
				t.Fatal(err)
			}
		}
		var queries int64
		for range 2 { // the first read of a database also learns its version
			ctx, stats := store.WithQueryStats(t.Context())
			got, err := s.Preview(ctx, manager, show, &keep.Policy{All: true}, nil, 1, 100)
			if err != nil || got.Included != episodes || got.Total != episodes || got.Kept != (episodes+2)/3 || !got.Complete || got.Episodes[0].Kept == nil || got.Episodes[0].Title != "Part" {
				t.Fatalf("%d episodes: %+v %v", episodes, got.PreviewCounts, err)
			}
			if stats.Writes() != 0 {
				t.Errorf("%d writes", stats.Writes())
			}
			queries = stats.Queries()
		}
		return queries
	}
	if short, long := read(80, 10), read(81, 1000); short != long {
		t.Errorf("%d queries for 10 episodes, %d for 1000", short, long)
	}
}

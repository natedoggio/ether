package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

type keptApp struct {
	*App
	t *testing.T
	n int
}

func newKeptApp(t *testing.T) *keptApp {
	a, err := New(t.Context(), Options{DataDir: t.TempDir(), plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	a.catalog.SetEpisodeOrderDefault(nil)
	a.catalog.SetEpisodeOrderBatchDefault(nil)
	return &keptApp{App: a, t: t}
}

// ownTitle is an episode's title by its TMDB id, the same in every order. It is one word
// without a number, as a title that only counts proves nothing.
func ownTitle(id int64) string {
	return "Story" + strings.Map(func(r rune) rune { return r - '0' + 'a' }, strconv.FormatInt(id, 10))
}

// show stores a show with one whole season, whose episodes have ids.
func (a *keptApp) show(id int64, title string, ids ...int64) *core.Title {
	a.t.Helper()
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, IDs: core.IDs{TMDB: id, TVDB: id}, Title: title, Released: past, ChildCount: 1, LeafCount: len(ids)}
	items := []core.Title{show, {Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ShowKey: show.Key, ShowIDs: show.IDs, Season: 1, ChildCount: len(ids), Title: "Season 1", Released: past}}
	for i, ep := range ids {
		items = append(items, core.Title{Key: core.EpisodeKey(id, 1, i+1), Type: core.TypeEpisode, IDs: core.IDs{TMDB: ep}, ShowKey: show.Key, ShowIDs: show.IDs,
			ShowTitle: title, Season: 1, Episode: i + 1, Title: ownTitle(ep), Released: past})
	}
	if err := a.catalog.UpsertDetailedTitles(a.t.Context(), items); err != nil {
		a.t.Fatal(err)
	}
	return &show
}

// keep keeps key Ready with a torrent of one file, and says whose it is.
func (a *keptApp) keep(key core.RatingKey, name string) keep.Keep {
	a.t.Helper()
	ctx, s := a.t.Context(), a.keepRunner.Store
	a.n++
	hash, file := fmt.Sprintf("%040x", a.n), name+".mkv"
	vk, err := a.vault.Put(ctx, vault.TorrentRecord(core.Release{ID: hash, IndexerID: "i", Name: name, InfoHash: hash, Protocol: core.ProtocolTorrent, Size: 1 << 30},
		[]vault.TorrentFile{{Path: file, Size: 1 << 30}}, nil))
	fail := func(err error) {
		a.t.Helper()
		if err != nil {
			a.t.Fatal(err)
		}
	}
	fail(err)
	k, err := s.Add(ctx, keep.Keep{TitleKey: key, Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"})
	fail(err)
	h, err := s.PutHold(ctx, keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: hash, VaultKey: string(vk), Name: name})
	fail(err)
	fail(s.PutRoute(ctx, keep.Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: hash, Origin: keep.OriginMatched, Status: keep.RoutePresent, SeenAt: time.Now()}))
	t, err := a.catalog.StoredTitle(ctx, key)
	fail(err)
	fail(s.Bind(ctx, keep.Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: key, Revision: 1, HoldID: h.ID, FilePath: file, FileSize: 1 << 30, BoundBy: keep.BoundByMatch, Story: keep.StoryOf(t)}))
	return k
}

// at is where a keep is now, whether it has a copy and whether it is marked.
func (a *keptApp) at(k keep.Keep) string {
	a.t.Helper()
	page, err := a.keepRunner.Store.Page(a.t.Context(), 0, 100, keep.Evidence{Configured: map[string]string{"p": "a"}})
	if err != nil {
		a.t.Fatal(err)
	}
	for _, e := range page.Keeps {
		if e.ID == k.ID {
			return fmt.Sprintf("%d %v %v", e.TitleKey, e.Rows[0].HoldID != 0, e.Rows[0].State.Need == keep.NeedRenumbered)
		}
	}
	return "gone"
}

// want has k at key, with its copy, and marked or not.
func (a *keptApp) want(name string, k keep.Keep, key core.RatingKey, marked bool) {
	a.t.Helper()
	if got, want := a.at(k), fmt.Sprintf("%d true %v", key, marked); got != want {
		a.t.Errorf("%s: %s, want %s", name, got, want)
	}
}

// outside gives a stored episode the ids of the other providers, as opening it
// does.
func (a *keptApp) outside(key core.RatingKey, tvdb int64) {
	a.t.Helper()
	t, err := a.catalog.StoredTitle(a.t.Context(), key)
	if err != nil {
		a.t.Fatal(err)
	}
	t.IDs.TVDB, t.IDs.IMDB = tvdb, fmt.Sprintf("tt%07d", tvdb)
	if err := a.catalog.UpsertDetailedTitles(a.t.Context(), []core.Title{*t}); err != nil {
		a.t.Fatal(err)
	}
}

// A season that is read again gives its keys the new TMDB ids and leaves the
// former episodes' TVDB and IMDb ids beside them. The kept titles go by the
// new ones: none stays on another episode, and none is lost.
func TestKeptEpisodesShiftUnderOldOutsideIDs(t *testing.T) {
	ep := func(n int) core.RatingKey { return core.EpisodeKey(81, 1, n) }
	for _, tc := range []struct {
		name    string
		outside map[int]int64 // TVDB ids by episode
	}{
		{"none", nil},
		{"on the first", map[int]int64{1: 500}},
		{"on the second", map[int]int64{2: 600}},
		{"on both", map[int]int64{1: 500, 2: 600}},
		{"shared by both", map[int]int64{1: 500, 2: 500}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newKeptApp(t)
			a.show(81, "Signal", 50, 60)
			for n, id := range tc.outside {
				a.outside(ep(n), id)
			}
			one, two := a.keep(ep(1), "Signal.S01E01.1080p"), a.keep(ep(2), "Signal.S01E02.1080p")
			a.show(81, "Signal", 99, 50, 60)
			for range 2 {
				if _, _, _, err := a.follower().Check(t.Context(), 0); err != nil {
					t.Fatal(err)
				}
				a.want("the first", one, ep(2), false)
				a.want("the second", two, ep(3), false)
			}
		})
	}
}

// An episode the catalogue has and does not show, as one that is not out yet,
// is still the episode at its number: nobody's press for it is answered with
// the one that is kept there.
func TestKeepOfAHiddenEpisode(t *testing.T) {
	a := newKeptApp(t)
	ctx, key := t.Context(), core.EpisodeKey(81, 1, 1)
	a.show(81, "Signal", 50)
	k := a.keep(key, "Signal.S01E01.1080p")
	a.show(81, "Signal", 99, 50)
	if _, err := a.db.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=? WHERE key=?`, time.Now().Add(48*time.Hour).Unix(), int64(key)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.catalog.Get(ctx, key); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("the catalogue shows it: %v", err)
	}
	if _, err := a.keptService().Keep(ctx, keep.Principal{ID: 2, Owner: true}, key); !errors.Is(err, keep.ErrRenumbered) {
		t.Errorf("a second person's press: %v", err)
	}
	a.want("the first", k, key, false)
}

// follower is what the runner compares with.
func (a *keptApp) follower() keep.Follower {
	return keep.Follower{Store: a.keepRunner.Store, Catalogue: a.keptCatalogue()}
}

// swappedOrder shows the season's two episodes the other way round.
type swappedOrder struct{ toggleTestPluginMetadataSource }

func (*swappedOrder) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	return []core.SeasonSummary{{Season: 1, Title: "Season 1", EpisodeCount: 2}}, nil
}

func (*swappedOrder) Episodes(_ context.Context, _ core.ProviderRef, _ core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	var out []core.EpisodeDetail
	for i, id := range []int64{12, 11} {
		out = append(out, core.EpisodeDetail{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: fmt.Sprint(7000 + id), Type: core.TypeEpisode},
			IDs: core.IDs{TMDB: id, TVDB: 7000 + id}, Season: season, Episode: i + 1, Title: ownTitle(id), AirDate: "2020-01-01"})
	}
	return out, nil
}

// Another episode order gives the kept episodes other numbers under the same
// keys: each still is its episode, keeps its copy, and is asked for by the
// number that chose the file.
func TestKeptEpisodesInAnotherOrder(t *testing.T) {
	a := newKeptApp(t)
	source := &swappedOrder{toggleTestPluginMetadataSource{id: core.MetadataTVDB, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderDVD}}}
	source.enabled.Store(true)
	a.catalog.MetadataSources().Register(source)
	show := a.show(81, "Signal", 11, 12)
	one, two := a.keep(core.EpisodeKey(81, 1, 1), "Signal.S01E01.1080p"), a.keep(core.EpisodeKey(81, 1, 2), "Signal.S01E02.1080p")
	if err := a.SetTitleEpisodeOrder(t.Context(), show.Key, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.catalog.HydrateEpisodeLayout(t.Context(), show.Key); err != nil {
		t.Fatal(err)
	}
	if _, _, wait, err := a.follower().Check(t.Context(), 0); err != nil || wait != 0 {
		t.Fatalf("the check wants another look in %s: %v", wait, err)
	}
	a.want("the first", one, core.EpisodeKey(81, 1, 1), false)
	a.want("the second", two, core.EpisodeKey(81, 1, 2), false)
	if got, err := a.catalog.Get(t.Context(), core.EpisodeKey(81, 1, 1)); err != nil || got.Episode != 2 {
		t.Fatalf("not shown under the other number: %v", err)
	}
	var number string
	if err := a.db.QueryRowContext(t.Context(), `SELECT story_number FROM keep_bindings WHERE keep_id=?`, one.ID).Scan(&number); err != nil || number != "s1e1 abs:1" {
		t.Errorf("chosen as %q, %v", number, err)
	}

	// What is kept by one provider's ids is not told from another's: a season
	// that TMDB shifts meanwhile moves nothing, and nothing is called wrong.
	// Shown in TMDB's order again, both go to where they are.
	a.show(81, "Signal", 99, 11, 12)
	if _, _, wait, err := a.follower().Check(t.Context(), 0); err != nil || wait != 0 {
		t.Fatalf("the check wants another look in %s: %v", wait, err)
	}
	a.want("the first, meanwhile", one, core.EpisodeKey(81, 1, 1), false)
	a.want("the second, meanwhile", two, core.EpisodeKey(81, 1, 2), false)
	if err := a.catalog.SetEpisodeOrder(t.Context(), show.Key, core.EpisodeOrder{}); err != nil {
		t.Fatal(err)
	}
	a.show(81, "Signal", 99, 11, 12)
	if _, _, _, err := a.follower().Check(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	a.want("the first, in the first order again", one, core.EpisodeKey(81, 1, 2), false)
	a.want("the second, in the first order again", two, core.EpisodeKey(81, 1, 3), false)
}

// On a show that another provider numbers, a key is that provider's episode.
// TMDB putting an episode in front of its own season writes other TMDB ids
// beside the provider's: the kept titles stay with the provider's episodes.
func TestKeptEpisodesOfAnotherProvidersShow(t *testing.T) {
	a := newKeptApp(t)
	source := &swappedOrder{toggleTestPluginMetadataSource{id: core.MetadataTVDB, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderDVD}}}
	source.enabled.Store(true)
	a.catalog.MetadataSources().Register(source)
	show := a.show(81, "Signal", 11, 12)
	if err := a.SetTitleEpisodeOrder(t.Context(), show.Key, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.catalog.HydrateEpisodeLayout(t.Context(), show.Key); err != nil {
		t.Fatal(err)
	}
	one, two := a.keep(core.EpisodeKey(81, 1, 1), "Signal.S01E02.1080p"), a.keep(core.EpisodeKey(81, 1, 2), "Signal.S01E01.1080p")
	a.show(81, "Signal", 99, 11, 12)
	// The row this is about: ids of two episodes on one key, and the
	// provider's own decides.
	l, err := a.keptCatalogue().Show(t.Context(), show.Key)
	if e := l.Episodes[core.EpisodeKey(81, 1, 2)]; err != nil || e.ID != 7012 || e.By != core.MetadataTVDB || l.By != core.MetadataTVDB || l.Keyed || !l.Whole[1] {
		t.Fatalf("the show has %+v, %v", l, err)
	}
	for range 2 {
		if _, _, wait, err := a.follower().Check(t.Context(), 0); err != nil || wait != 0 {
			t.Fatalf("the check wants another look in %s: %v", wait, err)
		}
		a.want("the first", one, core.EpisodeKey(81, 1, 1), false)
		a.want("the second", two, core.EpisodeKey(81, 1, 2), false)
	}
}

// dvdOrder swaps the season's first two episodes and adds one no other
// provider knows, which gets a key of its own.
type dvdOrder struct{ swappedOrder }

func (*dvdOrder) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	return []core.SeasonSummary{{Season: 1, Title: "Season 1", EpisodeCount: 3}}, nil
}

func (d *dvdOrder) Episodes(ctx context.Context, ref core.ProviderRef, order core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	out, err := d.swappedOrder.Episodes(ctx, ref, order, season)
	return append(out, core.EpisodeDetail{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "7099", Type: core.TypeEpisode}, IDs: core.IDs{TVDB: 7099}, Season: season, Episode: 3, Title: "Bonus", AirDate: "2020-01-01"}), err
}

// The matcher, Play and the daily check read an episode in
// different ways. They must agree on which one it is, or a right copy is
// marked: with an ordinary episode, one shown in another order, and one that only
// that order has.
func TestKeptEpisodeReadersAgree(t *testing.T) {
	a := newKeptApp(t)
	ctx := t.Context()
	source := &dvdOrder{swappedOrder{toggleTestPluginMetadataSource{id: core.MetadataTVDB, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderDVD}}}}
	source.enabled.Store(true)
	a.catalog.MetadataSources().Register(source)
	plain, ordered := a.show(81, "Signal", 11, 12), a.show(92, "Noise", 11, 12)
	if err := a.SetTitleEpisodeOrder(ctx, ordered.Key, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.catalog.HydrateEpisodeLayout(ctx, ordered.Key); err != nil {
		t.Fatal(err)
	}
	c := a.keptCatalogue()
	allocated := 0
	for _, show := range []*core.Title{plain, ordered} {
		l, err := c.Show(ctx, show.Key)
		if err != nil || len(l.Episodes) == 0 || !l.Whole[1] || l.Keyed != (show == plain) {
			t.Fatalf("%s: %+v, %v", show.Title, l, err)
		}
		for key, e := range l.Episodes {
			if key.Allocated() {
				allocated++
			}
			stories, err := c.Stories(ctx, []core.RatingKey{key})
			if err != nil {
				t.Fatal(err)
			}
			stored, err := a.catalog.StoredTitle(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			got, err := a.catalog.Get(ctx, key) // the matcher's and Play's
			if err != nil {
				t.Fatal(err)
			}
			for name, s := range map[string]keep.Story{"the daily read": stories[key].Story, "the stored title": keep.StoryOf(stored), "the title": keep.StoryOf(got)} {
				if same, _ := s.Same(e); !same || !s.SameNumber(e) || s.By != l.By {
					t.Errorf("%s, %d: the show has %+v, %s %+v", show.Title, key, e, name, s)
				}
			}
			if stories[key].Show != show.Key {
				t.Errorf("%d is of %d", key, stories[key].Show)
			}
			a.keep(key, fmt.Sprintf("%s.S01E%02d.1080p", show.Title, e.Episode))
		}
	}
	if allocated == 0 {
		t.Fatal("no episode has a key of its own")
	}
	bindings := func() (out string) {
		rows, err := a.db.QueryContext(ctx, `SELECT title_key,revision,COALESCE(hold_id,0) FROM keep_bindings ORDER BY title_key`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var key, revision, hold int64
			if err := rows.Scan(&key, &revision, &hold); err != nil {
				t.Fatal(err)
			}
			out += fmt.Sprintln(key, revision, hold)
		}
		return out
	}
	before := bindings()
	f, shows := a.follower(), 0
	show := f.Catalogue.Show
	f.Catalogue.Show = func(ctx context.Context, key core.RatingKey) (keep.Layout, error) {
		shows++
		return show(ctx, key)
	}
	for range 2 {
		if _, _, _, err := f.Check(ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	if now := bindings(); now != before || shows != 0 {
		t.Errorf("the check read %d shows and changed\n%sto\n%s", shows, before, now)
	}
}

// What the check asks the catalogue does not grow with the number of shows.
func TestStoredStoriesReads(t *testing.T) {
	a := newKeptApp(t)
	source := &swappedOrder{toggleTestPluginMetadataSource{id: core.MetadataTVDB, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderDVD}}}
	source.enabled.Store(true)
	a.catalog.MetadataSources().Register(source)
	var keys []core.RatingKey
	for show := range int64(40) {
		s := a.show(100+show, fmt.Sprint("Show ", show), 1000+show*10, 1001+show*10, 1002+show*10)
		if show == 0 {
			if err := a.catalog.SetEpisodeOrder(t.Context(), s.Key, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}); err != nil {
				t.Fatal(err)
			}
		}
		for e := 1; e <= 3; e++ {
			keys = append(keys, core.EpisodeKey(100+show, 1, e))
		}
	}
	read := func(keys []core.RatingKey) int64 {
		ctx, stats := store.WithQueryStats(t.Context())
		got, err := a.keptCatalogue().Stories(ctx, keys)
		if err != nil || len(got) != len(keys) {
			t.Fatalf("%d stories of %d, %v", len(got), len(keys), err)
		}
		return stats.Queries()
	}
	few, many := read(keys[:6]), read(keys)
	t.Logf("%d statements for 2 shows, %d for 40", few, many)
	if many > few || many > 6 {
		t.Errorf("%d statements for 2 shows, %d for 40", few, many)
	}
	if err := a.catalog.UpsertDetailedTitles(t.Context(), []core.Title{{Key: core.MovieKey(4), Type: core.TypeMovie, IDs: core.IDs{TMDB: 4}, Title: "Static", Year: 1999}}); err != nil {
		t.Fatal(err)
	}
	got, err := a.keptCatalogue().Stories(t.Context(), append(keys[3:5:5], core.EpisodeKey(999, 1, 1), core.ShowKey(100), core.MovieKey(3), core.MovieKey(4)))
	if s := got[keys[4]]; err != nil || len(got) != 2 || s.Show != core.ShowKey(101) || s.Story != (keep.Story{By: core.MetadataTMDB, ID: 1011, Season: 1, Episode: 2}) {
		t.Errorf("%+v, %v", got, err)
	}
}

package app

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/vault"
)

// packIndex is a source that lists one season pack for episode 2 alone, as an
// add-on does: with the file of that episode.
type packIndex struct {
	row      core.Release
	searches []int
	last     func() // called when it is asked for episode 3
}

func (x *packIndex) Search(_ context.Context, q core.SearchRequest) ([]core.Release, error) {
	if x.searches = append(x.searches, q.Episode); q.Episode != 2 {
		if q.Episode == 3 && x.last != nil {
			x.last()
		}
		return nil, nil
	}
	return []core.Release{x.row}, nil
}
func (*packIndex) Name() string { return "packs" }
func (*packIndex) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, core.ErrSourceUnavailable
}

func heldTitle(ep int) string {
	words := []string{"Harbour", "Night", "Lanterns", "Winter", "Crossing", "Stone", "Letters", "River", "Glass", "Morning"}
	return fmt.Sprintf("The %s %s of %s", words[ep%10], words[ep/10%10], words[ep/100%10])
}

// heldShow is a stored show whose every request fails the test, and a
// resolver over it with an own library.
func heldShow(t *testing.T, episodes int, index *packIndex) (*App, []core.RatingKey) {
	t.Helper()
	ctx := t.Context()
	db := store.OpenTest(t)
	show, past := core.ShowKey(1396), time.Now().Add(-1000*time.Hour).Unix()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO catalog_titles(key,type,tmdb_id,tvdb,title,sort_title,year,released_ts,browsable,detail) VALUES(?,'show',1396,81189,'Boundary Bay','Boundary Bay',2011,?,1,1)`, int64(show), past)
	exec(`INSERT INTO catalog_titles(key,type,tmdb_id,show_key,show_tmdb,show_title,season,title,sort_title,released_ts,browsable,detail,leaf_count) VALUES(?,'season',5,?,1396,'Boundary Bay',1,'Season 1','s',?,0,1,?)`, int64(core.SeasonKey(1396, 1)), int64(show), past, episodes)
	var keys []core.RatingKey
	for ep := 1; ep <= episodes; ep++ {
		key := core.EpisodeKey(1396, 1, ep)
		keys = append(keys, key)
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,show_key,show_tmdb,show_title,season,episode,title,sort_title,released_ts,runtime_sec,browsable,detail) VALUES(?,'episode',?,?,1396,'Boundary Bay',1,?,?,'e',?,2900,0,1)`, int64(key), 100+ep, int64(show), ep, heldTitle(ep), past)
	}
	cfg := config.Defaults(t.TempDir())
	a := &App{db: db}
	a.tmdb = tmdb.New("fixture", quietLog(), tmdb.WithMaxRetries(0), tmdb.WithTestTransport(keepTransport(func(r *http.Request) (*http.Response, error) {
		t.Errorf("request to %s", r.URL.Path)
		return nil, core.ErrSourceUnavailable
	})))
	t.Cleanup(a.tmdb.Close)
	var err error
	if a.catalog, err = catalog.New(db, a.tmdb, cfg.Catalog, quietLog()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.catalog.Close)
	if a.vault, err = vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}); err != nil {
		t.Fatal(err)
	}
	a.resolver = resolver.New(index, nil, db, cfg, resolver.Options{Vault: a.vault, SeriesNamesake: a.seriesNamesake, SeriesYearConflict: a.seriesYearConflict, VerifyTitleIDs: a.verifyTitleIDs,
		LocalSeasonSplit: a.catalog.LocalReleaseSeasonSplit, EpisodeIdentity: a.catalog.EpisodeIdentity, BroadcastEpisodes: a.catalog.BroadcastEpisodes, SpecialTitles: a.cachedSpecialTitles})
	t.Cleanup(func() { _ = a.resolver.Close() })
	return a, keys
}

func heldRow() core.Release {
	return core.Release{ID: "pack", IndexerID: "idx", Name: "Boundary.Bay.S01.1080p.WEB-DL.H264-GRP", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent, Size: 9 << 30}
}

// The stored catalogue alone is enough to judge a held season pack for each
// of a show's episodes, right after a start as well: no request is made.
func TestHeldPackJudgedFromStoredCatalogue(t *testing.T) {
	ctx := t.Context()
	index := &packIndex{}
	a, want := heldShow(t, 3, index)
	show := core.ShowKey(1396)
	episodes, err := a.showEpisodes(ctx, show)
	if err != nil || !slices.Equal(episodes, want) {
		t.Fatalf("episodes %v, %v; want %v", episodes, err, want)
	}
	for ep, key := range want {
		title, err := a.catalog.CachedTitle(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if title.EpisodeShowKey() != show {
			t.Fatalf("show of %d is %d", key, title.EpisodeShowKey())
		}
		rows, err := a.resolver.RankHeldForKeep(ctx, title, core.KeepAsker{Profile: "1080p"}, []core.Release{heldRow()})
		if err != nil || len(rows) != 1 || rows[0].Target == nil || rows[0].Target.Episode != ep+1 || rows[0].Target.PackID != "pack" {
			t.Fatalf("episode %d: %+v, %v", ep+1, rows, err)
		}
	}
	if len(index.searches) != 0 {
		t.Fatalf("searched for %v", index.searches)
	}
}

// The real catalogue, resolver, library, matcher and runner: one search for
// one episode, and every other due one that the pack has takes its own file.
// The source named the searched episode's file, which has no number; episode 3
// is not in the pack, does not get that file and searches.
func TestHeldPackServesDueEpisodes(t *testing.T) {
	const episodes = 6
	index := &packIndex{row: heldRow()}
	index.row.FileName = "Pilot.mkv"
	a, keys := heldShow(t, episodes, index)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	index.last = stop // its job is the last one
	files := []debrid.KeepFile{{Path: "Season 1/Pilot.mkv", Size: 1 << 30, Selected: true}}
	for ep := 1; ep <= episodes; ep++ {
		if ep != 2 && ep != 3 {
			files = append(files, debrid.KeepFile{Path: fmt.Sprintf("Season 1/Boundary.Bay.S01E%02d.%s.1080p.mkv", ep, strings.ReplaceAll(heldTitle(ep), " ", ".")), Size: 1<<30 + int64(ep)<<12, Selected: true})
		}
	}
	s := keep.NewStore(a.db, nil)
	kept, asked := map[int]keep.Keep{}, 0
	for _, ep := range []int{2, 1, 4, 5, 6, 3} {
		k, err := s.Add(ctx, keep.Keep{TitleKey: keys[ep-1], Profile: "1080p"}, keep.Reason{Reason: "owner"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}); err != nil {
			t.Fatal(err)
		}
		kept[ep] = k
	}
	c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
	runner.Runner{Store: s, Enabled: func() bool { return true }, Cluster: c, NewPass: func(leader *keep.Store) runner.Step {
		return match.Sources{Title: a.catalog.CachedTitle, Search: a.resolver.SearchForKeep, Vault: a.vault,
			Inventories: func(context.Context) []debrid.KeepInventory {
				return []debrid.KeepInventory{{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred",
					Items: map[string][]debrid.KeepItem{index.row.InfoHash: {{ID: "item", State: debrid.ObservedFinished}}},
					Files: func(context.Context, string, string) ([]debrid.KeepFile, error) { asked++; return files, nil }}}
			},
			RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil },
			RankHeld:       a.resolver.RankHeldForKeep, Episodes: a.showEpisodes,
		}.LeaderPass(leader)
	}}.Run(ctx)
	for ep, k := range kept {
		b, err := s.Bindings(t.Context(), k.ID)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(files, func(f debrid.KeepFile) bool { return strings.Contains(f.Path, fmt.Sprintf("E%02d.", ep)) })
		want := ""
		if ep == 2 {
			want = files[0].Path
		} else if i >= 0 {
			want = files[i].Path
		}
		if len(b) != 1 || b[0].FilePath != want || (b[0].HoldID != 0) != (want != "") {
			t.Errorf("episode %d: %+v, want %q", ep, b, want)
		}
	}
	if !slices.Equal(index.searches, []int{2, 3}) || asked != 1 {
		t.Errorf("searched for %v, asked for the files %d times", index.searches, asked)
	}
}

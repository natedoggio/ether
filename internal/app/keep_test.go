package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// Kept shows wait while a live server does not know them: one of an older
// version, or one that does not say what it knows.
func TestKeptShowsKnown(t *testing.T) {
	node := func(version int, live bool) cluster.Node {
		return cluster.Node{Live: live, Migrations: map[string]int{"keep": version}}
	}
	for _, tc := range []struct {
		name  string
		nodes []cluster.Node
		want  bool
	}{
		{"alone", []cluster.Node{node(keep.ShowStep, true)}, true},
		{"a newer one", []cluster.Node{node(keep.ShowStep, true), node(keep.ShowStep+9, true)}, true},
		{"an older one", []cluster.Node{node(keep.ShowStep, true), node(keep.ShowStep-1, true)}, false},
		{"one that says nothing", []cluster.Node{node(keep.ShowStep, true), {Live: true}}, false},
		{"an older one that is gone", []cluster.Node{node(keep.ShowStep, true), node(3, false)}, true},
	} {
		if got := nodesKnow(tc.nodes, keep.ShowStep); got != tc.want {
			t.Errorf("%s: %t", tc.name, got)
		}
	}
	if v := store.KnownMigrations()["keep"]; v < keep.ShowStep {
		t.Fatalf("this server reports keep/%d", v)
	}
}

func TestKeepStartup(t *testing.T) {
	ctx := t.Context()
	a, err := New(ctx, Options{DataDir: t.TempDir(), plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if !a.debrid.KeepProtectionInstalled() {
		t.Fatal("missing Keep protection")
	}
	r := a.keepRunner
	if r.Store == nil || r.Cluster != a.cluster || r.NewPass == nil || r.NewPass(r.Store) == nil || r.Reconcile == nil || r.Reconcile.Credentials == nil || r.Reconcile.Observe == nil || r.Reconcile.Evidence == nil || r.Reconcile.Removals == nil || r.Shows == nil || r.Shows.Episodes == nil {
		t.Fatal("missing Keep sources or reconciliation")
	}
	if known, err := r.Shows.Known(ctx); err != nil || !known {
		t.Fatalf("a server alone does not know kept shows: %v", err)
	}
	if _, err := r.Shows.Episodes(ctx, core.ShowKey(424242)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("episodes of an unknown show: %v", err)
	}
	// The Kept API writes through the runner's own store and reads current credentials.
	kept := a.keptService()
	if kept == nil || kept.Store != r.Store || kept.ProfileFor == nil || kept.Titles == nil || kept.Episodes == nil || kept.Configured == nil || kept.Configured() == nil {
		t.Fatal("Kept API not on the runner's store")
	}
	if kept.Season == nil || kept.EpisodeNumbers == nil || kept.ReviewSeason == nil || kept.HeldOn == nil || kept.PackEpisodes == nil {
		t.Fatal("no season search")
	}
	// An ordinary viewer's watchlist is for whoever may see it, the owner's is not.
	for id, role := range map[int64]string{81: "owner", 82: "viewer"} {
		if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,active,is_owner,created_at,updated_at) VALUES(?,?,?,1,?,0,0)`, id, id, role, store.BoolInt(role == "owner")); err != nil {
			t.Fatal(err)
		}
		if may := kept.MayTarget(ctx, id, true); may != (role == "viewer") {
			t.Errorf("the watchlist of the %s: %t", role, may)
		}
	}
	if _, err := kept.ProfileFor(ctx, 0, core.MovieKey(424242)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("profile of an unknown title: %v", err)
	}
	// The Ready record reads the same credentials, builds in the
	// background and shows on the status page.
	if a.keepMirror == nil || a.keepMirror.Configured == nil || a.keepMirror.Configured() == nil {
		t.Fatal("Ready record not built with Keep credentials")
	}
	// Its hooks are on the store before anything runs: a write now is heard.
	before := a.keepMirror.Status().Pending
	if _, err := r.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(424243)}, keep.Reason{Reason: "owner", Source: "test"}); err != nil {
		t.Fatal(err)
	}
	if a.keepMirror.Status().Pending <= before {
		t.Fatal("a write before the record ran was not heard")
	}
	// A start that has not settled holds up neither the record nor the
	// first build of the kept list.
	a.settled = make(chan struct{})
	run := a.keptRecord()
	if run == nil || a.keepMirror.Settled == nil {
		t.Fatal("no Ready record loop")
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); run(runCtx) }()
	deadline := time.Now().Add(30 * time.Second)
	for !a.keepMirror.Status().Built {
		if time.Now().After(deadline) {
			t.Fatalf("Ready record not built: %+v", a.keepMirror.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// That read also built the kept list, with the catalogue's own tables.
	for {
		list, err := kept.Query(ctx, keep.Principal{Owner: true}, keep.ListQuery{}, 1, 10, keep.Evidence{Configured: kept.Configured()})
		if err == nil && list.Total == 1 && len(list.Keeps) == 1 {
			break
		}
		if err != nil && !errors.Is(err, keep.ErrPending) || time.Now().After(deadline) {
			t.Fatalf("the kept list: %+v, %v", list, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if kept.Tracks == nil {
		t.Fatal("no probes for the kept files")
	}
	stop()
	<-done
	if st, ok := a.keepStatus(ctx).(map[string]any); !ok || st["ready"] == nil {
		t.Fatalf("status %v", a.keepStatus(ctx))
	}
	// A standalone server gets copies for Keep on accounts of these kinds, by adds or as they
	// serve them; with no account configured nothing wakes.
	st := a.keepStatus(ctx).(map[string]any)
	if adds, ok := st["adds"].(keepAddStatus); !ok || !slices.Equal(adds.Kinds, []string{"realdebrid", "torbox", "alldebrid", "premiumize", "offcloud", "debridge", "easydebrid"}) || adds.Clustered || adds.Available || adds.Providers == nil {
		t.Fatalf("adds status %+v", st["adds"])
	}
	if r.AddsOn == nil || r.AddsOn() {
		t.Fatal("Keep adds available with no account")
	}
	// An enabled Real-Debrid account takes them: the status says so.
	a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}}})
	if adds := a.keepStatus(ctx).(map[string]any)["adds"].(keepAddStatus); !adds.Available || !r.AddsOn() {
		t.Fatalf("an enabled Real-Debrid account: %+v", adds)
	}
	a.debrid.UpdateConfig(config.Debrid{})
	// Before any leader runs, a removal can name a queue entry as its item.
	_, err = a.db.ExecContext(ctx, `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,item_id,queue_id,authorized_at,read_at,updated_at)
 VALUES ('d','p','torbox','account','fp','content','new',1,1,1,'own','install','other','pending','item','queue',1,1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, claim string
		want      bool
	}{
		{"item", "other", true}, {"queue", "other", true}, {"item", "own", false}, {"unknown", "other", false},
	} {
		got, err := a.keepProtected(ctx, debrid.KeepRemoval{ProviderID: "p", ItemID: tc.id, ClaimID: tc.claim})
		if err != nil || got != tc.want {
			t.Errorf("%+v: protected=%v, err=%v", tc, got, err)
		}
	}
}

func TestKeepProtectionPendingIndex(t *testing.T) {
	for _, version := range []int{5, 8} {
		a := &App{db: store.OpenTest(t)}
		a.initKeep("")
		ctx := t.Context()
		if _, err := a.db.ExecContext(ctx, `UPDATE schema_migrations SET component='pending' WHERE component='keep' AND version=?`, version); err != nil {
			t.Fatal(err)
		}
		item := debrid.KeepRemoval{ProviderID: "p", ItemID: "item"}
		if held, err := a.keepProtected(ctx, item); !held && err == nil {
			t.Errorf("allowed before keep/%d", version)
		}
		if _, err := a.db.ExecContext(ctx, `UPDATE schema_migrations SET component='keep' WHERE component='pending' AND version=?`, version); err != nil {
			t.Fatal(err)
		}
		if held, err := a.keepProtected(ctx, item); held || err != nil {
			t.Errorf("kept after keep/%d: %v", version, err)
		}
	}
}

// A burst of changes is one event at once and one for the rest, a change
// after a pause is told at once, and nothing is told without a change.
func TestKeptEventsAreJoined(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		var change func()
		removed := false
		var told atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			announceChanges(ctx, func(fn func()) func() { change = fn; return func() { removed = true } }, func() { told.Add(1) })
		}()
		synctest.Wait()
		expect := func(when string, want int32) {
			t.Helper()
			synctest.Wait()
			if got := told.Load(); got != want {
				t.Fatalf("%s: told %d times, want %d", when, got, want)
			}
		}
		change()
		expect("first change", 1)
		for range 100 {
			change()
		}
		expect("burst", 1)
		time.Sleep(keptEventEvery)
		expect("after the burst", 2)
		time.Sleep(time.Hour)
		expect("quiet", 2)
		change()
		expect("next change", 3)
		stop()
		<-done
		if !removed {
			t.Fatal("still subscribed")
		}
	})
}

// Copies are shown on the first service in the order Ether uses them; without
// the debrid service no account is known, rather than none configured.
func TestKeptAccounts(t *testing.T) {
	a, err := New(t.Context(), Options{DataDir: t.TempDir(), plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Debrid.Providers = []config.DebridProvider{{ID: "later", Kind: config.DebridRealDebrid, APIKey: "k", Priority: 2}, {ID: "first", Kind: config.DebridAllDebrid, APIKey: "k", Priority: 1}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := a.keptAccounts()
	if len(got.Services) != 3 || got.Services[0].ProviderID != "first" || got.Services[1].ProviderID != "later" || got.Services[2].ProviderID != keep.UsenetProvider || got.Configured == nil {
		t.Fatalf("%+v", got)
	}
	if got := (&App{}).keptAccounts(); got.Configured != nil {
		t.Fatalf("%+v", got)
	}
}

// Keep is built before the resolver and the debrid service are. A lost copy comes
// to its turn on a server built as production is, which asks both of them.
func TestLostCopyOnABuiltServer(t *testing.T) {
	ctx := t.Context()
	a, err := New(ctx, Options{DataDir: t.TempDir(), plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}}})
	st, credential := a.keepRunner.Store, a.debrid.KeepCredentials()["rd"]
	if credential == "" {
		t.Fatal("no account")
	}
	must(st.RememberAccount(ctx, "rd", credential, "account", func() bool { return true }))
	key, content := core.MovieKey(424244), strings.Repeat("ab", 20)
	k, err := st.Add(ctx, keep.Keep{TitleKey: key}, keep.Reason{Reason: "owner", Source: "1"})
	must(err)
	h, err := st.PutHold(ctx, keep.Hold{ReleaseID: "r", Protocol: core.ProtocolTorrent, ContentKey: content, Name: "Film.2160p", Size: 9})
	must(err)
	must(st.PutRoute(ctx, keep.Route{HoldID: h.ID, ProviderID: "rd", AccountFP: "account", ItemID: "i", Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}}))
	must(st.Bind(ctx, keep.Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: key, Revision: 1, HoldID: h.ID, ReleaseID: "r", BoundBy: keep.BoundByMatch, FilePath: "Film.mkv", FileSize: 9}))
	_, err = a.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone',gone_at=1`)
	must(err)
	_, _, err = st.FindLosses(ctx, 0)
	must(err)
	due, err := st.DueLosses(ctx, 9)
	must(err)
	if len(due) != 1 {
		t.Fatalf("%d losses are due", len(due))
	}
	begun, err := st.RepairTorrent(ctx, due[0])
	must(err)
	jobs, err := st.Jobs(ctx, k.ID)
	must(err)
	if !begun || len(jobs) != 1 {
		t.Fatalf("began %t: %+v", begun, jobs)
	}
	if ok, err := st.RepairClaimed(ctx, jobs[0], false); err != nil || !ok {
		t.Errorf("claimed %t, %v", ok, err)
	}
	// The debrid service is asked: the account is switched off.
	a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "test-key-123"}}})
	if ok, err := st.RepairClaimed(ctx, jobs[0], false); err != nil || ok {
		t.Errorf("switched off: claimed %t, %v", ok, err)
	}
}

// The scheduled reader records a copy under a new id only while it can ask
// for a removal of it: production must supply that check.
func TestKeepReconcileChecksRemovals(t *testing.T) {
	if r := (&App{debrid: &debrid.Service{}}).keepReconcile(); r.Observe == nil || r.RemovalStarted == nil {
		t.Fatal("the account reader has no removal check")
	}
}

type movedSeasonSource struct{ toggleTestPluginMetadataSource }

func (*movedSeasonSource) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	return []core.SeasonSummary{{Season: 1, EpisodeCount: 1}, {Season: 2, EpisodeCount: 1}}, nil
}

func (*movedSeasonSource) Episodes(_ context.Context, _ core.ProviderRef, _ core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	id := int64(1000 + season)
	return []core.EpisodeDetail{{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: fmt.Sprint(id), Type: core.TypeEpisode},
		IDs: core.IDs{TMDB: id}, Season: season, Episode: 1, Title: "Episode", AirDate: "2020-01-01"}}, nil
}

// A season search finds the episodes of a season by the order the show is set
// to: there the second episode is the first of season 2, and its title says so
// as well, while its key stays that of season 1.
func TestKeepEpisodeNumbers(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) { cfg.Catalog.TMDBDisabled = true })
	ctx := t.Context()
	a.catalog.SetEpisodeOrderDefault(nil)
	a.catalog.SetEpisodeOrderBatchDefault(nil)
	source := &movedSeasonSource{toggleTestPluginMetadataSource{id: core.MetadataTVDB, name: "Fixture", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderDVD}}}
	source.enabled.Store(true)
	a.catalog.MetadataSources().Register(source)
	show, ids, past := core.ShowKey(71), core.IDs{TMDB: 71, TVDB: 321}, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	first, second := core.EpisodeKey(71, 1, 1), core.EpisodeKey(71, 1, 2)
	items := []core.Title{{Key: show, Type: core.TypeShow, IDs: ids, Title: "Harbour", Released: past},
		{Key: core.SeasonKey(71, 1), Type: core.TypeSeason, ShowKey: show, ShowIDs: ids, Season: 1, Released: past}}
	for n, key := range []core.RatingKey{first, second} {
		items = append(items, core.Title{Key: key, Type: core.TypeEpisode, IDs: core.IDs{TMDB: int64(1001 + n)}, ShowKey: show, ShowIDs: ids, Season: 1, Episode: n + 1, Title: "Episode", Released: past})
	}
	if err := a.catalog.UpsertDetailedTitles(ctx, items); err != nil {
		t.Fatal(err)
	}
	if got, err := a.episodeNumbers(ctx, show); err != nil || got[first] != (core.EpisodeNumber{Season: 1, Episode: 1}) || got[second] != (core.EpisodeNumber{Season: 1, Episode: 2}) {
		t.Fatalf("in the order of the keys %v, %v", got, err)
	}
	if err := a.catalog.SetEpisodeOrder(ctx, show, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.catalog.HydrateEpisodeLayout(ctx, show); err != nil {
		t.Fatal(err)
	}
	title, err := a.catalog.Get(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.episodeNumbers(ctx, show); err != nil || got[first] != (core.EpisodeNumber{Season: 1, Episode: 1}) || got[second] != (core.EpisodeNumber{Season: 2, Episode: 1}) || title.Season != 2 {
		t.Fatalf("in the show's order %v, the title says %d, %v", got, title.Season, err)
	}
}

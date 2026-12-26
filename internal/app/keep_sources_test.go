package app

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/usenet"
)

// The titles of a list that wait for a source are due once anything of the indexers, or of
// who may use them, was changed; not because the server starts or something else was saved.
func TestSourcesEditedForKeep(t *testing.T) {
	limited := func(n int) config.Config {
		return config.Config{Indexers: []config.Indexer{{ID: "a", Protocol: "torrent", Enabled: true, DailyLimit: n}}}
	}
	narrowed := limited(5)
	narrowed.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: &core.ReleaseSources{From: core.SourcesDebrid}}}
	further := limited(5)
	further.Keep.Versions = []config.KeepVersion{{ID: "v_1", Name: "Far", Profile: "HD", Sources: &core.ReleaseSources{From: core.SourcesUsenet}}}
	following := limited(5)
	following.Keep.Versions = []config.KeepVersion{{ID: "v_1", Name: "Far", Profile: "HD"}}
	other := limited(5)
	other.Keep.Enabled = true
	for name, tc := range map[string]struct {
		start, before []config.Config // start: before there are add-ons
		providers     bool            // and then others for Usenet
		due           bool
	}{
		"a start": {}, "something else": {before: []config.Config{other}},
		"a start with an add-on": {start: []config.Config{{}}},
		"a limit":                {before: []config.Config{limited(9)}, due: true}, "what Keep may use": {before: []config.Config{narrowed}, due: true},
		"what a further version may use": {before: []config.Config{further}, due: true},
		"a further version as at home":   {before: []config.Config{following}},
		"a limit, since the start":       {start: []config.Config{{}}, before: []config.Config{limited(9)}, due: true},
		"the providers":                  {before: []config.Config{limited(5)}, providers: true, due: true},
	} {
		db := store.OpenTest(t)
		a := &App{db: db, keepRunner: runner.Runner{Store: keep.NewStore(db, nil)}, indexers: newznab.NewManager(nil, nil, newznab.Options{})}
		later := time.Now().Add(time.Hour).UnixMilli()
		for _, q := range []string{`INSERT INTO keep_walks(source,by_id,created_at,total) VALUES('',1,1,?)`, `INSERT INTO keep_walk_titles(source,title_key,due_at) VALUES('',5,?)`} {
			if _, err := a.db.ExecContext(t.Context(), q, later); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range tc.start {
			a.keptSources(c)
		}
		a.extendRT = &extendRuntime{}
		for _, c := range tc.before {
			a.keptSources(c)
		}
		if tc.providers {
			a.fetcher = usenet.New([]config.UsenetProvider{{Name: "p", Host: "news.invalid", Enabled: true}}, usenet.Options{MinIdle: -1})
			defer a.fetcher.Close()
		}
		a.keptSources(limited(5))
		var at int64
		if err := a.db.QueryRowContext(t.Context(), `SELECT due_at FROM keep_walk_titles`).Scan(&at); err != nil || (at != later) != tc.due {
			t.Errorf("%s: due at %d, want it now: %v: %v", name, at, tc.due, err)
		}
		a.indexers.Close()
	}
}

// What kept titles can be looked for at is an indexer that is there, on or off, with what
// it has that something here takes, and for the profiles that may use it.
func TestAloneSourceForKeep(t *testing.T) {
	a := newKeptApp(t)
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Quality.Profiles = []core.QualityProfile{{Name: "HD"}, {Name: "4K", Sources: &core.ReleaseSources{Indexers: []string{"chosen"}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rows := []config.Indexer{{ID: "torrents", Protocol: "torrent", Enabled: true, DailyLimit: 20}, {ID: "news", Name: "News", UnlimitedDailyLimit: true, Enabled: true},
		{ID: "off", Protocol: "torrent", DailyLimit: 20}, {ID: "chosen", Enabled: true, OnlyWhereChosen: true, DailyLimit: 20}, {ID: "own", Kind: config.IndexerKindAddon, Plugin: "own", OwnLibrary: true, Enabled: true}}
	if err := a.cfg.Update(func(c *config.Config) error { c.Indexers = slices.Clone(rows); return nil }); err != nil {
		t.Fatal(err)
	}
	a.indexers.Reload(rows)
	for _, providers := range []bool{false, true} {
		if providers {
			a.fetcher = usenet.New([]config.UsenetProvider{{Name: "p", Host: "news.invalid", Enabled: true}}, usenet.Options{MinIdle: -1})
			defer a.fetcher.Close()
		}
		for _, tc := range []struct {
			row              int
			want             keep.OneSource
			hd, fourK, saved bool
		}{
			{0, keep.OneSource{ID: "torrents", Name: "torrents", On: true, Day: 5, Limited: true}, true, false, true},
			{1, keep.OneSource{ID: "news", Name: "News", On: true, NZBs: providers}, true, false, true},
			{2, keep.OneSource{ID: "off", Name: "off", Day: 5, Limited: true}, true, false, true},
			{3, keep.OneSource{ID: "chosen", Name: "chosen", On: true, Day: 5, Limited: true, NZBs: providers}, false, true, true},
			{4, keep.OneSource{}, false, false, false},
		} {
			got, err := a.aloneSource(t.Context(), rows[tc.row].ID)
			if !tc.saved {
				if !errors.Is(err, keep.ErrSourceGone) {
					t.Errorf("%s: %+v, %v", rows[tc.row].ID, got, err)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			unsaved := a.unsavedSource(t.Context(), rows[tc.row])
			for _, is := range []keep.OneSource{got, unsaved} {
				hd, fourK, none := is.MayAsk(core.KeepAsker{Profile: "HD"}), is.MayAsk(core.KeepAsker{Profile: "4K"}), is.MayAsk(core.KeepAsker{Profile: "not there"})
				if is.MayAsk = nil; is.Name == "" {
					is.Name = is.ID
				}
				if !reflect.DeepEqual(is, tc.want) || hd != tc.hd || fourK != tc.fourK || none {
					t.Errorf("%s, providers %v: %+v for HD %v, 4K %v", rows[tc.row].ID, providers, is, hd, fourK)
				}
			}
		}
	}
}

// A source is gone only once neither the settings nor the plugins have it. One that is
// switched off is off, one that the search has not heard of yet says so, and one that cannot
// be read is an error, as is one that a server of several does not have: a list there waits.
func TestAloneSourceIsThereOffOrGone(t *testing.T) {
	a := newKeptApp(t)
	ctx, mgr := t.Context(), a.pluginsRT.mgr
	fail := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	install := func(id, limits string) {
		t.Helper()
		raw := fmt.Sprintf(`{"id":%q,"version":"1.0.0","name":"Source","description":"Lists titles","ether":{"protocol":1,"kind":"source","summary":"Lists titles","capabilities":["stream_source"],"runtime":{"kind":"hosted","entry":"plugin.js"},"contributes":{"source":{"class":"indexer","limits":%s}}}}`, id, limits)
		p, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(raw), Files: map[string][]byte{"plugin.js": []byte(`function handle() { return {status:200,body:{status:"ok",ok:true,streams:[]}} }`)}})
		fail(err)
		_, err = mgr.Install(ctx, p, plugins.InstallOptions{AcceptAddedPermissions: true})
		fail(err)
	}
	install("community.example.few", `{"dailySearches":20}`)
	install("community.example.one", `{"searchPerHour":1}`)
	few, one := config.PluginIndexerID("community.example.few"), config.PluginIndexerID("community.example.one")
	own := func(rows ...config.Indexer) {
		t.Helper()
		fail(a.cfg.Update(func(c *config.Config) error { c.Indexers = rows; return nil }))
	}
	type said struct {
		on, unheard, limited bool
		day                  int
		gone                 bool
	}
	is := func(step, id string, want said) {
		t.Helper()
		s, err := a.aloneSource(ctx, id)
		if got := (said{s.On, s.Unheard, s.Limited, s.Day, errors.Is(err, keep.ErrSourceGone)}); got != want || err != nil && !want.gone {
			t.Errorf("%s: %s is %+v, %v, want %+v", step, id, got, err, want)
		}
	}
	heard := func() { a.indexers.Reload(a.addonIndexers(ctx, a.cfg.Read())) }

	own(config.Indexer{ID: "ix", Enabled: true, DailyLimit: 20})
	heard()
	is("there", "ix", said{on: true, limited: true, day: 5})
	is("there", few, said{on: true, limited: true, day: 5})
	is("there", one, said{on: true, limited: true})
	is("never there", "another", said{gone: true})

	own(config.Indexer{ID: "ix", DailyLimit: 20}, config.Indexer{ID: "new", Enabled: true, DailyLimit: 40})
	fail(mgr.SetEnabled(ctx, "community.example.few", false))
	a.indexers.Reload([]config.Indexer{{ID: "ix", DailyLimit: 20}})
	is("off", "ix", said{limited: true, day: 5})
	is("off", few, said{limited: true, day: 5})
	is("not heard of yet", "new", said{on: true, unheard: true, limited: true, day: 10})

	// The page starts a search right after it saved, however far this server is with that.
	own(config.Indexer{ID: "quick", Enabled: true, DailyLimit: 20})
	if s, err := a.aloneSource(ctx, "quick"); err != nil || !s.On {
		t.Errorf("saved a moment ago: %+v, %v", s, err)
	}

	own()
	fail(mgr.Remove(ctx, "community.example.few", false))
	is("removed", "ix", said{gone: true})
	is("removed", few, said{gone: true})

	// Another server saved it a moment ago.
	backend, dir := &frontendSharedConfig{}, t.TempDir()
	fail(a.cfg.AttachShared(ctx, backend, config.SharedOptions{PollInterval: -1}))
	fail(config.InstallCredentialKey(dir, a.cfg.CredentialKey()))
	peer, err := config.Open(dir)
	fail(err)
	defer peer.Close()
	fail(peer.AttachShared(ctx, backend, config.SharedOptions{PollInterval: -1, NoSeed: true}))
	fail(peer.Update(func(c *config.Config) error {
		c.Indexers = []config.Indexer{{ID: "late", DailyLimit: 20}}
		return nil
	}))
	unknown := func(step string) {
		t.Helper()
		before := a.cfg.SharedVersion()
		_, err := a.aloneSource(ctx, "late")
		if err == nil || errors.Is(err, keep.ErrSourceGone) || a.cfg.SharedVersion() != before {
			t.Errorf("%s: %v, and the settings are of %d, before %d", step, err, a.cfg.SharedVersion(), before)
		}
	}
	unknown("saved by another server")
	fail(a.cfg.RefreshShared(ctx)) // as it does by itself
	is("heard of", "late", said{limited: true, day: 5})
	own()
	unknown("removed, or not heard of yet")

	stopped, stop := context.WithCancel(ctx)
	stop()
	if _, err := a.aloneSource(stopped, one); err == nil || errors.Is(err, keep.ErrSourceGone) {
		t.Errorf("it cannot be read: %v", err)
	}
}

// Keep is told of a source once a profile may use it, so that a setting which lets one in
// wakes the seasons that had nobody to ask, as a new indexer does.
func TestSourcesForKeep(t *testing.T) {
	c := config.Config{Indexers: []config.Indexer{{ID: "a", Protocol: "torrent", Enabled: true}, {ID: "chosen", Protocol: "torrent", Enabled: true, OnlyWhereChosen: true},
		{ID: "off", Protocol: "torrent"}, {ID: "news", Enabled: true}, {ID: "links", Kind: config.IndexerKindAddon, Plugin: "links", Enabled: true},
		{ID: "prowlarr-7", Protocol: "torrent", Enabled: true}, {ID: "own", Kind: config.IndexerKindAddon, Plugin: "own", OwnLibrary: true, Enabled: true}}}
	c.Quality.Profiles = []core.QualityProfile{{Name: "HD"}, {Name: "4K", Sources: &core.ReleaseSources{Indexers: []string{"chosen"}}}}
	of := func(m *newznab.Manager, adds, nzbs bool) string {
		by := map[string][]string{}
		for as, ids := range sourcesForKeep(c, m, adds, nzbs) {
			by[strings.TrimSpace(as.Version+" "+as.Profile)] = ids
		}
		return fmt.Sprint(by)
	}
	limit := func(s *core.ReleaseSources) {
		c.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: s}}
	}
	for _, tc := range []struct {
		keep        *core.ReleaseSources
		prowlarrOff bool
		want        string
		nzbs        string // while Keep saves NZBs
	}{
		{nil, false, "map[4K:[chosen] HD:[a links prowlarr-7]]", "map[4K:[chosen] HD:[a links prowlarr-7 news]]"},
		{nil, true, "map[4K:[chosen] HD:[a links]]", "map[4K:[chosen] HD:[a links news]]"},
		{&core.ReleaseSources{Indexers: []string{"chosen"}}, false, "map[4K:[chosen] HD:[chosen]]", "map[4K:[chosen] HD:[chosen]]"},
		{&core.ReleaseSources{From: core.SourcesDebrid}, false, "map[4K:[chosen] HD:[a links prowlarr-7]]", "map[4K:[chosen] HD:[a links prowlarr-7]]"},
		{&core.ReleaseSources{From: core.SourcesUsenet}, false, "map[4K:[] HD:[]]", "map[4K:[] HD:[news]]"}, // of an add-on only NZBs
		{&core.ReleaseSources{From: core.SourcesUsenet, Indexers: []string{"links"}}, false, "map[4K:[] HD:[]]", "map[4K:[] HD:[]]"},
		{&core.ReleaseSources{Indexers: []string{"off"}}, false, "map[4K:[] HD:[]]", "map[4K:[] HD:[]]"},
	} {
		limit(tc.keep)
		c.Prowlarr.Disabled = tc.prowlarrOff
		m := newznab.NewManager(nil, c.EffectiveIndexers(), newznab.Options{})
		for nzbs, want := range map[bool]string{false: tc.want, true: tc.nzbs} {
			if got := of(m, true, nzbs); got != want {
				t.Errorf("with %+v, NZBs %t: %s, want %s", tc.keep, nzbs, got, want)
			}
		}
		m.Close()
	}
	// Without an account a source of torrents is none, unless nothing is saved either: then it
	// is not what is missing.
	limit(nil)
	m := newznab.NewManager(nil, c.EffectiveIndexers(), newznab.Options{})
	defer m.Close()
	if usenet, neither := of(m, false, true), of(m, false, false); usenet != "map[4K:[] HD:[news]]" || neither != "map[4K:[chosen] HD:[a links prowlarr-7]]" {
		t.Errorf("Usenet alone: %s, neither: %s", usenet, neither)
	}
	// A further version has its own, also with a profile that the first one has too.
	c.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: &core.ReleaseSources{From: core.SourcesDebrid}},
		{ID: "v_as", Profile: "HD"}, {ID: "v_news", Profile: "HD", Sources: &core.ReleaseSources{From: core.SourcesUsenet}}, {ID: "v_all", Profile: "HD", Sources: &core.ReleaseSources{}}, {ID: "v_one", Profile: "4K", Sources: &core.ReleaseSources{Indexers: []string{"chosen"}}}}
	if got, want := of(m, true, true), "map[4K:[chosen] HD:[a links prowlarr-7] v_all HD:[a links prowlarr-7 news] v_as HD:[a links prowlarr-7] v_news HD:[news] v_one 4K:[chosen]]"; got != want {
		t.Errorf("with further versions %s, want %s", got, want)
	}
}

// What a list may ask in a day is told for the versions that it is for, and an indexer that
// is looked at by itself may be asked for those that may use it.
func TestSharesOfVersions(t *testing.T) {
	a := newKeptApp(t)
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Quality.Profiles = []core.QualityProfile{{Name: "HD"}}
		c.Indexers = []config.Indexer{{ID: "open", Protocol: "torrent", Enabled: true, DailyLimit: 20}, {ID: "chosen", Protocol: "torrent", Enabled: true, OnlyWhereChosen: true, DailyLimit: 20}}
		c.Keep.Versions = []config.KeepVersion{{ID: "v_1", Name: "Far", Profile: "HD", Sources: &core.ReleaseSources{Indexers: []string{"chosen"}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.indexers.Reload(a.cfg.Read().Indexers)
	first, far, gone := core.KeepAsker{Profile: "HD"}, core.KeepAsker{Version: "v_1", Profile: "HD"}, core.KeepAsker{Version: "v_gone", Profile: "HD"}
	for _, tc := range []struct {
		of   []core.KeepAsker
		want string
	}{{nil, "chosen open"}, {[]core.KeepAsker{first}, "open"}, {[]core.KeepAsker{far}, "chosen"}, {[]core.KeepAsker{first, far}, "chosen open"}} {
		shares, err := a.keptListShares(t.Context(), tc.of...)
		var got []string
		for _, s := range shares {
			got = append(got, s.ID)
		}
		if slices.Sort(got); err != nil || strings.Join(got, " ") != tc.want {
			t.Errorf("for %v: %v, want %s, %v", tc.of, got, tc.want, err)
		}
	}
	for id, may := range map[string][]core.KeepAsker{"open": {first, gone}, "chosen": {far}} {
		s, err := a.aloneSource(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, as := range []core.KeepAsker{first, far, gone} {
			if s.MayAsk(as) != slices.Contains(may, as) {
				t.Errorf("%s for %+v: %v", id, as, s.MayAsk(as))
			}
		}
	}
}

// keepShow has the leader's store keep a show with all of its episodes.
func (a *keptApp) keepShow(show *core.Title) *keep.Store {
	a.t.Helper()
	ctx := a.t.Context()
	if _, err := a.keptService().KeepShow(ctx, keep.Principal{ID: 1, Owner: true}, show.Key, nil); err != nil {
		a.t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,1,'n',1) ON CONFLICT(id) DO UPDATE SET epoch=1,node_id='n'`); err != nil {
		a.t.Fatal(err)
	}
	leader := a.keepRunner.Store.AsLeader("n", 1)
	for done := false; !done; {
		k, err := leader.Find(ctx, show.Key, keep.ScopeShow, keep.AutoSlot)
		if err != nil {
			a.t.Fatal(err)
		}
		if _, done, err = leader.ReconcileShow(ctx, k.ID, a.catalog.StoredEpisodeList, 50); err != nil {
			a.t.Fatal(err)
		}
	}
	return leader
}

// Keep's own store asks the settings of this server: a season that no profile has a source
// for says so, and no search is begun for it.
func TestSeasonOfAnAppWithoutSources(t *testing.T) {
	a := newKeptApp(t)
	ctx, leader := t.Context(), a.keepShow(a.show(5, "Harbour", 51, 52))
	term := a.keepRunner.Seasons.Term(leader)
	term.AddsOn, term.Takers = func() bool { return true }, nil // else it waits for an account first
	for did, turns := true, 0; did; turns++ {
		var err error
		if did, _, err = term.Next(ctx); err != nil || turns > 20 {
			t.Fatal(turns, err)
		}
	}
	waits, searches := "", 0
	if err := a.db.QueryRowContext(ctx, `SELECT waits,(SELECT COUNT(*) FROM keep_season_searches) FROM keep_seasons WHERE season=1`).Scan(&waits, &searches); err != nil || waits != keep.SeasonWaitsNoSource || searches != 0 {
		t.Errorf("waits for %q after %d searches, %v", waits, searches, err)
	}
}

// It asks them too whether a lost episode may take an NZB. Where its profile has no indexer
// of these, the season alone sees to it, though the household saves NZBs.
func TestLostEpisodeOfAnAppWithoutNZBs(t *testing.T) {
	a := newKeptApp(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, st := t.Context(), a.keepShow(a.show(5, "Harbour", 51))
	a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}}})
	credential := a.debrid.KeepCredentials()["rd"]
	must(st.RememberAccount(ctx, "rd", credential, "account", func() bool { return true }))
	st.IndexList(func() keep.ListAccounts {
		return keep.ListAccounts{Configured: map[string]string{"rd": credential, keep.UsenetProvider: "set"}}
	})
	k, err := st.Find(ctx, core.EpisodeKey(5, 1, 1), keep.ScopeTitle, keep.AutoSlot)
	must(err)
	h, err := st.PutHold(ctx, keep.Hold{ReleaseID: "r", Protocol: core.ProtocolTorrent, ContentKey: strings.Repeat("ab", 20), Name: "Harbour.S01E01", Size: 9})
	must(err)
	must(st.PutRoute(ctx, keep.Route{HoldID: h.ID, ProviderID: "rd", AccountFP: "account", ItemID: "i", Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}}))
	must(st.Bind(ctx, keep.Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, ReleaseID: "r", BoundBy: keep.BoundByMatch, FilePath: "e.mkv", FileSize: 9}))
	_, err = a.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone',gone_at=1`)
	must(err)
	_, _, err = st.FindLosses(ctx, 0)
	must(err)
	// What was lost is not to be had there any more.
	_, err = a.db.ExecContext(ctx, `UPDATE keep_losses SET why='another',due=0`)
	must(err)
	due, err := st.DueLosses(ctx, 9)
	must(err)
	if len(due) != 1 {
		t.Fatalf("%d losses are due", len(due))
	}
	_, err = st.RepairTorrent(ctx, due[0])
	must(err)
	var why string
	var jobs int
	must(a.db.QueryRowContext(ctx, `SELECT why,(SELECT COUNT(*) FROM keep_jobs) FROM keep_losses`).Scan(&why, &jobs))
	if why != "another" || jobs != 0 {
		t.Errorf("%d jobs, the loss says %q", jobs, why)
	}
}

// What a search for a kept title asks and goes by has a name of its own: another source,
// key, provider or profile changes it, and any other setting does not.
func TestKeptSearches(t *testing.T) {
	is := func(change func(*config.Config), providers string) string {
		c := config.Config{Indexers: []config.Indexer{{ID: "a", Enabled: true, APIKey: "key"}}, Quality: config.Quality{Profiles: []core.QualityProfile{{Name: "HD"}}},
			Keep: config.Keep{Versions: []config.KeepVersion{{ID: config.KeepVersionHousehold}, {ID: "v_1", Name: "Phones", Profile: "HD"}}}}
		change(&c)
		return keptSearches(c, providers)
	}
	same := is(func(*config.Config) {}, "set")
	for _, tc := range []struct {
		name      string
		change    func(*config.Config)
		providers string
		other     bool
	}{
		{"nothing", func(*config.Config) {}, "set", false},
		{"another setting", func(c *config.Config) { c.Catalog.ShowUpcomingMovies = true }, "set", false},
		{"a source", func(c *config.Config) { c.Indexers = append(c.Indexers, config.Indexer{ID: "b", Enabled: true}) }, "set", true},
		{"its key", func(c *config.Config) { c.Indexers[0].APIKey = "other" }, "set", true},
		{"a profile", func(c *config.Config) { c.Quality.Profiles[0].AllowedQualities = []string{"WEBDL-720p"} }, "set", true},
		{"the Usenet providers", func(*config.Config) {}, "others", true},
		{"what a version is called", func(c *config.Config) { c.Keep.Versions[0].Name, c.Keep.Versions[1].Name = "Home", "Tablets" }, "set", false},
		{"where its copies come from", func(c *config.Config) { c.Keep.Versions[1].Sources = &core.ReleaseSources{From: core.SourcesUsenet} }, "set", true},
	} {
		if got := is(tc.change, tc.providers); (got != same) != tc.other {
			t.Errorf("%s: another one %t, want %t", tc.name, got != same, tc.other)
		}
	}
}

// The first edit after the server started has the leader wake whom it can help.
func TestFirstEditAfterAStart(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Keep.Enabled, c.Availability.Monitor = true, false // to begin to watch feeds is another wake
		c.Indexers = []config.Indexer{{ID: "news", Name: "News", URL: "https://news.invalid", APIKey: "test-key-123", Enabled: true, DailyGrabs: 10}}
	})
	woken := 0
	defer a.keepRunner.Store.OnChange(func(context.Context) { woken++ })()
	for i, limit := range []int{20, 20, 10} {
		if err := a.cfg.Update(func(c *config.Config) error { c.Indexers[0].DailyGrabs = limit; return nil }); err != nil {
			t.Fatal(err)
		}
		if want := 1 + i/2; woken != want {
			t.Errorf("edit %d: the leader was woken %d times, want %d", i, woken, want)
		}
	}
}

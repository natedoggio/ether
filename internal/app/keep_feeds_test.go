package app

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// pageFeed is an indexer's feed with one page.
type pageFeed struct {
	page []core.Release
	gone bool
}

func (f *pageFeed) FeedSources() []core.ReleaseFeed {
	if f.gone {
		return nil
	}
	return []core.ReleaseFeed{{ID: "idx", Name: "Fake", Generation: "one", Protocol: core.ProtocolTorrent, Supported: true, SinglePage: true}}
}

func (f *pageFeed) Recent(context.Context, string, int, int) ([]core.Release, error) {
	return slices.Clone(f.page), nil
}

// A page that a feed brought answers for a season, through the real
// availability, catalogue and resolver. The index and the metadata provider fail
// the test if anything is asked of them.
func TestFeedPageAnswersForASeason(t *testing.T) {
	index := &packIndex{}
	a, keys := heldShow(t, 3, index)
	ctx := t.Context()
	cfg := config.Defaults(t.TempDir())
	cfg.Availability.Monitor, cfg.Availability.Verify = true, false
	row := func(id, name string) core.Release {
		return core.Release{ID: id, IndexerID: "idx", Indexer: "Fake", Name: name, InfoHash: fmt.Sprintf("%040x", len(name)*1000+len(id)), Protocol: core.ProtocolTorrent, Size: 3 << 30, PubDate: time.Now()}
	}
	single, pack := row("a", "Boundary.Bay.S01E02.1080p.WEB-DL.H264-GRP"), row("bb", "Boundary.Bay.S01.1080p.WEB-DL.H264-GROUP")
	pack.Size, pack.Private = 9<<30, true
	feed := &pageFeed{page: []core.Release{single, pack, row("ccc", "Another.Show.S01E02.1080p.WEB-DL.H264-GRP"), row("dddd", "Boundary.Bay.S02E01.1080p.WEB-DL.H264-GRP")}}
	av, err := availability.New(availability.Deps{DB: a.db, Config: func() config.Config { return cfg }, Feeds: feed, Catalog: a.catalog, Validator: a.resolver, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(av.Close)
	a.availability = av
	if cfg.Availability.Monitor = false; a.keptFeeds() != nil {
		t.Error("feeds that nobody watches")
	}
	cfg.Availability.Monitor = true
	if feed.gone = true; a.keptFeeds() != nil {
		t.Error("feeds of no source")
	}
	feed.gone = false
	feeds := a.keptFeeds()
	var asks []core.KeepSeasonEpisode
	for _, key := range keys {
		title, err := a.catalog.CachedTitle(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		asks = append(asks, core.KeepSeasonEpisode{Title: title, KeepAsker: core.KeepAsker{Profile: "1080p"}})
	}
	ask := func() []core.KeepSeasonReview {
		t.Helper()
		got, err := feeds.FedReleases(ctx, asks, time.Now(), func() bool { return false })
		if err != nil || len(got) != len(asks) {
			t.Fatalf("%d answers: %v", len(got), err)
		}
		return got
	}
	for i, r := range ask() {
		if r.Err != nil || len(r.Eligible) != 0 {
			t.Errorf("before the feed is read episode %d has %+v", i+1, r)
		}
	}
	if err := av.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	// To a server that has not seen the page the pack is private too, however it asks.
	t.Cleanup(core.ForgetPrivateHashes)
	a.debrid = &debrid.Service{}
	for name, ask := range map[string]func() (bool, error){
		"what is stored":  func() (bool, error) { return a.storedPrivate(ctx, pack.InfoHash, "other") },
		"a leader's term": func() (bool, error) { err := a.noteStoredPrivate(ctx); return core.PrivateHashSeen(pack.InfoHash), err },
	} {
		core.ForgetPrivateHashes()
		if private, err := ask(); err != nil || !private || core.PrivateHashSeen(single.InfoHash) {
			t.Errorf("by %s the pack is private: %v, %v", name, private, err)
		}
	}
	for i, r := range ask() {
		want := 1 // the pack
		if i == 1 {
			want = 2
		}
		if r.Err != nil || len(r.Eligible) != want || !r.Ranked {
			t.Fatalf("episode %d has %+v", i+1, r)
		}
		for _, rel := range r.Eligible {
			if rel.Private != (rel.Name == pack.Name) || rel.PubDate.IsZero() || rel.IndexerID != "idx" {
				t.Errorf("episode %d: %+v", i+1, rel)
			}
			if rel.Name == pack.Name && (rel.Target == nil || rel.Target.Episode != i+1) {
				t.Errorf("the pack's target for episode %d is %+v", i+1, rel.Target)
			}
		}
	}
	news, err := feeds.Since(ctx, core.FeedMark{First: time.Now().Add(-time.Hour)}, 10)
	if err != nil || len(news) != 4 {
		t.Errorf("%d new rows, %v", len(news), err)
	}
	if len(index.searches) != 0 {
		t.Errorf("searched for %v", index.searches)
	}
}

// Keep's leader is told that feeds brought rows, and nobody in a household without
// Keep.
func TestFeedsBroughtTellsTheLeader(t *testing.T) {
	solo := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "a", Name: "a"}}, nil)
	told := make(chan struct{}, 9)
	defer solo.Subscribe(runner.FeedTopic, func([]byte) { told <- struct{}{} })()
	a := &App{cluster: solo, log: quietLog()}
	a.feedsBrought(t.Context())
	a.keepRunner.Store = &keep.Store{}
	a.feedsBrought(t.Context())
	select {
	case <-told:
	case <-time.After(10 * time.Second):
		t.Fatal("nobody was told")
	}
	if len(told) != 0 {
		t.Error("told without Keep, too")
	}
}

// Films from the feed's rows to the add, through the real availability, catalogue,
// resolver, runner and matcher. One is out: it was searched for once, in vain, and
// waits. Nobody searches for the others before their home release, and of those a
// dated copy is taken from 14 days before it, or if no date is known, and never a
// recording from a cinema.
func TestFeedPageGetsAFilm(t *testing.T) {
	index := &packIndex{}
	a, _ := heldShow(t, 1, index)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	now := time.Now()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// A film is out in cinemas and, if home is not 0, at home so many days from now.
	film := func(id int64, title string, cinema time.Time, home int) core.RatingKey {
		key := core.MovieKey(id)
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,imdb,title,sort_title,year,released_ts,runtime_sec,browsable,detail) VALUES(?,'movie',?,?,?,?,?,?,6600,1,1)`, int64(key), id, fmt.Sprintf("tt%07d", id), title, title, cinema.Year(), cinema.Unix())
		exec(`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',3,?)`, int64(key), cinema.Unix())
		at := int64(0)
		if home != 0 {
			at = now.AddDate(0, 0, home).Unix()
			exec(`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',4,?)`, int64(key), at)
		}
		exec(`INSERT INTO catalog_home_release(key,checked,earliest_ts,theatrical) VALUES(?,1,?,1)`, int64(key), at)
		return key
	}
	cinema := now.AddDate(0, 0, -60)
	name := func(title, rest string) string { return fmt.Sprintf("%s.%d.%s", title, cinema.Year(), rest) }
	var err error
	if a.cfg, err = config.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.Availability.Monitor = true; return nil }); err != nil {
		t.Fatal(err)
	}
	a.log, a.cluster = quietLog(), cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
	feed := &pageFeed{}
	row := func(id, name string) *core.Release {
		n := len(feed.page) + 1
		feed.page = append(feed.page, core.Release{ID: id, IndexerID: "idx", Indexer: "Fake", Name: name, InfoHash: fmt.Sprintf("%040x", n), Protocol: core.ProtocolTorrent, Size: 6 << 30, PubDate: now})
		return &feed.page[n-1]
	}
	row("cam", "Glass.Harbour.2011.HDCAM.x264-GRP")
	// Named by the year of its festival, so the ID that the source gives decides.
	out := row("out", "Glass.Harbour.2009.1080p.WEB-DL.H264-GRP")
	out.Private, out.TitleIDs = true, core.IDs{IMDB: "tt0000077"}
	row("year", "Glass.Harbour.1987.1080p.WEB-DL.H264-GRP")
	row("another", "Another.Harbour.2011.1080p.WEB-DL.H264-GRP")
	row("too early", name("Paper.Meadow", "1080p.WEB-DL.H264-GRP"))
	row("recording", name("Copper.Tide", "HDCAM.x264-GRP"))
	row("undated", name("Copper.Tide", "1080p.WEB-DL.H264-GRP")).PubDate = time.Time{}
	row("another cam", name("Winter.Signal", "HDCAM.x264-GRP"))
	row("early", name("Winter.Signal", "1080p.WEB-DL.H264-GRP"))
	row("first", name("Quiet.Lantern", "1080p.WEB-DL.H264-GRP"))
	// By their keys, for that is the order in which they are looked at.
	films := []struct {
		key  core.RatingKey
		want string // what is sent for it
		job  keep.Job
	}{
		{key: film(71, "Paper Meadow", cinema, 20)},
		{key: film(72, "Copper Tide", cinema, 10)},
		{key: film(73, "Winter Signal", cinema, 10), want: "early"},
		{key: film(74, "Quiet Lantern", cinema, 0), want: "first"},
		{key: film(77, "Glass Harbour", time.Date(2011, 5, 1, 0, 0, 0, 0, time.UTC), 0), want: "out"},
	}
	if a.availability, err = availability.New(availability.Deps{DB: a.db, Config: func() config.Config { c := a.cfg.Read(); c.Availability.Verify = false; return c }, Feeds: feed, Catalog: a.catalog, Validator: a.resolver, Logger: quietLog(),
		FeedsBrought: a.feedsBrought}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.availability.Close)

	s := keep.NewStore(a.db, nil)
	for i, f := range films {
		k, err := s.Add(ctx, keep.Keep{TitleKey: f.key, Profile: "1080p"}, keep.Reason{Reason: "owner"})
		if err != nil {
			t.Fatal(err)
		}
		if films[i].job, err = s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}); err != nil {
			t.Fatal(err)
		}
	}
	var sent []core.Release
	a.keepRunner = runner.Runner{Store: s, Cluster: a.cluster, Enabled: func() bool { return true }, AddsOn: func() bool { return true },
		Seasons: &runner.Seasons{Term: func(leader *keep.Store) *keep.Seasons {
			return &keep.Seasons{Store: leader, AddsOn: func() bool { return true }, Takers: func() []string { return []string{"cred"} }, Feeds: a.keptFeeds}
		}},
		NewPass: func(leader *keep.Store) runner.Step {
			return match.Sources{Title: a.catalog.CachedTitle, Search: a.resolver.SearchForKeep, Offered: a.resolver.OfferedForKeep, Home: a.homeRules, Vault: a.vault, InstallID: "local",
				Inventories: func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred", Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return nil, debrid.ErrFilesIncomplete
					}}}
				},
				Claim: func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
					return debrid.KeepClaim{}, false, nil
				},
				RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil },
				Add: func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					if err := q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: "cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}); err != nil {
						return debrid.KeepReceipt{}, err
					}
					sent = append(sent, q.Release)
					return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
				},
			}.LeaderPass(leader)
		}}
	ended := make(chan struct{})
	go func() { defer close(ended); a.keepRunner.Run(ctx) }()
	defer func() { stop(); <-ended }()
	comesTo := func(outcomes ...keep.JobOutcome) {
		t.Helper()
		var got []keep.JobOutcome
		for ; ctx.Err() == nil; time.Sleep(10 * time.Millisecond) {
			got = got[:0]
			for _, f := range films {
				if j, err := s.Job(ctx, f.job.ID); err == nil && j.Status == keep.JobParked {
					got = append(got, j.Outcome)
				}
			}
			if slices.Equal(got, outcomes) {
				return
			}
		}
		for _, f := range films {
			j, err := s.Job(t.Context(), f.job.ID)
			t.Logf("%+v, %v", j, err)
		}
		t.Fatalf("they do not come to %q", outcomes)
	}
	comesTo(keep.JobUnreleased, keep.JobUnreleased, keep.JobUnreleased, keep.JobUnreleased, keep.JobNoRelease)
	if err := a.availability.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	comesTo(keep.JobUnreleased, keep.JobUnreleased, keep.JobDownloading, keep.JobDownloading, keep.JobDownloading)
	stop()
	<-ended
	var got, want []string
	for _, r := range sent {
		if got = append(got, r.ID); r.Private != (r.ID == "out") {
			t.Errorf("sent %+v", r)
		}
	}
	for _, f := range films {
		if f.want != "" {
			want = append(want, f.want)
		}
	}
	if !slices.Equal(got, want) || len(index.searches) != 1 {
		t.Errorf("sent %q, want %q, after %d searches", got, want, len(index.searches))
	}
}

// A film and an episode that have their copies get the better release of a feed's page,
// through the real availability, catalogue, resolver, runner and matcher: one add each,
// one after the other, and no search. The film that has as good a copy gets none.
func TestFeedPageBettersACopy(t *testing.T) {
	index := &packIndex{}
	a, episodes := heldShow(t, 1, index)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().AddDate(-2, 0, 0)
	film := func(id int64, title string) core.RatingKey {
		key := core.MovieKey(id)
		_, err := a.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,year,released_ts,runtime_sec,browsable,detail) VALUES(?,'movie',?,?,?,2011,?,6600,1,1)`, int64(key), id, title, title, past.Unix())
		must(err)
		return key
	}
	var err error
	a.cfg, err = config.Open(t.TempDir())
	must(err)
	must(a.cfg.Update(func(c *config.Config) error { c.Availability.Monitor, c.Keep.Enabled = true, true; return nil }))
	a.log, a.cluster = quietLog(), cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
	feed := &pageFeed{}
	for i, name := range []string{"Glass.Harbour.2011.480p.WEB-DL.H264-GRP", "Glass.Harbour.2011.1080p.WEB-DL.H264-GRP", "Paper.Meadow.2011.1080p.WEB-DL.H264-GRP", "Boundary.Bay.S01E01.1080p.WEB-DL.H264-GRP"} {
		feed.page = append(feed.page, core.Release{ID: fmt.Sprint("row", i), IndexerID: "idx", Indexer: "Fake", Name: name, InfoHash: fmt.Sprintf("%040x", i+1), Protocol: core.ProtocolTorrent, Size: 6 << 30, PubDate: time.Now()})
	}
	a.availability, err = availability.New(availability.Deps{DB: a.db, Config: func() config.Config { c := a.cfg.Read(); c.Availability.Verify = false; return c }, Feeds: feed, Catalog: a.catalog, Validator: a.resolver, Logger: quietLog(),
		FeedsBrought: a.feedsBrought})
	must(err)
	t.Cleanup(a.availability.Close)

	s := keep.NewStore(a.db, nil)
	s.IndexList(func() keep.ListAccounts { return keep.ListAccounts{Configured: map[string]string{"one": "cred"}} })
	must(s.RememberAccount(ctx, "one", "cred", "account", func() bool { return true }))
	var kept []int64
	for i, copied := range []struct {
		key  core.RatingKey
		name string
	}{
		{film(77, "Glass Harbour"), "Glass.Harbour.2011.720p.WEB-DL.H264-GRP"},
		{film(78, "Paper Meadow"), "Paper.Meadow.2011.1080p.WEB-DL.H264-GRP"},
		{episodes[0], "Boundary.Bay.S01E01.720p.WEB-DL.H264-GRP"},
	} {
		title, err := a.catalog.CachedTitle(ctx, copied.key)
		must(err)
		k, err := s.Add(ctx, keep.Keep{TitleKey: copied.key, Profile: "1080p"}, keep.Reason{Reason: "owner"})
		must(err)
		kept = append(kept, k.ID)
		hash, file := fmt.Sprintf("%040x", 100+i), copied.name+".mkv"
		vk, err := a.vault.Put(ctx, vault.TorrentRecord(core.Release{ID: hash, IndexerID: "idx", Name: copied.name, InfoHash: hash, Protocol: core.ProtocolTorrent, Size: 5 << 30}, []vault.TorrentFile{{Path: file, Size: 5 << 30}}, nil))
		must(err)
		h, err := s.PutHold(ctx, keep.Hold{ReleaseID: "old", Protocol: core.ProtocolTorrent, ContentKey: hash, VaultKey: string(vk), Name: copied.name, Size: 5 << 30})
		must(err)
		must(s.PutRoute(ctx, keep.Route{HoldID: h.ID, ProviderID: "one", AccountFP: "account", ItemID: fmt.Sprint("old", i), Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}, SeenAt: time.Now()}))
		b := keep.Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: copied.key, Revision: 1, HoldID: h.ID, ReleaseID: "old", BoundBy: keep.BoundByMatch, FilePath: file, FileSize: 5 << 30, Story: keep.StoryOf(title)}
		if !b.Verify(ctx, a.vault, vk) {
			t.Fatal("a copy without its record")
		}
		must(s.Bind(ctx, b))
	}
	var sent []string
	inventories := func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred", Files: func(_ context.Context, _, item string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{{Path: item + ".mkv", Size: 6 << 30, Selected: true}}, nil
		}}}
	}
	yes := func(context.Context) (bool, error) { return true, nil }
	a.keepRunner = runner.Runner{Store: s, Cluster: a.cluster, Enabled: a.keepOn, AddsOn: func() bool { return true },
		Seasons: &runner.Seasons{Term: func(leader *keep.Store) *keep.Seasons {
			return &keep.Seasons{Store: leader, AddsOn: func() bool { return true }, Takers: func() []string { return []string{"cred"} }, Feeds: a.keptFeeds, Better: a.betterForKeep, UpgradesKnown: yes}
		}},
		NewPass: func(leader *keep.Store) runner.Step {
			return match.Sources{Title: a.catalog.CachedTitle, Search: a.resolver.SearchForKeep, Offered: a.resolver.OfferedForKeep, Better: a.betterForKeep, Home: a.homeRules, Vault: a.vault, InstallID: "local",
				Inventories: inventories,
				Claim: func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
					return debrid.KeepClaim{}, false, nil
				},
				RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil },
				Add: func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					if err := q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: "cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}); err != nil {
						return debrid.KeepReceipt{}, err
					}
					sent = append(sent, q.Release.Name)
					return debrid.KeepReceipt{Outcome: debrid.KeepReady, Sent: true, ItemID: q.Release.Name, ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
				},
			}.LeaderPass(leader)
		}}
	ended := make(chan struct{})
	go func() { defer close(ended); a.keepRunner.Run(ctx) }()
	defer func() { stop(); <-ended }()
	must(a.availability.Cycle(ctx))
	have := func() (names []string) {
		for _, k := range kept {
			bs, err := s.Bindings(t.Context(), k)
			must(err)
			names = append(names, bs[0].FilePath)
		}
		return names
	}
	want := []string{"Glass.Harbour.2011.1080p.WEB-DL.H264-GRP.mkv", "Paper.Meadow.2011.1080p.WEB-DL.H264-GRP.mkv", "Boundary.Bay.S01E01.1080p.WEB-DL.H264-GRP.mkv"}
	for ctx.Err() == nil && !slices.Equal(have(), want) {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-ended
	if got := have(); !slices.Equal(got, want) || !slices.Equal(sent, []string{feed.page[1].Name, feed.page[3].Name}) || len(index.searches) != 0 {
		t.Errorf("they have %q, want %q; sent %q, %d searches", got, want, sent, len(index.searches))
	}
}

// Releases of an anime, and of a show that is set to another episode order, can have
// other numbers than its keys.
func TestShowsOfOtherNumbers(t *testing.T) {
	for _, tc := range []struct {
		name, set string
		want      bool
	}{
		{"as its keys say", "", false},
		{"an anime", `INSERT INTO catalog_keywords(key,keyword) VALUES(?,'anime')`, true},
		{"another order", `INSERT INTO catalog_episode_order(show_key,provider,order_kind) VALUES(?,'tvdb','dvd')`, true},
		{"unknown to the catalogue", `DELETE FROM catalog_titles WHERE key=?`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, episodes := heldShow(t, 1, &packIndex{})
			show := episodes[0].Parent().Parent()
			if tc.set != "" {
				if _, err := a.db.ExecContext(t.Context(), tc.set, int64(show)); err != nil {
					t.Fatal(err)
				}
			}
			if others, err := a.otherNumbers(t.Context(), show); err != nil || others != tc.want {
				t.Errorf("%v, %v", others, err)
			}
		})
	}
}

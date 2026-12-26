package match

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/vault"
)

// tenSources are nine indexers for torrents and one for NZBs. Two of the first and the
// last have the film, "paused" asks everybody to come back in an hour.
type tenSources struct {
	mu    sync.Mutex
	asked map[string]int // searches by source
	down  map[string]int // the status a source answers instead
	slow  string         // the source that wants one request in so many seconds (every) at most
	every int
	twice string // the source that has two questions for each search
	hangs string // the source that never answers
	addon newznab.Backend
	only  *core.ReleaseSources // that Keep may use, nil for all
	fleet *newznab.Manager
}

// pluginSource is a source plugin that has one torrent for whatever it is asked.
type pluginSource struct{ newznab.Backend }

func (pluginSource) Search(context.Context, core.SearchRequest, func(context.Context, string) error) ([]core.Release, error) {
	return []core.Release{{ID: "plugin", GUID: "plugin", Name: "The.Signal.1999.1080p.BluRay.x264-PLUG", Protocol: core.ProtocolTorrent, InfoHash: rankedHash(7), Size: 4000000000, Seeders: 9}}, nil
}

func (pluginSource) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	return r, nil
}

// search is Keep's search of them all, and closes with the test.
func (s *tenSources) search(t *testing.T, of Sources) *resolver.Service {
	var indexers []config.Indexer
	for _, name := range []string{"one", "two", "three", "four", "five", "six", "seven", "eight", "paused", "news"} {
		c := config.Indexer{ID: name, Name: name, URL: "https://" + name + ".invalid", Enabled: true, APIKey: "test", Protocol: core.ProtocolTorrent}
		if name == "news" {
			c.Protocol = core.ProtocolUsenet
		}
		indexers = append(indexers, c)
	}
	if s.addon != nil {
		indexers = append(indexers, config.Indexer{ID: "plugin", Name: "plugin", Enabled: true, Kind: config.IndexerKindAddon, Plugin: "test.plugin", Protocol: core.ProtocolTorrent})
	}
	db, cfg := dbOf(of.Store), config.Defaults(t.TempDir())
	cfg.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: s.only}}
	fleet := newznab.NewManager(db, indexers, newznab.Options{UnguardedTransportForTests: s, Backend: func(config.Indexer) (newznab.Backend, error) { return s.addon, nil }})
	s.fleet = fleet
	res := resolver.New(fleet, nil, db, cfg, resolver.Options{Vault: of.Vault,
		KeepUsenet: func() bool { return true }, KeepMayFetch: func(core.Release) bool { return true }, KeepPrivate: func(context.Context, core.Release) bool { return true }})
	t.Cleanup(func() { res.Close(); fleet.Close() })
	return res
}

func (s *tenSources) RoundTrip(r *http.Request) (*http.Response, error) {
	name := strings.TrimSuffix(r.URL.Host, ".invalid")
	answer := func(status int, body string, h http.Header) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: h, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if r.URL.Query().Get("t") == "caps" {
		if s.twice == name {
			return answer(200, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q,imdbid"/></searching></caps>`, http.Header{})
		}
		return answer(200, `<caps><searching><search available="yes" supportedParams="q"/></searching></caps>`, http.Header{})
	}
	s.mu.Lock()
	s.asked[name]++
	down, hangs, slow, every := s.down[name], s.hangs == name, s.slow == name, s.every
	s.mu.Unlock()
	if hangs {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	if down != 0 {
		return answer(down, "", http.Header{"Retry-After": {"3600"}})
	}
	const item = `<item><title>The.Signal.1999.1080p.%s.x264-GRP</title><guid>https://%s.invalid/%s</guid><link>https://%[2]s.invalid/get/%[3]s</link><size>4000000000</size><enclosure url="https://%[2]s.invalid/get/%[3]s" length="4000000000" type="%[4]s"/>%[5]s</item>`
	const torrent = `<torznab:attr name="infohash" value="%s"/><torznab:attr name="seeders" value="9"/><torznab:attr name="size" value="4000000000"/>`
	items := ""
	switch name {
	case "one":
		items = fmt.Sprintf(item, "WEB-DL", name, "best", "application/x-bittorrent", fmt.Sprintf(torrent, rankedHash(1)))
	case "two":
		items = fmt.Sprintf(item, "BluRay", name, "lesser", "application/x-bittorrent", fmt.Sprintf(torrent, rankedHash(2)))
	case "news":
		items = fmt.Sprintf(item, "HDTV", name, "post", "application/x-nzb", `<newznab:attr name="size" value="4000000000"/>`)
	}
	h := http.Header{}
	if slow {
		h = http.Header{"X-Ratelimit-Limit": {"1"}, "X-Ratelimit-Remaining": {"1"}, "X-Ratelimit-Window": {fmt.Sprint(every)}}
	}
	return answer(200, `<rss xmlns:torznab="http://torznab.com/schemas/2015/feed" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>`+items+`</channel></rss>`, h)
}

// inBubble runs a test by a clock of its own, which the database has too.
func inBubble(t *testing.T, name string, test func(t *testing.T, s Sources, j keep.Job)) {
	_, _ = vault.Decode(must(vault.Encode(&vault.Record{}))) // its compressor is all tests', and no bubble's
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, j := execution(t)
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return time.Now(), nil })
			test(t, s, j)
		})
	})
}

func filmOf(n int64, name string) *core.Title {
	return &core.Title{Key: core.MovieKey(n), Type: core.TypeMovie, IDs: core.IDs{TMDB: n, IMDB: fmt.Sprintf("tt%07d", n)}, Title: name, Year: 1999}
}

// Whatever else is missing, a search says when the first source that is missing can be
// asked, if that is known, and whether one only waits for its turn, which is near.
func TestWhenToAskAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		every int    // the seconds between two requests that the slow one wants
		twice bool   // it is refused only the second request of this search
		fails string // another source fails, or did until its pause
		pause bool
		play  bool   // Play met the failures
		asks  string // another one refuses with a 429, for an hour
		at    time.Duration
		near  bool
	}{
		{name: "alone", every: 55, at: 55 * time.Second, near: true},
		{name: "its turn is far", every: 600, at: 10 * time.Minute},
		{name: "its second request", every: 55, twice: true, at: 55 * time.Second, near: true},
		{name: "its second request, far", every: 600, twice: true, at: 10 * time.Minute},
		{name: "another fails", every: 55, fails: "three", at: 55 * time.Second, near: true},
		{name: "another is paused after failures", every: 55, fails: "three", pause: true, at: 55 * time.Second, near: true},
		{name: "a refusal of this search", asks: "four", at: time.Hour},
		{name: "a refusal, and another fails", asks: "four", fails: "three", at: time.Hour},
		{name: "one that fails", fails: "three"},
		{name: "one that is paused after failures", fails: "three", pause: true},
		{name: "one that is paused after Play's failures", fails: "three", pause: true, play: true},
	} {
		inBubble(t, tc.name, func(t *testing.T, s Sources, _ keep.Job) {
			sources := &tenSources{asked: map[string]int{}, down: map[string]int{}}
			if tc.twice {
				sources.twice = "eight"
			}
			search := sources.search(t, s).SearchForKeep
			if tc.pause {
				sources.fails(tc.fails, http.StatusInternalServerError)
				for n := int64(0); ; n++ {
					before := sources.count(tc.fails)
					if film := filmOf(800+n, fmt.Sprint("Low Tide ", n)); tc.play {
						_, _ = sources.fleet.Search(t.Context(), core.SearchRequest{Type: film.Type, Title: film.Title, Year: film.Year, IDs: film.IDs})
					} else {
						_, _ = search(t.Context(), film, core.KeepAsker{Profile: "1080p"})
					}
					if sources.count(tc.fails) == before {
						break
					}
					if n == 20 {
						t.Fatal("it is never paused")
					}
				}
			}
			if tc.every != 0 {
				sources.mu.Lock()
				sources.slow, sources.every = "eight", tc.every
				sources.mu.Unlock()
				if !tc.twice {
					_, _ = search(t.Context(), filmOf(700, "Low Tide"), core.KeepAsker{Profile: "1080p"}) // it says so
				}
			}
			if tc.fails != "" && !tc.pause {
				sources.fails(tc.fails, http.StatusInternalServerError)
			}
			if tc.asks != "" {
				sources.fails(tc.asks, http.StatusTooManyRequests)
			}
			before := sources.count("eight")
			rows, err := search(t.Context(), filmOf(603, "The Signal"), core.KeepAsker{Profile: "1080p"})
			var gap *core.KeepGapError
			errors.As(err, &gap)
			if len(rows) != 3 || !errors.Is(err, core.ErrSourceUnavailable) || (gap != nil) != (tc.at != 0) || gap != nil && (gap.Near != tc.near || gap.Nobody) {
				t.Fatalf("%d rows, %v, %+v", len(rows), err, gap)
			}
			if n := sources.count("eight") - before; tc.every != 0 && n != map[bool]int{true: 1}[tc.twice] {
				t.Errorf("the slow one was asked %d times", n)
			}
			if d := time.Until(core.SourceRetryAt(err)); gap != nil && (d > tc.at*11/10 || d < tc.at*8/10) {
				t.Errorf("again in %v, want %v", d, tc.at)
			}
		})
	}
}

// A source that the settings leave out is not missing: it is not asked, and a search that
// all others answered is whole, whatever that one would do. Where nobody may be asked
// there is nothing to wait for either.
func TestASourceThatIsNotAllowed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		may     []string // that may be asked
		missing bool     // one of them is
		told    int      // the searches in the title's history
	}{
		{"two that answer", []string{"four", "five"}, false, 1},
		{"nobody", []string{"gone"}, false, 0},
		{"the paused one too", []string{"four", "paused"}, true, 1},
	} {
		inBubble(t, tc.name, func(t *testing.T, s Sources, j keep.Job) {
			sources := &tenSources{asked: map[string]int{}, down: map[string]int{"paused": http.StatusTooManyRequests, "three": http.StatusInternalServerError}, only: &core.ReleaseSources{Indexers: tc.may}}
			res := sources.search(t, s)
			search := res.SearchForKeep
			s.NoSources = func(core.KeepAsker) bool { return res.KeepNobodyServes(core.KeepAsker{Profile: "1080p"}) }
			film := filmOf(700, "Low Tide")
			film.Key = j.TitleKey
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return film, nil }
			s.Search = func(ctx context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
				return search(ctx, title, core.KeepAsker{Profile: "1080p"})
			}
			s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				t.Error("an add")
				return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
			}
			j, _ = turn(t, s, j)
			if d := time.Until(j.WaitUntil); j.Outcome != keep.JobNoRelease || j.LooksAgain() != tc.missing || !tc.missing && d < 6*time.Hour-time.Minute {
				t.Errorf("looks again %v after %v: %+v", j.LooksAgain(), d, j)
			}
			// Where nobody was asked there was no search to tell of.
			if h := searched(t, s, j.TitleKey); len(h) != tc.told || len(h) == 1 && h[0].Detail.Missing != tc.missing {
				t.Errorf("the history says %+v", h)
			}
			for name, n := range sources.asked {
				if n != 0 && !slices.Contains(tc.may, name) {
					t.Errorf("%s was asked", name)
				}
			}
		})
	}
}

// searched is what the history of a title says of its searches.
func searched(t *testing.T, s Sources, key core.RatingKey) []keep.HistoryEvent {
	t.Helper()
	all := must(keep.Service{Store: s.Store}.TitleHistory(t.Context(), keep.Principal{ID: 1, Owner: true}, key))
	return slices.DeleteFunc(all, func(e keep.HistoryEvent) bool { return e.Event != keep.EventSearched })
}

// A source that never answers costs a few titles its time, and no more: it is left out
// then, as one that fails, and every title has what the others found.
func TestASourceThatHangsIsLeftOut(t *testing.T) {
	const few = 5 // the failures in a row that pause a source for the background
	inBubble(t, "", func(t *testing.T, s Sources, _ keep.Job) {
		sources := &tenSources{asked: map[string]int{}, down: map[string]int{}, hangs: "three"}
		search := sources.search(t, s).SearchForKeep
		for n := int64(1); n <= few+3; n++ {
			began, asked := time.Now(), sources.count("three")
			rows, err := search(t.Context(), filmOf(600+n, "The Signal"), core.KeepAsker{Profile: "1080p"})
			took, asked := time.Since(began), sources.count("three")-asked
			if len(rows) != 3 || !errors.Is(err, core.ErrSourceUnavailable) || !core.SourceRetryAt(err).IsZero() { // nobody knows when
				t.Errorf("title %d: %d rows, %v, again in %v", n, len(rows), err, time.Until(core.SourceRetryAt(err)))
			}
			if n <= few && (asked != 1 || took < 20*time.Second || took > 31*time.Second) || n > few && (asked != 0 || took > 10*time.Second) {
				t.Errorf("title %d: asked %d times, took %v", n, asked, took)
			}
		}
	})
}

// A season whose only source is left out after failures costs no request, and its search
// says that nobody could be asked.
func TestSeasonOfAPausedSource(t *testing.T) {
	inBubble(t, "", func(t *testing.T, s Sources, _ keep.Job) {
		sources := &tenSources{asked: map[string]int{}, down: map[string]int{"three": http.StatusInternalServerError}, only: &core.ReleaseSources{Indexers: []string{"three"}}}
		res := sources.search(t, s)
		episode := func(n int) core.KeepSeasonEpisode {
			return core.KeepSeasonEpisode{Profile: "1080p", Title: &core.Title{Key: core.EpisodeKey(7, n, 1), Type: core.TypeEpisode, IDs: core.IDs{TMDB: 7}, ShowTitle: "Harbour", Season: n, Episode: 1}}
		}
		for n := 1; ; n++ {
			before := sources.count("three")
			ctx, answers := core.WithSourceAnswers(core.WithFewRequests(t.Context()))
			err := res.ReviewSeasonForKeep(ctx, []core.KeepSeasonEpisode{episode(n)}, func(core.KeepSeasonReview) error { return nil })
			check(t, err)
			if unasked, held, until := answers.Unasked(); unasked {
				if !held || !until.IsZero() || sources.count("three") != before || n < 3 {
					t.Errorf("season %d: held %v until %v, %d requests", n, held, until, sources.count("three")-before)
				}
				return
			}
			if n == 20 {
				t.Fatal("it is never left out")
			}
		}
	})
}

// With one source that refuses whoever asks it for an hour, thirty days of searches for a
// title without a release are at most two for each one there is when all sources answer,
// and no source gets more than twice the requests.
func TestRequestsInThirtyDays(t *testing.T) {
	normal, whole := thirtyDays(t, "all answer", map[string]int{})
	searches, asked := thirtyDays(t, "one refuses", map[string]int{"paused": http.StatusTooManyRequests})
	t.Logf("%d searches, %v; with all sources %d, %v", searches, asked, normal, whole)
	if searches <= normal || searches > 2*normal {
		t.Errorf("%d searches, %d with all sources", searches, normal)
	}
	for name, n := range asked {
		if n == 0 || n > 2*whole[name] {
			t.Errorf("%s was asked %d times, %d with all sources", name, n, whole[name])
		}
	}
}

// thirtyDays counts the searches for a title without a release, and the requests for them.
func thirtyDays(t *testing.T, name string, down map[string]int) (searches int, asked map[string]int) {
	sources := &tenSources{asked: map[string]int{}, down: down}
	inBubble(t, name, func(t *testing.T, s Sources, j keep.Job) {
		res := sources.search(t, s)
		film := filmOf(700, "Low Tide")
		film.Key = j.TitleKey
		s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return film, nil }
		s.Search = func(ctx context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
			searches++
			return res.SearchForKeep(ctx, title, core.KeepAsker{Profile: "1080p"})
		}
		s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
			t.Error("an add")
			return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
		}
		for end := time.Now().Add(30 * day); time.Now().Before(end); time.Sleep(max(time.Second, time.Until(j.WaitUntil))) {
			if j, _ = turn(t, s, j); j.Outcome != keep.JobNoRelease {
				t.Fatalf("%+v", j)
			}
		}
	})
	return searches, sources.asked
}

func (s *tenSources) fails(name string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down[name] = status
}

func (s *tenSources) count(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked[name]
}

// With one of ten sources paused for an hour, the runner has a kept film that is there in
// its first pass, and one that a person picked, a torrent or an NZB, also if one more
// source fails or never answers. A release that is
// refused is followed by the next at once. The paused source is not asked for any of it.
func TestOneOfTenSourcesIsPaused(t *testing.T) {
	for _, tc := range []struct {
		name, pick string // the release that a person picked
		refused    bool   // the account refuses every torrent, and both are asked for
		down       int    // what one more source answers
		hangs      bool   // one more source never answers
		want       string
	}{
		{name: "kept", want: "one"},
		{name: "kept, the torrents are refused", refused: true, want: "news"},
		{name: "kept, another source fails", down: http.StatusInternalServerError, want: "one"},
		{name: "kept, another source hangs", hangs: true, want: "one"},
		{name: "a picked torrent", pick: "two", want: "two"},
		{name: "a picked torrent, another source hangs", pick: "two", hangs: true, want: "two"},
		{name: "a picked NZB", pick: "news", want: "news"},
	} {
		inBubble(t, tc.name, func(t *testing.T, s Sources, _ keep.Job) {
			ctx := t.Context()
			db := dbOf(s.Store)
			must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled',due_at=NULL`))
			title := &core.Title{Key: core.MovieKey(603), Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}, Title: "The Signal", Year: 1999}
			other := &core.Title{Key: core.MovieKey(700), Type: core.TypeMovie, IDs: core.IDs{TMDB: 700}, Title: "Low Tide", Year: 2001}
			k := must(s.Store.Add(ctx, keep.Keep{TitleKey: title.Key, Profile: "1080p"}, keep.Reason{Reason: "owner", Source: "1"}))

			sources := &tenSources{asked: map[string]int{}, down: map[string]int{"paused": http.StatusTooManyRequests}}
			res := sources.search(t, s)
			s.InstallID, s.Search, s.SearchSeason = "local", res.SearchForKeep, res.SearchSeasonForKeep
			usenet(t, &s, nil)
			s.Usenet.Layout = func(context.Context, *vault.Record, core.Release, string, func() bool) (*vault.Layout, string, error) {
				return &vault.Layout{Members: []vault.Member{{Name: "The.Signal.1999.mkv", Size: 1 << 30}}}, "", nil
			}
			s.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
				return debrid.KeepClaim{}, false, nil
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory {
				a := debrid.KeepInventory{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred", Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
					return []debrid.KeepFile{file("The.Signal.1999.mkv")}, nil
				}}
				a.Refresh = func(context.Context) debrid.KeepInventory { return a }
				return []debrid.KeepInventory{a}
			}
			adds := 0
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				adds++
				if tc.refused {
					return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrBlockedHash
				}
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}

			// The search for another film has the source ask for its hour.
			_, _ = s.Search(ctx, other, core.KeepAsker{Profile: k.Profile})
			if sources.count("paused") != 1 {
				t.Fatalf("asked %d times", sources.count("paused"))
			}
			job := keep.Job{KeepID: k.ID, Kind: keep.JobAdd}
			if tc.pick != "" {
				rows, err := s.Search(ctx, title, core.KeepAsker{Profile: k.Profile})
				if err == nil || len(rows) != 3 {
					t.Fatalf("%d rows, %v", len(rows), err)
				}
				for _, r := range rows {
					if r.IndexerID == tc.pick {
						job.Kind, job.Reason, job.ResumeRelease = keep.JobRetry, keep.ReasonPicked, pickOf(r).encode()
					}
				}
			}
			sources.mu.Lock()
			if tc.down != 0 {
				sources.down["three"] = tc.down
			}
			if tc.hangs {
				sources.hangs = "three"
			}
			sources.mu.Unlock()
			j := must(s.Store.AddJob(ctx, job))

			walk, stop := context.WithTimeout(ctx, time.Hour)
			defer stop()
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return title, nil }
			done := make(chan struct{})
			go func() {
				defer close(done)
				c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
				runner.Runner{Store: s.Store, Cluster: c, Enabled: func() bool { return true }, NewPass: s.LeaderPass}.Run(walk)
			}()
			for walk.Err() == nil {
				if j = must(s.Store.Job(ctx, j.ID)); j.Status == keep.JobDone || j.Status == keep.JobFailed || j.Status == keep.JobParked && j.WaitUntil.After(time.Now().Add(20*time.Second)) {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			stop()
			<-done
			if j.Status != keep.JobDone {
				t.Fatalf("%s %s until %s", j.Status, j.Outcome, time.Until(j.WaitUntil))
			}
			h := must(s.Store.Hold(ctx, must(s.Store.Bindings(ctx, k.ID))[0].HoldID))
			if !strings.Contains(h.Name, map[string]string{"one": "WEB-DL", "two": "BluRay", "news": "HDTV"}[tc.want]) {
				t.Errorf("bound to %s", h.Name)
			}
			if tc.refused && adds != 2 {
				t.Errorf("%d adds", adds)
			}
			if n := sources.count("paused"); n != 1 {
				t.Errorf("the paused source was asked %d times", n)
			}
		})
	}
}

// Two people pick while one source is paused, and that source would ask for another pause as
// soon as it is asked again. Each pick asks its own source alone: both are there after one
// pass, and nobody asks the paused one.
func TestPausedAgainAndAgain(t *testing.T) {
	inBubble(t, "", func(t *testing.T, s Sources, _ keep.Job) {
		ctx := t.Context()
		must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled',due_at=NULL`))
		film := func(n int64) *core.Title {
			return &core.Title{Key: core.MovieKey(n), Type: core.TypeMovie, IDs: core.IDs{TMDB: n}, Title: "The Signal", Year: 1999}
		}
		sources := &tenSources{asked: map[string]int{}, down: map[string]int{"paused": http.StatusTooManyRequests}, addon: pluginSource{}}
		res := sources.search(t, s)
		s.InstallID, s.Search = "local", res.SearchForKeep
		s.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) { return film(key.TMDB()), nil }
		news := usenet(t, &s, map[string]upload{})
		s.Usenet.Layout = func(context.Context, *vault.Record, core.Release, string, func() bool) (*vault.Layout, string, error) {
			return &vault.Layout{Members: []vault.Member{{Name: "The.Signal.1999.mkv", Size: 1 << 30}}}, "", nil
		}
		s.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
			return debrid.KeepClaim{}, false, nil
		}
		s.Inventories = func(context.Context) []debrid.KeepInventory {
			a := debrid.KeepInventory{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred", Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file("The.Signal.1999.mkv")}, nil
			}}
			a.Refresh = func(context.Context) debrid.KeepInventory { return a }
			return []debrid.KeepInventory{a}
		}
		var added []string
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			check(t, authorize(ctx, id, q))
			added = append(added, q.Release.IndexerID)
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
		}

		// The first pause, during which two people pick.
		rows, err := s.Search(ctx, film(603), core.KeepAsker{Profile: "1080p"})
		if len(rows) != 4 || !errors.Is(err, core.ErrSourceUnavailable) || sources.count("paused") != 1 {
			t.Fatalf("%d rows, %v, asked %d times", len(rows), err, sources.count("paused"))
		}
		for n, from := range map[int64]string{603: "plugin", 604: "news"} {
			i := slices.IndexFunc(rows, func(r core.Release) bool { return r.IndexerID == from })
			if i < 0 {
				t.Fatalf("nothing of %s", from)
			}
			k := must(s.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(n), Profile: "1080p"}, keep.Reason{Reason: "owner", Source: "1"}))
			must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: pickOf(rows[i]).encode()}))
		}
		// It is over, and both are looked at.
		time.Sleep(61 * time.Minute)
		walk, stop := context.WithTimeout(ctx, time.Hour)
		defer stop()
		done := make(chan struct{})
		go func() {
			defer close(done)
			c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
			runner.Runner{Store: s.Store, Cluster: c, Enabled: func() bool { return true }, NewPass: s.LeaderPass}.Run(walk)
		}()
		ended := func() (n int) {
			check(t, dbOf(s.Store).QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE status='done' OR status='waiting' AND due_at>?`, time.Now().Add(20*time.Second).UnixMilli()).Scan(&n))
			return n
		}
		for walk.Err() == nil && ended() < 2 {
			time.Sleep(100 * time.Millisecond)
		}
		stop()
		<-done
		for _, n := range []int64{603, 604} {
			k := must(s.Store.Find(ctx, core.MovieKey(n), keep.ScopeTitle, keep.AutoSlot))
			if j := must(s.Store.Jobs(ctx, k.ID))[0]; j.Status != keep.JobDone {
				t.Errorf("%d: %s %s, waits %v", n, j.Status, j.Outcome, time.Until(j.WaitUntil))
			}
		}
		if !slices.Equal(added, []string{"plugin"}) || len(news.fetched) != 1 {
			t.Errorf("added of %q, downloaded %q", added, news.fetched)
		}
		if n := sources.count("paused"); n != 1 {
			t.Errorf("the paused source was asked %d times", n)
		}
	})
}

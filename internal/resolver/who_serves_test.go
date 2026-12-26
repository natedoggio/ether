package resolver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// sourceHouse is a household with one indexer of each sort, that counts who is asked.
type sourceHouse struct {
	*Service
	cfg     config.Config
	indexed *newznab.Manager
	fed     []core.Release // what the feeds have for any title
	mu      sync.Mutex
	asked   map[string]bool
	// titles are what each indexer lists: a release name by indexer id. One that lists
	// what another lists has that one's id in sameAs.
	titles, sameAs map[string]string
	down           string // an indexer that fails
	slow           string // one that never answers
	later          string // one that says to come back in an hour
	requests       int
	during         func() // while an indexer is asked
}

type houseTransport func(*http.Request) (*http.Response, error)

func (f houseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type houseAddon struct{ h *sourceHouse }

func (a houseAddon) Search(context.Context, core.SearchRequest, func(context.Context, string) error) ([]core.Release, error) {
	a.h.note("addon")
	return nil, nil
}
func (houseAddon) FetchNZB(context.Context, core.Release, func(context.Context, string) error) ([]byte, error) {
	return nil, core.ErrNotFound
}
func (houseAddon) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	return r, nil
}

func (h *sourceHouse) note(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked[id] = true
	h.requests++
}

// whom returns who was asked since the last call, in a fixed order.
func (h *sourceHouse) whom() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for id := range h.asked {
		out = append(out, id)
	}
	slices.Sort(out)
	clear(h.asked)
	return strings.Join(out, " ")
}

const houseCaps = `<caps><limits max="100" default="100"/><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,season,ep"/><movie-search available="yes" supportedParams="q"/></searching><categories><category id="2000" name="Movies"/><category id="5000" name="TV"/></categories></caps>`

func newSourceHouse(t *testing.T, change func(*config.Config)) *sourceHouse {
	t.Helper()
	h := &sourceHouse{asked: map[string]bool{}, titles: map[string]string{}, sameAs: map[string]string{}, cfg: testCfg()}
	h.cfg.Quality.Rules = nil
	h.cfg.Indexers = []config.Indexer{
		{ID: "nzb", Name: "News Place", URL: "https://nzb.invalid", APIKey: "k", Enabled: true},
		{ID: "tor", Name: "Tracker", URL: "https://tor.invalid", APIKey: "k", Enabled: true, Protocol: "torrent"},
		{ID: "vip", Name: "Special", URL: "https://vip.invalid", APIKey: "k", Enabled: true, Protocol: "torrent", OnlyWhereChosen: true},
	}
	if change != nil {
		change(&h.cfg)
	}
	rows := append(slices.Clone(h.cfg.Indexers), config.Indexer{ID: "plugin:a", Name: "Links", Kind: config.IndexerKindAddon, Plugin: "a", Protocol: "torrent", Enabled: true})
	h.indexed = newznab.NewManager(nil, rows, newznab.Options{
		Backend: func(config.Indexer) (newznab.Backend, error) { return houseAddon{h}, nil },
		UnguardedTransportForTests: houseTransport(func(r *http.Request) (*http.Response, error) {
			id, _, _ := strings.Cut(r.URL.Host, ".")
			if strings.HasPrefix(r.URL.Path, "/get/") {
				return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(strings.Replace(keptPost, "%", "", 1)))}, nil
			}
			body := `<rss><channel>`
			if r.URL.Query().Get("t") == "caps" {
				body = houseCaps
			} else {
				h.note(id)
				if h.during != nil {
					h.during()
				}
				if h.down == id {
					return &http.Response{StatusCode: 500, Header: http.Header{}, Request: r, Body: http.NoBody}, nil
				}
				if h.slow == id {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				if h.later == id {
					return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"3600"}}, Request: r, Body: http.NoBody}, nil
				}
				h.mu.Lock()
				like := cmp.Or(h.sameAs[id], id)
				name := h.titles[like]
				h.mu.Unlock()
				if name != "" {
					hash := fmt.Sprintf("%040x", len(like)*1000+int(like[0]))
					body += `<item><title>` + name + `</title><guid>https://` + r.URL.Host + `/` + hash + `</guid><size>8000000000</size><link>https://` + r.URL.Host + `/get/1</link><category>2000</category>`
					if id != "nzb" {
						body += `<torznab:attr xmlns:torznab="t" name="infohash" value="` + hash + `"/><torznab:attr xmlns:torznab="t" name="seeders" value="9"/>`
					}
					body += `</item>`
				}
				body += `</channel></rss>`
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
		})})
	t.Cleanup(h.indexed.Close)
	accounts := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "k", Enabled: true}}}, debrid.Options{
		Logger: slog.New(slog.DiscardHandler),
		NewProvider: func(config.DebridProvider, debrid.ProviderOptions) (debrid.Provider, error) {
			return &realDebridLike{inAcct: map[string]string{}}, nil
		}})
	t.Cleanup(accounts.Close)
	h.Service = New(debrid.NewIndexer(h.indexed, accounts), nil, nil, h.cfg, Options{Discovered: func(context.Context, *core.Title) []core.Release { return h.fed }})
	h.keepUsenet = func() bool { return true }
	t.Cleanup(func() { _ = h.Service.Close() })
	return h
}

// profile changes every stored profile alike.
func (h *sourceHouse) profile(change func(*core.QualityProfile)) {
	h.cfg.Quality.Profiles = slices.Clone(h.cfg.Quality.Profiles)
	for i := range h.cfg.Quality.Profiles {
		change(&h.cfg.Quality.Profiles[i])
	}
	h.UpdateConfig(h.cfg)
}

func sources(from string, ids ...string) *core.ReleaseSources {
	return &core.ReleaseSources{From: from, Indexers: ids}
}

func plainRule(action, field, value string) []core.ReleaseRule {
	return []core.ReleaseRule{{ID: "r", Name: "rule", Action: action, Conditions: []core.ReleaseCondition{{Field: field, Operator: "equals", Value: value}}}}
}

// Everybody who searches for a play or a kept title asks only those who may serve.
func TestSearchesAskWhoMayServe(t *testing.T) {
	callers := []struct {
		name string
		play bool // by the profile alone
		ask  func(context.Context, *sourceHouse)
	}{
		{"a play", true, func(ctx context.Context, h *sourceHouse) {
			_, _ = h.Resolve(core.WithExplicitPlay(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		}},
		{"preparing the next episode", true, func(ctx context.Context, h *sourceHouse) {
			h.SearchNextEpisode(nextEpisodeSearchContext(ctx), core.ResolveRequest{Title: lanternEpisode(1, 2), Client: webCaps()})
		}},
		{"the title page's copy", true, func(ctx context.Context, h *sourceHouse) {
			h.TitlePageCopies(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}, true)
		}},
		{"the list of releases", true, func(ctx context.Context, h *sourceHouse) {
			_, _ = h.ReleaseChoices(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}, true)
		}},
		{"a disc", true, func(ctx context.Context, h *sourceHouse) {
			_, _ = h.DiscVariants(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}, "", nil)
		}},
		{"the console's search", true, func(ctx context.Context, h *sourceHouse) {
			_, _ = h.SearchReleases(core.WithIndexerPurpose(ctx, core.IndexerPurposeConsole), matrixTitle(), SearchOptions{Fresh: true})
		}},
		{"Keep's search", false, func(ctx context.Context, h *sourceHouse) {
			_, _ = h.SearchForKeep(ctx, matrixTitle(), core.KeepAsker{Profile: "1080p"})
		}},
		{"Keep's review", false, func(ctx context.Context, h *sourceHouse) {
			_, _ = h.ReviewForKeep(ctx, matrixTitle(), core.KeepAsker{Profile: "1080p"})
		}},
		{"Keep's season search", false, func(ctx context.Context, h *sourceHouse) {
			_, _ = reviewSeason(ctx, h, []core.KeepSeasonEpisode{{Title: lanternEpisode(1, 2), Profile: "1080p"}})
		}},
	}
	settings := []struct {
		name  string
		set   func(*sourceHouse)
		play  string
		keeps string
	}{
		{"nothing chosen", func(*sourceHouse) {}, "addon nzb tor", "addon nzb tor"},
		{"the profile takes debrid only", func(h *sourceHouse) {
			h.profile(func(p *core.QualityProfile) { p.Sources = sources(core.SourcesDebrid) })
		}, "addon tor", "addon tor"},
		{"the profile takes Usenet only", func(h *sourceHouse) {
			h.profile(func(p *core.QualityProfile) { p.Sources = sources(core.SourcesUsenet) })
		}, "nzb", "nzb"},
		{"a rule leaves out Usenet", func(h *sourceHouse) {
			h.profile(func(p *core.QualityProfile) { p.ReleaseRules = plainRule("avoid", "protocol", "usenet") })
		}, "addon tor", "addon tor"},
		{"a rule leaves out one indexer", func(h *sourceHouse) {
			h.profile(func(p *core.QualityProfile) { p.ReleaseRules = plainRule("avoid", "indexer", "Tracker") })
		}, "addon nzb", "addon nzb"},
		{"the profile names the special one", func(h *sourceHouse) {
			h.profile(func(p *core.QualityProfile) { p.Sources = sources("", "vip", "nzb") })
		}, "nzb vip", "nzb vip"},
		{"the profile names one that is gone", func(h *sourceHouse) {
			h.profile(func(p *core.QualityProfile) { p.Sources = sources("", "gone") })
		}, "", ""},
		{"Keep takes debrid only", func(h *sourceHouse) {
			h.cfg.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: sources(core.SourcesDebrid)}}
			h.UpdateConfig(h.cfg)
		}, "addon nzb tor", "addon tor"},
		{"Keep takes Usenet only", func(h *sourceHouse) {
			h.cfg.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: sources(core.SourcesUsenet)}}
			h.UpdateConfig(h.cfg)
		}, "addon nzb tor", "nzb"},
		{"Keep names the special one", func(h *sourceHouse) {
			h.cfg.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: sources("", "vip")}}
			h.UpdateConfig(h.cfg)
		}, "addon nzb tor", "vip"},
	}
	for _, s := range settings {
		for _, c := range callers {
			t.Run(s.name+"/"+c.name, func(t *testing.T) {
				h := newSourceHouse(t, nil)
				s.set(h)
				h.whom()
				c.ask(t.Context(), h)
				want := s.keeps
				if c.play {
					want = s.play
				}
				if got := h.whom(); got != want {
					t.Errorf("asked %q, want %q", got, want)
				}
			})
		}
	}
}

// askedPolicies remembers under which sources it was searched.
type askedPolicies struct {
	fakeIndexer
	mu   sync.Mutex
	keys []string
}

func (a *askedPolicies) Search(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.keys = append(a.keys, req.Sources.Key())
	return nil, nil
}

// A refill spends no request of its own. What it takes from answers that are there
// is for whoever opens the title, so it is all that some profile in use may use.
func TestRefillSources(t *testing.T) {
	cfg := testCfg()
	cfg.Quality.Rules = []config.QualityRule{{ID: "kid", Viewers: []int64{2}, Profile: "4K"}}
	for i := range cfg.Quality.Profiles {
		if cfg.Quality.Profiles[i].Name == "4K" {
			cfg.Quality.Profiles[i].Sources = sources(core.SourcesDebrid)
		} else {
			cfg.Quality.Profiles[i].Sources = sources("", "nzb")
		}
	}
	s := New(&fakeIndexer{}, nil, nil, cfg, Options{})
	defer s.Close()
	for name, refill := range map[string]func(*Service, *core.Title) <-chan struct{}{"detail": (*Service).RefillSearchCache, "warmup": (*Service).RefillWarmupSearchCache} {
		idx := &askedPolicies{}
		r := New(idx, nil, nil, cfg, Options{})
		if done := refill(r, matrixTitle()); done != nil {
			<-done
		}
		_ = r.Close()
		if len(idx.keys) == 0 || idx.keys[0] != s.householdSources().Key() || idx.keys[0] == "" {
			t.Errorf("%s: searched under %q", name, idx.keys)
		}
	}
	for indexer, may := range map[core.IndexerSource]bool{{ID: "nzb"}: true, {ID: "tor", Protocol: core.ProtocolTorrent}: true, {ID: "other"}: false} {
		if s.householdSources().MayServe(indexer) != may {
			t.Errorf("%s may serve somebody: %v", indexer.ID, !may)
		}
	}
}

// twoViewers gives viewer 2 a profile with these sources and everybody else one with those.
func (h *sourceHouse) twoViewers(two, others *core.ReleaseSources) (second, other *core.User) {
	h.cfg.Quality.Rules = []config.QualityRule{{ID: "two", Viewers: []int64{2}, Profile: "4K"}}
	h.profile(func(p *core.QualityProfile) {
		p.Sources = others
		if p.Name == "4K" {
			p.Sources = two
		}
	})
	return &core.User{ID: 2}, &core.User{ID: 3}
}

// Two viewers who may use different sources get each their own answer for a title,
// whoever searched last. Who may not use the last answer searches again, and the
// indexers have that stored: nobody is asked twice.
func TestTwoViewersOneTitle(t *testing.T) {
	const name = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-"
	for _, tc := range []struct {
		name       string
		one, two   *core.ReleaseSources
		same       bool // tor and vip list one torrent
		has1, has2 string
		ask1, ask2 string
	}{
		{name: "one indexer each", one: sources("", "tor"), two: sources("", "vip"), has1: "tor", has2: "vip", ask1: "tor", ask2: "vip"},
		{name: "one indexer each, with one torrent", one: sources("", "tor"), two: sources("", "vip"), same: true, has1: "tor", has2: "vip", ask1: "tor", ask2: "vip"},
		{name: "debrid and Usenet", one: sources(core.SourcesDebrid), two: sources(core.SourcesUsenet), has1: "tor", has2: "nzb", ask1: "addon tor", ask2: "nzb"},
		{name: "debrid and everything", one: sources(core.SourcesDebrid), has1: "tor", has2: "nzb tor", ask1: "addon tor", ask2: "nzb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSourceHouse(t, nil)
			one, two := h.twoViewers(tc.one, tc.two)
			h.titles["nzb"], h.titles["tor"], h.titles["vip"] = name+"NEWS", name+"TORR", name+"SPEC"
			if tc.same {
				h.sameAs["vip"] = "tor"
			}
			from := func(rows []core.ReleaseVariant) string {
				var out []string
				for _, r := range rows {
					out = append(out, r.Release.IndexerID)
				}
				slices.Sort(out)
				return strings.Join(slices.Compact(out), " ")
			}
			request := func(u *core.User) core.ResolveRequest {
				return core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: u}
			}
			list := func(u *core.User) string {
				t.Helper()
				rows, err := h.ReleaseChoices(t.Context(), request(u), false)
				if err != nil {
					t.Fatal(err)
				}
				return from(rows)
			}
			search := func(u *core.User) {
				t.Helper()
				req := h.titleSearchRequest(matrixTitle())
				req.Sources = h.sourcesFor(t.Context(), request(u))
				if _, _, err := h.searchCached(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), req, false); err != nil {
					t.Fatal(err)
				}
			}
			h.whom()
			search(one)
			if got, asked := list(one), h.whom(); got != tc.has1 || asked != tc.ask1 {
				t.Fatalf("the first has %q and asked %q", got, asked)
			}
			search(two)
			if got, asked := list(two), h.whom(); got != tc.has2 || asked != tc.ask2 {
				t.Fatalf("the second has %q and asked %q", got, asked)
			}
			for range 2 {
				search(one)
				if got, asked := list(one), h.whom(); got != tc.has1 || asked != "" {
					t.Fatalf("again the first has %q and asked %q", got, asked)
				}
				search(two)
				if got, asked := list(two), h.whom(); got != tc.has2 || asked != "" {
					t.Fatalf("again the second has %q and asked %q", got, asked)
				}
			}
			// A new search of one of them takes the place of an answer for both, and
			// the other still asks nobody.
			if _, err := h.ReleaseChoices(t.Context(), request(one), true); err != nil {
				t.Fatal(err)
			}
			if asked := h.whom(); asked != tc.ask1 {
				t.Fatalf("a new search of the first asked %q", asked)
			}
			search(two)
			if got, asked := list(two), h.whom(); got != tc.has2 || asked != "" {
				t.Fatalf("after a new search of the first the second has %q and asked %q", got, asked)
			}
			// A title page of the one leaves the other a list.
			for _, u := range []*core.User{one, two} {
				if got := from(h.TitlePageCopies(t.Context(), request(u), true)); !strings.Contains(tc.has1+" "+tc.has2, got) || got == "" {
					t.Fatalf("the page shows %q", got)
				}
			}
			search(one)
			if got, asked := list(one), h.whom(); got != tc.has1 || asked != "" {
				t.Fatalf("after the pages the first has %q and asked %q", got, asked)
			}
			// One refill is for both of them, and doubles in it stay apart.
			if done := h.RefillSearchCache(matrixTitle()); done != nil {
				<-done
			}
			if a, b, asked := list(one), list(two), h.whom(); a != tc.has1 || b != tc.has2 || asked != "" {
				t.Fatalf("after a refill the first has %q and the second %q, asked %q", a, b, asked)
			}
			// What a rescue finds for one is in the answer that both read.
			req := h.titleSearchRequest(matrixTitle())
			req.Sources = h.sourcesFor(t.Context(), request(two))
			h.searchRescue(core.WithExplicitPlay(t.Context()), req)
			if a, b := list(one), list(two); a != tc.has1 || b != tc.has2 {
				t.Fatalf("after a rescue the first has %q and the second %q", a, b)
			}
		})
	}
}

// An empty answer of a shared search proves nothing, whoever else has one.
func TestUnconfirmedEmptyAnswerStaysSo(t *testing.T) {
	h := newSourceHouse(t, nil)
	one, two := h.twoViewers(sources("", "tor"), sources("", "vip"))
	for _, first := range []*core.User{one, two} {
		second := one
		if first == one {
			second = two
		}
		for i, u := range []*core.User{first, second} {
			req := h.titleSearchRequest(matrixTitle())
			req.Sources = h.sourcesFor(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: u})
			entry := searchCacheEntry{req: req, sharedSearch: i == 0}
			if i == 1 {
				entry.results = []core.Release{rel("r", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000)}
			}
			h.storeSearchCacheEntry(entry, nil)
		}
		req := h.titleSearchRequest(matrixTitle())
		req.Sources = h.sourcesFor(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: first})
		if e, ok := h.searchEntryFor(req); ok && e.complete() {
			t.Error("another's answer confirms it")
		}
	}
}

// Play searches anew for a title that did not play, also under a profile that may use
// less than others, and that says nothing about the title for them.
func TestPlayAgainAfterFailureUnderLimits(t *testing.T) {
	h := newSourceHouse(t, nil)
	kid, adult := h.twoViewers(sources(core.SourcesUsenet), nil)
	h.titles["nzb"] = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-NEWS"
	h.health = fakeHealth{unhealthy: map[string]bool{"one@x": true}}
	now := time.Now()
	h.now = func() time.Time { return now }
	play := func(u *core.User) string {
		t.Helper()
		ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
		if _, err := h.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: u}); err == nil {
			t.Fatal("it plays")
		}
		return h.whom()
	}
	h.whom()
	if got := play(kid); got != "nzb" {
		t.Fatalf("the first press asked %q", got)
	}
	verdict := func() bool {
		_, ok := h.limitedVerdict(t.Context(), int64(matrixTitle().Key), h.sourcesFor(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: kid}))
		return ok
	}
	if !verdict() {
		// The check of the first arrivals was done before the ranking, which then sets
		// the release aside for a while and remembers nothing. The next try counts.
		now = now.Add(failedHealthTTL + time.Minute)
		play(kid)
		if !verdict() {
			t.Fatal("a release that was tried and failed leaves no verdict")
		}
	}
	if got := play(kid); got != "nzb" {
		t.Errorf("the second press asked %q", got)
	}
	now = now.Add(failedHealthTTL + time.Minute)
	if got := play(kid); got != "nzb" {
		t.Errorf("a press after the verdict's own time asked %q", got)
	}
	if _, known := h.getAvailability(t.Context(), int64(matrixTitle().Key)); known {
		t.Error("the title counts as not available for everybody")
	}
	search := func(u *core.User) *core.SourcePolicy {
		return h.sourcesFor(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: u})
	}
	if _, ok := h.lastUnavailableFor(t.Context(), int64(matrixTitle().Key), search(adult)); ok {
		t.Error("the adult reads the child's verdict")
	}
	if _, ok := h.lastUnavailableFor(t.Context(), int64(matrixTitle().Key), search(kid)); !ok {
		t.Error("the child's verdict is gone")
	}
	now = now.Add(time.Second)
	h.setAvailability(t.Context(), int64(matrixTitle().Key), true, time.Hour)
	if _, ok := h.lastUnavailableFor(t.Context(), int64(matrixTitle().Key), search(kid)); ok {
		t.Error("the verdict outlives a play")
	}
	h.setUnavailableFor(t.Context(), int64(matrixTitle().Key), search(kid), time.Hour)
	if err := h.Forget(t.Context(), matrixTitle()); err != nil || h.knownUnavailable(t.Context(), matrixTitle().Key) {
		t.Errorf("Forget keeps the verdict: %v", err)
	}
}

// A refill that found nothing keeps back its own kind for a while and nobody else's.
func TestRefillWaitsForItsOwnSources(t *testing.T) {
	h := newSourceHouse(t, nil)
	one, two := h.twoViewers(sources("", "tor"), sources("", "vip"))
	refill := func(u *core.User) bool {
		req := h.titleSearchRequest(matrixTitle())
		req.Sources = h.sourcesFor(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: u})
		done := h.startSearchRefill(matrixTitle(), req, core.IndexerPurposeDetail)
		if done != nil {
			<-done
		}
		return done != nil
	}
	if !refill(one) || refill(one) {
		t.Fatal("an empty refill is not kept back")
	}
	if !refill(two) {
		t.Error("the other's sources wait too")
	}
	if err := h.Forget(t.Context(), matrixTitle()); err != nil {
		t.Fatal(err)
	}
	if !refill(one) {
		t.Error("Forget does not end the wait")
	}
}

// A profile that leaves nobody to ask says so, and says nothing about the title.
func TestNobodyMayServe(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sources *core.ReleaseSources
		special bool   // every indexer serves only where it is chosen
		fed     string // the indexer whose feed lists the title
		nobody  bool
		asked   string
		channel bool // for a channel, whose bitrate the listed release exceeds
	}{
		{name: "nobody", sources: sources(core.SourcesUsenet, "tor"), nobody: true},
		{name: "asked, and nothing found", sources: sources(core.SourcesUsenet), asked: "nzb"},
		{name: "nothing chosen, and everybody is special", special: true, nobody: true},
		{name: "nobody, and a feed of another", sources: sources(core.SourcesUsenet, "tor"), fed: "nzb", nobody: true},
		{name: "everybody is special, and a feed", special: true, fed: "tor", nobody: true},
		{name: "a channel, nobody, and a feed of another", sources: sources(core.SourcesUsenet, "tor"), fed: "nzb", nobody: true, channel: true},
		{name: "a channel, and a feed of another", sources: sources(core.SourcesUsenet), fed: "tor", asked: "nzb", channel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSourceHouse(t, nil)
			if tc.special {
				for i := range h.cfg.Indexers {
					h.cfg.Indexers[i].OnlyWhereChosen = true
				}
				h.indexed.Reload(h.cfg.Indexers)
			}
			if tc.fed != "" {
				r := rel("fed", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000)
				r.IndexerID, r.Indexer = tc.fed, tc.fed
				if tc.fed == "tor" {
					r.Protocol, r.InfoHash = core.ProtocolTorrent, fmt.Sprintf("%040x", 7)
				}
				h.fed = []core.Release{r}
			}
			h.profile(func(p *core.QualityProfile) { p.Sources = tc.sources })
			ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
			caps := webCaps()
			if tc.channel {
				caps.BroadcastBitrateKbps, caps.MaxBitrateKbps = 6000, 6000
			}
			_, err := h.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: caps})
			var said *core.SourcesError
			if !errors.As(err, &said) || said.Nobody != tc.nobody || said.Profile != "1080p" || h.whom() != tc.asked {
				t.Fatalf("said %v", err)
			}
			if known, _ := h.Available(ctx, matrixTitle().Key); known == tc.nobody {
				t.Fatalf("the title's availability is known: %v", known)
			}
		})
	}
}

// What is held and what was chosen outranks the setting; a listing does not.
func TestSourcesLeaveWhatIsThere(t *testing.T) {
	h := newSourceHouse(t, nil)
	h.profile(func(p *core.QualityProfile) { p.Sources = sources(core.SourcesUsenet) })
	name := "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP"
	row := func(id, indexer, protocol string) core.Release {
		r := rel(id, name, 8000)
		r.IndexerID, r.Indexer, r.Protocol = indexer, indexer, protocol
		if protocol == core.ProtocolTorrent {
			r.InfoHash = fmt.Sprintf("%040x", len(id))
		}
		return withParsed(r)
	}
	profile := h.ProfileForTitle(t.Context(), webCaps(), nil, matrixTitle())
	for _, tc := range []struct {
		name string
		rel  core.Release
		req  core.ResolveRequest
		pin  string
		want bool
	}{
		{name: "a Usenet listing", rel: row("a", "nzb", ""), want: true},
		{name: "a torrent listing", rel: row("b", "tor", core.ProtocolTorrent)},
		{name: "the special one's listing", rel: row("c", "vip", "")},
		{name: "what the library has", rel: row("d", "vault", core.ProtocolTorrent), want: true},
		{name: "a release of no indexer", rel: row("e", "", core.ProtocolTorrent), want: true},
		{name: "a pin", rel: row("f", "tor", core.ProtocolTorrent), pin: "f", want: true},
		{name: "the release asked for", rel: row("g", "tor", core.ProtocolTorrent), req: core.ResolveRequest{Prefer: "g"}, want: true},
	} {
		tc.req.Title, tc.req.Client = matrixTitle(), webCaps()
		trace := &Trace{}
		got, _, err := h.rankCandidates(t.Context(), tc.req, h.titleSearchRequest(matrixTitle()), profile, []core.Release{tc.rel}, trace, tc.pin)
		if err != nil || (len(got) == 1) != tc.want {
			t.Errorf("%s: ranked %d, %v: %+v", tc.name, len(got), err, trace.Candidates)
		}
	}
	// A release that two list is taken from the one that may serve.
	got, _, err := h.rankCandidates(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}, h.titleSearchRequest(matrixTitle()), profile,
		[]core.Release{row("x", "vip", ""), row("y", "nzb", "")}, nil, "")
	if err != nil || len(got) != 1 || got[0].rel.IndexerID != "nzb" {
		t.Errorf("of two listings: %v %v", got, err)
	}
}

// nobodyIndexer finds Usenet releases, but has none of the indexers that were chosen.
type nobodyIndexer struct{ core.Indexer }

func (nobodyIndexer) Serves(p *core.SourcePolicy) (anyone, torrents bool) { return p == nil, p == nil }

// What is there already plays, also where nobody is left to ask for anything else.
func TestWhatIsThereStillPlays(t *testing.T) {
	const name = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP"
	gone := func(c *config.Config) {
		c.Quality.Profiles = slices.Clone(c.Quality.Profiles)
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].Sources = sources("", "gone")
		}
	}
	listed := rel("listed", name, 8000)
	listed.IndexerID = "nzb"
	viewer := &core.User{ID: 7, Username: "viewer"}
	play := func(s *Service) (string, error) {
		ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
		res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: viewer})
		if err != nil {
			return "", err
		}
		return res.Release.ID, nil
	}
	service := func(inner core.Indexer, opts Options) *Service {
		cfg := testCfg()
		gone(&cfg)
		s := New(nobodyIndexer{inner}, fakeHealth{}, store.OpenTest(t), cfg, opts)
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	for _, tc := range []struct {
		name, want string
		service    func() *Service
	}{
		{"nothing there", "", func() *Service { return service(&fakeIndexer{releases: []core.Release{listed}}, Options{}) }},
		{"a pin", "listed", func() *Service {
			s := service(&fakeIndexer{releases: []core.Release{listed}}, Options{})
			if _, err := s.Pin(t.Context(), matrixTitle().Key, "The Signal (1999)", listed, ""); err != nil {
				t.Fatal(err)
			}
			return s
		}},
		{"what the viewer saved", "listed", func() *Service {
			s := service(&fakeIndexer{releases: []core.Release{listed}}, Options{})
			if err := s.RecordViewerChoice(t.Context(), viewer.ID, matrixTitle(), listed.ID, listed, nil); err != nil {
				t.Fatal(err)
			}
			return s
		}},
		{"what the library has", "vault-sample", func() *Service {
			v := &replayVault{entry: vault.Entry{Key: "sample", Kind: vault.KindUsenet, Name: name, Size: 8000 << 20, Health: vault.HealthOK, HealthAt: time.Now()}}
			return service(&fakeIndexer{releases: []core.Release{listed}}, Options{Vault: v, Verifier: v})
		}},
		{"the kept copy", "vault-bt:" + hashTop, func() *Service {
			setup := filmSetup()
			setup.cfg = gone
			w := newKeptWorld(t, setup)
			return w.resolver(&w.held, nobodyIndexer{failingIndexer{t}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := play(tc.service())
			var said *core.SourcesError
			if got != tc.want || tc.want == "" && !(errors.As(err, &said) && said.Nobody) {
				t.Fatalf("plays %q, %v", got, err)
			}
		})
	}
}

// Whether Keep has anybody left to ask goes by the profile, by its own setting, and by
// whether it can keep what is found.
func TestKeepNobodyServes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		profile, keep *core.ReleaseSources
		noUsenet      bool // no provider that Keep can save from
		want          bool
		noSeason      bool // though somebody may be left, a season is searched at nobody
		noNZBs        bool // nor can anybody have an NZB
	}{
		{name: "nothing chosen"},
		{name: "one source", keep: sources("", "tor"), noNZBs: true},
		{name: "the one for special things", keep: sources("", "vip"), noNZBs: true},
		{name: "debrid only", keep: sources(core.SourcesDebrid), noNZBs: true},
		{name: "debrid only, by the profile", profile: sources(core.SourcesDebrid), noNZBs: true},
		{name: "Usenet only", keep: sources(core.SourcesUsenet), noSeason: true},
		{name: "Usenet only, by the profile", profile: sources(core.SourcesUsenet), noSeason: true},
		{name: "one source of NZBs", keep: sources("", "nzb"), noSeason: true},
		{name: "one of each", keep: sources("", "nzb", "tor")},
		{name: "Usenet only without a provider", keep: sources(core.SourcesUsenet), noUsenet: true, want: true, noSeason: true, noNZBs: true},
		{name: "a deleted indexer", keep: sources("", "gone"), want: true, noSeason: true, noNZBs: true},
		{name: "the profile takes what Keep does not", profile: sources(core.SourcesUsenet), keep: sources(core.SourcesDebrid), want: true, noSeason: true, noNZBs: true},
		{name: "the profile alone", profile: sources("", "gone"), want: true, noSeason: true, noNZBs: true},
	} {
		h := newSourceHouse(t, nil)
		h.cfg.Keep = config.Keep{Enabled: true, Versions: []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: tc.keep}}}
		h.profile(func(p *core.QualityProfile) {
			if p.Name == "1080p" {
				p.Sources = tc.profile
			}
		})
		h.keepUsenet = func() bool { return !tc.noUsenet }
		if got := h.KeepNobodyServes(core.KeepAsker{Profile: "1080p"}); got != tc.want {
			t.Errorf("%s: nobody is left: %v", tc.name, got)
		}
		if has, known := h.KeepSeasonSources(core.KeepAsker{Profile: "1080p"}); has == tc.noSeason || !known {
			t.Errorf("%s: a source for a season: %v, %v", tc.name, has, known)
		}
		if has, known := h.KeepSeasonSources(core.KeepAsker{Profile: "4K"}); has == (tc.noSeason && tc.profile == nil) || !known {
			t.Errorf("%s: a source for a season of another profile: %v, %v", tc.name, has, known)
		}
		if _, known := h.KeepSeasonSources(core.KeepAsker{Profile: "a profile that is gone"}); known {
			t.Errorf("%s: it knows a profile that is gone", tc.name)
		}
		if got := h.KeepTakesNZBs(core.KeepAsker{Profile: "1080p"}); got == tc.noNZBs {
			t.Errorf("%s: it may take NZBs: %v", tc.name, got)
		}
		if h.KeepNobodyServes(core.KeepAsker{Profile: "a profile that is gone"}) {
			t.Errorf("%s: an unknown profile is nobody's fault", tc.name)
		}
	}
}

// A season's search asks for all of its episodes together. One of its sources that fails is
// missing for those that may have releases from it, and for no other.
func TestSeasonWithoutASourceThatIsNotAllowed(t *testing.T) {
	for _, down := range []string{"", "tor", "vip"} {
		h := newSourceHouse(t, func(c *config.Config) {
			c.Keep.Enabled = true
			other := c.Quality.Profiles[0]
			other.Name = "nobody's"
			c.Quality.Profiles = append(slices.Clone(c.Quality.Profiles), other)
		})
		h.down = down
		h.profile(func(p *core.QualityProfile) {
			switch p.Name {
			case "1080p":
				p.Sources = sources("", "tor")
			case "4K":
				p.Sources = sources("", "tor", "vip")
			case "nobody's":
				p.Sources = sources("", "gone")
			}
		})
		out, err := reviewSeason(t.Context(), h, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"},
			{Title: lanternEpisode(2, 2), Profile: "4K"}, {Title: lanternEpisode(2, 3), Profile: "nobody's"}})
		if err != nil || len(out) != 3 || h.whom() != "tor vip" {
			t.Fatal(out, err)
		}
		for i, missing := range []bool{down == "tor", down != "", false} {
			// None answers whom the first or the third may ask; the second has another.
			if !out[i].Ranked || errors.Is(out[i].Err, core.ErrSourceUnavailable) != missing || out[i].Silent != (i == 2 || i == 0 && missing) {
				t.Errorf("%q fails, episode %d: silent %v, %v", down, i+1, out[i].Silent, out[i].Err)
			}
		}
	}
}

// Who may be asked for a season is read once, when its search begins: a profile that goes
// away or changes meanwhile has nobody asked whom it did not allow. A search for a name
// that is no profile asks nobody.
func TestSeasonSourcesAreReadOnce(t *testing.T) {
	for _, change := range []string{"gone", "others allowed"} {
		h := newSourceHouse(t, func(c *config.Config) { c.Keep.Enabled = true })
		h.profile(func(p *core.QualityProfile) { p.Sources = sources("", "vip") })
		h.episodeNumbering = func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
			h.profile(func(p *core.QualityProfile) {
				if p.Sources = nil; change == "gone" {
					p.Name += " of old"
				}
			})
			return core.ReleaseNumbering{}, nil
		}
		e := lanternEpisode(2, 1)
		e.ShowIDs.TMDB = 77
		h.down = "vip"
		out, err := reviewSeason(t.Context(), h, []core.KeepSeasonEpisode{{Title: e, Profile: "1080p"}})
		if whom := h.whom(); err != nil || len(out) != 1 || whom != "vip" || !errors.Is(out[0].Err, core.ErrSourceUnavailable) {
			t.Errorf("%s: asked %q, %v, %+v", change, whom, err, out)
		}
	}
	h := newSourceHouse(t, nil)
	if p := h.keepSourcesNow()(core.KeepAsker{Profile: "a profile that is gone"}); p.MayAsk(core.IndexerSource{ID: "tor", Protocol: core.ProtocolTorrent}) {
		t.Error("a name that is no profile may ask")
	}
}

// Keep's setting decides what it takes from a feed and what it puts back.
func TestKeepSourcesBeyondSearches(t *testing.T) {
	h := newSourceHouse(t, nil)
	set := func(s *core.ReleaseSources) {
		h.cfg.Keep = config.Keep{Enabled: true, Versions: []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: s}}}
		h.UpdateConfig(h.cfg)
	}
	fed := func(indexer string) core.Release {
		r := torrent(rel("fed-"+indexer, "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000))
		r.InfoHash, r.IndexerID, r.Indexer = strings.Repeat("a", 40), indexer, indexer
		return r
	}
	take := func(rows ...core.Release) string {
		t.Helper()
		out := h.RankFedForKeep(t.Context(), []core.KeepSeasonEpisode{{Title: matrixTitle(), Profile: "1080p"}}, rows, func() bool { return false })
		if len(out) != 1 || out[0].Err != nil {
			t.Fatalf("feeds: %+v", out)
		}
		var ids []string
		for _, r := range out[0].Eligible {
			ids = append(ids, r.IndexerID)
		}
		return strings.Join(ids, " ")
	}
	if got := take(fed("vip"), fed("tor")); got != "tor" {
		t.Errorf("of a torrent in two feeds Keep took %q", got)
	}
	within := func(protocol string) bool {
		ok, err := h.KeepWithinLimits(matrixTitle(), core.KeepAsker{Profile: "1080p"}, core.Release{Name: "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", Protocol: protocol})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	held := func() int {
		t.Helper()
		rows, err := h.RankHeldForKeep(t.Context(), matrixTitle(), core.KeepAsker{Profile: "1080p"}, []core.Release{fed("vip")})
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if !within(core.ProtocolTorrent) || held() != 1 {
		t.Error("a held torrent counts wherever it came from")
	}
	set(sources(core.SourcesUsenet))
	if take(fed("tor")) != "" || within(core.ProtocolTorrent) || !within(core.ProtocolUsenet) || held() != 0 {
		t.Error("Keep takes debrid copies although it takes Usenet only")
	}
	set(sources("", "vip"))
	if got := take(fed("tor"), fed("vip")); got != "vip" || held() != 1 {
		t.Errorf("Keep named one source and took %q", got)
	}
	// A strict pin takes its release from any feed.
	set(sources("", "tor"))
	if got := take(fed("vip")); got != "" {
		t.Errorf("without a pin Keep took %q", got)
	}
	if _, err := h.Pin(t.Context(), matrixTitle().Key, "The Signal (1999)", fed("vip"), ""); err != nil {
		t.Fatal(err)
	}
	if got := take(fed("vip")); got != "vip" {
		t.Errorf("of the pinned release Keep took %q", got)
	}
	if h.whom() != "" {
		t.Error("somebody was asked")
	}
}

// Whose feeds are read, and that a renamed indexer is the same one.
func TestFeedSources(t *testing.T) {
	h := newSourceHouse(t, nil)
	may := func(id string) bool {
		for _, f := range h.indexed.FeedSources() {
			if f.ID == id {
				return h.FeedSources().MayServe(f.Source)
			}
		}
		t.Fatalf("no feed %s", id)
		return false
	}
	read := func() string {
		var out []string
		for _, id := range []string{"nzb", "tor", "vip"} {
			if may(id) {
				out = append(out, id)
			}
		}
		return strings.Join(out, " ")
	}
	if got := read(); got != "nzb tor" {
		t.Errorf("nothing chosen: %q", got)
	}
	h.cfg.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: sources("", "vip")}}
	h.UpdateConfig(h.cfg)
	if got := read(); got != "nzb tor" {
		t.Errorf("Keep is off: %q", got)
	}
	h.cfg.Keep.Enabled = true
	h.UpdateConfig(h.cfg)
	if got := read(); got != "nzb tor vip" {
		t.Errorf("Keep names the special one: %q", got)
	}
	// A kept title can have a profile that plays nothing.
	h.cfg.Keep.Versions = nil
	h.profile(func(p *core.QualityProfile) {
		if p.Name == "4K" {
			p.Sources = sources("", "vip")
		}
	})
	if got := read(); got != "nzb tor vip" {
		t.Errorf("a kept title's profile names the special one: %q", got)
	}
	// One profile that no rule uses takes everything. It counts for nothing.
	h.cfg.Keep = config.Keep{}
	h.profile(func(p *core.QualityProfile) {
		if p.Name == h.cfg.Quality.Default {
			p.Sources = sources("", "tor")
		}
	})
	h.cfg.Indexers[1].Name = "Renamed"
	h.indexed.Reload(h.cfg.Indexers)
	if got := read(); got != "tor" {
		t.Errorf("the profile in use names one: %q", got)
	}
}

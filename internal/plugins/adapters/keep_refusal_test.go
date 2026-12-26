package adapters_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/cardigann"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

const (
	refusedHash = "cccccccccccccccccccccccccccccccccccccccc"
	heldHash    = "dddddddddddddddddddddddddddddddddddddddd"
)

const signedOutDefinition = `id: session
name: Session
type: public
links: [https://example.invalid/]
caps:
  categorymappings:
    - {id: 1, cat: Movies}
  modes:
    search: [q]
login:
  path: login
  method: post
  inputs:
    remember: 1
  test: {path: index, selector: a.logout}
search:
  paths:
    - path: search
  inputs:
    q: "{{ .Keywords }}"
  rows:
    selector: li
  fields:
    title: {selector: b}
    magnet: {selector: a, attribute: href}
    size: {selector: span}
`

func streamOf(hash string) func(context.Context, plugins.Request) (plugins.Response, error) {
	return func(context.Context, plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 200, Body: json.RawMessage(`{"streams":[{"name":"P\n1080p","title":"Movie 2014 1080p WEB-DL DDP5 1 H 264-XYZ\n4 GB","infoHash":"` + hash + `"}]}`)}, nil
	}
}

// A source that refuses Keep by a rule that never ends for Keep (a missing
// session, a declared one search per window, a tunnel) leaves the pass
// complete: the title settles and the kind is recorded. A spent Keep share
// ends at a known time: the title settles too, and is looked at once more then if that
// is before its own time. With playback-wide limits and outages nobody knows when: there
// is a look more in half an hour if no source answered at all.
func TestKeepRefusalVerdicts(t *testing.T) {
	type refusal struct {
		fixture string
		want    string // recorded coverage; "" for a control row
		share   bool
	}
	for _, r := range []refusal{
		{core.KeepCoverageSignedOut, core.KeepCoverageSignedOut, false},
		{core.KeepCoverageSourceLimit, core.KeepCoverageSourceLimit, false},
		{"indexer-limit", core.KeepCoverageSourceLimit, false},
		{core.KeepCoverageTunnel, core.KeepCoverageTunnel, false},
		{core.KeepCoverageSourceShare, core.KeepCoverageSourceShare, true},
		{core.KeepCoverageIndexerShare, core.KeepCoverageIndexerShare, true},
		{core.KeepCoverageTunnelRanking, core.KeepCoverageTunnelRanking, false},
		{core.KeepCoverageTunnelCondition, core.KeepCoverageTunnelCondition, false},
		{"whole-allowance", "", false},
		{"outage", "", false},
	} {
		for _, held := range []bool{false, true} {
			name := r.fixture
			if held {
				name += "/held"
			}
			t.Run(name, func(t *testing.T) {
				inTheEvening(t, func(t *testing.T) { runRefusal(t, r.fixture, r.want, r.share, held) })
			})
		}
	}
	// Mixed passes. Beside an outage or a spent share a refusal by policy is recorded,
	// and changes nothing of when the title is looked at again.
	for _, r := range []refusal{
		{core.KeepCoverageSignedOut + "+outage", core.KeepCoverageSignedOut, false},
		{core.KeepCoverageTunnelRanking + "+outage", core.KeepCoverageTunnelRanking, false},
		{core.KeepCoverageSignedOut + "+" + core.KeepCoverageSourceShare, "signed-out,source-share", true},
		{core.KeepCoverageTunnelRanking + "+" + core.KeepCoverageIndexerShare, "indexer-share,tunnel-ranking", true},
	} {
		t.Run(r.fixture, func(t *testing.T) {
			inTheEvening(t, func(t *testing.T) { runRefusal(t, r.fixture, r.want, r.share, false) })
		})
	}
}

// inTheEvening runs a test by a clock of its own, from 20:00 UTC: a share of the day ends
// before the title's own time then.
func inTheEvening(t *testing.T, test func(t *testing.T)) {
	b, err := vault.Encode(&vault.Record{}) // its compressor is all tests', and no bubble's
	if err != nil {
		t.Fatal(err)
	}
	_, _ = vault.Decode(b)
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2020, 6, 1, 20, 0, 0, 0, time.UTC))) // the film is out
		test(t)
	})
}

func runRefusal(t *testing.T, kind, want string, share, held bool) {
	ctx := t.Context()
	e := newStreamTestEnv(t)
	db := store.OpenTest(t)
	backends := map[string]newznab.Backend{}
	var cfgs []config.Indexer
	var transport http.RoundTripper
	addPlugin := func(id string, limits map[string]any, h func(context.Context, plugins.Request) (plugins.Response, error)) newznab.Backend {
		rec := e.installSourcePlugin("community.example."+id, id, "indexer", "", limits, h)
		b := e.addonBackend(rec, id)
		backends[id] = b
		cfgs = append(cfgs, config.Indexer{Enabled: true, ID: id, Name: id, Kind: config.IndexerKindAddon, Plugin: rec.ID, Protocol: core.ProtocolTorrent})
		return b
	}
	other := core.SearchRequest{Type: core.TypeMovie, Title: "Other", Year: 2001, IDs: core.IDs{IMDB: "tt0000001"}}
	signedOut := func() {
		site := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		})}
		svc := cardigann.New(cardigann.Options{HTTPClient: site})
		if _, err := svc.Install(ctx, []byte(signedOutDefinition), "", ""); err != nil {
			t.Fatal(err)
		}
		cfg := config.Indexer{ID: "site", Name: "site", Kind: config.IndexerKindCardigann, Definition: "session", URL: "https://site.invalid", Enabled: true, Protocol: core.ProtocolTorrent}
		b, err := svc.Backend(cfg)
		if err != nil {
			t.Fatal(err)
		}
		backends["site"] = b
		cfgs = append(cfgs, cfg)
	}
	// setup adds the sources for one refusal kind (or control).
	setup := func(kind string) {
		switch kind {
		case core.KeepCoverageSignedOut:
			signedOut()
		case core.KeepCoverageSourceLimit:
			addPlugin("refusing", map[string]any{"searchPerHour": 1}, streamOf(refusedHash))
		case core.KeepCoverageTunnel:
			addPlugin("refusing", nil, streamOf(refusedHash))
			e.mgr.SetSidecarState(func(rec plugins.Record) (bool, bool) { return rec.ID == "community.example.refusing", false })
		case core.KeepCoverageSourceShare:
			b := addPlugin("refusing", map[string]any{"searchPerHour": 4}, streamOf(refusedHash))
			for range 2 { // Keep's half of four
				if _, err := b.Search(core.WithKeptBackground(ctx), other, func(context.Context, string) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
		case core.KeepCoverageTunnelRanking, core.KeepCoverageTunnelCondition:
			// The source answers; the profile ranks with a plugin that needs a
			// tunnel.
			addPlugin("answering", nil, streamOf(refusedHash))
		case "whole-allowance":
			b := addPlugin("refusing", map[string]any{"searchPerHour": 4}, streamOf(refusedHash))
			for range 4 { // playback spends the whole allowance
				if _, err := b.Search(core.WithExplicitPlay(ctx), other, func(context.Context, string) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
		case "outage":
			addPlugin("down", nil, func(context.Context, plugins.Request) (plugins.Response, error) {
				return plugins.Response{}, errors.New("down")
			})
		case core.KeepCoverageIndexerShare:
			// A daily limit of four leaves Keep two requests: the first queries
			// are answered (empty), the next fallback query is refused.
			fallthrough
		case "indexer-limit":
			// A daily limit of two leaves background work nothing on any day.
			limit := 4
			if kind == "indexer-limit" {
				limit = 2
			}
			cfgs = append(cfgs, config.Indexer{ID: "nzb", Name: "nzb", URL: "https://nzb.invalid", Enabled: true, APIKey: "k", Protocol: core.ProtocolTorrent, DailyLimit: limit})
			transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				body := `<rss><channel></channel></rss>`
				if r.URL.Query().Get("t") == "caps" {
					body = `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q,imdbid"/></searching></caps>`
				}
				rec := httptest.NewRecorder()
				rec.WriteString(body)
				res := rec.Result()
				res.Request = r
				return res, nil
			})
		}
	}
	parts := map[string]bool{}
	for _, part := range strings.Split(kind, "+") {
		parts[part] = true
		setup(part)
	}
	if held {
		addPlugin("held", nil, streamOf(heldHash))
	}
	fleet := newznab.NewManager(nil, cfgs, newznab.Options{UnguardedTransportForTests: transport, Backend: func(cfg config.Indexer) (newznab.Backend, error) { return backends[cfg.ID], nil }})
	t.Cleanup(fleet.Close)
	cfg := config.Defaults(t.TempDir())
	for i := range cfg.Quality.Profiles {
		if parts[core.KeepCoverageTunnelRanking] {
			cfg.Quality.Profiles[i].PluginScores = map[string]json.RawMessage{tunnelStep: json.RawMessage(`{}`)}
		}
		if parts[core.KeepCoverageTunnelCondition] {
			cfg.Quality.Profiles[i].ReleaseRules = []core.ReleaseRule{{ID: "dub", Name: "Dub", Action: "avoid", Conditions: []core.ReleaseCondition{{Field: tunnelStep, Operator: "equals", Value: "dub"}}}}
		}
	}
	res := resolver.New(fleet, nil, db, cfg, resolver.Options{})
	t.Cleanup(func() { _ = res.Close() })
	if parts[core.KeepCoverageTunnelRanking] || parts[core.KeepCoverageTunnelCondition] {
		reg := extend.New()
		man := plugins.Manifest{ID: "test.tunnel", Version: "1", Ether: &plugins.EtherBlock{Contributes: plugins.Contributes{RankingSteps: []plugins.RankingStepMeta{{Key: "dub", Label: "Dub"}}, RuleConditions: []plugins.RuleConditionMeta{{Key: "dub", Label: "Dub"}}}}}
		if err := reg.Register(plugins.DescriptorsFor(man)...); err != nil {
			t.Fatal(err)
		}
		res.SetExtendRegistry(reg)
		res.SetRankingHooks(adapters.Ranking{Manager: tunnelRanking{}, Registry: reg})
	}
	runVerdict(t, ctx, db, res, kind, want, share, held, parts[core.KeepCoverageIndexerShare])
}

// runVerdict runs Keep passes over the configured sources and checks the
// job's verdict.
func runVerdict(t *testing.T, ctx context.Context, db *sql.DB, res *resolver.Service, kind, want string, share, held, indexerShare bool) {
	st := keep.NewStore(db, nil)
	st.SetDatabaseClock(func(context.Context) (time.Time, error) { return time.Now(), nil })
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	title := &core.Title{Type: core.TypeMovie, Key: core.MovieKey(157336), Title: "Movie", Year: 2014, IDs: core.IDs{IMDB: "tt0816692", TMDB: 157336}}
	k, err := st.Add(ctx, keep.Keep{TitleKey: title.Key, Profile: "1080p"}, keep.Reason{Reason: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	j, err := st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})
	if err != nil {
		t.Fatal(err)
	}
	src := match.Sources{RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil }, Store: st, Vault: v, Search: res.SearchForKeep, Inventories: func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "one", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{heldHash: {{ID: "held", State: debrid.ObservedFinished}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{{Path: "Movie.2014.1080p.WEB-DL.mkv", Size: 4 << 30, Selected: true}}, nil
		}}}
	}}
	// A second title ends each walk once the first job's decision commits.
	end, err := st.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1), Profile: k.Profile}, keep.Reason{Reason: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddJob(ctx, keep.Job{KeepID: end.ID, Kind: keep.JobAdd}); err != nil {
		t.Fatal(err)
	}
	pass := func() keep.Job {
		t.Helper()
		walk, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		src.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			if key != title.Key {
				stop()
				return nil, context.Canceled
			}
			return title, nil
		}
		c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
		runner.Runner{Store: st, Cluster: c, Enabled: func() bool { return true }, NewPass: src.LeaderPass}.Run(walk)
		if errors.Is(walk.Err(), context.DeadlineExceeded) {
			t.Fatal("walk did not reach the second title")
		}
		out, err := st.Job(ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	got := pass()
	now := time.Now()
	switch {
	case held && kind == core.KeepCoverageTunnelCondition:
		// A rule on a condition Keep cannot evaluate refuses every release,
		// the held one too: Keep never adds what the rule could exclude.
		if got.Status != keep.JobParked || got.Reason != keep.ReasonAwaitingAdd || got.Coverage != want {
			t.Fatalf("held behind a tunnel condition: status %s reason %q coverage %q", got.Status, got.Reason, got.Coverage)
		}
	case held:
		// Any held release is a match even if a source was missing.
		if got.Status != keep.JobDone || got.Coverage != want {
			t.Fatalf("held: status %s coverage %q, want done %q", got.Status, got.Coverage, want)
		}
	default:
		own := 6 * time.Hour
		next, again := now.Add(own), true
		switch {
		case share && indexerShare:
			y, m, d := now.UTC().Date()
			next = time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
		case share, kind == "whole-allowance": // it says when
			next = now.Add(time.Hour)
		case kind == "outage", kind == core.KeepCoverageSignedOut+"+outage": // nobody answered
			next = now.Add(30 * time.Minute)
		default:
			again = false
		}
		if got.Status != keep.JobParked || got.Reason != keep.ReasonAwaitingAdd || got.Coverage != want || got.LooksAgain() != again ||
			got.WaitUntil.Before(next.Add(-time.Minute)) || got.WaitUntil.After(next.Add(12*time.Minute)) {
			t.Fatalf("status %s reason %q wait %v, want %v, coverage %q", got.Status, got.Reason, got.WaitUntil, next, got.Coverage)
		}
		if !again {
			return
		}
		// Whatever is missing then, the next look is at the title's own time.
		time.Sleep(time.Until(got.WaitUntil))
		got.RetryAt, got.WaitUntil = time.Time{}, time.Time{} // before the second title
		if _, err := st.UpdateJob(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got = pass(); got.Status != keep.JobParked || got.Reason != keep.ReasonAwaitingAdd || got.LooksAgain() || time.Until(got.WaitUntil) < own-time.Minute {
			t.Fatalf("the second look: status %s reason %q wait %v coverage %q", got.Status, got.Reason, got.WaitUntil, got.Coverage)
		}
	}
}

const tunnelStep = "plugin:test.tunnel/dub"

// tunnelRanking is a ranking plugin whose runtime needs a tunnel. Keep
// never runs it; were it run, it would prefer and match every release.
type tunnelRanking struct{ plugins.HotRuntime }

func (tunnelRanking) HotReady(string) (plugins.HotRuntime, bool)                   { return tunnelRanking{}, true }
func (tunnelRanking) RecordRanking(context.Context, string, plugins.RankingReport) {}
func (tunnelRanking) HotShadow(string) bool                                        { return false }
func (tunnelRanking) HotTunnel(context.Context, string) (bool, error)              { return true, nil }
func (tunnelRanking) HasRankKey() bool                                             { return true }
func (tunnelRanking) HasCondMatch() bool                                           { return true }
func (tunnelRanking) Budgets() plugins.HotBudgets {
	return plugins.HotBudgets{PerCandidate: time.Second, PerBatch: time.Minute}
}
func (tunnelRanking) RankBatch(_ context.Context, facts []plugins.CandidateFacts, _ json.RawMessage) ([]int64, plugins.HotOutcome, error) {
	keys := make([]int64, len(facts))
	for i := range keys {
		keys[i] = 10
	}
	return keys, plugins.HotOutcome{Status: "ok"}, nil
}
func (tunnelRanking) CondMatch(context.Context, plugins.CandidateFacts, string, json.RawMessage) (bool, plugins.HotOutcome, error) {
	return true, plugins.HotOutcome{Status: "ok"}, nil
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

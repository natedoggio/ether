package resolver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
)

// askers are first versions with these profiles.
func askers(profiles ...string) (of []core.KeepAsker) {
	for _, name := range profiles {
		of = append(of, core.KeepAsker{Profile: name})
	}
	return of
}

// kindsHouse is a household with a source of each kind, that counts the requests at each.
// The profile "all" may ask all of them but "more", which "wide" may ask too.
type kindsHouse struct {
	*Service
	cfg  config.Config
	mu   sync.Mutex
	sent map[string]int
	does string // what each source does: rows, empty, fails or later
}

var kindsOfSource = []string{"usenet", "tracker", "site", "addon", "hosted", "more"}

func (h *kindsHouse) note(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sent[id]++
}

// asks has a version search, and says how often each source was asked.
func (h *kindsHouse) asks(t *testing.T, q core.KeepRound) (core.KeepReview, []core.KeepAsker, string) {
	t.Helper()
	clear(h.sent)
	q.Now = time.Now()
	r, err := h.ReviewVersionForKeep(t.Context(), matrixTitle(), q)
	if err != nil && !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatal(err)
	}
	if sent := h.requests(); r.Asked != (sent != "0 0 0 0 0 0") || r.Asked != (r.Read != nil) {
		t.Errorf("sent %s, and it says %t", sent, r.Asked)
	}
	return r.KeepReview, r.Serves, h.requests()
}

// versionsOf are other versions that a person waits for, with these profiles.
func versionsOf(profiles ...string) (out []core.KeepVersion) {
	for _, p := range profiles {
		out = append(out, core.KeepVersion{KeepAsker: core.KeepAsker{Profile: p}})
	}
	return out
}

func (h *kindsHouse) requests() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, id := range kindsOfSource {
		out = append(out, fmt.Sprint(h.sent[id]))
	}
	return strings.Join(out, " ")
}

type kindsSite struct {
	h  *kindsHouse
	id string
}

func (s kindsSite) SearchDependsOnPurpose(context.Context) bool { return s.id == "hosted" }

func (s kindsSite) Search(ctx context.Context, _ core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	if err := reserve(ctx, "hit"); err != nil {
		return nil, err
	}
	s.h.note(s.id)
	switch s.h.does {
	case "fails":
		return nil, core.ErrSourceUnavailable
	case "rows":
		return []core.Release{{ID: s.id, GUID: s.id, Name: "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", InfoHash: fmt.Sprintf("%040x", len(s.id)), Protocol: core.ProtocolTorrent, Size: 8e9}}, nil
	}
	return nil, nil
}

func (kindsSite) FetchNZB(context.Context, core.Release, func(context.Context, string) error) ([]byte, error) {
	return nil, core.ErrNotFound
}

func (kindsSite) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	return r, nil
}

func newKindsHouse(t *testing.T, does string) *kindsHouse { return newStoredKindsHouse(t, nil, does) }

// newStoredKindsHouse is newKindsHouse whose use of the indexers is written to db.
func newStoredKindsHouse(t *testing.T, db *sql.DB, does string) *kindsHouse {
	t.Helper()
	h := &kindsHouse{sent: map[string]int{}, does: does, cfg: testCfg()}
	h.cfg.Quality.Rules, h.cfg.Keep.Enabled = nil, true
	h.cfg.Indexers = []config.Indexer{
		{ID: "usenet", Name: "News", URL: "https://usenet.invalid", APIKey: "k", Enabled: true},
		{ID: "tracker", Name: "Tracker", URL: "https://tracker.invalid", APIKey: "k", Enabled: true, Protocol: "torrent"},
		{ID: "more", Name: "More", URL: "https://more.invalid", APIKey: "k", Enabled: true, Protocol: "torrent"},
		{ID: "site", Name: "Site", URL: "https://site.invalid", Kind: config.IndexerKindCardigann, Definition: "x", Protocol: "torrent", Enabled: true},
		{ID: "addon", Name: "Links", Kind: config.IndexerKindAddon, Plugin: "a", Protocol: "torrent", Enabled: true},
		{ID: "hosted", Name: "Hosted", Kind: config.IndexerKindAddon, Plugin: "b", Protocol: "torrent", Enabled: true},
	}
	first := h.cfg.Quality.Profiles[0]
	for name, of := range map[string][]string{"all": kindsOfSource[:5], "small": kindsOfSource[:5], "late": kindsOfSource[:5], "wide": kindsOfSource} {
		p := first
		p.Name, p.Sources = name, sources("", of...)
		switch name { // nothing else that they want is a question to the sources
		case "small", "late":
			p.MaxHeight, p.AllowHDR, p.QualityOrder, p.ReleaseRules = 1080, false, nil, plainRule("prefer", "source", "webdl")
		case "wide":
			p.MaxHeight, p.AllowHDR, p.Upgrade = 2160, true, upgradeSettings()
		}
		h.cfg.Quality.Profiles = append(slices.Clone(h.cfg.Quality.Profiles), p)
	}
	m := newznab.NewManager(db, h.cfg.Indexers, newznab.Options{
		Backend: func(c config.Indexer) (newznab.Backend, error) { return kindsSite{h, c.ID}, nil },
		UnguardedTransportForTests: houseTransport(func(r *http.Request) (*http.Response, error) {
			id, _, _ := strings.Cut(r.URL.Host, ".")
			answer := func(status int, body string, header http.Header) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: header, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			if r.URL.Query().Get("t") == "caps" {
				return answer(200, houseCaps, http.Header{})
			}
			h.note(id)
			switch h.does {
			case "fails":
				return answer(500, "", http.Header{})
			case "later":
				return answer(429, "", http.Header{"Retry-After": {"7200"}})
			case "rows":
				hash := ""
				if id != "usenet" {
					hash = `<torznab:attr xmlns:torznab="t" name="infohash" value="` + fmt.Sprintf("%040x", len(id)*100) + `"/>`
				}
				return answer(200, `<rss><channel><item><title>The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP</title><guid>https://`+r.URL.Host+`/1</guid><size>8000000000</size><link>https://`+r.URL.Host+`/get/1</link><category>2000</category>`+hash+`</item></channel></rss>`, http.Header{})
			}
			return answer(200, `<rss><channel></channel></rss>`, http.Header{})
		})})
	t.Cleanup(m.Close)
	accounts := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "k", Enabled: true}}}, debrid.Options{
		Logger: slog.New(slog.DiscardHandler),
		NewProvider: func(config.DebridProvider, debrid.ProviderOptions) (debrid.Provider, error) {
			return &realDebridLike{inAcct: map[string]string{}}, nil
		}})
	t.Cleanup(accounts.Close)
	h.Service = New(debrid.NewIndexer(m, accounts), nil, nil, h.cfg, Options{KeepUsenet: func() bool { return true }, KeepMayFetch: func(core.Release) bool { return true }})
	t.Cleanup(func() { _ = h.Service.Close() })
	return h
}

// The versions of a title cost each source one request in a round, whatever it answers.
func TestVersionsCostOneSearch(t *testing.T) {
	for _, does := range []string{"rows", "empty", "fails", "later"} {
		t.Run(does, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, began := newKindsHouse(t, does), time.Now()
				time.Sleep(time.Millisecond)
				small, wide, all := core.KeepRound{KeepAsker: core.KeepAsker{Profile: "small"}, Since: began}, core.KeepRound{KeepAsker: core.KeepAsker{Profile: "wide"}, Since: began}, core.KeepRound{KeepAsker: core.KeepAsker{Profile: "all"}, Since: began}
				all.Due = versionsOf("small")
				r, asked, sent := h.asks(t, all)
				if sent != "1 1 1 1 1 0" || !slices.Equal(asked, askers("small")) {
					t.Fatalf("the first: %s for %v", sent, asked)
				}
				time.Sleep(time.Minute)
				if again, asked, sent := h.asks(t, small); sent != "0 0 0 0 0 0" || asked != nil || len(again.Eligible) != len(r.Eligible) {
					t.Errorf("the second: %s for %v, %d of %d releases", sent, asked, len(again.Eligible), len(r.Eligible))
				}
				if one := newKindsHouse(t, does); true {
					_, _ = one.ReviewForKeep(t.Context(), matrixTitle(), core.KeepAsker{Profile: "all"})
					if got := one.requests(); got != "1 1 1 1 1 0" {
						t.Errorf("one version: %s", got)
					}
				}
				// All of them at once is one search too.
				h = newKindsHouse(t, does)
				all.Due = versionsOf("small", "wide")
				_, _, sent = h.asks(t, all)
				_, _, two := h.asks(t, small)
				if _, _, three := h.asks(t, wide); sent != "1 1 1 1 1 1" || two+three != strings.Repeat("0 0 0 0 0 0", 2) {
					t.Errorf("three versions: %s, then %s, then %s", sent, two, three)
				}
			})
		})
	}
}

// Who has an answer, and who asks: one that may ask more than was asked, or for whom the
// round is too old, or whose settings changed.
func TestWhoARoundServes(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
		do   func(h *kindsHouse, q *core.KeepRound)
		asks bool
	}{
		{"at once", 0, nil, false},
		{"within the hour", 59 * time.Minute, nil, false},
		{"an hour later", time.Hour, nil, true},
		{"somebody pressed after that search", time.Minute, func(_ *kindsHouse, q *core.KeepRound) { q.Since = time.Now() }, true},
		{"or at the same instant", 0, func(_ *kindsHouse, q *core.KeepRound) { q.Since = time.Now() }, true},
		{"it was made for that press", 0, func(_ *kindsHouse, q *core.KeepRound) { q.Profile, q.Since = "all", time.Now() }, false},
		{"and for that of the version beside it", 0, func(_ *kindsHouse, q *core.KeepRound) { q.Profile, q.Since = "late", time.Now() }, false},
		{"nobody pressed", 0, func(_ *kindsHouse, q *core.KeepRound) { q.Since = time.Time{} }, false},
		{"one source more", 0, func(_ *kindsHouse, q *core.KeepRound) { q.Profile = "wide" }, true},
		{"other settings", 0, func(h *kindsHouse, _ *core.KeepRound) { h.UpdateConfig(h.cfg) }, true},
		{"after a restart", 0, func(h *kindsHouse, _ *core.KeepRound) { h.keepRounds.last = nil }, true},
		{"the title made room", 0, func(h *kindsHouse, _ *core.KeepRound) {
			for n := range keepRoundsMost {
				h.keepRounds.put(&keepRound{title: core.MovieKey(int64(900 + n)), at: time.Now()}, h.keepRounds.gen)
			}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newKindsHouse(t, "empty")
				began := time.Now()
				time.Sleep(time.Millisecond)
				late := core.KeepVersion{KeepAsker: core.KeepAsker{Profile: "late"}, Since: time.Now()}
				h.asks(t, core.KeepRound{KeepAsker: core.KeepAsker{Profile: "all"}, Since: time.Now(), Due: []core.KeepVersion{late}})
				time.Sleep(tc.wait)
				q := core.KeepRound{KeepAsker: core.KeepAsker{Profile: "small"}, Since: began}
				if tc.do != nil {
					tc.do(h, &q)
				}
				if _, _, sent := h.asks(t, q); (sent != "0 0 0 0 0 0") != tc.asks {
					t.Errorf("sent %s", sent)
				}
			})
		})
	}
}

// The other versions of a round read its answer, and nobody is asked by that: also where a
// source could be asked again by now, or none, and when the title has made room for others.
func TestRoundIsReadByItsVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		does    string // what the sources do for the first version
		profile string
		do      func(h *kindsHouse)
		over    bool
	}{
		{"it is there", "empty", "small", nil, false},
		{"no source answered, and the wait is over", "fails", "small", func(*kindsHouse) { time.Sleep(50 * time.Minute) }, false},
		{"it may ask more", "empty", "wide", nil, true},
		{"the settings were saved", "empty", "small", func(h *kindsHouse) { h.UpdateConfig(h.cfg) }, true},
		{"it is out of the memory", "empty", "small", func(h *kindsHouse) { h.keepRounds.last = nil }, false},
		{"the service is closed", "empty", "small", func(h *kindsHouse) { h.keepRounds.close() }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newKindsHouse(t, tc.does)
				first, _ := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: "all"}, Now: time.Now()})
				if tc.do != nil {
					tc.do(h)
				}
				clear(h.sent)
				if _, err := first.Read(t.Context(), matrixTitle(), core.KeepAsker{Profile: tc.profile}); errors.Is(err, core.ErrKeepRoundOver) != tc.over || h.requests() != "0 0 0 0 0 0" {
					t.Errorf("sent %s: %v", h.requests(), err)
				}
			})
		})
	}
	h := newKindsHouse(t, "rows")
	first, _ := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: "all"}, Now: time.Now()})
	other := matrixTitle()
	other.Key++
	if _, err := first.Read(t.Context(), other, core.KeepAsker{Profile: "small"}); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("for another title: %v", err)
	}
}

// A version whose title is left alone for a while goes by what is held, and asks nobody.
func TestVersionAsksNobodyWhileItsTitleRests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, began := newKindsHouse(t, "empty"), time.Now()
		held := func(profile string) error {
			clear(h.sent)
			out, err := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: profile}, Now: time.Now(), Since: began, Due: versionsOf("wide"), Held: true})
			if out.Asked || out.Read != nil || h.requests() != "0 0 0 0 0 0" {
				t.Errorf("%s: %s, it says %t", profile, h.requests(), out.Asked)
			}
			return err
		}
		if err := held("small"); !errors.Is(err, core.ErrKeepRoundOver) {
			t.Errorf("before any: %v", err)
		}
		time.Sleep(time.Millisecond)
		h.asks(t, core.KeepRound{KeepAsker: core.KeepAsker{Profile: "all"}, Since: began})
		if err := held("small"); err != nil {
			t.Errorf("it is there: %v", err)
		}
		if err := held("wide"); !errors.Is(err, core.ErrKeepRoundOver) {
			t.Errorf("it may ask more: %v", err)
		}
		time.Sleep(keepRoundTime)
		if err := held("small"); !errors.Is(err, core.ErrKeepRoundOver) {
			t.Errorf("an hour later: %v", err)
		}
	})
}

// What a round found leaves the memory after an hour, also if nobody asks again.
func TestRoundsLeaveTheMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newKindsHouse(t, "rows")
		h.asks(t, core.KeepRound{KeepAsker: core.KeepAsker{Profile: "all"}, Since: time.Now()})
		h.keepRounds.mu.Lock()
		had := len(h.keepRounds.last)
		h.keepRounds.mu.Unlock()
		time.Sleep(keepRoundTime + time.Second)
		h.keepRounds.mu.Lock()
		defer h.keepRounds.mu.Unlock()
		if had != 1 || len(h.keepRounds.last) != 0 {
			t.Errorf("%d, then %d", had, len(h.keepRounds.last))
		}
	})
}

// One that another took the place of leaves it at once, and does not wait for its hour.
func TestReplacedRoundsLeaveTheMemory(t *testing.T) {
	var k keepRounds
	add := func(n int) weak.Pointer[keepRound] {
		r := &keepRound{title: core.MovieKey(int64(n)), at: time.Now()}
		k.put(r, k.gen)
		return weak.Make(r)
	}
	first := add(1)
	for n := range keepRoundsMost {
		add(n + 2)
	}
	last := add(20)
	if runtime.GC(); first.Value() != nil || last.Value() == nil {
		t.Error("the ninth title did not take the place of the first")
	}
	k.drop()
	if runtime.GC(); last.Value() != nil {
		t.Error("it is there after a change of the settings")
	}
}

// All rounds together have so many rows at most, the last one whatever it has; there is one
// timer while there is a round, and none after the last, nor after the end.
func TestRoundsAreLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var k keepRounds
		put := func(title, rows int) {
			k.put(&keepRound{title: core.MovieKey(int64(title)), at: time.Now(), rows: make([]core.Release, rows)}, k.gen)
		}
		has := func(want ...int64) {
			t.Helper()
			var got []int64
			for _, r := range k.last {
				got = append(got, r.title.TMDB())
			}
			if !slices.Equal(got, want) || (k.sweep != nil) != (len(want) > 0) {
				t.Errorf("%v, a timer %v; want %v", got, k.sweep != nil, want)
			}
		}
		put(1, 4000)
		put(2, 4000)
		put(3, 2000)
		has(1, 2, 3)
		put(4, 5000)
		has(3, 4)
		put(5, keepRoundsRows+1)
		has(5)
		time.Sleep(keepRoundTime / 2)
		put(6, 0)
		has(6)
		time.Sleep(keepRoundTime/2 + time.Second)
		has(6) // the timer of the one before it is over
		k.drop()
		has()
		put(7, 1)
		k.close()
		has()
		put(8, 1)
		has()
	})
}

// A round is no answer for NZBs if none were kept when it was asked, and one with nobody to
// ask is none that anything is read of.
func TestRoundsAndWhoWasAsked(t *testing.T) {
	h := newKindsHouse(t, "rows")
	q := core.KeepRound{KeepAsker: core.KeepAsker{Profile: "all"}, Now: time.Now()}
	r := &keepRound{at: q.Now, usenet: false}
	if h.keepsNZBs() == h.roundServes(r, q, core.SearchRequest{}, false) {
		t.Errorf("Usenet is on %v, and it serves %v", h.keepsNZBs(), !h.keepsNZBs())
	}
	r.usenet = true
	if !h.roundServes(r, q, core.SearchRequest{}, false) {
		t.Error("one that nobody could be asked for is asked for again at once")
	}
	if q.Now = q.Now.Add(nobodyFor); h.roundServes(r, q, core.SearchRequest{}, false) {
		t.Error("and never again")
	}
}

// The versions of the tests, by the indexers that their profiles may use.
var versionProfiles = map[string][]string{"tracker": {"tor"}, "special": {"vip"}, "both": {"tor", "vip"}, "nobody": {"gone"}}

func versionHouse(c *config.Config) {
	c.Keep.Enabled = true
	first := c.Quality.Profiles[0]
	for name, of := range versionProfiles {
		p := first
		p.Name, p.Sources = name, sources("", of...)
		c.Quality.Profiles = append(slices.Clone(c.Quality.Profiles), p)
	}
}

func newVersionHouse(t *testing.T) *sourceHouse {
	h := newSourceHouse(t, versionHouse)
	h.titles["tor"], h.titles["vip"] = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", "The.Signal.1999.1080p.BluRay.x264-GRP"
	return h
}

// says is a review in words: what it has, and what it went without, from now.
func says(r core.KeepReview, err error) string {
	var out []string
	for _, rel := range r.Eligible {
		out = append(out, rel.IndexerID)
	}
	var gap *core.KeepGapError
	switch {
	case errors.As(err, &gap):
		out = append(out, fmt.Sprintf("missing for %s, nobody %v", time.Until(gap.Until).Round(time.Minute), gap.Nobody))
	case errors.Is(err, core.ErrSourceUnavailable):
		out = append(out, "missing")
	case err != nil:
		out = append(out, err.Error())
	}
	return strings.Join(append(out, fmt.Sprint("rows ", r.IndexerRows)), ", ")
}

// What a version has of a search for several is what it would have had of its own: what its
// sources list, which of them are missing, when to ask again and whether anybody answered.
func TestVersionAnswersAsAlone(t *testing.T) {
	profiles := []string{"both", "tracker", "special", "nobody"}
	for _, tc := range []struct {
		name string
		set  func(*sourceHouse)
		want [4]string
	}{
		{"all answer", func(*sourceHouse) {}, [4]string{"vip, tor, rows 2", "tor, rows 1", "vip, rows 1", "rows 0"}},
		{"one fails", func(h *sourceHouse) { h.down = "tor" }, [4]string{"vip, missing, rows 1", "missing for 30m0s, nobody true, rows 0", "vip, rows 1", "rows 0"}},
		{"one never answers", func(h *sourceHouse) { h.slow = "tor" }, [4]string{"vip, missing, rows 1", "missing for 30m0s, nobody true, rows 0", "vip, rows 1", "rows 0"}},
		{"one says when", func(h *sourceHouse) { h.later = "vip" }, [4]string{"tor, missing for 1h0m0s, nobody false, rows 1", "tor, rows 1", "missing for 1h0m0s, nobody true, rows 0", "rows 0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newVersionHouse(t)
				tc.set(h)
				ask := func(h *sourceHouse, profile string, due ...string) string {
					ctx, coverage := core.WithSearchCoverage(t.Context())
					r, err := h.ReviewVersionForKeep(ctx, matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: profile}, Now: time.Now(), Due: versionsOf(due...)})
					if kinds := coverage.KeepCoverage(); len(kinds) > 0 {
						t.Errorf("%s: refused as %v", profile, kinds)
					}
					return says(r.KeepReview, err)
				}
				for i, profile := range profiles {
					if got := ask(h, profile, profiles[1:]...); got != tc.want[i] {
						t.Errorf("%s: %q, want %q", profile, got, tc.want[i])
					}
					alone := newVersionHouse(t)
					tc.set(alone)
					if got := says(alone.ReviewForKeep(t.Context(), matrixTitle(), core.KeepAsker{Profile: profile})); got != tc.want[i] {
						t.Errorf("%s by itself: %q, want %q", profile, got, tc.want[i])
					}
				}
				if h.requests != 2 {
					t.Errorf("%d requests", h.requests)
				}
			})
		})
	}
}

// Whoever has a title searched for hears what became of the sources, for a title in one
// version and in several: a list of titles goes by it.
func TestAnswersReachWhoAsks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      func(*sourceHouse)
		answered bool
		again    time.Duration
	}{
		{"it answers", func(*sourceHouse) {}, true, 0},
		{"it fails", func(h *sourceHouse) { h.down = "tor" }, false, 0},
		{"it says when", func(h *sourceHouse) { h.later = "tor" }, false, time.Hour},
	} {
		synctest.Test(t, func(t *testing.T) {
			for _, several := range []bool{false, true} {
				h := newVersionHouse(t)
				tc.set(h)
				ctx, a := core.WithSourceAnswers(core.WithListSearch(t.Context()))
				if several {
					_, _ = h.ReviewVersionForKeep(ctx, matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: "tracker"}, Now: time.Now()})
				} else {
					_, _ = h.ReviewForKeep(ctx, matrixTitle(), core.KeepAsker{Profile: "tracker"})
				}
				if at, _ := a.Again(); !a.Noted() || a.Answered() != tc.answered || at.IsZero() != (tc.again == 0) || tc.again != 0 && time.Until(at) != tc.again {
					t.Errorf("%s, several %v: noted %v, answered %v, again at %v", tc.name, several, a.Noted(), a.Answered(), at)
				}
			}
		})
	}
}

// Each version hears of its own sources, whether it is the one that asked or takes what was
// asked for all of them. So one whose source is away does not hear that the other's answered.
func TestAnswersReachEachVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, away := range []string{"tor", "vip"} {
			for _, order := range [][]string{{"tracker", "special"}, {"special", "tracker"}} {
				h := newVersionHouse(t)
				h.later = away
				for n, profile := range order {
					ctx, a := core.WithSourceAnswers(core.WithListSearch(t.Context()))
					_, _ = h.ReviewVersionForKeep(ctx, matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: profile}, Now: time.Now(), Due: versionsOf(order[1:]...)})
					answers := (away == "tor") == (profile == "special")
					if at, _ := a.Again(); !a.Noted() || a.Answered() != answers || at.IsZero() != answers {
						t.Errorf("%s is away, turn %d of %s: noted %v, answered %v, again at %v", away, n+1, profile, a.Noted(), a.Answered(), at)
					}
				}
				if h.requests != 2 {
					t.Errorf("%s is away: %d requests", away, h.requests)
				}
			}
		}
	})
}

// Who is asked for is who is to be searched for. One that only waits beside them costs
// nobody a request, and is served if all that it may ask was asked.
func TestWhoIsAskedForVersions(t *testing.T) {
	for _, tc := range []struct{ first, due, beside, asked, serves string }{
		{"both", "", "tracker", "tor vip", "tracker"},
		{"tracker", "", "both", "tor", ""},
		{"tracker", "", "special", "tor", ""},
		{"tracker", "special", "both", "tor vip", "special both"},
	} {
		h := newVersionHouse(t)
		q := core.KeepRound{KeepAsker: core.KeepAsker{Profile: tc.first}, Now: time.Now(), Beside: versionsOf(tc.beside)}
		if tc.due != "" {
			q.Due = versionsOf(tc.due)
		}
		out, err := h.ReviewVersionForKeep(t.Context(), matrixTitle(), q)
		if who := h.whom(); err != nil || who != tc.asked || !slices.Equal(out.Serves, askers(strings.Fields(tc.serves)...)) {
			t.Errorf("%+v: asked %s for %v, %v", tc, who, out.Serves, err)
		}
	}
}

// A version is ranked by what holds at its own turn: what somebody blocked or pinned since
// the sources were asked counts, and nobody is asked for that.
func TestVersionRanksByItsOwnTurn(t *testing.T) {
	h := newVersionHouse(t)
	ask := func() (string, bool) {
		r, err := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: "both"}, Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return says(r.KeepReview, nil), r.Strict
	}
	if got, _ := ask(); got != "vip, tor, rows 2" || h.whom() != "tor vip" {
		t.Fatal(got)
	}
	r, _ := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: "both"}, Now: time.Now()})
	best := r.Eligible[0]
	if n := len(h.keepRounds.last); n != 1 {
		t.Fatalf("%d rounds", n) // it is by this that nobody is asked below
	}
	if err := h.MarkBad(t.Context(), best.ID, "blocked"); err != nil {
		t.Fatal(err)
	}
	if got, _ := ask(); got != "tor, rows 2" || h.whom() != "" {
		t.Errorf("after a block: %s", got)
	}
	if _, err := h.PinWithFallback(t.Context(), matrixTitle().Key, "", best, "", false); err != nil {
		t.Fatal(err)
	}
	if got, strict := ask(); !strict || h.whom() != "" {
		t.Errorf("after a pin: %s, strict %v", got, strict)
	}
}

// Each source is paid for by who may use it: at one that lists have no part of, for its day is
// short, it is asked if a person waits for a version that may, whoever began the search and
// whoever else has its answer. Who only gets it along pays for nothing. A person's version does
// not go by an answer without a source that was left out for that part, then or later.
func TestWhoPaysForTheSourcesOfARound(t *testing.T) {
	const list = true
	for _, tc := range []struct {
		name   string
		first  string
		list   bool
		due    []core.KeepVersion
		beside []core.KeepVersion
		asked  string
		serves string
		then   string // whom a person's version asks then that may ask both: each has one request of a day
	}{
		{"lists alone", "both", list, []core.KeepVersion{{KeepAsker: core.KeepAsker{Profile: "tracker"}, List: list}}, nil, "", "tracker", "tor vip"},
		{"a list's, for a person as well", "both", list, []core.KeepVersion{{KeepAsker: core.KeepAsker{Profile: "tracker"}}}, nil, "tor", "tracker", "vip"},
		{"other sources", "tracker", list, []core.KeepVersion{{KeepAsker: core.KeepAsker{Profile: "special"}}}, nil, "vip", "special", "tor"},
		{"a person's, for a list as well", "tracker", false, []core.KeepVersion{{KeepAsker: core.KeepAsker{Profile: "both"}, List: list}}, nil, "tor", "both", "vip"},
		{"people's", "tracker", false, []core.KeepVersion{{KeepAsker: core.KeepAsker{Profile: "special"}}}, nil, "tor vip", "special", ""},
		{"a person is beside", "both", list, nil, []core.KeepVersion{{KeepAsker: core.KeepAsker{Profile: "tracker"}}, {KeepAsker: core.KeepAsker{Profile: "special"}, List: list}}, "", "special", "tor vip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newSourceHouse(t, func(c *config.Config) {
					versionHouse(c)
					for i := range c.Indexers {
						c.Indexers[i].DailyLimit = 4 // of these a person has one beside that for what it can, and a list none
					}
				})
				ctx := t.Context()
				if tc.list {
					ctx = core.WithListSearch(ctx)
				}
				out, err := h.ReviewVersionForKeep(ctx, matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: tc.first}, Now: time.Now(), Due: tc.due, Beside: tc.beside})
				if who := h.whom(); who != tc.asked || !slices.Equal(out.Serves, askers(strings.Fields(tc.serves)...)) {
					t.Errorf("asked %s for %v, want %s for %s; %v", who, out.Serves, tc.asked, tc.serves, err)
				}
				for _, v := range slices.Concat(tc.due, tc.beside) {
					ctx := t.Context()
					if v.List {
						ctx = core.WithListSearch(ctx)
					}
					_, err := out.Read(ctx, matrixTitle(), v.KeepAsker)
					if over := errors.Is(err, core.ErrKeepRoundOver); over == slices.Contains(out.Serves, v.KeepAsker) || h.whom() != "" {
						t.Errorf("%+v reads it: %v", v, err)
					}
				}
				_, _ = h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: core.KeepAsker{Profile: "both"}, Now: time.Now()})
				if who := h.whom(); who != tc.then {
					t.Errorf("a person's version asks %q then, want %q", who, tc.then)
				}
			})
		})
	}
}

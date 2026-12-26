package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A site that refuses one of Keep's own requests holds up Keep alone, whatever kind it is
// and however long the pause; one that refuses a Play holds up everybody.
func TestRefusalPausesWhoItHit(t *testing.T) {
	for _, kind := range []struct {
		name  string
		cfg   func(*config.Indexer)
		after string // what the site says
		pause time.Duration
	}{
		{name: "torznab", cfg: func(c *config.Indexer) { c.Protocol = "torrent" }, pause: defaultRateLimitPause},
		{name: "torznab with a time", cfg: func(c *config.Indexer) { c.Protocol = "torrent" }, after: "600", pause: 10 * time.Minute},
		{name: "newznab", cfg: func(*config.Indexer) {}, pause: defaultRateLimitPause},
		{name: "prowlarr without a time", cfg: func(c *config.Indexer) { c.ID, c.Protocol = "prowlarr-7", "torrent" }, pause: 24 * time.Hour},
		{name: "add-on", cfg: func(c *config.Indexer) { c.Kind, c.Definition = "addon", "plugin" }, after: "600", pause: 10 * time.Minute},
	} {
		for _, who := range []string{"keep", "play"} {
			t.Run(kind.name+", "+who, func(t *testing.T) {
				limited, asked := true, 0
				site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/xml")
					if r.URL.Query().Get("t") == "caps" {
						fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q"/></searching></caps>`)
						return
					}
					if asked++; limited {
						if kind.after != "" {
							w.Header().Set("Retry-After", kind.after)
						}
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					fmt.Fprint(w, `<rss><channel></channel></rss>`)
				}))
				defer site.Close()
				backend := funcBackend{search: func(ctx context.Context, _ core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
					if err := reserve(ctx, "hit"); err != nil {
						return nil, err
					}
					if asked++; limited {
						return nil, &RateLimitError{RetryAfter: kind.after}
					}
					return nil, nil
				}}
				cfg := testConfig(site.URL)
				kind.cfg(&cfg)
				clock := &fakeClock{t: time.Unix(1800000000, 0)}
				opts := Options{Now: clock.now}
				if cfg.IsAddon() {
					opts.Backend = func(config.Indexer) (Backend, error) { return backend, nil }
				}
				c := New(cfg, store.OpenTest(t), opts)
				titles := 0
				search := func(who string) (sent bool, err error) {
					ctx := keepCtx(t.Context())
					if who == "play" {
						ctx, _ = playCtx(core.WithExplicitPlay(t.Context()))
					}
					before := asked
					titles++ // no answer is another's
					_, err = c.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: fmt.Sprint("Film ", titles), Year: 2020})
					return asked > before, err
				}
				if sent, err := search(who); !sent || !errors.Is(err, core.ErrBudgetExhausted) || !core.SourceRetryAt(err).Equal(clock.now().Add(kind.pause)) {
					t.Fatal(sent, err, core.SourceRetryAt(err).Sub(clock.now()))
				}
				limited = false
				for _, next := range []string{"keep", "play"} {
					paused := next == "keep" || who == "play"
					if sent, err := search(next); sent == paused || (err != nil) != paused {
						t.Errorf("%s after it: asked %v, %v", next, sent, err)
					}
				}
				clock.add(kind.pause + time.Second)
				if sent, err := search(who); !sent || err != nil {
					t.Error("no recovery", sent, err)
				}
			})
		}
	}
}

// When the next automatic search of a season can ask a source, by all that would refuse it.
func TestSeasonTurns(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    func(*config.Indexer)
		before func(*testing.T, *Client)
		after  time.Duration
		broken bool
		never  bool
		nzbs   bool // Keep saves NZBs
		alone  bool // and has no account
	}{
		{name: "free"},
		{name: "a search just now", before: func(_ *testing.T, c *Client) { c.hosts.pacer(c.fewPace()).noteFew() }, after: fewSpacing},
		{name: "a film is searched for there", before: func(t *testing.T, c *Client) {
			if _, err := c.hosts.Acquire(core.WithListSearch(keepCtx(t.Context())), c.Config().URL, c.indexerID()); err != nil {
				t.Fatal(err)
			}
		}, after: time.Second},
		{name: "a pace that the site states", before: func(_ *testing.T, c *Client) {
			p := c.hosts.pacer(c.fewPace())
			p.noteHeader(90*time.Second, time.Hour)
			p.depart(time.Now())
		}, after: 90 * time.Second},
		{name: "a day of 1,000, the first requests", before: func(_ *testing.T, c *Client) {
			p := c.hosts.pacer(c.fewPace())
			p.noteDailyLimit(1000)
			for range 14 {
				p.depart(time.Now())
			}
		}},
		{name: "a day of 1,000, for two requests", before: func(_ *testing.T, c *Client) {
			p := c.hosts.pacer(c.fewPace())
			p.noteDailyLimit(1000)
			for range 17 {
				p.depart(time.Now())
			}
		}, after: 2 * (24 * time.Hour / 1000 * 20 / 19)},
		{name: "the share is spent", cfg: func(c *config.Indexer) { c.DailyLimit = 10 }, before: func(t *testing.T, c *Client) {
			for range 4 {
				if err := c.reserve(keepCtx(t.Context()), "hit"); err != nil {
					t.Fatal(err)
				}
			}
		}, after: 24 * time.Hour},
		{name: "people spent the day", cfg: func(c *config.Indexer) { c.DailyLimit = 10 }, before: func(t *testing.T, c *Client) {
			play, _ := playCtx(core.WithExplicitPlay(t.Context()))
			for range 10 {
				if err := c.reserve(play, "hit"); err != nil {
					t.Fatal(err)
				}
			}
		}, after: 24 * time.Hour},
		{name: "asked to wait", before: func(t *testing.T, c *Client) {
			c.recordRateLimit(keepCtx(t.Context()), "600", apiError(429, "limited"))
		}, after: 10 * time.Minute},
		{name: "asked a Play to wait", before: func(t *testing.T, c *Client) { c.recordRateLimit(t.Context(), "600", apiError(429, "limited")) }, after: 10 * time.Minute},
		{name: "it failed", before: func(_ *testing.T, c *Client) {
			for range backgroundBreakerThreshold {
				tk, _ := c.backgroundBR.admit(c.now())
				c.backgroundBR.done(c.now(), tk, true, 0)
			}
		}, after: breakerBasePause + time.Second, broken: true},
		{name: "a limit of three", cfg: func(c *config.Indexer) { c.DailyLimit = 3 }, never: true},
		{name: "NZBs alone", cfg: func(c *config.Indexer) { c.Protocol = "" }, never: true},
		{name: "NZBs alone, which Keep saves", nzbs: true, cfg: func(c *config.Indexer) { c.Protocol = "" }},
		{name: "off", nzbs: true, cfg: func(c *config.Indexer) { c.Enabled = false }, never: true},
		{name: "torrents, which no account takes", nzbs: true, alone: true, never: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testConfig("https://site.invalid")
				if cfg.Protocol = "torrent"; tc.cfg != nil {
					tc.cfg(&cfg)
				}
				m := NewManager(nil, []config.Indexer{cfg}, Options{})
				if tc.before != nil {
					tc.before(t, m.Clients()[0])
				}
				turns := m.SeasonTurns(t.Context(), nil, !tc.alone, tc.nzbs)
				if tc.never {
					if len(turns) != 0 {
						t.Fatal(turns)
					}
					return
				}
				if len(turns) != 1 || turns[0].ID == "" || max(turns[0].After, 0) != tc.after || turns[0].Broken != tc.broken {
					t.Fatalf("%+v, want %s, broken %v", turns, tc.after, tc.broken)
				}
			})
		})
	}
}

// Once the pause after two refusals in a row is over, a search with two requests goes
// through whole.
func TestSearchAfterTwoRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig("https://site.invalid")
		cfg.Protocol = "torrent"
		m := NewManager(nil, []config.Indexer{cfg}, Options{})
		c := m.Clients()[0]
		few := core.WithFewRequests(keepCtx(t.Context()))
		ask := func() error {
			return c.hosts.pacer(c.fewPace()).wait(few, paceClassFor(few), c.paceHeadroom(few))
		}
		for range 2 {
			if err := ask(); err != nil {
				t.Fatal(err)
			}
			c.recordRateLimit(few, "600", apiError(429, "limited"))
			time.Sleep(10*time.Minute + time.Second)
		}
		if turns := m.SeasonTurns(t.Context(), nil, true, false); len(turns) != 1 || turns[0].After > 0 {
			t.Fatal(turns)
		}
		for n := range 2 {
			if err := ask(); err != nil {
				t.Errorf("request %d: %v", n+1, err)
			}
		}
	})
}

// A site that says in an answer that nothing is left pauses whom it said it to: Keep alone,
// or everybody if it was a Play.
func TestNothingLeftPausesWhoIsTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		play, _ := playCtx(core.WithExplicitPlay(t.Context()))
		for _, tc := range []struct {
			told       context.Context
			keep, play time.Duration
		}{{keepCtx(t.Context()), 10 * time.Minute, 0}, {play, 10 * time.Minute, 10 * time.Minute}} {
			c := New(testConfig("https://site.invalid"), nil, Options{})
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {"600"}}}
			c.observeRateHeaders(tc.told, resp)
			for who, want := range map[context.Context]time.Duration{keepCtx(t.Context()): tc.keep, play: tc.play} {
				until, err := c.rateLimitUntil(who)
				if got := max(0, time.Until(until)); err != nil || got != want {
					t.Errorf("told Keep %v, Keep %v: paused for %s, want %s, %v", keepFlight(tc.told), keepFlight(who), got, want, err)
				}
			}
		}
	})
}

// A limit that people used up is free again at a known time, so that a search which went
// without the indexer is one in part.
func TestLimitUsedUpByPlaying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig("https://site.invalid")
		cfg.Kind, cfg.Definition, cfg.Protocol, cfg.DailyLimit = "cardigann", "x", "torrent", 10
		b := fewBackend(func(ctx context.Context, reserve func(context.Context, string) error) error {
			return reserve(ctx, "hit")
		})
		m := NewManager(nil, []config.Indexer{cfg}, Options{Backend: func(config.Indexer) (Backend, error) { return b, nil }})
		c := m.Clients()[0]
		play, _ := playCtx(core.WithExplicitPlay(t.Context()))
		for range 10 {
			if err := c.reserve(play, "hit"); err != nil {
				t.Fatal(err)
			}
		}
		for _, few := range []bool{true, false} {
			ctx, answers := core.WithSourceAnswers(keepCtx(t.Context()))
			if few {
				ctx = core.WithFewRequests(ctx)
			}
			c.Search(ctx, core.SearchRequest{Type: core.TypeEpisode, Title: "Paper Lanterns", Season: 2})
			unasked, held, at := answers.Unasked()
			if want := time.Now().Add(m.SeasonTurns(t.Context(), nil, true, false)[0].After); !unasked || !held || !at.Equal(want) || !at.Equal(nextBudgetDay(time.Now())) {
				t.Errorf("few %v: unasked %v, held %v until %s, want %s", few, unasked, held, at, want)
			}
		}
	})
}

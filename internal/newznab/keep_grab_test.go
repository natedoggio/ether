package newznab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// grabHouse is an indexer and what one household keeps about it, in SQLite or
// in PostgreSQL.
type grabHouse struct {
	t        *testing.T
	db       *sql.DB
	receipts *keep.Store
	clock    atomic.Int64 // UnixNano
	cfg      config.Indexer
	requests atomic.Int64
	answer   atomic.Value // http.HandlerFunc
}

var grabStores = []string{"sqlite", "postgres"}

func newGrabHouse(t *testing.T, kind string) *grabHouse {
	t.Helper()
	h := &grabHouse{t: t}
	h.clock.Store(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC).UnixNano())
	if kind == "sqlite" {
		db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		h.db = db
	} else if h.db = store.OpenTest(t); store.DialectOf(h.db) != store.Postgres {
		t.Skip("PostgreSQL not configured")
	}
	h.receipts = keep.NewStore(h.db, nil)
	h.serve(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, playableNZB) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests.Add(1)
		h.answer.Load().(http.HandlerFunc)(w, r)
	}))
	t.Cleanup(srv.Close)
	h.cfg = testConfig(srv.URL)
	return h
}

func (h *grabHouse) now() time.Time       { return time.Unix(0, h.clock.Load()).UTC() }
func (h *grabHouse) pass(d time.Duration) { h.clock.Add(int64(d)) }

func (h *grabHouse) serve(f http.HandlerFunc) { h.answer.Store(f) }

// client is one server of the household.
func (h *grabHouse) client(opts Options) *Client {
	h.t.Helper()
	opts.Now = h.now
	c := New(h.cfg, h.db, opts)
	h.t.Cleanup(c.cacheWriter.close)
	return c
}

// vault is the household's, for all its servers.
func (h *grabHouse) vault() patientVault {
	h.t.Helper()
	lib, err := vault.Open(h.t.Context(), vault.Options{Dir: h.t.TempDir(), DB: h.db})
	if err != nil {
		h.t.Fatal(err)
	}
	lib.(vault.HealthScope).SetProviderScope("S1")
	return patientVault{lib}
}

// receipted reports whether Keep has a receipt for r.
func (h *grabHouse) receipted(c *Client, r core.Release) bool {
	h.t.Helper()
	_, err := h.receipts.LookupGrab(h.t.Context(), "idx1", c.nzbNames(r))
	if err != nil && !errors.Is(err, keep.ErrNotFound) {
		h.t.Fatal(err)
	}
	return err == nil
}

func keptContext(ctx context.Context) context.Context {
	return core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
}

func playContext(ctx context.Context) context.Context {
	return core.WithExplicitPlay(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback))
}

func (h *grabHouse) keepFetch(c *Client, r core.Release) error {
	_, err := c.FetchNZB(core.WithKeepGrab(keptContext(h.t.Context()), h.receipts.NewGrab()), r)
	return err
}

func (h *grabHouse) release(name string) core.Release {
	return core.Release{ID: releaseID("idx1", name, ""), IndexerID: "idx1", GUID: name, Name: "Movie.2020.1080p.WEB-DL", Size: 1000, NZBURL: h.cfg.URL + "/nzb?id=" + name}
}

// spent is what a day counts: all downloads, and Keep's part of them.
func (h *grabHouse) spent(c *Client) [2]int {
	h.t.Helper()
	snap, err := c.budgetSnapshot(h.t.Context(), c.quotaEndpoint(), h.now())
	if err != nil {
		h.t.Fatal(err)
	}
	snap = snap.withPending()
	return [2]int{snap.local.grabs, snap.local.keepGrabs}
}

func (h *grabHouse) seed(c *Client, grabs, keepGrabs int) {
	h.t.Helper()
	if _, err := h.db.ExecContext(h.t.Context(), `INSERT INTO newznab_budget(indexer_id,day,grabs,keep_grabs) VALUES(?,?,?,?)
		ON CONFLICT(indexer_id,day) DO UPDATE SET grabs=excluded.grabs,keep_grabs=excluded.keep_grabs`, "idx1", c.today(), grabs, keepGrabs); err != nil {
		h.t.Fatal(err)
	}
}

// report is the download limit the service named.
func (h *grabHouse) report(c *Client, grabs int) {
	h.t.Helper()
	if _, err := h.db.ExecContext(h.t.Context(), `INSERT INTO newznab_api_limits(indexer_id,api_max,grab_max,endpoint) VALUES('idx1',0,?,?)`, grabs, c.capsEndpoint()); err != nil {
		h.t.Fatal(err)
	}
}

func eachGrabStore(t *testing.T, kinds []string, f func(*testing.T, *grabHouse)) {
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) { f(t, newGrabHouse(t, kind)) })
	}
}

// Keep downloads at most half of what an indexer allows a day. One set to
// unlimited that names no limit has none for Keep, or the number its owner gives. Playback gets all the
// rest and never meets Keep's limit.
func TestKeepGrabHalf(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		own, combined, reported int // DailyGrabs, DailyLimit, the service's
		unlimited               bool
		keep                    int // KeepDailyGrabs
		half                    int // -1: no limit
		limit                   int // what playback may spend, 0: not tried
	}{
		{name: "no limit known", half: config.AssumedDailyLimit / 2},
		{name: "one", own: 1, half: 0, limit: 1},
		{name: "one, reported", reported: 1, half: 0, limit: 1},
		{name: "two", own: 2, half: 1, limit: 2},
		{name: "odd", own: 5, half: 2, limit: 5},
		{name: "odd, reported", reported: 7, half: 3, limit: 7},
		{name: "reported below the owner's", own: 10, reported: 4, half: 2, limit: 4},
		{name: "the owner's below the reported", own: 6, reported: 100, half: 3, limit: 6},
		{name: "combined limit only", combined: 8, half: 4, limit: 8},
		{name: "combined below the downloads", own: 20, combined: 8, half: 4, limit: 8},
		{name: "unlimited", unlimited: true, half: -1},
		{name: "unlimited, the combined does not count", unlimited: true, combined: 4, half: -1},
		{name: "unlimited, the owner's number for Keep", unlimited: true, keep: 7, half: 7},
		{name: "unlimited, one for Keep", unlimited: true, keep: 1, half: 1},
		{name: "a known limit before the number for Keep", unlimited: true, own: 6, keep: 50, half: 3, limit: 6},
		{name: "a reported limit before the number for Keep", unlimited: true, reported: 6, keep: 50, half: 3},
		{name: "not unlimited, the number for Keep does not count", own: 6, keep: 50, half: 3, limit: 6},
		{name: "unlimited, reported", unlimited: true, reported: 4, half: 2},
		{name: "unlimited with a download limit", unlimited: true, own: 5, half: 2, limit: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
				h.cfg.DailyGrabs, h.cfg.DailyLimit, h.cfg.UnlimitedDailyLimit = tc.own, tc.combined, tc.unlimited
				h.cfg.KeepDailyGrabs = tc.keep
				c := h.client(Options{})
				if tc.reported > 0 {
					h.report(c, tc.reported)
				}
				if tc.half < 0 {
					// Never stricter than one whose limit is not known.
					h.seed(c, config.AssumedDailyLimit, config.AssumedDailyLimit)
					if err := h.keepFetch(c, h.release("a")); err != nil {
						t.Fatalf("without a limit: %v", err)
					}
					return
				}
				if tc.half > 0 {
					h.seed(c, tc.half-1, tc.half-1)
					if err := h.keepFetch(c, h.release("a")); err != nil {
						t.Fatalf("the last of Keep's half: %v", err)
					}
				}
				before := h.requests.Load()
				err := h.keepFetch(c, h.release("b"))
				if !errors.Is(err, core.ErrBudgetExhausted) || h.requests.Load() != before {
					t.Fatalf("beyond Keep's half: %v, %d requests", err, h.requests.Load()-before)
				}
				var share *core.KeepShareError
				var policy *core.KeepPolicyError
				if tc.half == 0 {
					if !errors.As(err, &policy) || policy.Kind != core.KeepCoverageSourceLimit {
						t.Fatalf("no share on any day: %v", err)
					}
				} else if !errors.As(err, &share) || !share.Until.Equal(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)) {
					t.Fatalf("a spent share: %v", err)
				}
				if got := h.spent(c); got != [2]int{tc.half, tc.half} {
					t.Fatalf("spent %v, want %d", got, tc.half)
				}
				if tc.unlimited && tc.own == 0 {
					// The setting is playback's: it goes on past the reported limit.
					for i := range max(tc.reported, 5) {
						if _, err := c.FetchNZB(playContext(t.Context()), h.release(fmt.Sprint("play", i))); err != nil {
							t.Fatalf("playback without a limit: %v", err)
						}
					}
				}
				if tc.limit == 0 {
					return
				}
				for i := tc.half; i < tc.limit; i++ {
					if _, err := c.FetchNZB(playContext(t.Context()), h.release(fmt.Sprint("play", i))); err != nil {
						t.Fatalf("playback's download %d of %d: %v", i+1, tc.limit, err)
					}
				}
				if _, err := c.FetchNZB(playContext(t.Context()), h.release("over")); !errors.Is(err, core.ErrBudgetExhausted) {
					t.Fatalf("playback beyond the limit: %v", err)
				}
			})
		})
	}
}

// What nobody waits for leaves a fifth of Keep's downloads of a day to what people do. Its
// receipt says so, and nothing else.
func TestKeepGrabShareOfWhatNobodyWaitsFor(t *testing.T) {
	eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
		h.cfg.DailyGrabs = 20
		c := h.client(Options{})
		list := func(name string) error {
			_, err := c.FetchNZB(core.WithKeepGrab(keptContext(t.Context()), h.receipts.NewGrabFor(keep.Job{}, true)), h.release(name))
			return err
		}
		h.seed(c, 7, 7)
		if err := list("a"); err != nil {
			t.Fatalf("the last of its share: %v", err)
		}
		var share *core.KeepShareError
		if err := list("b"); !errors.As(err, &share) || !share.Until.After(h.now()) {
			t.Fatalf("beyond its share: %v", err)
		}
		// Two that ask at once are one request only if they pay from the same.
		for lists := range 2 {
			ctx := core.WithKeepGrab(keptContext(t.Context()), h.receipts.NewGrabFor(keep.Job{}, true))
			other := core.WithKeepGrab(keptContext(t.Context()), h.receipts.NewGrabFor(keep.Job{}, lists == 1))
			if one, two := c.nzbFlightKey(ctx, "b", h.release("b")), c.nzbFlightKey(other, "b", h.release("b")); (one == two) != (lists == 1) {
				t.Errorf("%q and %q", one, two)
			}
		}
		if _, err := c.FetchNZB(core.WithListSearch(core.WithKeepGrab(keptContext(t.Context()), h.receipts.NewGrab())), h.release("b")); err != nil {
			t.Fatalf("a person's has the rest, however its search was marked: %v", err)
		}
	})
}

// Whose part of the day a download is on is read as it leaves, and not as its step began: it can
// have waited since, and meanwhile a person has gone or come.
func TestKeepGrabIsOnTheShareOfWhoWantsItNow(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second string // who wants the title when the step begins, and when the download leaves
		used          int    // of the ten that Keep has, eight of them for lists
		leaves        bool
	}{
		{"the person has gone", "owner", keep.ReasonList, 8, false},
		{"the person has gone, and the lists have one left", "owner", keep.ReasonList, 7, true},
		{"a person has come", keep.ReasonList, "owner", 8, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
				ctx := t.Context()
				h.cfg.DailyGrabs = 20
				c := h.client(Options{})
				h.seed(c, tc.used, tc.used)
				wants := func(who string) {
					t.Helper()
					if _, err := h.db.ExecContext(ctx, `UPDATE keep_reasons SET reason=?,source='5'`, who); err != nil {
						t.Fatal(err)
					}
				}
				k, err := h.receipts.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, keep.Reason{Reason: "owner"})
				if err != nil {
					t.Fatal(err)
				}
				j, err := h.receipts.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})
				if err != nil {
					t.Fatal(err)
				}
				at, err := h.receipts.DatabaseTime(ctx)
				if err != nil {
					t.Fatal(err)
				}
				j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "a", at.Add(time.Hour)
				if j, err = h.receipts.UpdateJob(ctx, j); err != nil {
					t.Fatal(err)
				}
				wants(tc.first)
				nobody, err := h.receipts.Unattended(ctx, j)
				if err != nil || nobody != (tc.first == keep.ReasonList) {
					t.Fatal(nobody, err)
				}
				g := h.receipts.NewGrabFor(j, nobody)
				wants(tc.second)
				_, err = c.FetchNZB(core.WithKeepGrab(keptContext(ctx), g), h.release("a"))
				var share *core.KeepShareError
				if tc.leaves && err != nil || !tc.leaves && !errors.As(err, &share) {
					t.Errorf("%v", err)
				}
				if sent := h.requests.Load() == 1; sent != tc.leaves || h.receipted(c, h.release("a")) != tc.leaves || g.Unattended() != (tc.second == keep.ReasonList) {
					t.Errorf("%d requests, for a list %t", h.requests.Load(), g.Unattended())
				}
			})
		})
	}
}

// The one download that Keep has at a small indexer is for what people wait for.
func TestOneDownloadIsForPeople(t *testing.T) {
	for _, daily := range []int{2, 3} {
		eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
			h.cfg.DailyGrabs = daily
			c := h.client(Options{})
			var policy *core.KeepPolicyError
			if _, err := c.FetchNZB(core.WithKeepGrab(keptContext(t.Context()), h.receipts.NewGrabFor(keep.Job{}, true)), h.release("a")); !errors.As(err, &policy) || h.requests.Load() != 0 {
				t.Fatalf("%v, %d requests", err, h.requests.Load())
			}
			if err := h.keepFetch(c, h.release("a")); err != nil {
				t.Fatalf("a person's: %v", err)
			}
		})
	}
}

// When playback took the last download of the day, Keep waits for the next
// day even with its half unspent.
func TestKeepGrabWaitsWhenPlaybackSpentTheDay(t *testing.T) {
	eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
		h.cfg.DailyGrabs = 4
		c := h.client(Options{})
		for i := range 4 {
			if _, err := c.FetchNZB(playContext(t.Context()), h.release(fmt.Sprint("play", i))); err != nil {
				t.Fatal(err)
			}
		}
		waitUsageWrites(t, c)
		var share *core.KeepShareError
		if err := h.keepFetch(c, h.release("a")); !errors.As(err, &share) || !share.Until.After(h.now()) || h.requests.Load() != 4 {
			t.Fatalf("%v, %d requests", err, h.requests.Load())
		}
		h.pass(12 * time.Hour)
		if err := h.keepFetch(c, h.release("a")); err != nil {
			t.Fatalf("the next day: %v", err)
		}
		if got := h.spent(c); got != [2]int{1, 1} {
			t.Fatalf("spent %v on the new day", got)
		}
	})
}

// Keep waits for the next turn at the indexer before its download is charged,
// instead of giving up at once. The wait comes before any database work.
func TestKeepGrabWaitsForItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		h := &grabHouse{t: t, db: db, receipts: keep.NewStore(db, nil), cfg: testConfig("https://index.invalid")}
		h.clock.Store(time.Now().UnixNano())
		c := h.client(Options{UnguardedTransportForTests: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			h.requests.Add(1)
			return &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(playableNZB))}, nil
		})})
		p := c.hosts.pacer(c.paceKey(h.cfg.URL))
		p.interval, p.learnedAt, p.last = 6*time.Second, time.Now(), time.Now()
		done := make(chan error, 1)
		go func() { done <- h.keepFetch(c, h.release("a")) }()
		synctest.Wait()
		if got := h.spent(c); got != [2]int{} || h.requests.Load() != 0 || h.receipted(c, h.release("a")) {
			t.Errorf("spent %v with %d requests before its turn", got, h.requests.Load())
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := h.spent(c); got != [2]int{1, 1} || h.requests.Load() != 1 {
			t.Errorf("spent %v with %d requests", got, h.requests.Load())
		}
	})
}

// holdAnswers serves NZBs, keeping the first answer back until release.
func (h *grabHouse) holdAnswers() (arrived <-chan struct{}, release func()) {
	good := h.answer.Load().(http.HandlerFunc)
	came, held := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	h.serve(func(w http.ResponseWriter, r *http.Request) {
		if first.CompareAndSwap(false, true) {
			close(came)
			<-held
		}
		good(w, r)
	})
	release = sync.OnceFunc(func() { close(held) })
	h.t.Cleanup(release)
	return came, release
}

// Playback waits for nothing Keep does: not for Keep's download of the same
// release, and not for whatever holds up Keep's receipt.
func TestKeepGrabDoesNotHoldPlaybackUp(t *testing.T) {
	t.Run("a download under way", func(t *testing.T) {
		eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
			c, r := h.client(Options{}), h.release("a")
			arrived, release := h.holdAnswers()
			done := make(chan error, 1)
			go func() { done <- h.keepFetch(c, r) }()
			<-arrived
			if _, err := c.FetchNZB(playContext(t.Context()), r); err != nil {
				t.Errorf("playback: %v", err)
			}
			release()
			if err := <-done; err != nil {
				t.Errorf("Keep: %v", err)
			}
		})
	})
	t.Run("a receipt that waits", func(t *testing.T) {
		eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
			c := h.client(Options{})
			receipt := turnTaker{h.receipts.NewGrab(), func() {
				if _, err := c.FetchNZB(playContext(t.Context()), h.release("b")); err != nil {
					t.Errorf("playback: %v", err)
				}
			}}
			if _, err := c.FetchNZB(core.WithKeepGrab(keptContext(t.Context()), receipt), h.release("a")); err != nil {
				t.Errorf("Keep: %v", err)
			}
		})
	})
}

// While playback's download is under way and may take the last one that is
// open to background work (4 of 5), Keep is told to come back soon, not the
// next day, and nothing is spent.
func TestKeepGrabWhilePlaybackHoldsTheLast(t *testing.T) {
	eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
		h.cfg.DailyGrabs = 5
		c := h.client(Options{})
		h.seed(c, 3, 0)
		arrived, release := h.holdAnswers()
		done := make(chan error, 1)
		go func() {
			_, err := c.FetchNZB(playContext(t.Context()), h.release("b"))
			done <- err
		}()
		<-arrived
		err := h.keepFetch(c, h.release("c"))
		var share *core.KeepShareError
		if !errors.Is(err, errBudgetLeaseHeld) || !errors.Is(err, core.ErrIndexerHostBusy) || errors.As(err, &share) || h.requests.Load() != 1 {
			t.Errorf("Keep: %v, %d requests", err, h.requests.Load())
		}
		if h.receipted(c, h.release("c")) {
			t.Error("a receipt for a download that never left")
		}
		release()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

// Keep's work downloads only with a receipt, whatever grants it carries, and
// only from an indexer the client asks itself. Playback needs none.
func TestKeepGrabNeedsAReceipt(t *testing.T) {
	kept := keptContext(t.Context())
	receipt := func(ctx context.Context) context.Context {
		return core.WithKeepGrab(ctx, anyReceipt{})
	}
	plugin := func(r *core.Release) { r.GUID = PluginSearchNZBRoutePrefix + "x" }
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		kind    string
		release func(*core.Release)
		noDB    bool
		allowed bool
	}{
		{name: "kept", ctx: kept},
		{name: "kept with a speculative grant", ctx: core.WithSpeculativeGrabs(kept)},
		{name: "keep add", ctx: core.WithKeepAdd(t.Context())},
		{name: "keep add with a speculative grant", ctx: core.WithSpeculativeGrabs(core.WithKeepAdd(t.Context()))},
		{name: "kept with a receipt", ctx: receipt(kept), allowed: true},
		{name: "keep add with a receipt", ctx: receipt(core.WithKeepAdd(t.Context())), allowed: true},
		{name: "warm-up with a receipt only", ctx: receipt(core.WithUnattendedSearch(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeWarmup)))},
		{name: "playback with a keep hint", ctx: core.WithExplicitPlay(kept), allowed: true},
		{name: "a client without a database", ctx: receipt(kept), noDB: true},
		{name: "a plugin's document", ctx: receipt(kept), release: plugin},
		{name: "an add-on", ctx: receipt(kept), kind: "addon"},
		{name: "a Stremio source", ctx: receipt(kept), kind: "stremio"},
		{name: "a built-in site", ctx: receipt(kept), kind: "cardigann"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGrabHouse(t, "sqlite")
			h.cfg.Kind = tc.kind
			look := &flightWatch{}
			opts := Options{Now: h.now, Vault: look, Backend: func(config.Indexer) (Backend, error) {
				t.Error("a backend was asked")
				return nil, core.ErrNotAvailable
			}}
			c := New(h.cfg, nil, opts)
			if !tc.noDB {
				c = h.client(opts)
			}
			look.client = c
			r := h.release("a")
			if tc.release != nil {
				tc.release(&r)
			}
			_, err := c.FetchNZB(tc.ctx, r)
			if tc.allowed && err != nil || !tc.allowed && !errors.Is(err, core.ErrForegroundOnly) {
				t.Fatal(err)
			}
			if got := h.requests.Load(); (got == 1) != tc.allowed || got > 1 {
				t.Fatalf("%d requests", got)
			}
			if refused := tc.noDB || tc.kind != "" || tc.release != nil; refused && (look.looked == 0 || look.flights != 0) {
				t.Fatalf("looked in the vault %d times, with %d flights that playback could join", look.looked, look.flights)
			}
		})
	}
}

type anyReceipt struct{}

func (anyReceipt) Depart(context.Context, *sql.Tx, string, []string) error { return nil }
func (anyReceipt) Return(context.Context, *sql.Tx) error                   { return nil }
func (anyReceipt) Unattended() bool                                        { return false }

// flightWatch is an empty vault that counts the client's flights at each look.
type flightWatch struct {
	brokenVault
	client          *Client
	looked, flights int
}

func (w *flightWatch) ByAlias(context.Context, string, string) (vault.Key, bool, error) {
	w.client.nzbFlightMu.Lock()
	defer w.client.nzbFlightMu.Unlock()
	w.looked, w.flights = w.looked+1, max(w.flights, len(w.client.nzbFlights))
	return "", false, nil
}

// turnTaker is playback leaving between a Keep download's charge and its
// departure.
type turnTaker struct {
	core.KeepGrab
	leave func()
}

func (r turnTaker) Depart(ctx context.Context, tx *sql.Tx, indexer string, ids []string) error {
	r.leave()
	return r.KeepGrab.Depart(ctx, tx, indexer, ids)
}

// The receipt and the charge are there before the request leaves, and stay
// whatever happens after it. A request that never left takes both back.
func TestKeepGrabDeparture(t *testing.T) {
	noRoute := func(*http.Request) (*http.Response, error) { return nil, errors.New("no route") }
	halfSent := func(r *http.Request) (*http.Response, error) {
		httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{})
		return nil, errors.New("connection reset while writing")
	}
	for _, tc := range []struct {
		name string
		// The server stops while the request is under way, and another starts.
		stops   bool
		answer  http.HandlerFunc
		connect roundTripFunc
		// playback takes the pacer's turn first
		overtaken bool
		sent      bool
	}{
		{name: "stopped under way", stops: true, sent: true},
		{name: "the answer is lost", sent: true, answer: func(w http.ResponseWriter, _ *http.Request) {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
		}},
		{name: "answered with an error", sent: true, answer: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "broken", http.StatusInternalServerError)
		}},
		{name: "answered with an NZB", sent: true},
		{name: "the connection breaks while the request is written", sent: true, connect: halfSent},
		{name: "no connection", connect: noRoute},
		{name: "playback took the turn", overtaken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
				h.cfg.DailyGrabs = 10
				c, r := h.client(Options{}), h.release("a")
				good := h.answer.Load().(http.HandlerFunc)
				answer := good
				if tc.answer != nil {
					answer = tc.answer
				}
				if tc.connect != nil {
					c.keepGrabs.Transport = tc.connect
				}
				var receipt core.KeepGrab = h.receipts.NewGrab()
				if tc.overtaken {
					p := c.hosts.pacer(c.paceKey(h.cfg.URL))
					receipt = turnTaker{receipt, func() {
						p.noteHeader(time.Hour, paceQuietPeriod)
						if err := p.wait(playContext(t.Context()), paceForeground, 0); err != nil {
							t.Error(err)
						}
					}}
				}
				arrived, held := make(chan struct{}), make(chan struct{})
				h.serve(func(w http.ResponseWriter, req *http.Request) {
					if got := h.spent(c); got != [2]int{1, 1} {
						t.Errorf("charged %v when the request arrived", got)
					}
					if !h.receipted(c, r) {
						t.Error("no receipt when the request arrived")
					}
					if tc.stops {
						close(arrived)
						<-held
						return
					}
					answer(w, req)
				})
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = c.FetchNZB(core.WithKeepGrab(keptContext(t.Context()), receipt), r)
				}()
				if tc.stops {
					// The first server does nothing after the send, and any
					// lease would have run out.
					<-arrived
					defer func() { close(held); <-done }()
					h.pass(time.Hour)
					c = h.client(Options{})
				} else {
					<-done
				}
				h.serve(good)
				want := [2]int{}
				if tc.sent {
					want = [2]int{1, 1}
				}
				if got := h.spent(c); got != want {
					t.Fatalf("spent %v, want %v", got, want)
				}
				got, err := h.receipts.LookupGrab(t.Context(), "idx1", []string{r.ID})
				if tc.sent && (err != nil || got.Outcome != keep.GrabUnclear) || !tc.sent && !errors.Is(err, keep.ErrNotFound) {
					t.Fatalf("receipt %+v, %v", got, err)
				}
				if !tc.sent {
					c = h.client(Options{})
				}
				before := h.requests.Load()
				err = h.keepFetch(c, r)
				if tc.sent && (!errors.Is(err, core.ErrKeepGrabbed) || h.requests.Load() != before) {
					t.Fatalf("asked for again: %v", err)
				}
				if !tc.sent && (err != nil || h.requests.Load() != before+1) {
					t.Fatalf("a download that never left is spent: %v", err)
				}
			})
		})
	}
}

// A release is one download under all its names: its own, its pack's, its
// link's, its GUID's and the one its indexer would send it by.
func TestKeepGrabOnceUnderEveryName(t *testing.T) {
	eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
		c := h.client(Options{})
		first := h.release("a")
		first.Target = &core.ReleaseTarget{PackID: "pack"}
		first.GUIDAttr = "upload"
		if err := h.keepFetch(c, first); err != nil {
			t.Fatal(err)
		}
		pack := h.release("b")
		pack.ID = "pack"
		link := h.release("c")
		link.NZBURL = first.NZBURL
		guid := h.release("a")
		guid.ID, guid.NZBURL = "other", h.cfg.URL+"/nzb?id=other"
		episode := h.release("d")
		episode.Target = &core.ReleaseTarget{PackID: "pack"}
		attr := h.release("f")
		attr.GUID, attr.GUIDAttr = "https://index.invalid/details/f", "upload"
		asked := h.release("upload")
		asked.ID, asked.NZBURL = "g", ""
		api, path := h.release("h"), h.release("i")
		api.NZBURL = h.cfg.URL + "/api?t=get&id=upload&apikey=other&i=7"
		path.NZBURL = h.cfg.URL + "/newznab?id=upload&t=get"
		for name, r := range map[string]core.Release{"itself": first, "pack": pack, "link": link, "guid": guid, "another episode": episode,
			"guid attribute": attr, "guid only": asked, "a link by guid": api, "on the other path": path} {
			if err := h.keepFetch(c, r); !errors.Is(err, core.ErrKeepGrabbed) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if got := h.spent(c); got != [2]int{1, 1} || h.requests.Load() != 1 {
			t.Fatalf("spent %v with %d requests", got, h.requests.Load())
		}
		for name, change := range map[string]func(*core.Release){
			"another release":             func(*core.Release) {},
			"another guid attribute":      func(r *core.Release) { r.GUIDAttr = "upload2" },
			"the same id at another site": func(r *core.Release) { r.NZBURL = "https://elsewhere.invalid/api?t=get&id=upload" },
		} {
			r := h.release("e " + name)
			change(&r)
			if h.receipted(c, r) {
				t.Errorf("%s has the receipt", name)
			}
		}
		plain, link := h.release("j"), h.release("j")
		link.GUIDAttr = "https://index.invalid/details"
		if a, b := c.nzbNames(plain), c.nzbNames(link); !slices.Equal(a, b) {
			t.Errorf("a guid attribute that is no identifier is a name: %v, %v", a, b)
		}
	})
}

// A Keep download is background work, whichever Keep mark, purpose or grant it
// came with: of a limit of five it leaves the last to playback, and playback
// hears nothing of a spent day.
func TestKeepGrabIsBackgroundWork(t *testing.T) {
	add := func(ctx context.Context) context.Context { return core.WithKeepAdd(ctx) }
	purpose := func(p string, mark func(context.Context) context.Context) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context { return core.WithIndexerPurpose(mark(ctx), p) }
	}
	marks := map[string]func(context.Context) context.Context{
		"kept":                   keptContext,
		"kept, test":             purpose(core.IndexerPurposeTest, core.WithKeptBackground),
		"kept, playback":         purpose(core.IndexerPurposePlayback, core.WithKeptBackground),
		"keep add":               add,
		"keep add, test":         purpose(core.IndexerPurposeTest, add),
		"keep add, playback":     purpose(core.IndexerPurposePlayback, add),
		"keep add, detail":       purpose(core.IndexerPurposeDetail, add),
		"keep add, delivery":     func(ctx context.Context) context.Context { return core.WithPlaybackDelivery(add(ctx)) },
		"keep add, speculative":  func(ctx context.Context) context.Context { return core.WithSpeculativeGrabs(add(ctx)) },
		"keep add of a kept one": func(ctx context.Context) context.Context { return core.WithKeptBackground(add(ctx)) },
	}
	for name, limit := range map[string]func(*grabHouse){
		"own":                 func(h *grabHouse) { h.cfg.DailyGrabs = 5 },
		"combined":            func(h *grabHouse) { h.cfg.DailyLimit = 5 },
		"reported":            nil,
		"own, unlimited":      func(h *grabHouse) { h.cfg.DailyGrabs, h.cfg.UnlimitedDailyLimit = 5, true },
		"reported, unlimited": func(h *grabHouse) { h.cfg.UnlimitedDailyLimit = true },
	} {
		t.Run(name, func(t *testing.T) {
			eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
				if limit != nil {
					limit(h)
				}
				bus, rec := events.NewTestBus(t)
				c := h.client(Options{Events: bus})
				if strings.HasPrefix(name, "reported") {
					h.report(c, 5)
				}
				h.seed(c, 4, 0)
				for mark, with := range marks {
					_, err := c.FetchNZB(core.WithKeepGrab(with(t.Context()), h.receipts.NewGrab()), h.release("a"))
					var share *core.KeepShareError
					if !errors.As(err, &share) || h.requests.Load() != 0 {
						t.Errorf("%s: %v, %d requests", mark, err, h.requests.Load())
					}
				}
				h.seed(c, 1, 0)
				i := 0
				for mark, with := range marks {
					h.seed(c, 1, 0)
					i++
					if _, err := c.FetchNZB(core.WithKeepGrab(with(t.Context()), h.receipts.NewGrab()), h.release(fmt.Sprint("m", i))); err != nil {
						t.Errorf("%s with room: %v", mark, err)
					}
					if got := h.spent(c); got != [2]int{2, 1} {
						t.Errorf("%s: spent %v", mark, got)
					}
				}
				h.seed(c, 4, 0)
				if _, err := c.FetchNZB(playContext(t.Context()), h.release("play")); err != nil {
					t.Fatalf("playback's last: %v", err)
				}
				if _, err := c.FetchNZB(playContext(t.Context()), h.release("over")); errors.Is(err, core.ErrBudgetExhausted) == strings.HasPrefix(name, "reported, un") {
					t.Fatalf("playback beyond the limit: %v", err)
				}
				if h.cfg.UnlimitedDailyLimit && h.cfg.DailyGrabs == 0 {
					return
				}
				rec.WaitFor(t, events.EventIndexerBudgetExhausted, 10*time.Second)
				if n := len(rec.OfType(events.EventIndexerBudgetExhausted)); n != 1 {
					t.Errorf("%d reports of a spent day, want playback's", n)
				}
			})
		})
	}
}

// A Play that joins the caller's work while Keep looks in the vault does not
// make Keep's download its own.
func TestKeepGrabIsNoPlayLater(t *testing.T) {
	for name, mark := range map[string]func(context.Context) context.Context{"kept": keptContext, "keep add": core.WithKeepAdd} {
		t.Run(name, func(t *testing.T) {
			eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
				h.cfg.DailyGrabs = 5
				late := &lateVault{patientVault: h.vault()}
				c := h.client(Options{Vault: late})
				fetch := func(name string) error {
					ctx, play := core.WithExplicitPlayLatch(mark(t.Context()))
					late.n, late.then = 1, play
					_, err := c.FetchNZB(core.WithKeepGrab(ctx, h.receipts.NewGrab()), h.release(name))
					if late.n > 0 {
						t.Error("no Play joined")
					}
					return err
				}
				h.seed(c, 4, 0)
				var share *core.KeepShareError
				if err := fetch("a"); !errors.As(err, &share) || h.requests.Load() != 0 {
					t.Errorf("playback's last: %v, %d requests", err, h.requests.Load())
				}
				h.seed(c, 1, 0)
				if err := fetch("a"); err != nil {
					t.Error(err)
				}
				if got := h.spent(c); got != [2]int{2, 1} || !h.receipted(c, h.release("a")) {
					t.Errorf("spent %v", got)
				}
			})
		})
	}
}

// The indexer may be set up anew while a Keep download is on its way out. What
// Keep may not use then gets no request.
func TestKeepGrabOfAChangedIndexer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*config.Indexer)
		look   int // the change comes with this look in the vault; the second is right before the departure
	}{
		{"a built-in site", func(cfg *config.Indexer) { cfg.Kind = config.IndexerKindCardigann }, 1},
		{"a built-in site, late", func(cfg *config.Indexer) { cfg.Kind = config.IndexerKindCardigann }, 2},
		{"switched off", func(cfg *config.Indexer) { cfg.Enabled = false }, 1},
		{"switched off, late", func(cfg *config.Indexer) { cfg.Enabled = false }, 2},
		{"another key, late", func(cfg *config.Indexer) { cfg.APIKey = "new" }, 2},
		{"another address, late", func(cfg *config.Indexer) { cfg.URL = "https://index.invalid" }, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGrabHouse(t, "sqlite")
			late := &lateVault{patientVault: h.vault(), n: tc.look}
			c := h.client(Options{Vault: late, Backend: func(config.Indexer) (Backend, error) {
				t.Error("a backend was asked")
				return nil, core.ErrNotAvailable
			}})
			late.then = func() {
				cfg := h.cfg
				tc.change(&cfg)
				c.UpdateConfig(cfg)
			}
			if err := h.keepFetch(c, h.release("a")); !errors.Is(err, core.ErrForegroundOnly) || late.n > 0 {
				t.Error(err)
			}
			if got := h.spent(c); got != [2]int{} || h.requests.Load() != 0 || h.receipted(c, h.release("a")) {
				t.Errorf("spent %v with %d requests", got, h.requests.Load())
			}
		})
	}
}

// An indexer that reads the request and hangs up got one, on a connection
// nobody used before. Go repeats a GET by itself when that happens on a reused one.
func TestKeepGrabIsOneRequest(t *testing.T) {
	for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(proto, func(t *testing.T) {
			h := newGrabHouse(t, "sqlite")
			var mu sync.Mutex
			from := map[string][]string{} // connections a release was asked on
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				id := r.URL.Query().Get("id")
				from[id] = append(from[id], r.RemoteAddr)
				mu.Unlock()
				if r.Proto != proto {
					t.Errorf("asked over %s", r.Proto)
				}
				if id == "keep" {
					panic(http.ErrAbortHandler)
				}
				fmt.Fprint(w, playableNZB)
			}))
			srv.EnableHTTP2 = proto == "HTTP/2.0"
			srv.StartTLS()
			t.Cleanup(srv.Close)
			h.cfg.URL = srv.URL
			c := h.client(Options{HTTPClient: srv.Client()})
			if srv.Client().Transport.(*http.Transport).DisableKeepAlives {
				t.Error("everybody's connections are closed, not only Keep's")
			}
			play := func(name string) {
				if _, err := c.FetchNZB(playContext(t.Context()), h.release(name)); err != nil {
					t.Fatal(err)
				}
			}
			play("first")
			if err := h.keepFetch(c, h.release("other")); err != nil {
				t.Fatal(err)
			}
			if err := h.keepFetch(c, h.release("keep")); err == nil {
				t.Fatal("no error for a lost answer")
			}
			play("second")
			mu.Lock()
			defer mu.Unlock()
			if len(from["keep"]) != 1 || from["keep"][0] == from["first"][0] || from["keep"][0] == from["other"][0] {
				t.Errorf("Keep asked on %v, before that on %v, playback on %v", from["keep"], from["other"], from["first"])
			}
			if from["second"][0] != from["first"][0] {
				t.Error("playback lost its connection to Keep")
			}
			if got := h.spent(c); got != [2]int{4, 2} || !h.receipted(c, h.release("keep")) {
				t.Errorf("spent %v", got)
			}
		})
	}
}

// Keep follows a redirect, but not back to an address it has asked.
func TestKeepGrabRedirects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		to       map[string]string // path asked -> redirect, same query
		requests int64
		ok       bool
	}{
		{name: "another address", to: map[string]string{"/nzb": "/file"}, requests: 2, ok: true},
		{name: "itself", to: map[string]string{"/nzb": "/nzb"}, requests: 1},
		{name: "a circle", to: map[string]string{"/nzb": "/file", "/file": "/nzb"}, requests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGrabHouse(t, "sqlite")
			good := h.answer.Load().(http.HandlerFunc)
			h.serve(func(w http.ResponseWriter, r *http.Request) {
				if to := tc.to[r.URL.Path]; to != "" {
					w.Header().Set("Location", to+"?"+r.URL.RawQuery+"#again")
					w.WriteHeader(http.StatusFound)
					return
				}
				good(w, r)
			})
			c := h.client(Options{})
			if err := h.keepFetch(c, h.release("a")); (err == nil) != tc.ok || h.requests.Load() != tc.requests {
				t.Errorf("%v, %d requests", err, h.requests.Load())
			}
			if got := h.spent(c); got != [2]int{1, 1} {
				t.Errorf("spent %v", got)
			}
		})
	}
}

// holdWriter keeps SQLite's writer busy until release.
func (h *grabHouse) holdWriter() (release func()) {
	h.t.Helper()
	conn, err := h.db.Conn(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := conn.ExecContext(h.t.Context(), `BEGIN IMMEDIATE`); err != nil {
		h.t.Fatal(err)
	}
	release = sync.OnceFunc(func() {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		conn.Close()
	})
	h.t.Cleanup(release)
	return release
}

// A busy database refuses Keep's download. Playback's goes on without it and
// is counted later, which would leave Keep without a receipt.
func TestKeepGrabNeedsTheDatabase(t *testing.T) {
	h := newGrabHouse(t, "sqlite")
	c := h.client(Options{})
	c.nzbTimeout = 300 * time.Millisecond
	release := h.holdWriter()
	ctx := core.WithPlaybackDelivery(core.WithIndexerPurpose(core.WithKeepAdd(t.Context()), core.IndexerPurposePlayback))
	if _, err := c.FetchNZB(core.WithKeepGrab(ctx, h.receipts.NewGrab()), h.release("a")); err == nil || h.requests.Load() != 0 {
		t.Errorf("%v, %d requests", err, h.requests.Load())
	}
	release()
	c.nzbTimeout = nzbFlightTimeout
	if _, err := c.FetchNZB(core.WithKeepGrab(ctx, h.receipts.NewGrab()), h.release("a")); err != nil {
		t.Error(err)
	}
	if got := h.spent(c); got != [2]int{1, 1} || !h.receipted(c, h.release("a")) {
		t.Errorf("spent %v", got)
	}
}

// A Keep download that was refused before it left is no failure of the
// indexer. One that found no connection is.
func TestKeepGrabRefusalIsNoOutage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		seed  [2]int
		first bool // Keep has a receipt
		as    func(*keep.Store) *keep.Store
		busy  bool
		link  string
		want  error
	}{
		{name: "a link that cannot be prepared", link: "https://elsewhere.invalid/get?key=" + linkSecretPrefix + "x", want: safefetch.ErrBlocked},
		{name: "a receipt", first: true, want: core.ErrKeepGrabbed},
		{name: "not the leader", as: func(s *keep.Store) *keep.Store { return s.AsLeader("node", 7) }, want: keep.ErrNotLeader},
		{name: "a busy database", busy: true},
		{name: "a spent half", seed: [2]int{5, 5}, want: core.ErrBudgetExhausted},
		{name: "a day spent by playback", seed: [2]int{8, 0}, want: core.ErrBudgetExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGrabHouse(t, "sqlite")
			h.cfg.DailyGrabs = 10
			bus, rec := events.NewTestBus(t)
			var grabs atomic.Int64
			c := h.client(Options{Events: bus, onEvent: func(e Event) {
				if e.Kind == "grab" {
					grabs.Add(1)
				}
			}})
			h.seed(c, tc.seed[0], tc.seed[1])
			if tc.first {
				if err := h.keepFetch(c, h.release("a")); err != nil {
					t.Fatal(err)
				}
				grabs.Store(0)
			}
			receipts, release := h.receipts, func() {}
			if tc.as != nil {
				h.receipts = tc.as(receipts)
			}
			if tc.busy {
				release = h.holdWriter()
				c.nzbTimeout = 20 * time.Millisecond
			}
			r := h.release("a")
			if tc.link != "" {
				r.NZBURL = tc.link
			}
			for range 5 {
				if err := h.keepFetch(c, r); err == nil || tc.want != nil && !errors.Is(err, tc.want) {
					t.Error(err)
				}
			}
			release()
			h.receipts, c.nzbTimeout = receipts, nzbFlightTimeout
			h.seed(c, 0, 0)
			if n := grabs.Load(); n != 0 {
				t.Errorf("%d downloads counted", n)
			}
			c.keepGrabs.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("no route") })
			if err := h.keepFetch(c, h.release("b")); err == nil {
				t.Error("no error without a connection")
			}
			rec.WaitFor(t, events.EventIndexerRequestFailed, 10*time.Second)
			if n := len(rec.OfType(events.EventIndexerRequestFailed)); n != 1 {
				t.Errorf("%d failures reported, want the lost connection", n)
			}
		})
	}
}

// lateVault runs then after the n-th look that Keep takes.
type lateVault struct {
	patientVault
	n    int
	then func()
}

func (v *lateVault) ByAliases(ctx context.Context, aliases []vault.Alias) (vault.Known, bool, error) {
	known, found, err := v.patientVault.ByAliases(ctx, aliases)
	if core.KeepWork(ctx) {
		if v.n--; v.n == 0 {
			v.then()
		}
	}
	return known, found, err
}

// While anybody else downloads a release, Keep does not. It finds the NZB in
// the vault the next time, or may go if the other one failed.
func TestKeepGrabWhileAnotherDownloads(t *testing.T) {
	same := func(*core.Release) {}
	for _, tc := range []struct {
		name   string
		listed func(*core.Release) // how Keep knows it
		played func(*core.Release) // how the other one does
		who    func(context.Context) context.Context
		fails  bool
		other  bool // on another server
		over   bool // it ends between Keep's look in the vault and its departure
	}{
		{name: "playback", listed: same, who: playContext},
		{name: "a check in the background", listed: same, who: func(ctx context.Context) context.Context {
			return core.WithSpeculativeGrabs(core.WithUnattendedSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeAvailability)))
		}},
		{name: "another listing", listed: func(r *core.Release) { r.ID, r.GUID = releaseID("idx1", "other", ""), "other" }, who: playContext},
		{name: "in a pack", listed: func(r *core.Release) { r.Target = &core.ReleaseTarget{PackID: "pack"} }, who: playContext},
		{name: "playback fails", listed: same, who: playContext, fails: true},
		{name: "on another server", listed: same, who: playContext, other: true},
		{name: "on another server, another listing", listed: func(r *core.Release) { r.ID, r.NZBURL = "other", "/nzb?id=other" }, who: playContext, other: true},
		{name: "in a pack on another server", listed: same, played: func(r *core.Release) { r.Target = &core.ReleaseTarget{PackID: "pack"} }, who: playContext, other: true},
		{name: "on another server, playback fails", listed: same, who: playContext, other: true, fails: true},
		{name: "playback has just ended", listed: same, who: playContext, over: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := grabStores
			if tc.other {
				stores = grabStores[1:] // SQLite has one server
			}
			eachGrabStore(t, stores, func(t *testing.T, h *grabHouse) {
				late := &lateVault{patientVault: h.vault()}
				c := h.client(Options{Vault: late})
				player := c
				if tc.other {
					player = h.client(Options{Vault: late.patientVault})
				}
				if tc.fails {
					h.serve(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "broken", http.StatusInternalServerError) })
				}
				play := func() error {
					played := h.release("a")
					if tc.played != nil {
						tc.played(&played)
					}
					_, err := player.FetchNZB(tc.who(t.Context()), played)
					return err
				}
				r := h.release("a")
				tc.listed(&r)
				done := make(chan error, 1)
				release := func() {}
				if tc.over {
					late.n = 1
					if store.DialectOf(h.db) == store.Postgres {
						late.n = 2 // once more behind the lock of its own flight
					}
					late.then = func() { done <- play() }
				} else {
					var arrived <-chan struct{}
					arrived, release = h.holdAnswers()
					go func() { done <- play() }()
					select {
					case <-arrived:
					case err := <-done:
						t.Fatalf("the other download did not leave: %v", err)
					}
				}
				err := h.keepFetch(c, r)
				if !errors.Is(err, core.ErrIndexerHostBusy) || h.requests.Load() != 1 || h.receipted(c, r) {
					t.Errorf("Keep meanwhile: %v, %d requests", err, h.requests.Load())
				}
				if got := h.spent(c); got != [2]int{1, 0} {
					t.Errorf("spent %v", got)
				}
				release()
				if err := <-done; (err != nil) != tc.fails {
					t.Fatalf("the other download: %v", err)
				}
				h.serve(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, playableNZB) })
				for len(player.cacheWriter.pendingReleases("idx1")) != 0 {
					time.Sleep(time.Millisecond) // SQLite writes it after playback has it
				}
				want := [2]int{1, 0}
				if tc.fails {
					want = [2]int{2, 1}
				}
				if err := h.keepFetch(c, r); err != nil || h.requests.Load() != int64(want[0]) {
					t.Errorf("Keep's next attempt: %v, %d requests", err, h.requests.Load())
				}
				waitUsageWrites(t, player)
				if got := h.spent(c); got != want || h.receipted(c, r) != tc.fails {
					t.Errorf("spent %v, want %v", got, want)
				}
			})
		})
	}
}

// slowVault stores nothing of playback's until written is closed.
type slowVault struct {
	patientVault
	written chan struct{}
}

func (v slowVault) Put(ctx context.Context, req vault.PutRequest) (vault.Key, error) {
	if !core.KeepWork(ctx) {
		<-v.written
	}
	return v.patientVault.Put(ctx, req)
}

// On SQLite playback has its NZB before the vault does. Until it is written
// there Keep waits, under whatever name it knows the release.
func TestKeepGrabWhileTheNZBIsWritten(t *testing.T) {
	h := newGrabHouse(t, "sqlite")
	slow := slowVault{h.vault(), make(chan struct{})}
	write := sync.OnceFunc(func() { close(slow.written) })
	c := h.client(Options{Vault: slow})
	t.Cleanup(write)
	if _, err := c.FetchNZB(playContext(t.Context()), h.release("a")); err != nil {
		t.Fatal(err)
	}
	r := h.release("a")
	r.ID, r.GUID = "other", "other"
	if err := h.keepFetch(c, r); !errors.Is(err, core.ErrIndexerHostBusy) || h.requests.Load() != 1 || h.receipted(c, r) {
		t.Errorf("before it is written: %v, %d requests", err, h.requests.Load())
	}
	write()
	for len(c.cacheWriter.pendingReleases("idx1")) != 0 {
		time.Sleep(time.Millisecond)
	}
	if err := h.keepFetch(c, r); err != nil || h.requests.Load() != 1 || h.receipted(c, r) {
		t.Errorf("after it is written: %v, %d requests", err, h.requests.Load())
	}
}

// The refund takes its locks in the order of the departure: whoever holds the
// receipt up, playback's downloads go on.
func TestKeepGrabRefundDoesNotHoldPlaybackUp(t *testing.T) {
	h := newGrabHouse(t, "postgres")
	c := h.client(Options{})
	var hold *sql.Tx
	c.keepGrabs.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		var err error
		if hold, err = h.db.BeginTx(t.Context(), nil); err == nil {
			_, err = hold.ExecContext(t.Context(), `SELECT 1 FROM keep_grabs FOR UPDATE`)
		}
		return nil, errors.Join(errors.New("no route"), err)
	})
	done := make(chan error, 1)
	go func() { done <- h.keepFetch(c, h.release("a")) }()
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("the refund did not wait: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
		if err := h.db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid
			WHERE NOT l.granted AND a.datname=current_database())`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := c.FetchNZB(playContext(ctx), h.release("b")); err != nil {
		t.Errorf("playback: %v", err)
	}
	if err := hold.Rollback(); err != nil {
		t.Error(err)
	}
	<-done
	if got := h.spent(c); got != [2]int{1, 0} || h.receipted(c, h.release("a")) {
		t.Errorf("spent %v", got)
	}
}

// A torrent file for Keep is no NZB download: it needs no receipt, and only
// the limits it always had apply.
func TestKeepTorrentFileNeedsNoReceipt(t *testing.T) {
	h := newGrabHouse(t, "sqlite")
	h.cfg.DailyGrabs = 10
	h.serve(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "magnet:?xt=urn:btih:"+r.URL.Query().Get("id"))
		w.WriteHeader(http.StatusFound)
	})
	c := h.client(Options{})
	fetch := func(ctx context.Context, n int) error {
		r := h.release(fmt.Sprintf("%040x", n+1))
		r.Protocol = core.ProtocolTorrent
		_, err := c.ResolveTorrent(ctx, r)
		return err
	}
	for n, ctx := range []context.Context{keptContext(t.Context()), core.WithKeepAdd(t.Context()), core.WithKeptBackground(t.Context())} {
		h.seed(c, 7, 5)
		if err := fetch(ctx, n); err != nil {
			t.Error(err)
		}
		if got := h.spent(c); got != [2]int{8, 5} || h.requests.Load() != int64(n+1) {
			t.Errorf("spent %v with %d requests", got, h.requests.Load())
		}
	}
	h.seed(c, 8, 0)
	var share *core.KeepShareError
	if err := fetch(keptContext(t.Context()), 5); !errors.As(err, &share) {
		t.Errorf("beyond the background's part: %v", err)
	}
	h.seed(c, 10, 0)
	if err := fetch(keptContext(t.Context()), 5); !errors.Is(err, core.ErrBudgetExhausted) || errors.As(err, &share) {
		t.Errorf("a spent day: %v", err)
	}
}

// Two servers share Keep's half and the receipts.
func TestKeepGrabsOfTwoServers(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("same releases %v", same), func(t *testing.T) {
			eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
				h.cfg.DailyGrabs = 7
				var sent atomic.Int64
				var wg sync.WaitGroup
				for i, c := range []*Client{h.client(Options{}), h.client(Options{})} {
					wg.Go(func() {
						for n := range 4 {
							name := fmt.Sprint("r", n)
							if !same {
								name = fmt.Sprint("s", i, "-", n)
							}
							switch err := h.keepFetch(c, h.release(name)); {
							case err == nil:
								sent.Add(1)
							case !errors.Is(err, core.ErrKeepGrabbed) && !errors.Is(err, core.ErrBudgetExhausted):
								t.Error(err)
							}
						}
					})
				}
				wg.Wait()
				if got := h.spent(h.client(Options{})); sent.Load() != 3 || h.requests.Load() != 3 || got != [2]int{3, 3} {
					t.Fatalf("%d downloads, %d requests, spent %v, want 3", sent.Load(), h.requests.Load(), got)
				}
			})
		})
	}
}

// A charge given back after midnight goes to the day it was made on.
func TestKeepGrabReturnedAfterMidnight(t *testing.T) {
	eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
		h.cfg.DailyGrabs = 4
		c := h.client(Options{})
		c.keepGrabs.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			h.pass(12 * time.Hour)
			h.seed(c, 2, 1)
			return nil, errors.New("no route")
		})
		if err := h.keepFetch(c, h.release("a")); err == nil {
			t.Fatal("no error")
		}
		if got := h.spent(c); got != [2]int{2, 1} {
			t.Fatalf("the new day changed: %v", got)
		}
		h.pass(-12 * time.Hour)
		if got := h.spent(c); got != [2]int{} {
			t.Fatalf("the old day kept %v", got)
		}
	})
}

// A Keep download is one request, and what it learns about the release does
// not stand in playback's way.
func TestKeepGrabLeavesPlaybackAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve http.HandlerFunc
		guid  bool
		vault vault.Store
		// requests of a Keep download, and of the playback after it
		keep, play int64
		playErr    bool
		keepErr    int // what the indexer answered Keep, 0: not checked
	}{
		{name: "not found on the first path", guid: true, keep: 1, play: 2, keepErr: http.StatusNotFound, serve: func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/newznab") {
				fmt.Fprint(w, playableNZB)
				return
			}
			http.NotFound(w, r)
		}},
		{name: "refused for this release", keep: 1, play: 1, playErr: true, serve: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `<error code="910" description="already grabbed"/>`)
		}},
		{name: "the vault cannot store it", vault: brokenVault{}, keep: 1, play: 1, serve: func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, playableNZB)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
				h.serve(tc.serve)
				c, r := h.client(Options{Vault: tc.vault}), h.release("a")
				if tc.guid {
					r.NZBURL = ""
				}
				err := h.keepFetch(c, r)
				var refusal *APIError
				if tc.keepErr != 0 && (!errors.As(err, &refusal) || refusal.Code != tc.keepErr || errors.Is(err, core.ErrKeepGrabbed)) {
					t.Fatalf("Keep's download: %v", err)
				}
				if got := h.requests.Swap(0); got != tc.keep {
					t.Fatalf("Keep sent %d requests, want %d", got, tc.keep)
				}
				_, err = c.FetchNZB(playContext(t.Context()), r)
				if got := h.requests.Load(); got != tc.play || (err != nil) != tc.playErr {
					t.Fatalf("playback sent %d requests, want %d: %v", got, tc.play, err)
				}
			})
		})
	}
}

type brokenVault struct{ vault.Store }

func (brokenVault) ByAlias(context.Context, string, string) (vault.Key, bool, error) {
	return "", false, nil
}

func (brokenVault) Put(context.Context, vault.PutRequest) (vault.Key, error) {
	return "", errors.New("disk full")
}

// An unusable NZB is in the vault when Keep's download returns, though the
// queue takes no more, and Unblock lets Keep download it again.
func TestKeepGrabRejectedAndUnblocked(t *testing.T) {
	for _, body := range []struct{ name, nzb string }{{"executable", unplayableExecutableNZB}, {"sparse", unplayableSparseNZB}} {
		for _, path := range []string{"sqlite", "pg"} {
			t.Run(body.name+"/"+path, func(t *testing.T) {
				run := newNeverTwiceRun(t, body.nzb, path)
				receipts := keep.NewStore(run.db, nil)
				c, r := run.clients["idx1"], run.release("idx1", "g1", "a")
				c.keepers.mu.Lock()
				c.keepers.closed = true
				c.keepers.mu.Unlock()
				fetch := func() {
					t.Helper()
					grab := receipts.NewGrab()
					_, _ = c.FetchNZB(core.WithKeepGrab(keptContext(t.Context()), grab), r)
					if err := receipts.SettleGrab(t.Context(), grab.ID, keep.GrabRejected, ""); err != nil {
						t.Fatal(err)
					}
					known, found, err := run.lib.(vault.AliasOutcomes).ByAliases(t.Context(), []vault.Alias{{Indexer: "idx1", ID: r.ID}})
					if err != nil || !found || known.State != vault.OutcomeRejected {
						t.Fatalf("the vault has %+v, %v, %v", known, found, err)
					}
				}
				fetch()
				tx, err := run.db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(receipts.NewGrab().Depart(t.Context(), tx, "idx1", []string{"another"}), tx.Commit()); err != nil {
					t.Fatal(err)
				}
				m := run.manager()
				m.opts.ForgetKeepGrabs = func(context.Context, *sql.Tx, string, []string) error { return errors.New("broken") }
				if n, err := m.ForgetRejected(t.Context(), r.ID); n != 0 || err == nil {
					t.Fatalf("forgot %d without the receipts, %v", n, err)
				}
				m.opts.ForgetKeepGrabs = func(ctx context.Context, tx *sql.Tx, indexer string, ids []string) error {
					return receipts.WithTx(tx).ForgetGrabs(ctx, indexer, ids)
				}
				if n, err := m.ForgetRejected(t.Context(), r.ID); n != 1 || err != nil {
					t.Fatalf("forgot %d, %v", n, err)
				}
				if _, err := receipts.LookupGrab(t.Context(), "idx1", c.nzbNames(r)); !errors.Is(err, keep.ErrNotFound) {
					t.Fatalf("a receipt is left: %v", err)
				}
				if _, err := receipts.LookupGrab(t.Context(), "idx1", []string{"another"}); err != nil {
					t.Fatalf("another release's receipt: %v", err)
				}
				fetch()
				if n := run.grabs.Load(); n != 2 {
					t.Fatalf("%d downloads, want 2", n)
				}
			})
		}
	}
}

// A day counted before the upgrade keeps its downloads, and none of them is
// Keep's.
func TestKeepGrabUpgrade(t *testing.T) {
	eachGrabStore(t, grabStores, func(t *testing.T, h *grabHouse) {
		h.cfg.DailyGrabs = 4
		c := h.client(Options{})
		h.seed(c, 1, 0)
		for _, stmt := range []string{
			`ALTER TABLE newznab_budget DROP COLUMN keep_grabs`,
			`DELETE FROM schema_migrations WHERE component='newznab' AND version=18`,
		} {
			if _, err := h.db.ExecContext(t.Context(), stmt); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.Migrate(t.Context(), h.db); err != nil {
			t.Fatal(err)
		}
		if err := h.keepFetch(c, h.release("a")); err != nil {
			t.Fatal(err)
		}
		if got := h.spent(c); got != [2]int{2, 1} {
			t.Fatalf("spent %v", got)
		}
	})
}

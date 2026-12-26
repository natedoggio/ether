package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeepReadWindow(t *testing.T) {
	keep, play := keepReadContext(t.Context()), core.WithExplicitPlay(t.Context())
	for _, kind := range []string{"torbox", "offcloud"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Unix(1700000000, 0)
			p := readAccountFixture(kind, func() time.Time { return now }, func(r *http.Request) (*http.Response, error) { return accountReply(r, 200, "") })
			for i := range 125 {
				if tb, ok := p.(*torBox); ok && i >= 80 {
					if i == 80 {
						if _, err := tb.Account(keep); !errors.Is(err, core.ErrWaitingForSlot) {
							t.Errorf("endpoint cap: %v", err)
						}
					}
					if _, _, _, err := tb.keepTorrents(keep); err != nil {
						t.Fatal(i, err)
					}
				} else if a, err := p.Account(keep); err != nil || a.User != "owner" {
					t.Fatal(i, a, err)
				}
			}
			var err error
			if tb, ok := p.(*torBox); ok {
				_, _, _, err = tb.keepTorrents(keep)
			} else {
				_, err = p.Account(keep)
			}
			if !errors.Is(err, core.ErrWaitingForSlot) || !core.SourceRetryAt(err).Equal(now.Add(time.Minute)) {
				t.Errorf("total cap: %v", err)
			}
			if a, err := p.Account(play); err != nil || a.User != "owner" {
				t.Fatal(a, err)
			}
			now = now.Add(time.Minute)
			if a, err := p.Account(keep); err != nil || a.User != "owner" {
				t.Fatal(a, err)
			}
		})
	}
}

func TestKeepReadPriority(t *testing.T) {
	keep, play := keepReadContext(t.Context()), core.WithExplicitPlay(t.Context())
	for _, kind := range []string{"torbox", "offcloud"} {
		t.Run(kind, func(t *testing.T) {
			for _, first := range []context.Context{keep, play} {
				var p Provider
				active := false
				p = readAccountFixture(kind, time.Now, func(r *http.Request) (*http.Response, error) {
					if !active {
						active = true
						if _, err := p.Account(keep); !errors.Is(err, core.ErrWaitingForSlot) {
							t.Errorf("overlap, Keep first %v: %v", core.KeepWork(first), err)
						}
						if a, err := p.Account(play); err != nil || a.User != "owner" {
							t.Error(a, err)
						}
					}
					return accountReply(r, 200, "")
				})
				if a, err := p.Account(first); err != nil || a.User != "owner" {
					t.Fatal(a, err)
				}
				if a, err := p.Account(keep); err != nil || a.User != "owner" {
					t.Fatal(a, err)
				}
			}
		})
	}
}

func TestKeepReadThrottle(t *testing.T) {
	keep, play := keepReadContext(t.Context()), core.WithExplicitPlay(t.Context())
	for _, tc := range []struct {
		kind, retry string
		seconds     int
	}{
		{"torbox", "", 61}, {"offcloud", "", 60}, {"torbox", "600", 600}, {"offcloud", "120", 120},
	} {
		t.Run(tc.kind+tc.retry, func(t *testing.T) {
			now := time.Unix(1700000000, 0)
			status := 429
			p := readAccountFixture(tc.kind, func() time.Time { return now }, func(r *http.Request) (*http.Response, error) { return accountReply(r, status, tc.retry) })
			if _, err := p.Account(keep); !errors.Is(err, ErrRateLimited) {
				t.Fatal(err)
			}
			status = 200
			if a, err := p.Account(play); err != nil || a.User != "owner" {
				t.Errorf("Play after Keep: %v %v", a, err)
			}
			until := now.Add(time.Duration(tc.seconds) * time.Second)
			if _, err := p.Account(keep); !core.SourceRetryAt(err).Equal(until) {
				t.Errorf("want pause until %v, got %v", until, err)
			}
			now = until
			if a, err := p.Account(keep); err != nil || a.User != "owner" || !a.Premium {
				t.Fatal(a, err)
			}
		})
	}
}

// A rate limit that an answer names in its body, and not by its status, pauses the
// requests of Keep alone too: the error says until when, so no wait is made up for Play.
func TestKeepLimitInTheBodyLeavesPlayAlone(t *testing.T) {
	keep, play := keepReadContext(t.Context()), core.WithExplicitPlay(t.Context())
	for _, tc := range []struct {
		kind, body, retry string
		seconds           int
	}{
		{"torbox", `{"success":false,"error":"RATE_LIMITED"}`, "", 61},
		{"torbox", `{"success":false,"error":"COOLDOWN_LIMIT"}`, "600", 600},
		{"offcloud", `{"error":"Too many requests"}`, "", 60},
		{"offcloud", `{"error":"rate limit"}`, "120", 120},
	} {
		t.Run(tc.kind+tc.retry, func(t *testing.T) {
			now, limited := time.Unix(1700000000, 0), true
			p := readAccountFixture(tc.kind, func() time.Time { return now }, func(r *http.Request) (*http.Response, error) {
				a, err := accountReply(r, 200, tc.retry)
				if limited {
					a.StatusCode, a.Body = 400, io.NopCloser(strings.NewReader(tc.body))
				}
				return a, err
			})
			s, e := &Service{now: func() time.Time { return now }}, newEntry(config.DebridProvider{ID: "account", Kind: tc.kind, APIKey: testKey}, 1)
			e.p = p
			if tb, ok := p.(*torBox); ok {
				e.api = tb.api
			} else {
				e.api = p.(*offcloud).api
			}
			_, err := p.Account(keep)
			until := now.Add(time.Duration(tc.seconds) * time.Second)
			if !errors.Is(err, ErrRateLimited) || !core.SourceRetryAt(err).Equal(until) {
				t.Errorf("want until %v: %v", until, err)
			}
			s.observe(e, err)
			limited = false
			if _, err := p.Account(play); err != nil {
				t.Errorf("Play waits: %v", err)
			}
			if _, err := p.Account(keep); !core.SourceRetryAt(err).Equal(until) {
				t.Errorf("Keep does not wait: %v", err)
			}
			// What a Play is told pauses the account, for all.
			limited = true
			_, err = p.Account(play)
			if s.observe(e, err); !core.SourceRetryAt(err).Equal(e.api.retryAt()) || !e.api.retryAt().After(now) {
				t.Errorf("until %v: %v", e.api.retryAt(), err)
			}
			now = now.Add(time.Hour)
			_, err = p.Account(core.WithIndexerPurpose(play, core.IndexerPurposeTest))
			if !errors.Is(err, ErrRateLimited) || !core.SourceRetryAt(err).IsZero() {
				t.Errorf("a test of the settings: %v", err)
			}
		})
	}
}

// A Keep add on TorBox whose item is asked about too often: a Play may ask at once.
func TestKeepAddToldToSlowDownLeavesPlayAlone(t *testing.T) {
	keepWaitForClaims(t)
	f := newLifecycle(t, config.DebridTorBox, "pending")
	told := 0
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/torrents/mylist" || r.URL.Query().Get("id") != "77" {
			return false
		}
		told++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"success":false,"error":"RATE_LIMITED","detail":"slow down","data":null}`)
		return true
	})
	s := keepAll(f.service(store.OpenTest(t), nil))
	e := s.active()[0]
	_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if f.adds.Load() != 1 || told == 0 {
		t.Fatalf("%d adds, told %d times: %v", f.adds.Load(), told, err)
	}
	if until := e.api.retryAt(); until.After(f.clock.now()) {
		t.Errorf("a Play waits for %s: %v", until.Sub(f.clock.now()), err)
	}
}

// An add on TorBox or Offcloud leaves only while Keep's window has room for all the requests
// that it takes, and they stay its own: another reading of the account gets none of them.
func TestKeepAddNeedsRoom(t *testing.T) {
	for kind, needs := range map[string]int{config.DebridTorBox: keepTorBoxAddRequests, config.DebridOffcloud: keepOffcloudAddRequests} {
		for _, free := range []int{needs + 3, needs, needs - 1, 0} {
			t.Run(fmt.Sprintf("%s, %d free", kind, free), func(t *testing.T) {
				now := time.Unix(1700000000, 0)
				p := &accountPacer{kind: kind, now: func() time.Time { return now }}
				read := func(ctx context.Context) error {
					done, err := p.enterRead(ctx, "/x"+fmt.Sprint(len(p.reads.requests)%2))
					if err == nil {
						done()
					}
					return err
				}
				keep := keepReadContext(t.Context())
				for i := range keepRequestsPerMinute - free {
					if err := read(keep); err != nil {
						t.Fatal(i, err)
					}
				}
				now = now.Add(20 * time.Second)
				add := new(keepTicket)
				err := p.holdTrialRoom(add, needs)
				if (err == nil) != (free >= needs) {
					t.Fatalf("held: %v", err)
				}
				if err != nil {
					if at := core.SourceRetryAt(err); !at.Equal(now.Add(40 * time.Second)) {
						t.Errorf("again at %s", at)
					}
					return
				}
				others := 0
				for read(keep) == nil {
					others++
				}
				own := 0
				for ctx := context.WithValue(keep, keepTicketKey{}, add); own < needs && read(ctx) == nil; own++ {
				}
				if others != free-needs || own != needs {
					t.Errorf("others got %d, the add %d", others, own)
				}
				if p.dropTrialRoom(add); len(p.trialRoom) != 0 {
					t.Errorf("held still: %v", p.trialRoom)
				}
			})
		}
	}
}

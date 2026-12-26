package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// What a list serves is a matter of its form. One of the provider's own form
// serves at once, whatever row of it cannot be read, as long as one can. One
// that never has that form shows nothing, however often it is read.
func TestKeepReadingGrade(t *testing.T) {
	body := func(list string, count int) func(string, http.ResponseWriter) {
		return func(kind string, w http.ResponseWriter) {
			w.Header().Set("X-Total-Count", strconv.Itoa(count))
			fmt.Fprint(w, wholeList(kind, list))
		}
	}
	for _, tc := range []struct {
		name   string
		answer func(kind string, w http.ResponseWriter) // of every page; nil is the list
		rows   []findRow
		rd     bool // Real-Debrid's own
		first  bool // the first reading serves
	}{
		{"guard: an account with nothing", nil, nil, false, true},
		{"null for the list", body("null", 0), nil, false, false},
		{"rows counted and none there", body("[]", 40), nil, true, false},
		{"a row twice", nil, []findRow{{"88", testHash, "finished"}, {"88", testHash, "finished"}}, false, true},
		{"an id with two hashes", nil, []findRow{{"88", testHash, "finished"}, {"88", keepHash(5), "finished"}}, false, false},
		{"nothing there and no count", func(kind string, w http.ResponseWriter) {
			w.Header().Del("X-Total-Count")
			fmt.Fprint(w, wholeList(kind, "[]"))
		}, nil, true, false},
		{"one row it cannot read", nil, []findRow{{"5", "", "finished"}, {"88", testHash, "finished"}}, false, true},
		{"no row it can read", nil, []findRow{{"5", "", "finished"}, {"6", "", "finished"}}, false, false},
	} {
		for _, kind := range obsListingKinds {
			if tc.rd && kind != config.DebridRealDebrid {
				continue
			}
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				a, s := newListed(t, kind, tc.rows...)
				if tc.answer != nil {
					a.broken = func(_ int, w http.ResponseWriter) bool { tc.answer(kind, w); return true }
				}
				for made := 0; made < 4; {
					inv := readInventories(s, t.Context())[0]
					if n := a.readings(); n == 0 && !tc.first {
						t.Fatal("no further reading")
					}
					if made++; (inv.Err == nil) != tc.first {
						t.Errorf("reading %d: %v", made, inv.Err)
					}
					a.clock.add(keepPauseMax)
				}
			})
		}
	}
}

// waits is a context that tells when it is first waited on.
type waits struct {
	context.Context
	on chan struct{}
}

func waiting(ctx context.Context) waits { return waits{ctx, make(chan struct{}, 64)} }

func (w waits) Done() <-chan struct{} {
	select {
	case w.on <- struct{}{}:
	default:
	}
	return w.Context.Done()
}

// A caller gets what it can use or the reason why there is nothing, and never
// neither. A reading that failed is the answer of all who come before the next.
// It stops no account whose list was read whole in the last six hours.
func TestKeepReadingHasOneAnswer(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind+"/a second reading fails", func(t *testing.T) {
			a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
			readInventories(s, t.Context())
			s.active()[0].keepKnown().missed(keepHash(5))
			a.with(func() { a.broken = refusePage(1) })
			a.readings()
			for i, after := range []time.Duration{0, 0, keepPauseMin} {
				a.clock.add(after)
				inv := readInventories(s, t.Context())[0]
				if inv.Err != nil || len(inv.Items[testHash]) != 1 || (a.readings() == 0) != (i == 1) {
					t.Errorf("caller %d: %+v", i, inv)
				}
				a.with(func() { a.broken = nil })
			}
		})
		t.Run(kind+"/it is too old when its turn comes", func(t *testing.T) {
			a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
			e := s.active()[0]
			release, err := e.keepKnown().reading.take(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			ctx, out := waiting(t.Context()), make(chan KeepInventory, 1)
			go func() { out <- readInventories(s, ctx)[0] }()
			<-ctx.on
			s.readKeepAccount(t.Context(), e, e.config(), e.keepKnown(), func(context.Context) (time.Time, error) { return a.clock.now(), nil })
			a.clock.add(keepReadingLife)
			release()
			if inv := <-out; inv.Err != nil || len(inv.Items[testHash]) != 1 {
				t.Errorf("%+v", inv)
			}
		})
	}
}

// What is written down of a reading is written for each entry that names the
// account, and a reading without a time is nobody's.
func TestKeepReadingIsNotedForEachEntry(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
			inv := s.KeepInventories(t.Context())[0]
			inv.Refresh(t.Context()) // with no clock
			cfg := s.Config()
			second := cfg.Providers[0]
			second.ID = "second"
			cfg.Providers = append(cfg.Providers, second)
			s.UpdateConfig(cfg)
			noted := map[string]int{}
			ctx := WithKeepReadings(t.Context(), func(context.Context) (time.Time, error) { return a.clock.now(), nil }, func(_ context.Context, o Observation) error {
				noted[o.ProviderID]++
				return nil
			})
			for range 2 {
				readInventories(s, ctx)
			}
			if len(noted) != 2 || noted["account"] != 1 || noted["second"] != 1 {
				t.Errorf("noted %v", noted)
			}
		})
	}
}

// Each torrent an account has and its last reading does not show asks for
// another reading. It is found wherever it is, in TorBox's queue too. One that
// the next reading does not show either lets the account rest.
func TestKeepMissedTorrents(t *testing.T) {
	missing, there := keepHash(5), keepHash(6)
	for _, tc := range []struct {
		name          string
		first, second []string // missed before the next two readings
		queued, again bool     // where it is; the second reading comes at once
	}{
		{"one is found, one is not", []string{missing, there}, []string{missing}, false, false},
		{"in the other order", []string{there, missing}, []string{missing}, false, false},
		{"found in the queue", []string{there}, []string{missing}, true, true},
		{"guard: found", []string{there}, []string{missing}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s := newListed(t, config.DebridTorBox, findRow{"88", testHash, "finished"})
			readInventories(s, t.Context())
			row := findRow{"6", there, "finished"}
			a.with(func() {
				if tc.queued {
					a.queue = []findRow{row}
				} else {
					a.rows = append(a.rows, row)
				}
			})
			for i, missed := range [][]string{tc.first, tc.second} {
				a.readings()
				a.clock.add(time.Second)
				for _, hash := range missed {
					s.active()[0].keepKnown().missed(hash)
				}
				readInventories(s, t.Context())
				if n := a.readings(); (n == 1) != (i == 0 || tc.again) {
					t.Errorf("round %d: %d readings", i, n)
				}
			}
		})
	}
}

// An item Ether removed is not shown any more, on any kind.
func TestKeepRemovedItemIsForgotten(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
			readInventories(s, t.Context())
			e := s.active()[0]
			if kind == config.DebridTorrin { // which confirms it by not knowing the item
				a.with(func() { a.rows = nil })
			}
			if err := e.p.Remove(t.Context(), "88"); err != nil && !errors.Is(err, ErrGone) {
				t.Fatal(err)
			}
			if inv := readInventories(s, t.Context())[0]; inv.Err != nil || len(inv.Items) != 0 {
				t.Errorf("%+v: %v", inv.Items, inv.Err)
			}
		})
	}
}

// What is known of an account goes with its key.
func TestKeepForgetsARemovedAccount(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
			readInventories(s, t.Context())
			cfg := s.Config()
			s.UpdateConfig(config.Debrid{})
			s.UpdateConfig(cfg)
			a.readings()
			if readInventories(s, t.Context()); a.readings() != 1 {
				t.Error("the account is known from before it was removed")
			}
		})
	}
}

// An add has the account's slot, so it does not wait for whoever reads the
// newest page, who may be waiting for that slot.
func TestKeepAddWaitsForNoPage(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridOffcloud} {
		t.Run(kind, func(t *testing.T) {
			a := newFindAccount(t, kind)
			s := keepAll(a.service(store.OpenTest(t), nil))
			release, err := s.active()[0].keepKnown().paging.take(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			r, err := s.AcquireForKeep(ctx, "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			if !r.Sent || a.lists != 1 {
				t.Errorf("%v, %d lists: %v", r.Outcome, a.lists, err)
			}
		})
	}
}

// An add that would not leave reads no account for it: neither the first one
// nor the one in place of an item that is gone.
func TestKeepAddThatWouldNotLeaveReadsNothing(t *testing.T) {
	skip := func(s *Service) {
		cfg := s.Config()
		cfg.RealDebridSkipAddNames = []string{"film"}
		s.UpdateConfig(cfg)
	}
	for _, tc := range []struct {
		name  string
		kinds []string
		set   func(*Service)
		req   func(*KeepAdd)
	}{
		{"downloads are off", []string{config.DebridRealDebrid, config.DebridOffcloud}, nil, func(q *KeepAdd) { q.AllowDownload = func() bool { return false } }},
		{"the owner's list of names", []string{config.DebridRealDebrid}, skip, nil},
		{"a private torrent it cannot take", []string{config.DebridRealDebrid}, nil, func(q *KeepAdd) { q.Release.Private = true }},
	} {
		for _, kind := range tc.kinds {
			for _, gone := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/an item is gone %t", kind, tc.name, gone), func(t *testing.T) {
					a := newFindAccount(t, kind)
					s := keepAll(a.service(store.OpenTest(t), nil))
					if tc.set != nil {
						tc.set(s)
					}
					if gone {
						s.active()[0].keepKnown().learn(ObservedItem{ObservedTorrent, "88", testHash, ObservedFinished}, a.clock.now())
					}
					q := KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}
					if tc.req != nil {
						tc.req(&q)
					}
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(q))
					if r.Sent || err == nil || a.adds.Load() != 0 || a.lists != 0 {
						t.Errorf("%v, %d adds, %d lists: %v", r.Outcome, a.adds.Load(), a.lists, err)
					}
				})
			}
		}
	}
}

// Offcloud's history forgets old items. What Keep knows of one, its torrent
// too, is still so: its state and its files come by its id, without the history.
func TestKeepOffcloudItemOutOfTheHistory(t *testing.T) {
	a, s := newListed(t, config.DebridOffcloud, findRow{"88", testHash, "finished"})
	inv := readInventories(s, t.Context())[0]
	histories := 0
	intercept(t, a.lifecycleAccount, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/cloud/history" {
			return a.serve(w, r)
		}
		histories++
		fmt.Fprint(w, "[]")
		return true
	})
	a.clock.add(keepReadingLife)
	if l := inv.State(t.Context(), testHash, "88"); l.Answer != KeepPresent || l.State != ObservedFinished || l.Ended(testHash) {
		t.Errorf("%+v", l)
	}
	if files, err := inv.Files(t.Context(), testHash, "88"); err != nil || len(files) != 1 || histories != 0 {
		t.Errorf("%v, %d histories: %v", files, histories, err)
	}
	a.with(func() { a.rows = nil })
	if files, err := inv.Files(t.Context(), testHash, "88"); !errors.Is(err, ErrGone) {
		t.Errorf("gone: %v: %v", files, err)
	}
}

// An id longer than Keep can write down is no id, on the newest page too.
func TestKeepIDsAreBounded(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridOffcloud} {
		for _, n := range []int{256, 257} {
			t.Run(fmt.Sprintf("%s/%d bytes", kind, n), func(t *testing.T) {
				a, s := newListed(t, kind, findRow{"88", keepHash(5), "finished"})
				readInventories(s, t.Context())
				a.with(func() { a.rows = append(a.rows, findRow{strings.Repeat("7", n), testHash, "finished"}) })
				a.clock.add(keepPageLife)
				if inv := readInventories(s, t.Context())[0]; (len(inv.Items[testHash]) == 1) != (n == 256) {
					t.Errorf("%+v: %v", inv.Items, inv.Err)
				}
			})
		}
	}
}

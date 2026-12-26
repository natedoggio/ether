package debrid

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A cached-only add leaves, and selects files, only when the same request
// would remove the item again: "remove uncached" is read once for both.
// Turned on after the request was built it allows nothing, turned off it
// stops what has not left yet.
func TestTrialReadsRemovalOnce(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after bool
		listed        bool // it changes at the account's listing, before the add; else at the add
		sent, removed bool
	}{
		{"on", true, true, false, true, true},
		{"off", false, false, false, false, false},
		{"turned on before the add", false, true, true, false, false},
		{"turned off before the add", true, false, true, false, false},
		{"turned off after the add", true, false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepWaitForClaims(t)
			a := newRDSelect(t, false, false, "/Film.mkv")
			a.after = "downloading"
			s := keepAll(a.f.service(store.OpenTest(t), nil))
			set := func(on bool) {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.cfg.RemoveUncached = on
			}
			set(tc.before)
			listed := false
			change := func() { listed = true; set(tc.after) }
			if tc.listed {
				a.onList = change
			} else {
				a.onAdd = change
			}
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			flushClaims(t, s.claims)
			s.Close()
			if tc.listed && listed != tc.before { // an add that may not leave reads nothing
				t.Fatalf("listed %t", listed)
			}
			if (a.f.adds.Load() == 1) != tc.sent || (len(a.selects()) == 1) != tc.removed || (a.f.removes.Load() == 1) != tc.removed || KeepTrialStays(err) == tc.removed {
				t.Fatalf("%d adds, selections %v, %d removed, receipt %+v, %v", a.f.adds.Load(), a.selects(), a.f.removes.Load(), r, err)
			}
		})
	}
}

// A cached-only add leaves only where a miss downloads nothing or is removed
// again, unless downloads are allowed. What an add starts is the kind's own
// (keepPolicy.starts): Real-Debrid and AllDebrid download what is not cached,
// TorBox is told to add only what is, and Offcloud is asked before.
func TestCachedOnlyAddLeavesNoDownload(t *testing.T) {
	for _, kind := range keepAdding {
		for _, downloads := range []bool{false, true} {
			for _, removal := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, downloads %t, removal %t", kind, downloads, removal), func(t *testing.T) {
					keepWaitForClaims(t)
					f := newLifecycle(t, kind, "ready")
					f.cached.Store(true)
					s := keepAll(f.service(store.OpenTest(t), nil))
					setRemoval(s, removal)
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: downloads, AllowDownload: func() bool { return downloads }}))
					s.Close()
					starts := kind == config.DebridRealDebrid || kind == config.DebridAllDebrid
					if want := !starts || downloads || removal; r.Sent != want || (f.adds.Load() == 1) != want || KeepTrialStays(err) == want {
						t.Fatalf("sent %t, %d adds, %v; want sent %t", r.Sent, f.adds.Load(), err, want)
					}
				})
			}
		}
	}
}

// What is not cached is removed again only if it is known to be the add's own.
// With downloads off an AllDebrid add leaves only where its answer can show
// that: not beside a failed item of the torrent, which the answer may name, and
// not by a reading that is not whole or too old.
func TestAllDebridTrialNeedsProof(t *testing.T) {
	other := `{"id":500,"hash":"` + strings.Repeat("e", 40) + `","statusCode":%s}`
	failed := `{"id":501,"hash":"` + testHash + `","statusCode":7}`
	for _, tc := range []struct {
		name, rows string
		late       bool // the caller's permission takes longer than the reading counts
		class      KeepPreSend
		sent       bool
	}{
		{"a whole list", fmt.Sprintf(other, "4"), false, 0, true},
		{"a failed item of the torrent", failed, false, KeepPreSendHeld, false},
		{"a row without a status", fmt.Sprintf(other, "null"), false, 0, true}, // it names another item and torrent, and stays there for good
		{"a row without a status, of the item that the add names", strings.Replace(fmt.Sprintf(other, "null"), "500", "77", 1), false, 0, true},
		{"a row whose id cannot be read", strings.Replace(fmt.Sprintf(other, "4"), "500", `"x"`, 1), false, KeepPreSendUnread, false},
		{"permission came late", fmt.Sprintf(other, "4"), true, KeepPreSendUnread, false},
	} {
		for _, downloads := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, downloads %t", tc.name, downloads), func(t *testing.T) {
				keepWaitForClaims(t)
				f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
				f.magnets.Store("list", lookupAnswer{200, `{"status":"success","data":{"magnets":[` + tc.rows + `]}}`})
				s := keepAll(f.service(store.OpenTest(t), nil))
				asked := 0
				r, err := s.AcquireForKeep(t.Context(), "account", KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: downloads, AllowDownload: func() bool { return downloads },
					Authorize: func(context.Context, KeepDispatch) error {
						asked++
						if tc.late {
							f.clock.add(adRemovalBaselineAge + time.Second)
						}
						return nil
					}})
				flushClaims(t, s.claims)
				s.cleanups.Wait()
				s.Close()
				sent := tc.sent || downloads
				if r.Sent != sent || (f.adds.Load() == 1) != sent || !sent && KeepPreSendOf(err) != tc.class {
					t.Fatalf("sent %t, %d adds, %v; want sent %t", r.Sent, f.adds.Load(), err, sent)
				}
				if (asked == 1) != (sent || tc.late) {
					t.Errorf("asked for permission %d times", asked)
				}
				there := strings.Contains(tc.rows, `"id":77`)
				if removed := f.removes.Load() == 1; removed != (tc.sent && !downloads && !there) {
					t.Errorf("%d removed: %v", f.removes.Load(), err)
				}
				if there && r.Origin != originUnknown {
					t.Errorf("origin %s", r.Origin)
				}
				if until := core.SourceRetryAt(err); tc.class == KeepPreSendHeld && !sent && !until.Equal(f.clock.now().Add(answerHoldTTL)) {
					t.Errorf("passed over until %v", until)
				}
			})
		}
	}
}

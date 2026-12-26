package debrid

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An upload made its item when no row of the whole list read right before has
// its id. A list of more than adListAlone rows may leave one out, so there the
// id has to be above every id in it as well, by number. The rest is not known
// to be the add's own, and nothing removes it. A Play's add over such a list
// proves nothing, as before.
func TestAllDebridUploadMadeItem(t *testing.T) {
	const n = adListAlone
	for _, tc := range []struct {
		rows  int // with the ids 900000, 900001 and so on
		id    string
		made  bool
		delay time.Duration // of the list's answer
	}{
		{n, "77", true, 0},
		{n + 1, "77", false, 0}, // it was there, and the list left it out
		{n, "900000", false, 0},
		{n + 1, "900000", false, 0},
		{n + 1, "901000", false, 0}, // the last row's
		{n + 1, "901001", true, 0},
		{n + 300, "901299", false, 0},
		{n + 300, "901300", true, 0},
		{n + 300, "1000000", true, 0},                 // above by number, not by its text
		{n + 300, "901300", true, adListTakes},        // a list that takes a while
		{n + 300, "99999999999999999999999", true, 0}, // beyond 64 bits
	} {
		for _, downloads := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d rows, %s, downloads %t, after %v", tc.rows, tc.id, downloads, tc.delay), func(t *testing.T) {
				keepWaitForClaims(t)
				f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
				rows := make([]string, tc.rows)
				for i := range rows {
					rows[len(rows)-1-i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, 900000+i, i+1)
				}
				list := `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`
				lists := 0
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.URL.Path == "/v4/magnet/upload":
						f.adds.Add(1)
						fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":%s,"hash":%q,"ready":false}]}}`, tc.id, testHash)
					case r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") == tc.id:
						fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":%s,"hash":%q,"statusCode":1,"uploadDate":1700000000}]}}`, tc.id, testHash)
					case r.URL.Path == "/v4.1/magnet/status":
						lists++
						f.clock.add(tc.delay)
						fmt.Fprint(w, list)
					default:
						return false
					}
					return true
				})
				s := keepAll(f.service(store.OpenTest(t), nil))
				r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: downloads}))
				flushClaims(t, s.claims)
				s.cleanups.Wait()
				s.Close()
				if !r.Sent || r.ItemID != tc.id || !errors.Is(err, core.ErrNotCached) || lists != 1 {
					t.Fatalf("%+v, %d lists: %v", r, lists, err)
				}
				origin := originCreated
				if !tc.made {
					origin = originUnknown
				}
				if r.Origin != origin || !downloads && (r.Proof == proofADFresh) != tc.made {
					t.Errorf("origin %s, proof %s; want %s, made %t", r.Origin, r.Proof, origin, tc.made)
				}
				if removed := f.removes.Load() == 1; removed != (tc.made && !downloads) {
					t.Errorf("%d removed", f.removes.Load())
				}
			})
		}
	}
	t.Run("a Play's add", func(t *testing.T) {
		rows := make([]string, n+1)
		for i := range rows {
			rows[i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, 900000+i, i+1)
		}
		f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
		f.magnets.Store("list", lookupAnswer{200, `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`})
		p := newAllDebrid(testKey, fastOpts(f.url))
		held, err := p.readHeld(core.WithExplicitPlay(t.Context()), testHash, p.do)
		if err != nil || len(held.ids) != n+1 || held.tells() || held.made("901001") {
			t.Errorf("%d ids, tells %t, made %t: %v", len(held.ids), held.tells(), held.made("901001"), err)
		}
	})
}

// A list that takes longer than that is older than its end: others had the time
// to add beside it. A trial does not leave on it.
func TestAllDebridSlowListProvesNothing(t *testing.T) {
	for _, tc := range []struct {
		first, second time.Duration
		sent          bool
	}{{adListTakes, 0, true}, {adListTakes + time.Second, 0, true}, {adListTakes + time.Second, adListTakes + time.Second, false}} {
		t.Run(fmt.Sprint(tc.first, tc.second), func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
			takes := []time.Duration{tc.first, tc.second}
			intercept(t, f, func(_ http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") == "" && len(takes) > 0 {
					f.clock.add(takes[0])
					takes = takes[1:]
				}
				return false
			})
			s := keepAll(f.service(store.OpenTest(t), nil))
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			if r.Sent != tc.sent || !tc.sent && KeepPreSendOf(err) != KeepPreSendUnread {
				t.Errorf("sent %t: %v", r.Sent, err)
			}
		})
	}
}

// An account where a new item was once not above every id of a long list goes by
// that no more: no trial leaves there again.
func TestAllDebridIDsFell(t *testing.T) {
	keepWaitForClaims(t)
	rows := make([]string, adListAlone+1)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, 900000+i, i+1)
	}
	f := newLifecycle(t, config.DebridAllDebrid, "cleanup") // it answers with item 77
	f.magnets.Store("list", lookupAnswer{200, `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`})
	s := keepAll(f.service(store.OpenTest(t), nil))
	for i, hash := range []string{testHash, strings.Repeat("d", 40)} {
		f.hash.Store(hash)
		film := keepFilm()
		film.InfoHash = hash
		r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film}))
		if r.Sent != (i == 0) || i == 1 && KeepPreSendOf(err) != KeepPreSendUnread {
			t.Errorf("add %d: sent %t: %v", i+1, r.Sent, err)
		}
		f.clock.add(2 * time.Minute)
	}
	if f.removes.Load() != 0 {
		t.Errorf("%d removed", f.removes.Load())
	}

	// The id of an item that the list shows says nothing of the order.
	f = newLifecycle(t, config.DebridAllDebrid, "cleanup")
	f.magnets.Store("list", lookupAnswer{200, `{"status":"success","data":{"magnets":[{"id":77,"hash":"` + testHash + `","statusCode":7},` + strings.Join(rows, ",") + `]}}`})
	s = keepAll(f.service(store.OpenTest(t), nil))
	r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if !r.Sent || r.ItemID != "77" || s.active()[0].api.adIDsFell.Load() {
		t.Errorf("a listed item: sent %t, item %q, the order is given up: %v", r.Sent, r.ItemID, err)
	}
}

// Ids are compared as the numbers they are.
func TestADIDAbove(t *testing.T) {
	for _, row := range [][2]string{{"10", "9"}, {"100", "99"}, {"12", "11"}, {"99999999999999999999999", "18446744073709551615"}} {
		if !adIDAbove(row[0], row[1]) || adIDAbove(row[1], row[0]) || adIDAbove(row[0], row[0]) {
			t.Errorf("%v", row)
		}
	}
}

// A list that Keep cannot read in full proves nothing, and that is about the account:
// it cannot be read now, and another one has its turn.
func TestAllDebridOddListIsUnread(t *testing.T) {
	for name, magnets := range map[string]string{
		"a row without a hash":          `[{"id":900000,"statusCode":4}]`,
		"the hash without a status":     fmt.Sprintf(`[{"id":900000,"hash":%q}]`, testHash),
		"no list":                       `"none"`,
		"an object in the list's place": `{"id":900000,"hash":"` + strings.Repeat("a", 40) + `","statusCode":4}`,
	} {
		t.Run(name, func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/v4.1/magnet/status" {
					return false
				}
				fmt.Fprint(w, `{"status":"success","data":{"magnets":`+magnets+`}}`)
				return true
			})
			s := keepAll(f.service(store.OpenTest(t), nil))
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			flushClaims(t, s.claims)
			s.Close()
			if r.Sent || f.adds.Load() != 0 || KeepPreSendOf(err) != KeepPreSendUnread {
				t.Errorf("%+v, class %d: %v", r, KeepPreSendOf(err), err)
			}
		})
	}
}

// An account that Ether leaves alone after failures in a row says until when.
func TestKeepAddOnAPausedAccount(t *testing.T) {
	f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
	s := keepAll(f.service(store.OpenTest(t), nil))
	defer s.Close()
	e := s.entryByID("account")
	until := s.now().Add(2 * time.Minute)
	e.mu.Lock()
	e.state, e.until, e.lastError = "backoff", until, "no answer"
	e.mu.Unlock()
	r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if r.Sent || KeepPreSendOf(err) != KeepPreSendLater || !core.SourceRetryAt(err).Equal(until) {
		t.Errorf("%+v, class %d, until %s: %v", r, KeepPreSendOf(err), core.SourceRetryAt(err), err)
	}
}

package debrid

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// cacheAsks counts the adds that TorBox is to take from its cache alone. With miss it has
// none of them there.
type cacheAsks struct {
	only atomic.Int32
	miss atomic.Bool
}

func askCache(t *testing.T, f *lifecycleAccount) *cacheAsks {
	a := &cacheAsks{}
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/torrents/createtorrent" || r.FormValue("add_only_if_cached") != "true" {
			return false
		}
		if a.only.Add(1); !a.miss.Load() {
			return false
		}
		f.adds.Add(1)
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"success":false,"error":"DOWNLOAD_NOT_CACHED","data":null}`)
		return true
	})
	return a
}

// What nobody waits for leaves one download place of an account free. If nobody knows how many
// there are it goes while nothing downloads there (TorBox), and a service that does not say
// its count has no place. A hint that a release is cached frees it from the place only where
// the service is told to take it from its cache alone, and there it is sent so (TorBox). A
// person's add is never held back for a place, nor is anything on an account with one.
func TestKeepLeavesAPlace(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		for _, places := range []int{0, 1, 2, keepADActiveShare} { // 0: nobody knows
			for _, free := range []int{0, 1, 2} {
				if kind == config.DebridAllDebrid && places != keepADActiveShare || places > 0 && free > places {
					continue
				}
				for _, unattended := range []bool{false, true} {
					for _, cached := range []bool{false, true} {
						f := newLifecycle(t, kind, "ready")
						asks := askCache(t, f)
						s := keepAll(f.service(store.OpenTest(t), nil))
						active := max(places, 2) - free
						switch kind {
						case config.DebridRealDebrid:
							f.magnets.Store("/torrents/activeCount", lookupAnswer{200, fmt.Sprintf(`{"nb":%d,"limit":%d}`, active, places)})
							if places == 0 {
								f.magnets.Store("/torrents/activeCount", lookupAnswer{200, `{}`})
							}
						case config.DebridAllDebrid:
							f.downloading.Store(int32(active))
						case config.DebridTorBox:
							// An earlier add's answer named the places.
							f.hash.Store(keepHash(9))
							if places > 0 {
								f.magnets.Store("/torrents/createtorrent", lookupAnswer{200, fmt.Sprintf(`{"success":true,"data":{"torrent_id":77,"active_limit":%d}}`, places)})
							}
							if _, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(9), Name: "Film"}})); err != nil {
								t.Fatal(err)
							}
							f.magnets.Delete("/torrents/createtorrent")
							f.downloading.Store(int32(active))
						}
						add := func(n int) error {
							f.hash.Store(keepHash(n))
							rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}
							if cached {
								rel.DebridCached = []string{kind}
							}
							_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: true, Unattended: unattended}))
							return err
						}
						adds, only := f.adds.Load(), asks.only.Load()
						name := fmt.Sprintf("%s, %d of %d free, unattended %t, cached %t", kind, free, places, unattended, cached)
						held := unattended && (places > 1 && free <= 1 || places == 0 && (kind == config.DebridRealDebrid || active > 0))
						asked := held && cached && kind == config.DebridTorBox
						waits := held && !asked || kind == config.DebridAllDebrid && free == 0
						err := add(1)
						if sent := f.adds.Load() - adds; waits != (sent == 0) || waits != errors.Is(err, errKeepPaced) || !waits && err != nil || asked != (asks.only.Load() != only) {
							t.Errorf("%s: sent %d, %d from the cache alone, %v", name, sent, asks.only.Load()-only, err)
						}
						if !waits || !unattended {
							continue
						}
						// Whoever waits too does not have it counted again, and a minute later it is.
						if !core.SourceRetryAt(err).Equal(f.clock.now().Add(keepPlaceWait)) {
							t.Errorf("%s: waits until %s", name, core.SourceRetryAt(err))
						}
						requests := f.requests.Load()
						for n := range 5 {
							if err := add(2 + n); !errors.Is(err, errKeepPaced) {
								t.Errorf("%s: another: %v", name, err)
							}
						}
						if n := f.requests.Load() - requests; n != 0 {
							t.Errorf("%s: %d requests", name, n)
						}
						f.downloading.Store(0)
						f.magnets.Store("/torrents/activeCount", lookupAnswer{200, fmt.Sprintf(`{"nb":0,"limit":%d}`, max(places, 2))})
						if f.clock.add(time.Minute); f.adds.Load() != adds {
							t.Fatalf("%s: %d sent", name, f.adds.Load()-adds)
						}
						if err := add(8); err != nil {
							t.Errorf("%s: with room again: %v", name, err)
						}
					}
				}
			}
		}
	}
}

// A count that is not whole is none: a row that cannot be read or is in a state that nobody
// knows, a list with more behind its first page, an answer without a number. Where nobody
// knows how many places there are, one download is as many as may be. What a person waits for
// goes on whatever the count is.
func TestKeepCountsPlacesWhole(t *testing.T) {
	rows := func(n int, row string) (out []string) {
		for i := range n {
			out = append(out, fmt.Sprintf(row, 2000+i, 2000+i))
		}
		return out
	}
	const (
		tbDone, tbMoves, tbOdd = `{"id":%d,"hash":"%040x","download_state":"cached","download_present":true,"download_finished":true}`, `{"id":%d,"hash":"%040x","download_state":"downloading"}`, `{"id":%d,"hash":"%040x","download_state":"new state"}`
		adDone, adMoves, adOdd = `{"id":%d,"hash":"%040x","statusCode":4}`, `{"id":%d,"hash":"%040x","statusCode":1}`, `{"id":%d,"hash":"%040x","statusCode":99}`
		rd, tb, ad             = config.DebridRealDebrid, config.DebridTorBox, config.DebridAllDebrid
	)
	for _, tc := range []struct {
		kind, name string
		plan       int // TorBox: the places of the plan, 0 for one that nobody knows
		rows       []string
		count      string // Real-Debrid's answer
		waits      bool
	}{
		{kind: rd, name: "both numbers", count: `{"nb":1,"limit":3}`},
		{kind: rd, name: "how many there are alone", count: `{"limit":3}`, waits: true},
		{kind: rd, name: "how many are taken alone", count: `{"nb":1}`, waits: true},
		{kind: rd, name: "no number", count: `{"nb":"1","limit":"3"}`, waits: true},
		{kind: rd, name: "a list", count: `[]`, waits: true},
		{kind: tb, name: "one downloads", plan: 3, rows: rows(1, tbMoves)},
		{kind: tb, name: "and a row cannot be read", plan: 3, rows: append(rows(1, tbMoves), `5`), waits: true},
		{kind: tb, name: "and a row is empty", plan: 3, rows: append(rows(1, tbMoves), `null`), waits: true},
		{kind: tb, name: "and one is in a state nobody knows", plan: 3, rows: append(rows(1, tbMoves), rows(1, tbOdd)...), waits: true},
		{kind: tb, name: "and one says its state as a number", plan: 3, rows: append(rows(1, tbMoves), `{"id":7,"hash":"`+keepHash(7)+`","download_state":3}`), waits: true},
		{kind: tb, name: "many are there", plan: 3, rows: append(rows(1500, tbDone), rows(1, tbMoves)...)},
		{kind: tb, name: "two download behind the first page", plan: 3, rows: append(rows(1500, tbDone), rows(2, tbMoves)...), waits: true},
		{kind: tb, name: "a row behind the first page cannot be read", plan: 3, rows: append(rows(1500, tbDone), `5`), waits: true},
		{kind: tb, name: "a plan nobody knows", rows: rows(3, tbDone)},
		{kind: tb, name: "a plan nobody knows, and one downloads", rows: rows(1, tbMoves), waits: true},
		{kind: ad, name: "one is left", rows: rows(keepADActiveShare-2, adMoves)},
		{kind: ad, name: "one is left and done ones", rows: append(rows(keepADActiveShare-2, adMoves), rows(2, adDone)...)},
		{kind: ad, name: "and one is in a state nobody knows", rows: append(rows(keepADActiveShare-2, adMoves), rows(1, adOdd)...), waits: true},
	} {
		start := func() (*lifecycleAccount, *Service) {
			f := newLifecycle(t, tc.kind, "ready")
			f.hash.Store(keepHash(1))
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				q := r.URL.Query()
				switch {
				case q.Get("id") != "" || r.Method != http.MethodGet:
					return false
				case r.URL.Path == "/torrents/activeCount":
					fmt.Fprint(w, tc.count)
				case r.URL.Path == "/torrents/mylist":
					from, _ := strconv.Atoi(q.Get("offset"))
					most, _ := strconv.Atoi(q.Get("limit"))
					from = min(from, len(tc.rows))
					tbOK(w, "["+strings.Join(tc.rows[from:min(from+most, len(tc.rows))], ",")+"]")
				case r.URL.Path == "/v4.1/magnet/status":
					fmt.Fprintf(w, `{"status":"success","data":{"magnets":[%s]}}`, strings.Join(tc.rows, ","))
				default:
					return false
				}
				return true
			})
			s := keepAll(f.service(store.OpenTest(t), nil))
			s.active()[0].keepKnown().notePlan(tc.plan)
			return f, s
		}
		_, s := start()
		if at := s.KeepPlaceAt(t.Context(), "account"); at.IsZero() == tc.waits {
			t.Errorf("%s, %s: no place until %s", tc.kind, tc.name, at)
		}
		for _, unattended := range []bool{true, false} {
			f, s := start()
			_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(1), Name: "Film"}, Download: true, Unattended: unattended}))
			if waits := tc.waits && unattended; waits != (f.adds.Load() == 0) || waits != errors.Is(err, errKeepPaced) || !waits && err != nil {
				t.Errorf("%s, %s, unattended %t: %d adds, %v", tc.kind, tc.name, unattended, f.adds.Load(), err)
			}
		}
	}
}

// While the places stay taken they are counted less and less often. One look that finds a
// place ends that.
func TestKeepCountsPlacesLessOften(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		f := newLifecycle(t, kind, "ready")
		s := keepAll(f.service(store.OpenTest(t), nil))
		s.active()[0].keepKnown().notePlan(keepADActiveShare)
		taken := func(is bool) {
			active := 0
			if is {
				active = keepADActiveShare
			}
			f.downloading.Store(int32(active))
			f.magnets.Store("/torrents/activeCount", lookupAnswer{200, fmt.Sprintf(`{"nb":%d,"limit":%d}`, active, keepADActiveShare)})
		}
		n := 0
		add := func() time.Duration {
			n++
			f.hash.Store(keepHash(n))
			_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}, Download: true, Unattended: true}))
			if err == nil {
				return 0
			}
			if !errors.Is(err, errKeepPaced) {
				t.Fatalf("%s: %v", kind, err)
			}
			wait := core.SourceRetryAt(err).Sub(f.clock.now())
			f.clock.add(wait)
			return wait / time.Minute
		}
		var waits []time.Duration
		taken(true)
		for range 6 {
			waits = append(waits, add())
		}
		taken(false)
		waits = append(waits, add())
		f.clock.add(time.Minute)
		taken(true)
		waits = append(waits, add(), add())
		f.clock.add(keepPlaceMost + time.Second) // nobody asked for a while
		waits = append(waits, add())
		if want := []time.Duration{1, 2, 4, 8, 10, 10, 0, 1, 2, 1}; !slices.Equal(waits, want) {
			t.Errorf("%s: waits %d, want %d", kind, waits, want)
		}
	}
}

// The question before a search counts as the add does, for each service, and keeps what it
// found for the adds. A count that fails is one without a place.
func TestKeepPlaceAt(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		for _, tc := range []struct {
			name   string
			active int
			status int
			waits  bool
		}{{"room", keepADActiveShare - 2, 200, false}, {"none", keepADActiveShare - 1, 200, true}, {"an error", 0, 500, true}} {
			f := newLifecycle(t, kind, "ready")
			s := keepAll(f.service(store.OpenTest(t), nil))
			s.active()[0].keepKnown().notePlan(keepADActiveShare)
			f.downloading.Store(int32(tc.active))
			f.magnets.Store("/torrents/activeCount", lookupAnswer{tc.status, fmt.Sprintf(`{"nb":%d,"limit":%d}`, tc.active, keepADActiveShare)})
			if tc.status != 200 {
				f.magnets.Store("list", lookupAnswer{tc.status, `{}`})
				f.downloading.Store(-1)
			}
			at := s.KeepPlaceAt(t.Context(), "account")
			if at.IsZero() == tc.waits || tc.waits && !at.Equal(f.clock.now().Add(keepPlaceWait)) {
				t.Errorf("%s, %s: until %s", kind, tc.name, at)
			}
			if n := f.requests.Load(); n != 1 {
				t.Errorf("%s, %s: %d requests", kind, tc.name, n)
			}
			if again := s.KeepPlaceAt(t.Context(), "account"); tc.waits && (!again.Equal(at) || f.requests.Load() != 1) {
				t.Errorf("%s, %s: asked again until %s with %d requests", kind, tc.name, again, f.requests.Load())
			}
		}
	}
}

// How many downloads TorBox runs is known from the plan before the first add, and better
// from what an add's answer names. An add refused or queued for want of a place says that
// there is none, also where nobody knows how many there are.
func TestKeepLearnsTorBoxPlaces(t *testing.T) {
	for plan, want := range map[string]int{
		`"plan":0`: 1, `"plan":1`: 3, `"plan":3`: 5, `"plan":2,"additional_concurrent_slots":0`: 10, `"plan":1,"additional_concurrent_slots":4`: 7,
		`"plan":1,"additional_concurrent_slots":null`: 3, `"plan":1,"additional_concurrent_slots":"many"`: 3, `"plan":1,"additional_concurrent_slots":{}`: 3,
		`"plan":9,"additional_concurrent_slots":4`: 0,
	} {
		f := newLifecycle(t, config.DebridTorBox, "ready")
		s := keepAll(f.service(store.OpenTest(t), nil))
		f.magnets.Store("/user/me", lookupAnswer{200, `{"success":true,"data":{"email":"owner",` + plan + `}}`})
		f.magnets.Store("/queued/getqueued", lookupAnswer{200, `{"success":true,"data":[]}`})
		o := s.ObserveKeepAccount(t.Context(), "account", nil)
		if places := s.active()[0].keepKnown().placesNamed(); places != want || o.AccountFP == "" {
			t.Errorf("%s: %d places, want %d; %v", plan, places, want, o.Err)
		}
	}
	for _, answer := range []lookupAnswer{
		{400, `{"success":false,"error":"ACTIVE_LIMIT","detail":"active limit reached"}`},
		{200, `{"success":true,"data":{"queued_id":5,"active_limit":7,"current_active_downloads":7}}`},
	} {
		f := newLifecycle(t, config.DebridTorBox, "ready")
		s := keepAll(f.service(store.OpenTest(t), nil))
		k := s.active()[0].keepKnown()
		add := func(n int) error {
			f.hash.Store(keepHash(n))
			_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}, Download: true, Unattended: true}))
			return err
		}
		f.magnets.Store("/torrents/createtorrent", answer)
		f.magnets.Store("/queued/getqueued", lookupAnswer{200, `{"success":true,"data":[]}`})
		if err := add(1); errors.Is(err, errKeepPaced) || f.adds.Load() != 1 {
			t.Errorf("%s: the first: %v", answer.body, err)
		}
		if err := add(2); !errors.Is(err, errKeepPaced) || f.adds.Load() != 1 {
			t.Errorf("%s: the next: %v", answer.body, err)
		}
		if places := k.placesNamed(); (places == 7) != (answer.status == 200) {
			t.Errorf("%s: %d places", answer.body, places)
		}
	}
}

// Of TorBox's hour what nobody waits for leaves one download too, also of what is left
// beside those of plays, and whatever a source says of the cache. A person's add takes it.
func TestKeepLeavesADownloadOfTheHour(t *testing.T) {
	for play, share := range map[int]int{0: 30, 40: 20, 59: 1} {
		f := newLifecycle(t, config.DebridTorBox, "ready")
		db := store.OpenTest(t)
		s := keepAll(f.service(db, nil))
		for i := range play {
			if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("play-%d", i), "account", "torbox", s.active()[0].accountFP(), keepHash(1000+i), "", "", "play", "acquire", "download", 0, "acked", f.clock.now().Add(-10*time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		n := 0
		send := func(unattended, cached bool) (sent int) {
			for range 35 {
				n++
				f.clock.add(10 * time.Second)
				f.hash.Store(keepHash(n))
				rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}
				if cached {
					rel.DebridCached = []string{config.DebridTorBox}
				}
				if _, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: true, Unattended: unattended})); err == nil {
					sent++
				} else if !errors.Is(err, errKeepPaced) {
					t.Fatal(err)
				}
			}
			return sent
		}
		if lists, hinted, person := send(true, false), send(true, true), send(false, false); lists != share-1 || hinted != 0 || person != 1 {
			t.Errorf("beside %d of plays: %d that nobody waits for, %d of them hinted as cached, and then %d of a person, want %d, 0 and 1", play, lists, hinted, person, share-1)
		}
	}
}

// With all places of TorBox taken, what is hinted as cached is asked of its cache alone. One
// that is there is no download of the hour. One that is not counts there, as TorBox counts
// it, nothing is on the account for it, and it waits for a place as any other: it is not
// asked for again as long as that is remembered. A person's add always has its download.
func TestKeepAsksTheCacheAlone(t *testing.T) {
	for _, miss := range []bool{false, true} {
		f := newLifecycle(t, config.DebridTorBox, "ready")
		asks := askCache(t, f)
		asks.miss.Store(miss)
		s := keepAll(f.service(store.OpenTest(t), nil))
		s.active()[0].keepKnown().notePlan(3)
		f.downloading.Store(3)
		add := func(n int, unattended bool) (KeepReceipt, error) {
			f.hash.Store(keepHash(n))
			return s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Hinted: true, Download: true, Unattended: unattended,
				Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}}))
		}
		want := 40 // as many as there are
		if miss {
			want = keepTorBoxUncachedShare - 1
		}
		for n := range 40 {
			adds := f.adds.Load()
			r, err := add(n, true)
			sent := int(f.adds.Load() - adds)
			switch {
			case sent != boolInt(n < want):
				t.Fatalf("missing %t, number %d: %d adds, %v", miss, n, sent, err)
			case !miss && (err != nil || r.Outcome != KeepReady):
				t.Fatalf("number %d: %s, %v", n, r.Outcome, err)
			case miss && (!errors.Is(err, errKeepPaced) || r.Sent || r.Outcome != KeepUnsent || !core.SourceRetryAt(err).After(f.clock.now())):
				t.Fatalf("missing, number %d: %+v, %v", n, r, err)
			}
			if miss {
				if _, err := add(n, true); !errors.Is(err, errKeepPaced) || f.adds.Load() != adds+int32(sent) {
					t.Fatalf("missing, number %d again: %d adds, %v", n, f.adds.Load()-adds, err)
				}
			}
			f.clock.add(500 * time.Millisecond) // the service here remembers a miss for a second
			if n%20 == 19 {
				f.clock.add(time.Minute)
			}
		}
		if n := asks.only.Load(); int(n) != want {
			t.Errorf("missing %t: %d were for the cache alone", miss, n)
		}
		if _, err := add(50, false); err != nil || int(asks.only.Load()) != want {
			t.Errorf("missing %t: a person's: %v", miss, err)
		}
	}
}

// Whether an add counts as cached: the account's own answer goes before what a source says.
func TestKeepCached(t *testing.T) {
	for _, tc := range []struct {
		answer string // the account's own
		hinted bool
		want   bool
	}{{"", false, false}, {"", true, true}, {"cached", false, true}, {"not cached", true, false}, {"not sure", true, true}, {"not sure", false, false}} {
		f := newLifecycle(t, config.DebridRealDebrid, "ready")
		s := f.service(nil, nil)
		if tc.answer != "" {
			s.rememberVerdict("account", keepHash(1), tc.answer == "cached", tc.answer == "not sure", time.Hour)
		}
		for _, own := range []bool{false, true} { // the caller's hint, or its source's
			rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(1)}
			if tc.hinted && !own {
				rel.DebridCached = []string{config.DebridRealDebrid}
			}
			if got := s.keepCached(t.Context(), s.active()[0], rel, tc.hinted && own); got != tc.want {
				t.Errorf("the account says %q, hinted %t: %t", tc.answer, tc.hinted, got)
			}
		}
	}
}

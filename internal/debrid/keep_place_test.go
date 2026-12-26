package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// sayCached has TorBox answer a question for its cache with says, and counts them.
func sayCached(t *testing.T, f *lifecycleAccount, says func(hash string) (status int, value string)) (asked *atomic.Int32) {
	asked = &atomic.Int32{}
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/torrents/checkcached" {
			return false
		}
		asked.Add(1)
		hash := r.URL.Query().Get("hash")
		status, value := says(hash)
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"success":true,"data":{%q:%s}}`, hash, value)
		return true
	})
	return asked
}

// placeFrom is from when an add that nobody waits for has a place on the account, and zero for now.
func placeFrom(t *testing.T, s *Service) time.Time {
	t.Helper()
	e := s.active()[0]
	return s.keepWaitsForPlace(t.Context(), e, e.keepKnown())
}

// What nobody waits for leaves one download place of an account free. If nobody knows how many
// there are it goes while nothing downloads there (TorBox), and a service that does not say
// its count has no place. What is cached goes only where the service itself says that it is, when
// asked (TorBox), and a hint alone does not do. A person's add is never held back for a place, nor is anything on
// an account with one.
func TestKeepLeavesAPlace(t *testing.T) {
	db, cases := store.OpenTest(t), 0 // one for all, where each case is an account of its own
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		for _, places := range []int{0, 1, 2, keepADActiveShare} { // 0: nobody knows
			for _, free := range []int{0, 1, 2} {
				if kind == config.DebridAllDebrid && places != keepADActiveShare || places > 0 && free > places {
					continue
				}
				for _, unattended := range []bool{false, true} {
					for _, cached := range []bool{false, true} {
						f := newLifecycle(t, kind, "ready")
						asks := sayCached(t, f, func(string) (int, string) {
							if cached {
								return 200, `{"name":"Film"}`
							}
							return 200, `false`
						})
						cases++
						id := fmt.Sprint("account ", cases)
						f.key = testKey + id
						s := keepAll(f.serviceAs(db, nil, id))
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
							if _, err := s.AcquireForKeep(t.Context(), id, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(9), Name: "Film"}})); err != nil {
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
							_, err := s.AcquireForKeep(t.Context(), id, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: true, Unattended: unattended}))
							return err
						}
						adds := f.adds.Load()
						name := fmt.Sprintf("%s, %d of %d free, unattended %t, cached %t", kind, free, places, unattended, cached)
						held := unattended && (places > 1 && free <= 1 || places == 0 && (kind == config.DebridRealDebrid || active > 0))
						asked := held && kind == config.DebridTorBox
						waits := held && !(asked && cached) || kind == config.DebridAllDebrid && free == 0
						err := add(1)
						if sent := f.adds.Load() - adds; waits != (sent == 0) || waits != errors.Is(err, errKeepPaced) || !waits && err != nil || asked != (asks.Load() == 1) {
							t.Errorf("%s: sent %d, TorBox asked %d times, %v", name, sent, asks.Load(), err)
						}
						if !waits || !unattended {
							continue
						}
						// Whoever waits too does not have it counted again, and a minute later it is.
						if !core.SourceRetryAt(err).Equal(f.clock.now().Add(keepPlaceWait)) {
							t.Errorf("%s: waits until %s", name, core.SourceRetryAt(err))
						}
						requests, before := f.requests.Load(), asks.Load()
						for n := range 5 {
							if err := add(2 + n); !errors.Is(err, errKeepPaced) {
								t.Errorf("%s: another: %v", name, err)
							}
						}
						if n := f.requests.Load() - requests; n != 0 {
							t.Errorf("%s: %d requests", name, n)
						}
						if n := asks.Load() - before; asked && n != 5 || !asked && n != 0 { // each may be cached
							t.Errorf("%s: TorBox asked %d times more", name, n)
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
	db, cases := store.OpenTest(t), 0 // one for all, where each case is an account of its own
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
		count      string // Real-Debrid's answer, AllDebrid's magnets
		status     int    // of the count, 0 for 200
		waits      bool
	}{
		{kind: rd, name: "both numbers", count: `{"nb":1,"limit":3}`},
		{kind: rd, name: "how many there are alone", count: `{"limit":3}`, waits: true},
		{kind: rd, name: "how many are taken alone", count: `{"nb":1}`, waits: true},
		{kind: rd, name: "no number", count: `{"nb":"1","limit":"3"}`, waits: true},
		{kind: rd, name: "a list", count: `[]`, waits: true},
		{kind: rd, name: "no places", count: `{"nb":0,"limit":0}`, waits: true},
		{kind: rd, name: "places below none", count: `{"nb":0,"limit":-3}`, waits: true},
		{kind: rd, name: "fewer than none taken", count: `{"nb":-1,"limit":3}`, waits: true},
		{kind: rd, name: "a part of an answer", count: `{"nb":1,"limit":3}`, status: 206, waits: true},
		{kind: tb, name: "a part of a list", plan: 3, rows: rows(1, tbMoves), status: 206, waits: true},
		{kind: ad, name: "a part of a list", rows: rows(1, adMoves), status: 206, waits: true},
		{kind: ad, name: "no list", count: `null`, waits: true},
		{kind: ad, name: "one magnet, not a list", count: `{"id":7,"hash":"` + keepHash(7) + `","statusCode":4}`, waits: true},
		{kind: ad, name: "an empty list", count: `[]`},
		{kind: ad, name: "a row cannot be read", rows: append(rows(1, adMoves), `5`), waits: true},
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
		// A person's add on AllDebrid reads the list too, and needs a whole one of its own.
		start := func(person bool) (*lifecycleAccount, *Service) {
			f := newLifecycle(t, tc.kind, "ready")
			f.hash.Store(keepHash(1))
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				q := r.URL.Query()
				switch {
				case q.Get("id") != "" || r.Method != http.MethodGet:
					return false
				case r.URL.Path == "/torrents/activeCount":
					w.WriteHeader(cmp.Or(tc.status, 200))
					fmt.Fprint(w, tc.count)
				case r.URL.Path == "/torrents/mylist":
					w.WriteHeader(cmp.Or(tc.status, 200))
					from, _ := strconv.Atoi(q.Get("offset"))
					most, _ := strconv.Atoi(q.Get("limit"))
					from = min(from, len(tc.rows))
					tbOK(w, "["+strings.Join(tc.rows[from:min(from+most, len(tc.rows))], ",")+"]")
				case r.URL.Path == "/v4.1/magnet/status":
					if !person {
						w.WriteHeader(cmp.Or(tc.status, 200))
						fmt.Fprintf(w, `{"status":"success","data":{"magnets":%s}}`, cmp.Or(tc.count, "["+strings.Join(tc.rows, ",")+"]"))
					} else {
						fmt.Fprint(w, `{"status":"success","data":{"magnets":[]}}`)
					}
				default:
					return false
				}
				return true
			})
			cases++
			f.key = fmt.Sprint(testKey, cases)
			s := keepAll(f.serviceAs(db, nil, fmt.Sprint("account ", cases)))
			s.active()[0].keepKnown().notePlan(tc.plan)
			return f, s
		}
		_, s := start(false)
		if at := placeFrom(t, s); at.IsZero() == tc.waits {
			t.Errorf("%s, %s: no place until %s", tc.kind, tc.name, at)
		}
		for _, unattended := range []bool{true, false} {
			f, s := start(!unattended)
			_, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(1), Name: "Film"}, Download: true, Unattended: unattended}))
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
			// Known before a search too: a person's download is not held back by it.
			nobody, person := addFrom(t, s, KeepNeed{Download: true, Unattended: true}), addFrom(t, s, KeepNeed{Download: true})
			if at := core.SourceRetryAt(err); !nobody.Equal(at) || !person.Before(at) {
				t.Errorf("%s: nobody's download from %s, a person's from %s, want %s and before", kind, nobody, person, at)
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

// The question for a place counts once for each service, and keeps what it found for the adds. A count that fails is one without a place.
func TestKeepWaitsForPlace(t *testing.T) {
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
			at := placeFrom(t, s)
			if at.IsZero() == tc.waits || tc.waits && !at.Equal(f.clock.now().Add(keepPlaceWait)) {
				t.Errorf("%s, %s: until %s", kind, tc.name, at)
			}
			if n := f.requests.Load(); n != 1 {
				t.Errorf("%s, %s: %d requests", kind, tc.name, n)
			}
			if again := placeFrom(t, s); tc.waits && (!again.Equal(at) || f.requests.Load() != 1) {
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
		`"plan":9,"additional_concurrent_slots":4`: 0, `"additional_concurrent_slots":4`: 0, `"plan":null`: 0,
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
	for play, share := range map[int]int{0: keepTorBoxUncachedShare, 40: 20, 59: 1} {
		f := newLifecycle(t, config.DebridTorBox, "ready")
		db := store.OpenTest(t)
		s := keepAll(f.service(db, nil))
		s.active()[0].keepKnown().notePlan(keepADActiveShare)
		sayCached(t, f, func(string) (int, string) { return 200, `false` })
		f.state.Store("downloading") // what is ready takes none of the hour
		for i := range play {
			if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("play-%d", i), "account", "torbox", s.active()[0].accountFP(), keepHash(1000+i), "", "", "play", "acquire", "download", 0, "acked", f.clock.now().Add(-10*time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		n := 0
		send := func(unattended, cached bool) (sent int) {
			for range 50 {
				n++
				f.clock.add(10 * time.Second)
				f.hash.Store(keepHash(n))
				rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}
				if cached {
					rel.DebridCached = []string{config.DebridTorBox}
				}
				adds := f.adds.Load()
				_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: true, Unattended: unattended}))
				if left := f.adds.Load() != adds; left {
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

// With all places taken a release goes only if TorBox itself says that it is cached. It is
// asked for each, hinted or not, once as long as its answer is remembered. The add is one like
// any other. Whatever is no certain yes waits, and is not given up.
func TestKeepAsksTorBoxForItsCache(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		value        string
		before       string // what TorBox had said of it
		hinted, goes bool
		asked        int // in four looks within ten minutes
	}{
		{name: "it has it", status: 200, value: `{"name":"Film"}`, hinted: true, goes: true, asked: 1},
		{name: "it does not", status: 200, value: `false`, hinted: true, asked: 1},
		{name: "it has it, and nobody else said so", status: 200, value: `{"name":"Film"}`, goes: true, asked: 1},
		{name: "it said so before", status: 200, value: `false`, before: "cached", goes: true},
		{name: "it said no before", status: 200, value: `true`, before: "not cached", hinted: true},
		{name: "it was not sure before", status: 200, value: `true`, before: "not sure", hinted: true},
		{name: "an answer in part", status: 206, value: `true`, hinted: true, asked: 4},
		{name: "an error", status: 500, value: `true`, hinted: true, asked: 4},
	} {
		f := newLifecycle(t, config.DebridTorBox, "ready")
		var only atomic.Int32
		intercept(t, f, func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/torrents/createtorrent" && r.FormValue("add_only_if_cached") != "" {
				only.Add(1)
			}
			return false
		})
		asked := sayCached(t, f, func(string) (int, string) { return tc.status, tc.value })
		s := keepAll(f.service(store.OpenTest(t), nil))
		s.opts.UncachedTTL = 30 * time.Minute // as it is, not as the tests have it
		s.active()[0].keepKnown().notePlan(3)
		f.downloading.Store(3)
		f.hash.Store(testHash)
		if tc.before != "" {
			s.rememberVerdict("account", testHash, tc.before == "cached", tc.before == "not sure", -1)
		}
		for i := range 4 {
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Hinted: tc.hinted, Download: true, Unattended: true, Release: keepFilm()}))
			if tc.goes {
				if err != nil || r.Outcome != KeepReady || f.adds.Load() != 1 {
					t.Errorf("%s: %s, %d adds, %v", tc.name, r.Outcome, f.adds.Load(), err)
				}
				break
			}
			if !errors.Is(err, ErrKeepNoPlace) || !KeepAccountWait(err) || r.Sent || r.Outcome != KeepUnsent || f.adds.Load() != 0 {
				t.Errorf("%s, look %d: %+v, %d adds, %v", tc.name, i, r, f.adds.Load(), err)
			}
			f.clock.add(2 * time.Minute)
		}
		if n := int(asked.Load()); n != tc.asked || only.Load() != 0 {
			t.Errorf("%s: asked %d times, want %d; %d adds for the cache alone", tc.name, n, tc.asked, only.Load())
		}
	}
}

// One count serves for a minute. Every add of Keep
// that may download is taken on top of it, a person's as well, and one that did not leave is
// not.
func TestKeepCountServesForAMinute(t *testing.T) {
	for kind, path := range map[string]string{config.DebridRealDebrid: "/torrents/activeCount", config.DebridTorBox: "/torrents/mylist", config.DebridAllDebrid: "/v4.1/magnet/status"} {
		f := newLifecycle(t, kind, "ready")
		var reads atomic.Int32
		intercept(t, f, func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == path && r.URL.Query().Get("id") == "" {
				reads.Add(1)
			}
			return false
		})
		s := keepAll(f.service(store.OpenTest(t), nil))
		s.active()[0].keepKnown().notePlan(keepADActiveShare)
		f.state.Store("downloading")
		f.downloading.Store(keepADActiveShare - 4) // three may go
		f.magnets.Store("/torrents/activeCount", lookupAnswer{200, fmt.Sprintf(`{"nb":%d,"limit":%d}`, keepADActiveShare-4, keepADActiveShare)})
		n := 0
		add := func(unattended, refused bool) error {
			n++
			f.hash.Store(keepHash(n))
			f.clock.add(6 * time.Second) // as far apart as every service wants them
			req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}, Download: true, Unattended: unattended})
			if refused {
				req.Authorize = func(context.Context, KeepDispatch) error { return errors.New("no") }
			}
			_, err := s.AcquireForKeep(t.Context(), "account", req)
			if errors.Is(err, ErrPending) {
				return nil // it is on its way
			}
			return err
		}
		began := f.clock.now()
		if at := placeFrom(t, s); !at.IsZero() {
			t.Fatalf("%s: no place until %s", kind, at)
		}
		if err := add(true, true); err == nil || errors.Is(err, ErrKeepNoPlace) {
			t.Errorf("%s: refused: %v", kind, err)
		}
		for i, unattended := range []bool{true, false, true} {
			if err := add(unattended, false); err != nil {
				t.Errorf("%s: add %d: %v", kind, i, err)
			}
		}
		if err := add(true, false); !errors.Is(err, ErrKeepNoPlace) || !core.SourceRetryAt(err).Equal(began.Add(keepCountLife)) {
			t.Errorf("%s: the fourth: %v", kind, err)
		}
		if err := add(false, false); err != nil {
			t.Errorf("%s: a person's: %v", kind, err)
		}
		own := 0 // AllDebrid is read once more by each add, before its upload
		if kind == config.DebridAllDebrid {
			own = 5
		}
		if got := int(reads.Load()) - own; got != 1 {
			t.Errorf("%s: counted %d times", kind, got)
		}
		f.clock.add(keepCountLife)
		if err := add(true, false); err != nil { // what was added is among those that are counted now
			t.Errorf("%s: a minute later: %v", kind, err)
		}
	}
}

// With two places free one add that nobody waits for goes, and the next leaves the other
// place, though time goes on between all that Ether does: the add that began the count comes
// on top of it. So does one that is under way when a count begins, for the service may not
// show it yet, and it does not if it never left.
func TestKeepAddsComeOnTopOfTheCount(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		start := func() (*lifecycleAccount, *Service, *keepKnown) {
			f := newLifecycle(t, kind, "ready")
			f.clock.step = time.Millisecond
			f.downloading.Store(keepADActiveShare - 2)
			f.magnets.Store("/torrents/activeCount", lookupAnswer{200, fmt.Sprintf(`{"nb":%d,"limit":%d}`, keepADActiveShare-2, keepADActiveShare)})
			s := keepAll(f.service(store.OpenTest(t), nil))
			k := s.active()[0].keepKnown()
			k.notePlan(keepADActiveShare)
			return f, s, k
		}
		f, s, _ := start()
		f.state.Store("downloading")
		for n := range 3 {
			f.hash.Store(keepHash(n + 1))
			_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n + 1), Name: "Film"}, Download: true, Unattended: true}))
			if errors.Is(err, ErrKeepNoPlace) != (n > 0) || f.adds.Load() != 1 {
				t.Errorf("%s: add %d: %d adds, %v", kind, n+1, f.adds.Load(), err)
			}
			f.clock.add(10 * time.Second) // as far apart as every service wants them
		}
		for _, left := range []bool{true, false} {
			_, s, k := start()
			k.adds()
			if at := placeFrom(t, s); at.IsZero() {
				t.Errorf("%s: a place beside an add under way", kind)
			}
			k.addEnds(left, false)
			k.noPlace = time.Time{}
			if at := placeFrom(t, s); at.IsZero() == left {
				t.Errorf("%s: after it left, %t: no place until %s", kind, left, at)
			}
		}
	}
}

// A list of TorBox that is longer than Ether reads is no count, and is not begun again
// before the longest wait: a person's add needs those requests.
func TestKeepCountOfATooLongList(t *testing.T) {
	f := newLifecycle(t, config.DebridTorBox, "ready")
	var pages atomic.Int32
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/torrents/mylist" || r.URL.Query().Get("id") != "" {
			return false
		}
		pages.Add(1)
		from, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		rows := make([]string, keepTBPage)
		for i := range rows {
			rows[i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","download_state":"cached","download_present":true,"download_finished":true}`, 2000+from+i, 2000+from+i)
		}
		tbOK(w, "["+strings.Join(rows, ",")+"]")
		return true
	})
	s := keepAll(f.service(store.OpenTest(t), nil))
	s.active()[0].keepKnown().notePlan(10)
	at := placeFrom(t, s)
	once := pages.Load()
	if !at.Equal(f.clock.now().Add(keepPlaceMost)) || once == 0 {
		t.Errorf("no place until %s after %d pages", at, once)
	}
	for f.clock.add(time.Minute); f.clock.now().Before(at); f.clock.add(time.Minute) {
		placeFrom(t, s)
	}
	if n := pages.Load(); n != once {
		t.Errorf("%d pages before the longest wait was over, after %d", n, once)
	}
}

// What a service says of its cache for certain counts, a hint does not, and only TorBox can
// be asked.
func TestKeepSaysCached(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		for before, want := range map[string]bool{"": false, "cached": kind == config.DebridTorBox, "not cached": false, "not sure": false} {
			f := newLifecycle(t, kind, "ready")
			asked := sayCached(t, f, func(string) (int, string) { return 200, `false` })
			s := keepAll(f.service(store.OpenTest(t), nil))
			if before != "" {
				s.rememberVerdict("account", testHash, before == "cached", before == "not sure", time.Hour)
			}
			e := s.active()[0]
			for range 2 {
				if got := s.keepSaysCached(t.Context(), e, e.keepKnown(), testHash, nil); got != want {
					t.Errorf("%s said %q before: %t", kind, before, got)
				}
			}
			if n := asked.Load(); (n == 1) != (kind == config.DebridTorBox && before == "") || n > 1 {
				t.Errorf("%s said %q before: asked %d times", kind, before, n)
			}
		}
	}
}

// An add that comes back ready has downloaded nothing: it takes no place, from that answer
// on. One that is on its way takes one, until a count shows it.
func TestKeepReadyAddTakesNoPlace(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		for _, ready := range []bool{true, false} {
			f := newLifecycle(t, kind, "ready")
			if !ready {
				f.state.Store("downloading")
			}
			f.downloading.Store(keepADActiveShare - 2)
			f.magnets.Store("/torrents/activeCount", lookupAnswer{200, fmt.Sprintf(`{"nb":%d,"limit":%d}`, keepADActiveShare-2, keepADActiveShare)})
			s := keepAll(f.service(store.OpenTest(t), nil))
			s.active()[0].keepKnown().notePlan(keepADActiveShare)
			for n := range 4 {
				f.hash.Store(keepHash(n + 1))
				_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n + 1), Name: "Film"}, Download: true, Unattended: true}))
				if waits := errors.Is(err, ErrKeepNoPlace); waits != (!ready && n > 0) || ready && err != nil {
					t.Errorf("%s, ready %t: add %d: %v", kind, ready, n+1, err)
				}
				f.clock.add(6 * time.Second) // as far apart as every service wants them, within one count
			}
		}
	}
}

// A service that names neither its places nor what is taken is not waited for: nobody could
// see that one is free. Once it refuses an add for want of a place it is, like any other.
func TestKeepWhereNobodyNamesPlaces(t *testing.T) {
	f := newLifecycle(t, config.DebridOffcloud, "ready")
	s := keepAll(f.service(store.OpenTest(t), nil))
	need := KeepNeed{Download: true, Unattended: true}
	for n := range 3 {
		if at := addFrom(t, s, need); !at.IsZero() {
			t.Errorf("before add %d: not before %s", n+1, at)
		}
		f.hash.Store(keepHash(n + 1))
		if _, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n + 1), Name: "Film"}, Download: true, Unattended: true})); err != nil {
			t.Errorf("add %d: %v", n+1, err)
		}
	}
	k := s.active()[0].keepKnown()
	k.mu.Lock()
	k.noneFor(f.clock.now())
	k.mu.Unlock()
	f.hash.Store(keepHash(9))
	_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(9), Name: "Film"}, Download: true, Unattended: true}))
	if !errors.Is(err, ErrKeepNoPlace) || !addFrom(t, s, need).Equal(core.SourceRetryAt(err)) {
		t.Errorf("after one it had no place for: %v", err)
	}
}

// Before a search of a title that nobody waits for, the account is counted if nothing else
// keeps it from an add: once for all that ask within a minute, and not for a person's. A
// count that fails is no place, and the next one is made a minute later.
func TestKeepAddInCountsPlaces(t *testing.T) {
	nobody, person := KeepNeed{MayDownload: true, Unattended: true}, KeepNeed{MayDownload: true}
	for kind, path := range map[string]string{config.DebridRealDebrid: "/torrents/activeCount", config.DebridTorBox: "/torrents/mylist", config.DebridAllDebrid: "/v4.1/magnet/status"} {
		f := newLifecycle(t, kind, "ready")
		var reads, fails atomic.Int32
		intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != path || r.URL.Query().Get("id") != "" {
				return false
			}
			reads.Add(1)
			if fails.Load() > 0 {
				w.WriteHeader(500)
			}
			return fails.Load() > 0
		})
		taken := func(n int) {
			f.downloading.Store(int32(n))
			f.magnets.Store("/torrents/activeCount", lookupAnswer{200, fmt.Sprintf(`{"nb":%d,"limit":%d}`, n, keepADActiveShare)})
		}
		s := keepAll(f.service(store.OpenTest(t), nil))
		e := s.active()[0]
		e.keepKnown().notePlan(keepADActiveShare)
		want := func(what string, need KeepNeed, at time.Time, counted int32) {
			t.Helper()
			if got := addFrom(t, s, need); !got.Equal(at) || reads.Load() != counted {
				t.Errorf("%s, %s: from %s after %d counts, want %s after %d", kind, what, got, reads.Load(), at, counted)
			}
		}
		taken(keepADActiveShare - 1)
		want("a person", person, time.Time{}, 0)
		paused := f.clock.now().Add(20 * time.Second)
		e.addsUntil = paused
		want("in a pause", nobody, paused, 0)
		f.clock.add(20 * time.Second)
		var all sync.WaitGroup
		for range 8 {
			all.Go(func() { s.KeepAddIn(t.Context(), "account", nobody) })
		}
		all.Wait()
		until := f.clock.now().Add(keepPlaceWait)
		for range 3 {
			want("no place", nobody, until, 1)
		}
		taken(0)
		f.clock.add(keepPlaceWait)
		want("a place", nobody, time.Time{}, 2)
		want("a download", KeepNeed{Download: true, Unattended: true}, time.Time{}, 2)
		f.clock.add(keepCountLife)
		fails.Store(1)
		until = f.clock.now().Add(keepPlaceWait)
		want("a count that fails", nobody, until, 3)
		want("again", nobody, until, 3)
		fails.Store(0)
		f.clock.add(keepPlaceWait)
		want("a minute later", nobody, time.Time{}, 4)
	}
}

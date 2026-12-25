package debrid

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What nobody waits for leaves one download place of an account free, wherever it is known
// how many there are and how many are taken. A service that has a count and does not say it
// has no place. A person's add and a cached one are never held back for that, nor is anything
// on an account with one place.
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
						adds := f.adds.Load()
						name := fmt.Sprintf("%s, %d of %d free, unattended %t, cached %t", kind, free, places, unattended, cached)
						waits := unattended && !cached && (places > 1 && free <= 1 || kind == config.DebridRealDebrid && places == 0) || kind == config.DebridAllDebrid && free == 0
						err := add(1)
						if sent := f.adds.Load() - adds; waits != (sent == 0) || waits != errors.Is(err, errKeepPaced) || !waits && err != nil {
							t.Errorf("%s: sent %d, %v", name, sent, err)
						}
						if !waits || !unattended {
							continue
						}
						// Whoever waits too does not have it counted again, and a minute later it is.
						if !cached && !core.SourceRetryAt(err).Equal(f.clock.now().Add(keepPlaceWait)) {
							t.Errorf("%s: waits until %s", name, core.SourceRetryAt(err))
						}
						requests := f.requests.Load()
						for n := range 5 {
							if err := add(2 + n); !cached && !errors.Is(err, errKeepPaced) {
								t.Errorf("%s: another: %v", name, err)
							}
						}
						if n := f.requests.Load() - requests; !cached && n != 0 {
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
// beside those of plays. A person's add takes it, and one that is cached.
func TestKeepLeavesADownloadOfTheHour(t *testing.T) {
	for play, share := range map[int]int{0: 30, 40: 20, 59: 1} {
		for _, cached := range []bool{false, true} {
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
			if lists, last := send(true, false), send(cached, cached); lists != share-1 || last != 1 {
				t.Errorf("beside %d of plays: %d that nobody waits for and then, cached %t, %d, want %d and 1", play, lists, cached, last, share-1)
			}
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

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
// how many there are and how many are taken. A person's add and a cached one are never held
// back for that, nor is anything on an account with one place.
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
							for i := range active {
								s.active()[0].keepKnown().learn(ObservedItem{ObservedTorrent, fmt.Sprint(1000 + i), keepHash(20 + i), ObservedTransfer}, f.clock.now())
							}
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
						waits := unattended && !cached && places > 1 && free <= 1 || kind == config.DebridAllDebrid && free == 0
						err := add(1)
						if sent := f.adds.Load() - adds; waits != (sent == 0) || waits != errors.Is(err, errKeepPaced) || !waits && err != nil {
							t.Errorf("%s: sent %d, %v", name, sent, err)
						}
						if !waits || !unattended || kind == config.DebridTorBox {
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
						f.magnets.Store("/torrents/activeCount", lookupAnswer{200, fmt.Sprintf(`{"nb":0,"limit":%d}`, places)})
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
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid} {
		f := newLifecycle(t, kind, "ready")
		s := keepAll(f.service(store.OpenTest(t), nil))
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
		if want := []time.Duration{1, 2, 4, 8, 10, 10, 0, 1, 2}; !slices.Equal(waits, want) {
			t.Errorf("%s: waits %d, want %d", kind, waits, want)
		}
	}
}

// Of TorBox's hour what nobody waits for leaves one download too, also of what is left
// beside those of plays. A person's add takes it.
func TestKeepLeavesADownloadOfTheHour(t *testing.T) {
	for play, share := range map[int]int{0: 30, 40: 20, 59: 1} {
		f := newLifecycle(t, config.DebridTorBox, "ready")
		db := store.OpenTest(t)
		s := f.service(db, nil)
		e, now := s.active()[0], f.clock.now()
		for i := range play {
			if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("play-%d", i), "account", "torbox", e.accountFP(), keepHash(i), "", "", "play", "acquire", "download", 0, "acked", now.Add(-30*time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		pace, _ := keepPaceFor(config.DebridTorBox, false)
		send := func(pace keepPace) (sent int) {
			for range 40 {
				now = now.Add(time.Second)
				if _, err := s.reserveKeepAdd(t.Context(), e, pace, true, now); err == nil {
					sent++
				} else if !errors.Is(err, errKeepPaced) {
					t.Fatal(err)
				}
			}
			return sent
		}
		if lists, person := send(pace.unattended()), send(pace); lists != share-1 || person != 1 {
			t.Errorf("beside %d of plays: %d that nobody waits for and %d for a person, want %d and 1", play, lists, person, share-1)
		}
	}
}

// Whether an add counts as cached: the account's own answer goes before what a source says.
func TestKeepCached(t *testing.T) {
	for _, tc := range []struct {
		answer string // the account's own
		hinted bool
		want   bool
	}{{"", false, false}, {"", true, true}, {"cached", false, true}, {"not cached", true, false}} {
		f := newLifecycle(t, config.DebridRealDebrid, "ready")
		s := f.service(nil, nil)
		if tc.answer != "" {
			s.rememberVerdict("account", keepHash(1), tc.answer == "cached", false, time.Hour)
		}
		rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(1)}
		if tc.hinted {
			rel.DebridCached = []string{config.DebridRealDebrid}
		}
		if got := s.keepCached(t.Context(), s.active()[0], rel, false); got != tc.want {
			t.Errorf("the account says %q, hinted %t: %t", tc.answer, tc.hinted, got)
		}
	}
}

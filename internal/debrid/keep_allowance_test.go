package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

// Keep's numbers, per provider kind: each sourced, or no entry (Keep
// cannot be switched on there).
func TestKeepPaceTable(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		hinted   bool
		want     keepPace
		measured bool
	}{
		{config.DebridRealDebrid, true, keepPace{perMinute: 24, own: true, spaced: true}, true},
		{config.DebridRealDebrid, false, keepPace{}, true}, // Play's add ledger: 20 s apart
		{config.DebridTorBox, false, keepPace{perMinute: 80, uncachedShare: 45, uncachedLeast: 30, uncachedTotal: 60}, true},
		{config.DebridOffcloud, false, keepPace{perMinute: 125}, true},
		{config.DebridAllDebrid, false, keepPace{perMinute: 30, own: true}, true}, // and 15 of 30 active
		{config.DebridDebridLink, false, keepPace{}, false},
		{config.DebridPremiumize, false, keepPace{}, false},
		{config.DebridDebridge, false, keepPace{}, false},
		{config.DebridEasyDebrid, false, keepPace{}, false},
		{config.DebridDebrider, false, keepPace{}, false},
		{config.DebridTorrin, false, keepPace{}, false},
		{"plugin", false, keepPace{}, false},
		{"plugin:x", false, keepPace{}, false}, // a plugin's own kind: the same class
	} {
		got, measured := keepPaceFor(tc.kind, tc.hinted)
		if got != tc.want || measured != tc.measured {
			t.Errorf("%s hinted=%v: %+v measured=%v", tc.kind, tc.hinted, got, measured)
		}
		s := &Service{}
		if err := s.SetKeepAdds(true, tc.kind); (err == nil) != tc.measured || s.keepAdds.enabled(tc.kind) != tc.measured {
			t.Errorf("%s: switching on: %v", tc.kind, err)
		}
	}
	if keepADActiveShare*2 != 30 || keepTorBoxUncachedLeast*2 != keepTorBoxUncachedPerHour {
		t.Error("Keep's shares are half of the provider limits")
	}
}

// The allowance per minute, the Real-Debrid cached-add spacing, and that
// both live in the database: another node, or this one after a restart,
// sees them.
func TestKeepAllowanceWindows(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		hinted  bool
		limit   int
		spacing time.Duration
	}{
		{config.DebridTorBox, false, 80, 0},
		{config.DebridOffcloud, false, 125, 0},
		{config.DebridAllDebrid, false, 30, 0},
		// The owner's spacing of 1 s: the 24 a minute binds before it.
		{config.DebridRealDebrid, true, 24, time.Second},
	} {
		for _, side := range []string{"memory", "database"} {
			t.Run(tc.kind+"/"+side, func(t *testing.T) {
				f := newLifecycle(t, tc.kind, "ready")
				var db = store.OpenTest(t)
				if side == "memory" {
					db = nil
				}
				s := f.service(db, nil)
				spaced := func(s *Service) *Service {
					if p := s.active()[0].api; p != nil && tc.spacing > 0 {
						p.mu.Lock()
						p.hintedAddSpacing = tc.spacing
						p.mu.Unlock()
					}
					return s
				}
				s = spaced(s)
				pace, _ := keepPaceFor(tc.kind, tc.hinted)
				now := f.clock.now()
				step := max(tc.spacing, time.Millisecond)
				for i := range tc.limit {
					if _, _, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, false, now.Add(time.Duration(i)*step)); err != nil {
						t.Fatalf("add %d: %v", i, err)
					}
				}
				if tc.spacing > 0 {
					if _, _, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, false, now.Add(time.Duration(tc.limit)*step-time.Millisecond)); !errors.Is(err, errKeepPaced) {
						t.Fatalf("inside the spacing: %v", err)
					}
				}
				if side == "database" {
					s = spaced(f.service(db, nil)) // a restart, or another node
				}
				last := now.Add(time.Duration(tc.limit) * step)
				_, _, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, false, last)
				if want := now.Add(time.Minute); !errors.Is(err, errKeepPaced) || side == "database" && !core.SourceRetryAt(err).Equal(want) {
					t.Fatalf("add %d: %v, want a wait until %v", tc.limit+1, err, want)
				}
				if side == "memory" {
					return
				}
				if _, _, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, false, now.Add(time.Minute)); err != nil {
					t.Fatalf("after the minute: %v", err)
				}
			})
		}
	}
}

// TorBox's 60 uncached adds an hour per key: Keep at most 45 less what plays
// used, and 30 at the least, none while Play's and Keep's together reach 60.
// Play's are read from the claims record and never limited by Keep's.
func TestKeepTorBoxUncached(t *testing.T) {
	for _, play := range []int{0, 5, 15, 20, 25, 40, 60} {
		t.Run(fmt.Sprint(play), func(t *testing.T) {
			db := store.OpenTest(t)
			f := newLifecycle(t, config.DebridTorBox, "ready")
			s := f.service(db, nil)
			e := s.active()[0]
			now := f.clock.now()
			for i := range play {
				if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("play-%d", i), "account", "torbox", e.accountFP(), keepHash(i), "", "", "play", "acquire", "download", 0, "acked", now.Add(-30*time.Minute).UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			// Not counted: an hour old, cached-only, refused, not added,
			// another account, Keep's own lanes.
			for i, row := range [][]any{
				{e.accountFP(), 0, "acked", now.Add(-61 * time.Minute), "play"},
				{e.accountFP(), 1, "acked", now, "play"},
				{e.accountFP(), 0, "refused", now, "play"},
				{e.accountFP(), 0, "not-added", now, "play"},
				{"other", 0, "acked", now, "play"},
				{e.accountFP(), 0, "acked", now, "keep-add"},
				{e.accountFP(), 0, "acked", now, "kept-put-back"},
			} {
				if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("x-%d", i), "account", "torbox", row[0], keepHash(i), "", "", row[4], "acquire", "download", row[1], row[2], row[3].(time.Time).UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			counted := play
			if play == 60 {
				// A download add that found the torrent cached is not uncached.
				if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET outcome='ready' WHERE claim_id='play-0'`); err != nil {
					t.Fatal(err)
				}
				counted--
			}
			pace, _ := keepPaceFor(config.DebridTorBox, false)
			sent := 0
			for i := range 50 {
				if _, _, err := s.reserveKeepAdd(t.Context(), e, pace, true, now.Add(time.Duration(i)*time.Second)); err == nil {
					sent++
				} else if !errors.Is(err, errKeepPaced) {
					t.Fatal(err)
				}
			}
			if want := map[int]int{0: 45, 5: 40, 15: 30, 20: 30, 25: 30, 40: 20, 60: 1}[play]; sent != want {
				t.Fatalf("with %d uncached Play adds Keep sent %d uncached, want %d", counted, sent, want)
			}
			// Where plays took of the share it grows again as theirs leave the hour.
			_, _, err := s.reserveKeepAdd(t.Context(), e, pace, true, now.Add(50*time.Second))
			if at := core.SourceRetryAt(err); play == 0 && !at.Equal(now.Add(time.Hour)) || play > 0 && at.After(now.Add(110*time.Second)) {
				t.Errorf("with %d uncached Play adds Keep looks again at %s", counted, at)
			}
		})
	}
	// The hour includes its first instant: a Play add sent exactly an hour
	// ago is counted, one a millisecond older is not.
	db := store.OpenTest(t)
	f := newLifecycle(t, config.DebridTorBox, "ready")
	edge := f.service(db, nil)
	e := edge.active()[0]
	now := f.clock.now()
	for i, at := range []time.Time{now.Add(-time.Hour), now.Add(-time.Hour - time.Millisecond)} {
		if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("edge-%d", i), "account", "torbox", e.accountFP(), keepHash(i), "", "", "play", "acquire", "download", 0, "acked", at.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := edge.playUncachedAdds(t.Context(), e, now); err != nil || n != 1 {
		t.Fatalf("uncached Play adds at the hour's edge: %d, %v (want 1)", n, err)
	}
	// Without a database Play's uncached adds cannot be counted: none.
	f = newLifecycle(t, config.DebridTorBox, "ready")
	s := f.service(nil, nil)
	pace, _ := keepPaceFor(config.DebridTorBox, false)
	if _, _, err := s.reserveKeepAdd(t.Context(), s.active()[0], pace, true, f.clock.now()); !errors.Is(err, errKeepPaced) {
		t.Fatalf("uncached without a database: %v", err)
	}
}

// An add that sent nothing gives its allowance back; one that was sent
// keeps it. Restores (put-backs) take from the same allowance, so they
// trickle instead of bursting.
func TestKeepAllowanceRefundAndRestores(t *testing.T) {
	f := newLifecycle(t, config.DebridOffcloud, "ready")
	s := keepAll(f.service(store.OpenTest(t), nil))
	e := s.active()[0]
	add := func(h string, recheck func(context.Context) error) error {
		f.hash.Store(h)
		_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeRestore, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: h, Name: "Film"}, Download: true, Recheck: recheck}))
		return err
	}
	if err := add(keepHash(0), func(context.Context) error { return errors.New("no longer wanted") }); !errors.Is(err, ErrKeepVetoed) {
		t.Fatal(err)
	}
	st, _ := s.readKeepState(t.Context(), e)
	if len(st.Sends) != 0 || f.adds.Load() != 0 {
		t.Fatalf("vetoed add kept its allowance: %d, sent %d", len(st.Sends), f.adds.Load())
	}
	if err := add(keepHash(1), nil); err != nil {
		t.Fatal(err)
	}
	st, _ = s.readKeepState(t.Context(), e)
	if len(st.Sends) != 1 || f.adds.Load() != 1 {
		t.Fatalf("sent add: allowance %d, sent %d", len(st.Sends), f.adds.Load())
	}
	// Fill the minute, then one more restore waits.
	if err := s.updateKeepState(t.Context(), e, func(st *keepAdmissionState) bool {
		for len(st.Sends) < keepOffcloudAddsPerMinute {
			st.Sends = append(st.Sends, f.clock.now())
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := add(keepHash(2), nil); !errors.Is(err, errKeepPaced) || f.adds.Load() != 1 {
		t.Fatalf("restore past the allowance: %v, sent %d", err, f.adds.Load())
	}
}

// AllDebrid: Keep adds only while fewer than 15 magnets are downloading on
// the account; Play is not limited by it.
func TestKeepAllDebridActiveShare(t *testing.T) {
	for _, downloading := range []int32{14, 15, 29} {
		t.Run(fmt.Sprint(downloading), func(t *testing.T) {
			f := newLifecycle(t, config.DebridAllDebrid, "ready")
			s := keepAll(f.service(nil, nil))
			f.downloading.Store(downloading)
			_, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: true}))
			if full := downloading >= keepADActiveShare; full != errors.Is(err, errKeepPaced) || full && f.adds.Load() != 0 {
				t.Fatalf("Keep with %d downloading: %v, sent %d", downloading, err, f.adds.Load())
			}
			adds := f.adds.Load()
			f.hash.Store(keepHash(9))
			if err := f.run(core.WithExplicitPlay(t.Context()), s); err != nil && !errors.Is(err, ErrPending) || f.adds.Load() == adds {
				t.Fatalf("Play with %d downloading: %v, sent %d", downloading, err, f.adds.Load()-adds)
			}
		})
	}
}

// AllDebrid: Keep's adds and its readings have windows of their own, 30 and 200
// a minute. Thirty whole adds go out in one minute, the next waits until the
// first is a minute old, and Play has all of its own afterwards.
func TestKeepAllDebridOwnWindows(t *testing.T) {
	f := newLifecycle(t, config.DebridAllDebrid, "ready")
	s := keepAll(f.service(store.OpenTest(t), nil))
	p := s.active()[0].api
	start := f.clock.now()
	add := func(n int) (KeepReceipt, error) {
		hash := keepHash(n)
		f.hash.Store(hash)
		return s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: hash, Name: "Film"}, Download: true}))
	}
	for i := range 30 {
		if r, err := add(i); err != nil || !r.Sent {
			t.Fatalf("add %d: %+v, %v", i+1, r, err)
		}
		f.clock.add(time.Second)
	}
	if r, err := add(30); r.Sent || !errors.Is(err, errKeepPaced) || !core.SourceRetryAt(err).Equal(start.Add(time.Minute)) {
		t.Fatalf("the 31st: %+v, %v", r, err)
	}
	if len(p.adds) != 0 || len(p.other) != 0 {
		t.Errorf("in Play's windows: %d adds, %d reads", len(p.adds), len(p.other))
	}
	played := core.WithDebridPlaybackDeadline(core.WithExplicitPlay(t.Context()), f.clock.now())
	for range 12 {
		_, release, err := p.reserve(played, true)
		if err != nil {
			t.Fatalf("Play: %v", err)
		}
		release()
	}
	reads := len(p.keepReads)
	for ; ; reads++ {
		_, release, err := p.reserve(core.WithKeptBackground(t.Context()), false)
		if err != nil {
			if until := core.SourceRetryAt(err); !until.Equal(p.keepReads[0].Add(time.Minute)) {
				t.Errorf("a reading: %v", err)
			}
			break
		}
		release()
	}
	if reads != 200 {
		t.Errorf("%d readings of Keep's in a minute", reads)
	}
	if _, release, err := p.reserve(played, false); err != nil {
		t.Errorf("Play's reading: %v", err)
	} else {
		release()
	}
	f.clock.add(time.Minute)
	if r, err := add(30); err != nil || !r.Sent {
		t.Errorf("a minute later: %+v, %v", r, err)
	}
}

// AllDebrid: an upload reads the account's list first. Keep sends nothing
// when that list may leave the release out: it is not an array, or the hash
// of a row cannot be read, so the row may be the release. A row that names
// another hash is not the release, whatever else is odd about it, and does
// not stop Keep: an old magnet would stop every add for good.
func TestKeepAllDebridAddNeedsAWholeList(t *testing.T) {
	other := `"hash":"` + fmt.Sprintf("%040x", 1000) + `"`
	for _, tc := range []struct {
		name, magnets string
		sent          bool
	}{
		{"one bare object", `{"id":1000,` + other + `,"statusCode":4}`, false},
		{"null", `null`, false},
		{"a null row", `[null]`, false},
		{"a row without a hash", `[{"id":1000,"statusCode":4}]`, false},
		{"an empty hash", `[{"id":1000,"hash":"","statusCode":4}]`, false},
		{"a hash that is no hash", `[{"id":1000,"hash":"xyz","statusCode":4}]`, false},
		{"a hash that is a number", `[{"id":1000,"hash":7,"statusCode":4}]`, false},
		{"this release, its status unreadable", `[{"id":1000,"hash":"` + testHash + `","statusCode":"x"}]`, false},
		{"an unreadable hash after another row", `[{"id":1000,` + other + `,"statusCode":4},{"id":1001,"statusCode":4}]`, false},
		{"empty", `[]`, true},
		{"another hash", `[{"id":1000,` + other + `,"statusCode":4}]`, true},
		{"another hash, no status", `[{"id":1000,` + other + `}]`, true},
		{"another hash, an unknown status", `[{"id":1000,` + other + `,"statusCode":99}]`, true},
		{"another hash, a status that is no number", `[{"id":1000,` + other + `,"statusCode":"x"}]`, true},
		{"another hash, an error", `[{"id":1000,` + other + `,"error":{"code":"MAGNET_INVALID_ID"}}]`, true},
		{"another hash, an unreadable id", `[{"id":"x",` + other + `,"statusCode":4}]`, true},
		{"another v2 hash", `[{"id":1000,"hash":"` + strings.Repeat("a", 64) + `","statusCode":4}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycle(t, config.DebridAllDebrid, "ready")
			s := keepAll(f.service(nil, nil))
			f.magnets.Store("list", lookupAnswer{200, `{"status":"success","data":{"magnets":` + tc.magnets + `}}`})
			r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: true}))
			if tc.sent && (err != nil || r.Outcome != KeepReady || f.adds.Load() != 1) || !tc.sent && (err == nil || r.Outcome != KeepUnsent || f.adds.Load() != 0) {
				t.Fatalf("%v, outcome %v, sent %d", err, r.Outcome, f.adds.Load())
			}
		})
	}
	// Play is as before.
	f := newLifecycle(t, config.DebridAllDebrid, "ready")
	f.magnets.Store("list", lookupAnswer{200, `{"status":"success","data":{"magnets":{"id":1000,` + other + `,"statusCode":4}}}`})
	if err := f.run(core.WithExplicitPlay(t.Context()), keepAll(f.service(nil, nil))); err != nil && !errors.Is(err, ErrPending) || f.adds.Load() != 1 {
		t.Fatalf("Play: %v, sent %d", err, f.adds.Load())
	}
}

// Real-Debrid: a Keep add with a cached hint is paced by Keep's own window
// and leaves Play's add ledger as it was; one without a hint is kept 20 s
// apart in Play's ledger, as on beta. Either way it respects the account's
// decline wait (set by Play's 451 / code 35 refusals): the hint changes
// only Keep's spacing and allowance. While a wait runs no Keep add leaves,
// hinted or not, whatever its purpose or format; an explicit Play still
// may when the wait lets Play through. The Keep add's allowance is given
// back, Play's ledger, wait, rung and marks stay as they were, and the
// error says when to retry. Once the wait is over every caller adds. With
// a database the wait is read as another node wrote it; the mark is on
// another release, so the wait is the account's.
func TestKeepRealDebridLedgers(t *testing.T) {
	declined := strings.Repeat("cd", 20) // the release whose add was declined
	for _, side := range []string{"memory", "database"} {
		for _, wait := range []string{"none", "play-open", "play-closed", "expired"} {
			for _, caller := range []string{"keep-hinted", "keep-restore", "keep-backup", "keep", "play"} {
				for _, upload := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/upload=%t", side, wait, caller, upload), func(t *testing.T) {
						f := newLifecycle(t, config.DebridRealDebrid, "ready")
						// An upload sends a torrent file, the release's own.
						hash, data := testHash, []byte(nil)
						if upload {
							data = []byte("d4:infod4:name4:Filmee")
							meta, err := newznab.ParseTorrent(data)
							if err != nil {
								t.Fatal(err)
							}
							hash = meta.InfoHash
							f.hash.Store(hash)
						}
						var db *sql.DB
						if side == "database" {
							db = store.OpenTest(t)
						}
						s := keepAll(f.service(db, nil))
						s.SetKeepBackup(true)
						writer := s
						if db != nil {
							writer = f.service(db, nil) // another node
						}
						now := time.Now()
						seeded := rdAddState{Rung: 1, LastRefusal: now, Marks: []rdAddMark{{Hash: declined, Level: 1, At: now}}}
						switch wait {
						case "play-open":
							seeded.Until, seeded.AllowPlay = now.Add(10*time.Minute), true
						case "play-closed":
							seeded.Until = now.Add(10 * time.Minute)
						case "expired":
							seeded.Until, seeded.LastRefusal, seeded.Marks[0].At = now.Add(-time.Minute), now.Add(-2*time.Minute), now.Add(-2*time.Minute)
						}
						if wait != "none" {
							if err := writer.active()[0].api.updateRDAdds(t.Context(), 0, func(_ context.Context, _ *sql.Tx, st *rdAddState) (bool, error) {
								*st = seeded
								return true, nil
							}); err != nil {
								t.Fatal(err)
							}
						}
						setRemoval(s, true)
						e := s.active()[0]
						rdState := func() string {
							var st rdAddState
							if db != nil {
								var err error
								if st, err = e.api.readAddAdmission(t.Context()); err != nil {
									t.Fatal(err)
								}
							} else {
								e.api.mu.Lock()
								st = e.api.rdAdds
								e.api.mu.Unlock()
							}
							out, _ := json.Marshal(st)
							return string(out)
						}
						before, playBefore := rdState(), playState(t, s, f.clock.now(), hash, declined)
						var err error
						hinted := caller != "keep" && caller != "play"
						if caller == "play" {
							_, err = s.acquireOn(core.WithExplicitPlay(t.Context()), e, Payload{InfoHash: hash, Magnet: bareMagnet(hash), torrentData: data}, acquireReq(false).Choose, true, false)
						} else {
							rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: hash, Name: "Film"}
							if upload {
								rel.SetTorrentSource(bareMagnet(hash), data)
							}
							req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: true, Hinted: hinted})
							switch caller {
							case "keep-restore":
								req.Purpose = KeepPurposeRestore
							case "keep-backup":
								req.Backup, req.Download = true, false
							}
							_, err = s.AcquireForKeep(t.Context(), e.config().ID, req)
						}
						keep, kerr := s.readKeepState(t.Context(), e)
						if kerr != nil {
							t.Fatal(kerr)
						}
						if caller != "play" {
							// Everything Play reads before an add (pauses, refusal
							// marks, answers, the add wait and marks), whatever
							// the outcome.
							if after := playState(t, s, f.clock.now(), hash, declined); after != playBefore {
								t.Errorf("a Keep add changed Play's state:\n%s\nwas\n%s", after, playBefore)
							}
						}
						if wait == "play-closed" || wait == "play-open" && caller != "play" {
							var retry *core.DebridThrottleError
							if f.adds.Load() != 0 || !errors.As(err, &retry) || !retry.Until.Equal(seeded.Until) {
								t.Fatalf("an add during the decline wait: %v, sent %d (want held until %v)", err, f.adds.Load(), seeded.Until)
							}
							if after := rdState(); after != before {
								t.Errorf("Play's add state changed:\n%s\nwas\n%s", after, before)
							}
							if len(keep.Sends) != 0 {
								t.Errorf("Keep's allowance was not given back: %d sends", len(keep.Sends))
							}
							return
						}
						if err != nil || f.adds.Load() != 1 {
							t.Fatalf("add: %v, sent %d", err, f.adds.Load())
						}
						switch {
						case hinted:
							if after := rdState(); after != before || len(keep.Sends) != 1 {
								t.Errorf("hinted: Play's ledger %s (was %s), Keep's sends %d", after, before, len(keep.Sends))
							}
						case caller == "keep":
							var play rdAddState
							_ = json.Unmarshal([]byte(rdState()), &play)
							if len(play.KeepAdmissions) != 1 || len(keep.Sends) != 0 {
								t.Errorf("unhinted: Play's ledger %+v, Keep's sends %d", play, len(keep.Sends))
							}
						}
					})
				}
			}
		}
	}
}

// Shared per-minute add windows (Real-Debrid without a hint; the generic
// window of Debrid-Link and Torrin) model the provider's own
// rate, so Keep's adds count in them. Keep may fill at most half of one
// (its background share is a third: 4 of 12); Play then sends its burst
// of the other half at once, as it would without Keep.
func TestKeepShareOfSharedWindows(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridDebridLink, config.DebridTorrin} {
		t.Run(kind, func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			p := &accountPacer{kind: kind, now: func() time.Time { return now }}
			const spacing = time.Second
			if kind == config.DebridRealDebrid {
				p.configureRDAddPace(spacing, spacing, nil)
			}
			keep := 0
			for {
				_, release, err := p.reserve(keepAdmitted(t.Context()), true)
				if err != nil {
					if !errors.Is(err, core.ErrWaitingForSlot) && !errors.Is(err, core.ErrBudgetExhausted) {
						t.Fatal(err)
					}
					break
				}
				release()
				keep++
				// Clear per-add spacing without expiring the minute window.
				now = now.Add(spacing)
			}
			if keep != 12/3 {
				t.Fatalf("Keep took %d of the 12", keep)
			}
			// Play's burst of six is granted at once: a deadline already
			// passed turns any wait for a slot into an error.
			for i := range 12 / 2 {
				ctx := core.WithDebridPlaybackDeadline(core.WithExplicitPlay(t.Context()), now)
				_, release, err := p.reserve(ctx, true)
				if err != nil {
					t.Fatalf("Play's add %d of 6 after Keep's share had to wait: %v", i+1, err)
				}
				release()
			}
		})
	}
}

// Keep's count of an account's recent uncached adds uses the index on
// account and send time, with the send time as a condition of the plan,
// whatever the account's history. Checked on the production query's plan
// with old claims, the hour's claims and another account's, on a fresh
// database and on one migrated from the previous debrid version with the
// claims already written.
func TestKeepPlayUncachedAddsUsesIndex(t *testing.T) {
	for _, from := range []string{"fresh", "upgrade"} {
		t.Run(from, func(t *testing.T) {
			db := store.OpenTest(t)
			ctx := t.Context()
			pg := store.DialectOf(db) == store.Postgres
			if from == "upgrade" {
				// A database at the previous version: the index is not there
				// until the migration runs.
				if _, err := db.ExecContext(ctx, `DROP INDEX IF EXISTS debrid_claims_account_sent`); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='debrid' AND version=11`); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			insert := `INSERT INTO debrid_claims(claim_id,account_fp,provider_id,provider_kind,purpose,info_hash,sent_at,state,cached_only,outcome,lane) VALUES(?,?,'p','realdebrid','trial',?,?,?,?,?,?)`
			n := 0
			for _, acct := range []string{"acct", "other"} {
				for i := range 600 {
					at := now.Add(-time.Duration(i+2) * 24 * time.Hour) // history, kept for its items
					if i < 12 {
						at = now.Add(-time.Duration(i) * time.Minute) // this hour
					}
					n++
					if _, err := db.ExecContext(ctx, insert, fmt.Sprintf("c%d", n), acct, fmt.Sprintf("%040x", n), at.UnixMilli(), "acked", 0, "", "play"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if from == "upgrade" {
				// The claims were written before the version: the migration
				// indexes the rows already there.
				if err := store.Migrate(ctx, db); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatal(err)
			}
			args := []any{"acct", now.Add(-time.Hour).UnixMilli(), "keep-add", "kept-put-back"}
			var plan []string
			if pg {
				rows, err := db.QueryContext(ctx, `EXPLAIN `+keepUncachedQuery, args...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				for rows.Next() {
					var line string
					if err := rows.Scan(&line); err != nil {
						t.Fatal(err)
					}
					plan = append(plan, line)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
			} else {
				rows, err := db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+keepUncachedQuery, args...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				for rows.Next() {
					var id, parent, notused int
					var detail string
					if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
						t.Fatal(err)
					}
					plan = append(plan, detail)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
			}
			joined := strings.Join(plan, "\n")
			t.Logf("plan:\n%s", joined)
			// The named index is used and the send time is a condition.
			byTime := strings.Contains(joined, "sent_at>?") || strings.Contains(joined, "sent_at >=")
			if !strings.Contains(joined, "debrid_claims_account_sent") || !byTime {
				t.Fatalf("plan %q, want a search of debrid_claims_account_sent by account and send time", joined)
			}
			var got int
			if err := db.QueryRowContext(ctx, keepUncachedQuery, args...).Scan(&got); err != nil || got != 12 {
				t.Fatalf("count %d, %v; want 12", got, err)
			}
		})
	}
}

// keepReservers are the reservations Keep's allowance takes: Real-Debrid
// with a cached hint (a minute window), TorBox cached (a minute window),
// TorBox download (a minute and an hour window) and Offcloud (a minute
// window).
var keepReservers = []struct {
	name, kind       string
	hinted, download bool
}{
	{"realdebrid-hinted", config.DebridRealDebrid, true, false},
	{"torbox-cached", config.DebridTorBox, false, false},
	{"torbox-download", config.DebridTorBox, false, true},
	{"offcloud", config.DebridOffcloud, false, true},
}

// keepRow reports whether the account has a Keep state row (database) or
// entry (memory).
func keepRow(t *testing.T, s *Service, e *entry) bool {
	t.Helper()
	if s.db == nil {
		s.keepMemory.mu.Lock()
		defer s.keepMemory.mu.Unlock()
		_, ok := s.keepMemory.accounts[e.accountFP()]
		return ok
	}
	var n int
	if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM debrid_keep_admission WHERE account=?`, e.accountFP()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// A refund gives back exactly the reservation it names, from every window
// that holds it, once. A refund of nothing (no reservation, one already
// given back, one that left the window) writes nothing: a row that is gone
// (pruned) is not made again.
func TestKeepAllowanceRefund(t *testing.T) {
	for _, r := range keepReservers {
		t.Run(r.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := newLifecycle(t, r.kind, "ready")
			s := f.service(db, nil)
			e := s.active()[0]
			pace, _ := keepPaceFor(r.kind, r.hinted)
			now := f.clock.now()
			at, _, err := s.reserveKeepAdd(t.Context(), e, pace, r.download, now)
			if err != nil || at.IsZero() {
				t.Fatalf("reserve: %v at %v", err, at)
			}
			st, _ := s.readKeepState(t.Context(), e)
			windows := len(st.Sends) + len(st.Uncached)
			if want := map[bool]int{false: 1, true: 2}[r.download && pace.uncachedShare > 0]; windows != want {
				t.Fatalf("reserved in %d windows, want %d", windows, want)
			}
			if err := s.refundKeepAdd(t.Context(), e, at); err != nil {
				t.Fatal(err)
			}
			if st, _ = s.readKeepState(t.Context(), e); len(st.Sends)+len(st.Uncached) != 0 {
				t.Fatalf("after the refund: %+v", st)
			}
			// The row goes (pruned); refunds of nothing must not make it again.
			if _, err := db.ExecContext(t.Context(), `DELETE FROM debrid_keep_admission`); err != nil {
				t.Fatal(err)
			}
			for name, at := range map[string]time.Time{"once more": at, "absent": now.Add(time.Second), "none": {}} {
				if err := s.refundKeepAdd(t.Context(), e, at); err != nil || keepRow(t, s, e) {
					t.Fatalf("refund of %s: %v, row made again %t", name, err, keepRow(t, s, e))
				}
			}
			// One that left its window: nothing to give back, nothing written.
			if at, _, err = s.reserveKeepAdd(t.Context(), e, pace, r.download, now); err != nil {
				t.Fatal(err)
			}
			if err := s.updateKeepState(t.Context(), e, func(st *keepAdmissionState) bool {
				st.Sends, st.Uncached = nil, nil
				return true
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(t.Context(), `DELETE FROM debrid_keep_admission`); err != nil {
				t.Fatal(err)
			}
			if err := s.refundKeepAdd(t.Context(), e, at); err != nil || keepRow(t, s, e) {
				t.Fatalf("refund of an expired reservation: %v, row made again %t", err, keepRow(t, s, e))
			}
		})
	}
}

// A Keep add whose context is already cancelled reserves nothing: no
// allowance is taken and given back, nothing is written and nothing sent.
// One cancelled after its reservation and stopped before any add request
// still gives the allowance back (the refund does not use the request's
// context).
func TestKeepCancelledBeforeReserve(t *testing.T) {
	for _, r := range keepReservers {
		for _, side := range []string{"memory", "database"} {
			if r.download && r.kind == config.DebridTorBox && side == "memory" {
				continue // no uncached TorBox add without a database
			}
			t.Run(r.name+"/"+side, func(t *testing.T) {
				f := newLifecycle(t, r.kind, "ready")
				var db *sql.DB
				if side == "database" {
					db = store.OpenTest(t)
				}
				s := keepAll(f.service(db, nil))
				e := s.active()[0]
				req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: r.download, Hinted: r.hinted})
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if _, err := s.AcquireForKeep(ctx, e.config().ID, req); !errors.Is(err, context.Canceled) || f.adds.Load() != 0 || keepRow(t, s, e) {
					t.Fatalf("already cancelled: %v, sent %d, Keep state written %t", err, f.adds.Load(), keepRow(t, s, e))
				}
				ctx, cancel = context.WithCancel(t.Context())
				req.Recheck = func(context.Context) error {
					cancel()
					s.keepAdds.set(false, keepClass(r.kind))
					return nil
				}
				_, err := s.AcquireForKeep(ctx, e.config().ID, req)
				st, _ := s.readKeepState(t.Context(), e)
				if !errors.Is(err, ErrKeepAddsOff) || f.adds.Load() != 0 || len(st.Sends)+len(st.Uncached) != 0 {
					t.Fatalf("cancelled after the reservation: %v, sent %d, allowance kept %d", err, f.adds.Load(), len(st.Sends)+len(st.Uncached))
				}
			})
		}
	}
}

// A vetoed Keep add whose refund fails reports all three: the veto, its
// cause, and the refund's failure. Nothing is sent.
func TestKeepVetoRefundFailure(t *testing.T) {
	cause := errors.New("the job no longer wants it")
	for _, r := range keepReservers {
		for _, purpose := range []string{KeepPurposeNew, KeepPurposeRestore} {
			t.Run(r.name+"/"+purpose, func(t *testing.T) {
				db := store.OpenTest(t)
				f := newLifecycle(t, r.kind, "ready")
				s := keepAll(f.service(db, nil))
				e := s.active()[0]
				_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: purpose, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: r.download, Hinted: r.hinted,
					Recheck: func(ctx context.Context) error {
						// The refund that follows cannot reach Keep's state.
						if _, err := db.ExecContext(ctx, `DROP TABLE debrid_keep_admission`); err != nil {
							t.Fatal(err)
						}
						return cause
					}}))
				if !errors.Is(err, ErrKeepVetoed) || !errors.Is(err, cause) || !strings.Contains(fmt.Sprint(err), "Keep admission") || f.adds.Load() != 0 {
					t.Fatalf("vetoed add with a failed refund: %v, sent %d (want the veto, its cause and the refund's failure)", err, f.adds.Load())
				}
			})
		}
	}
}

// What Keep sent on an account is written by the database's clock: a server whose own clock is
// an hour ahead finds the hour as full as the one that filled it, and says by its own clock when
// it has room.
func TestKeepHourGoesByTheDatabase(t *testing.T) {
	db := store.OpenTest(t)
	f := newLifecycle(t, config.DebridTorBox, "ready")
	s := f.service(db, nil)
	s.clocked = false
	e := s.active()[0]
	pace, _ := keepPaceFor(config.DebridTorBox, false)
	for range keepTorBoxUncachedShare {
		if _, _, err := s.reserveKeepAdd(t.Context(), e, pace, true, f.clock.now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, off := range []time.Duration{0, 61 * time.Minute, -122 * time.Minute} {
		f.clock.add(off)
		now := f.clock.now()
		_, _, err := s.reserveKeepAdd(t.Context(), e, pace, true, now)
		in := s.KeepAddIn(t.Context(), e.config().ID, KeepNeed{Download: true})
		if at := core.SourceRetryAt(err); at.Sub(now) > time.Hour || at.Sub(now) < 58*time.Minute || in > time.Hour || in < 58*time.Minute {
			t.Errorf("off by %s: room at %s, in %s", off, at.Sub(now), in)
		}
	}
}

// One download of the hour is left by what nobody waits for: a person's add has it.
func TestKeepHourLeavesOneForAPerson(t *testing.T) {
	for _, played := range []int{0, 20, 30} {
		db := store.OpenTest(t)
		f := newLifecycle(t, config.DebridTorBox, "ready")
		s := f.service(db, nil)
		e, now := s.active()[0], f.clock.now()
		for i := range played {
			if _, err := db.ExecContext(t.Context(), claimInsert, fmt.Sprintf("p-%d", i), "account", "torbox", e.accountFP(), keepHash(i), "", "", "play", "acquire", "download", 0, "acked", now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		pace, _ := keepPaceFor(config.DebridTorBox, false)
		sent := 0
		for ; sent < 60; sent++ {
			if _, _, err := s.reserveKeepAdd(t.Context(), e, pace.unattended(), true, now); err != nil {
				break
			}
		}
		if want := max(45-played, 30) - 1; sent != want {
			t.Errorf("%d played: %d were sent, want %d", played, sent, want)
		}
		lists, person := s.KeepAddIn(t.Context(), e.config().ID, KeepNeed{Download: true, Unattended: true}), s.KeepAddIn(t.Context(), e.config().ID, KeepNeed{Download: true})
		if lists == 0 || person != 0 {
			t.Errorf("%d played: a list's in %s, a person's in %s", played, lists, person)
		}
		if _, _, err := s.reserveKeepAdd(t.Context(), e, pace, true, now); err != nil {
			t.Errorf("%d played: %v", played, err)
		}
	}
}

// The adds count in their order, whatever order an older server left them in.
func TestKeepHourIsInOrder(t *testing.T) {
	now := time.UnixMilli(1_900_000_000_000)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	got := keepWindow([]time.Time{ago(5), ago(59), ago(61), ago(20), now.Add(2 * time.Hour)}, now, time.Hour)
	if want := []time.Time{ago(59), ago(20), ago(5)}; !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("%v, want %v", got, want)
	}
}

// What nobody waits for is refused the last download of the hour by the add itself, and a
// person's add has it.
func TestKeepAddLeavesTheLastDownload(t *testing.T) {
	db := store.OpenTest(t)
	f := newLifecycle(t, config.DebridTorBox, "ready")
	s := keepAll(f.service(db, nil))
	setRemoval(s, true)
	f.state.Store("downloading")
	e, now := s.active()[0], f.clock.now()
	pace, _ := keepPaceFor(config.DebridTorBox, false)
	for range keepTorBoxUncachedShare - 1 {
		if _, _, err := s.reserveKeepAdd(t.Context(), e, pace, true, now); err != nil {
			t.Fatal(err)
		}
	}
	f.clock.add(2 * time.Minute)
	for i, list := range []bool{true, false} {
		hash := fmt.Sprintf("%040x", i+1)
		f.hash.Store(hash)
		r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: hash, Name: "Film"}, Download: true, Unattended: list}))
		if r.Sent == list || list && !KeepNeedsDownload(err) {
			t.Errorf("of a list %t: %+v, %v", list, r, err)
		}
	}
}

// An account that took nothing, for a reason that nothing else knows, is not asked again for a
// minute, and longer each time, up to ten. An add that left and an edit of the accounts end that.
// A word about one release says nothing of the account, and one about downloads nothing of
// what it holds cached.
func TestKeepAccountThatTurnedOneAway(t *testing.T) {
	f := newLifecycle(t, config.DebridTorBox, "ready")
	s := keepAll(f.service(store.OpenTest(t), nil))
	turn := func(err error) {
		s.noteTurned(t.Context(), "account", KeepAdd{}, KeepReceipt{Outcome: KeepUnsent}, err)
	}
	in := func(download bool) time.Duration {
		return s.KeepAddIn(t.Context(), "account", KeepNeed{Download: download}).Round(time.Second)
	}
	for _, err := range []error{core.ErrWaitingForSlot, errors.New("nobody knows this one"), ErrListIncomplete} {
		for _, want := range []time.Duration{1, 2, 4, 8, 10, 10} {
			if turn(err); in(false) != want*time.Minute {
				t.Errorf("%v: in %s, want %d minutes", err, in(false), want)
			}
			f.clock.add(want * time.Minute)
			if in(false) != 0 {
				t.Errorf("%v: %s are left", err, in(false))
			}
		}
		s.noteTurned(t.Context(), "account", KeepAdd{}, KeepReceipt{Sent: true}, nil)
		if turn(err); in(false) != time.Minute {
			t.Errorf("%v: after one that left in %s", err, in(false))
		}
		if s.UpdateConfig(s.Config()); in(false) != 0 {
			t.Errorf("%v: after an edit in %s", err, in(false))
		}
	}
	if turn(core.ErrNotCached); in(false) != 0 {
		t.Errorf("after a no to one release in %s", in(false))
	}
	if turn(keepDownloadUntil(config.DebridTorBox, f.clock.now())); in(false) != 0 || in(true) != time.Minute {
		t.Errorf("after a download that had no place in %s, a download in %s", in(false), in(true))
	}
}

// Where Keep's requests are among the others of the background, a title waits for the next one
// that may leave. Real-Debrid has a window for them, and what others use up there changes nothing.
func TestKeepAddInWithTheBackgroundUsedUp(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want time.Duration
	}{
		{config.DebridRealDebrid, 0},
		{config.DebridEasyDebrid, 50 * time.Second},
	} {
		now := time.UnixMilli(1_900_000_000_000)
		s := NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "account", Kind: tc.kind, Enabled: true, APIKey: "test-key-123"}}}, Options{DB: store.OpenTest(t), Now: func() time.Time { return now }})
		t.Cleanup(s.Close)
		api := s.active()[0].api
		for api.windowAt(now, false, true, nil).IsZero() {
		}
		now = now.Add(10 * time.Second)
		if in := s.KeepAddIn(t.Context(), "account", KeepNeed{}); in != tc.want {
			t.Errorf("%s: in %s, want %s", tc.kind, in, tc.want)
		}
		if left := len(api.other); left == 0 || api.windowAt(now, false, true, nil).IsZero() {
			t.Errorf("%s: asking changed the window, %d in it", tc.kind, left)
		}
	}
}

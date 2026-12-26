package debrid

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// trialRow is what the one claim of a trial says of its removal.
func trialRow(t *testing.T, db *sql.DB) string {
	t.Helper()
	var outcome, state string
	var due int64
	if err := db.QueryRow(`SELECT outcome, remove_state, cleanup_due FROM debrid_claims`).Scan(&outcome, &state, &due); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s %s due %t", outcome, state, due > 0)
}

// trialWaits has no trial wait: at the nth wait then[n] runs, if there is one, and
// after three the time is over.
func trialWaits(t *testing.T, then map[int]func()) {
	t.Helper()
	old := trialWait
	t.Cleanup(func() { trialWait = old })
	var n atomic.Int32
	trialWait = func(ctx context.Context, _ time.Duration) error {
		i := int(n.Add(1))
		if f := then[i]; f != nil {
			f()
		}
		if i > 3 {
			return context.DeadlineExceeded
		}
		return ctx.Err()
	}
}

func unprotected(context.Context, KeepRemoval) (bool, error) { return false, nil }

// Once a trial that is provably Keep's own was sent, only its end counts: ready,
// or removed again. A Play on the account, a window that is used up or an answer
// that says nothing holds the polls and the delete up, and ends neither. The item
// goes only while it is seen to be the add's own still.
func TestKeepTrialIsSeenThrough(t *testing.T) {
	inFlight := func(p *accountPacer, n int) {
		p.mu.Lock()
		p.foreground += n
		p.mu.Unlock()
	}
	answers := func(body string) func(*lifecycleAccount, *accountPacer) {
		return func(f *lifecycleAccount, _ *accountPacer) {
			f.magnets.Store("item", lookupAnswer{200, `{"status":"success","data":{"magnets":[{"id":77,"hash":"` + testHash + `","statusCode":1` + body + `}]}}`})
		}
	}
	play := func(_ *lifecycleAccount, p *accountPacer) { inFlight(p, 1) }
	played := func(_ *lifecycleAccount, p *accountPacer) { inFlight(p, -1) }
	full := func(f *lifecycleAccount, p *accountPacer) {
		p.mu.Lock()
		p.keepReads = append(slices.Repeat([]time.Time{f.clock.now().Add(-55 * time.Second)}, keepADReadsPerMinute), p.keepReads...)
		p.mu.Unlock()
	}
	later := func(f *lifecycleAccount, _ *accountPacer) { f.clock.add(6 * time.Second) }
	broken := func(f *lifecycleAccount, _ *accountPacer) { f.magnets.Store("item", lookupAnswer{502, `down`}) }
	back := func(f *lifecycleAccount, _ *accountPacer) { f.magnets.Delete("item") }
	const removed, kept, due = "not-cached removed due false", "not-cached kept due false", "not-cached due due true"
	for _, tc := range []struct {
		name   string
		polls  int
		at     int                                    // it begins with the answer to this read of the item, 0 to the upload
		begins func(*lifecycleAccount, *accountPacer) // and
		ends   func(*lifecycleAccount, *accountPacer) // at the second wait, nil: never
		ready  bool                                   // the item is from then on
		row    string
	}{
		{"nothing", 1, 1, nil, nil, false, removed},
		{"a Play at the second poll", 3, 1, play, played, false, removed},
		{"a Play at the delete", 1, 1, play, played, false, removed},
		{"the window used up after the upload", 3, 0, full, later, false, removed},
		{"the window used up at the delete", 1, 1, full, nil, false, removed},
		{"no answer from the second poll on", 3, 1, broken, back, false, removed},
		{"no answer at the look", 1, 2, broken, back, false, removed},
		{"no answer to a look", 1, 2, broken, nil, false, due},
		{"no answer to any", 1, 0, broken, nil, false, kept},
		{"ready at once", 3, 0, nil, nil, true, "ready  due false"},
		{"ready after no answer", 3, 0, broken, back, true, "ready  due false"},
		{"ready at the look", 1, 2, nil, nil, true, kept},
		{"uploaded again at the second poll", 3, 2, answers(`,"uploadDate":1700000100`), nil, false, kept},
		{"uploaded again at the look", 1, 2, answers(`,"uploadDate":1700000100`), nil, false, kept},
		{"without a date", 1, 1, answers(""), nil, false, kept},
		{"without a date at the look", 1, 2, answers(""), nil, false, kept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
			var pace *accountPacer
			reads := 0
			intercept(t, f, func(_ http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.URL.Path == "/v4/magnet/upload":
				case r.URL.Query().Get("id") == "77":
					reads++
				default:
					return false
				}
				if reads != tc.at {
					return false
				}
				if tc.begins != nil {
					tc.begins(f, pace)
				}
				if tc.ready {
					f.state.Store("ready")
				}
				return false
			})
			trialWaits(t, map[int]func(){2: func() {
				if tc.ends != nil {
					tc.ends(f, pace)
				}
			}})
			db := store.OpenTest(t)
			s := keepAll(f.service(db, nil))
			s.SetKeepProtected(unprotected)
			var log bytes.Buffer
			s.cleanups.Wait()
			s.log = slog.New(slog.NewTextHandler(&log, nil))
			e := s.active()[0]
			pace = e.api
			e.p.(*allDebrid).opts.ReadyPolls = tc.polls
			_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			s.cleanups.Wait()
			flushClaims(t, s.claims)
			if row := trialRow(t, db); row != tc.row || (f.removes.Load() == 1) != (row == removed) {
				t.Errorf("row %q, want %q, %d removed", row, tc.row, f.removes.Load())
			}
			if (err == nil) != strings.HasPrefix(tc.row, "ready") || tc.row == removed && !errors.Is(err, core.ErrNotCached) {
				t.Error(err)
			}
			named := strings.Contains(log.String(), "stays on the account") && strings.Contains(log.String(), "item=77")
			if want := tc.row == due || tc.row == kept && tc.name != "ready at the look"; named != want {
				t.Errorf("named in the log %t, want %t: %s", named, want, log.String())
			}
			if tc.row != due {
				return
			}
			// It is being removed for a clean-up while that can still be, and an earlier add then.
			var until int64
			if err := db.QueryRow(`SELECT cleanup_due FROM debrid_claims`).Scan(&until); err != nil {
				t.Fatal(err)
			}
			item := ObservedItem{Kind: ObservedTorrent, ID: "77", Hash: testHash}
			for _, after := range []time.Duration{0, time.Millisecond} {
				x := newCleanupIndex([]ObservedItem{item})
				if err := s.cleanupStored(t.Context(), []ObservedItem{item}, x, time.UnixMilli(until).Add(after), "another"); err != nil {
					t.Fatal(err)
				}
				if got := slices.Contains(x.use(item).Reasons, CleanupRemoving); got != (after == 0) || after > 0 && len(x.use(item).Reasons) > 0 {
					t.Errorf("%s after its time: %v", after, x.use(item).Reasons)
				}
			}
		})
	}
}

// rdSelects has f's torrent wait for its selection, and calls selected with it.
func rdSelects(t *testing.T, f *lifecycleAccount, selected func()) {
	t.Helper()
	var done atomic.Bool
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/torrents/selectFiles/77":
			done.Store(true)
			selected()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/torrents/info/77" && !done.Load():
			fmt.Fprintf(w, `{"id":"77","hash":"%s","status":"waiting_files_selection","files":[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":0}],"links":[]}`, f.cur())
		default:
			return false
		}
		return true
	})
}

// The same on Real-Debrid from the selection on.
func TestKeepTrialAfterSelection(t *testing.T) {
	const removed, kept, due = "not-cached removed due false", "not-cached kept due false", "not-cached due due true"
	for _, tc := range []struct {
		name  string
		held  string // from the selection on
		ends  bool   // at the second wait
		state string // of the item from its selection on
		row   string
	}{
		{"nothing", "", false, "", removed},
		{"nothing, cached", "", false, "ready", "ready  due false"},
		{"a Play", "play", true, "", removed},
		{"a Play, cached", "play", true, "ready", "ready  due false"},
		{"a Play that does not end", "play", false, "", due},
		{"no answer", "down", true, "", removed},
		{"no answer, cached", "down", true, "ready", "ready  due false"},
		{"never an answer", "down", false, "", due},
		{"never an answer, cached", "down", false, "ready", due},
		{"another torrent at the look", "other", false, "", kept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, config.DebridRealDebrid, "cleanup")
			var pace *accountPacer
			hold := func(on bool) {
				switch tc.held {
				case "play":
					pace.mu.Lock()
					pace.foreground = boolInt(on)
					pace.mu.Unlock()
				case "down":
					if f.magnets.Delete("/torrents/info/77"); on {
						f.magnets.Store("/torrents/info/77", lookupAnswer{502, "down"})
					}
				case "other":
					reads := 0
					f.onItem.Store(func(context.Context) {
						if reads++; reads == 2 {
							f.itemHash.Store(strings.Repeat("cd", 20))
						}
					})
				}
			}
			rdSelects(t, f, func() {
				if tc.state != "" {
					f.state.Store(tc.state)
				}
				hold(true)
			})
			trialWaits(t, map[int]func(){2: func() {
				if tc.ends {
					hold(false)
				}
			}})
			db := store.OpenTest(t)
			s := keepAll(f.service(db, nil))
			s.SetKeepProtected(unprotected)
			pace = s.active()[0].api
			var auth keepAuth
			r, err := s.AcquireForKeep(t.Context(), "account", auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			flushClaims(t, s.claims)
			ready := strings.HasPrefix(tc.row, "ready")
			if row := trialRow(t, db); row != tc.row || (f.removes.Load() == 1) != (row == removed) {
				t.Errorf("row %q, want %q, %d removed", row, tc.row, f.removes.Load())
			}
			if (r.Outcome == KeepReady) != ready || r.ItemID != "77" || tc.row == removed && !errors.Is(err, core.ErrNotCached) {
				t.Errorf("%+v: %v", r, err)
			}
		})
	}
}

// A delete that is refused for too many requests deleted nothing. It is asked for
// again like one that never left.
func TestKeepTrialDeleteRefused(t *testing.T) {
	for _, kind := range []string{config.DebridAllDebrid, config.DebridRealDebrid} {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprint(kind, " ", status), func(t *testing.T) {
				keepWaitForClaims(t)
				f := newLifecycle(t, kind, "cleanup")
				refused := 0
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					if endpointClass(apiRequest{method: r.Method, path: r.URL.Path}) != "delete" || refused > 0 {
						return false
					}
					refused++
					w.Header().Set("Retry-After", "2")
					w.WriteHeader(status)
					return true
				})
				trialWaits(t, map[int]func(){2: func() { f.clock.add(5 * time.Second) }})
				db := store.OpenTest(t)
				s := keepAll(f.service(db, nil))
				s.SetKeepProtected(unprotected)
				_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
				flushClaims(t, s.claims)
				if row := trialRow(t, db); row != "not-cached removed due false" || refused != 1 || f.removes.Load() != 1 || !errors.Is(err, core.ErrNotCached) {
					t.Errorf("row %q, %d refused, %d removed: %v", row, refused, f.removes.Load(), err)
				}
			})
		}
	}
}

// Where the time runs out all the same, or the process ends, the trial is on
// record as due, never as failed, and the next start looks at it as the first
// would have: it removes what is the add's own still, and nothing unseen.
func TestKeepTrialIsTakenUp(t *testing.T) {
	const removed, kept, due = "not-cached removed due false", "not-cached kept due false", "not-cached due due true"
	type at struct {
		f     *lifecycleAccount
		first *Service
	}
	block := func(a at) {
		p := a.first.active()[0].api
		p.mu.Lock()
		p.foreground++
		p.mu.Unlock()
	}
	const ad, rd = config.DebridAllDebrid, config.DebridRealDebrid
	for _, tc := range []struct {
		name   string
		kind   string
		read   int      // it ends at this read of the item, on Real-Debrid of those after the selection
		end    func(at) // nil: the process is gone
		wait   func(at) // at the first wait after that
		before func(at) // before the next start
		then   func(at) // at the next start's first wait
		row    string
	}{
		{"a Play that does not end", ad, 1, block, nil, nil, nil, removed},
		{"a Play that does not end", rd, 1, block, nil, nil, nil, removed},
		{"the process closes at the delete", ad, 1, block, func(a at) { a.first.endLife() }, nil, nil, removed},
		{"the process is gone", ad, 2, nil, nil, nil, nil, removed},
		{"the process is gone", rd, 1, nil, nil, nil, nil, removed},
		{"gone before an answer", ad, 1, nil, nil, nil, nil, kept},
		{"ready since", ad, 2, nil, nil, func(a at) { a.f.state.Store("ready") }, nil, kept},
		{"ready since", rd, 1, nil, nil, func(a at) { a.f.state.Store("ready") }, nil, kept},
		{"uploaded again since", ad, 2, nil, nil, func(a at) {
			a.f.magnets.Store("item", lookupAnswer{200, `{"status":"success","data":{"magnets":[{"id":77,"hash":"` + testHash + `","statusCode":1,"uploadDate":1700000100}]}}`})
		}, nil, kept},
		{"no answer at first", ad, 2, nil, nil, func(a at) { a.f.magnets.Store("item", lookupAnswer{502, "down"}) },
			func(a at) { a.f.magnets.Delete("item") }, removed},
		{"no answer at first", rd, 1, nil, nil, func(a at) { a.f.magnets.Store("/torrents/info/77", lookupAnswer{502, "down"}) },
			func(a at) { a.f.magnets.Delete("/torrents/info/77") }, removed},
		{"no answer", ad, 2, nil, nil, func(a at) { a.f.magnets.Store("item", lookupAnswer{502, "down"}) }, nil, due},
		{"no answer", rd, 1, nil, nil, func(a at) { a.f.magnets.Store("/torrents/info/77", lookupAnswer{502, "down"}) }, nil, due},
	} {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, tc.kind, "cleanup")
			selected := tc.kind != rd
			if !selected {
				rdSelects(t, f, func() { selected = true })
			}
			db := store.OpenTest(t)
			first := keepAll(f.service(db, nil))
			first.SetKeepProtected(unprotected)
			if p, ok := first.active()[0].p.(*allDebrid); ok {
				p.opts.ReadyPolls = 2
			}
			a := at{f, first}
			call := func(f func(at)) func() {
				return func() {
					if f != nil {
						f(a)
					}
				}
			}
			next := func() {
				t.Helper()
				flushClaims(t, first.claims)
				if row := trialRow(t, db); row != due {
					t.Errorf("row %q", row)
				}
				if f.removes.Load() != 0 {
					t.Error("removed already")
				}
				call(tc.before)()
				trialWaits(t, map[int]func(){1: call(tc.then)})
				f.clock.add(time.Second)
				s := f.service(db, nil)
				s.SetKeepProtected(unprotected)
				s.cleanups.Wait()
				flushClaims(t, s.claims)
				if row := trialRow(t, db); row != tc.row || (f.removes.Load() == 1) != (row == removed) {
					t.Errorf("row %q, want %q, %d removed", row, tc.row, f.removes.Load())
				}
			}
			trialWaits(t, map[int]func(){1: call(tc.wait)})
			reads := 0
			f.onItem.Store(func(context.Context) {
				if !selected {
					return
				}
				if reads++; reads != tc.read {
					return
				}
				if tc.end != nil {
					tc.end(a)
					return
				}
				next()
			})
			r, err := first.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			if tc.end != nil {
				if r.ItemID != "77" || r.Outcome != KeepPending {
					t.Errorf("%+v: %v", r, err)
				}
				next()
			}
		})
	}
}

// An item that was there before the add is never removed, whatever the answer to
// the add and the item's own say, neither at once nor by the next start. That it was
// is said by the list before the add, or by what Ether has met on the account.
func TestKeepTrialOfAnOlderItemStays(t *testing.T) {
	const other = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	for _, kind := range []string{config.DebridAllDebrid, config.DebridRealDebrid} {
		for _, by := range []string{"the list", "an earlier reading", ""} {
			t.Run(fmt.Sprintf("%s, there by %q", kind, by), func(t *testing.T) {
				there := by != ""
				keepWaitForClaims(t)
				trialWaits(t, nil)
				f := newLifecycle(t, kind, "cleanup")
				id := 77
				if by != "the list" {
					id = 70
				}
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.URL.Path == "/torrents":
						w.Header().Set("X-Total-Count", "1")
						fmt.Fprintf(w, `[{"id":"%d","hash":%q,"status":"downloaded"}]`, id, other)
					case r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") == "":
						fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":%d,"hash":%q,"statusCode":4}]}}`, id, other)
					default:
						return false
					}
					return true
				})
				db := store.OpenTest(t)
				s := keepAll(f.service(db, nil))
				s.SetKeepProtected(unprotected)
				if by == "an earlier reading" {
					s.active()[0].keepKnown().learn(ObservedItem{Kind: ObservedTorrent, ID: "77", Hash: other, State: ObservedFinished}, f.clock.now())
				}
				r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
				flushClaims(t, s.claims)
				next := f.service(db, nil)
				next.SetKeepProtected(unprotected)
				next.cleanups.Wait()
				if !r.Sent || r.ItemID != "77" || (f.removes.Load() == 0) != there || (r.Origin == originCreated) == there {
					t.Errorf("%d removed, %+v: %v", f.removes.Load(), r, err)
				}
			})
		}
	}
}

// A trial leaves only while Keep's window has room to see it through, and that
// stays its own: other readings of the account take none of it.
func TestKeepTrialNeedsRoom(t *testing.T) {
	const needs = 2 + 1 // two lists and the one poll of the fixture
	for _, free := range []int{needs + 3, needs, needs - 1} {
		t.Run(fmt.Sprint(free), func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
			s := keepAll(f.service(store.OpenTest(t), nil))
			s.SetKeepProtected(unprotected)
			p, at := s.active()[0].api, f.clock.now().Add(-20*time.Second)
			for range keepADReadsPerMinute - free {
				p.keepReads = append(p.keepReads, at)
			}
			others := 0
			f.onItem.Store(func(context.Context) {
				p.mu.Lock()
				defer p.mu.Unlock()
				for p.readAt(keepReadContext(t.Context()), p.clock(), true, nil).IsZero() {
					others++
				}
			})
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			room := free >= needs
			if r.Sent != room || (f.removes.Load() == 1) != room || !room && !core.SourceRetryAt(err).Equal(at.Add(time.Minute)) {
				t.Errorf("sent %t, %d removed: %v", r.Sent, f.removes.Load(), err)
			}
			if others != max(0, free-needs) || len(p.trialRoom) != 0 {
				t.Errorf("%d other requests, room held %v", others, p.trialRoom)
			}
		})
	}
}

// "Not cached" is what a reading says a moment after the files were chosen, or after
// AllDebrid's upload, and not the first look at an item that may still be on its way
// to ready. So a trial is not removed without one, however long the choice of the
// files took and also if nobody waits for the add any more. With no time left for it
// the item stays, and is followed.
func TestKeepTrialIsReadBeforeItGoes(t *testing.T) {
	const removed, kept = "not-cached removed due false", "not-cached kept due false"
	const ad, rd = config.DebridAllDebrid, config.DebridRealDebrid
	for _, tc := range []struct {
		name   string
		kind   string
		late   time.Duration // the files are chosen that long after the add
		cancel bool          // the caller stops waiting after the first poll, or in it
		down   bool          // no poll gets an answer
		says   string        // Real-Debrid's state until it is ready
		row    string        // of an item that is not cached
		cached string        // of one that is ready a moment later
	}{
		{"downloading at once", rd, 0, false, false, "downloading", removed, kept},
		{"chosen in time", rd, 0, false, false, "queued", removed, "ready  due false"},
		{"chosen after the time of the polls", rd, 20 * time.Second, false, false, "queued", removed, "ready  due false"},
		{"chosen late, and no answer to the polls", rd, 25 * time.Second, false, true, "queued", removed, kept},
		{"chosen as the time ends", rd, claimCleanupWindow, false, false, "queued", kept, kept},
		{"nobody waits", rd, 0, true, false, "queued", removed, kept},
		{"nobody waits", ad, 0, true, false, "", removed, kept},
	} {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s, cached %t", tc.kind, tc.name, cached), func(t *testing.T) {
				keepWaitForClaims(t)
				f := newLifecycle(t, tc.kind, "cleanup")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var mu sync.Mutex // the server can answer still when nobody waits for it any more
				chosen, moment, reads, waits := tc.kind == ad, false, 0, 0
				old := trialWait
				t.Cleanup(func() { trialWait = old })
				trialWait = func(ctx context.Context, d time.Duration) error {
					if ctx.Err() != nil {
						return ctx.Err() // no time passes
					}
					mu.Lock()
					defer mu.Unlock()
					if tc.kind == rd {
						f.clock.add(d)
					}
					if waits++; tc.down && waits == 3 { // the time of the polls is over
						return context.DeadlineExceeded
					}
					moment = !tc.down || waits > 3
					return nil
				}
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					mu.Lock()
					defer mu.Unlock()
					switch {
					case r.URL.Path == "/torrents/selectFiles/77":
						chosen = true
						f.clock.add(tc.late)
						w.WriteHeader(http.StatusNoContent)
						return true
					case r.Method != http.MethodGet || r.URL.Path != "/torrents/info/77" && r.URL.Query().Get("id") != "77":
						return false
					case !chosen:
						fmt.Fprintf(w, `{"id":"77","hash":"%s","status":"waiting_files_selection","files":[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":0}],"links":[]}`, f.cur())
						return true
					case tc.down && waits < 3:
						w.WriteHeader(http.StatusBadGateway)
						return true
					}
					if reads++; reads == 1 && tc.cancel && tc.kind == rd {
						cancel()
					}
					if cached && (moment || reads > 1 && tc.says != "downloading" && !tc.cancel && tc.late < claimCleanupWindow) { // the second poll comes a moment later, the look does not
						f.state.Store("ready")
						return false
					}
					if tc.kind == rd {
						fmt.Fprintf(w, `{"id":"77","hash":"%s","status":"%s","files":[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":1}],"links":[]}`, f.cur(), tc.says)
					}
					return tc.kind == rd
				})
				db := store.OpenTest(t)
				s := keepAll(f.service(db, nil))
				s.SetKeepProtected(unprotected)
				switch p := s.active()[0].p.(type) {
				case *realDebrid:
					p.opts.ReadyPolls = 2
				case *allDebrid:
					p.opts.ReadyPolls, p.opts.PollInterval = 2, time.Hour // it is between two polls until nobody waits
					go func() {
						for dated := 0; dated == 0 && ctx.Err() == nil; {
							_ = db.QueryRow(`SELECT COUNT(*) FROM debrid_claims WHERE evidence LIKE '%upload_date%'`).Scan(&dated)
						}
						cancel()
					}()
				}
				r, err := s.AcquireForKeep(ctx, "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
				s.cleanups.Wait()
				flushClaims(t, s.claims)
				want := tc.row
				if cached {
					want = tc.cached
				}
				if row := trialRow(t, db); row != want || (f.removes.Load() == 1) != (row == removed) {
					t.Errorf("row %q, want %q, %d removed; %+v: %v", row, want, f.removes.Load(), r, err)
				}
				if out := map[string]KeepOutcome{removed: KeepFailed, kept: KeepPending}[want]; r.ItemID != "77" || !tc.cancel && r.Outcome != cmp.Or(out, KeepReady) {
					t.Errorf("%+v: %v", r, err)
				}
			})
		}
	}
}

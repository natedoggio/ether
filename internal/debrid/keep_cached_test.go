package debrid

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An hour of TorBox's uncached adds is for what it has to download. What it holds cached
// takes no place in it, and leaves also while it is used up: then the account is asked what
// it holds, for all that the caller may add next at once.
func TestKeepUncachedHour(t *testing.T) {
	f := newLifecycle(t, config.DebridTorBox, "ready")
	s := keepAll(f.service(store.OpenTest(t), nil))
	setRemoval(s, true)
	e, start := s.active()[0], f.clock.now()
	hashOf := func(n int) string { return fmt.Sprintf("%040x", n+1) }
	add := func(n int, also ...string) (KeepReceipt, error) {
		f.hash.Store(hashOf(n))
		return s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: hashOf(n), Name: "Film"}, Download: true, Also: also}))
	}
	places := func(what string, uncached, sends int) {
		t.Helper()
		st, err := s.readKeepState(t.Context(), e)
		if err != nil || len(st.Uncached) != uncached || len(st.Sends) != sends {
			t.Fatalf("%s: %d in the hour and %d in the minute, %v; want %d and %d", what, len(st.Uncached), len(st.Sends), err, uncached, sends)
		}
	}
	for i := range 35 {
		if r, err := add(i); err != nil || r.Outcome != KeepReady {
			t.Fatalf("cached, add %d: %+v, %v", i+1, r, err)
		}
	}
	places("cached", 0, 35)
	f.clock.add(time.Minute)
	f.state.Store("downloading")
	for i := range 45 {
		if r, err := add(100 + i); r.Outcome != KeepPending {
			t.Fatalf("to download, add %d: %+v, %v", i+1, r, err)
		}
	}
	places("to download", 45, 45)

	full, adds := start.Add(time.Minute+time.Hour), f.adds.Load()
	waits := func(what string, n int, asks int32) {
		t.Helper()
		requests := f.requests.Load()
		r, err := add(n, hashOf(n), hashOf(300), "no hash")
		if r.Sent || r.Outcome != KeepUnsent || KeepPreSendOf(err) != KeepPreSendLater || !core.SourceRetryAt(err).Equal(full) || f.adds.Load() != adds {
			t.Errorf("%s: %+v, %v", what, r, err)
		}
		if got := f.requests.Load() - requests; got != asks {
			t.Errorf("%s: %d requests", what, got)
		}
	}
	// Without an add nothing is asked: what the account said last is the answer. A release that
	// it does not hold cached waits for the hour, and one that nobody knows of, too, if it may
	// have to be downloaded.
	from := func(what string, need KeepNeed, want time.Time) {
		t.Helper()
		requests := f.requests.Load()
		if got := addFrom(t, s, need); !got.Equal(want) || f.requests.Load() != requests {
			t.Errorf("%s: an add may leave from %s, want %s", what, got, want)
		}
	}
	from("a download", KeepNeed{Download: true}, full)
	from("one that may be", KeepNeed{MayDownload: true}, full)
	from("nobody knows", KeepNeed{}, time.Time{})
	waits("not cached", 200, 1)
	waits("not cached, again", 200, 0)
	waits("was in the same question", 300, 0)
	f.magnets.Store("/torrents/checkcached", lookupAnswer{502, "down"})
	waits("no answer", 201, 1)
	f.magnets.Delete("/torrents/checkcached")
	f.clock.add(time.Minute) // after the failure
	places("they wait", 45, 45)

	f.cached.Store(true)
	f.state.Store("ready")
	if r, err := add(202); err != nil || r.Outcome != KeepReady {
		t.Fatalf("held cached: %+v, %v", r, err)
	}
	places("held cached", 45, 1)
	adds = f.adds.Load() + 1
	f.magnets.Store("/torrents/createtorrent", lookupAnswer{400, `{"success":false,"error":"DOWNLOAD_NOT_CACHED","detail":"not cached"}`})
	if r, err := add(203); r.Sent || r.Outcome != KeepUnsent || KeepPreSendOf(err) != KeepPreSendLater || errors.Is(err, core.ErrNotCached) || !core.SourceRetryAt(err).Equal(full) || f.adds.Load() != adds {
		t.Errorf("held no more: %+v, %v", r, err)
	}
	f.magnets.Delete("/torrents/createtorrent")
	waits("known to be held no more", 203, 0)
	f.state.Store("downloading")
	if r, err := add(204); r.Outcome != KeepPending || f.removes.Load() != 0 {
		t.Errorf("not ready after all: %+v, %v, %d removed", r, err, f.removes.Load())
	}
	places("not ready after all", 46, 3)

	f.clock.add(full.Sub(f.clock.now()))
	from("an hour later", KeepNeed{Download: true}, time.Time{})
	f.state.Store("ready")
	if r, err := add(200); err != nil || r.Outcome != KeepReady {
		t.Errorf("an hour later: %+v, %v", r, err)
	}
}

// A minute that has no room for the requests of an add has none for any other either,
// cached or not: that is known without a question about the torrent.
func TestKeepAddInAFullMinute(t *testing.T) {
	for _, kind := range []string{config.DebridTorBox, config.DebridOffcloud} {
		f := newLifecycle(t, kind, "ready")
		s := keepAll(f.service(store.OpenTest(t), nil))
		setRemoval(s, true)
		e, full := s.active()[0], f.clock.now().Add(time.Minute)
		for i := range keepRequestsPerMinute - 1 {
			done, err := e.api.enterRead(keepReadContext(t.Context()), fmt.Sprint("/", i%5))
			if err != nil {
				t.Fatal(err)
			}
			done()
		}
		q := func(n int) KeepAdd {
			return KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}, Download: true}
		}
		for what, need := range map[string]KeepNeed{"a download": {Download: true}, "whatever it is": {}} {
			if at := addFrom(t, s, need); !at.Equal(full) {
				t.Errorf("%s: %s may leave from %s, want %s", kind, what, at, full)
			}
		}
		if at := s.KeepPauses(t.Context()); len(at) != 1 || !at[e.accountFP()].Equal(full) {
			t.Errorf("%s: pauses %v, want %s", kind, at, full)
		}
		f.hash.Store(keepHash(1))
		if r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(q(1))); r.Sent || !core.SourceRetryAt(err).Equal(full) {
			t.Fatalf("%s: %+v, %v", kind, r, err)
		}
		f.clock.add(time.Minute)
		if at := addFrom(t, s, KeepNeed{}); !at.IsZero() || len(s.KeepPauses(t.Context())) != 0 {
			t.Errorf("%s: a minute later: %s", kind, at)
		}
	}
}

// A torrent that is hinted as cached goes at the pace of cached adds on Real-Debrid, and
// takes no place among Play's. Not once an add there has found it uncached.
func TestKeepAddsByAHint(t *testing.T) {
	for _, by := range []string{"nobody", "its source", "an earlier search"} {
		t.Run(by, func(t *testing.T) {
			f := newLifecycle(t, config.DebridRealDebrid, "ready")
			s := keepAll(f.service(store.OpenTest(t), nil))
			setRemoval(s, true)
			e, hinted := s.active()[0], by != "nobody"
			for i := range 6 {
				hash := keepHash(i)
				f.hash.Store(hash)
				rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: hash, Name: "Film"}
				if by != "nobody" {
					rel.DebridCached = []string{config.DebridRealDebrid}
				}
				if by == "an earlier search" {
					s.ApplyHints(t.Context(), []core.Release{rel})
					rel.DebridCached = nil
				}
				if _, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: true})); err != nil {
					t.Fatal(err)
				}
				if f.clock.add(rdCachedAddSpacing); !hinted {
					f.clock.add(defaultRDAddSpacing)
				}
				if i > 0 {
					continue
				}
				// It has been tried there, and was not cached.
				s.setKnown(t.Context(), e.config().ID, hash, "", false)
				if rel.DebridCached = []string{config.DebridRealDebrid}; s.keepHinted(t.Context(), e, rel, true) {
					t.Error("hinted after a miss")
				}
			}
			keep, err := s.readKeepState(t.Context(), e)
			play, perr := e.api.readAddAdmission(t.Context())
			if err = errors.Join(err, perr); err != nil {
				t.Fatal(err)
			}
			if hinted && len(keep.Sends) != 6 || !hinted && len(keep.Sends) != 0 || hinted == (len(play.KeepAdmissions) > 0) || len(play.Admissions)+len(play.HintedAdmissions) != 0 {
				t.Errorf("in Keep's window %d, in Play's %+v", len(keep.Sends), play)
			}
		})
	}
}

// Keep's requests on Real-Debrid have a window of their own, which is not used up by what
// Play asks, and does not use up Play's. While one of Play's runs there is no request of
// Keep's.
func TestKeepRealDebridOwnReads(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &accountPacer{kind: config.DebridRealDebrid, now: func() time.Time { return now }}
	keep := core.WithKeptBackground(t.Context())
	play := core.WithDebridPlaybackDeadline(core.WithExplicitPlay(t.Context()), now)
	for i := range 100 {
		_, release, err := p.reserve(play, false)
		if err != nil {
			t.Fatalf("Play's request %d: %v", i+1, err)
		}
		if i == 0 {
			if _, _, err := p.reserve(keep, false); !errors.Is(err, core.ErrWaitingForSlot) || !core.SourceRetryAt(err).IsZero() {
				t.Errorf("beside one of Play's: %v", err)
			}
		}
		release()
	}
	took := 0
	for ; ; took++ {
		_, release, err := p.reserve(keep, false)
		if err != nil {
			if !core.SourceRetryAt(err).Equal(now.Add(time.Minute)) {
				t.Errorf("after %d: %v", took, err)
			}
			break
		}
		release()
	}
	if took != keepRDReadsPerMinute || len(p.other) != 100 {
		t.Errorf("%d of Keep's, and %d are Play's", took, len(p.other))
	}
	// All of it, with the adds of both, stays below what the service allows.
	if all := 120 + keepRDReadsPerMinute + 12 + 2*rdHintedAddsPerMinute; all > 240 {
		t.Errorf("%d in a minute", all)
	}
}

// Keep reads all of an account with tens of thousands of torrents, also page by page on a
// service that needs longer than one request may take. A Play that waits for the
// account's slot gets it after the page that is under way, and that is no failure of the
// account.
func TestKeepReadsALongList(t *testing.T) {
	const many = 24000
	for _, kind := range []string{config.DebridRealDebrid, config.DebridTorBox} {
		for _, plays := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/play %t", kind, plays), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					pages, played := 0, make(chan error, 1)
					var e *entry
					s, _ := obsServiceH(t, []string{kind}, func(_ string, r *http.Request) (int, string, http.Header) {
						q := r.URL.Query()
						limit, _ := strconv.Atoi(q.Get("limit"))
						offset, _ := strconv.Atoi(q.Get("offset"))
						if limit == 0 || r.URL.Path == tbQueuePath {
							return 200, "", nil
						}
						time.Sleep(3 * time.Second)
						if pages++; plays && pages == 3 {
							for e.sem.tryAcquire(0) { // the others are taken
							}
							go func() {
								err := e.acquire(core.WithExplicitPlay(t.Context()))
								if played <- err; err == nil {
									e.release()
								}
							}()
							synctest.Wait()
						}
						var rows []string
						for i := offset + 1; i <= min(offset+limit, many); i++ {
							if kind == config.DebridTorBox {
								rows = append(rows, tbWalkRow(i))
							} else {
								rows = append(rows, fmt.Sprintf(`{"id":"%d","hash":"%040x","status":"downloaded"}`, i, i))
							}
						}
						if kind == config.DebridTorBox {
							return 200, tbList(rows...), nil
						}
						return 200, "[" + strings.Join(rows, ",") + "]", http.Header{"X-Total-Count": {strconv.Itoa(many)}}
					})
					e = s.active()[0]
					o := s.ObserveKeepAccount(keepReadContext(t.Context()), e.config().ID, obsClock)
					if !plays {
						if o.Err != nil || len(o.Rows) != many || o.Coverage != CoverageComplete {
							t.Errorf("%d rows in %d pages: %v", len(o.Rows), pages, o.Err)
						}
						return
					}
					if err := <-played; err != nil || pages != 3 || !errors.Is(o.Err, core.ErrWaitingForSlot) || !o.held {
						t.Errorf("Play: %v; Keep read %d pages, held back %t: %v", err, pages, o.held, o.Err)
					}
				})
			})
		}
	}
}

// Whatever else keeps the account from taking an add is known before a search, and the add
// says the same: its wait after adds that it refused, a pause of its adds, and one of what
// Keep reads there.
func TestKeepAddInAPause(t *testing.T) {
	for what, pause := range map[string]func(*Service, *entry, time.Time) error{
		"after refused adds": func(s *Service, e *entry, until time.Time) error {
			return s.updateKeepState(t.Context(), e, func(st *keepAdmissionState) bool { st.Until = until; return true })
		},
		"adds are paused": func(_ *Service, e *entry, until time.Time) error { e.addsUntil = until; return nil },
		"readings are paused": func(s *Service, e *entry, until time.Time) error {
			if e.api.separateKeepReads() {
				e.api.pauseRead(keepReadContext(t.Context()), until.Sub(s.now()))
			} else {
				e.addsUntil = until // it has no such pause
			}
			return nil
		},
	} {
		for _, kind := range []string{config.DebridTorBox, config.DebridOffcloud, config.DebridRealDebrid} {
			for _, hinted := range []bool{false, true} {
				f := newLifecycle(t, kind, "ready")
				s := keepAll(f.service(store.OpenTest(t), nil))
				setRemoval(s, true)
				until := f.clock.now().Add(20 * time.Minute)
				if err := pause(s, s.active()[0], until); err != nil {
					t.Fatal(err)
				}
				q := KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(1), Name: "Film"}, Hinted: hinted, Download: true}
				f.hash.Store(keepHash(1))
				if at := addFrom(t, s, KeepNeed{Download: !hinted}); !at.Equal(until) {
					t.Errorf("%s, %s, hinted %v: may leave from %s", what, kind, hinted, at)
				}
				if r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(q)); r.Sent || err == nil {
					t.Errorf("%s, %s, hinted %v: %+v, %v", what, kind, hinted, r, err)
				}
			}
		}
	}
}

// What Real-Debrid took a moment ago without a hint holds up another such add. One that is
// hinted as cached has a pace of its own, so once that is the last that was sent, a title that
// nobody knows of may go.
func TestKeepAddInGoesByTheLastAdd(t *testing.T) {
	f := newLifecycle(t, config.DebridRealDebrid, "ready")
	s := keepAll(f.service(store.OpenTest(t), nil))
	setRemoval(s, true)
	for n, hinted := range []bool{false, true} {
		f.hash.Store(keepHash(n))
		q := KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}, Hinted: hinted, Download: true}
		if r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(q)); err != nil || !r.Sent {
			t.Fatal(r, err)
		}
		if hinted {
			f.clock.add(3 * time.Second) // the spacing of those
		}
		if at := addFrom(t, s, KeepNeed{MayDownload: true}); at.IsZero() != hinted {
			t.Errorf("the last was hinted %v: another may leave from %s", hinted, at)
		}
		if at := addFrom(t, s, KeepNeed{Download: true}); at.IsZero() && !hinted {
			t.Error("a download need not wait")
		}
	}
}

// A Play that waits at the account has the next add wait a moment, not for good.
func TestKeepAddInBesideAPlay(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridTorBox} {
		f := newLifecycle(t, kind, "ready")
		s := keepAll(f.service(store.OpenTest(t), nil))
		e := s.active()[0]
		e.api.mu.Lock()
		e.api.foreground++
		e.api.mu.Unlock()
		if at := addFrom(t, s, KeepNeed{}); !at.Equal(f.clock.now().Add(keepBusyWait)) {
			t.Errorf("%s: may leave from %s", kind, at)
		}
	}
}

// TorBox is asked what it holds cached only for the sake of its hour of downloads. That
// saves nothing once the adds of the minute are used up.
func TestTorBoxIsNotAskedInAFullMinute(t *testing.T) {
	for _, minute := range []bool{false, true} {
		f := newLifecycle(t, config.DebridTorBox, "ready")
		s := keepAll(f.service(store.OpenTest(t), nil))
		setRemoval(s, true)
		now := f.clock.now()
		if err := s.updateKeepState(t.Context(), s.active()[0], func(st *keepAdmissionState) bool {
			st.Uncached = slices.Repeat([]time.Time{now}, keepTorBoxUncachedShare)
			if minute {
				st.Sends = slices.Repeat([]time.Time{now}, keepTorBoxAddsPerMinute)
			}
			return true
		}); err != nil {
			t.Fatal(err)
		}
		f.hash.Store(keepHash(1))
		requests, want := f.requests.Load(), int32(1)
		if minute {
			want = 0
		}
		r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(1), Name: "Film"}, Download: true}))
		if n := int32(f.requests.Load() - requests); n != want || r.Sent || !errors.Is(err, errKeepPaced) {
			t.Errorf("the minute is full %v: %d requests; %+v, %v", minute, n, r, err)
		}
	}
}

// The last add decides what the next title is taken to be, also if it was turned away: after one
// that TorBox holds cached, the first that has to be downloaded while the hour is full has the
// titles behind it wait.
func TestKeepAddInAfterOneThatWasTurnedAway(t *testing.T) {
	f := newLifecycle(t, config.DebridTorBox, "ready")
	s := keepAll(f.service(store.OpenTest(t), nil))
	setRemoval(s, true)
	add := func(n int, hinted bool) (KeepReceipt, error) {
		hash := fmt.Sprintf("%040x", n+1)
		f.hash.Store(hash)
		return s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: hash, Name: "Film"}, Download: true, Hinted: hinted}))
	}
	f.state.Store("downloading")
	for i := range 45 {
		if r, _ := add(i, false); r.Outcome != KeepPending {
			t.Fatalf("download %d: %+v", i, r)
		}
	}
	f.clock.add(10 * time.Minute)
	f.state.Store("ready")
	f.cached.Store(true)
	if r, err := add(100, true); err != nil || !r.Sent {
		t.Fatalf("one held cached: %+v, %v", r, err)
	}
	if at := addFrom(t, s, KeepNeed{MayDownload: true}); !at.IsZero() {
		t.Errorf("after one held cached another may leave from %s", at)
	}
	f.cached.Store(false)
	if r, err := add(101, false); r.Sent || !KeepNeedsDownload(err) {
		t.Fatalf("a download in a full hour: %+v, %v", r, err)
	}
	if at := addFrom(t, s, KeepNeed{MayDownload: true}); at.IsZero() {
		t.Error("the account is taken for free in a full hour")
	}
}

// addFrom is from when the account takes such an add, zero for now.
func addFrom(t *testing.T, s *Service, need KeepNeed) time.Time {
	t.Helper()
	if d := s.KeepAddIn(t.Context(), "account", need); d > 0 {
		return s.now().Add(d)
	}
	return time.Time{}
}

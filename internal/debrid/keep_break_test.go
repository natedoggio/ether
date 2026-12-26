package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type noCount struct{ http.ResponseWriter }

func (w noCount) Write(b []byte) (int, error) {
	w.Header().Del("X-Total-Count")
	return w.ResponseWriter.Write(b)
}

// breaking is an account that takes adds, whose list and user answers other may
// give in its place.
func breaking(t *testing.T, kind string, rows []findRow, other func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool) (*listedAccount, *Service) {
	a := &listedAccount{lifecycleAccount: newLifecycle(t, kind, "ready"), rows: rows}
	intercept(t, a.lifecycleAccount, func(w http.ResponseWriter, r *http.Request) bool {
		return other != nil && other(a, w, r) || a.serve(w, r)
	})
	return a, keepAll(a.service(store.OpenTest(t), nil))
}

func addFilm(t *testing.T, s *Service) (KeepReceipt, error) {
	return s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
}

// A reading that breaks off, however often and whatever ends it, shows nothing.
// What was known before stays, with the newest page where an add needs it, and
// no add leaves for a torrent on that. The account is used if a reading ended
// before, where adds settle by themselves for the time that one counts.
func TestKeepBrokenReadingShowsNothing(t *testing.T) {
	const rd, tb = config.DebridRealDebrid, config.DebridTorBox
	changes := func(a *listedAccount) {
		id := 90000 + a.asked
		a.rows = append([]findRow{{strconv.Itoa(id), fmt.Sprintf("%040x", id), "finished"}}, a.rows...)
	}
	later := func(do func(*listedAccount, http.ResponseWriter) bool) func(*listedAccount, int, http.ResponseWriter) bool {
		return func(a *listedAccount, page int, w http.ResponseWriter) bool {
			return (page == 2 || a.kind == tb && page%2 == 0) && do(a, w)
		}
	}
	status := func(code int) func(*listedAccount, int, http.ResponseWriter) bool {
		return later(func(_ *listedAccount, w http.ResponseWriter) bool { w.WriteHeader(code); return code >= 400 })
	}
	body := func(kind, list string) func(*listedAccount, int, http.ResponseWriter) bool {
		return later(func(a *listedAccount, w http.ResponseWriter) bool {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(a.rows)))
			fmt.Fprint(w, wholeList(kind, list))
			return true
		})
	}
	for _, tc := range []struct {
		name, kind string
		rows       int
		noCount    bool
		page       func(*listedAccount, int, http.ResponseWriter) bool
	}{
		{"the list changes", rd, 6000, false, later(func(a *listedAccount, _ http.ResponseWriter) bool { changes(a); return false })},
		{"it changes before the last check", rd, 6000, false, func(a *listedAccount, page int, _ http.ResponseWriter) bool {
			if page == 3 {
				changes(a)
			}
			return false
		}},
		{"an old item is removed", rd, 6000, false, later(func(a *listedAccount, _ http.ResponseWriter) bool { a.rows = a.rows[:len(a.rows)-1]; return false })},
		{"no count", rd, 300, true, nil},
		{"no count, a full page", rd, 6000, true, nil},
		{"an error", rd, 6000, false, status(502)},
		{"a page in part", rd, 6000, false, status(206)},
		{"an empty page", rd, 6000, false, body(rd, "[]")},
		{"no list", rd, 6000, false, body(rd, "null")},
		{"a row twice", rd, 6000, false, later(func(a *listedAccount, _ http.ResponseWriter) bool { a.rows[5500].id = "1001"; return false })},
		{"the list changes", tb, 1238, false, later(func(a *listedAccount, _ http.ResponseWriter) bool { changes(a); return false })},
		{"an error", tb, 1238, false, status(502)},
		{"a page in part", tb, 1238, false, status(206)},
		{"an empty page", tb, 1238, false, body(tb, "[]")},
		{"no list", tb, 1238, false, body(tb, "null")},
	} {
		for _, before := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/read before %t", tc.kind, tc.name, before), func(t *testing.T) {
				rows := many(tc.rows)
				rows[0].hash, rows[tc.rows-1].hash = testHash, keepHash(5)
				var broken atomic.Bool
				a, s := breaking(t, tc.kind, rows, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
					return broken.Load() && tc.noCount && r.URL.Path == "/torrents" && a.serve(noCount{w}, r)
				})
				if before {
					readInventories(s, t.Context())
					a.readings()
					s.active()[0].keepKnown().missed(keepHash(7)) // asks for another reading
					a.clock.add(time.Hour)
				}
				broken.Store(true)
				a.broken = func(page int, w http.ResponseWriter) bool { return tc.page != nil && tc.page(a, page, w) }
				for reading := 1; reading <= 3; reading++ {
					inv := readInventories(s, t.Context())[0]
					if a.readings() != 1 || (inv.Err == nil) != before || inv.Left != (!before && reading == 3) {
						t.Errorf("reading %d: left out %t: %v", reading, inv.Left, inv.Err)
					}
					known := 0
					for _, r := range rows[:100] {
						known += len(inv.Items[r.hash])
					}
					if !before && len(inv.Items) != 0 || before && known != 100 {
						t.Errorf("reading %d: %d items, %d of the first 100", reading, len(inv.Items), known)
					}
					if reading < 3 {
						a.clock.add(10 * time.Minute)
					}
				}
				if tc.kind == tb && !before { // an add settles there by itself what the account has
					return
				}
				if r, err := addFilm(t, s); r.Sent || (r.Outcome == KeepReused) != before || a.adds.Load() != 0 {
					t.Errorf("sent %t, %v: %v", r.Sent, r.Outcome, err)
				}
			})
		}
	}
}

// A page that is refused, in part or at odds with its count ends the reading,
// and no page after it counts, as the newest one or at all. What was known
// stays as it was.
func TestKeepReadingCountsWholeOrNotAtAll(t *testing.T) {
	later := func(r *http.Request) bool { return r.URL.Query().Get("offset") != "" }
	for name, answer := range map[string]func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool{
		"the first page in part": func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return !later(r) && r.URL.Query().Get("limit") != "1" && relist(a, partly{w}, r, func(body string) string { return body })
		},
		"a page in part": func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return later(r) && relist(a, partly{w}, r, func(body string) string { return body })
		},
		"a page shorter than its count": func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return later(r) && relist(a, w, r, func(body string) string { return body[:strings.LastIndex(body, ",{")] + "]" })
		},
		"a page that is refused": func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			if later(r) {
				w.WriteHeader(http.StatusBadGateway)
			}
			return later(r)
		},
		"an id with another hash on the next page": func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return later(r) && relist(a, w, r, func(body string) string { return strings.Replace(body, `"id":"7000"`, `"id":"1003"`, 1) })
		},
	} {
		for _, before := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/read before %t", name, before), func(t *testing.T) {
				a, s, on := failing(t, config.DebridRealDebrid, many(6500), answer)
				if before {
					readInventories(s, t.Context())
					a.clock.add(keepReadingLife)
				}
				k := s.active()[0].keepKnown()
				last, page, changes := k.last, k.page.at, len(k.changes)
				on.Store(true)
				o := s.ObserveKeepAccounts(t.Context(), func(context.Context) (time.Time, error) { return a.clock.now(), nil })[0]
				k = s.active()[0].keepKnown() // the first reading names the user
				if o.Err == nil || k.last != last || !k.page.at.Equal(page) || len(k.changes) != changes || k.whole.failed != 1 {
					t.Errorf("another snapshot %t, the page of %v, %d changes, %d failures: %v", k.last != last, k.page.at, len(k.changes), k.whole.failed, o.Err)
				}
			})
		}
	}
}

type partly struct{ http.ResponseWriter }

func (w partly) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusPartialContent)
	return w.ResponseWriter.Write(b)
}

// Ether's own limit ends a reading. It replaces what it covers, and what was
// known beyond it stays, with what happened there since.
func TestKeepLimitKeepsWhatLiesBeyond(t *testing.T) {
	large := func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("offset") == "" {
			return false
		}
		return relist(a, w, r, func(body string) string {
			return strings.ReplaceAll(body, `"status"`, `"filename":"`+strings.Repeat("x", 18000)+`","status"`)
		})
	}
	hash := func(i int) string { return fmt.Sprintf("%040x", i) }
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprintf("read before %t", before), func(t *testing.T) {
			rows := many(6000)
			for i := range rows {
				rows[i].hash = hash(i + 1)
			}
			a, s, on := failing(t, config.DebridRealDebrid, rows, large)
			k := s.active()[0].keepKnown()
			if before {
				readInventories(s, t.Context())
				k = s.active()[0].keepKnown()
				a.clock.add(time.Minute)
				k.forget(ObservedTorrent, rows[5900].id, a.clock.now())
				k.learn(ObservedItem{ObservedTorrent, "1", hash(9001), ObservedFinished}, a.clock.now())
				a.with(func() { a.rows = slices.Delete(slices.Clone(a.rows), 50, 51) })
				a.clock.add(keepReadingLife)
			}
			on.Store(true)
			ctx := WithKeepReadings(t.Context(), func(context.Context) (time.Time, error) { return a.clock.now(), nil }, func(_ context.Context, o Observation) error {
				if o.At.Equal(a.clock.now()) && len(o.Rows) != 5000 {
					t.Errorf("%d items are written down as seen", len(o.Rows))
				}
				return nil
			})
			for reading := range 2 {
				inv := readInventories(s, ctx)[0]
				k = s.active()[0].keepKnown()
				if inv.Err != nil || k.whole.failed != 0 {
					t.Fatalf("%d failures: %v", k.whole.failed, inv.Err)
				}
				for i, there := range map[int]bool{1: true, 51: !before, 4999: true, 5500: before, 5901: false, 6000: before, 9001: before} {
					if (len(inv.Items[hash(i)]) == 1) != there {
						t.Errorf("reading %d, torrent %d: %d items, want %t", reading, i, len(inv.Items[hash(i)]), there)
					}
				}
				a.clock.add(keepReadingLife)
			}
		})
	}
}

// What is kept beyond Ether's own limit is bounded: as many rows as one reading
// may have, the newest of them.
func TestKeepBeyondTheLimitIsBounded(t *testing.T) {
	k, now := newKeepKnown(), time.UnixMilli(1_900_000_000_000)
	const page = 1000
	n := 0 // rows added so far; the newest is listed first
	for range 3 * keepListMaxRows / (page - 1) {
		n += page - 1
		o := Observation{At: now, AccountFP: "account"}
		for i := range page {
			o.Rows = append(o.Rows, ObservedItem{ObservedTorrent, strconv.Itoa(n - i + 1), fmt.Sprintf("%040x", n-i+1), ObservedFinished})
		}
		o.reach.ended = true
		o.reach.limits(ObservedTorrent)
		k.took(&debridLink{}, o, now, now)
		now = now.Add(keepReadingLife)
	}
	known := k.last.known
	if len(known) != page+keepListMaxRows {
		t.Fatalf("%d rows are known, want %d", len(known), page+keepListMaxRows)
	}
	for i, r := range known {
		if want := strconv.Itoa(n - i + 1); r.ID != want {
			t.Fatalf("row %d is %s, want %s", i, r.ID, want)
		}
	}
}

// A 204 that counts no torrents is the whole list of an empty account.
func TestKeepEmptyAccountIsRead(t *testing.T) {
	for _, tc := range []struct {
		name           string
		fails, another bool // before
	}{{"a new one", false, false}, {"after a failure", true, false}, {"of another user", false, true}, {"of another user, after a failure", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			var down, empty, other atomic.Bool
			a, s := breaking(t, config.DebridRealDebrid, many(50), func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.URL.Path == "/user" && other.Load():
					fmt.Fprint(w, `{"username":"another","type":"premium"}`)
				case r.URL.Path == "/torrents" && down.Load():
					w.WriteHeader(http.StatusBadGateway)
				case r.URL.Path == "/torrents" && empty.Load():
					w.Header().Set("X-Total-Count", "0")
					w.WriteHeader(http.StatusNoContent)
				default:
					return false
				}
				return true
			})
			if tc.another {
				readInventories(s, t.Context())
				a.clock.add(keepReadingLife)
			}
			if tc.fails {
				down.Store(true)
				if inv := readInventories(s, t.Context())[0]; inv.Err == nil {
					t.Fatal("no failure")
				}
				down.Store(false)
				a.clock.add(keepPauseMin)
			}
			other.Store(tc.another)
			empty.Store(true)
			inv, k := readInventories(s, t.Context())[0], s.active()[0].keepKnown()
			if inv.Err != nil || len(inv.Items) != 0 || k.last == nil || k.whole.failed != 0 || k.page.failed != 0 {
				t.Errorf("%d items, read %t, %d failures: %v", len(inv.Items), k.last != nil, k.whole.failed, inv.Err)
			}
		})
	}
}

// The memory of the user before ends when another one is met behind the key,
// also when nothing else is asked then.
func TestKeepAnotherUserEndsTheMemory(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			var other atomic.Bool
			var s *Service
			var a *listedAccount
			a, s = breaking(t, kind, []findRow{{"88", testHash, "finished"}}, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				body := obsAccounts[r.URL.Path]
				if body == "" || !other.Load() {
					return false
				}
				s.active()[0].api.pause(time.Minute) // the list is not asked for
				fmt.Fprint(w, strings.ReplaceAll(body, "owner", "another"))
				return true
			})
			first := readInventories(s, t.Context())[0]
			a.clock.add(keepReadingLife)
			other.Store(true)
			inv := readInventories(s, t.Context())[0]
			if first.Fingerprint == "" || inv.Err == nil || inv.Fingerprint == first.Fingerprint || len(inv.Items) != 0 || s.active()[0].keepKnown().last != nil {
				t.Errorf("the same user %t, %d items: %v", inv.Fingerprint == first.Fingerprint, len(inv.Items), inv.Err)
			}
		})
	}
}

// A page that contradicts itself shows nothing, to an add as to a reading.
func TestKeepPageThatContradictsItself(t *testing.T) {
	row := wholeRow(config.DebridRealDebrid)
	for name, tc := range map[string]struct {
		count, list string
		sent        bool
	}{
		"guard: nothing there":     {"0", "[]", true},
		"rows counted, none there": {"40", "[]", false},
		"more rows than counted":   {"1", "[" + row + "," + strings.Replace(row, `"1"`, `"2"`, 1) + "]", false},
		"a count of another kind":  {"x", "[]", false},
	} {
		for _, read := range []bool{false, true} { // the account was to be read before
			t.Run(fmt.Sprintf("%s/read before %t", name, read), func(t *testing.T) {
				a, s := breaking(t, config.DebridRealDebrid, nil, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path != "/torrents" {
						return false
					}
					w.Header().Set("X-Total-Count", tc.count)
					fmt.Fprint(w, tc.list)
					return true
				})
				for i := 0; read && i < 3; i++ {
					if inv := readInventories(s, t.Context())[0]; (inv.Err == nil) != tc.sent {
						t.Errorf("reading %d: %v", i, inv.Err)
					}
					a.clock.add(keepPauseMax)
				}
				if tc.count == "1" {
					a.hash.Store(testHash)
				}
				if r, err := addFilm(t, s); r.Sent != tc.sent {
					t.Errorf("sent %t, %v: %v", r.Sent, r.Outcome, err)
				}
			})
		}
	}
}

// A newest page that failed is the answer of all who need it until the next
// try, which comes later each time.
func TestKeepFailedPageIsShared(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridOffcloud} {
		t.Run(kind, func(t *testing.T) {
			a, s := breaking(t, kind, []findRow{{"6", keepHash(6), "finished"}}, nil)
			readInventories(s, t.Context())
			a.clock.add(keepPageLife)
			pages := 0
			a.with(func() {
				a.broken = func(_ int, w http.ResponseWriter) bool { pages++; w.WriteHeader(http.StatusBadGateway); return true }
			})
			for try, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
				var all sync.WaitGroup
				for range 5 {
					all.Go(func() {
						if inv := readInventories(s, t.Context())[0]; inv.Err == nil || inv.Due || inv.Left != (try >= 2) {
							t.Errorf("try %d: due %t, left out %t: %v", try, inv.Due, inv.Left, inv.Err)
						}
					})
				}
				all.Wait()
				if r, err := addFilm(t, s); r.Sent || err == nil {
					t.Errorf("sent %t: %v", r.Sent, err)
				}
				a.clock.add(wait - time.Second)
				readInventories(s, t.Context())
				a.with(func() {
					if pages != try+1 {
						t.Errorf("try %d: %d requests", try, pages)
					}
				})
				a.clock.add(time.Second)
			}
		})
	}
}

// What Ether itself holds back is no failure of the account, whatever became of
// its readings before: nobody leaves it out for that, and nothing waits.
func TestKeepBusySlotIsNoFailure(t *testing.T) {
	a, s := newListed(t, config.DebridRealDebrid, many(6000)...)
	readInventories(s, t.Context())
	a.with(func() { a.broken = refusePage(2) })
	a.clock.add(keepReadingLife)
	for range 3 {
		readInventories(s, t.Context())
		a.clock.add(10 * time.Minute)
	}
	e, taken := s.active()[0], 0
	for e.sem.tryAcquire(1) {
		taken++
	}
	for range 4 {
		if inv := readInventories(s, t.Context())[0]; !errors.Is(inv.Err, core.ErrWaitingForSlot) || inv.Left {
			t.Errorf("busy: left out %t: %v", inv.Left, inv.Err)
		}
	}
	for range taken {
		e.sem.release()
	}
	if inv := readInventories(s, t.Context())[0]; inv.Err != nil {
		t.Errorf("free again: %v", inv.Err)
	}
}

// What is read of an account that was removed meanwhile is nobody's, though its
// key comes back.
func TestKeepAnswerForARemovedAccount(t *testing.T) {
	for _, kind := range obsListingKinds {
		for name, ask := range map[string]func(*Service, *entry){
			"a reading": func(s *Service, e *entry) { s.keepInventory(readCtx(t, s), e, e.config(), true) },
			"an item":   func(s *Service, e *entry) { s.lookupKeepItem(t.Context(), e, ObservedTorrent, "88") },
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
				var once sync.Once
				remove := func() {
					once.Do(func() {
						cfg := s.Config()
						s.UpdateConfig(config.Debrid{})
						s.UpdateConfig(cfg)
					})
				}
				a.hold.Store(&remove)
				ask(s, s.active()[0])
				a.with(func() { a.rows = nil })
				a.readings()
				if inv := readInventories(s, t.Context())[0]; inv.Err != nil || len(inv.Items) != 0 || a.readings() != 1 {
					t.Errorf("%+v: %v", inv.Items, inv.Err)
				}
			})
		}
	}
}

func readCtx(t *testing.T, s *Service) context.Context {
	return WithKeepReadings(t.Context(), func(context.Context) (time.Time, error) { return s.now(), nil }, nil)
}

// A key that names another user than before names another account: nothing of
// the first one is left, no missing torrent either, though the list of the second
// is not read whole. That the reads of this key fail goes on, and an add that asked
// for a reading still waits for one.
func TestKeepAnotherUserBehindTheKey(t *testing.T) {
	var other atomic.Bool
	a, s := breaking(t, config.DebridRealDebrid, many(6000), func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
		if !other.Load() || r.URL.Path != "/user" {
			return false
		}
		a.with(func() { a.page = 0 })
		fmt.Fprint(w, `{"username":"another","type":"premium"}`)
		return true
	})
	first := readInventories(s, t.Context())[0]
	other.Store(true)
	a.with(func() {
		for i := range a.rows {
			a.rows[i].id, a.rows[i].hash = strconv.Itoa(50000+i), fmt.Sprintf("%040x", 50000+i)
		}
		a.broken = refusePage(2)
	})
	k := s.active()[0].keepKnown()
	k.missed(testHash)
	k.lastFor("an open add", a.clock.now())
	k.whole.failed, k.seek.failed = 5, 5
	a.clock.add(keepReadingLife)
	inv := readInventories(s, t.Context())[0]
	if inv.Err == nil || !inv.Left || inv.Fingerprint == first.Fingerprint || len(inv.Items) != 0 {
		t.Errorf("%d items, left out %t: %v", len(inv.Items), inv.Left, inv.Err)
	}
	if now := s.active()[0].keepKnown(); now == k {
		t.Error("the other user has what was known of the first")
	} else {
		k = now
	}
	if k.whole.failed != 6 || k.seek.failed != 0 || len(k.want) != 0 {
		t.Errorf("%d failures, %d searches, missing %v", k.whole.failed, k.seek.failed, k.want)
	}
	if k.lastFor("an open add", a.clock.now()) != nil {
		t.Error("an open add is answered with a reading of the first user")
	}
}

// Once the service names another user under the same key, nothing that was read or learned of
// the first one counts any more, whoever has it in hand and whoever asked, and it does not
// count again if the first one comes back. A view from before anybody was named ends too.
// What is read from then on is the other user's.
func TestKeepAnotherUserEndsWhatWasRead(t *testing.T) {
	for _, kind := range obsListingKinds {
		for name, ask := range map[string]func(*Service, *entry) error{
			"a reading": func(s *Service, e *entry) error { return s.observeKeepAccount(readCtx(t, s), e, e.config(), nil).Err },
			"a reading whose list fails": func(s *Service, e *entry) error {
				s.observeKeepAccount(readCtx(t, s), e, e.config(), nil)
				return nil
			},
			"before a removal": func(s *Service, e *entry) error { _, err := keepAccountNow(t.Context(), e); return err },
		} {
			user := "owner"
			a, s := breaking(t, kind, []findRow{{"88", testHash, "finished"}}, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				if obsAccounts[r.URL.Path] == "" {
					return false
				}
				fmt.Fprint(w, strings.ReplaceAll(obsAccounts[r.URL.Path], "owner", user))
				return true
			})
			e := s.active()[0]
			clock := func(context.Context) (time.Time, error) { return s.now(), nil }
			unnamed := s.KeepInventories(t.Context())[0]
			s.LastKeepReading("account", "add") // it asks for the reading that follows
			first := s.ObserveKeepAccount(t.Context(), "account", clock)
			if first.Err != nil || unnamed.Fingerprint != "" || unnamed.Current() {
				t.Fatalf("%s, %s: %v, before the first name %q", kind, name, first.Err, unnamed.Fingerprint)
			}
			view, review := readInventories(s, t.Context())[0], s.keepReview(t.Context(), e, e.config(), clock)
			last, ok := s.LastKeepReading("account", "add")
			views := map[string]func() bool{"the reading": first.Current, "the view": view.Current, "the review": review.Current, "the last reading": last.Current}
			for of, current := range views {
				if !ok || !current() {
					t.Errorf("%s, %s: %s does not count for its own user", kind, name, of)
				}
			}
			k := e.keepKnown()
			k.places, k.noPlace, k.placeWait = 3, s.now().Add(time.Hour), time.Hour
			k.notePlan(5)

			for _, user = range []string{"another", "owner"} {
				if name == "a reading whose list fails" {
					a.with(func() { a.broken = refusePage(1) })
				}
				if err := ask(s, e); err != nil {
					t.Fatalf("%s, %s: %v", kind, name, err)
				}
				for of, current := range views {
					if current() {
						t.Errorf("%s, %s: %s of the first user counts with %s", kind, name, of, user)
					}
				}
				if _, err := first.Files(t.Context(), testHash, "88"); err == nil {
					t.Errorf("%s, %s: the files of the first user's item are read", kind, name)
				}
				if l := view.State(t.Context(), testHash, "88"); !errors.Is(l.Err, errKeepLookupAccount) {
					t.Errorf("%s, %s: the first user's item is looked up: %+v", kind, name, l)
				}
				if k := e.keepKnown(); k.places != 0 || !k.noPlace.IsZero() || k.placeWait != 0 || k.planned == 5 || (k.user() == first.AccountFP) != (user == "owner") {
					t.Errorf("%s, %s: learned of the first user: %d and %d places, none until %s", kind, name, k.places, k.planned, k.noPlace)
				}
				a.with(func() { a.broken = nil })
				a.clock.add(keepPauseMax)
				if now := s.ObserveKeepAccount(t.Context(), "account", clock); now.Err != nil || !now.Current() || !readInventories(s, t.Context())[0].Current() {
					t.Errorf("%s, %s: the reading of %s: %v", kind, name, user, now.Err)
				}
			}
		}
	}
}

// What is under way when another user is named ends as nobody's: an add that was sent, or a
// look at one item, writes nothing of the first user where the other's is known, and an add
// that was not sent yet stays.
func TestKeepUnderWayForAnotherUser(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		var during atomic.Pointer[func()]
		f := newLifecycle(t, kind, "ready")
		f.magnets.Store("/torrents/createtorrent", lookupAnswer{200, `{"success":true,"data":{"torrent_id":77,"active_limit":10}}`})
		intercept(t, f, func(_ http.ResponseWriter, r *http.Request) bool {
			if do := during.Swap(nil); do != nil {
				(*do)()
			}
			return false
		})
		s := keepAll(f.service(store.OpenTest(t), nil))
		e := s.active()[0]
		name := func(user string) func() {
			return func() {
				e.belongs(e.keepKnown(), user)
				e.keepKnown().notePlan(3)
			}
		}
		name("one")()
		clean := func(after string) {
			t.Helper()
			if k := e.keepKnown(); k.placesNamed() != 3 || len(k.items("")) != 0 || len(k.want) != 0 || k.sent != 0 {
				t.Errorf("%s, %s: %d places, items %+v", kind, after, k.placesNamed(), k.items(""))
			}
		}
		req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true})
		allow := req.Authorize
		req.Authorize = func(ctx context.Context, d KeepDispatch) error {
			do := name("two")
			during.Store(&do) // with the add's own request
			return allow(ctx, d)
		}
		if r, err := s.AcquireForKeep(t.Context(), "account", req); !r.Sent || f.adds.Load() != 1 {
			t.Errorf("%s: the add that was sent: %+v, %v", kind, r, err)
		}
		if e.keepKnown().user() != "two" {
			t.Fatalf("%s: the user was not named while the add ran", kind)
		}
		clean("after the add")

		do := name("three")
		during.Store(&do)
		if l := s.lookupKeepItem(t.Context(), e, ObservedTorrent, "77"); !errors.Is(l.Err, errKeepLookupAccount) {
			t.Errorf("%s: the look: %+v", kind, l)
		}
		clean("after the look")

		f.clock.add(time.Minute)
		f.hash.Store(keepHash(5))
		req.Release.InfoHash = keepHash(5)
		req.Authorize = func(ctx context.Context, d KeepDispatch) error { name("four")(); return allow(ctx, d) }
		if r, err := s.AcquireForKeep(t.Context(), "account", req); r.Sent || !errors.Is(err, errKeepClosed) || f.adds.Load() != 1 {
			t.Errorf("%s: the add that was not sent yet: %+v, %d adds, %v", kind, r, f.adds.Load(), err)
		}
		clean("after the add that was not sent")
	}
}

// A key that changes its user twice in a minute gets nothing twice: the downloads of the
// hour, the reads of the minute, the pause after a refused login and the reads that failed go
// by the key.
func TestKeepAnotherUserHasNoSecondAllowance(t *testing.T) {
	f := newLifecycle(t, config.DebridTorBox, "ready")
	s := keepAll(f.service(store.OpenTest(t), nil))
	e, n := s.active()[0], 0
	add := func() error {
		n++
		f.hash.Store(keepHash(n))
		_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: keepHash(n), Name: "Film"}, Download: true}))
		return err
	}
	e.belongs(e.keepKnown(), "one")
	f.state.Store("downloading") // what is cached takes no place in the hour
	for range keepTorBoxUncachedShare {
		if err := add(); errors.Is(err, errKeepPaced) || int(f.adds.Load()) != n {
			t.Fatalf("add %d: %v", n, err)
		}
		f.clock.add(10 * time.Second)
	}
	lookups := 0
	look := func() error { return s.lookupKeepItem(t.Context(), e, ObservedTorrent, "77").Err }
	for f.clock.add(time.Minute); look() == nil; lookups++ {
		if lookups > 200 {
			t.Fatal("the reads of a minute have no end")
		}
	}
	e.keepLogin = f.clock.now().Add(time.Hour)
	k := e.keepKnown()
	k.whole.fails(ErrListIncomplete, f.clock.now(), keepPauseMin, keepPauseMax)
	k.whole.fails(ErrListIncomplete, f.clock.now(), keepPauseMin, keepPauseMax)
	k.whole.fails(ErrListIncomplete, f.clock.now(), keepPauseMin, keepPauseMax)
	k.page.fails(ErrListIncomplete, f.clock.now(), keepPauseMin, keepPauseMax)
	for _, user := range []string{"two", "one"} {
		e.belongs(e.keepKnown(), user)
		now := e.keepKnown()
		if now == k || now.whole.failed != 3 || !now.whole.rests(f.clock.now()) || now.page.failed != 1 || !now.leftNow(e.p, f.clock.now()) {
			t.Errorf("%s: %d failed readings, %d of the page", user, now.whole.failed, now.page.failed)
		}
		if err := look(); !errors.Is(err, core.ErrWaitingForSlot) {
			t.Errorf("%s: another read in the minute: %v", user, err)
		}
		if err := add(); !errors.Is(err, ErrAuth) {
			t.Errorf("%s: an add after a refused login: %v", user, err)
		}
	}
	e.keepLogin = time.Time{}
	f.clock.add(time.Minute)
	if err := add(); !errors.Is(err, errKeepPaced) || int(f.adds.Load()) != keepTorBoxUncachedShare {
		t.Errorf("a download more in the hour: %d adds, %v", f.adds.Load(), err)
	}
}

// An account whose user cannot be read is no account to serve. It counts like
// its newest page: left out after the third failure, and back with the first
// good answer. A slot nobody gets is no failure.
func TestKeepAccountWithoutItsUser(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			var down atomic.Bool
			asked := 0
			a, s := breaking(t, kind, []findRow{{"88", testHash, "finished"}}, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				if obsAccounts[r.URL.Path] == "" || !down.Load() {
					return false
				}
				a.with(func() { asked++ })
				w.WriteHeader(http.StatusBadGateway)
				return true
			})
			down.Store(true)
			e, taken := s.active()[0], 0
			for e.sem.tryAcquire(1) {
				taken++
			}
			for range 4 {
				if inv := readInventories(s, t.Context())[0]; inv.Err == nil || inv.Left {
					t.Errorf("busy: left out %t: %v", inv.Left, inv.Err)
				}
			}
			for range taken {
				e.sem.release()
			}
			for try, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
				for range 3 {
					if inv := readInventories(s, t.Context())[0]; inv.Err == nil || inv.Left != (try == 2) {
						t.Errorf("try %d: left out %t: %v", try, inv.Left, inv.Err)
					}
				}
				if a.with(func() {}); asked != try+1 {
					t.Errorf("try %d: %d requests", try, asked)
				}
				a.clock.add(wait)
			}
			down.Store(false)
			if inv := readInventories(s, t.Context())[0]; inv.Err != nil || inv.Left || len(inv.Items[testHash]) != 1 {
				t.Errorf("a good answer: left out %t: %v", inv.Left, inv.Err)
			}
		})
	}
}

// An item known only from a reading that no longer counts is one to ask for: by
// its id, once, and no add leaves while it is there.
func TestKeepOldReadingIsAHint(t *testing.T) {
	for _, there := range []bool{true, false} {
		t.Run(fmt.Sprintf("still there %t", there), func(t *testing.T) {
			infos := 0
			a, s := breaking(t, config.DebridRealDebrid, many(6000), func(a *listedAccount, _ http.ResponseWriter, r *http.Request) bool {
				if strings.HasPrefix(r.URL.Path, "/torrents/info/") {
					a.with(func() { infos++ })
				}
				return false
			})
			readInventories(s, t.Context())
			a.with(func() {
				a.broken = refusePage(2)
				if !there {
					a.rows = a.rows[:len(a.rows)-1]
				}
			})
			a.clock.add(keepReadingLife + time.Minute)
			inv := readInventories(s, t.Context())[0]
			if inv.Err != nil || len(inv.Items[testHash]) != 1 || a.readings() != 2 {
				t.Fatalf("%+v: %v", inv.Items[testHash], inv.Err)
			}
			if !there {
				if state, err := stateNow(t, inv, testHash, inv.Items[testHash][0].ID); state != ObservedFailed || err != nil {
					t.Errorf("%v: %v", state, err)
				}
				return
			}
			if r, err := addFilm(t, s); r.Outcome != KeepReused || a.adds.Load() != 0 || infos != 1 {
				t.Errorf("%v, %d adds, %d reads of the item: %v", r.Outcome, a.adds.Load(), infos, err)
			}
		})
	}
}

// TorBox's queue that is no list says nothing of the entries: those of the last
// reading stay, and the account is used.
func TestKeepQueueThatIsNoList(t *testing.T) {
	var broken atomic.Bool
	a, s := breaking(t, config.DebridTorBox, []findRow{{"88", testHash, "finished"}}, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
		if !broken.Load() || r.URL.Path != tbQueuePath {
			return false
		}
		fmt.Fprint(w, `{"success":true,"data":null}`)
		return true
	})
	a.queue = []findRow{{"9", keepHash(9), ""}}
	readInventories(s, t.Context())
	s.active()[0].keepKnown().missed(keepHash(7)) // asks for another reading
	broken.Store(true)
	for i := range 4 {
		a.clock.add(time.Hour)
		inv := readInventories(s, t.Context())[0]
		if inv.Err != nil || inv.Left || len(inv.Items[keepHash(9)]) != 1 || len(inv.Items[testHash]) != 1 {
			t.Errorf("reading %d: left out %t, %+v: %v", i, inv.Left, inv.Items, inv.Err)
		}
	}
}

// The spent allowance of a step is reported as itself, also by the look at the
// item after its files could not be read.
func TestKeepSpentRequestsAreNoAnswer(t *testing.T) {
	a, s := newListed(t, config.DebridRealDebrid, findRow{"88", testHash, "finished"})
	inv := readInventories(s, t.Context())[0]
	a.with(func() { a.rows[0].state = "moving" })
	for n, want := range map[int64]error{0: ErrKeepRequestsSpent, 1: ErrKeepRequestsSpent, 2: ErrListIncomplete} {
		if _, err := inv.Files(WithKeepRequests(t.Context(), n), testHash, "88"); !errors.Is(err, want) {
			t.Errorf("%d requests: %v, want %v", n, err, want)
		}
	}
}

// A torrent on the newest page whose id cannot be read is there and nobody can
// ask for it. It is known as long as the page shows it, though the list never
// reads whole.
func TestKeepTorrentWithoutAnID(t *testing.T) {
	for _, whole := range []bool{true, false} {
		t.Run(fmt.Sprintf("the list reads whole %t", whole), func(t *testing.T) {
			var gone atomic.Bool
			a, s := breaking(t, config.DebridRealDebrid, many(6000), func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				if gone.Load() || r.URL.Path != "/torrents" || r.URL.Query().Get("offset") != "" {
					return false
				}
				a.with(func() { a.page++ })
				limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
				var rows []string
				for i := range limit {
					rows = append(rows, a.rows[i].listed(a.kind, i))
				}
				if limit > 1 {
					rows[1] = `{"id":7,"hash":"` + testHash + `","status":"downloaded"}`
				}
				w.Header().Set("X-Total-Count", "6000")
				fmt.Fprint(w, "["+strings.Join(rows, ",")+"]")
				return true
			})
			a.rows[len(a.rows)-1].hash = keepHash(5)
			if !whole {
				gone.Store(true)
				readInventories(s, t.Context())
				gone.Store(false)
				a.clock.add(keepReadingLife)
				a.broken = refusePage(2)
			}
			for i := range 3 {
				inv := readInventories(s, t.Context())[0]
				if inv.Err != nil || inv.Uncertain[testHash] != (i < 2) || len(inv.Items[testHash]) != 0 {
					t.Errorf("reading %d: uncertain %t, %+v: %v", i, inv.Uncertain[testHash], inv.Items[testHash], inv.Err)
				}
				gone.Store(i == 1)
				a.clock.add(keepPageLife)
			}
		})
	}
}

// A page that does not come within the time of a reading is one that failed. A
// caller that leaves before is not.
func TestKeepSlowPageIsAFailure(t *testing.T) {
	for cause, want := range map[error]int{errKeepReadSlow: 1, context.Canceled: 0} {
		t.Run(cause.Error(), func(t *testing.T) {
			a, s := newListed(t, config.DebridRealDebrid)
			ctx, cancel := context.WithCancelCause(t.Context())
			a.broken = func(int, http.ResponseWriter) bool { cancel(cause); return true }
			e := s.active()[0]
			if err := s.readKeepPage(ctx, e, e.keepKnown()); err == nil || e.keepKnown().page.failed != want {
				t.Errorf("%d failures, want %d: %v", e.keepKnown().page.failed, want, err)
			}
		})
	}
}

// failing makes the account's list answer as an answer to one request of it, as
// long as it says so.
func failing(t *testing.T, kind string, rows []findRow, answer func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool) (*listedAccount, *Service, *atomic.Bool) {
	on := &atomic.Bool{}
	a, s := breaking(t, kind, rows, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
		list := map[string]string{config.DebridRealDebrid: "/torrents", config.DebridOffcloud: "/cloud/history", config.DebridAllDebrid: "/v4.1/magnet/status"}[kind]
		return on.Load() && (r.URL.Path == list || kind == config.DebridTorBox && (r.URL.Path == tbListPath || r.URL.Path == tbQueuePath)) &&
			r.URL.Query().Get("id") == "" && answer(a, w, r)
	})
	return a, s, on
}

// relist is the account's own answer to r with its body changed.
func relist(a *listedAccount, w http.ResponseWriter, r *http.Request, change func(string) string) bool {
	rec := httptest.NewRecorder()
	a.serve(rec, r)
	for name, v := range rec.Header() {
		w.Header()[name] = v
	}
	w.Header().Del("Content-Length")
	_, _ = w.Write([]byte(change(rec.Body.String())))
	return true
}

// bigRows makes the rows too large for half a page.
func bigRows(body string) string {
	return strings.ReplaceAll(body, `"status"`, `"filename":"`+strings.Repeat("x", 7000)+`","status"`)
}

// Until the list of an account was read whole once, a part of it is no reason
// to add anything: whatever ended the reading, no add leaves for a torrent the
// account has, and nothing of the part is known. A reading that ended before,
// however old, says enough.
func TestKeepNoAddBeforeAWholeReading(t *testing.T) {
	page := func(r *http.Request) (offset string, limit int) {
		limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
		return r.URL.Query().Get("offset"), limit
	}
	refuse := func(w http.ResponseWriter) bool { w.WriteHeader(http.StatusBadGateway); return true }
	for _, tc := range []struct {
		name   string
		rows   int
		answer func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool
	}{
		{"the whole list fails", 1241, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			_, limit := page(r)
			return limit == rdListPage && refuse(w)
		}},
		{"its second page fails", 6000, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			offset, _ := page(r)
			return offset != "" && refuse(w)
		}},
		{"no count", 300, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool { return a.serve(noCount{w}, r) }},
		{"a count one too high", 1241, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			_, limit := page(r)
			return limit == rdListPage && relist(a, w, r, func(body string) string {
				w.Header().Set("X-Total-Count", "1242")
				return body
			})
		}},
		{"the list grows between two pages", 6000, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			offset, _ := page(r)
			return offset != "" && relist(a, w, r, func(body string) string {
				w.Header().Set("X-Total-Count", "6001")
				return body
			})
		}},
		{"half pages too large", 5000, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool { return relist(a, w, r, bigRows) }},
	} {
		for _, always := range []bool{false, true} {
			for _, before := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/always %t/read before %t", tc.name, always, before), func(t *testing.T) {
					a, s, on := failing(t, config.DebridRealDebrid, many(tc.rows), tc.answer)
					if before {
						readInventories(s, t.Context())
						a.clock.add(keepReadingLife + time.Hour)
					}
					on.Store(true)
					var waited, left int
					for i := range 60 {
						inv := readInventories(s, t.Context())[0]
						if !always {
							on.Store(false)
						}
						if inv.Err != nil && len(inv.Items) != 0 {
							t.Errorf("title %d: %d items are known", i, len(inv.Items))
						}
						if inv.Err != nil {
							waited++
						}
						if inv.Left {
							left++
						}
						a.hash.Store(a.rows[200+i].hash)
						film := keepFilm()
						film.InfoHash = a.rows[200+i].hash
						if inv.Err == nil && len(inv.Items[film.InfoHash]) == 0 {
							t.Errorf("title %d: not there, and no error", i)
						}
						if i%20 == 0 || inv.Err == nil && len(inv.Items[film.InfoHash]) == 0 {
							_, _ = s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film, Download: true}))
						}
						a.clock.add(10 * time.Second)
					}
					if n := a.adds.Load(); n != 0 {
						t.Errorf("%d torrents of the account were added again", n)
					}
					if (waited == 60) != (always && !before) || (waited == 0) != before || (left > 0) != (always && !before) {
						t.Errorf("%d of 60 titles waited, %d for no longer", waited, left)
					}
				})
			}
		}
	}
}

// A row of the list means the same to a reading and to an add. Real-Debrid's
// rows with blanks around the hash are items like any other. When no row has an
// id it can be asked for by, the page is no answer, and what was known stays.
func TestKeepRowIsReadOneWay(t *testing.T) {
	blank := func(body string) string { return strings.ReplaceAll(body, `"hash":"`, `"hash":" `) }
	number := func(body string) string {
		return strings.ReplaceAll(strings.ReplaceAll(body, `"id":"`, `"id":`), `","hash"`, `,"hash"`)
	}
	for _, before := range []bool{false, true} {
		for name, tc := range map[string]struct {
			change func(string) string
			serves bool
		}{"blanks": {blank, true}, "ids of another type": {number, false}} {
			t.Run(fmt.Sprintf("%s/read before %t", name, before), func(t *testing.T) {
				a, s, on := failing(t, config.DebridRealDebrid, many(300), func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
					return relist(a, w, r, tc.change)
				})
				if before {
					readInventories(s, t.Context())
					a.clock.add(keepReadingLife)
				}
				on.Store(true)
				inv := readInventories(s, t.Context())[0]
				if (inv.Err == nil) != tc.serves || (len(inv.Items) == 300) != (tc.serves || before) {
					t.Errorf("%d items: %v", len(inv.Items), inv.Err)
				}
				if r, err := addFilm(t, s); r.Sent {
					t.Errorf("%v: %v", r.Outcome, err)
				}
			})
		}
	}
}

// Nothing is kept of a page that is refused, whatever it is refused for: not
// as the newest page, not as an item, and not as something to ask for.
func TestKeepRefusedPageLeavesNothing(t *testing.T) {
	for name, answer := range map[string]func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool{
		"the account's key for an id": func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return relist(a, w, r, func(body string) string { return strings.Replace(body, `"1001"`, `"`+testKey+`"`, 1) })
		},
		"more rows than asked for, no count": func(a *listedAccount, w http.ResponseWriter, _ *http.Request) bool {
			var rows []string
			for i := range rdListPage + 1 {
				rows = append(rows, findRow{strconv.Itoa(1000 + i), fmt.Sprintf("%040x", i+1), "finished"}.listed(a.kind, i))
			}
			fmt.Fprint(w, "["+strings.Join(rows, ",")+"]")
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, s, on := failing(t, config.DebridRealDebrid, many(50), answer)
			on.Store(true)
			inv := readInventories(s, t.Context())[0]
			k := s.active()[0].keepKnown()
			if inv.Err == nil || len(inv.Items) != 0 || len(k.changes) != 0 || len(k.page.rows) != 0 || !k.page.at.IsZero() {
				t.Errorf("%d items, %d changes, %d rows on the page: %v", len(inv.Items), len(k.changes), len(k.page.rows), inv.Err)
			}
		})
	}
}

// A reading ended only if each of its pages was read and joined to the one
// before. Any other leaves the last one in place and is made again after a
// minute.
func TestKeepReadingEndsWithEveryJoin(t *testing.T) {
	unread := func(body string) string { return strings.Replace(body, `"id":"`, `"id":"","was":"`, 1) }
	for _, tc := range []struct {
		name, kind string
		rows       int
		answer     func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool
	}{
		{"the row between two pages", config.DebridRealDebrid, 6000, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return r.URL.Query().Get("offset") != "" && relist(a, w, r, unread)
		}},
		{"the last check of the first row", config.DebridRealDebrid, 6000, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return r.URL.Query().Get("limit") == "1" && relist(a, w, r, unread)
		}},
		{"half a page too large", config.DebridRealDebrid, 5000, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return relist(a, w, r, bigRows)
		}},
		{"one entry for the queue", config.DebridTorBox, 50, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != tbQueuePath {
				return false
			}
			fmt.Fprintf(w, `{"success":true,"data":{"id":8,"hash":%q,"name":"Film","type":"torrent"}}`, keepHash(8))
			return true
		}},
	} {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			a, s, on := failing(t, tc.kind, many(tc.rows), tc.answer)
			last := testHash // far down the list
			if tc.kind == config.DebridTorBox {
				a.queue, last = []findRow{{"8", keepHash(8), ""}, {"9", keepHash(9), ""}}, keepHash(9)
			}
			readInventories(s, t.Context())
			a.readings()
			s.active()[0].keepKnown().missed(keepHash(7)) // asks for another reading
			a.clock.add(time.Hour)
			on.Store(true)
			for i := range 2 {
				if inv := readInventories(s, t.Context())[0]; inv.Err != nil || len(inv.Items[last]) != 1 || a.readings() != 1 {
					t.Errorf("reading %d: %d items, %v: %v", i, len(inv.Items), inv.Items[last], inv.Err)
				}
				a.clock.add(keepPauseMin)
			}
		})
	}
}

// Where an add settles by itself what the account holds, a reading that fails
// stops nothing while the last one counts. After it the account is not known.
func TestKeepReadingFailsWhereAnAddSettles(t *testing.T) {
	for _, tc := range []struct{ kind, path string }{
		{config.DebridTorBox, tbQueuePath}, {config.DebridTorBox, tbListPath}, {config.DebridAllDebrid, "/v4.1/magnet/status"},
	} {
		t.Run(tc.kind+tc.path, func(t *testing.T) {
			a, s, on := failing(t, tc.kind, many(50), func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == tc.path {
					w.WriteHeader(http.StatusBadGateway)
				}
				return r.URL.Path == tc.path
			})
			readInventories(s, t.Context())
			on.Store(true)
			a.clock.add(time.Hour)
			for range 4 { // the scheduled reading comes round
				s.ObserveKeepAccounts(t.Context(), func(context.Context) (time.Time, error) { return a.clock.now(), nil })
				if inv := readInventories(s, t.Context())[0]; inv.Err != nil || inv.Left || len(inv.Items) != 50 {
					t.Errorf("%d items, left out %t: %v", len(inv.Items), inv.Left, inv.Err)
				}
				a.clock.add(keepPauseMax)
			}
			a.clock.add(keepReadingLife)
			if inv := readInventories(s, t.Context())[0]; inv.Err == nil || !inv.Left {
				t.Errorf("too old: left out %t: %v", inv.Left, inv.Err)
			}
		})
	}
}

// The provider that answers "too many requests" was asked, and three times in a
// row leave the account out. A request that Ether's own pause holds back was
// never made.
func TestKeepThrottleIsAFailure(t *testing.T) {
	for _, answered := range []bool{true, false} {
		t.Run(fmt.Sprintf("answered %t", answered), func(t *testing.T) {
			asked := 0
			a, s, on := failing(t, config.DebridRealDebrid, many(50), func(_ *listedAccount, w http.ResponseWriter, _ *http.Request) bool {
				asked++
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			})
			readInventories(s, t.Context())
			a.clock.add(time.Hour)
			on.Store(true)
			e := s.active()[0]
			for try := 1; try <= 3; try++ {
				if !answered {
					e.api.pause(time.Minute)
				}
				inv := readInventories(s, t.Context())[0]
				failed := e.keepKnown().page.failed
				if inv.Err == nil || answered && (asked != try || failed != try || inv.Left != (try == 3)) || !answered && (asked != 0 || failed != 0 || inv.Left) {
					t.Errorf("try %d: %d requests, %d failures, left out %t: %v", try, asked, failed, inv.Left, inv.Err)
				}
				a.clock.add(keepPauseMax)
			}
		})
	}
}

// What an answer says is written to the account it was asked of. An entry that
// was replaced meanwhile writes no reading, though another one names the same
// account, and a removal is not written to the account that came after.
func TestKeepAnswerOfAnotherEntry(t *testing.T) {
	for _, kind := range obsListingKinds {
		for what, read := range map[string]func(ctx context.Context, s *Service, e *entry) error{
			"a reading": func(ctx context.Context, s *Service, e *entry) error {
				s.keepInventory(ctx, e, e.config(), true)
				return nil
			},
			"a look at one": func(ctx context.Context, s *Service, e *entry) error {
				if got := s.lookupKeepItem(ctx, e, ObservedTorrent, "88"); got.Answer != KeepPresent {
					return fmt.Errorf("%+v", got)
				}
				return nil
			},
		} {
			t.Run(kind+"/"+what, func(t *testing.T) {
				a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
				cfg := s.Config()
				second := cfg.Providers[0]
				second.ID = "second"
				cfg.Providers = append(cfg.Providers, second)
				s.UpdateConfig(cfg)
				e := s.active()[0]
				var once sync.Once
				remove := func() {
					once.Do(func() {
						only := s.Config()
						only.Providers = only.Providers[1:]
						s.UpdateConfig(only)
					})
				}
				a.hold.Store(&remove)
				if err := read(readCtx(t, s), s, e); err != nil {
					t.Error(err)
				}
				if k := s.active()[0].keepKnown(); k != e.keepKnown() || k.last != nil || !k.page.at.IsZero() || len(k.changes) != 0 {
					t.Error("what an entry that is gone read was kept")
				}
			})
		}
		t.Run(kind+"/a removal", func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			var s *Service
			var once sync.Once
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				once.Do(func() {
					cfg := s.Config()
					s.UpdateConfig(config.Debrid{})
					s.UpdateConfig(cfg)
				})
				switch kind {
				case config.DebridAllDebrid:
					fmt.Fprint(w, `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`)
				case config.DebridRealDebrid, config.DebridTorrin:
					w.WriteHeader(http.StatusNoContent)
				default:
					fmt.Fprint(w, `{"success":true,"value":[]}`)
				}
				return true
			})
			s = f.service(nil, nil)
			old := s.active()[0]
			if err := old.p.Remove(t.Context(), "88"); err != nil {
				t.Fatal(err)
			}
			if n := len(s.active()[0].keepKnown().changes); n != 0 {
				t.Errorf("%d changes of another entry's removal", n)
			}
		})
	}
}

// Of two reads of the newest page the one that began later counts, good or bad,
// whichever is over first. The other changes nothing, and who asked for it is
// told what came of the later one, or that the page is not read when an item
// turned out gone since.
func TestKeepOlderPageIsNotKept(t *testing.T) {
	for _, older := range []bool{true, false} {
		for _, since := range []string{"good", "bad", "an item gone"} {
			newer := since == "good"
			t.Run(fmt.Sprintf("the older one is good %t, since then %s", older, since), func(t *testing.T) {
				a, s := newListed(t, config.DebridRealDebrid, many(50)...)
				readInventories(s, t.Context())
				e := s.active()[0]
				k := e.keepKnown()
				before := a.clock.now()
				a.clock.add(keepPageLife)
				started, release := make(chan struct{}), make(chan struct{})
				var first atomic.Bool
				hold := func() {
					if first.CompareAndSwap(false, true) {
						close(started)
						<-release
					}
				}
				a.hold.Store(&hold)
				answers := func(good bool, row string) {
					a.with(func() {
						a.rows = append([]findRow{{row, keepHash(7), "finished"}}, a.rows...)
						a.broken = func(_ int, w http.ResponseWriter) bool {
							if !good {
								w.WriteHeader(http.StatusBadGateway)
							}
							return !good
						}
					})
				}
				done := make(chan error, 1)
				go func() { done <- s.readKeepPage(t.Context(), e, k) }()
				<-started
				a.clock.add(time.Minute)
				want, failed := a.clock.now(), 0
				if !newer {
					want, failed = before, 1
				}
				answers(newer, "501")
				var told error
				if since == "an item gone" {
					k.gone("30", a.clock.now())
					want, failed, told = time.Time{}, 0, ErrListIncomplete
				} else if told = s.readKeepPage(t.Context(), e, k); (told == nil) != newer {
					t.Fatal(told)
				}
				answers(older, "502")
				close(release)
				if err := <-done; !errors.Is(err, told) || told == nil && err != nil {
					t.Errorf("told %v, want %v", err, told)
				}
				_, noted := k.changes[keepRowKey{ObservedTorrent, "502"}]
				if !k.page.at.Equal(want) || k.page.failed != failed || noted {
					t.Errorf("the page of %v, want %v, %d failures, a row of the older one is known %t", k.page.at, want, k.page.failed, noted)
				}
			})
		}
	}
}

// Between the writing down of a reading and its use no other takes its place,
// though the newest page is read meanwhile.
func TestKeepReadingIsUsedAsItWasNoted(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridOffcloud} {
		t.Run(kind, func(t *testing.T) {
			a, s := newListed(t, kind, many(50)...)
			readInventories(s, t.Context())
			k := s.active()[0].keepKnown()
			a.clock.add(keepPageLife)
			asked := 0
			hold := func() {
				asked++
				if release, ok := k.reading.try(); ok {
					release()
					t.Error("another reading could begin")
				}
			}
			a.hold.Store(&hold)
			if inv := readInventories(s, t.Context())[0]; inv.Err != nil || asked != 1 {
				t.Errorf("%d requests: %v", asked, inv.Err)
			}
		})
	}
}

// The newest page has the time of a reading when an add reads it too, however
// long the add itself has.
func TestKeepPageOfAnAddHasItsTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := readAccountFixture("offcloud", time.Now, func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		s, e := &Service{now: time.Now}, newEntry(config.DebridProvider{ID: "account", Kind: config.DebridOffcloud, APIKey: testKey}, 1)
		e.p = p
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		began := time.Now()
		_, err := s.keepLook(ctx, e, newKeepKnown(), testHash, "")
		if took := time.Since(began); err == nil || took != keepReadTimeout || ctx.Err() != nil {
			t.Errorf("the page had %v: %v", took, err)
		}
	})
}

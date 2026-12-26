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
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (a *findAccount) set(rows ...findRow) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rows, a.lists = rows, 0
}

// readInventories is the matcher's view of the accounts after it read what was
// due, with the service's clock where the test brings no leader's.
func readInventories(s *Service, ctx context.Context) []KeepInventory {
	if _, ok := ctx.Value(keepReadKey{}).(keepReadHook); !ok {
		ctx = WithKeepReadings(ctx, func(context.Context) (time.Time, error) { return s.now(), nil }, nil)
	}
	out := s.KeepInventories(ctx)
	for i := range out {
		if out[i].Refresh != nil {
			out[i] = out[i].Refresh(ctx)
		}
	}
	return out
}

// stateNow is what the provider says of an item of hash: failed when it ended.
func stateNow(t *testing.T, inv KeepInventory, hash, id string) (ObservedState, error) {
	l := inv.State(t.Context(), hash, id)
	if l.Ended(hash) {
		return ObservedFailed, nil
	}
	return l.State, l.Err
}

func (a *findAccount) observe(s *Service) Observation {
	return s.ObserveKeepAccount(a.t.Context(), "account", func(context.Context) (time.Time, error) { return a.clock.now(), nil })
}

// Before an add Ether asks only for what it does not know. An item it knows,
// from a reading of the account however old, an answer about that item or an
// add of its own, is read by its id and the account is not listed. A release
// it knows nothing of costs one read of the newest page on Real-Debrid and
// Offcloud; AllDebrid reads the account inside its upload, and TorBox answers
// "duplicate". An item that is gone is added again.
func TestKeepAddAsksWhatIsNotKnown(t *testing.T) {
	const day = 24 * time.Hour
	finished, moving := findRow{"88", testHash, "finished"}, findRow{"88", testHash, "moving"}
	page := map[string]int{config.DebridRealDebrid: 1, config.DebridOffcloud: 1, config.DebridAllDebrid: 1}
	for _, tc := range []struct {
		name    string
		before  []findRow // the account at the reading
		lookup  bool      // or no reading: item 88 was looked up
		now     []findRow // the account at the add
		outcome KeepOutcome
		id      string
		listed  bool // the add costs what an unknown release costs
	}{
		{"nothing read yet", nil, false, nil, KeepReady, "77", true},
		{"not in the reading", []findRow{{"5", keepHash(5), "finished"}}, false, nil, KeepReady, "77", true},
		{"finished", []findRow{finished}, false, []findRow{finished}, KeepReused, "88", false},
		{"finished, one row unreadable", []findRow{finished, {"5", "", "finished"}}, false, []findRow{finished}, KeepReused, "88", false},
		{"finished, looked up", nil, true, []findRow{finished}, KeepReused, "88", false},
		{"moving", []findRow{moving}, false, []findRow{moving}, KeepPending, "88", false},
		{"moving, finished since", []findRow{moving}, false, []findRow{finished}, KeepReused, "88", false},
		{"gone since", []findRow{finished}, false, nil, KeepReady, "77", true},
		{"failed since", []findRow{finished}, false, []findRow{{"88", testHash, "failed"}}, KeepReady, "77", true},
	} {
		for _, kind := range keepAdding {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				a := newFindAccount(t, kind, tc.before...)
				s := keepAll(a.service(store.OpenTest(t), nil))
				if tc.lookup {
					a.set(finished)
					if l := s.LookupKeepItem(t.Context(), "account", s.active()[0].accountFP(), ObservedTorrent, "88"); l.Answer != KeepPresent {
						t.Fatal(l)
					}
				} else if tc.before != nil {
					a.observe(s)
				}
				a.clock.add(day)
				a.set(tc.now...)
				a.status = 0
				r, err := a.keep(s)
				lists := 0
				if tc.listed || tc.lookup && kind == config.DebridOffcloud { // whose answer does not name the torrent
					lists = page[kind]
				}
				adds := 0
				if tc.id == "77" {
					adds = 1
				}
				if r.Outcome != tc.outcome || r.ItemID != tc.id || int(a.adds.Load()) != adds || a.lists != lists {
					t.Errorf("%v, item %q, %d adds, %d lists, want %v %q %d %d: %v", r.Outcome, r.ItemID, a.adds.Load(), a.lists, tc.outcome, tc.id, adds, lists, err)
				}
				if tc.id == "88" || err != nil {
					return
				}
				// The next add of the hash knows the item this one made.
				a.set()
				a.clock.add(day)
				if r, err := a.keep(s); r.Outcome != KeepReused || r.ItemID != "77" || a.lists != 0 {
					t.Errorf("the second add: %v, item %q, %d lists: %v", r.Outcome, r.ItemID, a.lists, err)
				}
			})
		}
	}
}

// A whole reading drops what it does not list, except what Ether learned after
// it began: an item added while the account was being read is still known.
func TestKeepReadingKeepsWhatIsNewer(t *testing.T) {
	var k keepKnown
	began := time.UnixMilli(1_900_000_000_000)
	item := func(id string, hash int) ObservedItem {
		return ObservedItem{ObservedTorrent, id, keepHash(hash), ObservedFinished}
	}
	k.learn(item("1", 1), began.Add(-time.Second))
	k.learn(item("2", 2), began.Add(-time.Second))
	k.learn(item("3", 3), began.Add(time.Second))
	k.took(nil, Observation{At: began, Coverage: CoverageComplete, reach: keepReach{ended: true}, Rows: []ObservedItem{item("2", 2)}}, began, began)
	for hash, want := range map[int]string{1: "", 2: "2", 3: "3"} {
		if found, err := k.find(&realDebrid{}, keepHash(hash), ""); found.id != want || err != nil {
			t.Errorf("hash %d: %q, want %q: %v", hash, found.id, want, err)
		}
	}
}

// One read of the newest page serves the adds of five minutes. The rows of it
// that cannot be read stop none, unless no other one is there.
func TestKeepAddsShareThePage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rows  []findRow
		after time.Duration
		lists int
		sent  bool
	}{
		{"within its time", nil, keepPageLife - time.Minute, 1, true},
		{"after its time", nil, keepPageLife, 2, true},
		{"a row without a hash", []findRow{{"5", "", "finished"}, {"6", keepHash(6), "finished"}}, time.Minute, 1, true},
		{"no row with a hash", []findRow{{"5", "", "finished"}}, keepPauseMin - time.Second, 1, false},
		{"a row twice", []findRow{{"6", keepHash(6), "finished"}, {"6", keepHash(6), "finished"}}, time.Minute, 1, true},
		{"an id with two hashes", []findRow{{"6", keepHash(6), "finished"}, {"6", keepHash(7), "finished"}}, keepPauseMin, 2, false},
	} {
		for _, kind := range []string{config.DebridRealDebrid, config.DebridOffcloud} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				a := newFindAccount(t, kind, tc.rows...)
				s := keepAll(a.service(store.OpenTest(t), nil))
				for i := range 2 {
					film := keepFilm()
					film.InfoHash = keepHash(i + 1)
					a.hash.Store(film.InfoHash)
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film, Download: true}))
					if r.Sent != tc.sent {
						t.Errorf("add %d: %v: %v", i, r.Outcome, err)
					}
					if i == 0 {
						a.clock.add(tc.after)
					}
				}
				if a.lists != tc.lists {
					t.Errorf("%d lists, want %d", a.lists, tc.lists)
				}
			})
		}
	}
}

// What stops an add on the account is asked before the account is read for it.
// An item Ether knows needs no add: only what the provider asked for (a wait,
// a refused login), a waiting Play and Keep's own adds of the minute stop the
// look at it.
func TestKeepAddAsksWhatStopsItFirst(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kinds []string
		stop  func(*testing.T, *Service, *entry, *findAccount)
		look  bool // a known item is used all the same
	}{
		{"the provider's wait", keepAdding, func(_ *testing.T, _ *Service, e *entry, a *findAccount) {
			e.api.applyPause(a.clock.now().Add(time.Minute))
		}, false},
		{"a refused login", keepAdding, func(t *testing.T, s *Service, e *entry, _ *findAccount) { s.observe(e, ErrAuth) }, false},
		{"a Play waits", keepAdding, func(_ *testing.T, _ *Service, e *entry, _ *findAccount) { e.api.waiting++ }, false},
		{"adds paused after refusals", keepAdding, func(_ *testing.T, _ *Service, e *entry, a *findAccount) { e.addsUntil = a.clock.now().Add(time.Hour) }, true},
		{"the gate of adds", keepAdding, nil, true},
		{"the owner's list of names", []string{config.DebridRealDebrid}, func(_ *testing.T, s *Service, _ *entry, _ *findAccount) {
			cfg := s.Config()
			cfg.RealDebridSkipAddNames = []string{"film"}
			s.UpdateConfig(cfg)
		}, true},
		{"the pace of adds", []string{config.DebridRealDebrid}, func(t *testing.T, s *Service, _ *entry, a *findAccount) {
			film := keepFilm()
			film.InfoHash = keepHash(9)
			a.hash.Store(film.InfoHash)
			if r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film, Download: true})); !r.Sent {
				t.Fatal(r, err)
			}
			a.hash.Store(testHash)
			s.active()[0].keepKnown().page.at = time.Time{}
			a.adds.Store(0)
		}, true},
		{"Keep's own adds of the minute", []string{config.DebridAllDebrid}, func(t *testing.T, s *Service, e *entry, a *findAccount) {
			if err := s.updateKeepState(t.Context(), e, func(st *keepAdmissionState) bool {
				st.Sends = slices.Repeat([]time.Time{a.clock.now()}, keepADAddsPerMinute)
				return true
			}); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"the minute's adds", []string{config.DebridTorBox, config.DebridOffcloud}, func(_ *testing.T, _ *Service, e *entry, a *findAccount) {
			e.api.adds = []time.Time{a.clock.now(), a.clock.now(), a.clock.now(), a.clock.now()}
		}, true},
	} {
		for _, kind := range tc.kinds {
			for _, known := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/known %t", kind, tc.name, known), func(t *testing.T) {
					a := newFindAccount(t, kind)
					s := keepAll(a.service(store.OpenTest(t), nil))
					e := s.active()[0]
					if kind == config.DebridRealDebrid {
						e.api.configureRDAdds(20*time.Second, nil)
					}
					if tc.stop != nil {
						tc.stop(t, s, e, a)
					}
					a.set()
					if known {
						a.set(findRow{"88", testHash, "finished"})
						e.keepKnown().learn(ObservedItem{ObservedTorrent, "88", testHash, ObservedFinished}, a.clock.now())
					}
					began := a.asked
					req := KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}
					if tc.stop == nil {
						req.Recheck = func(context.Context) error { return errors.New("the job is over") }
					}
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(req))
					asked := a.asked - began
					switch {
					case known && tc.look:
						if r.Outcome != KeepReused || r.ItemID != "88" {
							t.Errorf("%v, item %q: %v", r.Outcome, r.ItemID, err)
						}
					case r.Outcome != KeepUnsent || err == nil || asked != 0:
						t.Errorf("%v, %d requests: %v", r.Outcome, asked, err)
					}
					if a.adds.Load() != 0 || a.lists != 0 {
						t.Errorf("%d adds, %d lists", a.adds.Load(), a.lists)
					}
					if tc.name == "the pace of adds" && !known && core.SourceRetryAt(err).IsZero() {
						t.Errorf("no time to come back at: %v", err)
					}
				})
			}
		}
	}
}

// The matcher reads the whole list of an account once in six hours, and the
// scheduled reading is the same one. A reading that broke off, got no answer or
// was told to wait does not count and is made by the next job.
func TestKeepMatcherSharesOneReading(t *testing.T) {
	const minute, hour = time.Minute, time.Hour
	held := func(s *Service, _ *findAccount) { readInventories(s, t.Context()) }
	for _, tc := range []struct {
		name   string
		first  func(*Service, *findAccount)
		status int // of the first reading's list
		refuse int // or of the account's name
		after  time.Duration
		again  bool // the matcher reads the whole list then
	}{
		{"minutes later", held, 0, 0, 10 * minute, false},
		{"just before six hours", held, 0, 0, 6*hour - minute, false},
		{"after six hours", held, 0, 0, 6 * hour, true},
		{"after the scheduled reading", func(s *Service, a *findAccount) { a.observe(s) }, 0, 0, hour, false},
		{"a list in part", held, 206, 0, hour, true},
		{"no answer", held, 500, 0, hour, true},
		{"no account named", held, 0, 500, hour, true},
		{"told to wait", held, 429, 0, hour, true},
	} {
		for _, kind := range keepAdding {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				a := newFindAccount(t, kind, findRow{"88", testHash, "finished"})
				s := keepAll(a.service(store.OpenTest(t), nil))
				a.status, a.refuse = tc.status, tc.refuse
				tc.first(s, a)
				if a.users != 1 {
					t.Fatalf("%d readings", a.users)
				}
				a.clock.add(tc.after)
				a.status, a.refuse, a.users = 0, 0, 0
				inv := readInventories(s, t.Context())
				if (a.users == 1) != tc.again || a.users > 1 {
					t.Errorf("%d more readings", a.users)
				}
				if len(inv) != 1 || inv[0].Err != nil || inv[0].Fingerprint == "" || len(inv[0].Items[testHash]) != 1 {
					t.Errorf("%+v", inv)
				}
			})
		}
	}
}

// A list with more rows than Ether reads is read once in six hours and stops
// nothing: what it showed and the newest page are used. One whose rows are too
// large for a full page is read on in half pages. If those are too large as
// well, the account was not read: it takes no adds, and is left out after the
// third.
func TestKeepMatcherWithAListTooLong(t *testing.T) {
	for name, tc := range map[string]struct {
		total, pad int
		serves     bool
	}{
		"too many rows":         {keepListMaxRows + 4000, 0, true},
		"a page too large":      {5000, 3500, true},
		"a half page too large": {5000, 7000, false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newBigAccount(t, tc.total, 50, tc.pad)
			s := keepAll(a.service(store.OpenTest(t), nil))
			for i, step := range []struct {
				after time.Duration
				users int
			}{{0, 1}, {time.Hour, 1}, {4 * time.Hour, 1}, {time.Hour, 2}} {
				if !tc.serves {
					step.users = i + 1
				}
				a.clock.add(step.after)
				inv := readInventories(s, t.Context())[0]
				if a.users != step.users || (inv.Err == nil) != tc.serves || inv.Left != (!tc.serves && i >= 2) || inv.Fingerprint == "" || (len(inv.Items[testHash]) == 1) != tc.serves {
					t.Errorf("after %v: %d readings, want %d, %d items: %v", step.after, a.users, step.users, len(inv.Items), inv.Err)
				}
			}
		})
	}
}

// A list of 6,000 torrents at 3,600 bytes each is read whole, so none of them is
// added again, not even after an add whose answer was lost. Play asks for no
// more of it than it did.
func TestKeepReadsLargeRows(t *testing.T) {
	const at = 5900 // far down the list
	a := newBigAccount(t, 6000, at, 3520)
	s := keepAll(a.service(store.OpenTest(t), nil))
	p := s.active()[0].p.(*realDebrid)
	whole := []string{"5000@0", "2500@0", "2500@2499", "2500@4998", "1@0"}
	for _, step := range []struct {
		name string
		read func() error
		want []string
	}{
		{"Keep's reading", func() error {
			inv := readInventories(s, t.Context())[0]
			if len(inv.Items) != 6000 || len(inv.Items[testHash]) != 1 {
				t.Errorf("%d items", len(inv.Items))
			}
			return inv.Err
		}, whole},
		{"an add", func() error {
			if r, err := a.keep(s); r.Sent {
				t.Errorf("added again: %v", err)
			}
			return nil
		}, nil},
		{"the search after a lost answer", func() error {
			found, err := keepFind(keepReadContext(t.Context()), p, testHash, "")
			if found.id != strconv.Itoa(1000+at) {
				t.Errorf("found %+v", found)
			}
			return err
		}, whole},
		{"the reading for open adds", func() error { // which may say that an item is not there
			o := s.ObserveKeepAccount(t.Context(), "account", func(context.Context) (time.Time, error) { return s.now(), nil })
			if len(o.Rows) != 6000 || o.Coverage != CoverageComplete || !o.CanProveAbsence() {
				t.Errorf("%d rows, coverage %v", len(o.Rows), o.Coverage)
			}
			return o.Err
		}, whole},
		{"Play's whole list", func() error {
			if _, err := p.listAll(t.Context()); !errors.Is(err, errRDListBudget) {
				t.Error(err)
			}
			return nil
		}, []string{"5000@0"}},
		{"Play's search", func() error {
			l, err := p.loadAll(t.Context())
			if !l.more {
				t.Error("read whole")
			}
			return err
		}, []string{"5000@0", "100@0"}},
	} {
		a.pages = nil
		if err := step.read(); err != nil {
			t.Errorf("%s: %v", step.name, err)
		}
		if !slices.Equal(a.pages, step.want) {
			t.Errorf("%s asked for %v, want %v", step.name, a.pages, step.want)
		}
	}
}

// Whichever page is too large, Keep goes on from there in smaller ones. Rows at
// the end of a list larger than those before are read too.
func TestKeepReadsALargeLaterPage(t *testing.T) {
	var pages []string
	a, s, on := failing(t, config.DebridRealDebrid, many(9500), func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query()
		pages = append(pages, q.Get("limit")+"@"+cmp.Or(q.Get("offset"), "0"))
		return relist(a, w, r, func(body string) string {
			if q.Get("offset") == "" {
				return body
			}
			return strings.ReplaceAll(body, `"status"`, `"filename":"`+strings.Repeat("x", 4000)+`","status"`)
		})
	})
	on.Store(true)
	o := s.ObserveKeepAccount(t.Context(), "account", func(context.Context) (time.Time, error) { return a.clock.now(), nil })
	if want := []string{"5000@0", "5000@4999", "2500@4999", "2500@7498", "1@0"}; o.Err != nil || len(o.Rows) != 9500 || !slices.Equal(pages, want) {
		t.Errorf("%d rows, %v; asked for %v, want %v", len(o.Rows), o.Err, pages, want)
	}
}

// A list whose newest row was not read again at the end is not known to be one
// list, so Ether's own limit there is no end of it. Play still takes it as the
// newest part.
func TestKeepListNeedsItsLastCheck(t *testing.T) {
	size := int64(0)
	a, s, on := failing(t, config.DebridRealDebrid, many(6000), func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
		return relist(a, w, r, func(body string) string { size += int64(len(body)); return body })
	})
	on.Store(true)
	p := s.active()[0].p.(*realDebrid)
	ctx := core.WithKeptBackground(t.Context())
	if rows, _, err := p.listPages(ctx, true, rdKeepBounds, p.keepListRows); err != nil || len(rows) != 6000 {
		t.Fatal(len(rows), err)
	}
	budget := size - 90 // all but the last answer, of one row
	for _, bounds := range []rdListBounds{rdKeepBounds, rdPlayBounds} {
		a.with(func() { a.page = 0 })
		bounds.bytes = budget
		rows, _, err := p.listPages(ctx, true, bounds, p.keepListRows)
		if err == nil || IsListBudgetStop(err) == bounds.on || len(rows) != 6000 {
			t.Errorf("goes on %t: %d rows, %v", bounds.on, len(rows), err)
		}
	}
}

// What Ether adds and removes is in the matcher's view at once and costs no
// reading, and an item another program adds is there with the next page or
// the next whole reading.
func TestKeepMatcherSeesWhatChanged(t *testing.T) {
	for _, kind := range keepAdding {
		t.Run(kind, func(t *testing.T) {
			a := newFindAccount(t, kind)
			s := keepAll(a.service(store.OpenTest(t), nil))
			inv := readInventories(s, t.Context())[0]
			if len(inv.Items) != 0 || a.users != 1 {
				t.Fatal(inv, a.users)
			}
			if r, err := a.keep(s); r.Outcome != KeepReady {
				t.Fatal(r, err)
			}
			a.set()
			if inv = inv.Refresh(t.Context()); len(inv.Items[testHash]) != 1 || inv.Items[testHash][0].ID != "77" || a.lists != 0 {
				t.Errorf("after the add: %+v, %d lists", inv.Items, a.lists)
			}
			if err := s.active()[0].p.Remove(t.Context(), "77"); err != nil {
				t.Fatal(err)
			}
			if inv = inv.Refresh(t.Context()); len(inv.Items) != 0 || a.lists != 0 {
				t.Errorf("after the removal: %+v, %d lists", inv.Items, a.lists)
			}
			a.set(findRow{"88", testHash, "finished"})
			a.clock.add(keepPageLife)
			page := !keepListsAtAdd(s.active()[0].p)
			if inv = inv.Refresh(t.Context()); (len(inv.Items) == 1) != page || a.lists > 1 {
				t.Errorf("another program's item, page %t: %+v, %d lists", page, inv.Items, a.lists)
			}
			a.clock.add(keepReadingLife)
			if inv = inv.Refresh(t.Context()); len(inv.Items) != 1 || a.users != 2 {
				t.Errorf("the next reading: %+v, %d readings", inv.Items, a.users)
			}
		})
	}
}

// "Duplicate" shows that the last reading missed an item: the account is read
// again at once, also when that reading ended with a row that cannot be read.
// While the items stay unfound, further readings wait longer and longer.
func TestKeepDuplicateOutdatesTheReading(t *testing.T) {
	for _, kind := range []string{config.DebridTorBox, config.DebridAllDebrid} {
		for _, odd := range []bool{false, true} {
			if odd && kind == config.DebridAllDebrid {
				continue // its adds read the list themselves and stop at such a row
			}
			t.Run(fmt.Sprintf("%s/a row it cannot read %t", kind, odd), func(t *testing.T) {
				rows := []findRow{{"6", keepHash(6), "finished"}}
				if odd {
					rows = append(rows, findRow{"5", "", "finished"})
				}
				a := newFindAccount(t, kind, rows...)
				s := keepAll(a.service(store.OpenTest(t), nil))
				readInventories(s, t.Context())
				a.answer, a.late = "duplicate", true // the item appears with the first add
				a.set(append(rows, findRow{"88", testHash, "finished"})...)
				for i, step := range []struct {
					after time.Duration
					found bool
					again bool
				}{
					{time.Second, true, true},
					{time.Second, false, true}, // that one was settled
					{keepPageLife - time.Minute, false, false},
					{time.Minute, false, true},
					{2*keepPageLife - time.Minute, false, false},
					{time.Minute, false, true},
					{4 * keepPageLife, false, true},
					{8*keepPageLife - time.Minute, false, false}, // past the half hour of a failure
					{time.Minute, false, true},
				} {
					a.clock.add(step.after)
					a.users = 0
					film := keepFilm()
					if !step.found {
						film.InfoHash = keepHash(100 + i)
					}
					a.hash.Store(film.InfoHash)
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film, Download: true}))
					if r.Outcome != KeepRejected || !KeepHeld(err) {
						t.Fatal(r, err)
					}
					inv := readInventories(s, t.Context())[0]
					if (a.users == 1) != step.again || a.users > 1 || inv.Err != nil || len(inv.Items[testHash]) != 1 {
						t.Errorf("step %d: %d readings, %+v", i, a.users, inv)
					}
				}
			})
		}
	}
}

// A listed item that had not finished is asked for by its id at each use, and a
// finished one that ended since is reported gone.
func TestKeepMatcherAsksByID(t *testing.T) {
	for _, kind := range keepAdding {
		for state, want := range map[string]ObservedState{"moving": ObservedTransfer, "finished": ObservedFinished, "failed": ObservedFailed, "": ObservedFailed} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				a := newFindAccount(t, kind, findRow{"88", testHash, "moving"}, findRow{"89", testHash, "finished"})
				s := keepAll(a.service(store.OpenTest(t), nil))
				inv := readInventories(s, t.Context())[0]
				a.set(findRow{"88", testHash, "moving"})
				asked := a.asked
				if got, err := stateNow(t, inv, testHash, "88"); got != ObservedTransfer || err != nil || a.asked == asked {
					t.Errorf("at once: %v, %d requests: %v", got, a.asked-asked, err)
				}
				a.set()
				if state != "" {
					a.set(findRow{"88", testHash, state})
				}
				if got, err := stateNow(t, inv, testHash, "88"); got != want || err != nil || a.lists != 0 {
					t.Errorf("later: %v, want %v, %d lists: %v", got, want, a.lists, err)
				}
				if files, err := inv.Files(t.Context(), testHash, "89"); !errors.Is(err, ErrGone) {
					t.Errorf("%v, %v", files, err)
				}
				if inv = inv.Refresh(t.Context()); slices.ContainsFunc(inv.Items[testHash], func(it KeepItem) bool { return it.ID == "89" }) {
					t.Errorf("%+v", inv.Items)
				}
			})
		}
	}
}

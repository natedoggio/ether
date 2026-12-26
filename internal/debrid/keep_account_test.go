package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// listedAccount is an account of any kind with a listing. Its rows are the
// list, newest first, and answer by their ids; queue is TorBox's.
type listedAccount struct {
	*lifecycleAccount
	mu          sync.Mutex
	rows, queue []findRow
	// broken, when set, answers a page of the list itself, counted from 1 in
	// each reading.
	broken             func(page int, w http.ResponseWriter) bool
	page, users, asked int
}

func newListed(t *testing.T, kind string, rows ...findRow) (*listedAccount, *Service) {
	a := &listedAccount{lifecycleAccount: newLifecycle(t, kind, "ready"), rows: rows}
	intercept(t, a.lifecycleAccount, a.serve)
	return a, a.service(nil, nil)
}

func (a *listedAccount) with(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

// readings is how often the whole list was asked for since the last call.
func (a *listedAccount) readings() (n int) {
	a.with(func() { n, a.users = a.users, 0 })
	return n
}

func (r findRow) listed(kind string, at int) string {
	switch kind {
	case config.DebridDebridLink:
		status := map[string]string{"finished": "100", "moving": "4", "new": `"new"`}[r.state]
		return fmt.Sprintf(`{"id":%q,"hashString":%q,"status":%s,"downloadPercent":10,"files":[{"id":"f","name":"Film.mkv","size":2000000000,"downloadUrl":"https://dl.example/film"}]}`, r.id, r.hash, status)
	case config.DebridTorrin:
		status := map[string]string{"finished": "complete", "moving": "downloading", "failed": "failed", "new": "new"}[r.state]
		return fmt.Sprintf(`{"id":%q,"info_hash":%q,"status":%q,"created_at":%q,"stream_urls":[{"file_name":"Film.mkv","size":2000000000,"signed_url":"https://torrin.example/film"}]}`,
			r.id, r.hash, status, time.UnixMilli(1_900_000_000_000).Add(-time.Duration(at)*time.Second).UTC().Format(time.RFC3339Nano))
	}
	return r.json(kind)
}

func (a *listedAccount) serve(w http.ResponseWriter, r *http.Request) bool {
	a.held()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked++
	q, path := r.URL.Query(), r.URL.Path
	if body := obsAccounts[path]; body != "" {
		a.users++
		a.page = 0
		fmt.Fprint(w, body)
		return true
	}
	number := func(name string, or int) int {
		if n, err := strconv.Atoi(q.Get(name)); err == nil {
			return n
		}
		return or
	}
	list := func(rows []findRow, from, limit int) {
		var out []string
		for i := from; i < min(from+limit, len(rows)); i++ {
			out = append(out, rows[i].listed(a.kind, i))
		}
		fmt.Fprint(w, wholeList(a.kind, "["+strings.Join(out, ",")+"]"))
	}
	id, from, limit := q.Get("id"), 0, 1<<20
	switch {
	case path == tbQueuePath:
		var out []string
		for _, r := range a.queue {
			out = append(out, fmt.Sprintf(`{"id":%s,"hash":%q,"name":"Film","type":"torrent"}`, r.id, r.hash))
		}
		fmt.Fprint(w, wholeList(a.kind, "["+strings.Join(out, ",")+"]"))
		return true
	case path == "/torrents":
		from, limit = number("offset", 0), number("limit", 100)
		w.Header().Set("X-Total-Count", strconv.Itoa(len(a.rows)))
	case path == tbListPath && id == "":
		from, limit = number("offset", 0), number("limit", 1000)
	case path == torrinJobsPath:
		if limit = number("limit", 50); q.Get("before_id") != "" {
			from = 1 + slices.IndexFunc(a.rows, func(r findRow) bool { return r.id == q.Get("before_id") })
		}
	case path == "/seedbox/list" && q.Get("ids") == "", path == "/v4.1/magnet/status" && id == "", path == "/cloud/history":
	case path == "/seedbox/list":
		id = q.Get("ids")
	case strings.HasPrefix(path, "/torrents/info/"):
		id = strings.TrimPrefix(path, "/torrents/info/")
	case strings.HasPrefix(path, torrinJobsPath+"/"):
		id = strings.TrimPrefix(path, torrinJobsPath+"/")
	case strings.HasPrefix(path, "/cloud/explore/"):
		if id = strings.TrimPrefix(path, "/cloud/explore/"); !slices.ContainsFunc(a.rows, func(r findRow) bool { return r.id == id }) {
			break
		}
		fmt.Fprint(w, `[{"id":"1","path":"Film.mkv","size":2000000000,"url":"https://cdn.example/film"}]`)
		return true
	case path == "/cloud/status":
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var in struct{ RequestID string }
		_ = json.Unmarshal(body, &in)
		id = in.RequestID
	case path == "/v4/magnet/files":
		_ = r.ParseForm()
		fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":%q,"files":[{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film"}]}]}}`, r.Form.Get("id[]"))
		return true
	case id == "":
		return false
	}
	if id == "" {
		if a.page++; a.broken == nil || !a.broken(a.page, w) {
			list(a.rows, from, limit)
		}
		return true
	}
	for i, row := range a.rows {
		if row.id != id {
			continue
		}
		switch a.kind {
		case config.DebridAllDebrid, config.DebridDebridLink:
			list(a.rows, i, 1)
		case config.DebridTorBox:
			fmt.Fprint(w, wholeList(a.kind, row.listed(a.kind, i)))
		default:
			fmt.Fprint(w, row.listed(a.kind, i))
		}
		return true
	}
	switch a.kind {
	case config.DebridDebridLink:
		list(a.rows, 0, limit) // an id it does not know answers with the whole account
	case config.DebridTorrin:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"job not found"}`)
	default:
		w.WriteHeader(noSuchItem[a.kind].status)
		fmt.Fprint(w, noSuchItem[a.kind].body)
	}
	return true
}

// many is n finished items, the last of them the release's.
func many(n int) []findRow {
	rows := make([]findRow, n)
	for i := range rows {
		rows[i] = findRow{strconv.Itoa(1000 + i), fmt.Sprintf("%040x", i+1), "finished"}
	}
	rows[n-1].hash = testHash
	return rows
}

func refusePage(at int) func(int, http.ResponseWriter) bool {
	return func(page int, w http.ResponseWriter) bool {
		if page != at {
			return false
		}
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
}

// keepInPages are the kinds whose list comes in pages, with an account of two or
// more of them.
var keepInPages = map[string]int{config.DebridRealDebrid: 6000, config.DebridTorBox: 1238, config.DebridTorrin: 70}

// A reading of the whole list counts for its six hours only when it ended by
// itself. One that broke off is made again, and nothing of it is known.
// Meanwhile the account is used if a reading ended before, on Real-Debrid with
// its newest page, elsewhere as long as that reading counts. One Ether held back
// is made again at once.
func TestKeepReadingThatBrokeOff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		queue bool // with an entry in TorBox's queue, which is read first
		stop  func(*listedAccount, *entry, context.CancelFunc) func(int, http.ResponseWriter) bool
	}{
		{"an error on a later page", false, func(*listedAccount, *entry, context.CancelFunc) func(int, http.ResponseWriter) bool {
			return refusePage(2)
		}},
		{"an error on the first page", true, func(*listedAccount, *entry, context.CancelFunc) func(int, http.ResponseWriter) bool {
			return refusePage(1)
		}},
		{"a page in part", false, func(a *listedAccount, _ *entry, _ context.CancelFunc) func(int, http.ResponseWriter) bool {
			return func(page int, w http.ResponseWriter) bool {
				if page == 2 {
					w.WriteHeader(http.StatusPartialContent)
				}
				return false
			}
		}},
		{"the list changed between two pages", false, func(a *listedAccount, _ *entry, _ context.CancelFunc) func(int, http.ResponseWriter) bool {
			return func(page int, _ http.ResponseWriter) bool {
				if page > 1 {
					a.rows = append([]findRow{{strconv.Itoa(90000 + page), fmt.Sprintf("%040x", 90000+page), "finished"}}, a.rows...)
				}
				return false
			}
		}},
		{"a Play goes first", false, func(a *listedAccount, e *entry, _ context.CancelFunc) func(int, http.ResponseWriter) bool {
			return func(int, http.ResponseWriter) bool {
				e.api.mu.Lock()
				defer e.api.mu.Unlock()
				e.api.waiting++
				return false
			}
		}},
		{"the caller left", false, func(_ *listedAccount, _ *entry, cancel context.CancelFunc) func(int, http.ResponseWriter) bool {
			return func(page int, _ http.ResponseWriter) bool {
				if page == 2 {
					cancel()
				}
				return false
			}
		}},
	} {
		for kind, n := range keepInPages {
			for _, before := range []bool{false, true} { // an older reading was whole
				if kind == config.DebridTorBox && tc.name == "a Play goes first" {
					continue // its lists do not wait for a Play
				}
				name := tc.name
				if tc.queue && kind != config.DebridTorBox {
					name = "guard: " + name // nothing was listed, which no reader took for a reading
				}
				t.Run(fmt.Sprintf("%s/%s/read before %t", kind, name, before), func(t *testing.T) {
					a, s := newListed(t, kind, many(n)...)
					if tc.queue && kind == config.DebridTorBox {
						a.queue = []findRow{{"3", keepHash(3), ""}}
					}
					if before {
						readInventories(s, t.Context())
						a.clock.add(keepReadingLife)
						a.readings()
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					e := s.active()[0]
					a.with(func() { a.broken = tc.stop(a, e, cancel) })
					held := tc.name == "a Play goes first" || tc.name == "the caller left"
					// Real-Debrid's newest page is asked for by itself.
					serves := before && !held && kind == config.DebridRealDebrid
					first := a.rows[0].hash
					leader := WithKeepReadings(ctx, func(context.Context) (time.Time, error) { return a.clock.now(), nil }, nil)
					inv := s.keepInventory(leader, e, e.config(), true)
					if (inv.Err == nil) != serves || (len(inv.Items[first]) == 1) != before || (len(inv.Items[testHash]) == 1) != before {
						t.Errorf("the one that broke off: %d items: %v", len(inv.Items), inv.Err)
					}
					a.with(func() { a.broken = nil })
					e.api.mu.Lock()
					e.api.waiting = 0
					e.api.mu.Unlock()
					a.readings()
					if !held {
						a.clock.add(keepPauseMin)
					}
					inv = readInventories(s, t.Context())[0]
					if inv.Err != nil || len(inv.Items[testHash]) != 1 || a.readings() != 1 {
						t.Errorf("the next one: %d items, the release's %v: %v", len(inv.Items), inv.Items[testHash], inv.Err)
					}
					readInventories(s, t.Context())
					if n := a.readings(); n != 0 {
						t.Errorf("%d readings after it", n)
					}
				})
			}
		}
	}
}

// An account that breaks off every reading is asked again with growing pauses,
// at most half an hour apart. Once a reading ended, Real-Debrid is used all the
// time, however long ago that was, with its newest page, which is asked for by
// itself. Elsewhere the account is used as long as that reading counts, and
// without one never.
func TestKeepReadingThatAlwaysBreaksOff(t *testing.T) {
	for kind, n := range keepInPages {
		for at := range 6 {
			page, before := at%3, at > 2
			name := fmt.Sprintf("an error on page %d", page)
			if page == 0 {
				name = "guard: no error"
			}
			t.Run(fmt.Sprintf("%s/%s/read before %t", kind, name, before), func(t *testing.T) {
				a, s := newListed(t, kind, many(n)...)
				if before {
					readInventories(s, t.Context())
					a.readings()
					a.clock.add(keepReadingLife)
				}
				first := a.rows[0].hash
				a.broken = refusePage(page)
				served, last := 0, a.clock.now()
				var gaps []time.Duration
				for range 6 * 60 {
					inv := readInventories(s, t.Context())[0]
					if n := a.readings(); n > 1 {
						t.Fatalf("%d readings at once", n)
					} else if n == 1 {
						gaps = append(gaps, a.clock.now().Sub(last))
						last = a.clock.now()
					}
					if inv.Err == nil && len(inv.Items[first]) == 1 {
						served++
					}
					a.clock.add(time.Minute)
				}
				switch {
				case page == 0 && (len(gaps) != 1 || served != 6*60):
					t.Errorf("a whole list: read after %v, served %d times", gaps, served)
				case page != 0 && !slices.Equal(gaps[:7], []time.Duration{0, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute}) || slices.Max(gaps) > 30*time.Minute:
					t.Errorf("read after %v", gaps)
				case page != 0 && (!before || kind != config.DebridRealDebrid) && served != 0:
					t.Errorf("served %d times with too little read", served)
				case page != 0 && before && kind == config.DebridRealDebrid && served != 6*60:
					t.Errorf("served %d times", served)
				}
				a.with(func() { a.broken = nil })
				a.clock.add(30 * time.Minute)
				if inv := readInventories(s, t.Context())[0]; inv.Err != nil || len(inv.Items[testHash]) != 1 {
					t.Errorf("once it reads whole: %v", inv.Err)
				}
			})
		}
	}
}

// The leader writes a reading down before the matcher uses it, whoever made
// it, once, and without another request. One that cannot be written is not used.
func TestKeepReadingIsNotedBeforeItsUse(t *testing.T) {
	for _, kind := range obsListingKinds {
		for _, scheduled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/scheduled %t", kind, scheduled), func(t *testing.T) {
				a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
				clock := func(context.Context) (time.Time, error) { return a.clock.now(), nil }
				if scheduled {
					s.ObserveKeepAccount(t.Context(), "account", clock)
				}
				down := errors.New("the database is away")
				noted := 0
				ctx := WithKeepReadings(t.Context(), clock, func(_ context.Context, o Observation) error {
					if down != nil {
						return down
					}
					if noted++; len(o.Rows) != 1 || !o.CanShowPresence() {
						t.Errorf("noted %+v", o)
					}
					return nil
				})
				if inv := readInventories(s, ctx)[0]; !errors.Is(inv.Err, down) {
					t.Errorf("used and not noted: %v", inv.Err)
				}
				down = nil
				for range 3 {
					if inv := readInventories(s, ctx)[0]; inv.Err != nil || len(inv.Items[testHash]) != 1 {
						t.Errorf("%+v", inv)
					}
				}
				if n := a.readings(); noted != 1 || n != 1 {
					t.Errorf("noted %d times, %d readings", noted, n)
				}
			})
		}
	}
}

// Whoever comes while an account is read waits for that reading and may leave.
// A reading whose caller left is nobody's answer.
func TestKeepReadingIsShared(t *testing.T) {
	for _, leaves := range []bool{false, true} {
		t.Run(fmt.Sprintf("the reader leaves %t", leaves), func(t *testing.T) {
			a, s := newListed(t, config.DebridAllDebrid, findRow{"88", testHash, "finished"})
			started, release := make(chan struct{}, 8), make(chan struct{})
			hold := func() {
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
			}
			a.hold.Store(&hold)
			read := func(ctx context.Context) chan KeepInventory {
				out := make(chan KeepInventory, 1)
				go func() { out <- readInventories(s, ctx)[0] }()
				return out
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first := read(ctx)
			<-started
			gone, leave := context.WithCancel(t.Context())
			patient := waiting(gone)
			second := read(patient)
			<-patient.on
			leave()
			select {
			case inv := <-second:
				if inv.Err == nil {
					t.Error("an answer without a reading")
				}
			case <-time.After(5 * time.Second):
				t.Error("a waiter cannot leave")
			}
			third := read(t.Context())
			if leaves {
				cancel()
			}
			close(release)
			if inv := <-first; (inv.Err != nil) != leaves {
				t.Errorf("the reader: %v", inv.Err)
			}
			if inv := <-third; inv.Err != nil || len(inv.Items[testHash]) != 1 {
				t.Errorf("the waiter: %+v", inv)
			}
			want := 1
			if leaves {
				want = 2
			}
			if n := a.readings(); n > want {
				t.Errorf("%d readings", n)
			}
		})
	}
}

// A torrent and a queue entry of TorBox with one number are two items. An
// entry that left the queue became a torrent or is gone: its release is
// neither held nor absent until the account is read again, which is at once.
func TestKeepQueueEntryIsItsOwnItem(t *testing.T) {
	a, s := newListed(t, config.DebridTorBox, findRow{"9", testHash, "finished"})
	a.queue = []findRow{{"9", keepHash(9), ""}}
	for range 2 {
		inv := readInventories(s, t.Context())[0]
		if len(inv.Items[testHash]) != 1 || len(inv.Items[keepHash(9)]) != 1 {
			t.Fatalf("%+v", inv.Items)
		}
		a.clock.add(keepReadingLife)
	}
	inv := readInventories(s, t.Context())[0]
	a.with(func() { a.rows, a.queue = append(a.rows, findRow{"10", keepHash(9), "finished"}), nil })
	a.readings()
	if state, err := stateNow(t, inv, keepHash(9), keepQueuedPrefix+"9"); state != ObservedUnknown || err == nil {
		t.Errorf("%v: %v", state, err)
	}
	inv = readInventories(s, t.Context())[0]
	if n := a.readings(); n != 1 || len(inv.Items[testHash]) != 1 || len(inv.Items[keepHash(9)]) != 1 || inv.Items[keepHash(9)][0].ID != "10" {
		t.Errorf("%d readings: %+v", n, inv.Items)
	}
}

// Every use of a known item asks for it by its id, on every kind with a
// listing. A state Ether does not know, seen once, is no answer: the item is
// asked for again. Debrid-Link proves no item gone.
func TestKeepKnownItemIsAskedByID(t *testing.T) {
	for _, kind := range obsListingKinds {
		for _, tc := range []struct {
			listed, first, then string
			want                []ObservedState // of the two questions
		}{
			{"moving", "moving", "finished", []ObservedState{ObservedTransfer, ObservedFinished}},
			{"moving", "new", "finished", []ObservedState{ObservedUnknown, ObservedFinished}},
			{"new", "new", "finished", []ObservedState{ObservedUnknown, ObservedFinished}},
			{"new", "finished", "", []ObservedState{ObservedFinished, ObservedFailed}},
			{"moving", "moving", "", []ObservedState{ObservedTransfer, ObservedFailed}},
		} {
			t.Run(fmt.Sprintf("%s/%s, %s, %s", kind, tc.listed, tc.first, tc.then), func(t *testing.T) {
				a, s := newListed(t, kind, findRow{"88", testHash, tc.listed})
				readInventories(s, t.Context())
				for i, state := range []string{tc.first, tc.then} {
					a.with(func() {
						if a.rows = nil; state != "" {
							a.rows = []findRow{{"88", testHash, state}}
						}
					})
					inv := readInventories(s, t.Context())[0]
					if inv.Err != nil || len(inv.Items[testHash]) != 1 {
						t.Fatalf("question %d: %+v", i, inv)
					}
					want := tc.want[i]
					if want == ObservedFailed && kind == config.DebridDebridLink {
						want = ObservedUnknown
					}
					if got, err := stateNow(t, inv, testHash, "88"); got != want || (err != nil) != (kind == config.DebridDebridLink && state == "" || kind == config.DebridOffcloud && state == "new") {
						t.Errorf("question %d: %v, want %v: %v", i, got, want, err)
					}
				}
				if n := a.readings(); n != 1 {
					t.Errorf("%d readings", n)
				}
			})
		}
	}
}

// No row outlives the next reading, though none ever comes to the list's end.
func TestKeepReadingReplacesWhatWasKnown(t *testing.T) {
	odd := findRow{"5", "", "finished"} // its torrent cannot be read
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			a, s := newListed(t, kind, odd, findRow{"88", testHash, "finished"}, findRow{"89", keepHash(89), "finished"})
			if inv := readInventories(s, t.Context())[0]; len(inv.Items) != 2 {
				t.Fatalf("%+v", inv)
			}
			a.with(func() { a.rows = a.rows[:2] })
			a.clock.add(keepReadingLife)
			if inv := readInventories(s, t.Context())[0]; len(inv.Items) != 1 || len(inv.Items[testHash]) != 1 {
				t.Errorf("%+v", inv.Items)
			}
		})
	}
}

// What is remembered between two readings is bounded: the oldest goes first.
func TestKeepChangesAreBounded(t *testing.T) {
	var k keepKnown
	for i := range keepChangesMax + 10 {
		k.learn(ObservedItem{ObservedTorrent, strconv.Itoa(i), testHash, ObservedFinished}, obsTime.Add(time.Duration(i)*time.Second))
	}
	held := map[string]bool{}
	for _, it := range k.items(testHash) {
		held[it.ID] = true
	}
	newest := true
	for i := keepChangesMax / 2; i < keepChangesMax+10; i++ {
		newest = newest && held[strconv.Itoa(i)]
	}
	if len(held) > keepChangesMax || held["0"] || !newest {
		t.Errorf("%d items, the oldest there %t, the newer half whole %t", len(held), held["0"], newest)
	}
}

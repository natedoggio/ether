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
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// findRow is one row of the account: its state is "finished", "moving",
// "failed" or the provider's own value in JSON.
type findRow struct{ id, hash, state string }

var findStates = map[string]map[string]string{
	config.DebridRealDebrid: {"finished": `"downloaded"`, "moving": `"downloading"`, "failed": `"dead"`, "new": `"new"`},
	config.DebridAllDebrid:  {"finished": "4", "moving": "1", "failed": "11", "new": "16"},
	config.DebridTorBox:     {"finished": `"cached"`, "moving": `"downloading"`, "failed": `"expired"`, "new": `"new"`},
	config.DebridOffcloud:   {"finished": `"downloaded"`, "moving": `"downloading"`, "failed": `"error"`, "new": `"new"`},
}

func (r findRow) json(kind string) string {
	state := r.state
	if s := findStates[kind][state]; s != "" {
		state = s
	}
	switch kind {
	case config.DebridRealDebrid:
		return fmt.Sprintf(`{"id":%q,"hash":%q,"status":%s,"files":[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":1}],"links":["https://rd.example/film"]}`, r.id, r.hash, state)
	case config.DebridOffcloud:
		return fmt.Sprintf(`{"requestId":%q,"originalLink":"magnet:?xt=urn:btih:%s","status":%s}`, r.id, r.hash, state)
	}
	id := r.id
	if id == "" {
		id = "null"
	}
	if kind == config.DebridAllDebrid {
		return fmt.Sprintf(`{"id":%s,"hash":%q,"statusCode":%s}`, id, r.hash, state)
	}
	held := r.state == "finished"
	return fmt.Sprintf(`{"id":%s,"hash":%q,"download_state":%s,"download_present":%t,"download_finished":%t,"files":[{"id":1,"name":"Film.mkv","size":2000000000}]}`, id, r.hash, state, held, held)
}

// findAccount is an account whose listing holds rows. Each of them answers by
// its id too, unless gone names it.
type findAccount struct {
	*lifecycleAccount
	mu     sync.Mutex
	rows   []findRow
	status int    // of the listing; 200 when 0
	answer string // of the add: "", "duplicate" or "lost"
	gone   map[string]bool
	lists  int
	refuse int      // the status of the account's name; 200 when 0
	asked  int      // requests of any kind
	users  int      // reads of the account's name: one for each whole reading
	late   bool     // the rows show only once an add left
	pages  []string // of a big account, as limit@offset
}

func newFindAccount(t *testing.T, kind string, rows ...findRow) *findAccount {
	a := &findAccount{lifecycleAccount: newLifecycle(t, kind, "ready"), rows: rows, gone: map[string]bool{}}
	a.cached.Store(true)
	intercept(t, a.lifecycleAccount, a.serve)
	return a
}

func (a *findAccount) serve(w http.ResponseWriter, r *http.Request) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked++
	q, path := r.URL.Query(), r.URL.Path
	if endpointClass(apiRequest{method: r.Method, path: path, query: q}) == "add" {
		switch a.answer {
		case "duplicate":
			a.adds.Add(1)
			if a.kind == config.DebridTorBox {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"success":false,"error":"DUPLICATE_ITEM","detail":"Download already queued.","data":null}`)
			} else {
				fmt.Fprint(w, `{"status":"error","error":{"code":"MAGNET_PROCESSING","message":"x"}}`)
			}
			return true
		case "lost":
			a.adds.Add(1)
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return true
		}
		return false
	}
	id := q.Get("id")
	switch {
	case obsAccounts[path] != "":
		a.users++
		if a.refuse != 0 {
			w.WriteHeader(a.refuse)
		}
		fmt.Fprint(w, obsAccounts[path])
		return true
	case path == "/torrents", path == "/cloud/history", path == "/v4.1/magnet/status" && id == "", path == tbListPath && id == "":
		a.lists++
		var rows []string
		for _, row := range a.rows {
			if !a.late || a.adds.Load() > 0 {
				rows = append(rows, row.json(a.kind))
			}
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(len(rows)))
		if a.status != 0 && (!a.late || a.adds.Load() > 0) {
			w.WriteHeader(a.status)
		}
		fmt.Fprint(w, wholeList(a.kind, "["+strings.Join(rows, ",")+"]"))
		return true
	case path == tbQueuePath:
		fmt.Fprint(w, wholeList(a.kind, "[]"))
		return true
	case strings.HasPrefix(path, "/torrents/info/"):
		id = strings.TrimPrefix(path, "/torrents/info/")
	case strings.HasPrefix(path, "/cloud/explore/"):
		if id = strings.TrimPrefix(path, "/cloud/explore/"); slices.ContainsFunc(a.rows, func(r findRow) bool { return r.id == id && id != "77" && !a.gone[id] }) {
			fmt.Fprint(w, `[{"id":"1","path":"Film.mkv","size":2000000000,"url":"https://cdn.example/film"}]`)
			return true
		}
	case path == "/cloud/status":
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var in struct{ RequestID string }
		_ = json.Unmarshal(body, &in)
		id = in.RequestID
	case path == "/v4/magnet/files":
		_ = r.ParseForm()
		if id = r.Form.Get("id[]"); id != "77" {
			fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":%q,"files":[{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film"}]}]}}`, id)
			return true
		}
	}
	if id == "" || id == "77" {
		return false
	}
	for _, row := range a.rows {
		if row.id != id || a.gone[id] {
			continue
		}
		switch a.kind {
		case config.DebridAllDebrid:
			fmt.Fprint(w, wholeList(a.kind, "["+row.json(a.kind)+"]"))
		case config.DebridTorBox:
			fmt.Fprint(w, wholeList(a.kind, row.json(a.kind)))
		default:
			fmt.Fprint(w, row.json(a.kind))
		}
		return true
	}
	w.WriteHeader(noSuchItem[a.kind].status)
	fmt.Fprint(w, noSuchItem[a.kind].body)
	return true
}

func (a *findAccount) keep(s *Service) (KeepReceipt, error) {
	return s.AcquireForKeep(a.t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: a.kind != config.DebridTorBox || s.db != nil})) // TorBox: cached only without a database
}

// The account is searched row by row, the same for every provider, before an
// add and before the next one once its answer was lost. An item found is used
// or followed and is never that add's own. "Duplicate" is an answer: nothing
// was added, and nothing is searched. A row of another hash
// decides nothing, whatever cannot be read of it. A row that may be the wanted
// one and cannot be read stops the add, unless a usable row is found.
func TestKeepSearch(t *testing.T) {
	const odd, blank = `{"x":1}`, ""
	const idZero = "the wanted hash, id 0" // where an id is a number
	other := strings.Repeat("cd", 20)
	type want struct {
		id     string // "" is none
		before KeepOutcome
		adds   int
		after  KeepOutcome
	}
	added, lost := want{"", KeepReady, 1, KeepUncertain}, want{"", KeepUnsent, 0, KeepUncertain}
	holds := func(id string) want { return want{id, KeepReused, 0, KeepReady} }
	for _, tc := range []struct {
		name   string
		status int
		rows   []findRow
		want
	}{
		{"nothing there", 200, nil, added},
		{"another hash, odd state", 200, []findRow{{"5", other, odd}}, added},
		{"another hash, no id", 200, []findRow{{blank, other, "finished"}, {"6", keepHash(6), "finished"}}, added},
		{"another hash, failed", 200, []findRow{{"5", other, "failed"}}, added},
		{"finished", 200, []findRow{{"88", testHash, "finished"}}, holds("88")},
		{"finished after an odd row of another hash", 200, []findRow{{"5", other, odd}, {"88", testHash, "finished"}}, holds("88")},
		{"finished before an odd row of its own", 200, []findRow{{"88", testHash, "finished"}, {"5", testHash, odd}}, holds("88")},
		{"finished after an odd row of its own", 200, []findRow{{"5", testHash, odd}, {"88", testHash, "finished"}}, holds("88")},
		{"finished after a failed one", 200, []findRow{{"5", testHash, "failed"}, {"88", testHash, "finished"}}, holds("88")},
		{"finished before a failed one", 200, []findRow{{"88", testHash, "finished"}, {"5", testHash, "failed"}}, holds("88")},
		{"finished after a moving one", 200, []findRow{{"5", testHash, "moving"}, {"88", testHash, "finished"}}, holds("88")},
		{"failed only", 200, []findRow{{"5", testHash, "failed"}}, added},
		{"the wanted hash, odd state", 200, []findRow{{"5", testHash, odd}}, lost},
		{"the wanted hash, no id", 200, []findRow{{blank, testHash, "finished"}}, lost},
		{"the wanted hash, odd and failed", 200, []findRow{{"5", testHash, odd}, {"6", testHash, "failed"}}, lost},
		{"the wanted hash, a state it does not know", 200, []findRow{{"5", testHash, "new"}}, lost},
		{idZero, 200, []findRow{{"0", testHash, "finished"}}, lost},
		{"no hash", 200, []findRow{{"5", "", "finished"}}, lost},
		{"unreadable hash", 200, []findRow{{"5", "xyz", "finished"}}, lost},
		{"nothing there, in part", 206, nil, lost},
		{"finished, in part", 206, []findRow{{"88", testHash, "finished"}}, lost},
	} {
		for _, kind := range keepAdding {
			for _, answer := range []string{"", "duplicate", "lost"} {
				switch {
				case tc.name == idZero && kind != config.DebridTorBox && kind != config.DebridAllDebrid,
					answer == "duplicate" && kind != config.DebridTorBox && kind != config.DebridAllDebrid,
					answer == "" && kind == config.DebridTorBox: // it is not listed before an add
					continue
				}
				t.Run(kind+"/"+answer+"/"+tc.name, func(t *testing.T) {
					a := newFindAccount(t, kind, tc.rows...)
					a.status, a.answer, a.late = tc.status, answer, answer != ""
					s := keepAll(a.service(store.OpenTest(t), nil))
					r, err := a.keep(s)
					id, outcome, adds := tc.id, tc.before, tc.adds
					if answer != "" {
						outcome, adds = KeepUncertain, 1
						if answer == "duplicate" {
							outcome, id = KeepRejected, ""
						} else if tc.after == KeepReady && r.Outcome == KeepUncertain && r.ItemID == "" {
							// The next pass looks for what the lost answer named.
							a.clock.add(time.Hour)
							a.mu.Lock() // the lost answer's handler may still run
							a.lists = 0
							if kind == config.DebridTorBox {
								a.answer = "duplicate" // it does not take the hash twice
							}
							a.mu.Unlock()
							r, err = a.keep(s)
							if outcome = KeepReused; kind == config.DebridTorBox {
								outcome, id, adds = KeepRejected, "", 2
							}
							r.Sent = true
						}
					} else if outcome == KeepReady {
						id = "77"
					}
					if r.Outcome != outcome || int(a.adds.Load()) != adds || r.Sent != (adds > 0) || (id != "" || !r.Sent) && r.ItemID != id || answer == "duplicate" && !KeepHeld(err) {
						t.Errorf("%v, item %q, %d adds, want %v %q %d: %v", r.Outcome, r.ItemID, a.adds.Load(), outcome, id, adds, err)
					}
					if n := map[bool]int{true: 1, false: 2}[answer == ""]; a.lists > n {
						t.Errorf("the account was listed %d times", a.lists)
					}
				})
			}
		}
	}
}

// An id that Ether remembers is only a hint. When its item is gone or has
// failed for good, the memory of it is dropped and another item of the hash is
// used; without one the release is added, once. The account is listed at most
// once for it. An item that cannot be read leaves everything as it is; those
// rows, and an item that is gone from all but Offcloud, are guards.
func TestKeepRememberedItem(t *testing.T) {
	live := findRow{"88", testHash, "finished"}
	for _, kind := range keepAdding {
		for _, memory := range []string{"answer", "list", "cluster"} {
			for _, item := range []string{"gone", "failed", "odd"} {
				for _, another := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/another %t", kind, memory, item, another), func(t *testing.T) {
						a := newFindAccount(t, kind)
						one, two := a.nodes(memory == "cluster")
						keepAll(one)
						keepAll(two)
						a.rows = []findRow{{"66", testHash, "finished"}}
						if memory == "list" {
							if _, err := one.active()[0].p.Find(core.WithExplicitPlay(t.Context()), testHash); err != nil {
								t.Fatal(err)
							}
						} else {
							if kind == config.DebridTorBox {
								// Only a Play takes the item a duplicate names.
								a.answer = "duplicate"
								if _, err := one.Acquire(core.WithExplicitPlay(t.Context()), keepFilm()); err != nil {
									t.Fatal(err)
								}
							} else if r, err := a.keep(one); r.ItemID != "66" {
								t.Fatalf("the item was not found: %+v, %v", r, err)
							}
							a.clock.add(2 * listTTL)
						}
						sent := int(a.adds.Load())
						a.mu.Lock()
						a.lists, a.rows, a.answer = 0, nil, ""
						switch item {
						case "failed":
							a.rows = append(a.rows, findRow{"66", testHash, "failed"})
						case "odd":
							a.rows = append(a.rows, findRow{"66", testHash, `{"x":1}`})
						}
						if another {
							a.rows = append(a.rows, live)
						}
						a.mu.Unlock()
						r, err := a.keep(two)
						outcome, id, adds := KeepReady, "77", 1
						switch {
						case item == "odd":
							outcome, id, adds = KeepUnsent, "", 0
						case another && kind == config.DebridTorBox: // the add would answer "duplicate"
						case another:
							outcome, id, adds = KeepReused, "88", 0
						}
						if r.Outcome != outcome || int(a.adds.Load())-sent != adds || id != "" && r.ItemID != id {
							t.Errorf("%v, item %q, %d adds, want %v %q %d: %v", r.Outcome, r.ItemID, int(a.adds.Load())-sent, outcome, id, adds, err)
						}
						if a.lists > 1 {
							t.Errorf("the account was listed %d times", a.lists)
						}
					})
				}
			}
		}
	}
}

// A failed item of the hash says nothing about an add whose answer was lost:
// providers keep such rows. The hash is not added again within the send's
// window, a usable item that shows is used, and each pass lists the account
// once at most.
func TestKeepOlderFailedItem(t *testing.T) {
	for kind, answer := range map[string]string{config.DebridRealDebrid: "lost", config.DebridAllDebrid: "lost", config.DebridOffcloud: "lost"} {
		t.Run(kind, func(t *testing.T) {
			a := newFindAccount(t, kind, findRow{"5", testHash, "failed"})
			a.answer = answer
			s := keepAll(a.service(store.OpenTest(t), nil))
			for pass := range 3 {
				a.mu.Lock() // a lost answer's handler may still run
				if a.lists = 0; pass == 2 {
					a.rows = append(a.rows, findRow{"88", testHash, "finished"})
				}
				a.mu.Unlock()
				r, err := a.keep(s)
				if pass < 2 && (r.Outcome == KeepFailed || r.Outcome == KeepRejected || r.ItemID != "") || pass == 2 && r.ItemID != "88" ||
					a.adds.Load() != 1 || pass > 0 && a.lists > 1 {
					t.Errorf("pass %d: %v, item %q, %d adds, %d lists: %v", pass, r.Outcome, r.ItemID, a.adds.Load(), a.lists, err)
				}
				a.clock.add(listTTL + time.Second)
			}
		})
	}
}

// A remembered item that ended in a refusal of the release itself is not
// added again: the next one would end the same way. Status 8 is AllDebrid's
// "too large".
func TestKeepRememberedRefusal(t *testing.T) {
	a := newFindAccount(t, config.DebridAllDebrid)
	s := keepAll(a.service(store.OpenTest(t), nil))
	a.rows = []findRow{{"66", testHash, "finished"}}
	if r, err := a.keep(s); r.ItemID != "66" {
		t.Fatalf("the item was not found: %+v, %v", r, err)
	}
	a.rows[0].state = "8"
	if r, err := a.keep(s); r.Sent || a.adds.Load() != 0 || !errors.Is(err, ErrTooLarge) {
		t.Errorf("%v, %d adds: %v", r.Outcome, a.adds.Load(), err)
	}
}

// AllDebrid's share of moving magnets is a question of the upload: once it
// went out, the account is read for its item only. A state below 0 is not a
// known one and does not count as moving.
func TestKeepActiveShareIsForTheUpload(t *testing.T) {
	others := func(state string) (rows []findRow) {
		for i := range keepADActiveShare {
			rows = append(rows, findRow{strconv.Itoa(100 + i), keepHash(100 + i), state})
		}
		return rows
	}
	for _, tc := range []struct {
		name, state, answer string
		paced               bool
		adds                int32
	}{
		{"guard: moving", "moving", "", true, 0},
		{"below 0", "-1", "", false, 1},
		{"moving after the upload", "moving", "duplicate", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newFindAccount(t, config.DebridAllDebrid, others(tc.state)...)
			a.answer, a.late = tc.answer, tc.answer != ""
			if r, err := a.keep(keepAll(a.service(store.OpenTest(t), nil))); errors.Is(err, errKeepPaced) != tc.paced || a.adds.Load() != tc.adds {
				t.Errorf("%v, %d adds: %v", r.Outcome, a.adds.Load(), err)
			}
		})
	}
}

// An add reads the newest page of a large account and no more, whatever its
// size: an item on it is used, and an older one nobody here knows of does not
// keep the release from being added.
func TestKeepAddReadsTheNewestPage(t *testing.T) {
	for name, tc := range map[string]struct {
		total, at int // the wanted row's place, 0 for none
		pad       int // bytes added to each row
		outcome   KeepOutcome
	}{
		"empty":                         {0, 0, 0, KeepReady},
		"one page":                      {100, 0, 0, KeepReady},
		"last on the page":              {101, 100, 0, KeepReused},
		"first after the page":          {101, 101, 0, KeepReady},
		"more than one whole reading":   {20000, 0, 0, KeepReady},
		"far down":                      {20000, 9000, 0, KeepReady},
		"rows too large for a big page": {5000, 0, 1000, KeepReady},
		"on the page, rows too large":   {5000, 50, 1000, KeepReused},
	} {
		t.Run(name, func(t *testing.T) {
			a := newBigAccount(t, tc.total, tc.at, tc.pad)
			r, err := a.keep(keepAll(a.service(store.OpenTest(t), nil)))
			if r.Outcome != tc.outcome || (a.adds.Load() == 1) != (tc.outcome == KeepReady) || a.lists != 1 {
				t.Errorf("%v, %d adds, %d reads: %v", r.Outcome, a.adds.Load(), a.lists, err)
			}
		})
	}
}

// newBigAccount is a Real-Debrid account of total torrents, listed by pages.
func newBigAccount(t *testing.T, total, at, pad int) *findAccount {
	a := newFindAccount(t, config.DebridRealDebrid)
	if at > 0 {
		a.rows = []findRow{{strconv.Itoa(1000 + at), testHash, "finished"}}
	}
	intercept(t, a.lifecycleAccount, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/torrents" {
			return a.serve(w, r)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.lists++
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		a.pages = append(a.pages, fmt.Sprintf("%d@%d", limit, offset))
		var rows []string
		for i := offset + 1; i <= min(offset+limit, total); i++ {
			hash := fmt.Sprintf("%040x", i)
			if i == at {
				hash = testHash
			}
			rows = append(rows, fmt.Sprintf(`{"id":"%d","hash":"%s","status":"downloaded","filename":"%s"}`, 1000+i, hash, strings.Repeat("x", pad)))
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
		fmt.Fprint(w, "["+strings.Join(rows, ",")+"]")
		return true
	})
	return a
}

// Real-Debrid's own steps between the add and the file: a selection answered
// in part made nothing certain, and an odd answer once the files were selected
// decides nothing either. A selection answers 204 with no body. The rows named
// guard held before the one rule for answers in part.
func TestKeepSelectedThenOdd(t *testing.T) {
	const video = `{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":1}`
	info := func(status, files, links string) string {
		return `{"id":"77","hash":"` + testHash + `","status":` + status + `,"files":` + files + `,"links":` + links + `}`
	}
	for _, tc := range []struct {
		name     string
		selected int
		status   int
		body     string
		want     KeepOutcome
	}{
		{"guard: whole", 204, 200, info(`"downloaded"`, "["+video+"]", `["https://rd.example/film"]`), KeepReady},
		{"selection in part", 206, 200, info(`"downloaded"`, "["+video+"]", `["https://rd.example/film"]`), KeepUncertain},
		{"guard: finished, in part", 204, 206, info(`"downloaded"`, "["+video+"]", `["https://rd.example/film"]`), KeepUncertain},
		{"finished, no links", 204, 200, info(`"downloaded"`, "["+video+"]", `[]`), KeepPending},
		{"finished, odd files", 204, 200, info(`"downloaded"`, "["+video+",null]", `["https://rd.example/film"]`), KeepPending},
		{"finished, nothing selected", 204, 200, info(`"downloaded"`, `[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":0}]`, `[]`), KeepPending},
		{"guard: a state it does not know", 204, 200, info(`"new"`, "["+video+"]", `["https://rd.example/film"]`), KeepUncertain},
		{"guard: dead", 204, 200, info(`"dead"`, "[]", "[]"), KeepFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newFindAccount(t, config.DebridRealDebrid)
			selected := false
			intercept(t, a.lifecycleAccount, func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/torrents/selectFiles/77":
					selected = true
					w.WriteHeader(tc.selected)
				case "/torrents/info/77":
					if !selected {
						fmt.Fprint(w, info(`"waiting_files_selection"`, `[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":0}]`, "[]"))
						return true
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				default:
					return a.serve(w, r)
				}
				return true
			})
			r, err := a.keep(keepAll(a.service(store.OpenTest(t), nil)))
			if !selected || r.Outcome != tc.want || r.ItemID != "77" || a.adds.Load() != 1 || tc.want != KeepFailed && a.removes.Load() != 0 {
				t.Errorf("selected %t, %v, item %q, %d adds, %d deletes, want %v: %v", selected, r.Outcome, r.ItemID, a.adds.Load(), a.removes.Load(), tc.want, err)
			}
		})
	}
}

// A file's link on Offcloud comes from its file list, which Keep reads whole
// or not at all: the entry that cannot be read may be the wanted file. Play
// takes the entries it can read.
func TestKeepOffcloudLinkReadsAWholeList(t *testing.T) {
	p := newOffcloud(testKey, keepReadOptions(func(*http.Request) (int, string) {
		return 200, `[{"id":"1","path":"Film.mkv","size":2000000000,"url":"https://cdn.example/film"},{"size":5}]`
	}))
	h := Handle{TorrentID: "88", FileID: "1", Path: "Film.mkv", Size: 2000000000}
	ctx := context.WithValue(core.WithKeepAdd(t.Context()), keepTicketKey{}, &keepTicket{hash: testHash})
	if dl, err := p.Link(ctx, h); !errors.Is(err, ErrListIncomplete) {
		t.Errorf("Keep: %q, %v", dl.URL, err)
	}
	if dl, err := p.Link(core.WithExplicitPlay(t.Context()), h); dl.URL == "" || err != nil {
		t.Errorf("Play: %q, %v", dl.URL, err)
	}
}

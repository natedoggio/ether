package match

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// The add, its file selection and the binding choose from one checked list
// of the item's files (debrid.KeepChoose): what the binding refuses is
// never selected, at the add or at a resumed selection, and what is
// selected binds. An add whose item has a list Keep refuses is closed and
// the next release has its turn. TorBox takes no selection, and can serve an
// item as one archive of its files: that is no list Keep can use.
func TestOneFileList(t *testing.T) {
	const other = "Signal.S01E03.mkv"
	const archive = "served as one archive"
	many := []string{member}
	for i := range 4096 {
		many = append(many, fmt.Sprintf("extra/%d.txt", i))
	}
	for _, tc := range []struct {
		name  string
		files []string
		binds bool
	}{
		{"a pack", []string{member, other}, true},
		{"a leading slash and backslashes", []string{`/Signal\\` + member, `Signal/` + other}, true},
		{"the chosen path twice", []string{member, member}, false},
		{"the chosen path twice, written differently", []string{"Signal/" + member, `Signal\\` + member}, false},
		{"another path twice", []string{member, other, other}, false},
		{"a sidecar twice", []string{member, "readme.txt", "/readme.txt"}, false},
		{"a path that reads as a link", []string{member, "https://host/" + other}, false},
		{"an empty path", []string{member, "/"}, false},
		{"a path too long", []string{member, strings.Repeat("a", 1025)}, false},
		{"too many files", many, false},
		{archive, []string{member}, false},
	} {
		for _, at := range []string{"the add", "a resumed selection", "TorBox"} {
			if tc.name == archive && at != "TorBox" {
				continue
			}
			t.Run(tc.name+", "+at, func(t *testing.T) {
				account := &ownAccount{answer: "normal"}
				var o *ownRun
				torbox := &tbItems{now: func() time.Time { return o.now() }}
				if at == "TorBox" {
					o = newOwnRunOn(t, account, torbox, 2)
					o.kind, torbox.files = config.DebridTorBox, account.files
					if tc.name == archive {
						torbox.zipped = rankedHash(0)
					}
					o.restart(t)
				} else {
					o = newOwnRun(t, account, 2)
				}
				account.files[rankedHash(0)] = tc.files
				o.step(t, at == "a resumed selection")
				if at == "a resumed selection" {
					// The selection is lost with the process: the item waits again.
					account.statuses[0], account.selects = "waiting_files_selection", nil
				}
				o.drive(t, 24*time.Hour)
				b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
				if len(b) != 1 || b[0].HoldID == 0 {
					t.Fatalf("nothing bound: job %+v, open %+v", o.j, o.open(t))
				}
				bound := must(o.s.Store.AllRoutes(t.Context(), b[0].HoldID))[0].ItemID
				if want := map[bool]string{true: "77", false: "78"}[tc.binds]; bound != want || at != "TorBox" && slices.Contains(account.selects, "77") != tc.binds || torbox.removed != 0 || !tc.binds && !keep.Spent(o.j.Attempts, "r000", rankedHash(0)) {
					t.Fatalf("bound %s, selected %v, added %v, job %+v", bound, account.selects, torbox.hashes, o.j)
				}
			})
		}
	}
}

// tbItems is a TorBox account whose adds finish at once.
type tbItems struct {
	hashes []string // by item: 77, 78, ...
	asked  []string // by add request; one for a hash it holds is a duplicate
	files  map[string][]string
	zipped string // the content served as one archive of its files
	// readyAt and nextAt are when the first item and a later one have
	// finished, failing whether the request for one item fails, and moving
	// whether it answers that the item has not finished.
	readyAt, nextAt time.Time
	failing         func() bool
	moving          bool
	now             func() time.Time
	removed         int
}

func (a *tbItems) RoundTrip(r *http.Request) (*http.Response, error) {
	row := func(n int, detail bool) string {
		var files []string
		for i, name := range a.files[a.hashes[n]] {
			files = append(files, fmt.Sprintf(`{"id":%d,"name":"%s","size":1000000000,"zipped":false}`, i, name))
		}
		if a.hashes[n] == a.zipped {
			files = []string{fmt.Sprintf(`{"id":0,"name":"%s","size":1000000000,"zipped":true}`, member)}
		}
		if !detail {
			files = nil
		}
		readyAt := a.readyAt
		if n > 0 {
			readyAt = a.nextAt
		}
		ready := !a.now().Before(readyAt) && !(detail && a.moving)
		return fmt.Sprintf(`{"id":%d,"hash":"%s","created_at":"%s","download_present":%t,"download_finished":%t,"download_state":"downloading","files":[%s]}`, 77+n, a.hashes[n], a.now().UTC().Format(time.RFC3339), ready, ready, strings.Join(files, ","))
	}
	body, n := "", 0
	switch r.URL.Path {
	case "/user/me":
		body = `{"success":true,"data":{"email":"owner","plan":1}}`
	case "/queued/getqueued":
		body = `{"success":true,"data":[]}`
	case "/torrents/checkcached":
		body = `{"success":true,"data":{}}`
	case "/torrents/createtorrent":
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		_, hash, _ := strings.Cut(r.FormValue("magnet"), "btih:")
		hash = strings.ToLower(hash[:40])
		if a.asked = append(a.asked, hash); slices.Contains(a.hashes, hash) {
			body = `{"success":false,"error":"DUPLICATE_ITEM","detail":"duplicate"}`
			break
		}
		a.hashes = append(a.hashes, hash)
		body = fmt.Sprintf(`{"success":true,"data":{"torrent_id":%d}}`, 76+len(a.hashes))
	case "/torrents/mylist":
		if id := r.URL.Query().Get("id"); id != "" {
			if a.failing != nil && a.failing() {
				return &http.Response{Request: r, StatusCode: 503, Header: http.Header{}, Body: http.NoBody}, nil
			}
			_, _ = fmt.Sscan(id, &n)
			body = `{"success":true,"data":` + row(n-77, true) + `}`
			break
		}
		var rows []string
		for n := range a.hashes {
			rows = append(rows, row(n, false))
		}
		body = `{"success":true,"data":[` + strings.Join(rows, ",") + `]}`
	case "/torrents/requestdl":
		body = `{"success":true,"data":"https://cdn.example/file"}`
	case "/torrents/controltorrent":
		a.removed++
		body = `{"success":true,"data":null}`
	default:
		return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL)
	}
	h := http.Header{"Date": {a.now().UTC().Format(http.TimeFormat)}}
	return &http.Response{Request: r, StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// An item that has finished, and whose file list the provider answers
// incomplete, is read again: its add ends a day after the send at the
// earliest, once such an answer was seen six hours before, and never on
// answers that failed. The item then holds the title no longer, is not
// removed, and is a match like any other once its files are known.
func TestUnlistedItemEnds(t *testing.T) {
	const day = 24 * time.Hour
	const never = 1000 * time.Hour
	// On PostgreSQL (TestOwnItem) each row runs for one kind of job in turn.
	onPostgres := os.Getenv(store.TestPostgresEnv) != ""
	for l, list := range []struct {
		name, kind string
		files      []string
		late       bool // only an item read later answers so
	}{
		{name: "TorBox, no files", kind: config.DebridTorBox},
		{name: "TorBox, a file without a name", kind: config.DebridTorBox, files: []string{member, ""}},
		{name: "Real-Debrid, no file selected", kind: config.DebridRealDebrid, late: true},
	} {
		for n, tc := range []struct {
			name    string
			crash   bool          // the process ends at the add: the item is read later
			ready   time.Duration // when the item has finished
			listed  time.Duration // when its files are known; 0 never
			failing [2]time.Duration
			moving  bool          // from the send on, or once the add has ended
			ends    time.Duration // the add ends within the hour from then on; 0 it binds, <0 neither
		}{
			{name: "never listed", ends: day},
			{name: "never listed, read later", crash: true, ends: day},
			{name: "listed after two hours", listed: 2 * time.Hour},
			{name: "listed after 23 hours", crash: true, listed: 23 * time.Hour},
			{name: "listed once the next release was sent", crash: true, listed: day + 2*time.Hour, ends: day},
			{name: "finished after 30 hours, never listed", ready: 30 * time.Hour, ends: 36 * time.Hour},
			{name: "finished after 30 hours, listed after 33", ready: 30 * time.Hour, listed: 33 * time.Hour},
			{name: "only answers that it has not finished", crash: true, moving: true, ends: -1},
			{name: "never listed, then answers that it has not finished", crash: true, moving: true, ends: day},
			{name: "only answers that failed", crash: true, failing: [2]time.Duration{0, never}, ends: -1},
			{name: "answers failed from the second hour to the third day", failing: [2]time.Duration{time.Hour, 3 * day}, ends: 3 * day},
			{name: "answers failed until the third day", crash: true, failing: [2]time.Duration{0, 3 * day}, ends: 3*day + 6*time.Hour},
		} {
			rd := list.kind == config.DebridRealDebrid
			if list.late && !tc.crash && tc.ready == 0 || rd && (tc.ready > 0 || tc.failing[1] > 0 || tc.moving) {
				continue
			}
			for _, picked := range []bool{false, true} {
				if onPostgres && picked != ((l+n)%2 == 1) {
					continue
				}
				t.Run(fmt.Sprintf("%s, %s, picked %v", list.name, tc.name, picked), func(t *testing.T) {
					t.Parallel()
					account := &ownAccount{answer: "normal"}
					var o *ownRun
					items := &tbItems{now: func() time.Time { return o.now() }, readyAt: executionTime.Add(tc.ready)}
					items.failing = func() bool {
						at := o.now().Sub(executionTime)
						return at >= tc.failing[0] && at < tc.failing[1]
					}
					if rd {
						o = newOwnRun(t, account, 2)
					} else {
						o = newOwnRunOn(t, account, items, 2)
						o.kind, items.files = list.kind, account.files
						o.restart(t)
					}
					sent := func() []string {
						if rd {
							return account.sends
						}
						return items.hashes
					}
					if picked {
						o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					}
					files := account.files[rankedHash(0)]
					if !rd {
						account.files[rankedHash(0)] = list.files
					}
					o.step(t, tc.crash)
					account.files[rankedHash(0)] = list.files // Real-Debrid finished it by its files
					if open := o.open(t); !tc.crash && (len(open) != 1 || open[0].ItemID != "77" || !open[0].Charged) {
						t.Fatalf("the answer named its item, and the open add is %+v", open)
					}
					// run goes on until the first add is over or for so long
					// after its send, and reports whether it is still open.
					run := func(until time.Duration) bool {
						for end := executionTime.Add(until); ; o.advance(t) {
							if open := o.open(t); len(open) == 0 || open[0].ReleaseID != "r000" {
								return false
							}
							if o.due(t).After(end) {
								o.setNow(end)
								return true
							}
						}
					}
					bound, sends := "77", 1
					items.moving = tc.moving && tc.ends < 0
					if tc.ends < 0 {
						if !run(5 * day) {
							t.Fatalf("answers that failed ended the add: %+v", o.j)
						}
						return
					}
					if tc.ends > 0 {
						if !run(tc.ends) {
							t.Fatalf("over after %v: %+v", o.now().Sub(executionTime), o.j)
						}
						if tc.listed > 0 {
							items.nextAt = executionTime.Add(tc.listed + 10*time.Hour)
						}
						if run(tc.ends + time.Hour) {
							t.Fatalf("still open after %v: %+v", o.now().Sub(executionTime), o.j)
						}
						if !keep.Spent(o.j.Attempts, "r000", rankedHash(0)) {
							t.Fatalf("not spent: %+v", o.j)
						}
						bound, sends = "78", 2
						if tc.moving && !picked {
							// Its files are not known to be missing: it holds the title.
							items.moving = true
							for end := o.now().Add(5 * time.Hour); !o.due(t).After(end); {
								o.advance(t)
							}
							if len(sent()) != 1 {
								t.Fatalf("sent %v", sent())
							}
							items.moving = false
						}
						if tc.listed > 0 {
							for end := executionTime.Add(tc.listed); !o.due(t).After(end) && o.j.Status != keep.JobDone && o.j.Status != keep.JobFailed; {
								o.advance(t)
							}
						}
					} else if !run(tc.listed) {
						t.Fatalf("over after %v: %+v", o.now().Sub(executionTime), o.j)
					}
					if tc.listed > 0 {
						account.files[rankedHash(0)] = files
					}
					o.drive(t, 12*time.Hour)
					if picked && sends == 2 {
						if o.j.Status != keep.JobFailed || len(sent()) != 1 || items.removed != 0 {
							t.Fatalf("sent %v, job %+v", sent(), o.j)
						}
						return
					}
					b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
					if o.j.Status != keep.JobDone || len(sent()) != sends || items.removed != 0 || len(b) != 1 || b[0].HoldID == 0 {
						t.Fatalf("sent %v, removed %d, job %+v, open %+v", sent(), items.removed, o.j, o.open(t))
					}
					if r := must(o.s.Store.AllRoutes(t.Context(), b[0].HoldID)); len(r) != 1 || r[0].ItemID != bound {
						t.Fatalf("bound %+v, want %s", r, bound)
					}
				})
			}
		}
	}
}

// unlistedRun is a TorBox job whose first add has finished with no files.
func unlistedRun(t *testing.T, releases int) (*ownRun, *tbItems) {
	t.Helper()
	account := &ownAccount{answer: "normal"}
	var o *ownRun
	items := &tbItems{now: func() time.Time { return o.now() }}
	o = newOwnRunOn(t, account, items, releases)
	o.kind, items.files = config.DebridTorBox, account.files
	o.restart(t)
	account.files[rankedHash(0)] = nil
	o.step(t, false)
	return o, items
}

// While the files of its finished item are not listed the job goes on
// waiting for it, whenever it runs and also when its pick has left the
// search, and binds it once they are.
func TestUnlistedItemIsFollowed(t *testing.T) {
	for _, picked := range []bool{false, true} {
		o, items := unlistedRun(t, 2)
		if picked {
			o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
		}
		for o.open(t)[0].State != keep.DispatchUnlisted {
			o.advance(t)
		}
		if picked {
			o.s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return nil, nil }
		}
		o.step(t, false)
		if open := o.open(t); len(open) != 1 || open[0].State != keep.DispatchUnlisted || len(items.hashes) != 1 || picked && o.j.Outcome != keep.JobDownloading {
			t.Fatalf("open %+v, sent %v, job %+v", open, items.hashes, o.j)
		}
		items.files[rankedHash(0)] = []string{member}
		o.step(t, false)
		if o.j.Status != keep.JobDone || len(o.open(t)) != 0 || len(items.hashes) != 1 {
			t.Fatalf("open %+v, sent %v, job %+v", o.open(t), items.hashes, o.j)
		}
	}
}

// So is the item of an add whose answer was lost with the process: a job that
// runs before the first reading neither ends nor sends again. Another release's
// copy that has come to the account meanwhile, and that only a search can find,
// is bound once that add is given up, and nothing more is sent.
func TestUnlistedItemOfLostAnswer(t *testing.T) {
	for _, tc := range []struct {
		name          string
		picked, other bool
		bound         string
	}{{"automatic", false, false, "77"}, {"picked", true, false, "77"}, {"another copy", false, true, "78"}} {
		t.Run(tc.name, func(t *testing.T) {
			account := &ownAccount{answer: "normal"}
			var o *ownRun
			items := &tbItems{now: func() time.Time { return o.now() }}
			o = newOwnRunOn(t, account, items, 2)
			o.kind, items.files = config.DebridTorBox, account.files
			o.restart(t)
			account.files[rankedHash(0)] = nil
			if tc.picked {
				o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
			}
			o.step(t, true)
			if tc.other {
				items.hashes = append(items.hashes, rankedHash(1))
			}
			o.step(t, false)
			if !tc.other {
				if open := o.open(t); len(open) != 1 || open[0].ItemID != "" || o.j.Status != keep.JobParked || len(items.asked) != 1 {
					t.Fatalf("open %+v, job %+v", open, o.j)
				}
				items.files[rankedHash(0)] = []string{member}
			}
			if tc.other {
				// Nobody is asked while the add is open, so nothing knows that the other one is there.
				o.drive(t, keep.StopLimit-time.Hour)
				if open := o.open(t); len(open) != 1 || o.j.Status != keep.JobParked || len(items.asked) != 1 || must(o.s.Store.Bindings(t.Context(), o.j.KeepID))[0].HoldID != 0 {
					t.Fatalf("open %+v, sent %v, job %+v", open, items.asked, o.j)
				}
				o.drive(t, 2*time.Hour) // the add is over a day after it was sent
			} else {
				o.drive(t, 24*time.Hour)
			}
			b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
			if o.j.Status != keep.JobDone || len(items.asked) != 1 || len(b) != 1 || b[0].HoldID == 0 {
				t.Fatalf("sent %v, job %+v", items.asked, o.j)
			}
			if r := must(o.s.Store.AllRoutes(t.Context(), b[0].HoldID)); len(r) != 1 || r[0].ItemID != tc.bound {
				t.Fatalf("bound %+v, want %s", r, tc.bound)
			}
		})
	}
}

// Files selected at the provider end the stop of a selection, also when the
// finished item's files are not listed.
func TestUnlistedItemEndsStop(t *testing.T) {
	account := &ownAccount{answer: "normal"}
	o := newOwnRun(t, account, 2)
	account.files[rankedHash(0)] = nil
	o.step(t, false)
	if o.j.SelectionStop == "" {
		t.Fatalf("no stop: %+v", o.j)
	}
	account.statuses[0] = "downloaded"
	for o.open(t)[0].State != keep.DispatchUnlisted {
		o.advance(t)
	}
	if o.j.SelectionStop != "" || o.j.Park != "" || o.j.WaitUntil.Sub(o.now()) > time.Hour {
		t.Fatalf("still stopped: %+v", o.j)
	}
}

// An item that was on the account before, and whose files the provider
// answers incomplete, does not hold the title: its release is not added
// there, which could only name the same item, the next release has its turn,
// and the item is a match like any other once its files are known. An item
// the matcher's listing showed too late costs no add either. An answer
// that failed says nothing: the title waits.
func TestUnlistedItemFromBefore(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name, kind string
		files      []string
		late       bool // the matcher's first listing does not show the item
	}{
		{name: "Real-Debrid, no file selected", kind: config.DebridRealDebrid},
		{name: "Real-Debrid, no file selected, listed late", kind: config.DebridRealDebrid, late: true},
		{name: "TorBox, no files", kind: config.DebridTorBox},
		{name: "TorBox, no files, listed late", kind: config.DebridTorBox, late: true},
		{name: "TorBox, a file without a name", kind: config.DebridTorBox, files: []string{member, ""}},
		{name: "Debrid-Link, one archive", kind: config.DebridDebridLink},
	} {
		// start is a job whose first release is item 77, before its first run.
		start := func(t *testing.T, releases, held int) (o *ownRun, items *tbItems, sent func() []string, list func()) {
			account := &ownAccount{answer: "normal"}
			items = &tbItems{now: func() time.Time { return o.now() }}
			zipped := true
			var transport http.RoundTripper = items
			switch tc.kind {
			case config.DebridRealDebrid:
				transport = account
			case config.DebridDebridLink:
				transport = providerTransport(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodGet {
						return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL)
					}
					body := `{"success":true,"value":{"username":"owner","accountType":1}}`
					if r.URL.Path == "/seedbox/list" {
						var rows []string
						for i := range held {
							if id := r.URL.Query().Get("ids"); id == "" || id == fmt.Sprint(77+i) {
								rows = append(rows, fmt.Sprintf(`{"id":"%d","hashString":"%s","status":100,"downloadPercent":100,"isZip":%t,"files":[{"id":"1","name":"%s","size":1000000000,"downloadPercent":100,"downloadUrl":"https://cdn.example/file"}]}`, 77+i, rankedHash(i), zipped && i == 0, member))
							}
						}
						body = `{"success":true,"value":[` + strings.Join(rows, ",") + `]}`
					}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
			}
			for i := range held {
				items.hashes, account.hashes, account.statuses = append(items.hashes, rankedHash(i)), append(account.hashes, rankedHash(i)), append(account.statuses, "downloaded")
			}
			o = newOwnRunOn(t, account, transport, releases)
			o.kind, items.files = tc.kind, account.files
			o.restart(t)
			account.files[rankedHash(0)] = tc.files
			if read, late := o.s.Inventories, tc.late; late {
				o.s.Inventories = func(ctx context.Context) []debrid.KeepInventory {
					a := read(ctx)
					if late {
						late = false
						delete(a[0].Items, rankedHash(0))
					}
					return a
				}
			}
			sent = func() []string {
				if tc.kind == config.DebridRealDebrid {
					return account.sends
				}
				return items.asked
			}
			return o, items, sent, func() { account.files[rankedHash(0)], zipped = []string{member}, false }
		}
		bound := func(t *testing.T, o *ownRun, item string) {
			t.Helper()
			b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
			if o.j.Status != keep.JobDone || len(b) != 1 || b[0].HoldID == 0 {
				t.Fatalf("nothing bound: job %+v, open %+v", o.j, o.open(t))
			}
			if r := must(o.s.Store.AllRoutes(t.Context(), b[0].HoldID)); len(r) != 1 || r[0].ItemID != item {
				t.Fatalf("bound %+v, want %s", r, item)
			}
		}
		adds := tc.kind != config.DebridDebridLink
		t.Run(tc.name+", the next release is held", func(t *testing.T) {
			o, items, sent, _ := start(t, 2, 2)
			o.step(t, false)
			bound(t, o, "78")
			if len(sent()) != 0 || items.removed != 0 {
				t.Fatalf("sent %v, removed %d", sent(), items.removed)
			}
		})
		t.Run(tc.name+", the next release is added", func(t *testing.T) {
			if !adds {
				t.Skip("no Keep add is sent to such an account")
			}
			o, items, sent, _ := start(t, 2, 1)
			o.drive(t, 2*day)
			bound(t, o, "78")
			if !slices.Equal(sent(), []string{rankedHash(1)}) || items.removed != 0 {
				t.Fatalf("sent %v, removed %d", sent(), items.removed)
			}
			if o.now().Sub(executionTime) > time.Hour {
				t.Fatalf("only after %v", o.now().Sub(executionTime))
			}
		})
		t.Run(tc.name+", no other release, listed on the fourth day", func(t *testing.T) {
			o, items, sent, list := start(t, 1, 1)
			o.drive(t, 3*day)
			if len(sent()) != 0 || len(o.open(t)) != 0 || o.j.Outcome == keep.JobDownloading || items.removed != 0 {
				t.Fatalf("sent %v, open %+v, job %+v", sent(), o.open(t), o.j)
			}
			list()
			o.drive(t, 10*day)
			bound(t, o, "77")
			if len(sent()) != 0 {
				t.Fatalf("sent %v", sent())
			}
		})
		t.Run(tc.name+", picked", func(t *testing.T) {
			o, _, sent, _ := start(t, 2, 1)
			o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
			o.drive(t, 2*day)
			if len(sent()) != 0 || len(o.open(t)) != 0 || adds != (o.j.Status == keep.JobFailed) {
				t.Fatalf("sent %v, open %+v, job %+v", sent(), o.open(t), o.j)
			}
		})
	}
	t.Run("answers that failed", func(t *testing.T) {
		account := &ownAccount{answer: "normal"}
		var o *ownRun
		items := &tbItems{now: func() time.Time { return o.now() }, hashes: []string{rankedHash(0)}, failing: func() bool { return true }}
		o = newOwnRunOn(t, account, items, 2)
		o.kind, items.files = config.DebridTorBox, account.files
		o.restart(t)
		o.drive(t, 2*day)
		if len(items.asked) != 0 || o.j.Status == keep.JobDone {
			t.Fatalf("sent %v, job %+v", items.asked, o.j)
		}
	})
}

package match

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// openAccount is an account of any provider Keep adds to. Each accepted add
// makes the next item: 77, 78, ... Item 77 is the one whose answers go wrong;
// a later one has finished and answers well.
type openAccount struct {
	kind   string
	hashes []string
	asked  []string // by add request
	state  string   // of item 77: moving, waiting (Real-Debrid) or finished
	// lost: the first add gets no answer. unnamed: whole answers about item 77
	// do not name it; noFiles: they name it, with null where its files belong.
	// noHash: they name it without the hash of its torrent.
	lost, unnamed, noFiles, noHash bool
	hidden                         bool // the account does not list item 77
	// From the first add on: odd, it lists a row nobody can read, and one more;
	// part, its whole list always comes in part.
	odd, part bool
	unlisted  int  // the status of the whole list, 0 its own (TorBox)
	queue     bool // TorBox's queue has an entry, as with unlisted
	held      bool // an add of a hash it has is a duplicate
	refused   int  // the status of every answer; 0 none
	addsOnly  bool // no, only of the answers to an add, which is not made
	failing   bool // every request fails
	readings  int  // whole readings: each asks for the account's name
	removed   []string
}

func (a *openAccount) item(id string) (n int, state string) {
	if _, err := fmt.Sscan(id, &n); err != nil || n < 77 || n-77 >= len(a.hashes) {
		return -1, ""
	}
	if n -= 77; n == 0 {
		return n, a.state
	}
	return n, "finished"
}

func (a *openAccount) row(n int, state string) string {
	pick := func(moving, waiting, finished string) string {
		return map[string]string{"moving": moving, "waiting": waiting, "finished": finished}[state]
	}
	switch a.kind {
	case config.DebridRealDebrid:
		return fmt.Sprintf(`"id":"%d","hash":"%s","status":"%s","bytes":1000000000,"progress":100`, 77+n, a.hashes[n], pick("downloading", "waiting_files_selection", "downloaded"))
	case config.DebridAllDebrid:
		return fmt.Sprintf(`"id":%d,"hash":"%s","statusCode":%s`, 77+n, a.hashes[n], pick("1", "", "4"))
	case config.DebridTorBox:
		done := state == "finished"
		return fmt.Sprintf(`"id":%d,"hash":"%s","download_state":"%s","download_present":%t,"download_finished":%t`, 77+n, a.hashes[n], pick("downloading", "", "completed"), done, done)
	}
	return fmt.Sprintf(`"requestId":"%d","originalLink":"magnet:?xt=urn:btih:%s","status":"%s"`, 77+n, a.hashes[n], pick("downloading", "", "downloaded"))
}

func (a *openAccount) list(newest bool) (string, int) {
	var rows []string
	for n := range a.hashes {
		if n == 0 && a.hidden {
			continue
		}
		_, state := a.item(fmt.Sprint(77 + n))
		rows = append(rows, "{"+a.row(n, state)+"}")
	}
	if a.odd && !newest && len(a.asked) > 0 { // past the newest page, where the list has pages
		other := map[string]string{
			config.DebridRealDebrid: `{"id":"5","hash":%s,"status":"downloading"}`,
			config.DebridAllDebrid:  `{"id":5,"hash":%s,"statusCode":1}`,
			config.DebridTorBox:     `{"id":5,"hash":%s,"download_state":"downloading"}`,
			config.DebridOffcloud:   `{"requestId":"5","originalLink":%s,"status":"downloading"}`,
		}[a.kind]
		hash := strings.Repeat("e", 40)
		if a.kind == config.DebridOffcloud {
			hash = "magnet:?xt=urn:btih:" + hash
		}
		rows = append(rows, fmt.Sprintf(other, "7"), strings.Replace(fmt.Sprintf(other, `"`+hash+`"`), "5", "6", 1))
	}
	return "[" + strings.Join(rows, ",") + "]", len(rows)
}

func (a *openAccount) cut(code *int) {
	if a.part && len(a.asked) > 0 {
		*code = http.StatusPartialContent
	}
}

func (a *openAccount) RoundTrip(r *http.Request) (*http.Response, error) {
	if a.failing {
		return nil, errors.New("connection lost")
	}
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(b)))
	}
	if p := r.URL.Path; r.Method == http.MethodDelete || p == "/v4/magnet/delete" || strings.HasPrefix(p, "/cloud/remove") || strings.HasPrefix(p, "/torrents/control") || strings.HasPrefix(p, "/queued/control") {
		a.removed = append(a.removed, r.Method+" "+p)
	}
	code, h := 200, http.Header{}
	if a.unlisted != 0 && len(a.asked) > 0 && r.URL.Path == "/torrents/mylist" && r.URL.Query().Get("id") == "" {
		if a.unlisted == http.StatusTooManyRequests {
			h.Set("Retry-After", "60")
		}
		return &http.Response{Request: r, StatusCode: a.unlisted, Header: h, Body: io.NopCloser(strings.NewReader(`{"success":false,"error":"BAD_TOKEN","detail":"x","data":null}`))}, nil
	}
	asked, hashes := len(a.asked), a.hashes
	body, err := a.answer(r, &code, h)
	if a.refused != 0 && err == nil && (!a.addsOnly || len(a.asked) > asked) {
		a.hashes = hashes
		code, body = a.refused, map[string]string{
			config.DebridRealDebrid: `{"error":"bad_token","error_code":8}`,
			config.DebridAllDebrid:  `{"status":"error","error":{"code":"AUTH_BAD_APIKEY","message":"x"}}`,
			config.DebridTorBox:     `{"success":false,"error":"BAD_TOKEN","detail":"x","data":null}`,
			config.DebridOffcloud:   `{"error":"Unauthorized"}`,
		}[a.kind]
	}
	if err != nil {
		return nil, err
	}
	return &http.Response{Request: r, StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func (a *openAccount) answer(r *http.Request, code *int, h http.Header) (string, error) {
	raw := func() string { b, _ := io.ReadAll(r.Body); return string(b) }
	path, id := r.URL.Path, r.URL.Query().Get("id")
	add := func() (id int, held bool, err error) {
		text := raw()
		if a.kind == config.DebridTorBox {
			if _, rest, ok := strings.Cut(text, "btih:"); ok {
				text = "btih:" + rest
			}
		}
		text = strings.ReplaceAll(text, "btih%3A", "btih:")
		_, hash, ok := strings.Cut(text, "btih:")
		if !ok || len(hash) < 40 {
			return 0, false, fmt.Errorf("an add without a hash: %s", text)
		}
		hash = strings.ToLower(hash[:40])
		a.asked = append(a.asked, hash)
		if a.held && slices.Contains(a.hashes, hash) {
			return 0, true, nil
		}
		a.hashes = append(a.hashes, hash)
		if a.lost && len(a.asked) == 1 {
			return 0, false, errors.New("connection lost")
		}
		return 76 + len(a.hashes), false, nil
	}
	// about answers one read of an item: files is its own list, as named by
	// what the provider calls it.
	about := func(id, none, null, format string) string {
		n, state := a.item(id)
		if n < 0 || n == 0 && a.unnamed {
			return none
		}
		if n == 0 && a.noHash {
			return strings.Replace(fmt.Sprintf(format, a.row(n, state)), `"hash":"`+a.hashes[n]+`"`, `"hash":null`, 1)
		}
		if n == 0 && a.noFiles && state == "finished" {
			return fmt.Sprintf(null, a.row(n, state))
		}
		return fmt.Sprintf(format, a.row(n, state))
	}
	switch a.kind {
	case config.DebridRealDebrid:
		switch {
		case path == "/user":
			a.readings++
			return `{"username":"owner","type":"premium"}`, nil
		case path == "/torrents/addMagnet":
			id, held, err := add()
			if held {
				*code = 409
				return `{"error":"torrent_already_active","error_code":33}`, nil
			}
			*code = 201
			return fmt.Sprintf(`{"id":"%d"}`, id), err
		case path == "/torrents":
			newest := r.URL.Query().Get("limit") == "100"
			body, n := a.list(newest)
			if !newest {
				a.cut(code)
			}
			h.Set("X-Total-Count", fmt.Sprint(n))
			return body, nil
		case strings.HasPrefix(path, "/torrents/info/"):
			id := strings.TrimPrefix(path, "/torrents/info/")
			selected, links := 0, ""
			if _, state := a.item(id); state == "finished" {
				selected, links = 1, `"https://rd.example/file"`
			}
			return about(id, `{}`, `{%s,"files":null,"links":null}`, `{%s,"files":[{"id":1,"path":"/`+member+`","bytes":1000000000,"selected":`+fmt.Sprint(selected)+`}],"links":[`+links+`]}`), nil
		case strings.HasPrefix(path, "/torrents/selectFiles/"):
			if strings.HasSuffix(path, "/77") {
				a.state = "finished"
			}
			*code = 204
			return "", nil
		case path == "/unrestrict/link":
			return `{"download":"https://cdn.example/file","filesize":1000000000}`, nil
		}
	case config.DebridAllDebrid:
		switch path {
		case "/v4/user":
			a.readings++
			return `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`, nil
		case "/v4/magnet/upload":
			id, held, err := add()
			if held {
				return `{"status":"error","error":{"code":"MAGNET_PROCESSING","message":"x"}}`, nil
			}
			return fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":%d,"ready":false}]}}`, id), err
		case "/v4.1/magnet/status":
			if id == "" {
				_ = r.ParseForm()
				id = r.Form.Get("id")
			}
			if id == "" {
				body, _ := a.list(false)
				a.cut(code)
				return `{"status":"success","data":{"magnets":` + body + `}}`, nil
			}
			return `{"status":"success","data":{"magnets":[` + about(id, "", "{%s}", "{%s}") + `]}}`, nil
		case "/v4/magnet/files":
			id := "77"
			if body := raw(); strings.Contains(body, "78") {
				id = "78"
			}
			files := `[{"n":"` + member + `","s":1000000000,"l":"https://alldebrid.com/f/file"}]`
			if id == "77" && a.noFiles {
				files = "null"
			}
			return `{"status":"success","data":{"magnets":[{"id":"` + id + `","files":` + files + `}]}}`, nil
		case "/v4/link/unlock":
			return `{"status":"success","data":{"link":"https://cdn.example/file","filesize":1000000000}}`, nil
		}
	case config.DebridTorBox:
		switch path {
		case "/user/me":
			a.readings++
			return `{"success":true,"data":{"email":"owner","plan":1}}`, nil
		case "/queued/getqueued":
			if (a.unlisted != 0 || a.queue) && len(a.asked) > 0 {
				return `{"success":true,"data":[{"id":9,"hash":"` + strings.Repeat("e", 40) + `","type":"torrent"}]}`, nil
			}
			return `{"success":true,"data":[]}`, nil
		case "/torrents/checkcached":
			return `{"success":true,"data":{}}`, nil
		case "/torrents/createtorrent":
			id, held, err := add()
			if held {
				*code = 400
				return `{"success":false,"error":"DUPLICATE_ITEM","detail":"Download already queued.","data":null}`, nil
			}
			return fmt.Sprintf(`{"success":true,"data":{"torrent_id":%d}}`, id), err
		case "/torrents/mylist":
			if id == "" {
				body, _ := a.list(false)
				a.cut(code)
				return `{"success":true,"data":` + body + `}`, nil
			}
			return `{"success":true,"data":` + about(id, `{}`, `{%s,"files":null}`, `{%s,"files":[{"id":0,"name":"`+member+`","size":1000000000,"zipped":false}]}`) + `}`, nil
		case "/torrents/requestdl":
			return `{"success":true,"data":"https://cdn.example/file"}`, nil
		}
	case config.DebridOffcloud:
		switch {
		case path == "/account/info":
			a.readings++
			return `{"user_id":"owner","is_premium":true}`, nil
		case path == "/cache/info":
			return `[{"cached":true}]`, nil
		case path == "/cloud":
			id, _, err := add()
			if err != nil {
				return "", err
			}
			return fmt.Sprintf(`{"requestId":"%d","originalLink":"magnet:?xt=urn:btih:%s"}`, id, a.asked[len(a.asked)-1]), nil
		case path == "/cloud/history":
			body, _ := a.list(false)
			a.cut(code)
			return body, nil
		case path == "/cloud/status":
			_, id, _ := strings.Cut(raw(), `"requestId":"`)
			id, _, _ = strings.Cut(id, `"`)
			n, state := a.item(id)
			if n < 0 || n == 0 && a.unnamed {
				return `{}`, nil
			}
			return `{"status":"` + map[string]string{"moving": "downloading", "finished": "downloaded"}[state] + `"}`, nil
		case strings.HasPrefix(path, "/cloud/explore/"):
			if strings.HasSuffix(path, "/77") && a.noFiles {
				return "null", nil
			}
			return `[{"id":"1","path":"` + member + `","size":1000000000,"url":"https://cdn.example/file"}]`, nil
		}
	}
	return "", fmt.Errorf("unexpected %s %s", r.Method, r.URL)
}

// newOpenRun is a job with releases to add on an account a.
func newOpenRun(t *testing.T, a *openAccount, releases int, picked bool) *ownRun {
	t.Helper()
	o := newOwnRunOn(t, &ownAccount{answer: "normal"}, a, releases)
	o.kind = a.kind
	o.restart(t)
	if picked {
		o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
	}
	return o
}

func (o *ownRun) retry(t *testing.T) error {
	t.Helper()
	_, err := keep.Service{Store: o.s.Store}.Act(t.Context(), keep.Principal{ID: 1, Role: admins.Role{Permissions: []string{"sources.manage"}}}, o.j.TitleKey, keep.ActionRetry)
	return err
}

// boundItem is the item the title is bound to, "" for none.
func (o *ownRun) boundItem(t *testing.T) string {
	t.Helper()
	b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
	if len(b) != 1 || b[0].HoldID == 0 {
		return ""
	}
	return must(o.s.Store.AllRoutes(t.Context(), b[0].HoldID))[0].ItemID
}

// runFirst goes on until the add of the first release is over, or until so
// long after its send, and reports whether it is still open.
func (o *ownRun) runFirst(t *testing.T, until time.Duration) bool {
	t.Helper()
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

var openKinds = []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridOffcloud}

// Every open add has an end. A whole answer that does not name its item
// decides nothing by itself: a complete reading of the account does, and an
// item it does not show is not there. One it shows as finished, whose answers
// never name it or its files, ends the add a day after the send at the
// earliest, once that was seen six hours before. The release is spent, the item
// stays on the account and the next release has its turn, or a pick fails, and
// the title is not busy any more. An add that no reading shows, on an account
// whose readings cannot say that it is not there, ends at the same time. Going
// on asking costs few whole readings.
func TestEveryOpenAddEnds(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name    string
		account openAccount
		// at changes the account at after: what the answers are from then on.
		after time.Duration
		at    func(*openAccount)
		// open is how long the add is open at least, over when it is over at
		// the latest. binds: with its own item, else it is spent.
		open, over time.Duration
		binds      bool
		// next lists the kinds on which the next release has its turn at once;
		// nil is all. On the others the account cannot be read for it: AllDebrid
		// reads the list at the add, where an odd row may be any torrent.
		next []string
	}{
		{name: "downloading, not named, named later", account: openAccount{state: "moving", unnamed: true}, after: 2 * time.Hour,
			at: func(a *openAccount) { a.unnamed, a.state = false, "finished" }, open: 2 * time.Hour, over: 3 * time.Hour, binds: true},
		{name: "downloading, never named, gone from the list later", account: openAccount{state: "moving", unnamed: true}, after: 3 * time.Hour,
			at: func(a *openAccount) { a.hidden = true }, open: 3 * time.Hour, over: 10 * time.Hour},
		{name: "waiting for its files, not named, named later", account: openAccount{state: "waiting", unnamed: true}, after: 2 * time.Hour,
			at: func(a *openAccount) { a.unnamed = false }, open: 2 * time.Hour, over: 3 * time.Hour, binds: true},
		{name: "waiting for its files, never named", account: openAccount{state: "waiting", unnamed: true}, open: day, over: 32 * time.Hour},
		{name: "finished, not named, named later", account: openAccount{state: "finished", unnamed: true}, after: 2 * time.Hour,
			at: func(a *openAccount) { a.unnamed = false }, open: 2 * time.Hour, over: 3 * time.Hour, binds: true},
		{name: "finished, never named", account: openAccount{state: "finished", unnamed: true}, open: day, over: 32 * time.Hour},
		{name: "finished, null for its files, named later", account: openAccount{state: "finished", noFiles: true}, after: 2 * time.Hour,
			at: func(a *openAccount) { a.noFiles = false }, open: 2 * time.Hour, over: 3 * time.Hour, binds: true},
		{name: "finished, null for its files", account: openAccount{state: "finished", noFiles: true}, open: day, over: 32 * time.Hour},
		{name: "finished, its hash never given", account: openAccount{state: "finished", noHash: true}, open: day, over: 32 * time.Hour},
		// The item may be there, in what cannot be read: ending the add can cause
		// one duplicate, never a second one, since its release is not sent again.
		{name: "no answer, a list with an odd row", account: openAccount{state: "moving", lost: true, hidden: true, odd: true}, open: day, over: 32 * time.Hour,
			next: []string{config.DebridRealDebrid, config.DebridTorBox, config.DebridOffcloud}},
		{name: "not named, a list with an odd row", account: openAccount{state: "moving", unnamed: true, hidden: true, odd: true}, open: day, over: 32 * time.Hour,
			next: []string{config.DebridRealDebrid, config.DebridTorBox, config.DebridOffcloud}},
		{name: "no answer, a list in part", account: openAccount{state: "moving", lost: true, hidden: true, part: true}, open: day, over: 32 * time.Hour,
			next: []string{config.DebridRealDebrid}},
		{name: "not named, a list in part", account: openAccount{state: "moving", unnamed: true, hidden: true, part: true}, open: day, over: 32 * time.Hour,
			next: []string{config.DebridRealDebrid}},
		{name: "no answer, a list in part beside a queue", account: openAccount{state: "moving", lost: true, hidden: true, part: true, queue: true}, open: day, over: 32 * time.Hour,
			next: []string{}},
		{name: "no answer, a list with an odd row, shown later", account: openAccount{state: "finished", lost: true, hidden: true, odd: true}, after: 12 * time.Hour,
			at: func(a *openAccount) { a.hidden = false }, open: 12 * time.Hour, over: 24 * time.Hour, binds: true},
		{name: "not named and not on the account", account: openAccount{state: "moving", unnamed: true, hidden: true}, over: time.Hour},
	} {
		for _, kind := range openKinds {
			if tc.account.state == "waiting" && kind != config.DebridRealDebrid {
				continue // no other provider waits for a selection
			}
			if tc.account.queue && kind != config.DebridTorBox {
				continue // nor has another a queue
			}
			if tc.account.noHash && kind == config.DebridOffcloud {
				continue // its answers about an item never give one
			}
			for _, picked := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/picked %v", tc.name, kind, picked), func(t *testing.T) {
					t.Parallel()
					a := tc.account
					a.kind = kind
					o := newOpenRun(t, &a, 2, picked)
					o.step(t, false)
					if len(a.asked) != 1 || len(o.open(t)) != 1 {
						t.Fatalf("sent %v, open %+v, job %+v", a.asked, o.open(t), o.j)
					}
					if !a.lost {
						claimed(t, o.svc, o.open(t)[0]) // the item is there by the first check
					}
					if tc.at != nil {
						if !o.runFirst(t, tc.after) {
							t.Fatalf("over after %v: %+v", o.now().Sub(executionTime), o.j)
						}
						tc.at(&a)
					}
					if tc.open > tc.after && !o.runFirst(t, tc.open) {
						t.Fatalf("over after %v: %+v", o.now().Sub(executionTime), o.j)
					}
					if open := o.open(t); a.lost && (len(open) != 1 || open[0].Downloading(o.j.ID)) {
						t.Fatalf("nothing of the add is known: %+v", open)
					}
					if o.runFirst(t, tc.over) {
						t.Fatalf("still open after %v, busy: %v; %d whole readings: %+v", o.now().Sub(executionTime), errors.Is(o.retry(t), keep.ErrBusy), a.readings, o.open(t))
					}
					if a.readings > 20 { // a list serves for an hour and a half
						t.Errorf("%d whole readings of the account", a.readings)
					}
					if keep.Spent(o.j.Attempts, "r000", rankedHash(0)) == tc.binds {
						t.Fatalf("spent %v: %+v", !tc.binds, o.j)
					}
					o.drive(t, day)
					bound, sent, status := "78", 2, keep.JobDone
					switch {
					case tc.binds:
						bound, sent = "77", 1
					case picked:
						bound, sent, status = "", 1, keep.JobFailed
					case tc.next != nil && !slices.Contains(tc.next, kind):
						bound, sent, status = "", 1, keep.JobParked
					}
					if got := o.boundItem(t); got != bound || len(a.asked) != sent || o.j.Status != status || len(a.removed) != 0 {
						t.Fatalf("bound %q, sent %v, job %+v", got, a.asked, o.j)
					}
					if status == keep.JobFailed {
						if err := o.retry(t); errors.Is(err, keep.ErrBusy) {
							t.Fatalf("Retry: %v", err)
						}
					}
				})
			}
		}
	}
}

// An add that no reading shows is given up by a reading that began once its time
// was over. One from before that may be used to find the item, and may be older
// than the item itself: also after a restart, which forgets who asked for it.
func TestOnlyALateReadingEndsAnAdd(t *testing.T) {
	for _, kind := range openKinds {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/picked %v", kind, picked), func(t *testing.T) {
				t.Parallel()
				a := &openAccount{kind: kind, state: "moving", unnamed: true}
				o := newOpenRun(t, a, 2, picked)
				o.step(t, false)
				claimed(t, o.svc, o.open(t)[0])
				at := func(hour int) { o.setNow(executionTime.Add(time.Duration(hour) * time.Hour)) }
				if !o.runFirst(t, 17*time.Hour) {
					t.Fatalf("over: %+v", o.j)
				}
				a.hidden, a.odd = true, true
				at(18)
				o.restart(t)
				o.reconcile(t, o.open(t)[0])
				if open := o.open(t); len(open) != 1 || open[0].State != keep.DispatchUnlisted {
					t.Fatalf("open %+v", open)
				}
				at(22)
				o.restart(t)
				o.reconcile(t, o.open(t)[0])
				a.hidden = false // from hour 24 on
				read := a.readings
				at(26)
				o.reconcile(t, o.open(t)[0])
				if a.readings != read {
					t.Fatal("the reading of hour 22 was not used")
				}
				if open := o.open(t); len(open) != 1 || keep.Spent(o.j.Attempts, "r000", rankedHash(0)) {
					t.Fatalf("given up by an older reading: %+v", o.j)
				}
				a.unnamed, a.state = false, "finished"
				o.drive(t, 12*time.Hour)
				if got := o.boundItem(t); got != "77" || len(a.asked) != 1 {
					t.Fatalf("bound %q, sent %v, job %+v", got, a.asked, o.j)
				}
			})
		}
	}
}

// A reading that was refused, or whose list never came, did not look for the
// item, whatever else it showed: such an account cannot be read, and the add
// waits for it.
func TestARefusedListEndsNoAdd(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusBadGateway} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/picked %v", status, picked), func(t *testing.T) {
				t.Parallel()
				a := &openAccount{kind: config.DebridTorBox, state: "finished", lost: true, unlisted: status}
				o := newOpenRun(t, a, 2, picked)
				o.step(t, false)
				if !o.runFirst(t, 60*time.Hour) || keep.Spent(o.j.Attempts, "r000", rankedHash(0)) {
					t.Fatalf("given up after %v: %+v", o.now().Sub(executionTime), o.j)
				}
				a.unlisted = 0
				o.drive(t, 12*time.Hour)
				if got := o.boundItem(t); got != "77" || len(a.asked) != 1 {
					t.Fatalf("bound %q, sent %v, job %+v", got, a.asked, o.j)
				}
			})
		}
	}
}

// The account of these tests notes what it is asked to remove.
func TestOpenAccountNotesRemovals(t *testing.T) {
	for _, kind := range openKinds {
		a := &openAccount{kind: kind, state: "finished", hashes: []string{rankedHash(0)}}
		p, err := debrid.NewProvider(config.DebridProvider{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}, debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: a}})
		check(t, err)
		if _ = p.Remove(t.Context(), "77"); len(a.removed) != 1 {
			t.Errorf("%s: %v", kind, a.removed)
		}
	}
}

// "Already there" is an answer: nothing was added, nothing failed, and the
// release is not spent. The account's item is bound once a reading shows it
// finished, as a match, and followed while it downloads. The answer takes one of
// the job's adds, so an account that always gives it, and never shows the item,
// is asked ten times at most.
func TestDuplicateBindsTheItem(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		for _, state := range []string{"finished", "moving", "never shown"} {
			for _, picked := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/picked %v", kind, state, picked), func(t *testing.T) {
					t.Parallel()
					a := &openAccount{kind: kind, state: state, held: true}
					o := newOpenRun(t, a, 1, picked)
					// The item comes to the account once the job has read it.
					read := o.s.Inventories(o.readings(t))
					if len(read) != 1 || len(read[0].Items) != 0 {
						t.Fatalf("read %+v", read)
					}
					a.hashes = append(a.hashes, rankedHash(0))
					a.hidden = true // nor is it in a list read at the add
					o.step(t, false)
					if len(a.asked) != 1 || keep.Spent(o.j.Attempts, "r000", rankedHash(0)) || o.j.Status == keep.JobFailed || len(o.open(t)) != 0 {
						t.Fatalf("sent %v, job %+v, open %+v", a.asked, o.j, o.open(t))
					}
					if state == "never shown" {
						o.drive(t, 10*24*time.Hour)
						if len(a.asked) > keep.FirstTries || len(o.j.Attempts) > 2*keep.FirstTries { // each add, and that it is passed over
							t.Fatalf("sent %d times, %d attempts", len(a.asked), len(o.j.Attempts))
						}
						return
					}
					a.hidden = false
					if state == "moving" {
						for end := o.now().Add(time.Hour); o.j.Outcome != keep.JobDownloading && !o.due(t).After(end); {
							o.advance(t)
						}
						if o.j.Outcome != keep.JobDownloading || o.boundItem(t) != "" {
							t.Fatalf("not followed: %+v", o.j)
						}
						a.state = "finished"
					}
					o.drive(t, 7*time.Hour)
					if got := o.boundItem(t); got != "77" || len(a.asked) != 1 || o.j.Status != keep.JobDone {
						t.Fatalf("bound %q, sent %v, job %+v", got, a.asked, o.j)
					}
					b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
					if r := must(o.s.Store.AllRoutes(t.Context(), b[0].HoldID)); r[0].Origin != keep.OriginMatched {
						t.Fatalf("bound as %s", r[0].Origin)
					}
				})
			}
		}
	}
}

// An account that refuses the login is one that cannot be read. The title says
// so and waits: it is asked again when the pause of a quarter of an hour ends,
// at most half an hour later. That is so too when the add itself is what the
// account refuses: it is no add, the release is not spent and a pick does not
// fail.
func TestRefusedLoginIsUnreadable(t *testing.T) {
	for _, kind := range openKinds {
		for _, adds := range []bool{false, true} {
			for _, picked := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/the add alone %v/picked %v", kind, adds, picked), func(t *testing.T) {
					t.Parallel()
					a := &openAccount{kind: kind, state: "finished"}
					o := newOpenRun(t, a, 1, picked)
					a.refused, a.addsOnly = http.StatusUnauthorized, adds
					var last time.Time // the add was asked for
					for range 5 {
						sent := len(a.asked)
						o.step(t, false)
						if n := len(a.asked) - sent; n > 1 || n > 0 && (!adds || !last.IsZero() && o.now().Sub(last) < 15*time.Minute) {
							t.Fatalf("asked %v at %v, before that at %v", a.asked, o.now(), last)
						} else if n > 0 {
							last = o.now()
						}
						if adds && last.IsZero() {
							t.Fatal("no add was asked for")
						}
						if open := o.open(t); len(open) != 0 {
							t.Fatalf("open %+v", open)
						}
						want := keep.ReasonAccountUnreadable
						if picked {
							want = keep.ReasonPicked
						}
						if wait := o.j.WaitUntil.Sub(o.now()); keep.Spent(o.j.Attempts, "r000", rankedHash(0)) || o.j.Status != keep.JobParked || o.j.Outcome != keep.JobWaiting || o.j.Reason != want || o.j.SelectionStop != "" || wait <= 0 || wait > 30*time.Minute {
							t.Fatalf("waits %v: %+v", wait, o.j)
						}
						o.setNow(o.j.WaitUntil.Add(time.Millisecond))
					}
					if keep.Spent(o.j.Attempts, "r000", rankedHash(0)) || o.j.Adds != 0 {
						t.Fatalf("counted: %+v", o.j)
					}
					a.refused, a.asked, a.hashes = 0, nil, nil
					o.drive(t, 2*time.Hour)
					if got := o.boundItem(t); got != "77" || len(a.asked) != 1 {
						t.Fatalf("bound %q, sent %v, job %+v", got, a.asked, o.j)
					}
				})
			}
		}
	}
}

// New login data, or a change of the account's settings, ends the pause after a
// refused login at once: the title is due, and the account is asked again.
func TestChangedAccountEndsTheLoginPause(t *testing.T) {
	for _, kind := range openKinds {
		for _, change := range []string{"new key", "off and on"} {
			for _, picked := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/picked %v", kind, change, picked), func(t *testing.T) {
					t.Parallel()
					a := &openAccount{kind: kind, state: "finished"}
					o := newOpenRun(t, a, 1, picked)
					a.refused, a.addsOnly = http.StatusUnauthorized, true
					o.step(t, false)
					o.setNow(o.j.WaitUntil.Add(time.Millisecond))
					o.step(t, false)
					if wait := o.j.WaitUntil.Sub(o.now()); len(a.asked) != 1 || wait < 10*time.Minute {
						t.Fatalf("not paused: asked %v, waits %v", a.asked, wait)
					}
					a.refused, a.asked, a.hashes = 0, nil, nil
					account := config.DebridProvider{ID: "one", Kind: kind, Enabled: true, APIKey: o.key}
					if change == "new key" {
						account.APIKey = "test-key-456"
					} else {
						off := account
						off.Enabled = false
						o.svc.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{off}})
					}
					o.svc.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{account}})
					must(o.s.Store.WakeAddsOff(t.Context())) // as the runner does then
					o.j = must(o.s.Store.Job(t.Context(), o.j.ID))
					if due := o.j.WaitUntil; due.After(o.now()) || o.j.RetryAt.After(o.now()) {
						t.Errorf("the title waits until %v", due.Sub(o.now()))
					}
					o.step(t, false)
					if len(a.asked) != 1 {
						t.Errorf("the account is not asked: %+v", o.j)
					}
				})
			}
		}
	}
}

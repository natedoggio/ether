package runner_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// countedAccount is an account that already holds other items and takes adds:
// every added torrent is finished at once. It counts the requests of each kind
// and the rows its listings answered with.
type countedAccount struct {
	kind string
	pack bool   // every torrent is a season of two episodes
	name string // else what its one file is called, if not Film.mkv
	mu   sync.Mutex
	rows []string // hashes, oldest first; the id is the place + 1000
	seen map[string]int
	at   time.Time
	sent map[string]int // adds of each hash
	// The answer to this add is lost, and Ether dies waiting for it: lose is
	// counted from 1, die ends the process.
	lose int
	die  context.CancelFunc
	// broken answers every reading of the list with something else; user is who
	// the login belongs to, "owner" if empty.
	broken bool
	user   string
	// vague has nothing definite said of an item that was removed. slow is the
	// first item that is still being downloaded (Real-Debrid), 0 for none.
	vague bool
	slow  int
	dead  map[string]bool // torrents that it refuses (Real-Debrid)
}

// remove takes the item of a torrent away, as its owner can.
func (a *countedAccount) remove(hash string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, h := range a.rows {
		if h == hash {
			a.rows[i] = ""
		}
	}
}

// files are the names in every torrent, as a JSON list of what each makes of
// a name (%[1]s) and its place (%[2]d).
func (a *countedAccount) files(each string) string {
	names := []string{cmp.Or(a.name, "Film.mkv")}
	if a.pack {
		names = []string{"Show.S01E01.mkv", "Show.S01E02.mkv"}
	}
	for i, name := range names {
		names[i] = fmt.Sprintf(each, name, i+1)
	}
	return "[" + strings.Join(names, ",") + "]"
}

func (a *countedAccount) now() time.Time { a.mu.Lock(); defer a.mu.Unlock(); return a.at }

func (a *countedAccount) advance(d time.Duration) { a.mu.Lock(); a.at = a.at.Add(d); a.mu.Unlock() }

func (a *countedAccount) add(hash string) int {
	a.rows = append(a.rows, hash)
	return 999 + len(a.rows)
}

func (a *countedAccount) row(id int) string {
	hash := a.rows[id-1000]
	if a.slow != 0 && id >= a.slow {
		return fmt.Sprintf(`{"id":"%d","hash":%q,"status":"downloading","progress":5,"filename":"x","bytes":2000000000,"files":%s,"links":[]}`, id, hash,
			a.files(`{"id":%[2]d,"path":"/%[1]s","bytes":2000000000,"selected":1}`))
	}
	switch a.kind {
	case config.DebridRealDebrid:
		return fmt.Sprintf(`{"id":"%d","hash":%q,"status":"downloaded","filename":"x","bytes":2000000000,"files":%s,"links":%s}`, id, hash,
			a.files(`{"id":%[2]d,"path":"/%[1]s","bytes":2000000000,"selected":1}`), a.files(`"https://rd.example/%[1]s"`))
	case config.DebridAllDebrid:
		return fmt.Sprintf(`{"id":%d,"hash":%q,"statusCode":4}`, id, hash)
	case config.DebridOffcloud:
		return fmt.Sprintf(`{"requestId":"%d","originalLink":"magnet:?xt=urn:btih:%s","status":"downloaded"}`, id, hash)
	}
	return fmt.Sprintf(`{"id":%d,"hash":%q,"download_state":"cached","download_present":true,"download_finished":true,"files":%s}`, id, hash, a.files(`{"id":%[2]d,"name":"%[1]s","size":2000000000}`))
}

// page is part of the list, newest first.
func (a *countedAccount) page(offset, limit int) string {
	var out []string
	for i := len(a.rows) - 1 - offset; i >= 0 && len(out) < limit; i-- {
		if a.rows[i] == "" {
			continue
		}
		out = append(out, a.row(1000+i))
	}
	a.seen["rows"] += len(out)
	return "[" + strings.Join(out, ",") + "]"
}

func (a *countedAccount) RoundTrip(r *http.Request) (*http.Response, error) {
	sent := ""
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		sent = string(b)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.at = a.at.Add(200 * time.Millisecond)
	q, path, h := r.URL.Query(), r.URL.Path, http.Header{}
	h.Set("Date", a.at.UTC().Format(http.TimeFormat))
	number := func(key string, or int) int {
		if n, err := strconv.Atoi(q.Get(key)); err == nil {
			return n
		}
		return or
	}
	hash := ""
	if i := strings.Index(strings.ToLower(sent), "btih"); i >= 0 {
		if hash = strings.TrimPrefix(strings.TrimPrefix(sent[i+4:], ":"), "%3A"); len(hash) > 40 {
			hash = strings.ToLower(hash[:40])
		}
	}
	code, class, body := 200, "other", ""
	account := map[string]string{
		"/user":         `{"username":"owner","type":"premium"}`,
		"/v4/user":      `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`,
		"/user/me":      `{"success":true,"data":{"email":"owner","plan":1}}`,
		"/account/info": `{"user_id":"owner","is_premium":true}`,
	}
	if path == "/torrents/activeCount" {
		body = `{"nb":0,"limit":25}`
	}
	id := number("id", 0)
	if n, err := strconv.Atoi(strings.TrimPrefix(path, "/torrents/info/")); err == nil {
		id = n
	}
	if n, err := strconv.Atoi(strings.TrimPrefix(path, "/cloud/explore/")); err == nil {
		id = n
	}
	if path == "/cloud/status" {
		var of struct{ RequestID string }
		_ = json.Unmarshal([]byte(sent), &of)
		id, _ = strconv.Atoi(of.RequestID)
	}
	lists := path == "/torrents" || path == "/cloud/history" || path == "/v4.1/magnet/status" && id == 0 || path == "/torrents/mylist" && id == 0
	switch {
	case body != "":
	case account[path] != "":
		class, body = "account", account[path]
		if a.user != "" {
			body = strings.ReplaceAll(body, "owner", a.user)
		}
	case a.broken && lists:
		class, body = "list", `{"message":"we will be right back"}`
	case id >= 1000 && id-1000 < len(a.rows) && a.rows[id-1000] == "": // removed
		code, class, body = 404, "item", map[string]string{config.DebridRealDebrid: `{"error":"unknown_ressource","error_code":7}`,
			config.DebridAllDebrid: `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"Magnet ID is invalid"}}`,
			config.DebridTorBox:    `{"success":false,"error":"ITEM_NOT_FOUND","data":null}`,
			config.DebridOffcloud:  `{"error":"Transfer not found"}`}[a.kind]
		if a.kind == config.DebridAllDebrid {
			code = 200
		}
		if a.vague {
			code, body = 404, "{}"
		}
	case path == "/torrents/addMagnet" && a.dead[hash]:
		code, class, body = 451, "add", `{"error":"infringing_file","error_code":35}`
	case path == "/torrents/addMagnet":
		code, class, body = 201, "add", fmt.Sprintf(`{"id":"%d"}`, a.add(hash))
	case path == "/v4/magnet/upload":
		class, body = "add", fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":%d,"hash":%q,"ready":true}]}}`, a.add(hash), hash)
	case path == "/torrents/createtorrent":
		class, body = "add", fmt.Sprintf(`{"success":true,"data":{"torrent_id":%d}}`, a.add(hash))
	case path == "/cloud":
		class, body = "add", fmt.Sprintf(`{"requestId":"%d","originalLink":"magnet:?xt=urn:btih:%s"}`, a.add(hash), hash)
	case path == "/torrents":
		there := 0
		for _, hash := range a.rows {
			if hash != "" {
				there++
			}
		}
		h.Set("X-Total-Count", strconv.Itoa(there))
		class, body = "list", a.page(number("offset", 0), number("limit", 100))
	case path == "/cloud/history":
		class, body = "list", a.page(0, len(a.rows))
	case path == "/v4.1/magnet/status" && q.Get("id") == "":
		class, body = "list", `{"status":"success","data":{"magnets":`+a.page(0, len(a.rows))+`}}`
	case path == "/torrents/mylist" && q.Get("id") == "":
		class, body = "list", `{"success":true,"data":`+a.page(number("offset", 0), number("limit", 1000))+`}`
	case path == "/queued/getqueued":
		class, body = "list", `{"success":true,"data":[]}`
	case strings.HasPrefix(path, "/torrents/info/"):
		id, _ := strconv.Atoi(strings.TrimPrefix(path, "/torrents/info/"))
		class, body = "item", a.row(id)
	case path == "/v4.1/magnet/status":
		class, body = "item", `{"status":"success","data":{"magnets":[`+a.row(number("id", 0))+`]}}`
	case path == "/torrents/mylist":
		class, body = "item", `{"success":true,"data":`+a.row(number("id", 0))+`}`
	case path == "/v4/magnet/files":
		class, body = "item", fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":"%s","files":%s}]}}`, sent[strings.LastIndex(sent, "=")+1:], a.files(`{"n":"%[1]s","s":2000000000,"l":"https://alldebrid.com/f/%[1]s"}`))
	case path == "/cloud/status":
		class, body = "item", `{"status":"downloaded"}`
	case strings.HasPrefix(path, "/cloud/explore/"):
		class, body = "item", a.files(`{"id":"%[2]d","path":"%[1]s","size":2000000000,"url":"https://cdn.example/%[1]s"}`)
	case path == "/unrestrict/link":
		class, body = "link", `{"download":"https://cdn.example/film","filesize":2000000000}`
	case path == "/v4/link/unlock":
		class, body = "link", `{"status":"success","data":{"link":"https://cdn.example/film","filesize":2000000000}}`
	case path == "/torrents/requestdl":
		class, body = "link", `{"success":true,"data":"https://cdn.example/film"}`
	case path == "/cache/info":
		class, body = "cache", `[{"cached":true}]`
	case path == "/torrents/checkcached":
		var held []string
		for _, hash := range strings.Split(strings.Join(q["hash"], ","), ",") {
			held = append(held, fmt.Sprintf(`"%[1]s":{"name":"Film","size":2000000000,"hash":"%[1]s"}`, hash))
		}
		class, body = "cache", `{"success":true,"data":{`+strings.Join(held, ",")+`}}`
	}
	if body == "" {
		code, body = 404, "{}"
	}
	a.seen[class]++
	if class == "add" {
		a.sent[hash]++
		if a.seen[class] == a.lose {
			a.die()
			return nil, errors.New("connection reset")
		}
	}
	a.seen["requests"]++
	return &http.Response{Request: r, StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// One hundred and twenty titles are kept at once on an account that holds
// 1,241 other torrents. The account is read once, and once more after a
// restart in the middle, not for each add; only AllDebrid's upload reads it
// every time, and the reconciler does for an add that was cut short after it
// was sent. Two episodes of one torrent make one add, and one whose answer was
// lost is not sent again.
func TestRequestsForManyAdds(t *testing.T) {
	const held, titles = 1241, 120
	// A few more than it takes: requests with one title in a torrent and with
	// two, and whole readings, by their rows, without a restart.
	limits := map[string]struct {
		requests [2]int
		whole    int
	}{
		config.DebridRealDebrid: {[2]int{500, 315}, 3},
		config.DebridAllDebrid:  {[2]int{735, 495}, 0}, // and one for each add
		config.DebridTorBox:     {[2]int{507, 327}, 5},
		config.DebridOffcloud:   {[2]int{625, 447}, 5},
	}
	for kind, limit := range limits {
		for _, tc := range []struct {
			restart, lost bool // an answer to an add is lost, and the process with it
			share         int  // titles in one torrent
		}{{false, false, 1}, {true, false, 1}, {false, false, 2}, {true, false, 2}, {true, true, 1}, {true, true, 2}} {
			t.Run(fmt.Sprintf("%s/restart %t, lost %t, %d in a torrent", kind, tc.restart, tc.lost, tc.share), func(t *testing.T) {
				restart, adds := tc.restart, titles/tc.share
				key, name, file := func(i int) core.RatingKey { return core.MovieKey(int64(i + 1)) }, "Film.1999.1080p", "Film"
				if tc.share == 2 {
					key, name, file = func(i int) core.RatingKey { return core.EpisodeKey(int64(i/2+1), 1, i%2+1) }, "Show.S01.1080p", "Show"
				}
				ctx := t.Context()
				a := &countedAccount{kind: kind, pack: tc.share == 2, seen: map[string]int{}, sent: map[string]int{}, at: time.UnixMilli(1_900_000_000_000)}
				for i := range held {
					a.add(fmt.Sprintf("%040x", 1<<30+i))
				}
				db := store.OpenTest(t)
				if store.DialectOf(db) != store.SQLite {
					t.Skip("the counts do not depend on the database")
				}
				st := keep.NewStore(db, a.now)
				st.SetDatabaseClock(func(context.Context) (time.Time, error) { return a.now(), nil })
				v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
				check(t, err)
				keeps := make([]int64, titles)
				for i := range titles {
					k, err := st.Add(ctx, keep.Keep{TitleKey: key(i), Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"})
					check(t, err)
					keeps[i] = k.ID
					_, err = st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})
					check(t, err)
				}
				const install = "0123456789abcdef0123456789abcdef"
				start := func() runner.Runner {
					svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}}},
						debrid.Options{DB: db, InstallID: install, Now: a.now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
							ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: a}, ReadyPolls: 1, PollInterval: time.Millisecond}})
					t.Cleanup(svc.Close)
					check(t, svc.SetKeepAdds(true, kind))
					download := func() bool { return kind != config.DebridTorBox }
					return runner.Runner{Store: st, Enabled: func() bool { return true },
						NewPass: match.Sources{Store: st, Vault: v, InstallID: install, Download: download,
							Title: func(_ context.Context, k core.RatingKey) (*core.Title, error) {
								if tc.share == 2 {
									i := 0
									for key(i) != k {
										i++
									}
									return &core.Title{Key: k, Type: core.TypeEpisode, Title: file, Season: 1, Episode: i%2 + 1}, nil
								}
								return &core.Title{Key: k, Type: core.TypeMovie, Title: file, Year: 1999}, nil
							},
							Search: func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
								i := 0
								for title.Key != key(i) {
									i++
								}
								return []core.Release{{ID: fmt.Sprintf("r%d", i), IndexerID: "idx", Name: name, Size: 2_000_000_000, Protocol: core.ProtocolTorrent, InfoHash: fmt.Sprintf("%040x", i/tc.share+1)}}, nil
							},
							Inventories: svc.KeepInventories, Add: svc.AcquireForKeep, AddIn: svc.KeepAddIn, ResumeSelection: svc.ResumeKeepSelection,
							Claim: svc.ReadKeepClaim, RemovalStarted: svc.KeepAdoptionRemovalStarted,
						}.LeaderPass,
						Reconcile: &runner.Reconcile{Credentials: svc.KeepCredentials, Observe: svc.ObserveKeepAccount, RemovalStarted: svc.KeepAdoptionRemovalStarted,
							Evidence: match.ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Last: svc.LastKeepReading, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: st.DatabaseTime, Download: download, Content: match.Content(v, nil)}.Pass}}
				}
				if tc.lost {
					a.lose = adds / 2
				}
				r, began, turns, open := start(), a.now(), 0, titles
				for ; open > 0 && turns < 2000; turns++ {
					life, die := context.WithCancel(ctx)
					a.die = die
					next, err := runner.TermNext(r, "node")(life)
					died := life.Err() != nil
					if die(); !died {
						check(t, err)
					}
					var due int64
					check(t, db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(due_at),0) FROM keep_jobs WHERE status<>'done'`).Scan(&open, &due))
					if died || restart && a.lose == 0 && open <= titles/2 {
						r, restart = start(), false
					}
					if died {
						continue // the next leader begins at once
					}
					at := time.UnixMilli(due)
					if !next.IsZero() && next.Before(at) {
						at = next
					}
					if at.After(a.now()) {
						a.advance(at.Sub(a.now()))
					}
				}
				a.mu.Lock()
				defer a.mu.Unlock()
				b, _ := json.Marshal(a.seen)
				t.Logf("%d of %d titles in %d turns, %s: %s", titles-open, titles, turns, a.at.Sub(began).Round(time.Second), b)
				if open != 0 || a.seen["add"] != adds {
					var out string
					_ = db.QueryRowContext(ctx, `SELECT status||' '||outcome||' '||reason FROM keep_jobs WHERE status<>'done' LIMIT 1`).Scan(&out)
					t.Errorf("%d titles are open (%s), %d adds, want %d", open, out, a.seen["add"], adds)
				}
				for hash, n := range a.sent {
					if n != 1 {
						t.Errorf("%s was added %d times", hash, n)
					}
				}
				for i, id := range keeps {
					want := "Film.mkv"
					if a.pack {
						want = fmt.Sprintf("Show.S01E%02d.mkv", i%2+1)
					}
					b, err := st.Bindings(ctx, id)
					check(t, err)
					if len(b) != 1 || b[0].FilePath != want {
						t.Errorf("title %d is bound to %+v, want %s", i, b, want)
					}
				}
				most := limit.whole
				if kind == config.DebridAllDebrid {
					most += adds
				}
				if tc.restart {
					most++
				}
				if tc.lost {
					// The reconciler reads the account for the add whose answer was
					// lost, and the add after it reads the whole list instead of
					// the newest page.
					most += 2
				}
				if a.seen["rows"] > most*(held+titles) || a.seen["requests"] > limit.requests[tc.share-1] {
					t.Errorf("%d requests, %d rows", a.seen["requests"], a.seen["rows"])
				}
			})
		}
	}
}

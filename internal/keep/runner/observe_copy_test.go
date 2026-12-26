package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// TestObserveNewCopy: when the recorded item is missing and the same
// reading lists a finished item of its hash under a new id, that item's
// files decide: with the kept file it is another copy, without it the miss
// counts, and one not read whole changes nothing. Real adapters, the
// scheduled reader, a fake clock; item 1 is the recorded copy, 9 has the
// kept file, 5 does not. Nothing is ever written to the provider.
//
// A recorded item that failed ("1!") is as good as a missing one, also where
// a list never proves an item gone.
func TestObserveNewCopy(t *testing.T) {
	const (
		hash    = "0123456789012345678901234567890123456789"
		ready   = "ready"
		lost    = "not-held/waiting" // to be put back
		present = " 1:present/0"
		first   = " 1:present/1"
		gone    = " 1:gone/2"
		copy9   = " 9:present/0"
	)
	type reading struct{ lists, want string }
	type row struct {
		name     string
		readings []reading
	}
	rows := []row{
		{"covering, before the first miss", []reading{{"9", ready + first + copy9}, {"9", ready + gone + copy9}, {"9", ready + gone + copy9}}},
		{"no other copy", []reading{{"", ready + first}, {"", lost + gone}, {"", lost + gone}}},
		{"covering, after the first miss", []reading{{"", ready + first}, {"9", ready + gone + copy9}, {"9", ready + gone + copy9}}},
		{"covering, after the loss", []reading{{"", ready + first}, {"", lost + gone}, {"9", ready + gone + copy9}, {"9", ready + gone + copy9}}},
		{"other files, before the first miss", []reading{{"5", ready + first}, {"5", lost + gone}, {"5", lost + gone}}},
		{"other files, after the first miss", []reading{{"", ready + first}, {"5", lost + gone}, {"5", lost + gone}}},
		{"other files, after the loss", []reading{{"", ready + first}, {"", lost + gone}, {"5", lost + gone}, {"5", lost + gone}}},
		{"two new copies", []reading{{"5 9", ready + first + copy9}, {"5 9", ready + gone + copy9}}},
		{"the new copy is lost too", []reading{{"9", ready + first + copy9}, {"", ready + gone + " 9:present/1"}, {"", lost + gone + " 9:gone/2"}}},
		{"files answered in part", []reading{{"9 cut", ready + present}, {"", ready + first}, {"9 cut", ready + first}, {"9", ready + gone + copy9}}},
		{"files not answered", []reading{{"9 error", ready + present}, {"9 error", ready + present}, {"9", ready + first + copy9}}},
		{"covering, beside odd extras", []reading{{"9 odd", ready + first + copy9}, {"9 odd", ready + gone + copy9}}},
		{"other files, beside odd extras", []reading{{"5 odd", ready + first}, {"5 odd", lost + gone}}},
		{"its size not said", []reading{{"9 unsized", ready + present}, {"9 unsized", ready + present}, {"9", ready + first + copy9}}},
		{"a removal of the new copy has begun", []reading{{"9 removing", ready + present}, {"9 removing", ready + present}, {"", ready + first}, {"", lost + gone}}},
		{"a list in part", []reading{{"9 partial", ready + present}, {"9 partial", ready + present}, {"9", ready + first + copy9}}},
		{"another account", []reading{{"9 swapped", "not-held/looking" + present}}},
	}
	const (
		failed  = "needs-you/failed-on-account"
		failed1 = " 1:failed/0"
	)
	failedRows := []row{
		{"failed, a new one beside it", []reading{{"1! 9", ready + present + copy9}, {"1! 9", ready + failed1 + copy9}, {"1! 9", ready + failed1 + copy9}}},
		{"failed, then removed and added again", []reading{{"1!", ready + present}, {"1!", failed + failed1}, {"9", ready + " 1:failed/1" + copy9}}},
		{"failed, beside one whose size is not said", []reading{{"1! 9 unsized", ready + present}, {"1! 9 unsized", ready + present}, {"1! 9", ready + failed1 + copy9}}},
		{"failed, and our claims cannot be read", []reading{{"1! 9 noclaims", ready + present}, {"1! 9 noclaims", ready + present}, {"1! 9 noclaims", ready + present}, {"1! 9 noclaims", ready + present}, {"1! 9 noclaims", ready + present}, {"1! 9 noclaims", ready + present}}},
		{"failed, beside other files", []reading{{"1! 5", ready + present}, {"1! 5", failed + failed1}, {"1! 5 9", ready + failed1 + copy9}}},
	}
	// Every request of the first row's readings: the new copy's files are read
	// once, and never again when it is recorded.
	requests := map[string][]string{
		config.DebridRealDebrid: {"GET /user, GET /torrents, GET /torrents/info/9", "GET /user, GET /torrents", "GET /user, GET /torrents"},
		config.DebridTorBox: {
			"GET /user/me, GET /queued/getqueued, GET /torrents/mylist, GET /torrents/mylist 1, GET /torrents/mylist 9",
			"GET /user/me, GET /queued/getqueued, GET /torrents/mylist, GET /torrents/mylist 1",
			"GET /user/me, GET /queued/getqueued, GET /torrents/mylist"},
		config.DebridAllDebrid: {
			"GET /v4/user, GET /v4.1/magnet/status, GET /v4.1/magnet/status 9, POST /v4/magnet/files 9",
			"GET /v4/user, GET /v4.1/magnet/status", "GET /v4/user, GET /v4.1/magnet/status"},
		config.DebridOffcloud: {
			"GET /account/info, GET /cloud/history, POST /cloud/status 1, GET /cloud/explore/1, POST /cloud/status 9, GET /cloud/explore/9",
			"GET /account/info, GET /cloud/history, POST /cloud/status 1, GET /cloud/explore/1", "GET /account/info, GET /cloud/history"},
	}
	for _, kind := range []string{config.DebridRealDebrid, config.DebridTorBox, config.DebridAllDebrid, config.DebridOffcloud, config.DebridTorrin} {
		table := append(slices.Clone(rows), failedRows...)
		proves := kind != config.DebridTorrin
		if !proves {
			table = failedRows
		}
		for n, tc := range table {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				h := newHarness(t)
				ctx := t.Context()
				must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: h.db}))
				must(h.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL, pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
				must(h.db.ExecContext(ctx, `INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,7,'','',0,0,0,'','{}')`, "bt:"+hash))
				p := config.DebridProvider{ID: "p", Kind: kind, Enabled: true, APIKey: "test-key-123"}
				lists := []string{"1"}
				has := func(s string) bool { return slices.Contains(lists, s) }
				reads := map[string]int{}
				var sent []string // every request of a reading, in order
				tr := observationTransport(func(r *http.Request) (*http.Response, error) {
					_ = r.ParseForm()
					id := r.Form.Get("id") + r.Form.Get("id[]")
					for _, prefix := range []string{"/torrents/info/", "/cloud/explore/", "/api/jobs/"} {
						if s, ok := strings.CutPrefix(r.URL.Path, prefix); ok {
							id = s
						}
					}
					if r.URL.Path == "/cloud/status" {
						var of struct{ RequestID string }
						_ = json.NewDecoder(r.Body).Decode(&of)
						id = of.RequestID
					}
					sent = append(sent, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+strings.TrimSuffix(id, path.Base(r.URL.Path))))
					status, body, header := http.StatusOK, "", http.Header{}
					if id != "" {
						reads[id]++
						switch {
						case has("cut") && id == "9":
							status = http.StatusPartialContent
						case has("error") && id == "9":
							return nil, fmt.Errorf("connection lost")
						}
					}
					name := map[string]string{"1": "Signal.S01E02.mkv", "9": "Signal.S01E02.mkv", "5": "Signal.S01E05.mkv"}[id]
					size := map[string]string{config.DebridRealDebrid: `,"bytes":1024`, config.DebridTorBox: `,"size":1024`, config.DebridAllDebrid: `,"s":1024`, config.DebridOffcloud: `,"size":1024`, config.DebridTorrin: `,"size":1024`}[kind]
					if has("unsized") && id == "9" {
						size = ""
					}
					more := map[string]string{} // extras alike, that cannot be opened
					if has("odd") {
						more = map[string]string{
							config.DebridRealDebrid: `,{"id":7,"path":"/Extra.mkv","bytes":7,"selected":0},{"id":7,"path":"/extra.mkv","selected":0}`,
							config.DebridTorBox:     `,{"id":7,"name":"Extra.mkv","size":7},{"id":7,"name":"extra.mkv","zipped":true}`,
							config.DebridAllDebrid:  `,{"n":"Extra.mkv","s":7},{"n":"extra.mkv","s":7}`,
							config.DebridOffcloud:   `,{"path":"Extra.mkv","size":7},{"path":"extra.mkv","size":7}`,
						}
					}
					user := "owner"
					if has("swapped") {
						user = "other"
					}
					item := func(id string) string {
						if id, ok := strings.CutSuffix(id, "!"); ok {
							return map[string]string{
								config.DebridRealDebrid: `{"id":"` + id + `","hash":"` + hash + `","status":"dead"}`,
								config.DebridTorBox:     `{"id":` + id + `,"hash":"` + hash + `","download_state":"expired","download_finished":true}`,
								config.DebridAllDebrid:  `{"id":` + id + `,"hash":"` + hash + `","statusCode":11}`,
								config.DebridOffcloud:   `{"requestId":"` + id + `","originalLink":"magnet:?xt=urn:btih:` + hash + `","status":"error"}`,
								config.DebridTorrin:     `{"id":"` + id + `","info_hash":"` + hash + `","status":"failed","created_at":"2026-01-02T03:04:05Z"}`,
							}[kind]
						}
						return map[string]string{
							config.DebridOffcloud:   `{"requestId":"` + id + `","originalLink":"magnet:?xt=urn:btih:` + hash + `","status":"downloaded"}`,
							config.DebridTorrin:     `{"id":"` + id + `","info_hash":"` + hash + `","status":"complete","created_at":"2026-01-02T03:04:05Z","stream_urls":[{"file_name":"` + name + `","signed_url":"https://torrin.example/x"` + size + `}]}`,
							config.DebridRealDebrid: `{"id":"` + id + `","hash":"` + hash + `","status":"downloaded","bytes":1024,"progress":100}`,
							config.DebridTorBox:     `{"id":` + id + `,"hash":"` + hash + `","download_state":"cached","download_present":true,"download_finished":true,"files":[{"id":1,"name":"` + name + `"` + size + `}` + more[kind] + `]}`,
							config.DebridAllDebrid:  `{"id":` + id + `,"hash":"` + hash + `","statusCode":4}`,
						}[kind]
					}
					// Always one more: an empty account loses nothing.
					listed := []string{strings.ReplaceAll(item("2"), hash, strings.Repeat("b", 40))}
					for _, s := range lists {
						if len(strings.TrimSuffix(s, "!")) == 1 {
							listed = append(listed, item(s))
						}
					}
					all := strings.Join(listed, ",")
					if has("partial") && id == "" && r.URL.Path != "/user" && r.URL.Path != "/user/me" && r.URL.Path != "/v4/user" && r.URL.Path != "/account/info" {
						status = http.StatusPartialContent
					}
					switch exists := has(id); {
					case r.URL.Path == "/user":
						body = `{"username":"` + user + `","type":"premium"}`
					case r.URL.Path == "/user/me":
						body = `{"success":true,"data":{"email":"` + user + `","plan":1}}`
					case r.URL.Path == "/v4/user":
						body = `{"status":"success","data":{"user":{"username":"` + user + `","isPremium":true}}}`
					case r.URL.Path == "/account/info":
						body = `{"user_id":"` + user + `","is_premium":true}`
					case r.URL.Path == "/api/me":
						body = `{"email":"` + user + `"}`
					case r.URL.Path == "/cloud/history", r.URL.Path == "/api/jobs":
						body = "[" + all + "]"
					case r.URL.Path == "/cloud/status" && exists:
						body = item(id)
					case r.URL.Path == "/cloud/status" && has(id+"!"):
						body = item(id + "!")
					case r.URL.Path == "/cloud/status", r.URL.Path == "/cloud/explore/"+id && !exists && !has(id+"!"):
						status, body = http.StatusNotFound, `{"error":"Transfer not found"}`
					case r.URL.Path == "/cloud/explore/"+id && exists:
						body = `[{"id":"1","path":"` + name + `","url":"https://offcloud.example/x"` + size + `}` + more[kind] + `]`
					case r.URL.Path == "/api/jobs/"+id && exists:
						body = item(id)
					case r.URL.Path == "/queued/getqueued":
						body = `{"success":true,"data":[]}`
					case r.URL.Path == "/torrents":
						header.Set("X-Total-Count", fmt.Sprint(len(listed)))
						body = "[" + all + "]"
					case strings.HasPrefix(r.URL.Path, "/torrents/info/") && exists:
						body = `{"id":"` + id + `","hash":"` + hash + `","status":"downloaded","files":[{"id":1,"path":"/` + name + `","selected":1` + size + `}` + more[kind] + `],"links":["https://rd.example/x"]}`
					case strings.HasPrefix(r.URL.Path, "/torrents/info/"):
						status, body = http.StatusNotFound, `{"error":"unknown_ressource","error_code":7}`
					case r.URL.Path == "/torrents/mylist" && id == "":
						body = `{"success":true,"data":[` + all + `]}`
					case r.URL.Path == "/torrents/mylist" && exists:
						body = `{"success":true,"data":` + item(id) + `}`
					case r.URL.Path == "/torrents/mylist":
						status, body = http.StatusNotFound, `{"success":true,"error":"ITEM_NOT_FOUND","data":{}}`
					case r.URL.Path == "/v4.1/magnet/status" && id == "":
						body = `{"status":"success","data":{"magnets":[` + all + `]}}`
					case r.URL.Path == "/v4.1/magnet/status" && exists:
						body = `{"status":"success","data":{"magnets":` + item(id) + `}}`
					case r.URL.Path == "/v4/magnet/files" && exists:
						body = `{"status":"success","data":{"magnets":[{"id":"` + id + `","files":[{"n":"` + name + `","l":"https://ad.example/x"` + size + `}` + more[kind] + `]}]}}`
					case strings.HasPrefix(r.URL.Path, "/v4"):
						body = `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`
					default:
						t.Errorf("unexpected %s %s", r.Method, r.URL)
						return nil, fmt.Errorf("unexpected request")
					}
					return &http.Response{Request: r, StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{p}}, debrid.Options{Now: h.clock.now, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: tr}}})
				t.Cleanup(func() { svc.Close() })
				o := svc.ObserveKeepAccount(ctx, "p", h.clock.database)
				if o.Err != nil || o.AccountFP == "" {
					t.Fatal(o.Err)
				}
				h.rec = &Reconcile{Observe: svc.ObserveKeepAccount, RemovalStarted: func(_ context.Context, credential, id, of string) (bool, error) {
					if credential != o.CredentialFP || of != hash || id == "1" {
						t.Errorf("removal check of %q %q", id, of)
					}
					if has("noclaims") {
						return false, fmt.Errorf("database is locked")
					}
					return has("removing"), nil
				}}
				h.step = func(context.Context, keep.Job) Result {
					return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, j keep.Job) error {
						route := keep.Route{ProviderID: "p", AccountFP: o.AccountFP, ItemID: "1", Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}}
						return s.Publish(ctx, j, keep.Hold{Protocol: "torrent", ContentKey: hash, VaultKey: "bt:" + hash}, route, keep.Binding{BoundBy: keep.BoundByMatch, FilePath: "Signal.S01E02.mkv", FileSize: 1024})
					}}
				}
				j := h.job(1, keep.Job{})
				h.start()
				sleep := h.settle()
				// The descriptor's proof, which the matcher would have given.
				must(h.db.ExecContext(ctx, `UPDATE keep_bindings SET payload_crc=7`))
				for i, next := range tc.readings {
					lists, sent = strings.Fields(next.lists), nil
					before := reads["9"]
					h.elapse(sleep)
					sleep = h.settle()
					if got := strings.Join(sent, ", "); proves && n == 0 && got != requests[kind][i] {
						t.Errorf("reading %d sent %s, want %s", i+1, got, requests[kind][i])
					}
					if has("removing") && reads["9"] != before {
						t.Errorf("reading %d read the files of an item being removed", i+1)
					}
					got := must(h.view.Page(ctx, 0, 1, keep.Evidence{Configured: map[string]string{"p": o.CredentialFP}})).Keeps[0].Rows[0].State.String()
					routes := must(h.view.AllRoutes(ctx, must(h.view.Bindings(ctx, j.KeepID))[0].HoldID))
					for _, r := range routes {
						got += fmt.Sprintf(" %s:%s/%d", r.ItemID, r.Status, r.Misses)
						if r.ItemID == "9" && (r.Origin != keep.OriginMatched || !r.Selection.Covers("Signal.S01E02.mkv")) {
							t.Errorf("reading %d: new copy recorded as %+v", i+1, r)
						}
					}
					want := next.want
					if !proves {
						want = strings.ReplaceAll(want, " 1:failed/1", failed1)
					}
					if got != want {
						t.Errorf("reading %d lists %q: %s, want %s", i+1, next.lists, got, want)
					}
				}
				if n := h.visited(j.ID); n != 1 {
					t.Errorf("the job ran %d times", n)
				}
				if reads["9"] > 2*len(tc.readings) {
					t.Errorf("%d reads of the new copy", reads["9"])
				}
				h.quiet(sleep)
			})
		}
	}
}

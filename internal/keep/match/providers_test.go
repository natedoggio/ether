package match

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

type providerTransport func(*http.Request) (*http.Response, error)

func (f providerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Every measured kind must have an open dispatch at the wire and pay
// exactly once. Other kinds make no mutation, including plugin providers.
func TestExecuteProviders(t *testing.T) {
	measured := []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridOffcloud}
	off := []string{config.DebridTorrin, config.DebridDebridLink, config.DebridPremiumize, config.DebridDebridge, "plugin:fixture"}
	for _, kind := range append(slices.Clone(config.DebridKinds), "plugin:fixture") {
		on := slices.Contains(measured, kind)
		if !on && !slices.Contains(off, kind) {
			t.Fatalf("missing expectation for %s", kind)
		}
		cases := []string{"disabled"}
		if on {
			cases = append(cases, "ready", "pending", "refused", "failed")
			if kind == config.DebridRealDebrid {
				cases = append(cases, "selection-denied", "permission", "link-denied")
			}
			if kind != config.DebridOffcloud {
				cases = append(cases, "account-full")
			}
		}
		for _, state := range cases {
			t.Run(kind+"/"+state, func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				s.Download = func() bool { return state == "pending" }
				adds := 0
				transport := scriptedProvider(t, s, j, kind, state, &adds)
				cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}}}
				svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
				t.Cleanup(svc.Close)
				if state != "disabled" {
					check(t, svc.SetKeepAdds(true, measured...))
				}
				if !on && !errors.Is(svc.SetKeepAdds(true, kind), debrid.ErrKeepUnmeasured) {
					t.Fatal("unexpected measured kind")
				}
				s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
				r := s.NewPass().Run(ctx, j)
				if state == "disabled" {
					if adds != 0 || r.Settle != nil || r.Verdict != runner.AddsOff {
						t.Fatal(adds, r)
					}
					return
				}
				got := settle(t, s, j, r)
				rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				if adds != 1 || got.Adds != 1 {
					t.Fatal(adds, got, r.Settle, r.Err)
				}
				if state == "selection-denied" || state == "permission" {
					reason := "no selectable file"
					if state == "permission" {
						reason = "permission denied"
					}
					if len(rows) != 1 || rows[0].ItemID != "77" || rows[0].SelectCount != 1 || terminal(got)[rankedRows(1)[0].ID] || got.SelectionStop != reason || got.Outcome != keep.JobSelectionStopped || got.Park != keep.ParkEvidence {
						t.Fatal(got, r.Settle, r.Err, rows)
					}
				} else if state == "link-denied" {
					if got.SelectionStop != "" || len(rows) != 0 || !terminal(got)[rankedRows(1)[0].ID] {
						t.Fatal(got, r.Err, rows)
					}
				} else if state == "account-full" {
					if terminal(got)[rankedRows(1)[0].ID] || got.Attempts[0].Outcome != "account-full" || !got.WaitUntil.After(executionTime) || len(rows) != 0 {
						t.Fatal(got, r.Err, rows)
					}
				} else if state == "pending" {
					if len(rows) != 1 || got.Outcome != keep.JobDownloading || kind == config.DebridTorBox && (rows[0].ItemID != "" || rows[0].QueueID != "555") {
						t.Fatal(got, rows)
					}
				} else if state == "ready" {
					if got.Status != keep.JobDone || len(rows) != 0 {
						t.Fatal(got, r.Settle, r.Err)
					}
					b := must(s.Store.Bindings(ctx, j.KeepID))[0]
					want := keep.OriginMatched
					if kind == config.DebridRealDebrid {
						want = keep.OriginAdded
					}
					if must(s.Store.AllRoutes(ctx, b.HoldID))[0].Origin != want {
						t.Fatal(r.Settle)
					}
				} else if len(rows) != 0 || got.Attempts[0].Outcome != state {
					t.Fatal(got, rows)
				}
			})
		}
	}
}

func scriptedProvider(t *testing.T, s Sources, j keep.Job, kind, state string, adds *int) providerTransport {
	return func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		code := 200
		body := map[string]string{
			"/user":          `{"username":"owner","type":"premium"}`,
			"/v4/user":       `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`,
			"/user/me":       `{"success":true,"data":{"email":"owner","plan":1}}`,
			"/account/infos": `{"success":true,"value":{"username":"owner","accountType":1}}`,
			"/account/info":  `{"user_id":"owner","is_premium":true}`,
			"/api/me":        `{"email":"owner"}`,
			"/torrents":      "[]", "/cloud/history": "[]", "/api/jobs": "[]",
			"/seedbox/list":         `{"success":true,"value":[]}`,
			"/queued/getqueued":     `{"success":true,"data":[]}`,
			"/torrents/mylist":      `{"success":true,"data":[]}`,
			"/v4.1/magnet/status":   `{"status":"success","data":{"magnets":[]}}`,
			"/unrestrict/link":      `{"download":"https://cdn.example/file","filesize":1000000000}`,
			"/v4/magnet/files":      `{"status":"success","data":{"magnets":[{"id":"77","files":[{"n":"Signal.S01E02.mkv","s":1000000000,"l":"https://alldebrid.com/f/file"}]}]}}`,
			"/v4/link/unlock":       `{"status":"success","data":{"link":"https://cdn.example/file","filesize":1000000000}}`,
			"/torrents/requestdl":   `{"success":true,"data":"https://cdn.example/file"}`,
			"/cloud/explore/77":     `[{"id":"1","path":"Signal.S01E02.mkv","size":1000000000,"url":"https://cdn.example/file"}]`,
			"/cache/info":           `[{"cached":true}]`,
			"/torrents/checkcached": `{"success":true,"data":{}}`,
		}[path]
		hash := rankedHash(0)
		switch path {
		case "/torrents/addMagnet", "/v4/magnet/upload", "/torrents/createtorrent", "/cloud":
			(*adds)++
			rows, err := s.Store.TitleDispatches(r.Context(), j.KeepID, j.TitleKey)
			if err != nil || len(rows) != 1 || rows[0].ProviderKind != kind || rows[0].ClaimID == "" || rows[0].CachedOnly == s.Download() {
				t.Errorf("dispatch at send: %+v %v", rows, err)
			}
			switch kind {
			case config.DebridRealDebrid:
				code, body = 201, `{"id":"77"}`
				if state == "account-full" {
					code, body = 403, `{"error":"too_many_active_downloads","error_code":21}`
				}
				if state == "refused" {
					code, body = 451, `{"error":"infringing_file","error_code":35}`
				}
			case config.DebridAllDebrid:
				body = `{"status":"success","data":{"magnets":[{"id":77,"ready":false}]}}`
				if state == "account-full" {
					body = `{"status":"error","error":{"code":"MAGNET_TOO_MANY","message":"full"}}`
				}
				if state == "refused" {
					body = `{"status":"error","error":{"code":"MAGNET_INFRINGING_FILE","message":"blocked"}}`
				}
			case config.DebridTorBox:
				body = `{"success":true,"data":{"torrent_id":77}}`
				if state == "account-full" {
					body = `{"success":false,"error":"ACTIVE_LIMIT","detail":"full"}`
				}
				if state == "pending" {
					body = fmt.Sprintf(`{"success":true,"data":{"queued_id":555,"hash":"%s"}}`, hash)
				}
				if state == "refused" {
					body = `{"success":false,"error":"DOWNLOAD_TOO_LARGE","detail":"too large"}`
				}
			case config.DebridOffcloud:
				body = `{"requestId":"77"}`
				if state == "refused" {
					body = `{"error":"blocked (dmca)"}`
				}
			}
		case "/torrents/selectFiles/77":
			code, body = 451, `{"error":"infringing_file","error_code":35}`
			if state == "permission" {
				code, body = 403, `{"error":"permission_denied","error_code":9}`
			}
		case "/unrestrict/link":
			if state == "link-denied" {
				code, body = 451, `{"error":"infringing_file","error_code":35}`
			}
		case "/torrents/info/77":
			status := "downloading"
			if state == "selection-denied" || state == "permission" {
				status = "waiting_files_selection"
			}
			if state == "ready" || state == "link-denied" {
				status = "downloaded"
			}
			if state == "failed" {
				status = "dead"
			}
			body = fmt.Sprintf(`{"id":"77","hash":"%s","status":"%s","files":[{"id":1,"path":"/Signal.S01E02.mkv","bytes":1000000000,"selected":1}],"links":["https://rd.example/file"]}`, hash, status)
		case "/v4.1/magnet/status":
			if r.URL.Query().Get("id") != "" {
				status := 1
				if state == "ready" {
					status = 4
				}
				if state == "failed" {
					status = 11
				}
				body = fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":77,"hash":"%s","statusCode":%d}]}}`, hash, status)
			}
		case "/torrents/mylist":
			if r.URL.Query().Get("id") != "" {
				body = fmt.Sprintf(`{"success":true,"data":{"id":77,"hash":"%s","download_present":true,"files":[]}}`, hash)
				if state == "ready" {
					body = fmt.Sprintf(`{"success":true,"data":{"id":77,"hash":"%s","download_present":true,"download_finished":true,"download_state":"completed","files":[{"id":1,"name":"Signal.S01E02.mkv","size":1000000000}]}}`, hash)
				}
			}
		case "/cloud/status":
			body = `{"status":"downloading"}`
			if state == "ready" {
				body = `{"status":"downloaded"}`
			}
			if state == "failed" {
				body = `{"status":"error"}`
			}
		}
		if body == "" {
			t.Errorf("unexpected request %s", path)
			return nil, errors.New("unexpected request")
		}
		h := http.Header{}
		if path == "/torrents" {
			h.Set("X-Total-Count", "0")
		}
		return &http.Response{Request: r, StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

// Through the real Real-Debrid service: an add whose answer is lost is
// uncertain, and Ether restarts (a new service on the same database: the
// provider layer's in-memory send guard is gone). A clean listing at +61 s
// waits; one after the send window (+241 s), with Real-Debrid's authority
// to prove absence, closes it as an unconfirmed miss and the same release
// goes to the provider again, charged once more. A listing answered 206
// with a whole body is partial, as in the scheduled reading: the add stays
// open and nothing is sent.
func TestUncertainAddResentThroughAdmission(t *testing.T) {
	for _, tc := range []struct {
		name    string
		partial bool
	}{
		{"clean listing after a restart: sent again after the window", false},
		{"listing answered 206: partial, stays open", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			s.Download = func() bool { return false }
			adds, lost, partial := 0, false, false
			scripted := scriptedProvider(t, s, j, config.DebridRealDebrid, "ready", &adds)
			transport := providerTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/torrents/addMagnet" && !lost {
					lost = true
					adds++
					return nil, errors.New("connection reset by peer")
				}
				resp, err := scripted(r)
				if partial && err == nil && r.Method == http.MethodGet && r.URL.Path == "/torrents" {
					resp.StatusCode = http.StatusPartialContent
				}
				return resp, err
			})
			db := store.OpenTest(t)
			// The service's background work reads its clock too.
			var clock atomic.Int64
			clock.Store(executionTime.UnixNano())
			start := func() *debrid.Service {
				cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}}}
				svc := debrid.NewService(cfg, debrid.Options{DB: db, InstallID: s.InstallID, Now: func() time.Time { return time.Unix(0, clock.Load()).UTC() },
					ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
				t.Cleanup(svc.Close)
				check(t, svc.SetKeepAdds(true, config.DebridRealDebrid))
				s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
				return svc
			}
			at := func(now time.Time) {
				clock.Store(now.UnixNano())
				s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			}
			start()
			r := s.NewPass().Run(ctx, j)
			j = settle(t, s, j, r)
			rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			if adds != 1 || len(rows) != 1 || rows[0].ItemID != "" {
				t.Fatalf("first add: %d requests, open %+v, receipt %+v", adds, rows, r.Settle)
			}
			svc := start() // the restart
			partial = tc.partial
			reconcile := func(now time.Time) []keep.Dispatch {
				at(now)
				src := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime}
				open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				if len(open) == 1 {
					in, _ := src.Pass()(ctx, open[0])
					must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
				}
				return must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			}
			if open := reconcile(rows[0].ReadAt.Add(time.Second)); len(open) != 1 || adds != 1 {
				t.Fatalf("at +61 s: open %+v, %d add requests", open, adds)
			}
			open := reconcile(rows[0].AuthorizedAt.Add(keep.DispatchSendBound + keep.DispatchSendWindow + keep.DispatchReadAfter + time.Second))
			j = leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
			r = s.NewPass().Run(ctx, j)
			if tc.partial {
				if len(open) != 1 || adds != 1 || !errors.Is(r.Err, keep.ErrTitleAddOpen) {
					t.Fatalf("partial listing: open %+v, %d add requests, result %+v", open, adds, r)
				}
				return
			}
			if len(open) != 0 || !slices.ContainsFunc(j.Attempts, func(a keep.Attempt) bool { return a.Outcome == "unconfirmed-miss" }) {
				t.Fatalf("after the window: open %+v, attempts %+v", open, j.Attempts)
			}
			if adds != 2 || r.Settle == nil {
				t.Fatalf("second run: %d add requests, result %+v", adds, r)
			}
			if got := settle(t, s, j, r); got.Adds != 2 || got.Attempts[len(got.Attempts)-1].ReleaseID != "r000" {
				t.Fatalf("charged %d, attempts %+v", got.Adds, got.Attempts)
			}
		})
	}
}

// Only a complete, clean walk settles an uncertain add as a miss; every
// listing shape that leaves the reading partial waits. Through the real
// services, after a restart, read once past the resend gate:
//
//	shape                                   now
//	RD 200 [] (count 0)                     closed, unconfirmed-miss
//	RD 204, no body (count 0)               waits
//	RD 200 [] with a count of 5             waits
//	RD prefix stop (byte budget, 100 rows)  waits
//	RD page past the cap, then 100 of 100   waits
//	RD 206 []                               waits
//	RD 206 100-row page, then prefix stop   waits
//	TorBox list [] and queue 204            waits
func TestReconcileListingShapes(t *testing.T) {
	big := "[" + strings.Repeat(" ", 4<<20+16)
	var hundred []string
	for i := range 100 {
		hundred = append(hundred, fmt.Sprintf(`{"id":"%d","hash":"%040x","status":"downloaded"}`, i+1000, i+1000))
	}
	rdPrefix := func(status int, total string) func(*http.Request) (int, string, http.Header) {
		return func(r *http.Request) (int, string, http.Header) {
			count := http.Header{"X-Total-Count": {total}}
			if r.URL.Query().Get("limit") != "100" {
				return 200, big, count
			}
			return status, "[" + strings.Join(hundred, ",") + "]", count
		}
	}
	count := func(n string) http.Header { return http.Header{"X-Total-Count": {n}} }
	for _, tc := range []struct {
		name    string
		kind    string
		path    string
		listing func(*http.Request) (int, string, http.Header)
		outcome string // "": still open
	}{
		{"RD 200 []", config.DebridRealDebrid, "/torrents", func(*http.Request) (int, string, http.Header) { return 200, "[]", count("0") }, "unconfirmed-miss"},
		{"RD 204, no body", config.DebridRealDebrid, "/torrents", func(*http.Request) (int, string, http.Header) { return 204, "", count("0") }, ""},
		{"RD 200 [] with a count of 5", config.DebridRealDebrid, "/torrents", func(*http.Request) (int, string, http.Header) { return 200, "[]", count("5") }, ""},
		{"RD prefix stop", config.DebridRealDebrid, "/torrents", rdPrefix(200, "5000"), ""},
		{"RD page past the cap, then all 100 rows", config.DebridRealDebrid, "/torrents", rdPrefix(200, "100"), ""},
		{"RD 206 []", config.DebridRealDebrid, "/torrents", func(*http.Request) (int, string, http.Header) { return 206, "[]", count("0") }, ""},
		{"RD 206 100-row page, then the prefix stop", config.DebridRealDebrid, "/torrents", rdPrefix(206, "5000"), ""},
		{"TorBox list [] and queue 204", config.DebridTorBox, "/queued/getqueued", func(*http.Request) (int, string, http.Header) { return 204, "", nil }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			s.Download = func() bool { return false }
			adds, lost, shaped := 0, false, false
			scripted := scriptedProvider(t, s, j, tc.kind, "ready", &adds)
			transport := providerTransport(func(r *http.Request) (*http.Response, error) {
				if (r.URL.Path == "/torrents/addMagnet" || r.URL.Path == "/torrents/createtorrent") && !lost {
					lost = true
					adds++
					return nil, errors.New("connection reset by peer")
				}
				if shaped && r.Method == http.MethodGet && r.URL.Path == tc.path {
					status, body, h := tc.listing(r)
					if h == nil {
						h = http.Header{}
					}
					return &http.Response{Request: r, StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				return scripted(r)
			})
			db := store.OpenTest(t)
			var clock atomic.Int64
			clock.Store(executionTime.UnixNano())
			start := func() *debrid.Service {
				cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: tc.kind, Enabled: true, APIKey: "test-key-123"}}}
				svc := debrid.NewService(cfg, debrid.Options{DB: db, InstallID: s.InstallID, Now: func() time.Time { return time.Unix(0, clock.Load()).UTC() },
					ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
				t.Cleanup(svc.Close)
				check(t, svc.SetKeepAdds(true, tc.kind))
				s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
				return svc
			}
			start()
			j = settle(t, s, j, s.NewPass().Run(ctx, j))
			rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			if adds != 1 || len(rows) != 1 || rows[0].ItemID != "" {
				t.Fatalf("first add: %d requests, open %+v", adds, rows)
			}
			svc := start() // the restart
			shaped = true
			now := rows[0].AuthorizedAt.Add(keep.DispatchSendBound + keep.DispatchSendWindow + keep.DispatchReadAfter + time.Second)
			clock.Store(now.UnixNano())
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			src := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime}
			in, _ := src.Pass()(ctx, rows[0])
			must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
			open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			var last string
			if a := must(s.Store.Job(ctx, j.ID)).Attempts; len(a) > 0 {
				last = a[len(a)-1].Outcome
			}
			switch {
			case tc.outcome == "" && len(open) != 1:
				t.Fatalf("closed (%q), want open; evidence %+v", last, in.Reading)
			case tc.outcome != "" && (len(open) != 0 || last != tc.outcome):
				t.Fatalf("open %d, last %q, want closed %q; evidence %+v", len(open), last, tc.outcome, in.Reading)
			}
		})
	}
}

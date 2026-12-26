package match

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// shelfItem is a finished item of an account.
type shelfItem struct {
	id, hash, file string
	gone           bool
}

// shelf is what the accounts of a test hold, in the words of each provider.
type shelf struct {
	kind         string
	items        []*shelfItem
	lists, asked int // of the whole account or its newest page; by an id
}

func (a *shelf) list() (string, bool) {
	var rows []string
	for _, it := range a.items {
		if !it.gone {
			rows = append(rows, a.row(it))
		}
	}
	all := strings.Join(rows, ",")
	switch a.kind {
	case config.DebridAllDebrid:
		return `{"status":"success","data":{"magnets":[` + all + `]}}`, true
	case config.DebridTorBox:
		return `{"success":true,"data":[` + all + `]}`, true
	}
	return "[" + all + "]", true
}

func (a *shelf) row(it *shelfItem) string {
	switch a.kind {
	case config.DebridAllDebrid:
		return fmt.Sprintf(`{"id":%s,"hash":%q,"statusCode":4}`, it.id, it.hash)
	case config.DebridTorBox:
		return fmt.Sprintf(`{"id":%s,"hash":%q,"download_state":"completed","download_present":true,"download_finished":true,"files":[{"id":1,"name":%q,"size":1000000000}]}`, it.id, it.hash, it.file)
	case config.DebridOffcloud:
		return fmt.Sprintf(`{"requestId":%q,"originalLink":"magnet:?xt=urn:btih:%s","status":"downloaded"}`, it.id, it.hash)
	}
	return fmt.Sprintf(`{"id":%q,"hash":%q,"status":"downloaded","files":[{"id":1,"path":"/%s","bytes":1000000000,"selected":1}],"links":["https://rd.example/file"]}`, it.id, it.hash, it.file)
}

// answer is false for a request that is not about the items.
func (a *shelf) answer(r *http.Request) (code int, body string, ok bool) {
	path, id := r.URL.Path, ""
	switch {
	case path == "/torrents" || path == "/cloud/history" || (path == "/v4.1/magnet/status" || path == "/torrents/mylist") && r.URL.Query().Get("id") == "":
		a.lists++
		body, ok = a.list()
		return 200, body, ok
	case path == "/v4.1/magnet/status" || path == "/torrents/mylist":
		id = r.URL.Query().Get("id")
	case strings.HasPrefix(path, "/torrents/info/"):
		id = strings.TrimPrefix(path, "/torrents/info/")
	case strings.HasPrefix(path, "/cloud/explore/"):
		id = strings.TrimPrefix(path, "/cloud/explore/")
	case path == "/cloud/status":
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		var in struct{ RequestID string }
		_ = json.Unmarshal(raw, &in)
		id = in.RequestID
	case path == "/v4/magnet/files":
		_ = r.ParseForm()
		id = r.Form.Get("id[]")
	default:
		return 0, "", false
	}
	a.asked++
	for _, it := range a.items {
		switch {
		case it.id != id || it.gone:
		case path == "/v4/magnet/files":
			return 200, fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":%q,"files":[{"n":%q,"s":1000000000,"l":"https://alldebrid.com/f/file"}]}]}}`, id, it.file), true
		case strings.HasPrefix(path, "/cloud/explore/"):
			return 200, fmt.Sprintf(`[{"id":"1","path":%q,"size":1000000000,"url":"https://cdn.example/file"}]`, it.file), true
		case path == "/v4.1/magnet/status":
			return 200, `{"status":"success","data":{"magnets":[` + a.row(it) + `]}}`, true
		case path == "/torrents/mylist":
			return 200, `{"success":true,"data":` + a.row(it) + `}`, true
		default:
			return 200, a.row(it), true
		}
	}
	switch a.kind {
	case config.DebridAllDebrid:
		return 200, `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"This magnet ID does not exists or is invalid"}}`, true
	case config.DebridTorBox:
		return 404, `{"success":false,"error":"ITEM_NOT_FOUND","detail":"Item not found.","data":null}`, true
	case config.DebridOffcloud:
		return 404, `{"error":"Transfer not found"}`, true
	}
	return 404, `{"error":"unknown_ressource","error_code":7}`, true
}

// accounts is a service with an account of each kind, in this order. now is
// its clock and the database's.
func accounts(t *testing.T, s Sources, now *time.Time, rest providerTransport, answers func(*http.Request) (int, string, bool), kinds ...string) *debrid.Service {
	t.Helper()
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return *now, nil })
	cfg := config.Debrid{RemoveUncached: true}
	var adding []string
	for i, kind := range kinds {
		cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: fmt.Sprint("account-", i), Kind: kind, Enabled: true, Priority: i, APIKey: "test-key-123"})
		if kind != config.DebridDebridLink {
			adding = append(adding, kind)
		}
	}
	transport := providerTransport(func(r *http.Request) (*http.Response, error) {
		code, body, ok := answers(r)
		if !ok {
			return rest(r)
		}
		h := http.Header{}
		if r.URL.Path == "/torrents" {
			h.Set("X-Total-Count", fmt.Sprint(strings.Count(body, `"status"`)))
		}
		return &http.Response{Request: r, StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, Now: func() time.Time { return *now },
		ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
	t.Cleanup(svc.Close)
	check(t, svc.SetKeepAdds(true, adding...))
	return svc
}

// leading is the context of the Keep leader, which writes down whose account
// it read.
func leading(t *testing.T, s Sources) context.Context {
	return debrid.WithKeepReadings(t.Context(), s.Store.DatabaseTime, func(ctx context.Context, o debrid.Observation) error {
		return s.Store.RememberAccount(ctx, o.ProviderID, o.CredentialFP, o.AccountFP, func() bool { return true })
	})
}

// An account that cannot be read does not keep a title from the others: a
// refused login and one that takes no adds at once, any other after its third
// failed reading in a row. Until then, and when no other account can take the
// title, the title waits and says which account it was.
func TestUnreadableAccountStopsNoOther(t *testing.T) {
	refusedLogin := func(r *http.Request) (int, string, bool) {
		return 401, `{"error":"bad_token","error_code":8}`, r.URL.Path == "/user"
	}
	brokenList := func(r *http.Request) (int, string, bool) {
		return 502, `{"error":"x"}`, r.URL.Path == "/torrents" || r.URL.Path == "/seedbox/list"
	}
	const ad = config.DebridAllDebrid
	for _, tc := range []struct {
		name  string
		first func(*http.Request) (int, string, bool) // of the first account
		kinds []string
		state string // of an add on AllDebrid
		adds  int    // the run in which it leaves; 0 is never
	}{
		{"a refused login", refusedLogin, []string{config.DebridRealDebrid, ad}, "ready", 1},
		{"no list", brokenList, []string{config.DebridRealDebrid, ad}, "ready", 3},
		{"no list, on a kind without adds", brokenList, []string{config.DebridDebridLink, ad}, "ready", 1},
		{"guard: a refused login, and no other account", refusedLogin, []string{config.DebridRealDebrid}, "", 0},
		{"guard: no list, and no other account", brokenList, []string{config.DebridRealDebrid}, "", 0},
	} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, picked %t", tc.name, picked), func(t *testing.T) {
				s, j := execution(t)
				rows := rankedRows(1)
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
				s.Download = func() bool { return true }
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rows[0]).encode()
					j = must(s.Store.UpdateJob(t.Context(), j))
				}
				now, adds := executionTime, 0
				svc := accounts(t, s, &now, scriptedProvider(t, s, j, ad, tc.state, &adds), tc.first, tc.kinds...)
				s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
				for run := 1; run <= 5; run++ {
					j = leaseJob(t, s, j)
					r := s.NewPass().Run(leading(t, s), j)
					if want := tc.adds != 0 && run == tc.adds; (adds == 1) != want || !want && r.Verdict != runner.AccountUnreadable {
						t.Fatalf("run %d: %d adds, %v: %v", run, adds, r.Verdict, r.Err)
					}
					if adds == 1 {
						if r.Settle == nil {
							t.Fatalf("run %d: %+v", run, r)
						}
						break
					}
					now = now.Add(31 * time.Minute)
				}
			})
		}
	}
}

// A release that is not cached on the account that can be read may be on the
// one that cannot: the title waits for that one, and says so.
func TestReleaseWaitsForTheUnreadableAccount(t *testing.T) {
	s, j := execution(t)
	rows := rankedRows(1)
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
	s.Download = func() bool { return false }
	now, adds := executionTime, 0
	svc := accounts(t, s, &now, scriptedProvider(t, s, j, config.DebridOffcloud, "", &adds), func(r *http.Request) (int, string, bool) {
		if r.URL.Path == "/cache/info" {
			return 200, `[{"cached":false}]`, true
		}
		return 401, `{"error":"bad_token","error_code":8}`, r.URL.Path == "/user"
	}, config.DebridRealDebrid, config.DebridOffcloud)
	s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
	r := s.NewPass().Run(leading(t, s), j)
	if adds != 0 || r.Verdict != runner.AccountUnreadable || r.Err == nil || !strings.Contains(r.Err.Error(), "account-0") {
		t.Errorf("%d adds, %v: %v", adds, r.Verdict, r.Err)
	}
}

// An account whose list was read whole and has failed since still serves what it
// had then: the title is bound to its copy, which is asked for by its id.
func TestCopyIsFoundWhileTheListFails(t *testing.T) {
	for _, kind := range measuredKinds {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, picked %t", kind, picked), func(t *testing.T) {
				s, j := execution(t)
				rows := rankedRows(1)
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rows[0]).encode()
					j = must(s.Store.UpdateJob(t.Context(), j))
				}
				a := &shelf{kind: kind, items: []*shelfItem{{id: "77", hash: rankedHash(0), file: member}}}
				const halfHours = 11
				now, down, adds := executionTime.Add(-halfHours*30*time.Minute), false, 0
				svc := accounts(t, s, &now, scriptedProvider(t, s, j, kind, "", &adds), func(r *http.Request) (int, string, bool) {
					asked := a.lists
					code, body, ok := a.answer(r)
					if down && a.lists != asked {
						return 502, `{"error":"x"}`, true
					}
					return code, body, ok
				}, kind)
				s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
				s.Inventories(leading(t, s))[0].Refresh(leading(t, s))
				if down = true; a.lists == 0 {
					t.Fatal("the list was not read")
				}
				for range halfHours { // the scheduled reading comes round
					now = now.Add(30 * time.Minute)
					svc.ObserveKeepAccounts(t.Context(), s.Store.DatabaseTime)
				}
				r := s.NewPass().Run(leading(t, s), j)
				if r.Verdict != runner.Matched || adds != 0 {
					t.Errorf("%v, %d adds: %v", r.Verdict, adds, r.Err)
				}
				if r.Release != nil {
					r.Release()
				}
			})
		}
	}
}

// An account that asks Ether to slow down cannot be read, and the title says
// both that and when it is tried again. A wait for a slot of Ether's own is no
// such account.
func TestThrottledAccountIsUnreadable(t *testing.T) {
	for _, kind := range measuredKinds {
		t.Run(kind, func(t *testing.T) {
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
			s.Download = func() bool { return true }
			now, adds := executionTime, 0
			svc := accounts(t, s, &now, scriptedProvider(t, s, j, kind, "", &adds), func(*http.Request) (int, string, bool) {
				return 429, `{"error":"x"}`, true
			}, kind)
			s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
			r := s.NewPass().Run(leading(t, s), j)
			if until := core.SourceRetryAt(r.Err); r.Verdict != runner.AccountUnreadable || !until.After(now) || adds != 0 {
				t.Errorf("%v until %v, %d adds: %v", r.Verdict, until, adds, r.Err)
			}
		})
	}
}

var measuredKinds = []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridOffcloud}

// The copy a title is bound to is in Keep's own record. After a restart it is
// asked for by its id, and no account is read for it, if it is the best
// release there is. Otherwise what stands on the account decides first.
func TestBoundCopyNeedsNoReading(t *testing.T) {
	for _, kind := range measuredKinds {
		for _, tc := range []struct {
			name  string
			first int // the release that ranks first, 0 is the bound one
			lists int
		}{
			{"the best release", 0, 0},
			{"guard: a better one is on the account", 1, 1},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				s, j := execution(t)
				rows := rankedRows(2)
				search := rows[:1]
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return search, nil }
				a := &shelf{kind: kind, items: []*shelfItem{{id: "77", hash: rankedHash(0), file: member}, {id: "78", hash: rankedHash(1), file: member}}}
				now := executionTime
				start := func() {
					s.Inventories = accounts(t, s, &now, scriptedProvider(t, s, j, kind, "", new(int)), a.answer, kind).KeepInventories
				}
				start()
				j = finish(t, s, j, s.NewPass().Run(leading(t, s), j))
				if b := must(s.Store.Bindings(t.Context(), j.KeepID)); len(b) != 1 || a.lists == 0 {
					t.Fatalf("bindings %+v, %d lists", b, a.lists)
				}
				start()
				if a.lists = 0; tc.first == 1 {
					search = []core.Release{rows[1], rows[0]}
				}
				j = must(s.Store.AddJob(t.Context(), keep.Job{KeepID: j.KeepID, TitleKey: j.TitleKey, Kind: keep.JobRetry}))
				r := s.NewPass().Run(leading(t, s), leaseJob(t, s, j))
				if r.Verdict != runner.Matched || r.Attempts[0].Content != rankedHash(tc.first) {
					t.Fatalf("%v, %+v: %v", r.Verdict, r.Attempts, r.Err)
				}
				r.Release()
				if a.lists != tc.lists {
					t.Errorf("%d lists, want %d", a.lists, tc.lists)
				}
			})
		}
	}
}

// Each title asks for an item itself before it is bound to it, a finished one
// too, however lately another title of the same pass read its files or another
// job of the same title was bound to it.
func TestItemIsConfirmedForEachTitle(t *testing.T) {
	for _, kind := range measuredKinds {
		for _, tc := range []struct{ gone, picked bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
			t.Run(fmt.Sprintf("%s/gone since %t, picked then %t", kind, tc.gone, tc.picked), func(t *testing.T) {
				s, j := execution(t)
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
				a := &shelf{kind: kind, items: []*shelfItem{{id: "77", hash: rankedHash(0), file: member}}}
				now := executionTime
				s.Inventories = accounts(t, s, &now, scriptedProvider(t, s, j, kind, "", new(int)), a.answer, kind).KeepInventories
				step := s.NewPass()
				r := step.Run(leading(t, s), j)
				if r.Verdict != runner.Matched {
					t.Fatal(r.Verdict, r.Err)
				}
				r.Release()
				if a.items[0].gone = tc.gone; tc.picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
				}
				if r = step.Run(leading(t, s), j); (r.Verdict == runner.Matched) == tc.gone || r.Err != nil {
					t.Errorf("%v: %v", r.Verdict, r.Err)
				}
				if r.Release != nil {
					r.Release()
				}
			})
		}
	}
}

// A title sends at most sixteen requests about single items in one run, however
// many of them one item takes. The next run goes on where it stopped, and
// what was not asked for is never taken for an answer.
func TestRequestsOfOneRun(t *testing.T) {
	const items = maxDetails + 4
	for _, kind := range measuredKinds {
		t.Run(kind, func(t *testing.T) {
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return rankedRows(items), nil
			}
			a := &shelf{kind: kind}
			for i := range items {
				a.items = append(a.items, &shelfItem{id: fmt.Sprint(100 + i), hash: rankedHash(i), file: "Signal.S01E09.mkv"})
			}
			a.items[items-1].file = member
			now := executionTime
			s.Inventories = accounts(t, s, &now, scriptedProvider(t, s, j, kind, "", new(int)), a.answer, kind).KeepInventories
			for run := 1; ; run++ {
				a.asked = 0
				r := s.NewPass().Run(leading(t, s), j)
				if a.asked > maxDetails {
					t.Errorf("run %d: %d requests", run, a.asked)
				}
				if r.Verdict == runner.Matched {
					r.Release()
					break
				}
				if r.Verdict != runner.Retry || r.Err != nil || r.ResumeRelease == j.ResumeRelease || run == 6 {
					t.Fatalf("run %d: %v, %d requests: %v", run, r.Verdict, a.asked, r.Err)
				}
				j.ResumeRelease = r.ResumeRelease
				now = now.Add(time.Minute) // for the provider's pace
			}
		})
	}
}

// With downloads off AllDebrid gets no add whose item could not be told from
// one already there. The title goes on to the next account at once, and without
// one it waits.
func TestGoesPastAnAccountWithoutProof(t *testing.T) {
	row := `{"id":501,"hash":"` + rankedHash(0) + `","statusCode":7}` // a failed item of the torrent
	for _, next := range []bool{true, false} {
		t.Run(fmt.Sprintf("another account %t", next), func(t *testing.T) {
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
			s.Download = func() bool { return false }
			now, adds, uploads := executionTime, 0, 0
			kinds := []string{config.DebridAllDebrid, config.DebridTorBox}
			if !next {
				kinds = kinds[:1]
			}
			svc := accounts(t, s, &now, scriptedProvider(t, s, j, config.DebridTorBox, "ready", &adds), func(r *http.Request) (int, string, bool) {
				switch r.URL.Path {
				case "/v4/magnet/upload":
					uploads++
				case "/v4.1/magnet/status":
					return 200, `{"status":"success","data":{"magnets":[` + row + `]}}`, true
				}
				return 0, "", false
			}, kinds...)
			s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
			r := s.NewPass().Run(leading(t, s), j)
			if r.Release != nil {
				r.Release()
			}
			if want := map[bool]int{true: 1}[next]; uploads != 0 || adds != want || (r.Settle != nil) != next {
				t.Errorf("%d uploads, %d adds: %+v", uploads, adds, r)
			}
		})
	}
}

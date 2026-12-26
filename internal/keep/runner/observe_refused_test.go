package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// TestObserveFailedRefused: the first page marks a kept item failed, and a
// later request of the same reading has no whole, proper answer: the second
// page, or the question for an item that a whole listing leaves out. Such a
// reading counts for no failure, not even a first one. Two whole ones do. A
// bad answer about the one other item that is no refusal leaves only that item
// open.
func TestObserveFailedRefused(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		total  int
		lookup bool // the fault is in the lookup of item 2, not on page two
	}{
		{config.DebridRealDebrid, 5001, false},
		{config.DebridTorBox, 1001, false},
		{config.DebridTorBox, 3, true},
	} {
		for _, fault := range []int{429, 403, 500, http.StatusPartialContent} {
			t.Run(fmt.Sprintf("%s/lookup=%v/%d", tc.kind, tc.lookup, fault), func(t *testing.T) {
				var p failingAccount
				for _, a := range failingAccounts {
					if a.kind == tc.kind {
						p = a
					}
				}
				h := newHarness(t)
				ctx := t.Context()
				lists, faults, faulty := 0, 0, true
				tr := observationTransport(func(r *http.Request) (*http.Response, error) {
					status, body, header := 200, "", http.Header{}
					q := r.URL.Query()
					id, _ := strconv.Atoi(q.Get("id"))
					from, _ := strconv.Atoi(q.Get("offset"))
					broken := faulty && (tc.lookup && id == 2 || !tc.lookup && from > 0)
					row := func(i int) string {
						state := "good"
						if i == 1 {
							state = "failed"
						}
						return fmt.Sprintf(p.row, fmt.Sprint(i), fmt.Sprintf("%040x", i), p.states[state])
					}
					switch {
					case r.URL.Path != p.path:
						status, body = p.serve(r, "good")
					case broken && fault != http.StatusPartialContent:
						faults++
						status, body = fault, `{"error":"refused","success":false,"detail":"refused"}`
					case id != 0:
						body = `{"success":true,"data":` + row(id) + `}`
					default:
						if from == 0 {
							lists++
						}
						limit, _ := strconv.Atoi(q.Get("limit"))
						var rows []string
						for i := from + 1; i <= min(from+limit, tc.total); i++ {
							if !tc.lookup || i != 2 {
								rows = append(rows, row(i))
							}
						}
						header.Set("X-Total-Count", fmt.Sprint(tc.total))
						body = fmt.Sprintf(p.list, strings.Join(rows, ","))
					}
					if broken && fault == http.StatusPartialContent {
						faults++
						status = fault
					}
					return &http.Response{Request: r, StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				h.account(t, p.kind, tr)
				j := h.job(1, keep.Job{})
				h.job(2, keep.Job{})
				h.start()
				next := h.settle()
				copyOf := func() (status string, first bool) {
					check(t, h.db.QueryRowContext(ctx, `SELECT r.status,r.first_failed_at IS NOT NULL FROM keep_routes r JOIN keep_bindings b ON b.hold_id=r.hold_id WHERE b.keep_id=?`, j.KeepID).Scan(&status, &first))
					return
				}
				read := func() {
					t.Helper()
					before, had := lists, faults
					for range 40 { // a refusal also has turns that only wait
						h.elapse(next)
						if next = h.settle(); lists > before {
							if faulty && faults == had {
								t.Fatal("the reading met no fault")
							}
							return
						}
					}
					t.Fatal("no reading")
				}
				if tc.lookup && (fault == 500 || fault == http.StatusPartialContent) {
					read()
					if status, first := copyOf(); status != "present" || !first {
						t.Errorf("first reading: %s, first failure %v", status, first)
					}
					read()
					if status, _ := copyOf(); status != "failed" {
						t.Errorf("second reading: %s", status)
					}
					var other string
					check(t, h.db.QueryRowContext(ctx, `SELECT status FROM keep_routes WHERE item_id='2'`).Scan(&other))
					if other != "present" {
						t.Errorf("the item without an answer is %s", other)
					}
					return
				}
				for reading := 1; reading <= 3; reading++ {
					read()
					if status, first := copyOf(); status != "present" || first {
						t.Errorf("faulty reading %d: %s, first failure %v", reading, status, first)
					}
				}
				faulty = false
				read()
				if status, first := copyOf(); status != "present" || !first {
					t.Errorf("first whole reading: %s, first failure %v", status, first)
				}
				read()
				if status, _ := copyOf(); status != "failed" {
					t.Errorf("second whole reading: %s", status)
				}
			})
		}
	}
}

// account has the harness read one account of kind through tr. Each job binds
// the item of its own number there.
func (h *harness) account(t *testing.T, kind string, tr http.RoundTripper) *debrid.Service {
	t.Helper()
	cfg := config.DebridProvider{ID: "p", Kind: kind, Enabled: true, APIKey: "test-key-123"}
	fp := (debrid.Account{User: "owner"}).KeepFingerprint(cfg, nil)
	svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, debrid.Options{Now: h.clock.now, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: tr}}})
	t.Cleanup(func() { svc.Close() })
	h.rec = &Reconcile{Observe: svc.ObserveKeepAccount, RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil }}
	h.step = func(_ context.Context, j keep.Job) Result {
		return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, j keep.Job) error {
			route := keep.Route{ProviderID: "p", AccountFP: fp, ItemID: fmt.Sprint(j.KeepID), Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}, SeenAt: h.now()}
			return s.Publish(ctx, j, keep.Hold{Protocol: "torrent", ContentKey: fmt.Sprintf("%040x", j.KeepID)}, route, keep.Binding{BoundBy: keep.BoundByMatch, FilePath: "movie", FileSize: 1024})
		}}
	}
	return svc
}

// TestObserveOwnBudget: a node with a small share of the cluster's requests has
// 20 of Keep's 200 a minute. The account, its list and nine items use them
// up, and Ether sends no question about the tenth. That is no answer of the
// account: a missing copy is confirmed all the same, and the items take turns.
func TestObserveOwnBudget(t *testing.T) {
	const n, all = 10, 50 // titles 12 to 50 are well, so that the others are no outage
	p := failingAccounts[1]
	h := newHarness(t)
	lists, asked := 0, map[string]bool{}
	svc := h.account(t, p.kind, observationTransport(func(r *http.Request) (*http.Response, error) {
		code, body := p.serve(r, "good")
		switch {
		case r.URL.Path == p.path && r.URL.Query().Get("id") == "":
			lists++
			var rows []string
			for i := 1; i <= n; i++ {
				rows = append(rows, fmt.Sprintf(p.row, fmt.Sprint(i), fmt.Sprintf("%040x", i), p.states["failed"]), fmt.Sprintf(p.row, fmt.Sprint(100+i), fmt.Sprintf("%040x", i), p.states["good"]))
			}
			for i := n + 2; i <= all; i++ {
				rows = append(rows, fmt.Sprintf(p.row, fmt.Sprint(i), fmt.Sprintf("%040x", i), p.states["good"]))
			}
			body = fmt.Sprintf(p.list, strings.Join(rows, ","))
		case r.URL.Path == p.path:
			id, _ := strconv.Atoi(r.URL.Query().Get("id"))
			body = fmt.Sprintf(p.list, fmt.Sprintf(p.row, fmt.Sprint(id), fmt.Sprintf("%040x", id-100), p.states["good"]))
		case r.URL.Path == "/v4/magnet/files":
			check(t, r.ParseForm())
			id := r.PostForm.Get("id[]")
			asked[id] = true
			code, body = 200, `{"status":"success","data":{"magnets":[{"id":`+id+`,"files":[{"n":"other","s":5,"l":"https://provider.invalid/f"}]}]}}`
		}
		return &http.Response{Request: r, StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	svc.SetConcurrencyShare(func(configured int) int { return min(configured/2, 20) })
	for i := 1; i <= all; i++ {
		h.job(int64(i), keep.Job{})
	}
	h.start()
	next := h.settle()
	for reading := 1; reading <= 2; reading++ {
		for before := lists; lists == before; next = h.settle() {
			h.elapse(next)
		}
		if reading == 1 && len(asked) != n-1 {
			t.Errorf("the first reading asked for %d items", len(asked))
		}
	}
	var status string
	check(t, h.db.QueryRowContext(t.Context(), `SELECT status FROM keep_routes WHERE item_id='11'`).Scan(&status))
	if status != "gone" || len(asked) != n {
		t.Errorf("the missing copy is %s, %d of %d items asked", status, len(asked), n)
	}
}

// TestObserveRefusedFiles: the list is whole. It marks item 1 failed, beside a
// finished item 7 of its torrent, and leaves item 2 out. When the account
// refuses the question about item 7, the reading counts neither for item 1 nor
// for item 2.
func TestObserveRefusedFiles(t *testing.T) {
	for _, p := range failingAccounts {
		if !slices.Contains([]string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox}, p.kind) {
			continue // the others never prove that an item is gone
		}
		for _, status := range []int{401, 429} {
			t.Run(fmt.Sprintf("%s/%d", p.kind, status), func(t *testing.T) {
				h := newHarness(t)
				lists, refusals, refuses := 0, 0, true
				h.account(t, p.kind, observationTransport(func(r *http.Request) (*http.Response, error) {
					code, body := p.serve(r, "good")
					row := func(id string, n int, state string) string {
						return fmt.Sprintf(p.row, id, fmt.Sprintf("%040x", n), p.states[state])
					}
					lookup := r.URL.Query().Get("id")
					switch {
					case r.URL.Path == p.path && lookup == "":
						lists++
						body = fmt.Sprintf(p.list, row("1", 1, "failed")+","+row("7", 1, "good"))
					case lookup == "2" && p.kind == config.DebridTorBox:
						code, body = 404, `{"success":false,"error":"ITEM_NOT_FOUND","data":null}`
					case code == 0 || lookup != "":
						refusals++
						if code, body = 500, `{}`; refuses {
							code = status
						}
					}
					return &http.Response{Request: r, StatusCode: code, Header: http.Header{"X-Total-Count": {"2"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}))
				h.job(1, keep.Job{})
				h.job(2, keep.Job{})
				h.start()
				next := h.settle()
				read := func() {
					t.Helper()
					before, had := lists, refusals
					for range 40 {
						h.elapse(next)
						if next = h.settle(); lists > before {
							if refusals == had {
								t.Fatal("no question about item 7")
							}
							return
						}
					}
					t.Fatal("no reading")
				}
				copies := func() (out string) {
					var failed bool
					check(t, h.db.QueryRowContext(t.Context(), `SELECT r.status||'/'||r.misses,r.first_failed_at IS NOT NULL FROM keep_routes r WHERE r.item_id='2'`).Scan(&out, &failed))
					check(t, h.db.QueryRowContext(t.Context(), `SELECT first_failed_at IS NOT NULL FROM keep_routes WHERE item_id='1'`).Scan(&failed))
					return fmt.Sprint(out, " ", failed)
				}
				for reading := 1; reading <= 3; reading++ {
					read()
					if got := copies(); got != "present/0 false" {
						t.Errorf("refused reading %d: %s", reading, got)
					}
				}
				refuses = false
				read()
				if got := copies(); got != "present/1 true" {
					t.Errorf("first whole reading: %s", got)
				}
				read()
				if got := copies(); got != "gone/2 true" {
					t.Errorf("second whole reading: %s", got)
				}
			})
		}
	}
}

package admin

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	accountGone = "1111111111111111111111111111111111111111"
	accountHeld = "2222222222222222222222222222222222222222"
)

// fakeBox is a TorBox account. An add of a hash in hang waits until the
// request ends.
type fakeBox struct {
	mu     sync.Mutex
	owner  string
	hashes []string // the row of hashes[i] has id 10+i
	hang   string
	hung   chan struct{}
	gone   map[int]bool           // ids that were deleted
	onGone func(n int)            // at the nth delete, before its answer
	fails  func(path string) bool // the service answers this request with an error of its own
	added  func()                 // after an add that arrived
	now    func() time.Time       // of the server, when it is not the real one
	calls  []string
	adds   map[string]int
}

func (f *fakeBox) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	p := r.URL.Path
	f.calls = append(f.calls, r.Method+" "+p)
	row := func(i int) string {
		return fmt.Sprintf(`{"id":%d,"hash":"%s","name":"pack %d","size":43,"created_at":"2026-01-01T00:00:00Z","download_state":"cached","download_present":true,"download_finished":true,"files":[{"id":1,"name":"a.bin","size":43}]}`, 10+i, f.hashes[i], i)
	}
	body := `{"success":true,"data":[]}`
	if f.fails != nil && f.fails(p) {
		f.mu.Unlock()
		return &http.Response{Request: r, StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: http.NoBody}, nil
	}
	switch {
	case strings.HasSuffix(p, "/controltorrent"):
		var in struct {
			ID        int    `json:"torrent_id"`
			Operation string `json:"operation"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		body = `{"success":false,"error":"UNKNOWN_OPERATION"}`
		if in.Operation == "delete" {
			if f.gone == nil {
				f.gone = map[int]bool{}
			}
			f.gone[in.ID] = true
			if n, told := len(f.gone), f.onGone; told != nil {
				f.mu.Unlock()
				told(n)
				f.mu.Lock()
			}
			body = `{"success":true,"data":null}`
		}
	case strings.HasSuffix(p, "/me"):
		body = `{"success":true,"data":{"email":"` + f.owner + `","plan":1}}`
	case strings.HasSuffix(p, "/createtorrent"):
		sent, _ := io.ReadAll(r.Body)
		body = `{"success":false,"error":"MISSING_REQUIRED_OPTION"}`
		if _, h, ok := strings.Cut(strings.ReplaceAll(strings.ToLower(string(sent)), "%3a", ":"), "btih:"); ok {
			h = h[:40]
			f.adds[h]++
			if h == f.hang {
				f.mu.Unlock()
				close(f.hung)
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			f.hashes = append(f.hashes, h)
			if f.added != nil {
				f.added()
			}
			body = fmt.Sprintf(`{"success":true,"data":{"torrent_id":%d}}`, 9+len(f.hashes))
		}
	case strings.HasSuffix(p, "/mylist") && r.URL.Query().Get("id") != "":
		for i := range f.hashes {
			if r.URL.Query().Get("id") == fmt.Sprint(10+i) {
				if f.gone[10+i] {
					f.mu.Unlock()
					return &http.Response{Request: r, StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"success":false,"error":"ITEM_NOT_FOUND","detail":"Torrent not found."}`))}, nil
				}
				body = `{"success":true,"data":` + row(i) + `}`
			}
		}
	case strings.HasSuffix(p, "/mylist"):
		var rows []string
		for i := range f.hashes {
			if !f.gone[10+i] {
				rows = append(rows, row(i))
			}
		}
		body = `{"success":true,"data":[` + strings.Join(rows, ",") + `]}`
	}
	f.mu.Unlock()
	return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// accountServer is one start of a server on a data directory and a
// database. The tests talk to it as curl would.
type accountServer struct {
	t      *testing.T
	url    string
	care   *DebridAccounts
	svc    *debrid.Service
	log    *auditlog.Store
	grants *identity.Grants
	db     *sql.DB
	cfg    *config.Store
	server context.Context // done once the server stops
	end    func()          // ends the server's work, then the server
}

func startAccountServer(t *testing.T, db *sql.DB, dir string, box *fakeBox) *accountServer {
	t.Helper()
	provider := config.DebridProvider{ID: "box", Name: "Home box", Kind: config.DebridTorBox, APIKey: "key", BaseURL: "https://provider.invalid", Enabled: true}
	svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{provider}},
		debrid.Options{DB: db, InstallID: "test", Now: box.now, Logger: slog.New(slog.DiscardHandler), NewProvider: func(c config.DebridProvider, o debrid.ProviderOptions) (debrid.Provider, error) {
			o.HTTPClient, o.ReadyPolls, o.PollInterval = &http.Client{Transport: box}, 1, time.Millisecond
			return debrid.NewProvider(c, o)
		}})
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete, c.Debrid.Providers = true, []config.DebridProvider{provider}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg.Subscribe(func(c config.Config) { svc.UpdateConfig(c.Debrid) })
	users, err := auth.New(t.Context(), db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(db, users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	log := auditlog.NewStore(db)
	server, stop := context.WithCancel(context.Background())
	var work sync.WaitGroup
	care := NewDebridAccounts(dir, svc, func(run func(context.Context)) bool {
		work.Go(func() { run(server) })
		return true
	}, log, slog.New(slog.DiscardHandler))
	if box.now != nil {
		care.backups.now = box.now
	}
	h := NewHandler(Deps{Config: cfg, DebridAccounts: care, AuditLog: log, IdentityGrants: grants, Admins: admins.NewStore(db), ActiveViewer: users.ActiveUser,
		Logger: slog.New(slog.DiscardHandler),
		ResolveOwnerToken: func(_ context.Context, token string) (*core.User, error) {
			return &core.User{ID: 44, IsOwner: token == "owner"}, nil
		}})
	front := httptest.NewServer(h)
	s := &accountServer{t: t, url: front.URL + "/ether/api", care: care, svc: svc, log: log, grants: grants, db: db, cfg: cfg, server: server}
	s.end = sync.OnceFunc(func() {
		stop()
		work.Wait()
		front.Close()
		svc.Close()
		log.Close()
		users.Close()
	})
	t.Cleanup(s.end)
	return s
}

func (s *accountServer) send(token, method, path, body string) (int, http.Header, []byte) {
	s.t.Helper()
	r, err := http.NewRequest(method, s.url+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Ether-Request", "1")
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return res.StatusCode, res.Header, data
}

type accountAnswer struct {
	ID, Token, State, Message string
	Complete                  bool
	Items, Chosen, Sent       int
	Remaining                 int
	Outcomes                  map[string]int
	Accounts                  []struct {
		ID, Name, Service   string
		NoBackup, NoRestore *struct{ Code, Message string }
	}
	Backups   []struct{ ID, Reason string }
	Rows      []accountRowView
	Next      *int
	NoRestore *struct{ Code string }
	// Only the restore's rows whose change is not in the audit log.
	NotRecorded *accountRowView
	Error       *struct{ Code, Message string }
	ExpiresAt   time.Time
}

func (s *accountServer) call(method, path, body string, want int) accountAnswer {
	s.t.Helper()
	status, _, data := s.send("owner", method, path, body)
	var out accountAnswer
	if err := json.Unmarshal(data, &out); err != nil || status != want {
		s.t.Fatalf("%s %s: %d %s, want %d (%v)", method, path, status, data, want, err)
	}
	return out
}

func (s *accountServer) refused(method, path, body, code string, want int) {
	s.t.Helper()
	if got := s.call(method, path, body, want); got.Error == nil || got.Error.Code != code || got.Error.Message == "" {
		s.t.Fatalf("%s %s: %+v, want %s", method, path, got.Error, code)
	}
}

func (s *accountServer) until(states ...string) accountAnswer {
	s.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if got := s.call("GET", "/debrid/restore", "", 200); slices.Contains(states, got.State) {
			return got
		} else if time.Now().After(deadline) {
			s.t.Fatalf("restore stays %+v", got)
		}
	}
}

// told lists what the audit log says of single torrents, oldest first.
func (s *accountServer) told() (out []string) {
	s.t.Helper()
	page, err := s.log.List(s.t.Context(), auditlog.Query{Categories: []string{"provider"}, Owner: true})
	if err != nil {
		s.t.Fatal(err)
	}
	for _, e := range slices.Backward(page.Entries) {
		var d struct{ Hash, Account, Outcome string }
		if json.Unmarshal(e.Details, &d) != nil || e.ActorID != 44 || d.Account != "Home box" {
			s.t.Fatalf("entry %+v", e)
		}
		out = append(out, d.Hash[:1]+" "+d.Outcome+": "+e.Target)
	}
	return out
}

func (f *fakeBox) noDelete(t *testing.T) {
	t.Helper()
	for _, c := range f.calls {
		if strings.HasPrefix(c, "DELETE") || strings.Contains(c, "control") {
			t.Errorf("sent %s", c)
		}
	}
}

func accountImport(hashes ...string) string {
	rows := make([]string, len(hashes))
	for i, h := range hashes {
		rows[i] = fmt.Sprintf(`{"filename":"name %d","hash":"%s"}`, i, h)
	}
	return "[" + strings.Join(rows, ",") + "]"
}

// The calls a page makes, in their order.
func TestAccountAPI(t *testing.T) {
	box := &fakeBox{owner: "me", hashes: []string{backupHash}, adds: map[string]int{}}
	s := startAccountServer(t, store.OpenTest(t), t.TempDir(), box)
	got := s.call("GET", "/debrid/accounts", "", 200)
	if a := got.Accounts; len(a) != 1 || a[0].ID != "box" || a[0].Name != "Home box" || a[0].NoBackup != nil || a[0].NoRestore == nil || a[0].NoRestore.Code != "adds_off" || a[0].NoRestore.Message == "" {
		t.Fatalf("accounts %+v", a)
	}
	// Back up and read the result.
	made := s.call("POST", "/debrid/backups", `{"account":"box"}`, 201)
	if !made.Complete || made.Items != 1 {
		t.Fatalf("backup %+v", made)
	}
	if list := s.call("GET", "/debrid/backups", "", 200).Backups; len(list) != 1 || list[0].ID != made.ID || list[0].Reason != "manual" {
		t.Fatalf("backups %+v", list)
	}
	status, header, file := s.send("owner", "GET", "/debrid/backups/"+made.ID, "")
	if status != 200 || !strings.Contains(string(file), `"filename":"pack 0","hash":"`+backupHash+`"`) || !strings.Contains(header.Get("Content-Disposition"), made.ID) {
		t.Fatalf("download %d %v %s", status, header, file)
	}
	s.refused("POST", "/debrid/backups", `{"account":"other"}`, "account_not_found", 404)
	s.refused("POST", "/debrid/backups", `{}`, "invalid_request", 400)
	for _, rows := range []string{`null`, `[null]`, `[1,null]`, `[1.5]`, `["1"]`, `{}`} {
		s.refused("POST", "/debrid/restore", `{"token":"x","rows":`+rows+`}`, "invalid_request", 400)
	}
	s.refused("GET", "/debrid/backups/..%2Fether.db", "", "not_found", 404)
	s.refused("POST", "/debrid/backups/import", `{"not":"a list"}`, "invalid_backup", 400)
	if len(box.adds) != 0 {
		t.Fatal("a backup added something")
	}

	// Plan. While adds are off it says so and cannot be applied.
	from := s.call("POST", "/debrid/backups/import", accountImport(backupHash, accountGone, accountHeld), 201)
	if from.Items != 3 || from.Complete {
		t.Fatalf("import %+v", from)
	}
	planPath := "/debrid/backups/" + from.ID + "/plan"
	plan := s.call("POST", planPath, `{"account":"box"}`, 200)
	if plan.Token != "" || plan.NoRestore == nil || plan.NoRestore.Code != "adds_off" || len(plan.Rows) != 3 {
		t.Fatalf("plan with adds off %+v", plan)
	}
	if err := s.svc.SetKeepAdds(true, config.DebridTorBox); err != nil {
		t.Fatal(err)
	}
	plan = s.call("POST", planPath, `{"account":"box"}`, 200)
	if plan.Token == "" || plan.NoRestore != nil || plan.Rows[0].Action != "present" || plan.Rows[0].CanChoose || plan.Rows[1].Action != "add" || !plan.Rows[1].CanChoose {
		t.Fatalf("plan %+v", plan)
	}
	if status, _, data := s.send("owner", "GET", "/debrid/restore", ""); status != 200 || strings.Contains(string(data), "sent") || strings.Contains(string(data), "remaining") {
		t.Fatalf("before any restore %d %s", status, data)
	}
	if got := s.call("GET", "/debrid/restore", "", 200); got.State != "none" || got.Message == "" {
		t.Fatalf("before any restore %+v", got)
	}
	start := func(rows string) string { return `{"token":"` + plan.Token + `","rows":` + rows + `}` }
	// A refusal leaves the token good.
	for _, rows := range []string{`[]`, `[0]`, `[1,1]`, `[3]`, `[-1]`} {
		s.refused("POST", "/debrid/restore", start(rows), "invalid_choice", 400)
	}
	if err := s.svc.SetKeepAdds(false, config.DebridTorBox); err != nil {
		t.Fatal(err)
	}
	s.refused("POST", "/debrid/restore", start(`[1]`), "adds_off", 409)
	if err := s.svc.SetKeepAdds(true, config.DebridTorBox); err != nil {
		t.Fatal(err)
	}
	if len(box.adds) != 0 {
		t.Fatal("added before it was asked to")
	}
	if got := s.call("POST", "/debrid/restore", start(`[1,2]`), 202); got.State != "running" || got.Chosen != 2 || got.Remaining != 2 {
		t.Fatalf("started %+v", got)
	}
	done := s.until("finished", "failed")
	if done.State != "finished" || done.Sent != 2 || done.Remaining != 0 || done.Outcomes["added"] != 2 || done.Token != "" {
		t.Fatalf("restore %+v", done)
	}
	page := s.call("GET", "/debrid/restore/rows?limit=1", "", 200)
	if len(page.Rows) != 1 || page.Rows[0].Index != 1 || page.Rows[0].Outcome != "added" || page.Next == nil {
		t.Fatalf("first page %+v", page)
	}
	if page = s.call("GET", fmt.Sprintf("/debrid/restore/rows?after=%d", *page.Next), "", 200); len(page.Rows) != 1 || page.Rows[0].Index != 2 || page.Next != nil {
		t.Fatalf("last page %+v", page)
	}
	s.refused("GET", "/debrid/restore/rows?limit=0", "", "invalid_request", 400)
	s.refused("POST", "/debrid/restore", start(`[1]`), "plan_expired", 410)
	if got := s.told(); !slices.Equal(got, []string{"1 added: name 1", "2 added: name 2"}) {
		t.Errorf("audit log %q", got)
	}
	if box.adds[accountGone] != 1 || box.adds[accountHeld] != 1 {
		t.Errorf("adds %v", box.adds)
	}
	box.noDelete(t)
}

// The account's key opens another account by the time the owner has chosen;
// a plan runs out.
func TestAccountAPIChangedAndExpired(t *testing.T) {
	box := &fakeBox{owner: "me", hashes: []string{backupHash}, adds: map[string]int{}}
	s := startAccountServer(t, store.OpenTest(t), t.TempDir(), box)
	if err := s.svc.SetKeepAdds(true, config.DebridTorBox); err != nil {
		t.Fatal(err)
	}
	from := s.call("POST", "/debrid/backups/import", accountImport(accountGone), 201)
	plan := func() string {
		return s.call("POST", "/debrid/backups/"+from.ID+"/plan", `{"account":"box"}`, 200).Token
	}
	token := plan()
	box.mu.Lock()
	box.owner = "somebody else"
	box.mu.Unlock()
	s.call("POST", "/debrid/restore", `{"token":"`+token+`","rows":[0]}`, 202)
	if got := s.until("finished", "failed"); got.State != "failed" || got.Error == nil || got.Error.Code != "account_changed" || got.Token != "" || got.Sent != 0 {
		t.Fatalf("on another account %+v", got)
	}
	token = plan() // its row 0 can be chosen, and null is not 0
	for _, rows := range []string{`null`, `[null]`, `[0,null]`, `[0.5]`} {
		s.refused("POST", "/debrid/restore", `{"token":"`+token+`","rows":`+rows+`}`, "invalid_request", 400)
	}
	real := s.care.backups.now
	s.care.backups.now = func() time.Time { return real().Add(providerImportTTL) }
	s.refused("POST", "/debrid/restore", `{"token":"`+token+`","rows":[0]}`, "plan_expired", 410)
	if len(box.adds) != 0 {
		t.Errorf("adds %v", box.adds)
	}
}

// Two rows chosen out of many: those two hashes are sent and nothing else
// is asked of the account but to be read.
func TestAccountAPITwoOfMany(t *testing.T) {
	box := &fakeBox{owner: "me", hashes: []string{backupHash}, adds: map[string]int{}}
	s := startAccountServer(t, store.OpenTest(t), t.TempDir(), box)
	if err := s.svc.SetKeepAdds(true, config.DebridTorBox); err != nil {
		t.Fatal(err)
	}
	hashes := []string{backupHash}
	for i := range 20 {
		hashes = append(hashes, fmt.Sprintf("%040x", 5000+i))
	}
	from := s.call("POST", "/debrid/backups/import", accountImport(hashes...), 201)
	plan := s.call("POST", "/debrid/backups/"+from.ID+"/plan", `{"account":"box"}`, 200)
	if len(plan.Rows) != 21 || len(box.adds) != 0 {
		t.Fatalf("plan %+v, adds %v", plan, box.adds)
	}
	started := s.call("POST", "/debrid/restore", `{"token":"`+plan.Token+`","rows":[4,9]}`, 202)
	if started.Chosen != 2 || started.Remaining != 2 {
		t.Fatalf("started %+v", started)
	}
	if got := s.until("finished", "failed"); got.State != "finished" || got.Chosen != 2 || got.Sent != 2 || got.Outcomes["added"] != 2 || len(got.Outcomes) != 1 {
		t.Fatalf("restore %+v", got)
	}
	rows := s.call("GET", "/debrid/restore/rows", "", 200).Rows
	if len(rows) != 2 || rows[0].Index != 4 || rows[0].Hash != hashes[4] || rows[1].Index != 9 || rows[1].Hash != hashes[9] {
		t.Errorf("rows %+v", rows)
	}
	if len(box.adds) != 2 || box.adds[hashes[4]] != 1 || box.adds[hashes[9]] != 1 {
		t.Errorf("sent %v", box.adds)
	}
	for _, c := range box.calls {
		if !strings.HasPrefix(c, "GET ") && !strings.HasSuffix(c, "/createtorrent") && !strings.HasSuffix(c, "/checkcached") {
			t.Errorf("sent %s", c)
		}
	}
	if got := s.told(); len(got) != 2 {
		t.Errorf("audit log %q", got)
	}
}

// A restore that ended with rows left gives a token, which alone goes on
// with it.
func TestAccountAPIGoesOn(t *testing.T) {
	for _, stopped := range []bool{true, false} {
		t.Run(fmt.Sprintf("stopped=%t", stopped), func(t *testing.T) {
			at := time.Now().Add(-time.Hour).UTC()
			box := &fakeBox{owner: "me", hashes: []string{backupHash}, adds: map[string]int{}, hung: make(chan struct{}), now: func() time.Time { return at }}
			s := startAccountServer(t, store.OpenTest(t), t.TempDir(), box)
			adds := func(on bool) {
				if err := s.svc.SetKeepAdds(on, config.DebridTorBox); err != nil {
					t.Error(err)
				}
			}
			adds(true)
			want, code := "failed", "adds_off"
			if stopped {
				box.hang, want = accountHeld, "stopped"
			} else {
				box.added = func() { adds(false) }
			}
			from := s.call("POST", "/debrid/backups/import", accountImport(accountHeld, accountGone), 201)
			token := s.call("POST", "/debrid/backups/"+from.ID+"/plan", `{"account":"box"}`, 200).Token
			s.call("POST", "/debrid/restore", `{"token":"`+token+`","rows":[0,1]}`, 202)
			if stopped {
				select {
				case <-box.hung:
				case <-time.After(20 * time.Second):
					t.Fatal("the add never left")
				}
				s.call("POST", "/debrid/restore/stop", "", 200)
			}
			got := s.until("finished", "failed", "stopped")
			if got.State != want || got.Remaining != 1 || got.Chosen != 2 || got.Token == "" || got.Token == token || !got.ExpiresAt.Equal(at.Add(providerImportTTL)) {
				t.Fatalf("ended as %+v", got)
			}
			if !stopped && (got.Error == nil || got.Error.Code != code) {
				t.Fatalf("no reason: %+v", got.Error)
			}
			box.mu.Lock()
			box.added = nil
			box.mu.Unlock()
			adds(true)
			s.refused("POST", "/debrid/restore", `{"token":"`+got.Token+`","rows":[1]}`, "invalid_choice", 400)
			s.call("POST", "/debrid/restore", `{"token":"`+got.Token+`"}`, 202)
			if got = s.until("finished", "failed"); got.State != "finished" || got.Remaining != 0 || got.Chosen != 2 || got.Token != "" {
				t.Fatalf("gone on with: %+v", got)
			}
			if box.adds[accountHeld] != 1 || box.adds[accountGone] != 1 {
				t.Errorf("adds %v", box.adds)
			}
		})
	}
}

// The server ends while an add is on its way. The next start says so, knows
// what is back, and does not send the unanswered add again as long as no list is late
// enough to show it.
func TestAccountAPIRestart(t *testing.T) {
	db, dir := store.OpenTest(t), t.TempDir()
	at := time.Now().Add(-time.Hour) // stands still, so the add stays a recent one
	box := &fakeBox{owner: "me", hashes: []string{backupHash}, adds: map[string]int{}, hang: accountHeld, hung: make(chan struct{}), now: func() time.Time { return at }}
	s := startAccountServer(t, db, dir, box)
	if err := s.svc.SetKeepAdds(true, config.DebridTorBox); err != nil {
		t.Fatal(err)
	}
	from := s.call("POST", "/debrid/backups/import", accountImport(accountGone, accountHeld), 201)
	planPath := "/debrid/backups/" + from.ID + "/plan"
	token := s.call("POST", planPath, `{"account":"box"}`, 200).Token
	s.call("POST", "/debrid/restore", `{"token":"`+token+`","rows":[0,1]}`, 202)
	select {
	case <-box.hung:
	case <-time.After(20 * time.Second):
		t.Fatal("the second add never left")
	}
	s.refused("POST", planPath, `{"account":"box"}`, "restore_running", 409)
	s.refused("POST", "/debrid/restore", `{"token":"`+token+`"}`, "restore_running", 409)
	if got := s.until("running"); got.Sent != 1 || got.Outcomes["added"] != 1 || got.Outcomes["pending"] != 1 {
		t.Fatalf("in the middle %+v", got)
	}
	s.end()

	s = startAccountServer(t, db, dir, box)
	if err := s.svc.SetKeepAdds(true, config.DebridTorBox); err != nil {
		t.Fatal(err)
	}
	if got := s.call("GET", "/debrid/restore", "", 200); got.State != "interrupted" || got.Chosen != 2 || got.Message == "" || got.Token != "" {
		t.Fatalf("after the restart %+v", got)
	}
	if _, _, data := s.send("owner", "GET", "/debrid/restore", ""); strings.Contains(string(data), `"sent"`) || strings.Contains(string(data), `"remaining"`) {
		t.Fatalf("told what nobody knows any more: %s", data)
	}
	s.refused("POST", "/debrid/restore", `{"token":"`+token+`","rows":[1]}`, "plan_expired", 410)
	plan := s.call("POST", planPath, `{"account":"box"}`, 200)
	if plan.Rows[0].Action != "present" || plan.Rows[1].Action != "add" {
		t.Fatalf("plan after the restart %+v", plan.Rows)
	}
	s.call("POST", "/debrid/restore", `{"token":"`+plan.Token+`","rows":[1]}`, 202)
	// It waits for a list that is late enough to show the first add.
	if got := s.until("waiting", "finished", "failed"); got.State != "waiting" || got.Sent != 0 || got.Remaining != 1 || got.Outcomes["asked, not clear yet"] != 1 {
		t.Fatalf("second restore %+v", got)
	}
	s.call("POST", "/debrid/restore/stop", "", 200)
	if got := s.until("stopped", "finished", "failed"); got.State != "stopped" {
		t.Fatalf("second restore, stopped: %+v", got)
	}
	if box.adds[accountGone] != 1 || box.adds[accountHeld] != 1 {
		t.Errorf("adds %v", box.adds)
	}
	if got := s.told(); len(got) != 2 || got[0] != "1 added: name 0" || !strings.HasPrefix(got[1], "2 ") {
		t.Errorf("audit log %q", got)
	}
	box.noDelete(t)
	s.end()
	if got := startAccountServer(t, db, dir, box).call("GET", "/debrid/restore", "", 200); got.State != "none" {
		t.Errorf("a stopped restore left %+v", got)
	}
}

// Nobody but the signed-in owner reaches any of it.
func TestAccountAPIOwnerOnly(t *testing.T) {
	db, dir := store.OpenTest(t), t.TempDir()
	box := &fakeBox{owner: "me", adds: map[string]int{}}
	s := startAccountServer(t, db, dir, box)
	ctx := t.Context()
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer users.Close()
	local, err := identity.NewLocal(db)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	owner, err := local.CreateOwner(ctx, "owner", "owner test password")
	must(err)
	member, err := local.CreateViewer(ctx, "member", "member test password")
	must(err)
	viewer, err := local.CreateViewer(ctx, "viewer", "viewer test password")
	must(err)
	must(users.RefreshViewers(ctx))
	grants, err := identity.NewGrants(db, users, time.Hour, nil)
	must(err)
	roles := admins.NewStore(db)
	role, err := roles.SaveRole(ctx, admins.Role{Name: "all", FullAccess: true})
	must(err)
	must(roles.SetMember(ctx, member, role.ID))
	asMember, err := grants.Issue(ctx, member, nil, admins.Surface, core.Device{})
	must(err)
	asViewer, err := grants.Issue(ctx, viewer, nil, admins.Surface, core.Device{})
	must(err)
	full, _, err := grants.IssueOwnerAPI(ctx, owner, "full", identity.ScopeFull, time.Now().Add(time.Hour))
	must(err)
	read, _, err := grants.IssueOwnerAPI(ctx, owner, "read", identity.ScopeRead, time.Now().Add(time.Hour))
	must(err)
	s.end()
	s = startAccountServer(t, db, dir, box) // reads the new identities

	for _, route := range []string{"GET /debrid/accounts", "GET /debrid/backups", "POST /debrid/backups", "POST /debrid/backups/import", "GET /debrid/backups/x",
		"POST /debrid/backups/x/plan", "GET /debrid/restore", "GET /debrid/restore/rows", "POST /debrid/restore", "POST /debrid/restore/stop",
		"GET /debrid/cleanup/setting", "PUT /debrid/cleanup/setting", "POST /debrid/cleanup/preview", "GET /debrid/cleanup/preview/x/items", "POST /debrid/cleanup/preview/x/confirm",
		"POST /debrid/cleanup", "GET /debrid/cleanup", "GET /debrid/cleanup/rows", "POST /debrid/cleanup/stop"} {
		method, path, _ := strings.Cut(route, " ")
		for _, tc := range []struct {
			who, token string
			want       int
		}{{"nobody", "", 401}, {"a viewer", asViewer, 401}, {"an administrator with full access", asMember, 403}, {"a full owner API token", full, 403}, {"a reading owner API token", read, 403}} {
			body := ""
			switch method {
			case "POST":
				body = accountImport(accountGone)
			case "PUT":
				body = `{"enabled":true}`
			}
			if status, _, data := s.send(tc.token, method, path, body); status != tc.want {
				t.Errorf("%s as %s: %d %s, want %d", route, tc.who, status, data, tc.want)
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "account-backups")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("written: %v %v", entries, err)
	}
	// The owner's writes need the console's header and JSON.
	for _, head := range []map[string]string{{"Content-Type": "application/json"}, {"X-Ether-Request": "1", "Content-Type": "text/plain"}} {
		for _, path := range []string{"/debrid/backups", "/debrid/backups/import", "/debrid/backups/x/plan", "/debrid/restore", "/debrid/restore/stop"} {
			r, err := http.NewRequest("POST", s.url+path, strings.NewReader(accountImport(accountGone)))
			must(err)
			r.Header.Set("Authorization", "Bearer owner")
			for k, v := range head {
				r.Header.Set(k, v)
			}
			res, err := http.DefaultClient.Do(r)
			must(err)
			res.Body.Close()
			if res.StatusCode != http.StatusForbidden {
				t.Errorf("%s with %v: %d", path, head, res.StatusCode)
			}
		}
	}
	if len(box.calls) != 0 {
		t.Errorf("asked the provider: %v", box.calls)
	}

	// What a restore was about is in the audit log for the owner alone. An
	// administrator sees that something was put back, and cannot find it by its
	// hash. An API token reads no audit log.
	for _, token := range []string{full, read} {
		if status, _, data := s.send(token, "GET", "/audit-log", ""); status != http.StatusForbidden {
			t.Errorf("an owner API token reads the audit log: %d %s", status, data)
		}
	}
	must(s.log.Add(ctx, auditlog.Entry{Category: "provider", Action: auditlog.AccountRestoreAction, Label: "Put a torrent back on a debrid account", Actor: "owner",
		Target: "secret name", Details: []byte(`{"hash":"` + accountGone + `","account":"Home box","outcome":"added"}`)}))
	must(s.log.Add(ctx, auditlog.Entry{Category: "provider", Action: "other", Label: "Other", Target: "secret elsewhere"}))
	must(s.log.Add(ctx, auditlog.Entry{Category: "provider", Action: "other", Label: "Other", Target: "secret again"}))
	for _, tc := range []struct {
		who, token string
		sees       bool
	}{{"the owner", "owner", true}, {"an administrator", asMember, false}} {
		for q, want := range map[string]int{"": 3, "secret": 2, accountGone[:9]: 0, "torrent": 1} {
			if tc.sees {
				want = map[string]int{"": 3, "secret": 3, accountGone[:9]: 1, "torrent": 1}[q]
			}
			status, _, data := s.send(tc.token, "GET", "/audit-log?category=provider&q="+q, "")
			var page auditlog.Page
			if err := json.Unmarshal(data, &page); err != nil || status != 200 || len(page.Entries) != want {
				t.Errorf("%s looks for %q: %d %s", tc.who, q, status, data)
			}
			if !tc.sees && (strings.Contains(string(data), "secret name") || strings.Contains(string(data), accountGone)) {
				t.Errorf("%s reads %s", tc.who, data)
			}
			if q == "torrent" && !strings.Contains(string(data), `"account":"Home box"`) {
				t.Errorf("%s does not see the account: %s", tc.who, data)
			}
		}
		// The same search by pages of one has the same entries, once each.
		var got []string
		for cursor := ""; len(got) < 10; {
			_, _, data := s.send(tc.token, "GET", "/audit-log?category=provider&limit=1&q=secret&cursor="+url.QueryEscape(cursor), "")
			var page auditlog.Page
			must(json.Unmarshal(data, &page))
			for _, e := range page.Entries {
				got = append(got, e.Target)
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		want := []string{"secret again", "secret elsewhere"}
		if tc.sees {
			want = append(want, "secret name")
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s pages through %q, want %q", tc.who, got, want)
		}
	}
}

// stepRestore answers each request with the next of its steps, then "added".
type stepRestore struct {
	steps          *[]restoreAnswer
	sent, selected int
	asked          int
	choose         bool // an answer comes from a choice of files, not an add
}

func (f *stepRestore) Restore(string, string, bool) (debrid.RestoreOutcome, error, error) {
	if len(*f.steps) == 0 {
		f.sent++
		return debrid.RestoreAdded, nil, nil
	}
	a := (*f.steps)[0]
	if len(a.outcome) > 100 {
		f.sent++
	}
	if a.outcome == debrid.RestoreAsked {
		f.asked++
	}
	*f.steps = (*f.steps)[1:]
	if f.choose {
		f.selected++
	}
	return a.outcome, a.reason, a.stop
}
func (f *stepRestore) Sent() int                       { return f.sent }
func (f *stepRestore) Asked() int                      { return f.asked }
func (f *stepRestore) Selected() int                   { return f.selected }
func (f *stepRestore) Listing() *debrid.RestoreListing { return nil }
func (f *stepRestore) Close()                          {}

type accountAllows struct {
	agreement bool
	ready     error
}

func (accountAllows) Accounts() []debrid.AccountRef {
	return []debrid.AccountRef{{ID: "account", Name: "Home", Kind: config.DebridTorBox}}
}
func (accountAllows) CanList(string) error                { return nil }
func (a accountAllows) RestoreReady(string) error         { return a.ready }
func (a accountAllows) RestoreNeedsAgreement(string) bool { return a.agreement }

// auditSink is an audit log that can fail.
type auditSink struct {
	mu      sync.Mutex
	entries []auditlog.Entry
	fails   func(n int) bool // the nth write, from 0
	n       int
}

func (a *auditSink) Add(_ context.Context, e auditlog.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n++
	if a.fails != nil && a.fails(a.n-1) {
		return context.DeadlineExceeded
	}
	a.entries = append(a.entries, e)
	return nil
}
func (*auditSink) Record(auditlog.Entry) {}

// runRig is a coordinator whose work the test starts itself.
type runRig struct {
	*DebridAccounts
	t       *testing.T
	ctx     context.Context
	now     *time.Time
	clock   sync.Mutex
	backup  string
	audit   *auditSink
	steps   []restoreAnswer
	choose  bool
	begun   int
	onBegin func(n int) // may panic
	work    chan func() // what start was given
}

func newRunRig(t *testing.T, hashes ...string) *runRig {
	t.Helper()
	b, ctx, _, now, _, id := restoreFixture(t, hashes...)
	r := &runRig{t: t, ctx: ctx, now: now, backup: id, audit: &auditSink{}, work: make(chan func(), 1)}
	b.now = func() time.Time { r.clock.Lock(); defer r.clock.Unlock(); return *now }
	b.begin = func(context.Context, debrid.RestoreStart) (accountRestorer, error) {
		if r.begun++; r.onBegin != nil {
			r.onBegin(r.begun)
		}
		return &stepRestore{steps: &r.steps, choose: r.choose}, nil
	}
	r.DebridAccounts = &DebridAccounts{backups: b, accounts: accountAllows{}, audit: r.audit, log: slog.New(slog.DiscardHandler),
		pause: func(ctx context.Context, wait time.Duration) error { r.advance(wait); return ctx.Err() },
		start: func(run func(context.Context)) bool {
			r.work <- func() {
				defer func() { _ = recover() }() // as the server's workers do
				run(context.Background())
			}
			return true
		}}
	return r
}

func (r *runRig) advance(d time.Duration) {
	r.clock.Lock()
	defer r.clock.Unlock()
	*r.now = r.now.Add(d)
}

func (r *runRig) plan() string {
	r.t.Helper()
	plan, _, noRestore, err := r.Plan(r.ctx, r.backup, "account")
	if err != nil || noRestore != nil || plan.Token == "" {
		r.t.Fatal(plan, noRestore, err)
	}
	return plan.Token
}

func (r *runRig) accept(token string, rows ...int) {
	r.t.Helper()
	if got, err := r.Start(r.ctx, token, AccountRestoreChoice{Rows: rows}); err != nil || got.state != jobRunning || got.token != "" {
		r.t.Fatal(got, err)
	}
}

func (r *runRig) refuse(token string, want error, rows ...int) {
	r.t.Helper()
	if _, err := r.Start(r.ctx, token, AccountRestoreChoice{Rows: rows}); !errors.Is(err, want) {
		r.t.Fatalf("%v, want %v", err, want)
	}
}

var (
	accountWait = restoreAnswer{debrid.RestoreSkipped, core.ErrWaitingForSlot, core.ErrWaitingForSlot}
	accountOff  = restoreAnswer{debrid.RestoreSkipped, debrid.ErrKeepAddsOff, debrid.ErrKeepAddsOff}
	accountSaid = errors.New("the service said something of " + accountGone)
)

// A restore goes on through its waits, ends on what lasts, and can be gone
// on with. The clock is the waits.
func TestAccountRestoreRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []restoreAnswer
		stop  int // at this wait, 0: never
		state jobState
		err   error
		waits int
		left  int
	}{
		{"at once", nil, 0, jobFinished, nil, 0, 0},
		{"after waits", []restoreAnswer{accountWait, accountWait}, 0, jobFinished, nil, 2, 0},
		{"adds switched off", []restoreAnswer{accountWait, accountOff}, 0, jobFailed, debrid.ErrKeepAddsOff, 1, 2},
		{"an error with the service's words", []restoreAnswer{accountWait, {debrid.RestoreSkipped, accountSaid, accountSaid}}, 0, jobFailed, accountSaid, 1, 2},
		{"nothing ever changes", slices.Repeat([]restoreAnswer{accountWait}, 1000), 0, jobFailed, errJobIdle, jobIdleRuns, 2},
		{"stopped while it waits", slices.Repeat([]restoreAnswer{accountWait}, 1000), 3, jobStopped, nil, 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunRig(t, accountGone, accountHeld)
			r.steps = tc.steps
			var log bytes.Buffer // others read it
			r.log = slog.New(slog.NewTextHandler(&log, nil))
			waits, pause := 0, r.pause
			r.pause = func(ctx context.Context, wait time.Duration) error {
				waits++
				if wait < debrid.RestoreRetry || wait > debrid.RestoreRetry+jobIdleWait {
					t.Errorf("waits %v", wait)
				}
				if got := r.Status(); got.state != jobWaiting || got.token != "" || !got.goesOn.Equal(r.backups.now().Add(wait)) {
					t.Errorf("while it waits: %+v", got)
				}
				if waits == tc.stop {
					r.Stop()
				}
				return pause(ctx, wait)
			}
			r.accept(r.plan(), 0, 1)
			(<-r.work)()
			if said := log.String(); strings.Contains(said, "ended early") != (tc.state == jobFailed) || strings.Contains(said, "provider=account ") || strings.Contains(said, accountGone) || tc.state == jobFailed && !strings.Contains(said, "code="+problemOf(tc.err).Code) {
				t.Errorf("the log: %s", said)
			}
			got := r.Status()
			if got.state != tc.state || !errors.Is(got.err, tc.err) || waits != tc.waits || got.remaining != tc.left || (got.token != "") != (tc.left > 0) {
				t.Fatalf("%+v after %d waits", got, waits)
			}
			if _, err := os.Stat(r.markPath(jobRestore)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the note of the restore is left: %v", err)
			}
			if tc.left == 0 {
				return
			}
			r.steps, tc.stop = nil, 0
			r.accept(got.token)
			(<-r.work)()
			if got := r.Status(); got.state != jobFinished || got.sent != 2 || got.remaining != 0 || got.chosen != 2 || !maps.Equal(got.outcomes, map[string]int{"added": 2}) {
				t.Errorf("gone on with: %+v", got)
			}
		})
	}
}

// A token is spent when it is accepted, whatever happens before the work
// begins.
func TestAccountRestoreAccepted(t *testing.T) {
	t.Run("stopped before the first add", func(t *testing.T) {
		r := newRunRig(t, accountGone, accountHeld)
		token := r.plan()
		r.accept(token, 0, 1)
		r.refuse(token, errRestoreRunning, 0, 1)
		if got := r.Stop(); got.state != jobStopping {
			t.Fatal(got)
		}
		r.refuse(token, errRestoreRunning, 0, 1)
		(<-r.work)()
		got := r.Status()
		if got.state != jobStopped || got.remaining != 2 || got.token == "" || got.token == token || r.begun != 0 {
			t.Fatalf("%+v, began %d", got, r.begun)
		}
		r.refuse(token, errRestorePlan, 0, 1)
		r.accept(got.token)
		(<-r.work)()
		if got := r.Status(); got.state != jobFinished || got.sent != 2 {
			t.Fatal(got)
		}
	})
	t.Run("the work begins late", func(t *testing.T) {
		r := newRunRig(t, accountGone)
		r.accept(r.plan(), 0)
		r.advance(time.Hour)
		(<-r.work)()
		if got := r.Status(); got.state != jobFinished || got.sent != 1 {
			t.Fatal(got)
		}
	})
	t.Run("two at once", func(t *testing.T) {
		r := newRunRig(t, accountGone)
		token := r.plan()
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := r.Start(r.ctx, token, AccountRestoreChoice{Rows: []int{0}})
				errs <- err
			}()
		}
		a, b := <-errs, <-errs
		if (a == nil) == (b == nil) || !errors.Is(cmp.Or(a, b), errRestoreRunning) {
			t.Fatal(a, b)
		}
		(<-r.work)()
	})
	t.Run("refused", func(t *testing.T) {
		r := newRunRig(t, accountGone)
		token := r.plan()
		start, dir := r.start, r.backups.dir
		if err := os.WriteFile(r.markPath(jobRestore), []byte("older"), 0o600); err != nil {
			t.Fatal(err)
		}
		older := func(what string) {
			t.Helper()
			if data, err := os.ReadFile(r.markPath(jobRestore)); err != nil || string(data) != "older" {
				t.Fatalf("%s: the older note is %q, %v", what, data, err)
			}
		}
		r.start = func(func(context.Context)) bool { return false }
		r.refuse(token, errServerStopping, 0)
		older("the server stops")
		r.start, r.backups.dir = start, ""
		r.refuse(token, errJobUnmarked, 0)
		(<-r.work)()
		r.backups.dir = dir
		older("no directory")
		write := r.backups.write
		r.backups.write = func(path string, _ []byte) error {
			if path != r.markPath(jobRestore) {
				t.Errorf("writes %s", path)
			}
			return syscall.ENOSPC
		}
		r.refuse(token, errJobUnmarked, 0)
		(<-r.work)()
		older("no room")
		r.backups.write = func(string, []byte) error { panic("broken") }
		func() {
			defer func() {
				if recover() == nil {
					t.Error("did not panic")
				}
			}()
			_, _ = r.Start(r.ctx, token, AccountRestoreChoice{Rows: []int{0}})
		}()
		(<-r.work)() // it has its answer
		older("a panic")
		r.backups.write = write
		if r.begun != 0 || r.Status().state != jobInterrupted {
			t.Fatal(r.begun, r.Status())
		}
		r.accept(token, 0)
		(<-r.work)()
	})
}

// A plan that was being read when a restore was accepted is not offered, and
// takes nothing from the restore. One read after its end replaces what it
// left.
func TestAccountPlanBesideRestore(t *testing.T) {
	r := newRunRig(t, accountGone, accountHeld)
	token := r.plan()
	read := r.backups.read
	reading, release := make(chan struct{}), make(chan struct{})
	r.backups.read = func(ctx context.Context, id string) debrid.Observation {
		reading <- struct{}{}
		<-release
		return read(ctx, id)
	}
	planned := make(chan error, 1)
	overlap := func() {
		go func() {
			_, _, _, err := r.Plan(r.ctx, r.backup, "account")
			planned <- err
		}()
		<-reading
	}
	overlap()
	r.accept(token, 0, 1)
	release <- struct{}{}
	if err := <-planned; !errors.Is(err, errRestoreRunning) {
		t.Fatalf("published beside a restore: %v", err)
	}
	if _, _, _, err := r.Plan(r.ctx, r.backup, "account"); !errors.Is(err, errRestoreRunning) {
		t.Fatal(err)
	}
	r.steps = []restoreAnswer{accountWait, accountOff}
	(<-r.work)()
	left := r.Status()
	if left.state != jobFailed || left.remaining != 2 || left.token == "" {
		t.Fatalf("%+v", left)
	}
	overlap() // from before a restore until after its end
	r.steps = []restoreAnswer{accountOff}
	r.accept(left.token)
	(<-r.work)()
	release <- struct{}{}
	if err := <-planned; !errors.Is(err, errRestorePlan) {
		t.Fatalf("an old reading replaced what a restore left: %v", err)
	}
	if left = r.Status(); left.token == "" {
		t.Fatalf("%+v", left)
	}
	overlap()
	release <- struct{}{}
	if err := <-planned; err != nil {
		t.Fatal(err)
	}
	if got := r.Status(); got.token != "" || !got.expires.IsZero() {
		t.Errorf("a replaced token is still offered: %+v", got)
	}
	r.refuse(left.token, errRestorePlan)
}

// A new preview ends the older confirmation, also when it has none itself. Of
// two that overlap the one that started later stays.
func TestAccountPlanReplaces(t *testing.T) {
	r := newRunRig(t, accountGone)
	old := r.plan()
	r.accounts = accountAllows{ready: debrid.ErrKeepAddsOff}
	if plan, _, noRestore, err := r.Plan(r.ctx, r.backup, "account"); err != nil || plan.Token != "" || len(plan.Rows) != 1 || !errors.Is(noRestore, debrid.ErrKeepAddsOff) {
		t.Fatal(plan, noRestore, err)
	}
	r.accounts = accountAllows{}
	r.refuse(old, errRestorePlan, 0)

	read := r.backups.read
	reading, release := make(chan struct{}), make(chan struct{})
	for _, ready := range []error{nil, debrid.ErrKeepAddsOff} {
		r.backups.read = func(ctx context.Context, id string) debrid.Observation {
			reading <- struct{}{}
			<-release
			return read(ctx, id)
		}
		first := make(chan error, 1)
		go func() {
			_, _, _, err := r.Plan(r.ctx, r.backup, "account")
			first <- err
		}()
		<-reading
		r.backups.read = read
		r.accounts = accountAllows{ready: ready}
		later, _, _, err := r.Plan(r.ctx, r.backup, "account")
		if err != nil || (later.Token != "") != (ready == nil) {
			t.Fatal(later, err)
		}
		r.accounts = accountAllows{}
		release <- struct{}{}
		if err := <-first; !errors.Is(err, errRestorePlan) || len(r.backups.plans) != len(later.Token)/max(len(later.Token), 1) {
			t.Fatalf("the earlier preview: %v, %d plans", err, len(r.backups.plans))
		}
		if ready == nil {
			r.accept(later.Token, 0)
			(<-r.work)()
		}
	}
}

// Slow file work holds up nobody else: the state, the rows and Stop answer
// while a backup or the note of a restore is being written.
func TestAccountRestoreSlowFiles(t *testing.T) {
	// slow makes the next write wait, and says when it is there.
	slow := func(r *runRig) (writing, release chan struct{}) {
		writing, release = make(chan struct{}), make(chan struct{})
		write := r.backups.write
		var once sync.Once
		r.backups.write = func(path string, data []byte) error {
			once.Do(func() { close(writing); <-release })
			return write(path, data)
		}
		return writing, release
	}
	// answers fails the test when do has to wait for the files.
	answers := func(t *testing.T, what string, do func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { defer close(done); do() }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s waits for the files", what)
		}
	}
	type started struct {
		jobStatus
		err error
	}
	begin := func(r *runRig, token string) chan started {
		out := make(chan started, 1)
		go func() {
			got, err := r.Start(r.ctx, token, AccountRestoreChoice{Rows: []int{0, 1}})
			out <- started{got, err}
		}()
		return out
	}

	t.Run("a backup", func(t *testing.T) {
		r := newRunRig(t, accountGone, accountHeld)
		r.accept(r.plan(), 0, 1)
		writing, release := slow(r)
		stored := make(chan error, 1)
		go func() {
			_, _, err := r.backups.Import(r.ctx, []byte(accountImport(accountGone)))
			stored <- err
		}()
		<-writing
		answers(t, "the restore", func() {
			if got := r.Status(); got.state != jobRunning {
				t.Errorf("%+v", got)
			}
			if got := r.Stop(); got.state != jobStopping {
				t.Errorf("%+v", got)
			}
			(<-r.work)()
			rows, _ := r.Rows(-1, 10)
			if got := r.Status(); got.state != jobStopped || got.token == "" || len(rows) != 2 {
				t.Errorf("%+v, %d rows", got, len(rows))
			}
		})
		close(release)
		if err := <-stored; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the note, stopped meanwhile", func(t *testing.T) {
		r := newRunRig(t, accountGone, accountHeld)
		token := r.plan()
		writing, release := slow(r)
		done := begin(r, token)
		<-writing
		answers(t, "the state", func() {
			if got := r.Status(); got.state != jobRunning || got.chosen != 2 {
				t.Errorf("%+v", got)
			}
			r.refuse(token, errRestoreRunning, 0, 1)
			if got := r.Stop(); got.state != jobStopping {
				t.Errorf("%+v", got)
			}
		})
		close(release)
		if got := <-done; got.err != nil || got.state != jobStopping {
			t.Fatalf("%+v", got)
		}
		(<-r.work)()
		if got := r.Status(); got.state != jobStopped || got.remaining != 2 || got.token == "" || got.token == token || r.begun != 0 {
			t.Fatalf("%+v, began %d", got, r.begun)
		}
		if _, err := os.Stat(r.markPath(jobRestore)); !errors.Is(err, os.ErrNotExist) {
			t.Error("the note is left", err)
		}
	})
	t.Run("the note, the server stops meanwhile", func(t *testing.T) {
		r := newRunRig(t, accountGone, accountHeld)
		token := r.plan()
		server, stop := context.WithCancel(context.Background())
		worker := make(chan struct{})
		r.start = func(run func(context.Context)) bool {
			go func() { defer close(worker); run(server) }()
			return true
		}
		writing, release := slow(r)
		done := begin(r, token)
		<-writing
		stop()
		answers(t, "the end of the server", func() { <-worker })
		close(release)
		if got := <-done; !errors.Is(got.err, errServerStopping) {
			t.Fatalf("%+v", got)
		}
		if got := r.Status(); got.state != jobNone || r.begun != 0 {
			t.Fatalf("%+v, began %d", got, r.begun)
		}
		if _, good := r.backups.expires(token); !good {
			t.Error("the token is spent")
		}
	})
}

// A panic ends the restore with a reason and no token: the one it began with
// is spent. Also when it was asked to stop.
func TestAccountRestoreRunPanics(t *testing.T) {
	for _, stopping := range []bool{false, true} {
		r := newRunRig(t, accountGone)
		r.steps = []restoreAnswer{accountWait}
		r.onBegin = func(n int) {
			if n == 2 {
				if stopping {
					r.Stop()
				}
				panic("broken")
			}
		}
		token := r.plan()
		r.accept(token, 0)
		(<-r.work)()
		if got := r.Status(); r.begun != 2 || got.state != jobFailed || !errors.Is(got.err, errRestoreCrashed) || got.remaining != 1 || got.token != "" {
			t.Errorf("stopping %t, %d runs: %+v", stopping, r.begun, got)
		}
		r.refuse(token, errRestorePlan)
		r.onBegin = nil
		r.accept(r.plan(), 0)
		(<-r.work)()
	}
}

// Without the agreement nothing starts, and the token stays good for it.
// Going on keeps the agreement.
func TestAccountRestoreRunAgreement(t *testing.T) {
	r := newRunRig(t, accountGone)
	r.accounts = accountAllows{agreement: true}
	token := r.plan()
	r.refuse(token, debrid.ErrRestoreDownloads, 0)
	if got, err := r.Start(r.ctx, token, AccountRestoreChoice{Rows: []int{0}, MayDownload: true}); err != nil || !got.mayDownload {
		t.Fatal(got, err)
	}
	r.steps = []restoreAnswer{accountOff}
	(<-r.work)()
	if got, err := r.Start(r.ctx, r.Status().token, AccountRestoreChoice{}); err != nil || !got.mayDownload {
		t.Fatal(got, err)
	}
	(<-r.work)()
	r.refuse(r.plan(), debrid.ErrRestoreDownloads, 0)
}

// Each change of the account has its entry before the next request, or the
// restore ends and says which one is missing.
func TestAccountRestoreRecords(t *testing.T) {
	labels := func(r *runRig) (out []string) {
		for _, e := range r.audit.entries {
			var d map[string]string
			if err := json.Unmarshal(e.Details, &d); err != nil || d["account"] != "Home" || d["accountId"] != "account" || d["hash"] == "" {
				t.Errorf("entry %+v", e)
			}
			out = append(out, e.Label+": "+d["outcome"])
		}
		return out
	}
	t.Run("a choice of files", func(t *testing.T) {
		r := newRunRig(t, accountGone)
		r.choose, r.steps = true, []restoreAnswer{{debrid.RestoreUnfinished, core.ErrNotCached, nil}}
		r.accept(r.plan(), 0)
		(<-r.work)()
		if got := labels(r); !slices.Equal(got, []string{"Chose the files of a torrent on a debrid account: unfinished"}) {
			t.Errorf("%q", got)
		}
	})
	t.Run("an add that is not decided", func(t *testing.T) {
		r := newRunRig(t, accountGone)
		r.steps = []restoreAnswer{{debrid.RestoreAsked, debrid.ErrRateLimited, debrid.ErrRateLimited}}
		r.accept(r.plan(), 0)
		(<-r.work)()
		if got := labels(r); !slices.Equal(got, []string{"Asked a debrid account for a torrent: asked, not clear yet", "Put a torrent back on a debrid account: added"}) || r.Status().state != jobFinished {
			t.Errorf("%q, %+v", got, r.Status())
		}
	})
	t.Run("not when nothing was sent", func(t *testing.T) {
		r := newRunRig(t, accountGone)
		r.steps = []restoreAnswer{{debrid.RestorePrivate, debrid.ErrRestorePrivate, nil}}
		r.accept(r.plan(), 0)
		(<-r.work)()
		if got := labels(r); len(got) != 0 {
			t.Errorf("%q", got)
		}
	})
	t.Run("an entry too large for the log", func(t *testing.T) {
		r := newRunRig(t, accountGone, accountHeld)
		r.steps = []restoreAnswer{{outcome: debrid.RestoreOutcome(strings.Repeat("x", auditlog.MaxDetailsBytes))}}
		r.accept(r.plan(), 0, 1)
		(<-r.work)()
		if got := r.Status(); got.state != jobFailed || !errors.Is(got.err, errJobUnrecorded) || got.sent != 1 || got.remaining != 1 || got.unrecorded == nil || r.audit.n != 0 {
			t.Fatalf("%+v, %d writes", got, r.audit.n)
		}
	})
	for failing, left := range []int{2, 1, 0} {
		t.Run(fmt.Sprintf("write %d fails", failing), func(t *testing.T) {
			r := newRunRig(t, accountGone, accountHeld, backupHash)
			r.audit.fails = func(n int) bool { return n == failing }
			r.accept(r.plan(), 0, 1, 2)
			(<-r.work)()
			got := r.Status()
			if got.state != jobFailed || !errors.Is(got.err, errJobUnrecorded) || got.sent != failing+1 || got.remaining != left ||
				got.unrecorded == nil || got.unrecorded.index != failing || (got.token != "") != (left > 0) || len(labels(r)) != failing {
				t.Fatalf("%+v", got)
			}
			if left == 0 {
				return
			}
			r.accept(got.token)
			(<-r.work)()
			if got := r.Status(); got.state != jobFinished || got.sent != 3 || got.unrecorded != nil || len(labels(r)) != 2 {
				t.Errorf("gone on with: %+v", got)
			}
		})
	}
}

// No confirmation is kept for a plan that cannot be applied, and too many
// have an error of their own.
func TestAccountPlansKept(t *testing.T) {
	r := newRunRig(t, accountGone)
	plan := func() (AccountRestorePlan, error) {
		id, _, err := r.backups.Import(r.ctx, []byte(accountImport(accountGone)))
		if err != nil {
			t.Fatal(err)
		}
		r.advance(time.Millisecond)
		plan, _, _, err := r.Plan(r.ctx, id, "account")
		return plan, err
	}
	r.accounts = accountAllows{ready: debrid.ErrKeepAddsOff}
	for range maxImportPreviews + 1 {
		if got, err := plan(); err != nil || got.Token != "" || len(got.Rows) != 1 {
			t.Fatal(got, err)
		}
	}
	r.accounts = accountAllows{}
	for range maxImportPreviews {
		if got, err := plan(); err != nil || got.Token == "" {
			t.Fatal(got, err)
		}
	}
	if _, err := plan(); problemOf(err).Code != "too_many_plans" {
		t.Fatal(err)
	}
}

// The chosen rows come in pages, from anywhere in a long plan.
func TestAccountRestorePages(t *testing.T) {
	var hashes []string
	for i := range 3000 {
		hashes = append(hashes, fmt.Sprintf("%040x", i))
	}
	r := newRunRig(t, hashes...)
	var chosen []int
	for i := 1; i < 3000; i += 3 {
		chosen = append(chosen, i)
	}
	asked := slices.Clone(chosen)
	slices.Reverse(asked)
	r.accept(r.plan(), asked...)
	(<-r.work)()
	var got []int
	for after, more := -1, true; more; {
		var rows []jobRow
		if rows, more = r.Rows(after, 7); len(rows) == 0 || len(rows) > 7 {
			t.Fatal(after, rows)
		}
		for _, row := range rows {
			if row.Hash != hashes[row.index] || row.Outcome != "added" {
				t.Fatal(row)
			}
			got = append(got, row.index)
		}
		after = got[len(got)-1]
	}
	if !slices.Equal(got, chosen) {
		t.Errorf("%d rows, want %d", len(got), len(chosen))
	}
	if rows, more := r.Rows(2998, 7); len(rows) != 0 || more {
		t.Error(rows, more)
	}
}

// Only a note this server can have written says what the restore was.
func TestAccountRestoreNote(t *testing.T) {
	r := newRunRig(t, accountGone)
	path := r.markPath(jobRestore)
	const good = `{"provider":"account","started":"2026-01-01T00:00:00Z","chosen":2}`
	for name, tc := range map[string]struct {
		note   string
		chosen int
	}{
		"good":       {good, 2},
		"negative":   {`{"provider":"account","started":"2026-01-01T00:00:00Z","chosen":-5}`, 0},
		"too many":   {`{"provider":"account","started":"2026-01-01T00:00:00Z","chosen":99999999}`, 0},
		"no account": {`{"started":"2026-01-01T00:00:00Z","chosen":2}`, 0},
		"cut":        {good[:30], 0},
		"large":      {good + strings.Repeat(" ", maxJobMark), 0},
	} {
		if err := os.WriteFile(path, []byte(tc.note), 0o600); err != nil {
			t.Fatal(err)
		}
		got := r.Status()
		if got.state != jobInterrupted || got.chosen != tc.chosen || got.counted || (got.account == "Home") != (tc.chosen > 0) {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := r.Status(); got.state != jobInterrupted || got.chosen != 0 {
		t.Errorf("a folder: %+v", got)
	}
	if got := r.Stop(); got.state != jobNone {
		t.Errorf("dismissed: %+v", got)
	}

	// What could not be read later is not written, and nothing starts.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	long := newRestoreRun(&restorePreview{open: []int{0}, plan: AccountRestorePlan{ProviderID: strings.Repeat("x", maxJobMark), Rows: []AccountRestoreRow{{Outcome: "added"}}}}, "Home", r.backups.now())
	if err := r.mark(long); !errors.Is(err, errJobUnmarked) {
		t.Error(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("wrote a note nobody can read", err)
	}
	if got := shortAccountName(strings.Repeat("\u00e9", maxAccountName)); len(got) != maxAccountName-1 || !utf8.ValidString(got) {
		t.Errorf("%d bytes of a long name", len(got))
	}

	// Without a data directory there is no note, wherever the server runs.
	t.Chdir(t.TempDir())
	if err := os.WriteFile("restore-under-way", []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	r.backups.dir = ""
	if got := r.Stop(); got.state != jobNone {
		t.Errorf("no directory: %+v", got)
	}
	if _, err := os.Stat("restore-under-way"); err != nil {
		t.Error("removed a file that is not its own", err)
	}
}

// The codes a page knows. Every error has one, and what is not known is not
// repeated to the page.
func TestAccountProblem(t *testing.T) {
	want := map[string]int{"invalid_request": 400, "backups_full": 409, "not_found": 404, "backups_unreadable": 500, "too_many_items": 409, "too_many_plans": 409, "invalid_backup": 400, "restore_running": 409,
		"invalid_choice": 400, "plan_expired": 410, "nothing_changes": 409, "restore_crashed": 500, "not_noted": 500, "not_recorded": 500, "stopping": 503, "adds_off": 409,
		"cleanup_running": 409, "cleanup_crashed": 500, "cleanup_off": 409, "pin_without_hash": 409, "pins_unreadable": 500, "preview_expired": 410, "cannot_remove": 409, "too_many_chosen": 409, "import_under_way": 409, "too_slow": 503, "not_confirmed": 410, "backup_failed": 500,
		"downloads_need_agreement": 409, "account_changed": 409, "cluster": 409, "not_supported": 409, "same_id": 409, "account_not_found": 404, "sign_in": 502,
		"account_unreadable": 502, "unavailable": 503}
	for err, code := range map[error]string{
		errAccountRequest: "invalid_request", errNoBackup: "not_found", errBackupDir: "backups_unreadable", ErrAccountBackupsFull: "backups_full", errAccountRows: "too_many_items", errAccountPlans: "too_many_plans", errAccountFile: "invalid_backup",
		errRestoreRunning: "restore_running", errRestoreChoice: "invalid_choice", errRestorePlan: "plan_expired", errJobIdle: "nothing_changes", errRestoreCrashed: "restore_crashed",
		errJobUnmarked: "not_noted", errJobUnrecorded: "not_recorded", errServerStopping: "stopping", debrid.ErrKeepAddsOff: "adds_off", debrid.ErrRestoreDownloads: "downloads_need_agreement",
		debrid.ErrRestoreAccount: "account_changed", debrid.ErrRestoreCluster: "cluster", debrid.ErrRestoreListing: "not_supported", debrid.ErrKeepUnmeasured: "not_supported",
		debrid.ErrUnsupported: "not_supported", debrid.ErrCleanupUnsupported: "not_supported", debrid.ErrAccountAmbiguous: "same_id", debrid.ErrNoProvider: "account_not_found", debrid.ErrAuth: "sign_in",
		debrid.ErrListIncomplete: "account_unreadable", debrid.ErrRestoreUnavailable: "unavailable",
		errCleanupRunning: "cleanup_running", errCleanupCrashed: "cleanup_crashed", errCleanupFilter: "invalid_request", debrid.ErrCleanupOff: "cleanup_off", debrid.ErrCleanupCluster: "cluster",
		debrid.ErrCleanupUnknownPin: "pin_without_hash", debrid.ErrCleanupPins: "pins_unreadable", debrid.ErrCleanupPreview: "preview_expired", debrid.ErrCleanupChoice: "cannot_remove", debrid.ErrCleanupUnconfirmed: "not_confirmed",
		debrid.ErrCleanupBackup: "backup_failed", debrid.ErrCleanupUnavailable: "unavailable", debrid.ErrCleanupNotReady: "unavailable",
	} {
		if got := problemOf(fmt.Errorf("wrapped: %w", err)); got.Code != code || got.status != want[code] || got.Message == "" {
			t.Errorf("%v answers %+v, want %s", err, got, code)
		}
	}
	for _, e := range accountErrors {
		if want[e.code] == 0 {
			t.Errorf("%s is not in this test", e.code)
		}
	}
	if got := problemOf(errors.New("secret detail")); got.status != 500 || strings.Contains(got.Message, "secret") {
		t.Errorf("unknown error: %+v", got)
	}
	// What a backup joins when its reading fails.
	for want, err := range map[string]error{
		"account_busy":       context.DeadlineExceeded,
		"sign_in":            debrid.ErrAuth,
		"account_unreadable": nil,
	} {
		if got := problemOf(errors.Join(debrid.ErrListIncomplete, err)); got.Code != want || (got.after > 0) != (want == "account_busy") {
			t.Errorf("a reading that ended with %v: %+v", err, got)
		}
	}
	if got := problemOf(core.ErrWaitingForSlot); got.Code != "account_busy" || got.after <= 0 {
		t.Errorf("a pause: %+v", got)
	}
}

// Backups that are taken before a removal stay longer, and the list says so.
func TestAccountBackupViewExpires(t *testing.T) {
	at := time.Unix(1_900_000_000, 0).UTC()
	for reason, days := range map[string]int{"manual": 7, "scheduled": 7, "import": 7, "pre-delete": 90} {
		if got := backupView(AccountBackupInfo{Reason: reason, Created: at}).ExpiresAt; !got.Equal(at.AddDate(0, 0, days)) {
			t.Errorf("%s: %s, want %d days", reason, got.Sub(at), days)
		}
	}
}

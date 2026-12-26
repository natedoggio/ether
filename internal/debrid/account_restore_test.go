package debrid

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type restoredItem struct {
	id, hash string
	state    string
	selected string
}

// restoreRig is one account behind a provider that keeps what is added.
type restoreRig struct {
	*Service
	t                     *testing.T
	db                    *sql.DB
	kind                  string
	now                   time.Time
	user                  string
	items                 []*restoredItem
	files                 []string // of every item; the first is the largest
	uncached              bool     // an added item does not finish
	zipped                bool     // TorBox: the one file is its own zip of the item
	archive               bool     // Real-Debrid: one link for several files
	cut                   bool     // the listing is not whole
	otherList, otherQueue string   // rows beside the items
	log                   io.Writer
	name                  string // of the account
	hide                  bool   // an added item is not listed or answered for
	adds                  int
	serial                int // of the last item made
	deletes               int
	lists                 int
	links                 int
	users                 int
	requests              int
	noReads               bool // but the account's
	userStatus            int  // of the account's answer, when not 0
	onUser, onInfo        func()
	onFiles               func()
	listing               *RestoreListing                // the next run goes on with it
	blocked               bool                           // every file selection is refused
	blockedFile           string                         // a file selection with this one is refused
	noSelect              bool                           // no file selection gets an answer
	converting            bool                           // Real-Debrid still reads what waits for its files
	itemAnswer            func(row string) (int, string) // of an item's own reading, when set
	selections            int
	agreed, cachedOnly    bool                            // the person's agreement; the server's downloads off
	onAdd                 func(hash string) (int, string) // answers the add instead
	onRequest             func(q *http.Request, class string)
}

var restoreKinds = []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox}

// states: finished, unfinished, waiting for a selection.
func (r *restoreRig) word(ready bool) string {
	switch r.kind {
	case config.DebridRealDebrid:
		return map[bool]string{true: "downloaded", false: "downloading"}[ready]
	case config.DebridAllDebrid:
		return map[bool]string{true: "4", false: "1"}[ready]
	}
	return map[bool]string{true: "cached", false: "downloading"}[ready]
}

func (r *restoreRig) row(it *restoredItem) string {
	switch r.kind {
	case config.DebridRealDebrid:
		var files, links []string
		size := 0
		for i, name := range r.files {
			sel := 0
			if slices.Contains(strings.Split(it.selected, ","), fmt.Sprint(i+1)) {
				sel = 1
				size += 2000000000 - i
				links = append(links, fmt.Sprintf(`"https://rd.invalid/%d"`, i))
			}
			files = append(files, fmt.Sprintf(`{"id":%d,"path":"/%s","bytes":%d,"selected":%d}`, i+1, name, 2000000000-i, sel))
		}
		if r.archive && len(links) > 1 {
			links = links[:1]
		}
		state := it.state
		if r.converting && state == "waiting_files_selection" {
			state = "magnet_conversion"
		}
		return fmt.Sprintf(`{"id":"%s","hash":"%s","status":"%s","bytes":%d,"files":[%s],"links":[%s]}`, it.id, it.hash, state, size, strings.Join(files, ","), strings.Join(links, ","))
	case config.DebridAllDebrid:
		return fmt.Sprintf(`{"id":%s,"hash":"%s","statusCode":%s}`, it.id, it.hash, it.state)
	}
	var files []string
	for i, name := range r.files {
		files = append(files, fmt.Sprintf(`{"id":%d,"name":"%s","size":%d,"zipped":%t}`, i+1, name, 2000000000-i, r.zipped))
	}
	return fmt.Sprintf(`{"id":%s,"hash":"%s","download_state":"%s","download_finished":%[4]t,"download_present":%[4]t,"files":[%[5]s]}`, it.id, it.hash, it.state, it.state == r.word(true), strings.Join(files, ","))
}

// goneAnswer is the provider's own answer that it has no such item.
func (r *restoreRig) goneAnswer() (int, string) {
	switch r.kind {
	case config.DebridRealDebrid:
		return 404, `{"error":"unknown_ressource","error_code":7}`
	case config.DebridAllDebrid:
		return 200, `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`
	}
	return 404, `{"success":false,"error":"ITEM_NOT_FOUND","detail":"x"}`
}

func (r *restoreRig) serve(q *http.Request) (int, string) {
	r.requests++
	path := q.URL.Path
	class := endpointClass(apiRequest{method: q.Method, path: path, query: q.URL.Query()})
	if r.onRequest != nil {
		r.onRequest(q, class)
	}
	wrap := func(rows string, one bool) string {
		switch r.kind {
		case config.DebridAllDebrid:
			return `{"status":"success","data":{"magnets":[` + rows + `]}}`
		case config.DebridTorBox:
			if one {
				return `{"success":true,"data":` + rows + `}`
			}
			return `{"success":true,"data":[` + rows + `]}`
		}
		if one {
			return rows
		}
		return "[" + rows + "]"
	}
	if a := obsAccounts[path]; a != "" {
		r.users++
		if r.onUser != nil {
			r.onUser()
		}
		if r.userStatus != 0 {
			return r.userStatus, `{}`
		}
		return 200, strings.ReplaceAll(a, "owner", r.user)
	}
	if r.noReads && class != "add" {
		return 502, `{}`
	}
	form := ""
	if q.Body != nil {
		b, _ := io.ReadAll(q.Body)
		form = string(b)
	}
	find := func(id string) *restoredItem {
		for _, it := range r.items {
			if it.id == id {
				return it
			}
		}
		return nil
	}
	switch {
	case class == "delete":
		r.deletes++
		return 200, wrap("", false)
	case class == "add":
		r.adds++
		r.serial++
		hash := ""
		if i := strings.Index(form, "btih"); i >= 0 {
			hash = strings.TrimPrefix(strings.TrimPrefix(form[i+4:], "%3A"), ":")[:40]
		}
		hash = strings.ToLower(hash)
		if r.onAdd != nil {
			if status, body := r.onAdd(hash); status != 0 {
				return status, body
			}
		}
		it := &restoredItem{id: fmt.Sprint(500 + r.serial), hash: hash, state: r.word(!r.uncached)}
		if r.kind == config.DebridRealDebrid {
			it.state = "waiting_files_selection"
		}
		if !r.hide {
			r.items = append(r.items, it)
		}
		switch r.kind {
		case config.DebridRealDebrid:
			return 201, `{"id":"` + it.id + `"}`
		case config.DebridAllDebrid:
			return 200, wrap(fmt.Sprintf(`{"id":%s,"hash":"%s","ready":%t}`, it.id, hash, !r.uncached), false)
		}
		return 200, `{"success":true,"data":{"torrent_id":` + it.id + `,"hash":"` + hash + `"}}`
	case class == "select":
		r.selections++
		if r.noSelect {
			return 502, ``
		}
		if r.blocked {
			return 403, `{"error":"infringing_file","error_code":35}`
		}
		it := find(path[strings.LastIndex(path, "/")+1:])
		chosen := strings.ReplaceAll(strings.TrimPrefix(form, "files="), "%2C", ",")
		if slices.Contains(strings.Split(chosen, ","), r.blockedFile) {
			return 403, `{"error":"infringing_file","error_code":35}`
		}
		it.selected = chosen
		it.state = r.word(!r.uncached)
		return 204, ""
	case path == "/queued/getqueued" && r.otherQueue != "":
		return 200, `{"success":true,"data":[` + r.otherQueue + `]}`
	case path == "/queued/getqueued", path == "/torrents/checkcached":
		return 200, `{"success":true,"data":[]}`
	case path == "/v4/magnet/files":
		if r.onFiles != nil {
			r.onFiles()
		}
		var files []string
		for i, name := range r.files {
			files = append(files, fmt.Sprintf(`{"n":"%s","s":%d,"l":"https://ad.invalid/%d"}`, name, 2000000000-i, i))
		}
		id := form[strings.LastIndex(form, "=")+1:]
		return 200, wrap(`{"id":"`+id+`","files":[`+strings.Join(files, ",")+`]}`, false)
	case strings.HasPrefix(path, "/torrents/info/"), q.URL.Query().Get("id") != "":
		id := q.URL.Query().Get("id")
		if id == "" {
			id = strings.TrimPrefix(path, "/torrents/info/")
		}
		if r.onInfo != nil {
			r.onInfo()
		}
		if it := find(id); it != nil {
			if r.itemAnswer != nil {
				return r.itemAnswer(wrap(r.row(it), true))
			}
			return 200, wrap(r.row(it), true)
		}
		return r.goneAnswer()
	case strings.Contains(path, "unrestrict"), strings.Contains(path, "unlock"), strings.Contains(path, "requestdl"):
		r.links++
		return 500, `{}`
	case obsEmpty[path] != "":
		r.lists++
		var rows []string
		items := r.items
		if limit, _ := strconv.Atoi(q.URL.Query().Get("limit")); limit > 0 && len(items) > limit {
			items = items[len(items)-limit:] // the newest
		}
		for _, it := range items {
			row := r.row(it)
			if r.kind == config.DebridRealDebrid {
				row, _, _ = strings.Cut(row, `,"files"`)
				row += "}"
			}
			rows = append(rows, row)
		}
		if r.otherList != "" {
			rows = append(rows, r.otherList)
		}
		if r.cut {
			return 206, wrap(strings.Join(rows, ","), false)
		}
		return 200, wrap(strings.Join(rows, ","), false)
	}
	r.t.Errorf("unexpected %s %s", q.Method, q.URL)
	return 404, `{}`
}

func newRestoreRig(t *testing.T, db *sql.DB, kind string) *restoreRig {
	t.Helper()
	r := &restoreRig{t: t, db: db, kind: kind, user: "owner", files: []string{"Film.mkv"}, now: obsTime}
	r.start()
	return r
}

// start begins a new process on the same database and account.
func (r *restoreRig) start() {
	info, _ := LookupKind(r.kind)
	opts := keepReadOptions(r.serve)
	r.Service = NewService(config.Debrid{RemoveUncached: true, CachedOnly: r.cachedOnly, Providers: []config.DebridProvider{{ID: "account", Kind: r.kind, Name: r.name, APIKey: testKey + r.t.Name(), Enabled: true}}},
		Options{DB: r.db, InstallID: claimTestInstall, Now: func() time.Time { return r.now }, Logger: slog.New(slog.NewTextHandler(cmp.Or(r.log, io.Discard), &slog.HandlerOptions{Level: slog.LevelDebug})),
			KeepProtected: func(context.Context, KeepRemoval) (bool, error) { return false, nil },
			NewProvider: func(cfg config.DebridProvider, o ProviderOptions) (Provider, error) {
				o.BaseURL, o.HTTPClient, o.ReadyPolls, o.PollInterval = opts.BaseURL, opts.HTTPClient, 1, time.Millisecond
				return info.factory(cfg, o)
			}})
	s := r.Service
	r.t.Cleanup(s.Close)
	s.cleanups.Wait()
	if err := s.SetKeepAdds(true, r.kind); err != nil {
		r.t.Fatal(err)
	}
}

func (r *restoreRig) begin(ctx context.Context) (*AccountRestore, error) {
	cfg := r.entryByID("account").config()
	return r.BeginRestore(ctx, RestoreStart{ProviderID: "account", AccountFP: Account{User: "owner"}.KeepFingerprint(cfg, nil), CredentialFP: r.entryByID("account").accountFP(), MayDownload: r.agreed, Listing: r.listing})
}

func (r *restoreRig) mustBegin() *AccountRestore {
	r.t.Helper()
	return r.goOn(nil)
}

// goOn begins with the listing an earlier run left.
func (r *restoreRig) goOn(listing *RestoreListing) *AccountRestore {
	r.t.Helper()
	r.listing = listing
	defer func() { r.listing = nil }()
	run, err := r.begin(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(run.Close)
	return run
}

func eachRestoreKind(t *testing.T, fn func(*testing.T, *restoreRig)) {
	for _, kind := range restoreKinds {
		t.Run(kind, func(t *testing.T) { fn(t, newRestoreRig(t, store.OpenTest(t), kind)) })
	}
}

var restoreHash = strings.Repeat("ab", 20)

// What a row comes to is judged by the item: its hash and its state. No
// case removes anything or asks for a link.
func TestRestoreOutcomes(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		for i, tc := range []struct {
			name string
			set  func()
			want RestoreOutcome
			adds int
		}{
			{"finished", func() {}, RestoreAdded, 1},
			{"no main video", func() { r.files = []string{"a.iso", "readme.txt"} }, RestoreAdded, 1},
			{"no main video, one archive", func() { r.files, r.archive = []string{"a.iso", "readme.txt"}, true }, RestoreAdded, 1},
			{"one zip of the provider's", func() { r.files, r.zipped = []string{"a.zip"}, true }, RestoreAdded, 1},
			{"not finished", func() { r.uncached = true }, RestoreUnfinished, 1},
			{"no such item afterwards", func() { r.hide = true }, RestoreUnclear, 1},
			{"no answer", func() { r.onAdd = func(string) (int, string) { return 502, `` } }, RestoreUnclear, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				*r = restoreRig{Service: r.Service, t: t, db: r.db, kind: r.kind, user: "owner", files: []string{"Film.mkv"}, now: r.now.Add(time.Hour)}
				tc.set()
				r.start()
				run := r.mustBegin()
				hash := fmt.Sprintf("%040x", 100+i)
				got, reason, stop := run.Restore(hash, "name", true)
				if got != tc.want || stop != nil || (got == RestoreAdded) != (reason == nil) || r.adds != tc.adds {
					t.Errorf("%s, reason %v, stop %v, %d adds; want %s", got, reason, stop, r.adds, tc.want)
				}
				// Asked again in the same run, nothing is sent.
				if again, why, _ := run.Restore(strings.ToUpper(hash), "name", true); again != tc.want || !errors.Is(why, reason) || r.adds != tc.adds {
					t.Errorf("again %s, %d adds", again, r.adds)
				}
				if r.kind == config.DebridRealDebrid && strings.HasPrefix(tc.name, "no main video") && r.items[0].selected != "1,2" {
					t.Errorf("selected %q, want every file", r.items[0].selected)
				}
				run.Close()
				r.Service.Close()
				if r.deletes != 0 || r.links != 0 {
					t.Errorf("%d deletes, %d links", r.deletes, r.links)
				}
				var pending int
				if err := r.db.QueryRow(`SELECT COUNT(*) FROM debrid_answers WHERE info_hash=? AND verdict='pending'`, hash).Scan(&pending); err != nil || tc.want == RestoreAdded && pending != 0 {
					t.Errorf("%d pending answers for a restored item, %v", pending, err)
				}
				var purpose, removed, outcome string
				if err := r.db.QueryRow(`SELECT purpose, remove_state, outcome FROM debrid_claims WHERE info_hash=?`, hash).Scan(&purpose, &removed, &outcome); err != nil || tc.want == RestoreAdded && outcome != "ready" || purpose != purposeAccountRestore || removed == "removing" || removed == "removed" {
					t.Errorf("claim purpose %q, removal %q, outcome %q, %v", purpose, removed, outcome, err)
				}
			})
		}
	})
}

// The removal the rules allow for a trial is refused for the restore, known
// by its claim or by the add under way. A start's recovery finds nothing to finish either.
func TestRestoreNeverRemoves(t *testing.T) {
	ticket := newKeepTicket("account", "fp", restoreHash, nil, true)
	ticket.purpose = purposeAccountRestore
	// TorBox proves no item its own here, so no trial of it is removed.
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorrin} {
		for _, tc := range []struct {
			name string
			set  func(*ruleEnv)
			want int
		}{
			{"a trial, as control", func(*ruleEnv) {}, 1},
			{"by its claim", func(e *ruleEnv) { e.scope.purpose = purposeAccountRestore }, 0},
			{"by the add under way", func(e *ruleEnv) {
				e.after = func(e *ruleEnv) { e.ctx = context.WithValue(e.ctx, keepTicketKey{}, ticket) }
			}, 0},
		} {
			if n := runRuleRow(t, kind, tc.set); n != tc.want {
				t.Errorf("%s, %s: %d deletes, want %d", kind, tc.name, n, tc.want)
			}
		}
	}
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		r.uncached = true
		run := r.mustBegin()
		if got, _, _ := run.Restore(restoreHash, "name", true); got != RestoreUnfinished {
			t.Fatal(got)
		}
		run.Close()
		r.Service.Close()
		r.now = r.now.Add(time.Minute)
		r.start()
		r.cleanups.Wait()
		if r.deletes != 0 || len(r.items) != 1 {
			t.Errorf("%d deletes after a restart, items %v", r.deletes, r.items)
		}
	})
}

// The claim is in the database before the request leaves, and without it
// nothing leaves.
func TestRestoreStoresClaimFirst(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		run := r.mustBegin()
		stored := -1
		r.onAdd = func(hash string) (int, string) {
			if err := r.db.QueryRow(`SELECT COUNT(*) FROM debrid_claims WHERE info_hash=? AND state=? AND purpose=?`, hash, claimSent, purposeAccountRestore).Scan(&stored); err != nil {
				t.Error(err)
			}
			return 0, ""
		}
		if got, reason, stop := run.Restore(restoreHash, "name", true); got != RestoreAdded || stored != 1 {
			t.Fatalf("%s %v %v, %d claims stored at the send", got, reason, stop, stored)
		}
		if _, err := r.db.Exec(`ALTER TABLE debrid_claims RENAME COLUMN site TO moved`); err != nil {
			t.Fatal(err)
		}
		r.now = r.now.Add(time.Minute)
		got, _, stop := run.Restore(strings.Repeat("cd", 20), "name", true)
		if got != RestoreSkipped || !errors.Is(stop, errRestoreRecord) || r.adds != 1 {
			t.Errorf("without a claim: %s, stop %v, %d adds", got, stop, r.adds)
		}
	})
}

// A claim that is not stored in time stops the add, and at once when a Play
// waits on the account. Nothing is sent, then or later.
func TestRestoreClaimWait(t *testing.T) {
	old := restoreClaimTimers
	t.Cleanup(func() { restoreClaimTimers = old })
	for _, play := range []bool{false, true} {
		t.Run(fmt.Sprintf("play %t", play), func(t *testing.T) {
			r := newRestoreRig(t, store.OpenTest(t), config.DebridTorBox)
			run := r.mustBegin()
			release := stallWriter(t, r.claims)
			want := errRestoreRecord
			late, look := make(chan time.Time), make(chan time.Time)
			restoreClaimTimers = func() (<-chan time.Time, <-chan time.Time, func()) { return late, look, func() {} }
			go func() {
				look <- r.now // nobody waits yet
				if !play {
					late <- r.now
					return
				}
				e := r.entryByID("account")
				e.sem.mu.Lock()
				e.sem.waiting++
				e.sem.mu.Unlock()
				look <- r.now
			}()
			if play {
				want = errKeepPlayWaiting
			}
			got, _, stop := run.Restore(restoreHash, "name", true)
			if got != RestoreSkipped || !errors.Is(stop, want) || r.adds != 0 {
				t.Errorf("%s %v, %d adds", got, stop, r.adds)
			}
			release()
			run.Close()
			r.Service.Close()
			var state string
			if err := r.db.QueryRow(`SELECT state FROM debrid_claims WHERE info_hash=?`, restoreHash).Scan(&state); err != nil || state != claimNotAdded || r.adds != 0 {
				t.Errorf("claim %q, %v, %d adds", state, err, r.adds)
			}
		})
	}
}

// An add held back after its claim was stored says that it never left, so
// the hash is free for the next run.
func TestRestoreHeldBack(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		r.keepBeforeSend = func() { r.keepAdds.set(false, r.kind) }
		run := r.mustBegin()
		if got, _, stop := run.Restore(restoreHash, "name", true); got != RestoreSkipped || !errors.Is(stop, ErrKeepAddsOff) || r.adds != 0 {
			t.Fatalf("%s %v, %d adds", got, stop, r.adds)
		}
		run.Close()
		r.Service.Close()
		var state string
		if err := r.db.QueryRow(`SELECT state FROM debrid_claims WHERE info_hash=?`, restoreHash).Scan(&state); err != nil || state != claimNotAdded {
			t.Fatalf("claim %q, %v", state, err)
		}
		r.start()
		if got, reason, stop := r.mustBegin().Restore(restoreHash, "name", true); got != RestoreAdded {
			t.Errorf("the next run: %s %v %v", got, reason, stop)
		}
	})
}

// After a stop at any point a hash is sent again only when a whole
// listing that began well after the send shows it missing.
func TestRestoreAfterCrash(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		for i, tc := range []struct {
			name  string
			age   time.Duration // of the claim when the listing begins
			state string
			login string // "": this login's fingerprint
			shown bool
			want  RestoreOutcome
			adds  int
		}{
			{"just sent", time.Second, claimSent, "", false, RestoreAsked, 0},
			{"just sent by another login", time.Second, claimSent, "other", false, RestoreAsked, 0},
			{"unclear", time.Minute, claimUnclear, "", false, RestoreAsked, 0},
			{"never left", time.Second, claimNotAdded, "", false, RestoreAdded, 1},
			{"later, missing", keepSendWindow + time.Minute, claimSent, "", false, RestoreAdded, 1},
			{"later, shown", keepSendWindow + time.Minute, claimSent, "", true, RestorePresent, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r.adds = 0
				hash := fmt.Sprintf("%040x", 300+i)
				login := tc.login
				if login == "" {
					login = r.entryByID("account").accountFP()
				}
				if _, err := r.db.Exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,sent_at) VALUES(?,?,?,?,?,?,?,?,?)`,
					hash, "account", r.kind, login, hash, claimTestInstall, purposeAccountRestore, tc.state, r.now.Add(-tc.age).UnixMilli()); err != nil {
					t.Fatal(err)
				}
				if tc.shown {
					r.items = append(r.items, &restoredItem{id: fmt.Sprint(900 + i), hash: hash, state: r.word(true), selected: "1"})
				}
				run := r.mustBegin()
				defer func() { run.Close(); r.now = r.now.Add(10 * time.Minute) }()
				if got, reason, stop := run.Restore(hash, "name", true); got != tc.want || stop != nil || r.adds != tc.adds {
					t.Errorf("%s %v %v, %d adds; want %s, %d", got, reason, stop, r.adds, tc.want, tc.adds)
				}
			})
		}
	})
}

// One listing decides at most fifty rows, a listing that is not whole ends
// the run, and the account is asked for before every send.
func TestRestoreReadsAgain(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		r.entryByID("account").api.now = func() time.Time { return r.now }
		held := make([]string, restoreListingRows)
		for i := range held {
			held[i] = fmt.Sprintf("%040x", 700+i)
			r.items = append(r.items, &restoredItem{id: fmt.Sprint(700 + i), hash: held[i], state: r.word(true), selected: "1"})
		}
		run := r.mustBegin()
		first := r.lists
		for _, hash := range held {
			r.now = r.now.Add(5 * time.Second) // for the account's pace
			if got, _, stop := run.Restore(hash, "name", true); got != RestorePresent || stop != nil {
				t.Fatal(got, stop)
			}
		}
		// Another program adds the next hash after the first listing.
		r.items = append(r.items, &restoredItem{id: "800", hash: restoreHash, state: r.word(true), selected: "1"})
		if r.lists != first {
			t.Fatalf("%d listings for %d rows", r.lists, len(held))
		}
		if got, _, stop := run.Restore(restoreHash, "name", true); got != RestorePresent || stop != nil || r.adds != 0 || r.lists == first {
			t.Errorf("row 51: %s %v, %d adds, %d listings", got, stop, r.adds, r.lists)
		}
		run.listing.rows, r.cut = restoreListingRows, true
		if got, _, stop := run.Restore(strings.Repeat("cd", 20), "name", true); got != RestoreSkipped || !errors.Is(stop, ErrListIncomplete) || r.adds != 0 {
			t.Errorf("cut listing: %s %v, %d adds", got, stop, r.adds)
		}
		r.cut = false
		r.now = r.now.Add(time.Minute)
		if got, _, stop := run.Restore(held[0], "name", true); got != RestorePresent || stop != nil {
			t.Fatal(got, stop)
		}
		users := r.users
		r.user = "someone else"
		if got, _, stop := run.Restore(strings.Repeat("ce", 20), "name", true); got != RestoreSkipped || !errors.Is(stop, ErrRestoreAccount) || r.adds != 0 || r.users == users {
			t.Errorf("changed account: %s %v, %d adds", got, stop, r.adds)
		}
	})
}

// A run that goes on after a wait uses the listing it has, for its 50 rows
// or ten minutes, and what this restore added stands in it. Holding it
// takes nothing from the account.
func TestRestoreListingLasts(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		run := r.mustBegin()
		if got, reason, stop := run.Restore(restoreHash, "name", true); got != RestoreAdded || stop != nil {
			t.Fatal(got, reason, stop)
		}
		run.Close()
		lists := r.lists // some adds read the account themselves
		if e := r.entryByID("account"); r.cleaning.Load() || !e.sem.tryAcquire(1) {
			t.Fatal("the listing holds the account")
		} else {
			e.sem.release()
		}
		again := r.goOn(run.Listing())
		if got, _, stop := again.Restore(restoreHash, "name", true); got != RestorePresent || stop != nil || r.adds != 1 || r.lists != lists {
			t.Fatalf("own add: %s %v, %d adds, %d listings", got, stop, r.adds, r.lists-lists)
		}
		again.Close()
		if n := again.Listing().rows; n != 2 {
			t.Errorf("%d rows on the listing", n)
		}
		for _, tc := range []struct {
			name string
			set  func(l *RestoreListing) (undo func())
			more bool
		}{
			{"nearly used up", func(l *RestoreListing) func() { l.rows = restoreListingRows - 1; return func() {} }, false},
			{"used up", func(l *RestoreListing) func() { l.rows = restoreListingRows; return func() {} }, true},
			{"nearly too old", func(*RestoreListing) func() {
				old := r.now
				r.now = r.now.Add(restoreListingAge - time.Second)
				return func() { r.now = old }
			}, false},
			{"too old", func(*RestoreListing) func() {
				old := r.now
				r.now = r.now.Add(restoreListingAge)
				return func() { r.now = old }
			}, true},
			{"from before a change of the clock", func(*RestoreListing) func() {
				old := r.now
				r.now = r.now.Add(-time.Hour)
				return func() { r.now = old }
			}, true},
			{"of another configuration", func(l *RestoreListing) func() { l.e = &entry{}; return func() {} }, true},
		} {
			lists = r.lists
			l := *again.Listing()
			undo := tc.set(&l)
			r.goOn(&l).Close()
			undo()
			if (r.lists > lists) != tc.more {
				t.Errorf("%s: %d new listings", tc.name, r.lists-lists)
			}
		}
	})
}

// The requests of a restore grow with its rows: one listing for 50 of them,
// also where every add waits for the account's pace.
func TestRestoreRequests(t *testing.T) {
	const rows = 120
	// Whether an add of the kind reads the account itself before it is sent,
	// again in the next run where the account's pace stopped it after that.
	own := map[string]int{config.DebridRealDebrid: 1, config.DebridAllDebrid: 1}
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		r.entryByID("account").api.now = func() time.Time { return r.now }
		var listing *RestoreListing
		runs, begun := 0, 0
		for i := 0; i < rows; runs++ {
			run := r.goOn(listing)
			if run.listing != listing {
				begun++
			}
			for stop := error(nil); i < rows && stop == nil; {
				var got RestoreOutcome
				var reason error
				before := run.listing
				if got, reason, stop = run.Restore(fmt.Sprintf("%040x", 5000+i), "name", true); !got.OpenAfter(stop) {
					if i++; got != RestoreAdded {
						t.Fatalf("row %d: %s, %v, %v", i, got, reason, stop)
					}
				}
				if run.listing != before {
					begun++
				}
				if at, waits := RestoreGoesOn(stop, r.now); waits {
					r.now = at
				} else if stop != nil {
					t.Fatalf("row %d: %v", i, stop)
				}
			}
			run.Close()
			listing = run.Listing()
		}
		t.Logf("%d rows in %d runs: %d requests, %d listings, %d of them the restore's", rows, runs, r.requests, r.lists, begun)
		if most := (rows + restoreListingRows - 1) / restoreListingRows; begun > most+1 || r.lists > begun+own[r.kind]*(rows+runs) || r.requests > 9*rows+2*begun {
			t.Errorf("%d rows in %d runs: %d requests, %d listings, %d of them the restore's", rows, runs, r.requests, r.lists, begun)
		}
	})
}

// Of a long backup only what is asked for is sent: each request that can
// change the account is an add of one of those hashes, or on Real-Debrid
// the choice of files of an item such an add made.
func TestRestoreTwoOfMany(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		r.entryByID("account").api.now = func() time.Time { return r.now }
		for i := range 20 { // held already, by somebody else
			r.items = append(r.items, &restoredItem{id: fmt.Sprint(100 + i), hash: fmt.Sprintf("%040x", 9000+i), state: r.word(true)})
		}
		before := len(r.items)
		var sent []string
		r.onAdd = func(hash string) (int, string) { sent = append(sent, hash); return 0, "" }
		asked := map[string]int{}
		r.onRequest = func(q *http.Request, class string) {
			switch {
			case class == "add", class == "select":
				asked[class]++
			case q.Method == http.MethodGet, q.URL.Path == "/v4.1/magnet/status", q.URL.Path == "/v4/magnet/files", q.URL.Path == "/torrents/checkcached":
				asked["read "+keepReadName(q)]++
			default:
				t.Errorf("%s %s", q.Method, q.URL)
			}
		}
		want := []string{fmt.Sprintf("%040x", 5003), fmt.Sprintf("%040x", 5007)}
		var listing *RestoreListing
		for i, passes := 0, 0; i < len(want); passes++ {
			if passes == 10 {
				t.Fatalf("still waits after %d passes: %v", passes, asked)
			}
			run := r.goOn(listing)
			got, reason, stop := run.Restore(want[i], "name", true)
			run.Close()
			listing = run.Listing()
			if at, waits := RestoreGoesOn(stop, r.now); waits {
				r.now = at
				asked["wait"]++
				continue
			}
			if got != RestoreAdded || stop != nil || run.Sent() != 1 || (run.Selected() == 1) != (r.kind == config.DebridRealDebrid) {
				t.Fatal(got, reason, stop, run.Sent(), run.Selected())
			}
			i++
		}
		selections := 0
		if r.kind == config.DebridRealDebrid {
			selections = 2
		}
		if !slices.Equal(sent, want) || len(r.items) != before+2 || r.selections != selections || r.deletes != 0 || r.links != 0 {
			t.Errorf("sent %v, %d new items, %d selections, %d deletes, %d links", sent, len(r.items)-before, r.selections, r.deletes, r.links)
		}
		for _, it := range r.items[:before] {
			if it.selected != "" {
				t.Errorf("chose files of %s", it.id)
			}
		}
		if want := map[string]map[string]int{
			config.DebridRealDebrid: {"add": 2, "select": 2, "wait": 1, "read /user": 4, "read /torrents": 1, "read /torrents/info/{id}": 6},
			config.DebridAllDebrid:  {"add": 2, "read /v4/user": 3, "read /v4.1/magnet/status": 3, "read /v4.1/magnet/status?id": 2, "read /v4/magnet/files": 2},
			config.DebridTorBox:     {"add": 2, "read /user/me": 3, "read /queued/getqueued": 1, "read /torrents/mylist": 1, "read /torrents/mylist?id": 4},
		}[r.kind]; !maps.Equal(asked, want) {
			t.Errorf("asked %v, want %v", asked, want)
		}
	})
}

// A panic while a restore begins does not keep the account closed to the
// next restore or clean-up, nor the service from closing.
func TestRestoreBeginPanics(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		r.onUser = func() { panic("broken") }
		func() {
			defer func() {
				if recover() == nil {
					t.Error("did not panic")
				}
			}()
			_, _ = r.begin(t.Context())
		}()
		if r.cleaning.Load() {
			t.Error("still counts as a restore under way")
		}
		closed := make(chan struct{})
		go func() { r.Service.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Fatal("the service does not close")
		}
	})
}

// keepReadName is a reading's path without an item's id.
func keepReadName(q *http.Request) string {
	path := q.URL.Path
	if strings.HasPrefix(path, "/torrents/info/") {
		return "/torrents/info/{id}"
	}
	if q.URL.Query().Get("id") != "" {
		return path + "?id"
	}
	return path
}

// A pause or a stop between an add and the reading of its item leaves the
// row open: the next run reads the item and adds nothing.
func TestRestoreUnread(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		r.entryByID("account").api.now = func() time.Time { return r.now }
		for i, tc := range []string{"pause", "stop"} {
			t.Run(tc, func(t *testing.T) {
				r.now = r.now.Add(time.Minute) // past the account's pace
				hash, adds := fmt.Sprintf("%040x", 900+i), r.adds
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				run, err := r.begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer run.Close()
				e := r.entryByID("account")
				hold := func() {
					if tc == "stop" {
						cancel()
						<-run.ctx.Done()
						return
					}
					e.mu.Lock()
					e.until, e.state, e.lastError = r.now.Add(time.Minute), "degraded", "x"
					e.mu.Unlock()
				}
				r.onInfo = func() { // the last read of the add itself
					if len(r.items) > 0 && (r.kind != config.DebridRealDebrid || r.items[len(r.items)-1].selected != "") {
						hold()
					}
				}
				r.onFiles = hold // AllDebrid reads no item in an add
				got, reason, stop := run.Restore(hash, "name", true)
				r.onInfo, r.onFiles = nil, nil
				if got != RestoreUnread || !got.OpenAfter(stop) || r.adds != adds+1 {
					t.Fatalf("%s, %v, %v, %d adds", got, reason, stop, r.adds-adds)
				}
				if _, waits := RestoreGoesOn(stop, r.now); waits != (tc == "pause") {
					t.Fatalf("goes on: %t, %v", waits, stop)
				}
				run.Close()
				e.mu.Lock()
				e.until = time.Time{}
				e.mu.Unlock()
				for _, listing := range []*RestoreListing{run.Listing(), nil} {
					next := r.goOn(listing)
					want := map[bool]RestoreOutcome{true: RestoreAdded, false: RestorePresent}[listing != nil]
					if got, reason, stop := next.Restore(hash, "name", true); got != want || stop != nil || r.adds != adds+1 {
						t.Fatalf("next run: %s, %v, %v, %d adds", got, reason, stop, r.adds-adds)
					}
					next.Close()
				}
			})
		}
	})
}

// The clean-up and the restore share one turn, and what cannot be made
// safe is refused before the account is read.
func TestRestoreRefusals(t *testing.T) {
	r := newRestoreRig(t, store.OpenTest(t), config.DebridTorBox)
	run := r.mustBegin()
	if _, err := r.begin(t.Context()); !errors.Is(err, ErrRestoreUnavailable) {
		t.Errorf("a second restore: %v", err)
	}
	busy := &CleanupPreview{service: r.Service, uses: make([]CleanupUse, 1), results: make([]CleanupResult, 1)}
	if res, err := busy.confirmed(t.Context(), 0, false); res.Outcome != CleanupLater || !res.After.After(r.now) || err != nil || busy.stopped {
		t.Errorf("a clean-up meanwhile: %+v %v", res, err)
	}
	run.Close()
	run.Close()
	if got, _, stop := run.Restore(restoreHash, "name", true); got != RestoreSkipped || stop == nil {
		t.Errorf("after the end: %s %v", got, stop)
	}
	lists := r.lists
	fp := r.entryByID("account").accountFP()
	if _, err := r.BeginRestore(t.Context(), RestoreStart{ProviderID: "account", AccountFP: "x", CredentialFP: "another login"}); !errors.Is(err, ErrRestoreAccount) {
		t.Error(err)
	}
	if err := r.SetKeepAdds(false, r.kind); err != nil {
		t.Fatal(err)
	}
	if _, err := r.BeginRestore(t.Context(), RestoreStart{ProviderID: "account", AccountFP: "x", CredentialFP: fp}); !errors.Is(err, ErrKeepAddsOff) {
		t.Error(err)
	}
	if err := r.SetKeepAdds(true, r.kind); err != nil {
		t.Fatal(err)
	}
	r.SetCluster(clusterbus.NewHub().Node("a"))
	if _, err := r.begin(t.Context()); !errors.Is(err, ErrRestoreCluster) {
		t.Error(err)
	}
	r.SetCluster(nil)
	if r.lists != lists || r.adds != 0 {
		t.Error("a refused restore asked the provider")
	}
	if _, err := r.BeginRestore(t.Context(), RestoreStart{ProviderID: "account", AccountFP: "x", CredentialFP: fp}); !errors.Is(err, ErrRestoreAccount) {
		t.Errorf("another account: %v", err)
	}
	// Only a run may use the purpose.
	if rcpt, err := r.AcquireForKeep(t.Context(), "account", KeepAdd{Purpose: purposeAccountRestore, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: restoreHash},
		Authorize: func(context.Context, KeepDispatch) error { return nil }}); err == nil || rcpt.Sent || r.adds != 0 {
		t.Error("the purpose was used without a run")
	}
	ctx, cancel := context.WithCancel(t.Context())
	run, err := r.begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if got, _, stop := run.Restore(restoreHash, "name", true); got != RestoreSkipped || !errors.Is(stop, context.Canceled) || r.adds != 0 {
		t.Errorf("cancelled: %s %v", got, stop)
	}
	run.Close()
}

// A Play or a cancel exactly between the add and the file selection leaves
// the row open, and the next run, after a restart too, chooses the files of
// that same item: every file where there is no main video.
func TestRestoreSelectsLater(t *testing.T) {
	for _, stop := range []string{"play", "cancel"} {
		for _, restart := range []bool{false, true} {
			for _, whole := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/restart %t/whole %t", stop, restart, whole), func(t *testing.T) {
					r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
					want := "1"
					if whole {
						r.files, want = []string{"a.iso", "readme.txt"}, "1,2"
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					waiting := func(n int) {
						e := r.entryByID("account")
						e.sem.mu.Lock()
						e.sem.waiting += n
						e.sem.mu.Unlock()
					}
					r.onInfo = func() {
						r.onInfo = nil
						if stop == "play" {
							waiting(1)
						} else {
							cancel()
						}
					}
					run, err := r.begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					got, reason, end := run.Restore(restoreHash, "name", true)
					if got != RestoreChoosing && got != RestoreUnread || !got.OpenAfter(end) || r.adds != 1 || r.selections != 0 || run.Sent() != 1 {
						t.Fatalf("%s %v %v, %d adds, %d selections", got, reason, end, r.adds, r.selections)
					}
					run.Close()
					if stop == "play" {
						waiting(-1)
					}
					if restart {
						r.Service.Close()
						r.start()
					} else {
						flushClaims(t, r.claims)
					}
					o := r.ObserveKeepAccount(t.Context(), "account", obsClock)
					if actions, err := r.RestoreActions(t.Context(), o); err != nil || actions[restoreHash] != RestoreActSelect {
						t.Fatalf("the next plan: %v %v", actions, err)
					}
					next := r.mustBegin()
					got, reason, end = next.Restore(restoreHash, "name", true)
					if got != RestoreAdded || end != nil || r.adds != 1 || next.Sent() != 0 || next.Selected() != 1 || r.selections != 1 || r.items[0].selected != want || r.deletes != 0 {
						t.Fatalf("%s %v %v, %d adds, %d selections of %q", got, reason, end, r.adds, r.selections, r.items[0].selected)
					}
				})
			}
		}
	}
}

// An item a restore added is never given up before a choice of its files was
// taken: whatever is in the way, and wherever the run goes on.
func TestRestoreChoiceStaysOpen(t *testing.T) {
	pause := func(r *restoreRig, on bool) {
		e := r.entryByID("account")
		e.mu.Lock()
		defer e.mu.Unlock()
		e.until, e.state, e.lastError = map[bool]time.Time{true: r.now.Add(time.Minute)}[on], "degraded", "x"
	}
	answer := func(status int, change func(string) string) func(*restoreRig, bool) {
		return func(r *restoreRig, on bool) {
			if r.itemAnswer = nil; on {
				r.itemAnswer = func(row string) (int, string) { return status, change(row) }
			}
		}
	}
	same := func(row string) string { return row }
	for _, tc := range []struct {
		name string
		set  func(r *restoreRig, on bool)
		sent bool // choices left
	}{
		{"no answer to a reading", answer(502, func(string) string { return "" }), false},
		{"a reading cut short, before the files are known", func(r *restoreRig, on bool) {
			r.converting = on
			answer(206, same)(r, on)
		}, false},
		{"not found, without the provider's words", answer(404, func(string) string { return "{}" }), false},
		{"an answer nobody can read", answer(200, func(row string) string { return row[:len(row)/2] }), false},
		{"an answer for another item, before the files are known", func(r *restoreRig, on bool) {
			r.converting = on
			answer(200, func(row string) string { return strings.Replace(row, `"id":"`, `"id":"9`, 1) })(r, on)
		}, false},
		{"the provider still reads the torrent", func(r *restoreRig, on bool) { r.converting = on }, false},
		{"the account is paused", func(r *restoreRig, on bool) {
			if r.converting, r.onInfo = on, nil; on {
				r.onInfo = func() { pause(r, true) }
			}
		}, false},
		{"no answer to the choice", func(r *restoreRig, on bool) { r.noSelect = on }, true},
	} {
		for _, goesOn := range []string{"with its listing", "with a new plan", "after a restart"} {
			t.Run(tc.name+"/"+goesOn, func(t *testing.T) {
				r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
				tc.set(r, true)
				var listing *RestoreListing
				for try := range 4 { // the add, twice more with the obstacle, once without
					if try == 3 {
						tc.set(r, false)
					}
					run, err := r.begin(t.Context())
					if r.listing = listing; listing != nil && err == nil {
						run.Close()
						run, err = r.begin(t.Context())
					}
					r.listing = nil
					if err != nil {
						t.Fatal(err)
					}
					before := r.selections
					got, reason, stop := run.Restore(restoreHash, "name", true)
					run.Close()
					if (run.Selected() > 0) != (r.selections > before) {
						t.Fatalf("try %d: %d choices counted, %d left", try, run.Selected(), r.selections-before)
					}
					if r.adds != 1 || r.deletes != 0 || (r.selections > 0) != (tc.sent || try == 3) {
						t.Fatalf("try %d: %d adds, %d deletes, %d selections", try, r.adds, r.deletes, r.selections)
					}
					if try == 3 {
						if got != RestoreAdded || reason != nil || stop != nil {
							t.Fatalf("without the obstacle: %s %v %v", got, reason, stop)
						}
						break
					}
					if got != RestoreChoosing && got != RestoreUnread || reason == nil || !got.OpenAfter(stop) || stop != nil && !passing(stop) {
						t.Fatalf("try %d: %s %v %v", try, got, reason, stop)
					}
					pause(r, false)
					flushClaims(t, r.claims)
					switch goesOn {
					case "with its listing":
						listing = run.Listing()
						continue
					case "after a restart":
						r.Service.Close()
						r.start()
					}
					actions, err := r.RestoreActions(t.Context(), r.ObserveKeepAccount(t.Context(), "account", obsClock))
					if err != nil || actions[restoreHash] != RestoreActSelect {
						t.Fatalf("the next plan: %v %v", actions, err)
					}
				}
			})
		}
	}
}

// An own item whose files somebody chose meanwhile is not finished yet, and
// the row says so.
func TestRestoreOwnDownloading(t *testing.T) {
	r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
	r.converting = true
	run := r.mustBegin()
	if got, _, stop := run.Restore(restoreHash, "name", true); got != RestoreChoosing || stop != nil {
		t.Fatal(got, stop)
	}
	run.Close()
	flushClaims(t, r.claims)
	r.converting, r.items[0].state, r.items[0].selected = false, "downloading", "1"
	for _, listing := range []*RestoreListing{run.Listing(), nil} {
		next := r.goOn(listing)
		if got, reason, stop := next.Restore(restoreHash, "name", true); got != RestoreUnfinished || !errors.Is(reason, errRestoreUnfinished) || stop != nil || r.adds != 1 || r.selections != 0 {
			t.Fatalf("%s %v %v, %d adds, %d selections", got, reason, stop, r.adds, r.selections)
		}
		next.Close()
	}
}

// What was added is not added again, and what was shown as an item to go on with
// is not added at all: when it is not there any more, the row says so.
func TestRestoreAddsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		own  bool // a restore has added it before
		wait time.Duration
		keep bool // the run goes on with the listing it had
	}{
		{"never there", false, 0, false},
		{"taken away, with the listing it had", true, 0, true},
		{"taken away, after a long wait", true, time.Hour, false},
		{"taken away, after a long wait with its listing", true, time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
			r.converting = true
			var listing *RestoreListing
			if tc.own {
				run := r.mustBegin()
				if got, _, stop := run.Restore(restoreHash, "name", true); got != RestoreChoosing || stop != nil || r.adds != 1 {
					t.Fatal(got, stop)
				}
				run.Close()
				flushClaims(t, r.claims)
				if tc.keep {
					listing = run.Listing()
				}
			}
			adds := r.adds
			r.items, r.now = nil, r.now.Add(tc.wait)
			if tc.wait > 0 { // the claims carry the database's clock
				if _, err := r.db.Exec(`UPDATE debrid_claims SET sent_at=1`); err != nil {
					t.Fatal(err)
				}
			}
			run := r.goOn(listing)
			got, reason, stop := run.Restore(restoreHash, "name", false)
			if got != RestoreGone || reason == nil || stop != nil || got.OpenAfter(stop) || r.adds != adds {
				t.Fatalf("%s %v %v, %d adds", got, reason, stop, r.adds-adds)
			}
		})
	}
}

// Others read the server's log: it names no torrent that a restore puts back, and no key
// that somebody wrote into the account's name.
func TestRestoreLogNamesNothing(t *testing.T) {
	const release = "Paper.Lanterns.2011.1080p"
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		var log bytes.Buffer
		r.Service.Close()
		r.log, r.name = &log, "Mine "+testKey+t.Name()
		r.start()
		calls := 0
		r.onAdd = func(string) (int, string) {
			if calls++; calls == 2 {
				return 451, `{"error":"the hash ` + strings.Repeat("cd", 20) + ` of ` + release + ` is not wanted","detail":"` + release + `","error_code":"` + release + `"}`
			}
			return 0, ""
		}
		r.blocked = true
		for _, hash := range []string{restoreHash, strings.Repeat("cd", 20)} {
			run := r.mustBegin()
			run.Restore(hash, release, true)
			run.Close()
			flushClaims(t, r.claims)
			r.now = r.now.Add(time.Hour) // the pace of adds
		}
		r.Service.Close()
		said := log.String()
		if calls != 2 || r.kind != config.DebridRealDebrid && !strings.Contains(said, "debrid provider rejected request") || !strings.Contains(said, "debrid API call") {
			t.Fatalf("nothing about the requests:\n%s", said)
		}
		for _, secret := range []string{restoreHash, strings.Repeat("cd", 20), "Paper", testKey} {
			if strings.Contains(strings.ToLower(said), strings.ToLower(secret)) {
				t.Errorf("%q is in the log:\n%s", secret, said)
			}
		}
	})
}

// Present is said of an item that is there now: a listing kept over a wait
// may be older than a delete, by Ether or by anybody else.
func TestRestorePresentNow(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		r.entryByID("account").api.now = func() time.Time { return r.now }
		for i, tc := range []string{"there", "deleted elsewhere", "deleted by Ether", "unfinished, deleted by Ether", "said to be gone and still listed", "not readable"} {
			t.Run(tc, func(t *testing.T) {
				r.now = r.now.Add(time.Hour)
				hash := fmt.Sprintf("%040x", 0xc00+i)
				it := &restoredItem{id: fmt.Sprint(900 + i), hash: hash, state: r.word(true), selected: "1"}
				if strings.HasPrefix(tc, "unfinished") {
					it.state = r.word(false)
				}
				r.items, r.adds, r.itemAnswer = []*restoredItem{it}, 0, nil
				run := r.mustBegin()
				run.Close()
				lists := r.lists
				want, adds, relists := RestorePresent, 0, false
				switch tc {
				case "deleted elsewhere", "deleted by Ether", "unfinished, deleted by Ether":
					if r.items = nil; tc != "deleted elsewhere" {
						r.Service.deletes.Add(1)
					}
					want, adds, relists = RestoreAdded, 1, true
				case "said to be gone and still listed":
					r.itemAnswer, want, relists = func(string) (int, string) { return r.goneAnswer() }, RestoreUnclear, true
				case "not readable":
					r.itemAnswer, want = func(string) (int, string) { return 502, "" }, RestoreSkipped
				}
				next := r.goOn(run.Listing())
				got, reason, stop := next.Restore(hash, "name", true)
				next.Close()
				if got != want || r.adds != adds || (r.lists > lists) != relists || (stop != nil) != (want == RestoreSkipped) || want == RestoreSkipped && !got.OpenAfter(stop) {
					t.Fatalf("%s %v %v, %d adds, %d listings", got, reason, stop, r.adds, r.lists-lists)
				}
			})
		}
	})
}

// Everything that allows an add is asked again after its claim is stored:
// what changed while it waited stops it, and nothing is sent.
func TestRestoreLastLook(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		for i, tc := range []struct {
			name string
			set  func(hash string) (undo func())
			want RestoreOutcome
			stop error
		}{
			{"known as private by now", func(hash string) func() {
				core.NotePrivateHashes(t.Context(), []string{hash})
				return core.ForgetPrivateHashes
			}, RestorePrivate, nil},
			{"downloads switched off", func(string) func() {
				cfg := r.Service.Config()
				off := cfg
				off.CachedOnly = true
				r.Service.cfg = off
				return func() { r.Service.cfg = cfg }
			}, RestoreSkipped, ErrRestoreDownloads},
			{"sent through a login added since", func(hash string) func() {
				if _, err := r.db.Exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,sent_at) VALUES(?,'new',?,'new login',?,?,'play',?,?)`,
					newClaimID(), r.kind, hash, claimTestInstall, claimSent, time.Now().Add(time.Hour).UnixMilli()); err != nil {
					t.Fatal(err)
				}
				return func() {}
			}, RestoreAsked, nil},
			{"being acquired through another login", func(hash string) func() {
				end, err := r.beginAcquire(t.Context(), r.kind, hash)
				if err != nil {
					t.Fatal(err)
				}
				return end
			}, RestoreSkipped, errRestoreTaken},
			{"unchanged", func(string) func() { return func() {} }, RestoreAdded, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.stop == ErrRestoreDownloads && r.kind == config.DebridTorBox {
					t.Skip("only cached content is asked for")
				}
				hash, adds := fmt.Sprintf("%040x", 0xd00+i), r.adds
				old := restoreClaimTimers
				defer func() { restoreClaimTimers = old }()
				undo := func() {}
				restoreClaimTimers = func() (<-chan time.Time, <-chan time.Time, func()) { // the claim is on its way
					undo = tc.set(hash)
					return old()
				}
				run := r.mustBegin()
				got, reason, stop := run.Restore(hash, "name", true)
				undo()
				run.Close()
				if sent := r.adds - adds; got != tc.want || !errors.Is(stop, tc.stop) || (sent == 1) != (tc.want == RestoreAdded) {
					t.Fatalf("%s %v %v, %d adds", got, reason, stop, sent)
				}
				flushClaims(t, r.claims)
				var state string
				if err := r.db.QueryRow(`SELECT state FROM debrid_claims WHERE info_hash=? AND purpose=?`, hash, purposeAccountRestore).Scan(&state); err != nil || (state == claimNotAdded) != (tc.want != RestoreAdded) {
					t.Fatalf("claim %q %v", state, err)
				}
			})
		}
	})
}

// A Play that takes the torrent over before the add leaves makes the row
// wait. It is not refused.
func TestRestoreTakenByPlay(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		for _, seen := range []bool{true, false} { // whether the add sees the Play before it would leave
			hash := fmt.Sprintf("%040x", 0xe00+len(r.items))
			r.now = r.now.Add(time.Hour)
			adds := r.adds
			e := r.entryByID("account")
			old := restoreClaimTimers
			defer func() { restoreClaimTimers = old }()
			var play *hashOwner
			restoreClaimTimers = func() (<-chan time.Time, <-chan time.Time, func()) {
				restoreClaimTimers = old
				var err error
				if !seen {
					_, play, err = e.api.lockHash(core.WithExplicitPlay(t.Context()), strings.Repeat("e", 40))
					play.p.mu.Lock()
					delete(play.p.acquiring, play.hash)
					play.hash = hash
					play.p.acquiring[hash] = play
					play.p.mu.Unlock()
				} else {
					_, play, err = e.api.lockHash(core.WithExplicitPlay(t.Context()), hash)
				}
				if err != nil {
					t.Error(err)
				}
				return old()
			}
			run := r.mustBegin()
			got, reason, stop := run.Restore(hash, "name", true)
			if _, waits := RestoreGoesOn(stop, r.now); got != RestoreSkipped || !got.OpenAfter(stop) || !waits || reason == nil || r.adds != adds || !seen && !errors.Is(stop, core.ErrBudgetExhausted) {
				t.Fatalf("%s %v %v, %d adds", got, reason, stop, r.adds)
			}
			play.release()
			run.Close()
			flushClaims(t, r.claims)
			r.now = r.now.Add(time.Hour)
			next := r.goOn(run.Listing())
			if got, reason, stop := next.Restore(hash, "name", true); got != RestoreAdded || stop != nil || r.adds != adds+1 {
				t.Fatalf("next run: %s %v %v, %d adds", got, reason, stop, r.adds)
			}
			next.Close()
		}
	})
}

// A torrent whose files were refused together is not replaced by one of
// them, at the first selection and at a later one.
func TestRestoreBlockedFolder(t *testing.T) {
	for name, files := range map[string][]string{
		"no main video": {"a.iso", "readme.txt"},
		"a pack":        {"Show.S01E01.mkv", "Show.S01E02.mkv", "Show.S01E03.mkv"},
	} {
		for _, other := range []bool{false, true} { // one of the others alone is refused
			t.Run(fmt.Sprintf("%s/one of the others %t", name, other), func(t *testing.T) {
				r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
				r.files, r.blocked = files, !other
				if other {
					r.blockedFile = "2"
				}
				for i, later := range []bool{false, true} {
					run := r.mustBegin()
					got, reason, stop := run.Restore(restoreHash, "name", true)
					if got != RestoreUnfinished || !errors.Is(reason, ErrBlockedFile) || stop != nil || r.selections != i+1 || r.adds != 1 || r.items[0].selected != "" {
						t.Errorf("later %t: %s %v %v, %d selections of %q, %d adds", later, got, reason, stop, r.selections, r.items[0].selected, r.adds)
					}
					run.Close()
					flushClaims(t, r.claims)
				}
			})
		}
	}
}

// An item is there in part when a file is not selected that a restore would
// have asked for. Files nobody asks for do not count, and what cannot be
// told stays present.
func TestRestoreInPart(t *testing.T) {
	pack := []string{"Show.S01E01.mkv", "Show.S01E02.mkv", "Show.S01E03.mkv", "Show.nfo", "Sample/show-sample.mkv"}
	folder := []string{"a.iso", "readme.txt"}
	unread := func(row string) (int, string) {
		return 200, strings.Replace(row, `"files":[`, `"files":[null,`, 1)
	}
	for _, tc := range []struct {
		name     string
		files    []string
		selected []string // of each copy
		answer   func(string) (int, string)
		want     RestoreOutcome
	}{
		{"the pack", pack, []string{"1,2,3"}, nil, RestorePresent},
		{"every file", pack, []string{"1,2,3,4,5"}, nil, RestorePresent},
		{"one episode", pack, []string{"1"}, nil, RestorePartial},
		{"one episode less", pack, []string{"1,3,4,5"}, nil, RestorePartial},
		{"no main video, whole", folder, []string{"1,2"}, nil, RestorePresent},
		{"no main video, one file", folder, []string{"1"}, nil, RestorePartial},
		{"no selection said", pack, []string{""}, nil, RestorePresent},
		{"files not readable", pack, []string{"1"}, unread, RestorePresent},
		{"another copy has more", pack, []string{"1", "1,2,3"}, nil, RestorePresent},
	} {
		for _, own := range []bool{false, true} { // a restore's own item, whose files somebody else chose
			t.Run(fmt.Sprintf("%s/own %t", tc.name, own), func(t *testing.T) {
				r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
				r.files = tc.files
				var listing *RestoreListing
				if own {
					if len(tc.selected) > 1 {
						t.Skip("one item")
					}
					r.converting = true
					run := r.mustBegin()
					if got, _, stop := run.Restore(restoreHash, "name", true); got != RestoreChoosing || stop != nil {
						t.Fatal(got, stop)
					}
					run.Close()
					flushClaims(t, r.claims)
					listing, r.converting = run.Listing(), false
					r.items[0].state, r.items[0].selected = r.word(true), tc.selected[0]
				} else {
					for i, selected := range tc.selected {
						r.items = append(r.items, &restoredItem{id: fmt.Sprint(900 + i), hash: restoreHash, state: r.word(true), selected: selected})
					}
				}
				adds := r.adds
				r.itemAnswer = tc.answer
				run := r.goOn(listing)
				got, reason, stop := run.Restore(restoreHash, "name", true)
				want := tc.want
				if own && want == RestorePresent {
					want = RestoreAdded
				}
				if got != want || errors.Is(reason, ErrRestorePartial) != (want == RestorePartial) || (reason == nil) != (want != RestorePartial) || stop != nil || got.OpenAfter(stop) {
					t.Errorf("%s %v %v, want %s", got, reason, stop, want)
				}
				if r.adds != adds || r.selections+r.deletes != 0 {
					t.Errorf("%d adds, %d selections, %d deletes", r.adds-adds, r.selections, r.deletes)
				}
			})
		}
	}
}

// What an account lists and is not finished is said as it is, and nothing
// of it is touched.
func TestRestoreListedStates(t *testing.T) {
	r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
	hash := func(i int) string { return fmt.Sprintf("%040x", 0xb00+i) }
	table := []struct {
		states []string
		action RestoreAction
		want   RestoreOutcome
	}{
		{[]string{"downloaded"}, RestoreActPresent, RestorePresent},
		{[]string{"waiting_files_selection"}, RestoreActWaiting, RestoreWaiting},
		{[]string{"downloading"}, RestoreActDownloading, RestoreUnfinished},
		{[]string{"queued"}, RestoreActDownloading, RestoreUnfinished},
		{[]string{"magnet_conversion"}, RestoreActDownloading, RestoreUnfinished},
		{[]string{"dead"}, RestoreActFailed, RestoreFailed},
		{[]string{"dead", "downloaded"}, RestoreActPresent, RestorePresent},
		{[]string{"downloaded", "downloading"}, RestoreActPresent, RestorePresent},
		{[]string{"new_state"}, RestoreActUnknown, RestoreUnfinished},
	}
	for i, tc := range table {
		for j, state := range tc.states {
			r.items = append(r.items, &restoredItem{id: fmt.Sprint(700 + 10*i + j), hash: hash(i), state: state, selected: "1"})
		}
	}
	// A claim of a Play for the same item is not the restore's.
	if _, err := r.db.Exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,lane,purpose,state,origin,proof,item_kind,item_id,sent_at) VALUES('c','account',?,?,?,?,'keep-add',?,?,?,?,?,'710',1)`,
		r.kind, r.entryByID("account").accountFP(), hash(1), claimTestInstall, purposeTrial, claimAcked, originCreated, proofStrong, itemTorrent); err != nil {
		t.Fatal(err)
	}
	actions, err := r.RestoreActions(t.Context(), r.ObserveKeepAccount(t.Context(), "account", obsClock))
	if err != nil {
		t.Fatal(err)
	}
	run := r.mustBegin()
	for i, tc := range table {
		got, reason, stop := run.Restore(hash(i), "name", true)
		if actions[hash(i)] != tc.action || got != tc.want || (reason == nil) != (tc.want == RestorePresent) || stop != nil {
			t.Errorf("%v: action %q, %s %v %v", tc.states, actions[hash(i)], got, reason, stop)
		}
	}
	if r.adds+r.selections+r.deletes != 0 {
		t.Errorf("%d adds, %d selections, %d deletes", r.adds, r.selections, r.deletes)
	}
}

// An item that ended because it is too large has failed like any other.
func TestRestoreTooLarge(t *testing.T) {
	r := newRestoreRig(t, store.OpenTest(t), config.DebridAllDebrid)
	r.items = []*restoredItem{{id: "700", hash: restoreHash, state: fmt.Sprint(adStatusTooLarge)}}
	actions, err := r.RestoreActions(t.Context(), r.ObserveKeepAccount(t.Context(), "account", obsClock))
	if err != nil || actions[restoreHash] != RestoreActFailed {
		t.Errorf("action %q, %v", actions[restoreHash], err)
	}
	run := r.mustBegin()
	if got, reason, stop := run.Restore(restoreHash, "name", true); got != RestoreFailed || reason == nil || stop != nil || r.adds != 0 {
		t.Errorf("listed: %s %v %v, %d adds", got, reason, stop, r.adds)
	}
	r.onAdd = func(hash string) (int, string) {
		r.items = append(r.items, &restoredItem{id: "701", hash: hash, state: fmt.Sprint(adStatusTooLarge)})
		return 200, `{"status":"success","data":{"magnets":[{"id":701,"hash":"` + hash + `","ready":false}]}}`
	}
	if got, reason, stop := run.Restore(strings.Repeat("ce", 20), "name", true); got != RestoreFailed || reason == nil || stop != nil || r.adds != 1 {
		t.Errorf("added: %s %v %v, %d adds", got, reason, stop, r.adds)
	}
}

// A listing that contradicts itself about an item says only that it is there: the item is
// asked for itself.
func TestRestoreContradictedRow(t *testing.T) {
	r := newRestoreRig(t, store.OpenTest(t), config.DebridTorBox)
	r.items = []*restoredItem{{id: "700", hash: restoreHash, state: "downloading"}}
	o := r.ObserveKeepAccount(t.Context(), "account", obsClock)
	if len(o.Rows) != 1 {
		t.Fatalf("%+v", o)
	}
	o.contradicted = map[keepRowKey]bool{{ObservedTorrent, "700"}: true}
	if actions, err := r.RestoreActions(t.Context(), o); err != nil || actions[restoreHash] != RestoreActUnknown {
		t.Errorf("action %q, %v", actions[restoreHash], err)
	}
	run := r.mustBegin()
	run.Restore(strings.Repeat("ce", 20), "another", true) // reads the listing
	r.items[0].state, r.adds = "cached", 0
	run.listing.items = listedRows(o)
	if got, reason, stop := run.Restore(restoreHash, "name", true); got != RestorePresent || stop != nil || r.adds != 0 {
		t.Errorf("%s %v %v, %d adds", got, reason, stop, r.adds)
	}
}

// An item of somebody else whose state the listing does not know is looked at and left
// as it is: this restore neither added it nor chooses its files, also when the look
// gets no answer at first.
func TestRestoreUnknownStateOfAnothersItem(t *testing.T) {
	for _, tc := range []struct {
		name, kind, state string
		converting        bool
		want              RestoreOutcome
		reason            error
	}{
		{"finished", config.DebridRealDebrid, "downloaded", false, RestorePresent, nil},
		{"waits for its files", config.DebridRealDebrid, "waiting_files_selection", false, RestoreWaiting, errRestoreNotOurs},
		{"is read by the provider", config.DebridRealDebrid, "waiting_files_selection", true, RestoreUnfinished, errRestoreUnfinished},
		{"finished", config.DebridTorBox, "cached", false, RestorePresent, nil},
	} {
		for _, first := range []int{0, 429, 404} { // the status of the first look, 0 none
			t.Run(fmt.Sprint(tc.kind, " ", tc.name, " ", first), func(t *testing.T) {
				r := newRestoreRig(t, store.OpenTest(t), tc.kind)
				r.items = []*restoredItem{{id: "700", hash: restoreHash, state: tc.state, selected: "1"}}
				r.converting = tc.converting
				run := r.mustBegin()
				run.Restore(strings.Repeat("ce", 20), "another", true) // reads the listing
				r.adds, r.selections = 0, 0
				run.listing.items = map[string]ObservedItem{restoreHash: {Kind: ObservedTorrent, Hash: restoreHash, ID: "700", State: ObservedUnknown}}
				if first != 0 {
					r.itemAnswer = func(string) (int, string) { return first, "" }
					got, reason, stop := run.Restore(restoreHash, "name", true)
					if want := map[int]RestoreOutcome{429: RestoreSkipped, 404: RestoreUnclear}[first]; got != want || reason == nil || got.OpenAfter(stop) != (first == 429) || run.listing.unread[restoreHash] {
						t.Errorf("without an answer: %s %v %v", got, reason, stop)
					}
					r.itemAnswer = nil
					run.Close()
					r.now = r.now.Add(time.Hour) // the pause is over
					run = r.mustBegin()
					run.Restore(strings.Repeat("ce", 20), "another", true)
					r.adds, r.selections = 0, 0
					run.listing.items = map[string]ObservedItem{restoreHash: {Kind: ObservedTorrent, Hash: restoreHash, ID: "700", State: ObservedUnknown}}
				}
				if got, reason, stop := run.Restore(restoreHash, "name", true); got != tc.want || !errors.Is(reason, tc.reason) || stop != nil || r.adds+r.selections != 0 {
					t.Errorf("%s %v %v, %d adds, %d selections", got, reason, stop, r.adds, r.selections)
				}
			})
		}
	}
}

// One that TorBox has in its queue is asked for there: its list of torrents lacks it.
func TestRestoreUnknownStateOfAQueuedItem(t *testing.T) {
	r := newRestoreRig(t, store.OpenTest(t), config.DebridTorBox)
	r.otherQueue = `{"id":700,"type":"torrent","hash":"` + restoreHash + `","name":"name"}`
	run := r.mustBegin()
	run.Restore(strings.Repeat("ce", 20), "another", true) // reads the listing
	r.adds = 0
	row := run.listing.items[restoreHash]
	if row.Kind != ObservedQueue {
		t.Fatalf("%+v", row)
	}
	row.State = ObservedUnknown
	run.listing.items[restoreHash] = row
	if got, reason, stop := run.Restore(restoreHash, "name", true); got != RestoreUnfinished || stop != nil || r.adds != 0 || run.listing.items[restoreHash].Kind != ObservedQueue {
		t.Errorf("%s %v %v, %d adds, %+v", got, reason, stop, r.adds, run.listing.items[restoreHash])
	}
}

// Without a main video the item is wanted whole, but only of a list that is complete.
func TestRestoreChoosesOfAWholeList(t *testing.T) {
	files := []File{{ID: "1", Path: "a.iso"}, {ID: "2"}}
	for _, err := range []error{errNoVideo, fmt.Errorf("x: %w", ErrFilesIncomplete)} {
		ticket := &keepTicket{}
		f, got := ticket.chooseRestored(func([]File) (File, error) { return File{}, err })(files)
		if whole := err == errNoVideo; ticket.wantsEveryFile() != whole || (got == nil) != whole || whole != (f.ID == "1") {
			t.Errorf("%v: %+v %v, every file %t", err, f, got, ticket.wantsEveryFile())
		}
	}
}

// The provider says that it has the torrent already. A new listing then says
// under which item; when none does, the row is unclear and the run goes on.
// Neither says that the provider does not have it.
func TestRestoreAlreadyThere(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string // of the item that is there; "" is on no listing
		want  RestoreOutcome
	}{
		{"finished", "cached", RestorePresent},
		{"downloading", "downloading", RestoreUnfinished},
		{"on no listing", "", RestoreUnclear},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRestoreRig(t, store.OpenTest(t), config.DebridTorBox)
			run := r.mustBegin()
			r.onAdd = func(hash string) (int, string) {
				if tc.state != "" {
					r.items = []*restoredItem{{id: "900", hash: hash, state: tc.state}}
				}
				return 400, `{"success":false,"error":"DUPLICATE_ITEM","detail":"exists","data":null}`
			}
			got, reason, stop := run.Restore(restoreHash, "name", true)
			if got != tc.want || (reason == nil) != (got == RestorePresent) || stop != nil || r.adds != 1 {
				t.Fatalf("%s, reason %v, stop %v, %d adds", got, reason, stop, r.adds)
			}
			run.Close()
			// The answer is remembered, and is no wait of the account's.
			if tc.want == RestoreUnclear {
				tc.want = RestoreAsked // until a later listing
			}
			if got, reason, stop := r.mustBegin().Restore(restoreHash, "name", true); got != tc.want || stop != nil || r.adds != 1 {
				t.Errorf("again %s, reason %v, stop %v, %d adds", got, reason, stop, r.adds)
			}
		})
	}
}

// Real-Debrid and AllDebrid download what is no longer cached. With the
// server's downloads off nothing is sent there without the agreement, also
// when they go off during a run.
func TestRestoreAgreement(t *testing.T) {
	for _, kind := range restoreKinds {
		for _, off := range []bool{false, true} {
			for _, agreed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/downloads off %t/agreed %t", kind, off, agreed), func(t *testing.T) {
					r := &restoreRig{t: t, db: store.OpenTest(t), kind: kind, user: "owner", files: []string{"Film.mkv"}, now: obsTime, agreed: agreed, cachedOnly: off}
					r.start()
					if got := r.RestoreMayDownload("account"); got != (kind != config.DebridTorBox) {
						t.Errorf("may download: %t", got)
					}
					free := kind == config.DebridTorBox || !off || agreed
					run, err := r.begin(t.Context())
					if !free {
						if !errors.Is(err, ErrRestoreDownloads) || r.lists+r.users+r.adds != 0 {
							t.Fatalf("%v, %d requests", err, r.lists+r.users+r.adds)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					defer run.Close()
					r.onUser = func() {
						r.mu.Lock()
						r.cfg.CachedOnly = true
						r.mu.Unlock()
					}
					free = kind == config.DebridTorBox || agreed
					got, reason, stop := run.Restore(restoreHash, "name", true)
					if free && (got != RestoreAdded || r.adds != 1) || !free && (got != RestoreSkipped || !errors.Is(stop, ErrRestoreDownloads) || r.adds != 0) {
						t.Errorf("%s %v %v, %d adds", got, reason, stop, r.adds)
					}
				})
			}
		}
	}
}

// A torrent known as private, in any place Ether keeps that, is not sent,
// also when it becomes known only between the first look and the send.
func TestRestorePrivate(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		note := func(hash string) { core.NotePrivateHashes(t.Context(), []string{hash}) }
		exec := func(q string, args ...any) {
			if _, err := r.db.Exec(q, args...); err != nil {
				t.Error(err)
			}
		}
		for i, tc := range []struct {
			name         string
			before, late func(hash string)
		}{
			{"seen", note, nil},
			{"in the vault", func(hash string) {
				exec(`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,'torrent','','',0,0,0,0,0,0,'',0,0,0,'','',1,1,1,'','{}')`, "bt:"+hash)
			}, nil},
			{"in a stored descriptor", func(hash string) {
				exec(`INSERT INTO debrid_payloads VALUES(?,?,1)`, hash, string(Payload{Key: hash, InfoHash: hash, Private: true, Size: 1}.Encode()))
			}, nil},
			{"seen before the send", nil, note},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hash := fmt.Sprintf("%040x", 0xa00+i)
				if tc.before != nil {
					tc.before(hash)
				}
				run := r.mustBegin()
				defer run.Close()
				if tc.late != nil {
					r.onUser = func() { tc.late(hash) }
				}
				got, reason, stop := run.Restore(hash, "name", true)
				if got != RestorePrivate || !errors.Is(reason, ErrRestorePrivate) || stop != nil || r.adds != 0 || run.Sent() != 0 {
					t.Errorf("%s %v %v, %d adds", got, reason, stop, r.adds)
				}
			})
		}
		r.onUser = nil
		run := r.mustBegin()
		if got, reason, stop := run.Restore(restoreHash, "name", true); got != RestoreAdded {
			t.Errorf("a torrent not known as private: %s %v %v", got, reason, stop)
		}
	})
}

// A row's own failure leaves the run going; an answer about the account
// ends it.
func TestRestoreRowFailures(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		run := r.mustBegin()
		if got, reason, stop := run.Restore(strings.Repeat("aa", 20), "Setup.exe", true); got != RestoreRefused || !errors.Is(reason, core.ErrReleaseRejected) || stop != nil || r.adds != 0 {
			t.Errorf("executable name: %s %v %v", got, reason, stop)
		}
		if got, reason, stop := run.Restore(restoreHash, "name", true); got != RestoreAdded || stop != nil {
			t.Errorf("the next row: %s %v %v", got, reason, stop)
		}
		r.onAdd = func(string) (int, string) { return 429, `{}` }
		r.now = r.now.Add(time.Minute)
		if _, _, stop := run.Restore(strings.Repeat("ac", 20), "name", true); stop == nil {
			t.Error("a throttle did not end the run")
		}
	})
}

// Other content on the account cannot be the item we want and blocks no
// restore. A row whose kind or hash cannot be read may be it: nothing is
// sent.
func TestRestoreBesideOtherContent(t *testing.T) {
	v2 := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, list, queue string
		sent              bool
		kind              string // TorBox when empty
	}{
		{"v2 torrent", `{"id":"X2","hash":"` + v2 + `","status":"downloaded"}`, "", true, config.DebridRealDebrid},
		{"torrent without a hash", `{"id":"X2","status":"downloaded"}`, "", false, config.DebridRealDebrid},
		{"unreadable hash", `{"id":"X2","hash":"` + strings.Repeat("z", 64) + `","status":"downloaded"}`, "", false, config.DebridRealDebrid},
		{"v2 torrent", `{"id":2,"hash":"` + v2 + `","statusCode":4}`, "", true, config.DebridAllDebrid},
		{"torrent without a hash", `{"id":2,"statusCode":4}`, "", false, config.DebridAllDebrid},
		{"unreadable hash", `{"id":2,"hash":"` + strings.Repeat("z", 64) + `","statusCode":4}`, "", false, config.DebridAllDebrid},
		{"Usenet entry", "", `{"id":1,"type":"usenet"}`, true, ""},
		{"v2 torrent", `{"id":2,"hash":"` + v2 + `","download_state":"cached","download_present":true,"download_finished":true}`, "", true, ""},
		{"both", `{"id":2,"hash":"` + v2 + `","download_state":"cached","download_present":true,"download_finished":true}`, `{"id":1,"type":"usenet"}`, true, ""},
		{"queued v2 torrent", "", `{"id":1,"type":"torrent","hash":"` + v2 + `"}`, true, ""},
		{"entry without a kind", "", `{"id":1}`, false, ""},
		{"unreadable kind", "", `{"id":1,"type":5}`, false, ""},
		{"torrent without a hash", `{"id":2,"download_state":"cached"}`, "", false, ""},
		{"unreadable hash", `{"id":2,"hash":"` + strings.Repeat("z", 64) + `","download_state":"cached"}`, "", false, ""},
		{"null row", `null`, "", false, ""},
	} {
		kind := cmp.Or(tc.kind, config.DebridTorBox)
		t.Run(kind+" "+tc.name, func(t *testing.T) {
			r := newRestoreRig(t, store.OpenTest(t), kind)
			r.otherList, r.otherQueue = tc.list, tc.queue
			run, err := r.begin(t.Context())
			if !tc.sent {
				if !errors.Is(err, ErrListIncomplete) || r.adds != 0 {
					t.Fatalf("%v, %d adds", err, r.adds)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer run.Close()
			if got, reason, stop := run.Restore(restoreHash, "name", true); got != RestoreAdded || r.adds != 1 || run.Sent() != 1 {
				t.Errorf("%s %v %v, %d adds", got, reason, stop, r.adds)
			}
		})
	}
}

// The provider's real pace: the second add is held, not sent and not
// decided, and the error says when it may go.
func TestRestorePaced(t *testing.T) {
	r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
	r.entryByID("account").api.now = func() time.Time { return r.now }
	run := r.mustBegin()
	if got, reason, stop := run.Restore(restoreHash, "name", true); got != RestoreAdded || run.Sent() != 1 {
		t.Fatal(got, reason, stop)
	}
	next := strings.Repeat("b", 40)
	got, reason, stop := run.Restore(next, "name", true)
	if got != RestoreSkipped || run.Sent() != 1 || r.adds != 1 {
		t.Fatalf("%s %v %v, %d adds", got, reason, stop, r.adds)
	}
	at, ok := RestoreGoesOn(stop, r.now)
	if wait := at.Sub(r.now); !ok || wait != defaultRDAddSpacing {
		t.Fatalf("goes on in %s, %t: %v", wait, ok, stop)
	}
}

func TestRestoreGoesOn(t *testing.T) {
	now := time.Unix(2000000000, 0)
	for _, tc := range []struct {
		err  error
		want time.Duration // 0: no wait
	}{
		{&core.SourceCooldownError{Until: now.Add(20 * time.Second), Cause: ErrRateLimited}, 20 * time.Second},
		{fmt.Errorf("x: %w", &core.SourceCooldownError{Until: now.Add(time.Hour), Cause: errKeepPaced}), time.Hour},
		{&rateLimitError{retryAfter: 7 * time.Second}, 7 * time.Second},
		{core.ErrDebridAddPaced, RestoreRetry},
		{errKeepPlayWaiting, RestoreRetry},
		{ErrAuth, 0}, {ErrRestoreAccount, 0}, {ErrListIncomplete, 0}, {errRestoreRecord, 0}, {core.ErrStoredLimit, 0}, {nil, 0},
	} {
		at, ok := RestoreGoesOn(tc.err, now)
		if ok != (tc.want > 0) || ok && !at.Equal(now.Add(tc.want)) {
			t.Errorf("%v: %v %t, want %v", tc.err, at.Sub(now), ok, tc.want)
		}
	}
}

// An obstacle of the provider or of this server, met before anything was
// sent, says nothing about the row: the run waits and the next one goes on
// with it.
func TestRestoreWaitsForObstacles(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		for i, tc := range []struct {
			name string
			set  func(on bool)
		}{
			{"provider paused", func(on bool) {
				e := r.entryByID("account")
				e.mu.Lock()
				defer e.mu.Unlock()
				e.state, e.lastError, e.until = "degraded", "x", time.Time{}
				if on {
					e.until = r.now.Add(time.Minute)
				}
			}},
			{"no answer to a read of the add's", func(on bool) { r.noReads = on }},
			{"the add's own list in part", func(on bool) { r.cut = on }},
			{"an unreadable row in the add's own list", func(on bool) {
				r.otherList = map[bool]string{true: `{"id":"9","hash":7,"status":"downloaded","statusCode":4}`}[on]
			}},
			{"no answer about the account", func(on bool) { r.userStatus = map[bool]int{true: 502}[on] }},
			{"account rate limited", func(on bool) { r.userStatus = map[bool]int{true: 429}[on] }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if strings.Contains(tc.name, "the add's") && r.kind == config.DebridTorBox {
					t.Skip("an add there reads nothing first")
				}
				if strings.HasPrefix(tc.name, "an unreadable row") && r.kind == config.DebridRealDebrid {
					t.Skip("an add there passes by a row it cannot read, beside one it can")
				}
				r.t = t
				r.Service.Close()
				r.start()
				run := r.mustBegin()
				hash, adds := fmt.Sprintf("%040x", 700+i), r.adds
				if strings.Contains(tc.name, "the add's") {
					r.now = r.now.Add(keepPageLife) // an add asks for the newest page again
				}
				tc.set(true)
				got, reason, stop := run.Restore(hash, "name", true)
				at, waits := RestoreGoesOn(stop, r.now)
				if got != RestoreSkipped || !got.OpenAfter(stop) || !waits || !at.After(r.now) || r.adds != adds {
					t.Fatalf("%s, reason %v, stop %v, on at %v (%t), %d adds", got, reason, stop, at, waits, r.adds-adds)
				}
				run.Close()
				tc.set(false)
				r.Service.Close()
				r.start()
				if got, reason, stop := r.mustBegin().Restore(hash, "name", true); got != RestoreAdded || stop != nil {
					t.Fatalf("afterwards %s, %v, %v", got, reason, stop)
				}
			})
		}
	})
}

// An account that answers an add with a limit has not decided its row. Whether the add
// was taken shows in a listing that is read later: then it is there, or it is sent again.
func TestRestoreAskedAgain(t *testing.T) {
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		r.entryByID("account").api.now = func() time.Time { return r.now }
		for i, taken := range []bool{false, true} {
			hash, adds := fmt.Sprintf("%040x", 0xe00+i), r.adds
			r.now = r.now.Add(time.Hour)
			r.onAdd = func(string) (int, string) { return 429, `{}` }
			run := r.mustBegin()
			got, reason, stop := run.Restore(hash, "name", true)
			if _, waits := RestoreGoesOn(stop, r.now); got != RestoreAsked || !got.OpenAfter(nil) || reason == nil || !waits || r.adds != adds+1 || run.Sent() != 0 {
				t.Fatalf("limited: %s, %v, %v, %d adds, sent %d", got, reason, stop, r.adds-adds, run.Sent())
			}
			run.Close()
			flushClaims(t, r.claims)
			r.onAdd = nil
			// The claims carry the database's clock.
			if _, err := r.db.Exec(`UPDATE debrid_claims SET sent_at=? WHERE info_hash=?`, r.now.UnixMilli(), hash); err != nil {
				t.Fatal(err)
			}
			if taken {
				r.items = append(r.items, &restoredItem{id: fmt.Sprint(950 + i), hash: hash, state: r.word(true), selected: "1"})
			}
			listing, lists := run.Listing(), r.lists
			for _, wait := range []time.Duration{keepSendWindow - time.Minute, 2 * time.Minute} {
				r.now = r.now.Add(wait)
				run = r.goOn(listing)
				got, reason, stop = run.Restore(hash, "name", true)
				listing = run.Listing()
				run.Close()
				if wait > 2*time.Minute-1 && r.lists > lists {
					break
				}
				if got != RestoreAsked || stop != nil || r.adds != adds+1 {
					t.Fatalf("too early: %s, %v, %v, %d adds", got, reason, stop, r.adds-adds)
				}
			}
			want, sent := RestoreAdded, 2
			if taken {
				want, sent = RestorePresent, 1
			}
			if got != want || stop != nil || r.adds != adds+sent || r.lists == lists {
				t.Errorf("taken %t: %s, %v, %v, %d adds, %d listings", taken, got, reason, stop, r.adds-adds, r.lists-lists)
			}
		}
	})
}

// What an add that sent nothing comes to. Only an answer about the torrent
// decides its row. Everything else leaves it open and ends the run: to go on
// by itself after a wait, or with an error the owner sees.
//
// Every error the package declares has a place here. One the add path can
// return belongs in unsent; the others are named in elsewhere.
func TestRestoreUnsent(t *testing.T) {
	const waits, stops = "waits", "stops"
	closed := func(o RestoreOutcome) string { return string(o) }
	unavailable, refused, private, unclear := closed(RestoreUnavailable), closed(RestoreRefused), closed(RestorePrivate), closed(RestoreUnclear)
	const asked = "asked"
	unsent := map[string]struct {
		err  error
		want string
	}{
		// About the torrent.
		"ErrAddRefused":           {ErrAddRefused, unavailable},
		"ErrBlocked":              {ErrBlocked, unavailable},
		"ErrBlockedHash":          {ErrBlockedHash, unavailable},
		"ErrBlockedFile":          {ErrBlockedFile, unavailable},
		"ErrTooLarge":             {ErrTooLarge, unavailable},
		"errKeepMarked":           {errKeepMarked, unavailable},
		"errKeepRDDeclined":       {errKeepRDDeclined, unavailable},
		"errRDAddBlockedRecorded": {errRDAddBlockedRecorded, unavailable},
		"errNotCachedElsewhere":   {errNotCachedElsewhere, unavailable},
		"errProviderZipped":       {errProviderZipped, unavailable},
		"errAddNameSkipped":       {errAddNameSkipped, unavailable},
		"ErrRestorePrivate":       {ErrRestorePrivate, private},
		"core.ErrNotCached":       {core.ErrNotCached, unavailable},
		"core.ErrReleaseRejected": {core.ErrReleaseRejected, refused},
		"core.ErrPrivateUncached": {core.ErrPrivateUncached, private},
		"errKeepPrivate":          {errKeepPrivate, private},
		"errKeepPrivateSelect":    {errKeepPrivateSelect, private},
		"errItemEnded":            {errItemEnded, unavailable},
		// The account has it, and no listing showed it.
		"errKeepHeld":            {errKeepHeld, unclear},
		"errKeepHeld until then": {&core.SourceCooldownError{Until: time.Unix(2000000000, 0), Cause: errKeepHeld}, unclear},
		// An add of the torrent may be out.
		"errKeepUnconfirmed":   {errKeepUnconfirmed, asked},
		"errRDAddUnconfirmed":  {errRDAddUnconfirmed, asked},
		"errRestoreSentLately": {errRestoreSentLately, asked},
		// Unread, or not possible now.
		"ErrListIncomplete":         {ErrListIncomplete, waits},
		"errListUnsettled":          {errListUnsettled, waits},
		"errRDListCountMissing":     {errRDListCountMissing, waits},
		"errRDListUnknown":          {errRDListUnknown, waits},
		"errKeepLookupAnswer":       {errKeepLookupAnswer, waits},
		"ErrTransport":              {ErrTransport, waits},
		"ErrTransient":              {ErrTransient, waits},
		"ErrPending":                {ErrPending, waits},
		"errListOpen":               {errListOpen, waits},
		"errKeepRow":                {errKeepRow, waits},
		"errKeepListChanged":        {errKeepListChanged, waits},
		"errRDRowUnread":            {errRDRowUnread, waits},
		"errRDHeadUnread":           {errRDHeadUnread, waits},
		"ErrFilesIncomplete":        {ErrFilesIncomplete, waits},
		"errKeepUnusable":           {errKeepUnusable, waits},
		"errProviderCredentialEcho": {errProviderCredentialEcho, waits},
		"errClaimBusy":              {errClaimBusy, waits},
		"ErrRateLimited":            {ErrRateLimited, waits},
		"ErrDownloadLimit":          {ErrDownloadLimit, waits},
		"errRDAddPaused":            {errRDAddPaused, waits},
		"errBackgroundUndecided":    {errBackgroundUndecided, waits},
		"errKeepPaced":              {errKeepPaced, waits},
		"ErrKeepNoPlace":            {ErrKeepNoPlace, waits},
		"errKeepDownload":           {errKeepDownload, waits},
		"errKeepPlayWaiting":        {errKeepPlayWaiting, waits},
		"errKeepRefusalWait":        {errKeepRefusalWait, waits},
		"errRestoreTaken":           {errRestoreTaken, waits},
		"errBeingRemoved":           {errBeingRemoved, waits},
		"errCleanupBusy":            {errCleanupBusy, waits},
		"entryPausedError":          {&entryPausedError{text: "x"}, waits},
		"errKeepUnproven":           {errKeepUnproven, waits},
		// As it comes from entry.keepPaused.
		"errKeepAccountPaused":      {&core.SourceCooldownError{Until: time.Unix(2000000000, 0), Cause: errKeepAccountPaused}, waits},
		"core.ErrDownloadLimit":     {core.ErrDownloadLimit, waits},
		"core.ErrWaitingForSlot":    {core.ErrWaitingForSlot, waits},
		"core.ErrBudgetExhausted":   {core.ErrBudgetExhausted, waits},
		"core.ErrDebridAddPaced":    {core.ErrDebridAddPaced, waits},
		"core.ErrDebridThrottled":   {core.ErrDebridThrottled, waits},
		"core.ErrForegroundOnly":    {core.ErrForegroundOnly, waits},
		"core.ErrSourceUnavailable": {core.ErrSourceUnavailable, waits},
		"a deadline":                {context.DeadlineExceeded, waits},
		// Of the account or this server, until somebody acts.
		"ErrAuth":                 {ErrAuth, stops},
		"errKeepLogin":            {errKeepLogin, stops},
		"errKeepTrialStays":       {errKeepTrialStays, stops},
		"errKeepDownloadOff":      {errKeepDownloadOff, stops},
		"ErrStoredLimit":          {ErrStoredLimit, stops},
		"errAddsPaused":           {errAddsPaused, stops},
		"ErrKeepAddsOff":          {ErrKeepAddsOff, stops},
		"ErrKeepBackupRefused":    {ErrKeepBackupRefused, stops},
		"ErrKeepDenied":           {ErrKeepDenied, stops},
		"ErrKeepInvalid":          {ErrKeepInvalid, stops},
		"ErrKeepSendCap":          {ErrKeepSendCap, stops},
		"ErrKeepUnmeasured":       {ErrKeepUnmeasured, stops},
		"ErrKeepVetoed":           {ErrKeepVetoed, stops},
		"ErrNoProvider":           {ErrNoProvider, stops},
		"ErrUnsupported":          {ErrUnsupported, stops},
		"ErrGone":                 {ErrGone, waits},
		"ErrRestoreAccount":       {ErrRestoreAccount, stops},
		"ErrRestoreDownloads":     {ErrRestoreDownloads, stops},
		"errRestoreRecord":        {errRestoreRecord, stops},
		"errKeepClosed":           {errKeepClosed, stops},
		"errKeepItemFailed":       {errKeepItemFailed, waits},
		"errKeepItemGone":         {errKeepItemGone, waits},
		"errKeepNoClaim":          {errKeepNoClaim, stops},
		"errKeepOtherOp":          {errKeepOtherOp, stops},
		"errKeepSecondAdd":        {errKeepSecondAdd, stops},
		"errKeepUnadmitted":       {errKeepUnadmitted, stops},
		"errKeepUnbound":          {errKeepUnbound, stops},
		"errADList":               {errADList, stops},
		"errRDListBudget":         {errRDListBudget, stops},
		"errAPIResponseTooLarge":  {errAPIResponseTooLarge, stops},
		"errRDHashChanged":        {errRDHashChanged, stops},
		"core.ErrNotAvailable":    {core.ErrNotAvailable, stops},
		"errStoredRows":           {errStoredRows, stops},
		"ErrKeepRecord":           {ErrKeepRecord, stops},
		"an error without a name": {errors.New("x"), stops},
	}
	ofAccount := strings.Fields(`ErrRateLimited ErrDownloadLimit errRDAddPaused errKeepPaced ErrKeepNoPlace errKeepDownload errKeepPlayWaiting errBackgroundUndecided entryPausedError errKeepAccountPaused core.ErrDownloadLimit
		core.ErrDebridAddPaced core.ErrDebridThrottled core.ErrWaitingForSlot core.ErrBudgetExhausted
		ErrAuth ErrStoredLimit errAddsPaused ErrKeepAddsOff
		errBeingRemoved errCleanupBusy errRestoreTaken errKeepClosed errKeepLogin errKeepRefusalWait errKeepTrialStays errKeepDownloadOff errRestoreRecord ErrRestoreAccount ErrRestoreDownloads`)
	elsewhere := strings.Fields(`
		ErrAccountAmbiguous ErrAccountsChanged ErrCleanupBackup ErrCleanupChoice ErrCleanupCluster ErrCleanupImport
		ErrCleanupNoKeep ErrCleanupNotReady ErrCleanupOff ErrCleanupPins ErrCleanupPreview ErrCleanupSlow ErrCleanupUnavailable
		ErrCleanupUnconfirmed ErrCleanupUnknownPin ErrCleanupUnsupported ErrHeldUnavailable ErrPlayCacheDeferred
		ErrProviderMediaRefused ErrRestoreCluster ErrRestoreListing ErrRestorePartial ErrRestoreUnavailable
		ErrTorrentDescriptorDeferred errBodyStalled errClaimAbandoned errClaimDropped errCleanupInUse errCleanupUndecided
		errDeadHostCandidate errDebridgeNoUpstream errDebridgeQuota
		errDuplicateTorrent errFileMissing errFirstByteStalled errHeldAmbiguous errHeldLinkSize errHeldLinkStale
		errHeldNotChosen errHeldNotReady errHeldNotSelected errHeldOtherItem errKeepClaimOther errKeepLinkRefused
		errKeepLookupAccount errKeepLookupID errKeepNoFile errKeepNoSelection errKeepNotChosen errKeepOtherShow errKeepNotQueued errKeepSelectCap
		errKeepSelectOwner errKeepSelectionDownloadOff errLinkExpired errLinkMoved errListNotCounted
		errMalformedProviderLink errMissingContentRange errNoUsableNonVideo errNoVideo errOtherItem errRDGoneListed
		errRDNoLink errRemovalKept errRemovalQuery errRestoreChoice errRestoreConverting errRestoreFailed
		errRestoreNotOurs errRestoreUnfinished errRunCancelled errSelectionMismatch errSpeedDialBusy
		errKeepDead errKeepLeftover errKeepCacheUnread errCloudCache errRemovalTouched errTrialUnread errKeepReadSlow ErrKeepRequestsSpent errServerAsked errServerStillFails
		errStillStays
	`)
	eachRestoreKind(t, func(t *testing.T, r *restoreRig) {
		run := r.mustBegin()
		if got, reason, stop := run.result(RestoreSkipped, nil); !got.OpenAfter(stop) || reason == nil {
			t.Errorf("no error: %s, %v, %v", got, reason, stop)
		}
		for name, tc := range unsent {
			for _, err := range []error{tc.err, fmt.Errorf("x: %w", tc.err), errors.Join(tc.err, errors.New("no refund"))} {
				got, reason, stop := run.result(RestoreSkipped, err)
				_, on := RestoreGoesOn(stop, r.now)
				is := string(got)
				if got == RestoreAsked && stop == nil {
					is = asked
				} else if got.OpenAfter(stop) {
					is = map[bool]string{true: waits, false: stops}[on]
				}
				if is != tc.want || reason == nil || got != RestoreSkipped && stop != nil {
					t.Errorf("%s (%v): %s, stop %v; want %s", name, err, is, stop, tc.want)
				}
				// Of an add that was sent, an answer about the account leaves the row open the
				// same way. Any other closes it: as one about the torrent where the account
				// says that it made nothing, as unclear where it does not.
				account := slices.Contains(ofAccount, name)
				for outcome, other := range map[KeepOutcome]string{KeepRejected: unavailable, KeepUncertain: unclear} {
					if outcome == KeepRejected && unanswered(err) {
						continue // nobody refused it
					}
					want := other
					if account || outcome == KeepRejected && slices.Contains([]string{refused, private, unclear, asked}, tc.want) {
						want = tc.want
					}
					got, reason, stop := run.result(run.outcome(restoreHash, "name", KeepReceipt{Sent: true, Outcome: outcome}, false, err))
					_, on := RestoreGoesOn(stop, r.now)
					is := string(got)
					if got == RestoreAsked && stop == nil {
						is = asked
					} else if got.OpenAfter(stop) {
						is = map[bool]string{true: waits, false: stops}[on]
					}
					if is != want || reason == nil || got == RestoreSkipped && outcome != KeepRejected {
						t.Errorf("sent, %s, %s (%v): %s, stop %v; want %s", outcome, name, err, got, stop, want)
					}
				}
			}
		}
	})
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			vars, ok := d.(*ast.GenDecl)
			if !ok || vars.Tok != token.VAR {
				continue
			}
			for _, spec := range vars.Specs {
				for _, id := range spec.(*ast.ValueSpec).Names {
					if !strings.HasPrefix(id.Name, "Err") && !strings.HasPrefix(id.Name, "err") {
						continue
					}
					if _, ok := unsent[id.Name]; ok == slices.Contains(elsewhere, id.Name) {
						t.Errorf("%s: %s needs one place: in unsent, or in elsewhere when an add never returns it", name, id.Name)
					}
				}
			}
		}
	}
}

// What an account that is left alone says of itself goes to a person: without the key that
// somebody wrote into its name.
func TestPausedNamesNoKey(t *testing.T) {
	const key = "4f8c1b7a9d2e6035"
	e := newEntry(config.DebridProvider{ID: "account", Name: "box " + key, APIKey: key, Enabled: true}, 1)
	now := time.Now()
	e.until, e.addsUntil, e.lastError = now.Add(time.Hour), now.Add(time.Hour), "refused"
	for _, state := range []string{"auth_failed", "backoff", "adds"} {
		e.state = state
		err := e.blocked(now)
		if state == "adds" {
			err = e.addsPaused(now)
		}
		if err == nil || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "box") {
			t.Errorf("%s: %v", state, err)
		}
	}
}

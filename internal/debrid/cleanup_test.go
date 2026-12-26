package debrid

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCleanupAutomaticCannotConfirm(t *testing.T) {
	for _, reason := range []claimReason{reasonUncachedTrial, reasonQueuedTrial, reasonOwnerPress, reasonOwnerConfirmed} {
		a := &claimAttempt{scope: &claimScope{installID: "i", now: func() time.Time { return obsTime }}, itemID: "1", itemKind: itemTorrent, ackCommitted: true}
		sent := false
		snap, err := removeProviderItem(t.Context(), a, reason, "1", true, nil, func(context.Context, string) error { sent = true; return nil })
		if sent || err != nil || snap.key.Veto == "" || snap.deferred {
			t.Fatalf("%s bypassed creation proof", reason)
		}
	}
}

// AllDebrid's last look at the item needs it uncached for every automatic
// removal. Only a claim stored as the owner's needs it finished.
func TestAllDebridRemovalState(t *testing.T) {
	for _, purpose := range []string{purposeTrial, purposeDownload, purposeRestore, "", string(reasonOwnerConfirmed)} {
		for code := -1; code <= 16; code++ {
			deletes := 0
			p := newAllDebrid(testKey, keepReadOptions(func(r *http.Request) (int, string) {
				if r.URL.Path == "/v4/magnet/delete" {
					deletes++
					return 200, `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`
				}
				return 200, fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":7,"hash":"%s","statusCode":%d}]}}`, testHash, code)
			}))
			a := &claimAttempt{scope: &claimScope{kind: config.DebridAllDebrid, purpose: purpose, hash: testHash}}
			want, _ := a.lastCheck(t.Context(), reasonOwnerConfirmed, "7").Value(removalLookKey{}).(removalLook)
			err := p.Remove(context.WithValue(t.Context(), removalLookKey{}, want), "7")
			allowed := code >= 0 && code < adStatusReady
			if purpose == string(reasonOwnerConfirmed) {
				allowed = code == adStatusReady
			}
			if (err == nil) != allowed || (deletes == 1) != allowed {
				t.Errorf("purpose %q, status %d: %d deletes, %v", purpose, code, deletes, err)
			}
		}
	}
}

func TestCleanupIntentDoesNotCompete(t *testing.T) {
	for _, other := range []string{"none", "same item", "same hash", "automatic"} {
		t.Run(other, func(t *testing.T) {
			var svc *Service
			n := runRuleRow(t, config.DebridRealDebrid, func(r *ruleEnv) {
				svc = &Service{db: r.scope.w.db}
				r.scope.svc = svc
				r.scope.svc.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return false, nil })
				r.ctx = core.WithKeptBackground(r.t.Context())
				r.after = func(e *ruleEnv) {
					if other == "none" {
						return
					}
					purpose, id := string(reasonOwnerConfirmed), e.id
					if other == "same hash" {
						id = "other"
					}
					if other == "automatic" {
						purpose = purposeTrial
					}
					_, err := e.scope.w.db.Exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,sent_at,item_id,item_kind,remove_state) VALUES('other','p','realdebrid',?,?,?,?,?,?,?,?,'removing')`, e.scope.accountFP, e.scope.hash, claimTestInstall, purpose, claimNotAdded, claimTestNow.UnixMilli(), id, itemTorrent)
					if err != nil {
						e.t.Fatal(err)
					}
				}
			})
			want := 1
			if other == "automatic" {
				want = 0
			}
			if n != want {
				t.Fatalf("automatic trial deletes %d, want %d", n, want)
			}
			if counted := svc.deletes.Load() > 0; counted != (want > 0) {
				t.Errorf("a restore's listing from before it still counts: %t", !counted)
			}
		})
	}
}

// Old leases, expired answers and inactive claims must not lengthen a
// membership read. Seed history before asking either planner.
func TestCleanupActivePlans(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO debrid_leases VALUES('p','id','n',1)`)
	exec(`INSERT INTO debrid_answers(account,info_hash,file_key,verdict,torrent_id,files,expires_at) VALUES('p','a','','pending','id','',1)`)
	exec(`INSERT INTO debrid_torrents(provider_id,info_hash,checked_at,claimed_by,claimed_at) VALUES('p','a',0,'n',1)`)
	for i := range 12 {
		suffix := "-" + fmt.Sprint(i)
		exec(`INSERT INTO debrid_leases SELECT provider_id,torrent_id||?,node_id,1 FROM debrid_leases`, suffix)
		exec(`INSERT INTO debrid_answers(account,info_hash,file_key,verdict,torrent_id,files,expires_at) SELECT account,info_hash||?,file_key,'cached',torrent_id,'',1 FROM debrid_answers`, suffix)
		exec(`INSERT INTO debrid_torrents(provider_id,info_hash,checked_at) SELECT provider_id,info_hash||?,0 FROM debrid_torrents`, suffix)
	}
	exec(`INSERT INTO debrid_answers(account,info_hash,file_key,verdict,torrent_id,files,expires_at) VALUES('other','b','','pending','id','',4102444800)`)
	// What is live is more than a page as well: with one row, every index
	// that holds it costs the same.
	exec(`INSERT INTO debrid_answers(account,info_hash,file_key,verdict,torrent_id,files,expires_at) SELECT 'live',torrent_id,'','pending',torrent_id,'',4102444800 FROM debrid_leases`)
	exec(`INSERT INTO debrid_torrents(provider_id,info_hash,checked_at,torrent_id,claimed_by,claimed_at) SELECT 'live',torrent_id,0,torrent_id,'n',1 FROM debrid_leases`)
	prefix := "EXPLAIN QUERY PLAN "
	pg := store.DialectOf(db) == store.Postgres
	if pg {
		prefix = "EXPLAIN "
	}
	// Settled claims of three logins, and one open one.
	for i := range 3 {
		exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,outcome,sent_at,item_id,item_kind) SELECT 'c'||?||torrent_id,'p','realdebrid','fp'||?,torrent_id,'i','play','acked','ready',1,torrent_id,'torrent' FROM debrid_leases`, fmt.Sprint(i), fmt.Sprint(i))
	}
	exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,sent_at) VALUES('open','p','realdebrid','fp0','a','i','play','sent',1)`)
	at := obsTime.Unix()
	some := []any{"a", "b", "c"}
	logins := []any{"fp0", "fp1", "fp2"}
	for _, tc := range []struct {
		table, index, q string
		args            []any
	}{
		{"debrid_answers", "debrid_answers_pending_hash", cleanupAnswersSQL("info_hash", 3), append(slices.Clone(some), at)},
		{"debrid_answers", "debrid_answers_pending_item", cleanupAnswersSQL("torrent_id", 3), append(slices.Clone(some), at)},
		{"debrid_leases", "debrid_leases_torrent", cleanupLeasesSQL(3), append(slices.Clone(some), at)},
		{"debrid_torrents", "debrid_claimed_hash", cleanupClaimsSQL("info_hash", 3), some},
		{"debrid_torrents", "debrid_claimed_item", cleanupClaimsSQL("torrent_id", 3), some},
		{"debrid_torrents", "debrid_torrents_vault_health", cleanupTorrentsSQL(3), some},
		{"debrid_claims", "debrid_claims_open_hash", cleanupOpenSQL("info_hash", 3), some},
		{"debrid_claims", "debrid_claims_open_item", cleanupOpenSQL("item_id", 3), some},
		{"debrid_claims", "debrid_claims_kind", claimAccountsQuery, []any{"realdebrid", "realdebrid"}},
		{"debrid_claims", "debrid_claims_item", cleanupItemClaimsSQL(3, 3), slices.Concat(logins, some)},
		{"debrid_claims", "debrid_claims_hash", cleanupHashClaimsSQL(3, 3), append(slices.Concat(logins, some), claimNoAdd)},
	} {
		exec("ANALYZE " + tc.table)
		rows, err := db.QueryContext(ctx, prefix+tc.q, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan string
		for rows.Next() {
			var line string
			if pg {
				err = rows.Scan(&line)
			} else {
				var a, b, c int
				err = rows.Scan(&a, &b, &c, &line)
			}
			if err != nil {
				t.Fatal(err)
			}
			plan += line + "\n"
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		t.Log(plan)
		if scan := strings.ReplaceAll(plan, "SCAN logins", ""); !strings.Contains(plan, tc.index) || strings.Contains(scan, "SCAN ") || strings.Contains(plan, "Seq Scan") {
			t.Errorf("%s: %s not used:\n%s", tc.table, tc.index, plan)
		}
	}
}

// cleanupRig is one account of any kind behind a scripted provider that
// holds one item, with a second login that may be the same account.
type cleanupRig struct {
	*Service
	t         *testing.T
	db        *sql.DB
	kind      string
	id, hash  string // the item
	state     string // its state, as the kind writes it
	added     time.Time
	dateField string // the add time's, when not the kind's own
	user      string
	files     string // the item's file list, as the kind writes it; "" for a usual one
	partial   string // a path whose answer is cut
	status    int    // of a delete's answer, when not 0
	failing   bool   // the provider answers nothing
	refused   string // the answer to anything
	retry     string // and its Retry-After: it is too many requests
	slots     int
	missing   bool           // the item is no longer there
	afterRead func()         // runs once, after the next answer about the item
	long      bool           // a delete's answer is longer than what is read of one
	copies    []*cleanupCopy // more items of the same torrent, listed after it
	removed   []string       // ids, in order
	deadline  time.Time      // of the last delete
	adding    chan struct{}  // set: an acquisition finds nothing, and its add hangs until this is closed
	addSent   chan struct{}  // closed when that add arrives
	deletes   int
	onDelete  func()
	before    func() // of every request
	keep      func(KeepRemoval) (bool, error)
	pins      []core.Release
	choices   []core.Release
	wanted    map[string]bool // hashes Keep names (CleanupSources.Kept)
	left      map[string]bool
	looking   bool
	unread    bool
	ofFile    string // a file with this ending is of a title without a copy
	spelled   bool   // so is the item, as only the question before a removal finds
	seen      map[string]bool
	asked     []uint64 // the readings Kept was asked in
	keptErr   error
	at        int // the ask of the rule at which arrive runs once, before anything is read
	asks      int // that came to their end
	arrive    func()
	clockErr  error
	stands    atomic.Pointer[time.Time] // set: the service's clock stands still there
}

type cleanupCopy struct {
	id, state string
	added     time.Time
	files     string // its file list, as the kind writes it; "" for the usual one
	gone      bool   // after the listing
	unread    bool   // its own answer is an error
	hash      string // of another torrent; "" for the item's own
}

var cleanupKinds = []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox}

func newCleanupRig(t *testing.T, db *sql.DB, kind string, serial int) *cleanupRig {
	t.Helper()
	r := &cleanupRig{t: t, db: db, kind: kind, id: fmt.Sprint(1000 + serial), hash: fmt.Sprintf("%040x", 1000+serial), state: obsHeld(kind), added: obsTime.Add(-24 * time.Hour), user: "owner"}
	i := slices.IndexFunc(obsRowProviders(), func(p obsRowProvider) bool { return p.kind == kind })
	rows := obsRowProviders()[i]
	rowOf := func(id, state string, added time.Time, hash ...string) string {
		date := map[string]string{
			config.DebridRealDebrid: `"added":"` + added.Format(time.RFC3339Nano) + `"`,
			config.DebridAllDebrid:  fmt.Sprintf(`"uploadDate":%d`, added.Unix()),
			config.DebridTorBox:     `"created_at":"` + added.Format(time.RFC3339Nano) + `"`,
		}[kind]
		out := strings.TrimSuffix(rows.row(id, cmp.Or(append(hash, r.hash)...), state), "}")
		if added.IsZero() {
			return out + "}"
		}
		if r.dateField != "" {
			_, value, _ := strings.Cut(date, ":")
			date = `"` + r.dateField + `":` + value
		}
		return out + "," + date + "}"
	}
	row := func() string { return rowOf(r.id, r.state, r.added) }
	// The answer by id has the files too.
	detail := func() string {
		files := map[string]string{
			config.DebridRealDebrid: `"files":[{"id":1,"path":"/a.mkv","bytes":5,"selected":1}],"links":["https://p.invalid/1"]`,
			config.DebridTorBox:     `"files":[{"id":1,"name":"a.mkv","size":5}]`,
		}[kind]
		if r.files != "" {
			files = r.files
		}
		if files == "" || kind == config.DebridAllDebrid {
			return row()
		}
		return strings.TrimSuffix(row(), "}") + "," + files + "}"
	}
	// A copy's own answer, or its delete.
	copyAnswer := func(q *http.Request) (int, string, bool) {
		form := ""
		if q.Body != nil {
			b, _ := io.ReadAll(q.Body)
			form = string(b)
			q.Body = io.NopCloser(strings.NewReader(form))
		}
		for _, c := range r.copies {
			named := strings.HasSuffix(q.URL.Path, "/"+c.id) || q.URL.Query().Get("id") == c.id || strings.Contains(form, c.id)
			switch {
			case !named || strings.Contains(q.URL.Path, "files"):
			case q.Method == http.MethodGet && c.unread:
				return 502, "", true
			case q.Method == http.MethodGet && c.gone:
				return map[string]int{config.DebridAllDebrid: 200}[kind], "", true
			case q.Method == http.MethodGet:
				files := cmp.Or(c.files, `"files":[{"id":1,"path":"/a.mkv","name":"a.mkv","bytes":5,"size":5,"selected":1}],"links":["https://p.invalid/1"]`)
				one := strings.TrimSuffix(rowOf(c.id, c.state, c.added, c.hash), "}") + "," + files + "}"
				switch kind {
				case config.DebridTorBox:
					one = `{"success":true,"data":` + one + `}`
				case config.DebridAllDebrid:
					one = rows.list(rowOf(c.id, c.state, c.added, c.hash))
				}
				return 200, one, true
			default:
				r.deletes++
				r.removed = append(r.removed, c.id)
				return map[string]int{config.DebridRealDebrid: 204}[kind], map[string]string{config.DebridTorBox: `{"success":true,"data":null}`, config.DebridAllDebrid: `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`}[kind], true
			}
		}
		return 0, "", false
	}
	gone := map[string]string{
		config.DebridRealDebrid: `{"error":"unknown_ressource","error_code":7}`,
		config.DebridAllDebrid:  `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`,
		config.DebridTorBox:     `{"success":false,"error":"ITEM_NOT_FOUND","detail":"x"}`,
	}[kind]
	opts := keepReadOptions(func(q *http.Request) (int, string) {
		if status, body, ok := copyAnswer(q); ok {
			if q.Method == http.MethodGet && body == "" && status != 502 {
				body = gone
				status = cmp.Or(status, 404)
			}
			return cmp.Or(status, 200), body
		}
		if r.adding != nil && lane.Of(q.Context()).Lane != lane.BackgroundKept {
			if !slices.ContainsFunc([]string{"addMagnet", "upload", "createtorrent"}, func(add string) bool { return strings.Contains(q.URL.Path, add) }) {
				return 200, rows.list("")
			}
			close(r.addSent)
			<-r.adding
			return 502, ""
		}
		if lane.Of(q.Context()).Lane != lane.BackgroundKept || !core.KeepWork(q.Context()) {
			t.Error("off Keep lane")
		}
		path := q.URL.Path
		answer := func() (int, string) {
			if a := obsAccounts[path]; a != "" {
				return 200, strings.ReplaceAll(a, "owner", r.user)
			}
			switch path {
			case "/torrents/delete/" + r.id, "/v4/magnet/delete", "/torrents/controltorrent":
				if q.Method == http.MethodGet {
					return 200, detail()
				}
				r.deletes++
				r.removed = append(r.removed, r.id)
				r.deadline, _ = q.Context().Deadline()
				if r.onDelete != nil {
					r.onDelete()
				}
				if r.status != 0 {
					return r.status, ""
				}
				switch kind {
				case config.DebridTorBox:
					return 200, `{"success":true,"data":null}`
				case config.DebridAllDebrid:
					return 200, `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`
				}
				return 204, ""
			case "/queued/getqueued":
				return 200, obsEmpty[path]
			case "/torrents/info/" + r.id:
				return 200, detail()
			case "/v4/magnet/files":
				id, files := r.id, r.files
				if q.Body != nil {
					form, _ := io.ReadAll(q.Body)
					for _, c := range r.copies {
						if strings.Contains(string(form), c.id) {
							id, files = c.id, c.files
						}
					}
				}
				files = cmp.Or(files, `[{"n":"a.mkv","s":5,"l":"https://p.invalid/1"}]`)
				return 200, `{"status":"success","data":{"magnets":[{"id":` + id + `,"files":` + files + `}]}}`
			case "/torrents/mylist":
				if q.URL.Query().Get("id") != "" {
					return 200, `{"success":true,"data":` + detail() + `}`
				}
			}
			if _, known := obsEmpty[path]; !known {
				t.Errorf("unexpected %s %s", q.Method, path)
			}
			all := []string{row()}
			for _, c := range r.copies {
				if q.URL.Query().Get("id") != "" {
					break // asked for one
				}
				all = append(all, rowOf(c.id, c.state, c.added, c.hash))
			}
			return 200, rows.list(strings.Join(all, ","))
		}
		if r.failing {
			return 502, ""
		}
		if r.refused != "" {
			return map[bool]int{true: 401, false: 429}[r.retry == ""], r.refused
		}
		status, body := answer()
		if r.missing && path == "/v4/magnet/files" {
			return 200, gone
		}
		if asked := q.Method == http.MethodGet && (strings.HasSuffix(path, "/"+r.id) || q.URL.Query().Get("id") == r.id); asked && r.afterRead != nil {
			then := r.afterRead
			r.afterRead = nil
			then()
			return status, body
		}
		if r.files == "none" && strings.HasPrefix(path, "/torrents/info/") {
			r.files = ""
			return 404, `{"error":"file_unavailable","error_code":24}`
		}
		if r.long && r.deletes > 0 {
			return 200, body + strings.Repeat(" ", maxAPIResponse)
		}
		if r.missing && (strings.HasSuffix(path, "/"+r.id) || q.URL.Query().Get("id") == r.id) {
			status, body = map[string]int{config.DebridAllDebrid: 200}[kind], gone
			if status == 0 {
				status = 404
			}
		}
		if r.partial != "" && strings.Contains(path, r.partial) {
			return 206, body
		}
		return status, body
	})
	sent := opts.HTTPClient.Transport
	opts.HTTPClient.Transport = roundTripFunc(func(q *http.Request) (*http.Response, error) {
		if r.before != nil {
			r.before()
		}
		answer, err := sent.RoundTrip(q)
		if err == nil && r.retry != "" {
			answer.Header.Set("Retry-After", r.retry)
		}
		return answer, err
	})
	info, _ := LookupKind(kind)
	var cfgs []config.DebridProvider
	for _, id := range []string{"account", "login"} {
		cfgs = append(cfgs, config.DebridProvider{ID: id, Kind: kind, APIKey: testKey + id + fmt.Sprint(serial), Enabled: true})
	}
	r.Service = NewService(config.Debrid{Providers: cfgs, AccountCleanup: true}, Options{DB: db, InstallID: claimTestInstall, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time {
			if at := r.stands.Load(); at != nil {
				return *at
			}
			return time.Now()
		},
		KeepProtected: func(context.Context, KeepRemoval) (bool, error) {
			t.Error("asked about one item beside the batch")
			return true, nil
		},
		NewProvider: func(cfg config.DebridProvider, o ProviderOptions) (Provider, error) {
			o.BaseURL, o.HTTPClient = opts.BaseURL, opts.HTTPClient
			return info.factory(cfg, o)
		}})
	t.Cleanup(func() { r.Close() })
	r.cleanups.Wait()
	r.mediaEngine = &Engine{files: map[string]*remoteFile{}}
	r.queued, r.queuedByHash = map[string]queuedDownload{}, map[string]string{}
	return r
}

func (r *cleanupRig) sources() CleanupSources {
	return CleanupSources{
		DatabaseTime: func(context.Context) (time.Time, error) {
			if arrive := r.arrive; r.asks+1 == r.at && arrive != nil {
				r.arrive = nil
				arrive()
			}
			return obsTime, r.clockErr
		},
		Held: func(_ context.Context, items []KeepRemoval) ([]bool, error) {
			held := make([]bool, len(items))
			for i, item := range items {
				if item.Configured != nil || item.ClaimID == "" || item.InfoHash == "" || item.ItemID == "" {
					r.t.Errorf("asked Keep about a known configuration: %+v", item)
				}
				if r.keep == nil {
					continue
				}
				var err error
				if held[i], err = r.keep(item); err != nil {
					return nil, err
				}
			}
			return held, nil
		},
		Choices: func(_ context.Context, hashes []string) ([]core.Release, []core.Release, error) {
			if !slices.Contains(hashes, r.hash) {
				r.t.Errorf("asked about %v", hashes)
			}
			r.asks++ // the last read of an ask
			return r.pins, r.choices, nil
		},
		Kept: func(_ context.Context, reading uint64, items []KeptItem) (KeptNames, error) {
			r.asked = append(r.asked, reading)
			looking := make([]bool, len(items))
			for i := range looking {
				looking[i] = r.looking || r.spelled && items[i].Goes || r.ofFile != "" && slices.ContainsFunc(items[i].Files, func(f KeepFile) bool { return strings.HasSuffix(f.Path, r.ofFile) })
			}
			return KeptNames{Wanted: r.wanted, Seen: r.seen, Left: r.left, Looking: looking, Unread: r.unread}, r.keptErr
		},
	}
}

func (r *cleanupRig) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := r.db.ExecContext(r.t.Context(), q, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *cleanupRig) claim(account, purpose, state, outcome, remove, item, hash string) {
	r.t.Helper()
	r.exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,sent_at,item_id,item_kind,outcome,remove_state) VALUES(?,'gone',?,?,?,'i',?,?,1,?,'torrent',?,?)`,
		newClaimID(), r.kind, account, hash, purpose, state, item, outcome, remove)
}

// The one table of reasons: which are final, and which are looked for only
// where none of those is.
func TestCleanupReasonKinds(t *testing.T) {
	for why, want := range cleanupReasons {
		if why.Liftable() != want {
			t.Errorf("%s: liftable %t", why, !want)
		}
	}
	if CleanupReason("new").Liftable() {
		t.Error("an unlisted reason is final")
	}
}

// cleanupReasons are all of them, and whether each is liftable.
var cleanupReasons = map[CleanupReason]bool{
	CleanupPlaying: false, CleanupLeased: false, CleanupAcquiring: false, CleanupPending: false, CleanupOpenClaim: false,
	CleanupUnclearSend: false, CleanupRemoving: false, CleanupKept: false, CleanupPinned: false, CleanupChosen: false,
	CleanupStays: false, CleanupImport: false, CleanupRecent: false, CleanupUndated: false, CleanupState: false, CleanupFiles: false, CleanupPrivate: false,
	CleanupWanted: false, CleanupSeen: false, CleanupLooking: false, CleanupUnread: false, CleanupKeptUnread: false, CleanupKeptCopy: true, CleanupUsedBefore: true, CleanupKeptBefore: true,
}

type cleanupCase struct {
	name string
	why  CleanupReason // "" with no err: the item may go
	err  error
	use  func(*cleanupRig)
}

const cleanupElsewhere = "99" // an id the account does not list

func cleanupCases() []cleanupCase {
	far := int64(4102444800)
	file := func(r *cleanupRig, id, hash string) *remoteFile {
		return &remoteFile{id: "file", refs: 1, pl: Payload{Provider: "gone", TorrentID: id, InfoHash: hash}}
	}
	return []cleanupCase{
		{"free", "", nil, func(*cleanupRig) {}},
		{"another item in use", "", nil, func(r *cleanupRig) {
			other := strings.Repeat("e", 40)
			r.mediaEngine.files["other"] = file(r, cleanupElsewhere, other)
			r.pins = []core.Release{{InfoHash: other}}
			r.claim("a", purposeTrial, claimSent, "", "", cleanupElsewhere, other)
		}},
		{"file by id", CleanupPlaying, nil, func(r *cleanupRig) { r.mediaEngine.files["file"] = file(r, r.id, "") }},
		{"file by hash", CleanupPlaying, nil, func(r *cleanupRig) { r.mediaEngine.files["file"] = file(r, cleanupElsewhere, r.hash) }},
		{"idle file", CleanupPlaying, nil, func(r *cleanupRig) {
			f := file(r, r.id, r.hash)
			f.refs = 0
			r.mediaEngine.files["file"] = f
		}},
		{"replaced file", CleanupPlaying, nil, func(r *cleanupRig) {
			r.mediaEngine.files["file"] = file(r, cleanupElsewhere, strings.Repeat("e", 40))
			r.mediaEngine.reading = map[*remoteFile]struct{}{file(r, r.id, r.hash): {}}
		}},
		{"play trial", CleanupPlaying, nil, func(r *cleanupRig) {
			r.playTrials = map[leaseKey]*playTrial{{"login", r.id}: {p: Payload{InfoHash: r.hash}}}
		}},
		{"lease", CleanupLeased, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_leases VALUES('gone',?,?,?)`, r.id, r.id, far)
		}},
		{"lease just over", CleanupLeased, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_leases VALUES('gone',?,?,?)`, r.id, r.id, obsTime.Add(-time.Minute).Unix())
		}},
		{"queued download", CleanupPending, nil, func(r *cleanupRig) {
			r.queued["q"] = queuedDownload{provider: "gone", hash: r.hash, torrent: cleanupElsewhere}
		}},
		{"queued under the reported hash", CleanupPending, nil, func(r *cleanupRig) {
			r.queued["q"] = queuedDownload{provider: "gone", hash: strings.Repeat("e", 40), queuedHash: r.hash}
		}},
		{"add through the other login", CleanupAcquiring, nil, func(r *cleanupRig) {
			r.opts.ProviderOptions.paces.forAccount(r.kind, "replaced", r.now).acquiring = map[string]*hashOwner{r.hash: {hash: r.hash}}
		}},
		{"old add claim with another id", CleanupAcquiring, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at,claimed_at,claimed_by) VALUES('gone',?,?,1,1,'sent/keep/x')`, r.hash, cleanupElsewhere)
		}},
		{"pending answer", CleanupPending, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_answers(account,info_hash,file_key,verdict,torrent_id,files,expires_at) VALUES('gone',?,'','pending',?,'',?)`, r.id, r.id, far)
		}},
		{"claim not answered", CleanupOpenClaim, nil, func(r *cleanupRig) { r.claim("gone", purposeDownload, claimSent, "", "", "", r.hash) }},
		{"claim not settled", CleanupOpenClaim, nil, func(r *cleanupRig) { r.claim("gone", purposeTrial, claimAcked, "", "", r.id, r.id) }},
		{"claim not answered, base32", CleanupOpenClaim, nil, func(r *cleanupRig) {
			r.claim("gone", purposeDownload, claimSent, "", "", cleanupElsewhere, strings.ToLower(base32Hash(r.hash)))
		}},
		{"claim not answered, base32 in capitals", CleanupOpenClaim, nil, func(r *cleanupRig) {
			r.claim("gone", purposeDownload, claimSent, "", "", cleanupElsewhere, base32Hash(r.hash))
		}},
		{"pending answer, base32", CleanupPending, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_answers(account,info_hash,file_key,verdict,torrent_id,files,expires_at) VALUES('gone',?,'','pending',?,'',?)`, strings.ToLower(base32Hash(r.hash)), cleanupElsewhere, far)
		}},
		{"add under way, base32", CleanupAcquiring, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at,claimed_at,claimed_by) VALUES('gone',?,?,1,1,'sent/keep/x')`, strings.ToLower(base32Hash(r.hash)), cleanupElsewhere)
		}},
		{"played once, base32", CleanupUsedBefore, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at) VALUES('gone',?,?,1)`, strings.ToLower(base32Hash(r.hash)), cleanupElsewhere)
		}},
		{"added once, base32", CleanupUsedBefore, nil, func(r *cleanupRig) {
			r.claim("gone", purposeTrial, claimAcked, "ready", "", cleanupElsewhere, strings.ToLower(base32Hash(r.hash)))
		}},
		{"private, base32", CleanupPrivate, nil, func(r *cleanupRig) {
			core.NotePrivateHashes(r.t.Context(), []string{strings.ToLower(base32Hash(r.hash))})
		}},
		{"unclear send", CleanupUnclearSend, nil, func(r *cleanupRig) { r.claim("gone", purposeTrial, claimUnclear, "failed", "", "", r.hash) }},
		{"removal not settled", CleanupRemoving, nil, func(r *cleanupRig) {
			r.claim("gone", string(reasonOwnerConfirmed), claimNotAdded, "", removeStarting, r.id, r.hash)
		}},
		{"added once", CleanupUsedBefore, nil, func(r *cleanupRig) { r.claim("gone", purposeTrial, claimAcked, "ready", "", r.id, r.hash) }},
		{"played once", CleanupUsedBefore, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at) VALUES('gone',?,?,1)`, r.hash, r.id)
		}},
		{"played under an old id", CleanupUsedBefore, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at) VALUES('gone',?,?,1)`, r.hash, cleanupElsewhere)
		}},
		{"added once under an old id", CleanupUsedBefore, nil, func(r *cleanupRig) {
			r.claim("gone", purposeTrial, claimAcked, "ready", "", cleanupElsewhere, r.hash)
		}},
		{"added once, another hash reported", CleanupUsedBefore, nil, func(r *cleanupRig) {
			r.claim("gone", purposeTrial, claimAcked, "ready", "", r.id, strings.Repeat("e", 40))
		}},
		{"looked up, never held", "", nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at) VALUES('gone',?,'',1)`, r.hash)
		}},
		{"add refused", "", nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,evidence,sent_at) VALUES(?,'gone',?,'gone',?,'i',?,'refused',?,1)`, newClaimID(), r.kind, r.hash, purposeTrial, claimNoAdd)
		}},
		{"removed by the owner before", "", nil, func(r *cleanupRig) {
			r.claim("gone", string(reasonOwnerConfirmed), claimNotAdded, "", removeKept, r.id, r.hash)
		}},
		{"removed before since a better copy came", "", nil, func(r *cleanupRig) {
			r.claim("gone", string(reasonBetterCopy), claimNotAdded, "", removeKept, r.id, r.hash)
		}},
		// The same memory with something still open is final.
		{"played, and claimed now", CleanupAcquiring, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at,claimed_at,claimed_by) VALUES('gone',?,?,1,1,'node')`, r.hash, r.id)
		}},
		{"played, removal not settled", CleanupRemoving, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at) VALUES('gone',?,?,1)`, r.hash, r.id)
			r.claim("gone", purposeTrial, claimAcked, "not-cached", removeDue, r.id, r.hash)
			r.exec(`UPDATE debrid_claims SET cleanup_due=? WHERE item_id=?`, far*1000, r.id)
		}},
		{"a removal that may have left, at any age", CleanupRemoving, nil, func(r *cleanupRig) {
			r.claim("gone", purposeTrial, claimAcked, "not-cached", removeStarting, r.id, r.hash)
		}},
		{"a removal that never left, and its time is over", CleanupUsedBefore, nil, func(r *cleanupRig) {
			r.claim("gone", purposeTrial, claimAcked, "not-cached", removeDue, r.id, r.hash)
			r.exec(`UPDATE debrid_claims SET cleanup_due=1 WHERE item_id=?`, r.id)
		}},
		{"its time is over, but the add is not settled", CleanupOpenClaim, nil, func(r *cleanupRig) {
			r.claim("gone", purposeTrial, claimAcked, "", removeDue, r.id, r.hash)
		}},
		{"played, Keep adopting", CleanupKept, nil, func(r *cleanupRig) {
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at) VALUES('gone',?,?,1)`, r.hash, r.id)
			r.keep = func(KeepRemoval) (bool, error) { return true, nil }
		}},
		{"kept", CleanupKept, nil, func(r *cleanupRig) { r.keep = func(KeepRemoval) (bool, error) { return true, nil } }},
		{"what a kept title has, under another id", CleanupKept, nil, func(r *cleanupRig) {
			r.keep = func(i KeepRemoval) (bool, error) { return !i.ThisItem, nil }
		}},
		{"kept and played once", CleanupUsedBefore, nil, func(r *cleanupRig) {
			r.left = map[string]bool{r.hash: true}
			r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at) VALUES('gone',?,?,1)`, r.hash, r.id)
		}},
		{"Keep unreadable", "", errCleanupTest, func(r *cleanupRig) {
			r.keep = func(KeepRemoval) (bool, error) { return false, errCleanupTest }
		}},
		{"Keep unreadable for this copy", "", errCleanupTest, func(r *cleanupRig) {
			r.keep = func(i KeepRemoval) (bool, error) {
				if i.ThisItem {
					return false, errCleanupTest
				}
				return true, nil
			}
		}},
		{"no Keep protection", "", ErrCleanupNoKeep, func(r *cleanupRig) { r.SetKeepProtected(nil) }},
		{"pin", CleanupPinned, nil, func(r *cleanupRig) { r.pins = []core.Release{{InfoHash: strings.ToUpper(r.hash)}} }},
		{"pin by magnet", CleanupPinned, nil, func(r *cleanupRig) { r.pins = []core.Release{{MagnetURL: bareMagnet(r.hash)}} }},
		{"owner choice", CleanupChosen, nil, func(r *cleanupRig) { r.choices = []core.Release{{InfoHash: r.hash}} }},
		{"named as a title without a copy", CleanupLooking, nil, func(r *cleanupRig) { r.looking = true }},
		{"beside an anime whose names are not known", CleanupUnread, nil, func(r *cleanupRig) { r.unread = true }},
		{"chosen for a kept title", CleanupWanted, nil, func(r *cleanupRig) { r.wanted = map[string]bool{r.hash: true} }},
		{"looked at by a search", CleanupSeen, nil, func(r *cleanupRig) { r.seen = map[string]bool{r.hash: true} }},
		{"held by a title once", CleanupKeptBefore, nil, func(r *cleanupRig) { r.left = map[string]bool{r.hash: true} }},
		{"an import under way", "", ErrCleanupImport, func(r *cleanupRig) { r.keptErr = ErrCleanupImport }},
		{"pinned torrent without a hash", "", ErrCleanupUnknownPin, func(r *cleanupRig) { r.pins = []core.Release{{Protocol: core.ProtocolTorrent}} }},
		{"pin without any evidence", "", ErrCleanupUnknownPin, func(r *cleanupRig) { r.choices = []core.Release{{Name: "x"}} }},
		{"Usenet pin", "", nil, func(r *cleanupRig) { r.pins = []core.Release{{NZBRef: "x"}} }},
		{"pending import", CleanupImport, nil, func(r *cleanupRig) { r.vault("import:arr-pending", 0) }},
		{"chosen in the vault", CleanupChosen, nil, func(r *cleanupRig) { r.vault("", 1) }},
		{"private in the vault", CleanupPrivate, nil, func(r *cleanupRig) {
			r.vault("", 0)
			r.exec(`UPDATE vault_releases SET private=1, dead=1 WHERE key=?`, "bt:"+r.hash)
		}},
		{"seen private", CleanupPrivate, nil, func(r *cleanupRig) { core.NotePrivateHashes(r.t.Context(), []string{r.hash}) }},
		{"played as private", CleanupPrivate, nil, func(r *cleanupRig) {
			r.savePayload(r.t.Context(), Payload{Key: r.hash, InfoHash: r.hash, Private: true, Size: 1, Provider: "gone", Kind: r.kind})
		}},
		{"known to the vault", "", nil, func(r *cleanupRig) { r.vault("", 0) }},
		{"database clock", "", errCleanupTest, func(r *cleanupRig) { r.clockErr = errCleanupTest }},
	}
}

// permitted is a permit for one row, as Use gives it out. The way to it has
// its own tests (cleanup_confirm_test.go).
func (p *CleanupPreview) permitted(c CleanupChoice) *CleanupPermit {
	return &CleanupPermit{preview: p, order: []CleanupChoice{c}, rows: map[int]CleanupChoice{c.Row: c}, until: p.service.now().Add(cleanupPermitLife)}
}

func (p *CleanupPreview) confirmed(ctx context.Context, row int, last bool) (CleanupResult, error) {
	ask := CleanupAskRemove
	if last {
		ask = CleanupAskLast
	}
	return p.RemoveConfirmed(ctx, p.permitted(CleanupChoice{Row: row, Ask: ask}), row)
}

func (p *CleanupPreview) duplicate(ctx context.Context, row int) (CleanupResult, error) {
	return p.RemoveDuplicate(ctx, p.permitted(CleanupChoice{Row: row, Ask: CleanupAskSpare}), row)
}

func cleanupRemoved(r CleanupResult, err error) (bool, error) {
	return r.Outcome == CleanupRemoved, err
}

// A delete whose answer says nothing, an item that is gone before it, and a
// kept item that is also new.
func TestCleanupOutcomes(t *testing.T) {
	db := store.OpenTest(t)
	for i, kind := range cleanupKinds {
		t.Run(kind, func(t *testing.T) {
			r := newCleanupRig(t, db, kind, 6000+10*i)
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			r.status = 502
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupUnclear || err == nil || r.deletes == 0 {
				t.Fatalf("unclear: %+v %v", res, err)
			}
			n := r.deletes
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupUnclear || err != nil || !p.stopped || r.deletes != n {
				t.Fatalf("the preview went on: %+v %v", res, err)
			}

			r = newCleanupRig(t, db, kind, 6001+10*i)
			if p, _, _, err = r.PreviewCleanup(t.Context(), "account", r.sources()); err != nil {
				t.Fatal(err)
			}
			r.missing = true
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupGone || err != nil || r.deletes != 0 {
				t.Fatalf("gone: %+v %v", res, err)
			}

			r = newCleanupRig(t, db, kind, 6002+10*i)
			r.added = obsTime
			for _, this := range []bool{true, false} {
				r.keep = func(i KeepRemoval) (bool, error) { return this || !i.ThisItem, nil }
				_, _, uses, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if err != nil || !slices.Contains(uses[0].Reasons, CleanupRecent) || !slices.Contains(uses[0].Reasons, CleanupKept) || slices.Contains(uses[0].Reasons, CleanupKeptCopy) {
					t.Fatalf("new and kept %t: %+v %v", this, uses, err)
				}
			}
		})
	}
}

// What takes long to read of Keep's titles is read once for a list, and once more for the
// removals that follow it: what was learned between the two counts. Before a removal the
// files that were read anyway are asked about too.
func TestCleanupReadsAnew(t *testing.T) {
	db := store.OpenTest(t)
	for i, kind := range cleanupKinds {
		t.Run(kind, func(t *testing.T) {
			r := newCleanupRig(t, db, kind, 6900+10*i)
			r.copies = []*cleanupCopy{{id: fmt.Sprint(6905 + 10*i), state: r.state, added: r.added}}
			p, _, uses, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil || len(uses) != 2 || len(r.asked) != 1 {
				t.Fatal(uses, r.asked, err)
			}
			for i := range uses {
				if res, err := p.confirmed(t.Context(), i, true); res.Outcome != CleanupRemoved || err != nil {
					t.Fatalf("%+v %v", res, err)
				}
			}
			list, removals := r.asked[0], r.asked[1:]
			if len(removals) != 5 || list != 0 || removals[0] == 0 || len(slices.Compact(removals)) != 1 {
				t.Errorf("asked in the readings %v", r.asked)
			}

			if _, _, _, err = r.PreviewCleanup(t.Context(), "account", r.sources()); err != nil {
				t.Fatal(err)
			}
			if last := r.asked[len(r.asked)-1]; last != 0 {
				t.Error("a list has the reading of removals")
			}

			r = newCleanupRig(t, db, kind, 6901+10*i)
			if p, _, uses, err = r.PreviewCleanup(t.Context(), "account", r.sources()); err != nil || uses[0].Protected() {
				t.Fatal(uses, err)
			}
			r.ofFile = ".mkv"
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupSkipped || !slices.Contains(res.Reasons, CleanupLooking) || err != nil || r.deletes != 0 {
				t.Errorf("a file of an open title: %+v %v", res, err)
			}

			r = newCleanupRig(t, db, kind, 6902+10*i)
			r.spelled = true
			if p, _, uses, err = r.PreviewCleanup(t.Context(), "account", r.sources()); err != nil || uses[0].Protected() {
				t.Fatal("a list asks for each item what only a removal does", uses, err)
			}
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupSkipped || !slices.Contains(res.Reasons, CleanupLooking) || err != nil || r.deletes != 0 {
				t.Errorf("an open title in another spelling: %+v %v", res, err)
			}
		})
	}
}

// What passes by itself, met at any step before the delete leaves, leaves
// the row and the preview as they were: the next try removes the item.
func TestCleanupLater(t *testing.T) {
	db := store.OpenTest(t)
	serial := 6500
	for _, kind := range cleanupKinds {
		for _, tc := range []struct {
			name string
			at   int // the ask of the rule it comes at; 0: before the first request
			set  func(r *cleanupRig, e *entry, on bool)
		}{
			{"slot busy", 0, func(r *cleanupRig, e *entry, on bool) {
				for on && e.sem.tryAcquire(1) {
					r.slots++
				}
				for ; !on && r.slots > 0; r.slots-- {
					e.sem.release()
				}
			}},
			{"account paused", 0, pauseCleanup},
			{"account paused right before the delete", 2, pauseCleanup},
			{"provider paused", 0, func(r *cleanupRig, e *entry, on bool) {
				e.mu.Lock()
				defer e.mu.Unlock()
				e.until, e.state, e.lastError = map[bool]time.Time{true: r.Service.now().Add(time.Minute)}[on], "degraded", "x"
			}},
			{"no answer", 0, func(r *cleanupRig, _ *entry, on bool) { r.failing = on }},
			{"queue in use", 2, func(r *cleanupRig, _ *entry, on bool) { lockCleanup(&r.queuedMu, on) }},
			{"queue in use at the last check", 3, func(r *cleanupRig, _ *entry, on bool) { lockCleanup(&r.queuedMu, on) }},
			{"another copy's removal not settled", 0, copyRemoval},
			{"another copy's removal not settled at the check", 2, copyRemoval},
		} {
			serial++
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				r := newCleanupRig(t, db, kind, serial)
				e := r.entryByID("account")
				p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if err != nil {
					t.Fatal(err)
				}
				if r.at = tc.at; tc.at == 0 {
					tc.set(r, e, true)
				}
				r.arrive = func() { tc.set(r, e, true) }
				res, err := p.confirmed(t.Context(), 0, false)
				tc.set(r, e, false)
				// Only another copy's removal is this item's own matter.
				if res.Outcome != CleanupLater || res.Item != strings.HasPrefix(tc.name, "another copy") || !res.After.After(r.Service.now()) || err != nil || r.deletes != 0 || p.uses[0].Protected() {
					t.Fatalf("%+v %v, %d deletes, %+v", res, err, r.deletes, p.uses[0])
				}
				if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupRemoved || err != nil || r.deletes != 1 {
					t.Fatalf("next try: %+v %v, %d deletes", res, err, r.deletes)
				}
			})
		}
	}
}

// base32Hash is a hex hash in its other spelling, in capitals.
func base32Hash(hash string) string {
	b, _ := hex.DecodeString(hash)
	return base32.StdEncoding.EncodeToString(b)
}

// copyRemoval is the record of the removal of another copy of the item,
// which the provider has answered and Ether has not settled yet.
func copyRemoval(r *cleanupRig, _ *entry, on bool) {
	if on {
		r.claim("gone", string(reasonOwnerConfirmed), claimNotAdded, "", removeStarting, cleanupElsewhere, r.hash)
		return
	}
	r.exec(`UPDATE debrid_claims SET remove_state=? WHERE info_hash=? AND remove_state=?`, removeKept, r.hash, removeStarting)
}

// The questions of a preview grow with the items, not with their square,
// and a removal's questions do not grow at all: 1,000 and 16,000 items,
// with a use of every tenth.
func TestCleanupQueries(t *testing.T) {
	db := store.OpenTest(t)
	r := newCleanupRig(t, db, config.DebridRealDebrid, 6900)
	_, o, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
	if err != nil {
		t.Fatal(err)
	}
	count := func(n int) int {
		t.Helper()
		many := o
		many.Rows, many.Display = nil, map[ObservedItem]ObservedDisplay{}
		many.Rows = append(many.Rows, o.Rows[0])
		many.Display[o.Rows[0]] = ObservedDisplay{Added: r.added}
		for i := 1; i < n; i++ {
			item := ObservedItem{Kind: ObservedTorrent, ID: fmt.Sprint(100000 + i), Hash: fmt.Sprintf("%040x", 100000+i), State: ObservedFinished}
			many.Rows = append(many.Rows, item)
			many.Display[item] = ObservedDisplay{Added: r.added}
		}
		ctx, stats := store.WithQueryStats(t.Context())
		began := time.Now()
		uses, _, err := r.cleanupRows(ctx, many, nil, r.sources(), "claim", false, cleanupReading{})
		if err != nil {
			t.Fatal(err)
		}
		used := 0
		for _, use := range uses {
			if use.Protected() {
				used++
			}
		}
		if want := (n - 1) / 10; used != want {
			t.Fatalf("%d of %d used, want %d", used, n, want)
		}
		got := int(stats.Queries())
		t.Logf("%d items: %d queries, %v", n, got, time.Since(began))
		return got
	}
	// Settled adds of three logins, one of a listed item each hundredth.
	for i := range 300 {
		r.claim(fmt.Sprint("login", i%3), purposeTrial, claimAcked, "ready", "", fmt.Sprint(100000+100*i), strings.Repeat("e", 40))
	}
	for i := 10; i < 16000; i += 10 {
		r.exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at) VALUES('gone',?,'x',1)`, fmt.Sprintf("%040x", 100000+i))
	}
	one, thousand, all := count(1), count(1000), count(16000)
	if per := func(n int) int { return one + 12*(n/128+1) }; one > 16 || thousand > per(1000) || all > per(16000) {
		t.Errorf("%d, %d and %d queries", one, thousand, all)
	}
}

func pauseCleanup(_ *cleanupRig, e *entry, on bool) {
	if on {
		e.api.pause(time.Minute)
		return
	}
	e.api.mu.Lock()
	e.api.until = time.Time{}
	e.api.mu.Unlock()
}

func lockCleanup(mu *sync.Mutex, on bool) {
	if on {
		mu.Lock()
	} else {
		mu.Unlock()
	}
}

var errCleanupTest = errors.New("unreadable")

func (r *cleanupRig) vault(source string, chosen int) {
	r.t.Helper()
	r.exec(`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info,owner_match) VALUES(?,'torrent','','',0,0,0,0,0,0,'',0,0,0,'',?,1,1,0,'','{}',?)`, "bt:"+r.hash, source, chosen)
}

// Rows of one id that contradict each other say only that something is there:
// none of them goes. What a reading shows of names and dates is for who asked,
// and is not held in memory for the next ones.
func TestCleanupContradictedRow(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridTorBox, 1)
	o := r.ObserveKeepAccount(t.Context(), "account", obsClock)
	if o.Err != nil || len(o.Rows) != 1 || len(o.Display) != 1 {
		t.Fatalf("%+v", o)
	}
	if last := r.entryByID("account").keepKnown().lastReading(); last == nil || last.Display != nil {
		t.Errorf("held in memory: %+v", last)
	}
	for _, twice := range []bool{false, true} {
		o.contradicted = map[keepRowKey]bool{{ObservedTorrent, r.id}: twice}
		_, uses, err := r.previewCleanup(t.Context(), o, r.sources(), nil, r.cleanupTurn.Load())
		if err != nil || uses[0].Protected() != twice || twice && !slices.Contains(uses[0].Reasons, CleanupState) {
			t.Errorf("contradicted %t: %+v %v", twice, uses, err)
		}
	}
}

// A person is told which import is in the way, and what ends it.
func TestCleanupNamesTheImport(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridTorBox, 9800)
	r.keptErr = &CleanupImportError{Imports: []ImportUnderWay{{"a", "Films 4K", "ready"}, {"b", "", "ending"}, {"c", "C", "new"}}}
	_, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
	var named *CleanupImportError
	if !errors.Is(err, ErrCleanupImport) || !errors.As(err, &named) || len(named.Imports) != 3 {
		t.Fatalf("%v", err)
	}
	const want = `: The one from "Films 4K" waits to be confirmed or stopped. The one from "b" was stopped and binds what it has kept, which needs Keep switched on. The one from "C" is under way.`
	if err.Error() != ErrCleanupImport.Error()+want {
		t.Error(err)
	}
}

// Records that are not read in time are no reason to try again later.
func TestCleanupTooSlow(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridTorBox, 9810)
	p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
	if err != nil {
		t.Fatal(err)
	}
	r.keep = func(KeepRemoval) (bool, error) { return false, fmt.Errorf("read: %w", context.DeadlineExceeded) }
	if res, err := p.confirmed(t.Context(), 0, true); !errors.Is(err, ErrCleanupSlow) || res.Outcome != CleanupNotSent || r.deletes != 0 {
		t.Errorf("%+v %v, %d deletes", res, err, r.deletes)
	}
}

// The same of the last look before the delete leaves, whose time is short, also when the
// database only says that it was interrupted. Nothing was sent, the record of the delete
// says so, and what comes after it is not begun.
func TestCleanupTooSlowAtTheLastLook(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridTorBox, 9820)
	p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
	if err != nil {
		t.Fatal(err)
	}
	src, asks := p.sources.Choices, 0
	p.sources.Choices = func(ctx context.Context, hashes []string) ([]core.Release, []core.Release, error) {
		if asks++; asks < 2 {
			return src(ctx, hashes)
		}
		if _, limited := ctx.Deadline(); !limited {
			t.Error("the last look may take any time")
		}
		<-ctx.Done()
		return nil, nil, errors.New("interrupted")
	}
	if res, err := p.confirmed(t.Context(), 0, true); !errors.Is(err, ErrCleanupSlow) || res.Outcome != CleanupNotSent || r.deletes != 0 || asks != 2 {
		t.Errorf("%+v %v, %d deletes, asked %d times", res, err, r.deletes, asks)
	}
	if res, err := p.confirmed(t.Context(), 0, true); !errors.Is(err, ErrCleanupUnavailable) || res.Outcome != CleanupNotSent || asks != 2 {
		t.Errorf("after it: %+v %v, asked %d times", res, err, asks)
	}
	r.Close() // writes what is still to be written
	var state string
	if err := r.db.QueryRowContext(context.Background(), `SELECT remove_state FROM debrid_claims WHERE item_id=?`, r.id).Scan(&state); err != nil || state != removeKept {
		t.Errorf("its record says %q, %v", state, err)
	}
}

// When the service took nearly all of the time before the last look, the item is only later.
func TestCleanupServiceSlow(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) == store.Postgres {
		t.Skip("a connection made under the test's clock cannot be closed after it")
	}
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(obsTime)) // the hour of its rows
		r := newCleanupRig(t, db, config.DebridTorBox, 9815)
		defer r.Close()
		p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
		if err != nil {
			t.Fatal(err)
		}
		left := keepReadTimeout - lastCheckTimeout/2
		r.before = func() {
			now := min(left, keepReadTimeout/3)
			left -= now
			time.Sleep(now)
		}
		src := p.sources.Choices
		p.sources.Choices = func(ctx context.Context, _ []string) ([]core.Release, []core.Release, error) {
			if left != 0 {
				t.Errorf("the service took %s less", left)
			}
			<-ctx.Done()
			return nil, nil, errors.New("interrupted")
		}
		if res, err := p.confirmed(t.Context(), 0, true); err != nil || res.Outcome != CleanupLater || r.deletes != 0 {
			t.Fatalf("%+v %v, %d deletes", res, err, r.deletes)
		}
		p.sources.Choices, r.before = src, nil
		if res, err := p.confirmed(t.Context(), 0, true); err != nil || res.Outcome != CleanupRemoved {
			t.Errorf("next try: %+v %v", res, err)
		}
	})
}

// AllDebrid is asked for the item once more before the delete. A refused login there ends
// the clean-up and is no "later".
func TestCleanupRefusedAtTheLastRead(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridAllDebrid, 9830)
	r.at, r.arrive = 2, func() {
		r.refused = `{"status":"error","error":{"code":"AUTH_BAD_APIKEY","message":"x"}}`
	}
	p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
	if err != nil {
		t.Fatal(err)
	}
	if res, err := p.confirmed(t.Context(), 0, true); !errors.Is(err, ErrAuth) || res.Outcome != CleanupNotSent || r.deletes != 0 {
		t.Errorf("%+v %v, %d deletes", res, err, r.deletes)
	}
}

// So does a pause, and what it names is when to go on.
func TestCleanupPausedAtTheLastRead(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridAllDebrid, 9840)
	r.at, r.arrive = 2, func() {
		r.refused, r.retry = `{"status":"error","error":{"code":"RATE_LIMITED","message":"x"}}`, "1800"
	}
	p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
	if err != nil {
		t.Fatal(err)
	}
	if res, err := p.confirmed(t.Context(), 0, true); err != nil || res.Outcome != CleanupLater || !res.After.After(r.now().Add(2*time.Minute)) || r.deletes != 0 {
		t.Errorf("%+v %v, %d deletes", res, err, r.deletes)
	}
}

// An item is a copy of a kept one only as long as the kept one is there, finished: else
// it is what the title has. That is asked for the preview and for the removal.
func TestCleanupCopyOfAKeptItem(t *testing.T) {
	db := store.OpenTest(t)
	for i, kind := range cleanupKinds {
		r := newCleanupRig(t, db, kind, 9900+10*i)
		spare := &cleanupCopy{id: r.id + "1", state: r.state, added: r.added}
		kept := &cleanupCopy{id: r.id + "2", state: r.state, added: r.added}
		r.copies = []*cleanupCopy{spare, kept}
		holds := func(i KeepRemoval) (bool, error) { return !i.ThisItem || i.ItemID == kept.id, nil }
		say := func(name string, want ...CleanupReason) {
			t.Helper()
			o := r.ObserveKeepAccount(t.Context(), "account", obsClock)
			_, uses, err := r.previewCleanup(t.Context(), o, r.sources(), nil, r.cleanupTurn.Load())
			if err != nil || len(uses) != len(want) {
				t.Fatalf("%s, %s: %+v %v", kind, name, uses, err)
			}
			for i, why := range want {
				if !slices.Contains(uses[i].Reasons, why) || why == CleanupKept && slices.Contains(uses[i].Reasons, CleanupKeptCopy) {
					t.Errorf("%s, %s, row %d: %q, want %q", kind, name, i, uses[i].Reasons, why)
				}
			}
		}
		r.keep = holds
		copied := CleanupKeptCopy
		if kind == config.DebridRealDebrid {
			copied = CleanupKeptUnread // it may have files that the kept one lacks, and nothing reads them yet
		}
		say("beside it", copied, copied, CleanupKept)
		kept.state = map[string]string{config.DebridRealDebrid: "downloading", config.DebridAllDebrid: "2", config.DebridTorBox: `"download_state":"downloading","active":true`}[kind]
		say("beside an unfinished one", CleanupKept, CleanupKept, CleanupKept)
		kept.state = r.state

		// Keep takes the item after the preview: the removals of both spares find it out.
		const two = `"files":[{"id":1,"path":"/a.mkv","bytes":5,"selected":1},{"id":2,"path":"/b.mkv","bytes":5,"selected":1}],"links":["https://p.invalid/1","https://p.invalid/2"]`
		unrecorded := strings.ReplaceAll(two, "/a.mkv", "/a://a.mkv")
		for j, tc := range []struct {
			name string
			want CleanupReason
			set  func()
		}{
			{"there", CleanupKeptCopy, func() {}},
			{"unfinished", CleanupKept, func() {
				kept.state = map[string]string{config.DebridRealDebrid: "downloading", config.DebridAllDebrid: "2", config.DebridTorBox: `"download_state":"downloading","active":true`}[kind]
			}},
			{"with fewer files", CleanupKept, func() { r.files, spare.files = two, two }},
			{"with files nobody can record", CleanupKept, func() { kept.files = unrecorded }},
			{"gone", CleanupKept, func() { kept.gone = true }},
		} {
			if strings.HasPrefix(tc.name, "with ") && kind != config.DebridRealDebrid {
				continue // the answers above are its
			}
			r = newCleanupRig(t, db, kind, 9950+10*i+j) // an account has so many requests a minute
			spare = &cleanupCopy{id: r.id + "1", state: r.state, added: r.added}
			kept = &cleanupCopy{id: r.id + "2", state: r.state, added: r.added}
			r.copies = []*cleanupCopy{spare, kept}
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			r.keep = holds
			tc.set()
			for row := range 2 {
				res, err := p.confirmed(t.Context(), row, true)
				if err != nil || res.Outcome != CleanupSkipped || !slices.Equal(res.Reasons, []CleanupReason{tc.want}) || r.deletes != 0 {
					t.Errorf("%s, %s, row %d: %+v %v, %d deletes", kind, tc.name, row, res, err, r.deletes)
				}
			}
		}
	}
}

// What the clean-up removed, or found gone, is out of the account's memory: an add of the
// same torrent does not take it for one that is there.
func TestCleanupLeavesTheMemory(t *testing.T) {
	db := store.OpenTest(t)
	for i, kind := range cleanupKinds {
		for j, outcome := range []CleanupOutcome{CleanupRemoved, CleanupGone} {
			r := newCleanupRig(t, db, kind, 9700+10*i+j)
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			e := r.entryByID("account")
			known := func() string {
				found, _ := e.keepKnown().find(e.p, r.hash, "")
				return found.id
			}
			if got := known(); got != r.id {
				t.Fatalf("%s: %q is known, want %q", kind, got, r.id)
			}
			r.missing = outcome == CleanupGone
			if res, err := p.confirmed(t.Context(), 0, true); err != nil || res.Outcome != outcome {
				t.Fatalf("%s: %+v %v, want %s", kind, res, err, outcome)
			}
			if got := known(); got != "" {
				t.Errorf("%s, %s: %q is still known", kind, outcome, got)
			}
		}
	}
}

// Every use is seen on every provider, whether it was there for the
// preview, came before the removal's record, or came just before the
// request.
func TestCleanupRule(t *testing.T) {
	db := store.OpenTest(t)
	serial := 0
	for _, kind := range cleanupKinds {
		for _, tc := range cleanupCases() {
			for at, stage := range []string{"preview", "recorded", "last check"} {
				serial++
				t.Run(kind+"/"+tc.name+"/"+stage, func(t *testing.T) {
					if tc.err == ErrCleanupNoKeep && at == 2 {
						t.Skip("the rule reads the protection before the clock")
					}
					r := newCleanupRig(t, db, kind, serial)
					r.at, r.arrive = at+1, func() { tc.use(r) }
					first := tc.err == ErrCleanupNoKeep // read before the clock
					if first {
						r.arrive = nil
					}
					if first && at == 0 {
						tc.use(r)
					}
					p, _, uses, err := r.PreviewCleanup(t.Context(), "account", r.sources())
					if at == 0 {
						if tc.err != nil {
							if !errors.Is(err, tc.err) {
								t.Fatalf("preview: %v, want %v", err, tc.err)
							}
							return
						}
						if err != nil || len(uses) != 1 || uses[0].Protected() != (tc.why != "") || tc.why != "" && !slices.Contains(uses[0].Reasons, tc.why) {
							t.Fatalf("preview: %+v %v, want %q", uses, err, tc.why)
						}
						if tc.why != "" && uses[0].final() == tc.why.Liftable() {
							t.Fatalf("%v is final: %t", uses[0].Reasons, uses[0].final())
						}
					} else if err != nil || uses[0].Protected() {
						t.Fatalf("not free at first: %+v %v", uses, err)
					}
					if first && at == 1 {
						tc.use(r)
					}
					res, err := p.confirmed(t.Context(), 0, false)
					removed := res.Outcome == CleanupRemoved
					if tc.why == CleanupRemoving || tc.why == CleanupAcquiring || tc.why == CleanupPlaying {
						// Ends by itself: nothing is decided.
						if res.Outcome != CleanupLater || err != nil || r.deletes != 0 {
							t.Fatalf("%+v %v, %d deletes", res, err, r.deletes)
						}
						return
					}
					want0 := CleanupRemoved
					switch {
					case tc.err != nil:
						want0 = CleanupNotSent
					case tc.why != "":
						want0 = CleanupSkipped
					}
					if res.Outcome != want0 || (tc.why != "") != slices.Contains(res.Reasons, tc.why) {
						t.Fatalf("%+v, want %s %q", res, want0, tc.why)
					}
					if tc.why != "" {
						if again, err := p.confirmed(t.Context(), 0, false); err != nil || !slices.Equal(again.Reasons, res.Reasons) {
							t.Fatalf("again: %+v %v", again, err)
						}
					}
					free := tc.why == "" && tc.err == nil
					if removed != free || r.deletes != map[bool]int{true: 1}[free] || !errors.Is(err, tc.err) {
						t.Fatalf("removed %t, %d deletes: %v", removed, r.deletes, err)
					}
					want := map[int]int{0: 1, 1: 2, 2: 3}[at]
					if free {
						want = 3
						if kind == config.DebridAllDebrid {
							want++ // asked again after its own last look at the item
						}
					}
					if r.asks > want {
						t.Fatalf("asked %d times", r.asks)
					}
					// A row is taken once.
					if again, _ := cleanupRemoved(p.confirmed(t.Context(), 0, false)); again != removed || r.deletes > 1 {
						t.Fatal("taken twice")
					}
				})
			}
		}
	}
}

// What the provider says right before the removal: only the same finished
// item, still old enough, on the same account, from whole answers.
func TestCleanupItemRead(t *testing.T) {
	db := store.OpenTest(t)
	item := map[string]string{config.DebridRealDebrid: "/torrents/info/", config.DebridAllDebrid: "/v4.1/magnet/status", config.DebridTorBox: "/torrents/mylist"}
	user := map[string]string{config.DebridRealDebrid: "/user", config.DebridAllDebrid: "/v4/user", config.DebridTorBox: "/user/me"}
	serial := 5000
	for _, kind := range cleanupKinds {
		for _, tc := range []struct {
			name   string
			change func(*cleanupRig)
			failed bool // ends the run
			listed bool // the listing itself refuses
		}{
			{"undated", func(r *cleanupRig) { r.added = time.Time{} }, false, false},
			{"epoch", func(r *cleanupRig) { r.added = time.Unix(0, 0) }, false, false},
			{"just added", func(r *cleanupRig) { r.added = obsTime.Add(-time.Hour) }, false, false},
			{"within the margin", func(r *cleanupRig) { r.added = obsTime.Add(-cleanupMinAge - time.Minute) }, false, false},
			{"another add time", func(r *cleanupRig) { r.added = r.added.Add(-time.Second) }, false, false},
			{"add time with a fraction", func(r *cleanupRig) { r.added = r.added.Add(400 * time.Millisecond) }, false, false},
			{"add time in another field", func(r *cleanupRig) { r.dateField = "createdOn" }, false, false},
			{"in the future", func(r *cleanupRig) { r.added = obsTime.Add(240 * time.Hour) }, false, false},
			{"another hash", func(r *cleanupRig) { r.hash = strings.Repeat("e", 40) }, false, false},
			{"another state", func(r *cleanupRig) {
				r.state = map[string]string{config.DebridRealDebrid: "downloading", config.DebridAllDebrid: "2", config.DebridTorBox: `"download_state":"downloading","active":true`}[kind]
			}, false, false},
			{"unknown state", func(r *cleanupRig) {
				r.state = map[string]string{config.DebridRealDebrid: "new_state", config.DebridAllDebrid: "99", config.DebridTorBox: `"download_state":"new_state"`}[kind]
			}, false, false},
			{"another account", func(r *cleanupRig) { r.user = "someone" }, true, false},
			{"unreadable files", func(r *cleanupRig) {
				r.files = map[string]string{config.DebridRealDebrid: `"files":[null],"links":["https://p.invalid/1"]`, config.DebridAllDebrid: `[null]`, config.DebridTorBox: `"files":[null]`}[kind]
			}, false, false},
			{"cut account answer", func(r *cleanupRig) { r.partial = user[kind] }, true, true},
			{"cut item answer", func(r *cleanupRig) { r.partial = item[kind] }, true, false},
			{"cut files answer", func(r *cleanupRig) { r.partial = "/magnet/files" }, false, false}, // AllDebrid's own request
		} {
			if tc.name == "cut files answer" && kind != config.DebridAllDebrid {
				continue
			}
			serial += 2
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				r := newCleanupRig(t, db, kind, serial)
				p, _, uses, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if err != nil || uses[0].Protected() {
					t.Fatalf("%+v %v", uses, err)
				}
				tc.change(r)
				want := CleanupResult{Outcome: CleanupSkipped}
				deletes := 0
				switch {
				case tc.name == "add time with a fraction":
					want.Outcome, deletes = CleanupRemoved, 1
				case tc.failed:
					want.Outcome = CleanupNotSent
				case tc.name == "unreadable files", tc.name == "cut files answer":
					want.Reasons = []CleanupReason{CleanupFiles}
				default:
					want.Outcome = CleanupChanged
				}
				if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != want.Outcome || !slices.Equal(res.Reasons, want.Reasons) || r.deletes != deletes || (err != nil) != tc.failed {
					t.Fatalf("%+v, want %+v, %d deletes: %v", res, want, r.deletes, err)
				}
			})
			t.Run(kind+"/"+tc.name+"/listed", func(t *testing.T) {
				if strings.Contains(tc.name, "add time") || tc.name == "another account" || tc.name == "another hash" || strings.Contains(tc.name, "files") || tc.name == "cut item answer" {
					t.Skip("only the second read can tell")
				}
				r := newCleanupRig(t, db, kind, serial+1)
				tc.change(r)
				_, _, uses, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if tc.listed != (err != nil) || err == nil && !uses[0].Protected() {
					t.Fatalf("%+v %v", uses, err)
				}
			})
		}
	}
}

// An item whose files Ether could not name one by one stays, and one that went
// between the read of it and that of its files is gone. Neither ends the run.
func TestCleanupFilesUnusable(t *testing.T) {
	db := store.OpenTest(t)
	list := func(kind string, n int, path string) string {
		file := map[string]string{config.DebridRealDebrid: `{"id":%d,"path":%q,"bytes":5,"selected":1}`, config.DebridAllDebrid: `{"n":%[2]q,"s":5,"l":"https://p.invalid/%[1]d"}`, config.DebridTorBox: `{"id":%d,"name":%q,"size":5}`}[kind]
		files, links := make([]string, n), make([]string, n)
		for i := range files {
			files[i], links[i] = fmt.Sprintf(file, i+1, fmt.Sprint(path, i)), fmt.Sprintf(`"https://p.invalid/%d"`, i+1)
		}
		out := "[" + strings.Join(files, ",") + "]"
		switch kind {
		case config.DebridRealDebrid:
			return `"files":` + out + `,"links":[` + strings.Join(links, ",") + "]"
		case config.DebridTorBox:
			return `"files":` + out
		}
		return out
	}
	serial := 7700
	for _, kind := range cleanupKinds {
		for _, tc := range []struct {
			name  string
			files string // "" where the kind has none such
			want  CleanupResult
		}{
			{"two files", list(kind, 2, "a.mkv"), CleanupResult{Outcome: CleanupRemoved}},
			{"more than are read", list(kind, keepListMax+1, "a.mkv"), CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{CleanupFiles}}},
			{"a file without a link", map[string]string{config.DebridAllDebrid: `[{"n":"a.mkv","s":5,"l":"https://p.invalid/1"},{"n":"b.mkv","s":5}]`}[kind], CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{CleanupFiles}}},
			{"two files with one id", map[string]string{
				config.DebridRealDebrid: `"files":[{"id":1,"path":"/a.mkv","bytes":5,"selected":1},{"id":1,"path":"/b.mkv","bytes":5,"selected":1}],"links":["https://p.invalid/1","https://p.invalid/2"]`,
				config.DebridAllDebrid:  `[{"n":"a.mkv","s":5,"l":"https://p.invalid/1"},{"n":"b.mkv","s":5,"l":"https://p.invalid/1"}]`,
				config.DebridTorBox:     `"files":[{"id":1,"name":"a.mkv","size":5},{"id":1,"name":"b.mkv","size":5}]`}[kind], CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{CleanupFiles}}},
			// Its files are not there, but it is: Real-Debrid has a word of its own for that.
			{"the files are gone and the item is not", map[string]string{config.DebridRealDebrid: "none"}[kind], CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{CleanupFiles}}},
			{"a name that is too long", list(kind, 2, strings.Repeat("a", 1100)), CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{CleanupFiles}}},
			{"a file without an id", map[string]string{config.DebridTorBox: `"files":[{"id":1,"name":"a.mkv","size":5},{"name":"b.mkv","size":5}]`}[kind], CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{CleanupFiles}}},
			{"gone before its files were read", list(kind, 1, "a.mkv"), CleanupResult{Outcome: CleanupGone}},
		} {
			serial++
			if tc.files == "" {
				continue
			}
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				r := newCleanupRig(t, db, kind, serial)
				p := r.previewed()
				r.files = tc.files
				if tc.want.Outcome == CleanupGone {
					r.afterRead = func() { r.missing = true }
				}
				res, err := p.confirmed(t.Context(), 0, false)
				if err != nil || res.Outcome != tc.want.Outcome || !slices.Equal(res.Reasons, tc.want.Reasons) || (r.deletes == 1) != (tc.want.Outcome == CleanupRemoved) {
					t.Fatalf("%+v %v, %d deletes, want %+v", res, err, r.deletes, tc.want)
				}
			})
		}
	}
}

// An item that another one took the place of, under the same id and hash, while
// it was being read: what was read last counts.
func TestCleanupReplacedBetweenReads(t *testing.T) {
	db := store.OpenTest(t)
	for i, kind := range cleanupKinds {
		t.Run(kind, func(t *testing.T) {
			r := newCleanupRig(t, db, kind, 7770+i)
			p := r.previewed()
			r.afterRead = func() { r.added = r.added.Add(time.Hour) }
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupChanged || err != nil || r.deletes != 0 {
				t.Fatalf("%+v %v, %d deletes", res, err, r.deletes)
			}
		})
	}
}

// A descriptor that cannot be read may be the only thing that says a torrent is
// private. The torrent it still names stays, and without a name nothing goes.
func TestCleanupUnreadableDescriptor(t *testing.T) {
	db := store.OpenTest(t)
	r := newCleanupRig(t, db, config.DebridTorBox, 7780)
	broken := func(key, payload string) {
		r.exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,1)`, key, payload)
	}
	broken("a", `{"infoHash":"`+strings.Repeat("e", 40)+`","private":tr`)
	if _, _, uses, err := r.PreviewCleanup(t.Context(), "account", r.sources()); err != nil || uses[0].Protected() {
		t.Fatalf("another torrent's: %+v %v", uses, err)
	}
	broken("b", `{"infoHash": "`+strings.ToUpper(r.hash)+`","private":tr`)
	if _, _, uses, err := r.PreviewCleanup(t.Context(), "account", r.sources()); err != nil || !slices.Contains(uses[0].Reasons, CleanupPrivate) {
		t.Errorf("this one's: %+v %v", uses, err)
	}
	broken("c", `{"infoHash":"`)
	if _, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources()); err == nil {
		t.Error("one that names nothing is passed over")
	}
}

// A delete counts only when its whole answer says that it was done.
func TestCleanupPartialAnswer(t *testing.T) {
	db := store.OpenTest(t)
	path := map[string]string{config.DebridRealDebrid: "/torrents/delete/", config.DebridAllDebrid: "/magnet/delete", config.DebridTorBox: "/controltorrent"}
	for i, kind := range cleanupKinds {
		t.Run(kind+"/too long", func(t *testing.T) {
			r := newCleanupRig(t, db, kind, 7755+i)
			p := r.previewed()
			r.long = true
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupUnclear || err == nil || r.deletes != 1 {
				t.Fatalf("%+v %v, %d deletes", res, err, r.deletes)
			}
		})
		t.Run(kind, func(t *testing.T) {
			r := newCleanupRig(t, db, kind, 7750+i)
			p := r.previewed()
			r.partial = path[kind]
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupUnclear || err == nil || r.deletes != 1 {
				t.Fatalf("%+v %v, %d deletes", res, err, r.deletes)
			}
		})
	}
}

// An archive hides what is in it. Its item stays, also when other files of
// it are named.
func TestCleanupArchive(t *testing.T) {
	db := store.OpenTest(t)
	for i, files := range []string{
		`"files":[{"id":1,"name":"a.zip","size":5,"zipped":true}]`,
		`"files":[{"id":1,"name":"a.mkv","size":5},{"id":2,"name":"b.zip","size":5,"zipped":true}]`,
	} {
		r := newCleanupRig(t, db, config.DebridTorBox, 7650+i)
		r.files = files
		p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
		if err != nil {
			t.Fatal(err)
		}
		want := []CleanupReason{CleanupFiles}
		if res, err := p.confirmed(t.Context(), 0, false); err != nil || res.Outcome != CleanupSkipped || !slices.Equal(res.Reasons, want) || r.deletes != 0 {
			t.Errorf("%s removal: %+v, %d deletes, %v", files, res, r.deletes, err)
		}
	}
}

// An open and the owner's removal meet under one lock: the open stops the
// removal, or is told that the item is gone. Any login may be the account.
func TestCleanupAgainstOpen(t *testing.T) {
	db := store.OpenTest(t)
	other := map[string]string{config.DebridRealDebrid: config.DebridTorBox}
	for i, kind := range cleanupKinds {
		t.Run(kind, func(t *testing.T) {
			for j, through := range []string{"account", "login", "removed"} {
				r := newCleanupRig(t, db, kind, 7000+10*i+j)
				p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if err != nil {
					t.Fatal(err)
				}
				r.at, r.arrive = 3, func() {
					if !r.takeUpOpen(kind, through, r.id, false) {
						t.Error("an open before the request was refused")
					}
				}
				if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupLater || !res.Item || err != nil || r.deletes != 0 || r.asks < r.at {
					t.Fatalf("through %s: %+v, %d deletes, %v", through, res, r.deletes, err)
				}
			}
			r := newCleanupRig(t, db, kind, 7005+10*i)
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			r.onDelete = func() {
				for _, through := range []string{"account", "login", "removed"} {
					if r.takeUpOpen(kind, through, r.id, false) || r.takeUpOpen("", through, r.id, false) || r.reusePlayTrial(t.Context(), Payload{Kind: kind, Provider: through, TorrentID: r.id}, false) {
						t.Errorf("an open through %s started on an item being removed", through)
					}
				}
				if !r.takeUpOpen("another kind"+other[kind], "x", r.id, false) || !r.takeUpOpen(kind, "account", cleanupElsewhere, false) {
					t.Error("another item was called gone")
				}
			}
			if removed, err := cleanupRemoved(p.confirmed(t.Context(), 0, false)); !removed || err != nil {
				t.Fatalf("removed %t, %v", removed, err)
			}
			if !r.takeUpOpen(kind, "account", r.id, false) {
				t.Error("the removal is still pending")
			}
		})
	}
}

// An acquisition of the torrent has no item id yet, and may run through
// another login. Whatever it comes to: the removal does not leave while one
// runs, and one that starts after the delete left waits for its answer.
func TestCleanupAgainstAcquire(t *testing.T) {
	db := store.OpenTest(t)
	for i, kind := range cleanupKinds {
		for at, name := range []string{"before the preview is confirmed", "after the record is stored", "while the last check reads"} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				r := newCleanupRig(t, db, kind, 7100+10*i+at)
				p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if err != nil {
					t.Fatal(err)
				}
				var end func()
				r.at, r.arrive = at+1, func() {
					if end, err = r.beginAcquire(t.Context(), kind, []string{strings.ToUpper(r.hash), base32Hash(r.hash), strings.ToLower(base32Hash(r.hash))}[at]); err != nil {
						t.Error(err)
					}
				}
				if at == 0 {
					r.arrive()
				}
				if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupLater || !res.Item || err != nil || r.deletes != 0 || end == nil {
					t.Fatalf("%+v, %d deletes, %v", res, r.deletes, err)
				}
				end()
				if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupRemoved || err != nil || len(r.Service.acquiring) != 0 {
					t.Fatalf("next try: %+v %v", res, err)
				}
			})
		}
		t.Run(kind+"/after the delete left", func(t *testing.T) {
			r := newCleanupRig(t, db, kind, 7105+10*i)
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			started := make(chan error, 1)
			// A trial's removal of the same item, still waiting for its record,
			// is no reason to wait longer than for the owner's delete.
			other := r.cleanupAttempt(r.entryByID("account"), ObservedItem{Kind: ObservedTorrent, Hash: r.hash, ID: r.id}, newClaimID(), reasonOwnerConfirmed)
			other.scope.purpose = purposeTrial
			var release func()
			r.onDelete = func() {
				if left := time.Until(r.deadline); left <= 0 || left > removalTimeout {
					t.Errorf("the delete may take %s", left)
				}
				release = other.pend(r.id)
				gone, cancel := context.WithCancel(t.Context())
				cancel()
				for _, hash := range []string{r.hash, base32Hash(r.hash), strings.ToLower(base32Hash(r.hash))} {
					if _, err := r.beginAcquire(gone, kind, hash); !errors.Is(err, context.Canceled) {
						t.Errorf("an acquisition of %s began during the delete: %v", hash, err)
					}
				}
				for _, other := range [][2]string{{kind, strings.Repeat("e", 40)}, {config.DebridPremiumize, r.hash}} {
					end, err := r.beginAcquire(gone, other[0], other[1])
					if err != nil {
						t.Fatal(err)
					}
					end()
				}
				go func() {
					end, err := r.beginAcquire(t.Context(), kind, r.hash)
					if err == nil {
						end()
					}
					started <- err
				}()
			}
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupRemoved || err != nil {
				t.Fatalf("%+v %v", res, err)
			}
			select {
			case err := <-started:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the acquisition still waits after the delete was answered")
			}
			if !r.takeUpOpen(kind, "account", r.id, false) {
				t.Error("an open is still refused after the delete was answered")
			}
			release()
			if len(r.Service.pendingRemovals) != 0 {
				t.Error("a registration stayed")
			}
		})
	}
	for i, kind := range cleanupKinds {
		t.Run(kind+"/an add on the wire", func(t *testing.T) {
			r := newCleanupRig(t, db, kind, 7180+i)
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			r.adding, r.addSent = make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				_, err := r.acquireOn(core.WithExplicitPlay(t.Context()), r.entryByID("login"), Payload{InfoHash: r.hash, Magnet: bareMagnet(r.hash)}, nil, true, true)
				done <- err
			}()
			select {
			case <-r.addSent:
			case err := <-done:
				t.Fatalf("no add was sent: %v", err)
			}
			for range 2 { // it decides nothing
				if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupLater || err != nil || r.deletes != 0 {
					t.Fatalf("%+v %v, %d deletes", res, err, r.deletes)
				}
			}
			close(r.adding)
			<-done
		})
	}
	t.Run("a real acquisition", func(t *testing.T) {
		r := newCleanupRig(t, db, config.DebridTorBox, 7190)
		e := r.entryByID("login")
		for e.sem.tryAcquire(0) {
			r.slots++
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { // it waits for the account and has no item yet
			_, err := r.acquireOn(ctx, e, Payload{InfoHash: r.hash, Magnet: bareMagnet(r.hash)}, nil, false, true)
			done <- err
		}()
		registered := func(n int) func() bool {
			return func() bool {
				r.playTrialsMu.Lock()
				defer r.playTrialsMu.Unlock()
				return len(r.Service.acquiring) == n
			}
		}
		waitFor(t, "the acquisition", registered(1))
		p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
		if err != nil {
			t.Fatal(err)
		}
		if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupLater || err != nil || r.deletes != 0 {
			t.Fatalf("%+v %v", res, err)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || !registered(0)() {
			t.Fatal(err)
		}
		for ; r.slots > 0; r.slots-- {
			e.sem.release()
		}
	})
}

// The wait for a delete that is never answered ends by itself.
func TestCleanupAcquireWaitEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hash := strings.Repeat("a", 40)
		s := &Service{pendingRemovals: map[removalKey]*pendingRemoval{{"fp", "1"}: {
			owner: true, sent: true, kind: config.DebridTorBox, hash: hash, gone: make(chan struct{}), refs: 1}}}
		began := time.Now()
		if _, err := s.beginAcquire(t.Context(), config.DebridTorBox, hash); !errors.Is(err, core.ErrWaitingForSlot) || time.Since(began) != removalTimeout || len(s.acquiring) != 0 {
			t.Fatalf("%v after %s, %d registered", err, time.Since(began), len(s.acquiring))
		}
	})
}

// AllDebrid is read once more right before its delete: the item is still
// the one the preview showed, its add time too.
func TestCleanupLastStatus(t *testing.T) {
	db := store.OpenTest(t)
	for i, tc := range []struct {
		name   string
		change func(*cleanupRig)
		want   CleanupOutcome
	}{
		{"same", func(*cleanupRig) {}, CleanupRemoved},
		{"another add time", func(r *cleanupRig) { r.added = r.added.Add(time.Hour) }, CleanupChanged},
		{"no add time", func(r *cleanupRig) { r.added = time.Time{} }, CleanupChanged},
		{"another field", func(r *cleanupRig) { r.dateField = "createdOn" }, CleanupChanged},
		{"another hash", func(r *cleanupRig) { r.hash = strings.Repeat("e", 40) }, CleanupChanged},
		{"not finished", func(r *cleanupRig) { r.state = "1" }, CleanupChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCleanupRig(t, db, config.DebridAllDebrid, 7200+i)
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			hash := r.hash
			src := p.sources.Choices
			p.sources.Choices = func(ctx context.Context, _ []string) ([]core.Release, []core.Release, error) {
				now := r.hash
				r.hash = hash
				defer func() { r.hash = now }()
				return src(ctx, []string{hash})
			}
			r.at, r.arrive = 2, func() { tc.change(r) } // after the item was read
			if tc.name == "another hash" {
				r.arrive = nil
				r.keep = func(KeepRemoval) (bool, error) { r.hash = strings.Repeat("e", 40); return false, nil }
			}
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != tc.want || err != nil || (r.deletes == 1) != (tc.want == CleanupRemoved) {
				t.Fatalf("%+v, %d deletes, %v", res, r.deletes, err)
			}
		})
	}
}

// Spare copies: the one Keep points to stays, else a finished one, else the
// oldest. It is refused also when it is asked for, and no other copy goes
// unless the one that stays is there at that time.
func TestCleanupDuplicates(t *testing.T) {
	db := store.OpenTest(t)
	serial := 8000
	for _, kind := range cleanupKinds {
		// A failed or unfinished item, which only this kind's rule tells apart.
		other := map[string]string{config.DebridRealDebrid: "error", config.DebridAllDebrid: "8", config.DebridTorBox: `"download_state":"error"`}[kind]
		for _, tc := range []struct {
			name  string
			set   func(r *cleanupRig, a, b *cleanupCopy)
			later func(r *cleanupRig, a, b *cleanupCopy) // after the preview
			stays int                                    // as the preview says
			gone  []int                                  // rows removed when all are asked for, in order
			fails bool                                   // nothing is known: nothing goes
		}{
			{"the oldest", func(r *cleanupRig, a, b *cleanupCopy) { a.added = r.added.Add(-time.Hour) }, nil, 1, []int{0, 2}, false},
			{"same time", func(r *cleanupRig, a, b *cleanupCopy) {}, nil, 0, []int{1, 2}, false},
			{"same time, listed in another order", func(r *cleanupRig, a, b *cleanupCopy) {
				a.id = fmt.Sprint(1000 + serial - 1)
			}, nil, 1, []int{0, 2}, false},
			{"a finished one before an older one", func(r *cleanupRig, a, b *cleanupCopy) {
				r.state, a.state = other, other
				a.added = r.added.Add(-time.Hour)
			}, nil, 2, map[bool][]int{false: {0, 1}}[kind == config.DebridAllDebrid], false},
			{"an undated one last", func(r *cleanupRig, a, b *cleanupCopy) { r.added = time.Time{} }, nil, 1, []int{2}, false},
			{"the one Keep points to", func(r *cleanupRig, a, b *cleanupCopy) {
				a.added = r.added.Add(-time.Hour)
				r.keep = func(i KeepRemoval) (bool, error) { return i.ThisItem && i.ItemID == b.id || !i.ThisItem, nil }
			}, nil, 2, nil, false}, // the others are copies of a kept item
			{"the first gone meanwhile", func(r *cleanupRig, a, b *cleanupCopy) { a.added = r.added.Add(-time.Hour) },
				func(r *cleanupRig, a, b *cleanupCopy) { a.gone = true }, 1, []int{2}, false},
			{"the first replaced meanwhile", func(r *cleanupRig, a, b *cleanupCopy) { a.added = r.added.Add(-time.Hour) },
				func(r *cleanupRig, a, b *cleanupCopy) { a.added = r.added.Add(-2 * time.Hour) }, 1, []int{2}, false},
			{"the first not readable", func(r *cleanupRig, a, b *cleanupCopy) { a.added = r.added.Add(-time.Hour) },
				func(r *cleanupRig, a, b *cleanupCopy) { a.unread = true }, 1, nil, true},
			{"all others gone meanwhile", func(r *cleanupRig, a, b *cleanupCopy) {},
				func(r *cleanupRig, a, b *cleanupCopy) { a.gone, b.gone = true, true }, 0, nil, false},
		} {
			serial += 10
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				r := newCleanupRig(t, db, kind, serial)
				a := &cleanupCopy{id: fmt.Sprint(1000 + serial + 1), state: r.state, added: r.added}
				b := &cleanupCopy{id: fmt.Sprint(1000 + serial + 2), state: r.state, added: r.added}
				r.copies = []*cleanupCopy{a, b}
				tc.set(r, a, b)
				p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if err != nil {
					t.Fatal(err)
				}
				if got := p.Duplicates(); len(got) != 1 || got[0].Hash != r.hash || !slices.Equal(got[0].Rows, []int{0, 1, 2}) || got[0].Stays != tc.stays {
					t.Fatalf("%+v, want row %d to stay", got, tc.stays)
				}
				if tc.later != nil {
					tc.later(r, a, b)
				}
				ids := []string{r.id, a.id, b.id}
				var want []string
				for _, i := range tc.gone {
					want = append(want, ids[i])
				}
				for i := range ids { // the one that stays is asked for too
					res, err := p.duplicate(t.Context(), i)
					if tc.fails {
						if i != 1 && (res.Outcome != CleanupLater || err != nil) {
							t.Errorf("row %d: %+v %v", i, res, err)
						}
						continue
					}
					if err != nil || (res.Outcome == CleanupRemoved) != slices.Contains(tc.gone, i) {
						t.Errorf("row %d: %+v %v", i, res, err)
					}
				}
				if !slices.Equal(r.removed, want) {
					t.Errorf("removed %v, want %v", r.removed, want)
				}
				if left := p.Duplicates(); tc.name == "same time" && len(left) != 0 {
					t.Errorf("still doubled: %+v", left)
				}
			})
		}
		t.Run(kind+"/items nobody wants", func(t *testing.T) {
			serial += 10
			r := newCleanupRig(t, db, kind, serial)
			r.copies = []*cleanupCopy{{id: fmt.Sprint(1000 + serial + 1), state: r.state, added: r.added}}
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			if one, both := p.LastCopies([]int{0}), p.LastCopies([]int{1, 0, 0}); len(one) != 0 || !slices.Equal(both, []int{0}) {
				t.Fatalf("last copies %v, %v", one, both)
			}
			if res, err := p.confirmed(t.Context(), 1, false); res.Outcome != CleanupRemoved || err != nil {
				t.Fatalf("%+v %v", res, err)
			}
			if got := p.LastCopies([]int{0}); !slices.Equal(got, []int{0}) {
				t.Fatalf("the last copy is not said: %v", got)
			}
			if res, err := p.duplicate(t.Context(), 0); res.Outcome != CleanupSkipped || !slices.Equal(res.Reasons, []CleanupReason{CleanupStays}) || err != nil {
				t.Fatalf("a single copy counted as spare: %+v %v", res, err)
			}
			if p, _, _, err = r.PreviewCleanup(t.Context(), "account", r.sources()); err != nil {
				t.Fatal(err)
			}
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupRemoved || err != nil {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

// cleanupFileList is a file list as the kind writes it: a letter is a file,
// a capital one the same file with another size. "?" cannot be read, and "-"
// says of no file that it is selected.
// Real-Debrid lists what is not selected too.
func cleanupFileList(kind, held string) string {
	var files, links []string
	for i, name := range "abc" {
		size := 5
		at := strings.IndexRune(held, name)
		if at < 0 {
			if at = strings.IndexRune(held, name-'a'+'A'); at >= 0 {
				size = 6
			}
		}
		switch kind {
		case config.DebridRealDebrid:
			files = append(files, fmt.Sprintf(`{"id":%d,"path":"/%c.mkv","bytes":%d,"selected":%d}`, i+1, name, size, boolInt(at >= 0)))
		case config.DebridAllDebrid:
			if at >= 0 {
				files = append(files, fmt.Sprintf(`{"n":"%c.mkv","s":%d,"l":"https://p.invalid/%d"}`, name, size, i+1))
			} else if held == "-" {
				files = append(files, fmt.Sprintf(`{"n":"%c.mkv","s":%d}`, name, size))
			}
		default:
			if at >= 0 {
				files = append(files, fmt.Sprintf(`{"id":%d,"name":"%c.mkv","size":%d}`, i+1, name, size))
			}
		}
		if at >= 0 {
			links = append(links, fmt.Sprintf(`"https://p.invalid/%d"`, i+1))
		}
	}
	list := "[" + strings.Join(files, ",") + "]"
	if held == "?" {
		list = "[null]"
	}
	if kind == config.DebridAllDebrid {
		return list
	}
	return `"files":` + list + `,"links":[` + strings.Join(links, ",") + `]`
}

// A copy goes as a spare, or without the owner's word, only when another one
// has every file of it. Of equal ones the order decides, and it is the first
// row's here: the others were added at the same time and come after it.
func TestCleanupCopiesByFiles(t *testing.T) {
	db := store.OpenTest(t)
	serial := 20000
	for _, kind := range cleanupKinds {
		for _, tc := range []struct {
			held  []string // of each row
			spare []int    // rows that go when all are asked for as spares, in order
			last  []int    // rows that need the word when asked for alone
		}{
			{[]string{"abc", "abc"}, []int{1}, nil},
			{[]string{"abc", "a"}, []int{1}, []int{0}},
			{[]string{"a", "abc"}, []int{0}, []int{1}},
			{[]string{"ab", "bc"}, nil, []int{0, 1}},
			{[]string{"ab", "bc", "abc"}, []int{0, 1}, []int{2}},
			{[]string{"a", "ab", "abc"}, []int{0, 1}, []int{2}},
			{[]string{"ab", "ab", "c"}, []int{1}, []int{2}},
			{[]string{"a", "A"}, nil, []int{0, 1}},
			{[]string{"ab", "Ab"}, nil, []int{0, 1}},
			{[]string{"a", "?"}, nil, []int{0}},
			{[]string{"?", "a"}, nil, []int{1}},
			{[]string{"a", "?", "a"}, []int{2}, nil},
			{[]string{"a", "-"}, nil, []int{0}},
			{[]string{"-", "a"}, nil, []int{1}},
		} {
			rig := func(t *testing.T) (*cleanupRig, *CleanupPreview, []string) {
				serial += 10
				r := newCleanupRig(t, db, kind, serial)
				r.files = cleanupFileList(kind, tc.held[0])
				ids := []string{r.id}
				for i, held := range tc.held[1:] {
					c := &cleanupCopy{id: fmt.Sprint(1000 + serial + i + 1), state: r.state, added: r.added, files: cleanupFileList(kind, held)}
					r.copies, ids = append(r.copies, c), append(ids, c.id)
				}
				p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if err != nil {
					t.Fatal(err)
				}
				return r, p, ids
			}
			name := kind + "/" + strings.Join(tc.held, " ")
			t.Run(name+"/spares", func(t *testing.T) {
				r, p, ids := rig(t)
				var want []string
				for i, held := range tc.held {
					goes := slices.Contains(tc.spare, i)
					if goes {
						want = append(want, ids[i])
					}
					why := []CleanupReason{CleanupStays}
					if held == "?" || held == "-" {
						why = []CleanupReason{CleanupFiles}
					}
					res, err := p.duplicate(t.Context(), i)
					if err != nil || (res.Outcome == CleanupRemoved) != goes || !goes && (res.Outcome != CleanupSkipped || !slices.Equal(res.Reasons, why)) {
						t.Errorf("row %d: %+v %v", i, res, err)
					}
				}
				if !slices.Equal(r.removed, want) {
					t.Errorf("removed %v, want %v", r.removed, want)
				}
			})
			for i, held := range tc.held {
				t.Run(fmt.Sprintf("%s/row %d alone", name, i), func(t *testing.T) {
					r, p, _ := rig(t)
					want := CleanupRemoved
					if held == "?" || held == "-" {
						want = CleanupSkipped
					} else if slices.Contains(tc.last, i) {
						want = CleanupLastCopy
					}
					if res, err := p.confirmed(t.Context(), i, false); err != nil || res.Outcome != want || (len(r.removed) != 0) != (want == CleanupRemoved) {
						t.Fatalf("%+v %v, removed %v, want %s", res, err, r.removed, want)
					}
					if want != CleanupLastCopy {
						return
					}
					if res, err := p.confirmed(t.Context(), i, true); err != nil || res.Outcome != CleanupRemoved {
						t.Fatalf("with the word: %+v %v", res, err)
					}
				})
			}
		}
	}
}

// The last of several copies goes only with the owner's word, also when it
// was another preview that removed the others.
func TestCleanupLastCopy(t *testing.T) {
	db := store.OpenTest(t)
	serial := 5000
	for _, kind := range cleanupKinds {
		for shown := 1; shown <= 3; shown++ {
			for gone := 0; gone < shown; gone++ {
				for _, how := range []string{"by another preview", "elsewhere", "by this preview"} {
					serial += 5
					t.Run(fmt.Sprintf("%s/%d shown, %d gone %s", kind, shown, gone, how), func(t *testing.T) {
						r := newCleanupRig(t, db, kind, serial)
						for i := 1; i < shown; i++ {
							r.copies = append(r.copies, &cleanupCopy{id: fmt.Sprint(1000 + serial + i), state: r.state, added: r.added})
						}
						preview := func() *CleanupPreview {
							p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
							if err != nil {
								t.Fatal(err)
							}
							return p
						}
						p := preview()
						by := p
						if how == "by another preview" {
							by = preview()
						}
						for i := range gone {
							if how != "elsewhere" {
								if res, err := by.duplicate(t.Context(), i+1); res.Outcome != CleanupRemoved || err != nil {
									t.Fatalf("%+v %v", res, err)
								}
							}
							r.copies[i].gone = true
						}
						deletes := r.deletes
						last := shown > 1 && gone == shown-1
						if last {
							for range 2 {
								if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupLastCopy || err != nil || r.deletes != deletes {
									t.Fatalf("without the word: %+v %v, %d deletes", res, err, r.deletes-deletes)
								}
							}
						}
						if res, err := p.confirmed(t.Context(), 0, last); res.Outcome != CleanupRemoved || err != nil || r.deletes != deletes+1 {
							t.Fatalf("%+v %v, %d deletes", res, err, r.deletes-deletes)
						}
					})
				}
			}
		}
		// A copy that is not finished does not stand in for one that is.
		states := map[string]map[string]string{
			"finished": {kind: obsHeld(kind)},
			"failed":   {config.DebridRealDebrid: "error", config.DebridAllDebrid: "8", config.DebridTorBox: `"download_state":"error"`},
			"waiting":  {config.DebridRealDebrid: "waiting_files_selection", config.DebridAllDebrid: "1", config.DebridTorBox: `"download_state":"downloading"`},
		}
		for state := range states {
			for other := range states {
				serial += 5
				t.Run(kind+"/"+state+", another "+other, func(t *testing.T) {
					r := newCleanupRig(t, db, kind, serial)
					r.state = states[state][kind]
					r.copies = []*cleanupCopy{{id: fmt.Sprint(1000 + serial + 1), state: states[other][kind], added: r.added}}
					p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
					if err != nil {
						t.Fatal(err)
					}
					needs := state == "finished" && other != "finished"
					one, both := []int(nil), []int{1}
					if needs {
						one, both = []int{0}, []int{0, 1}
					}
					if got, all := p.LastCopies([]int{0}), p.LastCopies([]int{0, 1}); !slices.Equal(got, one) || !slices.Equal(all, both) {
						t.Errorf("last copies %v and %v, want %v and %v", got, all, one, both)
					}
					want := CleanupRemoved
					if state == "waiting" || state == "failed" && kind == config.DebridAllDebrid {
						want = CleanupSkipped // no clean-up removes it
					}
					if needs {
						if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupLastCopy || err != nil || r.deletes != 0 {
							t.Fatalf("without the word: %+v %v, %d deletes", res, err, r.deletes)
						}
					}
					if res, err := p.confirmed(t.Context(), 0, needs); res.Outcome != want || err != nil || (r.deletes == 1) != (want == CleanupRemoved) {
						t.Fatalf("%+v %v, %d deletes, want %s", res, err, r.deletes, want)
					}
				})
			}
		}
		t.Run(kind+"/the other copy cannot be read", func(t *testing.T) {
			serial += 5
			r := newCleanupRig(t, db, kind, serial)
			r.copies = []*cleanupCopy{{id: fmt.Sprint(1000 + serial + 1), state: r.state, added: r.added}}
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			r.copies[0].unread = true
			if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupLater || err != nil || r.deletes != 0 {
				t.Fatalf("%+v %v, %d deletes", res, err, r.deletes)
			}
		})
	}
}

// What a row came to is said again whatever has happened to the preview or
// the server since.
func TestCleanupResultStays(t *testing.T) {
	db := store.OpenTest(t)
	r := newCleanupRig(t, db, config.DebridTorBox, 7300)
	p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
	if err != nil {
		t.Fatal(err)
	}
	r.status = 502
	first, err := p.confirmed(t.Context(), 0, false)
	if first.Outcome != CleanupUnclear || err == nil {
		t.Fatalf("%+v %v", first, err)
	}
	r.cleaning.Store(true)
	if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupUnclear || err != nil || r.deletes != 1 {
		t.Fatalf("while another runs: %+v %v", res, err)
	}
	r.cleaning.Store(false)
	r.Close()
	if res, err := p.confirmed(t.Context(), 0, false); res.Outcome != CleanupUnclear || err != nil || r.deletes != 1 {
		t.Fatalf("after the end: %+v %v", res, err)
	}
}

// The engine keeps a file another file of the release replaced: for the
// clean-up and for the leases other servers read.
func TestEngineReplacedFile(t *testing.T) {
	r := newEngineRig(t, 256<<10, -1)
	first, err := r.eng.acquireFile(t.Context(), "release", r.pl)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := DecodePayload(r.pl)
	next := p
	next.TorrentID, next.Path, next.FileID = "another", "another/"+p.Path, "another"
	second := r.eng.newFile("release", next)
	r.eng.mu.Lock()
	r.eng.files["release"] = second
	r.eng.refLocked(second)
	r.eng.mu.Unlock()
	open := func() (n int) {
		for _, f := range r.eng.knownFiles() {
			if f == first {
				n++
			}
		}
		if r.eng.openTorrents()[leaseKey{p.Provider, p.TorrentID}] {
			n++
		}
		return n
	}
	if open() != 2 {
		t.Fatal("the replaced file is no longer seen")
	}
	r.eng.releaseFile(first)
	if open() != 0 {
		t.Fatal("a closed file stayed open")
	}
	r.eng.releaseFile(second)
	if len(r.eng.reading) != 0 {
		t.Fatal("reading not empty")
	}
}

// An open that starts while the owner's removal is out does not get a file.
func TestEngineOpenDuringRemoval(t *testing.T) {
	r := newEngineRig(t, 256<<10, -1)
	p, _ := DecodePayload(r.pl)
	key := removalKey{r.svc.accountOf(p.Provider), p.TorrentID}
	r.svc.pendingRemovals = map[removalKey]*pendingRemoval{key: {owner: true, sent: true, kind: p.Kind, refs: 1}}
	if f, err := r.eng.acquireFile(t.Context(), "release", r.pl); !errors.Is(err, ErrGone) {
		t.Fatalf("opened %v: %v", f, err)
	}
	if len(r.eng.knownFiles()) != 0 {
		t.Fatal("left a file open")
	}
	pending := &pendingRemoval{owner: true, kind: p.Kind, refs: 1}
	r.svc.pendingRemovals = map[removalKey]*pendingRemoval{{"another login", p.TorrentID}: pending}
	f, err := r.eng.acquireFile(t.Context(), "release", r.pl)
	if err != nil || !pending.taken.Load() {
		t.Fatalf("removal not stopped: %v", err)
	}
	r.eng.releaseFile(f)

	// A held payload meets the owner's removal the same way, and leaves
	// every other removal to Keep.
	held := p
	held.Held = true
	for _, tc := range []struct {
		name                string
		owner, sent, opened bool
	}{{"the owner's", true, false, true}, {"the owner's that left", true, true, false}, {"another", false, false, true}} {
		pending := &pendingRemoval{owner: tc.owner, sent: tc.sent, kind: p.Kind, refs: 1}
		r.svc.pendingRemovals = map[removalKey]*pendingRemoval{key: pending}
		f, err := r.eng.acquireFile(t.Context(), "release", held.Encode())
		if (err == nil) != tc.opened || !tc.opened && !errors.Is(err, ErrGone) || pending.taken.Load() != tc.owner {
			t.Errorf("held, %s: %v, taken up %t", tc.name, err, pending.taken.Load())
		}
		if err == nil {
			r.eng.releaseFile(f)
		}
	}

	// A removal that leaves after the open's first look, before the file
	// counts as open.
	pending = &pendingRemoval{owner: true, kind: p.Kind, refs: 1}
	setPending := func(p *pendingRemoval) {
		r.svc.playTrialsMu.Lock()
		defer r.svc.playTrialsMu.Unlock()
		r.svc.pendingRemovals = map[removalKey]*pendingRemoval{key: p}
	}
	setPending(pending)
	clearing := make(chan struct{})
	r.eng.mu.Lock()
	r.eng.clearingDisk = map[string]chan struct{}{"other": clearing}
	r.eng.mu.Unlock()
	got := make(chan error, 1)
	go func() {
		_, err := r.eng.acquireFile(t.Context(), "other", r.pl)
		got <- err
	}()
	waitFor(t, "the first look", pending.taken.Load)
	setPending(&pendingRemoval{owner: true, sent: true, kind: p.Kind, refs: 1})
	r.eng.mu.Lock()
	delete(r.eng.clearingDisk, "other")
	r.eng.mu.Unlock()
	close(clearing)
	if err := <-got; !errors.Is(err, ErrGone) {
		t.Fatalf("opened after the removal: %v", err)
	}
}

// The stamp is the database's, and recovery leaves a removal alone while
// its sender is alive in this process.
func TestCleanupRecoveryWaitsForSender(t *testing.T) {
	db := store.OpenTest(t)
	r := newCleanupRig(t, db, config.DebridRealDebrid, 8000)
	p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
	if err != nil {
		t.Fatal(err)
	}
	now := r.now
	r.now = func() time.Time { return now().Add(1000 * time.Hour) }
	recovered := false
	var began int64
	if err := db.QueryRowContext(t.Context(), `SELECT `+store.ClockMillisSQL(store.DialectOf(db))).Scan(&began); err != nil {
		t.Fatal(err)
	}
	r.onDelete = func() {
		recovered = true
		var stamp, clock int64
		if err := db.QueryRowContext(t.Context(), `SELECT remove_started_at FROM debrid_claims WHERE item_id=? AND remove_state='removing'`, r.id).Scan(&stamp); err != nil {
			t.Error(err)
		}
		if err := db.QueryRowContext(t.Context(), `SELECT `+store.ClockMillisSQL(store.DialectOf(db))).Scan(&clock); err != nil || stamp < began || stamp > clock {
			t.Errorf("stamp %d, database clock %d to %d: %v", stamp, began, clock, err)
		}
		// The account's configuration is gone meanwhile, which alone would
		// settle the record as a leftover without a request.
		if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET provider_id='gone' WHERE item_id=?`, r.id); err != nil {
			t.Error(err)
		}
		late := func(context.Context) (time.Time, error) { return time.UnixMilli(clock).Add(24 * time.Hour), nil }
		page, err := r.RecoverKeepRemovals(context.WithoutCancel(t.Context()), late, "", 10, nil)
		if err != nil || page.Removed != 0 || len(page.Leftovers) != 0 || page.NextAt.IsZero() {
			t.Errorf("recovery settled a live removal: %+v %v", page, err)
		}
	}
	if removed, err := cleanupRemoved(p.confirmed(t.Context(), 0, false)); !removed || err != nil || !recovered {
		t.Fatalf("removed %t: %v", removed, err)
	}
	flushClaims(t, r.claims)
	var state, by string
	if err := db.QueryRowContext(t.Context(), `SELECT remove_state,removed_by FROM debrid_claims WHERE item_id=?`, r.id).Scan(&state, &by); err != nil || state != "removed" || by != string(reasonOwnerConfirmed) {
		t.Fatalf("record %s %s: %v", state, by, err)
	}
}

// Close, or the caller, in the middle: Close waits, and the record stays
// for recovery on the next start. When the caller stops it before the
// request, the removal may also settle its record itself: nothing left.
func TestCleanupStops(t *testing.T) {
	db := store.OpenTest(t)
	for i, kind := range cleanupKinds {
		for j, stop := range []string{"shutdown before the request", "caller before the request", "shutdown during the request"} {
			t.Run(kind+"/"+stop, func(t *testing.T) {
				r := newCleanupRig(t, db, kind, 9000+10*i+j)
				p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				closed := make(chan struct{})
				shutdown := func() {
					go func() { r.Close(); close(closed) }()
					<-r.lifeDone()
				}
				switch j {
				case 0:
					r.at, r.arrive = 3, shutdown
				case 1:
					r.at, r.arrive = 3, cancel
					close(closed)
				case 2:
					r.onDelete = func() {
						shutdown()
						select {
						case <-closed:
							t.Error("Close did not wait for the removal")
						default:
						}
					}
				}
				_, err = cleanupRemoved(p.confirmed(ctx, 0, false))
				if want := map[bool]int{true: 1}[j == 2]; r.deletes != want || j != 2 && err == nil {
					t.Fatalf("%d deletes: %v", r.deletes, err)
				}
				<-closed
				if j == 1 {
					flushClaims(t, r.claims)
				}
				var state string
				if err := db.QueryRowContext(t.Context(), `SELECT remove_state FROM debrid_claims WHERE item_id=?`, r.id).Scan(&state); err != nil || j == 0 && state != removeStarting || j == 1 && state != removeStarting && state != removeKept {
					t.Fatalf("record %q: %v", state, err)
				}
			})
		}
	}
}

func (s *Service) lifeDone() <-chan struct{} {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	return s.life.Done()
}

func TestCleanupPrunesOnlySettled(t *testing.T) {
	db := store.OpenTest(t)
	r := newCleanupRig(t, db, config.DebridRealDebrid, 8100)
	r.claim("a", string(reasonOwnerConfirmed), claimNotAdded, "", removeStarting, "removing", r.hash)
	r.claim("a", string(reasonOwnerConfirmed), claimNotAdded, "", removeKept, "settled", r.hash)
	r.claims.prune(obsTime)
	flushClaims(t, r.claims)
	var id string
	if err := db.QueryRowContext(t.Context(), `SELECT item_id FROM debrid_claims`).Scan(&id); err != nil || id != "removing" {
		t.Fatalf("left %q: %v", id, err)
	}
}

func TestCleanupUnavailable(t *testing.T) {
	db := store.OpenTest(t)
	r := newCleanupRig(t, db, config.DebridRealDebrid, 8200)
	node := clusterbus.NewHub().Node("a")
	p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
	if err != nil {
		t.Fatal(err)
	}
	r.SetCluster(node)
	if _, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources()); !errors.Is(err, ErrCleanupCluster) || !errors.Is(err, ErrCleanupUnavailable) {
		t.Fatal(err)
	}
	if removed, err := cleanupRemoved(p.confirmed(t.Context(), 0, false)); removed || !errors.Is(err, ErrCleanupCluster) || r.deletes != 0 {
		t.Fatal(removed, err)
	}
	r.SetCluster(nil)
	for _, version := range []int{12, 14, 15} {
		db := store.OpenTest(t)
		r := newCleanupRig(t, db, config.DebridRealDebrid, 8300+version)
		r.exec(`DELETE FROM schema_migrations WHERE component='debrid' AND version=?`, version)
		if _, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources()); !errors.Is(err, ErrCleanupNotReady) {
			t.Fatalf("index %d: %v", version, err)
		}
	}
	for _, kind := range []string{config.DebridDebridLink, config.DebridOffcloud, config.DebridTorrin} {
		s, _ := obsService(t, []string{kind}, nil)
		s.db, s.claims = db, r.claims
		s.cleanupTurn.Store(1)
		s.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return false, nil })
		if _, _, _, err := s.PreviewCleanup(t.Context(), "id-"+kind, r.sources()); !errors.Is(err, ErrCleanupUnsupported) || !errors.Is(err, ErrUnsupported) {
			t.Fatalf("%s: %v", kind, err)
		}
		s.claims = nil
	}
}

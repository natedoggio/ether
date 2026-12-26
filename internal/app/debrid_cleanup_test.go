package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// cleanupBox is a TorBox account with one finished item for each hash, with the
// ids 100 and on.
type cleanupBox struct {
	mu     sync.Mutex
	hashes []string
	gone   []int
}

func (f *cleanupBox) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := func(i int) string {
		return fmt.Sprintf(`{"id":%d,"hash":"%s","name":"item %d","size":43,"created_at":"2026-01-01T00:00:00Z","download_state":"cached","download_present":true,"download_finished":true,"files":[{"id":1,"name":"a.mkv","size":43}]}`, 100+i, f.hashes[i], i)
	}
	body, status := `{"success":true,"data":[]}`, http.StatusOK
	switch id := r.URL.Query().Get("id"); {
	case strings.HasSuffix(r.URL.Path, "/controltorrent"):
		var in struct {
			ID int `json:"torrent_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.gone, body = append(f.gone, in.ID), `{"success":true,"data":null}`
	case strings.HasSuffix(r.URL.Path, "/me"):
		body = `{"success":true,"data":{"email":"me","plan":1}}`
	case strings.HasSuffix(r.URL.Path, "/mylist"):
		var rows []string
		for i := range f.hashes {
			if !slices.Contains(f.gone, 100+i) && (id == "" || id == fmt.Sprint(100+i)) {
				rows = append(rows, row(i))
			}
		}
		switch {
		case id == "":
			body = `{"success":true,"data":[` + strings.Join(rows, ",") + `]}`
		case len(rows) == 1:
			body = `{"success":true,"data":` + rows[0] + `}`
		default:
			body, status = `{"success":false,"error":"ITEM_NOT_FOUND"}`, http.StatusNotFound
		}
	}
	return &http.Response{Request: r, StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// On a whole server a clean-up knows every record that something still wants an
// item: the pins and choices, and all that Keep writes. What only mentions a
// torrent keeps nothing.
func TestDebridAccountCleanup(t *testing.T) {
	box := &cleanupBox{}
	a := setupTestAppConfigured(t, false, Options{debridProviderOptions: debrid.ProviderOptions{HTTPClient: &http.Client{Transport: box}}}, nil)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	token := ""
	send := func(method, path, body string, want int, into any) {
		t.Helper()
		r := httptest.NewRequest(method, "http://localhost/ether/api"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1000"
		r.Header.Set("X-Ether-Request", "1")
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		if into != nil {
			must(json.Unmarshal(w.Body.Bytes(), into))
		}
	}
	var out struct {
		Token, ID, State string
		Error            struct{ Code, Message string }
		Outcomes         map[string]int
	}
	const login = `{"username":"keeper","password":"a long test password"}`
	send("POST", "/setup/local", login, http.StatusOK, nil)
	send("POST", "/auth/local", login, http.StatusOK, &out)
	token = out.Token
	send("PUT", "/config/debrid", `{"providers":[{"id":"box","name":"Box","kind":"torbox","apiKey":"test-key","enabled":true}]}`, http.StatusOK, nil)

	// Keep's records of one title and one torrent each.
	episode := func(i int) core.RatingKey { return core.EpisodeKey(7, 1, i) }
	keeps := int64(0)
	title := func(i int) int64 {
		t.Helper()
		keeps++
		exec(`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) VALUES(?,?,'HD',0,0)`, 900+keeps, episode(i))
		exec(`INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?)`, 900+keeps, episode(i))
		return 900 + keeps
	}
	hold := func(hash string, titles ...int) (keep int64) {
		t.Helper()
		exec(`INSERT INTO keep_holds(protocol,content_key,created_at) VALUES('torrent',?,1)`, hash)
		for _, i := range titles {
			keep = title(i)
			exec(`UPDATE keep_bindings SET hold_id=(SELECT id FROM keep_holds WHERE content_key=?) WHERE keep_id=?`, hash, keep)
		}
		exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,updated_at) SELECT id,'box','someone',?,'matched','present',1 FROM keep_holds WHERE content_key=?`, fmt.Sprint(99+len(box.hashes)), hash)
		return keep
	}
	job := func(keep int64, i int, status, resume string) {
		t.Helper()
		exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,resume_release,created_at,updated_at) VALUES(?,?,1,1,'retry',?,?,0,0)`, keep, episode(i), status, resume)
	}
	pick := func(hash string) string {
		return `{"v":1,"source":"s","release":"r","content":"` + hash + `"}`
	}
	torrent := func(hash string) core.Release {
		return core.Release{ID: "r-" + hash, Name: "release", Protocol: core.ProtocolTorrent, InfoHash: hash}
	}
	cases := []struct {
		name, want string // the reason, "" for none
		titles     int
		set        func(hash string)
	}{
		{"nothing knows it", "", 0, func(string) {}},
		{"a strict pin", "pinned", 0, func(hash string) {
			_, err := a.resolver.Pin(ctx, core.MovieKey(1), "", torrent(hash), "")
			must(err)
		}},
		{"a preferred pin", "pinned", 0, func(hash string) {
			_, err := a.resolver.PinWithFallback(ctx, core.MovieKey(2), "", torrent(hash), "", true)
			must(err)
		}},
		{"a pin of the disk cache", "pinned", 0, func(hash string) {
			payload := debrid.Payload{Key: hash, InfoHash: hash, Size: 1, Provider: "gone", Kind: "torbox", TorrentID: "1"}.Encode()
			exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES('cached|s1e1',?,?)`, string(payload), time.Now().Unix())
			must(a.cache.Pin("cached", "owner"))
		}},
		{"a pin of the disk cache not played for weeks", "pinned", 0, func(hash string) {
			exec(`INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES('source','long ago',?)`, "bt:"+hash)
			must(a.cache.Pin("long ago", "owner"))
		}},
		{"a version a viewer remembers", "chosen", 0, func(hash string) {
			raw, err := json.Marshal(torrent(hash))
			must(err)
			exec(`INSERT INTO resolver_viewer_choices(user_id,rating_key,release_id,release_json,chosen_at) VALUES(1,1,'r',?,1)`, string(raw))
		}},
		{"a pack Keep holds for two episodes", "kept", 2, func(hash string) { hold(hash, 1, 2) }},
		{"an episode that has another number now", "kept", 1, func(hash string) {
			exec(`UPDATE keep_bindings SET story='x',story_number='S1E9',renumbered_revision=revision,renumbered_at=1 WHERE keep_id=?`, hold(hash, 3))
		}},
		{"an open add of Keep", "kept", 1, func(hash string) {
			exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,item_id,authorized_at,read_at,updated_at)
 VALUES('d','box','torbox','someone','','`+hash+`','keep-new',1,1,?,'c','i','','acked','998',1,1,1)`, episode(4))
		}},
		{"a release picked for a title", "wanted", 0, func(hash string) { job(title(5), 5, "waiting", pick(hash)) }},
		{"a pick that ended", "", 0, func(hash string) { job(title(6), 6, "failed", pick(hash)) }},
		{"a title Keep let go", "kept_before", 0, func(hash string) { hold(hash) }},
		{"a download that stalled there", "", 0, func(hash string) {
			exec(`INSERT INTO keep_exclusions(account_fp,content_key,reason,stalled_at,until) VALUES('someone',?,'stalled',1,4102444800000)`, hash)
		}},
		{"a list of candidates", "", 0, func(hash string) {
			exec(`INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates,choices) VALUES(?,?,1,1,'HD',1,?,?)`, title(7), episode(7), `[{"hash":"`+hash+`"}]`, "["+pick(hash)+"]")
		}},
		{"a list of a season", "", 0, func(hash string) {
			exec(`INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile,ranked,choices) VALUES(?,?,7,1,1,1,'HD','',?)`, title(8), episode(8), "["+pick(hash)+"]")
		}},
	}
	for i, tc := range cases {
		hash := fmt.Sprintf("%040x", 0xb00+i)
		box.hashes = append(box.hashes, hash)
		tc.set(hash)
	}

	// A pinned release from Usenet is of no account.
	exec(`INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES('news','from usenet','0a1b')`)
	must(a.cache.Pin("from usenet", "owner"))
	// What viewers remember of other torrents counts for nothing, however much.
	other, err := json.Marshal(torrent(strings.Repeat("e", 40)))
	must(err)
	exec(`INSERT INTO resolver_viewer_choices(user_id,rating_key,release_id,release_json,chosen_at)
 WITH RECURSIVE n(i) AS (SELECT 100 UNION ALL SELECT i+1 FROM n WHERE i<16100) SELECT 2,i,'r',?,1 FROM n`, string(other))

	send("POST", "/debrid/cleanup/preview", `{"account":"box"}`, http.StatusConflict, &out)
	if out.Error.Code != "cleanup_off" {
		t.Fatalf("before it is on: %+v", out)
	}
	// Nothing in the server turns it on by writing the settings.
	for _, save := range []func(func(*config.Config) error) error{a.saveValidated, a.cfg.Update} {
		must(save(func(c *config.Config) error { c.Debrid.AccountCleanup = true; return nil }))
		if a.cfg.Get().Debrid.AccountCleanup || a.debrid.Config().AccountCleanup {
			t.Fatal("an update of the settings turned the clean-up on")
		}
	}
	send("PUT", "/debrid/cleanup/setting", `{"enabled":true}`, http.StatusOK, nil)
	send("POST", "/debrid/cleanup/preview", `{"account":"box"}`, http.StatusCreated, &out)
	preview := "/debrid/cleanup/preview/" + out.ID
	var list struct {
		Items []struct {
			Index, KeptForCount int
			Reasons             []string
		}
	}
	send("GET", preview+"/items?sort=name", "", http.StatusOK, &list)
	if len(list.Items) != len(cases) {
		t.Fatalf("%d items, want %d", len(list.Items), len(cases))
	}
	var chosen []string
	want := []int{}
	for _, it := range list.Items {
		tc := cases[it.Index]
		if got := strings.Join(it.Reasons, " "); got != tc.want || it.KeptForCount != tc.titles {
			t.Errorf("%s: %q for %d titles, want %q for %d", tc.name, got, it.KeptForCount, tc.want, tc.titles)
		}
		if tc.want == "" {
			chosen, want = append(chosen, fmt.Sprintf(`{"index":%d,"ask":"remove"}`, it.Index)), append(want, 100+it.Index)
		}
	}
	// The whole way with what is left.
	send("POST", preview+"/confirm", `{"items":[`+strings.Join(chosen, ",")+`]}`, http.StatusOK, &out)
	send("POST", "/debrid/cleanup", `{"token":"`+out.Token+`"}`, http.StatusAccepted, nil)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if send("GET", "/debrid/cleanup", "", http.StatusOK, &out); out.State == "finished" || out.State == "failed" {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the clean-up stays %+v", out)
		}
	}
	box.mu.Lock()
	slices.Sort(box.gone)
	slices.Sort(want)
	if out.State != "finished" || out.Outcomes["removed"] != len(want) || !slices.Equal(box.gone, want) {
		t.Errorf("ended %+v, deleted %v, want %v", out, box.gone, want)
	}
	box.mu.Unlock()

	// What cannot be read could be of any item, and so could a pinned release of
	// the disk cache that nothing names.
	refused := func(code, says string) {
		t.Helper()
		want := http.StatusConflict
		if code == "account_failed" || code == "pins_unreadable" {
			want = http.StatusInternalServerError
		}
		if send("POST", "/debrid/cleanup/preview", `{"account":"box"}`, want, &out); out.Error.Code != code || !strings.HasSuffix(out.Error.Message, says) {
			t.Errorf("%+v, want %s", out.Error, code)
		}
	}
	exec(`UPDATE debrid_payloads SET payload='{' WHERE release_key='cached|s1e1'`)
	refused("account_failed", "")
	exec(`DELETE FROM debrid_payloads WHERE release_key='cached|s1e1'`)
	refused("pin_without_hash", "It is: cached")
	must(a.cache.Unpin("cached", "owner"))
	// A job's record is no reason to stop: its title is open whatever that says.
	exec(`UPDATE keep_jobs SET resume_release='{' WHERE status='waiting'`)
	send("POST", "/debrid/cleanup/preview", `{"account":"box"}`, http.StatusCreated, nil)
	exec(`UPDATE keep_jobs SET resume_release='' WHERE status='waiting'`)

	// So could a pin of the disk cache that cannot be read.
	opened, issue := a.cache, a.cacheStartupIssue
	for name, open := range map[string]func(dir string) (*segcache.Cache, error){
		"a damaged file": func(dir string) (*segcache.Cache, error) {
			must(os.WriteFile(filepath.Join(dir, "pins.json"), []byte(`{"version":1,"pins":{"a":[`), 0o600))
			return segcache.Open(dir, 0, a.log)
		},
		"a shared cache": func(dir string) (*segcache.Cache, error) {
			c, err := segcache.OpenShared(dir, 0, a.db, "node", a.log)
			exec(`ALTER TABLE segcache_pins RENAME TO pins_away`)
			return c, err
		},
		"another cache than the one set up": func(dir string) (*segcache.Cache, error) {
			a.cacheStartupIssue = &cacheStartupIssue{dir: "elsewhere", reason: io.EOF}
			return segcache.Open(dir, 0, a.log)
		},
	} {
		cache, err := open(t.TempDir())
		must(err)
		t.Log(name)
		a.cache = cache
		refused("pins_unreadable", "")
		a.cache, a.cacheStartupIssue = opened, issue
		if name == "a shared cache" {
			exec(`ALTER TABLE pins_away RENAME TO segcache_pins`)
		}
		_ = cache.Close()
	}

	// A pin that names no torrent could be of any item. A file of this server is
	// of none, and neither is a release from Usenet.
	_, err = a.resolver.Pin(ctx, core.MovieKey(5), "", core.Release{ID: "news", Name: "news", GUID: "https://news.invalid/1", NZBURL: "https://news.invalid/1.nzb", Indexer: "News", IndexerID: "news"}, "")
	must(err)
	_, err = a.resolver.Pin(ctx, core.MovieKey(3), "", core.Release{ID: "local", GUID: "local-file:1", Protocol: "direct", Size: 5, Name: "a.mkv"}, "")
	must(err)
	send("POST", "/debrid/cleanup/preview", `{"account":"box"}`, http.StatusCreated, nil)
	_, err = a.resolver.Pin(ctx, core.MovieKey(4), "", core.Release{ID: "stream", Name: "the stream", Protocol: core.ProtocolHTTP, StreamURL: "https://addon.invalid/x", StreamOrigin: "https://addon.invalid"}, "")
	must(err)
	refused("pin_without_hash", "It is: the stream")
}

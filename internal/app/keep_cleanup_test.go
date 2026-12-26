package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
)

// cleanedAccount is a TorBox account with one finished item for each hash, with the ids
// 100 and on.
type cleanedAccount struct {
	mu     sync.Mutex
	hashes []string
	names  map[string]string // by hash; "item" and its place for any other
	gone   []int
}

func (f *cleanedAccount) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := func(i int) string {
		name := f.names[f.hashes[i]]
		if name == "" {
			name = fmt.Sprintf("item %d", i)
		}
		return fmt.Sprintf(`{"id":%d,"hash":"%s","name":"%s","size":43,"created_at":"2026-01-01T00:00:00Z","download_state":"cached","download_present":true,"download_finished":true,"files":[{"id":1,"name":"a.mkv","size":43}]}`, 100+i, f.hashes[i], name)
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

// On a whole server, with Keep off, an account clean-up lets nothing go that Keep has a
// use for, by the records as Keep writes them, or that is pinned or chosen. What only
// mentions a torrent keeps nothing.
func TestCleanupKnowsWhatKeepUses(t *testing.T) {
	box := &cleanedAccount{}
	a := setupTestAppConfigured(t, false, Options{debridProviderOptions: debrid.ProviderOptions{HTTPClient: &http.Client{Transport: box}}}, func(c *config.Config) {
		c.ArrIntegrations = []config.ArrIntegration{{ID: "s", Name: "Films 4K", Kind: "radarr", URL: "http://127.0.0.1:1", APIKey: "key", Disabled: true}}
	})
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "box", Kind: config.DebridTorBox, Enabled: true, APIKey: "test-key"}}})

	episode := func(i int) core.RatingKey { return core.EpisodeKey(7, 1, i) }
	keeps := 0
	title := func() int64 {
		t.Helper()
		keeps++
		exec(`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) VALUES(?,?,'HD',0,0)`, 900+keeps, episode(keeps))
		exec(`INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?)`, 900+keeps, episode(keeps))
		return int64(900 + keeps)
	}
	// hold has titles hold the torrent as the item of this account that it is.
	hold := func(hash, item string, titles int) (keep int64) {
		t.Helper()
		exec(`INSERT INTO keep_holds(protocol,content_key,created_at) VALUES('torrent',?,1)`, hash)
		for range titles {
			keep = title()
			exec(`UPDATE keep_bindings SET hold_id=(SELECT id FROM keep_holds WHERE content_key=?) WHERE keep_id=?`, hash, keep)
		}
		exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,updated_at) SELECT id,'box','someone',?,'matched','present',1 FROM keep_holds WHERE content_key=?`, item, hash)
		return keep
	}
	job := func(status, kind, record string) {
		t.Helper()
		exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,resume_release,created_at,updated_at) VALUES(?,?,1,1,?,?,?,0,0)`, title(), episode(keeps), kind, status, record)
	}
	pick := func(hash string, set func(*keep.Pick)) string {
		p := keep.Pick{Version: 1, Source: "s", Release: "r", Content: hash}
		if set != nil {
			set(&p)
		}
		return p.Encode()
	}
	add := func(hash, item, purpose string) {
		t.Helper()
		keep := title()
		exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,item_id,authorized_at,read_at,updated_at)
 VALUES(?,'box','torbox','someone','',?,?,1,?,?,?,'i','','acked',?,1,1,1)`, "d"+hash, hash, purpose, keep, episode(keeps), "c"+hash, item)
	}
	// second has what was written last be of a further version of the title, whose first row
	// has nothing.
	second := func() {
		t.Helper()
		row := 900 + keeps
		keeps++
		exec(`UPDATE keep_titles SET slot='uhd' WHERE id=?`, row)
		exec(`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) SELECT ?,title_key,'HD',0,0 FROM keep_titles WHERE id=?`, 900+keeps, row)
		exec(`INSERT INTO keep_bindings(keep_id,title_key) SELECT id,title_key FROM keep_titles WHERE id=?`, 900+keeps)
		exec(`UPDATE keep_titles SET version_of=? WHERE id=?`, 900+keeps, row)
	}
	const other = "998" // an id the account does not list
	cases := []struct {
		name string
		want debrid.CleanupReason // "": it may go
		set  func(hash, item string)
	}{
		{"nothing knows it", "", func(string, string) {}},
		{"a copy of a title", debrid.CleanupKept, func(hash, item string) { hold(hash, item, 1) }},
		{"a copy that only a second version has", debrid.CleanupKept, func(hash, item string) { hold(hash, item, 1); second() }},
		{"an open add for a second version", debrid.CleanupKept, func(hash, item string) { add(hash, item, "keep-new"); second() }},
		{"a release picked for a second version", debrid.CleanupWanted, func(hash, item string) { job("waiting", "retry", pick(hash, nil)); second() }},
		{"what a second version waits for", debrid.CleanupWanted, func(hash, item string) {
			job("waiting", "add", `{"v":1,"source":"s","release":"r","waits":"`+hash+`"}`)
			second()
		}},
		{"a release that the search for a second version looked at", debrid.CleanupSeen, func(hash, item string) {
			job("waiting", "add", "")
			exec(`UPDATE keep_jobs SET attempts=? WHERE keep_id=?`, `[{"release":"r","outcome":"refused","content":"`+hash+`"}]`, 900+keeps)
			second()
		}},
		{"a pack for three episodes", debrid.CleanupKept, func(hash, item string) { hold(hash, item, 3) }},
		{"a pack of which one episode is left", debrid.CleanupKept, func(hash, item string) {
			exec(`UPDATE keep_bindings SET hold_id=NULL WHERE keep_id=?`, hold(hash, item, 2))
		}},
		{"a copy of an episode that has another number now", debrid.CleanupKept, func(hash, item string) {
			exec(`UPDATE keep_bindings SET story='x',story_number='S1E9',renumbered_revision=revision,renumbered_at=1 WHERE keep_id=?`, hold(hash, item, 1))
		}},
		{"a copy that was lost and is back", debrid.CleanupKept, func(hash, item string) {
			keep := hold(hash, other, 1)
			exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,at,cause,why) SELECT ?,hold_id,'someone',1,'gone','back' FROM keep_bindings WHERE keep_id=?`, keep, keep)
		}},
		{"an open add", debrid.CleanupKept, func(hash, item string) { add(hash, item, "keep-new") }},
		{"an open add that puts a copy back", debrid.CleanupKept, func(hash, item string) { add(hash, item, "keep-restore") }},
		{"an open add whose item is not known", debrid.CleanupKept, func(hash, item string) { add(hash, "", "keep-new") }},
		{"a running job that takes it as it is", debrid.CleanupKept, func(hash, item string) {
			job("running", "add", "")
			exec(`UPDATE keep_jobs SET adopting_hash=? WHERE keep_id=?`, hash, 900+keeps)
		}},
		{"a release picked for a title", debrid.CleanupWanted, func(hash, item string) { job("waiting", "retry", pick(hash, nil)) }},
		{"a season's pack", debrid.CleanupWanted, func(hash, item string) {
			job("queued", "season", pick(hash, func(p *keep.Pick) { p.Season = true }))
		}},
		{"a copy that is put back", debrid.CleanupWanted, func(hash, item string) {
			job("waiting", "put-back", pick(hash, func(p *keep.Pick) { p.Account = "someone" }))
		}},
		{"a release the search found", debrid.CleanupWanted, func(hash, item string) {
			job("waiting", "retry", `{"answer":[`+pick(strings.Repeat("d", 40), nil)+`,`+pick(hash, nil)+`]}`)
		}},
		{"a copy of a title that an import keeps later", debrid.CleanupWanted, func(hash, item string) {
			exec(`INSERT INTO keep_imports(source,item,by_id,step,detail,created_at) VALUES('s',77,1,?,?,0)`, keep.ImportMissing, `{"copies":[{"hash":"`+strings.ToUpper(hash)+`"}]}`)
		}},
		{"a torrent that a feed called private", debrid.CleanupPrivate, func(hash, item string) {
			exec(`INSERT INTO availability_private_hashes(hash,seen_at) VALUES(?,1)`, hash)
		}},
		{"a release a feed brought", debrid.CleanupWanted, func(hash, item string) {
			job("queued", "add", `{"fed":{"picks":[`+pick(hash, nil)+`]}}`)
		}},
		{"a copy replaced by a better one", debrid.CleanupKeptBefore, func(hash, item string) {
			exec(`INSERT INTO keep_replaced(keep_id,protocol,content_key,why,at) VALUES(?,'torrent',?,'resolution',1)`, title(), hash)
		}},
		{"a copy no title has now", debrid.CleanupKeptBefore, func(hash, item string) { hold(hash, item, 0) }},
		{"a pick that failed, until a person clears it", debrid.CleanupWanted, func(hash, item string) {
			job("failed", "retry", pick(hash, nil))
			exec(`UPDATE keep_jobs SET reason='picked' WHERE keep_id=?`, 900+keeps)
		}},
		{"a release that an open job had no use for", debrid.CleanupSeen, func(hash, item string) {
			job("waiting", "retry", `{"v":1,"source":"s","release":"r","waits":"`+strings.Repeat("9", 40)+`"}`)
			exec(`UPDATE keep_jobs SET attempts=? WHERE keep_id=?`, `[{"release":"r","outcome":"not-held","content":"`+hash+`"}]`, 900+keeps)
		}},
		{"one that a job had no use for, which ended", "", func(hash, item string) {
			job("failed", "retry", "")
			exec(`UPDATE keep_jobs SET attempts=? WHERE keep_id=?`, `[{"release":"r","outcome":"not-held","content":"`+hash+`"}]`, 900+keeps)
		}},
		{"a release of a job that ended", "", func(hash, item string) { job("failed", "retry", pick(hash, nil)) }},
		{"a download that stalled there", "", func(hash, item string) {
			exec(`INSERT INTO keep_exclusions(account_fp,content_key,reason,stalled_at,until) VALUES('someone',?,'stalled',1,4102444800000)`, hash)
		}},
		{"a list of candidates", "", func(hash, item string) {
			exec(`INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates,choices) VALUES(?,?,1,1,'HD',1,?,?)`, title(), episode(keeps), `[{"hash":"`+hash+`"}]`, "["+pick(hash, nil)+"]")
		}},
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	torrent := func(hash string) core.Release {
		return core.Release{ID: "r-" + hash, Name: "release", Protocol: core.ProtocolTorrent, InfoHash: hash}
	}
	for _, tc := range []struct {
		name string
		want debrid.CleanupReason
		set  func(hash string)
	}{
		{"a strict pin", debrid.CleanupPinned, func(hash string) {
			_, err := a.resolver.Pin(ctx, core.MovieKey(1), "", torrent(hash), "")
			must(err)
		}},
		{"a preferred pin", debrid.CleanupPinned, func(hash string) {
			_, err := a.resolver.PinWithFallback(ctx, core.MovieKey(2), "", torrent(hash), "", true)
			must(err)
		}},
		{"a pin of the disk cache", debrid.CleanupPinned, func(hash string) {
			payload := debrid.Payload{Key: hash, InfoHash: hash, Size: 1, Provider: "gone", Kind: "torbox", TorrentID: "1"}.Encode()
			exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES('cached|s1e1',?,?)`, string(payload), time.Now().Unix())
			must(a.cache.Pin("cached", "owner"))
		}},
		{"a pin of the disk cache not played for weeks", debrid.CleanupPinned, func(hash string) {
			exec(`INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES('source','long ago',?)`, "bt:"+hash)
			must(a.cache.Pin("long ago", "owner"))
		}},
		{"a version a viewer remembers", debrid.CleanupChosen, func(hash string) {
			raw, err := json.Marshal(torrent(hash))
			must(err)
			exec(`INSERT INTO resolver_viewer_choices(user_id,rating_key,release_id,release_json,chosen_at) VALUES(1,1,'r',?,1)`, string(raw))
		}},
	} {
		cases = append(cases, struct {
			name string
			want debrid.CleanupReason
			set  func(hash, item string)
		}{tc.name, tc.want, func(hash, _ string) { tc.set(hash) }})
	}
	for i, tc := range cases {
		hash := fmt.Sprintf("%040x", 0xb00+i)
		box.hashes = append(box.hashes, hash)
		tc.set(hash, fmt.Sprint(100+i))
	}

	cleanupOn(a)
	src := a.cleanupSources()
	p, o, uses, err := a.debrid.PreviewCleanup(ctx, "box", src)
	if err != nil || len(uses) != len(cases) {
		t.Fatalf("%d rows, %v", len(uses), err)
	}
	var free []int
	for i, use := range uses {
		tc := cases[slices.Index(box.hashes, o.Rows[i].Hash)]
		if use.Protected() != (tc.want != "") || tc.want != "" && !slices.Contains(use.Reasons, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, use.Reasons, tc.want)
		}
		if tc.want == "" {
			free = append(free, i)
			continue
		}
		var no *debrid.CleanupChoiceError
		if _, _, err := p.Confirm(ctx, 1, []debrid.CleanupChoice{{Row: i, Ask: debrid.CleanupAskRemove}}); !errors.As(err, &no) || !slices.Contains(no.Rows[0].Reasons, tc.want) {
			t.Errorf("%s: chosen all the same: %v", tc.name, err)
		}
	}
	permit := cleanupPermit(t, p, free...)
	for _, i := range free {
		res, err := p.RemoveConfirmed(ctx, permit, i)
		for err == nil && res.Outcome == debrid.CleanupLater { // as in late
			time.Sleep(10 * time.Millisecond)
			res, err = p.RemoveConfirmed(ctx, permit, i)
		}
		if err != nil || res.Outcome != debrid.CleanupRemoved {
			t.Errorf("%s: %+v %v", cases[slices.Index(box.hashes, o.Rows[i].Hash)].name, res, err)
		}
	}
	for at, tc := range cases {
		if gone := slices.Contains(box.gone, 100+at); gone != (tc.want == "") {
			t.Errorf("%s: deleted %t", tc.name, gone)
		}
	}

	// A record that comes between the preview and the removal counts.
	late := func(set func(hash string)) (debrid.CleanupResult, error) {
		t.Helper()
		hash := fmt.Sprintf("%040x", 0xc00+len(box.hashes))
		box.hashes = append(box.hashes, hash)
		p, o, uses, err := a.debrid.PreviewCleanup(ctx, "box", src)
		at := slices.IndexFunc(o.Rows, func(r debrid.ObservedItem) bool { return r.Hash == hash })
		if err != nil || at < 0 || uses[at].Protected() {
			t.Fatalf("not free at first: %v", err)
		}
		permit := cleanupPermit(t, p, at)
		set(hash)
		for {
			// The server's own requests to the account go first, and then it says "later".
			res, err := p.RemoveConfirmed(ctx, permit, at)
			if err != nil || res.Outcome != debrid.CleanupLater {
				return res, err
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if res, err := late(func(hash string) { job("waiting", "retry", pick(hash, nil)) }); err != nil || !slices.Contains(res.Reasons, debrid.CleanupWanted) {
		t.Errorf("picked since: %+v %v", res, err)
	}
	// The same names, for another torrent since: what was read of them before says nothing.
	named := func(id, hash string) core.Release {
		rel := torrent(hash)
		rel.ID = id
		return rel
	}
	remember := func(rel core.Release) {
		raw, err := json.Marshal(rel)
		must(err)
		exec(`INSERT INTO resolver_viewer_choices(user_id,rating_key,release_id,release_json,chosen_at) VALUES(1,21,?,?,1) ON CONFLICT(user_id,rating_key) DO UPDATE SET release_json=excluded.release_json`, rel.ID, string(raw))
	}
	remember(named("same", ""))
	_, err = a.resolver.Pin(ctx, core.MovieKey(20), "", named("same", strings.Repeat("e", 40)), "")
	must(err)
	exec(`INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES('source','a|b',?)`, "bt:"+strings.Repeat("e", 40))
	must(a.cache.Pin("a|b", "owner"))
	if res, err := late(func(hash string) { remember(named("same", hash)) }); err != nil || !slices.Contains(res.Reasons, debrid.CleanupChosen) {
		t.Errorf("a remembered version that names it since: %+v %v", res, err)
	}
	for name, set := range map[string]func(hash string){
		"pinned again as another torrent": func(hash string) {
			_, err := a.resolver.Pin(ctx, core.MovieKey(20), "", named("same", hash), "")
			must(err)
		},
		"a pinned release with a line in its name, stored late": func(hash string) {
			payload := debrid.Payload{Key: hash, InfoHash: hash, Size: 1, Provider: "gone", Kind: "torbox", TorrentID: "1"}.Encode()
			exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES('a|b|s1e2',?,1)`, string(payload))
		},
		"pinned": func(hash string) {
			_, err := a.resolver.Pin(ctx, core.MovieKey(8), "", torrent(hash), "")
			must(err)
		},
		"pinned in the disk cache, and stored": func(hash string) {
			exec(`INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES('source','new',?)`, "bt:"+hash)
			must(a.cache.Pin("new", "owner"))
		},
		"a pinned release that is stored as this one too": func(hash string) {
			payload := debrid.Payload{Key: hash, InfoHash: hash, Size: 1, Provider: "gone", Kind: "torbox", TorrentID: "1"}.Encode()
			exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES('long ago|s1e2',?,?)`, string(payload), time.Now().Unix())
		},
	} {
		if res, err := late(set); err != nil || !slices.Contains(res.Reasons, debrid.CleanupPinned) {
			t.Errorf("%s since: %+v %v", name, res, err)
		}
	}
	// A pin that was read already counts for an item that is on the account only since.
	later := fmt.Sprintf("%040x", 0xc00+len(box.hashes))
	_, err = a.resolver.Pin(ctx, core.MovieKey(9), "", torrent(later), "")
	must(err)
	for range 2 {
		_, o, uses, err := a.debrid.PreviewCleanup(ctx, "box", src)
		at := slices.IndexFunc(o.Rows, func(r debrid.ObservedItem) bool { return r.Hash == later })
		if err != nil || at >= 0 && !slices.Contains(uses[at].Reasons, debrid.CleanupPinned) || (at >= 0) != slices.Contains(box.hashes, later) {
			t.Errorf("pinned before it was there: row %d, %v", at, err)
		}
		if at < 0 {
			box.hashes = append(box.hashes, later)
		}
	}
	// A remembered version that names no torrent stops nothing, and does once it is pinned.
	vague, err := json.Marshal(core.Release{ID: "vague", Name: "release", Protocol: core.ProtocolTorrent})
	must(err)
	exec(`INSERT INTO resolver_viewer_choices(user_id,rating_key,release_id,release_json,chosen_at) VALUES(1,10,'vague',?,1)`, string(vague))
	for range 2 {
		if _, _, _, err := a.debrid.PreviewCleanup(ctx, "box", src); err != nil {
			t.Errorf("a remembered version without a torrent: %v", err)
		}
	}
	exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(10,'vague',?,1)`, string(vague))
	if _, _, _, err := a.debrid.PreviewCleanup(ctx, "box", src); !errors.Is(err, debrid.ErrCleanupUnknownPin) {
		t.Errorf("pinned since, without a torrent: %v", err)
	}
	exec(`DELETE FROM resolver_pins WHERE release_id='vague'`)
	// While an import looks for its titles' copies any item can be one.
	n := len(box.gone)
	res, err := late(func(string) {
		exec(`INSERT INTO keep_imports(source,item,by_id,step,detail,created_at) VALUES('s',1,1,?,'{"copies":[{"name":"item"}]}',0)`, keep.ImportConfirmed)
	})
	if !errors.Is(err, debrid.ErrCleanupImport) || res.Outcome != debrid.CleanupNotSent || len(box.gone) != n {
		t.Errorf("an import since: %+v %v, %d deleted", res, err, len(box.gone)-n)
	}
	var imports *debrid.CleanupImportError
	if _, _, _, err := a.debrid.PreviewCleanup(ctx, "box", src); !errors.Is(err, debrid.ErrCleanupImport) || !errors.As(err, &imports) || !slices.Equal(imports.Imports, []debrid.ImportUnderWay{{Connection: "s", Name: "Films 4K", State: "running"}}) {
		t.Errorf("during an import: %v", err)
	}
	exec(`UPDATE keep_imports SET step=?`, keep.ImportMissing)
	if _, _, _, err := a.debrid.PreviewCleanup(ctx, "box", src); err != nil {
		t.Errorf("a title that waits for room: %v", err)
	}
	// A pin that names no torrent could be of any item, unless it is of Usenet or of a
	// file of this server. One that cannot be read says nothing.
	refused := func(want error) {
		t.Helper()
		if _, _, _, err := a.debrid.PreviewCleanup(ctx, "box", a.cleanupSources()); err == nil || want != nil && !errors.Is(err, want) {
			t.Errorf("%v, want %v", err, want)
		}
	}
	exec(`INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES('news','from usenet','0a1b')`)
	must(a.cache.Pin("from usenet", "owner"))
	_, err = a.resolver.Pin(ctx, core.MovieKey(3), "", core.Release{ID: "local", GUID: "local-file:1", Protocol: "direct", Size: 5, Name: "a.mkv"}, "")
	must(err)
	if _, _, _, err := a.debrid.PreviewCleanup(ctx, "box", src); err != nil {
		t.Errorf("pins of no account: %v", err)
	}
	must(a.cache.Pin("nobody knows", "owner"))
	refused(debrid.ErrCleanupUnknownPin)
	must(a.cache.Unpin("nobody knows", "owner"))
	exec(`UPDATE debrid_payloads SET payload='{' WHERE release_key='cached|s1e1'`)
	refused(nil)
	exec(`DELETE FROM debrid_payloads WHERE release_key='cached|s1e1'`)
	must(a.cache.Unpin("cached", "owner"))
	opened := a.cache
	dir := t.TempDir()
	must(os.WriteFile(filepath.Join(dir, "pins.json"), []byte(`{"version":1,"pins":{"a":[`), 0o600))
	damaged, err := segcache.Open(dir, 0, a.log)
	must(err)
	defer damaged.Close()
	a.cache = damaged
	refused(debrid.ErrCleanupPins)
	a.cache = opened
	a.cacheStartupIssue = &cacheStartupIssue{dir: "elsewhere", reason: io.EOF}
	refused(debrid.ErrCleanupPins)
	a.cacheStartupIssue = nil
	exec(`UPDATE resolver_pins SET release_json='{' WHERE fallback=1`)
	refused(nil)
}

// Before the tables are there nobody can tell what they would say.
func TestCleanupWaitsForKeepsTables(t *testing.T) {
	for _, version := range []int{18, keep.ImportStep, keep.CleanupStep} {
		a := &App{db: store.OpenTest(t)}
		a.initKeep("")
		if _, err := a.db.ExecContext(t.Context(), `UPDATE schema_migrations SET component='pending' WHERE component='keep' AND version=?`, version); err != nil {
			t.Fatal(err)
		}
		if _, err := a.keepNames(t.Context(), nil, 0, nil); !errors.Is(err, debrid.ErrCleanupNotReady) {
			t.Errorf("before keep/%d: %v", version, err)
		}
	}
}

// cleanupOn is the owner's switch for the clean-up.
func cleanupOn(a *App) {
	cfg := a.debrid.Config()
	cfg.AccountCleanup = true
	a.debrid.UpdateConfig(cfg)
}

// cleanupPermit is the owner's confirmation of these rows of a preview.
func cleanupPermit(t *testing.T, p *debrid.CleanupPreview, rows ...int) *debrid.CleanupPermit {
	t.Helper()
	chosen := make([]debrid.CleanupChoice, len(rows))
	for i, row := range rows {
		chosen[i] = debrid.CleanupChoice{Row: row, Ask: debrid.CleanupAskRemove}
	}
	token, _, err := p.Confirm(t.Context(), 1, chosen)
	if err != nil {
		t.Fatal(err)
	}
	permit, err := p.Use(t.Context(), 1, token, func(context.Context, debrid.Observation, []debrid.ObservedItem) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return permit
}

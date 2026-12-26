package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// replacedService is a Real-Debrid account, or one at TorBox, that counts what it is told to
// remove. step is called before every other request.
type replacedService struct {
	kind, user string
	items      map[string]*replacedItem
	deletes    []string
	refuses    int // the status of a delete's answer, when not 0; the item stays then
	step       func()
}

type replacedItem struct {
	hash, status string
	files        []string
	added        time.Time
	silent       bool // its own answer is an error
}

func (f *replacedService) RoundTrip(r *http.Request) (*http.Response, error) {
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	status, body := http.StatusNotFound, `{"error":"unknown_ressource","error_code":7}`
	item := f.items[id]
	removes := strings.Contains(r.URL.Path, "/torrents/delete/") || strings.HasSuffix(r.URL.Path, "/controltorrent")
	if !removes && f.step != nil {
		f.step()
		item = f.items[id]
	}
	switch {
	case removes:
		f.deletes = append(f.deletes, id)
		if status, body = f.refuses, ""; status == 0 {
			delete(f.items, id)
			status = http.StatusNoContent
		}
	case strings.HasSuffix(r.URL.Path, "/user/me"):
		status, body = 200, `{"success":true,"data":{"email":"`+f.user+`","plan":1}}`
	case strings.HasSuffix(r.URL.Path, "/mylist"), strings.HasSuffix(r.URL.Path, "/getqueued"):
		status, body = 200, `{"success":true,"data":[]}`
	case strings.HasSuffix(r.URL.Path, "/user"):
		status, body = 200, `{"username":"`+f.user+`","type":"premium"}`
	case strings.HasSuffix(r.URL.Path, "/torrents"):
		status, body = 200, `[]`
	case item != nil && item.silent:
		status, body = http.StatusBadGateway, ""
	case item != nil:
		var files, links []string
		for i, name := range item.files {
			files, links = append(files, fmt.Sprintf(`{"id":%d,"path":"/%s","bytes":43,"selected":1}`, i+1, name)), append(links, fmt.Sprintf(`"https://p.invalid/%d"`, i+1))
		}
		status, body = 200, fmt.Sprintf(`{"id":"%s","hash":"%s","status":"%s","added":"%s","files":[%s],"links":[%s]}`,
			id, item.hash, item.status, item.added.Format(time.RFC3339), strings.Join(files, ","), strings.Join(links, ","))
	}
	return &http.Response{Request: r, StatusCode: status, Header: http.Header{"X-Total-Count": {"0"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// replacedWorld is a server whose titles, ids 900 and on, all have the old torrent, on the item
// that Keep's add made. Nothing of it was replaced yet.
type replacedWorld struct {
	t            *testing.T
	a            *App
	at           *replacedService
	s            *keep.Store
	fp, was, old string
	titles       []core.RatingKey
	made         int
	on, playing  bool
	news         map[string]string // items of the new copies, by hash
	last         string            // the hash that better gave
	usenet       string
	now          time.Time // the database's clock, which stands still
	late         func()    // called once, after every look and right before Keep's last question
	within       func()    // called once, at the end of that question
}

// So that a slow machine loses no record of a removal to its deadline.
func init() { debrid.RaiseClaimDeadlineForTests() }

func newReplacedWorld(t *testing.T, kind string) *replacedWorld {
	t.Helper()
	w := &replacedWorld{t: t, at: &replacedService{kind: kind, items: map[string]*replacedItem{}}, usenet: "set"}
	w.a = setupTestAppConfigured(t, false, Options{debridProviderOptions: debrid.ProviderOptions{HTTPClient: &http.Client{Transport: w.at}}}, nil)
	w.s = w.a.keepRunner.Store
	w.s.IndexList(func() keep.ListAccounts {
		return keep.ListAccounts{Configured: map[string]string{"box": w.a.debrid.KeepCredentials()["box"], keep.UsenetProvider: w.usenet}, Kinds: map[string]string{"box": kind}}
	})
	w.a.keepRunner.Replaced.Playing = func() bool { return w.playing }
	w.a.keepRunner.Replaced.Set = func() string { return w.usenet }
	remove := w.a.keepRunner.Replaced.Remove
	w.a.keepRunner.Replaced.Remove = func(ctx context.Context, c debrid.Replaced) (debrid.CleanupResult, error) {
		last := c.Last
		c.Last = func(ctx context.Context, still func(context.Context) error) error {
			if late := w.late; late != nil {
				w.late = nil
				late()
			}
			return last(ctx, func(ctx context.Context) error {
				err := still(ctx)
				if within := w.within; within != nil {
					w.within = nil
					within()
				}
				return err
			})
		}
		return remove(ctx, c)
	}
	return w
}

// waits has the database's clock go on by d.
func (w *replacedWorld) waits(d time.Duration) {
	w.now = w.now.Add(d)
	w.s.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
}

func (w *replacedWorld) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.a.db.ExecContext(w.t.Context(), query, args...); err != nil {
		w.t.Fatalf("%v: %s", err, query)
	}
}

func (w *replacedWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func file(i int) string { return fmt.Sprintf("e%d.mkv", i) }

func files(n int) (out []string) {
	for i := range n {
		out = append(out, file(i))
	}
	return out
}

// begin sets everything up anew for these titles, each with its file of the old torrent.
func (w *replacedWorld) begin(titles ...core.RatingKey) {
	w.t.Helper()
	for _, table := range []string{"keep_jobs", "keep_history", "keep_replaced", "keep_routes", "keep_losses", "keep_bindings", "keep_holds", "keep_titles", "keep_identities", "keep_imports", "keep_reasons", "keep_lists", "keep_list_titles", "debrid_claims", "debrid_payloads", "resolver_pins", "resolver_viewer_choices", "vault_releases", "vault_members"} {
		w.exec(`DELETE FROM ` + table)
	}
	w.s.ForgetReplaced()
	w.now, w.late, w.within = time.Now().Truncate(time.Second), nil, nil
	w.waits(0)
	w.made += 100
	w.on, w.playing, w.titles, w.news, w.usenet = true, false, titles, map[string]string{}, "set"
	w.was, w.old = fmt.Sprintf("%040x", 7000+w.made), fmt.Sprint(50000+w.made)
	w.at.user, w.at.deletes, w.at.refuses, w.at.step = "me", nil, 0, nil
	w.at.items = map[string]*replacedItem{}
	w.a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "box", Kind: w.at.kind, Enabled: true, APIKey: fmt.Sprint("test-key-", w.made)}}})
	account := w.a.debrid.ObserveKeepAccount(w.t.Context(), "box", w.s.DatabaseTime)
	w.must(account.Err)
	w.fp = account.AccountFP
	w.must(w.s.RememberAccount(w.t.Context(), "box", account.CredentialFP, account.AccountFP, func() bool { return true }))
	w.torrent(w.was, w.old, files(len(titles))...)
	h, err := w.s.PutHold(w.t.Context(), keep.Hold{ReleaseID: "old", Protocol: core.ProtocolTorrent, ContentKey: w.was, VaultKey: "bt:" + w.was, Name: "Old"})
	w.must(err)
	for i, title := range titles {
		w.exec(`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) VALUES(?,?,'HD',0,0)`, 900+i, title)
		w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,'owner','1',0)`, 900+i)
		w.exec(`INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?)`, 900+i, title)
		w.must(w.s.Bind(w.t.Context(), keep.Binding{KeepID: int64(900 + i), KeepRevision: 1, TitleKey: title, Revision: 1, HoldID: h.ID, BoundBy: keep.BoundByAdd, FilePath: file(i), FileSize: 43}))
	}
	install, err := debrid.LoadInstallID(w.a.opts.DataDir)
	w.must(err)
	w.exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,lane,purpose,state,origin,proof,item_kind,item_id,sent_at,acked_at,outcome) VALUES('add','box',?,?,?,?,'keep-add','trial','acked','created','strong','torrent',?,1,1,'ready')`,
		w.at.kind, w.a.debrid.KeepCredentials()["box"], w.was, install, w.old)
	w.exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,seen_at,updated_at,claim_id) VALUES(?,'box',?,?,'{"all":true}','added','present',?,1,'add')`, h.ID, w.fp, w.old, time.Now().UnixMilli())
	w.exec(`UPDATE keep_bindings SET payload_crc=5`)
}

// torrent is one that is on the account and in the vault.
func (w *replacedWorld) torrent(hash, item string, files ...string) {
	w.t.Helper()
	w.at.items[item] = &replacedItem{hash: hash, status: "downloaded", files: files, added: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	w.exec(`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,5,'','',0,0,0,'','{}')`, "bt:"+hash)
}

// better is a new torrent with a file for each of the titles, on an item of its own.
func (w *replacedWorld) better() string {
	w.t.Helper()
	hash, item := fmt.Sprintf("%040x", 7001+w.made+len(w.news)), fmt.Sprint(50001+w.made+len(w.news))
	w.news[hash], w.last = item, hash
	w.torrent(hash, item, files(len(w.titles))...)
	return hash
}

// upgrade has a job of title i, which is at work, get it the torrent or NZB at key in place of
// what it has.
func (w *replacedWorld) upgrade(i int, key string) {
	w.t.Helper()
	ctx, id := w.t.Context(), int64(900+i)
	j, err := w.s.AddJob(ctx, keep.Job{KeepID: id, Kind: keep.JobAdd, ResumeRelease: `{"answer":[{"v":1,"release":"x","content":"c"}]}`})
	w.must(err)
	w.exec(`UPDATE keep_jobs SET kind='upgrade',batch='press',status='running',owner_node='a',lease_until=? WHERE id=?`, time.Now().Add(time.Hour).UnixMilli(), j.ID)
	j, err = w.s.Job(ctx, j.ID)
	w.must(err)
	h := keep.Hold{ReleaseID: "new", Protocol: core.ProtocolTorrent, ContentKey: key, VaultKey: "bt:" + key, Name: "New"}
	r := keep.Route{ProviderID: "box", AccountFP: w.fp, ItemID: w.news[key], Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}, SeenAt: w.now}
	if strings.HasPrefix(key, "nzb:") {
		w.exec(`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,'usenet','n','t',0,0,0,0,0,0,'',0,0,5,'','',0,0,0,'','{}')`, key)
		w.exec(`INSERT INTO vault_members(key,member,season,episode,size,file_sum) VALUES(?,?,0,0,43,5)`, key, i)
		h.Protocol, h.VaultKey = keep.UsenetProtocol, key
		r = keep.Route{ProviderID: keep.UsenetProvider, AccountFP: "set", ItemID: keep.NZBItem(file(i)), Origin: keep.OriginServed, Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{file(i)}}, SeenAt: w.now, CheckedAt: w.now, CheckAgain: w.now.Add(48 * time.Hour)}
	}
	w.must(w.s.Publish(ctx, j, h, r, keep.Binding{FilePath: file(i), FileSize: 43, BoundBy: keep.BoundByMatch, Better: "quality", Beside: j.BindingRevision}))
	w.exec(`UPDATE keep_bindings SET payload_crc=5 WHERE keep_id=?`, id)
	w.exec(`UPDATE keep_jobs SET status='done'`)
}

// turns has the leader come by until it has nothing more to do now. What only this machine was
// too slow for is asked about again, as it is on a server.
func (w *replacedWorld) turns() {
	w.t.Helper()
	began := w.now
	for range 30 {
		did, _, err := w.a.keepRunner.Replaced.Turn(w.t.Context(), w.s, func() bool { return !w.on })
		w.must(err)
		if did {
			continue
		}
		c, ok, _ := w.s.NextReplaced(w.now.Add(1000 * time.Hour))
		if !ok || !slices.Contains(slices.Collect(maps.Values(c.Why)), keep.StaysBusy) || !w.on || w.now.Sub(began) > time.Hour {
			return
		}
		w.waits(11 * time.Minute)
	}
	w.t.Fatal("the leader does not end")
}

// told are the events about the old copy, as "title event reason".
func (w *replacedWorld) told() (out []string) {
	w.t.Helper()
	rows, err := w.a.db.QueryContext(w.t.Context(), `SELECT title_key,event,result,name FROM keep_history WHERE event IN ('old-removed','old-stays') ORDER BY id`)
	w.must(err)
	defer rows.Close()
	for rows.Next() {
		var title core.RatingKey
		var event, result, name string
		w.must(rows.Scan(&title, &event, &result, &name))
		out = append(out, strings.TrimSpace(fmt.Sprint(slices.Index(w.titles, title), " ", event, " ", result)))
		if name != "Old" {
			w.t.Errorf("it is called %q", name)
		}
	}
	return out
}

func (w *replacedWorld) wants(what string, deletes int, told ...string) {
	w.t.Helper()
	if got := w.told(); len(w.at.deletes) != deletes || deletes == 1 && w.at.deletes[0] != w.old || !slices.Equal(got, told) {
		w.t.Errorf("%s: removed %q, the history says %q; want %d and %q", what, w.at.deletes, got, deletes, told)
	}
}

func episodes(n int) (out []core.RatingKey) {
	for i := range n {
		out = append(out, core.EpisodeKey(7, 1, i+1))
	}
	return out
}

// removedFrom are n events that the copy was removed.
func removedFrom(n int) (out []string) {
	for i := range n {
		out = append(out, fmt.Sprint(i, " old-removed"))
	}
	return out
}

// Exactly one delete leaves, for the old copy, once all that it was the copy of has the new one.
func TestReplacedCopyLeavesOnce(t *testing.T) {
	w := newReplacedWorld(t, config.DebridRealDebrid)
	for name, titles := range map[string][]core.RatingKey{"a film": {core.MovieKey(5)}, "an episode": episodes(1)} {
		w.begin(titles...)
		w.turns()
		w.wants(name+" before", 0)
		w.upgrade(0, w.better())
		w.turns()
		w.turns()
		w.wants(name, 1, "0 old-removed")
	}

	// A pack of ten whose episodes get the new one in portions.
	w.begin(episodes(10)...)
	pack := w.better()
	for i := range 10 {
		if w.upgrade(i, pack); i%4 == 3 {
			w.turns()
		}
		if i < 9 {
			w.wants(fmt.Sprint("a pack after ", i+1), 0)
		}
	}
	w.turns()
	w.turns()
	w.wants("a pack", 1, removedFrom(10)...)

	// Two versions of a film that share a copy.
	w.begin(core.MovieKey(5), core.MovieKey(6))
	w.exec(`UPDATE keep_titles SET slot='uhd' WHERE id=900`)
	w.exec(`UPDATE keep_titles SET title_key=?,slot='4k',version_of=900 WHERE id=901`, core.MovieKey(5))
	w.exec(`DELETE FROM keep_reasons WHERE keep_id=901`)
	w.exec(`UPDATE keep_bindings SET title_key=? WHERE keep_id=901`, core.MovieKey(5))
	w.titles[1] = core.MovieKey(5)
	both := w.better()
	w.upgrade(0, both)
	w.turns()
	w.wants("one of two versions", 0)
	w.upgrade(1, both)
	w.turns()
	w.wants("both versions", 1, "0 old-removed", "0 old-removed")

	w.begin(core.MovieKey(5))
	w.upgrade(0, "nzb:new")
	w.turns()
	w.wants("an NZB for a torrent", 1, "0 old-removed")
}

// The one place where Ether deletes something of a person's by itself: whatever happens to the
// new copy, to the account or to what is known of the old one, before the removal or at any
// point on its way, no delete leaves for an old copy that somebody may need or that Keep did not
// make. Each event alone, with the reason that the history gives.
func TestReplacedCopyMayNotLeave(t *testing.T) {
	w := newReplacedWorld(t, config.DebridRealDebrid)
	type event struct {
		name, why string // "": it waits, and the history says nothing yet
		do        func()
	}
	item := func() *replacedItem { return w.at.items[w.news[w.last]] }
	route := func(set string, args ...any) {
		w.exec(`UPDATE keep_routes SET `+set+` WHERE item_id=?`, append(args, w.news[w.last])...)
	}
	pin := func(into string) {
		rel, _ := json.Marshal(core.Release{ID: "x", Name: "Old", Protocol: core.ProtocolTorrent, InfoHash: w.was})
		w.exec(`INSERT INTO `+into, string(rel))
	}
	names := func() string {
		return `{"name":"Other","copies":[{"name":"x","torrent":"` + strings.ToUpper(w.was) + `"}]}`
	}
	imports := func(step int, detail string) {
		w.exec(`INSERT INTO keep_imports(source,item,by_id,step,detail,created_at,after_at) VALUES('arr',1,1,?,?,?,0) ON CONFLICT DO NOTHING`, step, detail, time.Now().UnixMilli())
	}
	// What the service or somebody else changes, and nobody here has seen yet.
	before := []event{
		{"the new copy left its account", "new-copy-gone", func() { delete(w.at.items, w.news[w.last]) }},
		{"the new copy is not finished", "new-copy-gone", func() { item().status = "downloading" }},
		{"the new copy failed", "new-copy-gone", func() { item().status = "dead" }},
		{"the new copy's number is another torrent's", "new-copy-gone", func() { item().hash = strings.Repeat("e", 40) }},
		{"the new copy has not the file", "new-copy-gone", func() { item().files = []string{"b.mkv"} }},
		{"the service says nothing of the new copy", "", func() { item().silent = true }},
		{"the new copy is only cached at a service", "new-copy-cached", func() {
			w.at.step = func() { t.Error("a service is asked, though the new copy is only lent") }
			route(`item_id=?,origin='served'`, core.ServedItem(item().hash))
		}},
		{"the new copy is known from a hint", "new-copy-unread", func() { route(`item_id='',status='cached'`) }},
		{"another user is behind the key", "another-user", func() { w.at.user = "other" }},
		{"the old item has another file", "other-files", func() { w.at.items[w.old].files = []string{file(0), "b.mkv"} }},
		{"the old item was added just now", "", func() { w.at.items[w.old].added = w.now }},
		{"Keep found it there", "not-by-keep", func() { w.exec(`UPDATE keep_routes SET origin='matched',claim_id=NULL WHERE item_id=?`, w.old) }},
		{"the answer to the add did not name it", "not-by-keep", func() { w.exec(`UPDATE debrid_claims SET origin='unknown',proof='none'`) }},
		{"another installation added it", "not-by-keep", func() { w.exec(`UPDATE debrid_claims SET install_id='other'`) }},
		{"a second item of the same torrent, which Keep did not add", "not-by-keep", func() {
			w.exec(`UPDATE debrid_claims SET item_id='77'`)
		}},
		{"another title had it once", "had-by-others", func() { w.exec(`UPDATE keep_holds SET attached=attached+1 WHERE content_key=?`, w.was) }},
		{"it is from before the count, or restored", "from-before", func() { w.must(keep.ForgetAttached(t.Context(), w.a.db)) }},
		{"the server restarts", "", func() { w.s.ForgetReplaced() }},
	}
	// What is written down here, at whatever moment.
	during := []event{
		{"a person blocks the new copy", "new-copy-gone", func() {
			_, err := w.a.resolver.Block(context.Background(), resolver.BlockRequest{ReleaseID: "new", TitleKey: core.MovieKey(5)}, "")
			w.must(err)
		}},
		{"the new copy is lost", "new-copy-gone", func() {
			w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,at,cause) SELECT keep_id,hold_id,?,1,'item-gone' FROM keep_bindings WHERE keep_id=900`, w.fp)
		}},
		{"the new copy did not open", "new-copy-unread", func() {
			w.exec(`UPDATE keep_bindings SET open_failed='gone',open_failed_revision=revision WHERE keep_id=900`)
		}},
		{"the title lets the new copy go", "new-copy-gone", func() { w.exec(`UPDATE keep_bindings SET hold_id=NULL WHERE keep_id=900`) }},
		{"another title has the old one", "", func() {
			w.exec(`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) VALUES(950,?,'HD',0,0) ON CONFLICT DO NOTHING`, core.MovieKey(9))
			w.exec(`INSERT INTO keep_bindings(keep_id,title_key,hold_id,file_path,file_size) SELECT 950,?,id,'e0.mkv',43 FROM keep_holds WHERE content_key=? ON CONFLICT DO NOTHING`, core.MovieKey(9), w.was)
		}},
		{"it is pinned", "pinned", func() { pin("resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(77,'x',?,1)") }},
		{"a viewer chose it", "chosen", func() {
			pin("resolver_viewer_choices(user_id,rating_key,release_id,release_json,chosen_at) VALUES(1,77,'x',?,1)")
		}},
		{"an import that could not bind its title names it", "wanted", func() { imports(keep.ImportMissing, names()) }},
		{"such an import knows its copy by a name and its size", "wanted", func() { imports(keep.ImportMissing, `{"name":"Other","copies":[{"name":"x","size":43}]}`) }},
		{"an import is under way", "", func() { imports(keep.ImportConfirmed, names()) }},
		{"a person said which title it is", "chosen", func() { w.exec(`UPDATE vault_releases SET owner_match=1 WHERE key=?`, "bt:"+w.was) }},
		{"nobody keeps the title any more", "not-wanted", func() { w.exec(`DELETE FROM keep_reasons WHERE keep_id=900`) }},
		{"its list wants the title no more", "not-wanted", func() { w.exec(`UPDATE keep_reasons SET reason='left',source='1' WHERE keep_id=900`) }},
		{"its only list is switched off, and the leader has not come to it", "not-wanted", func() {
			w.exec(`INSERT INTO keep_lists(id,source,by_id,policy,created_at) VALUES(601,'a:1',1,'{"seasons":"all"}',1)`)
			w.exec(`INSERT INTO keep_list_titles(list_id,title_key,place,state) VALUES(601,?,1,'kept')`, core.MovieKey(5))
			w.exec(`UPDATE keep_reasons SET reason='list',source='601' WHERE keep_id=900`)
			w.must(keep.Service{Store: w.s}.SwitchOffList(context.Background(), keep.Principal{ID: 1, Owner: true}, 601))
			var reason string
			w.must(w.a.db.QueryRowContext(context.Background(), `SELECT reason FROM keep_reasons WHERE keep_id=900`).Scan(&reason))
			if reason != keep.ReasonList {
				t.Fatalf("the list gave it up at once: %q", reason)
			}
		}},
		{"what was stored of it cannot be read", "private", func() {
			w.exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,?)`, w.was, `{"infoHash":"`+w.was+`", broken`, time.Now().Unix())
		}},
		{"its account is switched off", "account-off", func() {
			w.a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "box", Kind: w.at.kind, APIKey: fmt.Sprint("test-key-", w.made)}}})
		}},
		{"Keep is switched off", "", func() { w.on = false }},
		{"somebody plays", "", func() { w.playing = true }},
	}
	// What only the last question can see.
	late := []event{
		{"the account has another key", "", func() {
			w.a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "box", Kind: w.at.kind, Enabled: true, APIKey: fmt.Sprint("other-key-", w.made)}}})
			w.at.user = "other"
		}},
		{"its day is over", "waited", func() { w.waits(24 * time.Hour) }},
		{"the providers of the NZB changed", "new-copy-gone", func() { w.usenet = "other" }},
	}
	nzb := false // the new copy is one
	begin := func() {
		w.begin(core.MovieKey(5))
		if nzb {
			w.upgrade(0, "nzb:new")
			return
		}
		w.upgrade(0, w.better())
	}
	over := func(e event) {
		if e.name == "a person blocks the new copy" {
			_, err := w.a.resolver.Unblock(context.Background(), "new")
			w.must(err)
		}
	}
	told := func(e event) []string {
		if e.why == "" {
			return nil
		}
		return []string{"0 old-stays " + e.why}
	}
	begin()
	w.turns()
	w.wants("nothing stands against it", 1, "0 old-removed")
	for _, e := range slices.Concat(before, during) {
		if e.name == "Keep is switched off" {
			continue // no turn comes here then
		}
		begin()
		e.do()
		w.turns()
		w.wants(e.name, 0, told(e)...)
		over(e)
	}
	// At the n-th thing that the removal asks of the service, for every n, with either kind of
	// new copy.
	for i, e := range slices.Concat(during, during) {
		nzb = i >= len(during)
		for n := 1; ; n++ {
			begin()
			steps := 0
			w.at.step = func() {
				if steps++; steps == n {
					e.do()
				}
			}
			if w.turns(); steps < n {
				break // it had left before
			}
			was := e
			if e.name == "another title has the old one" {
				was.why = "kept" // it is asked of the item then
			}
			w.wants(fmt.Sprint(e.name, " at step ", n, ", by an NZB ", nzb), 0, told(was)...)
			over(e)
		}
	}
	// After all of that, right before the one last question. It alone decides.
	for _, by := range []bool{false, true} {
		nzb = by
		for _, e := range slices.Concat(during, late) {
			if e.name == "the providers of the NZB changed" && !nzb {
				continue
			}
			begin()
			asked := false
			w.late = func() { asked = true; e.do() }
			w.turns()
			w.wants(fmt.Sprint(e.name, " at the last question, by an NZB ", nzb), 0, told(e)...)
			if !asked {
				t.Errorf("%s: there was no last question", e.name)
			}
			over(e)
		}
		// The time is looked at last of all.
		begin()
		w.within = func() { w.waits(24 * time.Hour) }
		w.turns()
		w.wants(fmt.Sprint("its day ends during the last question, by an NZB ", nzb), 0, "0 old-stays waited")
	}
	nzb = false
	// A person chose the copy that was replaced, by whatever way that came about.
	w.begin(core.MovieKey(5))
	w.exec(`UPDATE keep_bindings SET chosen_hold=hold_id,chosen_at=1`)
	w.upgrade(0, w.better())
	w.turns()
	w.wants("a chosen copy", 0, "0 old-stays chosen")
}

// What was not all replaced by one and the same new copy stays.
func TestReplacedCopyOfOthersStays(t *testing.T) {
	w := newReplacedWorld(t, config.DebridRealDebrid)
	w.begin(episodes(2)...)
	w.upgrade(0, w.better())
	w.upgrade(1, w.better())
	w.turns()
	w.wants("two new torrents", 0, "0 old-stays had-by-others", "1 old-stays had-by-others")

	w.begin(episodes(2)...)
	w.upgrade(0, w.better())
	w.exec(`DELETE FROM keep_titles WHERE id=901`)
	w.turns()
	w.wants("a title that is kept no more had it", 0, "0 old-stays had-by-others")

	// It can be the copy of a version again that is switched off for now.
	w.begin(episodes(2)...)
	w.upgrade(0, w.better())
	w.exec(`UPDATE keep_bindings SET named_hold=hold_id,hold_id=NULL WHERE keep_id=901`)
	w.turns()
	w.wants("a version that is switched off", 0, "0 old-stays had-by-others")

	// For one of two the new copy is not there any more.
	w.begin(episodes(2)...)
	pack := w.better()
	w.upgrade(0, pack)
	w.upgrade(1, pack)
	w.at.items[w.news[pack]].files = files(1)
	w.turns()
	w.wants("the new pack lacks an episode", 0, "0 old-stays new-copy-gone", "1 old-stays new-copy-gone")
}

// What is known of an NZB is its check, as long as nothing else was heard.
func TestReplacedByAnNZBThatIsNotProven(t *testing.T) {
	w := newReplacedWorld(t, config.DebridRealDebrid)
	// state is what the last check wrote down, besides that every article was found at a time.
	state := func(more string, found int64) {
		w.exec(`UPDATE keep_routes SET check_state=? WHERE account_fp='set'`, fmt.Sprintf(`{"round":2%s,"found":%d}`, more, found))
	}
	for name, do := range map[string]func(){
		"the providers changed": func() { w.usenet = "other" },
		"no provider":           func() { w.usenet = "" },
		"an import found it, and nobody asked for it": func() {
			w.exec(`UPDATE keep_routes SET account_fp=?,checked_set=?,checked_at=0,check_state='{"whole":true}' WHERE account_fp='set'`, keep.NZBUnasked, keep.NZBUnasked)
		},
		"an article was missing":                          func() { w.exec(`UPDATE keep_routes SET first_miss_at=5 WHERE account_fp='set'`) },
		"a later check for somebody else did not find it": func() { w.exec(`UPDATE keep_routes SET seen_at=checked_at-1 WHERE account_fp='set'`) },
		"a play missed one":                               func() { state(`,"whole":true`, w.now.UnixMilli()) },
		"no later check proved it":                        func() { state(`,"doubt":true`, w.now.UnixMilli()) },
		"it is due to be looked at":                       func() { w.exec(`UPDATE keep_routes SET next_due=0 WHERE account_fp='set'`) },
		"it was found long before":                        func() { state("", 5) },
		"it is gone":                                      func() { w.exec(`UPDATE keep_routes SET status='gone' WHERE account_fp='set'`) },
	} {
		w.begin(core.MovieKey(5))
		w.upgrade(0, "nzb:new")
		do()
		w.turns()
		if got := w.told(); len(w.at.deletes) != 0 || len(got) != 1 || !strings.HasPrefix(got[0], "0 old-stays new-copy-") {
			t.Errorf("%s: removed %q, %q", name, w.at.deletes, got)
		}
	}
	w.begin(core.MovieKey(5))
	w.upgrade(0, "nzb:new")
	state("", w.now.Add(-time.Minute).UnixMilli())
	w.turns()
	w.wants("a later look found what it asked for", 1, "0 old-removed")
}

// Where everybody gets the same item it stays, and no request is made for that.
func TestReplacedCopyOfASharedService(t *testing.T) {
	w := newReplacedWorld(t, config.DebridTorBox)
	w.begin(core.MovieKey(5))
	w.upgrade(0, w.better())
	w.at.step = func() { t.Error("the service was asked") }
	w.turns()
	w.wants("a shared item", 0, "0 old-stays shared-item")
}

// No clear answer: that was the only delete.
func TestReplacedCopyIsAskedForOnce(t *testing.T) {
	w := newReplacedWorld(t, config.DebridRealDebrid)
	w.begin(core.MovieKey(5))
	w.upgrade(0, w.better())
	w.at.refuses = http.StatusBadGateway
	w.turns()
	w.exec(`UPDATE debrid_claims SET remove_state='kept' WHERE remove_state='removing'`)
	w.turns()
	w.wants("no answer", 1, "0 old-stays unclear")
}

// While something passing is in the way it waits, and is asked about again every few minutes, or
// when it can be over. After a day the copy stays, for that reason, also when nobody could look
// earlier.
func TestReplacedCopyWaitsForADay(t *testing.T) {
	w := newReplacedWorld(t, config.DebridRealDebrid)
	turn := func() (bool, time.Duration) {
		t.Helper()
		did, next, err := w.a.keepRunner.Replaced.Turn(t.Context(), w.s, func() bool { return !w.on })
		w.must(err)
		if next.IsZero() {
			return did, 0
		}
		return did, next.Sub(w.now)
	}
	begin := func(do func()) {
		w.begin(core.MovieKey(5))
		w.upgrade(0, w.better())
		do()
	}
	young := func() { w.at.items[w.old].added = w.now }
	old := func() {
		if is := w.at.items[w.old]; is != nil {
			is.added = time.Unix(1, 0)
		}
	}
	for _, tc := range []struct {
		name, why string
		do, over  func()
		again     time.Duration
	}{
		{"somebody watches", "somebody-watches", func() { w.playing = true }, func() { w.playing = false }, 10 * time.Minute},
		{"an import is under way", "import-pending", func() {
			w.exec(`INSERT INTO keep_imports(source,item,by_id,step,detail,created_at,after_at) VALUES('arr',1,1,?,'{"name":"Other"}',?,0)`, keep.ImportConfirmed, time.Now().UnixMilli())
		}, func() { w.exec(`DELETE FROM keep_imports`) }, 10 * time.Minute},
		{"it was added just now", "too-new", young, old, 6*time.Hour + 5*time.Minute + time.Second},
		{"it is open", "lease", func() {
			w.exec(`INSERT INTO debrid_leases(node_id,provider_id,torrent_id,expires_at) VALUES('other','box',?,4102444800)`, w.old)
		}, func() { w.exec(`DELETE FROM debrid_leases`) }, 10 * time.Minute},
	} {
		begin(tc.do)
		if did, _ := turn(); !did {
			t.Fatal("nothing was asked")
		}
		if did, wait := turn(); did || wait != tc.again {
			t.Errorf("%s: asked again after %s", tc.name, wait)
		}
		var records int
		w.must(w.a.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM debrid_claims WHERE claim_id<>'add'`).Scan(&records))
		if tc.why == "too-new" && records != 0 {
			t.Errorf("%d records of a removal that was too early", records)
		}
		w.wants(tc.name+", first", 0)
		tc.over()
		w.waits(tc.again + time.Minute)
		w.turns()
		w.wants(tc.name+", and no more", 1, "0 old-removed")
		tc.over()

		begin(tc.do)
		turn()
		w.waits(25 * time.Hour)
		w.turns()
		w.wants(tc.name+" for a day", 0, "0 old-stays "+tc.why)
		tc.over()
		if did, wait := turn(); did || wait > 0 {
			t.Errorf("%s: it still waits, for %s", tc.name, wait)
		}
	}
	begin(func() { w.waits(25 * time.Hour) })
	w.turns()
	w.wants("nobody came for a day", 0, "0 old-stays waited")
	begin(func() { w.late = func() { w.on = false } })
	turn()
	w.waits(25 * time.Hour)
	w.on = true
	w.turns()
	w.wants("Keep was switched off", 0, "0 old-stays keep-off")

	// A pack whose last episode comes too late.
	w.begin(episodes(2)...)
	pack := w.better()
	w.upgrade(0, pack)
	w.turns()
	w.upgrade(1, pack)
	w.waits(25 * time.Hour)
	w.turns()
	w.wants("a pack that took longer", 0, "0 old-stays still-used", "1 old-stays still-used")
}

// The history says of each item what became of it, and which replacement it belongs to.
func TestReplacedCopyInTheHistory(t *testing.T) {
	w := newReplacedWorld(t, config.DebridRealDebrid)
	second := func(origin string) string {
		const other = "55555"
		is := *w.at.items[w.old]
		w.at.items[other] = &is
		w.exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,lane,purpose,state,origin,proof,item_kind,item_id,sent_at,acked_at,outcome) SELECT 'extra',provider_id,provider_kind,account_fp,info_hash,install_id,lane,purpose,state,origin,proof,item_kind,?,sent_at,acked_at,outcome FROM debrid_claims WHERE claim_id='add'`, other)
		w.exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,seen_at,updated_at,claim_id) SELECT hold_id,provider_id,account_fp,?,selection,?,status,seen_at,updated_at,'extra' FROM keep_routes WHERE item_id=?`, other, origin, w.old)
		return other
	}
	begin := func() {
		w.begin(core.MovieKey(5))
		w.upgrade(0, w.better())
	}
	begin()
	other := second("added")
	w.turns()
	if got := w.told(); !slices.Equal(got, []string{"0 old-removed", "0 old-removed"}) || !slices.Equal(w.at.deletes, []string{w.old, other}) {
		t.Errorf("two items: removed %q, %q", w.at.deletes, got)
	}
	begin()
	second("added")
	if did, _, err := w.a.keepRunner.Replaced.Turn(t.Context(), w.s, func() bool { return false }); !did || err != nil {
		t.Fatal(did, err)
	}
	w.at.refuses = http.StatusBadGateway
	w.turns()
	if got := w.told(); !slices.Equal(got, []string{"0 old-removed", "0 old-stays unclear"}) || len(w.at.deletes) != 2 {
		t.Errorf("no answer about the second: removed %q, %q", w.at.deletes, got)
	}
	begin()
	second("matched")
	w.turns()
	w.wants("the second was found there", 1, "0 old-removed", "0 old-stays not-by-keep")

	// After a day each has its own reason, and one that has its end already has no second.
	begin()
	second("matched")
	w.at.items[w.old].added = w.now
	w.turns()
	w.waits(25 * time.Hour)
	w.turns()
	w.wants("a young one, and one that was found there", 0, "0 old-stays too-new", "0 old-stays not-by-keep")
	begin()
	second("added")
	w.at.items[w.old].added = w.now
	w.turns()
	w.waits(25 * time.Hour)
	w.turns()
	w.wants("a young one, and one that nobody came to", 0, "0 old-stays too-new", "0 old-stays waited")
	begin()
	if did, _, err := w.a.keepRunner.Replaced.Turn(t.Context(), w.s, func() bool { return false }); !did || err != nil {
		t.Fatal(did, err)
	}
	w.waits(25 * time.Hour)
	w.turns()
	w.wants("removed, and then a day went by", 1, "0 old-removed")

	// Somebody else removed it meanwhile: there is nothing to say.
	begin()
	delete(w.at.items, w.old)
	w.turns()
	w.wants("it was gone", 0)
	begin()
	w.late = func() { w.exec(`UPDATE keep_routes SET status='gone' WHERE item_id=?`, w.old) }
	w.turns()
	w.wants("it is gone at the last question", 0)

	// The first copy waits while the second is replaced as well, and has its word after it.
	begin()
	w.playing = true
	w.turns()
	w.playing = false
	b, item := w.last, w.news[w.last]
	w.exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,lane,purpose,state,origin,proof,item_kind,item_id,sent_at,acked_at,outcome) SELECT 'b',provider_id,provider_kind,account_fp,?,install_id,lane,purpose,state,origin,proof,item_kind,?,sent_at,acked_at,outcome FROM debrid_claims WHERE claim_id='add'`, b, item)
	w.exec(`UPDATE keep_routes SET origin='added',claim_id='b' WHERE item_id=?`, item)
	w.upgrade(0, w.better())
	w.turns()
	w.waits(11 * time.Minute)
	w.turns()
	rows, err := w.a.db.QueryContext(t.Context(), `SELECT event,name,detail FROM keep_history WHERE event IN ('replaced','old-removed','old-stays') ORDER BY id`)
	w.must(err)
	defer rows.Close()
	of, ends := map[string]string{}, 0
	for rows.Next() {
		var event, name, detail string
		w.must(rows.Scan(&event, &name, &detail))
		var is struct{ Replacement string }
		w.must(json.Unmarshal([]byte(detail), &is))
		if event == "replaced" {
			of[is.Replacement] = name
			continue
		}
		if ends++; is.Replacement == "" || of[is.Replacement] != name {
			t.Errorf("%s of %q belongs to the replacement %q of %q", event, name, is.Replacement, of[is.Replacement])
		}
	}
	if w.must(rows.Err()); len(of) != 2 || ends != 2 {
		t.Errorf("%d replacements, %d ends", len(of), ends)
	}
}

// Nobody confirmed the removal, and its record says so.
func TestReplacedCopyInTheRecords(t *testing.T) {
	w := newReplacedWorld(t, config.DebridRealDebrid)
	w.begin(core.MovieKey(5))
	w.upgrade(0, w.better())
	w.turns()
	w.wants("removed", 1, "0 old-removed")
	w.a.debrid.Close() // what was handed to the claims' writer is written
	var purpose, by string
	w.must(w.a.db.QueryRowContext(t.Context(), `SELECT purpose,removed_by FROM debrid_claims WHERE claim_id<>'add'`).Scan(&purpose, &by))
	if purpose != "better-copy" || by != purpose {
		t.Errorf("recorded as %q, removed by %q", purpose, by)
	}
}

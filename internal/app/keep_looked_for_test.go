package app

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// An account clean-up lets no item go that by its name may be of a title without a ready
// copy, whatever Keep wrote down of torrents and whoever has the item, also when the
// title comes to that only after the preview. The same title with its copy keeps nothing
// by its name.
func TestCleanupLeavesWhatATitleIsLookedForBy(t *testing.T) {
	box := &cleanedAccount{names: map[string]string{}}
	a := setupTestAppConfigured(t, false, Options{debridProviderOptions: debrid.ProviderOptions{HTTPClient: &http.Client{Transport: box}}}, nil)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "box", Kind: config.DebridTorBox, Enabled: true, APIKey: "test-key"}}})

	exec(`INSERT INTO keep_identities(provider_id,credential_fp,account_fp) VALUES('box',?,'someone')`, a.debrid.KeepCredentials()["box"])

	const other = "998" // an id the account does not list
	hold := func(hash, item, status string) (id int64) {
		t.Helper()
		exec(`INSERT INTO keep_holds(protocol,content_key,vault_key,created_at) VALUES('torrent',?,?,1)`, hash, "bt:"+hash)
		exec(`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,7,'','',0,0,0,'','{}')`, "bt:"+hash)
		if err := a.db.QueryRowContext(ctx, `SELECT id FROM keep_holds WHERE content_key=?`, hash).Scan(&id); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,updated_at) VALUES(?,'box','someone','{"all":true}',?,'matched',?,1)`, id, item, status)
		return id
	}
	keeps, torrents := int64(0), 0
	fresh := func() string {
		torrents++
		return fmt.Sprintf("%040x", 0xf00000+torrents)
	}
	// keepAs keeps a title in a version, with a copy of its own if there is one.
	keepAs := func(key core.RatingKey, slot, status string) int64 {
		t.Helper()
		keeps++
		exec(`INSERT INTO keep_titles(id,title_key,slot,profile,created_at,updated_at) VALUES(?,?,?,'HD',0,0)`, keeps, key, slot)
		exec(`INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?)`, keeps, key)
		if slot != keep.AutoSlot {
			exec(`UPDATE keep_titles SET version_of=(SELECT id FROM keep_titles WHERE title_key=? AND slot='auto') WHERE id=?`, key, keeps)
		}
		if status != "" {
			exec(`UPDATE keep_bindings SET hold_id=?,file_path='a.mkv',payload_crc=7 WHERE keep_id=?`, hold(fresh(), other, status), keeps)
		}
		return keeps
	}
	job := func(keep int64, key core.RatingKey, kind, status, outcome string) {
		exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,created_at,updated_at) VALUES(?,?,1,1,?,?,?,0,0)`, keep, key, kind, status, outcome)
	}
	imported := func(key core.RatingKey, tries int, detail string) {
		exec(`INSERT INTO keep_imports(source,item,title_key,by_id,step,tries,detail,created_at) VALUES('s',?,?,1,?,?,?,0)`, int64(key), key, keep.ImportMissing, tries, detail)
	}
	list := func(key core.RatingKey, state keep.ListState) {
		exec(`INSERT INTO keep_lists(id,source,policy,created_at) VALUES(1,'l','{}',0) ON CONFLICT(id) DO NOTHING`)
		exec(`INSERT INTO keep_list_titles(list_id,title_key,place,state) VALUES(1,?,1,?)`, key, state)
	}
	type state struct {
		name string
		open bool
		set  func(film, show core.RatingKey) // of the two the case has; its item is the one's or the other's
	}
	episode := func(show core.RatingKey, n int) core.RatingKey { return core.EpisodeKey(show.TMDB(), 1, n) }
	states := []state{
		{"nothing at all", true, func(film, _ core.RatingKey) { keepAs(film, "auto", "") }},
		{"a job that waits for a release", true, func(film, _ core.RatingKey) {
			job(keepAs(film, "auto", ""), film, "add", "waiting", "no-release")
		}},
		{"a job that waits for the date", true, func(film, _ core.RatingKey) {
			job(keepAs(film, "auto", ""), film, "add", "waiting", "unreleased")
		}},
		{"a job that waits for room", true, func(film, _ core.RatingKey) { job(keepAs(film, "auto", ""), film, "add", "waiting", "waiting") }},
		{"a job at work", true, func(film, _ core.RatingKey) { job(keepAs(film, "auto", ""), film, "retry", "running", "") }},
		{"a job that failed", true, func(film, _ core.RatingKey) { job(keepAs(film, "auto", ""), film, "retry", "failed", "") }},
		{"a job beside a copy", true, func(film, _ core.RatingKey) { job(keepAs(film, "auto", "present"), film, "retry", "queued", "") }},
		{"a copy that was lost", true, func(film, _ core.RatingKey) {
			id := keepAs(film, "auto", "gone")
			exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,at,cause) SELECT keep_id,hold_id,'someone',1,'gone' FROM keep_bindings WHERE keep_id=?`, id)
		}},
		{"a copy that is gone and nobody noted", true, func(film, _ core.RatingKey) { keepAs(film, "auto", "gone") }},
		{"a copy that is not downloaded", true, func(film, _ core.RatingKey) { keepAs(film, "auto", "pending") }},
		{"a second version without a copy", true, func(film, _ core.RatingKey) {
			keepAs(film, "auto", "present")
			keepAs(film, "uhd", "")
		}},
		{"an episode without a copy", true, func(_, show core.RatingKey) {
			keepAs(episode(show, 1), "auto", "present")
			keepAs(episode(show, 2), "auto", "")
		}},
		{"an episode with another number", true, func(_, show core.RatingKey) {
			exec(`UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=1 WHERE keep_id=?`, keepAs(episode(show, 1), "auto", "present"))
		}},
		{"a season being got", true, func(_, show core.RatingKey) {
			job(keepAs(episode(show, 1), "auto", ""), episode(show, 1), "season", "waiting", "downloading")
		}},
		{"a show nobody listed yet", true, func(_, show core.RatingKey) {
			keeps++
			exec(`INSERT INTO keep_titles(id,title_key,scope,profile,created_at,updated_at) VALUES(?,?,'show','HD',0,0)`, keeps, show)
		}},
		{"imported, nothing was there", true, func(film, _ core.RatingKey) {
			imported(film, 0, `{"on":true,"copies":[{"hash":"`+fresh()+`","size":5}]}`)
		}},
		{"imported, not monitored", true, func(_, show core.RatingKey) { imported(show, 0, `{"show":true}`) }},
		{"imported, could not be bound", true, func(film, _ core.RatingKey) { imported(film, 10, `{"name":"Somewhere"}`) }},
		{"a list wants it", true, func(film, _ core.RatingKey) { list(film, keep.ListWaiting) }},
		{"a list that waits for a yes", true, func(_, show core.RatingKey) { list(show, keep.ListAsking) }},
		{"a better copy is chosen", true, func(film, _ core.RatingKey) {
			id := keepAs(film, "auto", "present")
			job(id, film, "upgrade", "queued", "")
			exec(`UPDATE keep_jobs SET resume_release='{"v":1}' WHERE keep_id=?`, id)
		}},
		{"a better copy is added", true, func(film, _ core.RatingKey) {
			id := keepAs(film, "auto", "present")
			job(id, film, "upgrade", "running", "")
			exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,item_id,authorized_at,read_at,updated_at)
 VALUES(?,'box','torbox','someone','',?,'keep-new',1,?,?,?,'i','','acked','997',1,1,1)`, fmt.Sprint("d", id), fresh(), id, film, fmt.Sprint("c", id))
		}},
		{"its copy", false, func(film, _ core.RatingKey) { keepAs(film, "auto", "present") }},
		{"its copy, and a better one is looked for", false, func(film, _ core.RatingKey) {
			job(keepAs(film, "auto", "present"), film, "upgrade", "queued", "")
		}},
		{"two versions with a copy each", false, func(film, _ core.RatingKey) {
			keepAs(film, "auto", "present")
			keepAs(film, "uhd", "cached")
		}},
		{"a show whose episodes have one", false, func(_, show core.RatingKey) {
			keepAs(episode(show, 1), "auto", "present")
			keepAs(episode(show, 2), "auto", "present")
		}},
		{"a copy that was lost and is back", false, func(film, _ core.RatingKey) {
			id := keepAs(film, "auto", "present")
			exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,at,cause,why) SELECT keep_id,hold_id,'someone',1,'gone','back' FROM keep_bindings WHERE keep_id=?`, id)
		}},
		{"it left its list and another wants it", true, func(film, _ core.RatingKey) {
			exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,'left','l',0),(?,'list','m',0)`, keepAs(film, "auto", ""), keeps)
		}},
		{"it left its list and nothing wants it", false, func(film, _ core.RatingKey) {
			exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,'left','l',0)`, keepAs(film, "auto", ""))
		}},
		{"a copy on an account that is not set up", true, func(film, _ core.RatingKey) {
			exec(`UPDATE keep_routes SET account_fp='before' WHERE hold_id=(SELECT hold_id FROM keep_bindings WHERE keep_id=?)`, keepAs(film, "auto", "present"))
		}},
		{"a copy without its file", true, func(film, _ core.RatingKey) {
			exec(`UPDATE keep_routes SET selection='{"paths":["b.mkv"]}' WHERE hold_id=(SELECT hold_id FROM keep_bindings WHERE keep_id=?)`, keepAs(film, "auto", "present"))
		}},
		{"a list that has let it go", false, func(film, _ core.RatingKey) { list(film, keep.ListBeyond) }},
		{"not kept", false, func(core.RatingKey, core.RatingKey) {}},
	}
	// What the jobs of a title can say of the torrent, short of naming it for the title.
	note := func(hash string, outcomes ...string) string {
		var notes []string
		for i, outcome := range outcomes {
			at := ""
			if i == len(outcomes)-1 && i > 0 {
				at = `"account":"elsewhere",`
			}
			notes = append(notes, `{"release":"r",`+at+`"outcome":"`+outcome+`","content":"`+hash+`"}`)
		}
		return `[` + strings.Join(notes, ",") + `]`
	}
	records := []struct{ name, record, notes string }{
		{"nothing", ``, ``},
		{"what waits, without this one, since an account did not answer", `{"v":1,"source":"s","release":"r","waits":"` + strings.Repeat("9", 40) + `"}`, ``},
		{"a word of one account, where another did not answer", ``, "pending stalled"},
		{"a refusal by an older server, whose record has no word of what waits", `{"v":1,"source":"s","release":"r"}`, "refused"},
		{"that it is not held, by an older server", `{"v":1,"source":"s","release":"r"}`, "not-held"},
	}
	// Each case has a film and a show, whose names nobody else has.
	words := func(n int) string {
		return "Velmora " + string(rune('A'+n/26)) + "uk" + string(rune('a'+n%26)) + "asto"
	}
	type row struct {
		what       string
		hash       string
		open       bool
		alone      bool // no record names the item and nobody has it
		want       debrid.CleanupReason
		film, show core.RatingKey
		set        func()
	}
	var rows []row
	for _, st := range states {
		for _, rec := range records {
			for _, holder := range []string{"nobody", "the title, once", "another title, as another item"} {
				if rec.name != "nothing" && holder != "nobody" {
					continue
				}
				n := len(rows)
				hash := fresh()
				film, show := core.MovieKey(int64(5000+n)), core.ShowKey(int64(5000+n))
				exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,original_title,year,browsable,detail) VALUES(?,'movie',?,?,?,2011,1,1),(?,'show',?,?,?,1994,1,1)`,
					film, 5000+n, "The "+words(n), "Another "+words(n), show, 5000+n, words(n)+" Nights", "")
				exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,?)`, film, "Known as "+words(n))
				r := row{what: st.name + "; the records say " + rec.name + "; held by " + holder, hash: hash, open: st.open, alone: rec.name == "nothing" && holder == "nobody", film: film, show: show}
				first := keeps
				r.set = func() {
					first = keeps
					st.set(film, show)
					exec(`UPDATE keep_jobs SET resume_release=CASE WHEN ?='' THEN resume_release ELSE ? END,attempts=? WHERE keep_id>? AND kind<>'upgrade'`, rec.record, rec.record, note(hash, strings.Fields(rec.notes)...), first)
				}
				switch holder {
				case "the title, once":
					hold(hash, fmt.Sprint(100+len(box.hashes)), "present")
					r.want = debrid.CleanupKeptBefore
				case "another title, as another item":
					keeps++
					exec(`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) VALUES(?,?,'HD',0,0)`, keeps, core.MovieKey(int64(9000+n)))
					exec(`INSERT INTO keep_bindings(keep_id,title_key,hold_id,file_path,payload_crc) VALUES(?,?,?,'a.mkv',7)`, keeps, core.MovieKey(int64(9000+n)), hold(hash, other, "present"))
					r.want = debrid.CleanupKept
				}
				box.hashes = append(box.hashes, hash)
				rows = append(rows, r)
			}
		}
	}
	// The item has one of the names, as releases write them. Which of the two titles it is
	// of is told by which one the state is about.
	for i, r := range rows {
		dotted := strings.ReplaceAll(words(i), " ", ".")
		name := [...]string{dotted + ".2012.1080p.WEB.h264-GRP", "Another." + dotted + ".2011.REMUX", "[Site] Known as " + words(i) + " (2010) [1080p]", dotted + ".mkv"}[i%4]
		if about := strings.Split(r.what, ";")[0]; strings.Contains(about, "episode") || strings.Contains(about, "season") || strings.Contains(about, "show") || about == "imported, not monitored" || about == "a list that waits for a yes" {
			name = dotted + [...]string{".Nights.S01E07.1080p.WEB", ".Nights.S04.COMPLETE", ".Nights.1x02.HDTV.mkv", ".Nights.Complete.Series"}[i%4]
		}
		box.names[r.hash] = name
	}

	cleanupOn(a)
	src := a.cleanupSources()
	before, o, uses, err := a.debrid.PreviewCleanup(ctx, "box", src)
	if err != nil {
		t.Fatal(err)
	}
	at := map[string]int{}
	var chosen []int
	for i, item := range o.Rows {
		at[item.Hash] = i
	}
	for _, r := range rows {
		if slices.Contains(uses[at[r.hash]].Reasons, debrid.CleanupLooking) {
			t.Fatalf("%s: looked for before anything was", r.what)
		}
		if r.alone {
			chosen = append(chosen, at[r.hash])
		}
	}
	permit := cleanupPermit(t, before, chosen...)
	remove := func(p *debrid.CleanupPreview, i int) debrid.CleanupResult {
		t.Helper()
		for {
			res, err := p.RemoveConfirmed(ctx, permit, i)
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != debrid.CleanupLater { // the server's own requests go first
				return res
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for _, r := range rows {
		r.set()
	}
	_, o, uses, err = a.debrid.PreviewCleanup(ctx, "box", src)
	if err != nil {
		t.Fatal(err)
	}
	for i, item := range o.Rows {
		n := slices.IndexFunc(rows, func(r row) bool { return r.hash == item.Hash })
		r := rows[n]
		if slices.Contains(uses[i].Reasons, debrid.CleanupLooking) != r.open || !r.open && r.want == "" && uses[i].Protected() || r.want != "" && !r.open && !slices.Contains(uses[i].Reasons, r.want) {
			t.Errorf("%s (%s): %q", r.what, box.names[r.hash], uses[i].Reasons)
		}
	}
	// The first preview knew nothing of it.
	for _, r := range rows {
		if !r.alone {
			continue
		}
		res := remove(before, at[r.hash])
		if want := map[bool]debrid.CleanupOutcome{true: debrid.CleanupSkipped, false: debrid.CleanupRemoved}[r.open]; res.Outcome != want || r.open && !slices.Contains(res.Reasons, debrid.CleanupLooking) {
			t.Errorf("%s (%s), since the preview: %+v", r.what, box.names[r.hash], res)
		}
	}

	// So does a name that the catalogue learns after the list.
	hash, film := fresh(), core.MovieKey(8888)
	box.hashes, box.names[hash] = append(box.hashes, hash), "Amber.Ledger.2011.1080p.WEB.h264-GRP"
	exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,original_title,year,browsable,detail) VALUES(?,'movie',8888,'The Tin Orchard','',2011,1,1)`, film)
	keepAs(film, "auto", "")
	since, o, uses, err := a.debrid.PreviewCleanup(ctx, "box", src)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(o.Rows, func(item debrid.ObservedItem) bool { return item.Hash == hash })
	if uses[i].Protected() {
		t.Fatalf("under a name nobody knows: %q", uses[i].Reasons)
	}
	exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,'Amber Ledger')`, film)
	permit = cleanupPermit(t, since, i)
	if res := remove(since, i); res.Outcome != debrid.CleanupSkipped || !slices.Contains(res.Reasons, debrid.CleanupLooking) {
		t.Errorf("its name was learned since the list: %+v", res)
	}

	// And one in a spelling that only a search takes: the list offers it, and it stays.
	hash = fresh()
	box.hashes, box.names[hash] = append(box.hashes, hash), "Mon.Été4.E01.1080p.WEB.h264-GRP"
	exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,original_title,year,browsable,detail) VALUES(?,'show',8889,'Mon Été','',2011,1,1)`, core.ShowKey(8889))
	keepAs(episode(core.ShowKey(8889), 1), "auto", "")
	if since, o, uses, err = a.debrid.PreviewCleanup(ctx, "box", src); err != nil {
		t.Fatal(err)
	}
	i = slices.IndexFunc(o.Rows, func(item debrid.ObservedItem) bool { return item.Hash == hash })
	if uses[i].Protected() {
		t.Fatalf("the list finds it by itself now: %q", uses[i].Reasons)
	}
	permit = cleanupPermit(t, since, i)
	if res := remove(since, i); res.Outcome != debrid.CleanupSkipped || !slices.Contains(res.Reasons, debrid.CleanupLooking) {
		t.Errorf("a search would take it: %+v", res)
	}
}

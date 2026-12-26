package admin_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

const keptHash = "0123456789abcdef0123456789abcdef01234567"

type keptFixture struct {
	t                      *testing.T
	db                     *sql.DB
	st                     *keep.Store
	h                      http.Handler
	svc                    *keep.Service
	viewer, read, manage   string
	film, waiting, episode core.RatingKey
	// names overrides the catalogue stub per key; nil means not stored.
	names map[core.RatingKey]*core.Title
	off   bool          // Keep is switched off
	asks  *atomic.Int64 // the milliseconds of the store's clock, once somebody asked
	cfg   *config.Store
	// as is the token of a new administrator with those permissions.
	as func(name, permissions string) string
}

// newKeptFixture keeps a bound film with a copy on a configured account, an
// episode whose job waits on a found release, and a second film.
func newKeptFixture(t *testing.T, prepare ...func(*sql.DB)) *keptFixture {
	ctx := t.Context()
	db := store.OpenTest(t)
	for _, fn := range prepare {
		fn(db)
	}
	if _, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { users.Close() })
	roles := admins.NewStore(db)
	local, _ := identity.NewLocal(db)
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	as := func(name, permission string) string {
		id, err := local.CreateViewer(ctx, name, "test-password-34")
		if err != nil {
			t.Fatal(err)
		}
		if err = users.RefreshViewers(ctx); err != nil {
			t.Fatal(err)
		}
		if permission != "" {
			role, err := roles.SaveRole(ctx, admins.Role{Name: name, Permissions: strings.Fields(permission)})
			if err != nil {
				t.Fatal(err)
			}
			if err = roles.SetMember(ctx, id, role.ID); err != nil {
				t.Fatal(err)
			}
		}
		token, err := grants.Issue(ctx, id, nil, admins.Surface, core.Device{})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	f := &keptFixture{t: t, db: db, st: keep.NewStore(db, nil), viewer: as("ordinary", ""), read: as("reader", "sources.view"), manage: as("manager", "sources.manage"),
		film: core.MovieKey(5), waiting: core.MovieKey(6), episode: core.EpisodeKey(9, 1, 2)}
	f.as = as
	f.st.IndexList(func() keep.ListAccounts {
		return keep.ListAccounts{Configured: map[string]string{"deb-1": "cred-k1", "deb-2": "cred-k2"},
			Services: []keep.ListService{{ProviderID: "deb-1", Label: "Real-Debrid"}, {ProviderID: "deb-2", Label: "TorBox"}}}
	})
	svc := &keep.Service{Store: f.st, Enabled: func() bool { return !f.off },
		ProfileFor: func(_ context.Context, _ int64, k core.RatingKey) (string, error) {
			if k == core.MovieKey(404) {
				return "", core.ErrNotFound
			}
			return "HD", nil
		},
		Configured:  func() map[string]string { return map[string]string{"deb-1": "cred-k1", "deb-2": "cred-k2"} },
		StoredTitle: func(_ context.Context, k core.RatingKey) (*core.Title, error) { return &core.Title{Key: k}, nil },
		Target: func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
			return core.KeepTarget{State: core.KeepTargetReached}, nil
		},
		Titles: func(_ context.Context, keys []core.RatingKey) ([]core.Title, error) {
			var out []core.Title
			for _, k := range keys {
				if name, ok := f.names[k]; ok {
					if name != nil {
						out = append(out, *name)
					}
					continue
				}
				out = append(out, core.Title{Key: k, Title: "Name " + k.String(), Year: 2021})
			}
			return out, nil
		}}
	cfg := newStore(t, func(c *config.Config) {
		c.SetupComplete = true
		c.Debrid.Providers = []config.DebridProvider{{ID: "deb-1", Kind: config.DebridRealDebrid, Name: "Home", APIKey: "k1", Enabled: true},
			{ID: "deb-2", Kind: config.DebridTorBox, APIKey: "k2", Enabled: true}}
	})
	f.svc, f.cfg = svc, cfg
	f.h = admin.NewHandler(admin.Deps{Config: cfg, Kept: svc, Admins: roles, IdentityGrants: grants,
		KeptUnsaved: func(ctx context.Context, cfg config.Indexer) keep.OneSource {
			s := newznab.UnsavedSource(ctx, cfg)
			return keep.OneSource{On: s.On, Torrents: s.Torrents, NZBs: s.NZBs, Limited: s.Limit, Day: s.Day, MayAsk: func(core.KeepAsker) bool { return true }}
		},
		ResolveOwnerToken: func(_ context.Context, s string) (*core.User, error) {
			return &core.User{ID: 44, IsOwner: s == "owner"}, nil
		}})
	mine := keep.Reason{Reason: "owner", Source: "44"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.st.RememberAccount(ctx, "deb-1", "cred-k1", "acct-fp-1", func() bool { return true }))
	must(f.st.RememberAccount(ctx, "deb-2", "cred-k2", "acct-fp-2", func() bool { return true }))
	film, err := f.st.Add(ctx, keep.Keep{TitleKey: f.film}, mine)
	must(err)
	hold, err := f.st.PutHold(ctx, keep.Hold{ReleaseID: "rel-film", Name: "Film.2021.1080p", Size: 9, Protocol: "torrent", ContentKey: keptHash})
	must(err)
	bs, err := f.st.Bindings(ctx, film.ID)
	must(err)
	b := bs[0]
	b.HoldID, b.BoundBy, b.FilePath, b.FileSize, b.ReleaseID = hold.ID, keep.BoundByMatch, "f.mkv", 9, "rel-film"
	must(f.st.Bind(ctx, b))
	must(f.st.PutRoute(ctx, keep.Route{HoldID: hold.ID, ProviderID: "deb-1", AccountFP: "acct-fp-1", ItemID: "item-secret-1",
		Origin: keep.OriginMatched, Status: keep.RoutePresent, SeenAt: time.UnixMilli(1_800_000_000_000), Selection: keep.Selection{Paths: []string{"f.mkv"}}}))
	for _, key := range []core.RatingKey{f.waiting, f.episode} {
		k, err := f.st.Add(ctx, keep.Keep{TitleKey: key}, mine)
		must(err)
		j, err := f.st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "press-" + key.String()})
		must(err)
		_, err = db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting',outcome='waiting',reason=?,found=1,resume_release=?,wait_until=?,attempts=? WHERE id=?`,
			keep.ReasonAwaitingAdd, `{"v":1,"source":"ix","release":"resume-secret"}`, time.UnixMilli(1_900_000_000_000).UnixMilli(), `[{"release_id":"attempt-secret","outcome":"refused"}]`, j.ID)
		must(err)
	}
	return f
}

func (f *keptFixture) call(token, method, path string, want int) map[string]any {
	f.t.Helper()
	return f.callAt(token, method, "/ether/api/kept"+path, want)
}

func (f *keptFixture) callAt(token, method, target string, want int) map[string]any {
	f.t.Helper()
	r := req(method, target, "")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	res := serve(f.h, r)
	if res.Code != want {
		f.t.Fatalf("%s %s: %d %s", method, target, res.Code, res.Body)
	}
	out := map[string]any{}
	if method != http.MethodHead && res.Body.Len() > 0 {
		decode(f.t, res, &out)
	}
	return out
}

func keptCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

// Owner and Sources managers change, Sources viewers read, anyone else is
// refused; the reference lists every route.
func TestKeptPermissions(t *testing.T) {
	f := newKeptFixture(t)
	film, other := "/"+f.film.String(), "/"+core.MovieKey(7).String()
	for _, tc := range []struct {
		method, path string
		reader       int // a Sources viewer
	}{
		{"GET", "", 200}, {"HEAD", "", 200}, {"GET", film, 200}, {"HEAD", film, 200},
		{"PUT", other, 403}, {"DELETE", film, 403}, {"POST", film + "/retry", 403}, {"POST", film + "/search", 403},
	} {
		f.call("", tc.method, tc.path, 401)
		f.call(f.viewer, tc.method, tc.path, 401)
		f.call(f.read, tc.method, tc.path, tc.reader)
	}
	f.call(f.manage, "PUT", other, 200)
	f.call("owner", "PUT", other, 200)
	if got := f.call(f.read, "GET", other, 200); len(got["keeps"].([]any)) != 1 {
		t.Fatal(got)
	}
	spec := f.callAt("owner", "GET", "/ether/api/openapi.json", 200)
	paths, _ := spec["paths"].(map[string]any)
	for _, op := range []string{"get", "get /{key}", "put /{key}", "delete /{key}", "post /{key}/retry", "post /{key}/search"} {
		method, suffix, _ := strings.Cut(op, " ")
		if ops, _ := paths["/ether/api/kept"+suffix].(map[string]any); ops[method] == nil {
			t.Fatalf("reference misses %s", op)
		}
	}
}

// A season is refused with a stable code on every route, a show where a title is
// searched, and nothing is written.
func TestKeptRejectsShowsAndSeasons(t *testing.T) {
	f := newKeptFixture(t)
	for _, key := range []core.RatingKey{core.ShowKey(9), core.SeasonKey(9, 1)} {
		for _, rt := range [][2]string{{"POST", "/search"}, {"POST", "/retry"}, {"PUT", ""}, {"GET", ""}, {"DELETE", ""}} {
			if rt[1] == "" && key.Kind() == core.KindShow {
				continue
			}
			if got := f.call("owner", rt[0], "/"+key.String()+rt[1], 400); keptCode(got) != "kind_not_supported" {
				t.Fatalf("%s %v: %v", rt[0], key, got)
			}
		}
	}
	var n int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_titles`).Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if got := f.call("owner", "PUT", "/"+core.MovieKey(404).String(), 404); keptCode(got) != "not_found" {
		t.Fatal(got)
	}
	f.call("owner", "PUT", "/"+core.MovieKey(8).String()+"?x=1", 400)
	f.call("owner", "GET", "?limit=101", 400)
	f.call("owner", "GET", "?details=2", 400)
	f.call("owner", "GET", "?details=1&details=1", 400)
	f.call("owner", "GET", "?attention=1&after=bad", 400)
}

// details=1 adds where and how a title is held for the owner and Sources
// managers; a viewer asking gets exactly the plain response. Neither ever
// carries fingerprints, item ids, attempts, resume tokens or reason sources.
func TestKeptDetailsAndPrivateFields(t *testing.T) {
	f := newKeptFixture(t)
	raw := func(token, path string) string {
		r := req("GET", "/ether/api/kept"+path, "")
		r.Header.Set("Authorization", "Bearer "+token)
		res := serve(f.h, r)
		if res.Code != 200 {
			t.Fatal(path, res.Code, res.Body)
		}
		return res.Body.String()
	}
	film := "/" + f.film.String()
	for _, path := range []string{"", film, "?attention=1"} {
		plain := raw(f.read, path)
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		if asked := raw(f.read, path+sep+"details=1"); asked != plain {
			t.Fatalf("%q: a viewer's details read differs:\n%s\n%s", path, plain, asked)
		}
		for _, token := range []string{f.read, f.manage, "owner"} {
			for i, body := range []string{raw(token, path), raw(token, path+sep+"details=1")} {
				for _, secret := range []string{"acct-fp-1", "cred-k1", "item-secret-1", "resume-secret", "attempt-secret", `"44"`, "attempts", "resume"} {
					if secret == "attempts" && path == film && token != f.read && i == 1 {
						continue // the history's own list, in one title's details
					}
					if strings.Contains(body, secret) {
						t.Fatalf("%q exposes %s: %s", path, secret, body)
					}
				}
			}
		}
		if strings.Contains(plain, keptHash) || strings.Contains(plain, "copies") || strings.Contains(plain, "rel-film") {
			t.Fatalf("%q plain read exposes details: %s", path, plain)
		}
	}
	plain := f.call(f.read, "GET", film, 200)["keeps"].([]any)[0].(map[string]any)
	row := plain["titles"].([]any)[0].(map[string]any)
	if plain["title"] != "Name "+f.film.String() || plain["mine"] != false || plain["keptByOthers"] != true || plain["kind"] != "movie" ||
		row["state"] != "not-held/looking" || row["unverified"] != true || row["working"] != false || row["found"] != false || row["confirmedAt"] == nil {
		t.Fatalf("plain %v", plain)
	}
	if places := row["places"].([]any); len(places) != 1 || places[0].(map[string]any)["service"] != "Real-Debrid" {
		t.Fatal(places)
	}
	owned := f.call("owner", "GET", film+"?details=1", 200)["keeps"].([]any)[0].(map[string]any)
	row = owned["titles"].([]any)[0].(map[string]any)
	copies := row["copies"].([]any)
	if owned["mine"] != true || owned["createdAt"] == nil || row["infoHash"] != keptHash || row["releaseId"] != "rel-film" || row["boundBy"] != "match" || len(copies) != 1 {
		t.Fatalf("details %v", owned)
	}
	if c := copies[0].(map[string]any); c["account"] != "deb-1" || c["name"] != "Home" || c["origin"] != "matched" || c["seenAt"] == nil {
		t.Fatal(c)
	}
	// A found release waiting to be added: found, a next run, no countdown words.
	waiting := f.call("owner", "GET", "/"+f.waiting.String()+"?details=1", 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	if waiting["found"] != true || waiting["nextAt"] == nil || waiting["batch"] == nil || waiting["job"].(map[string]any)["reason"] != keep.ReasonAwaitingAdd {
		t.Fatalf("waiting %v", waiting)
	}
	batches := f.call(f.read, "GET", "/"+f.waiting.String(), 200)["batches"].(map[string]any)
	if b, _ := batches[waiting["batch"].(string)].(map[string]any); b["total"] != 1.0 || b["finished"] != 0.0 {
		t.Fatalf("batches %v", batches)
	}
	// "No release found" has no countdown.
	if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_jobs SET outcome='no-release',reason='' WHERE title_key=?`, f.waiting); err != nil {
		t.Fatal(err)
	}
	none := f.call("owner", "GET", "/"+f.waiting.String(), 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	if none["state"] != "not-held/no-release" || none["found"] != false || none["nextAt"] != nil {
		t.Fatalf("no release %v", none)
	}
	// Where the settings leave nobody to ask, it says so instead.
	if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='4K' WHERE title_key=?`, f.waiting); err != nil {
		t.Fatal(err)
	}
	asked := ""
	f.svc.NoSources = func(as core.KeepAsker) bool { asked = as.Profile; return true }
	titleOf := func(key core.RatingKey) map[string]any {
		return f.call("owner", "GET", "/"+key.String(), 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	}
	if got := titleOf(f.waiting); none["noSources"] != nil || got["noSources"] != true || asked != "4K" {
		t.Fatalf("nobody to ask for %q: %v", asked, got)
	}
	if got := titleOf(f.film); got["noSources"] != nil {
		t.Fatalf("a title with its copy: %v", got)
	}
}

// A title with its copy says why nothing better is looked for. With a search under way
// its row is what it was, but for the one word that says so, and the list has none.
func TestKeptSearchForABetterCopy(t *testing.T) {
	f := newKeptFixture(t)
	film := "/" + f.film.String()
	exec := func(q string) {
		t.Helper()
		if _, err := f.db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	row := func() string {
		b, err := json.Marshal(f.call("owner", "GET", film, 200)) // the whole answer, its batches too
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// Its torrent is stored too: it is ready.
	exec(`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info)
 VALUES('bt:` + keptHash + `','torrent','n','t',0,0,0,0,0,0,'',0,0,1,'','',0,0,0,'','{}')`)
	exec(`UPDATE keep_holds SET vault_key='bt:` + keptHash + `'`)
	exec(`UPDATE keep_bindings SET payload_crc=1 WHERE hold_id IS NOT NULL`)
	list := func() string { return fmt.Sprint(f.call("owner", "GET", "", 200)) }
	was, listed, reached := row(), list(), f.svc.Target
	if !strings.Contains(was, `"state":"ready"`) {
		t.Fatal(was)
	}
	target := func(state core.KeepTargetState, why core.KeepWhy) {
		f.svc.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
			return core.KeepTarget{State: state, Why: why}, nil
		}
	}
	refused := func(code string) {
		t.Helper()
		if got := f.call(f.manage, "POST", film+"/search", 409); keptCode(got) != code {
			t.Errorf("%v, want %s", got, code)
		}
	}
	target(core.KeepTargetOff, "")
	refused("upgrades_off")
	target(core.KeepTargetUnknown, core.KeepWhyUnknownTarget)
	refused("unknown_target")
	target(core.KeepTargetUnknown, core.KeepWhyUnknownCopy)
	refused("unknown_copy")
	f.svc.Target = reached
	f.svc.UpgradesKnown = func(context.Context) (bool, error) { return false, nil }
	refused("older_server")
	f.svc.UpgradesKnown = nil
	if got := row(); got != was {
		t.Errorf("a refusal changed %s to %s", was, got)
	}
	if got := f.call(f.manage, "POST", film+"/search", 200); got["batch"] == "" {
		t.Error(got)
	}
	refused("busy")
	if got := f.call(f.manage, "POST", film+"/retry", 409); keptCode(got) != "not_eligible" {
		t.Error(got)
	}
	searching := strings.Replace(was, `"upgrade":{`, `"upgrade":{"searching":true,`, 1)
	for _, tc := range []struct {
		name, set string
		shows     bool
	}{
		{"queued", `status='queued'`, true},
		{"running", `status='running'`, true},
		{"waiting", `status='waiting'`, true},
		{"nobody pressed for it", `status='queued',batch=''`, false}, // a Search takes its place
		{"done", `status='done',batch='press'`, false},
		{"failed", `status='failed'`, false},
		{"cancelled", `status='cancelled'`, false},
	} {
		exec(`UPDATE keep_jobs SET ` + tc.set + ` WHERE kind='upgrade'`)
		want := was
		if tc.shows {
			want = searching
		}
		if got := row(); got != want {
			t.Errorf("%s: %s, want %s", tc.name, got, want)
		}
		// Whoever may only look sees it too.
		seen := f.call(f.read, "GET", film, 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
		if got := seen["upgrade"].(map[string]any)["searching"] == true; got != tc.shows {
			t.Errorf("%s: with sources.view alone searching is %v", tc.name, got)
		}
		if got := list(); got != listed {
			t.Errorf("%s: the list has %s, was %s", tc.name, got, listed)
		}
	}
	// Nothing is at work while Keep is off, whatever waits.
	exec(`UPDATE keep_jobs SET status='queued' WHERE kind='upgrade'`)
	f.off = true
	if got, want := row(), strings.Replace(was, `"enabled":true`, `"enabled":false`, 1); got != want {
		t.Errorf("with Keep off %s, want %s", got, want)
	}
	f.off = false
	if got := row(); got != searching {
		t.Errorf("with Keep on again %s, want %s", got, searching)
	}
	// One that waits begins anew with another Search.
	exec(`UPDATE keep_jobs SET status='waiting' WHERE kind='upgrade'`)
	f.call(f.manage, "POST", film+"/search", 200)
	if got := row(); got != searching {
		t.Errorf("searched for again %s, want %s", got, searching)
	}
	exec(`UPDATE keep_jobs SET status='cancelled' WHERE kind='upgrade' AND id<(SELECT MAX(id) FROM keep_jobs)`)
	// One that nobody pressed for keeps a Search away while its add is open.
	exec(`UPDATE keep_jobs SET status='waiting',batch='' WHERE kind='upgrade' AND status='queued'`)
	exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
SELECT 'open','deb-1','realdebrid','a','c','hash','new',id,keep_id,title_key,'claim','local','node','pending',1,1,1 FROM keep_jobs WHERE kind='upgrade' AND status='waiting'`)
	if got := row(); got != searching {
		t.Errorf("with an open add %s, want %s", got, searching)
	}
	refused("busy")
	exec(`DELETE FROM keep_dispatches`)
	exec(`UPDATE keep_jobs SET status='cancelled' WHERE kind='upgrade'`)
	exec(`UPDATE keep_bindings SET bound_by='pick'`)
	picked := f.call(f.manage, "POST", film+"/search", 409)
	if message := fmt.Sprint(picked); keptCode(picked) != "picked" || !strings.Contains(message, "by hand") {
		t.Error(picked)
	}
}

// Actions answer busy and not-eligible as conflicts; Unkeep removes only the
// caller's reason and says whether someone else keeps the title.
func TestKeptActionsAndUnkeep(t *testing.T) {
	f := newKeptFixture(t)
	fresh := "/" + core.MovieKey(7).String()
	f.call(f.manage, "PUT", fresh, 200)
	if got := f.call(f.manage, "POST", fresh+"/search", 409); keptCode(got) != "busy" {
		t.Fatal(got)
	}
	film := "/" + f.film.String()
	if got := f.call(f.manage, "POST", film+"/retry", 409); keptCode(got) != "not_eligible" {
		t.Fatal(got)
	}
	if got := f.call(f.manage, "POST", film+"/search", 200); got["batch"] == "" {
		t.Fatal(got)
	}
	if got := f.call(f.manage, "POST", "/"+f.waiting.String()+"/retry", 200); got["batch"] == "" {
		t.Fatal(got)
	}
	f.call(f.manage, "POST", "/"+core.MovieKey(99).String()+"/search", 404)
	f.call(f.manage, "PUT", film, 200)
	if got := f.call(f.manage, "DELETE", film, 200); got["stillKept"] != true {
		t.Fatal(got)
	}
	f.call(f.manage, "DELETE", film, 404)
	if got := f.call("owner", "DELETE", film, 200); got["stillKept"] != false {
		t.Fatal(got)
	}
	f.call(f.read, "GET", film, 404)
}

// No GET or HEAD form writes: every statement they run reads.
func TestKeptReadsNeverWrite(t *testing.T) {
	f := newKeptFixture(t)
	film := "/" + f.film.String()
	for _, method := range []string{"GET", "HEAD"} {
		for _, path := range []string{"", "?details=1", "?attention=1", "?attention=1&details=1", "?limit=1&after=1", film, film + "?details=1"} {
			ctx, stats := store.WithQueryStats(t.Context())
			r := req(method, "/ether/api/kept"+path, "").WithContext(ctx)
			r.Header.Set("Authorization", "Bearer owner")
			if res := serve(f.h, r); res.Code != 200 {
				t.Fatal(method, path, res.Code, res.Body)
			}
			reads := 0
			for _, s := range stats.Statements() {
				first := strings.ToUpper(strings.Fields(s.SQL)[0])
				if first != "SELECT" && first != "WITH" {
					t.Fatalf("%s %q runs %s", method, path, s.SQL)
				}
				reads++
			}
			if reads == 0 {
				t.Fatalf("%s %q: no statements recorded", method, path)
			}
		}
	}
	// The same recording sees a write: a Keep press.
	ctx, stats := store.WithQueryStats(t.Context())
	r := req("PUT", "/ether/api/kept/"+core.MovieKey(7).String(), "").WithContext(ctx)
	r.Header.Set("Authorization", "Bearer owner")
	if res := serve(f.h, r); res.Code != 200 {
		t.Fatal(res.Code, res.Body)
	}
	wrote := false
	for _, s := range stats.Statements() {
		wrote = wrote || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(s.SQL)), "INSERT")
	}
	if !wrote {
		t.Fatal("the recording misses writes")
	}
}

// While an upgrade still builds the attention view the list answers
// without the signal; before the page's own index it answers 503.
func TestKeptPendingUpgrade(t *testing.T) {
	f := newKeptFixture(t)
	if _, err := f.db.ExecContext(t.Context(), `DELETE FROM schema_migrations WHERE component='keep_job_need'`); err != nil {
		t.Fatal(err)
	}
	got := f.call(f.read, "GET", "", 200)
	if _, ok := got["attention"]; ok || got["attentionPending"] != true || len(got["keeps"].([]any)) != 3 {
		t.Fatalf("pending attention %v", got)
	}
	if got := f.call(f.read, "GET", "?attention=1", 503); keptCode(got) != "keep_upgrading" {
		t.Fatal(got)
	}
	// Hidden on a fresh database before any write: a step once seen applied
	// is remembered for the process.
	f = newKeptFixture(t, func(db *sql.DB) {
		if _, err := db.ExecContext(t.Context(), `UPDATE schema_migrations SET component='pending' WHERE component='keep' AND version=18`); err != nil {
			t.Fatal(err)
		}
	})
	for _, path := range []string{"", "/" + f.film.String()} {
		if got := f.call(f.read, "GET", path, 503); keptCode(got) != "keep_upgrading" {
			t.Fatal(path, got)
		}
	}
}

// next is passed back as after until a page comes back without one, in
// both list forms, two at a time over five titles; attention cards keep
// their own keeps.
func TestKeptCursor(t *testing.T) {
	f := newKeptFixture(t)
	ctx := t.Context()
	keys := []core.RatingKey{f.film, f.waiting, f.episode, core.MovieKey(7), core.MovieKey(8)}
	f.call("owner", "PUT", "/"+keys[3].String(), 200)
	f.call(f.manage, "PUT", "/"+keys[4].String(), 200)
	// Every title's job runs out of adds: five warnings.
	for _, key := range keys {
		k, err := f.st.Find(ctx, key, keep.ScopeTitle, keep.AutoSlot)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := f.st.Jobs(ctx, k.ID)
		if err == nil && len(jobs) == 0 {
			_, err = f.st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Status: keep.JobFailed, Outcome: keep.JobExhausted})
		} else if err == nil {
			j := jobs[0]
			j.Status, j.Outcome = keep.JobFailed, keep.JobExhausted
			_, err = f.st.UpdateJob(ctx, j)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, form := range []string{"", "&attention=1"} {
		var got []core.RatingKey
		after := ""
		for range 5 {
			page := f.call(f.read, "GET", "?limit=2"+form+after, 200)
			for _, k := range page["keeps"].([]any) {
				entry := k.(map[string]any)
				key, _ := core.ParseRatingKey(entry["key"].(string))
				if key <= 0 || entry["kind"] == "" || entry["keptByOthers"] != true {
					t.Fatalf("%q: card %v", form, entry)
				}
				got = append(got, key)
			}
			next, ok := page["next"].(string)
			if !ok {
				break
			}
			after = "&after=" + next
		}
		if fmt.Sprint(got) != fmt.Sprint(keys) {
			t.Fatalf("%q: pages %v, want %v", form, got, keys)
		}
	}
	// The attention list needs both parts of its cursor.
	for _, after := range []string{"1", "1:", ":" + f.film.String()} {
		f.call(f.read, "GET", "?attention=1&after="+after, 400)
	}
	f.call(f.read, "GET", "?after=1", 200)
}

// What a show keeps is told as such and not as a person: beside a person's
// keep, and alone, where the episode is on no list and its warning is the
// show's.
func TestKeptByShow(t *testing.T) {
	f := newKeptFixture(t)
	ctx := t.Context()
	show, err := f.st.Add(ctx, keep.Keep{TitleKey: core.ShowKey(9), Scope: keep.ScopeShow}, keep.Reason{Reason: "owner", Source: "44"})
	if err != nil {
		t.Fatal(err)
	}
	alone := core.EpisodeKey(9, 1, 3)
	f.names = map[core.RatingKey]*core.Title{alone: {Key: alone, Type: core.TypeEpisode, Title: "The Ferry", Season: 1, Episode: 3}}
	for _, key := range []core.RatingKey{f.episode, alone} {
		k, err := f.st.Add(ctx, keep.Keep{TitleKey: key}, keep.Reason{Reason: keep.ReasonMonitor, Source: strconv.FormatInt(show.ID, 10)})
		if err == nil && key == alone {
			_, err = f.st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Status: keep.JobFailed, Outcome: keep.JobExhausted})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	entry := func(path string) map[string]any {
		t.Helper()
		keeps := f.call("owner", "GET", path, 200)["keeps"].([]any)
		if len(keeps) != 1 {
			t.Fatalf("%s: %v", path, keeps)
		}
		return keeps[0].(map[string]any)
	}
	if e := entry("/" + f.film.String()); e["keptByShow"] != false || e["warnings"] != nil {
		t.Fatalf("film %v", e)
	}
	if e := entry("/" + f.episode.String()); e["mine"] != true || e["keptByOthers"] != false || e["keptByShow"] != true {
		t.Fatalf("mine and the show's %v", e)
	}
	if e := entry("/" + alone.String()); e["mine"] != false || e["keptByOthers"] != false || e["keptByShow"] != true {
		t.Fatalf("the show's %v", e)
	}
	list := f.call("owner", "GET", "", 200)
	for _, k := range list["keeps"].([]any) {
		if k.(map[string]any)["key"] == alone.String() {
			t.Fatalf("listed: %v", k)
		}
	}
	if len(list["keeps"].([]any)) != 3 || list["attention"] != true {
		t.Fatalf("%v", list)
	}
	e := entry("?attention=1")
	titles := e["titles"].([]any)
	if e["key"] != show.TitleKey.String() || e["kind"] != "show" || e["warnings"] != 1.0 || len(titles) != 1 {
		t.Fatalf("the show's entry %v", e)
	}
	if title := titles[0].(map[string]any); title["key"] != alone.String() || title["title"] != "The Ferry" || title["season"] != 1.0 || title["episode"] != 3.0 || title["warning"] == nil {
		t.Fatalf("its episode %v", title)
	}
}

// places and confirmedAt count every present copy; copies show each
// account's latest sighting, whatever its status.
func TestKeptPlacesAndCopies(t *testing.T) {
	f := newKeptFixture(t)
	ctx := t.Context()
	bs, err := f.st.Bindings(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.st.PutRoute(ctx, keep.Route{HoldID: bs[0].HoldID, ProviderID: "deb-1", AccountFP: "acct-fp-1", ItemID: "item-secret-2",
		Origin: keep.OriginAdded, Status: keep.RoutePending, SeenAt: time.UnixMilli(1_800_000_100_000), Selection: keep.Selection{Paths: []string{"f.mkv"}}}); err != nil {
		t.Fatal(err)
	}
	row := f.call("owner", "GET", "/"+f.film.String()+"?details=1", 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	confirmed, _ := time.Parse(time.RFC3339Nano, row["confirmedAt"].(string))
	copies := row["copies"].([]any)
	if places := row["places"].([]any); len(places) != 1 || !confirmed.Equal(time.UnixMilli(1_800_000_000_000)) ||
		len(copies) != 1 || copies[0].(map[string]any)["status"] != "present" {
		t.Fatalf("places %v confirmed %v copies %v", places, confirmed, copies)
	}
	// Of a service without items the page says the same as of any other, and no item.
	if _, err = f.db.ExecContext(ctx, `UPDATE keep_routes SET item_id=?,origin='served' WHERE item_id='item-secret-1'`, core.ServedItem(keptHash)); err != nil {
		t.Fatal(err)
	}
	row = f.call("owner", "GET", "/"+f.film.String()+"?details=1", 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	was := copies[0].(map[string]any)
	was["origin"] = "served"
	if fmt.Sprint(row["copies"]) != fmt.Sprint(copies) || fmt.Sprint(row["places"]) != fmt.Sprint([]any{map[string]any{"service": was["service"]}}) || strings.Contains(fmt.Sprint(row), core.ServedItem("")) {
		t.Fatalf("served: %v", row)
	}
	if _, err = f.db.ExecContext(ctx, `UPDATE keep_routes SET status='failed'`); err != nil {
		t.Fatal(err)
	}
	row = f.call("owner", "GET", "/"+f.film.String()+"?details=1", 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	copies = row["copies"].([]any)
	if places := row["places"].([]any); len(places) != 0 || row["confirmedAt"] != nil || len(copies) != 1 || copies[0].(map[string]any)["status"] != "failed" {
		t.Fatalf("failed: %v", row)
	}
	// A second copy on the same account that can be used is the one shown,
	// though the failed one was seen later.
	if _, err = f.db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,seen_at,updated_at)
 SELECT hold_id,provider_id,account_fp,selection,'usable',origin,'present',seen_at-1000,updated_at FROM keep_routes WHERE item_id='item-secret-2'`); err != nil {
		t.Fatal(err)
	}
	row = f.call("owner", "GET", "/"+f.film.String()+"?details=1", 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	if copies = row["copies"].([]any); len(row["places"].([]any)) != 1 || len(copies) != 1 || copies[0].(map[string]any)["status"] != "present" {
		t.Fatalf("beside a usable copy: %v", row)
	}
}

// Upstream text reaches no response unless it is safe to show.
func TestKeptReleaseNameSafe(t *testing.T) {
	f := newKeptFixture(t)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_holds SET name=?`, "Film magnet:?xt=urn:btih:"+keptHash); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "?details=1"} {
		row := f.call("owner", "GET", "/"+f.film.String()+path, 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
		if row["release"].(map[string]any)["name"] != keep.HiddenName {
			t.Fatalf("%q: %v", path, row["release"])
		}
	}
}

// Writes take no body.
func TestKeptWritesRejectBodies(t *testing.T) {
	f := newKeptFixture(t)
	film := "/ether/api/kept/" + f.film.String()
	for _, rt := range [][2]string{{"PUT", film}, {"DELETE", film}, {"POST", film + "/retry"}, {"POST", film + "/search"}} {
		r := req(rt[0], rt[1], `{"x":1}`)
		r.Header.Set("Authorization", "Bearer owner")
		if res := serve(f.h, r); res.Code != http.StatusBadRequest {
			t.Fatalf("%s %s: %d %s", rt[0], rt[1], res.Code, res.Body)
		}
	}
	f.call("owner", "GET", "/"+f.film.String(), 200)
}

// A binding revision whose kept copy did not open says so on every read,
// with whether a hand pick chose it; a binding without a note says nothing.
func TestKeptOpenFailedNote(t *testing.T) {
	f := newKeptFixture(t)
	ctx := t.Context()
	row := func(path string) map[string]any {
		return f.call("owner", "GET", "/"+f.film.String()+path, 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	}
	if _, ok := row("")["openFailed"]; ok {
		t.Fatal("a note without one")
	}
	b, err := f.st.Bindings(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if did, err := f.st.RecordOpen(ctx, b[0].KeepID, b[0].TitleKey, b[0].Revision, 1, "gone"); err != nil || !did {
		t.Fatal(did, err)
	}
	for _, path := range []string{"", "?details=1"} {
		note, _ := row(path)["openFailed"].(map[string]any)
		if note["reason"] != "gone" || note["at"] == nil || note["picked"] != nil {
			t.Fatalf("%q: %v", path, note)
		}
	}
	attention := func() (int, bool) {
		got := f.call("owner", "GET", "?attention=1", 200)
		return len(got["keeps"].([]any)), got["attention"] == true
	}
	if n, warns := attention(); n != 0 || warns {
		t.Fatalf("an automatic choice's note needs the owner: %d listed, attention %v", n, warns)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE keep_bindings SET bound_by='pick'`); err != nil {
		t.Fatal(err)
	}
	if note, _ := row("")["openFailed"].(map[string]any); note["picked"] != true {
		t.Fatalf("a hand pick: %v", note)
	}
	// A hand pick's note puts the title on the attention list; its state
	// stays what Keep holds.
	state := row("")["state"]
	if did, err := f.st.RecordOpen(ctx, b[0].KeepID, b[0].TitleKey, b[0].Revision, 2, "refused"); err != nil || !did {
		t.Fatal(did, err)
	}
	if n, warns := attention(); n != 1 || !warns {
		t.Fatalf("a hand pick's note: %d listed, attention %v", n, warns)
	}
	listed := f.call("owner", "GET", "?attention=1", 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	if note, _ := listed["openFailed"].(map[string]any); listed["state"] != state || note["reason"] != "refused" || note["picked"] != true {
		t.Fatalf("listed as %v", listed)
	}
}

// The list says for every title whether Retry can change something, also
// without the details that name the reason. A file the provider blocks
// shows when the block ends and offers none.
func TestKeptOffersRetry(t *testing.T) {
	f := newKeptFixture(t)
	next := time.Now().Add(24 * time.Hour).UnixMilli()
	sent := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name, outcome, park, stop string
		until                     int64
		open                      bool // its add is open
		retry, nextAt             bool
	}{
		{"timed wait", "waiting", "", "", next, false, true, true},
		{"nothing found", "no-release", "", "", next, false, true, false},
		{"adds off", "adds-off", "", "", next, false, false, false},
		{"evidence", "waiting", "evidence", "", keep.Passive.UnixMilli(), false, false, false},
		{"empty file list", "selection-stopped", "", keep.StopNoFile, next, true, true, true},
		{"blocked file", "selection-stopped", "", keep.StopBlocked, next, true, false, true},
		{"account refuses", "selection-stopped", "evidence", keep.StopPermission, keep.Passive.UnixMilli(), true, true, false},
		{"private item", "selection-stopped", "evidence", keep.StopPrivate, keep.Passive.UnixMilli(), true, false, true},
		{"claim not confirmed", "selection-stopped", "evidence", keep.StopNotOurs, keep.Passive.UnixMilli(), true, false, true},
		{"its add is unanswered", "waiting", "", "", next, true, false, true},
		{"its item downloads", "downloading", "", "", next, true, false, true},
	} {
		if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',outcome=?,reason='',park=?,selection_stop=?,wait_until=?,retry_at=0 WHERE title_key=?`, tc.outcome, tc.park, tc.stop, tc.until, f.waiting); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `DELETE FROM keep_dispatches`); err != nil {
			t.Fatal(err)
		}
		if tc.open {
			if _, err := f.db.ExecContext(t.Context(), `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
SELECT 'open','deb-1','realdebrid','a','c','hash','new',id,keep_id,title_key,'claim','local','node','pending',CAST(? AS BIGINT),1,1 FROM keep_jobs WHERE title_key=? AND status='waiting'`, sent.UnixMilli(), f.waiting); err != nil {
				t.Fatal(err)
			}
		}
		found := false
		for _, k := range f.call(f.manage, "GET", "", 200)["keeps"].([]any) {
			row := k.(map[string]any)["titles"].([]any)[0].(map[string]any)
			if row["key"] != f.waiting.String() {
				continue
			}
			found = true
			if row["retry"] != tc.retry || (row["nextAt"] != nil) != tc.nextAt || row["job"] != nil {
				t.Errorf("%s: %v", tc.name, row)
			}
			if at, _ := row["nextAt"].(string); tc.park != "" && tc.nextAt {
				if got, err := time.Parse(time.RFC3339, at); err != nil || got.Sub(sent.Add(keep.StopLimit)).Abs() > time.Second {
					t.Errorf("%s: goes on at %s, sent %v", tc.name, at, sent)
				}
			}
		}
		if !found {
			t.Fatal("the title is not listed")
		}
	}
}

// A failed pick says in the details why its file selection stopped.
func TestKeptFailedPickReason(t *testing.T) {
	f := newKeptFixture(t)
	pick := keep.Pick{Version: 1, Source: "idx", Release: "rel", Name: "Film.2029.1080p"}.Encode()
	if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='failed',outcome='exhausted',reason=?,resume_release=?,selection_stop=? WHERE title_key=? AND status='waiting'`, keep.ReasonPicked, pick, keep.StopNotOurs, f.waiting); err != nil {
		t.Fatal(err)
	}
	for _, details := range []bool{false, true} {
		path := "/" + f.waiting.String()
		if details {
			path += "?details=1"
		}
		row := f.call(f.manage, "GET", path, 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
		job, _ := row["job"].(map[string]any)
		if row["pick"].(map[string]any)["status"] != keep.PickFailed || (job["selectionStop"] == keep.StopNotOurs) != details {
			t.Errorf("details %v: %v", details, row)
		}
	}
}

// The read of one title says where its copy is with its profile's target; a
// list does not, and a title without a copy has nothing to say it of.
func TestKeptUpgradeTarget(t *testing.T) {
	f := newKeptFixture(t)
	upgrade := func(path string) any {
		t.Helper()
		keeps := f.call(f.read, "GET", path, 200)["keeps"].([]any)
		return keeps[0].(map[string]any)["titles"].([]any)[0].(map[string]any)["upgrade"]
	}
	f.svc.Target = nil
	if got := upgrade("/" + f.film.String()); got != nil {
		t.Fatalf("without a judge %v", got)
	}
	asked := ""
	answer := core.KeepTarget{State: core.KeepTargetBelow, Why: core.KeepWhyQuality}
	f.svc.StoredTitle = func(_ context.Context, k core.RatingKey) (*core.Title, error) { return &core.Title{Key: k}, nil }
	f.svc.Target = func(title *core.Title, _ string, held core.KeepCopy) (core.KeepTarget, error) {
		if title.Key != f.film {
			t.Errorf("asked about %s", title.Key)
		}
		asked = held.Name
		return answer, nil
	}
	if got := upgrade("/" + f.film.String()); fmt.Sprint(got) != "map[state:below why:quality]" || asked != "Film.2021.1080p" {
		t.Fatalf("%v, asked %q", got, asked)
	}
	answer = core.KeepTarget{State: core.KeepTargetReached}
	if got := upgrade("/" + f.film.String()); fmt.Sprint(got) != "map[state:reached]" {
		t.Fatal(got)
	}
	if got := upgrade("/" + f.waiting.String()); got != nil {
		t.Fatalf("a title without a copy %v", got)
	}
	if got := upgrade(""); got != nil {
		t.Fatalf("the list has %v", got)
	}
}

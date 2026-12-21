package admin_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/keep"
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
			role, err := roles.SaveRole(ctx, admins.Role{Name: name, Permissions: []string{permission}})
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
	svc := &keep.Service{Store: f.st,
		ProfileFor: func(_ context.Context, _ int64, k core.RatingKey) (string, error) {
			if k == core.MovieKey(404) {
				return "", core.ErrNotFound
			}
			return "HD", nil
		},
		Configured: func() map[string]string { return map[string]string{"deb-1": "cred-k1", "deb-2": "cred-k2"} },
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
	f.svc = svc
	f.h = admin.NewHandler(admin.Deps{Config: cfg, Kept: svc, Admins: roles, IdentityGrants: grants,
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

// Milestone 1 keeps films and episodes: a show or season is refused with a
// stable code on every route, and nothing is written.
func TestKeptRejectsShowsAndSeasons(t *testing.T) {
	f := newKeptFixture(t)
	for _, key := range []core.RatingKey{core.ShowKey(9), core.SeasonKey(9, 1)} {
		for _, rt := range [][2]string{{"PUT", ""}, {"GET", ""}, {"DELETE", ""}, {"POST", "/search"}, {"POST", "/retry"}} {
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
			for _, body := range []string{raw(token, path), raw(token, path+sep+"details=1")} {
				for _, secret := range []string{"acct-fp-1", "cred-k1", "item-secret-1", "resume-secret", "attempt-secret", `"44"`, "attempts", "resume"} {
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
		len(copies) != 1 || copies[0].(map[string]any)["status"] != "pending" {
		t.Fatalf("places %v confirmed %v copies %v", places, confirmed, copies)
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
	if did, err := f.st.NoteOpenFailed(ctx, b[0].KeepID, b[0].TitleKey, b[0].Revision, "gone"); err != nil || !did {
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
	if did, err := f.st.NoteOpenFailed(ctx, b[0].KeepID, b[0].TitleKey, b[0].Revision, "refused"); err != nil || !did {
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

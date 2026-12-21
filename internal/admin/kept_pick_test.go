package admin_test

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// callBody sends body to a kept route as token and returns the decoded
// response.
func (f *keptFixture) callBody(token, method, path, body string, want int) map[string]any {
	f.t.Helper()
	r := req(method, "/ether/api/kept"+path, body)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	res := serve(f.h, r)
	if res.Code != want {
		f.t.Fatalf("%s %s %s: %d %s", method, path, body, res.Code, res.Body)
	}
	out := map[string]any{}
	if res.Body.Len() > 0 {
		decode(f.t, res, &out)
	}
	return out
}

// The pick routes: managers only, refused before any input check; POST
// takes exactly one token and DELETE nothing; the stale, busy, picked and
// no-pick answers carry their codes; the title shows the pick summary and
// no identity.
func TestKeptPick(t *testing.T) {
	f := newKeptFixture(t)
	ctx := t.Context()
	f.reviewing(func() (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{
			candidateRelease("rel-film", "Film.2021.1080p", keptHash),
			candidateRelease("rel-two", "Film.2021.2160p", "abcdef0123456789abcdef0123456789abcdef01"),
		}}, nil
	})
	if _, err := f.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',outcome='' WHERE title_key=?`, f.film); err != nil {
		t.Fatal(err)
	}
	path := "/" + f.film.String() + "/pick"
	token := f.call(f.manage, "POST", "/"+f.film.String()+"/candidates", 200)["eligible"].([]any)[1].(map[string]any)["token"].(string)
	body := `{"token":"` + token + `"}`
	for _, method := range []string{"POST", "DELETE"} {
		f.callBody("", method, path, body, 401)
		f.callBody(f.viewer, method, path, body, 401)
		for _, p := range []string{path, path + "?x=1", "/" + core.ShowKey(9).String() + "/pick", "/" + core.MovieKey(77).String() + "/pick"} {
			if got := f.callBody(f.read, method, p, body, 403); keptCode(got) != "admins_forbidden" {
				t.Fatal(p, got)
			}
		}
		f.callBody("owner", method, path+"?x=1", "", 400)
		valid := body
		if method == "DELETE" {
			valid = ""
		}
		if got := f.callBody("owner", method, "/"+core.ShowKey(9).String()+"/pick", valid, 400); keptCode(got) != "kind_not_supported" {
			t.Fatal(got)
		}
		if got := f.callBody("owner", method, "/"+core.MovieKey(77).String()+"/pick", valid, 404); keptCode(got) != "not_found" {
			t.Fatal(got)
		}
	}
	for _, bad := range []string{"", `{}`, `{"token":""}`, `{"token":1}`, `{"token":"x","release":"rel-two"}`, body + body, `{"token":"` + strings.Repeat("x", 65) + `"}`} {
		if got := f.callBody("owner", "POST", path, bad, 400); keptCode(got) != "invalid_request" {
			t.Fatal(bad, got)
		}
	}
	f.callBody("owner", "DELETE", path, body, 400)
	if got := f.callBody("owner", "POST", path, `{"token":"unknown"}`, 409); keptCode(got) != "choice_stale" {
		t.Fatal(got)
	}
	if got := f.callBody("owner", "DELETE", path, "", 409); keptCode(got) != "no_pick" {
		t.Fatal(got)
	}
	got := f.callBody(f.manage, "POST", path, body, 200)
	if got["batch"] == "" || got["batch"] == nil {
		t.Fatal(got)
	}
	if got := f.callBody(f.manage, "POST", path, body, 409); keptCode(got) != "busy" {
		t.Fatal(got)
	}
	row := func() map[string]any {
		return f.call(f.read, "GET", "/"+f.film.String(), 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
	}
	if pick, _ := row()["pick"].(map[string]any); pick["status"] != "queued" || pick["name"] != "Film.2021.2160p" || pick["size"] != float64(7) || pick["outcome"] != nil || pick["nameHidden"] != nil {
		t.Fatalf("pick %v", row())
	}
	raw := string(serveRaw(t, f, "GET", "/"+f.film.String()+"?details=1"))
	for _, secret := range []string{"idx-secret", "rel-two", "abcdef0123456789abcdef0123456789abcdef01"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("response carries %q: %s", secret, raw)
		}
	}
	// The pick waits with adds off: Search is refused, the token is spent,
	// DELETE drops the pick.
	if _, err := f.db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting',outcome='adds-off',wait_until=? WHERE title_key=? AND reason='picked'`, int64(1)<<50, f.film); err != nil {
		t.Fatal(err)
	}
	if pick, _ := row()["pick"].(map[string]any); pick["status"] != "waiting" || pick["outcome"] != "adds-off" {
		t.Fatalf("pick %v", row())
	}
	if got := f.callBody(f.manage, "POST", "/"+f.film.String()+"/search", "", 409); keptCode(got) != "picked" {
		t.Fatal(got)
	}
	if got := f.callBody(f.manage, "POST", path, body, 409); keptCode(got) != "choice_stale" {
		t.Fatal(got)
	}
	if got := f.callBody(f.manage, "DELETE", path, "", 200); got["cleared"] != true {
		t.Fatal(got)
	}
	if _, ok := row()["pick"]; ok {
		t.Fatal("pick after DELETE")
	}
	if got := f.callBody(f.manage, "DELETE", path, "", 409); keptCode(got) != "no_pick" {
		t.Fatal(got)
	}
	spec := f.callAt("owner", "GET", "/ether/api/openapi.json", 200)
	ops, _ := spec["paths"].(map[string]any)["/ether/api/kept/{key}/pick"].(map[string]any)
	if ops["post"] == nil || ops["delete"] == nil {
		t.Fatalf("reference misses the pick routes: %v", ops)
	}
}

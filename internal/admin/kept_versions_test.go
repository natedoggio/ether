package admin_test

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// The further versions of the household have their names wherever a title says which it is
// kept in, and a person gives one to what is kept already, or takes it away.
func TestKeptVersions(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.ListShares = func(context.Context, ...core.KeepAsker) ([]keep.SourceShare, error) {
		return []keep.SourceShare{{ID: "one", Name: "One", Day: 1}}, nil
	}
	set := func(of ...config.KeepVersion) {
		t.Helper()
		if err := f.cfg.Update(func(c *config.Config) error { c.Keep.Versions = of; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	phones := config.KeepVersion{ID: "v_1", Name: "Phones", Profile: "SD", For: config.KeepForMovies}
	set(config.KeepVersion{ID: config.KeepVersionHousehold}, phones, config.KeepVersion{ID: "v_2", Name: "New", Profile: "4K"})
	const list = "/versions"
	of := func(id, what string) string { return list + "/" + id + "/" + what }
	for _, tc := range []struct {
		token, method, path, body, code string
		want                            int
	}{
		{f.read, "POST", of("v_1", "preview"), `{"do":"add"}`, "admins_forbidden", 403},
		{f.read, "POST", of("v_1", "apply"), `{"do":"remove"}`, "admins_forbidden", 403},
		{"owner", "POST", of("v_1", "apply"), `{}`, "invalid_request", 400},
		{"owner", "POST", of("v_1", "preview"), `{"do":"keep"}`, "invalid_request", 400},
		{f.manage, "POST", of("v_1", "preview"), `{"do":"add"}`, "owner_required", 403},
		{f.manage, "POST", of("v_1", "apply"), `{"do":"add"}`, "owner_required", 403},
		{f.manage, "POST", of("v_1", "preview"), `{"do":"remove"}`, "owner_required", 403},
		{f.manage, "POST", of("v_1", "apply"), `{"do":"remove"}`, "owner_required", 403},
		{"owner", "POST", of("v_1", "apply"), `{"do":"remove"}`, "for_new_titles", 409},
		{"owner", "GET", list + "?all=1", "", "invalid_request", 400},
		{"owner", "POST", of("v_9", "preview"), `{"do":"add"}`, "not_found", 404},
		{"owner", "POST", of("v_9", "apply"), `{"do":"remove"}`, "not_found", 404},
		{"owner", "POST", of(keep.AutoSlot, "apply"), `{"do":"remove"}`, "not_found", 404},
		{"owner", "POST", of(config.KeepVersionHousehold, "apply"), `{"do":"add"}`, "not_found", 404},
	} {
		if got := f.callBody(tc.token, tc.method, tc.path, tc.body, tc.want); keptCode(got) != tc.code {
			t.Errorf("%s %s %s: %v", tc.method, tc.path, tc.body, got)
		}
	}
	says := func(what string, got map[string]any, want map[string]any) {
		t.Helper()
		some := map[string]any{}
		for k := range want {
			some[k] = got[k]
		}
		if fmt.Sprint(some) != fmt.Sprint(want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	rows := func(want ...string) {
		t.Helper()
		var got []string
		for _, v := range f.call(f.read, "GET", list, 200)["versions"].([]any) {
			m := v.(map[string]any)
			got = append(got, fmt.Sprint(m["id"], " ", m["name"], " ", m["profile"], " ", m["for"], " ", m["films"], m["episodes"], m["shows"], m["chosen"], " ", m["without"]))
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("listed %q, want %q", got, want)
		}
	}
	rows("v_1 Phones SD movie 0 0 0 0 2", "v_2 New 4K  0 0 0 0 3")
	do := func(id, what, change string) map[string]any {
		return f.callBody("owner", "POST", of(id, what), fmt.Sprintf(`{"do":%q}`, change), 200)
	}
	says("films", do("v_1", "preview", "add"), map[string]any{"films": 2, "episodes": 0, "shows": 0, "seasons": 0, "chosen": 0, "notAuto": 0, "left": 2,
		"sources": []any{map[string]any{"id": "one", "name": "One", "perDay": 1, "days": 2}}})
	f.svc.VersionsKnown = func(context.Context) (bool, error) { return false, nil }
	if got := f.callBody("owner", "POST", of("v_1", "apply"), `{"do":"add"}`, 409); keptCode(got) != "older_server" {
		t.Errorf("beside an older server %v", got)
	}
	f.svc.VersionsKnown = nil
	says("done", do("v_1", "apply", "add"), map[string]any{"films": 0, "left": 0})
	if err := f.svc.SetVersions(t.Context(), keep.Principal{ID: 44, Owner: true}, f.waiting, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "v_1", Profile: "SD"}, {ID: "v_2", Profile: "4K"}}, nil); err != nil {
		t.Fatal(err)
	}
	rows("v_1 Phones SD movie 2 0 0 1 0", "v_2 New 4K  1 0 0 1 2")

	version := func(key core.RatingKey) map[string]any {
		t.Helper()
		entry := f.call("owner", "GET", "/"+key.String()+"?details=1", 200)
		title := entry["keeps"].([]any)[0].(map[string]any)["titles"].([]any)
		first, further := title[0].(map[string]any), title[1].(map[string]any)
		if first["version"] != nil || first["versionName"] != nil {
			t.Errorf("the first version says %v", first)
		}
		for _, e := range entry["history"].([]any) {
			if m := e.(map[string]any); m["event"] == keep.EventVersionOn {
				further = maps.Clone(further)
				further["then"] = m["versionName"]
			}
		}
		return further
	}
	says("the film", version(f.film), map[string]any{"version": "v_1", "versionName": "Phones", "profile": "SD", "then": "Phones"})

	set(config.KeepVersion{ID: "v_2", Name: "New", Profile: "4K"})
	rows("v_2 New 4K  1 0 0 1 2", "v_1 SD SD none 2 0 0 1 <nil>")
	says("without a setting", version(f.film), map[string]any{"version": "v_1", "versionName": "SD", "then": nil})
	if got := f.callBody("owner", "POST", of("v_1", "preview"), `{"do":"add"}`, 404); keptCode(got) != "not_found" {
		t.Errorf("one that is gone is given: %v", got)
	}
	says("what goes", do("v_1", "preview", "remove"), map[string]any{"films": 2, "chosen": 1, "left": 1, "only": 0, "more": false})
	// With Keep off one can be taken away, as anything else that is kept, and none given.
	f.off = true
	if got := f.callBody("owner", "POST", of("v_2", "apply"), `{"do":"add"}`, 409); keptCode(got) != "keep_off" {
		t.Errorf("with Keep off %v", got)
	}
	says("gone", do("v_1", "apply", "remove"), map[string]any{"films": 1, "chosen": 1, "left": 0, "only": 0, "more": false})
	f.off = false
	rows("v_2 New 4K  1 0 0 1 2", "v_1 SD SD none 1 0 0 1 <nil>")
	f.exec(`UPDATE keep_titles SET versions_set=0,has_version=0 WHERE id=(SELECT version_of FROM keep_titles WHERE slot='v_1')`)
	f.exec(`DELETE FROM keep_titles WHERE slot='v_2'`)
	says("in no other", do("v_1", "apply", "remove"), map[string]any{"films": 1, "chosen": 0, "left": 0, "only": 1, "more": false})
}

// A title kept in two versions is one keep: each version is a title of it with its name
// and profile, the keep says how many are ready, and an event names its version. A title
// in one version reads as it did.
func TestKeptInTwoVersions(t *testing.T) {
	f := newKeptFixture(t)
	path := "/" + f.waiting.String() + "?details=1"
	first := func(m map[string]any) map[string]any { return m["keeps"].([]any)[0].(map[string]any) }
	before := first(f.call("owner", "GET", path, 200))
	if before["versions"] != nil || len(before["titles"].([]any)) != 1 || before["titles"].([]any)[0].(map[string]any)["version"] != nil {
		t.Errorf("in one version: %v", before)
	}
	listed := len(f.call("owner", "GET", "", 200)["keeps"].([]any))
	owner := keep.Principal{ID: 1, Owner: true}
	if err := (keep.Service{Store: f.st}).SetVersions(t.Context(), owner, f.waiting, []keep.Version{{ID: keep.AutoSlot, Profile: before["profile"].(string)}, {ID: "uhd", Profile: "4K"}}, nil); err != nil {
		t.Fatal(err)
	}
	got := f.call("owner", "GET", path, 200)
	k := first(got)
	titles := k["titles"].([]any)
	if len(got["keeps"].([]any)) != 1 || len(titles) != 2 || k["keepId"] != before["keepId"] || k["profile"] != before["profile"] {
		t.Fatalf("in two versions: %v", k)
	}
	if one, two := titles[0].(map[string]any), titles[1].(map[string]any); one["version"] != nil || one["profile"] != nil || two["version"] != "uhd" || two["profile"] != "4K" || two["key"] != one["key"] {
		t.Errorf("titles %v", titles)
	}
	if v, ok := k["versions"].(map[string]any); !ok || v["of"] != 2.0 || v["ready"] != 0.0 || v["status"] == nil {
		t.Errorf("versions %v", k["versions"])
	}
	if e := got["history"].([]any)[0].(map[string]any); e["event"] != keep.EventVersionOn || e["version"] != "uhd" {
		t.Errorf("the newest event %v", e)
	}
	// Whom its own profile leaves to ask is each version's own question, and the last
	// search names the version it was for.
	var further int64
	if err := f.db.QueryRowContext(t.Context(), `SELECT id FROM keep_titles WHERE title_key=? AND version_of IS NOT NULL`, f.waiting).Scan(&further); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AddJob(t.Context(), keep.Job{KeepID: further, Kind: keep.JobAdd}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',outcome='no-release',reason='' WHERE title_key=?`, f.waiting); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"", "uhd"} {
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO keep_history(title_key,event,result,at,first_at,detail,times,version) VALUES(?,?,'no-release',?,1000,'{}',1,?)`, int64(f.waiting), keep.EventSearched, time.Now().Add(time.Hour).UnixMilli()+int64(len(version)), version); err != nil {
			t.Fatal(err)
		}
		f.svc.NoSources = func(as core.KeepAsker) bool {
			return as.Version == version && (as.Profile == "4K") == (version == "uhd")
		}
		got := f.call("owner", "GET", path, 200)
		for i, row := range first(got)["titles"].([]any) {
			if row := row.(map[string]any); row["state"] != "not-held/no-release" || (row["noSources"] == true) != ((i == 1) == (version == "uhd")) {
				t.Errorf("%q has nobody to ask, title %d: %v, %v", version, i, row["state"], row["noSources"])
			}
		}
		if s := got["search"].(map[string]any); version == "" && s["version"] != nil || version != "" && s["version"] != version {
			t.Errorf("the last search was for %q: %v", version, s)
		}
	}
	if now := len(f.call("owner", "GET", "", 200)["keeps"].([]any)); now != listed {
		t.Errorf("the page has %d keeps, had %d", now, listed)
	}
}

// A server without Keep cannot say what is kept in the versions, so it changes none of them.
// The switch, the sources and all else are saved there as before.
func TestVersionsOnAServerWithoutKeep(t *testing.T) {
	cfg := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	profile := cfg.Read().Quality.Profiles[0].Name
	phones := config.KeepVersion{ID: "v_1", Name: "Phones", Profile: profile}
	if err := cfg.Update(func(c *config.Config) error { c.Keep.Versions = []config.KeepVersion{phones}; return nil }); err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.Deps{Config: cfg, IsOwnerToken: storedOwner(cfg)})
	entry := func(id, name string) string {
		return fmt.Sprintf(`{"id":%q,"name":%q,"profile":%q}`, id, name, profile)
	}
	for body, want := range map[string]int{
		`{"versions":[]}`: 400,
		`{"versions":[` + entry("v_1", "TV") + `]}`:                             400,
		`{"versions":[` + entry("v_1", "Phones") + `,` + entry("", "TV") + `]}`: 400,
		`{"enabled":true}`: 200,
		`{"versions":[{"id":"household","sources":{"from":"debrid"}},` + entry("v_1", "Phones") + `]}`: 200,
	} {
		rec := putJSON(t, h, "PUT", "/ether/api/config/keep", body, ownerToken, want)
		if want == 400 && !strings.Contains(rec.Body.String(), "keep.versions") {
			t.Errorf("%s: %s", body, rec.Body)
		}
	}
	if got := cfg.Read().Keep.Further(); len(got) != 1 || got[0].Name != "Phones" {
		t.Errorf("the settings have %+v", got)
	}
}

// How many releases are tried for a title is saved by itself, and stays when the switch or a
// version is.
func TestKeepTriesSetting(t *testing.T) {
	cfg := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	h := admin.NewHandler(admin.Deps{Config: cfg, IsOwnerToken: storedOwner(cfg)})
	for _, tc := range []struct {
		body       string
		want, then int
	}{
		{`{"tries":25}`, 200, 25},
		{`{"enabled":true}`, 200, 25},
		{`{"versions":[{"id":"household","sources":{"from":"debrid"}}]}`, 200, 25},
		{`{"tries":51}`, 400, 25},
		{`{"tries":-1}`, 400, 25},
		{`{"tries":0}`, 200, 0},
	} {
		rec := putJSON(t, h, "PUT", "/ether/api/config/keep", tc.body, ownerToken, tc.want)
		if got := cfg.Read().Keep; got.Tries != tc.then || tc.want == 400 && !strings.Contains(rec.Body.String(), "keep.tries") {
			t.Errorf("%s: %+v, %s", tc.body, got, rec.Body)
		}
	}
	if got := cfg.Read().Keep; !got.Enabled || len(got.Versions) != 1 {
		t.Errorf("the others are gone: %+v", got)
	}
}

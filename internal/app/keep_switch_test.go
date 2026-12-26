package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// Feeds that the household begins to watch have Keep's leader look at once, for until
// then nothing may have been due. When it stops nobody is told.
func TestWatchingFeedsWakesKeep(t *testing.T) {
	a := setupTestApp(t, true)
	av, err := availability.New(availability.Deps{DB: a.db, Config: a.cfg.Read, Feeds: &pageFeed{}, Catalog: a.catalog, Validator: a.resolver, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(av.Close)
	woken := 0
	set := func(on bool, wakes int) {
		t.Helper()
		if err := a.cfg.Update(func(c *config.Config) error { c.Availability.Monitor = on; return nil }); err != nil {
			t.Fatal(err)
		}
		if a.availability.WatchesFeeds() != on || woken != wakes {
			t.Errorf("watched %t: woken %d times, want %d", on, woken, wakes)
		}
	}
	a.availability = av
	set(false, 0)
	defer a.keepRunner.Store.OnChange(func(context.Context) { woken++ })()
	set(true, 1)
	set(true, 1)
	set(false, 1)
	set(true, 2)
}

// asOwner sends what the owner's console sends, and wants a status.
func asOwner(t *testing.T, a *App) func(method, path, body string, status int) map[string]any {
	t.Helper()
	if err := a.users.SetOwner(t.Context(), plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	return func(method, path, body string, status int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, "/ether/api"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ether-Admin-Token", "test-owner")
		req.Header.Set("X-Ether-Request", "1")
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		out := map[string]any{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != status {
			t.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, status)
		}
		return out
	}
}

// Keep is off until the owner switches it on in the settings, for the API and
// the leader alike and without a restart. A settings document of an older
// console, which does not know the switch, leaves it as it is.
func TestKeepSwitch(t *testing.T) {
	a := setupTestApp(t, true)
	request := asOwner(t, a)
	woken := 0
	defer a.keepRunner.Store.OnChange(func(context.Context) { woken++ })()
	expect := func(when string, on bool, wakes int) {
		t.Helper()
		if a.keepRunner.Enabled() != on || a.keptService().On() != on || request(http.MethodGet, "/kept", "", 200)["enabled"] != on {
			t.Fatalf("%s: the leader %t, the API %t, want %t", when, a.keepRunner.Enabled(), a.keptService().On(), on)
		}
		if missing := request(http.MethodGet, "/kept-lists", "", 200)["missing"].([]any); slices.Contains(missing, any("keep")) == on {
			t.Fatalf("%s: missing for lists: %v", when, missing)
		}
		if woken != wakes {
			t.Fatalf("%s: the leader was woken %d times, want %d", when, woken, wakes)
		}
	}
	expect("new server", false, 0)
	const film = "/kept/424242"
	refused, _ := request(http.MethodPut, film, "", http.StatusConflict)["error"].(map[string]any)
	if refused["code"] != "keep_off" {
		t.Fatal(refused)
	}

	request(http.MethodPut, "/config/keep", `{"enabled":true}`, 200)
	expect("switched on", true, 1)
	request(http.MethodPut, "/config/keep", `{"enabled":true}`, 200)
	expect("saved again", true, 1)
	doc := request(http.MethodGet, "/config", "", 200)["config"].(map[string]any)
	if doc["keep"] == nil {
		t.Fatal("the settings do not show the switch")
	}
	delete(doc, "keep")
	older, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "/config", string(older), 200)
	expect("saved by an older console", true, 1)

	// Held items stay protected when Keep is switched off.
	if _, err := a.keepRunner.Store.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(5)}, keep.Reason{Reason: "owner", Source: "1"}); err != nil {
		t.Fatal(err)
	}
	woken = 0
	request(http.MethodPut, "/config/keep", `{"enabled":false}`, 200)
	expect("switched off", false, 1)
	if keeps := request(http.MethodGet, "/kept", "", 200)["keeps"].([]any); len(keeps) != 1 {
		t.Fatalf("%d titles are listed, want 1", len(keeps))
	}
	if !a.debrid.KeepProtectionInstalled() {
		t.Fatal("no protection while off")
	}
}

// serversOf is a cluster with these servers.
type serversOf struct {
	cluster.Cluster
	nodes []cluster.Node
}

func (s *serversOf) Nodes(context.Context) ([]cluster.Node, error) { return s.nodes, nil }

// What the household says of its versions counts for the next title, and the leader hears of
// another profile. None is added while an older server is there, but the rest of the settings
// can be saved.
func TestKeepVersionsInTheSettings(t *testing.T) {
	a := setupTestApp(t, true)
	request := asOwner(t, a)
	servers := &serversOf{Cluster: a.cluster, nodes: []cluster.Node{{ID: "old", Live: true, Migrations: map[string]int{"keep": keep.VersionStep - 1}}}}
	a.cluster = servers
	woken := 0
	defer a.keepRunner.Store.OnChange(func(context.Context) { woken++ })()
	profiles := a.cfg.Read().Quality.Profiles
	one, other := profiles[0].Name, profiles[1].Name
	versions := func(profile, id string) string {
		return fmt.Sprintf(`{"versions":[{"id":"household","sources":{"from":"debrid"}},{"id":%q,"name":"Phones","profile":%q,"for":"movie"}]}`, id, profile)
	}
	if e := fmt.Sprint(request(http.MethodPut, "/config/keep", versions(one, ""), 400)["error"]); !strings.Contains(e, "keep.versions[1]") || woken != 0 {
		t.Errorf("with an older server: %s", e)
	}
	servers.nodes[0].Migrations["keep"] = keep.VersionStep
	request(http.MethodPut, "/config/keep", versions(one, ""), 200)
	got := a.newInVersions(core.MovieKey(1))
	if len(got) != 1 || got[0].Profile != one || !strings.HasPrefix(got[0].ID, "v_") || len(a.newInVersions(core.ShowKey(1)))+len(a.newInVersions(core.EpisodeKey(1, 1, 1))) != 0 {
		t.Fatalf("a film is kept in %+v as well", got)
	}
	if v, ok := a.versionToGive(got[0].ID); !ok || v != got[0] {
		t.Errorf("a list can name %+v, %v", v, ok)
	}
	for id, step := range map[string]int{config.KeepVersionHousehold: keep.ListVersionsStep, "v_none": keep.ListVersionsStep - 1} {
		if v, ok := a.versionToGive(id); ok {
			t.Errorf("a list can name %+v as %s", v, id)
		}
		servers.nodes[0].Migrations["keep"] = step
		if known, err := a.keptListVersionsKnown(t.Context()); err != nil || known != (step == keep.ListVersionsStep) {
			t.Errorf("a list can name versions beside a server at step %d: %v, %v", step, known, err)
		}
	}
	servers.nodes[0].Migrations["keep"] = keep.VersionStep
	request(http.MethodPut, "/config/keep", strings.Replace(versions(one, got[0].ID), `"movie"`, `"none"`, 1), 200)
	if v, ok := a.versionToGive(got[0].ID); ok {
		t.Errorf("a list can name %+v, which no new title gets", v)
	}
	request(http.MethodPut, "/config/keep", versions(one, got[0].ID), 200)
	if s := a.cfg.Read().Keep.SourcesFor(""); s == nil || s.From != core.SourcesDebrid {
		t.Errorf("the first version has %+v", s)
	}
	// Beside a server that does not know a version's own sources, none are saved, and what is
	// there already stays.
	sources := func(of string) string {
		return strings.Replace(versions(one, got[0].ID), `"for":"movie"`, `"for":"movie","sources":`+of, 1)
	}
	servers.nodes[0].Migrations["keep"] = keep.VersionSourcesStep - 1
	if e := fmt.Sprint(request(http.MethodPut, "/config/keep", sources(`{"from":"usenet"}`), 400)["error"]); !strings.Contains(e, "keep.versions[1].sources") {
		t.Errorf("sources of its own with an older server: %s", e)
	}
	servers.nodes[0].Migrations["keep"] = keep.VersionSourcesStep
	request(http.MethodPut, "/config/keep", sources(`{"indexers":["one","two"]}`), 200)
	servers.nodes[0].Migrations["keep"] = keep.VersionSourcesStep - 1
	request(http.MethodPut, "/config/keep", sources(`{"indexers":["two","one"]}`), 200) // the same choice
	request(http.MethodPut, "/config/keep", sources(`{"indexers":["two"]}`), 400)
	servers.nodes[0].Migrations["keep"] = keep.VersionSourcesStep
	for _, of := range []string{`{"from":"usenet"}`, `{}`} {
		request(http.MethodPut, "/config/keep", sources(of), 200)
		if s := a.cfg.Read().Keep.Further()[0].Sources; s == nil || (s.From == core.SourcesUsenet) != (of != `{}`) {
			t.Errorf("saved %s, and it has %+v", of, s)
		}
	}
	servers.nodes[0].Migrations["keep"] = keep.VersionSourcesStep - 1
	request(http.MethodPut, "/config/keep", sources(`{}`), 200)
	request(http.MethodPut, "/config/keep", sources(`{"from":"debrid"}`), 400)
	request(http.MethodPut, "/config/keep", versions(one, got[0].ID), 200)
	if s := a.cfg.Read().Keep.Further()[0].Sources; s != nil {
		t.Errorf("as at home again it has %+v", s)
	}
	was := woken
	servers.nodes[0].Migrations["keep"] = keep.VersionStep - 1
	request(http.MethodPut, "/config/keep", `{"enabled":true}`, 200)
	request(http.MethodPut, "/config/keep", versions(other, got[0].ID), 200)
	if now := a.keepRunner.Versions(); len(now) != 1 || now[0] != (keep.Version{ID: got[0].ID, Profile: other}) || woken != was+3 { // Keep is on, titles follow another profile, and searches go by it
		t.Errorf("with another profile %+v, %d wakes", now, woken-was)
	}
	// A profile takes the version along when it gets another name.
	renamed := slices.Clone(profiles)
	renamed[1].Name = "Another name"
	raw, err := json.Marshal(map[string]any{"profiles": renamed, "formerProfiles": []config.FormerProfile{{From: other, To: "Another name"}}})
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "/config/quality", string(raw), 200)
	if now := a.keepRunner.Versions(); now[0].Profile != "Another name" {
		t.Errorf("after a rename %+v", now)
	}
}

// A version that titles are kept in leaves the settings only once it was taken from them,
// whoever saves what: a page that was opened before the version was there, one that leaves its
// id out, or the whole document. What the server did not give an id for is no version of it.
func TestVersionInUseStaysInTheSettings(t *testing.T) {
	a := setupTestApp(t, true)
	request := asOwner(t, a)
	one := a.cfg.Read().Quality.Profiles[0].Name
	phones := func(id string) string { return fmt.Sprintf(`{"id":%q,"name":"Phones","profile":%q}`, id, one) }
	save := func(versions string, status int) map[string]any {
		t.Helper()
		return request(http.MethodPut, "/config/keep", `{"versions":[`+versions+`]}`, status)
	}
	if e := fmt.Sprint(save(phones("v_mine"), 400)["error"]); !strings.Contains(e, "keep.versions[0].id") {
		t.Errorf("an id from somewhere: %s", e)
	}
	save(phones(""), 200)
	id := a.cfg.Read().Keep.Further()[0].ID
	save("", 200) // nothing is kept in it
	if e := fmt.Sprint(save(phones(id), 400)["error"]); !strings.Contains(e, "keep.versions[0].id") {
		t.Errorf("the id of one that is gone: %s", e)
	}
	save(phones(""), 200)
	id = a.cfg.Read().Keep.Further()[0].ID
	// An import that only was read is in nobody's way, one that runs is.
	work := func(step int) {
		if _, err := a.db.ExecContext(t.Context(), `DELETE FROM keep_imports`); err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,title_key,by_id,step,detail,created_at,version) VALUES('one',1,?,42,?,'{}',0,?)`, core.MovieKey(6), step, id); err != nil {
			t.Fatal(err)
		}
	}
	work(keep.ImportConfirmed)
	if e := save("", 409)["error"].(map[string]any); e["code"] != "version_in_use" || !strings.Contains(fmt.Sprint(e["message"]), `"Phones" (an import that is running)`) || !strings.Contains(fmt.Sprint(e["message"]), "stop it at its connection") || !strings.Contains(fmt.Sprint(e["versions"]), "importing:1") {
		t.Errorf("an import that is running: %v", e)
	}
	work(keep.ImportReady)
	save("", 200)
	save(phones(""), 200)
	id = a.cfg.Read().Keep.Further()[0].ID
	if _, err := a.keepRunner.Store.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(5), Profile: one, Versions: []keep.Version{{ID: keep.AutoSlot, Profile: one}, {ID: id, Profile: one}}}, keep.Reason{Reason: "owner", Source: "42"}); err != nil {
		t.Fatal(err)
	}
	for name, versions := range map[string]string{"an old page": `{"id":"household","sources":{"from":"debrid"}}`, "none": "", "without its id": phones("")} {
		e := save(versions, 409)["error"].(map[string]any)
		if e["code"] != "version_in_use" || !strings.Contains(fmt.Sprint(e["message"]), `"Phones" (1 film or episode)`) || fmt.Sprint(e["versions"]) != fmt.Sprintf("[map[chosen:0 episodes:0 films:1 id:%s name:Phones shows:0]]", id) {
			t.Errorf("%s: %v", name, e)
		}
	}
	doc := a.cfg.Clone()
	doc.Keep.Versions = nil
	whole, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if e := fmt.Sprint(request(http.MethodPut, "/config", string(whole), 409)["error"]); !strings.Contains(e, "version_in_use") {
		t.Errorf("the whole document: %s", e)
	}
	if got := a.cfg.Read().Keep.Further(); len(got) != 1 || got[0].ID != id {
		t.Errorf("the settings have %+v", got)
	}
	if got := request(http.MethodGet, "/kept/profiles", "", 200); fmt.Sprint(got["versions"]) != "["+id+"]" {
		t.Errorf("in use: %v", got["versions"])
	}
	// The profile that only this version names cannot go without a word either.
	other := a.cfg.Read().Quality.Profiles[1].Name
	save(fmt.Sprintf(`{"id":%q,"name":"Phones","profile":%q,"for":"none"}`, id, other), 200)
	profiles := slices.Delete(slices.Clone(a.cfg.Read().Quality.Profiles), 1, 2)
	raw, err := json.Marshal(map[string]any{"profiles": profiles})
	if err != nil {
		t.Fatal(err)
	}
	if e := fmt.Sprint(request(http.MethodPut, "/config/quality", string(raw), 400)["error"]); !strings.Contains(e, "keep.versions[0].profile") {
		t.Errorf("a profile that a version names is removed: %s", e)
	}
	request(http.MethodPost, "/kept/versions/"+id+"/apply", `{"do":"remove"}`, 200)
	save("", 200)
	if got := request(http.MethodGet, "/kept/profiles", "", 200); got["versions"] != nil {
		t.Errorf("in use afterwards: %v", got["versions"])
	}
}

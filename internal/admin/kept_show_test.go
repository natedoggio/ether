package admin_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// send is call with a body.
func (f *keptFixture) send(token, method, path, body string, want int) map[string]any {
	f.t.Helper()
	r := req(method, "/ether/api/kept"+path, body)
	r.Header.Set("Authorization", "Bearer "+token)
	res := serve(f.h, r)
	if res.Code != want {
		f.t.Fatalf("%s %s %s: %d %s", method, path, body, res.Code, res.Body)
	}
	out := map[string]any{}
	decode(f.t, res, &out)
	return out
}

// seen has the leader look at the show, as it does after each change.
func (f *keptFixture) seen(show any) {
	f.t.Helper()
	for done, err := false, error(nil); !done; {
		if _, done, err = f.st.ReconcileShow(f.t.Context(), int64(show.(float64)), f.svc.Episodes, 9); err != nil && !errors.Is(err, keep.ErrStale) { // it is due again then
			f.t.Fatal(err)
		}
	}
}

// held gives a kept episode a copy.
func (f *keptFixture) held(key core.RatingKey) {
	f.t.Helper()
	ctx := f.t.Context()
	must := func(err error) {
		f.t.Helper()
		if err != nil {
			f.t.Fatal(err)
		}
	}
	k, err := f.st.Find(ctx, key, keep.ScopeTitle, keep.AutoSlot)
	must(err)
	hold, err := f.st.PutHold(ctx, keep.Hold{ReleaseID: "rel-" + key.String(), Protocol: "torrent", ContentKey: fmt.Sprintf("%040x", int64(key))})
	must(err)
	bs, err := f.st.Bindings(ctx, k.ID)
	must(err)
	b := bs[0]
	b.KeepRevision, b.HoldID, b.BoundBy, b.FilePath = k.Revision, hold.ID, keep.BoundByMatch, "f.mkv"
	must(f.st.Bind(ctx, b))
	must(f.st.PutRoute(ctx, keep.Route{HoldID: hold.ID, ProviderID: "deb-1", AccountFP: "acct-fp-1", ItemID: "item-" + key.String(), Origin: keep.OriginMatched, Status: keep.RoutePresent, SeenAt: hold.CreatedAt, Selection: keep.Selection{All: true}}))
}

// A show is kept, read, changed and stopped at the routes of a film. A change that
// would let go of copies is refused with their number and a name for them, and done
// when it comes with that name.
func TestKeptShowRoutes(t *testing.T) {
	f := newKeptFixture(t)
	f.previewed()
	show := "/" + core.ShowKey(9).String()
	got := f.call("owner", "PUT", show, 200)
	id := got["keepId"]
	if policy := got["policy"].(map[string]any); policy["seasons"] != "all" || policy["future"] != true || policy["since"] == nil || got["wish"].(map[string]any)["seasons"] != "all" || got["profile"] != "HD" {
		t.Fatalf("kept %v", got)
	}
	f.seen(id)
	f.held(core.EpisodeKey(9, 1, 1))
	body := f.call("owner", "GET", show+"?details=1", 200)
	k := body["keeps"].([]any)[0].(map[string]any)
	of := k["show"].(map[string]any)
	if k["kind"] != "show" || k["mine"] != true || k["revision"] == nil || len(k["titles"].([]any)) != 0 || body["batches"] == nil || body["history"] == nil {
		t.Errorf("read %v", body)
	}
	// The other episode somebody keeps by itself; it counts for the show as well.
	if of["held"] != 1.0 || of["wanted"] != 2.0 || of["status"] != "looking" && of["status"] != "waiting" || of["complete"] != false || len(of["seasons"].([]any)) != 3 || len(of["by"].([]any)) != 1 {
		t.Errorf("the show %v", of)
	}
	if plain := f.call(f.read, "GET", show, 200)["keeps"].([]any)[0].(map[string]any); plain["show"].(map[string]any)["by"] != nil || plain["mine"] != false {
		t.Errorf("a viewer reads %v", plain)
	}
	// The list has it, and its preview says what less of it would let go.
	f.indexed()
	if list := f.call("owner", "GET", "?sort=title", 200); !strings.Contains(fmt.Sprint(list["keeps"]), "show:map[") {
		t.Errorf("list %v", list["keeps"])
	}
	preview := f.call("owner", "GET", show+"/preview?seasons=2&future=0", 200)
	if preview["letsGo"] != 1.0 || preview["set"] == nil || preview["keepId"] != id || preview["episodes"].([]any)[1].(map[string]any)["goes"] != true {
		t.Errorf("preview %v", preview)
	}
	if left := f.call("owner", "GET", show+"/preview?without=me", 200); left["letsGo"] != 1.0 || left["policy"].(map[string]any)["seasons"] == "all" {
		t.Errorf("without me %v", left)
	}
	press := func(more string) string {
		return fmt.Sprintf(`{"seasons":[2],"future":false,"keepId":%v,"revision":%v%s}`, id, preview["revision"], more)
	}
	refused := f.send("owner", "PUT", show, press(""), http.StatusConflict)["error"].(map[string]any)
	if refused["code"] != "lets_go" || refused["letsGo"] != 1.0 || refused["set"] != preview["set"] {
		t.Fatalf("refused %v", refused)
	}
	if code := keptCode(f.send("owner", "PUT", show, press(`,"set":"another"`), http.StatusConflict)); code != "lets_go" {
		t.Fatal(code)
	}
	got = f.send("owner", "PUT", show, press(fmt.Sprintf(`,"set":%q`, refused["set"])), 200)
	if seasons := got["wish"].(map[string]any)["seasons"].([]any); len(seasons) != 1 || seasons[0] != 2.0 {
		t.Fatalf("changed %v", got)
	}
	if code := keptCode(f.send("owner", "PUT", show, press(""), http.StatusConflict)); code != "changed" {
		t.Fatalf("an old revision: %s", code)
	}
	if code := keptCode(f.send(f.manage, "PUT", show, `{"seasons":[1]}`, http.StatusConflict)); code != "changed" {
		t.Fatalf("as if nobody kept it: %s", code)
	}
	// One episode by itself.
	episode := show + "/episodes/" + core.EpisodeKey(9, 1, 1).String()
	if on := f.send("owner", "PUT", episode, `{"kept":true}`, 200); on["kept"] != true {
		t.Fatal(on)
	}
	f.seen(id)
	if off := f.send(f.manage, "PUT", episode, `{"kept":false}`, 200); off["kept"] != false || off["stillKept"] != false {
		t.Fatal(off)
	}
	f.send("owner", "PUT", show+"/episodes/"+core.EpisodeKey(9, 7, 7).String(), `{"kept":true}`, 404)
	f.call(f.manage, "DELETE", show, 404)
	if gone := f.call("owner", "DELETE", show, 200); gone["removed"] != true || gone["stillKept"] != false {
		t.Fatal(gone)
	}
	f.call("owner", "GET", show, 404)
}

// An episode that the preview lists can be switched as soon as the show is kept.
func TestKeptShowSwitchAtOnce(t *testing.T) {
	f := newKeptFixture(t)
	f.previewed()
	show := "/" + core.ShowKey(9).String()
	f.call("owner", "PUT", show, 200)
	listed := f.call("owner", "GET", show+"/preview", 200)["episodes"].([]any)
	if len(listed) == 0 {
		t.Fatal("nothing listed")
	}
	for _, e := range listed {
		e := e.(map[string]any)
		id, _ := e["id"].(string)
		f.send(f.manage, "PUT", fmt.Sprintf("%s/episodes/%v", show, e["key"]), fmt.Sprintf(`{"kept":false,"id":%q}`, id), 200)
	}
	for _, e := range f.call("owner", "GET", show+"/preview", 200)["episodes"].([]any) {
		if e := e.(map[string]any); e["state"] != "left-out" || e["why"] != "choice" {
			t.Errorf("%v", e)
		}
	}
}

func TestKeptShowRefusals(t *testing.T) {
	f := newKeptFixture(t)
	f.previewed()
	show := "/" + core.ShowKey(9).String()
	episode := show + "/episodes/" + core.EpisodeKey(9, 1, 1).String()
	f.svc.KnownProfile = func(name string) bool { return name == "HD" }
	for _, body := range []string{`{`, `[]`, `{"season":1}`, `{"seasons":[]}`, `{"seasons":[0]}`, `{"seasons":[10000]}`, `{"seasons":"some"}`, `{"seasons":1}`, `{"seasons":["1"]}`,
		`{"seasons":"none","future":false}`, `{"since":"yesterday"}`, `{"profile":""}`, `{"profile":"SD"}`, `{"keepId":1}`, `{"revision":1}`, `{"keepId":0,"revision":1}`,
		`{"set":"` + strings.Repeat("a", 65) + `"}`, `{"seasons":[1` + strings.Repeat(",2", 200) + `]}`} {
		if code := keptCode(f.send("owner", "PUT", show, body, 400)); code != "invalid_request" {
			t.Errorf("%s: %s", body, code)
		}
	}
	for _, body := range []string{`{}`, `{"kept":1}`, `{"kept":false,"id":"` + strings.Repeat("a", 65) + `"}`} {
		f.send("owner", "PUT", episode, body, 400)
	}
	f.send("owner", "PUT", show+"/episodes/"+core.SeasonKey(9, 1).String(), `{"kept":true}`, 400)
	if got := f.send("owner", "PUT", "/not-a-key/episodes/"+core.EpisodeKey(9, 1, 1).String(), `{"kept":true}`, 400); !strings.Contains(fmt.Sprint(got), "invalid_request") {
		t.Errorf("no key: %v", got)
	}
	f.send("owner", "PUT", "/"+f.film.String()+"/episodes/"+core.EpisodeKey(9, 1, 1).String(), `{"kept":true}`, 400)
	f.call("owner", "PUT", show+"?x=1", 400)
	f.send("owner", "DELETE", show, `{"x":1}`, 400)
	for _, path := range []string{"seasons=1&without=me", "without=you"} {
		f.call("owner", "GET", show+"/preview?"+path, 400)
	}
	f.call("owner", "PUT", "/"+core.ShowKey(10).String(), 404) // nobody knows it
	f.send("owner", "PUT", episode, `{"kept":true}`, 404)      // nobody keeps the show
	f.call("owner", "GET", show, 404)
	for _, tc := range [][2]string{{"PUT", show}, {"DELETE", show}} {
		f.call("", tc[0], tc[1], 401)
		f.call(f.viewer, tc[0], tc[1], 401)
		f.call(f.read, tc[0], tc[1], 403)
	}
	f.send(f.read, "PUT", episode, `{"kept":true}`, 403)
	f.call(f.manage, "PUT", show, 200)
	f.off = true
	for _, path := range []string{show, episode} {
		if code := keptCode(f.send("owner", "PUT", path, `{"kept":true}`, 409)); code != "keep_off" {
			t.Errorf("%s: %s", path, code)
		}
	}
	f.call("owner", "GET", show, 200)
	f.call(f.manage, "DELETE", show, 200)
	spec := f.callAt("owner", "GET", "/ether/api/openapi.json", 200)
	if ops, _ := spec["paths"].(map[string]any)["/ether/api/kept/{key}/episodes/{episode}"].(map[string]any); ops["put"] == nil {
		t.Error("the reference misses an episode's switch")
	}
}

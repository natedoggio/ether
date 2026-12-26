package admin_test

import (
	"cmp"
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Many titles are named by their keys or by a filter of the list, previewed, searched
// for and stopped, by who may do that.
func TestKeptSearches(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.StoredTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) { return &core.Title{Key: key}, nil }
	f.svc.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
		return core.KeepTarget{State: core.KeepTargetReached}, nil
	}
	f.svc.ListShares = func(context.Context, ...core.KeepAsker) ([]keep.SourceShare, error) {
		return []keep.SourceShare{{ID: "one", Name: "One", Day: 1}, {ID: "two", Name: "Two"}}, nil
	}
	f.indexed()
	all := fmt.Sprintf(`{"titles":[%q,%q,%q,%q]}`, f.film, f.waiting, f.episode, core.MovieKey(4242))
	const path, preview = "/searches", "/searches/preview"
	for _, tc := range []struct {
		token, method, path, body, code string
		want                            int
	}{
		{f.read, "POST", path, all, "admins_forbidden", 403},
		{f.read, "POST", preview, all, "admins_forbidden", 403},
		{f.read, "DELETE", path, "", "admins_forbidden", 403},
		{"owner", "POST", path, `{}`, "invalid_request", 400},
		{"owner", "POST", path, `{"titles":[]}`, "invalid_request", 400},
		{"owner", "POST", path, `{"titles":["x"]}`, "invalid_request", 400},
		{"owner", "POST", path, `{"titles":["1"],"filter":{}}`, "invalid_request", 400},
		{"owner", "POST", path, `{"filter":{"status":"odd"}}`, "invalid_request", 400},
		{"owner", "POST", path, `{"filter":{"q":"nothing has this"}}`, "nothing_to_search", 409},
		{"owner", "DELETE", path, "", "not_found", 404},
		{"owner", "GET", path + "?page=1", "", "invalid_request", 400},
		{"owner", "GET", path + "?source=one", "", "invalid_request", 400},
		{"owner", "DELETE", path + "?source=", "", "invalid_request", 400},
		{"owner", "DELETE", path + "?source=one&page=1", "", "invalid_request", 400},
		{"owner", "DELETE", path + "?source=one", "", "not_found", 404},
		{"owner", "POST", path, `{"source":"gone"}`, "source_gone", 404},
		{"owner", "POST", preview, `{"source":"gone"}`, "source_gone", 404},
		{"owner", "POST", path, `{"source":"one","filter":{}}`, "invalid_request", 400},
		{"owner", "POST", path, `{"indexer":{"protocol":"torrent"}}`, "invalid_request", 400},
		{"owner", "POST", preview, `{"indexer":{"protocol":"torrent"},"source":"one"}`, "invalid_request", 400},
		{f.read, "POST", path, `{"source":"one"}`, "admins_forbidden", 403},
		{f.read, "DELETE", path + "?source=one", "", "admins_forbidden", 403},
	} {
		if got := f.callBody(tc.token, tc.method, tc.path, tc.body, tc.want); keptCode(got) != tc.code {
			t.Errorf("%s %s %s: %v", tc.method, tc.path, tc.body, got)
		}
	}
	if got := f.callBody(f.read, "GET", path, "", 200); len(got["searches"].([]any)) != 0 {
		t.Errorf("before: %v", got)
	}
	got := f.callBody(f.manage, "POST", preview, all, 200)
	if want := map[string]any{"films": 2., "episodes": 1., "seasons": 0., "searches": 2., "listed": 0., "notKept": 1., "notAuto": 0., "unread": 0., "passed": map[string]any{"target": 1.},
		"sources": []any{map[string]any{"id": "one", "name": "One", "perDay": 1., "days": 2.}, map[string]any{"id": "two", "name": "Two", "perDay": 0.}}}; !reflect.DeepEqual(got, want) {
		t.Errorf("preview %v, want %v", got, want)
	}
	for _, status := range []string{"missing", "problem", "waiting", "ready"} {
		listed := f.call("owner", "GET", "?status="+status, 200)["total"]
		if got := f.callBody("owner", "POST", preview, fmt.Sprintf(`{"filter":{"status":%q}}`, status), 200); got["films"].(float64)+got["episodes"].(float64) != listed {
			t.Errorf("%s: the list has %v, the search %v", status, listed, got)
		}
	}
	if got := f.callBody(f.manage, "POST", path, all, 200); got["added"] != 3. || got["total"] != 3. || got["left"] != 3. {
		t.Errorf("begun: %v", got)
	}
	if got := f.callBody(f.manage, "POST", path, all, 200); got["added"] != 0. || got["total"] != 3. {
		t.Errorf("pressed twice: %v", got)
	}
	if got := f.callBody("owner", "POST", preview, all, 200); got["listed"] != 3. || got["searches"] != 0. {
		t.Errorf("preview of what is on the list: %v", got)
	}
	state := func(want string) map[string]any {
		t.Helper()
		l := f.callBody(f.read, "GET", path, "", 200)["searches"].([]any)
		if len(l) != 1 || l[0].(map[string]any)["state"] != want {
			t.Fatalf("%v, want %s", l, want)
		}
		return l[0].(map[string]any)
	}
	if l := state("running"); l["total"] != 3. || l["left"] != 3. || l["searched"] != 0. || l["at"] == nil || l["ended"] != nil {
		t.Errorf("under way: %v", l)
	}
	f.svc.AddsOn = func() bool { return false }
	state("adds_off")
	f.svc.WalksKnown = func(context.Context) (bool, error) { return false, nil }
	state("older_server")
	if got := f.callBody("owner", "POST", path, all, 409); keptCode(got) != "older_server" {
		t.Errorf("beside an older server: %v", got)
	}
	f.off = true
	state("off")
	if got := f.callBody("owner", "POST", path, all, 409); keptCode(got) != "keep_off" {
		t.Errorf("with Keep off: %v", got)
	}
	f.callBody("owner", "POST", preview, all, 200)
	f.callBody(f.manage, "DELETE", path, "", 200)
	if l := state("finished"); l["left"] != 0. || l["ended"] == nil {
		t.Errorf("stopped: %v", l)
	}
}

// What misses its copy is looked for at one indexer, which can be one that is not saved yet
// for a preview. That list is shown and stopped apart from the other.
func TestKeptSearchesAtOneIndexer(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.StoredTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) { return &core.Title{Key: key}, nil }
	may := func(core.KeepAsker) bool { return true }
	f.svc.Source = func(_ context.Context, id string) (keep.OneSource, error) {
		switch id {
		case "one":
		case "off":
			return keep.OneSource{ID: id, Torrents: true, MayAsk: may}, nil
		case "never":
			return keep.OneSource{ID: id, On: true, Torrents: true, Limited: true, MayAsk: may}, nil
		default:
			return keep.OneSource{}, keep.ErrSourceGone
		}
		return keep.OneSource{ID: id, Name: "One", On: true, Torrents: true, Limited: true, Day: 1, MayAsk: may}, nil
	}
	f.indexed()
	const path, preview = "/searches", "/searches/preview"
	got := f.callBody(f.manage, "POST", preview, `{"source":"one"}`, 200)
	films := got["films"].(float64)
	if want := []any{map[string]any{"id": "one", "name": "One", "perDay": 1., "days": got["searches"]}}; films == 0 || got["searches"] != films+got["episodes"].(float64)+got["seasons"].(float64) || !reflect.DeepEqual(got["sources"], want) {
		t.Errorf("preview %v", got)
	}
	unsaved := f.callBody(f.manage, "POST", preview, `{"indexer":{"protocol":"torrent","enabled":true,"dailyLimit":8}}`, 200)
	if want := []any{map[string]any{"id": "", "name": "", "perDay": 2., "days": 1.}}; unsaved["films"] != films || !reflect.DeepEqual(unsaved["sources"], want) {
		t.Errorf("preview of one that is not saved %v", unsaved)
	}
	if got := f.callBody(f.manage, "POST", path, `{"source":"one"}`, 200); got["added"] != got["total"] || got["added"].(float64) < films {
		t.Errorf("begun: %v", got)
	}
	for id, code := range map[string]string{"off": "source_off", "never": "source_day", "gone": "source_gone"} {
		status := map[string]int{"source_gone": 404}[code]
		if got := f.callBody(f.manage, "POST", path, fmt.Sprintf(`{"source":%q}`, id), cmp.Or(status, 409)); !strings.Contains(fmt.Sprint(got), code) {
			t.Errorf("a start at %s: %v", id, got)
		}
	}
	f.callBody("owner", "POST", path, fmt.Sprintf(`{"titles":[%q]}`, f.film), 200)
	state := func() map[string]any {
		out := map[string]any{}
		for _, l := range f.callBody(f.read, "GET", path, "", 200)["searches"].([]any) {
			out[l.(map[string]any)["source"].(string)] = l.(map[string]any)["state"]
		}
		return out
	}
	if got := state(); !reflect.DeepEqual(got, map[string]any{"": "running", "one": "running"}) {
		t.Errorf("both go on: %v", got)
	}
	f.callBody(f.manage, "DELETE", path+"?source=one", "", 200)
	if got := state(); !reflect.DeepEqual(got, map[string]any{"": "running", "one": "finished"}) {
		t.Errorf("one was stopped: %v", got)
	}
}

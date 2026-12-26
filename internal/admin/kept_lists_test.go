package admin_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// lists sends a request with a body to /api/kept-lists.
func (f *keptFixture) lists(token, method, path, body string, want int) map[string]any {
	f.t.Helper()
	return f.callBody(token, method, "-lists"+path, body, want)
}

func TestKeptListsAPI(t *testing.T) {
	f := newKeptFixture(t)
	has := []core.RatingKey{f.film, core.MovieKey(71), core.MovieKey(72)}
	missing := []keep.ListNeed{keep.ListNeedFeed}
	f.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	f.svc.ReadSource = func(_ context.Context, source string) (keep.ListReading, error) {
		if source != "collection:1" {
			return keep.ListReading{}, fmt.Errorf("%w: %w", keep.ErrListUnread, core.ErrNotFound)
		}
		return keep.ListReading{Titles: has}, nil
	}
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return missing, nil }

	const choice, seen = `{"source":"collection:1","first":2,"shows":{"seasons":"none","future":true}}`, `{"source":"collection:1","seen":3}`
	again := func(list map[string]any, more string) string {
		return fmt.Sprintf(`{"source":"collection:1","seen":3,"revision":%.0f%s}`, list["revision"], more)
	}
	if got := f.lists("owner", "POST", "/preview", choice, 200); got["versions"] != nil {
		t.Errorf("in one version alone: %v", got["versions"])
	}
	if err := f.cfg.Update(func(c *config.Config) error {
		c.Keep.Versions = []config.KeepVersion{{ID: "v_1", Name: "Phones", Profile: "SD", For: config.KeepForMovies}, {ID: "v_2", Name: "Shows", Profile: "SD", For: config.KeepForShows}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := f.lists("owner", "POST", "/preview", choice, 200)
	if fmt.Sprint(got["versions"]) != "[map[for:movie name:Phones]]" {
		t.Errorf("films are kept in %v as well", got["versions"])
	}
	films := got["films"].(map[string]any)
	if got["titles"] != 3.0 || got["counts"] != 2.0 || films["counts"] != 2.0 || films["kept"] != 1.0 || films["held"] != 1.0 {
		t.Fatalf("preview %v", got)
	}
	if got := f.lists("owner", "GET", "", "", 200); got["ready"] != false || len(got["missing"].([]any)) != 1 || len(got["lists"].([]any)) != 0 {
		t.Fatalf("before: %v", got)
	}
	if got := f.lists("owner", "PUT", "", seen, 409); keptCode(got) != "lists_not_ready" {
		t.Fatalf("without a feed: %v", got)
	}
	missing = nil
	f.svc.ViewerOf = func(string) int64 { return 7 }
	for _, c := range []struct{ method, path, body string }{{"POST", "/preview", choice}, {"PUT", "", seen}} {
		if got := f.lists(f.manage, c.method, c.path, c.body, 403); !strings.Contains(fmt.Sprint(got), "Viewers and Library permission") {
			t.Errorf("%s of another viewer's watchlist: %v", c.method, got)
		}
	}
	f.svc.ViewerOf = nil
	list := f.lists(f.manage, "PUT", "", seen, 200)["list"].(map[string]any)
	if list["on"] != true || list["source"] != "collection:1" || list["first"] != 0.0 || list["shows"].(map[string]any)["seasons"] != "all" || list["titles"].(map[string]any)["waiting"] != 3.0 {
		t.Fatalf("switched on: %v", list)
	}
	// Whoever has the page from before it was on, or from before the last change, is told.
	if got := f.lists("owner", "PUT", "", seen, 409); keptCode(got) != "changed" {
		t.Fatalf("without a revision: %v", got)
	}
	old := again(list, "")
	list = f.lists("owner", "PUT", "", again(list, `,"shows":{"seasons":"none","future":true}`), 200)["list"].(map[string]any)
	if got := f.lists("owner", "PUT", "", old, 409); keptCode(got) != "changed" {
		t.Fatalf("with an old revision: %v", got)
	}
	// What is said of a show can be sent back.
	shows, err := json.Marshal(list["shows"])
	if err != nil {
		t.Fatal(err)
	}
	if list = f.lists("owner", "PUT", "", again(list, `,"shows":`+string(shows)), 200)["list"].(map[string]any); list["shows"].(map[string]any)["seasons"] != "none" {
		t.Fatalf("the same choice again: %v", list)
	}
	id := fmt.Sprintf("/%.0f", list["id"])
	if got := f.lists(f.read, "GET", "", "", 200); got["ready"] != true || len(got["lists"].([]any)) != 1 {
		t.Fatalf("for a reader: %v", got)
	}

	for range 30 {
		has = append(has, core.MovieKey(int64(100+len(has))))
	}
	if got := f.lists("owner", "PUT", "", again(list, ""), 409); keptCode(got) != "list_changed" {
		t.Fatalf("a list that grew: %v", got)
	}
	if got := f.lists("owner", "POST", id+"/answer", `{"revision":99,"yes":true}`, 409); keptCode(got) != "changed" {
		t.Fatalf("an old question: %v", got)
	}
	// Two of them ask, and what is held of the third is not wanted any more.
	for _, q := range []string{
		`UPDATE keep_list_titles SET state='asking' WHERE title_key<>?`,
		`UPDATE keep_list_titles SET state='left' WHERE title_key=?`,
		`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT k.id,'left',CAST(l.id AS TEXT),0 FROM keep_titles k,keep_lists l WHERE k.title_key=?`,
	} {
		if _, err := f.db.ExecContext(t.Context(), q, int64(f.film)); err != nil {
			t.Fatal(err)
		}
	}
	are := func(want map[string]any) {
		t.Helper()
		if got := f.lists("owner", "GET", "", "", 200)["lists"].([]any)[0].(map[string]any)["titles"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("its titles: %v, want %v", got, want)
		}
	}
	are(map[string]any{"asking": 2.0, "left": 1.0})
	f.lists("owner", "POST", id+"/answer", fmt.Sprintf(`{"revision":%.0f,"yes":false}`, list["revision"]), 200)
	are(map[string]any{"stopped": 2.0, "left": 1.0})
	if got := f.lists("owner", "POST", id+"/let-go", `{"seen":0}`, 409); keptCode(got) != "list_changed" {
		t.Fatalf("let go of more than was seen: %v", got)
	}
	are(map[string]any{"stopped": 2.0, "left": 1.0})
	if got := f.lists("owner", "POST", id+"/let-go", `{"seen":1}`, 200); got["letGo"] != 1.0 {
		t.Fatalf("let go: %v", got)
	}
	if got := f.lists("owner", "POST", id+"/let-go", `{"seen":1}`, 200); got["letGo"] != 0.0 {
		t.Fatalf("let go again: %v", got)
	}
	f.lists("owner", "DELETE", id, "", 200)
	if got := f.lists("owner", "GET", "", "", 200)["lists"].([]any)[0].(map[string]any); got["on"] != false {
		t.Fatalf("switched off: %v", got)
	}

	for _, path := range []string{"/preview", ""} {
		method, body := "POST", `{"source":"collection:2"}`
		if path == "" {
			method, body = "PUT", `{"source":"collection:2","seen":0}`
		}
		if got := f.lists("owner", method, path, body, 409); keptCode(got) != "list_unread" {
			t.Errorf("%s of an unknown source: %v", method, got)
		}
	}
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/preview", ``}, {"POST", "/preview", `{}`}, {"POST", "/preview", seen}, {"POST", "/preview", `{"source":"collection:1","first":-1}`},
		{"POST", "/preview", `{"source":"collection:1","shows":{"seasons":[1]}}`}, {"POST", "/preview", `{"source":"collection:1","more":1}`},
		{"POST", "/preview", `{"source":"collection:1","revision":1}`}, {"PUT", "", choice}, {"PUT", "?a=1", seen}, {"DELETE", "/x", ""}, {"DELETE", id, `{}`}, {"POST", id + "/answer", `{"yes":true}`}, {"POST", id + "/answer", `{"revision":1}`},
		{"POST", id + "/let-go", ``}, {"POST", id + "/let-go", `{}`}, {"POST", id + "/let-go", `{"seen":-1}`}, {"POST", id + "/let-go", `{"seen":1,"more":1}`},
	} {
		if got := f.lists("owner", c.method, c.path, c.body, 400); keptCode(got) != "invalid_request" {
			t.Errorf("%s %s %s: %v", c.method, c.path, c.body, got)
		}
	}
	for _, path := range []string{"/99", "/99/let-go"} {
		method, body := http.MethodDelete, ""
		if strings.HasSuffix(path, "go") {
			method, body = http.MethodPost, `{"seen":1}`
		}
		if got := f.lists("owner", method, path, body, 404); keptCode(got) != "not_found" {
			t.Errorf("%s: %v", path, got)
		}
	}
	for _, c := range []struct{ method, path, body string }{{"PUT", "", seen}, {"POST", "/preview", choice}, {"DELETE", id, ""}, {"POST", id + "/answer", `{"revision":1,"yes":true}`}, {"POST", id + "/let-go", `{"seen":1}`}} {
		f.lists(f.read, c.method, c.path, c.body, 403)
	}
	f.lists(f.viewer, "GET", "", "", 401)
}

// Switched off, no list is switched on, changed or answered for. One can still be
// read, previewed, switched off and have its titles let go.
// A list says by the ids of the settings which versions it names, and that one is gone. A
// household with one version hears nothing of versions, and one that names some has no other
// ones in its preview.
func TestKeptListVersions(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	f.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	f.svc.ReadSource = func(context.Context, string) (keep.ListReading, error) {
		return keep.ListReading{Titles: []core.RatingKey{f.film}}, nil
	}
	older := false
	f.svc.ListVersionsKnown = func(context.Context) (bool, error) { return !older, nil }
	f.svc.VersionToGive = func(id string) (keep.Version, bool) {
		for _, v := range f.cfg.Read().Keep.Further() {
			if v.ID == id && v.For != config.KeepForNone {
				return keep.Version{ID: v.ID, Profile: v.Profile}, true
			}
		}
		return keep.Version{}, false
	}
	revision := 0.0
	put := func(more string, want int) map[string]any {
		t.Helper()
		got := f.lists("owner", "PUT", "", fmt.Sprintf(`{"source":"collection:1","seen":1,"revision":%.0f%s}`, revision, more), want)
		if want == 200 {
			got = got["list"].(map[string]any)
			revision = got["revision"].(float64)
		}
		return got
	}
	says := func(what, versions, named, gone string) {
		t.Helper()
		for _, q := range []string{"", "?source=collection:1"} {
			got := f.lists(f.read, "GET", q, "", 200)
			row := got["lists"].([]any)[0].(map[string]any)
			if fmt.Sprint(got["versions"]) != versions || fmt.Sprint(row["versions"]) != named || fmt.Sprint(row["versionsGone"]) != gone {
				t.Errorf("%s%s: %v, it names %v, gone %v", what, q, got["versions"], row["versions"], row["versionsGone"])
			}
		}
	}
	const none = "<nil>"
	put("", 200)
	says("with one version", none, none, none)

	phones, uhd := config.KeepVersion{ID: "v_1", Name: "Phones", Profile: "SD"}, config.KeepVersion{ID: "v_2", Name: "4K", Profile: "4K", For: config.KeepForMovies}
	f.further(config.KeepVersion{ID: config.KeepVersionHousehold, Name: "Living room"}, phones, uhd, config.KeepVersion{ID: "v_3", Name: "Old", Profile: "SD", For: config.KeepForNone})
	const all = "[map[id:household name:Living room] map[id:v_1 name:Phones] map[id:v_2 name:4K]]"
	says("it names none", all, none, none)
	for body, code := range map[string]string{`["auto"]`: "invalid_request", `["v_1","v_1"]`: "invalid_request", `["v_3"]`: "version_gone", `["household","v_9"]`: "version_gone"} {
		want := 400
		if code == "version_gone" {
			want = 409
		}
		if got := put(`,"versions":`+body, want); keptCode(got) != code {
			t.Errorf("%s: %v", body, got)
		}
		if got := f.lists("owner", "POST", "/preview", `{"source":"collection:1","versions":`+body+`}`, want); keptCode(got) != code {
			t.Errorf("a preview of %s: %v", body, got)
		}
	}
	older = true
	if got := put(`,"versions":["household"]`, 409); keptCode(got) != "older_server" {
		t.Errorf("beside an older server: %v", got)
	}
	older = false
	if got := put(`,"versions":["household","v_2"]`, 200); fmt.Sprint(got["versions"]) != "[household v_2]" {
		t.Errorf("named: %v", got)
	}
	says("it names two", all, "[household v_2]", none)
	for body, want := range map[string]string{``: "[map[for: name:Phones] map[for:movie name:4K]]", `,"versions":["household","v_2"]`: none} {
		if got := f.lists("owner", "POST", "/preview", `{"source":"collection:1"`+body+`}`, 200); fmt.Sprint(got["versions"]) != want {
			t.Errorf("a preview of %q: kept in %v as well", body, got["versions"])
		} else if without := map[bool]string{true: none, false: "1"}[body == ""]; fmt.Sprint(got["without"]) != without { // the film is kept in the first alone
			t.Errorf("a preview of %q: %v lack one, want %s", body, got["without"], without)
		}
	}
	uhd.For, uhd.Name = config.KeepForNone, "Big"
	f.further(phones, uhd)
	says("one gets no new titles", "[map[id:household name:] map[id:v_1 name:Phones]]", "[household v_2]", "[map[id:v_2 name:Big]]")
	preview := func(versions, want string) {
		t.Helper()
		if got := f.lists("owner", "POST", "/preview", `{"source":"collection:1","versions":`+versions+`}`, 200); fmt.Sprint(got["versions"]) != want {
			t.Errorf("a preview of %s: kept in %v as well", versions, got["versions"])
		}
	}
	preview(`["household","v_2"]`, none)
	put(`,"versions":["v_2"]`, 200)
	preview(`["v_2"]`, "[map[for: name:Phones]]")
	f.further()
	says("it left the settings", "[map[id:household name:]]", "[v_2]", "[map[id:v_2 name:Big]]")
	put("", 200)
	says("taken back", none, none, none)
	// It names the first one alone, and there is no other: that is shown while the list is on.
	put(`,"versions":["household"]`, 200)
	says("the only one", "[map[id:household name:]]", "[household]", none)
	f.lists("owner", "DELETE", "/1", "", 200)
	says("off", none, none, none)
	f.further(phones)
	says("off, with several", "[map[id:household name:] map[id:v_1 name:Phones]]", "[household]", none)
}

func TestKeptListsOff(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	f.svc.ReadSource = func(context.Context, string) (keep.ListReading, error) {
		return keep.ListReading{Titles: []core.RatingKey{f.film}}, nil
	}
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	const seen = `{"source":"collection:1","seen":1}`
	list := f.lists("owner", "PUT", "", seen, 200)["list"].(map[string]any)
	id := fmt.Sprintf("/%.0f", list["id"])
	f.off = true
	for _, c := range []struct{ method, path, body string }{{"PUT", "", seen}, {"POST", id + "/answer", `{"revision":1,"yes":true}`}, {"DELETE", id + "/stopped/" + f.film.String(), ""}} {
		if got := f.lists("owner", c.method, c.path, c.body, 409); keptCode(got) != "keep_off" {
			t.Errorf("%s %s: %v", c.method, c.path, got)
		}
	}
	f.lists(f.read, "GET", "", "", 200)
	f.lists("owner", "POST", "/preview", `{"source":"collection:1"}`, 200)
	f.lists("owner", "POST", id+"/let-go", `{"seen":0}`, 200)
	f.lists("owner", "DELETE", id, "", 200)
	if got := f.lists("owner", "GET", "", "", 200)["lists"].([]any)[0].(map[string]any); got["on"] != false {
		t.Errorf("still on: %v", got)
	}
}

// The caller's wish ends with those of lists and requests, another person's stays.
func TestKeptStop(t *testing.T) {
	f := newKeptFixture(t)
	path := "/" + f.film.String()
	f.callBody(f.read, "DELETE", path+"?for=all", "", 403)
	for _, q := range []string{"?for=", "?for=me", "?for=all&x=1", "?for=all&for=all"} {
		f.callBody("owner", "DELETE", path+q, "", 400)
	}
	f.callBody(f.manage, "DELETE", path+"?for=all", "", 404) // only the owner keeps it
	if got := f.callBody("owner", "DELETE", path+"?for=all", "", 200); got["removed"] != true || got["stillKept"] != false {
		t.Fatalf("%v", got)
	}
	f.callBody("owner", "DELETE", "/"+core.ShowKey(9).String()+"?for=all", "", 404)
	f.callBody("owner", "DELETE", "/"+core.SeasonKey(9, 1).String()+"?for=all", "", 400)
}

// What the page of a collection reads: the source, the titles by state, and that a list
// asks.
func TestKeptListsForAPage(t *testing.T) {
	f := newKeptFixture(t)
	f.names = map[core.RatingKey]*core.Title{core.MovieKey(103): nil}
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	f.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	f.svc.Person = func(_ context.Context, id int64) (string, error) { return "Person " + strconv.FormatInt(id, 10), nil }
	var why error
	has, mark := []core.RatingKey{f.film}, "1"
	f.svc.ReadSource = func(_ context.Context, source string) (keep.ListReading, error) {
		if source == "collection:01" {
			return keep.ListReading{}, keep.ErrListSource
		}
		return keep.ListReading{Name: "Westerns", Titles: has, Stamp: keep.ListStamp{"a": mark}}, why
	}
	now := func(want map[string]any) map[string]any {
		t.Helper()
		got := f.lists(f.read, "GET", "?source=collection:1", "", 200)
		if !reflect.DeepEqual(got["source"], want) {
			t.Errorf("the source: %v, want %v", got["source"], want)
		}
		return got
	}
	is := map[string]any{"source": "collection:1", "name": "Westerns", "titles": 1.0, "keepable": true}
	if got := now(is); got["ready"] != true || len(got["lists"].([]any)) != 0 {
		t.Errorf("never switched on: %v", got)
	}
	mark = ""
	is["neverRead"] = true
	now(is)
	mark = "1"
	list := f.lists("owner", "PUT", "", `{"source":"collection:1","seen":1}`, 200)["list"].(map[string]any)
	if by := list["by"].(map[string]any); list["name"] != "Westerns" || list["readAt"] == nil || list["newAt"] == nil || !strings.HasPrefix(by["name"].(string), "Person ") {
		t.Errorf("its row: %v", list)
	}
	asked := 0
	f.svc.Person = func(context.Context, int64) (string, error) { asked++; return "Somebody", nil }
	for _, token := range []string{f.read, f.manage, "owner"} {
		for _, q := range []string{"", "?source=collection:1"} {
			asked = 0
			row := f.lists(token, "GET", q, "", 200)["lists"].([]any)[0].(map[string]any)
			if _, told := row["by"]; told != (token == "owner") || (asked == 1) != told {
				t.Errorf("who switched it on, for %s: %v, %d names read", map[bool]string{true: "the owner", false: "another"}[token == "owner"], row["by"], asked)
			}
		}
	}
	again := func(token string) map[string]any {
		return f.lists(token, "PUT", "", fmt.Sprintf(`{"source":"collection:1","seen":1,"revision":%.0f}`, list["revision"]), 200)["list"].(map[string]any)
	}
	asked = 0
	if list = again(f.manage); list["by"] != nil || asked != 0 {
		t.Errorf("switched on again by another than the owner: %v, %d names read", list, asked)
	}
	if list = again("owner"); list["by"] == nil {
		t.Errorf("and by the owner: %v", list)
	}
	id := fmt.Sprintf("/%.0f", list["id"])
	for _, c := range []struct {
		err      error
		why, put string
	}{
		{&keep.UnreadError{Why: keep.ListNotBuilt, Err: errors.New("x")}, "not-built", "list_not_built"},
		{&keep.UnreadError{Why: keep.ListPrivate, Err: errors.New("x")}, "private", "list_unread"},
		{keep.ErrListGone, "gone", "list_unread"},
		{keep.ErrListUnread, "unread", "list_unread"},
	} {
		why = c.err
		if got := now(map[string]any{"source": "collection:1", "name": "Westerns", "keepable": false, "why": c.why}); len(got["lists"].([]any)) != 1 {
			t.Errorf("%s: %v", c.why, got["lists"])
		}
		if got := f.lists("owner", "POST", "/preview", `{"source":"collection:1"}`, 409); keptCode(got) != c.put {
			t.Errorf("%s: a preview says %v", c.why, got)
		}
	}
	why = nil
	for _, q := range []string{"?source=collection:01", "?source=collection:1&source=collection:1", "?source=collection:1&x=1", "?x=1"} {
		f.lists("owner", "GET", q, "", 400)
	}

	attention := func(want bool, n float64) {
		t.Helper()
		f.indexed()
		for _, q := range []string{"", "?page=1"} {
			got := f.callBody(f.read, "GET", q, "", 200)
			if got["attentionLists"] != n || q == "" && got["attention"] != want {
				t.Errorf("%q: attention %v, %v lists", q, got["attention"], got["attentionLists"])
			}
		}
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_bindings SET job_need=''`); err != nil {
		t.Fatal(err)
	}
	attention(false, 0)
	for n := range 5 {
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO keep_list_titles(list_id,title_key,place,state) SELECT id,?,0,'asking' FROM keep_lists`, int64(core.MovieKey(int64(101+n)))); err != nil {
			t.Fatal(err)
		}
	}
	attention(true, 1)
	var keys []string
	after := ""
	for range 4 {
		got := f.lists(f.read, "GET", id+"/titles?state=asking&limit=2"+after, "", 200)
		for _, row := range got["titles"].([]any) {
			row := row.(map[string]any)
			keys = append(keys, row["key"].(string))
			if named := row["title"] != nil && row["year"] == 2021.0; row["kind"] != "movie" || named == (row["key"] == core.MovieKey(103).String()) {
				t.Errorf("a title: %v", row)
			}
		}
		next, more := got["next"].(string)
		if !more {
			break
		}
		after = "&after=" + next
	}
	if want := []string{core.MovieKey(101).String(), core.MovieKey(102).String(), core.MovieKey(103).String(), core.MovieKey(104).String(), core.MovieKey(105).String()}; !slices.Equal(keys, want) {
		t.Errorf("walked %v", keys)
	}
	if got := f.lists(f.read, "GET", id+"/titles?state=left", "", 200); len(got["titles"].([]any)) != 0 || got["next"] != nil {
		t.Errorf("none: %v", got)
	}
	for _, q := range []string{"", "?state=leaving", "?state=asking&limit=0", "?state=asking&limit=101", "?state=asking&after=x", "?state=asking&state=left", "?state=asking&x=1"} {
		f.lists("owner", "GET", id+"/titles"+q, "", 400)
	}
	f.lists("owner", "GET", "/99/titles?state=asking", "", 404)

	stopped := id + "/stopped/" + core.MovieKey(101).String()
	f.lists("owner", "DELETE", stopped, "", 404)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_list_titles SET state='stopped' WHERE title_key=?`, int64(core.MovieKey(101))); err != nil {
		t.Fatal(err)
	}
	f.lists(f.read, "DELETE", stopped, "", 403)
	f.lists("owner", "DELETE", id+"/stopped/x", "", 400)
	if got := f.lists(f.manage, "DELETE", stopped, "", 200); got["allowed"] != true {
		t.Errorf("allowed again: %v", got)
	}
}

// Another viewer's watchlist as a list is for whoever sees it in the console already:
// GET /api/discovery/users/{id}/ needs Library view, the viewer's page Viewers view.
func TestKeptWatchlistIsForWhoSeesItInTheConsole(t *testing.T) {
	if route, page := admins.Permission("GET", "/api/discovery/"), admins.Permission("GET", "/api/viewers/{id}"); route != "library.view" || page != "viewers.view" {
		t.Fatalf("the console needs %q and %q", route, page)
	}
	f := newKeptFixture(t)
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	f.svc.ViewerOf = func(string) int64 { return 999 }
	f.svc.MayTarget = func(context.Context, int64, bool) bool { return true }
	f.svc.ReadSource = func(context.Context, string) (keep.ListReading, error) {
		return keep.ListReading{Titles: []core.RatingKey{f.film}, Stamp: keep.ListStamp{"a": "1"}}, nil
	}
	f.lists("owner", "PUT", "", `{"source":"watchlist:999","seen":1}`, 200)
	for n, c := range []struct {
		permissions string
		sees        bool
	}{
		{"sources.view", false}, {"sources.manage viewers.view", false}, {"sources.manage library.view", false},
		{"sources.view viewers.view library.view", true},
	} {
		token, status, lists := f.as(fmt.Sprint("somebody", n), c.permissions), 403, 0
		if c.sees {
			status, lists = 200, 1
		}
		if got := f.lists(token, "GET", "", "", 200)["lists"].([]any); len(got) != lists {
			t.Errorf("%s: %v", c.permissions, got)
		}
		f.lists(token, "GET", "?source=watchlist:999", "", status)
		if status == 403 {
			status = 404 // by its ID it is not there
		}
		f.lists(token, "GET", "/1/titles?state=waiting", "", status)
	}
}

// A watchlist as a list is for those who may see and change its viewer in the console:
// the owner's is for the owner alone, and an administrator's is changed by the owner.
func TestKeptWatchlistOfWhom(t *testing.T) {
	ctx, f := t.Context(), newKeptFixture(t)
	const all = "sources.manage viewers.manage library.view"
	token := f.as("asks", all)
	f.as("administrator", "sources.view")
	id := func(name string) (id int64) {
		t.Helper()
		if err := f.db.QueryRowContext(ctx, `SELECT id FROM auth_users WHERE username=?`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	const owner = 44
	roles := admins.NewStore(f.db)
	viewer := func(_ context.Context, id int64) (*core.User, error) {
		return &core.User{ID: id, IsOwner: id == owner}, nil
	}
	f.svc.MayTarget = func(ctx context.Context, id int64, change bool) bool {
		return admin.MayTarget(ctx, viewer, roles, id, change)
	}
	f.svc.ViewerOf = func(source string) int64 {
		id, _ := strconv.ParseInt(strings.TrimPrefix(source, "watchlist:"), 10, 64)
		return id
	}
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	f.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	f.svc.ReadSource = func(context.Context, string) (keep.ListReading, error) {
		return keep.ListReading{Titles: []core.RatingKey{f.film}, Stamp: keep.ListStamp{"a": "1"}, Settled: true}, nil
	}

	// Every route there is, with a body it takes; %[1]s is the source, %[2]s the list.
	routes := map[string]struct {
		path, body string
		change     bool
	}{
		"GET /api/kept-lists":                       {"?source=%[1]s", "", false},
		"PUT /api/kept-lists/asks":                  {"/asks", `{"source":"%[1]s","asks":false}`, true},
		"GET /api/kept-lists/{id}/titles":           {"/%[2]s/titles?state=waiting", "", false},
		"POST /api/kept-lists/preview":              {"/preview", `{"source":"%[1]s"}`, true},
		"PUT /api/kept-lists":                       {"", `{"source":"%[1]s","seen":1,"revision":99}`, true},
		"POST /api/kept-lists/{id}/answer":          {"/%[2]s/answer", `{"revision":99,"yes":true}`, true},
		"POST /api/kept-lists/{id}/let-go":          {"/%[2]s/let-go", `{"seen":0}`, true},
		"DELETE /api/kept-lists/{id}/stopped/{key}": {"/%[2]s/stopped/" + core.MovieKey(77).String(), "", true},
		"DELETE /api/kept-lists/{id}":               {"/%[2]s", "", true},
	}
	code, err := os.ReadFile("admin.go")
	if err != nil {
		t.Fatal(err)
	}
	mounted := regexp.MustCompile(`api\("([A-Z]+ /api/kept-lists[^"]*)"`).FindAllStringSubmatch(string(code), -1)
	for _, m := range mounted {
		if _, ok := routes[m[1]]; !ok {
			t.Errorf("%s is not looked at here", m[1])
		}
	}
	if len(mounted) != len(routes) {
		t.Errorf("%d routes, %d looked at", len(mounted), len(routes))
	}

	for _, c := range []struct {
		whose        string
		id           int64
		sees, change bool
	}{
		{"the owner", owner, false, false},
		{"another administrator", id("administrator"), true, false},
		{"a viewer", id("ordinary"), true, true},
		{"their own", id("asks"), true, true},
	} {
		source := fmt.Sprint("watchlist:", c.id)
		list := f.lists("owner", "PUT", "", fmt.Sprintf(`{"source":%q,"seen":1}`, source), 200)["list"].(map[string]any)
		listID := fmt.Sprintf("%.0f", list["id"])
		if _, err := f.db.ExecContext(ctx, `INSERT INTO keep_list_titles(list_id,title_key,place,state) VALUES(CAST(? AS BIGINT),?,9,'stopped')`, listID, int64(core.MovieKey(77))); err != nil {
			t.Fatal(err)
		}
		got := fmt.Sprint(f.lists(token, "GET", "", "", 200)["lists"])
		if strings.Contains(got, source+" ") != c.sees {
			t.Errorf("the overview with the list of %s: %s", c.whose, got)
		}
		// The history of a title says which list kept it, as far as that may be seen.
		if _, err := f.db.ExecContext(ctx, `INSERT INTO keep_history(title_key,event,at,first_at,actor,detail,list_id,asked_by,approved_by) VALUES(?,'kept',1,1,0,'{"reason":"list"}',CAST(? AS BIGINT),0,44)`, int64(f.film), listID); err != nil {
			t.Fatal(err)
		}
		event := func(token string) map[string]any {
			return f.call(token, "GET", "/"+f.film.String()+"?details=1", 200)["history"].([]any)[0].(map[string]any)
		}
		if e := event(token); (e["listId"] == list["id"]) != c.sees || (e["listId"] == nil) == c.sees || e["approvedBy"] != nil {
			t.Errorf("the history of a title of the list of %s: %v", c.whose, e)
		}
		if e := event("owner"); e["listId"] != list["id"] || e["approvedBy"] != 44.0 {
			t.Errorf("the owner reads %v", e)
		}
		for route, r := range routes {
			method, _, _ := strings.Cut(route, " ")
			fill := strings.NewReplacer("%[1]s", source, "%[2]s", listID)
			may, byID := c.sees && (c.change || !r.change), strings.Contains(route, "{id}")
			rq := req(method, "/ether/api/kept-lists"+fill.Replace(r.path), fill.Replace(r.body))
			rq.Header.Set("Authorization", "Bearer "+token)
			res := serve(f.h, rq)
			refused := res.Code == 403 || res.Code == 404
			if refused == may || !may && byID && !c.sees && res.Code != 404 {
				t.Errorf("%s of the list of %s: %d %s", route, c.whose, res.Code, res.Body)
			}
		}
	}
}

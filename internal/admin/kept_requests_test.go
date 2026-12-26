package admin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// requests sends a request with a body to /api/kept-requests.
func (f *keptFixture) requests(token, method, path, body string, want int) map[string]any {
	f.t.Helper()
	return f.callBody(token, method, "-requests"+path, body, want)
}

// asked has viewers ask for titles, one after another.
func (f *keptFixture) asked(viewer int64, titles ...core.RatingKey) {
	f.t.Helper()
	f.svc.MaySee = func(context.Context, int64, core.RatingKey) (bool, error) { return true, nil }
	if f.asks == nil { // each reading of the clock is a time of its own
		start := time.Now()
		f.asks = new(atomic.Int64)
		f.st.SetDatabaseClock(func(context.Context) (time.Time, error) {
			return start.Add(time.Duration(f.asks.Add(1)) * time.Millisecond), nil
		})
	}
	for _, key := range titles {
		if err := f.svc.Ask(f.t.Context(), viewer, key, keep.Asked{Via: "watchlist"}); err != nil {
			f.t.Fatal(err)
		}
	}
}

func rowsOf(got map[string]any) (out []map[string]any) {
	for _, r := range got["requests"].([]any) {
		out = append(out, r.(map[string]any))
	}
	return out
}

func TestKeptRequestsAPI(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.Person = func(_ context.Context, id int64) (string, error) { return fmt.Sprint("viewer ", id), nil }
	film, show := core.MovieKey(301), core.ShowKey(302)
	if got := f.requests("owner", "GET", "?state=open", "", 200); got["open"] != 0.0 || len(rowsOf(got)) != 0 {
		t.Fatalf("before: %v", got)
	}
	f.asked(7, film, show)
	f.asked(8, film)
	f.svc.MaySee = func(_ context.Context, viewer int64, _ core.RatingKey) (bool, error) { return viewer != 8, nil }
	if err := f.cfg.Update(func(c *config.Config) error {
		c.Keep.Versions = []config.KeepVersion{{ID: "v_1", Name: "Phones", Profile: "SD"}, {ID: "v_2", Name: "4K", Profile: "UHD", For: config.KeepForMovies}, {ID: "v_3", Name: "Old", Profile: "SD", For: config.KeepForNone}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := f.requests("owner", "GET", "?state=open", "", 200)
	rows := rowsOf(got)
	for _, r := range rows {
		want := "[map[for: name:Phones]]"
		if r["kind"] == "movie" {
			want = "[map[for: name:Phones] map[for:movie name:4K]]"
		}
		if fmt.Sprint(r["versions"]) != want {
			t.Errorf("a yes to %v keeps it in %v as well, want %s", r["kind"], r["versions"], want)
		}
	}
	for i, want := range []any{nil, true} {
		if who := rows[0]["people"].([]any)[i].(map[string]any); who["cannotSee"] != want || got["off"] != nil {
			t.Errorf("person %d: %v, off: %v", i, who, got["off"])
		}
	}
	if got["open"] != 2.0 || len(rows) != 2 {
		t.Fatalf("open: %v", got)
	}
	// Whoever can answer has the profiles to choose from.
	if profiles, _ := got["profiles"].([]any); len(profiles) == 0 || profiles[0] == "" {
		t.Errorf("profiles: %v", got["profiles"])
	}
	if got := f.requests(f.read, "GET", "?state=open", "", 200); got["open"] != 2.0 || got["profiles"] != nil {
		t.Errorf("for one who may only look: %v", got)
	}
	people := rows[0]["people"].([]any)
	first := people[0].(map[string]any)
	if rows[0]["key"] != film.String() || rows[0]["kind"] != "movie" || rows[0]["title"] == nil || rows[0]["new"] != true || rows[0]["profile"] != "HD" || rows[0]["kept"] != nil || len(people) != 2 ||
		first["id"] != 7.0 || first["name"] != "viewer 7" || first["state"] != "open" || first["via"] != "watchlist" || first["shows"] != nil {
		t.Errorf("a film: %v", rows[0])
	}
	if wish := rows[1]["people"].([]any)[0].(map[string]any)["shows"].(map[string]any); wish["seasons"] != "all" || wish["future"] != true {
		t.Errorf("a show: %v", rows[1])
	}
	path := func(row map[string]any, what string) string { return fmt.Sprintf("/%.0f/%s", row["id"], what) }
	say := func(row map[string]any, more string) string {
		return fmt.Sprintf(`{"revision":%.0f%s}`, row["revision"], more)
	}

	f.requests("owner", "POST", "/seen", fmt.Sprintf(`{"ids":[%.0f]}`, rows[0]["id"]), 200)
	if rows := rowsOf(f.requests("owner", "GET", "?state=open", "", 200)); rows[0]["new"] != nil || rows[1]["new"] != true {
		t.Errorf("after one was seen: %v", rows)
	}
	for _, bad := range []string{`{"yes":true}`, `{"revision":1}`, say(rows[0], `,"yes":true,"word":"x"`), say(rows[0], `,"yes":false,"profile":"HD"`), say(rows[0], `,"yes":true,"more":1`),
		say(rows[1], `,"yes":true,"shows":{"seasons":"none","future":false}`), say(rows[1], `,"yes":true,"shows":{"seasons":[0]}`)} {
		f.requests("owner", "POST", path(rows[0], "answer"), bad, 400)
	}
	if got := f.requests("owner", "POST", path(rows[0], "answer"), `{"revision":99,"yes":true}`, 409); keptCode(got) != "changed" {
		t.Errorf("another revision: %v", got)
	}
	if got := f.requests("owner", "POST", "/99/answer", `{"revision":1,"yes":true}`, 404); keptCode(got) != "not_found" {
		t.Errorf("no request: %v", got)
	}
	// With Keep off there is a no, and no yes.
	f.off = true
	if got := f.requests("owner", "POST", path(rows[0], "answer"), say(rows[0], `,"yes":true`), 409); keptCode(got) != "keep_off" {
		t.Errorf("yes with Keep off: %v", got)
	}
	if got := f.requests("owner", "GET", "?state=open", "", 200); got["off"] != true {
		t.Errorf("with Keep off: %v", got)
	}
	f.requests("owner", "POST", path(rows[0], "answer"), say(rows[0], `,"yes":false,"word":"too long"`), 200)
	f.off = false
	f.requests(f.manage, "POST", path(rows[1], "answer"), say(rows[1], `,"yes":true,"shows":{"seasons":[1],"future":false}`), 200)
	got = f.requests("owner", "GET", "?state=answered", "", 200)
	done := rowsOf(got)
	if got["open"] != 0.0 || len(done) != 2 || done[0]["key"] != show.String() || done[0]["kept"] == nil || done[1]["kept"] != nil {
		t.Fatalf("answered: %v", got)
	}
	no := done[1]["people"].([]any)[0].(map[string]any)
	if no["state"] != "declined" || no["word"] != "too long" || no["answeredBy"] != 44.0 {
		t.Errorf("a no: %v", no)
	}
	if got := f.requests("owner", "POST", path(done[1], "allow"), "", 200); got["allowed"] != true {
		t.Errorf("allowed: %v", got)
	}
	f.requests("owner", "POST", path(done[1], "allow"), "", 404)

	// A yes for a title that is not in the catalogue says so.
	f.asked(7, core.MovieKey(404))
	gone := rowsOf(f.requests("owner", "GET", "?state=open", "", 200))[0]
	for _, yes := range []string{`,"yes":true`, `,"yes":true,"profile":"HD"`} {
		if got := f.requests("owner", "POST", path(gone, "answer"), say(gone, yes), 409); keptCode(got) != "unknown_title" {
			t.Errorf("a title there is none of, %s: %v", yes, got)
		}
	}
}

func TestKeptRequestPages(t *testing.T) {
	f := newKeptFixture(t)
	var want []string
	for n := range int64(5) {
		f.asked(7, core.MovieKey(310+n))
		want = append(want, core.MovieKey(310+n).String())
	}
	var got []string
	for after := ""; ; {
		page := f.requests(f.read, "GET", "?state=open&limit=2"+after, "", 200)
		for _, row := range rowsOf(page) {
			got = append(got, row["key"].(string))
		}
		next, more := page["next"].(string)
		if !more {
			break
		}
		after = "&after=" + next
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("walked %v, want %v", got, want)
	}
	for _, q := range []string{"", "?state=declined", "?state=open&limit=0", "?state=open&limit=101", "?state=open&after=1", "?state=open&after=x.1", "?state=open&state=open", "?state=open&x=1"} {
		f.requests("owner", "GET", q, "", 400)
	}
}

// Every route is for the owner and for those who keep titles; whoever may only look reads,
// without who asks, and a viewer has none of it.
func TestKeptRequestRoutesPermissions(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.Person = func(_ context.Context, id int64) (string, error) { return "somebody", nil }
	f.asked(7, core.MovieKey(301))
	routes := map[string][2]string{
		"GET /api/kept-requests":              {"?state=open", ""},
		"POST /api/kept-requests/seen":        {"/seen", `{"ids":[1]}`},
		"POST /api/kept-requests/{id}/answer": {"/1/answer", `{"revision":2,"yes":false}`},
		"POST /api/kept-requests/{id}/allow":  {"/1/allow", ""},
	}
	code, err := os.ReadFile("admin.go")
	if err != nil {
		t.Fatal(err)
	}
	mounted := regexp.MustCompile(`api\("(([A-Z]+) /api/kept-requests[^"]*)"`).FindAllStringSubmatch(string(code), -1)
	if len(mounted) != len(routes) {
		t.Errorf("%d routes, %d looked at", len(mounted), len(routes))
	}
	for _, m := range mounted {
		r, ok := routes[m[1]]
		if !ok {
			t.Errorf("%s is not looked at here", m[1])
			continue
		}
		reads := 403
		if m[2] == "GET" {
			reads = 200
		}
		f.requests(f.viewer, m[2], r[0], r[1], 401)
		f.requests(f.read, m[2], r[0], r[1], reads)
		f.requests(f.manage, m[2], r[0], r[1], 200)
	}
	who := rowsOf(f.requests(f.read, "GET", "?state=answered", "", 200))
	if len(who) != 0 { // allowed again, so nobody is left
		t.Errorf("answered: %v", who)
	}
	f.asked(7, core.MovieKey(301))
	person := rowsOf(f.requests(f.manage, "GET", "?state=open", "", 200))[0]["people"].([]any)[0].(map[string]any)
	if person["id"] != nil || person["name"] != nil {
		t.Errorf("without the right to see viewers: %v", person)
	}
}

// Whether a watchlist asks is chosen beside whether it keeps, and shown there.
func TestKeptAsksAPI(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	f.svc.ReadSource = func(context.Context, string) (keep.ListReading, error) {
		return keep.ListReading{Titles: []core.RatingKey{f.film}, Stamp: keep.ListStamp{"a": "1"}, Settled: true}, nil
	}
	f.svc.ViewerOf = func(source string) (id int64) {
		fmt.Sscanf(source, "watchlist:%d", &id)
		return id
	}
	f.svc.Person = func(_ context.Context, id int64) (string, error) { return fmt.Sprint("viewer ", id), nil }
	asking := func(query string) []any {
		t.Helper()
		return f.lists("owner", "GET", query, "", 200)["asking"].([]any)
	}
	const on, off = `{"source":"watchlist:7","asks":true}`, `{"source":"watchlist:7","asks":false}`
	if got := asking(""); len(got) != 0 {
		t.Fatalf("before: %v", got)
	}
	for _, bad := range []string{`{}`, `{"source":"watchlist:7"}`, `{"asks":true}`, `{"source":"collection:7","asks":true}`, `{"source":"watchlist:7","asks":true,"x":1}`} {
		f.lists("owner", "PUT", "/asks", bad, 400)
	}
	f.off = true
	if got := f.lists("owner", "PUT", "/asks", on, 409); keptCode(got) != "keep_off" {
		t.Errorf("with Keep off: %v", got)
	}
	f.off = false
	f.lists(f.read, "PUT", "/asks", on, 403)
	if got := f.lists("owner", "PUT", "/asks", on, 200); got["asks"] != true {
		t.Errorf("on: %v", got)
	}
	for _, query := range []string{"", "?source=watchlist:7"} {
		got := asking(query)
		if len(got) != 1 {
			t.Fatalf("asking%s: %v", query, got)
		}
		row := got[0].(map[string]any)
		if row["source"] != "watchlist:7" || row["viewer"] != 7.0 || row["name"] != "viewer 7" || row["gathering"] != true || row["waiting"] != 0.0 || row["trouble"] != nil {
			t.Errorf("asking%s: %v", query, row)
		}
	}
	if got := asking("?source=watchlist:8"); len(got) != 0 {
		t.Errorf("another's: %v", got)
	}
	if got := f.lists(f.read, "GET", "", "", 200)["asking"].([]any); len(got) != 0 {
		t.Errorf("without the right to see it: %v", got)
	}
	// Keeping by itself ends it.
	f.lists("owner", "PUT", "", `{"source":"watchlist:7","seen":1}`, 200)
	if got := asking(""); len(got) != 0 {
		t.Errorf("while it keeps: %v", got)
	}
	f.lists("owner", "PUT", "/asks", on, 200)
	f.off = true
	f.lists("owner", "PUT", "/asks", off, 200)
	if got := f.lists("owner", "GET", "", "", 200); len(got["asking"].([]any)) != 0 || got["lists"].([]any)[0].(map[string]any)["on"] != false {
		t.Errorf("neither: %v", got)
	}
}

// A viewer sees what became of their own requests, and of nobody else's.
func TestOwnRequestsAPI(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	id, err := local.CreateViewer(ctx, "viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	portal, _ := grants.Issue(ctx, id, nil, "viewer-portal", core.Device{})
	h := admin.NewHandler(admin.Deps{Config: newStore(t, nil), IdentityGrants: grants, OwnRequests: func(_ context.Context, viewer int64) ([]admin.OwnRequest, error) {
		if viewer != id {
			t.Errorf("asked for viewer %d", viewer)
		}
		of := func(n int64, state keep.RequestState, here bool, word string) admin.OwnRequest {
			return admin.OwnRequest{OwnRequest: keep.OwnRequest{Title: core.MovieKey(n), State: state, Here: here, Word: word}, Name: fmt.Sprint("Film ", n), Year: 2021}
		}
		return []admin.OwnRequest{of(1, keep.RequestOpen, false, ""), of(2, keep.RequestApproved, false, ""), of(3, keep.RequestApproved, true, ""), of(4, keep.RequestDeclined, false, "too long")}, nil
	}})
	r := req("GET", "/ether/api/me/requests", "")
	if res := serve(h, r); res.Code != 401 {
		t.Errorf("signed out: %d", res.Code)
	}
	r = req("GET", "/ether/api/me/requests", "")
	r.Header.Set("Authorization", "Bearer "+portal)
	res := serve(h, r)
	var got struct {
		Requests []struct {
			Key, Kind, Title, State, Word string
			Year                          int
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil || res.Code != 200 || len(got.Requests) != 4 {
		t.Fatalf("%d %s", res.Code, res.Body)
	}
	for i, state := range []string{"open", "approved", "here", "declined"} {
		if got.Requests[i].State != state {
			t.Errorf("request %d is %+v, want %s", i, got.Requests[i], state)
		}
	}
	if q := got.Requests[3]; q.Title != "Film 4" || q.Year != 2021 || q.Kind != "movie" || q.Word != "too long" {
		t.Errorf("%+v", q)
	}
}

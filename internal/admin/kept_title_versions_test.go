package admin_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// further sets the household's versions beside the first one.
func (f *keptFixture) further(of ...config.KeepVersion) {
	f.t.Helper()
	if err := f.cfg.Update(func(c *config.Config) error { c.Keep.Versions = of; return nil }); err != nil {
		f.t.Fatal(err)
	}
}

// versionsIn are the versions that an answer for one title says it has, "+" at each that it is
// kept in, and what else it says of them.
func versionsIn(body map[string]any) string {
	is, ok := body["versions"].(map[string]any)
	if !ok {
		return "none"
	}
	var out []string
	for _, v := range is["all"].([]any) {
		m := v.(map[string]any)
		one := fmt.Sprint(m["id"], " ", m["profile"])
		if m["wanted"] != nil {
			one += fmt.Sprint(" ", m["held"], "/", m["wanted"])
		}
		if m["kept"] == true {
			one = "+" + one
		}
		out = append(out, one)
	}
	for _, v := range is["all"].([]any) {
		if m := v.(map[string]any); m["final"] == true {
			out = append(out, fmt.Sprint(m["id"], " for good"))
		}
	}
	for _, name := range []string{"chosen", "byShow"} {
		if is[name] == true {
			out = append(out, name)
		}
	}
	if goes := is["goes"].([]any); len(goes) > 0 {
		out = append(out, fmt.Sprint("goes ", goes))
	}
	return strings.Join(out, ", ")
}

var (
	forFilms = config.KeepVersion{ID: "v_1", Name: "Phones", Profile: "SD", For: config.KeepForMovies}
	forAll   = config.KeepVersion{ID: "v_2", Name: "TV", Profile: "4K"}
	forNone  = config.KeepVersion{ID: "v_3", Name: "Old", Profile: "SD", For: config.KeepForNone}
)

// A person says for one film which versions of the household it is kept in, or has it as the
// household has it.
func TestVersionsOfOneTitle(t *testing.T) {
	f := newKeptFixture(t)
	film := "/" + f.film.String()
	if got := f.call("owner", "GET", film, 200); versionsIn(got) != "none" {
		t.Errorf("in a household with one version: %v", got["versions"])
	}
	f.further(config.KeepVersion{ID: config.KeepVersionHousehold, Name: "Living room"}, forFilms, forAll, forNone)
	says := func(what, want string) {
		t.Helper()
		if got := versionsIn(f.call(f.read, "GET", film, 200)); got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	says("before", "+household , v_1 SD, v_2 4K")
	put := func(versions string) string {
		t.Helper()
		return versionsIn(f.callBody(f.manage, "PUT", film+"/versions", `{"versions":[`+versions+`]}`, 200))
	}
	if got := put(`"household","v_1"`); got != "+household , +v_1 SD, v_2 4K, chosen" {
		t.Errorf("with another one: %s", got)
	}
	says("then", "+household , +v_1 SD, v_2 4K, chosen")
	if got := put(`"v_1"`); got != "household , +v_1 SD, v_2 4K, chosen" {
		t.Errorf("without the first one: %s", got)
	}
	for _, tc := range []struct {
		name, method, body, code string
		want                     int
	}{
		{"none", "PUT", `{"versions":[]}`, "no_version", 400},
		{"one twice", "PUT", `{"versions":["v_1","v_1"]}`, "invalid_request", 400},
		{"the name that rows have", "PUT", `{"versions":["auto"]}`, "invalid_request", 400},
		{"one that is not there", "PUT", `{"versions":["household","v_9"]}`, "version_gone", 409},
		{"one that no new title gets", "PUT", `{"versions":["household","v_3"]}`, "version_gone", 409},
		{"no body", "PUT", ``, "invalid_request", 400},
		{"not what it was", "PUT", `{"versions":["v_1"],"was":["household","v_1"]}`, "changed", 409},
		{"not what it was, of as many", "PUT", `{"versions":["v_1"],"was":["household"]}`, "changed", 409},
		{"one twice in what it was", "PUT", `{"versions":["household"],"was":["v_1","v_1"]}`, "invalid_request", 400},
		{"the name that rows have in what it was", "DELETE", `{"was":["auto"]}`, "invalid_request", 400},
		{"the way back from what it was not", "DELETE", `{"was":["household"]}`, "changed", 409},
		{"a body for the way back", "DELETE", `{"versions":["household"]}`, "invalid_request", 400},
	} {
		if got := f.callBody("owner", tc.method, film+"/versions", tc.body, tc.want); keptCode(got) != tc.code {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
	for token, code := range map[string]string{f.read: "admins_forbidden", f.viewer: ""} {
		want := 403
		if code == "" {
			want = 401
		}
		if got := f.callBody(token, "PUT", film+"/versions", `{"versions":["household"]}`, want); code != "" && keptCode(got) != code {
			t.Errorf("somebody without the right: %v", got)
		}
	}
	if got := f.callBody("owner", "PUT", "/"+core.MovieKey(4711).String()+"/versions", `{"versions":["household"]}`, 404); keptCode(got) != "not_found" {
		t.Errorf("a title that nobody keeps: %v", got)
	}

	if got := versionsIn(f.callBody(f.manage, "PUT", film+"/versions", `{"versions":["v_1","household"],"was":["v_1"]}`, 200)); got != "+household , +v_1 SD, v_2 4K, chosen" {
		t.Errorf("as it was seen: %s", got)
	}
	if got := versionsIn(f.callBody(f.manage, "DELETE", film+"/versions", `{"was":["v_1","household"]}`, 200)); got != "+household , +v_1 SD, +v_2 4K" {
		t.Errorf("back from what was seen: %s", got)
	}
	put(`"v_1"`)

	// An older server, or Keep switched off: one can go, none can come.
	f.svc.VersionsKnown = func(context.Context) (bool, error) { return false, nil }
	if got := f.callBody("owner", "PUT", film+"/versions", `{"versions":["v_1","v_2"]}`, 409); keptCode(got) != "older_server" {
		t.Errorf("beside an older server: %v", got)
	}
	f.svc.VersionsKnown = nil
	put(`"household","v_1","v_2"`)
	f.off = true
	if got := put(`"household","v_1"`); got != "+household , +v_1 SD, v_2 4K, chosen" {
		t.Errorf("one less with Keep off: %s", got)
	}
	for method, body := range map[string]string{"PUT": `{"versions":["household","v_1","v_2"]}`, "DELETE": ""} {
		if got := f.callBody("owner", method, film+"/versions", body, 409); keptCode(got) != "keep_off" {
			t.Errorf("%s of one more with Keep off: %v", method, got)
		}
	}
	f.off = false

	// Back to the household: what no new title gets stays with the title that has it, and what
	// the household does not have for a film goes.
	put(`"household","v_1","v_2"`)
	none, shows := forFilms, forAll
	none.For, shows.For = config.KeepForNone, config.KeepForShows
	f.further(none, shows)
	says("before the way back", "+household , +v_1 SD, +v_2 4K, v_1 for good, chosen, goes [v_2]")
	if got := versionsIn(f.callBody("owner", "DELETE", film+"/versions", "", 200)); got != "+household , +v_1 SD, v_2 4K, v_1 for good" {
		t.Errorf("as the household has it: %s", got)
	}
	f.further()
	says("one that is gone", "+household , +v_1 SD, v_1 for good, goes [v_1]")
	f.callBody("owner", "DELETE", film+"/versions", "", 200)
	says("in one version again", "none")
}

// A show says how many of its episodes there are in each version, and an episode that only
// its show keeps goes with it.
func TestVersionsOfAShow(t *testing.T) {
	f := newKeptFixture(t)
	f.previewed()
	f.further(forAll)
	f.svc.Further = func(core.RatingKey) []keep.Version { return []keep.Version{{ID: forAll.ID, Profile: forAll.Profile}} }
	show, episode := core.ShowKey(9), core.EpisodeKey(9, 1, 1)
	id := f.call("owner", "PUT", "/"+show.String(), 200)["keepId"]
	f.seen(id)
	f.held(episode)
	got := versionsIn(f.call("owner", "GET", "/"+show.String(), 200))
	if !strings.HasPrefix(got, "+household HD 1/") || strings.Contains(got, "v_2 4K 1/") {
		t.Errorf("the show: %s", got)
	}
	if got := versionsIn(f.call("owner", "GET", "/"+episode.String(), 200)); !strings.HasSuffix(got, ", byShow") {
		t.Errorf("its episode: %s", got)
	}
	for method, body := range map[string]string{"PUT": `{"versions":["household"]}`, "DELETE": ""} {
		if got := f.callBody("owner", method, "/"+episode.String()+"/versions", body, 409); keptCode(got) != "kept_by_show" {
			t.Errorf("%s at its episode: %v", method, got)
		}
	}
	f.callBody("owner", "PUT", "/"+show.String()+"/versions", `{"versions":["household"]}`, 200)
	f.seen(id)
	if got := versionsIn(f.call("owner", "GET", "/"+show.String(), 200)); got != "+household HD, v_2 4K, chosen" {
		t.Errorf("in one version: %s", got)
	}
	// The one that a person keeps as well got the version from the show, and does not lose it with it.
	if got := versionsIn(f.call("owner", "GET", "/"+f.episode.String(), 200)); f.versionRows("v_2") != 1 || !strings.Contains(got, "+v_2 4K") {
		t.Errorf("%d rows are left, and the episode that is also kept by itself has %s", f.versionRows("v_2"), got)
	}
}

func (f *keptFixture) versionRows(id string) (n int) {
	f.t.Helper()
	if err := f.db.QueryRowContext(f.t.Context(), `SELECT COUNT(*) FROM keep_titles WHERE slot=?`, id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// Search, retry, both lists and the pick take the version that ?version= names, and nothing
// else. What a title is not kept in is not there.
func TestPressesOnOneVersion(t *testing.T) {
	f := newKeptFixture(t)
	f.further(forFilms, forAll)
	f.reviewing(func() (core.KeepReview, error) { return core.KeepReview{}, nil })
	f.svc.Season = func(*core.Title) (int, bool) { return 1, true }
	f.svc.ReviewSeason = func(context.Context, []core.KeepSeasonEpisode, func(core.KeepSeasonReview) error) error { return nil }
	at := "/" + f.waiting.String()
	f.callBody("owner", "PUT", at+"/versions", `{"versions":["household","v_1"]}`, 200)
	asked := func(what string) (batch any) {
		t.Helper()
		return f.call("owner", "POST", at+"/search"+what, 200)["batch"]
	}
	jobs := func(batch any) (slots string) {
		t.Helper()
		rows, err := f.db.QueryContext(t.Context(), `SELECT k.slot FROM keep_jobs j JOIN keep_titles k ON k.id=j.keep_id WHERE j.batch=? ORDER BY k.slot`, batch)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var slot string
			if err := rows.Scan(&slot); err != nil {
				t.Fatal(err)
			}
			slots += slot + " "
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return slots
	}
	for what, want := range map[string]string{"": "auto v_1 ", "?version=v_1": "v_1 ", "?version=household": "auto "} {
		f.exec(`UPDATE keep_jobs SET status='cancelled',due_at=NULL`)
		if got := jobs(asked(what)); got != want {
			t.Errorf("search%s is of %q, want %q", what, got, want)
		}
	}
	for _, press := range []struct{ method, path, body string }{
		{"POST", "/search", ""}, {"POST", "/retry", ""}, {"GET", "/candidates", ""}, {"POST", "/candidates", ""},
		{"GET", "/season-candidates", ""}, {"POST", "/season-candidates", ""}, {"POST", "/pick", `{"token":"none"}`}, {"DELETE", "/pick", ""},
	} {
		for query, want := range map[string]struct {
			code   string
			status int
		}{"?version=v_2": {"not_found", 404}, "?version=auto": {"invalid_request", 400}, "?version=": {"invalid_request", 400}, "?version=v_1&all=1": {"invalid_request", 400}, "?version=v_1&version=v_2": {"invalid_request", 400}} {
			if got := f.callBody("owner", press.method, at+press.path+query, press.body, want.status); keptCode(got) != want.code {
				t.Errorf("%s %s%s: %v", press.method, press.path, query, got)
			}
		}
	}
	if got := f.callBody("owner", "PUT", at+"?version=v_1", "", 400); keptCode(got) != "invalid_request" {
		t.Errorf("a keep of one version: %v", got)
	}
}

// A list of candidates and a pick are for the one version that the request names.
func TestAPickForOneVersion(t *testing.T) {
	f := newKeptFixture(t)
	f.further(forFilms)
	f.reviewing(func() (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{candidateRelease("rel-two", "Film.2021.480p", "abcdef0123456789abcdef0123456789abcdef01")}}, nil
	})
	at := "/" + f.film.String()
	f.callBody("owner", "PUT", at+"/versions", `{"versions":["household","v_1"]}`, 200)
	f.exec(`UPDATE keep_jobs SET status='done',outcome='',due_at=NULL`)
	token := f.call("owner", "POST", at+"/candidates?version=v_1", 200)["eligible"].([]any)[0].(map[string]any)["token"].(string)
	if of, other := f.call("owner", "GET", at+"/candidates?version=v_1", 200)["state"], f.call("owner", "GET", at+"/candidates?version=household", 200)["state"]; of != "ready" || other != "none" {
		t.Errorf("the list of the version is %v, that of the first one %v", of, other)
	}
	body := `{"token":"` + token + `"}`
	if got := f.callBody("owner", "POST", at+"/pick?version=household", body, 409); keptCode(got) != "choice_stale" {
		t.Errorf("for the other one: %v", got)
	}
	f.callBody("owner", "POST", at+"/pick?version=v_1", body, 200)
	if got := f.callBody("owner", "DELETE", at+"/pick?version=household", "", 409); keptCode(got) != "no_pick" {
		t.Errorf("taken from the other one: %v", got)
	}
	picked := ""
	if err := f.db.QueryRowContext(t.Context(), `SELECT k.slot FROM keep_jobs j JOIN keep_titles k ON k.id=j.keep_id WHERE j.reason='picked'`).Scan(&picked); err != nil || picked != "v_1" {
		t.Errorf("picked for %q: %v", picked, err)
	}
	f.exec(`UPDATE keep_jobs SET status='waiting',outcome='adds-off',wait_until=? WHERE reason='picked'`, int64(1)<<50)
	if got := f.callBody("owner", "DELETE", at+"/pick?version=v_1", "", 200); got["cleared"] != true {
		t.Errorf("taken back: %v", got)
	}
}

// Titles that a person selects are given a version, or lose it, by whoever may change what is
// kept, and it is their choice from then on.
func TestAVersionForSelectedTitles(t *testing.T) {
	f := newKeptFixture(t)
	f.further(forFilms, forNone)
	apply := func(token, id, do string, want int, titles ...string) map[string]any {
		t.Helper()
		return f.callBody(token, "POST", "/versions/"+id+"/apply", fmt.Sprintf(`{"do":%q,"titles":["%s"]}`, do, strings.Join(titles, `","`)), want)
	}
	film, other := f.film.String(), f.waiting.String()
	if got := apply(f.manage, "v_1", "add", 200, film, other, film, core.MovieKey(4711).String()); got["left"] != 0.0 || got["more"] != false || got["only"] != nil {
		t.Errorf("given: %v", got)
	}
	if n := f.versionRows("v_1"); n != 2 {
		t.Errorf("%d of 2 have it", n)
	}
	f.callBody("owner", "PUT", "/"+other+"/versions", `{"versions":["v_1"]}`, 200)
	if got := apply(f.manage, "v_1", "remove", 200, film, other); got["left"] != 0.0 || got["only"] != 1.0 {
		t.Errorf("taken: %v", got)
	}
	if got := versionsIn(f.call("owner", "GET", "/"+film, 200)); got != "+household , v_1 SD, chosen" {
		t.Errorf("then: %s", got)
	}
	many := make([]string, keep.MaxVersionTitles+1)
	for i := range many {
		many[i] = core.MovieKey(int64(i + 1)).String()
	}
	for _, tc := range []struct {
		name string
		got  map[string]any
		code string
	}{
		{"too many", apply("owner", "v_1", "add", 400, many...), "invalid_request"},
		{"no title", apply("owner", "v_1", "add", 400, "film"), "invalid_request"},
		{"none", f.callBody("owner", "POST", "/versions/v_1/apply", `{"do":"add","titles":[]}`, 400), "invalid_request"},
		{"a preview", f.callBody("owner", "POST", "/versions/v_1/preview", `{"do":"add","titles":["`+film+`"]}`, 400), "invalid_request"},
		{"one that no new title gets", apply("owner", "v_3", "add", 404, film), "not_found"},
		{"one that is not there", apply("owner", "v_9", "add", 404, film), "not_found"},
		{"one that is not there is taken", apply("owner", "v_9", "remove", 404, f.episode.String()), "not_found"},
		{"the first is taken", apply("owner", "household", "remove", 404, f.episode.String()), "not_found"},
		{"somebody who reads", apply(f.read, "v_1", "add", 403, film), "admins_forbidden"},
	} {
		if keptCode(tc.got) != tc.code {
			t.Errorf("%s: %v", tc.name, tc.got)
		}
	}
	f.off = true
	if got := apply("owner", "v_1", "add", 409, film); keptCode(got) != "keep_off" {
		t.Errorf("with Keep off: %v", got)
	}
	apply("owner", "v_1", "remove", 200, film)
	// One that the settings have no more can go, and nothing was marked by what was refused.
	f.further()
	apply("owner", "v_1", "remove", 200, other)
	f.further(forFilms)
	if got := versionsIn(f.call("owner", "GET", "/"+f.episode.String(), 200)); strings.Contains(got, "chosen") {
		t.Errorf("after what was refused: %s", got)
	}
}

// The console learns with its first request whether there are several versions, once somebody
// is signed in, and is told nothing else in a household with one.
func TestBootstrapSaysSeveralVersions(t *testing.T) {
	f := newKeptFixture(t)
	says := func(token string) any {
		t.Helper()
		out := map[string]any{}
		decode(t, putJSON(t, f.h, "GET", "/ether/api/bootstrap", "", token, 200), &out)
		return out["keepVersions"]
	}
	if got := says("owner"); got != nil {
		t.Errorf("with one version: %v", got)
	}
	f.further(config.KeepVersion{ID: config.KeepVersionHousehold}, forFilms)
	if owner, viewer, nobody := says("owner"), says(f.read), says(""); owner != true || viewer != true || nobody != nil {
		t.Errorf("the owner is told %v, an administrator %v, anybody %v", owner, viewer, nobody)
	}
}

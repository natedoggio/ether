package admin_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// reviewing gives the fixture's Keep service a scripted search and account
// reading and returns how many times either was called.
func (f *keptFixture) reviewing(review func() (core.KeepReview, error)) *atomic.Int32 {
	var calls atomic.Int32
	f.svc.CatalogTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key, Type: core.TypeMovie, Released: time.Now().AddDate(-1, 0, 0)}, nil
	}
	f.svc.Review = func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
		calls.Add(1)
		return review()
	}
	f.svc.HeldOn = func(context.Context) (map[string][]keep.Place, bool) {
		calls.Add(1)
		return map[string][]keep.Place{keptHash: {{Account: "deb-1", Finished: true}}}, true
	}
	return &calls
}

func candidateRelease(id, name, hash string) core.Release {
	return core.Release{ID: id, IndexerID: "idx-secret", Indexer: "Indexer", Name: name, Size: 7, Protocol: core.ProtocolTorrent, InfoHash: hash}
}

// The candidate routes: managers only (a Sources viewer is refused even on
// GET), films and episodes only, no body or query, dispatched on the path
// so neither can reach the title's read, an action or Unkeep. GET searches
// nothing; POST searches once and returns the stored list.
func TestKeptCandidates(t *testing.T) {
	f := newKeptFixture(t)
	calls := f.reviewing(func() (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{
			candidateRelease("rel-film", "Film.2021.1080p", keptHash),
			candidateRelease("rel-two", "Film.2021.2160p magnet:?xt=urn:btih:"+keptHash, "abcdef0123456789abcdef0123456789abcdef01"),
		}, RuledOut: []core.KeepRuledOut{{Release: candidateRelease("rel-cam", "Film.2021.CAM", ""), Reason: core.KeepCamScreener}}}, nil
	})
	path := "/" + f.film.String() + "/candidates"
	for _, method := range []string{"GET", "POST"} {
		f.call("", method, path, 401)
		f.call(f.viewer, method, path, 401)
		// The role layer lets a Sources viewer GET under kept; the handler
		// and service refuse it.
		if got := f.call(f.read, method, path, 403); method == "GET" && keptCode(got) != "forbidden" {
			t.Fatal(got)
		}
		// The handler refuses first: a viewer learns nothing from input
		// checks.
		for _, bad := range []string{"/" + core.ShowKey(9).String() + "/candidates", path + "?x=1", "/" + core.MovieKey(77).String() + "/candidates"} {
			if got := f.call(f.read, method, bad, 403); method == "GET" && keptCode(got) != "forbidden" {
				t.Fatal(bad, got)
			}
		}
		f.call("owner", method, path+"?x=1", 400)
		for _, key := range []core.RatingKey{core.ShowKey(9), core.SeasonKey(9, 1)} {
			if got := f.call("owner", method, "/"+key.String()+"/candidates", 400); keptCode(got) != "kind_not_supported" {
				t.Fatal(got)
			}
		}
		if got := f.call("owner", method, "/"+core.MovieKey(77).String()+"/candidates", 404); keptCode(got) != "not_found" {
			t.Fatal(got)
		}
	}
	r := req("POST", "/ether/api/kept"+path, `{"x":1}`)
	r.Header.Set("Authorization", "Bearer owner")
	if res := serve(f.h, r); res.Code != http.StatusBadRequest {
		t.Fatalf("body accepted: %d", res.Code)
	}
	// Unkeep has no route under candidates.
	f.call("owner", "DELETE", path, http.StatusNotFound)
	f.call("owner", "GET", "/"+f.film.String(), 200)
	if got := f.call(f.manage, "GET", path, 200); got["state"] != "none" || got["keeps"] != nil || calls.Load() != 0 {
		t.Fatalf("read before a review %v, %d calls", got, calls.Load())
	}
	var jobs int
	count := func() int {
		if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs`).Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	before := count()
	got := f.call(f.manage, "POST", path, 200)
	if calls.Load() != 2 || count() != before || got["state"] != "ready" {
		t.Fatalf("press %v, %d calls, %d jobs", got, calls.Load(), count())
	}
	eligible := got["eligible"].([]any)
	first, second := eligible[0].(map[string]any), eligible[1].(map[string]any)
	if first["current"] != true || first["held"] != "held" || first["token"] == "" || second["name"] != "Release name hidden" || second["held"] != "none" {
		t.Fatalf("eligible %v", eligible)
	}
	if ruled := got["ruledOut"].([]any)[0].(map[string]any); ruled["reason"] != "cam_screener" || ruled["token"] != nil || ruled["held"] != "unknown" {
		t.Fatalf("ruled out %v", ruled)
	}
	raw := string(serveRaw(t, f, "GET", path))
	for _, secret := range []string{"idx-secret", "rel-", keptHash, "magnet"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("response carries %q: %s", secret, raw)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("GET searched")
	}
	// details=1 carries the last interactive search for managers only.
	title := "/" + f.film.String()
	searched := func(token, query string) any {
		return f.call(token, "GET", title+query, 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)["interactiveSearchAt"]
	}
	if searched(f.manage, "?details=1") == nil || searched(f.manage, "") != nil || searched(f.read, "?details=1") != nil {
		t.Fatal("interactiveSearchAt")
	}
	if calls.Load() != 2 {
		t.Fatal("a read searched")
	}
	spec := f.callAt("owner", "GET", "/ether/api/openapi.json", 200)
	ops, _ := spec["paths"].(map[string]any)["/ether/api/kept/{key}/candidates"].(map[string]any)
	if ops["get"] == nil || ops["post"] == nil {
		t.Fatalf("reference misses the candidate routes: %v", ops)
	}
}

func serveRaw(t *testing.T, f *keptFixture, method, path string) []byte {
	t.Helper()
	r := req(method, "/ether/api/kept"+path, "")
	r.Header.Set("Authorization", "Bearer owner")
	res := serve(f.h, r)
	if res.Code != http.StatusOK {
		t.Fatalf("%s %s: %d", method, path, res.Code)
	}
	return res.Body.Bytes()
}

// Each refusal of a press has its own stable code.
func TestKeptCandidateErrors(t *testing.T) {
	f := newKeptFixture(t)
	var fail error
	f.reviewing(func() (core.KeepReview, error) { return core.KeepReview{}, fail })
	path := "/" + f.film.String() + "/candidates"
	fail = errors.New("no answer")
	if got := f.call("owner", "POST", path, 503); keptCode(got) != "search_failed" {
		t.Fatal(got)
	}
	// A catalogue miss inside the review is a failed search, not a missing
	// keep.
	catalog := f.svc.CatalogTitle
	f.svc.CatalogTitle = func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrNotFound }
	if got := f.call("owner", "POST", path, 503); keptCode(got) != "search_failed" {
		t.Fatal(got)
	}
	f.svc.CatalogTitle = catalog
	fail = core.ErrNotFound
	if got := f.call("owner", "POST", path, 503); keptCode(got) != "search_failed" {
		t.Fatal(got)
	}
	fail = nil
	f.svc.CatalogTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key, Type: core.TypeMovie, Released: time.Now().AddDate(1, 0, 0)}, nil
	}
	if got := f.call("owner", "POST", path, 409); keptCode(got) != "not_released" {
		t.Fatal(got)
	}
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, f.film); err != nil {
		t.Fatal(err)
	}
	if got := f.call("owner", "POST", path, 409); keptCode(got) != "pinned" {
		t.Fatal(got)
	}
	if got := f.call("owner", "GET", path, 200); got["pinned"] != true {
		t.Fatal(got)
	}
}

// The season routes: managers only, one search for a POST and none for a GET,
// the account's own name on a pack, and nothing internal in the response.
func TestKeptSeasonCandidates(t *testing.T) {
	f := newKeptFixture(t)
	calls := f.reviewing(func() (core.KeepReview, error) { return core.KeepReview{}, errors.New("the title's own search") })
	episode := core.EpisodeKey(9, 1, 2)
	f.call("owner", "PUT", "/"+episode.String(), 200)
	titled := core.Title{Key: episode, Type: core.TypeEpisode, Season: 1, Episode: 2, Released: time.Now().AddDate(-1, 0, 0)}
	f.svc.CatalogTitle = func(context.Context, core.RatingKey) (*core.Title, error) { return &titled, nil }
	f.svc.Season = func(t *core.Title) (int, bool) { return t.Season, t.Season > 0 }
	f.svc.HeldOn = func(context.Context) (map[string][]keep.Place, bool) {
		return map[string][]keep.Place{keptHash: {{Account: "removed since", Finished: true}, {Account: "deb-1", Finished: true}}}, true
	}
	searched := 0
	f.svc.ReviewSeason = func(_ context.Context, _ []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		searched++
		pack := candidateRelease("rel-pack", "Harbour.S01.1080p", keptHash)
		pack.Info = core.ReleaseInfo{Seasons: []int{1}, FullSeason: true}
		return use(core.KeepSeasonReview{KeepReview: core.KeepReview{Eligible: []core.Release{pack}}})
	}
	path := "/" + episode.String() + "/season-candidates"
	for _, method := range []string{"GET", "POST"} {
		f.call("", method, path, 401)
		f.call(f.viewer, method, path, 401)
		f.call(f.read, method, path, 403)
		f.call("owner", method, path+"?x=1", 400)
		if got := f.call("owner", method, "/"+core.SeasonKey(9, 1).String()+"/season-candidates", 400); keptCode(got) != "kind_not_supported" {
			t.Fatal(got)
		}
		f.call("owner", method, "/"+core.EpisodeKey(9, 1, 7).String()+"/season-candidates", 404)
	}
	if got := f.call(f.manage, "GET", path, 200); got["state"] != "none" || searched != 0 {
		t.Fatalf("before a search %v", got)
	}
	got := f.call(f.manage, "POST", path, 200)
	if got["state"] != "ready" || got["season"] != 1.0 || got["search"] != "done" || got["nextSearchAt"] == nil || searched != 1 {
		t.Fatalf("press %v, %d searches", got, searched)
	}
	pack := got["eligible"].([]any)[0].(map[string]any)["pack"].(map[string]any)
	if pack["contents"] != "unknown" || len(pack["keptEpisodes"].([]any)) != 0 || len(pack["accounts"].([]any)) != 1 {
		t.Fatalf("pack %v", pack)
	}
	if a := pack["accounts"].([]any)[0].(map[string]any); a["account"] != "deb-1" || a["name"] != "Home" || a["service"] != "Real-Debrid" || a["finished"] != true {
		t.Fatalf("account %v", a)
	}
	f.call(f.manage, "POST", path, 200)
	raw := string(serveRaw(t, f, "GET", path))
	for _, secret := range []string{"idx-secret", "rel-", keptHash, "magnet"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("response carries %q: %s", secret, raw)
		}
	}
	if searched != 1 || calls.Load() != 0 {
		t.Fatalf("%d season searches, %d others", searched, calls.Load())
	}
	titled.Season = 0
	if got := f.call("owner", "POST", path, 409); keptCode(got) != "season_not_supported" {
		t.Fatal(got)
	}
	spec := f.callAt("owner", "GET", "/ether/api/openapi.json", 200)
	ops, _ := spec["paths"].(map[string]any)["/ether/api/kept/{key}/season-candidates"].(map[string]any)
	if ops["get"] == nil || ops["post"] == nil {
		t.Fatalf("reference misses the season routes: %v", ops)
	}
}

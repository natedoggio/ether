package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What a show is kept with, by its flags in Sonarr.
func TestImportPolicy(t *testing.T) {
	season := func(n int, on bool) collections.ArrSeason { return collections.ArrSeason{Number: n, Monitored: on} }
	for name, tc := range map[string]struct {
		monitorNew string
		seasons    []collections.ArrSeason
		want       keep.Policy
	}{
		"all of it":               {"all", []collections.ArrSeason{season(0, false), season(1, true), season(2, true)}, keep.Policy{All: true, Future: true}},
		"with the specials":       {"all", []collections.ArrSeason{season(0, true), season(1, true)}, keep.Policy{All: true, Future: true, Specials: true}},
		"nothing new":             {"none", []collections.ArrSeason{season(0, false), season(1, true), season(2, true)}, keep.Policy{Seasons: []int{1, 2}}},
		"some, and what is new":   {"all", []collections.ArrSeason{season(1, false), season(2, true)}, keep.Policy{Seasons: []int{2}, Future: true}},
		"an older Sonarr":         {"", []collections.ArrSeason{season(1, false), season(2, true)}, keep.Policy{Seasons: []int{2}, Future: true}},
		"specials alone":          {"none", []collections.ArrSeason{season(0, true), season(1, false)}, keep.Policy{Specials: true}},
		"no seasons, and doubles": {"none", []collections.ArrSeason{season(-1, true), season(1, false), season(1, true), season(2, true), season(2, true), season(0, false), season(0, true)}, keep.Policy{Seasons: []int{2}}},
		"single episodes at most": {"none", []collections.ArrSeason{season(1, false)}, keep.Policy{}},
	} {
		if got := importPolicy(collections.ArrTitle{MonitorNew: tc.monitorNew, Seasons: tc.seasons}); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

// What an import knows of the shows of a Sonarr: those with anything to do for, their
// flags and episodes, each file once, and how it came in. An episode of a show that is not
// wanted is not, whatever its own flag says.
func TestArrImportOfShows(t *testing.T) {
	const pack, single = "ABCDEF0123456789ABCDEF0123456789ABCDEF01", "0b1f4c0e-6d0a-4f0e-9d8f-0a1b2c3d4e5f"
	answers := map[string]string{
		"series": `[
 {"id":1,"title":"Signal","year":2020,"tvdbId":5,"tmdbId":6,"imdbId":"tt7","monitored":true,"monitorNewItems":"none","qualityProfileId":4,"path":"/tv/Signal","seasons":[{"seasonNumber":0,"monitored":false},{"seasonNumber":1,"monitored":true}],"statistics":{"episodeFileCount":2}},
 {"id":2,"title":"Not Wanted","tvdbId":8,"monitored":false,"monitorNewItems":"all","qualityProfileId":4,"path":"/tv/Not Wanted","seasons":[{"seasonNumber":1,"monitored":true}],"statistics":{"episodeFileCount":1}},
 {"id":3,"title":"Nothing There","tvdbId":9,"monitored":false,"qualityProfileId":4,"path":"/tv/Nothing There","seasons":[],"statistics":{"episodeFileCount":0}}]`,
		"episode?seriesId=1": `[
 {"id":11,"seriesId":1,"tvdbId":101,"seasonNumber":1,"episodeNumber":1,"airDate":"2020-01-01","airDateUtc":"2020-01-02T01:00:00Z","episodeFileId":31,"hasFile":true,"monitored":true},
 {"id":12,"seriesId":1,"tvdbId":102,"seasonNumber":1,"episodeNumber":2,"airDate":"2020-01-08","episodeFileId":31,"hasFile":true,"monitored":false},
 {"id":13,"seriesId":1,"tvdbId":103,"seasonNumber":1,"episodeNumber":3,"airDate":"2020-01-15","episodeFileId":0,"hasFile":false,"monitored":true}]`,
		"episodefile?seriesId=1": `[{"id":31,"seriesId":1,"seasonNumber":1,"path":"/tv/Signal/a.mkv","relativePath":"a.mkv","size":9,"sceneName":"Signal.S01-GRP"}]`,
		"episode?seriesId=2":     `[{"id":21,"seriesId":2,"tvdbId":201,"seasonNumber":1,"episodeNumber":1,"episodeFileId":32,"hasFile":true,"monitored":true}]`,
		"episodefile?seriesId=2": `[{"id":32,"seriesId":2,"seasonNumber":1,"path":"/tv/Not Wanted/b.mkv","relativePath":"b.mkv","size":8}]`,
		"history": `{"page":1,"pageSize":1000,"totalRecords":2,"records":[
 {"id":2,"episodeId":11,"seriesId":1,"eventType":"downloadFolderImported","date":"2026-01-02T10:00:00Z","downloadId":"` + pack + `","sourceTitle":"Signal.S01-GRP","data":{"fileId":"31","droppedPath":"/downloads/Signal.S01-GRP/a.mkv","size":"9"}},
 {"id":1,"episodeId":21,"seriesId":2,"eventType":"downloadFolderImported","date":"2026-01-01T10:00:00Z","downloadId":"` + single + `","sourceTitle":"Not.Wanted.S01E01-GRP","data":{"fileId":"32","size":"8"}}]}`,
	}
	sonarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := strings.TrimPrefix(r.URL.RequestURI(), "/api/v3/")
		if r.URL.Path == "/api/v3/history" {
			at = "history"
		}
		if answers[at] == "" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, answers[at])
	}))
	t.Cleanup(sonarr.Close)
	a := setupTestAppOwnerWith(t, Options{})
	row := config.ArrIntegration{ID: "shows", Kind: "sonarr", Name: "Shows", URL: sonarr.URL, APIKey: "key"}
	if err := a.cfg.Update(func(c *config.Config) error { c.ArrIntegrations = []config.ArrIntegration{row}; return nil }); err != nil {
		t.Fatal(err)
	}
	titles, err := collections.ReadArrTitles(t.Context(), row)
	if err != nil {
		t.Fatal(err)
	}
	items := importItems(row.Kind, titles)
	if len(items) != 3 || items[2].Problem != keep.ImportIdle || items[1].Problem != "" || items[0].ArrProfile != 4 || items[0].IDs != (core.IDs{TVDB: 5, TMDB: 6, IMDB: "tt7"}) || !items[0].Wanted || !reflect.DeepEqual(items[0].Shows, keep.Policy{Seasons: []int{1}}) || items[1].Name != "Not Wanted" || items[1].Wanted {
		t.Fatalf("%+v", items)
	}
	i := &arrImporter{app: a}
	for n, want := range [][]keep.ImportEpisode{
		{{TVDB: 101, Season: 1, Episode: 1, Aired: "2020-01-01", Wanted: true, File: 31}, {TVDB: 102, Season: 1, Episode: 2, Aired: "2020-01-08", File: 31}, {TVDB: 103, Season: 1, Episode: 3, Aired: "2020-01-15", Wanted: true}},
		{{TVDB: 201, Season: 1, Episode: 1, File: 32}},
	} {
		got, err := i.read(t.Context(), row.ID, items[n].Item, items[n].ImportTitle)
		if err != nil || !reflect.DeepEqual(got.Episodes, want) || len(got.Copies) != 1 || got.Copies[0].Path != "" {
			t.Errorf("%s: %+v, %v", items[n].Name, got, err)
		}
	}
	came, whole, err := i.came(t.Context(), row.ID, map[int]bool{31: true, 32: true})
	if err != nil || !whole || came[31].Hash != strings.ToLower(pack) || !slices.Equal(came[31].From, []string{"/downloads/Signal.S01-GRP/a.mkv"}) || came[32].Hash != "" || !came[32].Other || came[32].Name != "Not.Wanted.S01E01-GRP" {
		t.Errorf("came %+v, %v", came, err)
	}
	if _, err := i.read(t.Context(), "gone", 1, items[0].ImportTitle); !errors.Is(err, errNoArr) {
		t.Errorf("a connection that is gone: %v", err)
	}
}

// A running import names the accounts it waits for, each service once, and says when none
// takes an add. The keep runner is off: the rows are as the leader leaves them.
func TestArrImportSaysWhatItWaitsFor(t *testing.T) {
	a := setupTestAppOwnerWith(t, Options{})
	accounts := func(on bool) {
		t.Helper()
		if err := a.cfg.Update(func(c *config.Config) error {
			c.Debrid.Providers = []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "test-key-1", Enabled: on}, {ID: "rd2", Kind: config.DebridRealDebrid, APIKey: "test-key-2", Enabled: on}, {ID: "tb", Kind: config.DebridTorBox, APIKey: "test-key-3", Enabled: on}}
			c.ArrIntegrations = []config.ArrIntegration{{ID: "films", Kind: "radarr", URL: "http://127.0.0.1:1", APIKey: "key"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		a.debrid.UpdateConfig(a.cfg.Get().Debrid)
	}
	accounts(true)
	later := time.Now().Add(time.Hour).UnixMilli()
	for n, detail := range []string{`{"name":"A","waits":["rd","rd2","gone"]}`, `{"name":"B"}`, `{"name":"C","waits":["rd"]}`} {
		if _, err := a.db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,title_key,by_id,step,after_at,detail,created_at) VALUES('films',?,?,1,?,?,?,1)`, n, core.MovieKey(int64(70+n)), keep.ImportConfirmed, later, detail); err != nil {
			t.Fatal(err)
		}
	}
	for _, on := range []bool{true, false} {
		accounts(on)
		w := doAdminAPI(t, a, "GET", "/api/arr-integrations/films/keep", "")
		var got arrImportDTO
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if want := (arrImportDTO{State: "running", Import: got.Import, Off: true, Titles: 3, Read: 3, Waits: 3, WaitsFor: []string{"Real-Debrid"}, NoAdds: !on}); !reflect.DeepEqual(got, want) {
			t.Errorf("%+v, want %+v", got, want)
		}
	}
}

// Once a server was read it is not needed any more: with the connection switched off, or
// the server gone, there is still the summary, by the numbers of its profiles, and the
// import can be confirmed and ended. Without its connection it ends.
func TestArrImportWithoutItsServer(t *testing.T) {
	a := setupTestAppOwnerWith(t, Options{})
	row := config.ArrIntegration{ID: "films", Kind: "radarr", URL: "http://127.0.0.1:1", APIKey: "key"}
	connection := func(off bool) {
		t.Helper()
		row.Disabled = off
		if err := a.cfg.Update(func(c *config.Config) error {
			c.Keep.Enabled, c.ArrIntegrations = true, []config.ArrIntegration{row}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func() {
		t.Helper()
		if _, err := a.db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,title_key,by_id,step,arr_profile,detail,created_at) VALUES('films',7,?,1,?,4,'{"name":"A","on":true,"unsaid":true}',?)`, core.MovieKey(70), keep.ImportReady, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(method, path, body string, code int) (got arrImportDTO) {
		t.Helper()
		w := doAdminAPI(t, a, method, "/api/arr-integrations/films"+path, body)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		return got
	}
	for _, off := range []bool{false, true} {
		connection(off)
		read()
		got := ask("GET", "/keep", "", 200)
		got.Choices = nil
		if want := (arrImportDTO{State: "ready", Import: got.Import, NoAdds: true, Titles: 1, Read: 1, Films: 1, HistoryCut: true, Profiles: []arrImportProfile{{ID: 4, Titles: 1}}}); !reflect.DeepEqual(got, want) {
			t.Errorf("off %t: %+v, want %+v", off, got, want)
		}
		ask("POST", "/keep", "", map[bool]int{false: 502, true: 404}[off])
		if got := ask("POST", "/keep/confirm", `{}`, 200); got.State != "running" {
			t.Errorf("off %t: confirmed %+v", off, got)
		}
		if got := ask("DELETE", "/keep", "", 200); got.State != "none" {
			t.Errorf("off %t: ended %+v", off, got)
		}
	}
	read()
	ask("DELETE", "", "", 200)
	var left int
	if err := a.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_imports`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d left without its connection, %v", left, err)
	}
	ask("GET", "/keep", "", 404)
}

// arrImportAnswer is what a household with two versions reads of a server for the second one;
// web/src/test/arr-keep.test.tsx has the page show it.
const arrImportAnswer = `{"state":"ready","import":%d,"titles":4,"read":4,"noAdds":true,"version":"v_1","versions":[{"id":"household"},{"id":"v_1","name":"Phones","profile":"Small"}],"parts":1,"partEpisodes":8,"partAdded":1,"partsOf":[{"name":"Long Ferry","year":2018,"why":"part","of":7},{"name":"Paper Lighthouse","year":2015,"why":"if-missing","of":1}],"ifFound":1,"added":2,"switchedOff":1,"films":0,"shows":2,"unmonitored":1,"idle":0,"kept":0,"unrecognized":0,"episodes":1,"files":0,"disk":0,"unwanted":1,"unknown":0}`

// A person names the version that a server is read for, by the id the settings give it. With
// one version there is nothing to name, and nothing is said of any.
func TestArrImportVersions(t *testing.T) {
	a := setupTestAppOwnerWith(t, Options{})
	servers := &serversOf{Cluster: a.cluster, nodes: []cluster.Node{{ID: "old", Live: true, Migrations: map[string]int{"keep": keep.ImportedStep}}}}
	a.cluster = servers
	sonarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/qualityprofile" {
			t.Error("it asks for profiles that nobody can choose from")
		}
		fmt.Fprint(w, `[{"id":7,"title":"Signal","tvdbId":5,"monitored":true,"qualityProfileId":4,"path":"/tv/Signal","seasons":[{"seasonNumber":1,"monitored":true}],"statistics":{"episodeFileCount":0}}]`)
	}))
	t.Cleanup(sonarr.Close)
	household := func(further ...config.KeepVersion) {
		t.Helper()
		if err := a.cfg.Update(func(c *config.Config) error {
			small := c.Quality.Profiles[0]
			if small.Name = "Small"; !slices.ContainsFunc(c.Quality.Profiles, func(q core.QualityProfile) bool { return q.Name == "Small" }) {
				c.Quality.Profiles = append(c.Quality.Profiles, small)
			}
			c.Keep.Enabled, c.Keep.Versions = true, further
			c.ArrIntegrations = []config.ArrIntegration{{ID: "tv", Kind: "sonarr", URL: sonarr.URL, APIKey: "key"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(method, path, body string, code int) string {
		t.Helper()
		w := doAdminAPI(t, a, method, "/api/arr-integrations/tv/keep"+path, body)
		if w.Code != code {
			t.Fatalf("%s %s %s: %d %s", method, path, body, w.Code, w.Body)
		}
		return strings.TrimSpace(w.Body.String())
	}
	refused := func(path, body, why string) {
		t.Helper()
		if got := ask("POST", path, body, 409); !strings.Contains(got, `"`+why+`"`) {
			t.Errorf("%s %s: %s, want %s", path, body, got, why)
		}
	}
	stored := func() (version string, whole bool) {
		t.Helper()
		if err := a.db.QueryRowContext(t.Context(), `SELECT version,whole FROM keep_imports`).Scan(&version, &whole); err != nil {
			t.Fatal(err)
		}
		return version, whole
	}

	household()
	if got := ask("GET", "", "", 200); strings.Contains(got, "ersion") {
		t.Errorf("with one version: %s", got)
	}
	servers.nodes[0].Migrations["keep"] = keep.ImportedStep - 1
	refused("", "{}", "older_server")
	servers.nodes[0].Migrations["keep"] = keep.ImportedStep
	for _, body := range []string{"", "{}"} {
		got := ask("POST", "", body, 200)
		if version, _ := stored(); version != "" || strings.Contains(got, "ersion") {
			t.Errorf("%q: %q, %s", body, version, got)
		}
	}
	refused("", `{"version":"v_1"}`, "import_version")

	phones := config.KeepVersion{ID: "v_1", Name: "Phones", Profile: "Small"}
	household(phones)
	servers.nodes[0].Migrations["keep"] = keep.ImportedStep - 1
	for _, version := range []string{"household", "v_1"} {
		refused("", `{"version":"`+version+`"}`, "older_server")
	}
	servers.nodes[0].Migrations["keep"] = keep.ImportedStep
	for _, version := range []string{"v_2", "auto", "Phones", " v_1"} {
		refused("", `{"version":"`+version+`"}`, "import_version")
	}
	ask("POST", "", `{"version":1}`, 400)
	ask("POST", "", `{"versions":["v_1"]}`, 400)
	if version, _ := stored(); version != "" {
		t.Errorf("what was refused changed it to %q", version)
	}
	for sent, want := range map[string]string{"household": keep.AutoSlot, "v_1": "v_1"} {
		var got arrImportDTO
		if err := json.Unmarshal([]byte(ask("POST", "", `{"version":"`+sent+`"}`, 200)), &got); err != nil {
			t.Fatal(err)
		}
		if version, _ := stored(); version != want || got.Version != sent || got.State != "reading" || !slices.Equal(got.Versions, []arrImportVersion{{ID: "household"}, {ID: "v_1", Name: "Phones", Profile: "Small"}}) {
			t.Errorf("%s: %q, %+v", sent, version, got)
		}
	}

	// As the leader leaves it once all is read; Keep's own does not run here.
	read := func() {
		t.Helper()
		if _, err := a.db.ExecContext(t.Context(), `DELETE FROM keep_imports`); err != nil {
			t.Fatal(err)
		}
		for n, detail := range []string{`{"name":"Signal","show":true,"on":true,"episodes":[{"tvdb":1,"s":1,"e":1,"on":true}]}`,
			`{"name":"Lantern Street","show":true,"on":true,"beside":{"added":2},"episodes":[{"tvdb":3,"s":1,"e":1,"on":true,"off":true}]}`,
			`{"name":"Paper Lighthouse","year":2015,"show":true,"beside":{},"copies":[{"file":1,"hash":"` + strings.Repeat("a", 40) + `"}],"episodes":[{"tvdb":2,"s":1,"e":1,"file":1,"was":true,"out":true}]}`,
			`{"name":"Long Ferry","year":2018,"show":true,"on":true,"beside":{"lacks":8,"searched":6,"added":1}}`} {
			if _, err := a.db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,title_key,by_id,step,arr_profile,version,detail,created_at) VALUES('tv',?,?,1,?,4,'v_1',?,?)`, n, core.ShowKey(int64(70+n)), keep.ImportReady, detail, time.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
	}
	read()
	var first int64
	if err := a.db.QueryRowContext(t.Context(), `SELECT MIN(id) FROM keep_imports`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if got, want := ask("GET", "", "", 200), fmt.Sprintf(arrImportAnswer, first); got != want {
		t.Errorf("%s\nwant\n%s", got, want)
	}
	// One of its episodes is only on a disk: it is searched for if the person says so.
	if _, err := a.db.ExecContext(t.Context(), `UPDATE keep_imports SET detail=? WHERE item=0`, `{"name":"Signal","show":true,"on":true,"beside":{},"copies":[{"file":9}],"episodes":[{"tvdb":1,"s":1,"e":1,"on":true,"file":9,"out":true}]}`); err != nil {
		t.Fatal(err)
	}
	for query, added := range map[string]string{"": `"added":2`, "?disk=false": `"added":2`, "?disk=true": `"added":3`} {
		if got := ask("GET", query, "", 200); !strings.Contains(got, added+",") || !strings.Contains(got, `"disk":1,`) {
			t.Errorf("%q: %s, want %s", query, got, added)
		}
	}
	household()
	refused("/confirm", `{}`, "import_version")
	household(phones)
	servers.nodes[0].Migrations["keep"] = keep.ImportedStep - 1
	refused("/confirm", `{}`, "older_server")
	if got := ask("GET", "", "", 200); !strings.Contains(got, `"olderServer":true`) {
		t.Errorf("beside an older server: %s", got)
	}
	servers.nodes[0].Migrations["keep"] = keep.ImportedStep
	for body, want := range map[string]bool{`{}`: false, `{"whole":true}`: true} {
		read()
		if got := ask("POST", "/confirm", body, 200); !strings.Contains(got, `"state":"running"`) || !strings.Contains(got, `"version":"v_1"`) {
			t.Errorf("%s: %s", body, got)
		}
		var whole int
		if err := a.db.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(whole),0) FROM keep_imports`).Scan(&whole); err != nil || (whole == 4) != want || whole%4 != 0 {
			t.Errorf("%s: %d are whole, %v", body, whole, err)
		}
		ask("DELETE", "", "", 200)
	}
}

// A profile is proposed by its name only if that is the only one it can be.
func TestImportProfileByItsName(t *testing.T) {
	for _, tc := range []struct {
		here []string
		name string
		want string
	}{
		{[]string{"Any", "HD-1080p"}, "HD-1080p", "HD-1080p"},
		{[]string{"Any"}, "HD-1080p", ""},
		{[]string{"HD-1080p", "HD-1080p (2)"}, "HD-1080p", ""},
		{[]string{"HD-1080p (3)", "HD-1080p"}, "HD-1080p", ""},
		{[]string{"HD-1080p (2)"}, "HD-1080p", ""},
		{[]string{"HD-1080p", "HD-1080p (2)"}, "HD-1080p (2)", "HD-1080p (2)"},
		{[]string{"HD-1080p", "HD-1080p (old)", "HD-1080p x (2)"}, "HD-1080p", "HD-1080p"},
		{[]string{"", " (2)"}, "", ""},
		{[]string{"Any", ""}, "", ""},
	} {
		var profiles []core.QualityProfile
		for _, name := range tc.here {
			profiles = append(profiles, core.QualityProfile{Name: name})
		}
		if got := profileCalled(profiles, tc.name); got != tc.want {
			t.Errorf("%q of %q: %q, want %q", tc.name, tc.here, got, tc.want)
		}
	}
}

// The way of a film from a Radarr to Play on this server's own wiring: a person has it
// read, sees what there is and confirms; its torrent is found on the account and bound
// though it is below what the profile looks for, and Play plays it. The account is asked
// for nothing that changes it, and no indexer for anything before that.
func TestArrImport(t *testing.T) {
	ctx, out := t.Context(), time.Now().UTC().AddDate(-2, 0, 0)
	hash := "77ab" + strings.Repeat("0d", 18) // no other test's
	account := &oneTorrent{name: fmt.Sprintf("Glass.Harbour.%d.720p.WEB-DL.DDP5.1.H.264-GRP", out.Year()), hash: hash, selected: true}
	provider := httptest.NewServer(account)
	t.Cleanup(provider.Close)
	var playing atomic.Bool
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Get("t") != "caps" && !playing.Load() && (q.Get("q") != "" || q.Get("t") != "search") {
			t.Errorf("a search for %s", r.URL.RawQuery)
		}
		fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q"/></searching><categories><category id="2000" name="Movies"/></categories></caps>`)
	}))
	t.Cleanup(indexer.Close)
	var mu sync.Mutex
	var wrote []string
	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			mu.Lock()
			wrote = append(wrote, r.Method+" "+r.URL.Path)
			mu.Unlock()
		}
		switch r.URL.Path {
		case "/api/v3/movie":
			fmt.Fprint(w, `[{"id":7,"title":"Glass Harbour","year":2024,"tmdbId":77,"monitored":true,"qualityProfileId":4,"path":"/films/Glass Harbour","hasFile":true,"movieFileId":3,"movieFile":{"id":3,"path":"/films/Glass Harbour/a.mkv","relativePath":"a.mkv","size":6000000000}},
 {"id":8,"title":"Nobody Knows","year":2020,"tmdbId":0,"monitored":true,"qualityProfileId":5,"path":"/films/Nobody Knows","hasFile":false,"movieFileId":0},
 {"id":9,"title":"Not Wanted","year":2020,"tmdbId":79,"monitored":false,"qualityProfileId":5,"path":"/films/Not Wanted","hasFile":false,"movieFileId":0}]`)
		case "/api/v3/history":
			fmt.Fprintf(w, `{"page":1,"pageSize":1000,"sortKey":"date","sortDirection":"descending","totalRecords":1,"records":[{"id":1,"movieId":7,"eventType":"downloadFolderImported","date":"2026-01-02T10:00:00Z","downloadId":%q,"sourceTitle":%q,"data":{"fileId":"3","droppedPath":"/downloads/x/a.mkv","importedPath":"/films/Glass Harbour/a.mkv","size":"6000000000"}}]}`, strings.ToUpper(hash), account.name)
		case "/api/v3/qualityprofile":
			fmt.Fprint(w, `[{"id":4,"name":"4K"},{"id":5,"name":"Another"}]`)
		case "/api/v3/rootfolder", "/api/v3/tag", "/api/v3/collection":
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(radarr.Close)

	a := setupTestAppOwnerWith(t, Options{debridProviderOptions: debrid.ProviderOptions{BaseURL: provider.URL, HTTPClient: provider.Client(), PollInterval: time.Millisecond}})
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Debrid.CachedOnly = false
		c.Debrid.Providers = []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "test-key-123", Enabled: true}}
		c.Indexers = []config.Indexer{{ID: "feed", Name: "Feed", Protocol: "torrent", URL: indexer.URL, APIKey: "test-key", Enabled: true}}
		c.ArrIntegrations = []config.ArrIntegration{{ID: "films", Kind: "radarr", Name: "Films", URL: radarr.URL, APIKey: "key"}, {ID: "off", Kind: "radarr", URL: radarr.URL, APIKey: "key", Disabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.debrid.UpdateConfig(a.cfg.Get().Debrid)
	a.indexers.ApplyConfig(*a.cfg.Get())
	title := core.Title{Key: core.MovieKey(77), Type: core.TypeMovie, Title: "Glass Harbour", Year: out.Year(), IDs: core.IDs{TMDB: 77}, Released: out, Runtime: 110 * time.Minute}
	if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
		t.Fatal(err)
	}
	ask := func(method, path, body string, code int) (got arrImportDTO) {
		t.Helper()
		w := doAdminAPI(t, a, method, "/api/arr-integrations/"+path, body)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		return got
	}
	found := 0
	for _, route := range a.adminRoutes.Routes() {
		if strings.HasPrefix(route.Pattern, "/api/arr-integrations/{connection}/keep") {
			found++
			if (admins.Role{FullAccess: true}).Allows(route.Method, route.Pattern) {
				t.Errorf("%s %s admits a delegated administrator", route.Method, route.Pattern)
			}
		}
	}
	if found < 4 {
		t.Errorf("%d routes", found)
	}
	if got := ask("GET", "off/keep", "", 200); got.State != "none" { // an import from it can go on
		t.Errorf("%+v", got)
	}
	ask("GET", "none/keep", "", 404)
	if err := a.cfg.Update(func(c *config.Config) error { c.Keep.Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	ask("POST", "films/keep", "", 409)
	if got := ask("GET", "films/keep", "", 200); got.State != "none" || !got.Off {
		t.Fatalf("%+v", got)
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.Keep.Enabled = true; return nil }); err != nil {
		t.Fatal(err)
	}
	ask("POST", "off/keep", "", 404)
	ask("POST", "films/keep/confirm", `{}`, 404)
	if got := ask("POST", "films/keep", "", 200); got.State != "reading" || got.Titles != 3 || got.Read != 1 {
		t.Fatalf("%+v", got)
	}
	ask("POST", "films/keep/confirm", `{}`, 409)

	run, stop := context.WithCancel(ctx)
	var loops sync.WaitGroup
	loops.Go(func() { a.keepRunner.Run(run) })
	loops.Go(func() { a.keptRecord()(run) })
	defer func() { stop(); loops.Wait() }()
	until := func(state string) (got arrImportDTO) {
		t.Helper()
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if got = ask("GET", "films/keep", "", 200); got.State == state {
				return got
			}
		}
		t.Fatalf("never %s: %+v", state, got)
		return got
	}
	got := until("ready")
	want := arrImportDTO{State: "ready", Import: got.Import, Titles: 3, Read: 3, Films: 1, Idle: 1, Unrecognized: 1, Files: 1, Profiles: []arrImportProfile{{ID: 4, Name: "4K", Titles: 1, Profile: "4K"}}, Unknown: 1, LeftOut: []arrImportLeftOut{{Name: "Nobody Knows", Year: 2020, Why: "unknown"}}}
	if !slices.Contains(got.Choices, "4K") || got.Off {
		t.Errorf("choices %v, off %t", got.Choices, got.Off)
	}
	got.Choices = nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	ask("POST", "films/keep/confirm", `{"profiles":{"4":"Not There"}}`, 400)
	ask("POST", "films/keep/confirm", fmt.Sprintf(`{"profiles":{"4":"4K"},"import":%d}`, got.Import+1), 409) // another one than is there
	if got := ask("POST", "films/keep/confirm", `{"profiles":{"4":"4K"}}`, 200); got.State != "running" && got.State != "none" {
		t.Fatalf("%+v", got)
	}
	until("none")
	kept, owner := a.keptService(), keep.Principal{Owner: true, ID: 1}
	page, err := kept.List(ctx, owner, 0, 5, keep.Evidence{Configured: kept.Configured()})
	if err != nil || len(page.Keeps) != 1 || page.Keeps[0].Profile != "4K" || page.Keeps[0].Rows[0].State.Kind != keep.Ready {
		t.Fatalf("%+v, %v", page, err)
	}

	stored, err := a.catalog.Get(ctx, title.Key)
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if len(a.keepMirror.LookupAll(title.Key, nil)) > 0 {
			break
		}
	}
	playing.Store(true) // which looks further, as the profile says
	res, err := a.resolver.Resolve(core.WithExplicitPlay(ctx), core.ResolveRequest{Title: stored, Client: core.ClientCaps{Product: "Plex Web", MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac", "eac3"}, Containers: []string{"mkv", "mp4"}}})
	if err != nil {
		t.Fatalf("it does not play: %v, kept stage %v", err, a.resolver.KeptPlayStatus())
	}
	if payload, err := debrid.DecodePayload(res.NZB); err != nil || payload.InfoHash != hash || payload.TorrentID != "one" {
		t.Errorf("it plays %+v, %v", payload, err)
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	if len(account.asked) != 0 || len(wrote) != 0 || !slices.Equal(account.surprises, nil) {
		t.Errorf("the account was asked for %v and %v, Radarr for %v", account.asked, account.surprises, wrote)
	}
}

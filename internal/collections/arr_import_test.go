package collections

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// arrServer answers each path (with its query) with one body.
func arrServer(t *testing.T, kind string, answers map[string]string) (row config.ArrIntegration, asked *[]string) {
	t.Helper()
	asked = new([]string)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := strings.TrimPrefix(r.URL.RequestURI(), "/api/v3/")
		*asked = append(*asked, at)
		body, ok := answers[at]
		if !ok || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(s.Close)
	return config.ArrIntegration{Kind: kind, URL: s.URL, APIKey: "key"}, asked
}

const (
	arrHash = "ABCDEF0123456789ABCDEF0123456789ABCDEF01"
	arrUUID = "0b1f4c0e-6d0a-4f0e-9d8f-0a1b2c3d4e5f"
)

func historyPath(page int) string {
	return fmt.Sprintf("history?page=%d&pageSize=1000&sortKey=date&sortDirection=descending&eventType=3", page)
}

// historyPage is a page of the history as both servers write it.
func historyPage(page, total int, records ...string) string {
	return fmt.Sprintf(`{"page":%d,"pageSize":1000,"sortKey":"date","sortDirection":"descending","totalRecords":%d,"records":[%s]}`, page, total, strings.Join(records, ","))
}

func historyRecord(file, download, name string) string {
	id := ""
	if download != "" {
		id = fmt.Sprintf(`"downloadId":%q,`, download)
	}
	return fmt.Sprintf(`{"id":1,"movieId":7,"eventType":"downloadFolderImported","date":"2026-01-02T10:00:00Z",%s"sourceTitle":%q,
 "data":{"fileId":%q,"droppedPath":"/downloads/%s/film.mkv","importedPath":"/films/A Film/a.mkv","downloadClient":"client","downloadClientName":"client","size":"9","releaseGroup":"GRP"}}`, id, name, file, name)
}

func TestArrFilm(t *testing.T) {
	row, asked := arrServer(t, "radarr", map[string]string{"movie": `[
 {"id":7,"title":"A Film","year":2020,"tmdbId":5,"imdbId":"tt5","monitored":true,"qualityProfileId":4,"path":"/films/A Film","hasFile":true,"movieFileId":3,"movieFile":{"id":3,"path":"/films/A Film/a.mkv","relativePath":"a.mkv","size":9,"sceneName":"A.Film.2020-GRP","originalFilePath":"x/a.mkv"}},
 {"id":8,"title":"Another","tmdbId":6,"monitored":false,"path":"/films/Another","hasFile":false,"movieFileId":0}]`})
	got, err := ReadArrTitles(t.Context(), row)
	if err != nil || len(got) != 2 || len(*asked) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if f := got[0].Film(); f == nil || *f != (ArrCopy{FileID: 3, Path: "/films/A Film/a.mkv", Size: 9, Name: "A.Film.2020-GRP"}) {
		t.Errorf("film's file: %+v", f)
	}
	if !got[0].Monitored || got[0].TMDB != 5 || got[0].QualityProfileID != 4 || got[1].Monitored || got[1].Film() != nil {
		t.Errorf("read %+v", got)
	}
}

// A show has all its episodes, each with its flag; those in one file share the copy.
func TestArrShow(t *testing.T) {
	answers := map[string]string{
		"episode?seriesId=4": `[{"id":11,"tvdbId":101,"seasonNumber":1,"episodeNumber":1,"airDate":"2020-01-02","airDateUtc":"2020-01-03T02:00:00Z","monitored":true,"hasFile":true,"episodeFileId":21},
 {"id":12,"tvdbId":102,"seasonNumber":1,"episodeNumber":2,"monitored":false,"hasFile":true,"episodeFileId":21},
 {"id":13,"tvdbId":103,"seasonNumber":1,"episodeNumber":3,"monitored":true,"hasFile":false,"episodeFileId":0}]`,
		"episodefile?seriesId=4": `[{"id":21,"seriesId":4,"seasonNumber":1,"relativePath":"Season 1/one.mkv","size":50}]`,
	}
	row, asked := arrServer(t, "sonarr", answers)
	show := ArrTitle{ID: 4, Path: "/shows/A"}
	got, err := ReadArrShow(t.Context(), row, show)
	file := &ArrCopy{FileID: 21, Path: "/shows/A/Season 1/one.mkv", Size: 50}
	want := []ArrShowEpisode{
		{TVDB: 101, Season: 1, Number: 1, AirDate: "2020-01-02", Monitored: true, Copy: file},
		{TVDB: 102, Season: 1, Number: 2, Copy: file},
		{TVDB: 103, Season: 1, Number: 3, Monitored: true},
	}
	if err != nil || !reflect.DeepEqual(got, want) || got[0].Copy != got[1].Copy {
		t.Fatalf("got %+v, %v", got, err)
	}
	// Without a file nothing but the episodes is asked for.
	answers["episode?seriesId=4"], *asked = `[{"id":13,"seasonNumber":1,"episodeNumber":3,"monitored":true}]`, nil
	if got, err = ReadArrShow(t.Context(), row, show); err != nil || len(got) != 1 || len(*asked) != 1 {
		t.Fatalf("got %+v, %v after %v", got, err, *asked)
	}
	// A file that is not listed leaves the show unread; one without episodes is read.
	answers["episode?seriesId=4"] = `[{"id":13,"seasonNumber":1,"episodeNumber":3,"episodeFileId":99}]`
	if _, err = ReadArrShow(t.Context(), row, show); err == nil {
		t.Fatal("an episode whose file is unknown was taken")
	}
	answers["episode?seriesId=4"] = `[]`
	if got, err = ReadArrShow(t.Context(), row, show); err != nil || len(got) != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// How a file came in goes by its id, not by the title's newest record.
func TestArrCameIn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scene   string
		records []string
		want    ArrCopy
	}{
		{"a torrent", "Scene", []string{historyRecord("3", arrHash, "A.Film-GRP")}, ArrCopy{Name: "Scene", Hash: strings.ToLower(arrHash), From: "/downloads/A.Film-GRP/film.mkv"}},
		{"no scene name", "", []string{historyRecord("3", arrHash, "A.Film-GRP")}, ArrCopy{Name: "A.Film-GRP", Hash: strings.ToLower(arrHash), From: "/downloads/A.Film-GRP/film.mkv"}},
		{"a newer record of another file", "", []string{historyRecord("4", arrUUID, "new"), historyRecord("3", arrHash, "old")}, ArrCopy{Name: "old", Hash: strings.ToLower(arrHash), From: "/downloads/old/film.mkv"}},
		{"the newest of its own", "", []string{historyRecord("3", arrUUID, "new"), historyRecord("3", arrHash, "old")}, ArrCopy{Name: "new", Other: true, From: "/downloads/new/film.mkv"}},
		{"a torrent client that names none", "", []string{strings.Replace(historyRecord("3", "Blackhole_film_1", "A.Film-GRP"), `"downloadClient":"client"`, `"downloadClient":"Torrent Blackhole"`, 1)}, ArrCopy{Name: "A.Film-GRP", From: "/downloads/A.Film-GRP/film.mkv"}},
		{"a client for both, by its name", "", []string{strings.Replace(historyRecord("3", "x:dbid_4", "post"), `"downloadClient":"client"`, `"downloadClient":"Download Station"`, 1)}, ArrCopy{Name: "post", Other: true, From: "/downloads/post/film.mkv"}},
		{"no download id", "", []string{historyRecord("3", "", "A.Film-GRP")}, ArrCopy{Name: "A.Film-GRP", From: "/downloads/A.Film-GRP/film.mkv"}},
		{"40 letters that are no hash", "", []string{historyRecord("3", strings.Repeat("z", 40), "post")}, ArrCopy{Name: "post", Other: true, From: "/downloads/post/film.mkv"}},
		{"another event", "", []string{strings.Replace(historyRecord("3", arrHash, "A.Film-GRP"), "downloadFolderImported", "grabbed", 1)}, ArrCopy{}},
		{"beside one that cannot be read", "", []string{`{"eventType":7}`, `"no"`, historyRecord("3", arrHash, "A.Film-GRP")}, ArrCopy{Name: "A.Film-GRP", Hash: strings.ToLower(arrHash), From: "/downloads/A.Film-GRP/film.mkv"}},
		{"its file's id is a number", "", []string{strings.Replace(historyRecord("3", arrHash, "A.Film-GRP"), `"fileId":"3"`, `"fileId":3`, 1)}, ArrCopy{Name: "A.Film-GRP", Hash: strings.ToLower(arrHash), From: "/downloads/A.Film-GRP/film.mkv"}},
		{"no record", "", []string{historyRecord("4", arrHash, "other")}, ArrCopy{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row, _ := arrServer(t, "radarr", map[string]string{historyPath(1): historyPage(1, len(tc.records), tc.records...)})
			came, whole, err := ReadArrImports(t.Context(), row, map[int]bool{3: true})
			if err != nil || !whole {
				t.Fatal(whole, err)
			}
			got := ArrCopy{Name: tc.scene}
			if from, ok := came[3]; ok {
				got.Came(from)
			}
			if got != tc.want {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// The history is read page by page until every file has its record, and never whole
// without need.
func TestArrHistoryPages(t *testing.T) {
	answers := map[string]string{
		historyPath(1): historyPage(1, 3, historyRecord("1", arrHash, "one")),
		historyPath(2): historyPage(2, 3, historyRecord("2", arrHash, "two")),
		historyPath(3): historyPage(3, 3, historyRecord("3", arrHash, "three")),
	}
	for _, tc := range []struct {
		files map[int]bool
		pages int
	}{
		{nil, 0},
		{map[int]bool{1: true}, 1},
		{map[int]bool{1: true, 2: true}, 2},
		{map[int]bool{1: true, 9: true}, 3}, // 9 has no record: to the end, and no further
	} {
		row, asked := arrServer(t, "sonarr", answers)
		got, whole, err := ReadArrImports(t.Context(), row, tc.files)
		if err != nil || !whole || len(*asked) != tc.pages {
			t.Errorf("%v: %d pages, %v, %t, %v", tc.files, len(*asked), got, whole, err)
		}
	}
	// A page that fails is asked for three times, and what was read before it stays.
	pause := arrHistoryPause
	arrHistoryPause = time.Millisecond
	t.Cleanup(func() { arrHistoryPause = pause })
	without := maps.Clone(answers)
	delete(without, historyPath(2))
	row, asked := arrServer(t, "sonarr", without)
	got, whole, err := ReadArrImports(t.Context(), row, map[int]bool{1: true, 3: true})
	if err != nil || whole || len(got) != 1 || got[1].SourceTitle != "one" || len(*asked) != 4 {
		t.Errorf("without the second page: %v, %t, %v, asked for %v", got, whole, err, *asked)
	}
	for _, bad := range []string{`{}`, `{"records":null}`, `[]`, `no`} {
		row, _ := arrServer(t, "sonarr", map[string]string{historyPath(1): bad})
		if _, whole, err := ReadArrImports(t.Context(), row, map[int]bool{1: true}); err != nil || whole {
			t.Errorf("%s was taken for a history", bad)
		}
	}
}

// Which title one there is: by its ids alone, for a show Sonarr's first. That there is none
// is only said if every id was answered.
func TestResolveArrTitle(t *testing.T) {
	known, down := newLongListFixture(t, 1, 0), newLongListFixture(t, 1, 0)
	down.tmdb.down = true
	for _, f := range []*longListFixture{known, down} {
		for _, x := range []core.Title{
			{Key: core.ShowKey(501), Type: core.TypeShow, Title: "By TVDB", IDs: core.IDs{TMDB: 501, TVDB: 91, IMDB: "tt501"}},
			{Key: core.ShowKey(502), Type: core.TypeShow, Title: "By TMDB", IDs: core.IDs{TMDB: 502, TVDB: 92, IMDB: "tt502"}},
			{Key: core.MovieKey(503), Type: core.TypeMovie, Title: "A Film", IDs: core.IDs{TMDB: 503, IMDB: "tt503"}},
			{Key: core.MovieKey(504), Type: core.TypeMovie, Title: "Another", IDs: core.IDs{TMDB: 504, IMDB: "tt504"}},
		} {
			x.Year, x.Released = 2000, time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
			if err := f.cat.UpsertCollectionTitles(t.Context(), []core.Title{x}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name string
		show bool
		ids  core.IDs
		want core.RatingKey
	}{
		{"a show by its TVDB id first", true, core.IDs{TVDB: 91, TMDB: 502, IMDB: "tt502"}, core.ShowKey(501)},
		{"then its TMDB id", true, core.IDs{TMDB: 502, IMDB: "tt501"}, core.ShowKey(502)},
		{"then its IMDb id", true, core.IDs{IMDB: "tt501"}, core.ShowKey(501)},
		{"a film by its TMDB id first", false, core.IDs{TMDB: 503, IMDB: "tt504"}, core.MovieKey(503)},
		{"then its IMDb id, a TVDB id of a film counts for nothing", false, core.IDs{IMDB: "tt504", TVDB: 91}, core.MovieKey(504)},
		{"no id", false, core.IDs{}, 0},
		{"a film nobody knows", false, core.IDs{TMDB: 7700005, IMDB: "tt7700005"}, 0},
		{"a show nobody knows", true, core.IDs{TVDB: 7700006, IMDB: "tt7700006"}, 0},
	} {
		for _, f := range []*longListFixture{known, down} {
			got, err := f.svc.ResolveArrTitle(t.Context(), tc.show, tc.ids)
			// Without an id there is nothing to ask, and none is there for certain.
			certain := !f.tmdb.down || tc.ids == (core.IDs{})
			if got != tc.want || (err == nil) != (tc.want != 0) || tc.want == 0 && errors.Is(err, core.ErrNotFound) != certain {
				t.Errorf("%s, TMDB down %v: %d, %v", tc.name, f.tmdb.down, got, err)
			}
		}
	}
	// By the next id it can be another title: it is asked if there is none by the first,
	// and not if nobody says so.
	ids := core.IDs{TVDB: 7700006, TMDB: 502}
	if got, err := known.svc.ResolveArrTitle(t.Context(), true, ids); got != core.ShowKey(502) || err != nil {
		t.Errorf("none by its first id: %d, %v", got, err)
	}
	if got, err := down.svc.ResolveArrTitle(t.Context(), true, ids); got != 0 || !errors.Is(err, core.ErrSourceUnavailable) {
		t.Errorf("no answer by its first id: %d, %v", got, err)
	}
}

func grabRecord(download, guid string) string {
	return fmt.Sprintf(`{"id":1,"episodeId":7,"eventType":"grabbed","date":"2026-01-01T10:00:00Z","downloadId":%q,"sourceTitle":"x","data":{"indexer":"News","nzbInfoUrl":"https://news.example/details/%s","guid":%q}}`, download, guid, guid)
}

// What a server grabbed is told by its own records of that, each download by its newest one, and
// the history is read no further than to the last of them.
func TestArrGrabs(t *testing.T) {
	pause := arrHistoryPause
	arrHistoryPause = time.Millisecond
	t.Cleanup(func() { arrHistoryPause = pause })
	path := func(page int) string { return strings.Replace(historyPath(page), "eventType=3", "eventType=1", 1) }
	answers := map[string]string{
		path(1): historyPage(1, 9, grabRecord("one", "a"), grabRecord("one", "a"), grabRecord("else", "b"), `{"eventType":"grabbed","downloadId":"two"}`),
		path(2): historyPage(2, 9, grabRecord("one", "older"), grabRecord("two", "c")),
		path(3): historyPage(3, 9, strings.Replace(grabRecord("ferry", ""), `"guid"`, `"protocol":"2","guid"`, 1), grabRecord("three", "d"), grabRecord("four", "e"), grabRecord("five", "f")),
	}
	page := func(ids ...string) (out []ArrGrab) {
		for i := 0; i < len(ids); i += 2 {
			out = append(out, ArrGrab{ids[i], ids[i+1], "https://news.example/details/" + ids[i+1], map[bool]string{true: ArrTorrent}[ids[i] == "ferry"]})
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		of    []string
		drop  int // a page that cannot be read
		want  [][]ArrGrab
		pages int
	}{
		{"all are found", []string{"one", "two"}, 0, [][]ArrGrab{page("one", "a"), page("two", "c")}, 2},
		{"one has no record", []string{"one", "nobody"}, 0, [][]ArrGrab{page("one", "a")}, 3},
		{"a page is missing", []string{"one", "two"}, 2, [][]ArrGrab{page("one", "a")}, 4},
		{"a torrent of a client with ids of its own", []string{"ferry"}, 0, [][]ArrGrab{page("ferry", "")}, 3},
		{"nothing to ask for", nil, 0, nil, 0},
	} {
		has, downloads := maps.Clone(answers), map[string]bool{}
		if tc.drop > 0 {
			delete(has, path(tc.drop))
		}
		for _, id := range tc.of {
			downloads[id] = true
		}
		row, asked := arrServer(t, "sonarr", has)
		var got [][]ArrGrab
		err := ReadArrGrabs(t.Context(), row, downloads, func(g []ArrGrab) error { got = append(got, g); return nil })
		if err != nil || !slices.EqualFunc(got, tc.want, slices.Equal) || len(*asked) != tc.pages {
			t.Errorf("%s: %v, %v, asked for %q", tc.name, got, err, *asked)
		}
	}
	down := errors.New("down")
	row, _ := arrServer(t, "sonarr", answers)
	if err := ReadArrGrabs(t.Context(), row, map[string]bool{"one": true}, func([]ArrGrab) error { return down }); err != down {
		t.Errorf("what is known cannot be read: %v", err)
	}
}

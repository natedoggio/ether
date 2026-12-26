package collections

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// listAnswers are the answers of a service to the reads of one list, in order; the last
// one stays.
type listAnswers struct {
	header map[string]string
	pages  []string
	asked  int
}

func (l *listAnswers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for name, value := range l.header {
		w.Header().Set(name, value)
	}
	fmt.Fprint(w, l.pages[min(l.asked, len(l.pages)-1)])
	l.asked++
}

// What every reader of a list knows of it once it stops: that it was read to its end, with
// titles or none, that it goes on after what Ether reads, that it answered with nothing
// although nothing says it is empty, or that it was cut off.
func TestWhatIsKnownOfAList(t *testing.T) {
	const whole, empty, goesOn, gaps, some, silent, useless, unsure = "whole", "empty", "goes on", "gaps", "some", "silent", "useless", "unsure"
	type header = map[string]string
	trakt := func(ids ...int) string {
		var items []string
		for _, id := range ids {
			items = append(items, fmt.Sprintf(`{"type":"movie","movie":{"title":"Film %d","ids":{"tmdb":%d}}}`, id, 700000+id))
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	tmdbPage := func(more string, ids ...int) string {
		var items []string
		for _, id := range ids {
			items = append(items, fmt.Sprintf(`{"id":%d,"media_type":"movie"}`, 700000+id))
		}
		return `{"page":1,"results":[` + strings.Join(items, ",") + `]` + more + `}`
	}
	mdb := func(ids ...int) string {
		var items []string
		for _, id := range ids {
			items = append(items, fmt.Sprintf(`{"tmdb_id":%d,"title":"Film %d","mediatype":"movie"}`, 700000+id, id))
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	anilist := func(more bool, media ...string) string {
		lists := ""
		if len(media) > 0 {
			lists = `{"name":"All","entries":[{"media":` + strings.Join(media, `},{"media":`) + `}]}`
		}
		return fmt.Sprintf(`{"data":{"MediaListCollection":{"hasNextChunk":%t,"lists":[%s]}}}`, more, lists)
	}
	letterboxd := func(next string, films ...int) string {
		page := `<html><head><meta property="og:url" content="https://letterboxd.com/alice/list/long/"></head>`
		for _, n := range films {
			page += fmt.Sprintf(`<div class="react-component" data-item-name="Film %d (2000)" data-item-slug="film-%d"></div>`, n, n)
		}
		if next != "" {
			page += `<a class="next" href="/alice/list/long/page/` + next + `/">Older</a>`
		}
		return page + `</html>`
	}
	const film, other = `{"id":1,"format":"MOVIE","title":{"english":"Film 1"}}`, `{"id":2,"format":"MOVIE","title":{"english":"Film 2"}}`
	f := newLongListFixture(t, 4, 3)
	matches := f.svc.api.c
	listKind, listURL := "", ""
	for _, tc := range []struct {
		kind, url, name string
		header          header
		pages           []string
		want            string
	}{
		{"traktList", "https://trakt.tv/users/alice/lists/long", "without a count", nil, []string{trakt(1, 2)}, whole},
		{"", "", "all that it counts", header{"X-Pagination-Item-Count": "2"}, []string{trakt(1, 2)}, whole},
		{"", "", "a person alone", nil, []string{`[{"type":"person","person":{"name":"P"}}]`}, empty},
		{"", "", "counts none", header{"X-Pagination-Item-Count": "0", "X-Pagination-Page-Count": "1"}, []string{`[]`}, empty},
		{"", "", "nothing", nil, []string{`[]`}, silent},
		{"", "", "nothing on its one page", header{"X-Pagination-Page-Count": "1"}, []string{`[]`}, unsure},
		{"", "", "fewer than it counts", header{"X-Pagination-Item-Count": "3"}, []string{trakt(1, 2)}, gaps},
		{"", "", "none of those that it counts", header{"X-Pagination-Item-Count": "3"}, []string{`[]`}, unsure},
		{"", "", "nothing on the first of two pages", header{"X-Pagination-Page-Count": "2"}, []string{`[]`}, unsure},
		{"", "", "nothing on the last page", header{"X-Pagination-Page-Count": "2"}, []string{trakt(1, 2), `[]`}, unsure},
		{"", "", "entries of nothing", nil, []string{`[{}]`}, unsure},
		{"", "", "one of nothing among others", nil, []string{`[null,` + trakt(1)[1:]}, gaps},
		{"", "", "one of nothing, and a person", nil, []string{`[null,{"type":"person","person":{"name":"P"}}]`}, unsure},
		{"", "", "nobody knows any of them", nil, []string{trakt(98, 99)}, useless},
		{"", "", "nobody knows any of them, and it counts more", header{"X-Pagination-Item-Count": "3"}, []string{trakt(98, 99)}, useless},
		{"", "", "more than Ether reads", nil, []string{trakt(1, 2, 3, 4)}, goesOn},

		{"tmdbUserList", "https://www.themoviedb.org/list/5", "without a count", nil, []string{tmdbPage("", 1, 2)}, whole},
		{"", "", "all of two pages", nil, []string{tmdbPage(`,"total_pages":2,"total_results":2`, 1), tmdbPage(`,"total_pages":2,"total_results":2`, 2)}, whole},
		{"", "", "counts none", nil, []string{tmdbPage(`,"total_pages":1,"total_results":0`)}, empty},
		{"", "", "nothing", nil, []string{tmdbPage("")}, silent},
		{"", "", "not even a list", nil, []string{`{}`}, silent},
		{"", "", "the second page of five has nothing", nil, []string{tmdbPage(`,"total_pages":5,"total_results":9`, 1), tmdbPage(`,"total_pages":5,"total_results":9`)}, unsure},
		{"", "", "the same without a count", nil, []string{tmdbPage(`,"total_pages":5`, 1), tmdbPage("")}, unsure},
		{"", "", "the last page has nothing, and it counts more", nil, []string{tmdbPage(`,"total_pages":2,"total_results":3`, 1, 2), tmdbPage(`,"total_pages":2,"total_results":3`)}, gaps},
		{"", "", "the last page has nothing", nil, []string{tmdbPage(`,"total_pages":2`, 1, 2), tmdbPage(`,"total_pages":2`)}, gaps},
		{"", "", "fewer than it counts", nil, []string{tmdbPage(`,"total_pages":1,"total_results":9`, 1)}, gaps},
		{"", "", "none of those that it counts", nil, []string{tmdbPage(`,"total_pages":1,"total_results":9`)}, unsure},
		{"", "", "one of nothing among others", nil, []string{`{"results":[{"id":0},{"id":700001,"media_type":"movie"}],"total_results":2}`}, gaps},
		{"", "", "entries of nothing", nil, []string{`{"results":[{"id":0}],"total_results":1}`}, unsure},
		{"", "", "nobody knows any of them", nil, []string{tmdbPage("", 98, 99)}, useless},
		{"", "", "nobody knows one of them", nil, []string{tmdbPage("", 1, 99)}, some},
		{"", "", "it says of none what it is", nil, []string{`{"results":[{"id":700001},{"id":700002}],"total_results":2}`}, useless},
		{"", "", "it says of one what it is", nil, []string{`{"results":[{"id":700001},{"id":700002,"media_type":"movie"}],"total_results":2}`}, some},

		{"mdblist", "https://mdblist.com/lists/alice/long", "a short page", nil, []string{mdb(1)}, whole},
		{"", "", "a full page, and nothing after it", nil, []string{mdb(1, 2), `[]`}, whole},
		{"", "", "nothing", nil, []string{`[]`}, silent},
		{"", "", "it has more, and nothing after it", header{"X-Has-More": "true"}, []string{mdb(1, 2), `[]`}, unsure},
		{"", "", "it has more, but nothing at all", header{"X-Has-More": "true"}, []string{`[]`}, unsure},
		{"", "", "entries of nothing", nil, []string{`[{"id":0}]`}, unsure},
		{"", "", "nobody knows any of them", nil, []string{mdb(99)}, useless},
		{"", "", "one of nothing among others", nil, []string{`[{},` + mdb(1)[1:], `[]`}, gaps},
		{"", "", "more than Ether reads", nil, []string{mdb(1, 2), mdb(3, 4)}, goesOn},
		{"", "", "a full page of persons before the last", nil, []string{mdb(1, 2), `[{"mediatype":"person","title":"P"},{"mediatype":"person","title":"Q"}]`, `[]`}, whole},
		{"", "", "a full page that came before", nil, []string{mdb(1, 2)}, unsure},

		{"anilistList", "https://anilist.co/user/alice/animelist", "one part", nil, []string{anilist(false, film)}, whole},
		{"", "", "two parts", nil, []string{anilist(true, film), anilist(false, other)}, whole},
		{"", "", "nothing", nil, []string{anilist(false)}, silent},
		{"", "", "the last part has nothing", nil, []string{anilist(true, film), anilist(false)}, gaps},
		{"", "", "a part has nothing, and there is more", nil, []string{anilist(true, film), anilist(true), anilist(false, other)}, unsure},
		{"", "", "entries of nothing", nil, []string{anilist(false, "null")}, unsure},
		{"", "", "nobody knows any of them", nil, []string{anilist(false, `{"id":3,"format":"MOVIE","title":{"english":"Film 99"}}`)}, useless},
		{"", "", "one of nothing among others", nil, []string{anilist(false, film, "null")}, gaps},
		{"", "", "more than Ether reads", nil, []string{anilist(true, film)}, goesOn},

		{"letterboxdList", "https://letterboxd.com/alice/list/long/", "two pages", nil, []string{letterboxd("2", 1), letterboxd("", 2)}, whole},
		{"", "", "nothing", nil, []string{letterboxd("")}, silent},
		{"", "", "the second page has nothing", nil, []string{letterboxd("2", 1), letterboxd("")}, unsure},
		{"", "", "another page", nil, []string{`<html></html>`}, unsure},
		{"", "", "more than Ether reads", nil, []string{letterboxd("2", 1, 2), letterboxd("3", 3, 4)}, goesOn},

		{"stevenlu", "", "titles", nil, []string{`[{"title":"Film 1","tmdb_id":700001}]`}, whole},
		{"", "", "nothing", nil, []string{`[]`}, silent},
		{"", "", "entries of nothing", nil, []string{`[{}]`}, unsure},
		{"", "", "nobody knows any of them", nil, []string{mdb(99)}, useless},
		{"", "", "one of nothing among others", nil, []string{`[{"title":"Film 1","tmdb_id":700001},{}]`}, gaps},
		{"", "", "more than Ether reads", nil, []string{mdb(1, 2, 3, 4)}, goesOn},
	} {
		if tc.kind != "" { // else as in the row above
			listKind, listURL = tc.kind, tc.url
		}
		src := core.CollectionSource{Kind: listKind, URL: listURL}
		t.Run(listKind+" "+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(&listAnswers{header: tc.header, pages: tc.pages})
			defer srv.Close()
			f.svc.api.c, f.svc.web = matches, newWebClient(srv.Client(), "Ether/test", f.svc.now)
			f.svc.bases = ExternalBases{TraktAPI: srv.URL, Letterboxd: srv.URL, MDBList: srv.URL, MDBListAPI: srv.URL, AniListAPI: srv.URL, StevenLu: srv.URL,
				ListMaxItems: 3, MDBListMaxItems: 3, MDBListPageSize: 2}
			f.svc.anime.ids, f.svc.anime.loaded = map[int64]animeIDs{1: {movie: 700001}, 2: {movie: 700002}}, f.now
			if src.Kind == "tmdbUserList" {
				client := tmdb.New("test-key", f.svc.log, tmdb.WithBaseURL(srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
				defer client.Close()
				f.svc.api.c = client
			}
			kind, ok := f.svc.kindRegistry().Lookup(src.Kind)
			if !ok {
				t.Fatal("no such kind")
			}
			if src.Kind == "mdblist" {
				src.URL += "?sort=rank&order=asc" // else the list's own page is asked for that first
			}
			g := &Gather{Ctx: t.Context(), Svc: f.svc, Spec: &core.CollectionSpec{MediaType: MediaMixed, Sources: []core.CollectionSource{src}}, Src: src}
			kind.Gather(g)
			has := len(g.Res.titles)+len(g.Res.keys) > 0
			got := empty
			switch {
			case g.Res.incomplete && g.Res.keepWhy != "":
				got = unsure
			case g.Res.longer && has:
				got = goesOn
			case g.Res.gaps && has:
				got = gaps
			case g.Res.silent && !strings.Contains(strings.Join(g.Res.warnings, ""), "empty"):
				got = useless
			case g.Res.silent:
				got = silent
			case has && strings.Contains(strings.Join(g.Res.warnings, ""), "could not be matched"):
				got = some
			case has:
				got = whole
			}
			if warned := len(g.Res.warnings) == 1 || got == useless && g.Res.gaps && len(g.Res.warnings) == 2; got != tc.want || g.Res.err != nil || warned != (tc.want != whole) || (got == silent || got == empty) && !strings.Contains(g.Res.warnings[0], "empty") {
				t.Errorf("%s: %+v", got, g.Res)
			}
		})
	}
}

// press builds the collection as the button of its page does.
func (f *longListFixture) press(id string) {
	f.t.Helper()
	f.now = f.now.Add(time.Minute)
	if _, err := f.svc.Rebuild(WithPress(f.t.Context()), id); err != nil {
		f.t.Fatal(err)
	}
}

// A list that answers with nothing does not empty its collection by itself, however often,
// and its build stays the last one. A person who rebuilds it believes the answer.
func TestListThatAnswersWithNothingKeepsItsTitles(t *testing.T) {
	for name, src := range longListSources {
		t.Run(name, func(t *testing.T) {
			f := newLongListFixture(t, 20, 0)
			f.lists.films = filmRange(1, 20)
			id := f.create(src)
			f.mustRun(id, true)
			built := f.row(id).lastBuilt
			f.lists.films = nil
			for range 2 {
				if err := f.run(t.Context(), id, true); !errors.Is(err, errIncompleteBuild) || !strings.Contains(err.Error(), "does not say that it is empty") {
					t.Fatalf("built with %v", err)
				}
				f.wantStored(id, filmRange(1, 20))
				if row := f.row(id); !row.lastBuilt.Equal(built) || row.itemCount != 20 || len(row.warnings) != 1 || !strings.Contains(row.warnings[0], "titles of the last build are kept") {
					t.Fatalf("last built %v, %d titles, warnings %v", row.lastBuilt, row.itemCount, row.warnings)
				}
			}
			f.lists.films = filmRange(1, 19)
			f.mustRun(id, true)
			f.wantStored(id, filmRange(1, 19))
			if row := f.row(id); len(row.warnings) != 0 {
				t.Errorf("warnings %v once it answers again", row.warnings)
			}
			f.lists.films = nil
			f.press(id)
			f.wantStored(id, nil)
			f.mustRun(id, true) // what had nothing can have nothing again
			if row := f.row(id); !row.lastBuilt.After(built) || row.itemCount != 0 {
				t.Errorf("last built %v, %d titles", row.lastBuilt, row.itemCount)
			}
			f.lists.films = filmRange(1, 5)
			f.mustRun(id, true)
			f.wantStored(id, filmRange(1, 5))
			f.lists.films, f.now = nil, f.now.Add(time.Minute)
			if errs := f.svc.BulkAction(t.Context(), []string{id}, "rebuild"); errs[0] != nil || f.svc.RunDueRebuilds(t.Context()) != 1 {
				t.Errorf("chosen among several: %v", errs)
			}
			f.wantStored(id, nil)
		})
	}
}

// What a list's own service calls empty is empty. So is what was never built, or not since
// a person chose other lists.
func TestListThatIsEmpty(t *testing.T) {
	f := newLongListFixture(t, 20, 0)
	f.lists.films = filmRange(1, 20)
	id := f.create(longListSources["Trakt"])
	f.mustRun(id, true)
	f.lists.films, f.lists.counts = nil, true
	f.mustRun(id, true)
	f.wantStored(id, nil)

	f.lists.counts = false
	never := f.create(longListSources["Letterboxd"])
	f.mustRun(never, true)
	f.wantStored(never, nil)

	f.lists.films = filmRange(1, 20)
	edited := f.create(longListSources["Trakt"])
	f.mustRun(edited, true)
	sp := f.row(edited).view()
	sp.Sources = []core.CollectionSource{longListSources["Letterboxd"]}
	if _, err := f.svc.UpdateSpec(t.Context(), edited, sp); err != nil {
		t.Fatal(err)
	}
	f.lists.films = nil
	f.mustRun(edited, true)
	f.wantStored(edited, nil)
}

// In a collection of several lists one that never had titles does not hold up the others.
// If another one answers with nothing, the collection waits as a whole.
func TestEmptyListBesideOthers(t *testing.T) {
	f := newLongListFixture(t, 40, 0)
	var first, second []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		films := first
		if strings.Contains(r.URL.Path, "/lists/second/") {
			films = second
		}
		var items []string
		for _, n := range films {
			items = append(items, fmt.Sprintf(`{"type":"movie","movie":{"title":"Film %d","year":2000,"ids":{"tmdb":%d}}}`, n, 700000+n))
		}
		fmt.Fprint(w, "["+strings.Join(items, ",")+"]")
	}))
	defer srv.Close()
	f.svc.bases.TraktAPI = srv.URL
	first = filmRange(1, 10)
	sp, err := f.svc.CreateSpecDeferred(t.Context(), core.CollectionSpec{Name: "Two lists", MediaType: MediaMovie, Match: MatchAll, Sort: "source", Refresh: RefreshDaily,
		Sources: []core.CollectionSource{{Kind: "traktList", URL: "https://trakt.tv/users/alice/lists/first"}, {Kind: "traktList", URL: "https://trakt.tv/users/alice/lists/second"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.mustRun(sp.ID, true)
	first = filmRange(3, 12)
	f.mustRun(sp.ID, true)
	f.wantStored(sp.ID, filmRange(3, 12))
	second = filmRange(20, 25)
	f.mustRun(sp.ID, true)
	all := slices.Concat(filmRange(3, 12), filmRange(20, 25))
	f.wantStored(sp.ID, all)
	first = nil
	for range 2 {
		if err := f.run(t.Context(), sp.ID, true); !errors.Is(err, errIncompleteBuild) {
			t.Fatalf("built with %v", err)
		}
		f.wantStored(sp.ID, all)
	}
	f.press(sp.ID)
	f.wantStored(sp.ID, second)
	second = filmRange(20, 26)
	f.mustRun(sp.ID, true)
	f.wantStored(sp.ID, second)
}

// A person who rebuilds a collection does not get the answer of a build that began before
// and does not believe the list.
func TestPressBesideAnotherBuild(t *testing.T) {
	f := newLongListFixture(t, 20, 0)
	f.lists.films = filmRange(1, 20)
	id := f.create(longListSources["Trakt"])
	f.mustRun(id, true)
	begun, goOn := make(chan struct{}, 9), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		begun <- struct{}{}
		<-goOn
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	f.svc.bases.TraktAPI = srv.URL
	row := f.row(id)
	refused, done := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := f.svc.build(context.WithValue(t.Context(), freshListContextKey{}, true), row)
		refused <- err
	}()
	<-begun
	go func() {
		_, err := f.svc.Rebuild(WithPress(t.Context()), id)
		done <- err
	}()
	close(goOn)
	if err := <-refused; !errors.Is(err, errIncompleteBuild) {
		t.Errorf("the build in the background: %v", err)
	}
	if err := <-done; err != nil {
		t.Errorf("the press: %v", err)
	}
	f.wantStored(id, nil)
}

// A TMDB list that goes on after the titles Ether reads says so, and one that ends there
// does not.
func TestTMDBUserListThatIsLonger(t *testing.T) {
	for _, tc := range []struct {
		pages  int
		longer bool
	}{{maxMembers / 100, false}, {maxMembers/100 + 1, true}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			var items []string
			for i := range 100 {
				items = append(items, fmt.Sprintf(`{"id":%d,"media_type":"movie"}`, 700000+100*(page-1)+i+1))
			}
			fmt.Fprintf(w, `{"page":%d,"total_pages":%d,"total_results":%d,"results":[%s]}`, page, tc.pages, 100*tc.pages, strings.Join(items, ","))
		}))
		f := newLongListFixture(t, maxMembers, 0)
		client := tmdb.New("test-key", f.svc.log, tmdb.WithBaseURL(srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
		f.svc.api.c = client
		g := &Gather{Ctx: t.Context(), Svc: f.svc, Spec: &core.CollectionSpec{MediaType: MediaMixed}, Src: core.CollectionSource{Kind: "tmdbUserList", URL: "5"}}
		tmdbUserListKind{}.Gather(g)
		if len(g.Res.titles) != maxMembers || g.Res.longer != tc.longer || (len(g.Res.warnings) == 1) != tc.longer {
			t.Errorf("%d pages: %d titles, longer %t, warnings %v", tc.pages, len(g.Res.titles), g.Res.longer, g.Res.warnings)
		}
		client.Close()
		srv.Close()
	}
}

// What an entry is told to be, however it is written, and what that makes of a list that
// has nothing else, by every reader that is told.
func TestListEntryKinds(t *testing.T) {
	const has, empty, useless = "has a title", "empty", "useless"
	f := newLongListFixture(t, 1, 3)
	matches := f.svc.api.c
	card := func(word string, id int) string {
		return fmt.Sprintf(`<div id="list-items-count" data-total="1"></div><div class="card" data-media-id="1" data-mediatype=%q><a href="https://www.themoviedb.org/movie/%d"></a></div>`, word, id)
	}
	readers := map[string]struct {
		src  core.CollectionSource
		page func(word string, id int) string
		none string // of an entry that is not told to be anything
	}{
		"Trakt": {core.CollectionSource{Kind: "traktList", URL: "https://trakt.tv/users/alice/lists/long"}, func(word string, id int) string {
			if word == "person" {
				return `[{"type":"person","person":{"name":"P"}}]`
			}
			return fmt.Sprintf(`[{"type":%q,"movie":{"title":"A Film","ids":{"tmdb":%d}}}]`, word, id)
		}, has},
		"MDBList": {core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/alice/long?sort=rank&order=asc"}, func(word string, id int) string {
			return fmt.Sprintf(`[{"mediatype":%q,"tmdb_id":%d}]`, word, id)
		}, has},
		"a shared MDBList": {core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/share/abc"}, card, has},
		"TMDB": {core.CollectionSource{Kind: "tmdbUserList", URL: "5"}, func(word string, id int) string {
			return fmt.Sprintf(`{"results":[{"id":%d,"media_type":%q}],"total_results":1}`, id, word)
		}, useless},
	}
	read := func(src core.CollectionSource, page string) (string, *Gather) {
		srv := httptest.NewServer(&listAnswers{pages: []string{page}})
		defer srv.Close()
		client := tmdb.New("test-key", f.svc.log, tmdb.WithBaseURL(srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
		defer client.Close()
		f.svc.api.c, f.svc.web = matches, newWebClient(srv.Client(), "Ether/test", f.svc.now)
		if src.Kind == "tmdbUserList" {
			f.svc.api.c = client
		}
		f.svc.bases = ExternalBases{TraktAPI: srv.URL, MDBList: srv.URL, MDBListAPI: srv.URL, ListMaxItems: 3, MDBListMaxItems: 3, MDBListPageSize: 2}
		g := &Gather{Ctx: t.Context(), Svc: f.svc, Spec: &core.CollectionSpec{MediaType: MediaMixed, Sources: []core.CollectionSource{src}}, Src: src}
		kind, _ := f.svc.kindRegistry().Lookup(src.Kind)
		kind.Gather(g)
		switch {
		case len(g.Res.titles)+len(g.Res.keys) > 0:
			return has, g
		case g.Res.silent:
			return useless, g
		}
		return empty, g
	}
	for name, reader := range readers {
		for word, want := range map[string]string{"movie": has, "MOVIE": has, " movie ": has, "person": empty, " Season ": empty, "": reader.none, " ": reader.none} {
			for id, known := range map[int]bool{700001: true, 700099: false} {
				got, g := read(reader.src, reader.page(word, id))
				want := want
				if want == has && !known {
					want = useless
				}
				if got != want || g.Res.incomplete || g.Res.err != nil {
					t.Errorf("%s, %q, %d: %s, want %s: %+v", name, word, id, got, want, g.Res)
				}
			}
		}
	}

	// An episode on an MDBList counts as its show, by its IMDb id alone.
	show := core.ShowKey(502)
	if err := f.cat.UpsertCollectionTitles(t.Context(), []core.Title{{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 502}, Title: "A Show", Year: 2000, Released: f.now.AddDate(-1, 0, 0)}}); err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"episode", " Episode "} {
		for ids, want := range map[string]string{`"imdb_id":"tt0000062","tmdb_id":700001`: has, `"imdb_id":"tt0000063"`: useless, `"tmdb_id":700001`: empty} {
			links := ""
			for site, id := range map[string]*regexp.Regexp{"https://www.imdb.com/title/": regexp.MustCompile(`tt[0-9]+`), "https://www.themoviedb.org/movie/": regexp.MustCompile(`70000[0-9]`)} {
				if found := id.FindString(ids); found != "" {
					links += fmt.Sprintf(`<a href="%s%s"></a>`, site, found)
				}
			}
			for name, page := range map[string]string{
				"MDBList":          fmt.Sprintf(`[{"mediatype":%q,"title":"An Episode",%s}]`, word, ids),
				"a shared MDBList": fmt.Sprintf(`<div id="list-items-count" data-total="1"></div><div class="card" data-media-id="1" data-mediatype=%q>%s<div class="movie-title" title="An Episode (2000)"></div></div>`, word, links),
			} {
				got, g := read(readers[name].src, page)
				if got != want || want == has && (len(g.Res.titles) != 1 || g.Res.titles[0].Key != show) {
					t.Errorf("%s, %q with %s: %s, want %s: %+v", name, word, ids, got, want, g.Res)
				}
			}
		}
	}
}

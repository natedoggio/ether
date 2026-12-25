package collections

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Which answers with nothing in them say that the list has no titles: a count of none, or
// items that are no titles. An answer that is only empty can be a fault.
func TestWhichListsSayThatTheyAreEmpty(t *testing.T) {
	const page = `<html><head><meta property="og:url" content="https://letterboxd.com/alice/list/long/"></head></html>`
	for _, tc := range []struct {
		name, kind, url, count, body string
		said                         bool
	}{
		{"Trakt counts none", "traktList", "https://trakt.tv/users/alice/lists/long", "0", `[]`, true},
		{"Trakt without a count", "traktList", "https://trakt.tv/users/alice/lists/long", "", `[]`, false},
		{"Trakt with a person alone", "traktList", "https://trakt.tv/users/alice/lists/long", "", `[{"type":"person","person":{"name":"P"}}]`, true},
		{"TMDB counts none", "tmdbUserList", "https://www.themoviedb.org/list/5", "", `{"page":1,"results":[],"total_pages":1,"total_results":0}`, true},
		{"TMDB without a count", "tmdbUserList", "https://www.themoviedb.org/list/5", "", `{"page":1,"results":[]}`, false},
		{"TMDB with nothing", "tmdbUserList", "https://www.themoviedb.org/list/5", "", `{}`, false},
		{"Letterboxd", "letterboxdList", "https://letterboxd.com/alice/list/long/", "", page, false},
		{"MDBList", "mdblist", "https://mdblist.com/lists/alice/long", "", `[]`, false},
		{"AniList", "anilistList", "https://anilist.co/user/alice/animelist", "", `{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`, false},
		{"StevenLu", "stevenlu", "", "", `[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLongListFixture(t, 1, 0)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.count != "" {
					w.Header().Set("X-Pagination-Item-Count", tc.count)
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			f.svc.bases = ExternalBases{TraktAPI: srv.URL, Letterboxd: srv.URL, MDBList: srv.URL, MDBListAPI: srv.URL, AniListAPI: srv.URL, StevenLu: srv.URL}
			f.svc.anime.ids, f.svc.anime.loaded = map[int64]animeIDs{}, f.now
			client := tmdb.New("test-key", f.svc.log, tmdb.WithBaseURL(srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
			defer client.Close()
			f.svc.api.c = client
			kind, ok := f.svc.kindRegistry().Lookup(tc.kind)
			if !ok {
				t.Fatal("no such kind")
			}
			g := &Gather{Ctx: t.Context(), Svc: f.svc, Spec: &core.CollectionSpec{MediaType: MediaMixed}, Src: core.CollectionSource{Kind: tc.kind, URL: tc.url}}
			kind.Gather(g)
			if g.Res.err != nil || g.Res.incomplete || len(g.Res.warnings) != 1 || !strings.Contains(g.Res.warnings[0], "empty") || (len(g.Res.unsaid) == 0) != tc.said {
				t.Errorf("%+v", g.Res)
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

// Who reads a collection as a list is told whether there is more of it than it has. The
// collection's own limit is none of that.
func TestStoredListThatIsLonger(t *testing.T) {
	for name, src := range longListSources {
		t.Run(name, func(t *testing.T) {
			f := newLongListFixture(t, 400, 250)
			for _, tc := range []struct {
				listed, limit int
				longer        bool
			}{{400, 0, true}, {251, 0, true}, {250, 0, false}, {20, 0, false}, {400, 10, false}} {
				f.lists.films = filmRange(1, tc.listed)
				sp, err := f.svc.CreateSpecDeferred(t.Context(), core.CollectionSpec{Name: fmt.Sprint("Longer ", tc), MediaType: MediaMovie,
					Sources: []core.CollectionSource{src}, Match: MatchAll, Sort: "source", Refresh: RefreshDaily, Limit: tc.limit})
				if err != nil {
					t.Fatal(err)
				}
				f.mustRun(sp.ID, true)
				got, err := f.svc.ReadStoredList(t.Context(), f.row(sp.ID).id)
				if err != nil || got.Longer != tc.longer || got.Partial || len(got.Titles) == 0 {
					t.Errorf("%+v: longer %t, partial %t, %d titles, %v", tc, got.Longer, got.Partial, len(got.Titles), err)
				}
			}
		})
	}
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
				items = append(items, fmt.Sprintf(`{"id":%d,"media_type":"movie"}`, 100*page+i))
			}
			fmt.Fprintf(w, `{"page":%d,"total_pages":%d,"total_results":%d,"results":[%s]}`, page, tc.pages, 100*tc.pages, strings.Join(items, ","))
		}))
		f := newLongListFixture(t, 1, 0)
		client := tmdb.New("test-key", f.svc.log, tmdb.WithBaseURL(srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
		f.svc.api.c = client
		g := &Gather{Ctx: t.Context(), Svc: f.svc, Spec: &core.CollectionSpec{MediaType: MediaMixed}, Src: core.CollectionSource{Kind: "tmdbUserList", URL: "5"}}
		tmdbUserListKind{}.Gather(g)
		if len(g.Res.keys) != maxMembers || g.Res.longer != tc.longer || (len(g.Res.warnings) == 1) != tc.longer {
			t.Errorf("%d pages: %d titles, longer %t, warnings %v", tc.pages, len(g.Res.keys), g.Res.longer, g.Res.warnings)
		}
		client.Close()
		srv.Close()
	}
}

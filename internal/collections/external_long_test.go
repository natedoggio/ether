package collections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// longLists serves one numbered list as a Trakt list, as a Letterboxd list and as one of
// MDBList, a hundred films to a page. Film n is TMDB movie 700000+n.
type longLists struct {
	films []int
	shows int   // shows named in front of the films, on Trakt only
	asked []int // pages requested since the last reset
	fail  int   // page answered with an error, 0 for none
	// counts: Trakt says how many items there are.
	counts bool
}

func (l *longLists) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := 1
	mdblist := r.URL.Path == "/lists/alice/long/json" || r.URL.Path == "/lists/share/long/json"
	trakt := r.URL.Path == "/users/alice/lists/long/items"
	if trakt {
		n, _ = strconv.Atoi(r.URL.Query().Get("page"))
	} else if rest, ok := strings.CutPrefix(r.URL.Path, "/alice/list/long/page/"); ok {
		n, _ = strconv.Atoi(strings.TrimSuffix(rest, "/"))
	} else if r.URL.Path != "/alice/list/long/" && !mdblist {
		http.NotFound(w, r)
		return
	}
	if mdblist {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		n = offset/100 + 1
	}
	l.asked = append(l.asked, n)
	if n == l.fail {
		http.Error(w, "unavailable", http.StatusBadGateway)
		return
	}
	entries := l.films
	if trakt {
		entries = append(slices.Repeat([]int{0}, l.shows), entries...)
	}
	pages := (len(entries) + 99) / 100
	films := entries[min((n-1)*100, len(entries)):min(n*100, len(entries))]
	if trakt {
		items := make([]map[string]any, len(films))
		for i, f := range films {
			if f == 0 {
				at := (n-1)*100 + i
				items[i] = map[string]any{"type": "show", "show": map[string]any{"title": "Show", "ids": map[string]any{"tmdb": 900000 + at}}}
				continue
			}
			items[i] = map[string]any{"type": "movie", "movie": map[string]any{"title": fmt.Sprintf("Film %d", f), "year": 2000, "ids": map[string]any{"tmdb": 700000 + f}}}
		}
		w.Header().Set("X-Pagination-Page-Count", strconv.Itoa(pages))
		if l.counts {
			w.Header().Set("X-Pagination-Item-Count", strconv.Itoa(len(entries)))
		}
		_ = json.NewEncoder(w).Encode(items)
		return
	}
	if mdblist {
		items := make([]map[string]any, len(films))
		for i, f := range films {
			items[i] = map[string]any{"id": 700000 + f, "title": fmt.Sprintf("Film %d", f), "mediatype": "movie", "release_year": 2000}
		}
		_ = json.NewEncoder(w).Encode(items)
		return
	}
	if len(l.films) == 0 { // the page of an empty list says whose it is
		fmt.Fprint(w, `<html><head><meta property="og:url" content="https://letterboxd.com/alice/list/long/"></head></html>`)
	}
	for _, f := range films {
		fmt.Fprintf(w, `<div class="react-component" data-item-name="Film %d (2000)" data-item-slug="film-%d"></div>`, f, f)
	}
	if n < pages {
		fmt.Fprintf(w, `<a class="next" href="/alice/list/long/page/%d/">Older</a>`, n+1)
	}
}

type longListFixture struct {
	t     *testing.T
	tmdb  *emptyTMDB
	svc   *Service
	cat   *catalog.Catalog
	lists *longLists
	now   time.Time
}

// emptyTMDB answers that it has nothing but the films up to a number, or does not
// answer.
type emptyTMDB struct {
	down  bool
	films int
}

func (e *emptyTMDB) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case e.down:
		http.Error(w, `{"status_message":"down"}`, http.StatusBadGateway)
	case strings.HasPrefix(r.URL.Path, "/search/"):
		fmt.Fprint(w, `{"page":1,"results":[],"total_pages":1,"total_results":0}`)
	case r.URL.Path == "/find/tt0000062":
		fmt.Fprint(w, `{"movie_results":[],"tv_results":[],"tv_episode_results":[{"id":62,"name":"An Episode","show_id":502}]}`)
	case strings.HasPrefix(r.URL.Path, "/find/"):
		fmt.Fprint(w, `{"movie_results":[],"tv_results":[],"tv_episode_results":[]}`)
	case e.film(r.URL.Path) > 0:
		n := e.film(r.URL.Path)
		fmt.Fprintf(w, `{"id":%d,"title":"Film %d","release_date":"2000-01-01","status":"Released"}`, 700000+n, n)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"status_code":34,"status_message":"not found"}`)
	}
}

// film is the number of the film a path asks for, 0 for none that it has.
func (e *emptyTMDB) film(path string) int {
	id, _ := strconv.Atoi(strings.TrimPrefix(path, "/movie/"))
	if n := id - 700000; n <= e.films {
		return max(n, 0)
	}
	return 0
}

// newLongListFixture knows films 1 to known, so matching them needs no lookup.
func newLongListFixture(t *testing.T, known, maxItems int) *longListFixture {
	t.Helper()
	f := &longListFixture{t: t, tmdb: &emptyTMDB{}, lists: &longLists{}, now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(f.lists)
	t.Cleanup(srv.Close)
	clock := func() time.Time { return f.now }
	provider := httptest.NewServer(f.tmdb)
	t.Cleanup(provider.Close)
	client := tmdb.New("test-key", slog.Default(), tmdb.WithBaseURL(provider.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
	t.Cleanup(client.Close)
	db := store.OpenTest(t)
	cat, err := catalog.New(db, client, config.Catalog{Language: "en-US", Region: "US"}, nil, catalog.WithNow(clock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	f.svc, err = New(db, cat, nil, WithNow(clock), WithTMDB(client),
		WithExternalBases(ExternalBases{TraktAPI: srv.URL, Letterboxd: srv.URL, ListMaxItems: maxItems,
			MDBList: srv.URL, MDBListPageSize: 100, MDBListMaxItems: maxItems}),
		WithTraktConfig(func() config.Trakt { return config.Trakt{ClientID: "client-123"} }))
	if err != nil {
		t.Fatal(err)
	}
	f.cat = cat
	f.know(1, known)
	// Letterboxd names films by slug; these were matched before.
	if _, err := db.ExecContext(t.Context(), `INSERT INTO collections_external(source,ext,key,at)
		SELECT 'letterboxd','film-' || (id-700000),`+strconv.FormatInt(int64(core.MovieKey(0)), 10)+`+id,?
		FROM (WITH RECURSIVE n(id) AS (SELECT 700001 UNION ALL SELECT id+1 FROM n WHERE id<?) SELECT id FROM n) AS films`, f.now.Unix(), 700000+max(known, 1)); err != nil {
		t.Fatal(err)
	}
	return f
}

// know puts films into the catalogue, as a successful lookup would.
func (f *longListFixture) know(from, to int) {
	f.t.Helper()
	var titles []core.Title
	for n := from; n <= to; n++ {
		id := int64(700000 + n)
		titles = append(titles, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Film %d", n),
			Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)})
	}
	if err := f.cat.UpsertCollectionTitles(f.t.Context(), titles); err != nil {
		f.t.Fatal(err)
	}
}

var longListSources = map[string]core.CollectionSource{
	"Trakt":      {Kind: "traktList", URL: "https://trakt.tv/users/alice/lists/long"},
	"Letterboxd": {Kind: "letterboxdList", URL: "https://letterboxd.com/alice/list/long/"},
}

// cutListSources are those that are read up to a limit and used without what is beyond it.
var cutListSources = func() map[string]core.CollectionSource {
	all := maps.Clone(longListSources)
	all["MDBList"] = core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/alice/long"}
	all["MDBList, shared by a link"] = core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/share/long"}
	return all
}()

func filmRange(from, to int) []int {
	var out []int
	for n := from; n <= to; n++ {
		out = append(out, n)
	}
	return out
}

func filmSpan(films []int) string {
	if len(films) == 0 {
		return "none"
	}
	return fmt.Sprintf("%d films, %d to %d", len(films), films[0], films[len(films)-1])
}

func (f *longListFixture) create(src core.CollectionSource) string {
	f.t.Helper()
	sp, err := f.svc.CreateSpecDeferred(f.t.Context(), core.CollectionSpec{Name: "Long list", MediaType: MediaMovie,
		Sources: []core.CollectionSource{src}, Match: MatchAll, Sort: "source", Refresh: RefreshDaily})
	if err != nil {
		f.t.Fatal(err)
	}
	return sp.ID
}

// run builds the collection as a rebuild asked for by the owner, or as the
// schedule does, a minute after the last build. ctx stands for the build's
// time limit.
func (f *longListFixture) run(ctx context.Context, id string, forced bool) error {
	f.t.Helper()
	row, err := f.svc.rowByID(f.t.Context(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	if forced {
		ctx = context.WithValue(ctx, freshListContextKey{}, true)
	}
	f.lists.asked = nil
	f.now = f.now.Add(time.Minute)
	_, err = f.svc.buildNow(ctx, row, false)
	return err
}

func (f *longListFixture) mustRun(id string, forced bool) {
	f.t.Helper()
	if err := f.run(f.t.Context(), id, forced); err != nil {
		f.t.Fatal(err)
	}
}

// stored are the film numbers the collection holds, in its order, and the
// warnings the owner sees.
func (f *longListFixture) stored(id string) ([]int, []string) {
	f.t.Helper()
	row, err := f.svc.rowByID(f.t.Context(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	keys, _, err := f.svc.loadMembers(f.t.Context(), row.id)
	if err != nil {
		f.t.Fatal(err)
	}
	films := make([]int, len(keys))
	for i, key := range keys {
		films[i] = int(key.TMDB() - 700000)
	}
	return films, row.warnings
}

func (f *longListFixture) wantStored(id string, want []int) {
	f.t.Helper()
	if got, warnings := f.stored(id); !slices.Equal(got, want) {
		f.t.Errorf("stored %s, want %s; warnings %v", filmSpan(got), filmSpan(want), warnings)
	}
}

func TestLongExternalListsAreReadToTheEnd(t *testing.T) {
	for name, src := range longListSources {
		t.Run(name, func(t *testing.T) {
			f := newLongListFixture(t, 1151, 0)
			f.lists.films = filmRange(2, 1151)
			id := f.create(src)
			f.mustRun(id, true)
			f.wantStored(id, f.lists.films)

			// A film added in front moves the others down. None may leave.
			f.lists.films = filmRange(1, 1151)
			f.mustRun(id, true)
			f.wantStored(id, f.lists.films)
			if _, warnings := f.stored(id); len(warnings) != 0 {
				t.Errorf("warnings = %v, want none", warnings)
			}
		})
	}
}

func TestExternalListLongerThanEtherReadsKeepsRefreshing(t *testing.T) {
	for name, src := range cutListSources {
		t.Run(name, func(t *testing.T) {
			name, _, _ := strings.Cut(name, ",")
			f := newLongListFixture(t, 400, 250)
			f.lists.films = filmRange(2, 400)
			id := f.create(src)
			f.mustRun(id, true)
			f.wantStored(id, filmRange(2, 251))

			f.lists.films = filmRange(1, 400)
			f.mustRun(id, true)
			f.wantStored(id, filmRange(1, 250))
			if _, warnings := f.stored(id); !strings.Contains(strings.Join(warnings, " "), name+" list is incomplete: it is longer than Ether reads, so only its first 250 titles are used") {
				t.Errorf("warnings = %v, want the reason", warnings)
			}

			// A list of exactly the limit is whole.
			f.lists.films = filmRange(1, 250)
			f.mustRun(id, true)
			if _, warnings := f.stored(id); len(warnings) != 0 {
				t.Errorf("a list of exactly the limit warned: %v", warnings)
			}
		})
	}
}

func (f *longListFixture) row(id string) *specRow {
	f.t.Helper()
	row, err := f.svc.rowByID(f.t.Context(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

func TestExternalListThatBrokeOffKeepsTheStoredTitles(t *testing.T) {
	for name, src := range longListSources {
		t.Run(name, func(t *testing.T) {
			f := newLongListFixture(t, 1150, 0)
			f.lists.films = filmRange(1, 1150)
			id := f.create(src)
			f.mustRun(id, true)
			built := f.row(id).lastBuilt
			f.lists.fail = 11
			err := f.run(t.Context(), id, true)
			if !errors.Is(err, errIncompleteBuild) || !strings.Contains(err.Error(), name+" list is incomplete: page 11 failed") {
				t.Errorf("a read that broke off returned %v, want the reason", err)
			}
			var upstream interface{ Upstream() bool }
			if !errors.As(err, &upstream) || !upstream.Upstream() {
				t.Errorf("%v no longer counts as a failure of the list's site", err)
			}
			f.wantStored(id, f.lists.films)
			row := f.row(id)
			if !strings.Contains(strings.Join(row.warnings, " "), "page 11 failed") || !row.lastBuilt.Equal(built) {
				t.Errorf("warnings %v, last built %v; want the reason and %v", row.warnings, row.lastBuilt, built)
			}
			f.lists.fail = 0
			f.mustRun(id, true)
			f.wantStored(id, f.lists.films)
			if row := f.row(id); len(row.warnings) != 0 {
				t.Errorf("warnings %v after a whole read", row.warnings)
			}
		})
	}
}

// What a collection does not take needs no room under the limit.
func TestExternalListLimitCountsWhatTheCollectionTakes(t *testing.T) {
	f := newLongListFixture(t, 250, 250)
	f.lists.films = filmRange(1, 250)
	id := f.create(longListSources["Trakt"])
	f.mustRun(id, true)
	f.lists.shows = 330
	f.mustRun(id, true)
	f.wantStored(id, filmRange(1, 250))
	if _, warnings := f.stored(id); len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
}

// Letterboxd calls a miniseries a film until its page is read.
func TestShowCollectionKeepsAMiniseriesFromLetterboxd(t *testing.T) {
	f := newLongListFixture(t, 1, 0)
	const page = `<html><head><link rel="canonical" href="https://letterboxd.com/film/mini/"></head><body data-tmdb-type="tv" data-tmdb-id="900001"></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/film/mini/" {
			fmt.Fprint(w, page)
			return
		}
		fmt.Fprint(w, `<div data-item-slug="mini" data-item-name="Mini (2001)"></div>`)
	}))
	defer srv.Close()
	f.svc.bases.Letterboxd = srv.URL
	show := seedTestShow(t, f.cat, 900001, "Mini", f.now.AddDate(-1, 0, 0))
	sp, err := f.svc.CreateSpecDeferred(t.Context(), core.CollectionSpec{Name: "Miniseries", MediaType: MediaShow,
		Sources: []core.CollectionSource{longListSources["Letterboxd"]}, Match: MatchAll, Sort: "source", Refresh: RefreshDaily})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.mustRun(sp.ID, true)
		keys, _, err := f.svc.loadMembers(t.Context(), f.row(sp.ID).id)
		if err != nil || !slices.Equal(keys, []core.RatingKey{show.Key}) {
			t.Fatalf("stored %v, want %v; error %v", keys, show.Key, err)
		}
	}
}

// Two entries are one only if the list says the same of both.
func TestExternalListEntriesThatAreOne(t *testing.T) {
	list := (&Service{}).newListReader("Trakt", listWant{})
	show := extRef{TMDB: 1, IMDB: "tt1", Title: "Show", Year: 2001, Type: "show"}
	other := show
	other.IMDB = "tt2"
	for _, r := range []extRef{show, show, other, {TMDB: 1, Type: "movie"}} {
		list.add(r)
	}
	if len(list.refs) != 3 {
		t.Errorf("%d entries, want 3: %+v", len(list.refs), list.refs)
	}
}

func TestListsOfOneSiteShareThePages(t *testing.T) {
	for _, tc := range []struct {
		share  int
		sample bool
		want   int
	}{{0, false, 50}, {1, false, 50}, {2, false, 25}, {4, false, 12}, {5, false, 10}, {9, false, 10}, {1, true, 10}} {
		list := (&Service{}).newListReader("Letterboxd", listWant{share: tc.share, sample: tc.sample})
		if got := list.pages(letterboxdListPages); got != tc.want {
			t.Errorf("%d lists, sample %v: %d pages, want %d", tc.share, tc.sample, got, tc.want)
		}
	}

	// A collection made from two lists reads half of each and says so.
	f := newLongListFixture(t, 2600, 0)
	f.lists.films = filmRange(1, 2600)
	src := longListSources["Letterboxd"]
	sp, err := f.svc.CreateSpecDeferred(t.Context(), core.CollectionSpec{Name: "Two lists", MediaType: MediaMovie,
		Sources: []core.CollectionSource{src, {Kind: "letterboxdList", URL: src.URL + "?again"}}, Match: MatchAll, Sort: "source", Refresh: RefreshDaily})
	if err != nil {
		t.Fatal(err)
	}
	f.mustRun(sp.ID, false)
	f.wantStored(sp.ID, filmRange(1, 2500))
	if _, warnings := f.stored(sp.ID); !strings.Contains(strings.Join(warnings, " "), "only its first 2500 titles are used") {
		t.Errorf("warnings = %v, want that the lists were cut", warnings)
	}
}

// Titles that nobody can match are looked up once, not in every build, so a
// long list is matched after enough builds however many there are.
func TestUnknownTitlesAreRememberedForAWhile(t *testing.T) {
	for name, src := range longListSources {
		t.Run(name, func(t *testing.T) {
			f := newLongListFixture(t, 1000, 0)
			f.lists.films = filmRange(2, 1000)
			id := f.create(src)
			f.mustRun(id, false)

			f.now = f.now.Add(25 * time.Hour)
			f.lists.films = filmRange(1, 1150)
			builds := 1
			for err := f.run(t.Context(), id, false); err != nil; err = f.run(t.Context(), id, false) {
				if builds++; !errors.Is(err, errIncompleteBuild) || builds > 10 {
					t.Fatalf("build %d returned %v", builds, err)
				}
				if _, warnings := f.stored(id); !strings.Contains(strings.Join(warnings, " "), "still being matched") {
					t.Errorf("warnings = %v, want the reason", warnings)
				}
			}
			if builds < 2 {
				t.Error("150 unknown titles were looked up in one build")
			}
			f.wantStored(id, filmRange(1, 1000))
			// 150 titles are more than one build may look up: a build that is
			// not refused did not look them up again.
			f.now = f.now.Add(25 * time.Hour)
			f.mustRun(id, false)
			f.now = f.now.Add(missFor)
			if err := f.run(t.Context(), id, false); !errors.Is(err, errIncompleteBuild) {
				t.Errorf("the titles were not looked up again after a week: %v", err)
			}
		})
	}
}

func TestOnlyADefiniteAnswerIsRemembered(t *testing.T) {
	f := newLongListFixture(t, 1, 0)
	unanswered := newLongListFixture(t, 1, 0)
	unanswered.tmdb.down = true
	yes := func() bool { return true }
	for _, tc := range []struct {
		name string
		ref  extRef
	}{
		{"IMDb id", extRef{IMDB: "tt7700001", Type: "movie"}},
		{"IMDb id of a show", extRef{IMDB: "tt7700002", Type: "show"}},
		{"TVDB id", extRef{TVDB: 7700003, Type: "show"}},
		{"title", extRef{Title: "No Such Film", Year: 1999, Type: "movie"}},
		{"title of 4 KiB", extRef{Title: strings.Repeat("Long ", 820), Type: "movie"}},
		{"ids and title", extRef{IMDB: "tt7700004", TVDB: 7700004, Title: "No Such Show", Type: "show"}},
	} {
		for _, f := range []*longListFixture{unanswered, f} {
			if key, pending := f.svc.resolveRef(t.Context(), "traktList", tc.ref, yes, yes, nil); key != 0 || pending {
				t.Fatalf("%s: key %d, pending %v", tc.name, key, pending)
			}
			if got := f.svc.knownMiss(t.Context(), missID(tc.ref)); got == f.tmdb.down {
				t.Errorf("%s: remembered %v, TMDB down %v", tc.name, got, f.tmdb.down)
			}
		}
	}
	for _, f := range []*longListFixture{unanswered, f} {
		gone := core.MovieKey(7700005)
		if titles, waiting := f.svc.titlesForBounded(t.Context(), []core.RatingKey{gone}, yes); len(titles) != 0 || waiting[gone] {
			t.Fatalf("TMDB id: titles %v, waiting %v", titles, waiting)
		}
		if got := f.svc.knownMiss(t.Context(), gone.String()); got == f.tmdb.down {
			t.Errorf("TMDB id: remembered %v, TMDB down %v", got, f.tmdb.down)
		}
	}
	if n := len(missID(extRef{Title: strings.Repeat("Long ", 820)})); n > 100 {
		t.Errorf("the key of a long title has %d characters", n)
	}
	// A list that knows more about a title asks for itself.
	more := extRef{IMDB: "tt7700001", Title: "Film", Type: "movie"}
	if f.svc.knownMiss(t.Context(), missID(more)) {
		t.Error("an answer for the id alone was taken for the id with a title")
	}
}

// A library reads the first ten pages as they come, and so does a preview.
func TestLibraryAndPreviewReadTheFirstPagesOnly(t *testing.T) {
	for name, src := range longListSources {
		t.Run(name, func(t *testing.T) {
			f := newLongListFixture(t, 1150, 0)
			f.lists.films = filmRange(1, 1150)
			sync, err := f.svc.GatherLibrarySource(t.Context(), src, MediaMovie)
			if err != nil || len(sync.Titles) != LibrarySourceLimit || !sync.Capped() || slices.Max(f.lists.asked) != 10 {
				t.Errorf("library: %d titles, capped %v, pages %v, error %v", len(sync.Titles), sync.Capped(), f.lists.asked, err)
			}
			sp := core.CollectionSpec{Name: "Long list", MediaType: MediaMovie, Sources: []core.CollectionSource{src}, Match: MatchAll, Sort: "source", Refresh: RefreshDaily}
			p, err := f.svc.PreviewBuild(t.Context(), sp, 20)
			if err != nil {
				t.Fatal(err)
			}
			if p.Total != 1000 || slices.Max(f.lists.asked) != 10 {
				t.Errorf("preview: %d titles from pages %v, want 1000 from ten", p.Total, f.lists.asked)
			}
			if !strings.Contains(strings.Join(p.Warnings, " "), "preview reads only the first 1000 titles") || p.BuildItems != nil {
				t.Errorf("preview: warnings %v, compared with the build %v", p.Warnings, p.BuildItems != nil)
			}
		})
	}
}

func TestLongListBuildFitsWhoWaitsForIt(t *testing.T) {
	for name, src := range longListSources {
		if got := evaluationBudget(core.CollectionSpec{Sources: []core.CollectionSource{src}}); got != longListBudget {
			t.Errorf("%s: a build has %v", name, got)
		}
	}
	if got := evaluationBudget(core.CollectionSpec{Sources: []core.CollectionSource{{Kind: "mdblist"}}}); got != 2*time.Minute {
		t.Errorf("a build of another list has %v", got)
	}
	// The refresh pass and the console wait five minutes.
	if longListBudget >= 5*time.Minute {
		t.Errorf("a build may take %v", longListBudget)
	}
	gaps := newWebClient(nil, "", time.Now).gaps
	for host, pages := range map[string]int{"api.trakt.tv": traktListPages, "letterboxd.com": letterboxdListPages + 25} {
		if spacing := time.Duration(pages) * gaps[host]; spacing > longListBudget/2 {
			t.Errorf("%s: %d pages wait %v of %v, which leaves too little for the answers", host, pages, spacing, longListBudget)
		}
	}
}

func TestLongListsAreRefreshedAfterTheOthers(t *testing.T) {
	f := newLongListFixture(t, 10, 0)
	f.lists.films = filmRange(1, 10)
	var order []string
	f.svc.SetOnRebuilt(func(ev RebuildEvent) { order = append(order, ev.CollectionName) })
	f.create(longListSources["Trakt"])
	if _, err := f.svc.CreateSpecDeferred(t.Context(), core.CollectionSpec{Name: "Picks", MediaType: MediaMovie, Match: MatchAll, Sort: "source", Refresh: RefreshDaily,
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(700001).String()}}}}); err != nil {
		t.Fatal(err)
	}
	f.svc.RunDueRebuilds(t.Context())
	order = slices.DeleteFunc(order, func(name string) bool { return name != "Long list" && name != "Picks" })
	if !slices.Equal(order, []string{"Picks", "Long list"}) {
		t.Errorf("refreshed in the order %v", order)
	}
}

func TestTraktListEnd(t *testing.T) {
	for _, tc := range []struct {
		name        string
		page, items int
		count       string
		before      int
		empty       bool
		end         bool
		why         string
	}{
		{"more pages", 1, 100, "3", 0, false, false, ""},
		{"last page, full", 3, 100, "3", 3, false, true, ""},
		{"last page, short", 3, 7, "3", 3, false, true, ""},
		{"short page before the last", 2, 98, "3", 3, false, false, ""},
		{"list grew", 2, 100, "4", 3, false, false, ""},
		{"empty list", 1, 0, "0", 0, false, true, ""},
		{"empty list on one page", 1, 0, "1", 0, true, true, ""},
		{"empty list without a count", 1, 0, "", 0, false, true, ""},
		{"empty first page", 1, 0, "2", 0, false, false, "page 1 of 2 is empty"},
		{"empty page before the last", 2, 0, "3", 3, false, false, "page 2 of 3 is empty"},
		{"empty last page", 3, 0, "3", 3, false, false, "page 3 of 3 is empty"},
		{"empty page and a smaller count", 3, 0, "2", 3, false, false, "page 3 of 3 is empty"},
		{"short page without a count", 1, 50, "", 0, false, true, ""},
		{"short page, zero count", 1, 50, "0", 0, false, true, ""},
		{"full page without a count", 1, 100, "", 0, false, false, "did not say"},
		{"overfull page without a count", 1, 101, "", 0, false, false, "did not say"},
		{"full page, zero count", 1, 100, "0", 0, false, false, "did not say"},
		{"full page, negative count", 1, 100, "-1", 0, false, false, "did not say"},
		{"full page, unreadable count", 1, 100, "many", 0, false, false, "did not say"},
		{"count lost on the way", 2, 50, "", 3, false, false, "page 2 of 3 does not say"},
		{"smaller count, full page", 2, 100, "2", 3, false, false, "from 3 to 2 pages"},
		{"smaller count, short page", 2, 99, "2", 3, false, true, ""},
	} {
		_, end, why := traktListEnd(tc.page, tc.items, tc.count, tc.before, tc.empty)
		if end != tc.end || (tc.why == "") != (why == "") || !strings.Contains(why, tc.why) {
			t.Errorf("%s: end %v, why %q; want %v, %q", tc.name, end, why, tc.end, tc.why)
		}
	}
}

func TestLetterboxdListEnd(t *testing.T) {
	const list = "/alice/list/long/"
	at := &url.URL{Scheme: "https", Host: "letterboxd.com", Path: list}
	read := map[string]bool{list: true, list + "page/2/": true}
	for _, tc := range []struct {
		name         string
		page         int
		link         string
		films, fresh int
		isList       bool
		next         string
		end          bool
		why          string
	}{
		{"last page", 3, "", 40, 40, false, "", true, ""},
		{"next page", 2, list + "page/3/", 100, 100, false, list + "page/3/", false, ""},
		{"next page, relative", 2, "page/3/", 100, 100, false, list + "page/3/", false, ""},
		{"next page with its host", 2, "https://letterboxd.com" + list + "page/3/", 100, 100, false, list + "page/3/", false, ""},
		{"next page with a query", 2, list + "?page=3", 100, 100, false, list + "?page=3", false, ""},
		{"empty list", 1, "", 0, 0, true, "", true, ""},
		{"login or error page", 1, "", 0, 0, false, "", false, "page 1 shows no films"},
		{"page without films later", 3, "", 0, 0, true, "", false, "page 3 shows no films"},
		{"first page without films", 1, list + "page/3/", 0, 0, true, list + "page/3/", false, "page 1 shows no films"},
		{"same page again", 2, list + "page/2/", 100, 100, false, "", false, "after page 2 leads out of the list or back"},
		{"back to the start", 2, list, 100, 100, false, "", false, "after page 2 leads out of the list or back"},
		{"another list", 2, "/bob/list/other/page/3/", 100, 100, false, "", false, "after page 2 leads out of the list or back"},
		{"another host", 2, "//example.com" + list + "page/3/", 100, 100, false, "", false, "after page 2 leads out of the list or back"},
		{"the same films again", 2, list + "page/3/", 100, 0, false, list + "page/3/", false, "page 2 repeats films"},
	} {
		next, end, why := letterboxdListEnd(tc.page, at, list, tc.link, tc.films, tc.fresh, tc.isList, read)
		got := ""
		if next != nil {
			got = next.RequestURI()
		}
		if got != tc.next || end != tc.end || (tc.why == "") != (why == "") || !strings.Contains(why, tc.why) {
			t.Errorf("%s: next %q, end %v, why %q; want %q, %v, %q", tc.name, got, end, why, tc.next, tc.end, tc.why)
		}
	}
}

// The same answers through the readers: a collection asks whether a list
// ended, a library takes what it took before.
func TestExternalListReadersOnOddAnswers(t *testing.T) {
	full := `[` + strings.TrimSuffix(strings.Repeat(`{"type":"movie","movie":{"title":"Film","ids":{"tmdb":1}}},`, 100), ",") + `]`
	const film = `<div data-item-slug="a" data-item-name="A"></div>`
	const list = "/alice/list/long/"
	for _, tc := range []struct {
		name    string
		src     string
		pages   map[string]string
		count   string
		why     string // for a collection
		library bool   // a library takes it
	}{
		{"full page without a count", "Trakt", map[string]string{"1": full}, "", "did not say", true},
		{"repeated page", "Trakt", map[string]string{"1": full, "2": full}, "2", "page 2 repeats", true},
		{"empty last page", "Trakt", map[string]string{"1": full, "2": "[]"}, "2", "page 2 of 2 is empty", true},
		{"unreadable page", "Trakt", map[string]string{"1": full, "2": "<html>"}, "2", "page 2 has an invalid response", false},
		{"missing page", "Trakt", map[string]string{"1": full}, "2", "page 2 failed", false},
		{"login page", "Letterboxd", map[string]string{list: `<html><head><link rel="canonical" href="https://letterboxd.com/sign-in/"></head></html>`}, "", "page 1 shows no films", true},
		{"empty list", "Letterboxd", map[string]string{list: `<html><head><meta property="og:url" content="https://letterboxd.com/alice/list/long/"></head></html>`}, "", "", true},
		{"another class with next", "Letterboxd", map[string]string{list: film + `<a class="paginate next-page" href="/alice/list/long/page/2/">Older</a>`}, "", "page 2 failed", false},
		{"href before class", "Letterboxd", map[string]string{list: film + `<a href="/alice/list/long/page/2/" class="next">Older</a>`}, "", "page 2 failed", false},
		{"link out of the list", "Letterboxd", map[string]string{list: film + `<a class="next" href="/bob/list/other/">Older</a>`}, "", "leads out of the list", true},
	} {
		t.Run(tc.src+"/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.URL.Path
				if tc.src == "Trakt" {
					key = r.URL.Query().Get("page")
				}
				body, ok := tc.pages[key]
				if !ok {
					http.Error(w, "unavailable", http.StatusBadGateway)
					return
				}
				if tc.count != "" {
					w.Header().Set("X-Pagination-Page-Count", tc.count)
				}
				fmt.Fprint(w, body)
			}))
			defer srv.Close()
			s := &Service{web: newWebClient(srv.Client(), "Ether/test", time.Now), bases: ExternalBases{TraktAPI: srv.URL, Letterboxd: srv.URL},
				traktCfg: func() config.Trakt { return config.Trakt{ClientID: "client-123"} }}
			fetch := s.fetchTrakt
			if tc.src == "Letterboxd" {
				fetch = s.fetchLetterboxd
			}
			_, err := fetch(t.Context(), longListSources[tc.src].URL, listWant{})
			var partial *partialListError
			if tc.why == "" && err != nil || tc.why != "" && (!errors.As(err, &partial) || !strings.Contains(err.Error(), tc.why)) {
				t.Errorf("a collection got %v, want %q", err, tc.why)
			}
			if _, err := fetch(t.Context(), longListSources[tc.src].URL, listWant{sample: true}); (err == nil) != tc.library {
				t.Errorf("a library got %v", err)
			}
		})
	}
}

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// followed is an app on which lists can be switched on, and that knows some films.
type followed struct {
	*App
	t *testing.T
}

func newFollowed(t *testing.T, films map[int64]time.Time, more ...config.ArrIntegration) followed {
	t.Helper()
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q"/></searching><categories><category id="2000" name="Movies"/></categories></caps>`)
	}))
	t.Cleanup(feed.Close)
	usenet := nntptest.Start(t, nntptest.Options{})
	f := followed{setupTestAppOwnerWith(t, Options{}), t}
	if err := f.cfg.Update(func(c *config.Config) error {
		c.Keep.Enabled, c.Availability.Monitor = true, true
		c.Usenet.Providers = []config.UsenetProvider{usenet.Provider("p", 1)}
		c.Indexers = []config.Indexer{{ID: "feed", Name: "Feed", Protocol: "torrent", URL: feed.URL, APIKey: "test-key", Enabled: true}}
		c.ArrIntegrations = more
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.applyConfig(*f.cfg.Get())
	f.cluster = someNodes{Cluster: f.cluster, nodes: []cluster.Node{{Live: true, Migrations: map[string]int{"keep": keep.ImportedStep}}}}
	for id, out := range films {
		f.film(id, out)
	}
	if needs, err := f.keptListNeeds(t.Context()); err != nil || len(needs) > 0 {
		t.Fatalf("lists need %v, %v", needs, err)
	}
	return f
}

func (f followed) film(id int64, out time.Time) {
	f.t.Helper()
	if err := f.catalog.UpsertDetailedTitle(f.t.Context(), core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprintf("Harbour %d", id), Year: out.Year(), IDs: core.IDs{TMDB: id}, Released: out, Runtime: 110 * time.Minute}); err != nil {
		f.t.Fatal(err)
	}
}

func (f followed) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), q, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f followed) count(q string, args ...any) (n int) {
	f.t.Helper()
	if err := f.db.QueryRowContext(f.t.Context(), q, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// said has TMDB have said that these are the films of the collection.
func (f followed) said(collection int64, at time.Time, films ...int64) {
	f.t.Helper()
	keys := make([]core.RatingKey, 0, len(films))
	for _, id := range films {
		keys = append(keys, core.MovieKey(id))
	}
	raw, _ := json.Marshal(keys)
	f.exec(`DELETE FROM catalog_detail_lists WHERE source='collection' AND id=?`, collection)
	f.exec(`INSERT INTO catalog_detail_lists(source,id,fetched_at,name,items) VALUES('collection',?,?,'Harbour Collection',?)`, collection, at.Unix(), string(raw))
}

// states are those of the titles of all lists by their films.
func (f followed) states() map[int64]string {
	f.t.Helper()
	out := map[int64]string{}
	rows, err := f.db.QueryContext(f.t.Context(), `SELECT title_key,state FROM keep_list_titles`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var state string
		if err := rows.Scan(&key, &state); err != nil {
			f.t.Fatal(err)
		}
		out[key.TMDB()] = state
	}
	return out
}

func (f followed) ask(method, path, body string) (got arrImportDTO) {
	f.t.Helper()
	w := doAdminAPI(f.t, f.App, method, "/api/arr-integrations/"+path, body)
	if w.Code != 200 {
		f.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		f.t.Fatal(err)
	}
	return got
}

// until waits for what the runner does.
func (f followed) until(what string, done func() bool) {
	f.t.Helper()
	for end := time.Now().Add(time.Minute); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			f.t.Fatalf("never %s: %+v, %v", what, f.ask("GET", "films/keep", ""), f.states())
		}
	}
}

// The new films of a collection that a Radarr follows are kept from the import on. What it has,
// monitored or not, and what it never takes into that collection, stays out, also when it comes out later.
func TestArrImportOfCollections(t *testing.T) {
	old, soon := time.Now().AddDate(-2, 0, 0), time.Now().AddDate(0, 6, 0)
	var off atomic.Bool
	var calls atomic.Int32
	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1); off.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		switch r.URL.Path {
		case "/api/v3/movie":
			fmt.Fprint(w, `[{"id":1,"title":"Harbour 701","year":2020,"status":"released","tmdbId":701,"monitored":false,"qualityProfileId":4,"hasFile":false},{"id":3,"title":"Harbour 703","year":2030,"tmdbId":703,"monitored":false,"qualityProfileId":4,"hasFile":false},
 {"id":8,"title":"Harbour 708","year":2020,"status":"released","tmdbId":708,"collection":{"tmdbId":501},"monitored":false,"qualityProfileId":4,"hasFile":false},{"id":9,"title":"Elsewhere","tmdbId":790,"status":"announced","monitored":false,"qualityProfileId":4,"hasFile":false}]`)
		case "/api/v3/collection":
			fmt.Fprint(w, `[{"id":1,"title":"Harbour Collection","tmdbId":500,"monitored":true,"movies":[{"tmdbId":701,"title":"Harbour 701","year":2020,"status":"released"},{"tmdbId":702,"title":"Harbour 702","year":2020,"status":"released"},{"tmdbId":703,"title":"Harbour 703","status":"announced"},{"tmdbId":704,"title":"Harbour 704","status":"announced"},{"tmdbId":705,"title":"Harbour 705","status":"announced"},{"tmdbId":706,"title":"Harbour 706","status":"announced","isExcluded":true},{"tmdbId":707,"title":"Harbour 707","year":2020,"status":"released","isExcluded":true}]},
 {"id":2,"title":"Not Followed","tmdbId":501,"monitored":false,"movies":[{"tmdbId":709,"title":"Else","status":"released"}]}]`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(radarr.Close)
	f := newFollowed(t, map[int64]time.Time{701: old, 702: old, 703: soon, 704: soon, 705: soon, 706: soon, 707: soon, 708: soon, 790: soon}, config.ArrIntegration{ID: "films", Kind: "radarr", Name: "Films", URL: radarr.URL, APIKey: "key"})
	run := func() (stop func()) {
		ctx, cancel := context.WithCancel(t.Context())
		var loops sync.WaitGroup
		loops.Go(func() { f.keepRunner.Run(ctx) })
		return func() { cancel(); loops.Wait() }
	}
	specs := func() int {
		return f.count(`SELECT COUNT(*) FROM collections_specs WHERE spec_json LIKE '%"tmdbCollection"%'`)
	}

	stop := run()
	defer func() { stop() }()
	f.ask("POST", "films/keep", "")
	f.until("ready", func() bool { return f.ask("GET", "films/keep", "").State == "ready" })
	got := f.ask("GET", "films/keep", "")
	if got.Titles != 4 || got.Unrecognized != 0 || got.Collections != 1 || !slices.Equal(got.CollectionsOf, []string{"Harbour Collection"}) || got.CollectionsUnread || len(got.CollectionNeeds) > 0 ||
		!slices.Equal(got.Missing, []arrMissingFilm{{core.MovieKey(702).String(), "Harbour 702", 2020}}) || got.MissingFilms != 1 {
		t.Fatalf("%+v", got)
	}

	// TMDB has not said yet what is in it: that holds up no title, and nothing is switched on.
	f.ask("POST", "films/keep/confirm", `{"collections":true}`)
	failed := func() bool { return f.count(`SELECT COUNT(*) FROM keep_imports WHERE tries>0`) == 1 }
	f.until("tried", failed)
	if got := f.ask("GET", "films/keep", ""); got.State != "running" || got.Titles != 0 || got.Collections != 1 {
		t.Fatalf("%+v", got)
	}
	if n := f.count(`SELECT COUNT(*) FROM keep_lists`); n != 0 || specs() != 1 {
		t.Fatalf("%d lists, %d collections", n, specs())
	}
	made, err := f.collections.WholeFranchises(t.Context())
	if err != nil || len(made[500]) != 1 {
		t.Fatal(made, err)
	}
	build := func(at time.Time, films ...int64) {
		t.Helper()
		f.said(500, at, films...)
		if err := f.collections.BuildStored(t.Context(), made[500][0]); err != nil {
			t.Fatal(err)
		}
	}
	// Another server leads, Radarr is off, and TMDB says it. What Radarr has in any state, also in
	// another collection, and what it excludes is left alone, and what is out by now. Of a film
	// that the collection does not have nothing is noted.
	stop()
	off.Store(true)
	asked := calls.Load()
	build(old, 701, 702, 703, 704, 705, 706, 707, 708)
	f.exec(`UPDATE keep_imports SET after_at=0`)
	stop = run()
	f.until("done", func() bool { return f.ask("GET", "films/keep", "").State == "none" })
	if n := f.count(`SELECT COUNT(*) FROM keep_lists WHERE enabled=1 AND now_on=1 AND releases>0`); n != 1 || specs() != 1 {
		t.Fatalf("%d lists, %d collections", n, specs())
	}
	before := map[int64]string{701: "before", 702: "before", 703: "before", 706: "before", 707: "before", 708: "before"}
	if got := f.states(); !maps.Equal(got, before) || calls.Load() != asked {
		t.Fatalf("%v, Radarr asked %d times", got, calls.Load()-asked)
	}
	if n := f.count(`SELECT COUNT(*) FROM keep_titles`) + f.count(`SELECT COUNT(*) FROM keep_imports`); n != 0 {
		t.Errorf("%d titles are kept, or rows of the import are left", n)
	}

	// They come out, after the day of the import.
	f.exec(`UPDATE keep_lists SET releases=?`, old.AddDate(0, 0, -20).UnixMilli())
	for _, id := range []int64{703, 704, 705, 706, 707, 708} {
		f.film(id, old)
	}
	build(time.Now(), 701, 702, 703, 704, 705, 706, 707, 708)
	f.until("the new ones", func() bool { return f.states()[704] != "" && f.states()[705] != "" })
	comes := func(state string) bool { return state == "waiting" || state == "kept" }
	now := f.states()
	new4, new5 := now[704], now[705]
	delete(now, 704)
	delete(now, 705)
	if !comes(new4) || !comes(new5) || !maps.Equal(now, before) {
		t.Errorf("%v, %q, %q", now, new4, new5)
	}

	// What was switched off here is not switched on by another import.
	f.exec(`UPDATE keep_lists SET enabled=0`)
	off.Store(false)
	f.ask("POST", "films/keep", "")
	f.until("ready again", func() bool { return f.ask("GET", "films/keep", "").State == "ready" })
	if got := f.ask("GET", "films/keep", ""); got.Collections != 0 {
		t.Errorf("%+v", got)
	}
	f.ask("POST", "films/keep/confirm", `{"collections":true}`)
	f.until("done again", func() bool { return f.ask("GET", "films/keep", "").State == "none" })
	if n := f.count(`SELECT COUNT(*) FROM keep_lists WHERE enabled=1`); n != 0 || specs() != 1 {
		t.Errorf("%d lists are on, %d collections", n, specs())
	}
}

// A collection that is there already is taken if it is just that one and all of it, and one
// that is a list already stays as a person has it.
func TestImportedCollectionThatIsThere(t *testing.T) {
	out := time.Now().AddDate(-2, 0, 0)
	f := newFollowed(t, map[int64]time.Time{801: out, 802: out})
	ctx := t.Context()
	f.said(600, time.Now(), 801, 802)
	mine := func(name string, change func(*core.CollectionSpec)) {
		t.Helper()
		sp := core.CollectionSpec{Name: name, MediaType: "movie", Match: "all", Sort: "released", Refresh: "daily", BrowseInApps: true, Sources: []core.CollectionSource{{Kind: "tmdbCollection", ID: 600}}}
		change(&sp)
		if _, err := f.collections.CreateSpec(ctx, sp); err != nil {
			t.Fatal(err)
		}
	}
	mine("Only one", func(sp *core.CollectionSpec) { sp.Limit = 1 })
	mine("Without one", func(sp *core.CollectionSpec) { sp.ExcludeKeys = []string{core.MovieKey(801).String()} })
	mine("Of a library", func(sp *core.CollectionSpec) { sp.ContentScope = []string{"library:2"} })
	mine("With others", func(sp *core.CollectionSpec) {
		sp.Sources = append(sp.Sources, core.CollectionSource{Kind: "titles", Keys: []string{core.MovieKey(801).String()}})
	})
	specs := func() int {
		return f.count(`SELECT COUNT(*) FROM collections_specs WHERE spec_json LIKE '%"tmdbCollection"%'`)
	}
	source, there := "", false
	var still func(context.Context, *sql.Tx) (bool, error)
	isStill := func() bool {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		is, err := still(ctx, tx)
		if err != nil {
			t.Fatal(err)
		}
		return is
	}
	follow := func() {
		t.Helper()
		at, err := (&arrImporter{app: f.App}).follow(ctx, "Harbour Collection", keep.ImportCollection{TMDB: 600})
		if err != nil {
			t.Fatal(err)
		}
		if source, there = at.Source, at.There; !there && len(at.Reading.Titles) != 2 {
			t.Errorf("read as %+v", at.Reading)
		}
		if still = at.Still; !there && !isStill() {
			t.Error("it is not that collection")
		}
	}
	follow()
	made, err := f.collections.WholeFranchises(ctx)
	if err != nil || len(made[600]) != 1 || specs() != 5 {
		t.Fatal(made, specs(), err)
	}
	if source != keptListSource(keptCollection, made[600][0]) {
		t.Fatalf("not the whole one: %s", source)
	}
	if follow(); specs() != 5 || there {
		t.Errorf("%d collections, a list: %t", specs(), there)
	}
	// Somebody makes another one of it right then: it is not switched on for this import.
	f.exec(`UPDATE collections_specs SET spec_json=REPLACE(spec_json,'"id":600','"id":601') WHERE id=?`, made[600][0])
	if isStill() {
		t.Error("another collection is taken for it")
	}
	f.exec(`UPDATE collections_specs SET spec_json=REPLACE(spec_json,'"id":601','"id":600') WHERE id=?`, made[600][0])
	// A person has all of it kept, in another collection that is whole too: that is the one.
	mine("All of it", func(*core.CollectionSpec) {})
	if made, err = f.collections.WholeFranchises(ctx); err != nil || len(made[600]) != 2 {
		t.Fatal(made, err)
	}
	theirs := keptListSource(keptCollection, made[600][1])
	if err := f.collections.BuildStored(ctx, made[600][1]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.keptService().SwitchOnList(ctx, keep.Principal{ID: 1, Owner: true}, keep.ListChoice{Source: theirs}); err != nil {
		t.Fatal(err)
	}
	if follow(); source != theirs || !there || specs() != 6 {
		t.Errorf("%s, not %s; %d collections", source, theirs, specs())
	}
}

// While TMDB has not said what is in a collection, or something of it cannot be read, it is no
// reading: two films that Ether happens to know are not its beginning.
func TestUnsaidCollectionIsNoList(t *testing.T) {
	out := time.Now().AddDate(-2, 0, 0)
	films := map[int64]time.Time{}
	for id := int64(901); id <= 902; id++ {
		films[id] = out
	}
	f := newFollowed(t, films)
	ctx := t.Context()
	f.exec(`UPDATE catalog_titles SET collection_id=650,collection_name='Harbour Collection'`)
	id, err := f.collections.MakeFranchise(ctx, 650, "Harbour Collection")
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.collections.MakeFranchise(ctx, 650, "Harbour Collection")
	if err != nil || again != id {
		t.Fatalf("%d and %d, %v", id, again, err)
	}
	source := keptListSource(keptCollection, id)
	build := func() {
		t.Helper()
		if err := f.collections.BuildStored(ctx, id); err != nil && !errors.Is(err, collections.ErrListNotBuilt) {
			t.Log(err)
		}
	}
	on := func(now bool) error {
		_, err := f.keptService().SwitchOnList(ctx, keep.Principal{ID: 1, Owner: true}, keep.ListChoice{Source: source, Now: now})
		return err
	}
	build()
	for _, now := range []bool{true, false} {
		if err := on(now); !errors.Is(err, keep.ErrListUnread) {
			t.Errorf("from now on %t: %v", now, err)
		}
	}
	all := []int64{901, 902, 903, 904, 905, 906, 907, 908}
	for _, n := range all[2:] {
		f.film(n, out)
	}
	f.said(650, time.Now().Add(-time.Hour), all...)
	build()
	if err := on(true); err != nil {
		t.Fatal(err)
	}
	if got := f.states(); len(got) != 8 || slices.ContainsFunc(slices.Collect(maps.Values(got)), func(s string) bool { return s != "before" }) {
		t.Errorf("the first real reading: %v", got)
	}
	f.exec(`DELETE FROM catalog_titles WHERE key=?`, int64(core.MovieKey(903)))
	f.said(650, time.Now(), append(all, 909)...)
	build()
	if _, err := f.readStoredList(ctx, source); !errors.Is(err, keep.ErrListUnread) {
		t.Errorf("with a gap: %v", err)
	}
}

// A Radarr that does not say its collections has none of them kept, whatever it answers in their
// place. One that is too old for them says its version.
func TestArrImportWithoutItsCollections(t *testing.T) {
	const follows, version = `[{"id":1,"title":"Harbour Collection","tmdbId":500,"monitored":true,"movies":[]}]`, `{"version":"3.2.2.5080"}`
	for _, tc := range []struct {
		name                string
		collection, version string // "" for a 404
		unread              bool
		old                 string
		collections         int
	}{
		{"said", follows, version, false, "", 1},
		{"too old", "", version, true, "3.2.2.5080", 0},
		{"new enough, and not reached", "", `{"version":"5.4.6.8723"}`, true, "", 0},
		{"the first that has them", "", `{"version":"4.2.0.6370"}`, true, "", 0},
		{"something else answers", "", "", true, "", 0},
		{"no list", "{}", version, true, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				says := map[string]string{"/api/v3/movie": `[{"id":1,"title":"Harbour 701","year":2020,"tmdbId":701,"monitored":true,"qualityProfileId":4}]`,
					"/api/v3/collection": tc.collection, "/api/v3/system/status": tc.version, "/api/v3/qualityprofile": `[]`}[r.URL.Path]
				if says == "" {
					http.NotFound(w, r)
					return
				}
				fmt.Fprint(w, says)
			}))
			t.Cleanup(radarr.Close)
			f := newFollowed(t, nil, config.ArrIntegration{ID: "films", Kind: "radarr", Name: "Films", URL: radarr.URL, APIKey: "key"})
			f.ask("POST", "films/keep", "")
			f.exec(`UPDATE keep_imports SET step=? WHERE step<?`, keep.ImportReady, keep.ImportReady)
			if got := f.ask("GET", "films/keep", ""); got.CollectionsUnread != tc.unread || got.ServerTooOld != tc.old || got.Collections != tc.collections {
				t.Errorf("%+v", got)
			}
		})
	}
}

// A name that another server gives keeps no address and no key, and is no longer than that of a
// collection may be. One of which nothing is left is a number.
func TestImportedNames(t *testing.T) {
	long := strings.Repeat("\u6e2f", 60) // three bytes each
	for name, want := range map[string]string{"Harbour Collection": "Harbour Collection", "  Harbour ": "Harbour", "": "Collection 5",
		"http://films.example/api?apikey=0123456789abcdef": "Collection 5", "Harbour apikey=0123456789abcdef0123": "",
		long: strings.Repeat("\u6e2f", 40)} {
		got := outsideName(name, "Collection 5")
		if strings.Contains(got, "0123456789abcdef") || want != "" && got != want {
			t.Errorf("%q is called %q", name, got)
		}
	}
}

// What a server calls by a number that cannot be is left out and counted as not read, a title or
// a collection, and is nothing else by that.
func TestArrImportOfImpossibleNumbers(t *testing.T) {
	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/movie":
			fmt.Fprint(w, `[{"id":-500,"title":"Below Zero","tmdbId":701,"monitored":true,"qualityProfileId":4},{"id":4294967296,"title":"Beyond","tmdbId":702,"monitored":true},{"id":3,"title":"Harbour","tmdbId":-9,"monitored":true},
 {"id":4,"title":"Harbour 704","tmdbId":704,"monitored":true,"qualityProfileId":4}]`)
		case "/api/v3/collection":
			fmt.Fprint(w, `[{"title":"Harbour Collection","tmdbId":500,"monitored":true,"movies":[{"tmdbId":-1,"status":"released"},{"tmdbId":99999999999,"status":"released"}]},{"title":"Odd Collection","tmdbId":-7,"monitored":true},{"title":"Vast Collection","tmdbId":2147483648,"monitored":true}]`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(radarr.Close)
	f := newFollowed(t, nil, config.ArrIntegration{ID: "films", Kind: "radarr", Name: "Films", URL: radarr.URL, APIKey: "key"})
	f.ask("POST", "films/keep", "")
	if n := f.count(`SELECT COUNT(*) FROM keep_imports WHERE item<0`); n != 2 { // the collection, and what Radarr has
		t.Errorf("%d rows are no titles", n)
	}
	f.exec(`UPDATE keep_imports SET step=?,title_key=? WHERE step<?`, keep.ImportReady, core.MovieKey(704), keep.ImportReady)
	got := f.ask("GET", "films/keep", "")
	var names []string
	for _, l := range got.LeftOut {
		names = append(names, l.Name+" "+l.Why)
	}
	if want := []string{"Below Zero unread", "Beyond unread", "Harbour unread", "Odd Collection unread", "Vast Collection unread"}; !slices.Equal(names, want) || got.Titles != 6 || got.Films != 1 || got.Collections != 1 || got.MissingFilms != 0 {
		t.Errorf("%q, %+v", names, got)
	}
}

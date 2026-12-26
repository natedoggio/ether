package collections

import (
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
)

// traktAnswers are the lists of a Trakt account by their name.
type traktAnswers struct {
	films map[string][]int
	says  map[string]bool // it counts its entries
	hides int             // and this many more than come
	cut   map[string]bool // its first page of two is empty
	asked int
	then  func() // done once, while the next answer is waited for
}

func (l *traktAnswers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.asked++
	if then := l.then; then != nil {
		l.then = nil
		then()
	}
	_, name, _ := strings.Cut(strings.TrimSuffix(r.URL.Path, "/items"), "/lists/")
	var items []string
	for _, n := range l.films[name] {
		items = append(items, fmt.Sprintf(`{"type":"movie","movie":{"title":"Film %d","year":2000,"ids":{"tmdb":%d}}}`, n, 700000+n))
	}
	if len(items) > 0 {
		w.Header().Set("X-Pagination-Page-Count", "1")
	}
	if l.cut[name] {
		w.Header().Set("X-Pagination-Page-Count", "2")
		items = nil
	}
	if l.says[name] {
		w.Header().Set("X-Pagination-Item-Count", strconv.Itoa(len(items)+l.hides))
	}
	fmt.Fprint(w, "["+strings.Join(items, ",")+"]")
}

func traktSource(name string) core.CollectionSource {
	return core.CollectionSource{Kind: "traktList", URL: "https://trakt.tv/users/alice/lists/" + name}
}

// newTraktLists is a collection of the lists a and b, with films 1 to 3 on a and 4 to 6 on b.
func newTraktLists(t *testing.T, from ...string) (*longListFixture, *traktAnswers, string) {
	t.Helper()
	f := newLongListFixture(t, 20, 0)
	l := &traktAnswers{films: map[string][]int{"a": filmRange(1, 3), "b": filmRange(4, 6)}, says: map[string]bool{}}
	srv := httptest.NewServer(l)
	t.Cleanup(srv.Close)
	f.svc.bases.TraktAPI = srv.URL
	sp := core.CollectionSpec{Name: "Lists", MediaType: MediaMovie, Match: MatchAll, Sort: "source", Refresh: RefreshDaily}
	for _, name := range from {
		sp.Sources = append(sp.Sources, traktSource(name))
	}
	made, err := f.svc.CreateSpecDeferred(t.Context(), sp)
	if err != nil {
		t.Fatal(err)
	}
	return f, l, made.ID
}

// Whether a list that answers with nothing had titles goes by the list, wherever it stands
// among others of the same kind, and not by what the owner was told of it.
func TestSilentListAmongOthers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func(l *traktAnswers) // what the stored build found
		then  func(l *traktAnswers)
		turn  bool   // the lists change places in between
		kept  string // what the owner is told of the list, "" if the build is stored
		want  []int
	}{
		{"both had titles", nil, func(l *traktAnswers) { l.films["b"] = nil }, false, "(list 2 of this collection)", filmRange(1, 6)},
		{"nobody knows any of its titles", nil, func(l *traktAnswers) { l.films["b"] = []int{98, 99} }, false, "(list 2 of this collection)", filmRange(1, 6)},
		{"nobody knew any of its titles before", func(l *traktAnswers) { l.films["b"] = []int{98, 99} }, func(l *traktAnswers) { l.films["a"] = filmRange(1, 2) }, false, "", filmRange(1, 2)},
		{"the other one had none", func(l *traktAnswers) { l.films["a"] = nil }, func(l *traktAnswers) { l.films["a"], l.films["b"] = filmRange(1, 3), nil },
			false, "(list 2 of this collection)", filmRange(4, 6)},
		{"this one had none", func(l *traktAnswers) { l.films["a"] = nil }, func(l *traktAnswers) { l.films["b"] = filmRange(4, 5) }, false, "", filmRange(4, 5)},
		{"it had none, and they changed places", func(l *traktAnswers) { l.films["a"] = nil }, func(l *traktAnswers) { l.films["b"] = filmRange(4, 5) }, true, "", filmRange(4, 5)},
		{"it had titles, and they changed places", nil, func(l *traktAnswers) { l.films["b"] = nil }, true, "(list 1 of this collection)", filmRange(1, 6)},
		{"it was said to be empty, and is silent now", func(l *traktAnswers) { l.films["a"], l.says["a"] = nil, true }, func(l *traktAnswers) { l.says["a"] = false }, false, "", filmRange(4, 6)},
		{"it was silent, and the other one is said to be empty", func(l *traktAnswers) { l.films["a"] = nil }, func(l *traktAnswers) { l.films["b"], l.says["b"] = nil, true }, false, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, l, id := newTraktLists(t, "a", "b")
			if tc.first != nil {
				tc.first(l)
			}
			f.mustRun(id, true)
			tc.then(l)
			if tc.turn {
				sp := f.row(id).view()
				slices.Reverse(sp.Sources)
				f.now = f.now.Add(25 * time.Hour) // the last answers are not used again
				if _, err := f.svc.UpdateSpec(t.Context(), id, sp); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				err := f.run(t.Context(), id, true)
				if (tc.kept == "") != (err == nil) || err != nil && (!errors.Is(err, errIncompleteBuild) || !strings.Contains(err.Error(), tc.kept)) {
					t.Fatalf("built with %v", err)
				}
				f.wantStored(id, tc.want)
				kept := slices.DeleteFunc(f.row(id).warnings, func(w string) bool { return !strings.Contains(w, "are kept") })
				if len(kept) != min(len(tc.kept), 1) {
					t.Errorf("warnings %v", kept)
				}
			}
		})
	}
}

// Titles picked by hand are all there are, also by a build of an older version, which says
// neither how far it read nor how many members it stored.
func TestPickedTitlesOfAnOlderBuild(t *testing.T) {
	f := newLongListFixture(t, 3, 0)
	id := f.create(core.CollectionSource{Kind: "titles", Keys: []string{core.MovieKey(700001).String(), core.MovieKey(700002).String()}})
	f.mustRun(id, true)
	if _, err := f.svc.db.ExecContext(t.Context(), `UPDATE collections_specs SET lists_read='',member_count=-1`); err != nil {
		t.Fatal(err)
	}
	if got, err := f.svc.ReadStoredList(t.Context(), f.row(id).id); err != nil || got.Longer || got.Gaps || !got.InOrder || len(got.Titles) != 2 {
		t.Errorf("read as %+v, %v", got, err)
	}
}

// A build of an older version does not say what its lists had. It warned of the empty ones.
func TestSilentListOfAnOlderBuild(t *testing.T) {
	f, _, id := newTraktLists(t, "a")
	f.mustRun(id, true)
	if _, err := f.svc.db.ExecContext(t.Context(), `UPDATE collections_specs SET lists_read=''`); err != nil {
		t.Fatal(err)
	}
	if got, err := f.svc.ReadStoredList(t.Context(), f.row(id).id); err != nil || !got.Longer || !got.Gaps || got.InOrder {
		t.Errorf("one list in its own order is read as %+v, %v", got, err)
	}
	for _, had := range []bool{true, false} {
		f, l, id := newTraktLists(t, "a", "b")
		if !had {
			l.films["a"] = nil
		}
		f.mustRun(id, true)
		if _, err := f.svc.db.ExecContext(t.Context(), `UPDATE collections_specs SET lists_read=''`); err != nil {
			t.Fatal(err)
		}
		got, err := f.svc.ReadStoredList(t.Context(), f.row(id).id)
		if err != nil || !got.Longer || got.InOrder {
			t.Errorf("read as %+v, %v", got, err)
		}
		l.films["a"] = nil
		if err := f.run(t.Context(), id, true); (err != nil) != had {
			t.Errorf("a list that had titles %t: %v", had, err)
		}
	}
}

// An edit of the collection is no word on its lists: what one had stays until it answers,
// or until a person builds the collection again. A list that takes the place of another one
// is believed.
func TestSilentListOfAnEditedCollection(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(sp *core.CollectionSpec)
		want []int
	}{
		{"a title by hand", func(sp *core.CollectionSpec) {
			sp.Sources = append(sp.Sources, core.CollectionSource{Kind: "titles", Keys: []string{core.MovieKey(700009).String()}})
		}, filmRange(1, 3)},
		{"another order", func(sp *core.CollectionSpec) { sp.Sort = "title" }, filmRange(1, 3)},
		{"a limit", func(sp *core.CollectionSpec) { sp.Limit = 2 }, filmRange(1, 3)},
		{"a rule", func(sp *core.CollectionSpec) {
			sp.Rules = []core.CollectionRule{{Field: "year", Op: "gte", Value: []byte("1990")}}
		}, filmRange(1, 3)},
		{"another list", func(sp *core.CollectionSpec) { sp.Sources = []core.CollectionSource{traktSource("c")} }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, l, id := newTraktLists(t, "a")
			f.mustRun(id, true)
			l.films["a"], f.now = nil, f.now.Add(25*time.Hour)
			sp := f.row(id).view()
			tc.edit(&sp)
			if _, err := f.svc.UpdateSpec(t.Context(), id, sp); err != nil {
				t.Fatal(err)
			}
			f.now = f.now.Add(time.Minute)
			f.svc.RunDue(t.Context())
			f.wantStored(id, tc.want)
			if tc.want == nil {
				return
			}
			if ms, err := f.svc.membersForRaw(t.Context(), f.row(id), true); err != nil || len(ms.keys) != len(tc.want) {
				t.Errorf("whoever opens it gets %+v, %v", ms, err)
			}
			if errs := f.svc.BulkAction(t.Context(), []string{id}, "rebuild"); errs[0] != nil {
				t.Fatal(errs)
			}
			f.now = f.now.Add(time.Minute)
			f.svc.RunDue(t.Context())
			if films, _ := f.stored(id); slices.ContainsFunc(films, func(n int) bool { return n <= 3 }) {
				t.Errorf("films %v once a person had it built", films)
			}
		})
	}
}

// refusals are what a list can answer that refuses a build.
var refusals = map[string]http.HandlerFunc{
	"nothing": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[]`) },
	"nothing that can be used": func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[{}]`)
	},
	"cut off": func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Pagination-Page-Count", "2")
		w.Header().Set("X-Has-More", "true")
		fmt.Fprint(w, `[]`)
	},
	"no list":  func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `<html>`) },
	"an error": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusBadGateway) },
}

// A build that is refused, for whatever reason, is tried again at the collection's next
// regular time, and not at every pass. So is that of an edit, and of a press that failed:
// then all is as it was before the press, and the owner is told why.
func TestRefusedBuildRests(t *testing.T) {
	for _, src := range []core.CollectionSource{traktSource("a"), {Kind: "mdblist", URL: "https://mdblist.com/lists/alice/a?sort=rank&order=asc"}} {
		for name, refuse := range refusals {
			t.Run(src.Kind+" "+name, func(t *testing.T) {
				f := newLongListFixture(t, 9, 0)
				answer := func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, `[{"type":"movie","mediatype":"movie","tmdb_id":700001,"title":"Film 1","movie":{"title":"Film 1","ids":{"tmdb":700001}}}]`)
				}
				asked := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked++; answer(w, r) }))
				defer srv.Close()
				f.svc.bases.TraktAPI, f.svc.bases.MDBList = srv.URL, srv.URL
				id := f.create(src)
				// passes lets the schedule run for so long, and is how often the list was asked.
				passes := func(long time.Duration) int {
					t.Helper()
					asked = 0
					for end := f.now.Add(long); f.now.Before(end); {
						f.now = f.now.Add(15 * time.Minute)
						f.svc.RunDue(t.Context())
					}
					return asked
				}
				if n := passes(12 * time.Hour); n != 1 {
					t.Fatalf("built with %d questions", n)
				}
				had, built := f.row(id).listsRead, f.row(id).lastBuilt
				answer = refuse
				kept := func(what string) {
					t.Helper()
					f.wantStored(id, filmRange(1, 1))
					if row := f.row(id); row.listsRead != had || !row.lastBuilt.Equal(built) || len(row.warnings) == 0 {
						t.Errorf("%s: %s, built %v, warnings %v", what, row.listsRead, row.lastBuilt, row.warnings)
					}
				}
				if n := passes(48 * time.Hour); n != 2 {
					t.Errorf("asked %d times in two days", n)
				}
				kept("by the schedule")
				if _, err := f.svc.EditMembers(t.Context(), id, []core.RatingKey{core.MovieKey(700009)}, nil, nil); err != nil {
					t.Fatal(err)
				}
				if n := passes(24 * time.Hour); n > 2 {
					t.Errorf("asked %d times in the day of an edit", n)
				}
				kept("after an edit")
				if errs := f.svc.BulkAction(t.Context(), []string{id}, "rebuild"); errs[0] != nil {
					t.Fatal(errs)
				}
				if f.row(id).listsRead != had {
					t.Error("a press changed what is stored")
				}
				n := passes(15 * time.Minute)
				if name == "nothing" {
					f.wantStored(id, []int{9}) // the film that was added by hand
					return
				}
				kept("after a press")
				if more := passes(24 * time.Hour); n != 1 || more > 2 {
					t.Errorf("asked %d times for a press, and then %d in a day", n, more)
				}
				// Nobody asks any more: a silent answer empties nothing.
				answer = refusals["nothing"]
				passes(48 * time.Hour)
				kept("later")
			})
		}
	}
}

// A press is for the collection as it is then. One that comes during the build of an edit
// is built after that, and an edit ends one that is still waiting.
func TestPressAndEdit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		do       func(f *longListFixture, l *traktAnswers, id string) error
		believed bool
	}{
		{"a press while an edit is built", func(f *longListFixture, l *traktAnswers, id string) error {
			var pressed error
			l.then = func() { pressed = f.svc.BulkAction(f.t.Context(), []string{id}, "rebuild")[0] }
			_, err := f.svc.EditMembers(f.t.Context(), id, []core.RatingKey{core.MovieKey(700009)}, nil, nil)
			f.svc.RunDue(f.t.Context())
			f.wantStored(id, filmRange(1, 3)) // the edit does not believe the list
			return errors.Join(err, pressed)
		}, true},
		{"titles picked by hand after a press", func(f *longListFixture, _ *traktAnswers, id string) error {
			err := f.svc.BulkAction(f.t.Context(), []string{id}, "rebuild")[0]
			_, edit := f.svc.EditMembers(f.t.Context(), id, []core.RatingKey{core.MovieKey(700009)}, nil, nil)
			return errors.Join(err, edit)
		}, false},
		{"another order after a press", func(f *longListFixture, _ *traktAnswers, id string) error {
			err := f.svc.BulkAction(f.t.Context(), []string{id}, "rebuild")[0]
			sp := f.row(id).view()
			sp.Sort = "title"
			_, edit := f.svc.UpdateSpec(f.t.Context(), id, sp)
			return errors.Join(err, edit)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, l, id := newTraktLists(t, "a")
			f.mustRun(id, true)
			l.films["a"], f.now = nil, f.now.Add(25*time.Hour)
			if err := tc.do(f, l, id); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				f.now = f.now.Add(time.Minute)
				f.svc.RunDue(t.Context())
			}
			if films, _ := f.stored(id); slices.Contains(films, 1) == tc.believed {
				t.Errorf("films %v", films)
			}
		})
	}
}

// A build that is refused before its time keeps the regular one.
func TestEarlyRefusalKeepsTheTime(t *testing.T) {
	f := newLongListFixture(t, 3, 0)
	down, asked := false, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked++; down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `[{"mediatype":"movie","tmdb_id":700001,"title":"Film 1"}]`)
	}))
	defer srv.Close()
	f.svc.bases.MDBList = srv.URL
	id := f.create(core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/alice/a?sort=rank&order=asc"})
	f.svc.RunDue(t.Context())
	built := f.now
	down = true
	for _, at := range []struct {
		hour  int
		press bool
		want  int
	}{{6, true, 1}, {7, false, 0}, {23, false, 0}, {25, false, 1}, {26, false, 0}} {
		asked, f.now = 0, built.Add(time.Duration(at.hour)*time.Hour)
		if at.press {
			if errs := f.svc.BulkAction(t.Context(), []string{id}, "rebuild"); errs[0] != nil {
				t.Fatal(errs)
			}
		}
		if f.svc.RunDue(t.Context()); asked != at.want {
			t.Errorf("asked %d times after %d hours, want %d", asked, at.hour, at.want)
		}
	}
}

// Titles that are still being matched hurry nothing beside a list that was cut off.
func TestMatchingBesideACutOffList(t *testing.T) {
	for _, cut := range []bool{false, true} {
		f, l, id := newTraktLists(t, "a", "b")
		f.svc.RunDue(t.Context())
		f.tmdb.films, l.films["a"], l.cut = 250, filmRange(1, 250), map[string]bool{"b": cut}
		f.now = f.now.Add(25 * time.Hour)
		f.svc.RunDue(t.Context())
		f.wantStored(id, filmRange(1, 6))
		retry, waits := f.svc.nextRefresh(f.row(id))
		if long := retry.next.Sub(f.now) > time.Hour; !waits || long != cut {
			t.Errorf("cut off %t: tried again in %v", cut, retry.next.Sub(f.now))
		}
	}
}

// A long list whose titles are still being matched does not wait for its next regular time:
// each try gets some more of them.
func TestMatchingDoesNotRest(t *testing.T) {
	f := newLongListFixture(t, 1, 0)
	f.lists.films = filmRange(1, 1)
	id := f.create(longListSources["Trakt"])
	f.svc.RunDue(t.Context())
	f.tmdb.films, f.lists.films = 250, filmRange(1, 250)
	f.now = f.now.Add(25 * time.Hour)
	for range 10 {
		f.now = f.now.Add(time.Minute)
		f.svc.RunDue(t.Context())
	}
	f.wantStored(id, filmRange(1, 250))
}

// A list that is empty still is read anew each time: whoever counts the readings without a
// title gets on. So is one with the same titles as before.
func TestSameListIsANewReading(t *testing.T) {
	for _, films := range [][]int{nil, filmRange(1, 3)} {
		f, l, id := newTraktLists(t, "a")
		f.mustRun(id, true)
		l.films["a"], l.says["a"] = films, true
		last := int64(0)
		for range 3 {
			f.now = f.now.Add(25 * time.Hour)
			f.svc.RunDue(t.Context())
			got, err := f.svc.ReadStoredList(t.Context(), f.row(id).id)
			if err != nil || len(got.Titles) != len(films) || got.Built <= last {
				t.Fatalf("%d films: %+v after %d, %v", len(films), got, last, err)
			}
			last = got.Built
		}
	}
}

// A list of which something never comes goes on being refreshed. Nothing counts as gone
// from it, not even among its first ones, for nobody knows where the gap is.
func TestListWithAGap(t *testing.T) {
	f, l, id := newTraktLists(t, "a")
	for _, tc := range []struct {
		films []int
		hides int
		sure  bool
	}{{filmRange(1, 3), 0, true}, {filmRange(2, 5), 1, false}, {filmRange(3, 6), 1, false}, {filmRange(3, 6), 0, true}} {
		l.films["a"], l.says["a"], l.hides = tc.films, true, tc.hides
		f.now = f.now.Add(25 * time.Hour)
		f.svc.RunDue(t.Context())
		f.wantStored(id, tc.films)
		got, err := f.svc.ReadStoredList(t.Context(), f.row(id).id)
		if err != nil || got.Partial || got.Longer == tc.sure || got.Gaps == tc.sure || got.InOrder != tc.sure || (len(f.row(id).warnings) == 0) != tc.sure {
			t.Errorf("%+v: read as %+v, warnings %v, %v", tc, got, f.row(id).warnings, err)
		}
	}
}

// Who reads a collection as a list is told whether there is more of it than it has, and
// whether that comes after what it has. Nothing else says so: not its number of titles.
func TestStoredListThatIsLonger(t *testing.T) {
	for name, src := range longListSources {
		t.Run(name, func(t *testing.T) {
			f := newLongListFixture(t, 400, 250)
			for _, tc := range []struct {
				listed, limit   int
				sort            string
				beside          bool // another list
				longer, inOrder bool
			}{
				{400, 0, "source", false, true, true},
				{251, 0, "source", false, true, true},
				{250, 0, "source", false, false, true},
				{20, 0, "source", false, false, true},
				{400, 10, "source", false, false, true}, // the first ten were read
				{400, 0, "title", false, true, false},
				{400, 10, "title", false, true, false}, // ten of those that were read
				{20, 10, "title", false, false, true},
				{400, 0, "source", true, true, false},
			} {
				f.lists.films = filmRange(1, tc.listed)
				sp := core.CollectionSpec{Name: fmt.Sprint("Longer ", tc), MediaType: MediaMovie,
					Sources: []core.CollectionSource{src}, Match: MatchAll, Sort: tc.sort, Refresh: RefreshDaily, Limit: tc.limit}
				if tc.beside {
					sp.Sources = append(sp.Sources, core.CollectionSource{Kind: "titles", Keys: []string{core.MovieKey(700399).String()}})
				}
				made, err := f.svc.CreateSpecDeferred(t.Context(), sp)
				if err != nil {
					t.Fatal(err)
				}
				f.mustRun(made.ID, true)
				row := f.row(made.ID)
				got, err := f.svc.ReadStoredList(t.Context(), row.id)
				if err != nil || got.Longer != tc.longer || got.InOrder != tc.inOrder || got.Gaps || got.Partial || len(got.Titles) == 0 {
					t.Errorf("%+v: longer %t, in order %t, partial %t, %d titles, %v", tc, got.Longer, got.InOrder, got.Partial, len(got.Titles), err)
				}
				if tc.limit == 0 && row.itemCount != len(got.Titles) {
					t.Errorf("%+v: counts %d of %d titles", tc, row.itemCount, len(got.Titles))
				}
			}
		})
	}
}

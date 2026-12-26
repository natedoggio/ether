package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func storedListService(t *testing.T) (*Service, *sql.DB) {
	t.Helper()
	db := store.OpenTest(t)
	if store.DialectOf(db) == store.SQLite { // a file, for connections that work side by side
		var err error
		if db, err = store.Open(t.Context(), t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	}
	return &Service{db: db, log: slog.Default()}, db
}

func outsideList(url string) core.CollectionSource {
	return core.CollectionSource{Kind: "mdblist", URL: url}
}

func putStoredList(t *testing.T, db *sql.DB, id int64, sp core.CollectionSpec, built int64, hash string, keys ...core.RatingKey) {
	t.Helper()
	raw, err := json.Marshal(sp)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO collections_specs(id,spec_json,created_at,updated_at,last_built_at,build_hash) VALUES(?,?,1,1,?,?)`, id, string(raw), built, hash)
	for i, k := range keys {
		exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(?,?,?,1)`, id, i, int64(k))
	}
}

func TestReadStoredList(t *testing.T) {
	s, db := storedListService(t)
	film, show, season, last := core.MovieKey(1), core.ShowKey(2), core.SeasonKey(2, 1), core.MovieKey(3)
	sources := []core.CollectionSource{outsideList("https://lists.example/a")}
	all := []core.RatingKey{film, season, show, last}
	put := func(id int64, limit int, built int64, hash string) {
		putStoredList(t, db, id, core.CollectionSpec{Sources: sources, Limit: limit}, built, hash, all...)
	}
	put(1, 0, 100, "h")
	put(2, 3, 100, "h")
	put(3, 0, 0, "")
	put(4, 0, 100, "") // edited since the build
	putStoredList(t, db, 5, core.CollectionSpec{Sources: []core.CollectionSource{{Kind: "tmdbList", List: "popular"}}}, 100, "h", film)
	putStoredList(t, db, 6, core.CollectionSpec{Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{film.String()}}}}, 100, "h", film)
	many := make([]core.RatingKey, 12)
	for i := range many {
		many[i] = core.MovieKey(int64(100 + i))
	}
	putStoredList(t, db, 9, core.CollectionSpec{Sources: sources, RankedTop10: true}, 100, "h", many...)
	putStoredList(t, db, 10, core.CollectionSpec{Sources: sources}, 100, "h", film)
	if _, err := db.Exec(`UPDATE collections_specs SET partial_build=1 WHERE id=10`); err != nil {
		t.Fatal(err)
	}
	putStoredList(t, db, 11, core.CollectionSpec{Sources: sources}, 100, "h", film)
	if _, err := db.Exec(`UPDATE collections_specs SET owner_user_id=7 WHERE id=11`); err != nil {
		t.Fatal(err)
	}
	putStoredList(t, db, 7, core.CollectionSpec{Sources: sources}, 100, "h") // built and empty
	if _, err := db.Exec(`UPDATE collections_members SET shared=0 WHERE spec_id=1 AND pos=3`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id     int64
		titles []core.RatingKey
		byHand bool
		err    error
	}{
		{1, []core.RatingKey{film, show}, false, nil},
		{2, []core.RatingKey{film, show}, false, nil}, // the limit counts what the collection shows
		{3, nil, false, ErrListNotBuilt},
		{4, nil, false, ErrListNotBuilt},
		{5, nil, false, ErrNoList},
		{6, []core.RatingKey{film}, true, nil},
		{7, nil, false, nil},
		{8, nil, false, core.ErrNotFound},
		{9, many[:10], false, nil}, // shown as a top 10
		{10, []core.RatingKey{film}, false, nil},
		{11, nil, false, ErrNoList},
	} {
		got, err := s.ReadStoredList(t.Context(), tc.id)
		if !errors.Is(err, tc.err) || !slices.Equal(got.Titles, tc.titles) || got.ByHand != tc.byHand || got.Partial != (tc.id == 10) {
			t.Errorf("%d: %+v, %v", tc.id, got, err)
		}
		if tc.err == nil && (got.Built != 100 || got.Origin == "") {
			t.Errorf("%d: build %d of %q", tc.id, got.Built, got.Origin)
		}
	}
}

// What a person picked and the collection does not show is told apart from what is not
// picked. A name that only an add-on knows is told as well.
func TestReadStoredListHidden(t *testing.T) {
	s, db := storedListService(t)
	film, later, show, season := core.MovieKey(1), core.MovieKey(2), core.ShowKey(3), core.SeasonKey(3, 1)
	picked := func(keys ...string) core.CollectionSpec {
		return core.CollectionSpec{Sources: []core.CollectionSource{{Kind: "titles", Keys: keys}}}
	}
	for i, tc := range []struct {
		sp      core.CollectionSpec
		hidden  []core.RatingKey
		unnamed bool
	}{
		{picked(film.String()), nil, false},
		{picked(later.String(), film.String(), show.String(), season.String(), later.String()), []core.RatingKey{later, show}, false},
		{picked(film.String(), "addon:thing"), nil, true},
		{core.CollectionSpec{Sources: []core.CollectionSource{outsideList("https://lists.example/a")}}, nil, false},
		{core.CollectionSpec{Sources: picked(film.String(), later.String(), show.String()).Sources, ExcludeKeys: []string{later.String()}}, []core.RatingKey{show}, false},
	} {
		id := int64(i + 1)
		putStoredList(t, db, id, tc.sp, 100, "h", film)
		if got, err := s.ReadStoredList(t.Context(), id); err != nil || !slices.Equal(got.Hidden, tc.hidden) || got.Unnamed != tc.unnamed {
			t.Errorf("%d: %+v, %v", id, got, err)
		}
	}
}

// A build stored while the list is read gives the old titles with the old build
// or the new ones with the new build. On PostgreSQL that takes the one snapshot: at
// read committed each statement sees what was stored just before it.
func TestReadStoredListDuringBuilds(t *testing.T) {
	s, db := storedListService(t)
	putStoredList(t, db, 1, core.CollectionSpec{Sources: []core.CollectionSource{outsideList("https://lists.example/a")}}, 1, "h", core.MovieKey(1))
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		for n := int64(2); ctx.Err() == nil; n++ {
			tx, err := db.Begin()
			if err == nil {
				_, err = tx.Exec(`UPDATE collections_members SET key=? WHERE spec_id=1`, int64(core.MovieKey(n)))
			}
			if err == nil {
				_, err = tx.Exec(`UPDATE collections_specs SET last_built_at=? WHERE id=1`, n)
			}
			if err == nil {
				err = tx.Commit()
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	seen := map[int64]bool{}
	for i := 0; i < 20000 && len(seen) < 50; i++ {
		got, err := s.ReadStoredList(t.Context(), 1)
		if err != nil {
			t.Error(err)
			break
		}
		if len(got.Titles) != 1 || got.Titles[0] != core.MovieKey(got.Built) {
			t.Errorf("build %d with the titles %v", got.Built, got.Titles)
			break
		}
		seen[got.Built] = true
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(seen) < 2 {
		t.Fatalf("no build was stored between the readings: %v", seen)
	}
}

func TestListOrigin(t *testing.T) {
	a, b := outsideList("https://lists.example/a"), outsideList("https://lists.example/b")
	hand := core.CollectionSource{Kind: "titles", Keys: []string{core.MovieKey(1).String()}}
	labelled, shorter := a, a
	labelled.Label = "A"
	shorter.MaxItems = 10
	was, _ := listOrigin([]core.CollectionSource{a})
	for _, tc := range []struct {
		name    string
		sources []core.CollectionSource
		same    bool
	}{
		{"a label", []core.CollectionSource{labelled}, true},
		{"a title picked by hand", []core.CollectionSource{hand, a}, true},
		{"the same list twice", []core.CollectionSource{a, a}, true},
		{"another list", []core.CollectionSource{b}, false},
		{"a second list", []core.CollectionSource{a, b}, false},
		{"another part of the list", []core.CollectionSource{shorter}, false},
		{"only titles picked by hand", []core.CollectionSource{hand}, false},
	} {
		got, byHand := listOrigin(tc.sources)
		if (got == was) != tc.same || byHand != (len(tc.sources) == 1 && tc.sources[0].Kind == "titles") {
			t.Errorf("%s: same origin %v, by hand %v", tc.name, got == was, byHand)
		}
	}
	one, _ := listOrigin([]core.CollectionSource{a, b})
	two, _ := listOrigin([]core.CollectionSource{b, a})
	if one != two {
		t.Error("the order of the lists changes the origin")
	}
}

func TestKeepableList(t *testing.T) {
	list := []core.CollectionSource{outsideList("https://lists.example/a"), {Kind: "titles"}}
	for _, tc := range []struct {
		name string
		sp   core.CollectionSpec
		want error
	}{
		{"lists", core.CollectionSpec{Sources: list, Sort: "source", Limit: 5}, nil},
		{"a rule for everybody", core.CollectionSpec{Sources: list, Rules: []core.CollectionRule{{Field: "year"}}}, nil},
		{"nothing", core.CollectionSpec{}, ErrOtherSources},
		{"a viewer's own", core.CollectionSpec{Sources: list, OwnerUserID: 7}, ErrPrivateList},
		{"a chart beside a list", core.CollectionSpec{Sources: append(slices.Clone(list), core.CollectionSource{Kind: "tmdbList"})}, ErrOtherSources},
		{"rotating", core.CollectionSpec{Sources: list, Rotate: &core.CollectionRotate{Size: 3, Every: "daily"}}, ErrChangingList},
		{"random", core.CollectionSpec{Sources: list, Sort: "random"}, ErrChangingList},
		{"by taste", core.CollectionSpec{Sources: list, Sort: "personal"}, ErrPerViewer},
		{"not out yet", core.CollectionSpec{Sources: list, ReleaseMode: "upcoming"}, ErrChangingList},
		{"a rule for each viewer", core.CollectionSpec{Sources: list, Rules: []core.CollectionRule{{Field: "watched"}}}, ErrPerViewer},
		{"without what a viewer began", core.CollectionSpec{Sources: list, Exclude: []core.CollectionRule{{Field: "inProgress"}}}, ErrPerViewer},
	} {
		if got := KeepableList(tc.sp); got != tc.want || got != nil && !errors.Is(got, ErrNoList) {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

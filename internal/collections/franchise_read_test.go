package collections_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// franchiseTMDB is the fake TMDB with one collection that a test changes.
type franchiseTMDB struct {
	*tmdb.Client
	films []tmdb.Movie
	down  bool
	asked int
}

func (f *franchiseTMDB) CollectionDetails(context.Context, int64) (*tmdb.CollectionDetails, error) {
	f.asked++
	if f.down {
		return nil, errors.New("TMDB is away")
	}
	return &tmdb.CollectionDetails{ID: 77, Name: "Harbour Collection", Parts: slices.Clone(f.films)}, nil
}

func harbour(n int64, out time.Time) tmdb.Movie {
	return tmdb.Movie{ID: 9000 + n, Title: "Harbour " + strconv.FormatInt(n, 10), ReleaseDate: out.Format("2006-01-02"), Popularity: 50, VoteCount: 5000}
}

type franchise struct {
	*env
	tmdb *franchiseTMDB
	id   int64
	now  time.Time // of the catalogue
}

func (f *franchise) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.(*sql.DB).ExecContext(f.ctx, q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// later has TMDB's last answer be so old, and the failures before it forgotten.
func (f *franchise) old(age time.Duration) {
	f.t.Helper()
	f.exec(`UPDATE catalog_detail_lists SET fetched_at=? WHERE source='collection'`, f.now.Add(-age).Unix())
}

func (f *franchise) build() collections.StoredList {
	f.t.Helper()
	if _, err := f.svc.Rebuild(f.ctx, strconv.FormatInt(f.id, 10)); err != nil {
		f.t.Log("build:", err)
	}
	return f.read()
}

func (f *franchise) read() collections.StoredList {
	f.t.Helper()
	l, err := f.svc.ReadStoredList(f.ctx, f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

// newFranchise is a collection of eight films, the last of them not out yet. The catalogue
// has known of the first ones for long, because somebody opened them.
func newFranchise(t *testing.T, known int, down bool) *franchise {
	t.Helper()
	client := tmdb.New("test-key", slog.New(slog.DiscardHandler), tmdb.WithBaseURL(newFakeTMDB(t).srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
	t.Cleanup(client.Close)
	f := &franchise{tmdb: &franchiseTMDB{Client: client, down: down}, now: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)}
	for n := range int64(7) {
		f.tmdb.films = append(f.tmdb.films, harbour(n+1, time.Date(2001+int(n), 5, 1, 0, 0, 0, 0, time.UTC)))
	}
	f.tmdb.films = append(f.tmdb.films, harbour(8, f.now.AddDate(1, 0, 0)))
	f.env = newEnv(t, withCatalogClient(f.tmdb), withClock(func() time.Time { return f.now }))
	for _, m := range f.tmdb.films[:known] {
		if err := f.cat.UpsertTitle(f.ctx, core.Title{Key: core.MovieKey(m.ID), Type: core.TypeMovie, IDs: core.IDs{TMDB: m.ID}, Title: m.Title, Released: tmdb.ParseDate(m.ReleaseDate), Popularity: 50, VoteCount: 5000, CollectionID: 77, CollectionName: "Harbour Collection"}, true); err != nil {
			t.Fatal(err)
		}
	}
	made, err := f.svc.CreateSpec(f.ctx, spec("Harbour", "movie", []core.CollectionSource{{Kind: "tmdbCollection", ID: 77}}))
	if err != nil {
		t.Fatal(err)
	}
	if f.id, err = strconv.ParseInt(made.ID, 10, 64); err != nil {
		t.Fatal(err)
	}
	return f
}

// The films of a TMDB collection and when TMDB said them are of one reading, from the first
// build on, and what is not out yet is said too.
func TestFranchiseIsReadAtOnce(t *testing.T) {
	f := newFranchise(t, 2, false)
	l := f.read()
	if !l.Franchise || len(l.Titles) != 7 || l.Said == 0 || l.Gaps || l.Partial || !slices.Equal(l.Later, []core.RatingKey{core.MovieKey(9008)}) {
		t.Fatalf("%+v", l)
	}
	// A page never waits for TMDB.
	asked := f.tmdb.asked
	f.old(23 * time.Hour)
	if _, films, err := f.cat.Collection(core.WithLocalResponse(f.ctx), 77); err != nil || len(films) != 7 || f.tmdb.asked != asked {
		t.Errorf("%d films, %v, TMDB asked %d times more", len(films), err, f.tmdb.asked-asked)
	}
}

// Without TMDB's word a build has what the catalogue happens to know, and says that it has
// no more than that.
func TestFranchiseNotSaidYet(t *testing.T) {
	f := newFranchise(t, 2, true)
	if l := f.read(); len(l.Titles) != 2 || l.Said != 0 || !l.Partial {
		t.Fatalf("%+v", l)
	}
}

// A build goes by what TMDB says now, once its answer is old: a film that left the collection
// is gone from it. While TMDB does not answer it stays as it was said, with that time.
func TestFranchiseGoesByTMDB(t *testing.T) {
	f := newFranchise(t, 0, false)
	first := f.read()
	f.tmdb.films = append(f.tmdb.films[:2:2], f.tmdb.films[3:]...) // the third leaves
	if l := f.build(); len(l.Titles) != 7 || l.Said != first.Said {
		t.Errorf("a new answer: %+v", l)
	}
	f.old(21 * time.Hour)
	aged := f.build()
	if len(aged.Titles) != 6 || slices.Contains(aged.Titles, core.MovieKey(9003)) || aged.Said != f.now.Unix() {
		t.Errorf("an old answer: %+v", aged)
	}
	f.tmdb.down = true
	f.old(30 * time.Hour)
	if l := f.build(); len(l.Titles) != 6 || l.Said != f.now.Add(-30*time.Hour).Unix() {
		t.Errorf("TMDB is away: %+v", l)
	}
}

// The mark of a reading is stored also where nothing else is new, and with a film of which
// the catalogue has nothing the reading says so.
func TestFranchiseSaysWhatIsMissing(t *testing.T) {
	f := newFranchise(t, 0, false)
	f.exec(`UPDATE catalog_detail_lists SET fetched_at=fetched_at-600`)
	was := f.read()
	if l := f.build(); l.Said != was.Said-600 || !slices.Equal(l.Titles, was.Titles) {
		t.Errorf("the mark: %+v, was %+v", l, was)
	}
	f.exec(`DELETE FROM catalog_titles WHERE key=?`, int64(core.MovieKey(9004)))
	if l := f.build(); !l.Gaps || len(l.Titles) != 6 {
		t.Errorf("a gap: %+v", l)
	}
	f.exec(`UPDATE collections_specs SET lists_read=''`) // as an older server builds
	if l := f.read(); l.Said != 0 {
		t.Errorf("by an older server: %+v", l)
	}
}

// Only by itself and unfiltered by viewer is it a list that Keep can follow.
func TestFranchiseIsAList(t *testing.T) {
	one := core.CollectionSource{Kind: "tmdbCollection", ID: 77}
	for name, tc := range map[string]struct {
		sources []core.CollectionSource
		want    error
	}{
		"alone":             {[]core.CollectionSource{one}, nil},
		"beside another":    {[]core.CollectionSource{one, {Kind: "tmdbCollection", ID: 78}}, collections.ErrOtherSources},
		"beside a list":     {[]core.CollectionSource{one, {Kind: "mdblist", URL: "https://lists.example/a"}}, collections.ErrOtherSources},
		"beside films":      {[]core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(1).String()}}, one}, collections.ErrOtherSources},
		"a chart by itself": {[]core.CollectionSource{{Kind: "tmdbList", List: "popular"}}, collections.ErrOtherSources},
	} {
		if err := collections.KeepableList(core.CollectionSpec{Sources: tc.sources}); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Made once, a collection that is all of one of TMDB is found again; one with a part of the
// films is another.
func TestFranchiseIsMadeOnce(t *testing.T) {
	f := newFranchise(t, 7, false)
	first, err := f.svc.MakeFranchise(f.ctx, 78, "Ferry Collection")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := f.svc.MakeFranchise(f.ctx, 78, "Ferry Collection"); err != nil || again != first {
		t.Errorf("again: %d, not %d, %v", again, first, err)
	}
	whole := func(want int) {
		t.Helper()
		if made, err := f.svc.WholeFranchises(f.ctx); err != nil || len(made[78]) != want || want > 0 && made[78][0] != first {
			t.Errorf("%v, %v; want %d", made, err, want)
		}
	}
	still := func(id, tmdb int64) (is bool) {
		t.Helper()
		tx, err := f.db.(*sql.DB).BeginTx(f.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if is, err = f.svc.StillFranchise(f.ctx, tx, id, tmdb); err != nil {
			t.Fatal(err)
		}
		return is
	}
	if whole(1); !still(first, 78) || still(first, 79) || still(first+100, 78) {
		t.Error("it is not told from another one, or from none")
	}
	var raw string
	if err := f.db.(*sql.DB).QueryRowContext(f.ctx, `SELECT spec_json FROM collections_specs WHERE id=?`, first).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var sp core.CollectionSpec
	if err := json.Unmarshal([]byte(raw), &sp); err != nil {
		t.Fatal(err)
	}
	sp.Limit = 5
	part, err := json.Marshal(sp)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE collections_specs SET spec_json=? WHERE id=?`, string(part), first)
	if whole(0); still(first, 78) {
		t.Error("a part of it is taken for all of it")
	}
	if other, err := f.svc.MakeFranchise(f.ctx, 78, "Ferry Collection"); err != nil || other == first {
		t.Errorf("beside a part of it: %d, %v", other, err)
	}
}

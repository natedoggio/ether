package resolver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func beastFilm(id int64, name string, year int) *core.Title {
	return &core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: name, Year: year, Runtime: 110 * time.Minute,
		IDs: core.IDs{TMDB: id, IMDB: fmt.Sprintf("tt%07d", id)}}
}

// beasts is a resolver whose catalogue has these films.
func beasts(t *testing.T, opts Options, films ...*core.Title) *Service {
	t.Helper()
	db := store.OpenTest(t)
	c, err := catalog.New(db, nil, testCfg().Catalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, film := range films {
		if err := c.UpsertTitle(t.Context(), *film, true); err != nil {
			t.Fatal(err)
		}
	}
	if opts.MovieTitleConflict == nil {
		opts.MovieTitleConflict = c.MovieTitleConflict
	}
	s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), opts)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// playTakes and keepTakes say whether a ranking for a play and one for Keep admit r.
func playTakes(t *testing.T, s *Service, film *core.Title, rows ...core.Release) int {
	t.Helper()
	for i := range rows {
		rows[i] = withParsed(rows[i])
	}
	cands, _, err := s.rankCandidates(core.WithExplicitPlay(t.Context()), core.ResolveRequest{Title: film, Client: webCaps()}, searchRequestFor(film), SelectProfile(s.qualityCfg(), webCaps(), nil), rows, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	return len(cands)
}

func offerTakes(t *testing.T, s *Service, film *core.Title, r core.Release) int {
	t.Helper()
	rows, err := s.OfferedForKeep(t.Context(), film, core.KeepAsker{Profile: "1080p"}, r)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// A release that has the film's name but for the article is another film's if that one
// is called exactly so in the release's year, for Play and for Keep.
func TestMovieNameWithoutItsArticle(t *testing.T) {
	the, beast := beastFilm(1, "The Beast", 2023), beastFilm(2, "Beast", 2022)
	theLater := beastFilm(3, "The Beast", 2023)
	for _, tc := range []struct {
		name    string
		wanted  *core.Title
		release string
		ids     core.IDs
		another *core.Title
		ours    bool
	}{
		{"its own name", the, "The.Beast.2023", core.IDs{}, beast, true},
		{"its own name, a year off", the, "The.Beast.2022", core.IDs{}, beastFilm(4, "The Beast", 2022), true},
		{"without the article", the, "Beast.2022", core.IDs{}, beast, false},
		{"with an article", beast, "The.Beast.2023", core.IDs{}, theLater, false},
		{"its source names the film", the, "Beast.2022", the.IDs, beast, true},
		{"nobody else", the, "Beast.2022", core.IDs{}, nil, true},
		{"another year's", the, "Beast.2022", core.IDs{}, beastFilm(2, "Beast", 2021), true},
		{"another article's", the, "Beast.2022", core.IDs{}, beastFilm(2, "A Beast", 2022), true},
		{"no year", the, "Beast", core.IDs{}, beast, true},
		{"a language behind it", the, "Beast.FRENCH.2022", core.IDs{}, beast, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			films := []*core.Title{tc.wanted}
			if tc.another != nil {
				films = append(films, tc.another)
			}
			s := beasts(t, Options{}, films...)
			r := lanternRow("r", tc.release+".1080p.BluRay.x264-GRP", 8000)
			r.TitleIDs = tc.ids
			want := 0
			if tc.ours {
				want = 1
			}
			if got := playTakes(t, s, tc.wanted, r); got != want {
				t.Errorf("Play takes %d", got)
			}
			if got := offerTakes(t, s, tc.wanted, r); got != want {
				t.Errorf("Keep takes %d", got)
			}
			if got := s.MovieReleaseTitleConflicts(t.Context(), tc.wanted, r); got == tc.ours {
				t.Errorf("before it opens: %t", got)
			}
		})
	}
}

// The other names a film is known by count as they are written too.
func TestMovieAliasWithoutItsArticle(t *testing.T) {
	the := beastFilm(1, "The Beast", 2023)
	the.AlternativeTitles = []string{"Beast"}
	s := beasts(t, Options{}, the, beastFilm(2, "Beast", 2022))
	if got := playTakes(t, s, the, lanternRow("r", "Beast.2022.1080p.BluRay.x264-GRP", 8000)); got != 1 {
		t.Errorf("a known name is refused")
	}
}

// Nobody is asked about a name that is the film's as it is written, one question goes
// out for all releases of another name and year, and Play has none for TMDB.
func TestMovieArticleAsksOnlyWhenItMatters(t *testing.T) {
	the := beastFilm(1, "The Beast", 2023)
	local, beyond := 0, 0
	s := beasts(t, Options{
		MovieTitleConflict: func(context.Context, core.RatingKey, string, int) (bool, error) { local++; return false, nil },
		MovieNamesake:      func(context.Context, core.RatingKey, string, int) (bool, error) { beyond++; return false, nil },
	}, the)
	rows := func(name string) (out []core.Release) {
		for i := range 10 {
			out = append(out, lanternRow(fmt.Sprint(name, i), fmt.Sprintf("%s.1080p.BluRay.x264-G%d", name, i), 8000))
		}
		return out
	}
	if got := playTakes(t, s, the, rows("The.Beast.2023")...); got != 10 || local != 0 || beyond != 0 {
		t.Errorf("its own name: %d taken, asked %d and %d", got, local, beyond)
	}
	if got := playTakes(t, s, the, append(rows("Beast.2022"), rows("Beast.2023")...)...); got != 20 || local != 2 || beyond != 0 {
		t.Errorf("Play: %d taken, asked %d and %d", got, local, beyond)
	}
	for range 3 {
		if got := offerTakes(t, s, the, rows("Beast.2022")[0]); got != 1 {
			t.Errorf("Keep takes %d", got)
		}
	}
	if beyond != 1 {
		t.Errorf("Keep asks TMDB %d times in a day", beyond)
	}
	if got := offerTakes(t, s, the, rows("The.Beast.2022")[0]); got != 1 || beyond != 1 {
		t.Errorf("its own name: Keep takes %d, asked %d", got, beyond)
	}
}

// Keep asks TMDB for a film that the catalogue does not know. Without an answer the
// release is left out of that pass and the film's others stand. Where Keep may not ask,
// the catalogue decides, and an answer that is there.
func TestKeepAsksTMDBForANamesake(t *testing.T) {
	the := beastFilm(1, "The Beast", 2023)
	clock := &fakeClock{t: time.Now()}
	var answer error
	another, asked := true, []string{}
	s := beasts(t, Options{Now: clock.now, MovieNamesake: func(_ context.Context, wanted core.RatingKey, name string, year int) (bool, error) {
		asked = append(asked, fmt.Sprint(wanted == the.Key, " ", name, " ", year))
		return another, answer
	}}, the)
	r := lanternRow("r", "Beast.2022.1080p.BluRay.x264-GRP", 8000)
	own := lanternRow("own", "The.Beast.2023.1080p.WEB-DL.H264-GRP", 6000)
	silent := func(want int, what string) {
		t.Helper()
		before := len(asked)
		rows, err := s.RankHeldForKeep(t.Context(), the, core.KeepAsker{Profile: "1080p"}, []core.Release{r, own})
		if err != nil || len(rows) != want {
			t.Errorf("%s, of an account: %v, %v", what, names(rows), err)
		}
		fed := s.RankFedForKeep(t.Context(), []core.KeepSeasonEpisode{{Title: the, Profile: "1080p"}}, []core.Release{r, own}, func() bool { return false })
		if len(fed) != 1 || fed[0].Err != nil || len(fed[0].Eligible) != want {
			t.Errorf("%s, of a feed: %+v", what, fed)
		}
		if len(asked) != before {
			t.Errorf("%s: asked %v", what, asked[before:])
		}
	}
	silent(2, "after a start")
	answer = core.ErrSourceUnavailable
	if rows, err := s.OfferedForKeep(t.Context(), the, core.KeepAsker{Profile: "1080p"}, r); err == nil {
		t.Errorf("without an answer Keep has %v", names(rows))
	}
	s.indexer.(*fakeIndexer).releases = []core.Release{r, own}
	if rows, err := s.SearchForKeep(t.Context(), the, core.KeepAsker{Profile: "1080p"}); err != nil || strings.Join(names(rows), " ") != own.Name {
		t.Errorf("without an answer a search gives %v, %v", names(rows), err)
	}
	if playTakes(t, s, the, r) != 1 {
		t.Error("Play waits for TMDB")
	}
	silent(2, "without an answer")
	answer = nil
	if got := offerTakes(t, s, the, r); got != 0 {
		t.Error("another film's is taken")
	}
	if want := "true Beast 2022"; len(asked) != 3 || asked[0] != want || asked[2] != want {
		t.Errorf("asked %v", asked)
	}
	another = false
	if got := offerTakes(t, s, the, r); got != 0 || len(asked) != 3 {
		t.Errorf("the same day: %d taken, asked %v", got, asked)
	}
	silent(1, "with the answer")
	clock.add(25 * time.Hour)
	if got := offerTakes(t, s, the, r); got != 1 || len(asked) != 4 {
		t.Errorf("a day later: %d taken, asked %v", got, asked)
	}
	silent(2, "with a new answer")
}

// One pass asks four questions at most, one for each name whatever its case, and none
// after one that nobody answered in time.
func TestKeepAsksTMDBWithinLimits(t *testing.T) {
	the := beastFilm(1, "The Beast", 2023)
	the.AlternativeTitles = []string{"The Monster", "The Creature"}
	hang, asked := false, 0
	s := beasts(t, Options{MovieNamesake: func(ctx context.Context, _ core.RatingKey, _ string, _ int) (bool, error) {
		asked++
		if hang {
			<-ctx.Done()
			return false, ctx.Err()
		}
		return false, nil
	}}, the)
	var rows []core.Release
	for i, name := range []string{"Beast.2022", "BEAST.2022", "Beast.2023", "Monster.2022", "Monster.2023", "Creature.2022", "Creature.2023"} {
		rows = append(rows, lanternRow(fmt.Sprint(i), name+".1080p.BluRay.x264-GRP", 8000))
	}
	s.indexer.(*fakeIndexer).releases = rows
	search := func(want, questions int) {
		t.Helper()
		asked = 0
		got, err := s.SearchForKeep(t.Context(), the, core.KeepAsker{Profile: "1080p"})
		if len(got) != want || (err != nil) != (want == 0) || asked != questions {
			t.Errorf("%v, %v, %d questions", names(got), err, asked)
		}
	}
	s.movieNamesakeWait, hang = time.Millisecond, true
	search(0, 1)
	// For now nothing was found then, and there is a time to look again.
	_, err := s.SearchForKeep(t.Context(), the, core.KeepAsker{Profile: "1080p"})
	var gap *core.KeepGapError
	if errors.Is(err, core.ErrKeepUnranked) || !errors.As(err, &gap) || gap.Nobody || gap.Near || time.Until(gap.Until) < time.Minute || time.Until(gap.Until) > time.Hour {
		t.Errorf("nobody can judge them: %v, %+v", err, gap)
	}
	s.movieNamesakeWait, hang = time.Minute, false
	search(5, 4)
	search(7, 2) // the rest
	search(7, 0)
}

// The catalogue learns of a namesake: the copy the film is kept with, or pinned to,
// was judged before. Any other of that name is refused from then on.
func TestKeptCopyIsNotJudgedByItsNameAgain(t *testing.T) {
	the, beast := beastFilm(1, "The Beast", 2023), beastFilm(2, "Beast", 2022)
	r := lanternRow("r", "Beast.2022.1080p.BluRay.x264-GRP", 8000)
	kept := ""
	s := beasts(t, Options{KeptContents: func(k core.RatingKey) []string {
		if k != the.Key {
			return nil
		}
		return []string{kept}
	}}, the, beast)
	take := func(want int, what string) {
		t.Helper()
		if got := playTakes(t, s, the, r); got != want {
			t.Errorf("%s: Play takes %d", what, got)
		}
		if got := offerTakes(t, s, the, r); got != want {
			t.Errorf("%s: Keep takes %d", what, got)
		}
		if got := s.MovieReleaseTitleConflicts(t.Context(), the, r); got != (want == 0) {
			t.Errorf("%s: before it opens: %t", what, got)
		}
	}
	take(0, "nobody's")
	kept = r.InfoHash
	take(1, "kept")
	kept = lanternRow("else", "", 1).InfoHash
	take(0, "kept with another")
	if _, err := s.PinWithFallback(t.Context(), the.Key, "", r, "", true); err != nil {
		t.Fatal(err)
	}
	take(1, "pinned")
}

// A stored verdict about a feed's release does not know of pins and kept copies.
func TestFeedVerdictIgnoresOwnCopies(t *testing.T) {
	the, beast := beastFilm(1, "The Beast", 2023), beastFilm(2, "Beast", 2022)
	r := lanternRow("r", "Beast.2022.1080p.BluRay.x264-GRP", 8000)
	s := beasts(t, Options{KeptContents: func(core.RatingKey) []string { return []string{r.InfoHash} }}, the, beast)
	if _, err := s.PinWithFallback(t.Context(), the.Key, "", r, "", true); err != nil {
		t.Fatal(err)
	}
	if _, reason, err := s.FeedCandidate(t.Context(), the, withParsed(r)); err != nil || !strings.HasPrefix(reason, "title mismatch") {
		t.Errorf("a feed's row: %q, %v", reason, err)
	}
}

// An NZB is the kept or pinned one by its content, whoever lists it, also before what
// played once is used again.
func TestKeptNZBIsNotJudgedByItsNameAgain(t *testing.T) {
	the, beast := beastFilm(1, "The Beast", 2023), beastFilm(2, "Beast", 2022)
	r := lanternRow("r", "Beast.2022.1080p.BluRay.x264-GRP", 8000)
	r.Protocol, r.InfoHash, r.MagnetURL, r.ContentID = core.ProtocolUsenet, "", "", "nzb:beast"
	kept := ""
	s := beasts(t, Options{KeptContents: func(core.RatingKey) []string { return []string{kept} }}, the, beast)
	allowed := func(want bool, what string) {
		t.Helper()
		if got := s.RememberedReleaseAllowed(t.Context(), the, r); got != want {
			t.Errorf("%s: %t", what, got)
		}
	}
	allowed(false, "nobody's")
	kept = r.ContentID
	allowed(true, "kept")
	kept = ""
	elsewhere := r
	elsewhere.ID, elsewhere.GUID, elsewhere.IndexerID = "elsewhere", "elsewhere", "idx2"
	if _, err := s.PinWithFallback(t.Context(), the.Key, "", elsewhere, "", true); err != nil {
		t.Fatal(err)
	}
	allowed(true, "pinned")
}

package keep

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// numbered has the season's episodes at their numbers, by
// their ids.
func (f *seasonFixture) numbered(ids ...int64) {
	f.Helper()
	for n := range ids {
		t := *f.titles[seasonEp(1)]
		t.Key, t.Episode, t.IDs.TMDB, t.ShowKey = seasonEp(n+1), n+1, ids[n], core.ShowKey(5)
		f.titles[t.Key] = &t
	}
}

func newNumberedSeason(t *testing.T) (f *seasonFixture, compared *[]core.RatingKey) {
	f, compared = newSeasonFixture(t), new([]core.RatingKey)
	f.numbered(10, 20, 30, 40)
	f.svc.StoredTitle = f.svc.CatalogTitle
	f.svc.Compare = func(key core.RatingKey) { *compared = append(*compared, key) }
	for n := 1; n <= 3; n++ {
		must(f.db.ExecContext(t.Context(), `UPDATE keep_bindings SET story=? WHERE title_key=?`, StoryOf(f.titles[seasonEp(n)]).id(), int64(seasonEp(n))))
	}
	return f, compared
}

// follow brings what is kept to where its episodes are.
func (f *seasonFixture) follow() {
	f.Helper()
	_, _, _, err := Follower{Store: f.s, Catalogue: Catalogue{
		Stories: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]CatalogueStory, error) {
			out := map[core.RatingKey]CatalogueStory{}
			for _, key := range keys {
				if t := f.titles[key]; t != nil {
					out[key] = CatalogueStory{Show: core.ShowKey(5), Story: StoryOf(t)}
				}
			}
			return out, nil
		},
		Show: func(context.Context, core.RatingKey) (Layout, error) {
			l := Layout{By: core.MetadataTMDB, Episodes: map[core.RatingKey]Story{}, Whole: map[int]bool{1: true, 2: true}, All: true, Keyed: true}
			for key, t := range f.titles {
				l.Episodes[key] = StoryOf(t)
			}
			return l, nil
		},
	}}.Check(f.Context(), 0)
	check(f.T, err)
}

func (f *seasonFixture) count(query string) (n int) {
	f.Helper()
	check(f.T, f.db.QueryRowContext(f.Context(), query).Scan(&n))
	return n
}

// A season search lists nothing for an episode whose kept title is still
// another one's. Pressed there it is refused, as a review is, and leaves
// nothing behind; pressed on a neighbour, that one title goes without a list.
func TestSeasonSearchWhileTheNumbersChange(t *testing.T) {
	f, compared := newNumberedSeason(t)
	f.numbered(10, 99, 20, 30, 40) // one is put before the second
	if _, err := f.svc.SearchSeason(t.Context(), f.manager, seasonEp(2)); !errors.Is(err, ErrRenumbered) {
		t.Fatalf("pressed on another's number: %v", err)
	}
	if f.searched.Load() != 0 || f.count(`SELECT COUNT(*) FROM keep_season_searches`) != 0 || !slices.Equal(*compared, []core.RatingKey{seasonEp(2)}) {
		t.Fatalf("%d searches, compared %v", f.searched.Load(), *compared)
	}
	if got := f.press(1); got.State != CandidatesReady || !slices.Equal(f.asked[0], []int{1}) {
		t.Errorf("ranked for %v: %+v", f.asked, got)
	}
	if got := f.read(2); got.State != CandidatesNone || !got.Unranked {
		t.Errorf("another's number has %+v", got)
	}
	// An hour after that was first seen, the owner may have the number be what
	// it is now.
	must(f.db.ExecContext(t.Context(), `UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=? WHERE title_key=?`, -ms(testEpoch), int64(seasonEp(2))))
	f.clock.db = f.clock.db.Add(SecondLook)
	if got := f.press(2); got.State != CandidatesReady || !slices.Contains(f.asked[1], 2) {
		t.Errorf("after the hour ranked for %v: %+v", f.asked, got)
	}
}

// A list goes when its episode gets another number: its releases are for the
// old one. The season can be searched again at once.
func TestMoveTakesTheSeasonsList(t *testing.T) {
	f, _ := newNumberedSeason(t)
	token := f.press(3).Eligible[0].Token
	f.numbered(10, 20, 99, 30)
	for n := 1; n <= 3; n++ {
		f.waits(n)
	}
	f.follow()
	if got := must(f.s.Get(t.Context(), f.kept[3].ID)); got.TitleKey != seasonEp(4) {
		t.Fatalf("the third is at %d", got.TitleKey)
	}
	if got := f.read(4); got.State != CandidatesNone || got.Search != "" || !got.NextSearchAt.IsZero() {
		t.Errorf("the moved title has %+v", got)
	}
	if got := f.read(1); got.State != CandidatesReady {
		t.Errorf("the first has %+v", got)
	}
	if _, err := f.svc.Pick(t.Context(), f.manager, seasonEp(4), token); !errors.Is(err, ErrChoiceStale) {
		t.Errorf("picked from the old list: %v", err)
	}
	if got := f.press(4); got.State != CandidatesReady || f.searched.Load() != 2 {
		t.Errorf("%d searches: %+v", f.searched.Load(), got)
	}
}

// A pick from a season's list is for the episode that list was made for. It
// carries that episode, and that a season search finds it again.
func TestSeasonPickIsForItsEpisode(t *testing.T) {
	f, _ := newNumberedSeason(t)
	f.waits(2)
	token := f.press(2).Eligible[0].Token
	f.numbered(10, 99, 20, 30)
	if _, err := f.svc.Pick(t.Context(), f.manager, seasonEp(2), token); !errors.Is(err, ErrChoiceStale) {
		t.Fatalf("picked for another episode: %v", err)
	}
	f.numbered(10, 20, 30, 40)
	must(f.svc.Pick(t.Context(), f.manager, seasonEp(2), token))
	jobs := must(f.s.Jobs(t.Context(), f.kept[2].ID))
	p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease)
	if !ok || !p.Season || p.Episode != "tmdb:20" {
		t.Errorf("the pick is %+v", p)
	}
}

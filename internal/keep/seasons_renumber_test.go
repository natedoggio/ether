package keep

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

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
			by := cmp.Or(f.order, core.MetadataTMDB)
			l := Layout{By: by, Episodes: map[core.RatingKey]Story{}, Whole: map[int]bool{1: true, 2: true}, All: !f.notAll, Keyed: by == core.MetadataTMDB, Same: f.same}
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

// tvdb puts the show in the other provider's order, with each episode at its key.
func (f *seasonFixture) tvdb() {
	f.order = core.MetadataTVDB
	for key, was := range f.titles {
		now := *was
		now.IDs = core.IDs{TVDB: 8000 + int64(key%1e6)}
		now.EpisodeOrder = core.EpisodeOrder{Source: f.order, Kind: core.OrderAired}
		f.titles[key], f.same = &now, append(f.same, core.SameEpisode{By: core.MetadataTMDB, ID: was.IDs.TMDB, Is: now.IDs.TVDB, Key: key})
	}
}

// While nobody can tell who an episode is in another order, and not all of that is there,
// nothing is looked for in its place for a day: not for a person, and not beside others.
func TestAskedWhileOpen(t *testing.T) {
	for _, hours := range []time.Duration{0, 2, 25} {
		n, _ := newNumberedSeason(t)
		f := &autoFixture{seasonFixture: n}
		f.sources(n)
		ctx := t.Context()
		for ep := 1; ep <= 3; ep++ {
			f.waits(ep)
		}
		f.svc.Review = func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
			return core.KeepReview{Eligible: []core.Release{singleRow(12, 2)}}, nil
		}
		old := f.press(2).Eligible[0].Token
		f.asked = nil
		f.tvdb()
		f.part, f.same = core.SourceAnswered, slices.DeleteFunc(f.same, func(e core.SameEpisode) bool { return e.Key == seasonEp(2) })
		f.notAll = true
		f.follow()
		f.clock.db = f.clock.db.Add(hours * time.Hour)
		f.clock.t = f.clock.db
		open := hours < 24
		refused := func(what string, err error) {
			t.Helper()
			if (err != nil) != open || open && !errors.Is(err, ErrRenumbered) {
				t.Errorf("%s after %d hours: %v", what, hours, err)
			}
		}
		if _, err := f.svc.Pick(ctx, f.manager, seasonEp(2), old); !errors.Is(err, ErrChoiceStale) {
			t.Errorf("the old list after %d hours: %v", hours, err)
		}
		anew := func() { // as if the season had never been searched
			must(f.db.ExecContext(ctx, `DELETE FROM keep_season_candidates`))
			must(f.db.ExecContext(ctx, `DELETE FROM keep_season_searches`))
			f.asked = nil
		}
		anew()
		f.auto(1)
		if len(f.asked) != 1 || slices.Contains(f.asked[0], 2) == open {
			t.Errorf("the season by itself after %d hours: ranked for %v", hours, f.asked)
		}
		anew()
		f.press(1)
		if len(f.asked) != 1 || slices.Contains(f.asked[0], 2) == open {
			t.Errorf("a season's search after %d hours: ranked for %v", hours, f.asked)
		}
		_, err := f.svc.SearchSeason(ctx, f.manager, seasonEp(2))
		if errors.Is(err, ErrBusy) {
			err = nil
		}
		refused("pressed on it", err)
		got, err := f.svc.SearchCandidates(ctx, f.manager, seasonEp(2))
		refused("its own list", err)
		if !open {
			_, err = f.svc.Pick(ctx, f.manager, seasonEp(2), got.Eligible[0].Token)
			refused("a pick", err)
			continue
		}
		_, err = f.svc.Act(ctx, f.manager, seasonEp(2), ActionSearch)
		refused("a search", err)
	}
}

// A list on the screen, the title's own or its season's, stays good when another order
// numbers the show and it is proven that the episode is the same.
func TestPickAfterTheOrderChanged(t *testing.T) {
	for _, own := range []bool{true, false} {
		f, _ := newNumberedSeason(t)
		f.waits(2)
		f.svc.Review = func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
			return core.KeepReview{Eligible: []core.Release{singleRow(12, 2)}}, nil
		}
		var token string
		if own {
			token = must(f.svc.SearchCandidates(t.Context(), f.manager, seasonEp(2))).Eligible[0].Token
		} else {
			token = f.press(2).Eligible[0].Token
		}
		f.tvdb()
		f.follow()
		now := StoryOf(f.titles[seasonEp(2)]).id()
		if about, _, err := f.s.About(t.Context(), f.kept[2].ID, seasonEp(2)); err != nil || about.id() != now {
			t.Fatalf("it is kept for %s, %v", about.id(), err)
		}
		if _, err := f.svc.Pick(t.Context(), f.manager, seasonEp(2), token); err != nil {
			t.Errorf("own list %t: %v", own, err)
			continue
		}
		jobs := must(f.s.Jobs(t.Context(), f.kept[2].ID))
		if p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease); !ok || p.Season == own || p.Episode != now {
			t.Errorf("own list %t: the pick is %+v, want one for %s", own, p, now)
		}
	}
}

// A season that works off its list goes on with it when another order numbers the show:
// the episodes that are proven keep what was found for them, and it is not searched again.
func TestSeasonGoesOnInAnotherOrder(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(e core.ListedEpisode) string { return fmt.Sprintf("e%d:2", e.Episode) }
	k := h.keep(1, 12)
	for turned(h.seasons.Next(t.Context())) {
	}
	if open := h.missing(); open != 12 || len(h.searches) != 1 || len(h.sent) != 0 {
		t.Fatalf("%d missing, %d searches, sent %v", open, len(h.searches), h.sent)
	}
	var same []core.SameEpisode
	for key, e := range h.episode {
		same = append(same, core.SameEpisode{By: core.MetadataTMDB, ID: e.IDs.TMDB, Is: e.IDs.TMDB + 8000, Key: key})
		e.IDs = core.IDs{TVDB: e.IDs.TMDB + 8000}
		h.episode[key] = e
	}
	h.order = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	f := Follower{Store: h.s, Catalogue: Catalogue{Show: func(_ context.Context, show core.RatingKey) (Layout, error) {
		l := Layout{By: h.order.Source, Episodes: map[core.RatingKey]Story{}, Whole: map[int]bool{1: true}, All: true, Same: same}
		for _, e := range h.list(show).Episodes {
			l.Episodes[e.Key] = Story{By: h.order.Source, ID: e.IDs.TVDB, Season: e.Season, Episode: e.Episode}
		}
		return l, nil
	}}}
	check(t, h.s.LookAt(t.Context(), k.TitleKey))
	if _, done, err := f.ReconcileShow(t.Context(), k.ID, func(_ context.Context, show core.RatingKey) (core.EpisodeList, error) { return h.list(show), nil }, 50); err != nil || !done {
		t.Fatal(done, err)
	}
	h.days(2, k)
	if len(h.searches) != 1 || len(h.sent) != 12 || h.missing() != 0 {
		t.Errorf("%d searches, sent %v, %d missing", len(h.searches), h.sent, h.missing())
	}
}

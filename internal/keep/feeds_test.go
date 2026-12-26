package keep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func feedRelease(name string) core.Release {
	return core.Release{Name: name, Protocol: core.ProtocolTorrent, Info: releaseparse.Parse(name)}
}

// feedShelf is what feeds brought and the catalogue, in memory. It ranks
// nothing: all that comes is taken.
type feedShelf struct {
	Feeds
	rows   []core.Release
	first  []time.Time // nil: now
	titles []core.Title
	pages  int
	broken string // what cannot be read
}

var feedNow = time.Unix(1_800_000_000, 0)

var errBroken = errors.New("cannot be read")

func newFeedShelf(title core.Title, rows ...string) *feedShelf {
	w := &feedShelf{titles: []core.Title{title}}
	for _, name := range rows {
		w.rows = append(w.rows, feedRelease(name))
	}
	fails := func(what string) error {
		if w.broken == what {
			return errBroken
		}
		return nil
	}
	w.Rows = func(_ context.Context, keys []string, after *core.FeedPlace, n int) (out []core.FedRelease, next *core.FeedPlace, err error) {
		w.pages++
		from := 0
		if after != nil {
			fmt.Sscan(after.ID, &from)
		}
		for i := from; i < len(w.rows) && i < from+n; i++ {
			if slices.ContainsFunc(releaseparse.FeedKeys(w.rows[i]), func(key string) bool { return slices.Contains(keys, key) }) {
				first := feedNow
				if w.first != nil {
					first = w.first[i]
				}
				out = append(out, core.FedRelease{Release: w.rows[i], First: first})
			}
		}
		if from+n < len(w.rows) {
			next = &core.FeedPlace{ID: fmt.Sprint(from + n)}
		}
		if from > 0 {
			return out, next, fails("the second page")
		}
		return out, next, fails("the rows")
	}
	w.Titles = func(_ context.Context, keys []core.RatingKey) (out []core.Title, err error) {
		for _, t := range w.titles {
			if slices.Contains(keys, t.Key) {
				out = append(out, t)
			}
		}
		return out, fails("the title")
	}
	w.Anime = func(*core.Title) ([]string, bool) {
		return []string{"Hoshi Kai"}, w.broken != "the anime names"
	}
	w.Rank = func(_ context.Context, asks []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) (out []core.KeepSeasonReview) {
		for i := range asks {
			if i > 0 && giveWay() {
				break
			}
			var r core.KeepSeasonReview
			r.Eligible = rows
			out = append(out, r)
		}
		return out
	}
	return w
}

func askFor(keys ...core.RatingKey) (out []core.KeepSeasonEpisode) {
	for _, key := range keys {
		t := &core.Title{Key: key, Type: core.TypeMovie}
		if key.Kind() == core.KindEpisode {
			t.Type, t.ShowKey = core.TypeEpisode, core.ShowKey(key.TMDB())
		}
		out = append(out, core.KeepSeasonEpisode{Title: t, KeepAsker: core.KeepAsker{Profile: "HD"}})
	}
	return out
}

func lanternShow() core.Title {
	return core.Title{Key: core.ShowKey(1), Type: core.TypeShow, IDs: core.IDs{TMDB: 1, TVDB: 9001}, Title: "Paper Lanterns", Year: 2020, AlternativeTitles: []string{"Lampions", "Night-Fall"}}
}

func lanternAnime() core.Title {
	t := lanternShow()
	t.Genres, t.Keywords, t.Language = []string{"Animation"}, []string{"anime"}, "ja"
	return t
}

// Every row that can be the title's by a name, an ID or a year in the name goes to
// its judgement, however it is written.
func TestFedReleases(t *testing.T) {
	byID := feedRelease("abcdef.S01E01.1080p.WEB-DL-GRP")
	byID.TitleIDs = core.IDs{TVDB: 9001}
	w := newFeedShelf(lanternShow(), "Paper.Lanterns.S01.1080p.WEB-DL-GRP", "Paper.Lanterns.2020.S01E01.1080p.WEB-DL-GRP", "Paper.Lanterns.2008.S01E01.1080p.WEB-DL-GRP", "Lampions.S01E01.1080p.WEB-DL-GRP",
		"Nightfall.S01E01.1080p.WEB-DL-GRP", "Paper.Lanterns.US.S01E01.1080p.WEB-DL-GRP", "Harbor.Lights.S01E01.1080p.WEB-DL-GRP", "Paper.Lanterns.Origins.S01E01.1080p.WEB-DL-GRP", "Hoshi.Kai.S01E01.1080p.WEB-DL-GRP")
	w.rows = append(w.rows, byID)
	for name, c := range map[string]struct {
		title core.Title
		asks  []core.KeepSeasonEpisode
		rows  int
	}{
		"a season":                  {lanternShow(), askFor(core.EpisodeKey(1, 1, 1), core.EpisodeKey(1, 1, 2)), 7},
		"an anime with other names": {lanternAnime(), askFor(core.EpisodeKey(1, 1, 1)), 8},
		"a film":                    {core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Harbor Lights"}, askFor(core.MovieKey(2)), 1},
	} {
		w.titles, w.pages = []core.Title{c.title}, 0
		got, err := w.FedReleases(t.Context(), c.asks, feedNow, func() bool { return false })
		if err != nil || len(got) != len(c.asks) || len(got[0].Eligible) != c.rows || w.pages != 1 {
			t.Errorf("%s: %+v, %v, %d pages", name, got, err, w.pages)
		}
	}
	if _, err := w.FedReleases(t.Context(), askFor(core.EpisodeKey(1, 1, 1), core.MovieKey(2)), feedNow, nil); err == nil {
		t.Error("two titles at once")
	}
}

// The only release of an episode is found behind hundreds of others.
func TestFedReleasesReadAll(t *testing.T) {
	rows := slices.Repeat([]string{"Paper.Lanterns.S01E01.1080p.WEB-DL-GRP"}, 100)
	for _, before := range []int{1, 3, 7} { // the 101st row, and on other pages
		w := newFeedShelf(lanternShow(), append(slices.Repeat(rows, before), "Paper.Lanterns.S01E02.1080p.WEB-DL-GRP")...)
		got, err := w.FedReleases(t.Context(), askFor(core.EpisodeKey(1, 1, 2)), feedNow, func() bool { return false })
		if err != nil || len(got) != 1 || len(got[0].Eligible) != before*100+1 {
			t.Errorf("behind %d rows: %d answers, %v", before*100, len(got), err)
		}
	}
}

// A torrent is offered for a week after any feed listed it first.
func TestFedReleasesEnd(t *testing.T) {
	w := newFeedShelf(lanternShow(), "Paper.Lanterns.S01E01.1080p.WEB-DL-OLD", "Paper.Lanterns.S01E01.1080p.WEB-DL-OLD", "Paper.Lanterns.S01E01.1080p.WEB-DL-NEW", "Paper.Lanterns.S01E01.1080p.WEB-DL-LAST")
	for i, hash := range []string{"a", "a", "b", "c"} { // the second row is another indexer's, of today
		w.rows[i].InfoHash = strings.Repeat(hash, 40)
	}
	w.first = []time.Time{feedNow.Add(-fedFor), feedNow, feedNow, feedNow.Add(time.Second - fedFor)}
	got, err := w.FedReleases(t.Context(), askFor(core.EpisodeKey(1, 1, 1)), feedNow, func() bool { return false })
	if err != nil || len(got) != 1 || len(got[0].Eligible) != 2 || got[0].Eligible[0].Name != w.rows[2].Name || got[0].Eligible[1].Name != w.rows[3].Name {
		t.Errorf("%+v, %v", got, err)
	}
}

// What cannot be read is an error. It never says that nothing was brought.
func TestFedReleasesFail(t *testing.T) {
	rows := slices.Repeat([]string{"Paper.Lanterns.S01E01.1080p.WEB-DL-GRP"}, feedPage+1)
	for _, what := range []string{"the rows", "the second page", "the title", "the anime names", "a title that is not there", ""} {
		t.Run(strings.ReplaceAll(what, " ", "_"), func(t *testing.T) {
			w := newFeedShelf(lanternAnime(), rows...)
			if w.broken = what; what == "a title that is not there" {
				w.titles = nil
			}
			got, err := w.FedReleases(t.Context(), askFor(core.EpisodeKey(1, 1, 1)), feedNow, func() bool { return false })
			if failed := err != nil; failed != (what != "") || failed && len(got) != 0 || !failed && len(got) != 1 {
				t.Errorf("%d answers, %v", len(got), err)
			}
		})
	}
}

// It gives way between two pages and between two titles, and says how far it is.
func TestFedReleasesGiveWay(t *testing.T) {
	rows := slices.Repeat([]string{"Paper.Lanterns.S01.1080p.WEB-DL-GRP"}, 2*feedPage+1)
	asks := askFor(core.EpisodeKey(1, 1, 1), core.EpisodeKey(1, 1, 2), core.EpisodeKey(1, 1, 3))
	for at, want := range map[int]struct{ pages, answers int }{1: {1, 0}, 2: {2, 0}, 3: {3, 1}, 4: {3, 2}, 5: {3, 3}} {
		w := newFeedShelf(lanternShow(), rows...)
		n := 0
		got, err := w.FedReleases(t.Context(), asks, feedNow, func() bool { n++; return n == at })
		if err != nil || len(got) != want.answers || w.pages != want.pages {
			t.Errorf("somebody waits at %d: %d answers after %d pages, %v", at, len(got), w.pages, err)
		}
	}
}

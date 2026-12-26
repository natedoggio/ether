package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// An older show has the name of Paper Lanterns, and nothing knows of it.
var oldShowPosted = time.Date(2009, 5, 1, 0, 0, 0, 0, time.UTC)

const oldShowReason = "Posted before this episode was out. It is probably another show's."

func newLanterns(episode int) *core.Title {
	t := lanternEpisode(1, episode)
	t.ShowKey, t.ShowYear = core.ShowKey(77), 2024
	return t
}

func lanternPosted(id, name string, at time.Time) core.Release {
	r := lanternRow(id, name, 2500)
	r.PubDate = at
	return r
}

// oldLanterns is an answer in which no row says whose it is.
func oldLanterns() []core.Release {
	pack := lanternPosted("oldpack", "Paper.Lanterns.S01.1080p.BluRay.x264-OLD", oldShowPosted)
	pack.Size = 30000 << 20
	return []core.Release{pack,
		lanternPosted("old1", "Paper.Lanterns.S01E01.1080p.BluRay.x264-OLD", oldShowPosted),
		lanternPosted("old2", "Paper.Lanterns.S01E02.1080p.BluRay.x264-OLD", oldShowPosted)}
}

// A season's search that brings nothing but an older show's releases gives Keep
// nothing to take, and says why.
func TestSeasonForKeepLeavesOutTheOldShow(t *testing.T) {
	s, idx := seasonService(t, oldLanterns()...)
	episodes := []core.KeepSeasonEpisode{{Title: newLanterns(1), Profile: "1080p"}, {Title: newLanterns(2), Profile: "1080p"}}
	got, err := reviewSeason(t.Context(), s, episodes)
	if err != nil || len(idx.asked) != 1 {
		t.Fatal(err, len(idx.asked))
	}
	for i, review := range got {
		if review.Err != nil || len(review.Eligible) != 0 {
			t.Errorf("episode %d takes %v, %v", i+1, names(review.Eligible), review.Err)
		}
		early := 0
		for _, out := range review.RuledOut {
			if out.Reason == core.KeepPostedEarly {
				early++
			}
		}
		if early != 2 { // the pack and its own single
			t.Errorf("episode %d: %+v", i+1, review.RuledOut)
		}
	}
	for name, take := range map[string]func() ([]core.Release, error){
		"a search": func() ([]core.Release, error) {
			return s.SearchForKeep(t.Context(), newLanterns(1), core.KeepAsker{Profile: "1080p"})
		},
		"an offer": func() ([]core.Release, error) {
			return s.OfferedForKeep(t.Context(), newLanterns(1), core.KeepAsker{Profile: "1080p"}, oldLanterns()[1])
		},
	} {
		if rows, err := take(); err != nil || len(rows) != 0 {
			t.Errorf("%s gives %v, %v", name, names(rows), err)
		}
	}
}

// A feed's few rows are judged one by one, by the same rule.
func TestFeedRowOfAnOldShow(t *testing.T) {
	s, _ := seasonService(t)
	first := newLanterns(1)
	for _, tc := range []struct {
		row  core.Release
		want string
	}{
		{oldLanterns()[0], oldShowReason},
		{oldLanterns()[1], oldShowReason},
		{lanternPosted("new1", "Paper.Lanterns.S01E01.1080p.WEB-DL.H264-NEW", first.Released.Add(3*time.Hour)), ""},
	} {
		if _, reason, err := s.FeedCandidate(t.Context(), first, withParsed(tc.row)); err != nil || reason != tc.want {
			t.Errorf("%s: %q, %v", tc.row.Name, reason, err)
		}
	}
	got := s.RankFedForKeep(t.Context(), asked("1080p", first), oldLanterns(), never)
	if len(got) != 1 || got[0].Err != nil || len(got[0].Eligible) != 0 {
		t.Errorf("Keep takes %+v", got)
	}
}

// Play plays none of them, says why, and asks nobody about them.
func TestPlayNamesTheReason(t *testing.T) {
	rows := oldLanterns()[:2]
	asked := 0
	s := New(&torrentIndexer{fakeIndexer: &fakeIndexer{releases: rows}}, fakeHealth{}, nil, testCfg(), Options{
		ReleaseTitleIDs: func(context.Context, core.MediaType, string) (core.IDs, error) { asked++; return core.IDs{}, nil }})
	defer s.Close()
	title := newLanterns(1)
	res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()})
	var others *core.OnlyDifferentTitlesError
	if !errors.As(err, &others) {
		t.Fatalf("plays %+v, %v", res, err)
	}
	if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps(), Prefer: rows[1].ID}); !errors.Is(err, core.ErrReleaseIdentity) && !errors.As(err, &others) {
		t.Errorf("the old show's, asked for by name: %v", err)
	}
	early := []string{}
	for _, c := range s.Traces()[0].Candidates {
		if c.Reason == oldShowReason {
			early = append(early, c.Name)
		}
	}
	slices.Sort(early)
	if len(early) != 2 || !strings.Contains(early[0], "S01.1080p") || !strings.Contains(early[1], "S01E01") || asked != 0 {
		t.Errorf("early: %v, %d questions", early, asked)
	}
	// The show's own plays beside them, also one posted a little before.
	for id, at := range map[string]time.Time{"own": title.Released, "preview": title.Released.AddDate(0, 0, -20), "undated": {}} {
		s := New(&torrentIndexer{fakeIndexer: &fakeIndexer{releases: append(oldLanterns(), lanternPosted(id, "Paper.Lanterns.S01E01.720p.WEB-DL.H264-NEW", at))}}, fakeHealth{}, nil, testCfg(), Options{})
		defer s.Close()
		if res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()}); err != nil || !strings.HasSuffix(res.Release.Name, "-NEW") {
			t.Errorf("%s: %+v, %v", id, res, err)
		}
	}
}

// What Ether holds has the day it was stored, and was posted no later. So a season that
// it held before the show began is the older show's, and one from later can be its own.
func TestHeldSeasonOfAnOldShow(t *testing.T) {
	s, _ := seasonService(t)
	first, last := newLanterns(1), newLanterns(8)
	last.Released = first.Released.AddDate(0, 0, 49) // weekly dates, whatever came out when
	for _, tc := range []struct {
		name   string
		stored time.Time
		want   int
	}{
		{"years before", oldShowPosted, 0},
		{"on the first day", first.Released, 1},
		{"long after", first.Released.AddDate(2, 0, 0), 1},
	} {
		held := vault.ReleaseFor(vault.Entry{Key: vault.TorrentKey(lanternRow("held", "", 1).InfoHash), Kind: vault.KindTorrent,
			Name: "Paper.Lanterns.S01.1080p.WEB-DL.x264-GRP", Size: 30000 << 20, Added: tc.stored, Health: vault.HealthOK})
		for _, title := range []*core.Title{first, last} {
			rows, err := s.RankHeldForKeep(t.Context(), title, core.KeepAsker{Profile: "1080p"}, []core.Release{held})
			if err != nil || len(rows) != tc.want {
				t.Errorf("stored %s, episode %d: %v, %v", tc.name, title.Episode, names(rows), err)
			}
		}
	}
}

// A season that comes out at once is posted whole on that day, while the catalogue can
// have a date a week later for each episode.
func TestSeasonThatComesOutAtOnce(t *testing.T) {
	for season, out := range map[int]time.Time{1: time.Date(2024, 11, 20, 0, 0, 0, 0, time.UTC), 2: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)} {
		for _, number := range []int{1, 8} {
			title := lanternEpisode(season, number)
			title.ShowKey, title.ShowYear, title.Released = core.ShowKey(77), 2024, out.AddDate(0, 0, 7*(number-1))
			for _, name := range []string{fmt.Sprintf("Paper.Lanterns.S%02dE%02d.1080p.WEB-DL.H264-GRP", season, number), fmt.Sprintf("Paper.Lanterns.S%02d.1080p.WEB-DL.H264-GRP", season)} {
				row := lanternPosted("own", name, out)
				if strings.Contains(name, "S0"+fmt.Sprint(season)+".") {
					row.Size = 20000 << 20
				}
				s, _ := seasonService(t, row)
				if rows, err := s.SearchForKeep(t.Context(), title, core.KeepAsker{Profile: "1080p"}); err != nil || len(rows) != 1 {
					t.Errorf("%s for episode %d: Keep takes %v, %v", name, number, names(rows), err)
				}
				if _, reason, err := s.FeedCandidate(t.Context(), title, withParsed(row)); err != nil || reason != "" {
					t.Errorf("%s for episode %d: a feed's is refused: %q, %v", name, number, reason, err)
				}
			}
		}
	}
}

// A film has no episode's date: one that is listed long before the date the catalogue
// has for it, which can be a later release's, is taken as ever.
func TestFilmPostedBeforeItsDate(t *testing.T) {
	film := &core.Title{Key: core.MovieKey(5), Type: core.TypeMovie, Title: "Harbour Lights", Year: 2020, Runtime: 100 * time.Minute, Released: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)}
	row := torrent(rel("film", "Harbour.Lights.2020.1080p.BluRay.x264-GRP", 8000))
	row.PubDate = time.Date(2019, 3, 1, 0, 0, 0, 0, time.UTC)
	s, _ := seasonService(t, row)
	if rows, err := s.SearchForKeep(t.Context(), film, core.KeepAsker{Profile: "1080p"}); err != nil || len(rows) != 1 {
		t.Errorf("Keep takes %v, %v", names(rows), err)
	}
	if _, reason, err := s.FeedCandidate(t.Context(), film, withParsed(row)); err != nil || reason != "" {
		t.Errorf("a feed's: %q, %v", reason, err)
	}
	play := New(&torrentIndexer{fakeIndexer: &fakeIndexer{releases: []core.Release{row}}}, fakeHealth{}, nil, testCfg(), Options{})
	defer play.Close()
	if res, err := play.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); err != nil || res.Release.Name != row.Name {
		t.Errorf("a play: %+v, %v", res, err)
	}
}

// The catalogue knows both shows, and the older one's release has a title that the new
// one's first episode has as well. It is refused, so it does not show whose the bare
// names beside it are.
func TestOldShowDoesNotMakeTheNewOneAmbiguous(t *testing.T) {
	title := newLanterns(1)
	title.Title = "Pilot"
	own := lanternPosted("own", "Paper.Lanterns.S01E01.1080p.WEB-DL.H264-NEW", title.Released)
	rows := []core.Release{lanternPosted("old", "Paper.Lanterns.S01E01.Pilot.1080p.BluRay.x264-OLD", oldShowPosted), own}
	s := New(&torrentIndexer{fakeIndexer: &fakeIndexer{releases: rows}}, fakeHealth{}, nil, testCfg(), Options{
		EpisodeIdentity: func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error) {
			return core.EpisodeIdentity{OtherShows: map[string][]core.EpisodeNamesake{"Paper Lanterns": {{Year: 2009}}}}, nil
		}})
	defer s.Close()
	if res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()}); err != nil || res.Release.Name != own.Name {
		t.Errorf("plays %+v, %v: %+v", res, err, s.Traces()[0].Candidates)
	}
}

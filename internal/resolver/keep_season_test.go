package resolver

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// seasonIndex answers each request by its season and episode and keeps what
// it was asked.
type seasonIndex struct {
	*keepIndex
	asked  []core.SearchRequest
	ended  int // searches told to be over and complete
	answer func(context.Context, core.SearchRequest) ([]core.Release, error)
}

func (i *seasonIndex) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	i.asked = append(i.asked, q)
	return i.answer(ctx, q)
}

func (i *seasonIndex) FinishSearch(context.Context, core.SearchRequest, []core.Release, *core.SearchGather) {
	i.ended++
}

func lanternEpisode(season, episode int) *core.Title {
	return &core.Title{Key: core.EpisodeKey(77, season, episode), Type: core.TypeEpisode, ShowTitle: "Paper Lanterns",
		Title: fmt.Sprintf("Chapter %d", episode), Season: season, Episode: episode, Runtime: 49 * time.Minute, ShowIDs: core.IDs{TVDB: 9077},
		Released: time.Date(2024, 1, episode, 0, 0, 0, 0, time.UTC)}
}

func lanternRow(id, name string, mb int64) core.Release {
	r := torrent(rel(id, name, mb))
	r.InfoHash, r.IndexerID = fmt.Sprintf("%x", sha1.Sum([]byte(id))), "idx"
	return r
}

func seasonService(t *testing.T, rows ...core.Release) (*Service, *seasonIndex) {
	t.Helper()
	idx := &seasonIndex{keepIndex: &keepIndex{t: t, fakeIndexer: &fakeIndexer{}}}
	idx.answer = func(context.Context, core.SearchRequest) ([]core.Release, error) { return slices.Clone(rows), nil }
	s := New(idx, nil, store.OpenTest(t), testCfg(), Options{
		SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
	t.Cleanup(func() { _ = s.Close() })
	return s, idx
}

func names(rows []core.Release) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}

// reviewSeason is what ReviewSeasonForKeep hands on.
func reviewSeason(ctx context.Context, s interface {
	ReviewSeasonForKeep(context.Context, []core.KeepSeasonEpisode, func(core.KeepSeasonReview) error) error
}, of []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
	err := s.ReviewSeasonForKeep(ctx, of, func(r core.KeepSeasonReview) error {
		out = append(out, r)
		return nil
	})
	return out, err
}

// A search in the background ranks no further while a Play starts.
func TestSeasonReviewsWaitForAPlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Service{now: time.Now}
		for _, tc := range []struct{ plays, time, waits time.Duration }{
			{0, time.Minute, 0},
			{2950 * time.Millisecond, time.Minute, 3 * time.Second},
			{3 * time.Second, time.Second, time.Second},
			{time.Hour, 5 * time.Minute, playsFirstFor}, // somebody always starts one
		} {
			began := time.Now()
			ctx, stop := context.WithTimeout(t.Context(), tc.time)
			if tc.plays > 0 {
				s.plays.now.Store(1)
				time.AfterFunc(tc.plays, func() { s.plays.now.Store(0) })
			}
			left := playsFirstFor
			for range 3 { // episodes
				s.playsFirst(ctx, &left)
			}
			if took := time.Since(began); took != tc.waits {
				t.Errorf("%+v: waited %s", tc, took)
			}
			stop()
			time.Sleep(time.Hour)
		}
	})
}

// Each review is handed on before the next episode is ranked, and whoever takes them
// can end that.
func TestSeasonReviewsOneByOne(t *testing.T) {
	s, _ := seasonService(t, lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 2000))
	var asks []core.KeepSeasonEpisode
	for n := range 3 {
		asks = append(asks, core.KeepSeasonEpisode{Title: lanternEpisode(2, n+1), Profile: "1080p"})
	}
	enough, taken := errors.New("enough"), 0
	err := s.ReviewSeasonForKeep(t.Context(), asks, func(r core.KeepSeasonReview) error {
		if taken++; len(r.Eligible) != 1 || r.Err != nil {
			t.Errorf("%+v", r)
		}
		if taken == 2 {
			return enough
		}
		return nil
	})
	if taken != 2 || !errors.Is(err, enough) {
		t.Errorf("%d taken, %v", taken, err)
	}
}

// One season search is one request without anything of an episode, whichever
// episode asks, and gives every episode its own list: the packs of the season
// with that episode's target, and its singles, but no other's.
func TestReviewSeasonForKeep(t *testing.T) {
	pack := lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000)
	part := lanternRow("range", "Paper.Lanterns.S02E01-E02.1080p.WEB-DL.H264-GRP", 4000)
	several := lanternRow("several", "Paper.Lanterns.S01-S03.1080p.WEB-DL.H264-GRP", 60000)
	wrong := lanternRow("wrongseason", "Paper.Lanterns.S03.1080p.WEB-DL.H264-GRP", 20000)
	one := lanternRow("single1", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	three := lanternRow("single003", "Paper.Lanterns.S02E03.1080p.WEB-DL.H264-GRP", 2000)
	s, idx := seasonService(t, wrong, pack, part, several, one, three)
	episodes := []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"}, {Title: lanternEpisode(2, 3), Profile: "1080p"}, {Title: lanternEpisode(2, 4), Profile: "deleted"}}
	got, err := reviewSeason(t.Context(), s, episodes)
	if err != nil || len(got) != 3 {
		t.Fatal(got, err)
	}
	if len(idx.asked) != 1 {
		t.Fatalf("%d requests", len(idx.asked))
	}
	for i, want := range [][]string{{one.Name, pack.Name, part.Name, several.Name}, {three.Name, pack.Name, several.Name}} {
		have := names(got[i].Eligible)
		slices.Sort(have)
		slices.Sort(want)
		if got[i].Err != nil || !slices.Equal(have, want) || got[i].Verdict(got[i].Err) != core.KeepReviewComplete {
			t.Errorf("episode %d: %v %v, want %v", i, have, got[i].Err, want)
		}
		for _, r := range got[i].Eligible {
			if r.Target == nil || r.Target.Episode != episodes[i].Title.Episode || r.Target.Season != 2 {
				t.Errorf("episode %d: %s has target %+v", i, r.Name, r.Target)
			}
		}
	}
	// What a stored list needs to hold a pack once and to say what it has.
	rows := map[string][]core.Release{}
	for _, review := range got[:2] {
		for _, r := range review.Eligible {
			rows[r.Name] = append(rows[r.Name], r)
		}
		for _, o := range review.RuledOut {
			rows[o.Release.Name] = append(rows[o.Release.Name], o.Release)
		}
	}
	for _, want := range []core.Release{pack, part, several, wrong} {
		same := rows[want.Name]
		if len(same) != 2 {
			t.Errorf("%s is in %d lists", want.Name, len(same))
			continue
		}
		for _, r := range same {
			id := r.ID
			if r.Target != nil && r.Target.PackID != "" {
				id = r.Target.PackID
			}
			if id != want.ID || r.IndexerID != want.IndexerID || r.TorrentInfoHash() != want.InfoHash || len(r.Info.Seasons) == 0 || !r.Info.FullSeason && len(r.Info.Episodes) != 2 {
				t.Errorf("%s: %s %s %s %+v", want.Name, id, r.IndexerID, r.TorrentInfoHash(), r.Info)
			}
		}
	}
	if !errors.Is(got[2].Err, ErrUnknownProfile) {
		t.Errorf("a missing profile: %v", got[2].Err)
	}

	// The same question from any episode of the season.
	if _, err := reviewSeason(t.Context(), s, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 9), Profile: "1080p"}}); err != nil {
		t.Fatal(err)
	}
	q := idx.asked[0]
	if !reflect.DeepEqual(q, idx.asked[1]) || q.Season != 2 || q.Episode != 0 || q.Type != core.TypeEpisode || q.IDs.TVDB != 9077 || !q.Released.IsZero() || q.EpisodeTitle != "" {
		t.Errorf("season request %+v, then %+v", q, idx.asked[1])
	}

	// The pick's way back: the same rows, and the title search does not
	// ask for the season.
	for _, i := range []int{0, 1} {
		rows, err := s.SearchSeasonForKeep(t.Context(), episodes[i].Title, core.KeepAsker{Profile: "1080p"}, "idx")
		if err != nil || !reflect.DeepEqual(rows, got[i].Eligible) {
			t.Errorf("episode %d: found again %v %v, want %v", i, names(rows), err, names(got[i].Eligible))
		}
	}
	idx.asked = nil
	if _, err := s.SearchForKeep(t.Context(), episodes[0].Title, core.KeepAsker{Profile: "1080p"}); err != nil || len(idx.asked) != 1 || idx.asked[0].Episode != 1 {
		t.Errorf("title search %+v %v", idx.asked, err)
	}
}

// What has no season to ask for spends no request.
func TestKeepSeasonRefusals(t *testing.T) {
	s, idx := seasonService(t)
	film, special, dated, manual := matrixTitle(), lanternEpisode(0, 1), lanternEpisode(2, 1), lanternEpisode(2, 1)
	dated.Genres = []string{"Talk Show"}
	manual.ManualType = "episode"
	for name, title := range map[string]*core.Title{"none": nil, "film": film, "special": special, "manual": manual, "dated": dated} {
		if _, ok := s.KeepSeason(title); ok {
			t.Errorf("%s: has a season to ask for", name)
		}
		if _, err := reviewSeason(t.Context(), s, []core.KeepSeasonEpisode{{Title: title, Profile: "1080p"}}); !errors.Is(err, core.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Nor is a season asked for with a profile that is gone.
	got, err := reviewSeason(t.Context(), s, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "gone"}})
	if err != nil || !errors.Is(got[0].Err, ErrUnknownProfile) {
		t.Error(got, err)
	}
	if _, err := s.SearchSeasonForKeep(t.Context(), lanternEpisode(2, 1), core.KeepAsker{Profile: "gone"}, ""); !errors.Is(err, ErrUnknownProfile) {
		t.Error(err)
	}
	if len(idx.asked) != 0 {
		t.Errorf("asked %+v", idx.asked)
	}
	if n, ok := s.KeepSeason(lanternEpisode(2, 1)); !ok || n != 2 {
		t.Error(n, ok)
	}
}

// Pins and missing answers are each episode's own or the whole season's.
func TestReviewSeasonVerdicts(t *testing.T) {
	pack := lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000)
	first, second := lanternEpisode(2, 1), lanternEpisode(2, 2)
	episodes := []core.KeepSeasonEpisode{{Title: first, Profile: "1080p"}, {Title: second, Profile: "1080p"}}
	verdicts := func(s *Service) (out []core.KeepReviewVerdict) {
		t.Helper()
		got, err := reviewSeason(t.Context(), s, episodes)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range got {
			out = append(out, r.Verdict(r.Err))
			if r.Ranked == r.Strict {
				t.Errorf("ranked %v with a pin %v", r.Ranked, r.Strict)
			}
		}
		return out
	}
	want := func(name string, got []core.KeepReviewVerdict, want ...core.KeepReviewVerdict) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	pin := func(s *Service, e *core.Title) {
		t.Helper()
		r := s.normalizeSearchResults(s.searchRequest(t.Context(), e), []core.Release{pack})[0]
		if _, err := s.PinWithFallback(t.Context(), e.Key, e.Title, r, "", false); err != nil {
			t.Fatal(err)
		}
	}
	s, idx := seasonService(t, pack)
	pin(s, first)
	want("one pinned", verdicts(s), core.KeepReviewPinned, core.KeepReviewComplete)
	if len(idx.asked) != 1 {
		t.Errorf("%d requests", len(idx.asked))
	}
	pin(s, second)
	want("all pinned", verdicts(s), core.KeepReviewPinned, core.KeepReviewPinned)
	if len(idx.asked) != 1 {
		t.Errorf("a season of pins asked %d times", len(idx.asked))
	}

	s, idx = seasonService(t)
	want("nothing found", verdicts(s), core.KeepReviewComplete, core.KeepReviewComplete)
	missing := func(rows ...core.Release) func(context.Context, core.SearchRequest) ([]core.Release, error) {
		return func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
			core.NoteSearchIncomplete(ctx)
			return rows, nil
		}
	}
	idx.answer = missing(pack)
	want("one source missing", verdicts(s), core.KeepReviewPartial, core.KeepReviewPartial)
	idx.answer = missing()
	want("no answer", verdicts(s), core.KeepReviewNoAnswer, core.KeepReviewNoAnswer)
}

// The rules hold for Usenet as for torrents once Keep takes it; until then no
// Usenet source is asked and no NZB is listed.
func TestReviewSeasonUsenet(t *testing.T) {
	nzb := func(id, name string, mb int64) core.Release {
		r := rel(id, name, mb)
		r.IndexerID = "news"
		return r
	}
	pack, single := nzb("npack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000), nzb("nsingle", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	other := nzb("nother", "Paper.Lanterns.S02E02.1080p.WEB-DL.H264-GRP", 2000)
	s, idx := seasonService(t)
	var torrentOnly bool
	idx.answer = func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
		torrentOnly = core.TorrentOnlySearch(ctx)
		return []core.Release{pack, single, other}, nil
	}
	for _, on := range []bool{false, true} {
		s.keepUsenet, s.keepMayFetch = func() bool { return on }, func(core.Release) bool { return true }
		got, err := reviewSeason(t.Context(), s, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"}})
		if err != nil || got[0].Err != nil {
			t.Fatal(on, got, err)
		}
		have, want := names(got[0].Eligible), []string{}
		if on {
			want = []string{pack.Name, single.Name}
		}
		slices.Sort(have)
		if !slices.Equal(have, want) || torrentOnly == on {
			t.Errorf("usenet %v: %v, torrents only %v", on, have, torrentOnly)
		}
		for _, r := range got[0].Eligible {
			if r.Name == pack.Name && (r.Target == nil || r.Target.PackID != "npack" || r.Target.Episode != 1) {
				t.Errorf("pack target %+v", r.Target)
			}
		}
	}
}

// Each episode is ranked as its own search ranks the same rows: the same
// order, IDs and targets by its own profile, and the same reasons.
func TestSeasonRankingIsTheEpisodesOwn(t *testing.T) {
	rows := []core.Release{
		lanternRow("pack720", "Paper.Lanterns.S02.720p.WEB-DL.H264-GRP", 9000),
		lanternRow("single1", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000),
		lanternRow("pack2160", "Paper.Lanterns.S02.2160p.WEB-DL.H265-GRP", 60000),
		lanternRow("single3", "Paper.Lanterns.S02E03.2160p.WEB-DL.H265-GRP", 7000),
		lanternRow("range", "Paper.Lanterns.S02E01-E03.1080p.BluRay.H264-GRP", 9000),
		lanternRow("pack1080", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000),
		lanternRow("cam", "Paper.Lanterns.S02E01.HDCAM.H264-GRP", 900),
		lanternRow("other", "Tin.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000),
	}
	anime := func(e *core.Title) *core.Title {
		e.Keywords, e.Language, e.Genres = []string{"anime"}, "ja", []string{"Animation"}
		return e
	}
	for _, tc := range []struct {
		name  string
		title func(season, episode int) *core.Title
	}{
		{"series", lanternEpisode},
		{"anime", func(season, episode int) *core.Title { return anime(lanternEpisode(season, episode)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, idx := seasonService(t, rows...)
			var episodes []core.KeepSeasonEpisode
			for n := 1; n <= 3; n++ {
				for _, profile := range []string{"1080p", "4K"} {
					episodes = append(episodes, core.KeepSeasonEpisode{Title: tc.title(2, n), KeepAsker: core.KeepAsker{Profile: profile}})
				}
			}
			got, err := reviewSeason(t.Context(), s, episodes)
			if err != nil {
				t.Fatal(err)
			}
			if q := idx.asked[0]; q.Anime != episodes[0].Title.IsAnime() {
				t.Errorf("asked with anime %v", q.Anime)
			}
			for i, e := range episodes {
				own, err := s.ReviewForKeep(t.Context(), e.Title, core.KeepAsker{Profile: e.Profile})
				if err != nil || len(own.Eligible) < 3 || len(own.RuledOut) == 0 {
					t.Fatal(names(own.Eligible), err)
				}
				got[i].Answers = nil // only a search for several profiles says that
				if !reflect.DeepEqual(got[i].KeepReview, own) || got[i].Err != nil {
					t.Errorf("episode %d by %s: %v %v\nits own search: %v", e.Title.Episode, e.Profile, names(got[i].Eligible), got[i].Err, names(own.Eligible))
				}
			}
			if a, b := names(got[0].Eligible), names(got[1].Eligible); slices.Equal(a, b) {
				t.Errorf("both profiles rank %v", a)
			}
		})
	}
}

// Whatever a source says of one episode, as an add-on does that was asked
// for the season by its first, does not reach another: no file name goes with
// a pack into an episode's target, and the search finds the same release again.
func TestSeasonRowsNameNoFile(t *testing.T) {
	for _, name := range []string{"Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", "Paper.Lanterns.S02E01-E03.1080p.WEB-DL.H264-GRP", "Paper Lanterns Season 2 1080p WEB-DL H264-GRP"} {
		pack := lanternRow("addon", name, 2000)
		pack.GUID, pack.FileName = "btih:"+pack.InfoHash, "Pilot.mkv"
		pack.MagnetURL = "magnet:?xt=urn:btih:" + pack.InfoHash
		s, _ := seasonService(t, pack)
		for _, n := range []int{1, 3} {
			got, err := reviewSeason(t.Context(), s, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, n), Profile: "1080p"}})
			if err != nil || len(got[0].Eligible) != 1 {
				t.Fatal(name, got, err)
			}
			r := got[0].Eligible[0]
			if r.FileName != "" || r.Target == nil || r.Target.FileName != "" || r.Target.Episode != n {
				t.Errorf("%s, episode %d: file %q, target %+v", name, n, r.FileName, r.Target)
			}
			again, err := s.SearchSeasonForKeep(t.Context(), lanternEpisode(2, n), core.KeepAsker{Profile: "1080p"}, "idx")
			if err != nil || !reflect.DeepEqual(again, got[0].Eligible) {
				t.Errorf("%s, episode %d: found again %+v, %v", name, n, again, err)
			}
		}
	}
}

// The search for a release picked before asks only the source it came from,
// also for a show that goes by date by now. A person's press asks all.
func TestSeasonPickAsksItsSource(t *testing.T) {
	s, idx := seasonService(t)
	var asked []string
	idx.answer = func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
		asked = nil
		for _, id := range []string{"idx", "added since"} {
			if !core.IndexerSkipped(ctx, id) {
				asked = append(asked, id)
			}
		}
		return nil, nil
	}
	dated := lanternEpisode(2, 1)
	dated.Genres = []string{"Talk Show"}
	for name, e := range map[string]*core.Title{"season": lanternEpisode(2, 1), "dated": dated} {
		if _, err := s.SearchSeasonForKeep(t.Context(), e, core.KeepAsker{Profile: "1080p"}, "idx"); err != nil || !slices.Equal(asked, []string{"idx"}) {
			t.Errorf("%s: asked %v, %v", name, asked, err)
		}
	}
	// One source's answer is not told on as the title's: a plugin that is asked
	// once for a title would miss the others.
	if idx.ended != 0 {
		t.Errorf("%d searches of one source counted as the title's", idx.ended)
	}
	if _, err := s.SearchForKeep(t.Context(), dated, core.KeepAsker{Profile: "1080p"}); err != nil || idx.ended != 1 {
		t.Errorf("an ordinary search ended %d times, %v", idx.ended, err)
	}
	if _, err := reviewSeason(t.Context(), s, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"}}); err != nil || len(asked) != 2 {
		t.Errorf("a press asked %v, %v", asked, err)
	}
}

// Play reads which episode numbers a search has seen. A season search for
// Keep leaves that alone, whether a source or the library has the release, and
// so does the search for a release picked before.
func TestSeasonSearchLeavesPlaysNumbers(t *testing.T) {
	single := func(n int) core.Release {
		return lanternRow(fmt.Sprint("single", n), fmt.Sprintf("Paper.Lanterns.S02E%02d.1080p.WEB-DL.H264-GRP", n), 2000)
	}
	for _, from := range []string{"source", "library"} {
		var rows []core.Release
		lib := &replayVault{}
		for n := 1; n <= 2; n++ {
			r := single(n)
			if from == "source" {
				rows = append(rows, r)
			} else {
				lib.entries = append(lib.entries, vault.Entry{Key: vault.TorrentKey(r.InfoHash), Kind: vault.KindTorrent, Name: r.Name, Size: r.Size, Health: vault.HealthOK})
			}
		}
		s, _ := seasonService(t, rows...)
		if from == "library" {
			s.vault = lib
		}
		var episodes []core.KeepSeasonEpisode
		for n := 1; n <= 2; n++ {
			episodes = append(episodes, core.KeepSeasonEpisode{Title: lanternEpisode(2, n), KeepAsker: core.KeepAsker{Profile: "1080p"}})
		}
		got, err := reviewSeason(t.Context(), s, episodes)
		if err != nil || len(got[0].Eligible) != 1 || len(got[1].Eligible) != 1 {
			t.Fatal(from, got, err)
		}
		for _, e := range episodes {
			if again, err := s.SearchSeasonForKeep(t.Context(), e.Title, core.KeepAsker{Profile: "1080p"}, "idx"); err != nil || len(again) != 1 {
				t.Fatal(from, again, err)
			}
		}
		if len(s.seasonReleaseNumbers) != 0 {
			t.Errorf("%s: stored %+v", from, s.seasonReleaseNumbers)
		}
		if _, err := s.SearchForKeep(t.Context(), episodes[0].Title, core.KeepAsker{Profile: "1080p"}); err != nil || len(s.seasonReleaseNumbers) != 1 {
			t.Errorf("%s: the episode's own search stored %+v, %v", from, s.seasonReleaseNumbers, err)
		}
	}
}

// Sources that refuse Keep for good leave a search of all of them complete.
// For a picked release its own source is the only one asked, so its refusal is
// no answer.
func TestSeasonPickRefusedBySource(t *testing.T) {
	dated := lanternEpisode(2, 1)
	dated.Genres = []string{"Talk Show"}
	for _, kind := range []string{core.KeepCoverageSignedOut, core.KeepCoverageTunnel, core.KeepCoverageSourceLimit} {
		s, idx := seasonService(t)
		idx.answer = func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
			core.NoteKeepPolicy(ctx, kind)
			return nil, errors.New("refused")
		}
		for name, e := range map[string]*core.Title{"season": lanternEpisode(2, 1), "dated": dated} {
			if _, err := s.SearchSeasonForKeep(t.Context(), e, core.KeepAsker{Profile: "1080p"}, "idx"); !errors.Is(err, core.ErrSourceUnavailable) {
				t.Errorf("%s, %s: %v", kind, name, err)
			}
		}
		got, err := reviewSeason(t.Context(), s, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"}})
		if err != nil || got[0].Err != nil {
			t.Errorf("%s: a press %v, %+v", kind, err, got)
		}
		if _, err := s.SearchForKeep(t.Context(), lanternEpisode(2, 1), core.KeepAsker{Profile: "1080p"}); err != nil {
			t.Errorf("%s: an episode's own search %v", kind, err)
		}
	}
}

// What an add-on says of the size is that of the file it names: a pack's is
// unknown, a single's is its own.
func TestSeasonAddonSizes(t *testing.T) {
	pack := lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 3000)
	part := lanternRow("part", "Paper.Lanterns.S02E01-E03.1080p.WEB-DL.H264-GRP", 3000)
	single := lanternRow("single1", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	whole := lanternRow("whole", "Paper.Lanterns.S02.1080p.BluRay.H264-GRP", 30000)
	for _, r := range []*core.Release{&pack, &part, &single} {
		r.FileName, r.Info = "Pilot.mkv", releaseparse.Parse(r.Name)
	}
	s, _ := seasonService(t, pack, part, single, whole)
	got, err := reviewSeason(t.Context(), s, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"}})
	if err != nil || len(got[0].Eligible) != 4 {
		t.Fatal(got, err)
	}
	want := map[string]int64{pack.Name: 0, part.Name: 0, single.Name: single.Size, whole.Name: whole.Size}
	for _, r := range got[0].Eligible {
		if r.Size != want[r.Name] {
			t.Errorf("%s has %d bytes, want %d", r.Name, r.Size, want[r.Name])
		}
	}
}

// A review says of each release it lists where its quality stands for the
// profile: packs and singles alike, and equal for two the profile holds equal.
func TestReviewSteps(t *testing.T) {
	s, _ := seasonService(t,
		lanternRow("low", "Paper.Lanterns.S02.720p.WEB-DL.H264-GRP", 9000),
		lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000),
		lanternRow("one", "Paper.Lanterns.S02E01.1080p.BluRay.H264-GRP", 4000))
	got, err := reviewSeason(t.Context(), s, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"}})
	if err != nil || len(got) != 1 || len(got[0].Steps) != len(got[0].Eligible) {
		t.Fatalf("%+v, %v", got, err)
	}
	steps := map[string]int{}
	for i, r := range got[0].Eligible {
		steps[r.Name[len("Paper.Lanterns."):]] = got[0].Steps[i]
	}
	if len(steps) != 3 || steps["S02.1080p.WEB-DL.H264-GRP"] != steps["S02E01.1080p.BluRay.H264-GRP"] || steps["S02.720p.WEB-DL.H264-GRP"] >= steps["S02.1080p.WEB-DL.H264-GRP"] {
		t.Errorf("%v", steps)
	}
}

// So does the search of a season for a list of titles. One that a person waits for goes on.
func TestSeasonOfAListWaitsForAPlay(t *testing.T) {
	for name, tc := range map[string]struct {
		as    func(context.Context) context.Context
		waits bool
	}{
		"a list's":                {core.WithListSearch, true},
		"one with a few requests": {core.WithFewRequests, true},
		"a person's":              {func(ctx context.Context) context.Context { return ctx }, false},
	} {
		s, _ := seasonService(t, lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 2000))
		var over atomic.Bool
		s.plays.now.Store(1)
		play := time.AfterFunc(500*time.Millisecond, func() {
			over.Store(true)
			s.plays.now.Store(0)
		})
		if err := s.ReviewSeasonForKeep(tc.as(t.Context()), []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"}}, func(core.KeepSeasonReview) error {
			if over.Load() != tc.waits {
				t.Errorf("%s: ranked after the play had started %t", name, over.Load())
			}
			return nil
		}); err != nil {
			t.Error(name, err)
		}
		play.Stop()
	}
}

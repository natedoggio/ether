package resolver

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func asked(profile string, titles ...*core.Title) (out []core.KeepSeasonEpisode) {
	for _, t := range titles {
		out = append(out, core.KeepSeasonEpisode{Title: t, KeepAsker: core.KeepAsker{Profile: profile}})
	}
	return out
}

// askedLibrary fails the test when it is searched.
type askedLibrary struct {
	vault.Store
	t *testing.T
}

func (l askedLibrary) Search(context.Context, core.SearchRequest) ([]vault.Entry, error) {
	l.t.Error("the library was searched")
	return nil, nil
}

func never() bool { return false }

// Releases that a feed brought are ranked for each episode as a search ranks
// them, NZBs too where they are saved, and nobody is asked for anything, nor is the library.
func TestRankFedForKeep(t *testing.T) {
	pack := lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000)
	one := lanternRow("single1", "Paper.Lanterns.S02E01.1080p.BluRay.x264-GRP", 4000)
	one.TitleIDs, one.PubDate = core.IDs{TVDB: 9077}, time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	two := lanternRow("single2", "Paper.Lanterns.S02E02.1080p.WEB-DL.H264-GRP", 2000)
	uhd := lanternRow("uhd", "Paper.Lanterns.S02E01.2160p.WEB-DL.H265-GRP", 9000)
	other := lanternRow("othershow", "Harbor.Lights.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	conflict := lanternRow("conflict", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-OTHER", 2000)
	conflict.TitleIDs = core.IDs{TVDB: 1}
	usenet := rel("nzb", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-NZB", 2000)
	bare := lanternRow("bare", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-BARE", 2000)
	bare.InfoHash = ""
	private := lanternRow("private", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-PRIV", 2000)
	private.Private = true
	all := []core.Release{pack, one, two, uhd, other, conflict, usenet, bare, private}
	s, idx := seasonService(t, all...)
	first, second := lanternEpisode(2, 1), lanternEpisode(2, 2)

	want, err := s.SearchForKeep(t.Context(), first, core.KeepAsker{Profile: "1080p"})
	if err != nil || len(want) != 3 {
		t.Fatalf("a search takes %v %v", names(want), err)
	}
	library, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
	if err != nil {
		t.Fatal(err)
	}
	s.vault = askedLibrary{Store: library, t: t}
	idx.asked = nil
	got := s.RankFedForKeep(t.Context(), asked("1080p", first, second, lanternEpisode(2, 3)), all, never)
	if len(got) != 3 || got[0].Err != nil || got[1].Err != nil || got[2].Err != nil || !slices.Equal(names(got[0].Eligible), names(want)) {
		t.Fatalf("a feed's are %+v, want %v", got, names(want))
	}
	for i, r := range got[0].Eligible {
		if r.ID != want[i].ID || r.Private != want[i].Private || r.Target == nil && want[i].Target != nil {
			t.Errorf("%s: %+v, want %+v", r.Name, r, want[i])
		}
		if r.Name == one.Name && (r.TitleIDs != one.TitleIDs || !r.PubDate.Equal(one.PubDate)) {
			t.Errorf("what its source says is lost: %+v, %v", r.TitleIDs, r.PubDate)
		}
	}
	s.keepUsenet, s.keepMayFetch = func() bool { return true }, func(core.Release) bool { return true }
	both := s.RankFedForKeep(t.Context(), asked("1080p", first, second), all, never)
	s.keepUsenet = nil
	if len(both) != 2 || !slices.Contains(names(both[0].Eligible), usenet.Name) || len(both[0].Eligible) != len(want)+1 || len(both[0].Steps) != len(want)+1 || slices.Contains(names(both[1].Eligible), usenet.Name) {
		t.Errorf("with NZBs saved: %v and %v, steps %v", names(both[0].Eligible), names(both[1].Eligible), both[0].Steps)
	}
	if !slices.Equal(names(got[1].Eligible), []string{pack.Name, two.Name}) && !slices.Equal(names(got[1].Eligible), []string{two.Name, pack.Name}) {
		t.Errorf("the second episode's are %v", names(got[1].Eligible))
	}
	if !slices.Equal(names(got[2].Eligible), []string{pack.Name}) {
		t.Errorf("the third episode's are %v", names(got[2].Eligible))
	}
	if got := s.RankFedForKeep(t.Context(), asked("1080p", first), nil, never); len(got) != 1 || got[0].Err != nil || len(got[0].Eligible) != 0 || !got[0].Ranked {
		t.Errorf("of nothing: %+v", got)
	}
	special := lanternEpisode(0, 1)
	if got := s.RankFedForKeep(t.Context(), asked("1080p", special, nil), all, never); len(got) != 2 || !errors.Is(got[0].Err, core.ErrNotFound) || !errors.Is(got[1].Err, core.ErrNotFound) {
		t.Errorf("of what has no season: %+v", got)
	}
	if got := s.RankFedForKeep(t.Context(), append(asked("deleted", first), asked("1080p", first)...), all, never); len(got) != 2 || !errors.Is(got[0].Err, ErrUnknownProfile) || len(got[1].Eligible) != 3 {
		t.Errorf("a missing profile: %+v", got)
	}
	if got := s.RankFedForKeep(core.WithExplicitPlay(t.Context()), asked("1080p", first), all, never); len(got) != 0 {
		t.Errorf("for a Play: %+v", got)
	}
	// Somebody waits: what is ranked is returned, at least the first.
	questions := 0
	if got := s.RankFedForKeep(t.Context(), asked("1080p", first, second, first), all, func() bool { questions++; return questions == 2 }); len(got) != 2 {
		t.Errorf("%d answers when somebody waits", len(got))
	}

	// A strict pin leaves its torrent if a feed brought it, with all that the feed
	// says: the pin was stored as public, without IDs and without a date.
	stored := want[slices.Index(names(want), one.Name)]
	stored.Private, stored.TitleIDs, stored.PubDate = false, core.IDs{}, time.Time{}
	if _, err := s.PinWithFallback(t.Context(), first.Key, "", stored, "", false); err != nil {
		t.Fatal(err)
	}
	one.Private = true
	all[1] = one
	got = append(s.RankFedForKeep(t.Context(), asked("1080p", first), all, never), s.RankFedForKeep(t.Context(), asked("1080p", first), []core.Release{pack, two}, never)...)
	if len(got) != 2 || len(got[0].Eligible) != 1 || got[0].Eligible[0].TorrentInfoHash() != one.TorrentInfoHash() || !got[0].Strict {
		t.Fatalf("with a pin %+v", got)
	}
	if r := got[0].Eligible[0]; !r.Private || r.TitleIDs != one.TitleIDs || !r.PubDate.Equal(one.PubDate) {
		t.Errorf("the pin hides what the feed says: %+v", r)
	}
	if got[1].Err != nil || len(got[1].Eligible) != 0 || !got[1].Strict {
		t.Errorf("without the pinned one %+v", got[1])
	}
	if len(idx.asked) != 0 {
		t.Errorf("asked %+v", idx.asked)
	}
}

// A strict pin of an NZB leaves that one alone, as a pin of a torrent does. It is asked for as
// the feed lists it, and what the feed says of it counts: nothing of how it was pinned is
// written down.
func TestRankFedPinnedNZB(t *testing.T) {
	first := lanternEpisode(2, 1)
	posting := func(guid string, on string) core.Release {
		r := rel(guid, "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
		r.Protocol, r.IndexerID, r.NZBURL = core.ProtocolUsenet, on, "https://"+on+".example/get?id="+guid
		r.PubDate = time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
		return r
	}
	one, two, elsewhere := posting("one", "news"), posting("two", "news"), posting("one", "other")
	torrent := lanternRow("torrent", one.Name, 2000)
	pinned := one
	pinned.ID, pinned.NZBURL, pinned.PubDate = "as pinned", one.NZBURL+"&apikey=secret", time.Time{}
	one.UsenetDate = one.PubDate.Add(-time.Hour)
	inGUID := pinned
	inGUID.GUID += "?apikey=secret"
	nameless := pinned
	nameless.GUID = ""
	nowhere := nameless
	nowhere.NZBURL = ""
	unnamed := torrent
	unnamed.InfoHash, unnamed.GUID = "", ""
	for name, tc := range map[string]struct {
		pin  core.Release
		rows []core.Release
		want string // the GUID, or the hash of a torrent
	}{
		"among others":                  {pinned, []core.Release{two, elsewhere, one, torrent}, "one"},
		"with a key in its GUID":        {inGUID, []core.Release{two, elsewhere, one, torrent}, "one"},
		"by its address alone":          {nameless, []core.Release{two, one, unnamed}, ""}, // that has a GUID
		"without a name":                {nowhere, []core.Release{one, unnamed}, ""},
		"a torrent without a hash":      {unnamed, []core.Release{one, unnamed}, ""},
		"not listed":                    {pinned, []core.Release{two, torrent}, ""},
		"as another indexer's calls it": {pinned, []core.Release{elsewhere}, ""},
		"a torrent is pinned":           {torrent, []core.Release{one, two, torrent}, torrent.TorrentInfoHash()},
		"and not listed":                {torrent, []core.Release{one, two}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s, idx := seasonService(t)
			s.keepUsenet, s.keepMayFetch = func() bool { return true }, func(core.Release) bool { return true }
			s.nzbOffer = func(r core.Release) (string, string) {
				guid, _, _ := strings.Cut(r.GUID, "?")
				link, _, _ := strings.Cut(r.NZBURL, "&apikey")
				return r.IndexerID, cmp.Or(guid, link, r.ID)
			}
			if _, err := s.PinWithFallback(t.Context(), first.Key, "", tc.pin, "", false); err != nil {
				t.Fatal(err)
			}
			got := s.RankFedForKeep(t.Context(), asked("1080p", first), tc.rows, never)
			for _, r := range tc.rows {
				if bars := s.KeepBars(first.Key, r); bars == (tc.want == "one" && r.GUID == one.GUID && r.IndexerID == one.IndexerID || tc.want == r.TorrentInfoHash() && tc.want != "") {
					t.Errorf("barred %v: %+v", bars, r)
				}
			}
			if len(got) != 1 || got[0].Err != nil || !got[0].Strict || len(got[0].Eligible) != len(got[0].Steps) || (len(got[0].Eligible) == 1) != (tc.want != "") || len(idx.asked) != 0 {
				t.Fatalf("%+v", got)
			}
			if tc.want == "" {
				return
			}
			switch r := got[0].Eligible[0]; {
			case tc.want != "one":
				if r.TorrentInfoHash() != tc.want {
					t.Errorf("%+v", r)
				}
			case r.GUID != one.GUID || r.IndexerID != one.IndexerID || r.NZBURL != one.NZBURL || !r.PubDate.Equal(one.PubDate) || !r.UsenetDate.Equal(one.UsenetDate):
				t.Errorf("not as the feed lists it: %+v", r)
			}
		})
	}
}

// A strict pin that a person blocks chooses nothing: what the feeds have besides is taken.
func TestRankFedPastABlockedPin(t *testing.T) {
	first := lanternEpisode(2, 1)
	pinned, other := lanternRow("pinned", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-PIN", 2000), lanternRow("other", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	s := New(&fakeIndexer{}, nil, store.OpenTest(t), testCfg(), Options{})
	defer s.Close()
	if _, err := s.Pin(t.Context(), first.Key, "", pinned, ""); err != nil {
		t.Fatal(err)
	}
	for _, blocked := range []bool{false, true} {
		if blocked {
			if err := s.setTitleBlock(t.Context(), first, pinned.ID, pinned.Name, true, nil); err != nil {
				t.Fatal(err)
			}
		}
		got := s.RankFedForKeep(t.Context(), asked("1080p", first), []core.Release{other}, never)
		if len(got) != 1 || got[0].Err != nil || got[0].Strict == blocked || (len(got[0].Eligible) == 1) != blocked {
			t.Errorf("the pin is blocked %v: %+v", blocked, got)
		}
	}
}

// What cannot be ranked without a request is not known. It is not nothing.
func TestRankFedForKeepNotKnown(t *testing.T) {
	row := lanternRow("one", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	s, _ := seasonService(t, row)
	s.seriesNamesake = func(context.Context, core.RatingKey, string, int) (bool, error) {
		return false, errors.New("no catalogue")
	}
	got := s.RankFedForKeep(t.Context(), asked("1080p", lanternEpisode(2, 1)), []core.Release{row}, never)
	if len(got) != 1 || !errors.Is(got[0].Err, core.ErrSourceUnavailable) {
		t.Errorf("without the catalogue: %+v", got)
	}
}

// loadingAnimeMap fails the test when it is asked to load anything.
type loadingAnimeMap struct {
	*coldAnimeMap
	t       *testing.T
	entries []animemap.Entry
	loaded  uint64
	// fromDisk: it is out of date, or was only read from the disk.
	fromDisk bool
}

func (m *loadingAnimeMap) Lookup(context.Context, core.SearchRequest, string) (int64, int, bool, error) {
	m.t.Error("the anime mapping was asked for")
	return 0, 0, false, core.ErrSourceUnavailable
}

func (m *loadingAnimeMap) EntriesMemory(core.SearchRequest) ([]animemap.Entry, uint64) {
	if m.fromDisk {
		return nil, 0
	}
	return m.entries, m.loaded
}

func (m *loadingAnimeMap) EntriesCached(req core.SearchRequest) ([]animemap.Entry, uint64) {
	if req.EpisodeOrder.Normalized() != (core.EpisodeOrder{}).Normalized() {
		m.t.Errorf("asked in the order %+v", req.EpisodeOrder)
	}
	return m.entries, m.loaded
}

// Of an anime whose names are not loaded nothing is offered, and nothing starts
// to load them.
func TestRankFedForKeepAnime(t *testing.T) {
	title := testAnimeEpisode()
	r := lanternRow("a", title.ShowTitle+" - 01 [1080p]", 1000)
	s, idx := seasonService(t, r)
	m := &loadingAnimeMap{coldAnimeMap: &coldAnimeMap{}, t: t}
	s.animeIDs = m
	if got := s.RankFedForKeep(t.Context(), asked("1080p", title), []core.Release{r}, never); len(got) != 1 || !errors.Is(got[0].Err, core.ErrSourceUnavailable) || len(idx.asked) != 0 {
		t.Errorf("without its names: %+v, asked %v", got, idx.asked)
	}
	show := &core.Title{Key: core.ShowKey(5), Type: core.TypeShow, IDs: core.IDs{TMDB: 5}}
	if got, known := s.KeepAnimeNames(show); len(got) != 0 || known {
		t.Errorf("names %+v, known %v", got, known)
	}
	m.loaded, m.entries = 1, []animemap.Entry{
		{Names: []string{"Hoshi", "Hoshi no Machi"}, Kind: "TV", Season: 1, EpisodeCount: 12},
		{Names: []string{"Hoshi Kai", "Hoshi no Machi"}, Kind: "TV", Season: 2, EpisodeCount: 10},
		{Names: []string{"Hoshi Kai Part 2"}, Kind: "TV", Season: 2, Offset: 10, EpisodeCount: 11},
		{Names: []string{"Hoshi the Film"}, Kind: "MOVIE", Season: 0},
	}
	m.fromDisk = true
	show.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: "dvd"}
	if got, known := s.AnimeNamesHeld(show); len(got) != 6 || !known {
		t.Errorf("names %+v, known %v, of a show in another order and a map from the disk", got, known)
	}
	m.loaded, show.EpisodeOrder = 0, core.EpisodeOrder{}
	if _, known := s.AnimeNamesHeld(show); known {
		t.Error("names are known without a map")
	}
	m.loaded, m.fromDisk = 1, false
	want := []string{"Hoshi", "Hoshi no Machi", "Hoshi Kai", "Hoshi no Machi", "Hoshi Kai Part 2"}
	if got, known := s.KeepAnimeNames(show); !slices.Equal(got, want) || !known {
		t.Errorf("names %+v, want %+v", got, want)
	}
}

// The same releases have the same review, whether an indexer's answer or the feeds
// brought them, whoever they are of.
func TestFedRowsAreJudgedAsSearched(t *testing.T) {
	show := func(season, episode int) *core.Title {
		t := lanternEpisode(season, episode)
		t.ShowKey, t.ShowIDs, t.ShowYear = core.ShowKey(77), core.IDs{TMDB: 77, TVDB: 9077, IMDB: "tt0000077"}, 2020
		t.ShowAlternativeTitles = []string{"Lampions de Papier"}
		return t
	}
	anime := show(1, 13)
	anime.Language, anime.Genres, anime.Keywords, anime.AbsoluteEpisode = "ja", []string{"Animation"}, []string{"anime"}, 13
	of := func(name string, change ...func(*core.Release)) core.Release {
		r := lanternRow(name, name, 2000)
		for _, c := range change {
			c(&r)
		}
		return r
	}
	ids := func(ids core.IDs, echoed bool) func(*core.Release) {
		return func(r *core.Release) { r.TitleIDs, r.TitleIDsEchoed = ids, echoed }
	}
	file := func(r *core.Release) { r.FileName = "Paper.Lanterns.S02E01.mkv" }
	fallback := of("Paper.Lanterns.S02E01.1080p.WEB-DL.H264-SECOND")
	shared := func(o *Options) {
		o.SeriesNamesake = func(context.Context, core.RatingKey, string, int) (bool, error) { return true, nil }
		o.EpisodeIdentity = func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error) {
			return core.EpisodeIdentity{OtherShows: map[string][]core.EpisodeNamesake{"Paper Lanterns": {{Year: 2008}}}}, nil
		}
		o.SeriesYearConflict = func(_ context.Context, _ core.RatingKey, _ string, year int) (bool, error) { return year == 2008, nil }
	}
	const hd = ".1080p.WEB-DL.H264-GRP"
	for _, c := range []struct {
		name  string
		title *core.Title
		with  func(*Options)
		rows  []core.Release
		take  []string // what is taken; the rest is not
	}{
		{name: "plain numbers", rows: []core.Release{of("Paper.Lanterns.S02E01" + hd), of("Paper.Lanterns.S02"+hd, file), of("Paper.Lanterns.S02E01-E03" + hd), of("Paper.Lanterns.S01-S03" + hd),
			of("Paper.Lanterns.S02E02" + hd), of("Paper.Lanterns.S03" + hd), of("Paper.Lanterns.Origins.S02E01" + hd), of("Paper.Lanterns.2020.1080p.BluRay-GRP"), of("Harbor.Lights.S02E01" + hd)},
			take: []string{"Paper.Lanterns.S02E01" + hd, "Paper.Lanterns.S02" + hd, "Paper.Lanterns.S02E01-E03" + hd, "Paper.Lanterns.S01-S03" + hd}},
		{name: "another name", rows: []core.Release{of("Lampions.de.Papier.S02E01" + hd)}, take: []string{"Lampions.de.Papier.S02E01" + hd}},
		{name: "a fallback of a row", rows: []core.Release{of("Paper.Lanterns.S02E01"+hd, func(r *core.Release) { r.Fallbacks = []core.Release{fallback} })}, take: []string{"Paper.Lanterns.S02E01" + hd, fallback.Name}},
		{name: "IDs", rows: []core.Release{of("Paper.Lanterns.S02E01"+hd, ids(core.IDs{TVDB: 9077}, false)), of("Paper.Lanterns.S02E01.1080p.WEB-DL.H264-B", ids(core.IDs{TVDB: 1}, false)), of("Paper.Lanterns.S02E01.1080p.WEB-DL.H264-C", ids(core.IDs{TVDB: 9077}, true))},
			take: []string{"Paper.Lanterns.S02E01" + hd, "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-C"}},
		{name: "a namesake", with: shared, rows: []core.Release{of("Paper.Lanterns.S02E01" + hd), of("Paper.Lanterns.2020.S02E01" + hd), of("Paper.Lanterns.2008.S02E01" + hd), of("Paper.Lanterns.S02E01.1080p.WEB-DL.H264-B", ids(core.IDs{TVDB: 9077}, false))},
			take: []string{"Paper.Lanterns.2020.S02E01" + hd, "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-B"}},
		{name: "a stored alias", with: func(o *Options) {
			o.EpisodeNumbering = func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
				return core.ReleaseNumbering{Explicit: true, Aliases: []core.EpisodeNumber{{Season: 5, Episode: 4}}}, nil
			}
		}, rows: []core.Release{of("Paper.Lanterns.S05E04" + hd), of("Paper.Lanterns.S05E03" + hd)}, take: []string{"Paper.Lanterns.S05E04" + hd}},
		{name: "an anime with a season of its own at TVDB", title: anime, with: func(o *Options) {
			o.AnimeCour = fakeAnimeCour{byEp: map[int]core.CourMapping{13: {Cour: 2, Episode: 1, TVDBSeason: 2, TVDBEpisode: 1}}}
		}, rows: []core.Release{of("Paper.Lanterns.S02E01" + hd), of("Paper.Lanterns.S02E02" + hd), of("[Group] Paper Lanterns - 13 [1080p]"), of("[Group] Paper Lanterns - 14 [1080p]"), of("Paper.Lanterns.S01E13" + hd)},
			take: []string{"Paper.Lanterns.S02E01" + hd, "[Group] Paper Lanterns - 13 [1080p]", "Paper.Lanterns.S01E13" + hd}},
	} {
		t.Run(strings.ReplaceAll(c.name, " ", "_"), func(t *testing.T) {
			title := c.title
			if title == nil {
				title = show(2, 1)
			}
			opts := Options{SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }}
			if c.with != nil {
				c.with(&opts)
			}
			with := func() (*Service, *seasonIndex) {
				idx := &seasonIndex{keepIndex: &keepIndex{t: t, fakeIndexer: &fakeIndexer{}}}
				idx.answer = func(context.Context, core.SearchRequest) ([]core.Release, error) { return slices.Clone(c.rows), nil }
				s := New(idx, nil, store.OpenTest(t), testCfg(), opts)
				t.Cleanup(func() { _ = s.Close() })
				return s, idx
			}
			searched, _ := with()
			want, err := reviewSeason(t.Context(), searched, asked("1080p", title))
			if err != nil || len(want) != 1 || want[0].Err != nil {
				t.Fatalf("%+v, %v", want, err)
			}
			want[0].Answers = nil // only a search says that
			s, idx := with()
			got := s.RankFedForKeep(t.Context(), asked("1080p", title), c.rows, never)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("of the feeds:\n%+v\nof a search:\n%+v", got, want)
			}
			taken := names(got[0].Eligible)
			slices.Sort(taken)
			slices.Sort(c.take)
			if !slices.Equal(taken, c.take) || len(idx.asked) != 0 {
				t.Errorf("takes %q, want %q; asked %d", taken, c.take, len(idx.asked))
			}
		})
	}
}

// A row with a year of the series that is not the show's is left out alone while
// nobody has asked whether another show began in it. A search asks, and its
// answer counts from then on.
func TestFedRowOfAnUnknownYear(t *testing.T) {
	title := lanternEpisode(2, 1)
	title.ShowKey, title.ShowYear = core.ShowKey(77), 2020
	odd, plain := lanternRow("odd", "Paper.Lanterns.2021.S02E01.1080p.WEB-DL.H264-GRP", 2000), lanternRow("plain", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	s, _ := seasonService(t, odd, plain)
	questions := 0
	s.seriesYearConflict = func(context.Context, core.RatingKey, string, int) (bool, error) { questions++; return false, nil }
	fed := func() core.KeepSeasonReview {
		return s.RankFedForKeep(t.Context(), asked("1080p", title), []core.Release{odd, plain}, never)[0]
	}
	if got := fed(); got.Err != nil || !slices.Equal(names(got.Eligible), []string{plain.Name}) || questions != 0 {
		t.Errorf("before a search: %v, %v, %d questions", names(got.Eligible), got.Err, questions)
	}
	if _, err := reviewSeason(t.Context(), s, asked("1080p", title)); err != nil || questions != 1 {
		t.Fatalf("%d questions, %v", questions, err)
	}
	if got := fed(); got.Err != nil || len(got.Eligible) != 2 || questions != 1 {
		t.Errorf("after it: %v, %v, %d questions", names(got.Eligible), got.Err, questions)
	}
}

// Whoever misses the names of an anime can have them loaded, for the show or for an
// episode. The ranking does not do it by itself.
func TestLoadAnimeNames(t *testing.T) {
	episode := testAnimeEpisode()
	show := &core.Title{Key: episode.ShowKey, Type: core.TypeShow, IDs: episode.ShowIDs, Language: "ja", Genres: episode.Genres, Keywords: episode.Keywords}
	for name, title := range map[string]*core.Title{"the show": show, "an episode": episode} {
		var hits atomic.Int64
		s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{AnimeIDs: testAnimeMap(t, &hits), SeaDexClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"items":[]}`))}, nil
		})}})
		s.RankFedForKeep(t.Context(), asked("1080p", episode), []core.Release{lanternRow("a", "Cowboy Bebop - 01 [1080p]", 900)}, never)
		if _, known := s.KeepAnimeNames(show); known || hits.Load() != 0 {
			t.Errorf("%s: known %t after %d requests", name, known, hits.Load())
		}
		s.LoadAnimeNames(title)
		s.LoadAnimeNames(title)
		for range 500 {
			if _, known := s.KeepAnimeNames(show); known {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, known := s.KeepAnimeNames(show); !known {
			t.Errorf("%s: its names are not loaded", name)
		}
		_ = s.Close()
	}
}

// newFilm is a film that came to cinemas 60 days ago, with this home date. It has no
// year: that of its releases is long past.
func newFilm(home time.Time) core.Title {
	t := *matrixTitle()
	t.Year, t.Released, t.HomeVideoReleased = 0, time.Now().AddDate(0, 0, -60), home
	t.HomeReleaseChecked, t.TheatricalReleaseKnown = true, true
	return t
}

// Before the home release a feed's row is taken from the time asked for on, if it
// says when it was posted, and only for the title that asks for it. A search and
// Play go by the date. When it is offered to the job later it is judged alike.
func TestRankFedBeforeHomeRelease(t *testing.T) {
	now := time.Now()
	title := newFilm(now.Add(10 * 24 * time.Hour))
	since := title.HomeVideoReleased.AddDate(0, 0, -14)
	row := func(id, name string, posted time.Time) core.Release {
		r := lanternRow(id, name, 6000)
		r.PubDate = posted
		return r
	}
	rows := []core.Release{
		row("old", "The.Signal.1999.1080p.WEB-DL.H264-OLD", since.Add(-time.Hour)),
		row("undated", "The.Signal.1999.1080p.WEB-DL.H264-NONE", time.Time{}),
		row("early", "The.Signal.1999.1080p.WEB-DL.H264-GRP", now),
	}
	s, idx := seasonService(t, rows...)
	got := s.RankFedForKeep(t.Context(), []core.KeepSeasonEpisode{{Title: &title, Profile: "1080p", HomeSince: since}, {Title: &title, Profile: "1080p"}}, rows, never)
	if len(got) != 2 || got[0].Err != nil || got[1].Err != nil || !slices.Equal(names(got[0].Eligible), []string{rows[2].Name}) || len(got[1].Eligible) != 0 {
		t.Fatalf("%+v", got)
	}
	offered := func(ctx context.Context) int {
		rows, err := s.OfferedForKeep(ctx, &title, core.KeepAsker{Profile: "1080p"}, got[0].Eligible[0])
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if offered(core.WithHomeSince(t.Context(), since)) != 1 || offered(t.Context()) != 0 || offered(core.WithHomeSince(t.Context(), now.Add(time.Hour))) != 0 {
		t.Error("the job judges it otherwise")
	}
	if len(idx.asked) != 0 {
		t.Errorf("asked %v", idx.asked)
	}
}

// What a feed says of a torrent beside its name counts for the job that is offered it
// as it did when the feed was read, also where the library has the torrent or a strict
// pin chooses it: neither says any of it.
func TestOfferIsJudgedByWhatTheFeedSaid(t *testing.T) {
	film := *matrixTitle()
	film.Language = "en"
	since := time.Now().Add(-24 * time.Hour)
	early := newFilm(time.Now().Add(10 * 24 * time.Hour))
	early.Language = film.Language
	episode := lanternEpisode(2, 1)
	episode.Language = "en"
	const quality = ".1080p.WEB-DL.H264-GRP"
	kinds := map[string]struct {
		title        *core.Title
		named, other string // the title's own name and one that is not its
		ids          core.IDs
	}{
		"film":    {&film, "The.Signal.1999", "Le.Signe.1999", core.IDs{TMDB: 603}},
		"episode": {episode, "Paper.Lanterns.S02E01", "Lampions.S02E01", core.IDs{TVDB: 9077}},
		"season":  {episode, "Paper.Lanterns.S02", "Lampions.S02", core.IDs{TVDB: 9077}},
	}
	stated := func(r *core.Release, languages ...string) {
		r.Info = releaseparse.Parse(r.Name)
		r.Info.Languages = releaseparse.MergeStatedAudio(r.Info, languages)
	}
	s, idx := seasonService(t)
	library, _ := seasonService(t)
	pinned, _ := seasonService(t)
	services := map[string]*Service{"": s, "library": library, "pin": pinned}
	for _, c := range []struct {
		name, tag string
		other     bool // the name alone does not say whose it is; of a film it has to
		says      func(r *core.Release, ids core.IDs)
		take      bool
	}{
		{"nothing", "", false, func(*core.Release, core.IDs) {}, true},
		{"when it was posted", "", false, func(r *core.Release, _ core.IDs) { r.PubDate = time.Now().Truncate(time.Millisecond) }, true},
		{"whose it is", "", true, func(r *core.Release, ids core.IDs) { r.TitleIDs = ids }, true},
		{"that it is another's", "", false, func(r *core.Release, _ core.IDs) { r.TitleIDs = core.IDs{TMDB: 5, TVDB: 5} }, false},
		{"a language more", ".FRENCH", false, func(r *core.Release, _ core.IDs) { stated(r, "en") }, true},
		{"another language", "", false, func(r *core.Release, _ core.IDs) { stated(r, "de") }, false},
		{"its source's language", ".DUAL", false, func(r *core.Release, _ core.IDs) { r.SourceLanguage = "pt-BR" }, true},
		{"that it is private", "", false, func(r *core.Release, _ core.IDs) { r.Private = true }, true},
	} {
		for kind, k := range kinds {
			for _, also := range []string{"", "library", "pin"} {
				name, take := k.named, c.take
				if c.other {
					name, take = k.other, take && kind != "film"
				}
				row := lanternRow("one", name+c.tag+quality, 6000)
				row.PubDate = time.Time{}
				bare := parsedRow(row)
				c.says(&row, k.ids)
				title, home := k.title, time.Time{}
				if !row.PubDate.IsZero() && kind == "film" {
					title, home = &early, since // a cinema's, but for when it was posted
				}
				s := services[also]
				switch also {
				case "library":
					s.vault = &replayVault{entries: []vault.Entry{{Key: vault.TorrentKey(row.InfoHash), Kind: vault.KindTorrent, Name: row.Name, Size: row.Size, Health: vault.HealthOK}}}
				case "pin":
					if _, err := s.PinWithFallback(t.Context(), title.Key, "", bare, "", false); err != nil {
						t.Fatal(err)
					}
				}
				read := s.RankFedForKeep(t.Context(), []core.KeepSeasonEpisode{{Title: title, Profile: "1080p", HomeSince: home}}, []core.Release{row}, never)[0]
				offer := row
				offer.TitleIDs, offer.Target = core.IDs{}, &core.ReleaseTarget{ReportedIDs: row.TitleIDs} // as the job carries them
				given, err := s.OfferedForKeep(core.WithHomeSince(t.Context(), home), title, core.KeepAsker{Profile: "1080p"}, offer)
				if read.Err != nil || err != nil || len(read.Eligible) > 0 != take || len(given) > 0 != take || len(idx.asked) != 0 {
					t.Errorf("%s, %s, %q: the feed's %v %v, the job's %v %v", c.name, kind, also, names(read.Eligible), read.Err, names(given), err)
				}
				for _, r := range append(read.Eligible, given...) {
					if r.TorrentInfoHash() != row.InfoHash || !r.PubDate.Equal(row.PubDate) || r.TitleIDs != row.TitleIDs || r.Private != row.Private || r.SourceLanguage != row.SourceLanguage ||
						!slices.Equal(r.Info.Languages, parsedRow(row).Info.Languages) {
						t.Errorf("%s, %s, %q: %+v", c.name, kind, also, r)
					}
				}
			}
		}
	}
}

// Whether a release is the one that a strict pin chooses is one question, whoever asks it: a
// search, the feeds, a look at an old answer and the last look before it is had (KeepBars). The
// name is the one that the indexers' manager gives.
func TestThePinnedReleaseIsOne(t *testing.T) {
	title := matrixTitle()
	cfg := config.Indexer{ID: "news", Name: "News", URL: "https://news.example", APIKey: "secret", Enabled: true}
	m := newznab.NewManager(store.OpenTest(t), []config.Indexer{cfg}, newznab.Options{})
	t.Cleanup(m.Close)
	nzb := func(change func(r *core.Release)) core.Release {
		r := rel("id", signal+"1080p.WEB-DL.H264-GRP", 2000)
		r.Protocol, r.IndexerID, r.Indexer, r.GUID, r.NZBURL = core.ProtocolUsenet, "news", "News", "https://news.example/details/a", "https://news.example/api?t=get&id=a"
		r.TitleIDs, r.Info = title.IDs, releaseparse.Parse(r.Name) // as a pin has it stored
		change(&r)
		return r
	}
	listed := nzb(func(*core.Release) {})
	torrent := lanternRow("torrent", listed.Name, 2000)
	torrent.TitleIDs, torrent.Info = title.IDs, listed.Info
	for name, tc := range map[string]struct {
		pin, row core.Release
		same     bool
	}{
		"as it was pinned":                                {listed, listed, true},
		"with a key in both":                              {nzb(func(r *core.Release) { r.GUID += "?apikey=secret"; r.NZBURL += "&apikey=secret" }), listed, true},
		"by its address alone":                            {nzb(func(r *core.Release) { r.GUID = "" }), nzb(func(r *core.Release) { r.GUID = "" }), true},
		"by its address, under another ID and with a key": {nzb(func(r *core.Release) { r.GUID = "" }), nzb(func(r *core.Release) { r.GUID, r.ID = "", "again"; r.NZBURL += "&apikey=secret" }), true},
		"by the same number at another address":           {nzb(func(r *core.Release) { r.GUID = "" }), nzb(func(r *core.Release) { r.GUID, r.NZBURL = "", "https://news.example/b/api?t=get&id=a" }), false},
		"pinned without the GUID":                         {nzb(func(r *core.Release) { r.GUID, r.ID = "", "pinned" }), listed, false},
		"listed again without the GUID":                   {listed, nzb(func(r *core.Release) { r.GUID, r.ID = "", "again" }), false},
		"listed again under another ID":                   {listed, nzb(func(r *core.Release) { r.ID = "again" }), true},
		"listed again at another address":                 {listed, nzb(func(r *core.Release) { r.ID, r.NZBURL = "again", "https://news.example/api?t=get&id=b" }), true},
		"another one": {listed, nzb(func(r *core.Release) {
			r.ID, r.GUID, r.NZBURL = "b", "https://news.example/details/b", "https://news.example/api?t=get&id=b"
		}), false},
		"another one at the same address":        {listed, nzb(func(r *core.Release) { r.ID, r.GUID = "b", "https://news.example/details/b" }), false},
		"another one, both by the address alone": {nzb(func(r *core.Release) { r.GUID = "" }), nzb(func(r *core.Release) { r.ID, r.GUID, r.NZBURL = "b", "", "https://news.example/api?t=get&id=b" }), false},
		"another indexer's":                      {listed, nzb(func(r *core.Release) { r.IndexerID, r.Indexer = "other", "Other" }), false},
		"a torrent":                              {torrent, torrent, true},
		"the same torrent elsewhere":             {torrent, func() core.Release { r := torrent; r.ID, r.GUID, r.IndexerID = "b", "b", "other"; return r }(), true},
		"a torrent for an NZB":                   {torrent, listed, false},
		"an NZB for a torrent":                   {listed, torrent, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := seasonService(t)
			s.keepUsenet, s.keepMayFetch, s.nzbOffer = func() bool { return true }, func(core.Release) bool { return true }, m.OfferOf
			if _, err := s.PinWithFallback(t.Context(), title.Key, "", tc.pin, "", false); err != nil {
				t.Fatal(err)
			}
			as := core.KeepAsker{Profile: "1080p"}
			fed := s.RankFedForKeep(t.Context(), asked("1080p", title), []core.Release{tc.row}, never)
			old, err := s.OfferedForKeep(t.Context(), title, as, tc.row)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(fed[0].Eligible) == 1; got != tc.same || (len(old) == 1) != tc.same || s.KeepBars(title.Key, tc.row) == tc.same {
				t.Fatalf("same %t: by the feeds %t, by an old answer %d, barred %t", tc.same, got, len(old), s.KeepBars(title.Key, tc.row))
			}
			// What the search for a pinned title brings is had too.
			found, err := s.SearchForKeep(t.Context(), title, as)
			if err != nil || len(found) != 1 || s.KeepBars(title.Key, found[0]) || !s.KeepMayCome(title.Key, as, found[0]) {
				t.Errorf("it bars what it found: %v %+v", err, found)
			}
		})
	}
}

// What a listing says of a release is said of that one alone: a post at the same address with
// another GUID, or with one where the other has none, gives it neither its privacy nor its date.
func TestOffersAreOfTheRelease(t *testing.T) {
	s := &Service{}
	nzb := func(id, guid string, private bool) core.Release {
		return core.Release{Protocol: core.ProtocolUsenet, IndexerID: "news", ID: id, GUID: guid, NZBURL: "https://news.example/get", Private: private, PubDate: time.Unix(int64(len(id)), 0)}
	}
	a, b, bare := nzb("a", "guid-a", false), nzb("bb", "guid-b", true), nzb("ccc", "", true)
	for _, tc := range []struct {
		name   string
		listed []core.Release
		of     core.Release
		want   string // its ID
	}{
		{"by its GUID", []core.Release{a, b}, nzb("x", "guid-b", false), "bb"},
		{"another GUID at the address", []core.Release{a, b}, nzb("x", "guid-c", false), ""},
		{"another one that is private is not it", []core.Release{b, a}, nzb("x", "guid-a", false), "a"},
		{"one without a GUID is another", []core.Release{a, bare}, nzb("x", "guid-c", false), ""},
		{"and says nothing of it", []core.Release{bare, a}, nzb("x", "guid-a", false), "a"},
		{"without a GUID, by its address", []core.Release{a, b, bare}, nzb("x", "", false), "ccc"},
		{"it has no GUID itself", []core.Release{a, b}, nzb("x", "", false), ""},
		{"listed twice, the second as private", []core.Release{a, nzb("dddd", "guid-a", true)}, nzb("x", "guid-a", false), "dddd"},
		{"listed twice, the first as private", []core.Release{nzb("dddd", "guid-a", true), a}, nzb("x", "guid-a", false), "dddd"},
		{"nobody lists it", nil, a, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := offers{}
			for _, r := range tc.listed {
				o.add(s, r)
			}
			is, ok := o[s.offerName(tc.of)]
			if ok != (tc.want != "") || is.ID != tc.want {
				t.Fatalf("it is %q, want %q", is.ID, tc.want)
			}
			said := s.withSaid(tc.of, o)
			if said.Private != (ok && is.Private) || !said.PubDate.Equal(map[bool]time.Time{true: is.PubDate, false: tc.of.PubDate}[ok]) {
				t.Errorf("private %t, dated %s, by %+v", said.Private, said.PubDate, is)
			}
		})
	}
}

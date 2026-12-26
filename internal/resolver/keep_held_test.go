package resolver

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// noFetchIndex fails the test on every call.
type noFetchIndex struct{ fail func(string) }

func (x noFetchIndex) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	x.fail("indexer search")
	return nil, core.ErrSourceUnavailable
}
func (noFetchIndex) Name() string { return "no fetch" }
func (x noFetchIndex) FetchNZB(context.Context, core.Release) ([]byte, error) {
	x.fail("NZB fetch")
	return nil, core.ErrSourceUnavailable
}

type noFetchTransport struct{ fail func(string) }

func (x noFetchTransport) RoundTrip(*http.Request) (*http.Response, error) {
	x.fail("anime map request")
	return nil, core.ErrSourceUnavailable
}

// heldService is a resolver whose every source and metadata request fails
// the test. namesake answers from the stored catalogue.
func heldService(t *testing.T, lib vault.Store, namesake error) *Service {
	t.Helper()
	fail := func(what string) { t.Helper(); t.Errorf("held copies asked for %s", what) }
	cached := func(what string, cachedOnly bool) {
		if !cachedOnly {
			fail(what)
		}
	}
	db := store.OpenTest(t)
	s := New(noFetchIndex{fail}, nil, db, testCfg(), Options{Vault: lib,
		EpisodeNumbering: func(_ context.Context, _ core.SearchRequest, cachedOnly bool) (core.ReleaseNumbering, error) {
			cached("episode numbering", cachedOnly)
			return core.ReleaseNumbering{}, nil
		},
		SeasonSplits: func(context.Context, int64) ([]core.SeasonSplit, error) { fail("season splits"); return nil, nil },
		ReleaseTitleIDs: func(context.Context, core.MediaType, string) (core.IDs, error) {
			fail("release title IDs")
			return core.IDs{}, nil
		},
		VerifyTitleIDs: func(context.Context, core.MediaType, core.IDs, core.IDs) (TitleIDVerdict, error) {
			fail("title ID check")
			return TitleIDConflict, errors.New("no answer")
		},
		SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) {
			return false, namesake
		},
		SeriesYearConflict: func(context.Context, core.RatingKey, string, int) (bool, error) {
			fail("series year")
			return false, nil
		},
		AnimeCour: animemap.New(animemap.Options{URL: "https://map.invalid/primary", Client: &http.Client{Transport: noFetchTransport{fail}}}),
	})
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func heldEpisode(n int) *core.Title {
	t := episodeTitle()
	t.Episode, t.Key, t.ShowKey, t.ShowYear = n, core.EpisodeKey(1396, 1, n), core.ShowKey(1396), 2011
	return t
}

func heldPack(id, name, hash string) core.Release {
	r := torrent(rel(id, name, 10000))
	r.InfoHash, r.IndexerID = strings.Repeat(hash, 20), "idx"
	return r
}

// block is the owner's block of a release for one title, read back from its
// table as after a start.
func block(t *testing.T, s *Service, title *core.Title, id, name string) {
	t.Helper()
	if err := s.setTitleBlock(t.Context(), title, id, name, true, nil); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.titleBlocks = nil
	s.mu.Unlock()
	s.loadTitleBlocks(t.Context())
}

func TestRankHeldForKeep(t *testing.T) {
	pack := heldPack("pack", "Boundary.Bay.S01.720p.BluRay.x264-GRP", "aa")
	better := heldPack("better", "Boundary.Bay.S01.1080p.BluRay.x264-GRP", "bb")
	uhd := heldPack("uhd", "Boundary.Bay.S01.2160p.WEB-DL.H265-GRP", "cc")
	otherSeason := heldPack("s2", "Boundary.Bay.S02.720p.BluRay.x264-GRP", "dd")
	otherShow := heldPack("show", "Harbor.Lights.S01.720p.BluRay.x264-GRP", "ee")
	otherYear := heldPack("year", "Boundary.Bay.1995.S01.720p.BluRay.x264-GRP", "ff")
	for _, tc := range []struct {
		name    string
		held    []core.Release
		profile string
		setup   func(t *testing.T, s *Service, title *core.Title)
		want    []string // hashes, best first
	}{
		{name: "pack", held: []core.Release{pack}, want: []string{"aa"}},
		{name: "best held copy first", held: []core.Release{pack, better}, want: []string{"bb", "aa"}},
		{name: "above the profile", held: []core.Release{uhd}},
		{name: "another profile", held: []core.Release{uhd, pack}, profile: "4K", want: []string{"cc"}},
		{name: "another season or show", held: []core.Release{otherSeason, otherShow}},
		{name: "another series year is not looked up", held: []core.Release{otherYear}},
		{name: "strict pin on another torrent", held: []core.Release{pack}, setup: func(t *testing.T, s *Service, title *core.Title) {
			if _, err := s.PinWithFallback(t.Context(), title.Key, title.Title, better, "", false); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "strict pin on the pack", held: []core.Release{pack, better}, setup: func(t *testing.T, s *Service, title *core.Title) {
			pinned := s.normalizeSearchResults(searchRequestFor(title), []core.Release{pack})[0]
			if _, err := s.PinWithFallback(t.Context(), title.Key, title.Title, pinned, "", false); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"aa"}},
		{name: "rejected for the title", held: []core.Release{pack}, setup: func(t *testing.T, s *Service, title *core.Title) {
			if err := s.RejectRelease(t.Context(), title.Key, pack); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "blocked by ID", held: []core.Release{pack, better}, setup: func(t *testing.T, s *Service, title *core.Title) {
			block(t, s, title, pack.ID, "an old name")
		}, want: []string{"bb"}},
		{name: "blocked by name", held: []core.Release{pack, better}, setup: func(t *testing.T, s *Service, title *core.Title) {
			block(t, s, title, "the source's own", pack.Name) // of which nobody knows more
		}, want: []string{"bb", "aa"}},
		{name: "an unread post of the name blocked for all", held: []core.Release{pack, better}, setup: func(t *testing.T, s *Service, title *core.Title) {
			if _, err := s.Block(t.Context(), BlockRequest{ReleaseID: "a post", Name: pack.Name, TitleKey: title.Key}, "no"); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"bb", "aa"}},
		{name: "blocked by name before the update", held: []core.Release{pack, better}, setup: func(t *testing.T, s *Service, title *core.Title) {
			block(t, s, title, "the source's own", pack.Name)
			if _, err := s.db.ExecContext(t.Context(), `UPDATE resolver_title_blocks SET blocked_at=0`); err != nil {
				t.Fatal(err)
			}
			s.loadTitleBlocks(t.Context())
		}, want: []string{"bb"}},
		{name: "blocked for another episode", held: []core.Release{pack}, setup: func(t *testing.T, s *Service, title *core.Title) {
			block(t, s, heldEpisode(9), pack.ID, pack.Name)
		}, want: []string{"aa"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := heldEpisode(4)
			s := heldService(t, nil, nil)
			if tc.setup != nil {
				tc.setup(t, s, title)
			}
			profile := tc.profile
			if profile == "" {
				profile = "1080p"
			}
			rows, err := s.RankHeldForKeep(t.Context(), title, core.KeepAsker{Profile: profile}, tc.held)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range rows {
				got = append(got, r.InfoHash[:2])
				parent := r.Target != nil && slices.ContainsFunc(tc.held, func(h core.Release) bool { return h.ID == r.Target.PackID })
				if !parent || r.Target.Season != 1 || r.Target.Episode != 4 || r.ID != core.TargetReleaseID(r.Target.PackID, core.ReleaseTarget{Season: 1, Episode: 4}) {
					t.Errorf("%s: target %+v", r.ID, r.Target)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ranked %v, want %v", got, tc.want)
			}
		})
	}
}

// Two episodes judge the same row and each gets its own target.
// What somebody else says is an episode's or a film's is taken at any quality and under any
// name, with the title's own target. Only a strict pin of the title keeps it out here: what a
// person blocks Keep asks itself (match.Finder.known).
func TestKnownForKeep(t *testing.T) {
	low := heldPack("low", "Something.Else.S01.480p.DVDRip-GRP", "ab")
	other := heldPack("other", "Boundary.Bay.S01.1080p.BluRay.x264-GRP", "cd")
	pin := func(t *testing.T, s *Service, title *core.Title, r core.Release, preferred bool) {
		if _, err := s.PinWithFallback(t.Context(), title.Key, title.Title, r, "", preferred); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *Service, title *core.Title)
		out   bool
	}{
		{name: "below every profile"},
		{name: "blocked by name", setup: func(t *testing.T, s *Service, title *core.Title) { block(t, s, title, "another", low.Name) }},
		{name: "blocked for another episode", setup: func(t *testing.T, s *Service, _ *core.Title) { block(t, s, heldEpisode(9), low.ID, low.Name) }},
		{name: "a strict pin on another torrent", out: true, setup: func(t *testing.T, s *Service, title *core.Title) { pin(t, s, title, other, false) }},
		{name: "a pin that prefers another torrent", setup: func(t *testing.T, s *Service, title *core.Title) { pin(t, s, title, other, true) }},
		{name: "a strict pin on it", setup: func(t *testing.T, s *Service, title *core.Title) {
			pin(t, s, title, s.normalizeSearchResults(searchRequestFor(title), []core.Release{low})[0], false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title, s := heldEpisode(4), heldService(t, nil, nil)
			if tc.setup != nil {
				tc.setup(t, s, title)
			}
			r, ok, err := s.KnownForKeep(t.Context(), title, low)
			if err != nil || ok == tc.out || ok && (r.InfoHash != low.InfoHash || r.Target == nil || r.Target.Season != 1 || r.Target.Episode != 4) {
				t.Errorf("%t, %+v", ok, r)
			}
		})
	}
	// One that is named as another season has no target: its file's own name decides.
	odd := heldPack("odd", "Boundary.Bay.S09.480p.DVDRip-GRP", "ef")
	if r, ok, _ := heldService(t, nil, nil).KnownForKeep(t.Context(), heldEpisode(4), odd); !ok || r.Target != nil {
		t.Errorf("another season's name: %t, %+v", ok, r.Target)
	}
	// Numbers that are not loaded are no answer; a film has none.
	unloaded := heldService(t, nil, nil)
	unloaded.episodeNumbering = func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
		return core.ReleaseNumbering{}, errors.New("not loaded")
	}
	numbered := heldEpisode(4)
	numbered.IDs.TMDB, numbered.ShowIDs.TMDB = 5, 5
	if _, ok, err := unloaded.KnownForKeep(t.Context(), numbered, low); ok || !errors.Is(err, core.ErrSourceUnavailable) {
		t.Errorf("without its numbers: %t, %v", ok, err)
	}
	// One from Usenet needs to be stored, and a strict pin on anything else keeps it out.
	nzb := heldPack("nzb", "Boundary.Bay.S01.1080p.WEB-DL.x264-GRP", "")
	nzb.Protocol, nzb.InfoHash, nzb.IndexerID = core.ProtocolUsenet, "", vault.IndexerID
	if _, ok, err := heldService(t, nil, nil).KnownForKeep(t.Context(), heldEpisode(4), nzb); ok || err != nil {
		t.Errorf("an NZB that is not stored: %t, %v", ok, err)
	}
	nzb.GUID = "vault:nzb:" + strings.Repeat("0", 40)
	for name, on := range map[string]*core.Release{"": nil, "another": &other, "it": &nzb} {
		title, s := heldEpisode(4), heldService(t, nil, nil)
		if on != nil {
			pin(t, s, title, *on, false)
		}
		if r, ok, err := s.KnownForKeep(t.Context(), title, nzb); err != nil || ok != (name != "another") || ok && (r.Target == nil || r.Target.Episode != 4) {
			t.Errorf("a stored NZB, pinned to %q: %t, %+v, %v", name, ok, r.Target, err)
		}
	}
	film, s := &core.Title{Key: core.MovieKey(7), Type: core.TypeMovie, Title: "A Film", Year: 2020}, heldService(t, nil, nil)
	if r, ok, _ := s.KnownForKeep(t.Context(), film, low); !ok || r.InfoHash != low.InfoHash || r.Target != nil && r.Target.Episode != 0 {
		t.Errorf("a film: %t, %+v", ok, r)
	}
}

func TestRankHeldForKeepOwnTarget(t *testing.T) {
	s := heldService(t, nil, nil)
	pack := heldPack("pack", "Boundary.Bay.S01.720p.BluRay.x264-GRP", "aa")
	ids := map[string]bool{}
	for _, ep := range []int{1, 2} {
		rows, err := s.RankHeldForKeep(t.Context(), heldEpisode(ep), core.KeepAsker{Profile: "1080p"}, []core.Release{pack})
		if err != nil || len(rows) != 1 || rows[0].Target == nil || rows[0].Target.Episode != ep {
			t.Fatalf("episode %d: %+v %v", ep, rows, err)
		}
		ids[rows[0].ID] = true
	}
	if len(ids) != 2 || pack.Target != nil {
		t.Fatalf("release IDs %v, row target %v", ids, pack.Target)
	}
}

// A fact that is not stored gives no answer instead of a request.
func TestRankHeldForKeepUnknownFacts(t *testing.T) {
	pack := heldPack("pack", "Boundary.Bay.S01.720p.BluRay.x264-GRP", "aa")
	for _, tc := range []struct {
		name     string
		title    func(*core.Title)
		namesake error
	}{
		{name: "same-name show", title: func(*core.Title) {}, namesake: errors.New("unreadable")},
		{name: "anime cour", title: func(t *core.Title) { t.Keywords, t.ShowIDs.TMDB = []string{"anime"}, 1396 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := heldEpisode(4)
			tc.title(title)
			s := heldService(t, nil, tc.namesake)
			rows, err := s.RankHeldForKeep(t.Context(), title, core.KeepAsker{Profile: "1080p"}, []core.Release{pack})
			if !errors.Is(err, core.ErrSourceUnavailable) || len(rows) != 0 {
				t.Fatalf("rows %v, error %v", rows, err)
			}
		})
	}
	s := heldService(t, nil, nil)
	if _, err := s.RankHeldForKeep(t.Context(), heldEpisode(4), core.KeepAsker{Profile: "deleted"}, []core.Release{pack}); !errors.Is(err, ErrUnknownProfile) {
		t.Fatalf("unknown profile: %v", err)
	}
}

// closedLibrary fails the test on a search.
type closedLibrary struct {
	vault.Store
	fail func(string)
}

func (l closedLibrary) Search(context.Context, core.SearchRequest) ([]vault.Entry, error) {
	l.fail("a library search")
	return nil, errors.New("disk")
}

// Only the torrents it was given compete, not the library's others.
func TestRankHeldForKeepLeavesTheLibrary(t *testing.T) {
	lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
	if err != nil {
		t.Fatal(err)
	}
	put := vault.TorrentRecord(heldPack("better", "Boundary.Bay.S01.1080p.BluRay.x264-GRP", "bb"), []vault.TorrentFile{{Path: "Boundary.Bay.S01E04.mkv", Size: 1 << 30}}, nil)
	put.Season, put.Episode = 1, 4
	if _, err := lib.Put(t.Context(), put); err != nil {
		t.Fatal(err)
	}
	pack := heldPack("pack", "Boundary.Bay.S01.720p.BluRay.x264-GRP", "aa")
	s := heldService(t, closedLibrary{lib, func(what string) { t.Errorf("asked for %s", what) }}, nil)
	if rows, err := s.RankHeldForKeep(t.Context(), heldEpisode(4), core.KeepAsker{Profile: "1080p"}, []core.Release{pack}); err != nil || len(rows) != 1 || rows[0].InfoHash != pack.InfoHash {
		t.Fatalf("ranked %+v, %v", rows, err)
	}
}

// What a source said about the one file it was asked for stays with that
// episode. For another one the pack is asked as a pack: the episode gets its
// own file, or none when the pack does not have it.
func TestHeldHintsStayWithTheirEpisode(t *testing.T) {
	const hash = "abababababababababababababababababababab"
	for _, tc := range []struct {
		name  string
		files []string // the lead's own first
		lead  func(*core.Release)
	}{
		{"unnumbered file name", []string{"Season 1/Pilot.mkv"}, func(r *core.Release) { r.FileName = "Pilot.mkv" }},
		{"numbered file name", []string{"Season 1/Boundary.Bay.S01E02.mkv"}, func(r *core.Release) { r.FileName = "Boundary.Bay.S01E02.mkv" }},
		{"add-on row for one episode", []string{"Season 1/Pilot.mkv"}, func(r *core.Release) {
			r.FileName, r.GUID, r.MagnetURL = "Pilot.mkv", "btih:"+hash+"/7", "magnet:?xt=urn:btih:"+hash
			r.ID, r.Size, r.StreamURL = "one episode's row", 1<<30, "https://addon.invalid/7"
		}},
		{"stored as one episode", []string{"Season 1/Boundary.Bay.S01E02.mkv"}, func(r *core.Release) {
			r.Info = releaseparse.Parse("Boundary.Bay.S01E02.1080p.WEB-DL.H264-GRP")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := heldService(t, nil, nil)
			held := heldPack("pack", "Boundary.Bay.S01.1080p.WEB-DL.H264-GRP", "ab")
			tc.lead(&held)
			lead := s.normalizeSearchResults(searchRequestFor(heldEpisode(2)), []core.Release{held})
			if len(lead) != 1 || lead[0].Target == nil {
				t.Fatalf("lead %+v", lead)
			}
			files := []debrid.File{{Path: "Season 1/Boundary.Bay.S01E04.mkv", Size: 1 << 30}}
			for _, p := range tc.files {
				files = append(files, debrid.File{Path: p, Size: 1 << 30})
			}
			rows, err := s.RankHeldForKeep(t.Context(), heldEpisode(4), core.KeepAsker{Profile: "1080p"}, lead)
			if err != nil || len(rows) != 1 {
				t.Fatalf("ranked %+v, %v", rows, err)
			}
			r := rows[0]
			if f, err := debrid.KeepChoose(files, r, heldEpisode(4)); err != nil || f.Path != files[0].Path {
				t.Errorf("episode 4 got %q, %v", f.Path, err)
			}
			if r.Target.FileName != "" || r.Target.PackID == "" || r.Target.PackID == "one episode's row" || r.StreamURL != "" {
				t.Errorf("the lead's own facts reached episode 4: %+v, target %+v", r, r.Target)
			}
			if rows, err = s.RankHeldForKeep(t.Context(), heldEpisode(3), core.KeepAsker{Profile: "1080p"}, lead); err != nil || len(rows) != 1 {
				t.Fatalf("ranked %+v, %v", rows, err)
			}
			if f, err := debrid.KeepChoose(files, rows[0], heldEpisode(3)); err == nil {
				t.Errorf("episode 3 is not in the pack and got %q", f.Path)
			}
		})
	}
}

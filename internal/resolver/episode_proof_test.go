package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Whatever shows whose a release is makes its date no matter: each kind of proof that
// ranking knows has a release here that was posted fifteen years too early and is taken
// for that proof alone. A new kind needs a row.
func TestEveryProofOutweighsTheDate(t *testing.T) {
	type proven struct {
		name    string // of the release
		title   func(*core.Title)
		release func(*core.Release)
		options func(*Options)
		prepare func(*testing.T, *Service, *core.Title, core.Release)
	}
	const bare = "Paper.Lanterns.S01E01.1080p.BluRay.x264-OLD"
	namesake := func(genres ...string) func(*Options) {
		return func(o *Options) {
			o.EpisodeIdentity = func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error) {
				return core.EpisodeIdentity{OtherShows: map[string][]core.EpisodeNamesake{"Paper Lanterns": {{Year: 2008, Genres: genres}}}}, nil
			}
		}
	}
	mapped := func(o *Options) { o.AnimeIDs = lanternEntries{} }
	anime := func(t *core.Title) {
		t.AbsoluteEpisode, t.Language, t.Genres, t.Keywords = 1, "ja", []string{"Animation"}, []string{"anime"}
	}
	table := map[episodeProof]proven{
		proofOwner: {name: bare, release: func(r *core.Release) {
			r.IndexerID, r.ID, r.OwnerMatch = vault.IndexerID, "vault-"+string(vault.TorrentKey(r.InfoHash)), true
		}},
		proofID:    {name: bare, release: func(r *core.Release) { r.TitleIDs = core.IDs{TVDB: 9077} }},
		proofAddon: {name: bare, release: func(r *core.Release) { r.StremioEpisodeIMDb = "tt0000077" }},
		proofAnimeTorrent: {name: bare, options: mapped, title: anime, prepare: func(t *testing.T, s *Service, _ *core.Title, r core.Release) {
			s.seaDexMem[77] = &seaDexEntry{confirmed: true, expiresAt: time.Now().Add(time.Hour), bestHashes: map[string]struct{}{r.InfoHash: {}}}
		}},
		proofMetadata: {name: "Los Simpsons S07E03 1080p WEB-DL H264 AAC", title: func(t *core.Title) {
			aired := t.Released
			*t = *metadataEpisode()
			t.Released, t.ShowYear = aired, 2024
		}, options: func(o *Options) {
			o.ReleaseTitleIDs = func(context.Context, core.MediaType, string) (core.IDs, error) { return core.IDs{TMDB: 456}, nil }
		}, prepare: func(t *testing.T, s *Service, title *core.Title, r core.Release) {
			s.prepareReleaseTitles(t.Context(), title, searchRequestFor(title), []core.Release{r})
		}},
		proofYear: {name: "Paper.Lanterns.2024.S01E01.1080p.BluRay.x264-OLD"},
		proofLongRunning: {name: "Paper.Lanterns.2012.S01E150.1080p.WEB-DL.H264-GRP", title: func(t *core.Title) {
			t.Key, t.Episode, t.ShowYear = core.EpisodeKey(77, 1, 150), 150, 2010
		}},
		proofTitle:      {name: "Paper.Lanterns.S01E01.The.Blue.Harbour.1080p.BluRay.x264-OLD", title: func(t *core.Title) { t.Title = "The Blue Harbour" }},
		proofDate:       {name: "Paper.Lanterns.2024.01.01.1080p.WEB-DL.H264-GRP"},
		proofSeason:     {name: "Paper.Lanterns.Winter.Garden.S01E01.1080p.BluRay.x264-OLD", title: func(t *core.Title) { t.SeasonTitle = "Winter Garden" }},
		proofOwnName:    {name: "Lampions.de.Papier.S01E01.1080p.BluRay.x264-OLD", options: namesake("Drama"), title: func(t *core.Title) { t.ShowOriginalTitle = "Lampions de Papier" }},
		proofAnimeStyle: {name: "[GRP] Paper Lanterns - S01E01 [1080p][ABCD1234].mkv", options: namesake("Drama"), title: func(t *core.Title) { t.Genres = []string{"Animation"} }},
		proofPin: {name: bare, prepare: func(t *testing.T, s *Service, title *core.Title, r core.Release) {
			if _, err := s.PinWithFallback(t.Context(), title.Key, "", r, "", true); err != nil {
				t.Fatal(err)
			}
		}},
		proofKept: {name: bare, options: func(o *Options) {
			o.KeptContents = func(core.RatingKey) []string { return []string{lanternRow("old", "", 1).InfoHash} }
		}},
	}
	rank := func(t *testing.T, tc proven, want episodeProof) (taken bool, reason string) {
		t.Helper()
		title := newLanterns(1)
		title.ShowIDs.IMDB = "tt0000077"
		if tc.title != nil {
			tc.title(title)
		}
		r := lanternPosted("old", tc.name, oldShowPosted)
		if tc.release != nil {
			tc.release(&r)
		}
		r = withParsed(r)
		opts := Options{SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }}
		if tc.options != nil {
			tc.options(&opts)
		}
		s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), opts)
		defer s.Close()
		if tc.prepare != nil {
			tc.prepare(t, s, title, r)
		}
		sreq := s.searchRequest(t.Context(), title)
		var trace Trace
		cands, _, err := s.rankCandidates(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()}, sreq, SelectProfile(s.qualityCfg(), webCaps(), nil), []core.Release{r}, &trace, "")
		if err != nil || len(trace.Candidates) != 1 {
			t.Fatal(trace.Candidates, err)
		}
		// Which proof it was.
		identity := s.localEpisodeIdentity(t.Context(), title, sreq, []core.Release{r})
		req, season, _ := identity.seasonRequest(r, title, sreq)
		var entries *animeReleaseIdentity
		if req.AnimeNames() != nil {
			a := identifyAnimeRelease(t.Context(), r, req)
			entries, r.Info = &a, a.info
		}
		check := s.checkReleaseIdentity(false, r, title, req, false, entries)
		if !releasepolicy.EpisodePostedEarly(r, req.Released, req.Year) {
			t.Error("it is not too early")
		}
		if got := s.episodeProof(title, r, true, identity.proofAfterCheck(r, title, req, identity.reject(r, title, req)), check.proof, season); got != want {
			t.Errorf("the proof is %d, want %d", got, want)
		}
		return len(cands) == 1, trace.Candidates[0].Reason
	}
	kept := table[proofKept]
	kept.options = func(o *Options) { o.KeptContents = func(core.RatingKey) []string { return []string{"nzb:lanterns"} } }
	kept.release = func(r *core.Release) {
		r.Protocol, r.InfoHash, r.MagnetURL, r.ContentID = core.ProtocolUsenet, "", "", "nzb:lanterns"
	}
	pinned := table[proofPin] // and now another source lists it
	pinned.release = kept.release
	pinned.prepare = func(t *testing.T, s *Service, title *core.Title, r core.Release) {
		r.ID, r.GUID, r.IndexerID = "elsewhere", "elsewhere", "idx2"
		if _, err := s.PinWithFallback(t.Context(), title.Key, "", r, "", true); err != nil {
			t.Fatal(err)
		}
	}
	for _, more := range []struct {
		what string
		kind episodeProof
		proven
	}{
		{"the kept NZB", proofKept, kept},
		{"a pinned NZB of another source", proofPin, pinned},
		{"the add-on's own stream", proofAddon, proven{name: bare, release: func(r *core.Release) {
			r.Protocol, r.InfoHash, r.MagnetURL, r.StreamURL = core.ProtocolHTTP, "", "", "https://streams.example/1"
			r.StremioHTTPEpisodeLookup = core.IDs{TVDB: 9077}
		}}},
		{"the season's name beside a title that any show has", proofSeason, proven{name: "Paper.Lanterns.Winter.Garden.S01E01.Pilot.1080p.BluRay.x264-OLD", title: func(t *core.Title) { t.Title, t.SeasonTitle = "Pilot", "Winter Garden" }}},
		{"its own name beside a title that any show has", proofOwnName, proven{name: "Lampions.de.Papier.S01E01.Pilot.1080p.BluRay.x264-OLD", options: namesake("Drama"), title: func(t *core.Title) { t.Title, t.ShowOriginalTitle = "Pilot", "Lampions de Papier" }}},
		{"a special by its title", proofTitle, proven{name: "Paper.Lanterns.Special.The.Winter.Market.1080p.BluRay.x264-OLD", title: func(t *core.Title) {
			t.Key, t.Season, t.Title = core.EpisodeKey(77, 0, 1), 0, "The Winter Market"
		}}},
	} {
		t.Run(more.what, func(t *testing.T) {
			if taken, reason := rank(t, more.proven, more.kind); !taken {
				t.Errorf("it is refused: %s", reason)
			}
		})
	}
	for kind := proofNone + 1; kind < episodeProofs; kind++ {
		tc, ok := table[kind]
		if !ok {
			t.Errorf("proof %d has no release here", kind)
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			if taken, reason := rank(t, tc, kind); !taken {
				t.Errorf("proof %d is refused: %s", kind, reason)
			}
		})
	}
	// What only explains the name, or fits the older show as well.
	anyYear := func(o *Options) {
		o.SeriesYearConflict = func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }
	}
	named := func(title string) func(*core.Title) { return func(t *core.Title) { t.Title = title } }
	for _, tc := range []proven{
		{name: bare},
		{name: "Paper.Lanterns.S01.1080p.BluRay.x264-OLD"},
		{name: "Paper.Lanterns.S01E01.GERMAN.1080p.BluRay.x264-OLD"},
		{name: "Paper.Lanterns.S01E01-E03.1080p.BluRay.x264-OLD"},
		{name: "Paper.Lanterns.S01E01.Pilot.1080p.BluRay.x264-OLD", title: named("Pilot")},
		{name: "Paper.Lanterns.S01E01.Chapter.One.1080p.BluRay.x264-OLD", title: named("Chapter One")},
		{name: "Paper.Lanterns.S01E01.Pilot.1080p.BluRay.x264-OLD", title: func(t *core.Title) { t.Title, t.SeasonTitle = "Pilot", "Winter Garden" }},
		{name: bare, options: mapped, title: anime},
		{name: "[GRP] Paper Lanterns - 01 [1080p][ABCD1234].mkv", options: mapped, title: anime},
		{name: "Kami.no.Chouchin.S01E01.1080p.BluRay.x264-GRP", options: mapped, title: anime},
		{name: "Paper.Lanterns.2009.S01E01.1080p.BluRay.x264-OLD", options: anyYear},
		{name: "Paper.Lanterns.2023.S01E01.1080p.BluRay.x264-OLD", options: anyYear},
		{name: "Paper.Lanterns.S00E01.1080p.BluRay.x264-OLD", title: func(t *core.Title) {
			t.Key, t.Season, t.Title = core.EpisodeKey(77, 0, 1), 0, "The Winter Market"
		}},
	} {
		if taken, reason := rank(t, tc, proofNone); taken || reason != releasepolicy.PostedBeforeEpisode {
			t.Errorf("%s: taken %t, %s", tc.name, taken, reason)
		}
	}
}

// lanternEntries is an anime database's entry for Paper Lanterns, with the show's own
// name and one that only it has.
type lanternEntries struct{ abyssEntries }

func (lanternEntries) EntriesCached(core.SearchRequest) ([]animemap.Entry, uint64) {
	return []animemap.Entry{{Names: []string{"Paper Lanterns", "Kami no Chouchin"}, EpisodeCount: 8, IDs: map[string]int64{"anilist": 77}, Kind: "TV", Season: 1, TVDBSeason: 1, Fribb: true}}, 1
}

// A copy that is played by a pin, or that the title is kept with, stays whatever its date.
func TestEpisodePostedBeforeItWasOut(t *testing.T) {
	first := newLanterns(1)
	s, _ := seasonService(t)
	old := oldLanterns()[1]
	take := func(want int, what string) {
		t.Helper()
		if rows, err := s.OfferedForKeep(t.Context(), first, core.KeepAsker{Profile: "1080p"}, old); err != nil || len(rows) != want {
			t.Errorf("%s: Keep has %v, %v", what, names(rows), err)
		}
		if got := s.RememberedReleaseAllowed(t.Context(), first, s.normalizeSearchResults(searchRequestFor(first), []core.Release{old})[0]); got != (want == 1) {
			t.Errorf("%s: a source that played before: %t", what, got)
		}
	}
	take(0, "a bare name")
	for _, fallback := range []bool{false, true} {
		if _, err := s.PinWithFallback(t.Context(), first.Key, "", old, "", fallback); err != nil {
			t.Fatal(err)
		}
		take(1, "pinned")
		if _, err := s.Unpin(t.Context(), first.Key); err != nil {
			t.Fatal(err)
		}
	}
	take(0, "no longer pinned")
	s.keptContents = func(k core.RatingKey) []string {
		if k == first.Key {
			return []string{old.InfoHash}
		}
		return nil
	}
	take(1, "the kept copy")
	if s.RememberedReleaseAllowed(t.Context(), first, s.normalizeSearchResults(searchRequestFor(first), []core.Release{oldLanterns()[0]})[0]) {
		t.Error("the old show's season that played before is allowed")
	}
	// A library copy that was opened has its upload's date, which its ranking lacks.
	stored := s.normalizeSearchResults(searchRequestFor(first), []core.Release{vaultSearchRelease(vault.Entry{
		Key: vault.TorrentKey(lanternRow("lib", "", 1).InfoHash), Kind: vault.KindTorrent, Name: old.Name, Size: old.Size, Added: oldShowPosted, Health: vault.HealthOK})})[0]
	stored.UsenetDate = oldShowPosted
	if !s.RememberedReleaseAllowed(t.Context(), first, stored) {
		t.Error("a library copy that played before is refused")
	}
	// It is that episode's copy, and no other's.
	other := newLanterns(2)
	if rows, err := s.OfferedForKeep(t.Context(), other, core.KeepAsker{Profile: "1080p"}, oldLanterns()[2]); err != nil || len(rows) != 0 {
		t.Errorf("another episode takes %v, %v", names(rows), err)
	}
	// What feeds show about a title does not depend on who keeps it.
	if _, reason, err := s.FeedCandidate(t.Context(), first, withParsed(old)); err != nil || reason != releasepolicy.PostedBeforeEpisode {
		t.Errorf("a feed's row: %q, %v", reason, err)
	}
}

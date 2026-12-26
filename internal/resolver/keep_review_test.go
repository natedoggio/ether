package resolver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// partialKeepIndex answers with its rows and an error, as a fleet does when
// some sources did not answer.
type partialKeepIndex struct {
	*keepIndex
	err error
}

func (i *partialKeepIndex) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	rows, _ := i.keepIndex.Search(ctx, q)
	return rows, i.err
}

// keepParityLine is what the matcher reads from a Keep search: each row's
// identity, content, privacy and file target in order, and the error class.
func keepParityLine(rows []core.Release, err error) string {
	var b strings.Builder
	for _, r := range rows {
		target, _ := json.Marshal(r.Target)
		fmt.Fprintf(&b, "%s|%s|%s|%v|%s;", r.ID, r.IndexerID, r.InfoHash, r.Private, target)
	}
	switch {
	case err == nil:
		b.WriteString("ok")
	case errors.Is(err, core.ErrSourceUnavailable):
		b.WriteString("incomplete")
	default:
		b.WriteString("error")
	}
	return b.String()
}

type keepParityCase struct {
	name    string
	title   func() *core.Title
	profile string
	opts    Options
	rows    func() []core.Release
	err     error  // the indexer's own error
	pin     string // "" or "strict"
	block   string
	want    string // recorded on the tree before the review existed
}

func keepParityCases() []keepParityCase {
	movie := func() []core.Release {
		var out []core.Release
		for i, r := range consoleReleases() {
			r = torrent(r)
			r.InfoHash = fmt.Sprintf("%040x", i+1)
			r.IndexerID = "idx-a"
			out = append(out, r)
		}
		// The same content from a second source, and a Usenet row.
		dup := out[1]
		dup.ID, dup.GUID, dup.IndexerID, dup.Indexer = "hd-b", "hd-b", "idx-b", "second"
		nzb := rel("nzb", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000)
		nzb.IndexerID = "idx-n"
		return append(out, dup, nzb)
	}
	episode := func() []core.Release {
		wanted := torrent(rel("pack", "Boundary.Bay.S01.720p.BluRay.x264-GRP", 10000))
		wanted.InfoHash = "bcde0123456789abcdef0123456789abcdef0123"
		wrong := torrent(rel("other", "Boundary.Bay.S02.720p.BluRay.x264-GRP", 10000))
		hidden := torrent(rel("private", "Boundary.Bay.S01.1080p.BluRay.x264-X", 12000))
		hidden.Private = true
		hidden.InfoHash = "bbbc0123456789abcdef0123456789abcdef0123"
		single := torrent(rel("single", "Boundary.Bay.S01E03.1080p.WEB.H264-GRP", 1500))
		single.InfoHash = "cccc0123456789abcdef0123456789abcdef0123"
		for _, r := range []*core.Release{&wanted, &wrong, &hidden, &single} {
			r.IndexerID = "idx-e"
		}
		return []core.Release{wrong, hidden, wanted, single}
	}
	namesake := Options{SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }}
	return []keepParityCase{
		{name: "movie 1080p", title: matrixTitle, profile: "1080p", rows: movie,
			want: `hd|idx-a|0000000000000000000000000000000000000002|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};hd-b|idx-b|0000000000000000000000000000000000000002|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};sd720|idx-a|0000000000000000000000000000000000000003|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};ok`},
		{name: "movie 4K", title: matrixTitle, profile: "4K", rows: movie,
			want: `uhd|idx-a|0000000000000000000000000000000000000001|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};hd|idx-a|0000000000000000000000000000000000000002|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};hd-b|idx-b|0000000000000000000000000000000000000002|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};ok`},
		{name: "movie blocked", title: matrixTitle, profile: "1080p", rows: movie, block: "hd",
			want: `hd-b|idx-b|0000000000000000000000000000000000000002|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};sd720|idx-a|0000000000000000000000000000000000000003|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};ok`},
		{name: "episode pack", title: episodeTitle, profile: "1080p", rows: episode, opts: namesake,
			want: `single|idx-e|cccc0123456789abcdef0123456789abcdef0123|false|{"season":1,"episode":3,"expectedIds":{"tvdb":81189},"reportedIds":{}};c39435f2aec12dc13d40f878c251165861df7767|idx-e|bbbc0123456789abcdef0123456789abcdef0123|true|{"season":1,"episode":3,"packId":"private","expectedIds":{"tvdb":81189},"reportedIds":{}};ad3e87d02b8fdb0e61f8dfe4756ee7e8cdd98855|idx-e|bcde0123456789abcdef0123456789abcdef0123|false|{"season":1,"episode":3,"packId":"pack","expectedIds":{"tvdb":81189},"reportedIds":{}};ok`},
		{name: "partial", title: matrixTitle, profile: "1080p", rows: movie, err: core.ErrSourceUnavailable,
			want: `hd|idx-a|0000000000000000000000000000000000000002|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};hd-b|idx-b|0000000000000000000000000000000000000002|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};sd720|idx-a|0000000000000000000000000000000000000003|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};incomplete`},
		{name: "strict pin", title: matrixTitle, profile: "1080p", rows: movie, pin: "strict",
			want: `pinned|idx-p|0000000000000000000000000000000000000063|false|{"movieTitles":["The Signal",""],"movieYear":1999,"wantedLanguages":["english"],"expectedIds":{},"reportedIds":{}};ok`},
		{name: "unknown profile", title: matrixTitle, profile: "deleted", rows: movie,
			want: "error"},
	}
}

// keepParityService builds the case's resolver with its indexer, pin and
// block in place.
func keepParityService(t *testing.T, tc keepParityCase) *Service {
	t.Helper()
	idx := &partialKeepIndex{keepIndex: &keepIndex{t: t, fakeIndexer: &fakeIndexer{releases: tc.rows()}}, err: tc.err}
	s := New(idx, nil, store.OpenTest(t), testCfg(), tc.opts)
	t.Cleanup(func() { _ = s.Close() })
	title := tc.title()
	if tc.pin != "" {
		pinned := torrent(rel("pinned", "The.Signal.1999.1080p.BluRay.x264-PIN", 1400))
		pinned.InfoHash, pinned.IndexerID = fmt.Sprintf("%040x", 99), "idx-p"
		if tc.pin == "strict hashless" {
			pinned.InfoHash = ""
		}
		pinned = s.normalizeSearchResults(s.searchRequest(t.Context(), title), []core.Release{pinned})[0]
		if _, err := s.PinWithFallback(t.Context(), title.Key, title.Title, pinned, "", false); err != nil {
			t.Fatal(err)
		}
	}
	if tc.block != "" {
		if _, err := s.Block(t.Context(), BlockRequest{ReleaseID: tc.block, Name: "blocked"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// SearchForKeep's results are what they were before the review shared its
// body: the same rows, order, content, privacy, targets and errors.
func TestKeepSearchParity(t *testing.T) {
	for _, tc := range keepParityCases() {
		t.Run(tc.name, func(t *testing.T) {
			s := keepParityService(t, tc)
			rows, err := s.SearchForKeep(t.Context(), tc.title(), core.KeepAsker{Profile: tc.profile})
			if got := keepParityLine(rows, err); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// The review's eligible rows are SearchForKeep's, from one pass with the
// same sources asked; what it rules out is listed in the release console's
// order with a known reason code.
func TestKeepReviewMatchesSearch(t *testing.T) {
	ruled := map[string]string{
		"movie 1080p":   "pwd:passworded cam:cam_screener uhd:resolution_above",
		"movie 4K":      "sd720:fallback_only pwd:passworded cam:cam_screener",
		"movie blocked": "hd:marked_bad pwd:passworded cam:cam_screener uhd:resolution_above",
		"episode pack":  "other:episode_mismatch",
		"partial":       "pwd:passworded cam:cam_screener uhd:resolution_above",
		"strict pin":    "",
	}
	for _, tc := range keepParityCases() {
		t.Run(tc.name, func(t *testing.T) {
			s := keepParityService(t, tc)
			review, err := s.ReviewForKeep(t.Context(), tc.title(), core.KeepAsker{Profile: tc.profile})
			if got := keepParityLine(review.Eligible, err); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
			if review.Strict != (tc.pin == "strict") {
				t.Fatalf("strict %v", review.Strict)
			}
			// The Usenet row is counted before ranking, never listed.
			if nzb := tc.want != "error" && tc.pin == "" && tc.title().Type == core.TypeMovie; nzb != (review.NonTorrents == 1) {
				t.Fatalf("non-torrents %d", review.NonTorrents)
			}
			var got []string
			for _, r := range review.RuledOut {
				if r.Reason.Known() != r.Reason {
					t.Fatalf("unknown code %q", r.Reason)
				}
				got = append(got, r.Release.ID+":"+string(r.Reason))
			}
			if line := strings.Join(got, " "); tc.want != "error" && line != ruled[tc.name] {
				t.Fatalf("ruled out %q", line)
			}
		})
	}
}

func TestKeepReasonCodes(t *testing.T) {
	for reason, want := range map[string]core.KeepReason{
		ReasonBelowProfileMinResolution:                       core.KeepResolutionBelow,
		ReasonAboveClientMaxResolution:                        core.KeepResolutionAbove,
		"cam not allowed":                                     core.KeepCamScreener,
		"size too large for runtime":                          core.KeepSize,
		`title mismatch (parsed "x"; expected "y")`:           core.KeepTitleMismatch,
		"episode title mismatch":                              core.KeepTitleMismatch,
		releasepolicy.PostedBeforeEpisode:                     core.KeepPostedEarly,
		"season/episode mismatch":                             core.KeepEpisodeMismatch,
		"blocked custom format: Owner's Secret Name":          core.KeepBlockedFormat,
		"release preference: no x265 (rejected)":              core.KeepReleasePreference,
		"blocked term: hunter2":                               core.KeepBlockedTermGroup,
		"audio language absent: audio is not in the...":       core.KeepAudioLanguage,
		audioUnverifiedCapReason([]string{"english"}):         core.KeepAudioUnverified,
		audioUnverifiedCompatNote([]string{"english"}):        core.KeepAudioUnverified,
		"Runtime 90 min doesn’t match the expected 136 min":   core.KeepRuntime,
		"marked bad: corrupt":                                 core.KeepMarkedBad,
		"passworded":                                          core.KeepPassworded,
		"Not a media file":                                    core.KeepNotMedia,
		"source recently failed health check; retrying later": core.KeepNotEligible,
		"something new":                                       core.KeepNotEligible,
		"":                                                    core.KeepNotEligible,
	} {
		if got := keepReason(reason); got != want {
			t.Errorf("%q: %q, want %q", reason, got, want)
		}
	}
}

// evidenceGapIndex answers with its rows after noting an input that can
// change the winning release, as unknown numbering or ranking facts do.
type evidenceGapIndex struct{ *keepIndex }

func (i *evidenceGapIndex) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	core.NoteKeepEvidenceGap(ctx)
	return i.keepIndex.Search(ctx, q)
}

// fleetSource is one source of fleetIndex: skipped (disabled, or not a
// torrent source for a torrent-only search), refused by Keep policy,
// failed, or answering with rows (none is an empty answer).
type fleetSource struct {
	skip, refuse, fail bool
	rows               []core.Release
}

// fleetIndex notes each source's miss on the search's coverage as the
// indexer manager does (noteSearchMiss): a Keep refusal as a refusal, a
// failure as incomplete; an empty merge with a failure returns it.
type fleetIndex struct {
	*fakeIndexer
	sources []fleetSource
}

func (x *fleetIndex) Search(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
	var out []core.Release
	var failure error
	for _, src := range x.sources {
		switch {
		case src.skip:
		case src.refuse:
			err := &core.KeepPolicyError{Kind: core.KeepCoverageTunnel, Err: errors.New("refused")}
			core.NoteKeepMiss(ctx, err)
			failure = cmp.Or(failure, error(err))
		case src.fail:
			core.NoteSearchIncomplete(ctx)
			failure = cmp.Or(failure, errors.New("indexer down"))
		default:
			out = append(out, src.rows...)
		}
	}
	if len(out) == 0 {
		return nil, failure
	}
	return out, nil
}

// libraryVault holds one torrent in the local library.
type libraryVault struct{ vault.Store }

func (libraryVault) Search(context.Context, core.SearchRequest) ([]vault.Entry, error) {
	return []vault.Entry{{Key: vault.Key("bt:" + fmt.Sprintf("%040x", 77)), Kind: vault.KindTorrent, Name: "The.Signal.1999.1080p.BluRay.x264-LIB", Size: 9 << 30, Year: 1999}}, nil
}

// The stored list is a snapshot of what Keep's search currently considers
// available. The review trusts the search's own completeness verdict as the
// matcher does; an incomplete search with no torrent from an indexer (the
// count is taken before library rows join) keeps the previous snapshot.
func TestKeepReviewVerdicts(t *testing.T) {
	movie := keepParityCases()[0]
	hd := movie.rows()[1:2]
	for _, tc := range []struct {
		name    string
		sources []fleetSource
		vault   bool
		rows    int
		verdict core.KeepReviewVerdict
		listed  bool
	}{
		// Coverage calls these complete, so an empty list replaces the
		// snapshot (the documented limit).
		{"every indexer disabled or no torrent indexer", []fleetSource{{skip: true}, {skip: true}}, false, 0, core.KeepReviewComplete, false},
		// Refusals by a rule that never ends for Keep leave the pass
		// complete today (KeepPolicyOnly), as for the matcher.
		{"all refuse by Keep policy", []fleetSource{{refuse: true}, {refuse: true}}, false, 0, core.KeepReviewComplete, false},
		{"incomplete and empty", []fleetSource{{fail: true}}, false, 0, core.KeepReviewNoAnswer, false},
		{"all fail, a vault row exists", []fleetSource{{fail: true}}, true, 0, core.KeepReviewNoAnswer, true},
		// The revised rule: incomplete with no indexer row keeps the
		// snapshot even though one source answered empty.
		{"one answers empty, one fails", []fleetSource{{}, {fail: true}}, false, 0, core.KeepReviewNoAnswer, false},
		{"rows and a failure", []fleetSource{{rows: hd}, {fail: true}}, false, 1, core.KeepReviewPartial, true},
		{"all answer empty", []fleetSource{{}, {}}, false, 0, core.KeepReviewComplete, false},
		{"all answer", []fleetSource{{rows: hd}, {}}, false, 1, core.KeepReviewComplete, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{}
			if tc.vault {
				opts.Vault = libraryVault{}
			}
			s := New(&fleetIndex{fakeIndexer: &fakeIndexer{}, sources: tc.sources}, nil, store.OpenTest(t), testCfg(), opts)
			t.Cleanup(func() { _ = s.Close() })
			review, err := s.ReviewForKeep(t.Context(), movie.title(), core.KeepAsker{Profile: movie.profile})
			listed := len(review.Eligible)+len(review.RuledOut) > 0
			if !review.Ranked {
				t.Error("what the sources gave was not ranked")
			}
			if review.IndexerRows != tc.rows || review.Verdict(err) != tc.verdict || listed != tc.listed {
				t.Fatalf("indexer rows %d, verdict %d, listed %v, err %v", review.IndexerRows, review.Verdict(err), listed, err)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		service func(t *testing.T) *Service
		verdict core.KeepReviewVerdict
	}{
		{"no indexer", func(t *testing.T) *Service {
			s := New(nil, nil, store.OpenTest(t), testCfg(), Options{})
			t.Cleanup(func() { _ = s.Close() })
			return s
		}, core.KeepReviewNoAnswer},
		{"withheld for missing evidence after the sources answered", func(t *testing.T) *Service {
			idx := &evidenceGapIndex{&keepIndex{t: t, fakeIndexer: &fakeIndexer{releases: movie.rows()}}}
			s := New(idx, nil, store.OpenTest(t), testCfg(), Options{})
			t.Cleanup(func() { _ = s.Close() })
			return s
		}, core.KeepReviewNoAnswer},
		{"strict pin", func(t *testing.T) *Service {
			c := movie
			c.pin = "strict"
			return keepParityService(t, c)
		}, core.KeepReviewPinned},
		{"strict pin refused", func(t *testing.T) *Service {
			c := movie
			c.pin = "strict hashless"
			return keepParityService(t, c)
		}, core.KeepReviewPinned},
		{"hard error", func(t *testing.T) *Service {
			c := movie
			c.profile = "deleted"
			return keepParityService(t, c)
		}, core.KeepReviewFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := movie.profile
			if tc.name == "hard error" {
				profile = "deleted"
			}
			review, err := tc.service(t).ReviewForKeep(t.Context(), movie.title(), core.KeepAsker{Profile: profile})
			if review.Ranked != (tc.name == "no indexer") {
				t.Errorf("ranked %v", review.Ranked)
			}
			if review.Verdict(err) != tc.verdict {
				t.Fatalf("verdict %d, review %+v, err %v", review.Verdict(err), review, err)
			}
		})
	}
}

// With Usenet providers, NZBs are asked for and ranked with the torrents by
// the same rules, each only from where Keep may download it or when it is
// stored. Without any no Usenet source is asked and none is listed.
func TestKeepSearchUsenet(t *testing.T) {
	nzb := func(id, name, indexer string) core.Release {
		r := rel(id, name, 8000)
		r.IndexerID = indexer
		return r
	}
	rows := func() []core.Release {
		hd := torrent(rel("hd", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000))
		hd.InfoHash, hd.IndexerID = fmt.Sprintf("%040x", 1), "idx-t"
		stored := nzb("vault-nzb:x", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-SAVED", vault.IndexerID)
		stored.GUID = "vault:nzb:x"
		return []core.Release{
			nzb("small", "The.Signal.1999.720p.WEB-DL.H.264-GRP", "news"), hd,
			nzb("best", "The.Signal.1999.1080p.BluRay.x264-GRP", "news"), stored,
			nzb("addon", "The.Signal.1999.1080p.BluRay.x264-ADDON", "addon"), nzb("other", "Another.Film.1999.1080p.BluRay.x264-GRP", "news"),
		}
	}
	for _, on := range []bool{false, true} {
		idx := &keepIndex{t: t, fakeIndexer: &fakeIndexer{releases: rows()}}
		s := New(idx, nil, store.OpenTest(t), testCfg(), Options{KeepUsenet: func() bool { return on }, KeepMayFetch: func(r core.Release) bool { return r.IndexerID == "news" },
			KeepPrivate: func(_ context.Context, r core.Release) bool { return r.IndexerID == "news" }})
		t.Cleanup(func() { _ = s.Close() })
		review, err := s.ReviewForKeep(t.Context(), matrixTitle(), core.KeepAsker{Profile: "1080p"})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		reasons := map[string]core.KeepReason{}
		for _, r := range review.Eligible {
			got = append(got, r.ID)
			// Private as its indexer is, before anything is downloaded.
			if r.Protocol == core.ProtocolUsenet && (r.Private != (r.IndexerID == "news") || r.InfoHash != "") {
				t.Errorf("%+v", r)
			}
		}
		for _, r := range review.RuledOut {
			reasons[r.Release.ID] = r.Reason
		}
		want, others := "hd", 5
		if on {
			want, others = "vault-nzb:x hd best small", 0 // as Play ranks them
		}
		if strings.Join(got, " ") != want || review.NonTorrents != others {
			t.Errorf("usenet %v: %q, %d others", on, got, review.NonTorrents)
		}
		if on && (reasons["addon"] != core.KeepNotEligible || reasons["other"] != core.KeepTitleMismatch) {
			t.Errorf("reasons %v", reasons)
		}
		if idx.torrentOnly == on {
			t.Errorf("usenet %v: only torrent indexers asked: %v", on, idx.torrentOnly)
		}
	}
}

// What the profile holds for one quality is one: a group of its order, or
// the resolution without an order.
func TestKeepSameQuality(t *testing.T) {
	cfg := testCfg()
	row := func(name string) core.Release {
		r := rel("x", "The.Signal.1999."+name+"-GRP", 8000)
		r.Info = releaseparse.Parse(r.Name) // as a search row has it
		return r
	}
	quality := func(name string) string { i := row(name).Info; return core.ReleaseQualityName(i, i.Height) }
	cfg.Quality.Profiles[0].QualityOrder = []core.QualityItem{{Qualities: []string{quality("1080p.BluRay.x264")}},
		{Name: "WEB 1080p", Qualities: []string{quality("1080p.WEB-DL.H.264"), quality("1080p.WEBRip.x264")}}}
	cfg.Quality.Profiles[1].QualityOrder = nil
	s := New(nil, nil, store.OpenTest(t), cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })
	for _, tc := range []struct {
		profile, a, b string
		want          bool
	}{
		{cfg.Quality.Profiles[0].Name, "1080p.WEB-DL.H.264", "1080p.WEBRip.x264", true},
		{cfg.Quality.Profiles[0].Name, "1080p.WEB-DL.H.264", "1080p.BluRay.x264", false},
		{cfg.Quality.Profiles[1].Name, "1080p.WEB-DL.H.264", "1080p.WEB-DL.H.265", true},
		{cfg.Quality.Profiles[1].Name, "1080p.WEB-DL.H.264", "1080p.BluRay.x264", true},
		{cfg.Quality.Profiles[1].Name, "1080p.WEB-DL.H.264", "720p.WEB-DL.H.264", false},
		{cfg.Quality.Profiles[1].Name, "DVDRip.x264", "480p.WEB-DL.H.264", true},
		{cfg.Quality.Profiles[1].Name, "WEB-DL.H.264", "WEB-DL.H.265", true}, // of no quality that is known, and equally so
		{cfg.Quality.Profiles[1].Name, "WEB-DL.H.264", "BluRay.x264", false},
		{cfg.Quality.Profiles[1].Name, "WEB-DL.H.264", "1080p.WEB-DL.H.264", false},
		{cfg.Quality.Profiles[0].Name, "WEB-DL.H.264", "WEB-DL.H.265", true},
		{cfg.Quality.Profiles[0].Name, "1080p.H.264", "1080p.H.265", true},            // it says no source
		{cfg.Quality.Profiles[0].Name, "720p.WEB-DL.H.264", "720p.BluRay.x264", true}, // neither is listed
		{cfg.Quality.Profiles[0].Name, "720p.WEB-DL.H.264", "480p.WEB-DL.H.264", false},
		{cfg.Quality.Profiles[0].Name, "720p.WEB-DL.H.264", "1080p.WEB-DL.H.264", false},
		{"deleted", "1080p.WEB-DL.H.264", "1080p.WEB-DL.H.264", false},
	} {
		if got := s.KeepSameQuality(tc.profile, row(tc.a), row(tc.b)); got != tc.want || got != s.KeepSameQuality(tc.profile, row(tc.b), row(tc.a)) {
			t.Errorf("%s: %s and %s: %v", tc.profile, tc.a, tc.b, got)
		}
	}
}

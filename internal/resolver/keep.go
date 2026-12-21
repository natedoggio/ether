package resolver

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// SearchForKeep returns ranked torrents under the stored profile.
// An incomplete result can prove a match, never a definitive miss. Run only
// the primary search, without Play's live search, rescue or health checks.
// Private torrents are ranked as Play ranks them: privacy is recorded
// through Play's own marking and governs acquisition, not ranking.
func (s *Service) SearchForKeep(ctx context.Context, t *core.Title, profile string) ([]core.Release, error) {
	return s.searchForKeep(ctx, t, profile, nil)
}

// ReviewForKeep runs the same search and ranking pass once and also returns
// what it ruled out and why. It never asks a source more than SearchForKeep
// would, checks no cache and adds nothing.
func (s *Service) ReviewForKeep(ctx context.Context, t *core.Title, profile string) (core.KeepReview, error) {
	var review core.KeepReview
	rows, err := s.searchForKeep(ctx, t, profile, &review)
	review.Eligible = rows
	return review, err
}

// searchForKeep is SearchForKeep. With review it also traces the ranking
// pass and fills in the rest of the review; the eligible rows are the same.
func (s *Service) searchForKeep(ctx context.Context, t *core.Title, profile string, review *core.KeepReview) ([]core.Release, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	p, ok := core.FindProfile(s.qualityCfg().Profiles, profile)
	if !ok {
		return nil, ErrUnknownProfile
	}
	ctx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	ctx = core.WithIndexerPurpose(core.WithKeptBackground(core.WithoutOnDemandStreams(ctx)), core.IndexerPurposeKeep)
	ctx = core.WithTorrentOnlySearch(ctx)
	ctx, coverage := core.WithSearchCoverage(ctx)
	ctx, gather, _ := core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	req := core.ResolveRequest{Title: t}
	search := s.numberedRequest(ctx, s.searchRequest(ctx, t), true)
	if review != nil {
		// A review says a strict pin even when it returns early below.
		pin, ok := s.PinFor(t.Key)
		review.Strict = ok && !pin.Fallback
	}
	// Unknown numbering withholds the ranking whatever the sources answer,
	// so it spends none of their allowance.
	if coverage.MissingEvidence() {
		return nil, core.ErrSourceUnavailable
	}
	// A strict pin is the only candidate, so the sources are not asked.
	pin, hasPin := s.PinFor(t.Key)
	strict := hasPin && !pin.Fallback
	if review != nil {
		review.Strict = strict
	}
	var rows []core.Release
	var incomplete error
	indexerRows := 0
	if s.indexer != nil && !strict {
		rows, incomplete = s.indexer.Search(ctx, search)
		core.NotePrivate(ctx, rows)
		rows = s.normalizeSearchResults(search, s.stripNativeLocalFiles(rows))
		if review != nil {
			indexerRows = countIndexerTorrents(rows)
		}
		if incomplete == nil && !coverage.Incomplete() {
			s.finishSearch(ctx, search, rows, gather)
		}
	}
	if !strict {
		library, _, _, err := s.libraryCandidates(ctx, req, search, p, "", nil, true)
		if err != nil {
			return nil, err
		}
		for _, r := range library {
			rows = withRelease(rows, r)
		}
	}
	// The sources' verdict, before ranking notes refusals of its own.
	switch {
	case gather.Incomplete() || s.indexer == nil:
		incomplete = errors.Join(incomplete, core.ErrSourceUnavailable)
	case coverage.KeepPolicyOnly():
		// Sources that refuse Keep by a rule that never ends for Keep
		// leave the pass complete; the matcher records their kinds. Every
		// answer missed was such a refusal, so a fleet error is only that.
		incomplete = nil
	case coverage.Incomplete():
		incomplete = errors.Join(incomplete, core.ErrSourceUnavailable)
		if until, gapOnly := coverage.KeepGapUntil(); gapOnly {
			// Every missing answer can be asked again at a known time.
			incomplete = &core.KeepGapError{Until: until, Share: coverage.KeepShareOnly(), Err: incomplete}
		}
	}
	if hasPin {
		core.NotePrivate(ctx, []core.Release{pin.Release}) // a stored pin's privacy counts after a restart
	}
	if strict {
		rows = []core.Release{pin.Release}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Mixed sources, the local library and a strict pin can still supply
	// other protocols. Do not let them change the ranking or the snapshot.
	all := len(rows)
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool { return r.Protocol != core.ProtocolTorrent })
	var trace *Trace
	if review != nil {
		trace = &Trace{}
	}
	ranked, _, err := s.rankCandidatesWith(ctx, req, search, p, rows, trace, "", rankEnv{})
	if err != nil {
		return nil, err
	}
	// Unknown ranking inputs can change the relative order of the whole set.
	if coverage.MissingEvidence() {
		return nil, core.ErrSourceUnavailable
	}
	var out []core.Release
	var gated []core.KeepRuledOut
	for i := range ranked {
		r := ranked[i].rel
		if reason := s.keepGate(t.Key, &ranked[i]); reason != "" {
			if review != nil {
				gated = append(gated, core.KeepRuledOut{Release: r, Reason: reason})
			}
			continue
		}
		r.InfoHash = r.TorrentInfoHash()
		out = append(out, r)
	}
	if strict && len(out) == 0 {
		return nil, core.ErrSourceUnavailable
	}
	if review != nil {
		review.IndexerRows = indexerRows
		review.NonTorrents = all - len(rows)
		s.ruledOutForKeep(review, t, p, rows, ranked, gated, trace)
	}
	return out, incomplete
}

// countIndexerTorrents counts the torrents an indexer search returned,
// before library rows join them: attached and native local files are
// direct releases, never torrents, so they are not counted.
func countIndexerTorrents(rows []core.Release) int {
	n := 0
	for _, r := range rows {
		if r.Protocol == core.ProtocolTorrent && !r.GrantedLocalFile() {
			n++
		}
	}
	return n
}

// keepGate is why Keep would not take a ranked candidate, or "" when it
// would.
func (s *Service) keepGate(key core.RatingKey, c *candidate) core.KeepReason {
	r := c.rel
	switch {
	case c.identityWeak || c.identityConflict:
		return core.KeepIdentityUncertain
	case c.fallback:
		return core.KeepFallbackOnly
	case c.belowScore:
		return core.KeepBelowMinimumScore
	case c.audioUnverified:
		return core.KeepAudioUnverified
	case !c.langOK:
		return core.KeepLanguage
	case r.GrantedLocalFile() || r.ID == "":
		return core.KeepNotEligible
	case s.isBadRelease(r):
		return core.KeepMarkedBad
	case s.titleReleaseBlocked(key, r.ID):
		return core.KeepTitleBlocked
	case r.Target != nil && r.Target.PackID != "" && s.titleReleaseBlocked(key, r.Target.PackID):
		return core.KeepTitleBlocked
	case r.TorrentInfoHash() == "":
		// Keep never fetches a .torrent from a tracker, so a hashless row
		// cannot be matched against account inventory.
		return core.KeepNoInfoHash
	}
	return ""
}

// ruledOutForKeep lists the torrents the pass did not make eligible as the
// release console orders them: ranked candidates Keep would not take, in
// rank order, then the ranking's rejections by score. Ranking writes one
// trace row per torrent in order, and each candidate names its row, so a
// row is matched by its position, never by release ID. If the trace does
// not line up, the rejections are counted, not listed.
func (s *Service) ruledOutForKeep(review *core.KeepReview, t *core.Title, p core.QualityProfile, rows []core.Release, ranked []candidate, gated []core.KeepRuledOut, trace *Trace) {
	review.RuledOut = gated
	if len(trace.Candidates) != len(rows) {
		review.Unlisted = max(0, len(rows)-len(ranked))
		return
	}
	seen := make([]bool, len(rows))
	for _, c := range ranked {
		if c.trace >= 0 && c.trace < len(seen) {
			seen[c.trace] = true
		}
	}
	type refusal struct {
		row   core.KeepRuledOut
		score float64
	}
	var refused []refusal
	for i, ct := range trace.Candidates {
		if seen[i] {
			continue
		}
		reason := core.KeepNotEligible
		if ct.Rejected {
			reason = keepReason(ct.Reason)
		}
		pol := releasepolicy.Result{}
		if ct.Preferences != nil {
			pol = *ct.Preferences
		}
		score := ct.Score
		if sc, err := s.scoreRelease(rows[i], p, core.ClientCaps{}, t, pol, formatFacts{}); err == nil {
			score = float64(sc.total)
		}
		refused = append(refused, refusal{core.KeepRuledOut{Release: rows[i], Reason: reason}, score})
	}
	sort.SliceStable(refused, func(i, j int) bool { return refused[i].score > refused[j].score })
	for _, r := range refused {
		review.RuledOut = append(review.RuledOut, r.row)
	}
}

// keepReason is the code for a ranking rejection. Reasons are matched by
// their fixed text or prefix; the rest of the text, which can carry parsed
// titles or the owner's own terms, never leaves the server.
func keepReason(reason string) core.KeepReason {
	switch reason {
	case ReasonBelowProfileMinResolution:
		return core.KeepResolutionBelow
	case ReasonAboveProfileMaxResolution, ReasonAboveClientMaxResolution:
		return core.KeepResolutionAbove
	case "quality excluded by imported profile", "profile requires 3D", reasonDolbyVision, reasonHDR,
		"video codec unsupported by client", ReasonNeedsVideoTranscode, "3D copies require Play Version":
		return core.KeepQualityExcluded
	case "size too small for runtime", "size too large for runtime":
		return core.KeepSize
	case "cam not allowed", "screener not allowed":
		return core.KeepCamScreener
	case "blocked hardcoded subtitles":
		return core.KeepHardcodedSubs
	case "passworded":
		return core.KeepPassworded
	case "sample":
		return core.KeepSample
	case core.ReasonNotMediaFile, ReasonNotAVideoFile:
		return core.KeepNotMedia
	case releasepolicy.PostedBeforeScreening, releasepolicy.PostedBeforeHomeRelease:
		return core.KeepPostedEarly
	case "Blocked for this title by the owner":
		return core.KeepTitleBlocked
	case "air date mismatch", "rejected: air date mismatch":
		return core.KeepAirDate
	case "year mismatch", "series year mismatch":
		return core.KeepYearMismatch
	case "season/episode mismatch", "season/episode mismatch: crosswalk", "episode release for a movie request", "season pack (skipped in v1)":
		return core.KeepEpisodeMismatch
	}
	for _, p := range []struct {
		prefix string
		code   core.KeepReason
	}{
		{"marked bad", core.KeepMarkedBad},
		{"blocked custom format: ", core.KeepBlockedFormat},
		{"release preference: ", core.KeepReleasePreference},
		{"blocked term: ", core.KeepBlockedTermGroup},
		{"blocked group: ", core.KeepBlockedTermGroup},
		{"audio language absent: ", core.KeepAudioLanguage},
		{"audio language unverified: ", core.KeepAudioUnverified},
		{"audio is not in the profile's language", core.KeepAudioLanguage},
		{"Runtime ", core.KeepRuntime},
		{"Best available — below this profile's minimum", core.KeepBelowMinimumScore},
		{"Best available — below this profile's preferred quality", core.KeepFallbackOnly},
	} {
		if strings.HasPrefix(reason, p.prefix) {
			return p.code
		}
	}
	if titleMismatchReason(reason) {
		return core.KeepTitleMismatch
	}
	return core.KeepNotEligible
}

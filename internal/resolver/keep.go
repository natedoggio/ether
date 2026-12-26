package resolver

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/vault"
)

// SearchForKeep returns the releases Keep can get for a version of t, torrents and, where
// there are Usenet providers, NZBs (keepTakes), ranked together under the stored profile.
// An incomplete result can prove a match, never a definitive miss. Run only
// the primary search, without Play's live search, rescue or health checks.
// Private torrents are ranked as Play ranks them: privacy is recorded
// through Play's own marking and governs acquisition, not ranking.
func (s *Service) SearchForKeep(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
	return s.searchForKeep(ctx, t, as, nil)
}

// ReviewForKeep runs the same search and ranking pass once and also returns
// what it ruled out and why. It never asks a source more than SearchForKeep
// would, checks no cache and adds nothing.
func (s *Service) ReviewForKeep(ctx context.Context, t *core.Title, as core.KeepAsker) (core.KeepReview, error) {
	var review core.KeepReview
	rows, err := s.searchForKeep(ctx, t, as, &review)
	review.Eligible = rows
	return review, err
}

// searchForKeep is SearchForKeep. With review it also traces the ranking
// pass and fills in the rest of the review; the eligible rows are the same.
func (s *Service) searchForKeep(ctx context.Context, t *core.Title, as core.KeepAsker, review *core.KeepReview) ([]core.Release, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	if _, ok := core.FindProfile(s.qualityCfg().Profiles, as.Profile); !ok {
		return nil, ErrUnknownProfile
	}
	ctx = keepLane(ctx)
	ctx, coverage := core.WithSearchCoverage(ctx)
	ctx, gather, _ := core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	ranked, err := s.rankForKeep(ctx, t, as, review, s.normalizeSearchResults, nil, func(ctx context.Context, search core.SearchRequest) ([]core.Release, func() error) {
		rows, answers, incomplete := s.askForTitle(ctx, search, coverage, gather)
		return rows, func() error { return s.keepVerdict(coverage, gather, answers, incomplete) }
	})
	return ranked, s.unjudged(coverage, err)
}

// unjudged is err of a search, by what coverage says of the title: that the catalogue did
// not say which film the releases are of is nothing found for now.
func (s *Service) unjudged(coverage *core.SearchCoverage, err error) error {
	if errors.Is(err, core.ErrKeepUnranked) && coverage.Unjudged() && !coverage.MissingEvidence() {
		return &core.KeepGapError{Until: s.now().Add(nobodyFor), Err: core.ErrSourceUnavailable}
	}
	return err
}

// askForTitle asks the sources for a title, and has its rows as they are ranked. ctx
// carries coverage and gather. A whole answer is one for Play too.
func (s *Service) askForTitle(ctx context.Context, search core.SearchRequest, coverage *core.SearchCoverage, gather *core.SearchGather) (rows []core.Release, answers *core.SourceAnswers, incomplete error) {
	if s.indexer != nil {
		rows, answers, incomplete = s.askInTime(ctx, search)
		rows = s.normalizeSearchResults(search, rows)
		// One source's answer is not the title's.
		if incomplete == nil && !coverage.Incomplete() && !core.OnlyOneIndexer(ctx) {
			s.finishSearch(ctx, search, rows, gather)
		}
	}
	return rows, answers, incomplete
}

const (
	// keepSearchTime is what the sources of one Keep search have.
	keepSearchTime = 30 * time.Second
	// nobodyFor is when to ask again if no source answered, and none says when: it can
	// be the way to all of them.
	nobodyFor = 30 * time.Minute
)

// askInTime is askForKeep within the time that the sources have, with what became of each.
// One that has not answered by then has failed (core.ErrSearchCeiling), and what the others
// have is ranked without hurry.
func (s *Service) askInTime(ctx context.Context, search core.SearchRequest) ([]core.Release, *core.SourceAnswers, error) {
	asked, answers := core.WithSourceAnswers(ctx)
	asked, stop := context.WithTimeoutCause(asked, keepSearchTime, core.ErrSearchCeiling)
	defer stop()
	rows, err := s.askForKeep(asked, search)
	if asked.Err() != nil {
		core.NoteSearchIncomplete(ctx)
		err = errors.Join(err, core.ErrSourceUnavailable)
	}
	core.NoteSourceAnswers(ctx, answers)
	return rows, answers, err
}

// keepLane marks work Keep does for itself: it waits behind anyone playing,
// opens no on-demand stream and pays from Keep's own share.
func keepLane(ctx context.Context) context.Context {
	return core.WithIndexerPurpose(core.WithKeptBackground(core.WithoutOnDemandStreams(ctx)), core.IndexerPurposeKeep)
}

// askForKeep sends search to the indexers and returns their rows as they came.
// A source that refuses Keep for good is no gap in a search of all of them, but
// when it is the only one asked nobody has answered.
func (s *Service) askForKeep(ctx context.Context, search core.SearchRequest) ([]core.Release, error) {
	usenet := s.keepsNZBs()
	if !usenet {
		ctx = core.WithTorrentOnlySearch(ctx)
	}
	rows, err := s.indexer.Search(ctx, search)
	core.NotePrivate(ctx, rows)
	if core.OnlyOneIndexer(ctx) && core.SearchCoverageFrom(ctx).KeepPolicyOnly() {
		core.NoteSearchIncomplete(ctx)
	}
	rows = s.stripNativeLocalFiles(rows)
	if usenet {
		// A pick and its candidate say so before anything is downloaded.
		rows = slices.Clone(rows)
		for i := range rows {
			r := &rows[i]
			r.Private = r.Private || r.Protocol == core.ProtocolUsenet && (s.keepPrivate == nil || s.keepPrivate(ctx, *r))
		}
	}
	return rows, err
}

// keepVerdict is why the sources' answer is not complete, nil when it is, with the first
// known time one that is missing can be asked, whatever else is missing. incomplete is the
// fleet's own error, and answers what became of each source.
func (s *Service) keepVerdict(coverage *core.SearchCoverage, gather *core.SearchGather, answers *core.SourceAnswers, incomplete error) error {
	switch {
	case gather.Incomplete() || s.indexer == nil:
	case coverage.KeepPolicyOnly():
		// Sources that refuse Keep by a rule that never ends for Keep
		// leave the pass complete; the matcher records their kinds. Every
		// answer missed was such a refusal, so a fleet error is only that.
		return nil
	case !coverage.Incomplete():
		return incomplete
	}
	err := errors.Join(incomplete, core.ErrSourceUnavailable)
	if answers == nil {
		return err
	}
	at, near := answers.Again()
	nobody := answers.Noted() && !answers.Answered()
	if at.IsZero() && nobody {
		at = s.now().Add(nobodyFor)
	}
	if at.IsZero() {
		return err
	}
	return &core.KeepGapError{Until: at, Near: near, Nobody: nobody, Err: err}
}

// rankForKeep ranks for a version of t, by the stored profile, what ask gives for its
// request together with what the library has, and returns the rows Keep would
// take, best first. ctx carries keepLane's marks and a coverage record of t's
// own. normalize prepares the library's rows, normalizeSearchResults or
// normalizedRows; nil leaves them out. said has releases that somebody offers t, with
// what their source says beside the name, by their names: a library's row or a strict pin of
// one is judged with that too (withSaid). ask returns rows prepared the same way and, for after the
// library was read, the sources' verdict. It is not called while a strict pin
// chooses t's release or while t's numbering is not known.
func (s *Service) rankForKeep(ctx context.Context, t *core.Title, as core.KeepAsker, review *core.KeepReview, normalize func(core.SearchRequest, []core.Release) []core.Release, said offers, ask func(context.Context, core.SearchRequest) ([]core.Release, func() error)) ([]core.Release, error) {
	p, ok := core.FindProfile(s.qualityCfg().Profiles, as.Profile)
	if !ok {
		return nil, ErrUnknownProfile
	}
	coverage := core.SearchCoverageFrom(ctx)
	req := core.ResolveRequest{Title: t}
	search := s.numberedRequest(ctx, s.searchRequest(ctx, t), true)
	search.Sources = s.keepSources(p, as.Version)
	if review != nil {
		// A review says a strict pin even when it returns early below.
		_, review.Strict = s.strictPinFor(t.Key)
	}
	// Unknown numbering withholds the ranking whatever the sources answer,
	// so it spends none of their allowance.
	if coverage.MissingEvidence() {
		return nil, core.ErrKeepUnranked
	}
	// A strict pin is the only candidate, so the sources are not asked.
	pin, hasPin := s.PinFor(t.Key)
	_, strict := s.strictPinFor(t.Key)
	if review != nil {
		review.Strict = strict
	}
	var rows []core.Release
	verdict := func() error { return s.keepVerdict(coverage, core.SearchGatherFrom(ctx), nil, nil) }
	indexerRows := 0
	if !strict {
		rows, verdict = ask(ctx, search)
		if review != nil {
			indexerRows = s.countIndexerRows(rows)
		}
		if normalize != nil {
			library, _ := s.libraryReleases(ctx, req, search)
			for _, r := range normalize(search, library) {
				rows = withRelease(rows, s.withSaid(r, said))
			}
		}
	}
	// The sources' verdict, before ranking notes refusals of its own.
	incomplete := verdict()
	if hasPin {
		core.NotePrivate(ctx, []core.Release{pin.Release}) // a stored pin's privacy counts after a restart
	}
	if strict {
		rows = []core.Release{s.withSaid(pin.Release, said)}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Mixed sources, the local library and a strict pin can still supply
	// other protocols. Do not let them change the ranking or the snapshot.
	all := len(rows)
	usenet := s.keepsNZBs()
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool { return !keepTakes(r, usenet) })
	var trace *Trace
	if review != nil {
		trace = &Trace{}
	}
	ranked, _, err := s.rankCandidatesWith(ctx, req, search, p, rows, trace, "", rankEnv{homeSince: core.HomeSince(ctx), anySource: strict, version: as.Version})
	if err != nil {
		return nil, err
	}
	// Unknown ranking inputs can change the relative order of the whole set.
	if coverage.MissingEvidence() {
		return nil, core.ErrKeepUnranked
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
		if r.Protocol == core.ProtocolTorrent {
			r.InfoHash = r.TorrentInfoHash()
		}
		out = append(out, r)
		if review != nil {
			review.Steps = append(review.Steps, stepInOrder(p, r, ranked[i].keys.height, ranked[i].policy.Fallback))
		}
	}
	if len(out) == 0 && (strict || coverage.Unjudged()) {
		return nil, core.ErrKeepUnranked
	}
	if review != nil {
		review.IndexerRows, review.Ranked = indexerRows, !strict
		if !usenet { // else NZBs are listed, and the rest is nothing Keep could get
			review.NonTorrents = all - len(rows)
		}
		s.ruledOutForKeep(review, t, p, rows, ranked, gated, trace)
	}
	return out, incomplete
}

// withSaid is r, another source's row or a stored one, with what the source that offers the
// release says of it beside its name: when it was posted, whose it is, its languages, and how
// an NZB is asked for. An owner's own match of a file says better whose it is.
func (s *Service) withSaid(r core.Release, said offers) core.Release {
	from, ok := said[s.offerName(r)]
	usenet := r.Protocol == core.ProtocolUsenet
	if !ok || usenet && vault.KeyOf(r) != "" { // a stored NZB is the library's own
		return r
	}
	if usenet {
		r.GUID, r.NZBURL = from.GUID, from.NZBURL // a pinned one can have a key in them
	}
	r.Private = r.Private || from.Private
	if from.TitleIDs != (core.IDs{}) && !r.OwnerMatch {
		r.TitleIDs, r.TitleIDsEchoed = from.TitleIDs, from.TitleIDsEchoed
	}
	if !from.PubDate.IsZero() {
		r.PubDate = from.PubDate
	}
	if !from.UsenetDate.IsZero() {
		r.UsenetDate = from.UsenetDate
	}
	if from.SourceLanguage != "" {
		r.SourceLanguage = from.SourceLanguage
	}
	r = parsedRow(r)
	r.Info.Languages = releaseparse.MergeStatedAudio(r.Info, parsedRow(from).Info.Languages)
	return r
}

// keepsNZBs reports whether Keep can get copies from Usenet here now.
func (s *Service) keepsNZBs() bool { return s.keepUsenet != nil && s.keepUsenet() }

// keepTakes reports whether Keep ranks releases of r's protocol.
func keepTakes(r core.Release, usenet bool) bool {
	return r.Protocol == core.ProtocolTorrent || usenet && r.Protocol == core.ProtocolUsenet
}

// playStarts counts the plays a source is being looked for.
type playStarts struct {
	now  atomic.Int32
	last atomic.Int64 // when the last search ended, in nanoseconds
}

func (p *playStarts) begin(now func() time.Time) (end func()) {
	p.now.Add(1)
	return func() {
		p.last.Store(now().UnixNano())
		p.now.Add(-1)
	}
}

// playOpens is how long after its source was found a play can take to count as
// one that runs.
const playOpens = 10 * time.Second

// PlayStarts reports whether somebody pressed Play here and does not watch yet.
func (s *Service) PlayStarts() bool {
	return s.plays.now.Load() > 0 || s.now().Sub(time.Unix(0, s.plays.last.Load())) < playOpens
}

// KeepSameQuality reports whether the stored profile holds a and b for the same quality
// (stepInOrder), by their names alone: what a search knows besides, as what a probe
// found in a file, is not asked here. Two whose names do not say theirs are the same if they say as much: the
// one does not wait for the other (match.next). A kept copy is compared with neither.
func (s *Service) KeepSameQuality(profile string, a, b core.Release) bool {
	s.cfgMu.RLock()
	p, ok := core.FindProfile(s.quality.Profiles, profile)
	policy, rcfg := s.keepFallbacks[p.Name], s.rcfg
	s.cfgMu.RUnlock()
	if !ok {
		return false
	}
	_, x, _ := keepStep(p, a, false)
	_, y, _ := keepStep(p, b, false)
	step := func(r core.Release, height int) int {
		rules := 0
		if policy != nil {
			rules = policy.Evaluate(r, releasepolicy.Context{}).Fallback
		}
		return stepInOrder(p, r, height, fallsBack(rules, releaseparse.HardSubbed(r.Name), rcfg))
	}
	return step(a, x) == step(b, y)
}

// KeepWithinLimits reports whether a release an add recorded still meets the
// stored profile's size and quality limits, by the rules that rank a search
// row, and may come to that version at all. The other rules were asked when the release was chosen. An add records
// the release's name and size, not its indexer nor what that said about it,
// so what depends on its source and resolution, the size limits, the lower
// quality limit and the listed qualities, is asked only of a name that says
// both; the quality limits only while no indexer keeps its own order (such
// rows are not held to them).
func (s *Service) KeepWithinLimits(t *core.Title, as core.KeepAsker, rel core.Release) (bool, error) {
	p, ok := core.FindProfile(s.qualityCfg().Profiles, as.Profile)
	if !ok {
		return false, ErrUnknownProfile
	}
	if !s.keepSources(p, as.Version).Takes(rel.Protocol) {
		return false, nil // it is there no more, so the setting of today decides
	}
	rel.Info = releaseparse.Parse(rel.Name)
	named := rel.Info.Source != core.SourceUnknown && rel.Info.ResolutionTier() > 0
	if !named || rel.Target != nil && rel.Target.PackID != "" {
		rel.Size = 0 // not asked: its limits are unknown, or it is the whole pack's
	}
	s.cfgMu.RLock()
	ordered := len(s.indexerAddonOrder) > 0
	s.cfgMu.RUnlock()
	below := named && !ordered && belowPreferredQuality(rel.Info, p)
	return !below && rejectPolicy(rel, t, p, core.ClientCaps{}, false, false) == "", nil
}

// RankHeldForKeep ranks held torrents for a version of t under the stored profile, by
// SearchForKeep's rules, and returns those Keep would take, best first. Which indexer
// they once came from does not count, only whether the version takes torrents. A held
// release may come as it was matched for another episode: it is judged as the
// whole torrent (askedAsPack). Each row gets t's own target and release ID, and
// a strict pin leaves only the pinned torrent. It asks no source and fetches
// nothing: where a fact is not stored, it returns an error and the search
// decides.
func (s *Service) RankHeldForKeep(ctx context.Context, t *core.Title, as core.KeepAsker, held []core.Release) ([]core.Release, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	p, ok := core.FindProfile(s.qualityCfg().Profiles, as.Profile)
	if !ok {
		return nil, ErrUnknownProfile
	}
	if !slices.ContainsFunc(held, func(r core.Release) bool { return !s.KeptRefused(t.Key, r, time.Time{}) }) {
		return nil, nil // whatever else is unknown
	}
	if usesPluginRanking(p) {
		return nil, core.ErrSourceUnavailable // plugins may ask the network
	}
	ctx = core.WithIndexerPurpose(core.WithKeptBackground(core.WithoutOnDemandStreams(ctx)), core.IndexerPurposeKeep)
	ctx = core.WithLocalResponse(ctx)
	ctx, coverage := core.WithSearchCoverage(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	req := core.ResolveRequest{Title: t}
	search := s.numberedRequest(ctx, s.searchRequest(ctx, t), true)
	core.NotePrivate(ctx, held)
	held = slices.Clone(held)
	for i := range held {
		held[i] = askedAsPack(held[i])
		held[i].Info = core.ReleaseInfo{} // it can say the one episode's file; the name is read again
	}
	var rows []core.Release
	if pin, ok := s.strictPinFor(t.Key); ok {
		core.NotePrivate(ctx, []core.Release{pin.Release})
		hash := pin.Release.TorrentInfoHash()
		if hash != "" && slices.ContainsFunc(held, func(r core.Release) bool { return r.TorrentInfoHash() == hash }) {
			rows = []core.Release{pin.Release}
		}
	} else {
		rows = s.normalizeSearchResults(search, held)
	}
	sources := s.keepSources(p, as.Version)
	rows = slices.DeleteFunc(rows, func(r core.Release) bool {
		return r.Protocol != core.ProtocolTorrent || !sources.Takes(r.Protocol) || s.KeptRefused(t.Key, r, time.Time{})
	})
	ranked, _, err := s.rankCandidatesWith(ctx, req, search, p, rows, nil, "", rankEnv{anySource: true})
	if err != nil {
		return nil, err
	}
	if coverage.MissingEvidence() || coverage.Incomplete() {
		return nil, core.ErrSourceUnavailable // to judge them
	}
	var out []core.Release
	for i := range ranked {
		if s.keepGate(t.Key, &ranked[i]) == "" {
			r := ranked[i].rel
			r.InfoHash = r.TorrentInfoHash()
			out = append(out, r)
		}
	}
	return out, ctx.Err()
}

// countIndexerRows counts the releases an indexer search returned that Keep
// ranks, before library rows join them: attached and native local files are
// direct releases, so they are not counted.
func (s *Service) countIndexerRows(rows []core.Release) int {
	n, usenet := 0, s.keepsNZBs()
	for _, r := range rows {
		if keepTakes(r, usenet) && !r.GrantedLocalFile() {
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
	case s.KeptRefused(key, r, time.Time{}):
		return core.KeepTitleBlocked
	case r.Protocol == core.ProtocolTorrent && r.TorrentInfoHash() == "":
		// Keep never fetches a .torrent from a tracker, so a hashless row
		// cannot be matched against account inventory.
		return core.KeepNoInfoHash
	case r.Protocol == core.ProtocolUsenet && vault.KeyOf(r) == "" && (s.keepMayFetch == nil || !s.keepMayFetch(r)):
		// Neither stored nor from an indexer that Keep may download from.
		return core.KeepNotEligible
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
	case ReasonSourceNotAllowed:
		return core.KeepSourceNotAllowed
	case "blocked hardcoded subtitles":
		return core.KeepHardcodedSubs
	case "passworded":
		return core.KeepPassworded
	case "sample":
		return core.KeepSample
	case core.ReasonNotMediaFile, ReasonNotAVideoFile:
		return core.KeepNotMedia
	case releasepolicy.PostedBeforeScreening, releasepolicy.PostedBeforeHomeRelease, releasepolicy.PostedBeforeEpisode:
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

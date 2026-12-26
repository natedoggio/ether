package resolver

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A kept title the Kept page calls Ready plays its kept copy without a
// search. The record (Options.KeptCopies) is a hint, never the authority:
// what it claims is checked again here against what Play holds or reads
// anyway (pins, live credentials, the vault entry and its frame, the
// provider's own answer). Any doubt falls through to the ordinary Play
// with nothing written to Keep and the trace as it was.

// keptFall is why a kept title played the ordinary way.
type keptFall int

const (
	keptPinned     keptFall = iota // the owner pinned a release
	keptPlaying                    // a prepared or already-playing copy wins
	keptLocal                      // a local file or its admission wins
	keptProfile                    // the request's profile is not the keep's
	keptAccount                    // no covering route on a live credential
	keptRenumbered                 // the copy was bound for another episode than this key is now
	keptProof                      // the vault entry or frame does not prove it
	keptShowChoice                 // the viewer's series choice does not take it
	keptAccess                     // this viewer may not play the title here
	keptRank                       // ranking turned it away
	keptGateFail                   // admission (marks, audio, device) refused it
	keptCutoff                     // an automatic choice below the cutoff, or another profile's version in doubt (sure)
	keptOpen                       // no recorded item could be opened
	keptFalls
)

var keptFallNames = [keptFalls]string{"pinned", "playing", "local", "profile", "account", "renumbered", "proof", "show-choice", "access", "rank", "gate", "cutoff", "open"}

// keptIdentity counts an open refused by the identity or executable check.
const keptIdentity = "identity"

// keptUnusable is a kept NZB whose file is broken, or is no video after all.
const keptUnusable = "unusable"

// keptNoted classifies every outcome of a kept open (debrid.HeldOpenReasons,
// keptIdentity and keptUnusable): true when it says something about the recorded copy
// itself (not there, not as recorded, not usable, not this title's, or
// refused by the account), so a failed open leaves a note on the binding
// revision. Time, an unsupported kind, the account's key and anything else
// unavailable (a pause or breaker, a registered removal, a provider error)
// say nothing about the copy and leave none.
var keptNoted = map[string]bool{
	"gone": true, "file-missing": true, "other-item": true, "not-ready": true, "not-selected": true, "ambiguous": true,
	"not-chosen": true, "wrong-file": true, "refused": true, "link": true, keptIdentity: true, keptUnusable: true,
	"time": false, "unsupported": false, "auth": false, "unavailable": false,
}

// keptStats are the stage's measures since start: counters only, nothing
// on the path waits on them.
type keptStats struct {
	misses, hits, served, opens atomic.Int64
	fell                        [keptFalls]atomic.Int64
	openFailed                  map[string]*atomic.Int64 // by keptNoted; fixed at New
}

func newKeptOpenCounters() map[string]*atomic.Int64 {
	out := map[string]*atomic.Int64{}
	for r := range keptNoted {
		out[r] = &atomic.Int64{}
	}
	return out
}

// KeptPlayStatus reports the kept-copy stage's measures on this node.
func (s *Service) KeptPlayStatus() map[string]any {
	k := &s.kept
	fell := make(map[string]int64, keptFalls)
	for i, name := range keptFallNames {
		fell[name] = k.fell[i].Load()
	}
	failed := make(map[string]int64, len(k.openFailed))
	for name, n := range k.openFailed {
		failed[name] = n.Load()
	}
	return map[string]any{"hit": k.hits.Load(), "miss": k.misses.Load(), "served": k.served.Load(),
		"fellThrough": fell, "opens": k.opens.Load(), "openFailed": failed}
}

// keptRequest is what the Play around the stage knows.
type keptRequest struct {
	warming, excluded, forgotten, routed bool
	playing                              bool // a prepared source or an already-playing copy
	local                                bool // local files, or their admission still running
	// showFits reports whether a release fits the viewer's saved series
	// choice; nil without one.
	showFits func(core.Release) bool
	saved    savedChoices // the pin and title choice; a show choice is judged by showFits
}

// showChoiceFits is the library exit's rule for a saved series choice: a
// release plays when it matches the choice's profile. Nil without one.
func (s *Service) showChoiceFits(ctx context.Context, vc *ViewerChoice) func(core.Release) bool {
	if vc == nil {
		return nil
	}
	return func(rel core.Release) bool { return s.profileMatchesRelease(ctx, vc.Profile, rel) }
}

// keptEligible is autoFastStart and knownCopyOnly, the rule the other
// exits that start from a known copy share, for a fresh foreground play:
// no recovery, warm-up, background or speculative work, exclusion or
// failover, continuation of an earlier pass, version offer or Usenet
// routing. A viewer's audio wish is judged on the copy (ranking and the
// gate), not refused here.
func keptEligible(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, k keptRequest, trace *Trace) bool {
	if req.Title == nil || req.RecoveryMaxHeight > 0 || k.warming || k.excluded || k.forgotten || k.routed ||
		!autoFastStart(ctx, req, trace, k.saved) || !knownCopyOnly(ctx, req, profile) {
		return false
	}
	if core.IndexerPurpose(ctx) == core.IndexerPurposeDetail || core.IsSpeculative(ctx) ||
		core.IsBackgroundCheck(ctx) || core.IsBackgroundAnalysis(ctx) {
		return false
	}
	previous, final := core.ValidationPass(ctx)
	return previous == nil && !final && core.PlaybackVersionOffer(ctx, req.Prefer).ID == ""
}

// resolveKept plays a kept copy of the title, or returns nil to let the
// ordinary Play run. A copy that does not open changes nothing for it: the
// torrent may be on another account, or be added again, and the ordinary Play
// finds that out as it does for any other release.
func (s *Service) resolveKept(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, profile core.QualityProfile, k keptRequest, trace *Trace) *core.Resolution {
	if s.keptCopies == nil || s.fetchHeld == nil || !keptEligible(ctx, req, profile, k, trace) {
		return nil
	}
	copies := s.keptCopies(req.Title.Key, nil)
	if len(copies) == 0 {
		s.kept.misses.Add(1)
		return nil
	}
	s.kept.hits.Add(1)
	defer core.SourceSelectionStage(ctx, "kept_copy")()
	stage := keptStage{s: s, req: req, sreq: sreq, profile: profile, k: k, trace: trace}
	res, fall := stage.play(ctx, copies)
	if stage.renumbered && s.keptRenumbered != nil {
		s.keptRenumbered(req.Title.Key)
	}
	if res != nil {
		s.kept.served.Add(1)
		return res
	}
	s.kept.fell[fall].Add(1)
	return nil
}

// boundContents are the info hashes of the torrents, and the keys of the NZBs, that a
// film is kept with in its versions, each of them whether it plays or not, as long as the
// film's dates can refuse it: until its home release, or in its first weeks in cinemas
// without one. They are ranked without those dates, however Play comes to them. What feeds
// bring to the availability check is not (feedEvaluation): a film is not out for being
// kept. Later the library's copy passes like any other.
func (s *Service) boundContents(t *core.Title) []string {
	if s.keptContents == nil || t == nil || t.Type != core.TypeMovie {
		return nil
	}
	if p := releasepolicy.MoviePublicationFor(t, s.now()); !p.HomeReleasePending && !p.AwaitingHomeDate {
		return nil
	}
	return s.keptContents(t.Key)
}

// pinnedTo reports whether the owner pinned rel for t, also as another source lists it.
func (s *Service) pinnedTo(t *core.Title, rel core.Release) bool {
	pin, ok := s.PinFor(t.Key)
	return ok && (sameConsoleSource(pin.Release, rel) || isContent(rel, pin.Release.TorrentInfoHash()) || isContent(rel, pin.Release.ContentID))
}

// KeptWith reports whether t is kept with rel now, a torrent or an NZB, in whatever
// version.
func (s *Service) KeptWith(t *core.Title, rel core.Release) bool {
	return s.keptContents != nil && t != nil && isContentOf(rel, s.keptContents(t.Key))
}

// isContentOf reports whether rel is one of these (isContent).
func isContentOf(rel core.Release, contents []string) bool {
	return slices.ContainsFunc(contents, func(c string) bool { return isContent(rel, c) })
}

// isContent reports whether rel is the torrent with this info hash, or the NZB with
// this key.
func isContent(rel core.Release, content string) bool {
	return content != "" && (strings.EqualFold(rel.TorrentInfoHash(), content) || rel.ContentID == content || string(vault.KeyOf(rel)) == content)
}

// keptStage is one play's turn at the copies its title is kept with.
type keptStage struct {
	s       *Service
	req     core.ResolveRequest
	sreq    core.SearchRequest
	profile core.QualityProfile
	k       keptRequest
	trace   *Trace

	opening    time.Time  // when the first open began: all of them share its time (until)
	opened     []keptFile // each one that was asked for
	renumbered bool       // a copy is another episode's
}

// keptTry is a kept copy that this play may open.
type keptTry struct {
	ctx    context.Context
	req    core.ResolveRequest
	held   keep.Held
	routes []keep.HeldRoute
	ranked []candidate // the copy, ranked alone
	trace  Trace       // which replaces the play's only when the copy plays
}

// play plays one of the copies, those of the title's versions, the first one first, or
// says why the first that was asked did not play. The play's profile decides: first come
// the versions that are kept with it, and of these one that a person picked. When none of
// them plays, a title in several versions has the best copy of the others that is beyond
// doubt (sure). For all else a search decides, which has these copies among its results.
// A file that two versions share is opened once.
func (p *keptStage) play(ctx context.Context, copies []keep.Held) (*core.Resolution, keptFall) {
	if _, pinned := p.s.PinFor(p.req.Title.Key); pinned {
		return nil, keptPinned
	}
	if p.k.playing {
		return nil, keptPlaying
	}
	if p.k.local {
		return nil, keptLocal
	}
	copies = slices.DeleteFunc(copies, func(h keep.Held) bool {
		return h.TitleKey != p.req.Title.Key || h.Profile != p.profile.Name && !h.Several
	})
	turn := func(h keep.Held) int {
		switch {
		case h.Profile != p.profile.Name:
			return 2
		case h.BoundBy != keep.BoundByPick:
			return 1
		}
		return 0
	}
	slices.SortStableFunc(copies, func(a, b keep.Held) int { return turn(a) - turn(b) })
	fall, first := keptProfile, true
	fell := func(why keptFall) {
		if first {
			fall, first = why, false
		}
		p.renumbered = p.renumbered || why == keptRenumbered
	}
	var others []keptTry
	for _, held := range copies {
		if p.done(ctx, held) {
			continue
		}
		try, why, ok := p.judge(ctx, held)
		switch other := turn(held) == 2; {
		case !ok:
			fell(why)
		case other && !p.sure(try):
			fell(keptCutoff)
		case other:
			others = append(others, try)
		case held.BoundBy != keep.BoundByPick && !p.s.keptGoodEnough(try.ranked[0], p.profile, held):
			fell(keptCutoff)
		default:
			if res := p.open(try); res != nil {
				return res, 0
			}
			fell(keptOpen)
		}
	}
	slices.SortStableFunc(others, func(a, b keptTry) int {
		return store.BoolInt(compareCandidates(b.ranked[0], a.ranked[0])) - store.BoolInt(compareCandidates(a.ranked[0], b.ranked[0]))
	})
	for _, try := range others {
		if p.done(ctx, try.held) {
			continue
		}
		if res := p.open(try); res != nil {
			return res, 0
		}
		fell(keptOpen)
	}
	return nil, fall
}

// done reports that there is nothing to open the copy for: this play did already, for
// another version, or the opens before left no time for it.
func (p *keptStage) done(ctx context.Context, held keep.Held) bool {
	return slices.Contains(p.opened, keptFileOf(held)) || !p.opening.IsZero() && !time.Now().Before(p.until(ctx, held))
}

// sure reports whether a copy that is kept with another profile will do without a search:
// it has the best quality that the play can have, the play does not ask for a size, and
// the device gets the picture as it is, within every limit. A copy without the preferred
// language, or one that was slow when it played, leaves a doubt, and so does what is not
// known.
func (p *keptStage) sure(try keptTry) bool {
	client, c := try.req.Client, try.ranked[0]
	selection, asked := core.PlaybackSourceDecision(try.ctx)
	o := selection.Options
	if !asked || client.NoDeviceFit || len(client.VideoCodecs) == 0 || client.PreferredSourceHeight > 0 || o.AllowStreamSizeLimit && (o.MaxWidth > 0 || o.MaxHeight > 0) ||
		!c.knownVideoCopy() || !bestWithinHeight(c, p.profile) || c.audioKnownWrong || c.playbackSlowness > 0 {
		return false
	}
	_, remote := p.s.transcodeSettingsFor(client)
	caps := client // all its limits, for the picture is to be copied
	if h := caps.DeviceMaxHeight; caps.DeviceMaxHeightCaptured && h > 0 && (caps.MaxHeight == 0 || h < caps.MaxHeight) {
		caps.MaxHeight = h
	}
	file := c.rel // the one of the title alone
	file.Size, file.Info.FullSeason, file.Info.Episodes = try.held.FileSize, false, nil
	if penalty, _, _ := releaseDevicePenalties(file, try.req.Title, caps, remote, c.media, c.videoProbed, false, nil, &o); penalty != 0 {
		return false
	}
	if selection.Decide != nil && c.videoProbed {
		if d := selection.Decide(c.media, &core.Resolution{Release: c.rel, Title: try.req.Title.Key}); d.EncodesVideo(c.media) {
			return false
		}
	}
	if !client.Remote {
		remote = 0
	}
	// A rule of the household has lowered the client's (applyRuleLimits).
	for _, limit := range []int{client.MaxBitrateKbps, client.UploadBudgetCapKbps, o.MaxBitrateKbps, remote} {
		if limit > 0 && sourceBandwidthFit(file, core.ClientCaps{MaxBitrateKbps: limit}, try.req.Title) <= 0 {
			return false
		}
	}
	return true
}

// keptFile is a kept file as it is stored: the same one can serve several versions.
type keptFile struct{ protocol, content, vaultKey, path string }

func keptFileOf(h keep.Held) keptFile {
	return keptFile{h.Protocol, strings.ToLower(h.InfoHash), h.VaultKey, h.FilePath}
}

// judge ranks a copy alone under this viewer's own profile and admits it as any release
// that is ready. How good its quality has to be is for the caller to say.
func (p *keptStage) judge(ctx context.Context, held keep.Held) (try keptTry, why keptFall, ok bool) {
	s, req, sreq, profile := p.s, p.req, p.sreq, p.profile
	routes := s.liveKeptRoutes(held.Routes)
	if len(routes) == 0 {
		return try, keptAccount, false
	}
	// This key can be another episode's since: the file still fits the number,
	// and only the id tells. Keep moves the copy after it (keep.Follower).
	if held.Story.Other(keep.StoryOf(req.Title)) {
		return try, keptRenumbered, false
	}
	number, renumbered := core.EpisodeNumber{Season: req.Title.Season, Episode: req.Title.Episode}, false
	req, sreq, renumbered = s.keptNumber(req, sreq, held.Story)
	rel, ok := s.keptRelease(ctx, sreq, held)
	if !ok {
		return try, keptProof, false
	}
	if req.Title.Type == core.TypeMovie && rel.TitleIDs == (core.IDs{}) && !releaseparse.YearMatches(rel.Info.Year, req.Title.Year) {
		// Keep took it by an ID that its source gave, and the library does not store
		// that: its name has the year of a festival.
		rel.TitleIDs = req.Title.IDs
	}
	if renumbered && rel.Target != nil && rel.Target.CanonicalEpisode == 0 {
		// As for any release numbered otherwise than the catalogue: the file's
		// number, and the title's beside it.
		target := *rel.Target
		target.CanonicalSeason, target.CanonicalEpisode = number.Season, number.Episode
		rel.Target = &target
	}
	if p.k.showFits != nil && !p.k.showFits(rel) {
		return try, keptShowChoice, false
	}
	req, denied, err := s.knownCopyViewer(core.WithLocalResponse(ctx), req)
	if denied || err != nil {
		return try, keptAccess, false
	}
	core.NotePrivate(ctx, []core.Release{rel})
	if held.Protocol == keep.UsenetProtocol {
		ctx = context.WithValue(ctx, keptNZBKey{}, keptNZBFile{vault.Key(held.VaultKey), held.FilePath})
	}
	local := *p.trace
	local.Candidates = slices.Clone(p.trace.Candidates)
	local.Discovery = slices.Clone(p.trace.Discovery)
	ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(ctx), req, sreq, profile, []core.Release{rel}, &local, "", false)
	if err != nil || len(ranked) != 1 || ranked[0].rel.ID != rel.ID {
		return try, keptRank, false
	}
	c := ranked[0]
	if !s.keptAdmits(ctx, req, profile, c, held) {
		return try, keptGateFail, false
	}
	if !viewerCutoffWishes(req, profile)(c) || !vaultCutoffEligible(c) {
		return try, keptCutoff, false
	}
	return keptTry{ctx: ctx, req: req, held: held, routes: routes, ranked: ranked, trace: local}, 0, true
}

// open opens the copy and has the play go on with it; nil when it does not open.
func (p *keptStage) open(try keptTry) *core.Resolution {
	s, ctx, held, c := p.s, try.ctx, try.held, try.ranked[0]
	if p.opening.IsZero() {
		p.opening = time.Now()
	}
	p.opened = append(p.opened, keptFileOf(held))
	var payload []byte
	ok := false
	if until := p.until(ctx, held); held.Protocol == keep.UsenetProtocol {
		payload, ok = s.openKeptNZB(ctx, until, try.ranked, try.held, &try.trace)
	} else {
		payload, ok = s.openKept(ctx, until, try.req, c.rel, held, try.routes)
	}
	if !ok {
		return nil
	}
	try.trace.Candidates[c.trace].Attempted = true
	*p.trace = try.trace
	p.trace.Discovery = append(p.trace.Discovery, DiscoveryTrace{Path: "kept", Count: 1})
	if held.Several {
		p.trace.KeptVersion = held.Slot
	}
	res := s.acceptResolution(ctx, p.req.Title.Key, try.ranked, 0, payload, p.trace)
	if held.Protocol == keep.UsenetProtocol {
		// A session that outlives a restart has the release and not the document:
		// this names the file there (openVaultResolution).
		res.Release.FileName = held.FilePath
	}
	res.SelectionDetail, res.KeptCopy = keptSelectionDetail, true
	if held.Several {
		s.cfgMu.RLock()
		name, known := s.keepVersions[held.Slot]
		if !known && held.Slot != keep.AutoSlot { // not in the settings any more
			name = held.Profile
		}
		if name != "" {
			res.SelectionDetail += ", version " + name
		}
		s.cfgMu.RUnlock()
	}
	return res
}

// until is when an open of the copy has to have ended, whichever open of this play it is.
func (p *keptStage) until(ctx context.Context, held keep.Held) time.Time {
	most := keptOpenCap
	if held.Protocol == keep.UsenetProtocol {
		most = keptNZBCap
	}
	return p.opening.Add(keptOpenBudget(ctx, p.opening, most))
}

// keptNumber asks for the episode under the number its copy was chosen by,
// where that is not its number any more: under the new one the file rules
// look for another file. Other forms of the new number do not count then.
func (s *Service) keptNumber(req core.ResolveRequest, sreq core.SearchRequest, story keep.Story) (core.ResolveRequest, core.SearchRequest, bool) {
	if req.Title.Type != core.TypeEpisode || story.Episode <= 0 || req.Title.Episode <= 0 || story.SameNumber(keep.StoryOf(req.Title)) {
		return req, sreq, false
	}
	t := *req.Title
	t.Season, t.Episode, t.AbsoluteEpisode = story.Season, story.Episode, story.Absolute
	req.Title = &t
	sreq.Season, sreq.Episode, sreq.AbsoluteEpisode = story.Season, story.Episode, story.Absolute
	sreq.AltSeason, sreq.AltEpisode, sreq.Cour, sreq.CourEpisode, sreq.CourTVDBSeason, sreq.CourTVDBEpisode = 0, 0, 0, 0, 0, 0
	sreq.ReleaseAliases, sreq.ReleasePackTargets, sreq.EpisodeCrosswalk, sreq.ReleaseNumberingKnown = nil, nil, nil, false
	// What this finds says nothing of the season's release numbers now, and
	// the show's schedule has the new ones.
	sreq.Daily = sreq.Daily || s.dailyShows.known(sreq, s.now)
	sreq.ArrTitleKey = 0
	return req, sreq, true
}

const keptSelectionDetail = "Auto played the release this title is kept with"

// liveKeptRoutes keeps the covering routes whose account is configured now
// with the credential the record was read under, in provider order.
func (s *Service) liveKeptRoutes(routes []keep.HeldRoute) []keep.HeldRoute {
	if s.keptCredentials == nil || len(routes) == 0 {
		return nil
	}
	live := s.keptCredentials()
	var out []keep.HeldRoute
	for _, r := range routes {
		if r.ProviderID != "" && r.ItemID != "" && r.CredentialFP != "" && live[r.ProviderID] == r.CredentialFP {
			out = append(out, r)
		}
	}
	s.cfgMu.RLock()
	order := s.debridOrder
	s.cfgMu.RUnlock()
	slices.SortStableFunc(out, func(a, b keep.HeldRoute) int { return order[a.ProviderID] - order[b.ProviderID] })
	return out
}

// keptRelease is the release the binding was made from: this torrent's
// vault entry as the library exit reads it, with this title's target. It
// proves the record on the way: the entry is a live torrent, its frame is
// the one the binding was verified with and holds the file exactly once.
func (s *Service) keptRelease(ctx context.Context, sreq core.SearchRequest, held keep.Held) (core.Release, bool) {
	if held.Protocol == keep.UsenetProtocol {
		return s.keptNZB(ctx, sreq, held)
	}
	hash := strings.ToLower(strings.TrimSpace(held.InfoHash))
	key := vault.Key(held.VaultKey)
	if s.vault == nil || hash == "" || key != vault.TorrentKey(hash) || held.PayloadCRC == 0 {
		return core.Release{}, false
	}
	entry, err := s.vault.Entry(ctx, key)
	if err != nil || entry.Kind != vault.KindTorrent || entry.Health == vault.HealthDead {
		return core.Release{}, false
	}
	rec, crc, err := vault.ReadTorrentFrame(ctx, s.vault, key)
	if err != nil || crc != held.PayloadCRC || !(keep.Binding{FilePath: held.FilePath, FileSize: held.FileSize}).CoveredBy(rec, key) {
		return core.Release{}, false
	}
	rels := s.normalizeSearchResults(sreq, []core.Release{vaultSearchRelease(entry)})
	if len(rels) != 1 || !strings.EqualFold(rels[0].InfoHash, hash) {
		return core.Release{}, false
	}
	// The release keeps this title's own target: the open checks the
	// recorded file against it with Keep's chooser on the item's complete
	// list, and names the file outright in its payload.
	return rels[0], true
}

// keptNZB is keptRelease for an NZB: its record is stored here and still describes
// the file as it did when Keep last checked it. That somebody marked the posting as
// dead is no reason against it: that says nothing of this file, and Keep asks again.
func (s *Service) keptNZB(ctx context.Context, sreq core.SearchRequest, held keep.Held) (core.Release, bool) {
	key := vault.Key(held.VaultKey)
	if s.vault == nil || key == "" || held.PayloadCRC == 0 {
		return core.Release{}, false
	}
	entry, err := s.vault.Entry(ctx, key)
	if err != nil || entry.Kind != vault.KindUsenet {
		return core.Release{}, false
	}
	rec, crc, err := vault.ReadRecordFrame(ctx, s.vault, key)
	b := keep.Binding{FilePath: held.FilePath, FileSize: held.FileSize}
	if err != nil || !b.Prove(rec, crc, key) || !b.DescribedBy(held.PayloadCRC) {
		return core.Release{}, false
	}
	rels := s.normalizeSearchResults(sreq, []core.Release{vaultSearchRelease(entry)})
	if len(rels) != 1 || vault.KeyOf(rels[0]) != key {
		return core.Release{}, false
	}
	return rels[0], true
}

// keptAdmits is the ready exit's admission (readyAdmits) for the kept
// copy, with the marks also read under the binding's own release id. The
// item is held, so a recent cache miss does not count, and an unprobed
// copy is judged on its parsed-info estimate only while video conversion
// is on. Under Prefer 3D a 2D copy falls through: whether a 3D release
// exists is for discovery to find. The ready exit's mobile
// cold-cache rule does not apply: it waits for discovery to find a better
// file, and a kept title's file is the kept one; the device decision
// still applies.
func (s *Service) keptAdmits(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, c candidate, held keep.Held) bool {
	selection, hasSelection := core.PlaybackSourceDecision(ctx)
	// Stream indices belong to a probed prepared source, as in the ready exit.
	if hasSelection && (!selection.Options.DirectPlay && !selection.Options.DirectStream ||
		selection.Options.AudioStream >= 0 || selection.Options.SubtitleStream >= 0) {
		return false
	}
	if held.ReleaseID != "" && held.ReleaseID != c.rel.ID {
		bound := c.rel
		bound.ID = held.ReleaseID
		if s.barred(ctx, bound, nil) || s.rejectedAs(ctx, req.Title.Key, bound) ||
			s.recentlyFailedForTitle(req.Title.Key, bound) {
			return false
		}
	}
	if releaseparse.EffectiveThreeDMode(profile.ThreeDMode, req.Client) == core.ThreeDPrefer && !c.preferredStereo {
		return false
	}
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	return s.readyAdmits(ctx, req, profile, c, readyAdmission{selection: selection, videoOff: videoOff, skipUncached: true, estimate: !videoOff})
}

// keptOpenCap bounds the kept open. It is a judgement, not a provider
// figure: an open is two provider requests (the item, then its link), or
// three on AllDebrid, which answers an item's state and its files apart.
const keptOpenCap = 2 * time.Second

// keptOpenBudget is the part of the request's own play-start time the kept
// opens may use: at most half of what remains, and never more than most
// (keptOpenCap, keptNZBCap), so a slow open leaves the ordinary Play its time.
func keptOpenBudget(ctx context.Context, now time.Time, most time.Duration) time.Duration {
	remaining := playStartDeadline
	if deadline, ok := core.DebridPlaybackDeadline(ctx); ok {
		remaining = deadline.Sub(now)
	}
	return max(0, min(remaining/2, most))
}

// keptNZBCap is keptOpenCap for an NZB, whose sample the providers are asked for.
const keptNZBCap = 5 * time.Second

// keptNZBKey has the one release of a kept NZB judged and checked (validateOne) by the
// file that Keep is bound to, from the stored NZB alone and whatever its mark says.
type keptNZBKey struct{}

type keptNZBFile struct {
	key  vault.Key
	file string
}

func keptNZBFrom(ctx context.Context, rel core.Release) (file string, ok bool) {
	k, _ := ctx.Value(keptNZBKey{}).(keptNZBFile)
	return k.file, k.key != "" && k.key == vault.KeyOf(rel)
}

// openKeptNZB is the document to play the bound file from, once the sample that any
// play begins with is there. Nothing is searched or downloaded for it. s.keptOpen hears
// of the open as of any other (openKept).
func (s *Service) openKeptNZB(ctx context.Context, until time.Time, ranked []candidate, held keep.Held, trace *Trace) (payload []byte, ok bool) {
	octx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	ended := func(string) {}
	if s.keptOpen != nil {
		ended = s.keptOpen(held)
	}
	s.kept.opens.Add(1)
	i, payload, err := s.validateCandidates(octx, ranked[:1], trace, 1)
	if i == 0 && err == nil {
		ended("")
		return payload, true
	}
	reason := "unavailable"
	switch at := trace.Candidates[ranked[0].trace]; {
	case errors.Is(at.err, core.ErrArticleMissing) || err == nil && at.err == nil && at.HealthChecked && !at.Healthy:
		reason = "gone" // Keep hears of it with the file's mark (fileFailed)
	case errors.Is(at.err, core.ErrArticleCorrupt), errors.Is(at.err, core.ErrNotMediaFile):
		reason = keptUnusable
	case octx.Err() != nil:
		reason = "time"
	}
	s.kept.openFailed[reason].Add(1)
	if keptNoted[reason] {
		ended(reason)
	}
	return nil, false
}

// keptIdentityReason is why the check of whose title a copy is did not pass. One that the
// viewer left, or that ran out of time, says nothing of the copy.
func keptIdentityReason(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "time"
	}
	return keptIdentity
}

// openKept opens the recorded item through the existing-item-only open,
// route by route, all asked for before until. It never falls back to
// ordinary acquisition. s.keptOpen hears of the open once Play's own checks
// let it begin, and how it ended: that it opened, or else the first outcome,
// in route order, that says something about the copy (keptNoted).
func (s *Service) openKept(ctx context.Context, until time.Time, req core.ResolveRequest, rel core.Release, held keep.Held, routes []keep.HeldRoute) (payload []byte, ok bool) {
	title, _ := ctx.Value(observationTitleKey{}).(*core.Title)
	if s.ExecutableRelease(rel) {
		s.kept.openFailed[keptIdentity].Add(1)
		return nil, false
	}
	if err := core.CheckPlaybackIdentity(ctx, title, rel, nil); err != nil {
		s.kept.openFailed[keptIdentityReason(ctx, err)].Add(1)
		return nil, false
	}
	ended := func(string) {}
	if s.keptOpen != nil {
		ended = s.keptOpen(held)
	}
	noted := ""
	failed := func(reason string) {
		s.kept.openFailed[reason].Add(1)
		if noted == "" && keptNoted[reason] {
			noted = reason
		}
	}
	octx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	for _, r := range routes {
		if octx.Err() != nil {
			break
		}
		s.kept.opens.Add(1)
		p, err := s.fetchHeld(octx, rel, debrid.HeldItem{ProviderID: r.ProviderID, CredentialFP: r.CredentialFP,
			ItemID: r.ItemID, InfoHash: held.InfoHash, Path: held.FilePath, Size: held.FileSize, Title: req.Title, ReleaseName: held.ReleaseName})
		if err != nil {
			failed(debrid.HeldOpenReason(err))
			continue
		}
		if err := core.CheckPlaybackIdentity(ctx, title, rel, p); err != nil {
			failed(keptIdentityReason(ctx, err))
			continue
		}
		ended("")
		return p, true
	}
	if noted != "" {
		ended(noted)
	}
	return nil, false
}

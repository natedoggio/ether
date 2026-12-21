package resolver

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A kept title the Kept page calls Ready plays its kept copy without a
// search. The record (Options.KeptCopy) is a hint, never the authority:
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
	keptProof                      // the vault entry or frame does not prove it
	keptShowChoice                 // the viewer's series choice does not take it
	keptAccess                     // this viewer may not play the title here
	keptRank                       // ranking turned it away
	keptGateFail                   // admission (marks, audio, device) refused it
	keptCutoff                     // an automatic choice below the cutoff
	keptOpen                       // no recorded item could be opened
	keptFalls
)

var keptFallNames = [keptFalls]string{"pinned", "playing", "local", "profile", "account", "proof", "show-choice", "access", "rank", "gate", "cutoff", "open"}

// keptIdentity counts an open refused by the identity or executable check.
const keptIdentity = "identity"

// keptNoted classifies every outcome of a kept open (debrid.HeldOpenReasons
// and keptIdentity): true when it says something about the recorded copy
// itself (not there, not as recorded, not usable, not this title's, or
// refused by the account), so a failed open leaves a note on the binding
// revision. Time, an unsupported kind, the account's key and anything else
// unavailable (a pause or breaker, a registered removal, a provider error)
// say nothing about the copy and leave none.
var keptNoted = map[string]bool{
	"gone": true, "file-missing": true, "other-item": true, "not-ready": true, "not-selected": true, "ambiguous": true,
	"not-chosen": true, "wrong-file": true, "refused": true, "link": true, keptIdentity: true,
	"time": false, "unsupported": false, "auth": false, "unavailable": false,
}

// keptStats are the stage's measures since start: counters only, nothing
// on the path waits on them.
type keptStats struct {
	misses, hits, served, opens atomic.Int64
	fell                        [keptFalls]atomic.Int64
	openFailed                  map[string]*atomic.Int64 // by debrid.HeldOpenReasons and keptIdentity; fixed at New
}

func newKeptOpenCounters() map[string]*atomic.Int64 {
	out := map[string]*atomic.Int64{keptIdentity: {}}
	for _, r := range debrid.HeldOpenReasons {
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

// resolveKept plays the title's kept copy, or returns nil to let the
// ordinary Play run. failed is the release whose recorded items could not
// be opened: the caller keeps that release out of the rest of the pass.
func (s *Service) resolveKept(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, profile core.QualityProfile, k keptRequest, trace *Trace) (res *core.Resolution, failed *core.Release) {
	if s.keptCopy == nil || s.fetchHeld == nil || !keptEligible(ctx, req, profile, k, trace) {
		return nil, nil
	}
	held, ok := s.keptCopy(req.Title.Key)
	if !ok {
		s.kept.misses.Add(1)
		return nil, nil
	}
	s.kept.hits.Add(1)
	defer core.SourceSelectionStage(ctx, "kept_copy")()
	res, fall, failed := s.playKept(ctx, req, sreq, profile, k, held, trace)
	if res != nil {
		s.kept.served.Add(1)
	} else {
		s.kept.fell[fall].Add(1)
	}
	return res, failed
}

func (s *Service) playKept(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, profile core.QualityProfile, k keptRequest, held keep.Held, trace *Trace) (*core.Resolution, keptFall, *core.Release) {
	if _, pinned := s.PinFor(req.Title.Key); pinned {
		return nil, keptPinned, nil
	}
	if k.playing {
		return nil, keptPlaying, nil
	}
	if k.local {
		return nil, keptLocal, nil
	}
	if held.TitleKey != req.Title.Key || held.Profile != profile.Name {
		return nil, keptProfile, nil
	}
	routes := s.liveKeptRoutes(held.Routes)
	if len(routes) == 0 {
		return nil, keptAccount, nil
	}
	rel, ok := s.keptRelease(ctx, sreq, held)
	if !ok {
		return nil, keptProof, nil
	}
	if k.showFits != nil && !k.showFits(rel) {
		return nil, keptShowChoice, nil
	}
	req, denied, err := s.knownCopyViewer(core.WithLocalResponse(ctx), req)
	if denied || err != nil {
		return nil, keptAccess, nil
	}
	core.NotePrivate(ctx, []core.Release{rel})
	// Ranked alone under this viewer's own profile, on a copy of the trace
	// that replaces it only when the copy plays.
	local := *trace
	local.Candidates = slices.Clone(trace.Candidates)
	local.Discovery = slices.Clone(trace.Discovery)
	ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(ctx), req, sreq, profile, []core.Release{rel}, &local, "", false)
	if err != nil || len(ranked) != 1 || ranked[0].rel.ID != rel.ID {
		return nil, keptRank, nil
	}
	c := ranked[0]
	if !s.keptAdmits(ctx, req, profile, c, held) {
		return nil, keptGateFail, nil
	}
	if !viewerCutoffWishes(req, profile)(c) || !vaultCutoffEligible(c) ||
		held.BoundBy != keep.BoundByPick && !vaultCutoffQuality(c, profile) {
		return nil, keptCutoff, nil
	}
	payload, noted, ok := s.openKept(ctx, req, c.rel, held, routes)
	if !ok {
		// A note about the copy, unless the record already carries it.
		if noted != "" && noted != held.OpenFailed && s.keptNote != nil {
			s.keptNote(held, noted)
		}
		return nil, keptOpen, &c.rel
	}
	if held.OpenFailed != "" && s.keptNote != nil {
		s.keptNote(held, "")
	}
	local.Candidates[c.trace].Attempted = true
	*trace = local
	trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: "kept", Count: 1})
	res := s.acceptResolution(ctx, req.Title.Key, ranked, 0, payload, trace)
	res.SelectionDetail = keptSelectionDetail
	return res, 0, nil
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
		if s.recentlyFailedRelease(bound) || s.isBadRelease(bound) || s.rejectedFor(req.Title.Key, bound) ||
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
// figure: an open is two provider requests (the item, then its link).
const keptOpenCap = 2 * time.Second

// keptOpenBudget is the part of the request's own play-start time the kept
// open may use: at most half of what remains, and never more than
// keptOpenCap, so a slow open leaves the ordinary Play its time.
func keptOpenBudget(ctx context.Context, now time.Time) time.Duration {
	remaining := playStartDeadline
	if deadline, ok := core.DebridPlaybackDeadline(ctx); ok {
		remaining = deadline.Sub(now)
	}
	return max(0, min(remaining/2, keptOpenCap))
}

// openKept opens the recorded item through the existing-item-only open,
// route by route, all within keptOpenBudget. It never falls back to
// ordinary acquisition. When nothing opens, noted is the first outcome, in
// route order, that says something about the copy (keptNoted); empty when
// none did.
func (s *Service) openKept(ctx context.Context, req core.ResolveRequest, rel core.Release, held keep.Held, routes []keep.HeldRoute) (payload []byte, noted string, ok bool) {
	title, _ := ctx.Value(observationTitleKey{}).(*core.Title)
	if s.ExecutableRelease(rel) || core.CheckPlaybackIdentity(ctx, title, rel, nil) != nil {
		s.kept.openFailed[keptIdentity].Add(1)
		return nil, keptIdentity, false
	}
	failed := func(reason string) {
		s.kept.openFailed[reason].Add(1)
		if noted == "" && keptNoted[reason] {
			noted = reason
		}
	}
	octx, cancel := context.WithTimeout(ctx, keptOpenBudget(ctx, time.Now()))
	defer cancel()
	for _, r := range routes {
		if octx.Err() != nil {
			break
		}
		s.kept.opens.Add(1)
		p, err := s.fetchHeld(octx, rel, debrid.HeldItem{ProviderID: r.ProviderID, CredentialFP: r.CredentialFP,
			ItemID: r.ItemID, InfoHash: held.InfoHash, Path: held.FilePath, Size: held.FileSize, Title: req.Title})
		if err != nil {
			failed(debrid.HeldOpenReason(err))
			continue
		}
		if core.CheckPlaybackIdentity(ctx, title, rel, p) != nil {
			failed(keptIdentity)
			continue
		}
		return p, "", true
	}
	return nil, noted, false
}

// keptExcludedKey holds the release whose kept open failed in this resolve
// pass: ranking and validation keep that release (its id or its torrent)
// out of the rest of the pass. It is a value on the pass's context only, so
// nothing carries it further: a later resolve of the same request (an
// offline-root reprobe) starts without it, and a request that joins a
// shared resolve receives only its result.
type keptExcludedKey struct{}

func withKeptExcluded(ctx context.Context, rel core.Release) context.Context {
	return context.WithValue(ctx, keptExcludedKey{}, rel)
}

// keptExcluded reports rel as the failed kept release itself: the same
// release id or the same torrent. A release that only shares its name is
// another copy and stays eligible.
func keptExcluded(ctx context.Context, rel core.Release) bool {
	x, ok := ctx.Value(keptExcludedKey{}).(core.Release)
	return ok && (x.ID != "" && x.ID == rel.ID || x.InfoHash != "" && strings.EqualFold(x.InfoHash, rel.InfoHash))
}

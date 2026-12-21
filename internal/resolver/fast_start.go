package resolver

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// savedChoices are the choices an Auto exit that starts from a copy
// already known must leave to their own paths: the owner's pin and the
// viewer's saved title and show choices. title and show are looked up
// only after the request itself qualifies.
type savedChoices struct {
	pin   bool
	title func() bool
	show  func() bool // a saved show choice this exit cannot honour
}

// autoFastStart is the one request rule for the exits that start an Auto
// Play from a copy already known, before live discovery: the cached-copy
// fit, ready-auto and the kept copy.
func autoFastStart(ctx context.Context, req core.ResolveRequest, trace *Trace, saved savedChoices) bool {
	if !playbackSearch(ctx) || trace.Speculative || !core.IsAutoVersionSelector(req.Prefer) || req.PreferredOnly ||
		req.Client.Download || req.Client.BroadcastBitrateKbps > 0 || core.DiscNavigation(ctx) || channelAvailabilityCheck(ctx) {
		return false
	}
	return !saved.pin && (saved.title == nil || !saved.title()) && (saved.show == nil || !saved.show())
}

// knownCopyOnly is what the exits that never validate a new source add:
// no probe or Keep work, no codec wish, original downloads and plugin
// ranking left to the ordinary Play.
func knownCopyOnly(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile) bool {
	return !core.IsPlaybackProbe(ctx) && !core.KeepWork(ctx) && req.PreferVideoCodec == "" &&
		!req.Client.OriginalDownload && !usesPluginRanking(profile)
}

// knownCopyViewer is the title-access check and scoped viewer of the exits
// that start from a known copy: denied when this viewer may not play the
// title here; otherwise req carries the viewer the copy is judged for.
func (s *Service) knownCopyViewer(ctx context.Context, req core.ResolveRequest) (core.ResolveRequest, bool, error) {
	s.cfgMu.RLock()
	allowed, viewer := s.cachedCopyAllowed, s.cachedCopyViewer
	s.cfgMu.RUnlock()
	return s.knownCopyViewerWith(ctx, req, allowed, viewer)
}

func (s *Service) knownCopyViewerWith(ctx context.Context, req core.ResolveRequest, allowed func(context.Context, *core.User, *core.Title) bool, viewer func(context.Context, core.ResolveRequest) (*core.User, error)) (core.ResolveRequest, bool, error) {
	if allowed != nil && !allowed(ctx, req.User, req.Title) {
		return req, true, nil
	}
	if viewer != nil {
		user, err := viewer(ctx, req)
		if err != nil {
			return req, false, err
		}
		req.User = user
	}
	return req, false, nil
}

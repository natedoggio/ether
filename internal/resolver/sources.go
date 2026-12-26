package resolver

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/vault"
)

// ReasonSourceNotAllowed is why a listing is left out that the profile, or Keep,
// may not use.
const ReasonSourceNotAllowed = "its source is left out by the settings for where releases may come from"

// sourceSettings is what the configuration says of who may serve.
type sourceSettings struct {
	keep       config.Keep
	onlyChosen map[string]bool // the ids of the indexers that serve only where they are named
	limited    bool            // some profile in use leaves a source out
	household  *core.SourcePolicy
	feeds      *core.SourcePolicy
	keeping    map[core.KeepAsker]*core.SourcePolicy
	playing    *sync.Map // by the profile's selection key, *core.SourcePolicy
}

func readSourceSettings(cfg config.Config) sourceSettings {
	out := sourceSettings{keep: cfg.Keep, onlyChosen: map[string]bool{}, keeping: map[core.KeepAsker]*core.SourcePolicy{}, playing: &sync.Map{}}
	for _, ix := range cfg.Indexers {
		if ix.OnlyWhereChosen {
			out.onlyChosen[ix.Source().ID] = true
		}
	}
	var play []*core.SourcePolicy
	for _, p := range profilesInUse(cfg.Quality) {
		play = append(play, releasepolicy.Sources(p))
	}
	out.household = core.OneOfSourcePolicies(play...)
	out.feeds = out.household
	// A kept title can have any profile, also one that plays nothing, and in a further
	// version it has the one of that.
	feeds := slices.Clone(play)
	keeps := func(p core.QualityProfile, version string) {
		policy := releasepolicy.Sources(p, cfg.Keep.SourcesFor(version))
		out.keeping[core.KeepAsker{Version: version, Profile: p.Name}] = policy
		feeds = append(feeds, policy)
	}
	for _, p := range cfg.Quality.Profiles {
		out.limited = out.limited || releasepolicy.Sources(p) != nil
		keeps(p, "")
	}
	for _, v := range cfg.Keep.Further() {
		if p, ok := core.FindProfile(cfg.Quality.Profiles, v.Profile); ok {
			keeps(p, v.ID)
		}
	}
	if cfg.Keep.Enabled {
		out.feeds = core.OneOfSourcePolicies(feeds...)
	}
	return out
}

// profilesInUse are the profiles that the defaults and the rules can choose.
func profilesInUse(q config.Quality) []core.QualityProfile {
	out := []core.QualityProfile{fallbackProfile(q, false).profile, fallbackProfile(q, true).profile}
	for _, r := range q.Rules {
		if p, ok := core.FindProfile(q.Profiles, r.Profile); ok && r.Profile != "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *Service) sourceCfg() sourceSettings {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.sourcing
}

// playSources is who may serve what is played with profile p.
func (s *Service) playSources(p core.QualityProfile) *core.SourcePolicy {
	return s.sourceCfg().play(p)
}

func (c sourceSettings) play(p core.QualityProfile) *core.SourcePolicy {
	if p.SelectionKey == "" || c.playing == nil {
		return releasepolicy.Sources(p) // a draft
	}
	if policy, ok := c.playing.Load(p.SelectionKey); ok {
		return policy.(*core.SourcePolicy)
	}
	policy := releasepolicy.Sources(p)
	c.playing.Store(p.SelectionKey, policy)
	return policy
}

// ProfileSources is that of the stored profile name.
func (s *Service) ProfileSources(name string) *core.SourcePolicy {
	p, _ := core.FindProfile(s.qualityCfg().Profiles, name)
	return s.playSources(p)
}

// keepSources is who may serve the copies that Keep takes for a version with the stored
// profile p.
func (s *Service) keepSources(p core.QualityProfile, version string) *core.SourcePolicy {
	return s.sourceCfg().keepFor(p, version)
}

func (c sourceSettings) keepFor(p core.QualityProfile, version string) *core.SourcePolicy {
	if policy, ok := c.keeping[core.KeepAsker{Version: version, Profile: p.Name}]; ok {
		return policy
	}
	return releasepolicy.Sources(p, c.keep.SourcesFor(version)) // it is gone, or has this profile no more
}

// keepSourcesNow gives who may serve one search for some versions of titles, by the
// settings as they are now: what becomes of them during the search does not change
// whom it may ask. A name that is no profile adds nobody.
func (s *Service) keepSourcesNow() func(of ...core.KeepAsker) *core.SourcePolicy {
	return s.keepSourcingNow().sources
}

// keepSourcing are the settings of who may serve Keep, as they were at one time.
type keepSourcing struct {
	profiles []core.QualityProfile
	sourceSettings
}

func (s *Service) keepSourcingNow() keepSourcing {
	return keepSourcing{s.qualityCfg().Profiles, s.sourceCfg()}
}

func (k keepSourcing) sources(of ...core.KeepAsker) *core.SourcePolicy {
	var each []*core.SourcePolicy
	for _, a := range of {
		if p, ok := core.FindProfile(k.profiles, a.Profile); ok {
			each = append(each, k.keepFor(p, a.Version))
		}
	}
	if len(each) == 0 {
		return core.NewSourcePolicy(func(core.IndexerSource) bool { return true }, "nobody")
	}
	return core.OneOfSourcePolicies(each...)
}

// rule is keepRule by these settings. That of a name that is no profile takes nothing.
func (k keepSourcing) rule(as core.KeepAsker) sourceRule {
	return sourceRule{k.sources(as), k.onlyChosen, true}
}

// same reports whether the version has the same sources by now.
func (k keepSourcing) same(as core.KeepAsker, now keepSourcing) bool {
	return k.sources(as).Key() == now.sources(as).Key() && maps.Equal(k.onlyChosen, now.onlyChosen)
}

// sourcesFor is who may serve req, by the profile it plays with.
func (s *Service) sourcesFor(ctx context.Context, req core.ResolveRequest) *core.SourcePolicy {
	if !s.sourceCfg().limited {
		return nil
	}
	return s.playSources(s.ProfileForTitle(ctx, req.Client, req.User, req.Title))
}

// householdSources is who may serve a search made for whoever opens the title: all
// that some profile in use may use.
func (s *Service) householdSources() *core.SourcePolicy { return s.sourceCfg().household }

// FeedSources is who may serve anybody here, Keep included. A feed of another
// indexer is not read.
func (s *Service) FeedSources() *core.SourcePolicy { return s.sourceCfg().feeds }

// EvidenceSources is who may serve the background's search for whether t is out: the
// home's profile judges what it finds (feedClient).
func (s *Service) EvidenceSources(ctx context.Context, t *core.Title) *core.SourcePolicy {
	return s.sourcesFor(ctx, core.ResolveRequest{Title: t, Client: feedClient})
}

// sourceRule is who may serve one ranking, read from the settings once.
type sourceRule struct {
	policy     *core.SourcePolicy
	onlyChosen map[string]bool
	keep       bool
}

// playRule is that of what is played with profile p.
func (s *Service) playRule(p core.QualityProfile) sourceRule {
	c := s.sourceCfg()
	return sourceRule{c.play(p), c.onlyChosen, false}
}

// keepRule is that of what Keep takes for a version with the stored profile p.
func (s *Service) keepRule(p core.QualityProfile, version string) sourceRule {
	c := s.sourceCfg()
	return sourceRule{c.keepFor(p, version), c.onlyChosen, true}
}

// limits reports whether the rule can leave anything out.
func (r sourceRule) limits() bool { return r.policy != nil || len(r.onlyChosen) > 0 }

// takes reports whether rel, a listing of an indexer, may serve. What is there already
// is no listing: a file of the owner's, and what the library has, of which only the
// kind counts, and only for Keep.
func (r sourceRule) takes(rel core.Release) bool {
	switch {
	case !r.limits() || rel.GrantedLocalFile() || rel.IndexerID == "" || rel.Protocol == core.ProtocolUnstated:
		return true
	case rel.IndexerID == vault.IndexerID:
		return !r.keep || r.policy.Takes(rel.Protocol)
	}
	return r.policy.MayServe(core.IndexerSource{ID: rel.IndexerID, Name: rel.Indexer, Protocol: rel.Protocol, OnlyChosen: r.onlyChosen[rel.IndexerID]})
}

// sourceRejection is why rel, listed as listedID, cannot serve req, or "". The release
// asked for and the one the viewer saved for the title are choices of their own, as a
// pin is, which is not asked about here.
func (env rankEnv) sourceRejection(req core.ResolveRequest, rel core.Release, listedID string) string {
	chosen := func(id string) bool { return id != "" && (id == rel.ID || id == listedID) }
	if env.anySource || env.sources.takes(rel) || chosen(req.Prefer) || env.savedChoice != nil && chosen(env.savedChoice()) {
		return ""
	}
	return ReasonSourceNotAllowed
}

// sourceLister is implemented by indexers that know who can be asked.
type sourceLister interface {
	Serves(*core.SourcePolicy) (anyone, torrents bool)
}

// nobodyServes reports whether the settings leave nobody to ask under p.
func (s *Service) nobodyServes(p *core.SourcePolicy) bool {
	l, ok := s.indexer.(sourceLister)
	if !ok || p == nil && len(s.sourceCfg().onlyChosen) == 0 {
		return false
	}
	anyone, _ := l.Serves(p)
	return !anyone
}

// keepServes reports whether the settings leave Keep anybody to ask for a title in the
// version, and anybody who can have torrents. known is false if no profile has that name.
func (s *Service) keepServes(as core.KeepAsker) (anyone, torrents, known bool) {
	p, known := core.FindProfile(s.qualityCfg().Profiles, as.Profile)
	if l, lists := s.indexer.(sourceLister); lists && known {
		anyone, torrents = l.Serves(s.keepSources(p, as.Version))
		return anyone, torrents, true
	}
	return true, true, known
}

// KeepNobodyServes reports whether the settings leave Keep nobody to ask for a title in the
// version.
func (s *Service) KeepNobodyServes(as core.KeepAsker) bool {
	anyone, torrents, _ := s.keepServes(as)
	return !torrents && !(anyone && s.keepsNZBs())
}

// KeepSeasonSources reports whether the settings leave the version a source that can have
// torrents. known is false if no profile has that name.
func (s *Service) KeepSeasonSources(as core.KeepAsker) (has, known bool) {
	_, has, known = s.keepServes(as)
	return has, known
}

// KeepCovers reports whether a search for the versions of asked asks all the sources that
// may serve as, so that this one lacks none of its own with what that finds.
func (s *Service) KeepCovers(asked []core.KeepAsker, as core.KeepAsker) bool {
	_, known := core.FindProfile(s.qualityCfg().Profiles, as.Profile)
	sources := s.keepSourcesNow()
	return known && sources(asked...).AsksAllOf(sources(as))
}

// KeepSeasonTurns is when the sources that Keep can search a season at for the version can be
// asked by its next search, for torrents, for NZBs or both. known is false if that cannot be
// told.
func (s *Service) KeepSeasonTurns(ctx context.Context, as core.KeepAsker, torrents, nzbs bool) (turns []core.SourceTurn, known bool) {
	p, known := core.FindProfile(s.qualityCfg().Profiles, as.Profile)
	l, ok := s.indexer.(interface {
		SeasonTurns(ctx context.Context, p *core.SourcePolicy, torrents, nzbs bool) []core.SourceTurn
	})
	if !known || !ok {
		return nil, false
	}
	return l.SeasonTurns(ctx, s.keepSources(p, as.Version), torrents, nzbs), true
}

// KeepTakesNZBs reports whether the settings leave the version an indexer whose NZBs Keep
// can save. For a name that is no profile it says yes, as it is not known.
func (s *Service) KeepTakesNZBs(as core.KeepAsker) bool {
	p, known := core.FindProfile(s.qualityCfg().Profiles, as.Profile)
	l, lists := s.indexer.(sourceLister)
	if !known || !lists {
		return true
	}
	anyone, _ := l.Serves(releasepolicy.Sources(p, s.sourceCfg().keep.SourcesFor(as.Version), &core.ReleaseSources{From: core.SourcesUsenet}))
	return anyone && s.keepsNZBs()
}

// limitsEverybody reports whether p leaves out only what every profile in use does,
// so that what a search under it did not find is not to be had here.
func (s *Service) limitsEverybody(p *core.SourcePolicy) bool {
	return p.Key() == s.householdSources().Key()
}

// setUnavailableFor remembers that a whole search under p found nothing that plays. For
// the title it counts where p is everybody's. Otherwise it counts under p alone, and in
// memory, as the search's own answer is.
func (s *Service) setUnavailableFor(ctx context.Context, key int64, p *core.SourcePolicy, ttl time.Duration) {
	switch {
	case s.nobodyServes(p):
		return // that says nothing about the title
	case s.limitsEverybody(p):
		s.setAvailability(ctx, key, false, ttl)
		return
	case halfTheSources(ctx):
		return
	}
	policy, now := s.availabilityProfileKey(ctx, core.RatingKey(key)), s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limitedAvail == nil {
		s.limitedAvail = map[int64]map[string]availEntry{}
	}
	each := s.limitedAvail[key]
	if each == nil {
		boundMap(s.limitedAvail, maxAvailEntries, func(each map[string]availEntry) bool {
			for _, e := range each {
				if !now.After(e.expires) {
					return false
				}
			}
			return true
		})
		each = map[string]availEntry{}
		s.limitedAvail[key] = each
	}
	each[p.Key()] = availEntry{policy: policy, checked: now, expires: now.Add(ttl)}
}

// limitedVerdict is what setUnavailableFor remembers under p alone, also when it has
// expired (lastUnavailableChecked), until something plays for the title.
func (s *Service) limitedVerdict(ctx context.Context, key int64, p *core.SourcePolicy) (availEntry, bool) {
	s.mu.RLock()
	e, ok := s.limitedAvail[key][p.Key()]
	s.mu.RUnlock()
	if !ok || e.policy != s.availabilityProfileKey(ctx, core.RatingKey(key)) {
		return availEntry{}, false
	}
	if all, known := s.getAvailability(ctx, key); known && all.available && all.checked.After(e.checked) {
		return availEntry{}, false
	}
	return e, true
}

// availabilityFor is getAvailability for a search under p.
func (s *Service) availabilityFor(ctx context.Context, key int64, p *core.SourcePolicy) (availEntry, bool) {
	if e, ok := s.limitedVerdict(ctx, key, p); ok && !s.now().After(e.expires) {
		return e, true
	}
	return s.getAvailability(ctx, key)
}

// lastUnavailableFor is lastUnavailableChecked for a search under p.
func (s *Service) lastUnavailableFor(ctx context.Context, key int64, p *core.SourcePolicy) (time.Time, bool) {
	if e, ok := s.limitedVerdict(ctx, key, p); ok {
		return e.checked, true
	}
	return s.lastUnavailableChecked(ctx, key)
}

// knownUnavailable reports whether anybody here remembers the title as not available.
func (s *Service) knownUnavailable(ctx context.Context, key core.RatingKey) bool {
	s.mu.RLock()
	limited := len(s.limitedAvail[int64(key)]) > 0
	s.mu.RUnlock()
	if limited {
		return true
	}
	e, known := s.getAvailability(ctx, int64(key))
	return known && !e.available
}

// onlyListedSources reports whether rows were all left out for their source.
func onlyListedSources(candidates []CandidateTrace) bool {
	return len(candidates) > 0 && !slices.ContainsFunc(candidates, func(c CandidateTrace) bool { return c.Reason != ReasonSourceNotAllowed })
}

package resolver

import (
	"errors"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// withoutUpgrades is q without the settings that only matter for kept titles,
// and those settings by profile. Everything that plays reads q, so they are in
// no cache key and in no choice.
func withoutUpgrades(q config.Quality) (config.Quality, map[string]*core.ProfileUpgrade) {
	upgrades := map[string]*core.ProfileUpgrade{}
	q.Profiles = slices.Clone(q.Profiles)
	for i := range q.Profiles {
		p := &q.Profiles[i]
		if _, ok := upgrades[p.Name]; !ok { // of two with one name the first counts (core.FindProfile)
			upgrades[p.Name] = p.Upgrade
		}
		p.Upgrade = nil
	}
	return q, upgrades
}

// fallbackRules are by profile the rules of those that have one with a fallback, compiled
// once for all that KeepSameQuality compares.
func fallbackRules(q config.Quality) map[string]*releasepolicy.Policy {
	rules := map[string]*releasepolicy.Policy{}
	for _, p := range q.Profiles {
		p, _ = core.FindProfile(q.Profiles, p.Name) // of two with one name the first counts
		if rules[p.Name] != nil || !slices.ContainsFunc(p.ReleaseRules, func(r core.ReleaseRule) bool { return len(r.Fallback) > 0 }) {
			continue
		}
		if policy, err := releasepolicy.Compile(p.ReleaseRules); err == nil {
			rules[p.Name] = policy
		}
	}
	return rules
}

// keepProfile is a stored profile with its upgrade settings. The caller holds
// cfgMu.
func (s *Service) keepProfile(name string) (core.QualityProfile, bool) {
	p, ok := core.FindProfile(s.quality.Profiles, name)
	p.Upgrade = s.keepUpgrades[p.Name]
	return p, ok
}

// keepScale judges releases for one kept title: the rules of its profile and
// nothing that differs by viewer, device, source or moment. A rule or a format
// that asks for something not known here is not part of it, so that it speaks
// for neither release.
type keepScale struct {
	title    *core.Title
	profile  core.QualityProfile
	wanted   []string // the profile's own languages
	hardSubs bool     // hardcoded subtitles are not simply allowed
	byName   keepRules
	bySize   keepRules
	step     int // upgradeUntil
	height   int // stopHeight
	none, ok bool
}

type keepRules struct {
	scorer *FormatScorer
	policy *releasepolicy.Policy
}

// keepScale reads the settings once, so that one comparison never mixes two
// states of them.
func (s *Service) keepScale(t *core.Title, profile string) (k keepScale, err error) {
	s.cfgMu.RLock()
	p, known := s.keepProfile(profile)
	k = keepScale{title: t, profile: p, hardSubs: s.rcfg.HardSubtitles != "allow",
		byName: keepRules{scorer: s.keepByName}, bySize: keepRules{scorer: s.keepBySize}}
	err = s.scorerErr
	s.cfgMu.RUnlock()
	if !known {
		return keepScale{}, ErrUnknownProfile
	}
	if err != nil {
		return keepScale{}, err
	}
	k.wanted = wantedAudio(p, nil, "")
	k.step, k.none, k.ok = upgradeUntil(p)
	k.height = stopHeight(p, k.step)
	if k.byName.policy, err = releasepolicy.Compile(keepReleaseRules(p.ReleaseRules, false)); err == nil {
		k.bySize.policy, err = releasepolicy.Compile(keepReleaseRules(p.ReleaseRules, true))
	}
	return k, err
}

// keepReleaseRules are the rules a release's name can answer, with sizes those
// its size can answer too.
func keepReleaseRules(rules []core.ReleaseRule, sizes bool) []core.ReleaseRule {
	unknown := func(c core.ReleaseCondition) bool {
		return c.Field == "protocol" || c.Field == "indexer" || c.Field == "size_gib" && !sizes || releasepolicy.IsExternalFieldID(c.Field)
	}
	return slices.DeleteFunc(slices.Clone(rules), func(r core.ReleaseRule) bool {
		return slices.ContainsFunc(r.Conditions, unknown) || slices.ContainsFunc(r.Unless, unknown) || slices.ContainsFunc(r.Fallback, unknown)
	})
}

// keepStanding is a release's place on a keepScale. Of two with nothing
// unknown, the order is step, then score, then revision.
type keepStanding struct {
	known    bool
	step     int  // place in the quality order, or the resolution without one
	unlisted bool // of no quality in the order
	height   int  // the resolution, 0 for a recording from a cinema
	score    int
	counted  int // of score, what the profile's target counts
	revision int
	group    string
	rules    []releasepolicy.Explanation // one for each rule of the scale
	hardSubs bool
	cut      string // releaseparse.ReleaseCut, with whether it is said; only both sets them
	saidCut  bool
	early    bool // from before the release at home: a cinema recording, a screener, a workprint
}

// fallsBackMore reports whether c is more of a fallback by the owner's rules
// than held. A requirement that cannot be judged for one of them counts for
// neither, also not what it falls back to.
func (c keepStanding) fallsBackMore(held keepStanding) bool {
	n := 0
	for i, r := range c.rules {
		h := held.rules[i]
		if r.State == releasepolicy.Unknown || h.State == releasepolicy.Unknown {
			continue
		}
		if r.Outcome == "fallback" {
			n++
		}
		if h.Outcome == "fallback" {
			n--
		}
	}
	return c.hardSubs && !held.hardSubs || c.hardSubs == held.hardSubs && n > 0
}

// keepRelease reads a copy's name as every ranking does. Where its file names a lower
// resolution than that, the file's counts: a copy is as good as the worse of the two says. That
// only ever lowers one: of a name that says none the resolution stays unknown. Its size is that
// of one episode: the title's own file, divided if it has several.
func keepRelease(c core.KeepCopy) core.Release {
	rel := core.Release{Name: c.Name, Size: c.Size, Info: releaseparse.Parse(c.Name)}
	episodes := len(rel.Info.Episodes)
	if c.File != "" {
		file := releaseparse.Parse(path.Base(strings.ReplaceAll(c.File, "\\", "/")))
		if n := len(file.Episodes); n > 0 {
			episodes = n
		}
		if file.Height > 0 && file.Height < rel.Info.Height {
			rel.Info.Height = file.Height
		}
	}
	rel.Size /= int64(max(1, episodes))
	rel.Info.FullSeason, rel.Info.Episodes = false, nil
	return rel
}

// stand is a release's place. Its size counts only when sized; without it
// nothing that depends on a size does.
func (k keepScale) stand(rel core.Release, sized bool) (keepStanding, error) {
	rules, low := k.byName, false
	if sized {
		rules, low = k.bySize, belowBitrateFloor(rel, k.title)
	} else {
		rel.Size = 0
	}
	st := keepStanding{group: rel.Info.Group, revision: keepRevision(rel)}
	step, height, upscaled := keepStep(k.profile, rel, low)
	st.step, st.known = step.at, step.known
	st.unlisted = step.at == 0 && len(k.profile.QualityOrder) > 0
	if src := rel.Info.Source; src == core.SourceCam || src == core.SourceScreener {
		st.early = true
	} else {
		st.height = core.ResolutionTier(0, height)
	}
	original := titleOriginalLanguage(k.title)
	policy := rules.policy.Evaluate(rel, releasepolicy.Context{OriginalLanguage: original})
	st.rules, st.hardSubs = policy.Explanations, k.hardSubs && releaseparse.HardSubbed(rel.Name)
	score, err := scoreReleaseWith(rules.scorer, rel, k.profile, core.ClientCaps{}, k.title, policy, formatFacts{upscaled: upscaled, lowBitrate: low, originalLanguage: original,
		viewerLanguage: matchViewerLanguageFor(rel.Info, "", k.wanted, k.profile, k.title)})
	st.score, st.counted = score.total, score.counted
	return st, err
}

// qualityStep is a release's place among the qualities of a profile: in its order,
// or by the resolution alone where it has none. known is false for one whose name
// does not say it.
type qualityStep struct {
	at    int
	known bool
}

// keepStep is the one rule for that step, for a comparison with a kept copy and
// for which releases are as good as each other. low is a bitrate too low for the
// resolution, and height is what that is graded to.
func keepStep(p core.QualityProfile, rel core.Release, low bool) (step qualityStep, height int, upscaled bool) {
	upscaled = upscaleEvidence{}.isUpscale(rel, false) // by its own name alone
	step, height = stepAt(p, rel, gradedHeight(rel.Info.Height, low || upscaled))
	return step, height, upscaled
}

// stepAt is keepStep for a height that is graded already.
func stepAt(p core.QualityProfile, rel core.Release, height int) (step qualityStep, _ int) {
	if height == 0 && rel.Info.Source == core.SourceDVD {
		height = 480
	}
	if order := p.QualityOrder; len(order) > 0 {
		step.at = core.QualityPosition(order, rel.Info, height)
		// A name that says no source can be of a quality that is listed.
		step.known = core.ReleaseQualityName(rel.Info, height) != "" && (step.at > 0 || rel.Info.Source != core.SourceUnknown)
		return step, height
	}
	return qualityStep{core.ResolutionTier(0, height), height > 0}, height
}

// stepInOrder is the place of rel among the qualities of the profile, higher for a better
// one and equal for those of one quality: its place in the order; below all of that the
// resolution alone, of one that is not listed or where there is no order; then what one
// says whose name does not say its quality. What the profile takes only as a fallback, by
// so many of its rules, is below all that it takes otherwise.
func stepInOrder(p core.QualityProfile, rel core.Release, height, fallback int) int {
	const unlisted, unsaid, fallen = 10_000, 20_000, 1_000_000
	step, height := stepAt(p, rel, height)
	switch {
	case step.known && len(p.QualityOrder) > 0 && step.at > 0:
		return step.at - fallback*fallen
	case step.known:
		return core.ResolutionTier(0, height) - unlisted - fallback*fallen
	}
	source := 0
	if i := slices.Index(core.FormatSources, rel.Info.Source); i >= 0 {
		source = len(core.FormatSources) - i
	}
	return core.ResolutionTier(0, height) + source - unsaid - fallback*fallen
}

// fallsBack counts what puts a release below all others that the profile takes: the rules of
// which it meets the fallback alone, and as more than all of those subtitles that are burned
// in, unless the settings simply allow them.
func fallsBack(rules int, burnedIn bool, cfg config.Resolver) int {
	if burnedIn && cfg.HardSubtitles != "allow" {
		return rules + 100
	}
	return rules
}

// keepRevision counts how often a release was repaired: 1 as it first came, 2
// for a Proper or Repack or v2, and one more for each number after it.
func keepRevision(rel core.Release) int {
	n := max(1, rel.Info.Revision)
	if rel.Info.Proper || rel.Info.Repack {
		n = max(n, 2)
	}
	return max(n, releaseparse.RepackNumber(rel.Name)+1)
}

// upgradeUntil is the lowest step at which the profile wants no higher quality.
// none: there is no such step, as without an order and a maximum height. ok is
// false when nothing the profile takes can be its target: it names one that none
// of its qualities is, or lists none under its maximum height.
func upgradeUntil(p core.QualityProfile) (step int, none, ok bool) {
	until := ""
	if p.Upgrade != nil {
		until = p.Upgrade.UntilQuality
	}
	if len(p.QualityOrder) == 0 {
		return core.ResolutionTier(0, p.MaxHeight), p.MaxHeight <= 0, until == ""
	}
	for i, item := range p.QualityOrder {
		if (until == "" || slices.Contains(item.Qualities, until)) && withinHeight(item, p.MaxHeight) {
			return len(p.QualityOrder) - i, false, true
		}
	}
	return 0, false, false
}

// stopHeight is the resolution of the quality at that step of the order: of the one
// that the profile names, or else the best of its item, as far as its maximum height
// lets it in.
func stopHeight(p core.QualityProfile, step int) (height int) {
	if step == 0 || len(p.QualityOrder) == 0 {
		return 0
	}
	for _, q := range p.QualityOrder[len(p.QualityOrder)-step].Qualities {
		if p.Upgrade != nil && p.Upgrade.UntilQuality != "" && q != p.Upgrade.UntilQuality {
			continue
		}
		_, h, _ := strings.Cut(q, "-")
		if n, err := strconv.Atoi(h); err == nil {
			height = max(height, n)
		}
	}
	if p.MaxHeight > 0 {
		height = min(height, p.MaxHeight)
	}
	return core.ResolutionTier(0, height)
}

// withinHeight reports whether a release of the item can be under the
// profile's maximum height.
func withinHeight(item core.QualityItem, maxHeight int) bool {
	return maxHeight <= 0 || slices.ContainsFunc(item.Qualities, func(q string) bool {
		_, h, _ := strings.Cut(q, "-")
		height, err := strconv.Atoi(h)
		return err == nil && height <= maxHeight
	})
}

// target is where a kept copy is with the profile's target.
func (k keepScale) target(held keepStanding) core.KeepTarget {
	u := k.profile.Upgrade
	switch {
	case !u.On():
		return core.KeepTarget{State: core.KeepTargetOff}
	case !k.ok:
		return core.KeepTarget{State: core.KeepTargetUnknown, Why: core.KeepWhyUnknownTarget}
	case !held.known:
		return core.KeepTarget{State: core.KeepTargetUnknown, Why: core.KeepWhyUnknownCopy}
	case k.none:
		return core.KeepTarget{State: core.KeepTargetNone}
	case held.unlisted && held.height >= k.height: // better leaves it as it is
		return core.KeepTarget{State: core.KeepTargetReached, Why: core.KeepWhyUnlisted}
	case held.step < k.step:
		return core.KeepTarget{State: core.KeepTargetBelow, Why: core.KeepWhyQuality}
	case u != nil && u.UntilScore != nil && held.counted < *u.UntilScore:
		return core.KeepTarget{State: core.KeepTargetBelow, Why: core.KeepWhyScore}
	}
	return core.KeepTarget{State: core.KeepTargetReached}
}

// better reports whether c is better than the kept copy and why. Whatever is,
// is higher in step, score and revision, in that order, so no row of
// replacements comes back to a release it left. Another cut of the film is another
// film to who kept it: it is never better, whatever its quality and its score.
//
// Of a kept copy that the profile's order does not list nobody can say where it
// stands in that. Such a one gives way only to a listed one of a higher resolution,
// and while its own is below that of the quality to stop at: never for a score or a
// revision. It is replaced once at most, for nothing goes back to one that is not
// listed.
func (k keepScale) better(held, c keepStanding) (bool, core.KeepWhy) {
	u := k.profile.Upgrade
	switch {
	case !u.On():
		return false, core.KeepWhyOff
	case !k.ok:
		return false, core.KeepWhyUnknownTarget
	case !held.known:
		return false, core.KeepWhyUnknownCopy
	case c.cut != held.cut && (c.known || c.saidCut): // a name that says neither is unknown
		return false, core.KeepWhyOtherCut
	case !c.known:
		return false, core.KeepWhyUnknownCandidate
	case c.fallsBackMore(held):
		return false, core.KeepWhyReleaseRule
	case c.step < held.step:
		return false, core.KeepWhyLowerQuality
	case c.early && !held.early:
		return false, core.KeepWhyLowerQuality
	case c.step == 0 && len(k.profile.QualityOrder) > 0:
		return false, core.KeepWhyUnlisted
	}
	if held.unlisted {
		switch {
		case held.height >= k.height:
			return false, core.KeepWhyAtTarget
		case c.height > held.height:
			return true, core.KeepWhyQuality
		case c.height < held.height:
			return false, core.KeepWhyLowerQuality
		}
		return false, core.KeepWhySame
	}
	belowQuality := k.none || held.step < k.step
	if c.step > held.step {
		if !belowQuality {
			return false, core.KeepWhyAtTarget
		}
		return true, core.KeepWhyQuality
	}
	// A better score is wanted up to the profile's score, or without one for
	// as long as a better quality is.
	scoreWanted := belowQuality
	if u != nil && u.UntilScore != nil {
		scoreWanted = held.counted < *u.UntilScore
	}
	// Unsigned, so that no two scores are too far apart.
	gained := c.score > held.score && uint(c.score)-uint(held.score) >= uint(u.Gain())
	switch {
	case gained && c.group == "" && held.group != "":
		// A format can reward a name for not naming some group.
		return false, core.KeepWhyUnknownCandidate
	case gained && scoreWanted:
		return true, core.KeepWhyScore
	case c.score < held.score:
		return false, core.KeepWhyLowerScore
	case c.revision > held.revision && c.group != "" && strings.EqualFold(c.group, held.group):
		return true, core.KeepWhyRevision
	case gained:
		return false, core.KeepWhyAtTarget
	case c.score > held.score:
		return false, core.KeepWhySmallGain
	}
	return false, core.KeepWhySame
}

// CompareForKeep reports whether a release is better than the copy a title is
// kept with, by the title's stored profile alone. It asks nothing and changes
// nothing. The candidate has to be one that Keep would take: what
// SearchForKeep and RankHeldForKeep rule out is not asked again here. Another cut
// never is better (releaseparse.ReleaseCut).
//
// Sizes only ever speak against a candidate, and only when both are known. If
// they could also speak for one, three releases of which one has no known size
// could replace each other in a circle.
func (s *Service) CompareForKeep(t *core.Title, profile string, held, candidate core.KeepCopy) (core.KeepComparison, error) {
	k, err := s.keepScale(t, profile)
	if err != nil {
		return core.KeepComparison{}, err
	}
	return k.compare(held, candidate)
}

func (k keepScale) compare(held, candidate core.KeepCopy) (core.KeepComparison, error) {
	h, c, err := k.both(held, candidate, false)
	if err != nil {
		return core.KeepComparison{}, err
	}
	out := core.KeepComparison{Held: k.target(h)}
	out.Better, out.Why = k.better(h, c)
	if !out.Better || held.Size <= 0 || candidate.Size <= 0 {
		return out, nil
	}
	if h, c, err = k.both(held, candidate, true); err != nil {
		return core.KeepComparison{}, err
	}
	if better, _ := k.better(h, c); !better {
		out.Better, out.Why = false, core.KeepWhySize
	}
	return out, nil
}

func (k keepScale) both(held, candidate core.KeepCopy, sized bool) (h, c keepStanding, err error) {
	if h, err = k.stand(keepRelease(held), sized); err == nil {
		c, err = k.stand(keepRelease(candidate), sized)
	}
	h.cut, h.saidCut = releaseparse.ReleaseCut(held.Name, held.File, k.title)
	c.cut, c.saidCut = releaseparse.ReleaseCut(candidate.Name, candidate.File, k.title)
	return h, c, err
}

// KeepTargetFor is where a kept copy is with its profile's target, as a comparison says it (Held).
func (s *Service) KeepTargetFor(t *core.Title, profile string, held core.KeepCopy) (core.KeepTarget, error) {
	k, err := s.keepScale(t, profile)
	if errors.Is(err, ErrUnknownProfile) {
		return core.KeepTarget{State: core.KeepTargetUnknown, Why: core.KeepWhyUnknownProfile}, nil
	}
	if err != nil {
		return core.KeepTarget{}, err
	}
	st, err := k.stand(keepRelease(held), false)
	if err != nil {
		return core.KeepTarget{}, err
	}
	return k.target(st), nil
}

// keptGoodEnough reports whether the kept copy c can play without a search, as far
// as its quality goes: by the profile the title is kept with and what that says of
// upgrades, and by the height this play is limited to. More than that would be
// found for nobody.
func (s *Service) keptGoodEnough(c candidate, playing core.QualityProfile, held keep.Held) bool {
	s.cfgMu.RLock()
	p, ok := s.keepProfile(held.Profile)
	s.cfgMu.RUnlock()
	if !ok {
		return vaultCutoffQuality(c, playing)
	}
	if most := playing.MaxHeight; most > 0 && (p.MaxHeight == 0 || p.MaxHeight > most) {
		p.MaxHeight = most
	}
	return keptCutoffQuality(c, p)
}

// bestWithinHeight is the line for playing a copy that is kept with another profile: c has
// the best quality that this profile can have within the height that the play is held to,
// so a search could find none that is better. An unknown quality is not that, and a profile
// without an order or a maximum height names none.
func bestWithinHeight(c candidate, playing core.QualityProfile) bool {
	playing.Upgrade = nil
	step, none, ok := upgradeUntil(playing)
	if !ok || none {
		return false
	}
	if len(playing.QualityOrder) == 0 {
		return core.ResolutionTier(0, c.keys.height) >= step
	}
	return c.keys.position >= step
}

// keptCutoffQuality is the quality line for playing a kept copy without a
// search, with p the keep's own profile (keepProfile): a copy at the quality
// its upgrades stop at is good enough, and so is any while the profile
// upgrades nothing. vaultCutoffQuality is the line for every other copy.
func keptCutoffQuality(c candidate, p core.QualityProfile) bool {
	if !p.Upgrade.On() {
		return true
	}
	step, none, ok := upgradeUntil(p)
	if !ok || none {
		return vaultCutoffQuality(c, p)
	}
	if len(p.QualityOrder) == 0 {
		return core.ResolutionTier(0, c.keys.height) >= step
	}
	return c.keys.position >= step
}

package resolver

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// upgradeSettings are settings of which none is its default.
func upgradeSettings() *core.ProfileUpgrade {
	return &core.ProfileUpgrade{Allowed: new(false), UntilQuality: "webdl-720", UntilScore: new(0), MinScoreGain: new(50)}
}

// guideProfile has grouped qualities and scores by group, as a guide's has:
// FLUX 100, REPACK of anyone -20, tiny files -500.
func guideProfile(u *core.ProfileUpgrade) core.QualityProfile {
	return core.QualityProfile{Name: "guide", MaxHeight: 2160, AllowHDR: true, Upgrade: u,
		QualityOrder: []core.QualityItem{
			{Name: "Remux", Qualities: []string{"remux-2160"}},
			{Name: "HD", Qualities: []string{"bluray-1080", "webdl-1080", "webrip-1080"}},
			{Name: "720p", Qualities: []string{"webdl-720", "bluray-720", "hdtv-720"}},
		},
		CustomFormatScores: map[string]int{"flux": 100, "repack": -20, "big": 500}}
}

func compareService(t *testing.T, profiles ...core.QualityProfile) *Service {
	t.Helper()
	cfg := testCfg()
	cfg.Quality.Profiles = append(cfg.Quality.Profiles, profiles...)
	cfg.Resolver.CustomFormats = []core.CustomFormat{
		format("flux", "FLUX", nil, `[{"name":"g","implementation":"ReleaseGroupSpecification","fields":{"value":"^FLUX$"}}]`),
		format("repack", "Repack", nil, `[{"name":"r","implementation":"ReleaseTitleSpecification","fields":{"value":"\\b(repack|proper)\\d*\\b"}}]`),
		format("flux-not-small", "FLUX, not small", nil, `[{"name":"g","implementation":"ReleaseGroupSpecification","fields":{"value":"^FLUX$"}},{"name":"s","implementation":"SizeSpecification","negate":true,"fields":{"min":0,"max":10}}]`),
		format("not-flux", "Not FLUX", nil, `[{"name":"g","implementation":"ReleaseGroupSpecification","negate":true,"fields":{"value":"^FLUX$"}}]`),
		format("flux-too", "FLUX again", nil, `[{"name":"g","implementation":"ReleaseTitleSpecification","fields":{"value":"-FLUX$"}}]`),
		format("extended", "Extended", nil, `[{"name":"e","implementation":"ReleaseTitleSpecification","fields":{"value":"\\bextended\\b"}}]`),
		format("big", "Big", nil, `[{"name":"s","implementation":"SizeSpecification","fields":{"min":10,"max":100}}]`),
	}
	s := New(nil, nil, nil, cfg, Options{})
	t.Cleanup(func() { s.Close() })
	return s
}

const signal = "The.Signal.1999."

func TestCompareForKeep(t *testing.T) {
	const gib = 1 << 30
	named := func(change func(*core.QualityProfile)) core.QualityProfile {
		p := guideProfile(nil)
		change(&p)
		return p
	}
	plain := guideProfile(nil)
	graded := core.QualityProfile{MaxHeight: 1080}
	unlimited := core.QualityProfile{}
	until := func(u core.ProfileUpgrade) core.QualityProfile { return guideProfile(&u) }
	noRepack := named(func(p *core.QualityProfile) { p.CustomFormatScores = map[string]int{"flux": 100} })
	for _, tc := range []struct {
		name       string
		profile    core.QualityProfile
		held, cand string
		heldFile   string
		candFile   string
		heldSize   int64
		candSize   int64
		why, back  core.KeepWhy
		better     bool
		state      core.KeepTargetState
		stateWhy   core.KeepWhy
	}{
		{name: "a higher quality, though its score is lower", profile: plain, held: "720p.WEB-DL.x264-FLUX", cand: "1080p.WEB-DL.x264-GRP",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "qualities of one group are equal", profile: plain, held: "1080p.WEBRip.x264-GRP", cand: "1080p.BluRay.x264-GRP",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a better score below the target", profile: plain, held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			better: true, why: core.KeepWhyScore, back: core.KeepWhyLowerScore, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a better score at the target", profile: plain, held: "2160p.UHD.BluRay.REMUX.HEVC-GRP", cand: "2160p.UHD.BluRay.REMUX.HEVC-FLUX",
			why: core.KeepWhyAtTarget, back: core.KeepWhyLowerScore, state: core.KeepTargetReached},
		{name: "a better quality at the target", profile: until(core.ProfileUpgrade{UntilQuality: "webrip-1080"}), held: "1080p.WEB-DL.x264-GRP", cand: "2160p.UHD.BluRay.REMUX.HEVC-GRP",
			why: core.KeepWhyAtTarget, back: core.KeepWhyLowerQuality, state: core.KeepTargetReached},
		{name: "past the target in one step", profile: until(core.ProfileUpgrade{UntilQuality: "webrip-1080"}), held: "720p.WEB-DL.x264-GRP", cand: "2160p.UHD.BluRay.REMUX.HEVC-GRP",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a score to reach goes on at the quality", profile: until(core.ProfileUpgrade{UntilQuality: "webdl-1080", UntilScore: new(100)}), held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			better: true, why: core.KeepWhyScore, back: core.KeepWhyLowerScore, state: core.KeepTargetBelow, stateWhy: core.KeepWhyScore},
		{name: "a score of zero to reach is reached", profile: until(core.ProfileUpgrade{UntilScore: new(0)}), held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			why: core.KeepWhyAtTarget, back: core.KeepWhyLowerScore, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a gain too small", profile: until(core.ProfileUpgrade{MinScoreGain: new(101)}), held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			why: core.KeepWhySmallGain, back: core.KeepWhyLowerScore, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a gain of zero is one", profile: until(core.ProfileUpgrade{MinScoreGain: new(0)}), held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-NTB",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a repair by the group, at the target too", profile: noRepack, held: "2160p.UHD.BluRay.REMUX.HEVC-GRP", cand: "REPACK.2160p.UHD.BluRay.REMUX.HEVC-GRP",
			better: true, why: core.KeepWhyRevision, back: core.KeepWhySame, state: core.KeepTargetReached},
		{name: "the second repair", profile: noRepack, held: "REPACK.1080p.WEB-DL.x264-GRP", cand: "REPACK2.1080p.WEB-DL.x264-GRP",
			better: true, why: core.KeepWhyRevision, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "two repairs of one number", profile: noRepack, held: "REPACK.1080p.WEB-DL.x264-GRP", cand: "PROPER.1080p.WEB-DL.x264-GRP",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "another group's repair", profile: noRepack, held: "1080p.WEB-DL.x264-GRP", cand: "PROPER.1080p.WEB-DL.x264-NTB",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a repair with a lower score", profile: plain, held: "1080p.WEB-DL.x264-FLUX", cand: "PROPER.1080p.WEB-DL.x264-FLUX",
			why: core.KeepWhyLowerScore, back: core.KeepWhyScore, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "upgrades off", profile: until(core.ProfileUpgrade{Allowed: new(false)}), held: "720p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-GRP",
			why: core.KeepWhyOff, back: core.KeepWhyOff, state: core.KeepTargetOff},
		{name: "a target that fits nothing", profile: until(core.ProfileUpgrade{UntilQuality: "Raw-HD"}), held: "720p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-GRP",
			why: core.KeepWhyUnknownTarget, back: core.KeepWhyUnknownTarget, state: core.KeepTargetUnknown, stateWhy: core.KeepWhyUnknownTarget},
		{name: "a target above the maximum height", profile: named(func(p *core.QualityProfile) {
			p.MaxHeight, p.Upgrade = 1080, &core.ProfileUpgrade{UntilQuality: "remux-2160"}
		}), held: "720p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-GRP",
			why: core.KeepWhyUnknownTarget, back: core.KeepWhyUnknownTarget, state: core.KeepTargetUnknown, stateWhy: core.KeepWhyUnknownTarget},
		{name: "the best quality under the maximum height", profile: named(func(p *core.QualityProfile) { p.MaxHeight = 1080 }), held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			why: core.KeepWhyAtTarget, back: core.KeepWhyLowerScore, state: core.KeepTargetReached},
		{name: "a copy whose name says no height", profile: plain, held: "WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-GRP",
			why: core.KeepWhyUnknownCopy, back: core.KeepWhyUnknownCandidate, state: core.KeepTargetUnknown, stateWhy: core.KeepWhyUnknownCopy},
		{name: "a copy whose name says no source", profile: plain, held: "720p.x264-GRP", cand: "1080p.WEB-DL.x264-GRP",
			why: core.KeepWhyUnknownCopy, back: core.KeepWhyUnknownCandidate, state: core.KeepTargetUnknown, stateWhy: core.KeepWhyUnknownCopy},
		{name: "a copy the profile does not list any more", profile: plain, held: "480p.WEB-DL.x264-GRP", cand: "720p.WEB-DL.x264-GRP",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "by height without an order", profile: graded, held: "720p.BluRay.x264-GRP", cand: "1080p.HDTV.x264-GRP",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "the maximum height without an order", profile: graded, held: "1080p.HDTV.x264-GRP", cand: "2160p.WEB-DL.x265-GRP",
			why: core.KeepWhyAtTarget, back: core.KeepWhyLowerQuality, state: core.KeepTargetReached},
		{name: "a DVD names no height", profile: graded, held: "DVDRip.x264-GRP", cand: "720p.WEB-DL.x264-GRP",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "no order and no maximum", profile: unlimited, held: "1080p.WEB-DL.x264-GRP", cand: "2160p.WEB-DL.x265-GRP",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetNone},
		{name: "a file too small for its height", profile: plain, held: "720p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-GRP", heldSize: 4 * gib, candSize: gib / 2,
			why: core.KeepWhySize, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "one size is no size", profile: plain, held: "720p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-GRP", candSize: gib / 2,
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a size alone is no gain", profile: plain, held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-NTB", heldSize: 5 * gib, candSize: 20 * gib,
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a season pack's file has its own size", profile: plain, held: "720p.WEB-DL.x264-GRP", cand: "S01.1080p.WEB-DL.x264-GRP", heldSize: 4 * gib, candSize: gib / 2,
			why: core.KeepWhySize, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "two episodes in one file share its size", profile: plain, held: "720p.WEB-DL.x264-GRP", cand: "S01E01E02.1080p.WEB-DL.x264-GRP", heldSize: 4 * gib, candSize: 3 * gib,
			why: core.KeepWhySize, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "one episode's file of a pack of two has its own size", profile: plain, held: "720p.WEB-DL.x264-GRP", cand: "S01E01-E02.1080p.WEB-DL.x264-GRP", candFile: "Pack/The.Signal.S01E01.1080p.WEB-DL.x264-GRP.mkv", heldSize: 4 * gib, candSize: 3 * gib,
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a format that asks for no size it knows", profile: named(func(p *core.QualityProfile) { p.CustomFormatScores = map[string]int{"flux-not-small": 100} }), held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a rule that asks for the protocol", profile: named(func(p *core.QualityProfile) {
			p.CustomFormatScores = map[string]int{"rule:u": 100}
			p.ReleaseRules = []core.ReleaseRule{{ID: "u", Name: "u", Action: "prefer", Conditions: []core.ReleaseCondition{{Field: "group", Operator: "equals", Value: "FLUX"}, {Field: "protocol", Operator: "equals", Value: "usenet"}}}}
		}), held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a rule that asks a plugin", profile: named(func(p *core.QualityProfile) {
			p.CustomFormatScores = map[string]int{"rule:u": 100}
			p.ReleaseRules = []core.ReleaseRule{{ID: "u", Name: "u", Action: "prefer", Match: "any", Conditions: []core.ReleaseCondition{{Field: "group", Operator: "equals", Value: "FLUX"}, {Field: "plugin:x/y"}}}}
		}), held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "scores too far apart to subtract", profile: named(func(p *core.QualityProfile) {
			p.CustomFormatScores = map[string]int{"flux": math.MaxInt - 1, "repack": -math.MaxInt}
		}), held: "PROPER.1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			better: true, why: core.KeepWhyScore, back: core.KeepWhyLowerScore, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a maximum of 360", profile: core.QualityProfile{MaxHeight: 360, CustomFormatScores: map[string]int{"flux": 100}}, held: "360p.WEB-DL.x264-GRP", cand: "360p.WEB-DL.x264-FLUX",
			why: core.KeepWhyAtTarget, back: core.KeepWhyLowerScore, state: core.KeepTargetReached},
		{name: "a score for naming no group", profile: named(func(p *core.QualityProfile) { p.CustomFormatScores = map[string]int{"not-flux": 100} }), held: "1080p.WEB-DL.x264-FLUX", cand: "1080p.WEB-DL.x264",
			why: core.KeepWhyUnknownCandidate, back: core.KeepWhyLowerScore, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a better quality without a group", profile: plain, held: "720p.WEB-DL.x264-FLUX", cand: "1080p.WEB-DL.x264",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "scores that add up past the largest number", profile: named(func(p *core.QualityProfile) {
			p.CustomFormatScores = map[string]int{"flux": -math.MaxInt, "flux-too": -math.MaxInt}
		}), held: "1080p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-FLUX",
			why: core.KeepWhyLowerScore, back: core.KeepWhyScore, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a repair with no group", profile: noRepack, held: "1080p.WEB-DL.x264", cand: "PROPER.1080p.WEB-DL.x264",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "an upscale by its own name", profile: plain, held: "1080p.WEB-DL.x264-GRP", cand: "2160p.AI.Upscale.REMUX.HDR.HEVC-GRP",
			why: core.KeepWhyLowerQuality, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "an upscale without an order", profile: core.QualityProfile{MaxHeight: 2160, AllowHDR: true, CustomFormatScores: map[string]int{core.FormatHDR: 50}}, held: "1080p.WEB-DL.x264-GRP", cand: "2160p.60fps.WEB-DL.HDR.HEVC-GRP",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "two qualities the profile does not list", profile: plain, held: "576p.BluRay.x264-GRP", cand: "480p.HDTV.x264-FLUX",
			why: core.KeepWhyUnlisted, back: core.KeepWhyUnlisted, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "nothing listed under the maximum height", profile: named(func(p *core.QualityProfile) { p.MaxHeight = 480 }), held: "720p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-GRP",
			why: core.KeepWhyUnknownTarget, back: core.KeepWhyUnknownTarget, state: core.KeepTargetUnknown, stateWhy: core.KeepWhyUnknownTarget},
		{name: "a requirement the names do not answer", profile: named(func(p *core.QualityProfile) {
			p.ReleaseRules = []core.ReleaseRule{{ID: "r", Name: "r", Action: "require", Conditions: []core.ReleaseCondition{{Field: "audio", Operator: "equals", Value: "truehd"}},
				Fallback: []core.ReleaseCondition{{Field: "group", Operator: "equals", Value: "NTB"}}}}
		}), held: "720p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-NTB",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a file of a lower resolution than its release", profile: plain, held: "720p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-GRP", candFile: "The.Signal.S01E01.1080p/the.signal.s01e01.480p.mkv",
			why: core.KeepWhyLowerQuality, back: core.KeepWhyQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a file of a higher one", profile: plain, held: "1080p.WEB-DL.x264-GRP", cand: "720p.WEB-DL.x264-GRP", candFile: "the.signal.s01e01.2160p.mkv",
			why: core.KeepWhyLowerQuality, back: core.KeepWhyQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "the copy's own file is of a lower one", profile: plain, held: "1080p.WEB-DL.x264-GRP", heldFile: "the.signal.s01e01.480p.mkv", cand: "720p.WEB-DL.x264-GRP",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a file of a lower one keeps the copy from its target", profile: plain, held: "2160p.UHD.BluRay.REMUX.HEVC-GRP", heldFile: "the.signal.s01e01.480p.mkv", cand: "1080p.WEB-DL.x264-GRP",
			better: true, why: core.KeepWhyQuality, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a name without a resolution stays unknown", profile: plain, held: "720p.WEB-DL.x264-GRP", cand: "WEB-DL.x264-GRP", candFile: "the.signal.s01e01.2160p.mkv",
			why: core.KeepWhyUnknownCandidate, back: core.KeepWhyUnknownCopy, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a number in a file's name is no resolution", profile: plain, held: "1080p.WEB-DL.x264-GRP", heldFile: "the.signal.s01e01.1480p.480items.mkv", cand: "720p.WEB-DL.x264-GRP",
			why: core.KeepWhyLowerQuality, back: core.KeepWhyQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "nothing else that a file is called counts", profile: plain, held: "1080p.WEB-DL.x264-GRP", heldFile: "the.signal.s01e01.hdtv.x265-NTB.mkv", cand: "1080p.WEB-DL.x264-GRP",
			why: core.KeepWhySame, back: core.KeepWhySame, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
		{name: "a fallback by a release rule", profile: named(func(p *core.QualityProfile) {
			p.ReleaseRules = []core.ReleaseRule{{ID: "r", Name: "r", Action: "require", Conditions: []core.ReleaseCondition{{Field: "group", Operator: "equals", Value: "GRP"}},
				Fallback: []core.ReleaseCondition{{Field: "group", Operator: "equals", Value: "NTB"}}}}
		}), held: "720p.WEB-DL.x264-GRP", cand: "1080p.WEB-DL.x264-NTB",
			why: core.KeepWhyReleaseRule, back: core.KeepWhyLowerQuality, state: core.KeepTargetBelow, stateWhy: core.KeepWhyQuality},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.profile.Name = "guide"
			s := compareService(t, tc.profile)
			held, cand := core.KeepCopy{Name: signal + tc.held, File: tc.heldFile, Size: tc.heldSize}, core.KeepCopy{Name: signal + tc.cand, File: tc.candFile, Size: tc.candSize}
			got, err := s.CompareForKeep(matrixTitle(), "guide", held, cand)
			want := core.KeepComparison{Better: tc.better, Why: tc.why, Held: core.KeepTarget{State: tc.state, Why: tc.stateWhy}}
			if err != nil || got != want {
				t.Fatalf("%+v, %v; want %+v", got, err, want)
			}
			if target, err := s.KeepTargetFor(matrixTitle(), "guide", held); err != nil || target != want.Held {
				t.Fatalf("read alone the copy is %+v, %v", target, err)
			}
			back, err := s.CompareForKeep(matrixTitle(), "guide", cand, held)
			backBetter := tc.back == core.KeepWhyScore || tc.back == core.KeepWhyQuality || tc.back == core.KeepWhyRevision
			if err != nil || back.Why != tc.back || back.Better != backBetter || back.Better && tc.better {
				t.Fatalf("the other way %+v, %v; want %s", back, err, tc.back)
			}
		})
	}
	s := compareService(t)
	if _, err := s.CompareForKeep(matrixTitle(), "deleted", core.KeepCopy{}, core.KeepCopy{}); err != ErrUnknownProfile {
		t.Fatal(err)
	}
	if target, err := s.KeepTargetFor(matrixTitle(), "deleted", core.KeepCopy{}); err != nil || target.Why != core.KeepWhyUnknownProfile {
		t.Fatal(target, err)
	}
}

// A copy gives way only to the same cut, whatever the quality and the scores, and also
// where the torrent says it by another name or the file alone does.
func TestCompareForKeepSameCut(t *testing.T) {
	p := guideProfile(nil)
	p.CustomFormatScores = map[string]int{"flux": 100, "extended": 500}
	s := compareService(t, p)
	const low, high = "720p.WEB-DL.x264-GRP", "1080p.WEB-DL.x264-FLUX"
	const both = signal + "Theatrical.and.Extended."
	for _, tc := range []struct {
		name       string
		held, cand core.KeepCopy
		why        core.KeepWhy
	}{
		{"none and none", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: signal + high}, core.KeepWhyQuality},
		{"an Extended for none", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: signal + "Extended." + high}, core.KeepWhyOtherCut},
		{"none for an Extended", core.KeepCopy{Name: signal + "Extended." + low}, core.KeepCopy{Name: signal + high}, core.KeepWhyOtherCut},
		{"a better Extended", core.KeepCopy{Name: signal + "Extended." + low}, core.KeepCopy{Name: signal + "Extended.Cut." + high}, core.KeepWhyQuality},
		{"a worse Extended", core.KeepCopy{Name: signal + "Extended." + high}, core.KeepCopy{Name: signal + "Extended." + low}, core.KeepWhyLowerQuality},
		{"another cut", core.KeepCopy{Name: signal + "Extended." + low}, core.KeepCopy{Name: signal + "Directors.Cut." + high}, core.KeepWhyOtherCut},
		{"none for a Remastered", core.KeepCopy{Name: signal + "Remastered." + low}, core.KeepCopy{Name: signal + high}, core.KeepWhyQuality},
		{"an IMAX for none", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: signal + "IMAX." + high}, core.KeepWhyQuality},
		{"a Theatrical for none", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: signal + "Theatrical." + high}, core.KeepWhyQuality},
		{"the same own label", core.KeepCopy{Name: signal + "{edition-The Long One}." + low}, core.KeepCopy{Name: signal + "{edition-the long one}." + high}, core.KeepWhyQuality},
		{"another own label", core.KeepCopy{Name: signal + "{edition-The Long One}." + low}, core.KeepCopy{Name: signal + "{edition-The Short One}." + high}, core.KeepWhyOtherCut},
		{"the kept file is Extended", core.KeepCopy{Name: signal + low, File: signal + "Extended.mkv"}, core.KeepCopy{Name: signal + high}, core.KeepWhyOtherCut},
		{"the file is Extended", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: signal + high, File: "a/" + signal + "Extended.mkv"}, core.KeepWhyOtherCut},
		{"both cuts, the file of none", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: both + high, File: signal + "Theatrical.mkv"}, core.KeepWhyQuality},
		{"both cuts, the file of the other", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: both + high, File: signal + "Extended.mkv"}, core.KeepWhyOtherCut},
		{"none for a US Cut", core.KeepCopy{Name: signal + "US.Cut." + low}, core.KeepCopy{Name: signal + high}, core.KeepWhyOtherCut},
		{"the same US Cut", core.KeepCopy{Name: signal + "US.Cut." + low}, core.KeepCopy{Name: signal + "U.S.Cut." + high}, core.KeepWhyQuality},
		{"a cut before the year", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: "The.Signal.Extended.1999." + high}, core.KeepWhyOtherCut},
		{"the same before and after the year", core.KeepCopy{Name: signal + "Extended." + low}, core.KeepCopy{Name: "The.Signal.Extended.1999." + high}, core.KeepWhyQuality},
		{"the file has it before the year", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: signal + high, File: "The Signal Extended (1999).mkv"}, core.KeepWhyOtherCut},
		{"a name that says nothing, for none", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: "The Signal 1999"}, core.KeepWhyUnknownCandidate},
		{"a name that says nothing, for an Extended", core.KeepCopy{Name: signal + "Extended." + low}, core.KeepCopy{Name: "The Signal 1999"}, core.KeepWhyUnknownCandidate},
		{"none for a workprint", core.KeepCopy{Name: signal + "WORKPRINT." + low}, core.KeepCopy{Name: signal + high}, core.KeepWhyQuality},
		// Such a name says no quality, and still that the torrent is another cut.
		{"a name with Theatrical alone, for an Extended", core.KeepCopy{Name: signal + "Extended." + low}, core.KeepCopy{Name: "The Signal 1999 Theatrical"}, core.KeepWhyOtherCut},
		{"a name with a cut alone", core.KeepCopy{Name: signal + low}, core.KeepCopy{Name: "The Signal 1999 Extended"}, core.KeepWhyOtherCut},
	} {
		got, err := s.CompareForKeep(matrixTitle(), "guide", tc.held, tc.cand)
		if err != nil || got.Why != tc.why || got.Better != (tc.why == core.KeepWhyQuality) {
			t.Errorf("%s: %+v, %v; want %s", tc.name, got, err, tc.why)
		}
	}
}

// A copy of a quality that the profile does not list gives way only to a listed one of a
// higher resolution, while it is below the resolution of the quality to stop at itself:
// not for a score, nor for a repair. A recording from a cinema gives way to all others.
func TestCompareForKeepUnlistedCopy(t *testing.T) {
	listed := map[int]string{720: "720p.WEB-DL.x264", 1080: "1080p.WEB-DL.x264", 2160: "2160p.WEB-DL.x265"}
	profile := func(until string, items ...core.QualityItem) core.QualityProfile {
		return core.QualityProfile{Name: "guide", MaxHeight: 2160, QualityOrder: items, Upgrade: &core.ProfileUpgrade{UntilQuality: until, UntilScore: new(1000)}, CustomFormatScores: map[string]int{"flux": 100}}
	}
	item := func(q ...string) core.QualityItem { return core.QualityItem{Qualities: q} }
	three := []core.QualityItem{item("webdl-2160"), item("webdl-1080"), item("webdl-720")}
	low := profile("", item("webdl-2160", "webdl-1080", "webdl-720"))
	low.MaxHeight = 1080
	for _, p := range []struct {
		name string
		core.QualityProfile
		stop int
	}{
		{"up to the best", profile("", three...), 2160},
		{"up to the second", profile("webdl-1080", three...), 1080},
		{"up to the last", profile("webdl-720", three...), 720},
		{"a group of all", profile("", item("webdl-720", "webdl-2160", "webdl-1080")), 2160},
		{"a group of all, up to one of it", profile("webdl-1080", item("webdl-2160", "webdl-1080", "webdl-720")), 1080},
		{"a group of all, under a maximum height", low, 1080},
	} {
		s := compareService(t, p.QualityProfile)
		for _, held := range []struct {
			name   string
			height int // 0 is lower than everything
		}{
			{"480p.WEB-DL.x264", 480}, {"DVDRip.x264", 480}, {"720p.HDTV.x264", 720}, {"1080p.HDTV.x264", 1080}, {"1080p.BluRay.REMUX.AVC", 1080}, {"2160p.UHD.BluRay.REMUX.HEVC", 2160},
			{"2160p.AI.Upscale.BluRay.x265", 1080}, {"1080p.HDCAM.x264", 0}, {"2160p.TS.x264", 0}, {"720p.DVDSCR.x264", 0}, {"1080p.WORKPRINT.x264", 0},
		} {
			is := core.KeepCopy{Name: signal + held.name + "-FLUX"}
			target := core.KeepTarget{State: core.KeepTargetBelow, Why: core.KeepWhyQuality}
			if held.height >= p.stop {
				target = core.KeepTarget{State: core.KeepTargetReached, Why: core.KeepWhyUnlisted}
			}
			if got, err := s.KeepTargetFor(matrixTitle(), "guide", is); err != nil || got != target {
				t.Errorf("%s: %s is %+v, %v; want %+v", p.name, held.name, got, err, target)
			}
			for height, quality := range listed {
				for _, revision := range []string{"", "PROPER."} {
					c := core.KeepCopy{Name: signal + revision + quality + "-FLUX"}
					got, err := s.CompareForKeep(matrixTitle(), "guide", is, c)
					if want := height > held.height && held.height < p.stop; err != nil || got.Better != want || want && got.Why != core.KeepWhyQuality {
						t.Errorf("%s: %s over %s: %+v, %v; want %v", p.name, c.Name, held.name, got, err, want)
					}
					if back, err := s.CompareForKeep(matrixTitle(), "guide", c, is); err != nil || back.Better {
						t.Errorf("%s: %s over %s: %+v, %v", p.name, held.name, c.Name, back, err)
					}
				}
			}
			for _, other := range []string{"PROPER." + held.name, "2160p.BluRay.x265", "1080p.HDCAM.x265"} {
				if got, err := s.CompareForKeep(matrixTitle(), "guide", is, core.KeepCopy{Name: signal + other + "-FLUX"}); err != nil || got.Better {
					t.Errorf("%s: %s over %s, neither listed: %+v, %v", p.name, other, held.name, got, err)
				}
			}
		}
	}
	// Neither replaces a real release, also where the profile goes by the height alone.
	plain := compareService(t, core.QualityProfile{Name: "guide", MaxHeight: 2160})
	for _, early := range []string{"1080p.WORKPRINT.x264-GRP", "1080p.HDCAM.x264-GRP"} {
		real, is := core.KeepCopy{Name: signal + "720p.WEB-DL.x264-GRP"}, core.KeepCopy{Name: signal + early}
		if got, err := plain.CompareForKeep(matrixTitle(), "guide", real, is); err != nil || got.Better {
			t.Errorf("%s over a real one: %+v, %v", early, got, err)
		}
	}
	// A cinema's recording that is listed is of its step, and no better than one that is not.
	s := compareService(t, profile("", item("webdl-1080"), item("cam-1080")))
	cam, web := core.KeepCopy{Name: signal + "1080p.HDCAM.x264-GRP"}, core.KeepCopy{Name: signal + "1080p.WEB-DL.x264-GRP"}
	if got, err := s.CompareForKeep(matrixTitle(), "guide", cam, web); err != nil || !got.Better {
		t.Errorf("over a listed recording: %+v, %v", got, err)
	}
	if got, err := s.CompareForKeep(matrixTitle(), "guide", core.KeepCopy{Name: signal + "720p.HDTV.x264-GRP"}, cam); err != nil || got.Better {
		t.Errorf("a listed recording over what is not listed: %+v, %v", got, err)
	}
}

// Two releases are of one quality exactly where a comparison with a kept copy does
// not go by their quality, whatever the profile.
func TestSameQualityIsWhatIsCompared(t *testing.T) {
	order, height, any := guideProfile(nil), core.QualityProfile{Name: "height", MaxHeight: 2160}, core.QualityProfile{Name: "any"}
	s := compareService(t, order, height, any)
	names := []string{"2160p.UHD.BluRay.REMUX.HEVC-GRP", "2160p.WEB-DL.x265-GRP", "1080p.WEB-DL.x264-GRP", "1080p.BluRay.x264-GRP", "1080p.HDTV.x264-GRP", "1080p.x264-GRP",
		"AI.Upscaled.1080p.WEB-DL.x264-GRP", "720p.HDTV.x264-GRP", "720p.WEB-DL.x264-GRP", "DVDRip.x264-GRP", "480p.WEB-DL.x264-GRP", "WEB-DL.x264-GRP"}
	seen := map[bool]int{}
	for _, p := range []core.QualityProfile{order, height, any} {
		for _, a := range names {
			for _, b := range names {
				got := s.KeepSameQuality(p.Name, keepRelease(core.KeepCopy{Name: signal + a}), keepRelease(core.KeepCopy{Name: signal + b}))
				there, err := s.CompareForKeep(matrixTitle(), p.Name, core.KeepCopy{Name: signal + a}, core.KeepCopy{Name: signal + b})
				back, berr := s.CompareForKeep(matrixTitle(), p.Name, core.KeepCopy{Name: signal + b}, core.KeepCopy{Name: signal + a})
				if err != nil || berr != nil {
					t.Fatal(err, berr)
				}
				want := !slices.ContainsFunc([]core.KeepWhy{there.Why, back.Why}, func(w core.KeepWhy) bool {
					return slices.Contains([]core.KeepWhy{core.KeepWhyQuality, core.KeepWhyLowerQuality, core.KeepWhyUnknownCopy, core.KeepWhyUnknownCandidate}, w)
				})
				if there.Why == core.KeepWhyUnlisted || there.Why == core.KeepWhyUnknownCopy && back.Why == there.Why {
					continue // nothing is compared with it: by what their names do say (TestKeepSameQuality)
				}
				if seen[got]++; got != want {
					t.Errorf("%s: %s and %s are of one quality: %v, compared: %s, %s", p.Name, a, b, got, there.Why, back.Why)
				}
			}
		}
	}
	if seen[true] < 20 || seen[false] < 20 {
		t.Errorf("compared %v", seen)
	}
}

// Whatever replaces whatever, no row of replacements of any length comes back
// to a release it left, for every mix of known and unknown sizes.
func TestCompareForKeepNeverReturns(t *testing.T) {
	var copies []core.KeepCopy
	for _, quality := range []string{"2160p.UHD.BluRay.REMUX.HEVC", "2160p.WEB-DL.x265", "1080p.BluRay.x264", "1080p.WEB-DL.x264", "720p.WEB-DL.x264", "480p.WEB-DL.x264", "1080p.x264", "WEB-DL.x264", "2160p.AI.Upscale.WEB-DL.x265", "480p.HDTV.x264", "1080p.HDTV.x264", "2160p.HDTV.x265", "1080p.HDCAM.x264", "720p.DVDSCR.x264"} {
		for _, revision := range []string{"", "PROPER.", "REPACK2."} {
			for _, group := range []string{"-FLUX", "-GRP", ""} {
				for _, size := range []int64{0, 1 << 29, 20 << 30} {
					copies = append(copies, core.KeepCopy{Name: signal + revision + quality + group, Size: size})
				}
			}
		}
	}
	for _, file := range []string{"", "The.Signal.S01E01.mkv"} {
		copies = append(copies, core.KeepCopy{Name: "The.Signal.S01E01E02.1080p.WEB-DL.x264-FLUX", File: file, Size: 3 << 30})
	}
	for _, group := range []string{"-FLUX", "-GRP", ""} {
		copies = append(copies, core.KeepCopy{Name: signal + "1080p.BluRay.TrueHD.x264" + group}, core.KeepCopy{Name: signal + "720p.BluRay.AAC.x264" + group})
	}
	for _, cut := range []string{"Extended.", "Unrated.", "IMAX."} {
		for _, name := range []string{"1080p.WEB-DL.x264-FLUX", "720p.WEB-DL.x264-GRP"} {
			copies = append(copies, core.KeepCopy{Name: signal + cut + name}, core.KeepCopy{Name: signal + cut + name, File: signal + "Theatrical.mkv"})
		}
	}
	cuts := make([]string, len(copies))
	for i, c := range copies {
		cuts[i], _ = releaseparse.ReleaseCut(c.Name, c.File, nil)
	}
	ruled := guideProfile(nil)
	ruled.CustomFormatScores = map[string]int{"flux": 100, "not-flux": 30, "rule:p": 40}
	ruled.ReleaseRules = []core.ReleaseRule{
		{ID: "r", Name: "r", Action: "require", Conditions: []core.ReleaseCondition{{Field: "audio", Operator: "equals", Value: "truehd"}}, Fallback: []core.ReleaseCondition{{Field: "group", Operator: "equals", Value: "FLUX"}}},
		{ID: "p", Name: "p", Action: "prefer", Conditions: []core.ReleaseCondition{{Field: "audio", Operator: "equals", Value: "truehd"}}},
	}
	native, _ := core.FindProfile(config.DefaultQuality().Profiles, "4K")
	native.Name = "guide"
	noRepack := guideProfile(&core.ProfileUpgrade{UntilQuality: "bluray-1080", UntilScore: new(math.MaxInt32)})
	delete(noRepack.CustomFormatScores, "repack")
	for name, p := range map[string]core.QualityProfile{
		"plain": guideProfile(nil), "score to reach": guideProfile(&core.ProfileUpgrade{UntilScore: new(1000), MinScoreGain: new(0)}),
		"revisions not scored": noRepack, "a negated size": {Name: "guide", QualityOrder: guideProfile(nil).QualityOrder, CustomFormatScores: map[string]int{"flux-not-small": 100, "big": 50}}, "shipped": native, "release rules": ruled, "height": {Name: "guide", MaxHeight: 2160}, "unlimited": {Name: "guide", CustomFormatScores: map[string]int{"flux": 100, "big": 500}},
	} {
		t.Run(name, func(t *testing.T) {
			k, err := compareService(t, p).keepScale(matrixTitle(), "guide")
			if err != nil {
				t.Fatal(err)
			}
			next := make([][]int, len(copies))
			swaps := 0
			for i, held := range copies {
				for j, c := range copies {
					got, err := k.compare(held, c)
					if err != nil {
						t.Fatal(err)
					}
					if got.Better && cuts[i] != cuts[j] {
						t.Errorf("%+v gives way to another cut, %+v", held, c)
					}
					if got.Better {
						next[i] = append(next[i], j)
						swaps++
					}
				}
			}
			if swaps == 0 {
				t.Fatal("nothing is better than anything")
			}
			const open, done = 1, 2
			state := make([]int, len(copies))
			var walk func(i int)
			walk = func(i int) {
				state[i] = open
				for _, j := range next[i] {
					if state[j] == open {
						t.Fatalf("a row of replacements returns to %+v from %+v", copies[j], copies[i])
					}
					if state[j] == 0 {
						walk(j)
					}
				}
				state[i] = done
			}
			for i := range copies {
				if state[i] == 0 {
					walk(i)
				}
			}
		})
	}
}

// Without upgrade settings the line for a kept copy is the line for every
// other one.
func TestKeptCutoffQuality(t *testing.T) {
	order := guideProfile(nil)
	height := core.QualityProfile{MaxHeight: 1080}
	at := func(position, height int) candidate {
		return candidate{keys: rankKeys{position: position, height: height}}
	}
	for _, p := range []core.QualityProfile{order, height, {}} {
		for position := range 4 {
			for _, h := range []int{0, 480, 720, 1080, 2160} {
				if c := at(position, h); keptCutoffQuality(c, p) != vaultCutoffQuality(c, p) {
					t.Errorf("%s: position %d, height %d differs", p.Name, position, h)
				}
			}
		}
	}
	with := func(p core.QualityProfile, u core.ProfileUpgrade) core.QualityProfile { p.Upgrade = &u; return p }
	for _, tc := range []struct {
		name string
		p    core.QualityProfile
		c    candidate
		want bool
	}{
		{"at the target", with(order, core.ProfileUpgrade{UntilQuality: "webdl-1080"}), at(2, 1080), true},
		{"above it", with(order, core.ProfileUpgrade{UntilQuality: "webdl-1080"}), at(3, 2160), true},
		{"below it", with(order, core.ProfileUpgrade{UntilQuality: "webdl-1080"}), at(1, 720), false},
		{"upgrades off", with(order, core.ProfileUpgrade{Allowed: new(false)}), at(0, 0), true},
		{"a target that fits nothing", with(order, core.ProfileUpgrade{UntilQuality: "Raw-HD"}), at(2, 1080), false},
		{"not listed, whatever its height", with(order, core.ProfileUpgrade{UntilQuality: "webdl-1080"}), at(0, 2160), false},
		{"a target that fits nothing, the best", with(order, core.ProfileUpgrade{UntilQuality: "Raw-HD"}), at(3, 2160), true},
	} {
		if got := keptCutoffQuality(tc.c, tc.p); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

// The settings for kept titles are in nothing that plays: not in the profile
// it gets, in none of the keys it is remembered by, and not in what it picks.
func TestUpgradeSettingsAreNotPlays(t *testing.T) {
	with := testCfg()
	with.Quality.Profiles = slices.Clone(with.Quality.Profiles)
	for i := range with.Quality.Profiles {
		with.Quality.Profiles[i].Upgrade = upgradeSettings()
	}
	type seen struct{ Profiles, Identity, Vault, Flight, Feed, Menu, Order string }
	read := func(cfg config.Config) (out seen) {
		s := New(&fakeIndexer{releases: consoleReleases()}, nil, nil, cfg, Options{})
		t.Cleanup(func() { s.Close() })
		for _, caps := range []core.ClientCaps{appleTVCaps(), webCaps(), {Download: true, MaxHeight: 720}} {
			p := SelectProfile(cfg.Quality, caps, nil) // from the settings as they are stored
			b, err := json.Marshal([]any{p, s.ProfileForTitle(t.Context(), caps, nil, matrixTitle())})
			if err != nil {
				t.Fatal(err)
			}
			req := core.ResolveRequest{Title: matrixTitle(), Client: caps}
			out.Profiles += string(b)
			out.Identity += p.SelectionIdentity()
			out.Vault += ProfileFingerprint(p, nil)
			out.Flight += flightKey(req, p)
			menu, err := s.detailVariantKey(req, 0, false)
			if err != nil {
				t.Fatal(err)
			}
			out.Menu += fmt.Sprintf("%x", menu)
			search := s.searchRequest(t.Context(), matrixTitle())
			ranked, _, err := s.rankCandidatesWith(t.Context(), req, search, p, s.normalizeSearchResults(search, consoleReleases()), nil, "", rankEnv{})
			if err != nil || len(ranked) == 0 && !caps.Download {
				t.Fatal(len(ranked), err)
			}
			for _, c := range ranked {
				out.Order += fmt.Sprintf("%s %v,", c.rel.ID, c.cf)
			}
		}
		for _, p := range cfg.Quality.Profiles {
			out.Identity += p.SelectionIdentity() // of a profile nobody selected
		}
		e, err := s.feedEvaluationForMedia(t.Context(), core.MediaMovie)
		if err != nil {
			t.Fatal(err)
		}
		out.Feed = e.Key()
		return out
	}
	if a, b := read(testCfg()), read(with); a != b {
		t.Fatalf("playing changed:\n%+v\n%+v", a, b)
	}
	if with.Quality.Profiles[0].Upgrade == nil {
		t.Fatal("the stored settings were changed")
	}
	s := New(nil, nil, nil, with, Options{})
	defer s.Close()
	if k, err := s.keepScale(nil, "4K"); err != nil || k.profile.Upgrade == nil || k.profile.Upgrade.UntilQuality != "webdl-720" {
		t.Fatalf("Keep does not see them: %+v, %v", k.profile.Upgrade, err)
	}
}

// A profile's settings come over as they are, false and zero told from absent,
// are the same after a save and a load, and a sync finds nothing to change.
func TestImportUpgradeSettings(t *testing.T) {
	const items = `"items":[{"name":"Remux-1080p","allowed":true},{"name":"WEB 1080p","allowed":true,"items":["WEBRip-1080p","BR-DISK","WEBDL-1080p"]},
		{"name":"Raw-HD","allowed":true},{"name":"Bluray-720p","allowed":false}]`
	u := func(allowed *bool, until string, score, gain *int) *core.ProfileUpgrade {
		return &core.ProfileUpgrade{Allowed: allowed, UntilQuality: until, UntilScore: score, MinScoreGain: gain}
	}
	for _, tc := range []struct {
		name, app, fields string
		want              *core.ProfileUpgrade
		warns             bool
	}{
		{"a film profile", AppRadarr, `"language":"Original","upgradeAllowed":true,"cutoff":"Remux-1080p","cutoffFormatScore":10000,"minUpgradeFormatScore":1,`, u(new(true), "remux-1080", new(10000), new(1)), false},
		{"an episode profile, a group", AppSonarr, `"trash_quality_definition":"series","upgradeAllowed":true,"cutoff":"WEB 1080p","cutoffFormatScore":10000,`, u(new(true), "webrip-1080", new(10000), nil), false},
		{"a quality of a group", AppRadarr, `"cutoff":"WEBDL-1080p",`, u(nil, "webdl-1080", nil, nil), false},
		{"an unknown quality of a group", AppRadarr, `"cutoff":"BR-DISK",`, u(nil, "unknown:BR-DISK", nil, nil), true},
		{"off, with a quality that is off", AppRadarr, `"upgradeAllowed":false,"cutoff":"Bluray-720p",`, u(new(false), "unknown:Bluray-720p", nil, nil), true},
		{"nothing said", AppRadarr, ``, nil, false},
		{"null", AppRadarr, `"upgradeAllowed":null,"cutoff":null,"cutoffFormatScore":null,`, nil, false},
		{"false and zero", AppRadarr, `"upgradeAllowed":false,"cutoffFormatScore":0,"minUpgradeFormatScore":0,`, u(new(false), "", new(0), new(0)), false},
		{"a quality Ether has not", AppRadarr, `"upgradeAllowed":true,"cutoff":"Raw-HD",`, u(new(true), "unknown:Raw-HD", nil, nil), true},
		{"a quality that is off", AppRadarr, `"cutoff":"Bluray-720p",`, u(nil, "unknown:Bluray-720p", nil, nil), true},
		{"a group named like a quality, off", AppSonarr, `"cutoff":"webdl-1080",`, u(nil, "unknown:webdl-1080", nil, nil), true},
		{"a number", AppRadarr, `"cutoff":1001,`, u(nil, "unknown:1001", nil, nil), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"trash_id":"p","name":"P",` + tc.fields + items + `,"formatItems":{}}`
			f := newSyncFixture(t, map[string]string{tc.app + "/quality-profiles/p.json": raw}, config.Defaults(""))
			loaded, err := f.syncer.deps.Guides.loadTrashImport(t.Context(), tc.app, "p", "", nil)
			if err != nil || loaded.parseErr != nil {
				t.Fatal(err, loaded.parseErr)
			}
			plan := PlanQualityImport(loaded.profile, loaded.app, loaded.formats, f.cfg)
			if warned := slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.HasPrefix(w, "Upgrades stop ") }); warned != tc.warns {
				t.Errorf("warnings %q", plan.Warnings)
			}
			if err := plan.Apply(&f.cfg, ""); err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(f.cfg)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "config.json"), b, 0o600); err != nil {
				t.Fatal(err)
			}
			stored, err := config.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			f.cfg = stored.Clone()
			got, _ := core.FindProfile(f.cfg.Quality.Profiles, "P")
			if !sameUpgrade(got.Upgrade, tc.want) {
				t.Fatalf("stored %s, want %s", asJSON(got.Upgrade), asJSON(tc.want))
			}
			report, err := f.syncer.Sync(t.Context())
			if err != nil || report.ProfilesUpdated != 0 {
				t.Fatalf("a sync of the same profile: %+v, %v", report, err)
			}
			// A profile imported before the settings were read gets them.
			i := slices.IndexFunc(f.cfg.Quality.Profiles, func(p core.QualityProfile) bool { return p.Name == "P" })
			f.cfg.Quality.Profiles[i].Upgrade = nil
			report, err = f.syncer.Sync(t.Context())
			if err != nil || !sameUpgrade(f.cfg.Quality.Profiles[i].Upgrade, tc.want) {
				t.Fatalf("after a sync %s, %v", asJSON(f.cfg.Quality.Profiles[i].Upgrade), err)
			}
			if warned := strings.Contains(strings.Join(report.Warnings, ""), "Upgrades stop at "); warned != tc.warns {
				t.Errorf("the sync says %q", report.Warnings)
			}
			// Off stays off, and the rest with it; without that the guide has its way.
			f.cfg.Quality.Profiles[i].Upgrade = upgradeSettings()
			if _, err = f.syncer.Sync(t.Context()); err != nil || !sameUpgrade(f.cfg.Quality.Profiles[i].Upgrade, upgradeSettings()) {
				t.Fatalf("switched off, after a sync %s, %v", asJSON(f.cfg.Quality.Profiles[i].Upgrade), err)
			}
			on := func(allowed *bool) *core.ProfileUpgrade {
				u := upgradeSettings()
				u.Allowed = allowed
				return u
			}
			for _, allowed := range []*bool{nil, new(true)} {
				f.cfg.Quality.Profiles[i].Upgrade = on(allowed)
				if _, err = f.syncer.Sync(t.Context()); err != nil || !sameUpgrade(f.cfg.Quality.Profiles[i].Upgrade, tc.want) {
					t.Fatalf("edited but on, after a sync %s, want %s, %v", asJSON(f.cfg.Quality.Profiles[i].Upgrade), asJSON(tc.want), err)
				}
			}
			// A guide that says nothing of it any more takes it away.
			f.cfg.Quality.Profiles[i].Upgrade = on(nil)
			f.gh.mu.Lock()
			f.gh.files[tc.app+"/quality-profiles/p.json"] = strings.Replace(raw, tc.fields, "", 1)
			f.gh.mu.Unlock()
			f.syncer.deps.Guides = f.gh.guides(nil) // nothing remembered
			if _, err = f.syncer.Sync(t.Context()); err != nil || f.cfg.Quality.Profiles[i].Upgrade != nil {
				t.Fatalf("a guide without them leaves %s, %v", asJSON(f.cfg.Quality.Profiles[i].Upgrade), err)
			}
		})
	}
}

func sameUpgrade(a, b *core.ProfileUpgrade) bool { return asJSON(a) == asJSON(b) }

func asJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// A database's profile says where its upgrades stop on the quality itself, also
// on one that is not enabled.
func TestImportDictionarryUpgradeSettings(t *testing.T) {
	files := maps.Clone(dictionarryTestFiles())
	files["ops/2.upgrades.sql"] = `
		UPDATE quality_profile_qualities SET upgrade_until = 0 WHERE quality_profile_name = '1080p Efficient';
		INSERT INTO quality_profile_qualities (quality_profile_name, quality_name, position, enabled, upgrade_until) VALUES ('1080p Efficient', 'Bluray-720p', 1, 0, 1);
		UPDATE quality_profiles SET upgrades_allowed = 0, upgrade_until_score = 0 WHERE name = '1080p Efficient';`
	archive := buildDictionarryTarGz(t, files)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	t.Cleanup(srv.Close)
	d := NewDictionarry(DictionarryOptions{ArchiveURL: srv.URL + "/database-v2.tar.gz"})
	for id, want := range map[string]*core.ProfileUpgrade{
		"2160p-remux":     {Allowed: new(true), UntilQuality: "remux-2160", UntilScore: new(1000000), MinScoreGain: new(1)},
		"1080p-efficient": {Allowed: new(false), UntilQuality: "unknown:Bluray-720p", UntilScore: new(0), MinScoreGain: new(1)},
	} {
		imp, _, err := d.Import(t.Context(), AppRadarr, id)
		if err != nil || !sameUpgrade(imp.Profile.Upgrade, want) {
			t.Errorf("%s: %s, %v; want %s", id, asJSON(imp.Profile.Upgrade), err, asJSON(want))
		}
		if slices.Contains(imp.Profile.AllowedQualities, "bluray-720") {
			t.Errorf("%s takes a quality that is off", id)
		}
	}
}

// The server's language is no rule of the profile, and a check that does not
// finish is no score.
func TestCompareForKeepFixedInputs(t *testing.T) {
	title := matrixTitle()
	title.Language = "ja"
	english, french := core.KeepCopy{Name: signal + "1080p.WEB-DL.ENGLISH.x264-GRP"}, core.KeepCopy{Name: signal + "1080p.WEB-DL.FRENCH.x264-GRP"}
	for _, language := range []string{"en-US", "fr-FR"} {
		cfg := testCfg()
		cfg.Catalog.Language = language
		s := New(nil, nil, nil, cfg, Options{})
		t.Cleanup(func() { s.Close() })
		for _, pair := range [][2]core.KeepCopy{{english, french}, {french, english}} {
			if got, err := s.CompareForKeep(title, "4K", pair[0], pair[1]); err != nil || got.Better {
				t.Errorf("server in %s: %s over %s: %+v, %v", language, pair[1].Name, pair[0].Name, got, err)
			}
		}
	}
	// How a revision is told from any other match: by the name without it.
	scorer, err := NewFormatScorer([]core.CustomFormat{format("repack", "Repack", nil, `[{"name":"r","implementation":"ReleaseTitleSpecification","fields":{"value":"proper"}}]`)})
	if err != nil {
		t.Fatal(err)
	}
	scorer.plain = func([]compiledSpec, string) (bool, error) { return false, errFormatTimeout }
	k, err := compareService(t, guideProfile(nil)).keepScale(title, "guide")
	if err != nil {
		t.Fatal(err)
	}
	proper := keepRelease(core.KeepCopy{Name: signal + "PROPER.1080p.WEB-DL.x264-GRP"})
	k.byName.scorer = scorer
	if _, err := k.stand(proper, false); err != nil {
		t.Fatalf("for playing it is a match all the same: %v", err)
	}
	k.byName.scorer = scorer.forKeep(false)
	if st, err := k.stand(proper, false); !errors.Is(err, errFormatTimeout) {
		t.Fatalf("a check that did not finish: %+v, %v", st, err)
	}
}

func TestKeepRevision(t *testing.T) {
	for name, want := range map[string]int{
		"Film.2020.1080p.WEB-DL.x264-GRP": 1, "Film.2020.PROPER.1080p.WEB-DL.x264-GRP": 2, "Film.2020.REPACK.1080p.WEB-DL.x264-GRP": 2,
		"Film.2020.REPACK2.1080p.WEB-DL.x264-GRP": 3, "Film_2020_REPACK3_1080p_WEB-DL_x264-GRP": 4,
		"[Group] Show - 05 [1080p].mkv": 1, "[Group] Show - 05v2 [1080p].mkv": 2, "[Group] Show - 05v3 [1080p].mkv": 3,
	} {
		if got := keepRevision(keepRelease(core.KeepCopy{Name: name})); got != want {
			t.Errorf("%s: %d, want %d", name, got, want)
		}
	}
	noRepack := guideProfile(nil)
	noRepack.CustomFormatScores = nil
	noRepack.QualityOrder = []core.QualityItem{{Qualities: []string{"unknown-1080", "webdl-1080"}}}
	s := compareService(t, noRepack)
	v2, v3 := core.KeepCopy{Name: "[Group] Show - 05v2 [1080p].mkv"}, core.KeepCopy{Name: "[Group] Show - 05v3 [1080p].mkv"}
	if got, err := s.CompareForKeep(nil, "guide", v2, v3); err != nil || !got.Better || got.Why != core.KeepWhyRevision {
		t.Errorf("v3 over v2: %+v, %v", got, err)
	}
	if got, err := s.CompareForKeep(nil, "guide", v3, v2); err != nil || got.Better {
		t.Errorf("v2 over v3: %+v, %v", got, err)
	}
}

// One rule says what is of one quality, wherever that is asked: for every profile the steps
// of a search and KeepSameQuality agree, a fallback is below all that is none, and the
// resolution counts where the order says nothing.
func TestStepsAreQualities(t *testing.T) {
	names := []string{"2160p.WEB-DL.HDR.H.265", "2160p.WEB-DL.H.265", "1080p.BluRay.x264", "1080p.WEB-DL.H.264", "1080p.WEBRip.x264", "720p.WEB-DL.H.264", "WEB-DL.H.264", "WEB-DL.H.265", "BluRay.x264", "HC.1080p.BluRay.x264"}
	hdr := []core.ReleaseRule{{ID: "r", Name: "HDR", Action: "require", Conditions: []core.ReleaseCondition{{Field: "hdr", Operator: "equals", Value: "hdr10"}}, Fallback: []core.ReleaseCondition{{Field: "protocol", Operator: "equals", Value: "torrent"}}}}
	q := func(name string) string {
		r := parsedRow(core.Release{Name: "The.Signal.1999." + name + "-GRP"})
		return core.ReleaseQualityName(r.Info, r.Info.Height)
	}
	order := []core.QualityItem{{Qualities: []string{q("2160p.WEB-DL.H.265")}}, {Qualities: []string{q("1080p.BluRay.x264")}}, {Name: "WEB", Qualities: []string{q("1080p.WEB-DL.H.264"), q("1080p.WEBRip.x264")}}}
	for _, tc := range []struct {
		name   string
		change func(*core.QualityProfile)
		want   string // the places of names, best first
	}{
		{"an order", func(p *core.QualityProfile) { p.QualityOrder = order }, "01|2|34|5|8|67|9"},
		{"no order", func(p *core.QualityProfile) { p.QualityOrder = nil }, "01|234|5|8|67|9"},
		{"an order that lists little", func(p *core.QualityProfile) { p.QualityOrder = order[1:2] }, "2|01|34|5|8|67|9"},
		{"an order and a fallback", func(p *core.QualityProfile) { p.QualityOrder, p.ReleaseRules = order, hdr }, "0|1|2|34|5|8|67|9"},
		{"no order and a fallback", func(p *core.QualityProfile) { p.QualityOrder, p.ReleaseRules = nil, hdr }, "0|1|234|5|8|67|9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Quality.Rules = nil
			p := core.QualityProfile{Name: "p"}
			tc.change(&p)
			cfg.Quality.Profiles = []core.QualityProfile{p}
			var rows []core.Release
			for i, name := range names {
				r := parsedRow(core.Release{ID: fmt.Sprint(i), Name: "The.Signal.1999." + name + "-GRP", IndexerID: "tor", InfoHash: fmt.Sprintf("%040x", i+1), Protocol: core.ProtocolTorrent, Size: 8e9})
				rows = append(rows, r)
			}
			s := New(&fakeIndexer{releases: rows}, nil, nil, cfg, Options{})
			t.Cleanup(func() { _ = s.Close() })
			r, err := s.ReviewForKeep(t.Context(), matrixTitle(), core.KeepAsker{Profile: "p"})
			if err != nil || len(r.Eligible) != len(names) {
				t.Fatal(len(r.Eligible), r.RuledOut, err)
			}
			steps, of := map[int][]string{}, map[string]int{}
			for i, e := range r.Eligible {
				steps[r.Steps[i]] = append(steps[r.Steps[i]], e.ID)
				of[e.ID] = r.Steps[i]
			}
			var got []string
			for _, step := range slices.SortedFunc(func(yield func(int) bool) {
				for s := range steps {
					if !yield(s) {
						return
					}
				}
			}, func(a, b int) int { return cmp.Compare(b, a) }) {
				slices.Sort(steps[step])
				got = append(got, strings.Join(steps[step], ""))
			}
			if out := strings.Join(got, "|"); out != tc.want {
				t.Errorf("%s, want %s", out, tc.want)
			}
			for _, a := range rows {
				for _, b := range rows {
					if same := s.KeepSameQuality("p", a, b); same != (of[a.ID] == of[b.ID]) {
						t.Errorf("%s and %s: %v", a.Name, b.Name, same)
					}
				}
			}
		})
	}
}

// The rules of a profile are those of the settings now, compiled with them and not for each
// comparison.
func TestFallbackRulesFollowTheSettings(t *testing.T) {
	cfg := testCfg()
	hdr := core.ReleaseRule{ID: "r", Name: "HDR", Action: "require", Conditions: []core.ReleaseCondition{{Field: "hdr", Operator: "equals", Value: "hdr10"}}, Fallback: []core.ReleaseCondition{{Field: "protocol", Operator: "equals", Value: "torrent"}}}
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "p", ReleaseRules: []core.ReleaseRule{hdr}}, {Name: "plain"}, {Name: "plain", ReleaseRules: []core.ReleaseRule{hdr}}}
	s := New(nil, nil, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })
	row := func(name string) core.Release {
		return parsedRow(core.Release{ID: name, Name: "The.Signal.1999." + name + "-GRP", Protocol: core.ProtocolTorrent, Size: 8e9})
	}
	same := func(profile string) bool {
		return s.KeepSameQuality(profile, row("2160p.WEB-DL.HDR.H.265"), row("2160p.WEB-DL.H.265"))
	}
	policy := s.keepFallbacks["p"]
	if same("p") || !same("plain") || policy == nil || s.keepFallbacks["p"] != policy || len(s.keepFallbacks) != 1 {
		t.Errorf("with the rule %v, without %v, %d compiled", same("p"), same("plain"), len(s.keepFallbacks))
	}
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "p"}}
	if s.UpdateConfig(cfg); !same("p") {
		t.Error("the rule is gone, and still counts")
	}
}

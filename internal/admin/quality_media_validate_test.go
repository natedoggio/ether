package admin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

func mediaConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Defaults(t.TempDir())
	cfg.Quality = config.Quality{
		Default: "Movies",
		Profiles: []core.QualityProfile{
			{Name: "Movies"},
			{Name: "Shows"},
		},
	}
	return cfg
}

func hasField(errs []FieldError, field string) bool {
	for _, e := range errs {
		if e.Field == field {
			return true
		}
	}
	return false
}

func TestValidateConfigProfileNamesAreUnique(t *testing.T) {
	cfg := mediaConfig(t)
	cfg.Quality.Profiles = append(cfg.Quality.Profiles, core.QualityProfile{Name: "Movies"})
	if errs := ValidateConfig(cfg); !hasField(errs, "quality.profiles[2].name") {
		t.Fatalf("duplicate name accepted: %v", errs)
	}
	cfg = mediaConfig(t)
	cfg.Quality.Rules = []config.QualityRule{{Devices: []config.DeviceMatch{{Type: "Roku"}}, Kind: config.KindEpisode, Profile: "Gone"}}
	if errs := ValidateConfig(cfg); !hasField(errs, "quality.rules[0].profile") {
		t.Fatalf("rule naming a missing profile accepted: %v", errs)
	}
}

func TestValidateConfigSyncIntervalDisabled(t *testing.T) {
	cfg := mediaConfig(t)
	cfg.Quality.Sync = config.QualitySync{Enabled: false}
	if errs := ValidateConfig(cfg); len(errs) != 0 {
		t.Fatalf("disabled sync with zero interval rejected: %v", errs)
	}
}

// Reproduces the v0.3.6 upgrade bug: both an install upgrading from <=0.3.5
// with custom/TRaSH rules and an install that already booted v0.3.6 with
// reset profiles + dangling rules[1..3] open into a valid Config that passes
// ValidateConfig on subsequent profile edits.
func TestValidateConfigAfterUpgradingDanglingQualityRules(t *testing.T) {
	for name, raw := range map[string]string{
		"from v0.3.5 custom profiles": `{"quality":{"default":"TRaSH UHD","rules":[` +
			`{"product":"Apple TV","profile":"4K"},` +
			`{"product":"Roku","profile":"TRaSH UHD","maxHeight":1080},` +
			`{"platform":"iOS","mediaType":"movie","profile":"TRaSH Remux"},` +
			`{"userId":7,"mediaType":"tv","profile":"TRaSH WEB"}` +
			`],"profiles":[{"name":"TRaSH UHD","mediaType":"movie","maxHeight":2160,"preferredSources":["remux"]}]}}`,
		"from wedged v0.3.6 install": `{"quality":{"default":"","rules":[` +
			`{"product":"Apple TV","profile":"4K"},` +
			`{"product":"Roku","profile":"TRaSH UHD","maxHeight":1080},` +
			`{"platform":"iOS","mediaType":"movie","profile":"TRaSH Remux"},` +
			`{"userId":7,"mediaType":"tv","profile":"TRaSH WEB"}` +
			`],"profiles":[` +
			`{"name":"4K","mediaType":"movie","maxHeight":2160,"minHeight":720},` +
			`{"name":"4K","mediaType":"tv","maxHeight":2160,"minHeight":720},` +
			`{"name":"1080p","mediaType":"movie","maxHeight":1080,"minHeight":480},` +
			`{"name":"1080p","mediaType":"tv","maxHeight":1080,"minHeight":480}` +
			`]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			store, err := config.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			cfg := store.Clone()
			cfg.Quality.Profiles[0].MinHeight = 1080
			if errs := ValidateConfig(cfg); len(errs) != 0 {
				t.Fatalf("saving edited profile failed validation: %v", errs)
			}
		})
	}
}

// Where releases may come from, at a profile and at Keep, and the versions there. An id that
// no indexer has stays: the indexer was deleted.
func TestValidateReleaseSources(t *testing.T) {
	household := func(s *core.ReleaseSources) config.KeepVersion {
		return config.KeepVersion{ID: config.KeepVersionHousehold, Sources: s}
	}
	profile := config.Defaults(t.TempDir()).Quality.Profiles[0].Name
	further := config.KeepVersion{ID: "v_1", Name: "Phones", Profile: profile}
	with := func(change func(*config.KeepVersion)) config.KeepVersion {
		v := further
		change(&v)
		return v
	}
	for _, tc := range []struct {
		name    string
		profile *core.ReleaseSources
		kept    []config.KeepVersion
		bad     string
	}{
		{"nothing", nil, nil, ""},
		{"debrid at the profile, a deleted one at Keep", &core.ReleaseSources{From: "debrid"}, []config.KeepVersion{household(&core.ReleaseSources{From: "usenet", Indexers: []string{"gone"}})}, ""},
		{"Keep as the profile", nil, []config.KeepVersion{household(nil)}, ""},
		{"another word", &core.ReleaseSources{From: "torrents"}, nil, "quality.profiles[0].sources.from"},
		{"an empty id", &core.ReleaseSources{Indexers: []string{" "}}, nil, "quality.profiles[0].sources.indexers"},
		{"another word at Keep", nil, []config.KeepVersion{household(&core.ReleaseSources{From: "nzb"})}, "keep.versions[0].sources.from"},
		{"another version", nil, []config.KeepVersion{further, household(nil)}, ""},
		{"for films alone", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.For = config.KeepForMovies })}, ""},
		{"for nothing new", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.For = config.KeepForNone })}, ""},
		{"for something else", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.For = "episode" })}, "keep.versions[0].for"},
		{"without a name", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.Name = " " })}, "keep.versions[0].name"},
		{"a long name", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.Name = strings.Repeat("\u00e4", config.MaxKeepVersionName+1) })}, "keep.versions[0].name"},
		{"two of one name", nil, []config.KeepVersion{further, with(func(v *config.KeepVersion) { v.ID, v.Name = "v_2", " phones" })}, "keep.versions[1].name"},
		{"without a profile", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.Profile = "" })}, "keep.versions[0].profile"},
		{"a profile that is not there", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.Profile = "gone" })}, "keep.versions[0].profile"},
		{"sources of its own", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.Sources = &core.ReleaseSources{From: "debrid"} })}, ""},
		{"another version as its profile", nil, []config.KeepVersion{household(&core.ReleaseSources{From: "usenet"}), with(func(v *config.KeepVersion) { v.Sources = &core.ReleaseSources{} })}, ""},
		{"another word at another version", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.Sources = &core.ReleaseSources{From: "nzb"} })}, "keep.versions[0].sources.from"},
		{"the first one's name among the rows", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.ID = keep.AutoSlot })}, "keep.versions[0].id"},
		{"no name for a row", nil, []config.KeepVersion{with(func(v *config.KeepVersion) { v.ID = "a b" })}, "keep.versions[0].id"},
		{"one id twice", nil, []config.KeepVersion{further, with(func(v *config.KeepVersion) { v.Name = "TV" })}, "keep.versions[1].id"},
		{"the first one with a name", nil, []config.KeepVersion{{ID: config.KeepVersionHousehold, Name: "Living room"}}, ""},
		{"the first one with a profile", nil, []config.KeepVersion{{ID: config.KeepVersionHousehold, Profile: profile}}, "keep.versions[0].profile"},
		{"the first one for films", nil, []config.KeepVersion{{ID: config.KeepVersionHousehold, For: config.KeepForMovies}}, "keep.versions[0].for"},
		{"the version twice", nil, []config.KeepVersion{household(nil), household(nil)}, "keep.versions[1].id"},
	} {
		cfg := config.Defaults(t.TempDir())
		cfg.Quality.Profiles[0].Sources, cfg.Keep.Versions = tc.profile, tc.kept
		var got []string
		for _, e := range ValidateConfig(cfg) {
			if strings.HasPrefix(e.Field, "quality.") || strings.HasPrefix(e.Field, "keep.") {
				got = append(got, e.Field)
			}
		}
		if tc.bad == "" && len(got) != 0 || tc.bad != "" && (len(got) != 1 || got[0] != tc.bad) {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

// A target that is none of the profile's qualities can be saved: the quality
// order may be what has to change.
func TestValidateUpgradeSettings(t *testing.T) {
	for _, tc := range []struct {
		upgrade core.ProfileUpgrade
		bad     string
	}{
		{core.ProfileUpgrade{Allowed: new(false), UntilQuality: "Raw-HD", UntilScore: new(-5), MinScoreGain: new(0)}, ""},
		{core.ProfileUpgrade{UntilQuality: strings.Repeat("x", 201)}, "untilQuality"},
		{core.ProfileUpgrade{UntilScore: new(2_000_000_000)}, "untilScore"},
		{core.ProfileUpgrade{MinScoreGain: new(-1)}, "minScoreGain"},
	} {
		cfg := config.Defaults(t.TempDir())
		cfg.Quality.Profiles[0].Upgrade = &tc.upgrade
		var got []string
		for _, e := range ValidateConfig(cfg) {
			if strings.HasPrefix(e.Field, "quality.") {
				got = append(got, e.Field)
			}
		}
		if tc.bad == "" && len(got) != 0 || tc.bad != "" && (len(got) != 1 || !strings.HasSuffix(got[0], "].upgrade."+tc.bad)) {
			t.Errorf("%q: %v", tc.bad, got)
		}
	}
}

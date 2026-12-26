package resolver

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A recorded release is judged by the profile's size and quality limits as a
// search row is.
func TestKeepWithinLimits(t *testing.T) {
	limits := testCfg()
	listed, _ := core.FindProfile(limits.Quality.Profiles, "1080p")
	listed.Name, listed.AllowedQualities = "listed", []string{string(core.SourceWEBDL) + "-1080"}
	limits.Quality.Profiles = append(limits.Quality.Profiles, listed)
	s := New(&fakeIndexer{}, nil, store.OpenTest(t), limits, Options{})
	t.Cleanup(func() { _ = s.Close() })
	const mb = 1 << 20
	for _, tc := range []struct {
		name, release, profile string
		size                   int64
		pack, want             bool
	}{
		{"within", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", "1080p", 8000 * mb, false, true},
		{"above the resolution", "The.Signal.1999.2160p.WEB-DL.DDP5.1.H.265-GRP", "1080p", 8000 * mb, false, false},
		{"below the resolution", "The.Signal.1999.480p.WEB-DL.DDP5.1.H.264-GRP", "1080p", 1500 * mb, false, false},
		{"too large", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", "1080p", 900000 * mb, false, false},
		{"no name or size recorded", "", "1080p", 0, false, true},
		{"a name without a resolution", "The.Signal.1999.WEB-DL.DDP5.1.H.264-GRP", "1080p", 8000 * mb, false, true},
		{"a listed quality", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", "listed", 8000 * mb, false, true},
		{"a quality not listed", "The.Signal.1999.1080p.HDTV.H.264-GRP", "listed", 8000 * mb, false, false},
		{"qualities listed, a name without a source", "The.Signal.1999.1080p.H.264-GRP", "listed", 8000 * mb, false, true},
		{"qualities listed, a name without a resolution", "The.Signal.1999.WEB-DL.H.264-GRP", "listed", 8000 * mb, false, true},
		// A disc in 2160p may be larger than any other release.
		{"a large disc", "The.Signal.1999.2160p.UHD.BluRay.REMUX.HEVC-GRP", "4K", 136 * 1050 * mb, false, true},
		{"as large, no disc", "The.Signal.1999.2160p.WEB-DL.H.265-GRP", "4K", 136 * 1050 * mb, false, false},
		{"as large, a name without a source", "The.Signal.1999.2160p.H.265-GRP", "4K", 136 * 1050 * mb, false, true},
		{"as large, a name without a resolution", "The.Signal.1999.BluRay.REMUX.HEVC-GRP", "4K", 136 * 1050 * mb, false, true},
		{"as large, a bare name", "The.Signal.1999-GRP", "4K", 136 * 1050 * mb, false, true},
		{"above the resolution, a name without a source", "The.Signal.1999.2160p.H.265-GRP", "1080p", 8000 * mb, false, false},
		{"a pack's whole size", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", "1080p", 900000 * mb, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rel := core.Release{Name: tc.release, Size: tc.size}
			if tc.pack {
				rel.Target = &core.ReleaseTarget{PackID: "pack"}
			}
			if got, err := s.KeepWithinLimits(matrixTitle(), core.KeepAsker{Profile: tc.profile}, rel); err != nil || got != tc.want {
				t.Fatalf("%v, %v", got, err)
			}
		})
	}
	cfg := testCfg()
	cfg.Indexers = []config.Indexer{{ID: "addon", Kind: config.IndexerKindStremio, Protocol: "torrent", Enabled: true, UseAddonOrder: true}}
	ordered := New(&fakeIndexer{}, nil, store.OpenTest(t), cfg, Options{})
	t.Cleanup(func() { _ = ordered.Close() })
	for name, want := range map[string]bool{"The.Signal.1999.480p.WEB-DL.DDP5.1.H.264-GRP": true, "The.Signal.1999.2160p.WEB-DL.DDP5.1.H.265-GRP": false} {
		if got, err := ordered.KeepWithinLimits(matrixTitle(), core.KeepAsker{Profile: "1080p"}, core.Release{Name: name, Size: 1500 * mb}); err != nil || got != want {
			t.Errorf("an indexer keeps its order, %s: %v, %v", name, got, err)
		}
	}
	if _, err := s.KeepWithinLimits(matrixTitle(), core.KeepAsker{Profile: "deleted"}, core.Release{}); !errors.Is(err, ErrUnknownProfile) {
		t.Fatal(err)
	}
}

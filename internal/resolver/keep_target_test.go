package resolver

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// keepTargets maps each row's identity (source, release, content) to its
// file target as a pick stores it.
func keepTargets(t *testing.T, rows []core.Release) map[[3]string]string {
	t.Helper()
	out := map[[3]string]string{}
	for _, r := range rows {
		var target string
		if r.Target != nil {
			b, err := json.Marshal(r.Target)
			if err != nil {
				t.Fatal(err)
			}
			target = string(b)
		}
		out[[3]string{r.IndexerID, r.ID, r.TorrentInfoHash()}] = target
	}
	return out
}

// A pick names its release by the file target the review stored, and the
// matcher finds it again only if its own search encodes the same target:
// the review, the matcher's search and a later search of the same title
// with the same sources give each release the same target.
func TestKeepTargetStable(t *testing.T) {
	for _, tc := range keepParityCases() {
		if tc.want == "error" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			s := keepParityService(t, tc)
			review, err := s.ReviewForKeep(t.Context(), tc.title(), core.KeepAsker{Profile: tc.profile})
			if err != nil && tc.err == nil {
				t.Fatal(err)
			}
			reviewed := keepTargets(t, review.Eligible)
			for pass := range 2 {
				rows, err := s.SearchForKeep(t.Context(), tc.title(), core.KeepAsker{Profile: tc.profile})
				if err != nil && tc.err == nil {
					t.Fatal(err)
				}
				searched := keepTargets(t, rows)
				if len(searched) != len(reviewed) || len(searched) == 0 {
					t.Fatalf("pass %d: %d rows, review %d", pass, len(searched), len(reviewed))
				}
				for id, target := range reviewed {
					if got, ok := searched[id]; !ok || got != target {
						t.Fatalf("pass %d %v:\n got  %q\n want %q", pass, id, got, target)
					}
				}
			}
		})
	}
}

// A pick survives a catalogue refresh between the review and the job's
// search: alternative titles, languages, catalogue ids, the episode title
// and the air date can all change the stored target JSON, never its key.
// It does not survive what wants another file: another episode of the same
// pack, or another file index.
func TestKeepTargetCatalogueChange(t *testing.T) {
	cases := map[string]keepParityCase{}
	for _, tc := range keepParityCases() {
		cases[tc.name] = tc
	}
	for _, tc := range []struct {
		name, base string
		change     func(*core.Title)
		survives   bool
	}{
		{"alternative title", "movie 1080p", func(t *core.Title) { t.AlternativeTitles = []string{"Das Signal"}; t.OriginalTitle = "Das Signal" }, true},
		{"languages", "movie 1080p", func(t *core.Title) { t.Language = "de" }, true},
		{"catalogue id", "episode pack", func(t *core.Title) { t.ShowIDs.TMDB = 1396 }, true},
		{"episode title", "episode pack", func(t *core.Title) { t.Title = "Low Tide" }, true},
		{"air date", "episode pack", func(t *core.Title) {
			t.EpisodeAirDate = time.Date(2011, 4, 3, 0, 0, 0, 0, time.UTC)
			t.Released = t.EpisodeAirDate
		}, true},
		{"another episode of the pack", "episode pack", func(t *core.Title) { t.Episode, t.Key = 4, core.EpisodeKey(1396, 1, 4) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := cases[tc.base]
			s := keepParityService(t, base)
			review, err := s.ReviewForKeep(t.Context(), base.title(), core.KeepAsker{Profile: base.profile})
			if err != nil {
				t.Fatal(err)
			}
			title := base.title()
			tc.change(title)
			rows, err := s.SearchForKeep(t.Context(), title, core.KeepAsker{Profile: base.profile})
			if err != nil {
				t.Fatal(err)
			}
			// Rows by source and content: another episode of a pack has
			// another derived release ID.
			searched := map[[2]string]core.Release{}
			for _, r := range rows {
				searched[[2]string{r.IndexerID, r.TorrentInfoHash()}] = r
			}
			drifted := false
			for _, r := range review.Eligible {
				stored := keepTargets(t, []core.Release{r})[[3]string{r.IndexerID, r.ID, r.TorrentInfoHash()}]
				want, ok := keep.TargetKey(stored)
				got, found := searched[[2]string{r.IndexerID, r.TorrentInfoHash()}]
				if !ok {
					t.Fatalf("%s: stored target %q", r.ID, stored)
				}
				if !found {
					// A single episode is not a result for another one.
					if tc.survives {
						t.Fatalf("%s: not found again", r.ID)
					}
					continue
				}
				again := keepTargets(t, []core.Release{got})[[3]string{got.IndexerID, got.ID, got.TorrentInfoHash()}]
				drifted = drifted || again != stored
				if same := got.ID == r.ID && keep.TargetKeyOf(got.Target) == want; same != tc.survives {
					t.Errorf("%s: pick survives %v\n stored %s\n search %s", r.ID, same, stored, again)
				}
			}
			if !drifted {
				t.Error("the change left every stored target as it was")
			}
		})
	}
	// Another file index of the same release is another file.
	stored := core.ReleaseTarget{Season: 1, Episode: 3, PackID: "pack"}
	one, two := 1, 2
	a, b := stored, stored
	a.FileIndex, b.FileIndex = &one, &two
	if keep.TargetKeyOf(&a) == keep.TargetKeyOf(&b) || keep.TargetKeyOf(&a) == keep.TargetKeyOf(&stored) {
		t.Error("a file index change kept the key")
	}
}

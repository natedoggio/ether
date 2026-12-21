package debrid

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// TestKeepChoose: Keep's one file choice on a complete list, as Keep binds
// and a kept Play checks. Each row names the file the list and title
// must lead to; "" when Keep binds none.
func TestKeepChoose(t *testing.T) {
	film := &core.Title{Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	ep := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 3}
	filmTarget := core.ReleaseTarget{MovieTitles: []string{"The Signal"}}
	files := func(paths ...string) []File {
		out := make([]File, len(paths))
		for i, p := range paths {
			out[i] = File{Path: p, Size: int64(1000 + i)}
		}
		return out
	}
	rows := []struct {
		name   string
		files  []File
		target core.ReleaseTarget
		title  *core.Title
		want   string
		pack   string // the release name, when not Show.S01
	}{
		{"one film", files("The.Signal.1999.mkv"), filmTarget, film, "The.Signal.1999.mkv", ""},
		{"film with a sample", files("The.Signal.1999.mkv", "Sample/sample.mkv"), filmTarget, film, "The.Signal.1999.mkv", ""},
		{"no single-video fallback", files("feature.mkv"), core.ReleaseTarget{Season: 1, Episode: 3}, ep, "", ""},
		{"pack episode", files("Show.S01/Show.S01E02.mkv", "Show.S01/Show.S01E03.mkv"), core.ReleaseTarget{}, ep, "Show.S01/Show.S01E03.mkv", ""},
		{"pack with a recap", files("Show.S01/Recap.mkv", "Show.S01/Show.S01E03.mkv"), core.ReleaseTarget{}, ep, "Show.S01/Show.S01E03.mkv", ""},
		{"episode twice", files("A/Show.S01E03.mkv", "B/Show.S01E03.mkv"), core.ReleaseTarget{}, ep, "", ""},
		{"unqualified number in another season's folder", files("Season 2/E03.mkv"), core.ReleaseTarget{}, ep, "", ""},
		{"unqualified number, this season's pack", files("Show/E03.mkv"), core.ReleaseTarget{}, ep, "Show/E03.mkv", ""},
		{"unqualified number, another season's pack", files("Show/E03.mkv"), core.ReleaseTarget{}, ep, "", "Show.S02"},
		{"exact file named", files("A/Show.S01E03.mkv", "B/Show.S01E03.mkv"), core.ReleaseTarget{ExactFile: "B/Show.S01E03.mkv"}, ep, "B/Show.S01E03.mkv", ""},
		{"size zero", []File{{Path: "Show.S01E03.mkv"}}, core.ReleaseTarget{}, ep, "", ""},
	}
	for _, row := range rows {
		pack := row.pack
		if pack == "" {
			pack = "Show.S01"
		}
		got, err := KeepChoose(row.files, row.target, core.Release{Name: pack}, row.title)
		switch {
		case row.want == "" && err == nil:
			t.Errorf("%s: chose %q, want none", row.name, got.Path)
		case row.want != "" && (err != nil || got.Path != row.want):
			t.Errorf("%s: %q %v, want %q", row.name, got.Path, err, row.want)
		}
	}
}

// TestHeldChosen: the open refuses a recorded file Keep's chooser does not
// take on the item's complete list, with its own reason.
func TestHeldChosen(t *testing.T) {
	ep := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 3}
	list := []File{{Path: "/Show.S01/Recap.mkv", Size: 10}, {Path: "/Show.S01/Show.S01E03.mkv", Size: 20}, {Path: "/Show.S01/Show.S01E04.mkv", Size: 30}}
	rel := core.Release{Name: "Show.S01", Target: &core.ReleaseTarget{Season: 1, Episode: 3}}
	for at, ok := range []bool{false, true, false} {
		err := heldChosen(list, at, rel, ep)
		if (err == nil) != ok || err != nil && (!errors.Is(err, errHeldNotChosen) || HeldOpenReason(err) != "not-chosen") {
			t.Errorf("%s: %v", list[at].Path, err)
		}
	}
}

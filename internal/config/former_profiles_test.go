package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a save says of the names that go, what stays written down, and that no entry
// ever leads to another one.
func TestSettleFormerProfiles(t *testing.T) {
	quality := func(former []FormerProfile, names ...string) (c Config) {
		for _, n := range names {
			c.Quality.Profiles = append(c.Quality.Profiles, core.QualityProfile{Name: n})
		}
		c.Quality.FormerProfiles = former
		return c
	}
	f := func(from, to string) FormerProfile { return FormerProfile{From: from, To: to} }
	renamed := func(from, to string) FormerProfile { return FormerProfile{From: from, To: to, Renamed: true} }
	type entries = []FormerProfile
	for _, tc := range []struct {
		name       string
		prev, next Config
		want       entries
		lost, back []string
		refused    bool
	}{
		{name: "nothing", prev: quality(nil, "A"), next: quality(nil, "A", "B")},
		{name: "a rename", prev: quality(nil, "A", "C"), next: quality(entries{f("A", "B")}, "B", "C"), want: entries{renamed("A", "B")}},
		{name: "a removal", prev: quality(nil, "A", "B"), next: quality(entries{f("A", "B")}, "B"), want: entries{f("A", "B")}},
		{name: "what the client says of it does not count", prev: quality(nil, "A", "B"), next: quality(entries{renamed("A", "B")}, "B"), want: entries{f("A", "B")}},
		{name: "without a word", prev: quality(nil, "A", "B"), next: quality(nil, "B"), lost: []string{"A"}},
		{name: "a client that does not know them", prev: quality(entries{f("A", "B")}, "B"), next: quality(nil, "B", "C"), want: entries{f("A", "B")}},
		{name: "sent back", prev: quality(entries{f("A", "B")}, "B"), next: quality(entries{f("A", "B")}, "B"), want: entries{f("A", "B")}},
		{name: "renamed twice", prev: quality(entries{renamed("A", "B")}, "B"), next: quality(entries{renamed("A", "B"), f("B", "C")}, "C"), want: entries{renamed("A", "C"), renamed("B", "C")}},
		{name: "renamed and then removed", prev: quality(entries{renamed("A", "B")}, "B", "C"), next: quality(entries{f("B", "C")}, "C"), want: entries{f("A", "C"), f("B", "C")}},
		{name: "what it leads to goes without a word", prev: quality(entries{f("A", "B")}, "B", "C"), next: quality(nil, "C"), lost: []string{"B"}},
		{name: "and back", prev: quality(entries{renamed("A", "B")}, "B"), next: quality(entries{renamed("A", "B"), f("B", "A")}, "A"), want: entries{renamed("B", "A")}, back: []string{"A"}},
		{name: "a new one of that name", prev: quality(entries{f("A", "B")}, "B"), next: quality(entries{f("A", "B")}, "A", "B"), back: []string{"A"}},
		{name: "removed again, after it came back without a save", prev: quality(entries{renamed("A", "B")}, "A", "B"), next: quality(entries{f("A", "B")}, "B"), want: entries{f("A", "B")}},
		{name: "the same without a word", prev: quality(entries{f("A", "B")}, "A", "B"), next: quality(nil, "B"), lost: []string{"A"}},
		{name: "the same, and it stays", prev: quality(entries{f("A", "B")}, "A", "B"), next: quality(entries{f("A", "B")}, "A", "B")},
		{name: "an entry from before is no word for another", prev: quality(entries{f("A", "B")}, "B", "C"), next: quality(entries{f("A", "B")}, "C"), lost: []string{"B"}},
		{name: "one that led nowhere", prev: quality(entries{f("A", "X")}, "B"), next: quality(entries{f("A", "B")}, "B"), want: entries{f("A", "B")}},
		{name: "a name nobody knows, chosen for later", prev: quality(nil, "B"), next: quality(entries{f("Old", "B")}, "B"), want: entries{f("Old", "B")}},
		{name: "another one is chosen", prev: quality(entries{f("A", "B")}, "B", "C"), next: quality(entries{f("A", "C")}, "B", "C"), want: entries{f("A", "C")}},
		{name: "it is still there", prev: quality(nil, "A", "B"), next: quality(entries{f("A", "B")}, "A", "B"), refused: true},
		{name: "two that change places", prev: quality(nil, "A", "B"), next: quality(entries{f("A", "B"), f("B", "A")}, "A", "B"), refused: true},
		{name: "to nowhere", prev: quality(nil, "A", "B"), next: quality(entries{f("A", "X")}, "B"), refused: true},
		{name: "to one that goes too", prev: quality(nil, "A", "B", "C"), next: quality(entries{f("A", "B"), f("B", "C")}, "C"), refused: true},
		{name: "to itself", prev: quality(nil, "A", "B"), next: quality(entries{f("A", "A")}, "B"), refused: true},
		{name: "no name", prev: quality(nil, "B"), next: quality(entries{f("", "B")}, "B"), refused: true},
		{name: "twice", prev: quality(nil, "A", "B", "C"), next: quality(entries{f("A", "B"), f("A", "C")}, "B", "C"), refused: true},
	} {
		next := tc.next
		lost, back, err := next.SettleFormerProfiles(tc.prev)
		if (err != nil) != tc.refused {
			t.Errorf("%s: %v", tc.name, err)
		} else if err == nil && (!slices.Equal(next.Quality.FormerProfiles, tc.want) || !slices.Equal(lost, tc.lost) || !slices.Equal(back, tc.back)) {
			t.Errorf("%s: %+v, lost %v, back %v", tc.name, next.Quality.FormerProfiles, lost, back)
		}
		for _, e := range next.Quality.FormerProfiles {
			_, from := core.FindProfile(next.Quality.Profiles, e.From)
			_, to := core.FindProfile(next.Quality.Profiles, e.To)
			if err == nil && (from || !to) {
				t.Errorf("%s: %+v does not lead from a former profile to one that is there", tc.name, e)
			}
		}
	}

	// The names in the settings follow, whether the client did that or not.
	prev, next := quality(nil, "A", "C"), quality(entries{f("A", "B")}, "B", "C")
	next.Quality.Rules = []QualityRule{{ID: "1", Profile: "A"}, {ID: "2", Profile: "C"}, {ID: "3"}}
	next.Quality.Default, next.Quality.DefaultAway = "A", "C"
	next.Keep.Versions = []KeepVersion{{ID: KeepVersionHousehold}, {ID: "v_1", Profile: "A"}, {ID: "v_2", Profile: "C"}}
	if _, _, err := next.SettleFormerProfiles(prev); err != nil {
		t.Fatal(err)
	}
	if q := next.Quality; q.Rules[0].Profile != "B" || q.Rules[1].Profile != "C" || q.Rules[2].Profile != "" || q.Default != "B" || q.DefaultAway != "C" {
		t.Errorf("%+v", q)
	}
	if v := next.Keep.Versions; v[0].Profile != "" || v[1].Profile != "B" || v[2].Profile != "C" {
		t.Errorf("%+v", v)
	}
}

// An import or restored settings change the profiles beside the entries: one whose name
// is a profile's again moves nothing any more, nor does one that leads nowhere.
func TestLeadingFormerProfiles(t *testing.T) {
	q := Quality{Profiles: []core.QualityProfile{{Name: "HD"}, {Name: "4K"}},
		FormerProfiles: []FormerProfile{{From: "4K", To: "HD"}, {From: "Old", To: "HD"}, {From: "Older", To: "Gone"}}}
	if got := q.Leading(); !slices.Equal(got, q.FormerProfiles[1:2]) {
		t.Errorf("%+v", got)
	}
}

// The entries are there after a restart, and a server starts with a member of the
// section that it does not know, as one from before them does with these.
func TestFormerProfilesStored(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []FormerProfile{{From: "Old", To: st.Read().Quality.Profiles[0].Name, Renamed: true}}
	if err := st.Update(func(c *Config) error { c.Quality.FormerProfiles = want; return nil }); err != nil {
		t.Fatal(err)
	}
	if st, err = Open(dir); err != nil || !slices.Equal(st.Read().Quality.FormerProfiles, want) {
		t.Fatalf("%+v, %v", st.Read().Quality.FormerProfiles, err)
	}
	profiles := len(st.Read().Quality.Profiles)
	path := filepath.Join(dir, "config.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := decodeSharedObject(b)
	if err != nil {
		t.Fatal(err)
	}
	doc["quality"].(map[string]any)["ofALaterVersion"] = []any{map[string]any{"from": "Old", "to": "New"}}
	if b, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err = Open(dir); err != nil || len(st.Read().Quality.Profiles) != profiles {
		t.Fatalf("with a member it does not know: %v", err)
	}
}

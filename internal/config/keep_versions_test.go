package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepVersionsFor(t *testing.T) {
	k := Keep{Versions: []KeepVersion{{ID: "a", Profile: "SD"}, {ID: KeepVersionHousehold}, {ID: "b", Profile: "SD", For: KeepForMovies}, {ID: "c", Profile: "SD", For: KeepForShows}, {ID: "d", Profile: "SD", For: KeepForNone}}}
	ids := func(of []KeepVersion) string {
		var out []string
		for _, v := range of {
			out = append(out, v.ID)
		}
		return strings.Join(out, " ")
	}
	if all, films, shows := ids(k.Further()), ids(k.FurtherFor(false)), ids(k.FurtherFor(true)); all != "a b c d" || films != "a b" || shows != "a c" {
		t.Errorf("all %q, films %q, shows %q", all, films, shows)
	}
	if got := (Keep{}).FurtherFor(true); len(got) != 0 {
		t.Errorf("without a setting %v", got)
	}
	k = Keep{Versions: []KeepVersion{{ID: "a"}, {ID: " "}, {}}}
	AssignKeepVersionIDs(&k)
	if v := k.Versions; v[0].ID != "a" || !strings.HasPrefix(v[1].ID, "v_") || len(v[1].ID) != 18 || v[1].ID == v[2].ID {
		t.Errorf("%+v", v)
	}
}

// The versions in a file that somebody wrote get ids where they have none that can be one, and
// what Keep could not go by is left out. The file has them from then on, and nothing is
// written again.
func TestKeepVersionsByHand(t *testing.T) {
	dir := t.TempDir()
	write := func(versions string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"keep":{"versions":`+versions+`}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() []KeepVersion {
		t.Helper()
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s.Read().Keep.Versions
	}
	write(`[{"id":"household","name":"Home"},{"name":"No id","profile":"SD"},{"id":"auto","name":"The first one's","profile":"SD"},{"id":"a b","name":"No word","profile":"SD"},
		{"id":"v_1","name":"Fine","profile":"SD","for":"movie"},{"id":"v_1","name":"Twice","profile":"HD"},{"id":"v_2","name":"No profile"},{"id":"v_3","profile":"4K"},{"id":"household"}]`)
	got := read()
	var names []string
	ids := map[string]bool{}
	for _, v := range got {
		names = append(names, v.Name)
		ids[v.ID] = true
		if v.ID != KeepVersionHousehold && !ValidKeepVersionID(v.ID) {
			t.Errorf("%q has the id %q", v.Name, v.ID)
		}
	}
	if strings.Join(names, ", ") != "Home, No id, The first one's, No word, Fine, Twice, 4K" || len(ids) != len(got) || !ids["v_1"] || got[4].Name != "Fine" || got[4].ID != "v_1" || got[6].ID != "v_3" {
		t.Errorf("read as %+v", got)
	}
	if again := read(); !reflect.DeepEqual(again, got) {
		t.Errorf("opened again %+v, before %+v", again, got)
	}
	if k := (Keep{Versions: got}); len(settleKeepVersions(&k)) != 0 {
		t.Error("what is settled is settled again")
	}
}

// Settings that came by another way than a file, as those that servers share, are not settled:
// what Keep could not go by is no version there either.
func TestFurtherVersionsAreValid(t *testing.T) {
	k := Keep{Versions: []KeepVersion{{ID: KeepVersionHousehold}, {Name: "No id", Profile: "SD"}, {ID: "auto", Name: "The first one's", Profile: "SD"},
		{ID: "a b", Name: "No word", Profile: "SD"}, {ID: "v_1", Name: "No profile"}, {ID: "v_2", Name: "Fine", Profile: "SD"}}}
	if got := k.Further(); len(got) != 1 || got[0].ID != "v_2" || len(k.VersionNames()) != 1 || len(k.FurtherFor(true)) != 1 {
		t.Errorf("further ones are %+v", got)
	}
}

// A further version has what it says itself, and else what the first one has, also once it is
// gone. An empty choice is one, and stays one when it is saved.
func TestKeepSourcesFor(t *testing.T) {
	home, own := &core.ReleaseSources{From: core.SourcesDebrid}, &core.ReleaseSources{From: core.SourcesUsenet}
	k := Keep{Versions: []KeepVersion{{ID: KeepVersionHousehold, Sources: home}, {ID: "v_as"}, {ID: "v_own", Sources: own}, {ID: "v_empty", Sources: &core.ReleaseSources{}}}}
	raw, err := json.Marshal(k)
	if err != nil {
		t.Fatal(err)
	}
	var saved Keep
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]*core.ReleaseSources{"": home, "v_as": home, "v_own": own, "v_empty": {}, "v_gone": home} {
		if got := saved.SourcesFor(id); got == nil || got.From != want.From {
			t.Errorf("%q has %+v, want %+v", id, got, want)
		}
	}
	if got := (Keep{Versions: []KeepVersion{{ID: "v_own", Sources: own}, {Name: "new", Sources: own}}}).SourcesFor(""); got != nil {
		t.Errorf("the first one has %+v", got)
	}
}

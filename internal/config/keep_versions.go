package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// The titles that a KeepVersion is for (For).
const (
	KeepForAll    = ""
	KeepForMovies = "movie"
	KeepForShows  = "show"
	// KeepForNone is a version that no new title gets. What is kept in it stays so, and
	// has its name and its profile from here.
	KeepForNone = "none"
)

// MaxKeepVersionName bounds the name of a version.
const MaxKeepVersionName = 64

// Further are the versions beside the first one, which every household has. One that Keep could
// not go by is left out, whatever way the settings came here.
func (k Keep) Further() (out []KeepVersion) {
	for _, v := range k.Versions {
		if ValidKeepVersionID(v.ID) && strings.TrimSpace(v.Profile) != "" {
			out = append(out, v)
		}
	}
	return out
}

// FurtherFor are those that a new film is kept in as well, or a new show with its
// episodes. An episode that is kept by itself goes as a show does.
func (k Keep) FurtherFor(show bool) []KeepVersion {
	return slices.DeleteFunc(k.Further(), func(v KeepVersion) bool { return !v.Gets(show) })
}

// FurtherOf are those that a film, or a show, has as the household has it: what a new one
// gets, and of those that no new title gets the ones that it has.
func (k Keep) FurtherOf(show bool, has func(id string) bool) []KeepVersion {
	return slices.DeleteFunc(k.Further(), func(v KeepVersion) bool { return !v.Gets(show) && !(v.For == KeepForNone && has(v.ID)) })
}

// Gets reports whether the version is for films, or for shows.
func (v KeepVersion) Gets(show bool) bool {
	return v.For == KeepForAll || v.For == KeepForShows && show || v.For == KeepForMovies && !show
}

// VersionNames are the names of the further versions by their ids.
func (k Keep) VersionNames() map[string]string {
	names := map[string]string{}
	for _, v := range k.Further() {
		names[v.ID] = v.Name
	}
	return names
}

// ValidKeepVersionID reports whether a further version can have the id: what kept titles have
// for it, which is never that of the first one.
func ValidKeepVersionID(id string) bool {
	return id != core.KeepFirstVersion && id != KeepVersionHousehold && core.KeepVersionID(id)
}

// settleKeepVersions makes of versions that somebody wrote by hand what Keep can go by. One
// without a profile is left out, and one whose id is missing, is another's or cannot be one
// gets a new id. It says what it did.
func settleKeepVersions(k *Keep) (notes []string) {
	seen := map[string]bool{}
	var out []KeepVersion
	for _, v := range k.Versions {
		switch {
		case v.ID == KeepVersionHousehold && !seen[v.ID]:
		case v.ID == KeepVersionHousehold:
			notes = append(notes, "left out a second first version")
			continue
		case strings.TrimSpace(v.Profile) == "":
			notes = append(notes, fmt.Sprintf("left out the version %q, which has no quality profile", v.Name))
			continue
		case seen[v.ID] || !ValidKeepVersionID(v.ID):
			notes = append(notes, fmt.Sprintf("gave the version %q an id", v.Name))
			v.ID = ""
		}
		if v.ID != KeepVersionHousehold && strings.TrimSpace(v.Name) == "" {
			notes = append(notes, fmt.Sprintf("named a version by its profile %q", v.Profile))
			v.Name = v.Profile
		}
		seen[v.ID] = v.ID != ""
		out = append(out, v)
	}
	if len(notes) > 0 {
		k.Versions = out
		AssignKeepVersionIDs(k)
	}
	return notes
}

// AssignKeepVersionIDs gives each version without an id a new one. The rows of kept titles
// have it, so no version gets one that another had. No id comes from anywhere else.
func AssignKeepVersionIDs(k *Keep) {
	for i := range k.Versions {
		if v := &k.Versions[i]; strings.TrimSpace(v.ID) == "" {
			v.ID = newID("v_", 10)
		}
	}
}

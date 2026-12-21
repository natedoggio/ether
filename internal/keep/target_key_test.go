package keep

import (
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Every field of core.ReleaseTarget is classified: "key" fields say which
// title, episode or named file of a release is wanted and are compared by
// TargetKeyOf; a hint, with its reason, cannot move the pick to another
// title or file. A field added to the target without a row fails here.
func TestTargetKeyFields(t *testing.T) {
	const key = "key"
	classes := map[string]string{
		"BroadcastDate": key, "CanonicalSeason": key, "CanonicalEpisode": key, "SeasonSplit": key, "EpisodeOrder": key,
		"FileIndex": key, "ExactFile": key, "FileSelector": key, "AllowNonVideo": key, "Member": key, "MemberIndex": key,
		"Track": key, "MIME": key, "FileName": key, "AbsoluteEpisode": key, "Cour": key, "CourEpisode": key,
		"Season": key, "Episode": key, "PackID": key, "Anime": key,
		"AddonSpecialEpisode": key,          // replaces the episode number of a special (debrid ChooseFile)
		"CrosswalkPack":       "presence",   // compared as set or not; its candidates are catalogue data
		"Aliases":             "alias",      // other numbers of the same canonical episode
		"MovieTitles":         "same-title", // names and year of the same film
		"MovieYear":           "same-title",
		"WantedLanguages":     "ranking", // orders language versions of the same title
		"OriginalLanguage":    "ranking",
		"ArchivePassword":     "unstored", // never serialized
		"AirDate":             "check",    // date evidence for the same episode; selection uses the pick's stored target
		"ShowYear":            "check",
		"EpisodeTitle":        "check",
		"ShowTitles":          "check",
		"SpecialTitles":       "check",
		"ExpectedIDs":         "check",
		"ReportedIDs":         "check",
	}
	typ := reflect.TypeFor[core.ReleaseTarget]()
	for i := range typ.NumField() {
		f := typ.Field(i)
		class, ok := classes[f.Name]
		if !ok {
			t.Errorf("ReleaseTarget.%s has no class: add it to targetKey or say why it cannot change the file", f.Name)
			continue
		}
		delete(classes, f.Name)
		var zero, set core.ReleaseTarget
		nonZero(reflect.ValueOf(&set).Elem().Field(i))
		if changed := TargetKeyOf(&zero) != TargetKeyOf(&set); changed != (class == key || class == "presence") {
			t.Errorf("ReleaseTarget.%s (%s): key changed %v", f.Name, class, changed)
		}
	}
	for name := range classes {
		t.Errorf("class for a field ReleaseTarget no longer has: %s", name)
	}
	if TargetKeyOf(nil) != "" || TargetKeyOf(&core.ReleaseTarget{}) == "" {
		t.Error("a missing target and an empty one must differ")
	}
}

// nonZero sets v to a value other than its zero value.
func nonZero(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(3)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		nonZero(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		nonZero(v.Index(0))
	case reflect.Struct:
		nonZero(v.Field(0))
	default:
		panic("nonZero: " + v.Kind().String())
	}
}

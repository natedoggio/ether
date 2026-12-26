package debrid

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// What the name of a folder says, with the folder around the file and one that is called
// as the wanted show, "Signal", beside it: another show's, its own, or nothing.
var folderNames = []struct {
	name string
	show string // what is left of it, "" for no show
}{
	// A number is a name before a season's mark, and with a word.
	{"30 Rock", "30 Rock"},
	{"30 Rock S01", "30 Rock"},
	{"30.Rock.S01.1080p.WEB-DL.DDP5.1.H.264-GRP", "30 Rock"},
	{"12 Monkeys S01", "12 Monkeys"},
	{"3 Body Problem", "3 Body Problem"},
	{"3 Body Problem S01", "3 Body Problem"},
	{"9-1-1", "9-1-1"},
	{"9-1-1 S01", "9-1-1"},
	{"9-1-1.Season.1", "9-1-1"},
	{"1883 S01", "1883"},
	{"1883.S01.1080p", "1883"},
	{"1883 Season 1", "1883"},
	{"24 S01", "24"},
	{"24 - Season 1", "24"},
	{"The 100", "The 100"},
	{"The 4400 S02", "The 4400"},
	{"Station 19", "Station 19"},
	{"Station.19", "Station 19"},
	{"Station 19 S01", "Station 19"},
	{"Station_19_S01-S03", "Station 19"},
	{"Studio 60", "Studio 60"},
	{"Babylon 5", "Babylon 5"},
	{"Area 51", "Area 51"},
	{"Area 51 S01", "Area 51"},
	{"Room104", "Room104"},
	{"S01 and 1883 S01", "1883"},
	// A name with what stands around it.
	{"Harbour Lights", "Harbour Lights"},
	{"Harbour Lights (2019)", "Harbour Lights"},
	{"Harbour Lights 2019 S01", "Harbour Lights"},
	{"Harbour.Lights.S01.1080p.WEB-DL-GRP", "Harbour Lights"},
	{"Harbour.Lights.S01-S03.COMPLETE.2160p.UHD.BluRay.REMUX.HDR10.TrueHD.7.1.Atmos.x265-GRP", "Harbour Lights"},
	{"Harbour.Lights.S01.GERMAN.DL.720p.AMZN.WEB.H264-GRP", "Harbour Lights"},
	{"[Grp] Harbour Lights [BD 1080p]", "Harbour Lights"},
	{"\u3010Grp\u3011Harbour Lights", "Harbour Lights"},
	{"[Grp][Harbour Lights][01-12][1080p]", "Harbour Lights"},
	{"[Harbour Lights][Season 1][1080p]", "Harbour Lights"},
	{"[Grp][Season 1]", "Grp"}, // which of the two it is, nobody can tell
	{"01. Harbour Lights", "Harbour Lights"},
	{"2 - Harbour Lights", "Harbour Lights"},
	{"Harbour Lights Final Season", "Harbour Lights"},
	{"Harbour Lights Specials", "Harbour Lights"},
	{"Harbour Lights Uncensored", "Harbour Lights"},
	{"Harbour Lights - The Complete Series", "Harbour Lights The"},
	{"Harbour Lights 01-12", "Harbour Lights"},
	{"Harbour-Lights", "Harbour-Lights"},
	{"\u0413\u0430\u0432\u0430\u043d\u044c \u0421\u0435\u0437\u043e\u043d 1", "\u0413\u0430\u0432\u0430\u043d\u044c"},
	{"The Chi", "The Chi"},
	{"Harbour Lights Extended Cut", "Harbour Lights"},
	{"Signal", "Signal"},
	{"01. Signal", "Signal"},
	{"\u3010Grp\u3011Signal", "Signal"},
	{"Signal Final Season", "Signal"},
	{"Signal Specials", "Signal"},
	{"Signal Dubbed", "Signal"},
	{"Signal S01 1080p", "Signal"},
	{"Signal.Staffel.1", "Signal"},
	{"Signal.Complete.Series.S01-S03", "Signal"},
	{"[Grp] Signal [BD 1080p] S01", "Signal"},
	{"1080p Signal", "Signal"},
	{"The French", "The French"},
	// Seasons.
	{"Season 1", ""},
	{"season.01", ""},
	{"Season01", ""},
	{"Season One", ""},
	{"Season 1 and 2", ""},
	{"Seasons 1-3", ""},
	{"Season 1 (2019)", ""},
	{"Season 1 [1080p]", ""},
	{"Season 1 1080p BluRay x265 10bit", ""},
	{"[Grp] Season 1", ""},
	{"\u3010Grp\u3011Season 1", ""},
	{"S01", ""},
	{"S1", ""},
	{"S01-S03", ""},
	{"S01S02", ""},
	{"Season 1 720p RERIP", ""},
	{"S01 and S02", ""},
	{"S01 1080p", ""},
	{"S01.1080p.WEB-DL.DDP5.1.H.264-GRP", ""},
	{"T01", ""},
	{"Saison 1", ""},
	{"Staffel 1", ""},
	{"Temporada 1", ""},
	{"Stagione 1", ""},
	{"\u0421\u0435\u0437\u043e\u043d 1", ""},
	{"1. Staffel", ""},
	{"1 Staffel", ""},
	{"1 \u0441\u0435\u0437\u043e\u043d", ""},
	{"1 - Season 1", ""},
	{"01 Season 1", ""},
	{"1st Season", ""},
	{"2nd Season", ""},
	{"First Season", ""},
	{"The Complete First Season", ""},
	{"The Final Season", ""},
	{"The Complete Series", ""},
	{"\u7b2c1\u5b63", ""},
	{"\u7b2c\u4e00\u5b63", ""},
	{"\uc2dc\uc98c 1", ""},
	// Discs, parts and episodes.
	{"Disc 1", ""},
	{"Disc 1 (1080p)", ""},
	{"Disk_2", ""},
	{"CD1", ""},
	{"DVD 3", ""},
	{"Season 1 Disc 2", ""},
	{"S01D02", ""},
	{"Part 1", ""},
	{"Part 1 (1080p)", ""},
	{"Part II", ""},
	{"Vol. 1", ""},
	{"Volume 1", ""},
	{"Book 1", ""},
	{"Episodes 1-12", ""},
	{"Episode 4", ""},
	{"E01-E12", ""},
	{"S01E01-E12", ""},
	{"1x01-1x12", ""},
	{"BDMV", ""},
	// Numbers.
	{"01", ""},
	{"1", ""},
	{"01-12", ""},
	{"01 - 12", ""},
	{"2019", ""},
	// Extras, and words of quality.
	{"Specials", ""},
	{"Specials [1080p]", ""},
	{"Season 1 + Specials", ""},
	{"Extras", ""},
	{"Bonus", ""},
	{"OVA", ""},
	{"ova", ""},
	{"OVAs", ""},
	{"Featurettes", ""},
	{"Sample", ""},
	{"1080p", ""},
	{"720p WEB", ""},
	{"[1080p]", ""},
	{"German", ""},
	{"Extended Cut", ""},
	{"Director's Cut", ""},
	{"Uncensored", ""},
}

func TestFolderNames(t *testing.T) {
	const own = "Signal/S01E03.mkv"
	rel := core.Release{Name: "Pack.1080p.WEB-DL-GRP", Target: &core.ReleaseTarget{Season: 1, Episode: 4}}
	title := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 4, ShowTitle: "Signal"}
	for _, tc := range folderNames {
		if got := releaseparse.ShowIn(tc.name); got != tc.show {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.show)
		}
		for _, file := range []string{tc.name + "/S01E04.mkv", tc.name + "/1080p.S01E04.mkv", "Pack/" + tc.name + "/S01E04.mkv"} {
			beside := own
			if file[:5] == "Pack/" {
				beside = "Pack/" + own
			}
			if got := ofAnotherShow(file, []File{{Path: beside, Size: 1 << 30}, {Path: file, Size: 1 << 30}}, rel, title); got != (tc.show != "" && tc.show != "Signal") {
				t.Errorf("%s beside %s is another show's: %t", file, beside, got)
			}
		}
	}
}

// A folder over both is the wanted show's only if it has its name and no other.
func TestFolderOverBoth(t *testing.T) {
	for _, tc := range []struct {
		folder, show string
		mine         bool
	}{
		{"Signal", "Signal", true},
		{"Signal (2019)", "Signal", true},
		{"Signal S01", "Signal", true},
		{"Signal.S01-S03.1080p.WEB-DL.DDP5.1.H.264-GRP", "Signal", true},
		{"Signal.S01.and.S02.1080p", "Signal", true},
		{"[Grp] Signal - Season 1 + Specials [BD 1080p]", "Signal", true},
		{"The Complete Signal Collection", "Signal", true},
		{"The.Spanish.Harbour.S01.SPANISH.1080p.WEB-DL-GRP", "The Spanish Harbour", true},
		{"Station.19.S01-S03.1080p.WEB-DL-GRP", "Station 19", true},
		{"1883.S01.2160p.WEB-DL-GRP", "1883", true},
		{"Signal.S01.and.Station.19.S01", "Signal", false},
		{"Signal.S01.1080p.and.Station.19.S01.1080p.WEB-DL-GRP", "Signal", false},
		{"Signal S01 + 1883 S01", "Signal", false},
		{"Signal and Station 19", "Signal", false},
		{"Station.19.S01.and.Signal.S01", "Signal", false},
		{"Signal Origins", "Signal", false},
		{"Pack 1080p", "Signal", false},
		{"Season 1", "Signal", false},
	} {
		rel := core.Release{Name: "Pack.1080p.WEB-DL-GRP", Target: &core.ReleaseTarget{Season: 1, Episode: 4}}
		title := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 4, ShowTitle: tc.show}
		file := tc.folder + "/The Harbour/S01E04.mkv"
		for _, alias := range []string{"", releaseparse.Parse(tc.folder).Title} { // the search takes that from the release
			rel.Target.ShowTitles = []string{tc.show, alias}
			if got := ofAnotherShow(file, []File{{Path: tc.folder + "/" + tc.show + "/S01E03.mkv", Size: 1 << 30}, {Path: file, Size: 1 << 30}}, rel, title); got == tc.mine {
				t.Errorf("%s over both, for %s, also called %q: refused %t", tc.folder, tc.show, alias, got)
			}
		}
	}
}

// The show a file's own name says, before its number.
func TestKeepFileShow(t *testing.T) {
	for file, want := range map[string]string{
		"Signal.S01E04.mkv": "Signal", "Harbour Lights/[Grp] Signal - 04 [1080p].mkv": "Signal", "Signal.2019.S01E04.mkv": "Signal", "Station 19 - S01E04.mkv": "Station 19",
		"30.Rock.S01E04.mkv": "30 Rock", "1883.S01E04.mkv": "1883", "9-1-1.S01E04.mkv": "9 1 1", "24 S01E04.mkv": "24", "Room104.S01E04.mkv": "Room104",
		"1080p.S01E04.mkv": "", "720p WEB-DL S01E04.mkv": "", "S01E04.mkv": "", "04.mkv": "", "[Grp] 04.mkv": "", "[Grp] - 04.mkv": "", "Season 1 - 04.mkv": "", "Disc 1 - 04.mkv": "",
		"Part 1 - 04.mkv": "", "04 - S01E04.mkv": "", "4 - S01E04.mkv": "", "104 S01E04.mkv": "", "OVA - 04.mkv": "", "Extras - S01E04.mkv": "", "01x04.mkv": "", "German.S01E04.mkv": "",
	} {
		if got := KeepFileShow(file); got != want {
			t.Errorf("%s: %q, want %q", file, got, want)
		}
	}
}

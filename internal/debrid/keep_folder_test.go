package debrid

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A file whose name says no show is another show's when its folder says so, beside one
// of the wanted show.
func TestOfAnotherShow(t *testing.T) {
	rel := core.Release{Name: "Signal.S01.1080p.WEB-DL-GRP", Target: &core.ReleaseTarget{Season: 1, Episode: 4}}
	title := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 4, AbsoluteEpisode: 17, ShowTitle: "Signal", ShowAlternativeTitles: []string{"Das Zeichen"}}
	for _, tc := range []struct {
		file    string
		beside  []string
		another bool
	}{
		{"Harbour Lights/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Harbour Lights/04.mkv", []string{"Signal/03.mkv"}, true},
		// A word and a number are a name, unless the word is a season's or a disc's.
		{"Station 19/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Station.19/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Studio 60/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Babylon 5/Season 1/S01E04.mkv", []string{"Signal/Season 1/S01E03.mkv"}, true},
		{"Area 51/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Area 51 S01/S01E04.mkv", []string{"Signal S01/S01E03.mkv"}, true},
		{"Room104/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"The 100/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Signal/S01E04.mkv", []string{"Station 19/S01E03.mkv"}, false},
		{"Season 1/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"season.01/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"S01/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"S1/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"T01/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Saison 1/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Staffel 1/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Temporada 1/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Stagione 1/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"\u0421\u0435\u0437\u043e\u043d 1/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Disc 1/04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Disk_2/04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"CD1/04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"DVD 3/04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Part 1/04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Vol. 1/04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Volume 1/04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Book 1/04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"01/S01E04.mkv", []string{"Signal/S02E04.mkv"}, false},
		{"Harbour Lights/[Grp] 04.mkv", []string{"Signal/[Grp] 03.mkv"}, true},
		{"Harbour Lights/Season 1/S01E04.mkv", []string{"Signal/Season 1/S01E03.mkv"}, true},
		{"Harbour Lights/\u0421\u0435\u0437\u043e\u043d 1/S01E04.mkv", []string{"Signal/\u0421\u0435\u0437\u043e\u043d 1/S01E03.mkv"}, true},
		{"Harbour Lights/T01/S01E04.mkv", []string{"Signal/T01/S01E03.mkv"}, true},
		{"Both/Harbour.Lights.S01.1080p.WEB-DL-GRP/S01E04.mkv", []string{"Both/Signal.S01.1080p.WEB-DL-GRP/S01E03.mkv"}, true},
		{"Signal and Harbour Lights/Harbour Lights/S01E04.mkv", []string{"Signal and Harbour Lights/Signal/S01E03.mkv"}, true},
		{`Harbour Lights\Season 1\S01E04.mkv`, []string{`Signal\Season 1\S01E03.mkv`}, true},
		{"[Grp] Harbour Lights [BD 1080p]/Disc 1/04.mkv", []string{"[Grp] Das Zeichen [BD 1080p]/Disc 1/03.mkv"}, true},
		{"Harbour Lights Final Season/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Harbour Lights Uncensored/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Harbour Lights/S01E04.mkv", []string{"Signal Dubbed/S01E03.mkv"}, true},
		{"Signal/Season 1/S01E04.mkv", []string{"Harbour Lights/Season 1/S01E03.mkv"}, false},
		{"Das Zeichen (2019)/S01E04.mkv", []string{"Harbour Lights/S01E03.mkv"}, false},
		{"Signal (2019)/S01E04.mkv", []string{"Signal (2019)/S01E03.mkv"}, false},
		{"Harbour Lights/Signal.S01E04.mkv", []string{"Signal/S01E03.mkv"}, false}, // the file's own name goes first
		{"Harbour.Lights.S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},        // and is compared with names of files
		{"Signal/Alt - 04.mkv", []string{"Signal/Specials/S00E01.mkv", "Signal/NCOP/01.mkv"}, false},
		// Anything below the show's folder is the show's.
		{"Signal/Harbour Lights/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Signal/The Harbour/04.mkv", []string{"Signal/The Tides/09.mkv", "Signal/Specials/S00E01.mkv", "Signal/Extras/01.mkv", "Signal/Subs/S01E04.srt"}, false},
		{"Signal/The Harbour/04.mkv", []string{"Signal/Signal.S01E03.mkv"}, false},
		{"Signal/The Harbour/04.mkv", []string{"Harbour Lights/S01E03.mkv", "Signal/S01E05.mkv"}, false},
		{"Signal/The Complete First Season/S01E04.mkv", []string{"Signal/2nd Season/S02E04.mkv"}, false},
		{"Signal/Disc 2/04.mkv", []string{"Signal/Disc 1/03.mkv", "Signal/Extras/interview.mkv"}, false},
		{"Signal/Extended Cut/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Signal/Specials [1080p]/S01E04.mkv", []string{"Signal/Season 2/S02E01.mkv"}, false},
		{"Signal/01/S01E04.mkv", []string{"Signal/Season 2/S02E01.mkv"}, false},
		{"Signal.Complete.Series.S01-S03/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"[Grp] Signal [BD 1080p] S01/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Signal.Staffel.1/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Signal Final Season/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Signal Specials/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Signal S01 1080p/S01E04.mkv", []string{"Signal S02 720p/S02E04.mkv"}, false},
		{"Signal - Origins/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false}, // not told apart
		// Folders that say nothing.
		{"S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Season 1/S01E04.mkv", []string{"Season 2/S02E04.mkv", "Specials/S00E01.mkv", "Signal.S01E03.mkv"}, false},
		{"S01 1080p/S01E04.mkv", []string{"S02 1080p/S02E04.mkv", "Signal.S01E03.mkv"}, false},
		{"2nd Season/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"\u0421\u0435\u0437\u043e\u043d 1/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Staffel 1/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Disc 1/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"BDMV/STREAM/00004.m2ts", []string{"BDMV/STREAM/00003.m2ts"}, false},
		{"Specials/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"ova/04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Harbour Lights Specials/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Signal - The Complete Series/Disc 1 (1080p)/04.mkv", []string{"Signal - The Complete Series/Disc 2 (1080p)/09.mkv"}, false},
		{"Signal.S01.1080p.WEB-DL/Extended Cut/S01E04.mkv", []string{"Signal.S01.1080p.WEB-DL/Signal Specials/S00E01.mkv"}, false},
		{"Pack/Harbour Lights/S01E04.mkv", []string{"Pack/Signal/S01E03.mkv", "sample.mkv"}, true},
		{"Harbour Lights/S01E04.mkv", []string{"Signal/cover.jpg"}, false}, // no video
		// The show in the name of a file beside the folder says nothing of the folder.
		{"Harbour Lights/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Harbour Lights/S01E04.mkv", []string{"More/Signal.S01E03.mkv"}, false},
		{"Extras/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Disc 1 (1080p)/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Part 1 (1080p)/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"01-12/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Episodes 1-12/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"The Complete First Season/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"[Grp] Season 1/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"1. Staffel/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"\u7b2c1\u5b63/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"1080p/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Extended Cut/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"BDMV/STREAM/00004.m2ts", []string{"Signal.S01E03.mkv"}, false},
		{"\u3010Grp\u3011Signal/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"01. Signal/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		// Nothing is known to be the show's.
		{"The Harbour/04.mkv", []string{"The Tides/09.mkv"}, false},
		{"Harbour Lights/S01E04.mkv", []string{"Harbour Lights/S01E03.mkv"}, false},
		{"Harbour Lights/Season 1/S01E04.mkv", []string{"Harbour Lights/Season 2/S02E04.mkv", "Harbour Lights/Extras/interview.mkv"}, false},
	} {
		files := []File{{Path: tc.file, Size: 1 << 30}}
		for _, f := range tc.beside {
			files = append(files, File{Path: f, Size: 1 << 30})
		}
		if got := ofAnotherShow(tc.file, files, rel, title); got != tc.another {
			t.Errorf("%s beside %q: %t", tc.file, tc.beside, got)
		}
	}
}

// The one choice refuses such a file, whatever its target says beside the number, and
// says why. Not for a release that a person picked, and not without an episode.
func TestKeepChooseOtherShow(t *testing.T) {
	const theirs = "Harbour Lights/S01E04.mkv"
	files := []File{{Path: "Signal/S01E02.mkv", Size: 1 << 30}, {Path: theirs, Size: 1 << 30}}
	title := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 4}
	index := 1
	for name, target := range map[string]*core.ReleaseTarget{
		"none": nil, "number": {Season: 1, Episode: 4}, "file": {Season: 1, Episode: 4, ExactFile: theirs}, "place": {Season: 1, Episode: 4, FileIndex: &index},
	} {
		rel := core.Release{Name: "Signal.S01.1080p", Target: target}
		_, err := KeepChoose(files, rel, title)
		_, posted := KeepChooseNZB(files, rel, title, false)
		if !KeepOtherShow(err) || !KeepOtherShow(posted) || !KeepContentRefused(err) || !KeepFileMissing(err) || !errors.Is(err, core.ErrWrongContent) {
			t.Errorf("%s: %v, %v", name, err, posted)
		}
		if f, err := KeepChoosePicked(files, rel, title); err != nil || f.Path != theirs {
			t.Errorf("%s, picked: %q %v", name, f.Path, err)
		}
		if f, err := KeepChooseNZB(files, rel, title, true); err != nil || f.Path != theirs {
			t.Errorf("%s, a picked NZB: %q %v", name, f.Path, err)
		}
	}
	if f, err := KeepChoose(files, core.Release{Name: "Signal.S01.1080p", Target: &core.ReleaseTarget{Season: 1, Episode: 4}}, nil); err != nil || f.Path != theirs {
		t.Errorf("without a title: %q %v", f.Path, err)
	}
}

// A waiting Real-Debrid item gets no selection for another show's file, unless a person
// picked its release.
func TestResumeSelectionOtherShow(t *testing.T) {
	for _, picked := range []bool{false, true} {
		db := store.OpenTest(t)
		a := newRDSelect(t, true, false, "/Show/S01E01.mkv", "/Harbour Lights/S01E02.mkv")
		s := keepAll(a.f.service(db, nil))
		fp := s.active()[0].accountFP()
		insertClaim(t, db, removingClaim{id: "claim", provider: "account", kind: "realdebrid", account: fp, hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "77"})
		if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET lane='keep-add',proof='strong',origin='created' WHERE claim_id='claim'`); err != nil {
			t.Fatal(err)
		}
		rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Show.S01", Target: &core.ReleaseTarget{Season: 1, Episode: 2}}
		err := s.ResumeKeepSelection(t.Context(), "account", KeepResume{ClaimID: "claim", CredentialFP: fp, ItemID: "77", Release: rel, Picked: picked,
			Title: &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 2}, AllowDownload: func() bool { return true },
			AuthorizeSelect: func(context.Context, KeepSelection) error { return nil }})
		if picked != (err == nil) || picked != (len(a.selects()) == 1) || !picked && !KeepContentRefused(err) {
			t.Errorf("picked %t: selected %v, %v", picked, a.selects(), err)
		}
	}
}

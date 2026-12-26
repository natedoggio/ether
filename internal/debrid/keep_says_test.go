package debrid

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a name says of a title, and which file the one choice takes by that. A film and a show go
// by one rule, and so do torrents and NZBs.
func TestKeepNameSays(t *testing.T) {
	film := func(title string, year int) *core.Title {
		return &core.Title{Type: core.TypeMovie, Title: title, Year: year}
	}
	signal, harbour := film("The Signal", 1999), film("The Harbour", 2001)
	harbour.OriginalTitle, harbour.AlternativeTitles = "Der Hafen", []string{"Le Port du Nord"}
	show := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 4, ShowTitle: "Signal", ShowOriginalTitle: "Das Zeichen", ShowYear: 2015}
	for _, tc := range []struct {
		title   *core.Title
		release string
		name    string
		says    NameSays
	}{
		{title: signal, name: "The.Signal.1999.1080p.BluRay.x264-GRP.mkv", says: SaysThis},
		{title: signal, name: "The Signal.mkv", says: SaysThis},
		{title: signal, name: "The.Signal.2000.mkv", says: SaysThis}, // released a year later elsewhere
		{title: signal, name: "the.signal.1998.mkv", says: SaysThis},
		{title: signal, name: "The.Signal.2014.1080p.mkv", says: SaysOther},
		{title: signal, name: "Different.Film.1982.1080p.mkv", says: SaysOther},
		{title: signal, name: "Different Film (1982).mkv", says: SaysOther},
		{title: signal, name: "Le.Signe.1999.mkv", says: SaysUnknown},
		{title: signal, name: "Le.Signe.FRENCH.1080p.mkv", says: SaysUnknown},
		{title: signal, name: "The.Signal.Returns.1999.mkv", says: SaysUnknown},
		{title: signal, name: "The.Signal.Returns.2008.mkv", says: SaysOther},
		{title: signal, name: "Other.Show.S01E03.1080p.mkv", says: SaysOther},
		{title: signal, name: "Other.Show.1x03.mkv", says: SaysOther},
		{title: signal, name: "Other.Show.S00E03.The.Signal.mkv", says: SaysUnknown}, // a film can be a special
		// The year of an edition or of a collection is not the film's, nor a proof that it is this one.
		{title: signal, name: "The.Signal.1999.Remastered.2019.mkv", says: SaysThis},
		{title: signal, name: "The.Signal.2019.Remastered.1080p.mkv", says: SaysUnknown},
		{title: signal, name: "The.Signal.Anniversary.Edition.2019.mkv", says: SaysUnknown},
		{title: signal, name: "The.Signal.Collection.2015.mkv", says: SaysUnknown},
		{title: signal, name: "The.Signal.1980.1080p.Remastered.2019.mkv", says: SaysOther}, // nor do they make a range
		{title: signal, name: "The.Signal.1980.Remastered.2019.mkv", says: SaysOther},
		{title: signal, name: "The.Signal.Remastered.2019.1999.mkv", says: SaysUnknown},
		{title: signal, name: "The.Signal.Collection.1997-2003.mkv", says: SaysUnknown},
		{title: signal, name: "The.Signal.2005-2010.mkv", says: SaysUnknown},
		{title: signal, name: "Harbour.1999.1080p.mkv", says: SaysUnknown}, // one word is a title beside a year
		{title: signal, name: "Harbour.1980.mkv", says: SaysOther},
		{title: signal, name: "grp-tsig1080p.mkv", says: SaysNothing},
		{title: signal, name: "a8f5f167f44f4964e6c998dee827110c.mkv", says: SaysNothing},
		{title: signal, name: "movie.mkv", says: SaysNothing},
		{title: signal, name: "00800.m2ts", says: SaysNothing},
		{title: harbour, name: "Der.Hafen.2001.German.mkv", says: SaysThis},
		{title: harbour, name: "Le.Port.du.Nord.2002.mkv", says: SaysThis},
		{title: harbour, release: "El.Puerto.2001.1080p.WEB-DL-GRP", name: "El.Puerto.mkv", says: SaysThis},
		{title: harbour, name: "El.Puerto.2002.mkv", says: SaysUnknown},
		// A year can be the title, or of it.
		{title: film("1917", 2019), name: "1917.2019.1080p.mkv", says: SaysThis},
		{title: film("1917", 2019), name: "1917.mkv", says: SaysThis},
		{title: film("2001: The Voyage", 1968), name: "2001.The.Voyage.1968.mkv", says: SaysThis},
		{title: film("Harbour 2049", 2017), name: "Harbour.2049.2017.2160p.mkv", says: SaysThis},
		{title: film("Harbour", 1982), name: "Harbour.2049.2017.2160p.mkv", says: SaysOther},
		{title: film("Harbour", 0), name: "Different.Film.1982.mkv", says: SaysUnknown},

		{title: show, name: "Signal.S01E04.1080p.mkv", says: SaysThis},
		{title: show, name: "Das.Zeichen.S01E04.mkv", says: SaysThis},
		{title: show, name: "Signal.2018.S01E04.mkv", says: SaysThis}, // of the season
		{title: show, name: "Signal.1997.S01E04.mkv", says: SaysOther},
		{title: show, name: "Harbour.Lights.1997.S01E04.mkv", says: SaysOther},
		{title: show, name: "Harbour.Lights.S01E04.mkv", says: SaysUnknown},
		{title: show, name: "S01E04.mkv", says: SaysNothing},
		{title: show, name: "04.mkv", says: SaysNothing},
		{title: show, name: "a8f5f167f44f4964e6c998dee827110c.mkv", says: SaysNothing},
	} {
		rel := core.Release{Name: tc.release}
		if got := KeepNameSays("Some Folder/"+tc.name, rel, tc.title); got != tc.says {
			t.Errorf("%s (%d), %s: %d, want %d", tc.title.Title+tc.title.ShowTitle, tc.title.Year, tc.name, got, tc.says)
		}
	}

	const size = 2 << 30
	for _, tc := range []struct {
		name  string
		title *core.Title
		files []string
		taken string // "" for none
	}{
		{"a film's own", signal, []string{"The.Signal.1999.mkv"}, "The.Signal.1999.mkv"},
		{"another film's", signal, []string{"Different.Film.1982.1080p.mkv"}, ""},
		{"another film's, in a folder of the right name", signal, []string{"The.Signal.1999/Different.Film.1982.mkv"}, ""},
		{"a translation", signal, []string{"Le.Signe.1999.mkv"}, "Le.Signe.1999.mkv"},
		{"no name", signal, []string{"a8f5f167f44f4964e6c998dee827110c.mkv"}, "a8f5f167f44f4964e6c998dee827110c.mkv"},
		{"no name, in another film's folder", signal, []string{"Different.Film.1982.1080p/movie.mkv"}, ""},
		{"no name, in the folder of a series of films", signal, []string{"The Signal Collection 1997-2003/movie.mkv"}, "The Signal Collection 1997-2003/movie.mkv"},
		{"no name, in the folder of an edition", signal, []string{"The Signal 2019 Remastered/movie.mkv"}, "The Signal 2019 Remastered/movie.mkv"},
		{"another film of one word beside this one", signal, []string{"Harbour.1999.mkv", "The.Signal.1999.sample.mkv"}, ""},
		{"an episode for a film", signal, []string{"Other.Show.S01E03.mkv"}, ""},
		{"an episode", show, []string{"Signal.S01E04.mkv"}, "Signal.S01E04.mkv"},
		{"another show's beside one of this", show, []string{"Harbour.Lights.S01E04.mkv", "Signal.S01E03.mkv"}, ""},
		{"a show with a name that nobody knows", show, []string{"El.Signo.S01E04.mkv", "El.Signo.S01E03.mkv"}, "El.Signo.S01E04.mkv"},
		{"another season", show, []string{"Signal.S02E04.mkv"}, ""},
		{"another episode", show, []string{"Signal.S01E05.mkv"}, ""},
	} {
		rel := core.Release{Name: "The.Signal.1999.1080p.WEB-DL-GRP"}
		if tc.title.Type == core.TypeEpisode {
			rel = core.Release{Name: "Signal.S01.1080p.WEB-DL-GRP", Target: &core.ReleaseTarget{Season: 1, Episode: 4}}
		}
		var files []File
		for _, f := range tc.files {
			files = append(files, File{Path: f, Size: size})
		}
		torrent, err := KeepChoose(files, rel, tc.title)
		nzb, nerr := KeepChooseNZB(files, rel, tc.title, false)
		if err != nil {
			torrent = File{}
		}
		if nerr != nil {
			nzb = File{}
		}
		if torrent.Path != tc.taken || nzb.Path != tc.taken {
			t.Errorf("%s: a torrent's %q (%v), an NZB's %q (%v), want %q", tc.name, torrent.Path, err, nzb.Path, nerr, tc.taken)
		}
		// What a title has already plays all the same.
		if had, perr := KeepChoosePicked(files, rel, tc.title); perr == nil {
			at := slices.IndexFunc(files, func(f File) bool { return f.Path == had.Path })
			if err := heldChosen(files, at, rel, HeldItem{Title: tc.title}); err != nil {
				t.Errorf("%s: a play of it: %v", tc.name, err)
			}
		}
	}
}

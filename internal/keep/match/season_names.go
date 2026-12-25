package match

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// The proof a season's torrent is bound by, for the episode of its job and for
// every other one: it was ranked for the episode, the file choice takes one file
// (choose, which knows the episode's other numbers), and that file's own name
// says neither another episode nor another show (namedOtherwise). A file that says only
// its number is good.
// namesEpisode asks for more, of a torrent nobody chose for its title.

// another reports whether the file choice for t takes a file that the torrent's name
// does not tell of: from the torrent of a season's job, or of one that tries what the
// feeds brought of an episode, one named as something else, and for a film of the
// feeds one named as a cinema's. Every other job goes by the choice alone.
// A repair takes the file that was lost, which its record names, or none. An import takes
// the one that a server knows: that of its size, if there is one, and if only a name leads
// to it no other (Finder).
func (p *pass) another(t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	_, fed := p.job.Fed()
	if p.job.Kind != keep.JobSeason && !p.repairs && !fed && !p.imports && !p.job.Automatic() {
		return false
	}
	f, _, ok := choose(t, r, files)
	if p.repairs {
		return ok && p.repair.FileSize > 0 && f.Size != p.repair.FileSize
	}
	if ok && p.size > 0 && f.Size != p.size && (p.named || slices.ContainsFunc(files, func(f debrid.KeepFile) bool { return f.Size == p.size })) {
		return true
	}
	if ok && t.Type == core.TypeMovie {
		if p.imports {
			return false
		}
		name := path.Base(f.Path)
		return fromCinema(t, core.Release{Name: strings.TrimSuffix(name, path.Ext(name))})
	}
	return ok && namedOtherwise(f.Path, t, r, files)
}

var (
	reGroupName = regexp.MustCompile(`^(?:\s*[\[(][^\])]*[\])])+`)
	// The first word of a season or an episode, or a number after a dash.
	// "Part 4" is one only if nothing else is.
	rePartName = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:Part|Pt)[ ._-]*\d`)
	// S01E03, S01E03-E05, S01E03E04 or 1x03, wherever it stands.
	reOwnNumber = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:S(\d{1,4})[ ._-]*E(\d{1,4})(?:-?E(\d{1,4}))?|(\d{1,2})x(\d{1,3}))(?:$|[^\pL\pN])`)
	// "Season 1", "S01", "Disc 2", "01": one word at most, and a number.
	reNumberFolder = regexp.MustCompile(`^\pL*[ ._-]*\d+$`)
	// The whole name of a folder beside the seasons, like "Season 0".
	reExtraFolder = regexp.MustCompile(`(?i)^(?:Specials?|Extras?|OVAs?)$`)
	reNumberName  = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:S\d+[ ._-]*E\d|\d{1,2}x\d{1,3}(?:$|[^\pL\pN])|(?:S|E|EP|Seasons?|Episodes?)[ ._-]*\d)|\s-\s*\d{1,4}(?:v\d)?(?:$|[^\pL\pN])`)
)

// showNamed is the show a file's own name says before its number, "" when it
// says none.
func showNamed(file string) string {
	name := path.Base(strings.ReplaceAll(file, "\\", "/"))
	name = name[len(reGroupName.FindString(name)):]
	at := reNumberName.FindStringIndex(name)
	if at == nil && strings.IndexFunc(name, unicode.IsNumber) != 0 {
		at = rePartName.FindStringIndex(name)
	}
	if at == nil || strings.IndexFunc(name[:at[0]], unicode.IsLetter) < 0 {
		return ""
	}
	words := strings.FieldsFunc(name[:at[0]], func(r rune) bool { return strings.ContainsRune(" ._-()[]", r) })
	if last := len(words) - 1; last > 0 && reYear.MatchString(words[last]) {
		words = words[:last]
	}
	return strings.Join(words, " ")
}

// namedOtherwise reports whether file, which the choice for t took, is named as
// another episode or as another show's.
func namedOtherwise(file string, t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	return anotherNumber(file, t, r.Target) || anotherShow(file, t, r, files)
}

// anotherNumber reports whether file says a season with an episode, and none of
// that is a numbering of t's. Of a pack that is numbered by a crosswalk only the
// choice knows.
func anotherNumber(file string, t *core.Title, target *core.ReleaseTarget) bool {
	said := reOwnNumber.FindAllStringSubmatch(path.Base(strings.ReplaceAll(file, "\\", "/")), -1)
	if len(said) == 0 || target != nil && target.CrosswalkPack != nil {
		return false
	}
	is := []core.EpisodeNumber{{Season: t.Season, Episode: t.Episode}, {Season: 1, Episode: t.AbsoluteEpisode}, {Season: t.Season, Episode: t.AbsoluteEpisode}}
	if g := target; g != nil {
		is = append(is, core.EpisodeNumber{Season: g.Season, Episode: g.Episode}, core.EpisodeNumber{Season: g.CanonicalSeason, Episode: g.CanonicalEpisode},
			core.EpisodeNumber{Season: 1, Episode: g.AbsoluteEpisode}, core.EpisodeNumber{Season: g.Season, Episode: g.AbsoluteEpisode},
			core.EpisodeNumber{Season: g.Cour, Episode: g.CourEpisode}, core.EpisodeNumber{Season: g.Season, Episode: g.CourEpisode})
		for _, a := range g.Aliases {
			is = append(is, core.EpisodeNumber{Season: a.Season, Episode: a.Episode})
		}
	}
	return !slices.ContainsFunc(said, func(m []string) bool {
		n := func(i int) int { v, _ := strconv.Atoi(m[i]); return v }
		season, first, last := n(1)+n(4), n(2)+n(5), max(n(2)+n(5), n(3))
		return slices.ContainsFunc(is, func(e core.EpisodeNumber) bool {
			return e.Episode > 0 && e.Season == season && first <= e.Episode && e.Episode <= last
		})
	})
}

// anotherShow reports whether file is named as another show's: by a name that is
// neither the release's nor one the catalogue knows, while another file of the
// torrent has a different one. A torrent whose files all have one unknown name
// has the show's under a name nobody listed. One whose name says no show goes by its
// folders (inAnotherFolder).
func anotherShow(file string, t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	known := append([]string{t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle, t.SeasonTitle}, t.ShowAlternativeTitles...)
	if r.Target != nil {
		known = append(known, r.Target.ShowTitles...)
	}
	listed := len(known)
	known = append(known, releaseparse.Parse(r.Name).Title, showNamed(r.Name))
	name := showNamed(file)
	if name == "" {
		return inAnotherFolder(file, files, known[:listed], known)
	}
	is := func(name string) func(string) bool {
		return func(title string) bool { return title != "" && releaseparse.TitlesMatch(name, title) }
	}
	return !slices.ContainsFunc(known, is(name)) && slices.ContainsFunc(files, func(f debrid.KeepFile) bool {
		other := showNamed(f.Path)
		return other != "" && !is(name)(other)
	})
}

// inAnotherFolder reports whether file, whose name says no show, lies in another show's
// folder: where its path and that of another video part, that one goes on with a folder of
// the wanted show and file with one of something else. No less is a proof, for the folders
// of one show have all kinds of names. What lies anywhere below the show's own folder is
// the show's.
func inAnotherFolder(file string, files []debrid.KeepFile, listed, known []string) bool {
	wanted := func(folder string) bool { return beginsWithTitle(folder, known) }
	own := foldersOf(file)
	return slices.ContainsFunc(files, func(f debrid.KeepFile) bool {
		other, n := foldersOf(f.Path), 0
		for n < min(len(own), len(other)) && own[n] == other[n] {
			n++
		}
		if n == len(own) || n == len(other) || !nzb.IsVideoExt(strings.TrimPrefix(path.Ext(f.Path), ".")) {
			return false
		}
		// A folder over both is often called as the release, which can name both shows.
		return wanted(other[n]) && saysMore(own[n]) && !slices.ContainsFunc(own[n:], wanted) &&
			!slices.ContainsFunc(own[:n], func(folder string) bool { return titled(releaseparse.Parse(folder).Title, listed) })
	})
}

// foldersOf are the folders in the path of file, from the top.
func foldersOf(file string) []string {
	parts := strings.Split(strings.Trim(strings.ReplaceAll(file, "\\", "/"), "/"), "/")
	return parts[:len(parts)-1]
}

func titled(name string, titles []string) bool {
	return slices.ContainsFunc(titles, func(title string) bool { return title != "" && releaseparse.TitlesMatch(name, title) })
}

// beginsWithTitle reports whether a folder's name is one of the titles, or begins with one
// at the end of a word.
func beginsWithTitle(folder string, titles []string) bool {
	words := strings.FieldsFunc(folder[len(reGroupName.FindString(folder)):], func(r rune) bool { return strings.ContainsRune(" ._-()[]", r) })
	for n := range words {
		if titled(strings.Join(words[:n+1], " "), titles) {
			return true
		}
	}
	return false
}

// saysMore reports whether a folder's name has more in it than a season, a disc or a number.
// "Specials" alone is a season.
func saysMore(folder string) bool {
	if reNumberFolder.MatchString(folder) || reExtraFolder.MatchString(folder) {
		return false
	}
	p := releaseparse.Parse(folder)
	return len(p.Seasons) == 0 || len(releaseparse.Parse(p.Title).Seasons) == 0 && strings.IndexFunc(p.Title, unicode.IsNumber) != 0
}

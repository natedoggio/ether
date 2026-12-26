package match

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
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
// feeds one named as a cinema's. Every other job goes by the choice alone, which for
// all but a pick refuses the file in another show's folder: that is one of these too.
// A repair takes the file that was lost, which its record names, or none. An import takes
// the one that a server knows: that of its size, if there is one, and if only a name leads
// to it no other (Finder).
func (p *pass) another(t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	if n := p.sized(files); n > 0 {
		f, _, ok := choose(t, r, files, true)
		return n > 1 || ok && (f.Size != p.size || saysOtherEpisode(t, r.Target, f.Path))
	}
	if !p.picked && ofAnotherShow(t, r, files) {
		return true
	}
	if !p.asksNames() && !p.repairs && !p.imports {
		return false
	}
	f, _, ok := choose(t, r, files, p.picked)
	if p.repairs {
		return ok && p.repair.FileSize > 0 && f.Size != p.repair.FileSize
	}
	if ok && p.size > 0 && p.named {
		return true // it has none of that size
	}
	return ok && !(p.imports && t.Type == core.TypeMovie) && namedAnother(f.Path, t, r, files)
}

// asksNames reports whether the job takes no file that is named as something else: that of
// a season, of what the feeds brought, or one that nobody pressed for.
func (p *pass) asksNames() bool {
	_, fed := p.job.Fed()
	return fed || p.job.Kind == keep.JobSeason || p.job.Automatic()
}

// anotherNZB is another for the file that the choice for t took of an NZB.
func (p *pass) anotherNZB(t *core.Title, r core.Release, l *vault.Layout, file string) bool {
	if !p.asksNames() {
		return false
	}
	files := make([]debrid.KeepFile, len(l.Members))
	for i, m := range l.Members {
		files[i] = debrid.KeepFile{Path: m.Name, Size: m.Size}
	}
	return namedAnother(file, t, r, files)
}

// namedAnother reports whether file, one of files, says that it is not of title t: of a film
// one from a cinema, else another episode or show.
func namedAnother(file string, t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	if t.Type == core.TypeMovie {
		name := path.Base(file)
		return fromCinema(t, core.Release{Name: strings.TrimSuffix(name, path.Ext(name))})
	}
	return namedOtherwise(file, t, r, files)
}

// sized is how many of files have the very size of the one that a server has for the title of an
// import. A single one is it, whatever the names say, but for its number.
func (p *pass) sized(files []debrid.KeepFile) (n int) {
	for _, f := range files {
		if p.imports && p.size > 0 && f.Size == p.size {
			n++
		}
	}
	return n
}

var (
	// S01E03, S01E03-E05, S01E03E04 or 1x03, wherever it stands.
	reOwnNumber = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:S(\d{1,4})[ ._-]*E(\d{1,4})(?:-?E(\d{1,4}))?|(\d{1,2})x(\d{1,3}))(?:$|[^\pL\pN])`)
	// 03 or 03 - Its Name: nothing but the number says which one it is.
	reBareNumber = regexp.MustCompile(`^0*(\d{1,3})(?:$| - )`)
)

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
	is := numbersOf(t, target)
	return !slices.ContainsFunc(said, func(m []string) bool {
		n := func(i int) int { v, _ := strconv.Atoi(m[i]); return v }
		season, first, last := n(1)+n(4), n(2)+n(5), max(n(2)+n(5), n(3))
		return slices.ContainsFunc(is, func(e core.EpisodeNumber) bool {
			return e.Episode > 0 && e.Season == season && first <= e.Episode && e.Episode <= last
		})
	})
}

// numbersOf are the seasons and episodes that t is called by, one numbering each.
func numbersOf(t *core.Title, target *core.ReleaseTarget) []core.EpisodeNumber {
	is := []core.EpisodeNumber{{Season: t.Season, Episode: t.Episode}, {Season: 1, Episode: t.AbsoluteEpisode}, {Season: t.Season, Episode: t.AbsoluteEpisode}}
	if g := target; g != nil {
		is = append(is, core.EpisodeNumber{Season: g.Season, Episode: g.Episode}, core.EpisodeNumber{Season: g.CanonicalSeason, Episode: g.CanonicalEpisode},
			core.EpisodeNumber{Season: 1, Episode: g.AbsoluteEpisode}, core.EpisodeNumber{Season: g.Season, Episode: g.AbsoluteEpisode},
			core.EpisodeNumber{Season: g.Cour, Episode: g.CourEpisode}, core.EpisodeNumber{Season: g.Season, Episode: g.CourEpisode})
		for _, a := range g.Aliases {
			is = append(is, core.EpisodeNumber{Season: a.Season, Episode: a.Episode})
		}
	}
	return is
}

// saysOtherEpisode reports whether one of the names plainly says another season or episode than t is,
// in any numbering of t's. It judges what has the size of a server's file, so a year or another
// title is no matter. A name that is a path has the season of its folder if it says none.
func saysOtherEpisode(t *core.Title, target *core.ReleaseTarget, names ...string) bool {
	if t.Type != core.TypeEpisode || target != nil && target.CrosswalkPack != nil {
		return false
	}
	is := numbersOf(t, target)
	return slices.ContainsFunc(names, func(name string) bool {
		if anotherNumber(name, t, target) {
			return true
		}
		base := path.Base(strings.ReplaceAll(name, "\\", "/"))
		info := releaseparse.Parse(base)
		seasons, episodes := info.Seasons, slices.Concat(info.Episodes, info.AbsoluteEpisodes)
		if len(seasons) == 0 {
			seasons = releaseparse.FolderSeasons(name)
		}
		if m := reBareNumber.FindStringSubmatch(strings.TrimSuffix(base, path.Ext(base))); m != nil && len(info.Seasons)+len(episodes) == 0 {
			n, _ := strconv.Atoi(m[1])
			episodes = []int{n, n % 100} // 205 can be the fifth of the second season
		}
		return len(seasons)+len(episodes) > 0 && !slices.ContainsFunc(is, func(e core.EpisodeNumber) bool {
			return (len(seasons) == 0 || slices.Contains(seasons, e.Season)) && (len(episodes) == 0 || e.Episode > 0 && slices.Contains(episodes, e.Episode))
		})
	})
}

// anotherShow reports whether file is named as another show's: by a name that is
// neither the release's nor one the catalogue knows, while another file of the
// torrent has a different one. A torrent whose files all have one unknown name
// has the show's under a name nobody listed. What the folders say of one whose name
// says no show is the file choice's to judge (debrid.KeepChoose).
func anotherShow(file string, t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	known := append([]string{t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle, t.SeasonTitle}, t.ShowAlternativeTitles...)
	if r.Target != nil {
		known = append(known, r.Target.ShowTitles...)
	}
	known = append(known, releaseparse.Parse(r.Name).Title, debrid.KeepFileShow(r.Name))
	name := debrid.KeepFileShow(file)
	if name == "" {
		return false
	}
	is := func(name string) func(string) bool {
		return func(title string) bool { return title != "" && releaseparse.TitlesMatch(name, title) }
	}
	return !slices.ContainsFunc(known, is(name)) && slices.ContainsFunc(files, func(f debrid.KeepFile) bool {
		other := debrid.KeepFileShow(f.Path)
		return other != "" && !is(name)(other)
	})
}

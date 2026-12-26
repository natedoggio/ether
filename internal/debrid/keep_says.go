package debrid

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// NameSays is what the name of one file says of a title.
type NameSays int

const (
	// SaysNothing: it is hidden, or a short one that is no name of a title.
	SaysNothing NameSays = iota
	// SaysThis: a name that the catalogue or the release has for the title, and no other year.
	SaysThis
	// SaysUnknown: a name that nobody here knows. It can be a translation.
	SaysUnknown
	// SaysOther: plainly something else.
	SaysOther
)

var (
	reSaidEpisode = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:S0*[1-9]\d*[ ._-]*E\d{1,4}|0*[1-9]\d?x\d{2,3})(?:$|[^\pL\pN])`)
	reSaidYear    = regexp.MustCompile(`^(?:18|19|20)\d{2}$`)
	reSaidEdition = regexp.MustCompile(`(?i)^(?:re-?master(?:ed)?|restor(?:ed|ation)|anniversary|edition|collection)$`)
)

// KeepNameSays is the one rule for what the name of a file, without its folders, says of t, which
// the release rel was found for. A name that nobody knows is another title's only by a year that
// cannot be t's: for a film any but its own and the ones beside it, for a show one before it
// began. The year of an edition or a collection is no film's. An episode's number is left to the
// file choice. It is for what is new: what somebody has already goes by its size.
func KeepNameSays(name string, rel core.Release, t *core.Title) NameSays {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	return nameSays(strings.TrimSuffix(name, path.Ext(name)), rel, t)
}

// KeepFolderSays is that for a name without an ending: of a folder, an archive or a post. For a
// show it need not have a number.
func KeepFolderSays(name string, rel core.Release, t *core.Title) NameSays {
	says := nameSays(name, rel, t)
	if says != SaysNothing || t.Type != core.TypeEpisode {
		return says
	}
	show := releaseparse.ShowIn(name)
	_, titles := showNames(rel, t)
	switch {
	case show == "" || releaseparse.IsObfuscated(show):
		return SaysNothing
	case titled(show, titles):
		return SaysThis
	}
	return SaysUnknown
}

func nameSays(name string, rel core.Release, t *core.Title) NameSays {
	if t.Type == core.TypeEpisode {
		return showSays(name, rel, t)
	}
	if reSaidEpisode.MatchString(name) {
		return SaysOther
	}
	said := releaseparse.Parse(name).Title
	titles := append([]string{t.Title, t.OriginalTitle, t.EnglishTitle, releaseparse.Parse(rel.Name).Title}, t.AlternativeTitles...)
	if rel.Target != nil {
		titles = append(titles, rel.Target.MovieTitles...)
	}
	words := nameWords(name)
	own := 0 // how many of them are the title, which can be or have a year: 1917
	for n := range words {
		if titled(strings.Join(words[:n+1], " "), titles) {
			own = n + 1
		}
	}
	year := func(n int) int {
		if n < own || n >= len(words) || !reSaidYear.MatchString(words[n]) {
			return 0
		}
		y, _ := strconv.Atoi(words[n])
		return y
	}
	var years, others []int // others are of an edition, or the ends of a range
	span := false
	for n := range words {
		y := year(n)
		from, to := n > 0 && year(n-1) > 0 && year(n-1) < y, y > 0 && year(n+1) > y
		switch {
		case y == 0:
		case from || to || slices.ContainsFunc(words[max(n-1, 0):min(n+2, len(words))], reSaidEdition.MatchString):
			others, span = append(others, y), span || from || to
		default:
			years = append(years, y)
		}
	}
	if len(years) == 0 && len(others) > 1 && !span {
		years = others[:1] // 1999.Remastered.2019
	}
	fits := func(of []int) bool {
		return t.Year <= 0 || len(of) == 0 || t.Year >= slices.Min(of)-1 && t.Year <= slices.Max(of)+1
	}
	switch {
	case !fits(years):
		return SaysOther
	case len(years) == 0 && !fits(others):
		return SaysUnknown // or another film of the name
	case titled(said, titles):
		return SaysThis
	case own == 0 && saysNoTitle(said, len(years)+len(others) > 0):
		return SaysNothing
	}
	return SaysUnknown
}

func showSays(name string, rel core.Release, t *core.Title) NameSays {
	show := KeepFileShow(name + ".mkv")
	_, titles := showNames(rel, t)
	words, n := nameWords(name), len(nameWords(show))
	switch {
	case show == "" || releaseparse.IsObfuscated(show):
		return SaysNothing
	case t.ShowYear > 0 && len(words) > n && reSaidYear.MatchString(words[n]) && words[n] < strconv.Itoa(t.ShowYear-1):
		return SaysOther
	case titled(show, titles):
		return SaysThis
	}
	return SaysUnknown
}

// nameWords are the words of a name, without the group before it.
func nameWords(name string) []string {
	return strings.FieldsFunc(name[len(reGroupName.FindString(name)):], func(r rune) bool { return strings.ContainsRune(" ._-()[]", r) })
}

// saysNoTitle reports that a title read from a name is hidden, or not more than one word beside
// numbers and what has some in it (grp-af1080): groups give their files such names. With a year one
// word is a title.
func saysNoTitle(said string, year bool) bool {
	words := slices.DeleteFunc(nameWords(said), func(word string) bool {
		return strings.IndexFunc(word, unicode.IsLetter) < 0 || strings.IndexFunc(word, unicode.IsDigit) >= 0
	})
	return len(words) == 0 || len(words) == 1 && !year || releaseparse.IsObfuscated(said)
}

// ofAnotherTitle reports whether file, which was chosen for t of the release rel, is another
// title's: plainly by its own name, or by one that nobody knows beside a video that has t's; and
// where its name says nothing, by the folder that it is alone in.
func ofAnotherTitle(file string, files []File, rel core.Release, t *core.Title) bool {
	folder := func(p string) string { return path.Dir(strings.ReplaceAll(p, "\\", "/")) }
	switch says := KeepNameSays(file, rel, t); says {
	case SaysOther:
		return true
	case SaysUnknown:
		return slices.ContainsFunc(files, func(f File) bool { return isVideo(f.Path) && KeepNameSays(f.Path, rel, t) == SaysThis })
	case SaysNothing:
		in := folder(file)
		return t.Type != core.TypeEpisode && in != "." && in != "/" && KeepFolderSays(path.Base(in), rel, t) == SaysOther &&
			!slices.ContainsFunc(files, func(f File) bool { return f.Path != file && isVideo(f.Path) && folder(f.Path) == in })
	}
	return false
}

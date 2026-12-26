package debrid

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// errKeepOtherShow: the file Keep's chooser took is named as another title's, or lies in another
// show's folder.
var errKeepOtherShow = fmt.Errorf("debrid: the file is that of another title: %w", errKeepNotChosen)

// KeepOtherShow reports that KeepChoose refused the one file there is for the title,
// because it is another title's. No other account has it otherwise.
func KeepOtherShow(err error) bool { return errors.Is(err, errKeepOtherShow) }

var (
	reGroupName = regexp.MustCompile(`^(?:\s*[\[(][^\])]*[\])])+`)
	reShowYear  = regexp.MustCompile(`^(?:19|20)\d{2}$`)
	// The first word of a season or an episode, or a number after a dash.
	// "Part 4" is one only if nothing else is.
	rePartName   = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:Part|Pt)[ ._-]*\d`)
	reNumberName = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:S\d+[ ._-]*E\d|\d{1,2}x\d{1,3}(?:$|[^\pL\pN])|(?:S|E|EP|Seasons?|Episodes?)[ ._-]*\d)|\s-\s*\d{1,4}(?:v\d)?(?:$|[^\pL\pN])`)
)

// KeepFileShow is the show a file's own name says before its number, "" when it
// says none: what stands there must be a name (releaseparse.ShowIn), and not only a word of
// quality or a disc.
func KeepFileShow(file string) string {
	name := path.Base(strings.ReplaceAll(file, "\\", "/"))
	name = name[len(reGroupName.FindString(name)):]
	at := reNumberName.FindStringIndex(name)
	if at == nil && strings.IndexFunc(name, unicode.IsNumber) != 0 {
		at = rePartName.FindStringIndex(name)
	}
	if at == nil {
		return ""
	}
	said := name[:at[0]]
	if !strings.HasPrefix(strings.TrimSpace(name[at[0]:at[1]]), "-") {
		// With the number: before a season's a number is a name too.
		rest := name[at[1]:]
		said = name[:at[1]] + rest[:len(rest)-len(strings.TrimLeft(rest, "0123456789"))]
	}
	if releaseparse.ShowIn(said) == "" {
		return ""
	}
	words := strings.FieldsFunc(name[:at[0]], func(r rune) bool { return strings.ContainsRune(" ._-()[]", r) })
	if last := len(words) - 1; last > 0 && reShowYear.MatchString(words[last]) {
		words = words[:last]
	}
	return strings.Join(words, " ")
}

// ofAnotherShow reports whether file, which was chosen for the episode t of the release
// rel, lies in another show's folder. A file whose own name says a show goes by that.
func ofAnotherShow(file string, files []File, rel core.Release, t *core.Title) bool {
	if KeepFileShow(file) != "" {
		return false
	}
	catalogue, known := showNames(rel, t)
	return inAnotherFolder(file, files, catalogue, known)
}

// showNames are the names of the show of t in the catalogue, and all by which it is known
// with what the release rel calls it. The show's own titles are its names whatever they say
// ("1883", "24"). Any other is one only if it says a show (releaseparse.ShowIn), wherever it
// comes from: a season, a release and what a search calls the show from that can be
// "Season 1" or "Disc 1", which is every show's.
func showNames(rel core.Release, t *core.Title) (catalogue, known []string) {
	saying := func(names ...string) []string {
		return slices.DeleteFunc(names, func(name string) bool { return releaseparse.ShowIn(name) == "" })
	}
	catalogue = append([]string{t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle}, t.ShowAlternativeTitles...)
	catalogue = append(catalogue, saying(t.SeasonTitle)...)
	known = append(slices.Clone(catalogue), saying(releaseparse.Parse(rel.Name).Title)...)
	if rel.Target != nil {
		known = append(known, saying(slices.Clone(rel.Target.ShowTitles)...)...)
	}
	return catalogue, append(known, KeepFileShow(rel.Name)) // which asks ShowIn with the number behind it
}

// inAnotherFolder reports whether file, whose name says no show, lies in another show's
// folder: where its path and that of another video part, that one goes on with a folder of
// the wanted show and file with one that says a show (releaseparse.ShowIn) and not this one.
// No less is a proof, for the folders of one show have all kinds of names. What lies
// anywhere below the show's own folder is the show's.
func inAnotherFolder(file string, files []File, listed, known []string) bool {
	asked := map[string]bool{} // a pack has many files in few folders
	wanted := func(folder string) bool {
		is, ok := asked[folder]
		if !ok {
			is = beginsWithTitle(folder, known)
			asked[folder] = is
		}
		return is
	}
	own := foldersOf(file)
	return slices.ContainsFunc(files, func(f File) bool {
		other, n := foldersOf(f.Path), 0
		for n < min(len(own), len(other)) && own[n] == other[n] {
			n++
		}
		if n == len(own) || n == len(other) || !isVideo(f.Path) {
			return false
		}
		// A folder over both is often called as the release, which can name both shows: it is
		// the show's only if it says that and no more.
		return wanted(other[n]) && releaseparse.ShowIn(own[n]) != "" && !slices.ContainsFunc(own[n:], wanted) &&
			!slices.ContainsFunc(own[:n], func(folder string) bool { return saysOnly(folder, listed) })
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

// saysOnly reports whether the show that a folder's name says is one of the titles, and
// there is no more in it.
func saysOnly(folder string, titles []string) bool {
	show := releaseparse.ShowIn(folder)
	return show != "" && slices.ContainsFunc(titles, func(title string) bool {
		// The same words are taken away from both. A title that is only a number stays.
		return title != "" && releaseparse.TitlesMatch(show, cmp.Or(releaseparse.ShowIn(title), title))
	})
}

// beginsWithTitle reports whether a folder's name is one of the titles, or begins with one
// at the end of a word, as it is written or without what is no name.
func beginsWithTitle(folder string, titles []string) bool {
	for _, name := range []string{folder[len(reGroupName.FindString(folder)):], releaseparse.ShowIn(folder)} {
		words := strings.FieldsFunc(name, func(r rune) bool { return strings.ContainsRune(" ._-()[]", r) })
		for n := range words {
			if titled(strings.Join(words[:n+1], " "), titles) {
				return true
			}
		}
	}
	return false
}

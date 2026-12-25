package debrid

import (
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

// errKeepOtherShow: the file Keep's chooser took lies in another show's folder.
var errKeepOtherShow = fmt.Errorf("debrid: the file is in the folder of another show: %w", errKeepNotChosen)

// KeepOtherShow reports that KeepChoose refused the one file there is for the title,
// because it lies in another show's folder. No other account has it otherwise.
func KeepOtherShow(err error) bool { return errors.Is(err, errKeepOtherShow) }

var (
	reGroupName = regexp.MustCompile(`^(?:\s*[\[(][^\])]*[\])])+`)
	reShowYear  = regexp.MustCompile(`^(?:19|20)\d{2}$`)
	// The first word of a season or an episode, or a number after a dash.
	// "Part 4" is one only if nothing else is.
	rePartName   = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:Part|Pt)[ ._-]*\d`)
	reNumberName = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:S\d+[ ._-]*E\d|\d{1,2}x\d{1,3}(?:$|[^\pL\pN])|(?:S|E|EP|Seasons?|Episodes?)[ ._-]*\d)|\s-\s*\d{1,4}(?:v\d)?(?:$|[^\pL\pN])`)
	// One word at most, and a number.
	reNumberFolder = regexp.MustCompile(`^(\pL*)[ ._-]*\d+$`)
	// The whole name of a folder beside the seasons, like "Season 0".
	reExtraFolder = regexp.MustCompile(`(?i)^(?:Specials?|Extras?|OVAs?)$`)
)

// KeepFileShow is the show a file's own name says before its number, "" when it
// says none.
func KeepFileShow(file string) string {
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
	known := append([]string{t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle, t.SeasonTitle}, t.ShowAlternativeTitles...)
	if rel.Target != nil {
		known = append(known, rel.Target.ShowTitles...)
	}
	listed := len(known)
	known = append(known, releaseparse.Parse(rel.Name).Title, KeepFileShow(rel.Name))
	return inAnotherFolder(file, files, known[:listed], known)
}

// inAnotherFolder reports whether file, whose name says no show, lies in another show's
// folder: where its path and that of another video part, that one goes on with a folder of
// the wanted show and file with one of something else. No less is a proof, for the folders
// of one show have all kinds of names. What lies anywhere below the show's own folder is
// the show's.
func inAnotherFolder(file string, files []File, listed, known []string) bool {
	wanted := func(folder string) bool { return beginsWithTitle(folder, known) }
	own := foldersOf(file)
	return slices.ContainsFunc(files, func(f File) bool {
		other, n := foldersOf(f.Path), 0
		for n < min(len(own), len(other)) && own[n] == other[n] {
			n++
		}
		if n == len(own) || n == len(other) || !isVideo(f.Path) {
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
// "Season 1", "S01", "Disc 2" and "01" have not; any other word before a number is a name
// ("Station 19"). "Specials" alone is a season.
func saysMore(folder string) bool {
	if m := reNumberFolder.FindStringSubmatch(folder); m != nil {
		return m[1] != "" && !releaseparse.CountsParts(m[1])
	}
	if reExtraFolder.MatchString(folder) {
		return false
	}
	p := releaseparse.Parse(folder)
	return len(p.Seasons) == 0 || len(releaseparse.Parse(p.Title).Seasons) == 0 && strings.IndexFunc(p.Title, unicode.IsNumber) != 0
}

package keep

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Story is which episode a kept row is about: its id at the provider that
// numbered the show then. A key or a number can come to mean another episode;
// that id does not. The ids of other providers can: the catalogue can have an
// episode's new id of one beside the former episode's of another.
//
// Beside it is a number: the one the row's file was chosen by, once a copy is
// bound, or the one the catalogue has the episode under now.
type Story struct {
	By              core.MetadataSourceID
	ID              int64 // 0: not known
	Season, Episode int
	Absolute        int // counted from the start of the show; 0 unknown
}

// StoryOf is the story of a catalogued episode; zero for anything else. A
// film's key is its id, so it needs none.
func StoryOf(t *core.Title) Story {
	if t == nil || t.Type != core.TypeEpisode {
		return Story{}
	}
	by := t.EpisodeOrder.Normalized().Source
	if t.Beside {
		by = core.MetadataTMDB // whatever numbers the rest of the show
	}
	s := Story{By: by, Season: t.Season, Episode: t.Episode, Absolute: max(t.AbsoluteEpisode, 0)}
	switch s.By {
	case core.MetadataTMDB:
		s.ID = max(t.IDs.TMDB, 0)
	case core.MetadataTVDB:
		s.ID = max(t.IDs.TVDB, 0)
	}
	return s
}

// Known reports whether the story says which episode it is.
func (s Story) Known() bool { return s.ID != 0 }

// id is the stored form of the episode, "tvdb:22"; empty if it is not known.
func (s Story) id() string {
	if !s.Known() {
		return ""
	}
	return fmt.Sprintf("%s:%d", s.By, s.ID)
}

// number is the stored form of the number, "s2e5" or "s2e5 abs:14".
func (s Story) number() string {
	switch {
	case s.Season == 0 && s.Episode == 0:
		return ""
	case s.Absolute > 0:
		return fmt.Sprintf("s%de%d abs:%d", s.Season, s.Episode, s.Absolute)
	}
	return fmt.Sprintf("s%de%d", s.Season, s.Episode)
}

// parseStory reads the stored forms. What it cannot read is not known.
func parseStory(id, number string) Story {
	var s Story
	by, text, _ := strings.Cut(id, ":")
	if n, err := strconv.ParseInt(text, 10, 64); err == nil && n > 0 && by != "" {
		s.By, s.ID = core.MetadataSourceID(by), n
	}
	number, absolute, _ := strings.Cut(number, " abs:")
	var season, episode int
	if n, err := fmt.Sscanf(number, "s%de%d", &season, &episode); err == nil && n == 2 {
		s.Season, s.Episode = season, episode
		s.Absolute, _ = strconv.Atoi(absolute)
	}
	return s
}

// EpisodeOf is the episode a stored pick names.
func EpisodeOf(id string) Story { return parseStory(id, "") }

// Same reports whether both are one episode, and whether that can be told:
// only when one provider numbered both.
func (s Story) Same(other Story) (same, told bool) {
	told = s.Known() && other.Known() && s.By == other.By
	return told && s.ID == other.ID, told
}

// is reports whether s, which is where a proof has the episode, is that one still.
func (s Story) is(e core.SameEpisode) bool { return s.Known() && s.ID == e.Is && s.By != e.By }

// Other is the one question about a kept row, asked before anything is done
// for it: whether the episode at its key now counts as another than the one it was
// kept for. An episode that another provider numbers does, until the row has that
// provider's id: its key can be there by its number alone, and who proves that it
// is the same gives the row the id (Follower). What nobody has an id of
// goes by the key.
func (s Story) Other(at Story) bool {
	same, told := s.Same(at)
	return told && !same || s.Known() && at.By != "" && at.By != s.By
}

// SameNumber reports whether both have one number.
func (s Story) SameNumber(other Story) bool {
	return s.Season == other.Season && s.Episode == other.Episode &&
		(s.Absolute == other.Absolute || s.Absolute == 0 || other.Absolute == 0)
}

// Marked is what a title was marked with: a file of another episode, and the
// torrent or NZB it is in. Zero for a title that is not marked.
type Marked struct {
	Content, File string
	elsewhere     bool // the file is the one of an episode that is at another key
}

// Allows is the one rule for the content of a marked title: whether its file
// may be taken for the title. Not the file it was marked with, which goes by
// its name alone: accounts name the folders of one torrent differently. (Of
// two files with one name in two folders, neither is taken then.) And nothing
// of it while its files are not known, file is empty then: it is not added and
// not waited for.
func (m Marked) Allows(content, file string) bool {
	if m.Content == "" || content != m.Content {
		return true
	}
	return file != "" && m.File != "" && !strings.EqualFold(fileName(file), fileName(m.File))
}

func fileName(file string) string { return file[strings.LastIndexAny(file, `/\`)+1:] }

// Confirms reports whether a person may take the very file that a title for the episode
// was is marked with, for the one at its key now: another provider numbers that, and
// nobody could prove who it is. That the file is another episode's is not known then,
// and who picks it says that it is right.
func (m Marked) Confirms(was, at Story) bool {
	return !m.elsewhere && was.Known() && at.By != "" && at.By != was.By
}

// told is the story of row s once its title is said to be for of. A row without a copy says
// what its title is, and has no number. What a copy is of it says itself; only where that
// is not known it is taken for the title's, unless the file was chosen by another number.
// was is known for a title that is given up to another episode: a copy that is there is
// from before that, whatever its number.
func (s Story) told(held bool, of, was Story) Story {
	switch {
	case !of.Known(), held && s.Known():
		return s
	case !held:
		return Story{By: of.By, ID: of.ID}
	case was.Known():
		s.By, s.ID = was.By, was.ID
		return s
	case s.Episode != 0 && !s.SameNumber(of):
		return s
	}
	return of
}

// loses reports whether the copy that row s had, and remembers since its version was
// switched off, is not known to be of what its title is said to be for: by the rule for a
// row that has it.
func (s Story) loses(of, was Story) bool {
	same, _ := s.told(true, of, was).Same(of)
	return of.Known() && !same
}

// bound is the story of row s once a file chosen for the episode at is bound
// to it, and whether it may be. anew says that the row is given up to what
// its key is now.
func (s Story) bound(at Story, anew bool) (Story, bool) {
	if !anew && s.Other(at) {
		return s, false
	}
	if !anew && !at.Known() && s.By == at.By {
		at.ID = s.ID // the provider's id is missing for now
	}
	return at, true
}

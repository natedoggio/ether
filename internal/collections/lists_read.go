package collections

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// lists_read is what the stored build says of its lists beside their titles
	// (listsRead), empty for a build of an older version. rebuild_pressed says of a row
	// with rebuild_queued that a person asked for the build, and not an edit.
	store.Register("collections", 39, `
		ALTER TABLE collections_specs ADD COLUMN lists_read TEXT NOT NULL DEFAULT '';
		ALTER TABLE collections_specs ADD COLUMN rebuild_pressed INTEGER NOT NULL DEFAULT 0;`)
}

// listsRead is what a build read of the lists a collection is made from.
type listsRead struct {
	// GoesOn: one of them goes on after what Ether reads of a list.
	GoesOn bool `json:"goesOn,omitempty"`
	// Gaps: not all of one of them came, wherever on it.
	Gaps bool `json:"gaps,omitempty"`
	// Had are the lists that had titles (listID).
	Had []string `json:"had,omitempty"`
	// At is when TMDB had said a franchise that the collection is made of, in seconds, and 0
	// if it never had. Later are the films of it that the collection does not show yet.
	At    int64            `json:"at,omitempty"`
	Later []core.RatingKey `json:"later,omitempty"`
	// Out is when its films come out, in seconds, of those for which that is known.
	Out map[core.RatingKey]int64 `json:"out,omitempty"`
}

// storedListsRead reads the column. known is false for a build that does not say it.
func storedListsRead(raw string) (l listsRead, known bool) {
	return l, json.Unmarshal([]byte(raw), &l) == nil
}

func (l listsRead) String() string {
	b, _ := json.Marshal(l)
	return string(b)
}

// silentList is a list that answered with nothing that can be used, though its service does not say that
// it is empty.
type silentList struct {
	id      string // listID
	name    string // for the owner
	warning int    // its place among the build's warnings
}

// keptElsewhere reports whether a source is a list that is kept elsewhere.
func keptElsewhere(src core.CollectionSource) bool {
	return src.Kind != "titles" && listKinds[src.Kind]
}

func fromLists(sp core.CollectionSpec) bool { return slices.ContainsFunc(sp.Sources, keptElsewhere) }

// noteList adds what one source of a collection was read as.
func (res *buildResult) noteList(sources []core.CollectionSource, at int, r sourceResult) {
	src := sources[at]
	if !keptElsewhere(src) {
		return
	}
	res.lists.GoesOn = res.lists.GoesOn || r.longer
	res.lists.Gaps = res.lists.Gaps || r.gaps
	if !r.silent && len(r.keys)+len(r.titles)+r.matched > 0 {
		res.lists.Had = append(res.lists.Had, listID(src))
	}
	if r.silent {
		name := sourceName(src)
		if len(sources) > 1 {
			name += fmt.Sprintf(" (list %d of this collection)", at+1)
		}
		res.silent = append(res.silent, silentList{id: listID(src), name: name, warning: len(res.warnings) - 1})
	}
}

// emptied is why a build does not replace the stored one because a list answered with
// nothing: its service did not say that it is empty, and it had titles at the stored
// build. A list that is new to the collection has none to lose, and a build that a person
// asked for is believed. The warnings of res say then what was kept.
func emptied(ctx context.Context, row *specRow, res *buildResult) (why string) {
	if Pressed(ctx) || row.lastBuilt.IsZero() || row.itemCount == 0 {
		return ""
	}
	before, known := storedListsRead(row.listsRead)
	for _, l := range res.silent {
		if known && !slices.Contains(before.Had, l.id) || !known && slices.Contains(row.warnings, res.warnings[l.warning]) {
			continue
		}
		says := l.name + " answered with nothing that can be used, but its service does not say that it is empty; rebuild the collection if it is"
		res.warnings[l.warning] = "The titles of the last build are kept: " + says
		if why == "" {
			why = says
		}
	}
	return why
}

// listID names a list by its address, wherever it stands in the collection.
func listID(src core.CollectionSource) string { return digest([]byte(listAddress(src))) }

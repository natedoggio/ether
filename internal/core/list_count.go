package core

import (
	"fmt"
	"strings"
)

// ListEnd is what is known of a list from outside once Ether stops reading it.
type ListEnd uint8

const (
	ListWhole  ListEnd = iota // it was read to its end
	ListSilent                // nothing came, and its service does not say that it is empty
	ListGaps                  // it came to its end, but something on it did not come
	ListUnsure                // it was cut off, or nothing on it can be used
)

// ListCount is how much of a list from outside was read and what its service says of its
// length. It is the one rule for whether what is not there is not on the list. A list
// that goes on after what Ether reads of one is none of these: its reader stops by itself,
// and only asks whether it is Broken.
type ListCount struct {
	Total *int // how many entries the service counts, nil if it does not say
	Pages int  // how many pages it announces, 0 if it does not say
	Other int  // how many entries are said to be neither a film nor a show (ListedKind)

	page    int
	entries int // that came, whatever they are
	blank   int // of these, the ones with neither a title nor an id
	hollow  int // the page that had nothing although the list goes on after it, 0 for none
	last    int // the last page, if it was announced and had nothing, else 0
	more    bool
}

// Page counts one page that was read, with what of it has neither a title nor an id. more
// is whether the service says that another page follows.
func (c *ListCount) Page(entries, blank int, more bool) {
	c.page++
	switch {
	case entries > 0:
	case c.hollow == 0 && (more || c.page < c.Pages):
		c.hollow = c.page
	case c.more || c.page > 1 && c.page == c.Pages:
		c.last = c.page
	}
	c.entries, c.blank, c.more = c.entries+entries, c.blank+blank, more
}

// End is what is known of the list after the last page that was read, and why if that is
// not all of it. A list that does not say how long it is ends where nothing says that it
// goes on, and with a gap if its last page was announced and had nothing.
func (c *ListCount) End() (end ListEnd, why string) {
	switch {
	case c.Total != nil && *c.Total == 0 && c.entries == 0:
		return ListWhole, ""
	case c.Broken() != "":
		return ListUnsure, c.Broken()
	case c.more || c.page < c.Pages:
		return ListUnsure, fmt.Sprintf("it goes on after page %d", c.page)
	case c.entries == 0 && c.Total == nil:
		return ListSilent, ""
	case c.entries == 0:
		return ListUnsure, fmt.Sprintf("it has %d entries, but none came", *c.Total)
	case c.Total != nil && c.entries < *c.Total:
		return ListGaps, fmt.Sprintf("it has %d entries, but only %d came", *c.Total, c.entries)
	case c.Total == nil && c.last > 0:
		return ListGaps, fmt.Sprintf("its last page, %d, is empty", c.last)
	case c.blank > 0:
		return ListGaps, fmt.Sprintf("%d of its %d entries have neither a title nor an id", c.blank, c.entries)
	}
	return ListWhole, ""
}

// NothingUsable reports whether a list that has entries tells no more than one that
// answers with nothing: no title came of any. It is asked once they were looked up. left is
// how many of them gave none, without those that are something else (ListedKind).
func NothingUsable(titles, left int) bool { return titles == 0 && left > 0 }

// ListedKind is what a service calls an entry of a list: a film, a show, or something else
// (other), which was never one of the list's titles. Neither is an entry that is not said to
// be anything. Services do not agree on the word, nor on how it is written.
func ListedKind(word string) (kind MediaType, other bool) {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "movie", "movies", "film", "films":
		return TypeMovie, false
	case "show", "shows", "tv", "series":
		return TypeShow, false
	case "":
		return "", false
	}
	return "", true
}

// Broken is why what came cannot be relied on, wherever the reading stopped, or empty.
func (c *ListCount) Broken() string {
	switch {
	case c.hollow > 0:
		return fmt.Sprintf("page %d is empty, but the list goes on after it", c.hollow)
	case c.blank > 0 && c.blank == c.entries:
		return "none of its entries has a title or an id"
	}
	return ""
}

// Entries is how many entries came.
func (c *ListCount) Entries() int { return c.entries }

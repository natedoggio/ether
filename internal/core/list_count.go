package core

import "fmt"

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

	page    int
	entries int // that came, whatever they are
	blank   int // of these, the ones with neither a title nor an id
	hollow  int // the page that had nothing although it was announced, 0 for none
	more    bool
}

// Page counts one page that was read, with what of it has neither a title nor an id. more
// is whether the service says that another page follows.
func (c *ListCount) Page(entries, blank int, more bool) {
	announced := c.more || more
	c.page++
	if entries == 0 && c.hollow == 0 && (announced || c.Pages > 1 && c.page <= c.Pages) {
		c.hollow = c.page
	}
	c.entries, c.blank, c.more = c.entries+entries, c.blank+blank, more
}

// End is what is known of the list after the last page that was read, and why if that is
// not all of it. A list that does not say how long it is ends where nothing says that it
// goes on.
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
	case c.blank > 0:
		return ListGaps, fmt.Sprintf("%d of its %d entries have neither a title nor an id", c.blank, c.entries)
	}
	return ListWhole, ""
}

// Broken is why what came cannot be relied on, wherever the reading stopped, or empty.
func (c *ListCount) Broken() string {
	switch {
	case c.hollow > 0:
		return fmt.Sprintf("page %d is empty, but the list goes on there", c.hollow)
	case c.blank > 0 && c.blank == c.entries:
		return "none of its entries has a title or an id"
	}
	return ""
}

// Entries is how many entries came.
func (c *ListCount) Entries() int { return c.entries }

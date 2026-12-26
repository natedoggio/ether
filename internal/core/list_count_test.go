package core

import (
	"strings"
	"testing"
)

// What is known of a list once Ether stops reading it.
func TestListCount(t *testing.T) {
	type page struct {
		entries, blank int
		more           bool
	}
	total := func(n int) *int { return &n }
	for _, c := range []struct {
		name  string
		total *int
		of    int // pages it announces
		read  []page
		end   ListEnd
		why   string
	}{
		{"a short list", nil, 0, []page{{3, 0, false}}, ListWhole, ""},
		{"all it counts", total(5), 2, []page{{3, 0, false}, {2, 0, false}}, ListWhole, ""},
		{"more than it counts", total(2), 0, []page{{3, 0, false}}, ListWhole, ""},
		{"it counts none", total(0), 1, []page{{0, 0, false}}, ListWhole, ""},
		{"nothing", nil, 0, []page{{0, 0, false}}, ListSilent, ""},
		{"nothing on its one page", nil, 1, []page{{0, 0, false}}, ListSilent, ""},
		{"a page that nobody announced", nil, 0, []page{{3, 0, false}, {0, 0, false}}, ListWhole, ""},
		{"fewer than it counts", total(4), 0, []page{{3, 0, false}}, ListGaps, "it has 4 entries, but only 3 came"},
		{"none of those it counts", total(4), 0, []page{{0, 0, false}}, ListUnsure, "none came"},
		{"fewer pages than it announces", nil, 3, []page{{3, 0, false}, {3, 0, false}}, ListUnsure, "after page 2"},
		{"it says that there is more", nil, 0, []page{{3, 0, true}}, ListUnsure, "after page 1"},
		{"nothing where there was to be more, and no more after it", nil, 0, []page{{3, 0, true}, {0, 0, false}}, ListGaps, "last page, 2, is empty"},
		{"nothing on the last page it announces", nil, 2, []page{{3, 0, false}, {0, 0, false}}, ListGaps, "last page, 2, is empty"},
		{"the same, but all it counts came", total(3), 2, []page{{3, 0, false}, {0, 0, false}}, ListWhole, ""},
		{"the same, and it counts more", total(4), 2, []page{{3, 0, false}, {0, 0, false}}, ListGaps, "only 3 came"},
		{"nothing on the first page of two", nil, 2, []page{{0, 0, false}}, ListUnsure, "page 1 is empty"},
		{"nothing, and more after it", nil, 0, []page{{0, 0, true}, {3, 0, false}}, ListUnsure, "page 1 is empty"},
		{"nothing on a page it announces", nil, 5, []page{{3, 0, false}, {0, 0, false}}, ListUnsure, "page 2 is empty"},
		{"entries of nothing", total(1), 0, []page{{1, 1, false}}, ListUnsure, "none of its entries"},
		{"one of nothing among others", nil, 0, []page{{3, 0, true}, {3, 1, false}}, ListGaps, "1 of its 6 entries"},
		{"one of nothing, and a page that did not come", nil, 3, []page{{3, 1, false}}, ListUnsure, "after page 1"},
		{"fewer than it counts, and a page of nothing", total(9), 3, []page{{3, 0, false}, {0, 0, false}}, ListUnsure, "page 2 is empty"},
	} {
		count := ListCount{Total: c.total, Pages: c.of}
		for _, p := range c.read {
			count.Page(p.entries, p.blank, p.more)
		}
		if end, why := count.End(); end != c.end || (why == "") != (c.why == "") || !strings.Contains(why, c.why) {
			t.Errorf("%s: %d, %q", c.name, end, why)
		}
	}
	// What came of the entries counts where all of them did.
	for _, c := range []struct {
		name                          string
		entries, blank, titles, other int
		complete, unsaid, fails       bool
	}{
		{"titles of all", 2, 0, 2, 0, true, false, false},
		{"a title of one", 2, 0, 1, 0, true, false, false},
		{"of none", 2, 0, 0, 0, true, true, false},
		{"of none, and something else", 2, 0, 0, 1, true, true, false},
		{"nothing that is a title", 2, 0, 0, 2, true, false, false},
		{"of none, and one says nothing", 2, 1, 0, 0, false, false, false},
		{"none says anything", 2, 2, 0, 0, false, false, true},
	} {
		count, snapshot := ListCount{Other: c.other, Total: &c.entries}, WatchlistSnapshot{Titles: make([]Title, c.titles)}
		count.Page(c.entries, c.blank, false)
		if err := snapshot.Finish("a list", &count); (err != nil) != c.fails || snapshot.Complete != c.complete || snapshot.Unsaid != c.unsaid {
			t.Errorf("%s: %+v, %v", c.name, snapshot, err)
		}
	}
}

func TestListedKind(t *testing.T) {
	for word, want := range map[string]MediaType{"movie": TypeMovie, "MOVIE": TypeMovie, " Movies ": TypeMovie, "film": TypeMovie, "show": TypeShow, "Tv": TypeShow, "series\n": TypeShow,
		"": "", "  ": "", "person": "other", "Season": "other", "episode": "other"} {
		if kind, other := ListedKind(word); other != (want == "other") || !other && kind != want {
			t.Errorf("%q: %q, other %t", word, kind, other)
		}
	}
}

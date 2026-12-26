package keep

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// askedReading is a reading of an account without items after the ordinary time: of each of its
// torrents in turn whether it said yes (+), no (-) or nothing (?), as in "3+ 1-". With a yes to
// somebody else an hour before, a no is x and nothing is s.
func (w *readyWorld) askedReading(do string, hashes []string) {
	w.t.Helper()
	l := whole(nil)
	clear(l.Items)
	l.Asked, l.Uncertain, l.SaidYes = true, map[string]bool{}, map[string]time.Time{}
	i, silent := 0, 0
	for _, word := range strings.Fields(do) {
		var n int
		var said rune
		if word == "later" {
			w.clock.db = w.clock.db.Add(24 * time.Hour)
			continue
		} else if _, err := fmt.Sscanf(word, "%d%c", &n, &said); err != nil {
			w.t.Fatal(do, err)
		}
		for range n {
			switch said {
			case 'x', 's':
				l.SaidYes[hashes[i]] = w.clock.db.Add(5 * time.Hour) // next is six hours on
			}
			switch said {
			case '+':
				l.Items[fmt.Sprint("item", i+1)] = ListedCopy{Hash: hashes[i], Status: RoutePresent}
			case '?', 's':
				l.Uncertain[hashes[i]] = true
				silent++
			}
			i++
		}
	}
	if i != len(hashes) {
		w.t.Fatalf("%s says something of %d of %d copies", do, i, len(hashes))
	}
	if 4*silent > i { // it is not whole (debrid.Service.AskKeepAccount)
		l.CanMiss, l.Answered, l.Whole = false, false, false
		for n, hash := range hashes {
			_, yes := l.Items[fmt.Sprint("item", n+1)]
			l.Uncertain[hash] = !yes
		}
	}
	w.next(l)
}

// A no loses a copy when it is said twice, six hours apart, while the service still says yes of
// others: the reading is a list, and its rules are those of any list. A no of all that got an
// answer freezes the account until a yes comes or a person believes it. A single copy has no
// others: it takes a third no, a day after the second. What got no answer is no evidence at all,
// and if more than a quarter got none, neither is a no, and nothing freezes or thaws.
func TestReadingsOfAnAccountWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name   string
		copies int
		steps  []outageStep
	}{
		{"one of several", 5, []outageStep{{"5+", "5p"}, {"1- 4+", "5p"}, {"1- 4+", "1g 4p"}, {"5+", "5p"}}},
		{"one of two", 2, []outageStep{{"1- 1+", "2p"}, {"1- 1+", "1g 1p"}}},
		{"a yes in between", 5, []outageStep{{"1- 4+", "5p"}, {"5+", "5p"}, {"1- 4+", "5p"}, {"1- 4+", "1g 4p"}}},
		{"a yes to somebody else in between", 5, []outageStep{{"1- 4+", "5p"}, {"1x 4+", "5p"}, {"1- 4+", "1g 4p"}}},
		{"that, and then silence", 5, []outageStep{{"1- 4+", "5p"}, {"1s 4+", "5p"}, {"1- 4+", "5p"}, {"1- 4+", "1g 4p"}}},
		{"that, for a single one", 1, []outageStep{{"1-", "1p"}, {"1-", "1p"}, {"later 1x", "1p"}, {"later 1-", "1p"}, {"later 1-", "1g"}}},
		{"both of two", 2, []outageStep{{"2-", "frozen 2p"}, {"2-", "frozen 2p"}, {"later 2-", "frozen 2p"}, {"2+", "2p"}, {"1- 1+", "2p"}}},
		{"both of two, and a person believes it", 2, []outageStep{{"2-", "frozen 2p"}, {"2-", "frozen 2p"}, {"confirm", "2g"}, {"2-", "2g"}, {"2+", "2p"}}},
		{"all of a thousand", 1000, []outageStep{{"1000-", "frozen 1000p"}, {"1000-", "frozen 1000p"}, {"later 1000-", "frozen 1000p"}, {"1000+", "1000p"}}},
		{"half of many", 40, []outageStep{{"20- 20+", "frozen 40p"}, {"20- 20+", "frozen 40p"}, {"40+", "40p"}}},
		{"nobody answers", 40, []outageStep{{"40?", "40p"}, {"40?", "40p"}, {"later 40?", "40p"}}},
		{"most got no answer", 40, []outageStep{{"3- 37?", "40p"}, {"3- 37?", "40p"}, {"11? 29-", "40p"}, {"3- 37+", "40p"}, {"3- 37+", "3g 37p"}}},
		{"a quarter got no answer", 40, []outageStep{{"3- 10? 27+", "40p"}, {"3- 27+ 10?", "3g 37p"}}},
		{"a quarter got no answer, and the others a no", 40, []outageStep{{"10? 30-", "frozen 40p"}, {"30- 10?", "frozen 40p"}, {"40+", "40p"}}},
		{"no evidence of a reading that is not whole", 40, []outageStep{{"3- 37+", "40p"}, {"3- 11? 26+", "40p"}, {"3- 37+", "3g 37p"}}},
		{"a yes of one that is not whole", 40, []outageStep{{"3- 37+", "40p"}, {"3+ 37?", "40p"}, {"3- 37+", "40p"}, {"3- 37+", "3g 37p"}}},
		{"frozen, and hardly an answer", 40, []outageStep{{"40-", "frozen 40p"}, {"later 1+ 39?", "frozen 40p"}, {"40?", "frozen 40p"}, {"30+ 10?", "frozen 40p"}, {"31+ 9?", "40p"}}},
		{"a single one", 1, []outageStep{{"1-", "1p"}, {"1-", "1p"}, {"1-", "1p"}, {"1-", "1p"}, {"1-", "1p"}, {"1-", "1g"}, {"1+", "1p"}}},
		{"a single one, and a yes in between", 1, []outageStep{{"1-", "1p"}, {"1-", "1p"}, {"1+", "1p"}, {"later 1-", "1p"}, {"later 1-", "1p"}, {"later 1-", "1g"}}},
		{"a single one, and silence", 1, []outageStep{{"1-", "1p"}, {"1-", "1p"}, {"later 1?", "1p"}, {"later 1?", "1p"}, {"1-", "1g"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := newListWorld(t)
			w.account("p", "cred", "a")
			var hashes []string
			for i := 1; i <= tc.copies; i++ {
				_, h := w.readyFilm(i, "p", "a")
				hashes = append(hashes, h.ContentKey)
			}
			for n, step := range tc.steps {
				if step.do == "confirm" {
					check(t, (Service{Store: w.s}).ConfirmAccountLoss(t.Context(), Principal{ID: 1, Owner: true}, "a", setOf(t, w.s, "a")))
				} else {
					w.askedReading(step.do, hashes)
				}
				if got := w.copies(); got != step.want {
					t.Fatalf("step %d, %s: %s, want %s", n+1, step.do, got, step.want)
				}
			}
		})
	}
}

// An account without items is asked for the copies that it has and for the lost ones.
func TestTrackedTorrents(t *testing.T) {
	w, _ := newListWorld(t)
	w.account("p", "cred", "a")
	w.account("q", "other", "b")
	var hashes []string
	for i := 1; i <= 4; i++ {
		_, h := w.readyFilm(i, "p", "a")
		hashes = append(hashes, h.ContentKey)
	}
	w.askedReading("1- 3+", hashes)
	w.askedReading("1- 3+", hashes)
	if got := w.copies(); got != "1g 3p" {
		t.Fatal(got)
	}
	slices.Sort(hashes)
	if got, err := w.s.TrackedTorrents(t.Context(), "a"); err != nil || !slices.Equal(got, hashes) {
		t.Errorf("asked for %v, want %v: %v", got, hashes, err)
	}
	if got, err := w.s.TrackedTorrents(t.Context(), "b"); err != nil || len(got) != 0 {
		t.Errorf("another account: %v, %v", got, err)
	}
}

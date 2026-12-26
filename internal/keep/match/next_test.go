package match

import (
	"slices"
	"testing"
	"time"
)

// Every list of up to four candidates in every state and in every mix of two
// qualities, against the rule said the long way, for a title without a copy.
func TestNext(t *testing.T) {
	at := func(i int) time.Time { return executionTime.Add(time.Duration(9-i) * time.Hour) }
	states := []state{canGo, there, busy, waits, unproven, notNow, spent}
	var walk func(all []choice, left int)
	walk = func(all []choice, left int) {
		take, again, _ := next(all, misses)
		wantTake, wantAgain := -1, time.Time{}
		for _, c := range all {
			if c.state == busy || c.state == waits || c.state == notNow {
				wantAgain = sooner(wantAgain, c.until)
			}
		}
		// The candidate that is taken: nothing of a better quality is there, can go or is
		// waited for, and nothing of its own quality is preferred to it. For one that is
		// there nothing counts from the quality on that is waited for, unless that waits
		// as every NZB does. One without proof is taken if there is nothing else of any
		// quality, taken or waited for.
		first := map[int]int{}
		for i, c := range all {
			if _, ok := first[c.quality]; !ok {
				first[c.quality] = i
			}
		}
		waited := len(all) // the first that is waited for, and not passed by for one of its quality that can go or is busy
		for _, c := range all {
			if c.state == waits && !slices.ContainsFunc(all, func(o choice) bool {
				return o.quality == c.quality && (o.state == canGo || o.state == there || o.state == busy)
			}) {
				waited = min(waited, first[c.quality])
			}
		}
		for i, c := range all {
			ok := c.state == canGo || c.state == there || c.state == unproven
			for k, o := range all {
				better, same := first[o.quality] < first[c.quality], o.quality == c.quality
				switch {
				case c.state == unproven:
					if o.state != notNow && o.state != spent && (o.state != unproven || better || same && k < i) {
						ok = false
					}
				case c.state == there && o.state != there && first[o.quality] >= waited:
				case better && (o.state == there || o.state == canGo || o.state == busy || o.state == waits),
					same && k < i && o.state == c.state,
					same && c.state != there && o.state == there:
					ok = false
				}
			}
			if ok {
				if wantTake >= 0 {
					t.Fatalf("the rule names two of %v", all)
				}
				wantTake = i
			}
		}
		if take != wantTake || !again.Equal(wantAgain) {
			t.Fatalf("%v: took %d, again %v; want %d, %v", all, take, again, wantTake, wantAgain)
		}
		if left == 0 {
			return
		}
		for _, s := range states {
			for q := range 3 {
				c := choice{state: s, quality: q}
				if s == busy || s == waits || s == notNow {
					c.until = at(len(all))
				}
				walk(append(all[:len(all):len(all)], c), left-1)
			}
		}
	}
	walk(nil, 4)
	// What another version has is taken while a better one of its own is held, but not
	// because somebody plays.
	for s, want := range map[state]int{waits: 1, busy: -1} {
		if take, again, _ := next([]choice{{state: s, quality: 0, until: at(0)}, {state: there, quality: 1}}, misses); take != want || !again.Equal(at(0)) {
			t.Errorf("state %d: %d, %v", s, take, again)
		}
	}
	// Not all that is not taken now has a time.
	if take, again, _ := next([]choice{{state: notNow}, {state: notNow, until: at(1)}}, misses); take != -1 || !again.Equal(at(1)) {
		t.Fatal(take, again)
	}
}

// An upgrade holds out for the best: whatever keeps a release of a better quality from the title
// now, nothing lesser is taken, unless that one is spent. After most of its day it takes the
// best that can go. Every list of up to four candidates in three qualities, mixed as they like.
// What another version has is a choice like the others, but nothing lesser is taken at any time
// while it cannot be read.
func TestNextOfAnUpgrade(t *testing.T) {
	order := []state{there, canGo} // of one quality
	stays := []state{busy, waits, notNow, theirs}
	var walk func(all []choice, left int)
	walk = func(all []choice, left int) {
		var qualities []int // the best first
		for _, c := range all {
			if !slices.Contains(qualities, c.quality) {
				qualities = append(qualities, c.quality)
			}
		}
		has := func(quality int, s state) int {
			return slices.IndexFunc(all, func(c choice) bool { return c.quality == quality && c.state == s })
		}
		for _, h := range []hunt{holdsOut, takesAny} {
			want, holds := -1, false
			for _, quality := range qualities {
				for _, s := range order {
					if want = has(quality, s); want >= 0 {
						break
					}
				}
				if want < 0 && h == holdsOut {
					holds = slices.ContainsFunc(stays, func(s state) bool { return has(quality, s) >= 0 })
				} else if want < 0 {
					holds = has(quality, theirs) >= 0 // also then
				}
				if want >= 0 || holds {
					break
				}
			}
			for _, quality := range qualities { // one without a proof goes after all of them
				if want < 0 && !holds {
					want = has(quality, unproven)
				}
			}
			if take, _, holding := next(all, h); take != want || holding != holds {
				t.Fatalf("%d, %v: took %d, holds out %t; want %d, %t", h, all, take, holding, want, holds)
			}
		}
		if left == 0 {
			return
		}
		for _, s := range []state{canGo, there, busy, waits, unproven, notNow, theirs, spent} {
			for q := range 3 {
				walk(append(all[:len(all):len(all)], choice{state: s, quality: q}), left-1)
			}
		}
	}
	walk(nil, 4)
}

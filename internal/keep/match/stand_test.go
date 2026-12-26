package match

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// The rule for every set of three ways to stand, for a search, a pick and a season:
// whoever may take the release later keeps it from being spent or left, and each wait has
// an end or an account that is read again. So also for what TestOrderOfTheAccounts does
// not have: an add that is stopped for another title, an unfinished item, and an account
// that has the torrent and says so before a send.
func TestDecide(t *testing.T) {
	now := executionTime
	ends := map[stand]time.Duration{saidNoToIt: keep.ExcludedFor, hasIt: 5 * time.Hour, keptOut: 50 * time.Hour, unfinished: keep.HeldFor, stoppedIt: keep.HeldFor,
		isFull: 2 * time.Hour, roomSoon: 10 * time.Minute, isPaused: 30 * time.Hour, holdsIt: 4 * time.Hour}
	// Waited for, and without a known end: for six hours after a no.
	cannot := []stand{isUnread, stoppedIt, unfinished, isPaused, holdsIt}
	for n := range stands * stands * stands {
		of := []accountStand{{is: n % stands}, {is: n / stands % stands}, {is: n / stands / stands}}
		if slices.ContainsFunc(of, func(s accountStand) bool { return s.is == isFree }) {
			continue // it is asked before this is a question
		}
		has := func(any ...stand) bool {
			return slices.ContainsFunc(of, func(s accountStand) bool { return slices.Contains(any, s.is) })
		}
		q := asker{now: now}
		for i := range of {
			if d := ends[of[i].is]; d != 0 {
				of[i].until = now.Add(d)
			}
			if (of[i].is == isFull || of[i].is == roomSoon) && (q.room.IsZero() || of[i].until.Before(q.room)) {
				q.room = of[i].until
			}
		}
		answered, full := has(saidNoToIt, hasIt, noAddLeft), has(isFull, roomSoon)
		for _, others := range []time.Duration{0, 3 * time.Hour, -time.Hour} { // no answer that counts, one not long ago, and one long ago
			if q.others = now.Add(others); others == 0 {
				q.others = time.Time{}
			}
			over := others < 0
			for kind := range 3 {
				q.picked, q.season = kind == 1, kind == 2
				if q.picked && has(keptOut, unfinished) {
					continue // it passes what other jobs met, or does not ask there again
				}
				v := decide(tallied(of), q)
				name := fmt.Sprint(of[0].is, of[1].is, of[2].is, " others ", others, " kind ", kind, " fate ", v.fate, " after ", v.until.Sub(now))
				timed := !v.until.IsZero()
				if timed && !v.until.After(now) {
					t.Errorf("%s: a time that is over", name)
				}
				switch v.fate {
				case goesOn:
					if !timed && !v.unread || q.picked && v.by != stoppedIt {
						t.Errorf("%s: goes on, and nothing ends that", name)
					}
				case rests, passedOver, waitsPause:
					if !timed || v.fate == rests && !q.season {
						t.Errorf("%s: no time", name)
					}
				case nothing, isSpent, pickFails:
					if full || has(keptOut) || has(hasIt) || has(cannot...) && !(over && answered && !q.picked && !q.season) {
						t.Errorf("%s: an account may take it later", name)
					}
				}
				if answered && !q.picked && !q.season && (v.fate == waitsRead || v.fate == waitsPause || v.fate == passedOver) {
					t.Errorf("%s: the job waits, and not the release", name)
				}
				if q.season && answered && !full && v.fate != rests {
					t.Errorf("%s: the season holds its place", name)
				}
			}
		}
	}

	// Whose turn it is, by the order: a free one first, and before any answer the first
	// that is paused for a moment or has room soon.
	// What a service without items does not have cached now stays open: the next search asks
	// again. Only a pick that nobody else can take ends with it, and says so.
	for _, tc := range []struct {
		beside         []stand
		search, picked fate
	}{
		{nil, nothing, pickFails},
		{[]stand{neverTakes}, nothing, pickFails},
		{[]stand{refusesIt}, nothing, isSpent},
		{[]stand{takesNone}, nothing, addsOff},
		{[]stand{trialStays}, nothing, waitsTrial},
		{[]stand{isUnread}, goesOn, waitsRead},
	} {
		of := []accountStand{{is: notCached}}
		for _, is := range tc.beside {
			of = append(of, accountStand{is: is})
		}
		if got := decide(tallied(of), asker{now: now}).fate; got != tc.search {
			t.Errorf("not cached beside %v: %v for a search, want %v", tc.beside, got, tc.search)
		}
		if got := decide(tallied(of), asker{now: now, picked: true}).fate; got != tc.picked {
			t.Errorf("not cached beside %v: %v for a pick, want %v", tc.beside, got, tc.picked)
		}
		if got := decide(tallied(of), asker{now: now, season: true}).fate; got != tc.search {
			t.Errorf("not cached beside %v: %v for a season, want %v", tc.beside, got, tc.search)
		}
		// If it said nothing the search goes on too, and the title comes back for this one.
		of[0].until = now.Add(silentAgain)
		if got := decide(tallied(of), asker{now: now}); got.fate != goesOn || got.until != of[0].until {
			t.Errorf("nothing said beside %v: %+v", tc.beside, got)
		}
	}

	const moment, hour = 10 * time.Minute, time.Hour
	at := func(is stand, in time.Duration) accountStand { return accountStand{is: is, until: now.Add(in)} }
	free, no := accountStand{is: isFree}, accountStand{is: saidNoToIt}
	for _, tc := range []struct {
		of       []accountStand
		answered bool // another release of the job
		want     int
	}{
		{[]accountStand{at(isPaused, moment), free, free}, false, 0},
		{[]accountStand{at(isPaused, waitedFor), free}, false, 0},
		{[]accountStand{at(isPaused, waitedFor+time.Second), free}, false, 1},
		{[]accountStand{at(isPaused, hour), free, free}, false, 1},
		{[]accountStand{at(isPaused, hour), at(isPaused, moment), free}, false, 1},
		{[]accountStand{at(isPaused, hour), at(roomSoon, moment), free}, false, 1},
		{[]accountStand{at(isPaused, hour)}, false, 0},
		{[]accountStand{at(isFull, hour), at(isPaused, 2*hour), at(isPaused, hour)}, false, 0},
		{[]accountStand{at(isFull, 2*hour), at(isPaused, 2*hour), at(isPaused, hour)}, false, 2},
		{[]accountStand{at(isPaused, moment), free, free}, true, 1},
		{[]accountStand{{is: refusesIt}, at(roomSoon, moment), free}, false, 1},
		{[]accountStand{free, at(isPaused, moment), free}, false, 0},
		{[]accountStand{at(isPaused, moment), no, free}, false, 2},
		{[]accountStand{at(roomSoon, moment), {is: hasIt}, free}, false, 2},
		{[]accountStand{at(isPaused, moment), at(isFull, hour), at(isFull, hour)}, true, -1},
		{[]accountStand{at(isFull, hour), {is: isUnread}, {is: keptOut}}, false, -1},
	} {
		if got := whoseTurn(tc.of, tc.answered, now); got != tc.want {
			t.Errorf("%v, answered %t: %d, want %d", tc.of, tc.answered, got, tc.want)
		}
	}
}

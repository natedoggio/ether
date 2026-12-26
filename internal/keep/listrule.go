package keep

import (
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ListState is what became of a title of a list.
type ListState string

const (
	ListBeyond  ListState = "beyond"  // not among those that count, or missing just now: nothing is begun
	ListWaiting ListState = "waiting" // for its turn to be kept
	ListAsking  ListState = "asking"  // for a yes: the list grew suddenly
	ListKept    ListState = "kept"    // the only state in which the list wants it
	ListLeaving ListState = "leaving" // the list wants it no more, and its keep is still to be told (listLeaves)
	ListLeft    ListState = "left"    // it stays with what is held of it, wanting nothing
	ListStopped ListState = "stopped" // by a person: the list does not bring it back
	ListBefore  ListState = "before"  // on it before what is kept from now on (List.Now)
)

const (
	// A list grew suddenly when more titles than listGrowth are new, and more than
	// one for every listGrowthPart it had at its last new reading.
	listGrowth     = 20
	listGrowthPart = 4
	// A title is gone from its list after so many new readings without it in a row,
	// the last of them so long after the first. No source can prove that a reading
	// has all there is; and any reading that has the title brings it back. It is another
	// thing with a list that is only here (ListReading.Exact).
	listGoneReadings = 3
	listWasGone      = listGoneReadings + 1 // instead of a count: it was gone
	listGoneAfter    = 72 * time.Hour
)

// ListStamp says how new a reading is: for each source it was made from, by a name
// that is another one for another account, a mark that moves whenever that source was
// read anew. The mark is empty while a source was never read, and that is no news.
type ListStamp map[string]string

// listNews is what a stamp says beside that of the last reading that was new.
type listNews uint8

const (
	listSame   listNews = iota // some source was not read anew
	listAnew                   // every source was
	listOthers                 // there are other sources, or there was no reading: a beginning
)

func (s ListStamp) beside(last ListStamp) listNews {
	news := listAnew
	for source, mark := range s {
		was, there := last[source]
		if !there {
			return listOthers
		}
		if mark == was || mark == "" {
			news = listSame
		}
	}
	if len(s) == 0 || len(s) != len(last) {
		return listOthers
	}
	return news
}

// unread reports whether a source was never read.
func (s ListStamp) unread() bool {
	return slices.Contains(slices.Collect(maps.Values(s)), "")
}

// absent is what a reading with news says of a title that is not among those that count:
// it is not in the reading, or in it (on) and behind the first ones. While the reading has
// a gap that is no news of any title, for nobody knows what is missing where. In one that
// is longer a title is not missing, unless only the first ones count and all of them were
// read: in the list's own order, for by another one the rest can have some of them. One
// that is in it behind the first ones is behind them also with the rest.
func (in ListReading) absent(news listNews, first int, on bool) listNews {
	if in.Gaps || !on && in.Longer && (!in.InOrder || first == 0 || first > len(in.Titles)) {
		return listSame
	}
	return news
}

// counted tells which titles of a reading count: all of them, or the first ones. places
// are where they are on it, kept is how many the list keeps, and state what became of one.
//
// While the reading has a gap nothing is let go, so that what was among the first ones is
// kept beside those that came before it. Then only so many new ones count that no more than
// the first ones are kept, from the top; else each reading would add some for good.
func (l List) counted(in ListReading, places map[core.RatingKey]int, kept int, state func(core.RatingKey) ListState) func(core.RatingKey) bool {
	first := func(key core.RatingKey) bool {
		place, on := places[key]
		return on && (l.First == 0 || place < l.First)
	}
	if !in.Gaps || l.First == 0 {
		return first
	}
	room, count := l.First-kept, map[core.RatingKey]bool{}
	for _, key := range slices.SortedFunc(maps.Keys(places), func(a, b core.RatingKey) int { return places[a] - places[b] }) {
		switch {
		case !first(key) || state(key) == ListStopped:
		case state(key) == ListKept:
			count[key] = true
		case room > 0:
			count[key] = true
			room--
		}
	}
	return func(key core.RatingKey) bool { return count[key] }
}

// begins reports whether a reading belongs to the beginning of the list, and since
// when that is over once it is counted. It ends with the first reading after every
// source was read anew, for what was matched late is there by then. Where nothing is
// gathered (ListReading.Settled) that is the reading a person confirms, or the first
// one at all. Whoever wants only what is added from now on has it begin again with
// other sources, for what those have was not added; their first reading can still have
// the titles of the old ones.
func (l List) begins(in ListReading, confirmed bool, at time.Time) (beginning bool, settledAt time.Time) {
	since, news := l.SettledAt, in.Stamp.beside(l.stamp)
	settled := in.Settled && (confirmed || len(l.stamp) == 0)
	if l.Now && news == listOthers {
		since = time.Time{}
	}
	if beginning = since.IsZero(); beginning && (news == listAnew || settled) {
		since = at
	}
	return beginning, since
}

// missing is since when a title was missed, and by how many new readings in a row,
// listGoneReadings at most, or listWasGone. The zero value is for one that is there.
type missing struct {
	since int64
	times int
}

// after is m once a reading at now has missed the title too. Readings of other
// sources than before begin a count of their own.
func (m missing) after(news listNews, now time.Time) missing {
	switch {
	case news == listSame || m.times == listWasGone:
		return m
	case news == listOthers, m.times == 0:
		return missing{ms(now), 1}
	}
	m.times = min(m.times+1, listGoneReadings)
	return m
}

// long reports whether the title is gone, at a new reading: time alone lets nothing go.
func (m missing) long(now time.Time) bool {
	return m.times >= listGoneReadings && now.Sub(fromMS(m.since)) >= listGoneAfter
}

// gone reports whether a title that the reading does not have is believed to be gone from
// the list, at a new reading alone. was is what was known of it before, and is what is now.
// Of an exact list one reading says so, if the last one of the same sources still had it:
// what went with a source, as an account that was disconnected, can be back with it.
func (in ListReading) gone(key core.RatingKey, was, is missing, news listNews, at time.Time) bool {
	return news == listAnew && (is.long(at) || in.Exact && was.times == 0 && !slices.Contains(in.Titles, key) && !slices.Contains(in.Hidden, key))
}

// grewSuddenly reports whether so many new titles wait for a yes, on a list that
// had so many before.
func grewSuddenly(had, anew int) bool {
	return anew > listGrowth && anew*listGrowthPart > had
}

// listFacts is what decides what becomes of a title of a list.
type listFacts struct {
	state ListState // "" for one the list did not have
	// on: the reading has it. counts: among the titles that count, which is all of
	// them, or the first ones if a person chose that.
	on, counts bool
	gone       bool // it is missing, and that is believed (missing.long), or was a person's doing
	// imports: the list is at its beginning still (List.SettledAt). Whoever switched
	// it on said yes to all that is on it.
	imports bool
	asks    bool // the list grew suddenly
	now     bool // the list keeps only what is added from now on (List.Now)
	// releases: of a list that keeps only what comes out after a day (List.Releases). old: the
	// film came out by then.
	releases, old bool
	back          bool // it was gone, for good as far as anybody knew
	left          bool // the list keeps what is held of it, and wants it no more (ReasonLeft)
	// Of one that is leaving, asked with its title locked.
	locked bool
	others bool // somebody or something else wants it
	stays  bool // something of it is held, or a person switched an episode of it off
}

// listMove is what is done with the keep of a title that is leaving.
type listMove uint8

const (
	listNothing listMove = iota
	listRest             // the list's reason is one that wants nothing (leave)
	listRelease          // the list's reason goes, and the keep with the last one
)

// byRelease has a film of a list with List.Releases judged by the day it comes out, whenever
// it was read first: one that is out by the day of since was there before, one that comes out
// later is new, and one without a date waits for one. That is said once: what waits or is kept
// stays so if its date moves, and so does what was there before.
func (f *listFacts) byRelease(since, out time.Time) {
	day := func(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }
	f.releases, f.asks = true, false
	if f.state == "" || f.state == ListBeyond {
		f.old = !out.IsZero() && !day(out).After(day(since))
		f.counts = f.counts && !out.IsZero()
	}
}

// before reports whether a title is one that such a list had at its beginning, or that
// has left it, and that was not gone since. What waits was added.
func (f listFacts) before() bool {
	switch {
	case !f.now:
		return false
	case f.state == ListBefore:
		return true
	case f.releases && f.state != ListLeft && f.state != ListLeaving:
		return f.on && f.old
	case f.state == ListLeft || f.state == ListLeaving:
		return f.on && (f.imports || !f.back)
	}
	return f.on && f.imports && f.state == ""
}

// nextListed is the one rule for a title of a list: its next state, "" for no row
// at all, and what is done with its keep. That a waiting title gets its keep is
// the feeder's (Lists).
//
// A title of which nothing was begun is not begun while the list does not have it
// among those that count, and goes on when it does again. What is kept already goes
// only once it is gone, and what is held never does. What a person stopped stays
// stopped, on the list or not. Of a list that grew suddenly all new titles wait for a
// yes, also those that are not among the first ones: whoever says no says it for all
// of them. A list of which only what is added counts leaves what it had at its
// beginning alone, until that was gone and is added again.
func nextListed(f listFacts) (ListState, listMove) {
	switch {
	case f.state == ListStopped:
		return ListStopped, listNothing
	case f.locked:
		if !f.others && f.stays {
			return ListLeft, listRest
		}
		switch {
		case f.now && !f.back: // it only left because the list was switched off
			return ListBefore, listRelease
		case f.on:
			return ListBeyond, listRelease
		}
		return "", listRelease
	case f.before() && (f.state == ListLeft || f.state == ListLeaving):
		return f.state, listNothing
	case f.before() && f.left:
		return ListLeft, listNothing
	case f.before() && (f.on || !f.gone):
		return ListBefore, listNothing
	case f.before():
		return "", listNothing
	case f.on && (!f.imports || f.now) && (f.state == ListAsking || f.asks && f.state == ""):
		return ListAsking, listNothing
	case f.on && f.counts && (f.state == ListKept || f.state == ListLeaving):
		return ListKept, listNothing
	case f.on && f.counts:
		return ListWaiting, listNothing
	case f.state == ListKept && f.gone:
		return ListLeaving, listNothing
	case f.state == ListKept, f.state == ListLeaving, f.state == ListLeft, f.state == ListAsking && !f.on && !f.gone:
		return f.state, listNothing
	case f.left:
		return ListLeft, listNothing
	case f.on || !f.gone:
		return ListBeyond, listNothing
	}
	return "", listNothing
}

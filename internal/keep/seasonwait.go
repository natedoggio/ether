package keep

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// When a season in line for a search has its turn: not before a source can be asked for it.
// Else each season in line would begin a search only to learn that its sources are held back,
// and one that goes to those that can be asked would miss the others each time.

// seasonNear is how near the turn of a source is that a search waits for instead of going
// without it. Sources asked together are paced seconds apart, so that is most of the time.
const seasonNear = time.Minute

// seasonAsk is what a season in line is to be searched for, as the last look at it found.
type seasonAsk struct {
	keeps    []int64
	versions []core.KeepAsker // theirs
	// without are the sources that its last search went without because they were held back.
	// It found nothing at the others for these keeps, so only those have anything to say.
	// That holds only while the sources to be asked are those that it was made with, of.
	without, of []string
}

// nearWait is since when no search began because a source that is near was waited for, though
// another could be asked, and when that was seen last.
type nearWait struct{ since, seen time.Time }

// sourceTurns is Seasons.Turns for one version.
type sourceTurns struct {
	turns []core.SourceTurn
	known bool
}

// asksFor notes what season is to be searched for. With an episode or a version that was not
// in its last search all sources have something to say again.
func (t *Seasons) asksFor(season seasonKey, f seasonFacts, keeps []int64) seasonAsk {
	a := t.asks[season]
	var versions []core.KeepAsker
	for _, e := range f.missing {
		if slices.Contains(keeps, e.KeepID) && !slices.Contains(versions, e.KeepAsker) {
			versions = append(versions, e.KeepAsker)
		}
	}
	if slices.ContainsFunc(keeps, func(id int64) bool { return !slices.Contains(a.keeps, id) }) ||
		slices.ContainsFunc(versions, func(as core.KeepAsker) bool { return !slices.Contains(a.versions, as) }) {
		a.without = nil
	}
	a.keeps, a.versions = keeps, versions
	if t.asks == nil {
		t.asks = map[seasonKey]seasonAsk{}
	}
	t.asks[season] = a
	return a
}

// searched notes the sources that the season's search went without, of those that it was
// made with.
func (t *Seasons) searched(season seasonKey, without, of []string) {
	t.near.since = time.Time{}
	if len(without) == 0 {
		delete(t.asks, season)
		return
	}
	a := t.asks[season]
	a.without, a.of = without, of
	t.asks[season] = a
}

// sourcesFor are the sources that serve one of the versions, and when each can be asked, as
// this turn of the loop found them; known is false if that cannot be told.
func (t *Seasons) sourcesFor(ctx context.Context, versions []core.KeepAsker) (all []core.SourceTurn, known bool) {
	if t.Turns == nil {
		return nil, false
	}
	for _, as := range versions {
		of, read := t.sources[as]
		if !read {
			if of.turns, of.known = t.Turns(ctx, as, t.adds, t.nzbs); t.sources == nil {
				t.sources = map[core.KeepAsker]sourceTurns{}
			}
			t.sources[as] = of
		}
		if !of.known {
			return nil, false
		}
		for _, s := range of.turns {
			if !slices.ContainsFunc(all, func(o core.SourceTurn) bool { return o.ID == s.ID }) {
				all = append(all, s)
			}
		}
	}
	return all, true
}

// sourceIDs are the names of the sources, sorted.
func sourceIDs(of []core.SourceTurn) (ids []string) {
	for _, s := range of {
		ids = append(ids, s.ID)
	}
	slices.Sort(ids)
	return ids
}

// canAsk reports whether a search for a can begin now, else when to ask again. It can once a
// source can be asked, of those that the last one went without if there are any, and none
// other has its turn within seasonNear. For that the seasons wait seasonNear in all, and then
// one begins with those that can be asked: a turn can stay near for hours, when others take
// it each time. One that is paused because it failed is not waited
// for while another can be asked. Without a source there is nothing to wait for: the search
// says why.
func (t *Seasons) canAsk(ctx context.Context, a seasonAsk, now time.Time) (open bool, at time.Time) {
	all, known := t.sourcesFor(ctx, a.versions)
	if !known {
		return true, at
	}
	var missed []core.SourceTurn
	if !slices.Equal(a.of, sourceIDs(all)) {
		a.without = nil
	}
	for _, s := range all {
		if !s.Broken && slices.Contains(a.without, s.ID) {
			missed = append(missed, s)
		}
	}
	if len(missed) == 0 {
		missed = all
	}
	if len(missed) == 0 {
		return true, at
	}
	sooner := func(a, b core.SourceTurn) int { return cmp.Compare(a.After, b.After) }
	first := slices.MinFunc(missed, sooner).After
	// Whom the season waits for: the first of them, and one that failed is none to wait for.
	waits := func(s core.SourceTurn) bool {
		return !s.Broken && !slices.ContainsFunc(missed, func(o core.SourceTurn) bool { return !o.Broken && o.After < s.After })
	}
	if first <= 0 {
		first = 0
		waits = func(s core.SourceTurn) bool { return !s.Broken && s.After > 0 && s.After <= seasonNear }
		for _, s := range all {
			if waits(s) {
				first = max(first, s.After)
			}
		}
		if first > 0 {
			if t.near.since.IsZero() || now.After(t.near.seen.Add(2*seasonNear)) {
				t.near.since = now
			}
			t.near.seen = now
			first = min(first, t.near.since.Add(seasonNear).Sub(now))
		}
		missed = all
	}
	if first > 0 {
		for _, s := range missed {
			if waits(s) && s.Keep != nil {
				s.Keep() // else others can take it each time
			}
		}
	}
	return first <= 0, now.Add(first)
}

package match

import (
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A source that is missing holds up nothing: a search ends with what the others have, as
// a whole one does, and says when that source can be asked (runner.Result.Source). A
// title with nothing to go on with is then looked at once more (runner.lookAgain). After
// that the source is lost for this round, and is asked again when the title is searched
// for next.

// missed reports that a search only went without a source.
func missed(err error) bool {
	return errors.Is(err, core.ErrSourceUnavailable) && !errors.Is(err, core.ErrKeepUnranked) && !runner.IsPermanent(err)
}

// gapOf is what the search of err says of the sources that it went without, empty if it
// says nothing or failed itself.
func gapOf(err error) (gap core.KeepGapError) {
	var e *core.KeepGapError
	if missed(err) && errors.As(err, &e) {
		gap = *e
	}
	return gap
}

// holdsOff reports whether j does nothing yet with what a search found that went
// without a source. Ether has only not asked one yet, to keep its pace, and that may
// have something better: it is worth the one look more, in a moment.
func holdsOff(j keep.Job, err error, now time.Time) bool {
	return gapOf(err).Near && looksMore(j, err, now)
}

// gapFor is what a step for a title of a list (keep.Job.OfList) makes of the gap of its
// search. Such a title waits only for a source whose turn is near, as Ether keeps its pace:
// any other is lost for this search. If no source answered nothing is lost: the title waits
// in its list until one can be asked (Walks), or, after its turn there, by itself.
func gapFor(list bool, gap core.KeepGapError) core.KeepGapError {
	if list && !gap.Near && !gap.Nobody {
		gap.Until = time.Time{}
	}
	return gap
}

// looksMore reports whether j is looked at once more for the source that the search of err
// went without, if that came to nothing. Whether only lists want its title is not known
// here: then its next search would be later still.
func looksMore(j keep.Job, err error, now time.Time) bool {
	gap := gapOf(err)
	_, next := j.NextSearch(false, gap.Nobody, now)
	return j.MayLook(gap.Until, next, now)
}

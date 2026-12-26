package runner

import (
	"context"
	"maps"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// vainFor is for how long a title is left alone that is searched for in vain: at once if its
// row says too little (Result.StepsOut), else after the second time (Vain).
const vainFor = time.Hour

// Vain bounds the searches in vain of each title. A Round is in vain if a version waits for an
// account after it (one that cannot be read has its own rhythm) and nothing came of it. That
// happens two times in an hour at most, in however many versions the title is kept, whichever
// begins the round and whatever keeps the accounts from taking it. For the rest of that hour no
// version is searched for, and each keeps its place. As all have their turn in every round, none
// is worse off for not beginning it.
//
// Only what was searched for counts: a turn that goes by an answer which is there already costs
// nobody anything. An add that is sent makes its own search none in vain, and takes nothing
// back of those before. A person's press or pick begins the hour anew (keep.Job.PressedAt), as does
// an edit of the accounts or the searches; the turn of a list does not. The leader keeps this, and a
// new one begins without.
//
// Nobody is asked here which jobs search: each step is told until when its title rests, and is
// held back where it would ask (Searcher.Rest). One that asks nobody goes on as ever.
type Vain struct {
	last  map[core.RatingKey]vainRounds
	swept time.Time
}

// vainRounds are when the last two of a title were, and the press that its hour began with.
type vainRounds struct {
	at    [2]time.Time
	press time.Time
}

// Run is the step of j, claimed at that time, and begins its round if it makes one. pressed is when
// a person pressed for it, zero if none did. Whoever calls it has the others of that round take
// their turns, and says that it is Over.
func (v *Vain) Run(ctx context.Context, s Step, j keep.Job, pressed, at time.Time) (r Result) {
	until, rests := v.rests(j, pressed, at)
	of, knows := s.(Searcher)
	switch {
	case !rests:
		r = s.Run(ctx, j)
	case knows:
		r = of.Rest(ctx, j, until)
	default:
		r = LooksAt(j, until)
	}
	if r.Round != nil {
		r.Round.title, r.Round.at = j.TitleKey, at
		r.Round.heard(r)
	}
	return r
}

// Over counts the round if it was in vain. All its versions had their turns.
func (v *Vain) Over(of *Round) {
	if v == nil || of == nil || of.came || !of.waits {
		return
	}
	was := v.last[of.title]
	v.note(of.title, vainRounds{[2]time.Time{was.at[1], of.at}, was.press})
}

func (v *Vain) note(title core.RatingKey, of vainRounds) {
	if v.last == nil {
		v.last = map[core.RatingKey]vainRounds{}
	}
	v.last[title] = of
}

// rests reports that the title of j is not searched for now, and until when.
func (v *Vain) rests(j keep.Job, pressed, at time.Time) (until time.Time, rests bool) {
	if v == nil {
		return until, false
	}
	v.forget(at)
	if was := v.last[j.TitleKey]; pressed.After(was.press) && !pressed.Before(was.at[1]) {
		v.note(j.TitleKey, vainRounds{press: pressed})
	}
	until = v.last[j.TitleKey].at[0].Add(vainFor)
	return until, until.After(at)
}

// Clear begins anew for all titles.
func (v *Vain) Clear() { clear(v.last) }

// forget drops what is of no use any more, once a minute.
func (v *Vain) forget(now time.Time) {
	if now.Before(v.swept.Add(time.Minute)) {
		return
	}
	v.swept = now
	maps.DeleteFunc(v.last, func(_ core.RatingKey, last vainRounds) bool { return !last.at[1].Add(vainFor).After(now) })
}

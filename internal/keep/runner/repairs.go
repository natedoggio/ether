package runner

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// Repairs is what the leader needs to put lost copies back.
type Repairs struct {
	// Known reports whether every live server knows losses (keep.RepairStep). While
	// one does not, nothing is begun: it would run the job as a search, and could
	// bind another release where a person had picked one.
	Known func(context.Context) (bool, error)
	// RefusedKnown is that for the copies that a person refuses (keep.RefusedStep). While
	// one does not know them the blocks are not compared: it would end the losses.
	RefusedKnown func(context.Context) (bool, error)

	blocks atomic.Bool // BlocksChanged, not yet seen to
}

// BlocksChanged wakes the leader after what persons block changed, here or on another
// server, once this one answers by it.
func (r Runner) BlocksChanged(ctx context.Context) {
	r.Repairs.compareAgain(ctx, r.Store)
}

// compareAgain has the next turn, which follows at once, compare all that is kept with the
// blocks (compareTurn).
func (r *Repairs) compareAgain(ctx context.Context, s *keep.Store) {
	if r != nil && s != nil {
		r.blocks.Store(true)
		s.Changed(ctx)
	}
}

const (
	// repairLooks and lossPages bound what a turn does for losses.
	repairLooks = 20
	lossPages   = 10
	// repairsBlockedCheck is how soon the leader asks again whether the older
	// server is gone.
	repairsBlockedCheck = 5 * time.Minute
)

// repairState is what a term knows of the losses from turn to turn.
type repairState struct {
	ground string    // what they rest on (keep.Store.RepairGround), of the last turn
	known  bool      // a turn has read it
	again  time.Time // while an older server is there, when to ask again
	after  int64     // how far the walk for losses without a row has come
	found  bool      // it has ended
	// The pass that compares what is kept with the blocks (keep.Store.CompareRefused):
	// how far it has come, whether it has ended, and while an older server is there when
	// to ask again.
	refused      int64
	compared     bool
	compareAgain time.Time
}

// compareTurn goes on with that pass, which begins with the term and after each change of
// the blocks.
func (w worker) compareTurn(ctx context.Context, now time.Time, woken <-chan struct{}) (progress int, err error) {
	if w.repairs == nil {
		return 0, nil
	}
	st := w.repairState
	if w.repairs.blocks.Swap(false) {
		st.refused, st.compared = 0, false
	}
	if st.compared || now.Before(st.compareAgain) {
		return 0, nil
	}
	if w.repairs.RefusedKnown != nil {
		if known, err := w.repairs.RefusedKnown(ctx); err != nil || !known {
			st.compareAgain = now.Add(repairsBlockedCheck)
			return 0, err
		}
	}
	st.compareAgain = time.Time{}
	for page := 0; !st.compared && page < lossPages; page++ {
		if page > 0 {
			select {
			case <-woken:
				return progress, nil
			default:
			}
		}
		w.seams.note("compare-refused")
		next, more, err := w.store.CompareRefused(ctx, st.refused)
		if err != nil {
			return progress, err
		}
		progress++
		st.refused, st.compared = next, !more
	}
	return progress, nil
}

// repairTurn looks at the losses that are due, a torrent at a time, until it has
// begun one repair: its job runs in the next turn, together with what people
// pressed for meanwhile. Only with nothing due it goes on with the walk for
// losses without a row, once a term and again when an account is there, takes
// adds or is believed that was not before. It returns how much it did.
func (w worker) repairTurn(ctx context.Context, now time.Time, woken <-chan struct{}) (progress int, err error) {
	if w.repairs == nil {
		return 0, nil
	}
	st := w.repairState
	w.seams.note("repair-ground")
	ground, err := w.store.RepairGround(ctx)
	if err != nil {
		return 0, err
	}
	if !st.known || st.ground != ground {
		if err := w.store.RepairGroundChanged(ctx); err != nil {
			return 0, err
		}
		st.known, st.ground, st.after, st.found = true, ground, 0, false
	}
	if now.Before(st.again) {
		return progress, nil
	}
	w.seams.note("losses")
	due, err := w.store.DueLosses(ctx, repairLooks)
	if err != nil || len(due) == 0 && st.found && st.again.IsZero() {
		return progress, err
	}
	if w.repairs.Known != nil {
		if known, err := w.repairs.Known(ctx); err != nil || !known {
			report(ctx, err)
			if st.again.IsZero() && err == nil {
				slog.Info("keep: lost copies wait until every server is up to date")
			}
			st.again = now.Add(repairsBlockedCheck)
			return progress, w.store.HoldLosses(ctx)
		}
	}
	if !st.again.IsZero() {
		if err := w.store.RepairGroundChanged(ctx); err != nil {
			return progress, err
		}
		st.again = time.Time{}
		if due, err = w.store.DueLosses(ctx, repairLooks); err != nil {
			return progress, err
		}
	}
	interrupted := func() bool {
		select {
		case <-woken:
			return true
		default:
			return false
		}
	}
	var errs error
	for _, lost := range due {
		if interrupted() {
			return progress, errs
		}
		w.seams.note("repair")
		begun, err := w.store.RepairTorrent(ctx, lost)
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			return progress, errors.Join(err, ctx.Err())
		}
		if err != nil { // the others have their turn all the same
			errs = errors.Join(errs, err)
			continue
		}
		progress++
		if begun {
			return progress, errs
		}
	}
	for page := 0; len(due) == 0 && !st.found && page < lossPages && !interrupted(); page++ {
		w.seams.note("find-losses")
		next, more, err := w.store.FindLosses(ctx, st.after)
		if err != nil {
			return progress, err
		}
		progress++
		st.after, st.found = next, !more
	}
	return progress, errs
}

// nextRepair is when the losses want the next turn; zero for never.
func (w worker) nextRepair(ctx context.Context, now time.Time) (time.Time, error) {
	st := w.repairState
	switch {
	case w.repairs == nil:
		return time.Time{}, nil
	case !st.compared && !now.Before(st.compareAgain):
		return now, nil
	case now.Before(st.again):
		return earlier(st.again, st), nil
	case !st.found:
		return now, nil
	}
	w.seams.note("next-loss")
	at, err := w.store.NextLoss(ctx)
	return earlier(at, st), err
}

// earlier is at, or before it when the pass of st asks again whether it may go on; zero
// for never.
func earlier(at time.Time, st *repairState) time.Time {
	if !st.compared && (at.IsZero() || st.compareAgain.Before(at)) {
		return st.compareAgain
	}
	return at
}

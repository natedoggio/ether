package runner

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// Shows is what the leader needs to look at the kept shows.
type Shows struct {
	// Episodes reads what the catalogue has stored of a show, and asks nobody.
	Episodes keep.ShowEpisodes
	// Known reports whether every live server knows kept shows
	// (keep.ShowStep). While one does not, no show is looked at: it lists
	// their episodes one by one and ends a show without them. What is due
	// stays due.
	Known func(context.Context) (bool, error)
}

const (
	// showsATurn and showPages bound what a turn does for shows, which come
	// after its jobs: the next turn runs what fell due meanwhile first.
	showsATurn = 20
	showPages  = 20
	// showsBlockedCheck is how soon the leader asks again whether the older
	// server is gone. One that leaves says so; one that crashed does not.
	showsBlockedCheck = 5 * time.Minute
	// lostShowsEvery is how often a turn that runs anyway looks for shows
	// that are gone without their episodes.
	lostShowsEvery = 24 * time.Hour
)

// showState is what a term knows of the shows from turn to turn.
type showState struct {
	// members: a server joined or left since the last turn. Set from the bus.
	members  atomic.Bool
	blocked  bool      // by an older server
	again    time.Time // while blocked, when to ask again
	lostAt   time.Time // when to look for lost shows next; zero is now
	lostSoon bool      // lostAt is worth a turn of its own
}

// showsTurn looks at the shows that are due, after the turn's jobs, and first
// at those that are gone and left episodes behind. now is the turn's database
// time; woken is closed by a wake since the turn began: what a person did, or a
// server that joined or left, comes before the next show. It returns how much
// it did. A show that failed was put off (ReconcileShow) and is only reported;
// one that could not even be put off leaves the others their turn, and its
// error is the turn's.
func (w worker) showsTurn(ctx context.Context, now time.Time, woken <-chan struct{}) (progress int, err error) {
	if w.shows == nil {
		return 0, nil
	}
	interrupted := func() bool {
		select {
		case <-woken:
			return true
		default:
			return false
		}
	}
	st := w.showState
	if st.members.Swap(false) {
		st.lostAt, st.again = time.Time{}, time.Time{}
	}
	if now.Before(st.again) || interrupted() {
		return 0, nil
	}
	w.seams.note("shows")
	next, err := w.store.NextShowLook(ctx)
	if err != nil {
		return 0, err
	}
	// While an older server is there, and once it is gone, it can have ended
	// shows without their episodes.
	var lost, due []int64
	looked := st.blocked || !now.Before(st.lostAt)
	if looked {
		if lost, err = w.store.LostShows(ctx); err != nil {
			return 0, err
		}
	}
	isDue := !next.IsZero() && !next.After(now)
	if known := next.IsZero() && len(lost) == 0 || !isDue && !looked; !known && w.shows.Known != nil {
		if known, err = w.shows.Known(ctx); err != nil || !known {
			// Not knowing is no reason to go on, nor to fail the turn.
			report(ctx, err)
			if !st.blocked && err == nil {
				slog.Info("keep: kept shows wait until every server is up to date")
			}
			st.blocked, st.again = true, now.Add(showsBlockedCheck)
			return 0, nil
		}
	}
	st.blocked, st.again = false, time.Time{}
	if looked {
		st.lostAt, st.lostSoon = now.Add(lostShowsEvery), false
	}
	if isDue {
		if due, err = w.store.DueShows(ctx, showsATurn); err != nil {
			return 0, err
		}
	}
	pages := showPages
	var errs error
	for i, id := range append(lost, due...) {
		if pages <= 0 || interrupted() {
			if i < len(lost) {
				st.lostAt = time.Time{}
			}
			break
		}
		w.seams.note("show")
		reconcile := w.store.ReconcileShow
		if w.catalogue != nil {
			reconcile = w.follower(ctx).ReconcileShow
		}
		used, done, err := reconcile(ctx, id, w.shows.Episodes, pages)
		pages, progress = pages-used, progress+used
		switch {
		case errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil:
			return progress, errors.Join(err, ctx.Err())
		case errors.Is(err, keep.ErrStale): // changed in between: it is due
		case err != nil && i < len(lost): // it has no row to put it off in
			report(ctx, err)
			st.lostAt, st.lostSoon = now.Add(keep.ShowRetry), true
			continue
		case err != nil && done:
			report(ctx, err)
		case err != nil:
			errs = errors.Join(errs, err)
		}
		if done {
			progress++
		} else if i < len(lost) {
			st.lostAt = time.Time{}
		}
	}
	return progress, errs
}

// nextShow is when the shows want the next turn; zero for never.
func (w worker) nextShow(ctx context.Context, now time.Time) (time.Time, error) {
	if w.shows == nil {
		return time.Time{}, nil
	}
	st := w.showState
	if now.Before(st.again) {
		return st.again, nil
	}
	if st.lostAt.IsZero() {
		return now, nil // some are left
	}
	w.seams.note("next-show")
	at, err := w.store.NextShowLook(ctx)
	if st.lostSoon {
		at = earliest(at, st.lostAt)
	}
	return at, err
}

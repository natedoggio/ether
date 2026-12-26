package runner

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Reconcile settles what interrupted Keep requests left, in the leader's
// turn after lease recovery and before the job walk: removing records
// first, then the open adds whose reading is due. It reads accounts only:
// nothing it calls adds, deletes or selects on a provider, and it never
// publishes (a verified item is left to the job as an adoption).
type Reconcile struct {
	// Observe reads one due account. Nil disables the observation phase and deadline.
	Credentials func() map[string]string // enabled providers, no account requests
	Observe     func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation
	// Serves reports an account without items. Ask reads that one: once it is known whose it is,
	// it is asked for the torrents kept there (debrid.Service.AskKeepAccount). Nil: there is none.
	Serves func(provider string) bool
	Ask    func(ctx context.Context, provider string, tracked debrid.KeepTracked, clock func(context.Context) (time.Time, error)) debrid.Observation
	// RemovalStarted reports a delete of an item that has begun, as for
	// the matcher (Store.ProtectAdoption). Nil: the reader records no copy
	// it finds under a new id.
	RemovalStarted func(ctx context.Context, credential, item, hash string) (bool, error)
	changed        atomic.Bool
	edited         atomic.Int64 // when AccountsChanged was, if not yet seen to (keep.Store.AccountsEdited)
	asks           atomic.Pointer[string]
	anew           atomic.Int64 // when SearchesChanged saw one that was not yet seen to (keep.Store.SearchesEdited)
	// Removals works one page of removing records after a cursor with the
	// database clock: debrid.Service.RecoverKeepRemovals. Nil: none.
	Removals func(ctx context.Context, clock func(context.Context) (time.Time, error), after string, limit int, fence debrid.KeepRemovalFence) (debrid.KeepRemovalPage, error)
	// SubscribeRemovals wakes the leader when a removal intent commits locally.
	SubscribeRemovals func(func()) func()
	// Evidence starts one pass and returns its reader: for one due open
	// add, the settlement its account's evidence gives (keep/match: Reduce
	// over the Evidence of one Accounts per pass), and, when the evidence
	// could not decide because a read failed (the claims record, the
	// account), that failure for the pass's report. Nil: no open add is
	// read, and their deadlines are not the runner's.
	Evidence func() func(context.Context, keep.Dispatch) (keep.Settlement, error)
}

// reconState is what a term's passes carry from turn to turn: the removal
// walk's cursor and earliest deadline so far, and the earliest deadline
// of the last walk that reached its end.
type reconState struct {
	after   string
	walking time.Time
	next    time.Time
	// The walk over the history: where it goes on, and when the next starts.
	pruneAfter core.RatingKey
	pruneAt    time.Time
	// pruneExcluded: what keep.PruneExclusions deletes is not done yet.
	pruneExcluded bool
	// The walk over what is kept (Follower.Check): where it goes on, when, the
	// shortest wait it met, and how often in a row it met one.
	storyAfter core.RatingKey
	storyAt    time.Time
	storyWait  time.Duration
	storyDay   time.Time // the next walk of a day (keep.Follower.Daily)
	storyTries int
}

// reconciled is what one pass did: rows it settled or deferred and
// removing records it settled, and whether the removal walk has another
// page.
type reconciled struct {
	progress int
	more     bool
}

// reconcile runs one pass. A store error on one row does not stop the
// pass; it is returned with the others. No SQL statement is open while
// the evidence or a removal lookup reads a provider: every page read is
// complete before them, and each settlement is its own transaction.
func (w worker) reconcile(ctx context.Context) (reconciled, error) {
	var out reconciled
	var errs error
	if f := w.rec.Removals; f != nil {
		w.seams.note("removals")
		page, err := f(ctx, w.store.DatabaseTime, w.rs.after, pageSize, w.store.WithLeaderTx)
		// A later write can fail after these claims settled. Retrying
		// the page will no longer see them.
		for _, l := range page.Leftovers {
			slog.Warn("keep reconciliation: removal settled kept", "reason", leftoverReason(l.Reason),
				"claim", l.ClaimID, "provider", l.ProviderID, "item", l.ItemID)
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if err != nil {
			errs = err
		} else {
			out.progress += page.Removed + len(page.Leftovers)
			w.rs.walking = earliest(w.rs.walking, page.NextAt)
			w.rs.after, out.more = page.Next, page.Next != ""
			if !out.more {
				w.rs.next, w.rs.walking = w.rs.walking, time.Time{}
			}
		}
	}
	if w.rec.Evidence == nil {
		return out, errs
	}
	evidence := w.rec.Evidence()
	var notes passNotes
	by := keep.Settler{Node: w.node, Epoch: w.epoch}
	// One page of rows it can work on: rows of running jobs, which it
	// skips, do not count, so they never hide the rows after them.
	cursor, handled := keep.DueCursor{}, 0
	for handled < pageSize {
		w.seams.note("due-dispatches")
		rows, next, err := w.store.DueDispatches(ctx, cursor, pageSize)
		if err != nil {
			errs = errors.Join(errs, err)
			break
		}
		for _, d := range rows {
			if handled == pageSize {
				break
			}
			if w.noJobs {
				waits, err := w.store.WaitsForJob(ctx, d)
				if errs = errors.Join(errs, err); waits || err != nil {
					continue // its item is on the account; the rest is its job's
				}
			}
			worked, moved, err := w.reconcileRow(ctx, by, evidence, d, &notes)
			if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
				return out, errors.Join(err, ctx.Err())
			}
			errs = errors.Join(errs, err)
			if worked {
				handled++
			}
			if moved {
				out.progress++
			}
		}
		if len(rows) < pageSize {
			break
		}
		cursor = next
	}
	notes.report()
	return out, errs
}

func leftoverReason(reason debrid.KeepLeftoverReason) string {
	switch reason {
	case debrid.KeepLeftoverPresent:
		return "item is still on its account"
	case debrid.KeepLeftoverNoAccount:
		return "no matching account"
	case debrid.KeepLeftoverNoLookup:
		return "no by-id lookup for this provider or item kind"
	case debrid.KeepLeftoverOtherItem:
		return "id names another item"
	case debrid.KeepLeftoverBadID:
		return "invalid item id"
	}
	return "removal could not be resolved"
}

// reconcileRow settles d, or defers it when it cannot be settled: a row
// whose settlement is refused (evidence naming another item, a job whose
// attempts cannot be read), or one that cannot be checked. A row without
// its authorization time (zero, or a row that does not decode) is first
// given a conservative one (RestampDispatch) and is checked as any other
// once that reading is due; one that still does not decode, or does not
// name its account and content, cannot be checked: it waits, deferred, and
// is counted in the pass's note. A running job's row is left for its owner
// or lease recovery (worked false). moved: the row was settled, restamped
// or deferred.
func (w worker) reconcileRow(ctx context.Context, by keep.Settler, evidence func(context.Context, keep.Dispatch) (keep.Settlement, error), d keep.Dispatch, notes *passNotes) (worked, moved bool, err error) {
	switch {
	case !d.Stamped():
		w.seams.note("restamp")
		_, err := w.store.RestampDispatch(ctx, by, d.ID)
		switch {
		case err == nil:
			notes.restamped = append(notes.restamped, d.ID)
			return true, true, nil
		case errors.Is(err, keep.ErrStale):
			return false, false, nil // a running job's row: left to its owner
		case errors.Is(err, keep.ErrNotFound):
			return true, false, nil
		case errors.Is(err, keep.ErrNotLeader):
			return false, false, err
		case !errors.Is(err, keep.ErrUncheckable):
			return true, false, err
		}
		notes.uncheckable = append(notes.uncheckable, d.ID)
	case !d.Checkable():
		notes.uncheckable = append(notes.uncheckable, d.ID)
	default:
		in, why := evidence(ctx, d)
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		if why != nil {
			notes.waiting = append(notes.waiting, d.ID)
		}
		in.DispatchID, in.Jitter = d.ID, jitter()
		w.seams.note("settle")
		s, err := w.store.SettleDispatch(ctx, by, in, Continuation(Result{}))
		switch {
		case err == nil:
			if s.SelectionStopped != "" {
				slog.Warn("keep: selection stopped", "dispatch", d.ID, "reason", s.SelectionStopped)
			}
			return true, true, nil
		case errors.Is(err, keep.ErrNotFound):
			return true, false, nil // closed since the page was read
		case errors.Is(err, keep.ErrNotLeader):
			return false, false, err
		case !errors.Is(err, keep.ErrStale) && !errors.Is(err, keep.ErrInvalidJob):
			return true, false, err
		}
		// Refused, or the job is running: the deferral tells them apart.
		notes.refused = append(notes.refused, d.ID)
	}
	w.seams.note("defer")
	_, err = w.store.DeferDispatch(ctx, by, d.ID, jitter())
	switch {
	case err == nil:
		return true, true, nil
	case errors.Is(err, keep.ErrStale):
		// A running job's row: left to its owner and not reported.
		for _, l := range []*[]string{&notes.uncheckable, &notes.refused, &notes.waiting} {
			if n := len(*l); n > 0 && (*l)[n-1] == d.ID {
				*l = (*l)[:n-1]
			}
		}
		return false, false, nil
	case errors.Is(err, keep.ErrNotFound):
		return true, false, nil
	}
	return true, false, err
}

// passNotes collects, for one report per pass, the open adds it could not
// settle: rows given a conservative authorization time (restamped), rows
// that cannot be checked (each deferred, and counted), refused settlements
// (each deferred), and rows waiting on a failed read.
type passNotes struct {
	restamped, uncheckable, refused, waiting []string
}

func (n passNotes) report() {
	if len(n.restamped)+len(n.uncheckable)+len(n.refused)+len(n.waiting) == 0 {
		return
	}
	slog.Warn("keep reconciliation: open adds it could not settle",
		"restamped", n.restamped, "uncheckable", n.uncheckable, "uncheckable_count", len(n.uncheckable), "refused", n.refused, "read_failed", n.waiting)
}

// due merges a reconciliation deadline into d: true when it is at or
// before d.Now (work is due), else it becomes d.Next when earlier.
func due(d *keep.Deadlines, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	if !at.After(d.Now) {
		return true
	}
	d.Next = earliest(d.Next, at)
	return false
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

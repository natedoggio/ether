package runner

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Replaced removes the old copies that better ones took the place of (keep.AskReplaced).
type Replaced struct {
	// Goes reports an account in use, and whether its replaced copies may be removed
	// (debrid.Service.ReplacedGoes).
	Goes keep.ReplacedGoes
	// Remove is debrid.Service.RemoveReplaced.
	Remove func(context.Context, debrid.Replaced) (debrid.CleanupResult, error)
	// Playing reports whether somebody watches something here or presses Play. All of it waits
	// meanwhile.
	Playing func() bool
	// Set is the present set of Usenet providers.
	Set func() string
}

// replacedAgain is the time until an old copy that has to wait is asked about again.
const replacedAgain = 10 * time.Minute

// Turn sees to one old copy, the one that waits longest, and reports whether anything became of
// it and when to come again; zero: never. off is Keep's switch. A failure is told of in the
// history and tried no more: the old copy stays.
func (r *Replaced) Turn(ctx context.Context, store *keep.Store, off func() bool) (did bool, next time.Time, err error) {
	if r == nil {
		return false, time.Time{}, nil
	}
	if _, ok, at := store.NextReplaced(time.Time{}); !ok && at.IsZero() {
		return false, at, nil // nearly always
	}
	now, err := store.DatabaseTime(ctx)
	if err != nil {
		return false, time.Time{}, err
	}
	c, ok, at := store.NextReplaced(now)
	if !ok {
		return false, at, nil
	}
	if c.Owes() {
		return true, now, store.SettleReplaced(ctx, c)
	}
	if c.Over(now) { // the last question asks this too: here it only saves the others
		return true, now, store.EndReplaced(ctx, c, keep.StaysWaited, r.Goes)
	}
	end := c.Since.Add(keep.ReplacedFor)
	stays := func(why string) (bool, time.Time, error) {
		return true, now, store.EndReplaced(ctx, c, why, r.Goes)
	}
	set := ""
	if r.Set != nil {
		set = r.Set()
	}
	ask, why, waits, none, err := store.AskReplaced(ctx, c, set, r.Goes)
	wait := func(why string, at time.Time) (bool, time.Time, error) {
		if at.After(end) {
			at = end
		}
		store.ReplacedLater(c, ask.Old, why, at)
		return true, now, nil // another one may be due
	}
	item := func(event, why string) (bool, time.Time, error) {
		return true, now, store.EndReplacedItem(ctx, c, ask.Old, event, why)
	}
	switch {
	case err != nil:
		return r.failed(ctx, store, c, err)
	case none:
		store.ReplacedDone(c)
		return true, now, nil
	case ask.OfItem:
		return item(keep.EventOldStays, why)
	case why == keep.StaysUsed:
		return wait(why, end) // one more that got the new copy is heard of at once
	case waits:
		return wait(why, now.Add(replacedAgain))
	case why != "":
		return stays(why)
	case r.Playing():
		return wait(keep.StaysWatched, now.Add(replacedAgain))
	}
	res, err := r.Remove(ctx, debrid.Replaced{Old: replacedItem(ask.Old, ask.OldHash, c.Titles, func(d keep.Displaced) (string, int64) { return d.File, d.Size }),
		ClaimID: ask.Claim, New: replacedItem(ask.New, ask.NewHash, c.Titles, func(d keep.Displaced) (string, int64) { return d.NewFile, d.NewSize }),
		Last: func(ctx context.Context, still func(context.Context) error) error {
			return store.TakeReplaced(ctx, c, ask, set, r.Goes, func(ctx context.Context) error {
				if err := still(ctx); err != nil {
					return err
				}
				switch {
				case off != nil && off():
					return errOff
				case r.Playing():
					return core.ErrPlaybackFirst
				case ask.New.HoldID == 0 && r.Set != nil && r.Set() != set:
					return &keep.ErrReplacedStays{Why: keep.StaysNewOpen}
				}
				return nil
			})
		}})
	var no *keep.ErrReplacedStays
	_, known := r.Goes(ask.Old.ProviderID)
	switch {
	case res.Outcome == debrid.CleanupRemoved, res.Outcome == debrid.CleanupUnclear:
		// The delete has left, so this is written down also when the turn is told to end.
		var done context.CancelFunc
		ctx, done = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		if res.Outcome == debrid.CleanupRemoved {
			return item(keep.EventOldRemoved, "")
		}
		return item(keep.EventOldStays, keep.StaysUnclear) // it is not asked for again
	case ctx.Err() != nil:
		return true, now, ctx.Err()
	case !known: // since the question
		return item(keep.EventOldStays, keep.StaysOff)
	case errors.Is(err, errOff):
		return wait(keep.StaysKeepOff, now.Add(replacedAgain))
	case errors.Is(err, debrid.ErrRestoreAccount):
		return item(keep.EventOldStays, keep.StaysUser)
	case errors.Is(err, debrid.ErrCleanupCluster):
		return stays(keep.StaysCluster)
	case errors.Is(err, core.ErrPlaybackFirst):
		return wait(keep.StaysWatched, now.Add(replacedAgain))
	case errors.As(err, &no) && no.Waits:
		return wait(no.Why, now.Add(replacedAgain))
	case no != nil && no.Why == "":
		return item("", "")
	case no != nil:
		return stays(no.Why)
	case err != nil:
		return r.failed(ctx, store, c, err)
	}
	why = keep.StaysFailed // debrid.CleanupChanged: its id names something else
	if len(res.Reasons) > 0 {
		why = strings.ReplaceAll(string(res.Reasons[0]), "_", "-")
	}
	switch res.Outcome {
	case debrid.CleanupLater:
		if len(res.Reasons) == 0 {
			why = keep.StaysBusy
		}
		at := now.Add(replacedAgain)
		if res.After.After(at) {
			at = res.After
		}
		return wait(why, at)
	case debrid.CleanupGone: // somebody else removed it
		return item("", "")
	case debrid.CleanupSkipped:
		if why == keep.StaysNewGone || why == keep.StaysNewOpen {
			return stays(why)
		}
	}
	return item(keep.EventOldStays, why)
}

// failed ends what cannot be asked about c now or at any other time.
func (r *Replaced) failed(ctx context.Context, store *keep.Store, c keep.ReplacedCopy, err error) (bool, time.Time, error) {
	if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
		return true, time.Time{}, errors.Join(err, ctx.Err())
	}
	report(ctx, err)
	now, err := store.DatabaseTime(ctx)
	return true, now, errors.Join(err, store.EndReplaced(ctx, c, keep.StaysFailed, r.Goes))
}

func replacedItem(r keep.Route, hash string, titles []keep.Displaced, file func(keep.Displaced) (string, int64)) debrid.ReplacedItem {
	if r.HoldID == 0 {
		return debrid.ReplacedItem{}
	}
	out := debrid.ReplacedItem{ProviderID: r.ProviderID, AccountFP: r.AccountFP, ID: r.ItemID, Hash: hash}
	for _, d := range titles {
		path, size := file(d)
		out.Files = append(out.Files, debrid.KeepFile{Path: path, Size: size, Selected: true})
	}
	return out
}

package runner

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// Checks is what the leader needs to look again at the NZBs that are kept. It has a
// loop of its own beside the jobs': one look can take minutes.
type Checks struct {
	// Set is the present set of Usenet providers, "" while Keep has nothing to do
	// with any: then nothing is read or asked.
	Set func() string
	// Playing reports that somebody watches something here that needs the Usenet
	// providers. Nothing is asked then.
	Playing func() bool
	// Known reports whether every live server knows these checks; nil for yes. An older
	// one could bind or rewrite an NZB without them.
	Known func(context.Context) (bool, error)
	// Look looks at one file with the leader's store (match.Sources.CheckNZB).
	Look func(ctx context.Context, leader *keep.Store, c keep.NZBCheck, set string) (r keep.NZBResult, counts bool, err error)
}

const (
	// checkRest is the time between two looks. One file is looked at a time, on a few
	// connections, and a play stops that.
	checkRest = time.Second
	// checkGaveWay is when the loop asks again whether somebody still plays.
	checkGaveWay = time.Minute
)

// checkLoop looks at one file of a kept NZB after the other until ctx ends, and
// sleeps until the next one's date or a wake.
func (r Runner) checkLoop(ctx context.Context, store *keep.Store, wake *signal) {
	failed, broken := 0, nzbFile{}
	for ctx.Err() == nil {
		woken := wake.next() // before the read
		wait, wakes, err := r.checkOne(ctx, store, &broken)
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			report(ctx, err)
			return
		}
		report(ctx, err)
		if err == nil {
			failed = 0
		} else {
			wait, wakes = min(retryFirst<<min(failed, retryTries), retryLast), false
			failed++
		}
		if !wakes {
			woken = nil
		}
		var due <-chan time.Time
		stop := func() bool { return false }
		if wait > 0 {
			due, stop = r.armChecks(wait)
		}
		select {
		case <-ctx.Done():
		case <-woken:
		case <-due:
		}
		stop()
	}
}

// nzbFile is a file of a kept NZB.
type nzbFile struct {
	hold int64
	item string
}

// checkOne looks at the next file if there is one now. wait is how long there is
// nothing more to do, 0 without an end; wakes says whether a wake ends it. broken is
// the file whose look failed the last time: if it does again, that counts as no
// answer for this file, and the others have their turn.
func (r Runner) checkOne(ctx context.Context, store *keep.Store, broken *nzbFile) (wait time.Duration, wakes bool, err error) {
	set := ""
	if !r.off() {
		set = r.Checks.Set()
	}
	if set == "" {
		return 0, true, nil
	}
	c, wait, ok, err := store.NextNZBCheck(ctx, set)
	if err != nil || !ok {
		return wait, true, err
	}
	if r.Checks.Known != nil {
		if known, err := r.Checks.Known(ctx); err != nil || !known {
			return repairsBlockedCheck, false, err
		}
	}
	if r.Checks.Playing() {
		return checkGaveWay, false, nil
	}
	found, counts, err := r.Checks.Look(ctx, store, c, set)
	if err != nil {
		file := nzbFile{c.Hold, c.Item}
		if *broken != file || ctx.Err() != nil {
			*broken = file
			return 0, false, err
		}
		found, counts = keep.NZBResult{Answer: keep.NZBSilent}, true
	}
	*broken = nzbFile{}
	if !counts {
		return checkGaveWay, false, nil
	}
	if err = store.WriteNZBCheck(ctx, c, set, found, 0.9+0.2*rand.Float64()); errors.Is(err, keep.ErrStale) {
		err = nil // it is another copy now, or described otherwise: read anew
	}
	return checkRest, false, err
}

func (r Runner) armChecks(wait time.Duration) (<-chan time.Time, func() bool) {
	if r.seams != nil && r.seams.armChecks != nil {
		return r.seams.armChecks(wait)
	}
	t := time.NewTimer(wait)
	return t.C, t.Stop
}

// leadChecks is leadSeasons for the checks of kept NZBs.
func (r Runner) leadChecks(ctx context.Context, store *keep.Store, wake *signal) (stop func()) {
	if r.Checks == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var loop sync.WaitGroup
	loop.Go(func() { r.checkLoop(ctx, store, wake) })
	return func() {
		cancel()
		loop.Wait()
	}
}

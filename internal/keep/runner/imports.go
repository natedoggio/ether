package runner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Imports is what the leader needs to bring in what a Sonarr or Radarr has
// (keep.Imports). It has a loop of its own beside the jobs': reading a server takes as
// long as that takes, and nobody who presses waits for it.
type Imports struct {
	// Term makes what a term works with, on the leader's store.
	Term func(*keep.Store) *keep.Imports

	edited atomic.Bool // AccountsChanged, not yet seen to (keep.Imports.AccountsEdited)
}

// importLoop does one piece of an import after the other until ctx ends, and sleeps
// until the next is due or a wake. What it kept the turn of the jobs hears of by a wake.
// While Keep is off it starts nothing.
func (r Runner) importLoop(ctx context.Context, w worker, wake *signal) {
	r.Imports.edited.Store(false) // of a time when another server led
	term, failed, worked := r.Imports.Term(w.store), 0, false
	for ctx.Err() == nil {
		woken := wake.next() // before the work
		if r.off() {
			select {
			case <-ctx.Done():
			case <-woken:
			}
			continue
		}
		var did bool
		var wait time.Duration
		var err error
		if r.Imports.edited.Swap(false) {
			if err = term.AccountsEdited(ctx); err != nil {
				r.Imports.edited.Store(true)
			}
		}
		if err == nil {
			did, wait, err = term.Next(debrid.WithKeepReadings(ctx, w.store.DatabaseTime, w.remember))
		}
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			report(ctx, err)
			return
		}
		report(ctx, err)
		if did {
			failed, worked = 0, true
			continue
		}
		if worked {
			wake.poke()
		}
		worked = false
		if err == nil {
			failed = 0
		} else if wait == 0 {
			wait = min(retryFirst<<min(failed, retryTries), retryLast)
			failed++
		}
		var due <-chan time.Time
		stop := func() bool { return false }
		if wait > 0 {
			t := time.NewTimer(wait)
			due, stop = t.C, t.Stop
		}
		select {
		case <-ctx.Done():
		case <-woken:
		case <-due:
		}
		stop()
	}
}

// leadImports is leadSeasons for the imports.
func (r Runner) leadImports(ctx context.Context, w worker, wake *signal) (stop func()) {
	if r.Imports == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var loop sync.WaitGroup
	loop.Go(func() { r.importLoop(ctx, w, wake) })
	return func() {
		cancel()
		loop.Wait()
	}
}

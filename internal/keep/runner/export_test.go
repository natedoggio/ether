package runner

import (
	"context"
	"testing"
	"time"
)

// RecordWarnings returns the warnings since the last call.
func RecordWarnings(t *testing.T) func() []string {
	return recordWarnings(t).take
}

// TurnOnce runs one leader turn of r as node (epoch zero, the first turn of
// a term), for tests outside the package.
func TurnOnce(ctx context.Context, r Runner, node string) error { return Term(r, node)(ctx) }

// Term returns the turns of one term.
func Term(r Runner, node string) func(context.Context) error {
	turn := TermNext(r, node)
	return func(ctx context.Context) error { _, err := turn(ctx); return err }
}

// Jitters has the waits go by of, for one test.
func Jitters(t *testing.T, of func() float64) {
	was := jitter
	jitter = of
	t.Cleanup(func() { jitter = was })
}

// LedTerm is Term with what the leader keeps between its turns: the bound on the searches of a
// title, the line of the titles that wait for an account, the lists, and the titles that somebody
// has searched for at once.
func LedTerm(r Runner, node string) func(context.Context) error {
	w := worker{store: r.Store.AsLeader(node, 0), node: node, rec: r.Reconcile, rs: &reconState{}, needs: &needsCheck{}, vain: &Vain{}, owed: &owedWake{}, catalogue: r.Catalogue,
		repairs: r.Repairs, repairState: &repairState{}, addsOn: r.AddsOn, versions: r.Versions}
	if r.Lists != nil {
		w.lists = r.Lists(w.store)
	}
	if r.Walks != nil {
		w.walks = r.Walks(w.store)
	}
	started := false
	return func(ctx context.Context) error {
		return w.turn(ctx, &started, func() Step { return r.NewPass(w.store) }).err
	}
}

// TermNext is Term with when the leader has something to do again, zero until it is woken.
func TermNext(r Runner, node string) func(context.Context) (time.Time, error) {
	w := worker{store: r.Store.AsLeader(node, 0), node: node, rec: r.Reconcile, rs: &reconState{}, catalogue: r.Catalogue,
		repairs: r.Repairs, repairState: &repairState{}, addsOn: r.AddsOn}
	started := false
	return func(ctx context.Context) (time.Time, error) {
		v := w.turn(ctx, &started, func() Step { return r.NewPass(w.store) })
		if v.again || v.left {
			return v.d.Now, v.err
		}
		return v.d.Next, v.err
	}
}

// LoopChecks runs the loop that looks at kept NZBs until ctx ends. sleep has the time
// go by that it would wait.
func LoopChecks(ctx context.Context, r Runner, now func() time.Time, sleep func(time.Duration)) {
	r.seams = &seams{now: now, armChecks: func(wait time.Duration) (<-chan time.Time, func() bool) {
		sleep(wait)
		over := make(chan time.Time, 1)
		over <- now()
		return over, func() bool { return true }
	}}
	r.checkLoop(ctx, r.Store, newSignal())
}

// SleepsAfter runs r until it has nothing to do before a time, and says how long that
// is; zero is until it is woken.
func SleepsAfter(ctx context.Context, r Runner, now func() time.Time) (wait time.Duration) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	r.seams = &seams{now: now, arm: func(_ time.Time, left time.Duration) (<-chan time.Time, func() bool) {
		wait = left
		return nil, func() bool { return true }
	}, asleep: func(pending func() bool) {
		if !pending() {
			stop()
			return
		}
		wait = 0
	}}
	r.Run(ctx)
	return wait
}

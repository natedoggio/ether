package match

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// turnedAway is until when the accounts of a test take no add, by what they said to one that
// was not sent: the account layer knows that (debrid.Service.KeepAddIn), and a script does not.
type turnedAway struct {
	mu    sync.Mutex
	until map[string]time.Time
	wait  map[string]time.Duration
}

var remembered sync.Map // *turnedAway by the store

// remembers has s know what a scripted account said.
func remembers(s Sources) Sources {
	if s.AddIn != nil || s.Add == nil { // it knows, or nobody adds
		return s
	}
	v, _ := remembered.LoadOrStore(s.Store, &turnedAway{until: map[string]time.Time{}, wait: map[string]time.Duration{}})
	away, add, clock := v.(*turnedAway), s.Add, s.Store.DatabaseTime
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		r, err := add(ctx, id, q)
		class := debrid.KeepPreSendOf(err)
		if err != nil && !r.Sent && slices.Contains([]debrid.KeepPreSend{debrid.KeepPreSendWait, debrid.KeepPreSendLater, debrid.KeepPreSendUnread, debrid.KeepPreSendUnnamed}, class) {
			now := must(clock(context.WithoutCancel(ctx)))
			away.mu.Lock()
			away.wait[id] = min(max(2*away.wait[id], time.Minute), 10*time.Minute)
			if away.until[id] = now.Add(away.wait[id]); core.SourceRetryAt(err).After(away.until[id]) {
				away.until[id] = core.SourceRetryAt(err)
			}
			away.mu.Unlock()
		}
		return r, err
	}
	s.AddIn = func(ctx context.Context, id string, _ debrid.KeepNeed) time.Duration {
		now := must(clock(context.WithoutCancel(ctx)))
		away.mu.Lock()
		defer away.mu.Unlock()
		return max(0, away.until[id].Sub(now))
	}
	return s
}

// goesAt is when a job that waits has its turn: at its own time, or before that when an account
// takes what it needs, were it the first in line.
func goesAt(t *testing.T, s Sources, j keep.Job) time.Time {
	t.Helper()
	at := j.WaitUntil
	if j.RetryAt.After(at) {
		at = j.RetryAt
	}
	if !j.InLine() {
		return at
	}
	s = remembers(s)
	ctx, p := t.Context(), s.newPass()
	p.job, p.now = j, must(s.Store.DatabaseTime(ctx))
	check(t, p.load(ctx, p.now))
	rank := 0
	if must(p.Store.Unattended(ctx, j)) {
		rank = 1
	}
	who, ok, err := p.whoTakes(ctx, p.needOfRank(rank, j.Needs()), j.WaitSkip, p.waitsSince())
	if check(t, err); !ok {
		return at
	}
	if who.is == isFree {
		return p.now
	}
	return sooner(at, who.until)
}

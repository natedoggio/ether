package runner

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// While many jobs are due, what a person presses is looked for once in a pass, and once
// more when somebody presses: not before each job.
func TestLooksForPressesOnlyAfterAWake(t *testing.T) {
	h := newHarness(t)
	if h.hooks == nil {
		t.Skip("statements are counted on SQLite")
	}
	const own = 200
	for n := range int64(own) {
		h.job(100+n, keep.Job{})
	}
	var mu sync.Mutex
	looks, count := 0, false
	see := func(q string) error {
		mu.Lock()
		defer mu.Unlock()
		if count && strings.Contains(q, `status='queued' AND batch<>''`) {
			looks++
		}
		return nil
	}
	h.hooks.fail.Store(&see)
	var order []int64
	after := 0 // the looks until the press
	h.step = func(ctx context.Context, j keep.Job) Result {
		mu.Lock()
		order = append(order, j.TitleKey.TMDB())
		count = len(order) >= 2
		if len(order) == own/2 {
			after = looks
		}
		press := len(order) == own/2
		mu.Unlock()
		if press {
			must(h.other.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, reason))
			k := must(h.other.Find(ctx, core.MovieKey(1), keep.ScopeTitle, keep.AutoSlot))
			must(h.other.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobRetry, Batch: "b"}))
			h.s.Changed(ctx) // the other server's wake
		}
		return Result{Verdict: NoRelease}
	}
	h.start()
	h.settle()
	mu.Lock()
	defer mu.Unlock()
	if len(order) != own+1 || order[own/2] != 1 {
		t.Errorf("searched for %v", order)
	}
	if after != 0 || looks != 1 {
		t.Errorf("%d looks in half of the pass, %d in all", after, looks)
	}
}

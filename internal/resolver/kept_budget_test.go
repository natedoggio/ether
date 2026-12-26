package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// TestKeptOpenBudget: the kept open takes at most half of the request's
// remaining play-start time and never more than keptOpenCap.
func TestKeptOpenBudget(t *testing.T) {
	now := time.Now()
	rows := []struct {
		name string
		ctx  context.Context
		want time.Duration
	}{
		{name: "no deadline: half the play-start time, capped", ctx: context.Background(), want: min(playStartDeadline/2, keptOpenCap)},
		{name: "the request's play deadline, plenty left", ctx: core.WithDebridPlaybackDeadline(context.Background(), now.Add(5*time.Second)), want: keptOpenCap},
		{name: "the request's play deadline, little left", ctx: core.WithDebridPlaybackDeadline(context.Background(), now.Add(time.Second)), want: 500 * time.Millisecond},
		{name: "a context deadline sooner", ctx: deadlineCtx(t, now.Add(2*time.Second)), want: time.Second},
		{name: "already past", ctx: core.WithDebridPlaybackDeadline(context.Background(), now.Add(-time.Second)), want: 0},
	}
	for _, row := range rows {
		if got := keptOpenBudget(row.ctx, now, keptOpenCap); got != row.want {
			t.Errorf("%s: %v, want %v", row.name, got, row.want)
		}
	}
}

func deadlineCtx(t *testing.T, at time.Time) context.Context {
	ctx, cancel := context.WithDeadline(context.Background(), at)
	t.Cleanup(cancel)
	return core.WithDebridPlaybackDeadline(ctx, at.Add(3*time.Second))
}

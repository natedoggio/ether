package runner_test

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// What of the shape of a round the household of rounds_test.go has to know: how a version is
// searched for, which of its turns are in the round of another, and who pays.

func (c *crowd) joins(s *match.Sources) {
	c.matches = s
	s.Version = func(ctx context.Context, t *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
		out, err := c.rules.ReviewVersionForKeep(ctx, t, q)
		c.say("  round for %s, due %v, beside %v, held %t: %d releases, asked %t, for %v as well, %v", q.Profile, q.Due, q.Beside, q.Held, len(out.Eligible), out.Asked, out.Serves, err)
		if !out.Asked && !errors.Is(err, core.ErrKeepRoundOver) && ctx.Err() == nil {
			c.goesBy(q.Profile)
		}
		if out.Asked {
			c.answer[t.Key] = c.last[t.Key]
		}
		if read := out.Read; read != nil {
			out.Read = func(ctx context.Context, t *core.Title, as core.KeepAsker) (core.KeepReview, error) {
				out, err := read(ctx, t, as)
				c.say("  the round's answer for %s: %d releases, %v", as.Profile, len(out.Eligible), err)
				if !errors.Is(err, core.ErrKeepRoundOver) && ctx.Err() == nil {
					c.goesBy(as.Profile)
				}
				return out, err
			}
		}
		return out, err
	}
}

func (c *crowd) isPerson(ctx context.Context, of core.IndexerSource) bool {
	return !core.ListSearch(core.PaidFor(ctx, of))
}

func (c *crowd) watched(s runner.Step) runner.Step { return watchedStep{s, c} }

func (s watchedStep) turn(j keep.Job, within bool, run func(runner.Searcher) runner.Result) runner.Result {
	s.c.begin(j, within)
	r := run(s.Step.(runner.Searcher))
	s.c.over(r)
	return r
}

func (s watchedStep) Run(ctx context.Context, j keep.Job) runner.Result {
	return s.turn(j, false, func(of runner.Searcher) runner.Result { return of.Run(ctx, j) })
}

func (s watchedStep) Rest(ctx context.Context, j keep.Job, until time.Time) runner.Result {
	s.c.say("no search before %s", until.Format("15:04:05"))
	return s.turn(j, false, func(of runner.Searcher) runner.Result { return of.Rest(ctx, j, until) })
}

func (s watchedStep) Join(ctx context.Context, j keep.Job, of *runner.Round) runner.Result {
	return s.turn(j, true, func(step runner.Searcher) runner.Result { return step.Join(ctx, j, of) })
}

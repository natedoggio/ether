package newznab

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SeasonTurns is when each of the sources that Keep can search a season at under p
// (with torrents TorrentSources, and with nzbs NZBSources) can be asked by the next automatic search. One
// that Keep cannot ask at any time is not among them.
func (m *Manager) SeasonTurns(ctx context.Context, p *core.SourcePolicy, torrents, nzbs bool) (turns []core.SourceTurn) {
	ctx = core.WithFewRequests(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep))
	for _, cl := range m.Clients() {
		cfg := cl.Config()
		s := sourceOf(cfg, cl.indexerID())
		if !cfg.Enabled || cfg.OwnLibrary || !(torrents && cfg.IsTorrent()) && !(nzbs && listsNZBs(cfg)) || !p.MayServe(s) {
			continue
		}
		if after, broken, never := cl.fewTurn(ctx); !never {
			turns = append(turns, core.SourceTurn{ID: s.ID, After: after, Broken: broken, Keep: cl.keepFewTurn})
		}
	}
	return turns
}

// fewTurn is how long it is until a search with few requests, ctx's, can ask c, by all that
// would refuse it now: a pause, the day's share, the pace and another request. It asks for none of them, and
// what cannot be read is left to the search. broken says that c is paused after failures.
func (c *Client) fewTurn(ctx context.Context) (after time.Duration, broken, never bool) {
	now := c.now()
	wait := func(until time.Time) { after = max(after, until.Sub(now)) }
	if c.searchPaused(ctx) != nil {
		broken, after = true, turnSoon // it is being tried just now
		for _, b := range []*breaker{&c.br, &c.backgroundBR} {
			if at := b.pausedUntil(now); at > 0 {
				wait(time.Unix(at+1, 0)) // it is a whole second
			}
		}
	}
	if until, err := c.rateLimitUntil(ctx); err == nil {
		wait(until)
	}
	if spent, none := c.fewSpent(ctx, now); none {
		return 0, false, true
	} else if spent {
		wait(nextBudgetDay(now))
	}
	if c.hosts != nil {
		clock := time.Now()
		after = max(after, c.hosts.pacer(c.fewPace()).fewReadyAt(clock).Sub(clock))
		if c.hosts.busy(c.Config().URL, c.indexerID()) {
			after = max(after, time.Second) // about as long as a request takes, as for a film of a list
		}
	}
	if b, err := c.backend(); err == nil {
		if b, ok := b.(KeepTurnBackend); ok {
			wait, no := b.KeepTurn(ctx)
			after, never = max(after, wait), no
		}
	}
	return after, broken, never
}

// fewSpent reports whether the day's requests are spent that a search with few requests may
// use, and none whether there are none on any day.
func (c *Client) fewSpent(ctx context.Context, now time.Time) (spent, none bool) {
	var policy *core.KeepPolicyError
	limit, total, _, err := c.budgetLimits(ctx, "hit")
	if err != nil {
		return false, errors.As(err, &policy)
	}
	snap, err := c.budgetSnapshot(ctx, c.quotaEndpoint(), now)
	if err != nil {
		return false, false
	}
	cfg := c.Config()
	used, share, limited := hitShare(ctx, cfg, snap)
	if limited && share == 0 {
		return false, true
	}
	_, personal := requestCeilings("hit", limit, total).exhausted(snap.local)
	service, cap := snap.serviceBudget("hit")
	return limited && used >= share || personal ||
		!cfg.UnlimitedDailyLimit && cap > 0 && service >= backgroundCap(cap, 100-max(20, core.ForegroundReserve(ctx)), true), false
}

// keepFewTurn keeps the next turns there for a search with few requests (pacer.keepForFew).
func (c *Client) keepFewTurn() {
	if c.hosts != nil {
		c.hosts.pacer(c.fewPace()).keepForFew(time.Now())
	}
}

// fewPace is the pace key of c's searches. A source without an address of its own has one
// for itself.
func (c *Client) fewPace() string {
	if key := c.paceKey(c.Config().URL); key != "" {
		return key
	}
	return "source " + c.indexerID()
}

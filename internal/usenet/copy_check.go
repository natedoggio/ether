package usenet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/yenc"
)

// A copy check asks whether the articles of a saved copy are still there. The
// verdict is ok only when every article asked for is present in the end, and
// missing only when a certain one is gone at every provider. Everything else
// is unclear. It is background work beside playback and differs from
// StatStream, which answers a viewer:
//
//   - One provider is asked at a time, the one that says "no" soonest first,
//     over at most copyCheckConns connections in the prefetch class. What the
//     first provider lacks goes on to the next one.
//   - An article is gone at a provider only when that refused its body. Some
//     providers deny an article to STAT and serve it, others do so while they
//     are busy, so before a loss each "no" to a STAT is tried by BODY, a
//     second later. A provider caught serving what it denied is tried at most
//     copyDenialsServed times; from then on its "no" says nothing.
//   - A "no" may speak for the other accounts on the same backbone if the
//     check allows it. An article a provider has but nobody can read is gone
//     there and says nothing about the others. A provider that is locked out,
//     cooling down or failing leaves the miss unclear, and one that fails
//     later in the check takes its earlier "no" back.
//   - A "yes" that another provider contradicts is confirmed by a body read,
//     and so is every "yes" of a provider caught claiming a missing body. What
//     was taken on such a provider's word before is asked again, once; when
//     that word fails a second time the other providers are asked for it, and
//     only bodies count: one that is served, or refused by every provider,
//     also by that one and by those that denied it to a STAT. Where no more
//     bodies may be read of a provider that is not known now.
//   - It uses what playback learned about the providers and teaches playback
//     nothing: no miss is cached, and no STAT trust, pipeline depth or tier
//     rotation changes. The circuit breaker hears only what a provider says
//     itself; a check's own timeouts and lost connections do not count, or
//     four connections failing at once would pause the account for playback.
//   - Every request gets one try. A provider that does not take bundled STATs
//     is asked one by one from then on.
//
// Known limits: an article only one provider claims is taken on its word
// until another article contradicts that provider or it is caught, and with
// copyClaimsHeld good reads it is believed again. A connection being dialled
// is not given up to playback, as in every other background request.

const (
	copyCheckConns  = 4
	copyCheckWindow = copyCheckConns * prefetchStatPipelineLimit
	// copyClaimsHeld body reads in a row that bear out a provider's claims
	// end the reading of every claim; one a window is still read. A body read
	// mostly costs its connection. For a post only this provider carries,
	// reading every claim would mean a login per article, thousands for a
	// large one, and a provider that sees so many pauses the account, which
	// playback then waits out. Eight, with one per window of 64, keep it to
	// about 160 for the largest posts.
	copyClaimsHeld = 8

	copySecondLook    = time.Second
	copyDenialsServed = 8
)

var _ core.CopyChecker = (*Fetcher)(nil)

type copyCheck struct {
	req   core.CopyCheck
	pools []*pool
	wait  func(ctx context.Context, until time.Time) error
	// down holds the providers that cannot answer in this check. One failure
	// is enough: trying again would only stretch the check.
	down map[*pool]bool
	// doubt marks the providers whose every claim needs confirming, held how
	// many body reads in a row bore their claims out.
	doubt map[*pool]bool
	held  map[*pool]int
	// served counts the bodies a provider served after denying them, or after
	// its word for them failed twice.
	served map[*pool]int
	// single marks the providers that do not take bundled STATs, unread the
	// articles taken on a provider's word, again those to be asked again.
	single map[*pool]bool
	unread map[*pool][]*copyArticle
	again  []*copyArticle

	progress int   // counts what was learned
	why      error // the first reason an answer is lacking
	bad      error // an article nobody can be asked for

	playMu sync.Mutex
	yield  bool // something plays
}

func newCopyCheck(req core.CopyCheck, pools []*pool) *copyCheck {
	return &copyCheck{req: req, pools: pools, wait: waitUntil, down: map[*pool]bool{}, doubt: map[*pool]bool{}, held: map[*pool]int{},
		served: map[*pool]int{}, single: map[*pool]bool{}, unread: map[*pool][]*copyArticle{}}
}

// copyArticle is one article of a check.
type copyArticle struct {
	listings []*copyListing // the article and its reposts, asked in this order
	groups   []string
	body     bool
	doubtful bool // may not belong to the copy
	answered bool
	present  bool
	unclear  bool // nobody can prove it gone
	denied   bool // for one reason only: who denies it denies what it serves
	waiting  bool // in copyCheck.again
	retaken  bool // was in it before
	spent    bool // a provider whose word for it failed twice may not be read any more
}

type copyListing struct {
	id string
	no map[*pool]*copyNo // the providers that do not have it
}

type copyNo struct {
	proven bool // the body was refused, not only the STAT
	broken bool // it has the article, and nobody can read it
	// claimed: it said to have it, on a word that failed twice.
	claimed bool
	at      time.Time
	conn    *Conn // the one that said so
}

// CheckCopy implements core.CopyChecker.
func (f *Fetcher) CheckCopy(ctx context.Context, req core.CopyCheck) core.CopyResult {
	if !core.IsBackgroundCheck(ctx) {
		ctx = core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
	}
	ctx = context.WithValue(ctx, copyCheckKey{}, true)
	pools, set := f.providerSet()
	res := core.CopyResult{Missing: -1, Providers: set}
	if len(pools) == 0 || len(req.Articles) == 0 {
		res.Why = ErrNoProviders
		return res
	}
	c := newCopyCheck(req, pools)
	if f.copyWait != nil {
		c.wait = f.copyWait
	}
	for _, p := range pools {
		c.doubt[p] = p.statTrust.isUntrusted()
		if !p.serves() {
			c.fail(p, cmp.Or(p.brk.idleAllowed(), p.brk.allow(), ErrProviderBackoff))
		}
	}
	arts := c.articles(req.Articles)
	open := func(a *copyArticle) bool { return !a.present && !a.waiting && !a.denied && !(a.doubtful && c.lost(a)) }
	// What was taken back is asked again last, when the other articles have
	// shown what the provider's word is worth.
	for queue, first := arts, true; len(queue) > 0; first = false {
		n := min(copyCheckWindow, len(queue))
		win := queue[:n]
		for _, a := range win {
			a.waiting = false
		}
		c.window(ctx, win, first)
		if slices.ContainsFunc(win, open) {
			break
		}
		if queue = queue[n:]; len(queue) == 0 {
			queue, c.again = c.again, nil
		}
	}
	// Judge by what holds now: a provider that failed later took its "no"
	// back, one that was caught lost its claims.
	// An article that is only denied does not end the check, so the others
	// are all asked for.
	hole, complete, rest := -1, true, true
	for i, a := range arts {
		if a.answered {
			res.Asked++
		}
		complete, rest = complete && a.present, rest && (a.present || a.denied)
		if c.settles(a) && res.Missing < 0 {
			res.Missing, res.Damaged = i, c.damaged(a)
		} else if hole < 0 && c.lost(a) {
			hole = i
		}
	}
	_, now := f.providerSet()
	switch {
	case now != set:
		res.Missing, res.Damaged, res.Why = -1, false, ErrPoolClosed
	case res.Missing >= 0:
		res.Verdict = core.CopyMissing
	case complete:
		res.Verdict = core.CopyOK
	default:
		if res.Missing = hole; hole >= 0 {
			res.Damaged = c.damaged(arts[hole])
		}
		switch {
		case ctx.Err() != nil:
			res.Why = ctx.Err()
		case c.yield:
			res.Why = errPlaybackCheckDeferred
		case hole >= 0:
			res.Why = cmp.Or(c.why, c.bad, core.ErrCopyArticleUncertain)
		case rest:
			res.Why = core.ErrCopyProviderContradicts
		case slices.ContainsFunc(arts, func(a *copyArticle) bool { return a.spent && !a.present }):
			res.Why = cmp.Or(c.why, core.ErrCopyClaimsUnread)
		default:
			res.Why = cmp.Or(c.why, c.bad, core.ErrCopyClaimsUnread)
		}
	}
	return res
}

func (c *copyCheck) articles(want []core.CopyArticle) []*copyArticle {
	arts := make([]*copyArticle, len(want))
	for i, w := range want {
		a := &copyArticle{groups: w.Groups, body: w.Body, doubtful: w.Doubtful}
		for _, id := range w.IDs {
			id, err := normalizeMessageID(id)
			if err != nil {
				c.bad, a.unclear = cmp.Or(c.bad, fmt.Errorf("%w: %w", core.ErrCopyArticleUnusable, err)), true
				continue
			}
			a.listings = append(a.listings, &copyListing{id: id, no: map[*pool]*copyNo{}})
		}
		if len(a.listings) == 0 {
			c.bad, a.unclear = cmp.Or(c.bad, fmt.Errorf("%w: %w", core.ErrCopyArticleUnusable, ErrInvalidMessageID)), true
		}
		arts[i] = a
	}
	return arts
}

func (c *copyCheck) fail(p *pool, err error) {
	c.down[p] = true
	c.progress++
	c.why = cmp.Or(c.why, err)
}

// halted asks before every request whether the check may go on.
func (c *copyCheck) halted(ctx context.Context) bool {
	c.playMu.Lock()
	defer c.playMu.Unlock()
	if !c.yield && c.req.Playing != nil {
		c.yield = c.req.Playing()
	}
	return c.yield || ctx.Err() != nil
}

// order puts the providers in asking order: backup accounts after primaries,
// doubtful claims after trusted ones, then the soonest "no". A provider that
// was not timed yet goes first, so it gets timed.
func (c *copyCheck) order() []*pool {
	type rank struct{ backfill, doubt, missing, priority int }
	ranks := make(map[*pool]rank, len(c.pools))
	for _, p := range c.pools {
		r := rank{missing: int(p.missTime()), priority: p.cfg.Priority}
		if p.cfg.Backfill {
			r.backfill = 1
		}
		if c.doubt[p] {
			r.doubt = 1
		}
		ranks[p] = r
	}
	out := slices.Clone(c.pools)
	slices.SortStableFunc(out, func(a, b *pool) int {
		x, y := ranks[a], ranks[b]
		return cmp.Or(cmp.Compare(x.backfill, y.backfill), cmp.Compare(x.doubt, y.doubt),
			cmp.Compare(x.missing, y.missing), cmp.Compare(x.priority, y.priority))
	})
	return out
}

// speaks reports whether l is not at p, by p's own "no" or, if the check
// allows it, that of another account on its backbone. proven counts only
// what was tried by body.
func (c *copyCheck) speaks(l *copyListing, p *pool, proven bool) bool {
	if n := l.no[p]; n != nil && (n.proven || !proven) {
		return true
	}
	b := p.backbone()
	if c.req.EveryProvider || b == "" {
		return false
	}
	for q, n := range l.no {
		if !c.down[q] && !n.broken && (n.proven || !proven && !n.claimed) && q.backbone() == b {
			return true
		}
	}
	return false
}

// absent reports whether no provider has a, and each of them still answers.
func (c *copyCheck) absent(a *copyArticle, proven bool) bool {
	if a.present || a.waiting || a.unclear {
		return false
	}
	for _, l := range a.listings {
		for _, p := range c.pools {
			if c.down[p] || !c.speaks(l, p, proven) {
				return false
			}
		}
	}
	return true
}

// lost reports whether a is proven gone.
func (c *copyCheck) lost(a *copyArticle) bool { return c.absent(a, true) }

// damaged reports whether some provider has a, and nobody can read it.
func (c *copyCheck) damaged(a *copyArticle) bool {
	return slices.ContainsFunc(a.listings, func(l *copyListing) bool {
		return slices.ContainsFunc(c.pools, func(p *pool) bool { return !c.down[p] && l.no[p] != nil && l.no[p].broken })
	})
}

// settles reports whether a decides the whole check, may whether it will if
// each "no" holds when tried by body.
func (c *copyCheck) settles(a *copyArticle) bool { return !a.doubtful && c.lost(a) }
func (c *copyCheck) may(a *copyArticle) bool     { return !a.doubtful && c.absent(a, false) }

// next is the listing of a to ask for now: the first one some provider has
// not answered yet.
func (c *copyCheck) next(a *copyArticle) *copyListing {
	if a.present || a.waiting {
		return nil
	}
	for _, l := range a.listings {
		if slices.ContainsFunc(c.pools, func(p *pool) bool { return !c.down[p] && !c.speaks(l, p, false) }) {
			return l
		}
	}
	return nil
}

func (c *copyCheck) found(a *copyArticle) {
	a.present = true
	c.progress++
}

func (c *copyCheck) refused(l *copyListing, p *pool, no copyNo) {
	l.no[p] = &no
	c.progress++
}

// trust takes arts as present on p's word.
func (c *copyCheck) trust(p *pool, arts []copyAsk) {
	for _, q := range arts {
		c.found(q.a)
		c.unread[p] = append(c.unread[p], q.a)
	}
}

// caught notes a claim of p that did not hold. What rests on its word alone
// is asked again, each article once, and then of the other providers and by body.
func (c *copyCheck) caught(p *pool) {
	c.held[p], c.doubt[p] = 0, true
	for _, a := range c.unread[p] {
		a.present = false
		if a.retaken {
			// No word of p for it counts any more.
			for _, l := range a.listings {
				if l.no[p] == nil {
					l.no[p] = &copyNo{claimed: true}
				}
			}
		}
		a.waiting, a.retaken = true, true
		c.again = append(c.again, a)
	}
	c.unread[p] = nil
}

// window settles arts as far as the providers can, and stops at the first
// article that decides the check.
func (c *copyCheck) window(ctx context.Context, arts []*copyArticle, first bool) {
	over := func() bool {
		return c.yield || ctx.Err() != nil || slices.ContainsFunc(arts, c.settles)
	}
	for before := -1; before != c.progress; {
		before = c.progress
		for _, p := range c.order() {
			var ask []copyAsk
			for _, a := range arts {
				if l := c.next(a); l != nil && !c.down[p] && !c.speaks(l, p, false) {
					ask = append(ask, copyAsk{a, l})
				}
			}
			if len(ask) == 0 {
				continue
			}
			c.ask(ctx, p, ask, first || len(ask[0].l.no) > 0)
			if over() {
				return
			}
			if slices.ContainsFunc(arts, c.may) {
				break // proving that one may spare all other questions
			}
		}
		for _, a := range arts {
			if c.absent(a, false) {
				c.prove(ctx, a)
			}
			if over() {
				return
			}
		}
	}
}

// prove tries by body what was only denied to a STAT, or claimed on a word that
// failed twice, so that a is gone at every provider, or found.
func (c *copyCheck) prove(ctx context.Context, a *copyArticle) {
	for _, l := range a.listings {
		for _, p := range c.pools {
			n := l.no[p]
			if n == nil || c.speaks(l, p, true) {
				continue
			}
			if c.served[p] >= copyDenialsServed {
				a.unclear, a.denied, a.spent = true, a.denied || !n.claimed, a.spent || n.claimed
				continue // another provider may still serve it
			}
			if c.wait(ctx, n.at.Add(copySecondLook)) != nil || c.halted(ctx) {
				return
			}
			switch err := c.read(ctx, p, l.id, a.groups, n.conn); {
			case err == nil:
				c.served[p]++
				c.found(a)
				return
			case meaningOf(err) != saysNothing:
				c.refused(l, p, copyNo{proven: true, broken: meaningOf(err) == saysDamaged})
			default:
				c.fail(p, err)
				return
			}
		}
	}
}

func waitUntil(ctx context.Context, t time.Time) error {
	timer := time.NewTimer(time.Until(t))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// copyAsk is one question: a listing of an article.
type copyAsk struct {
	a *copyArticle
	l *copyListing
}

// ask puts arts to p and applies its answers.
func (c *copyCheck) ask(ctx context.Context, p *pool, arts []copyAsk, thin bool) {
	answers := c.stat(ctx, p, arts, thin)
	var probes, claims, plain []copyAsk
	for _, q := range arts {
		no, ok := answers[q.l.id]
		if !ok {
			continue
		}
		q.a.answered = true
		switch {
		case no != nil:
			c.refused(q.l, p, *no)
		case q.a.body:
			probes = append(probes, q)
		case len(q.l.no) > 0:
			claims = append(claims, q)
		default:
			plain = append(plain, q)
		}
	}
	may := func(q copyAsk) bool { return c.may(q.a) }
	if slices.ContainsFunc(arts, may) {
		if !c.doubt[p] {
			c.trust(p, plain)
		}
		return
	}
	c.confirm(ctx, p, probes, true)
	if slices.ContainsFunc(probes, may) {
		return
	}
	if c.doubt[p] {
		claims = append(claims, plain...)
	} else {
		c.trust(p, plain)
	}
	c.confirm(ctx, p, claims, false)
}

// stat asks p for arts: nil in the result is a "yes". thin starts each
// connection with a single article: a provider that is slow to say "no" then
// ends the asking after one of them, not after a whole batch.
func (c *copyCheck) stat(ctx context.Context, p *pool, arts []copyAsk, thin bool) map[string]*copyNo {
	var ids []string
	decides := make(map[string]bool, len(arts)) // a "no" from p may end the check
	for _, q := range arts {
		if _, dup := decides[q.l.id]; !dup {
			ids = append(ids, q.l.id)
		}
		q.l.no[p] = &copyNo{}
		decides[q.l.id] = decides[q.l.id] || c.served[p] < copyDenialsServed && c.may(q.a)
		delete(q.l.no, p)
	}
	answers := make(map[string]*copyNo, len(ids))
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		stop bool
	)
	next := func(n int) []string {
		mu.Lock()
		defer mu.Unlock()
		if stop || len(ids) == 0 || c.halted(ctx) {
			return nil
		}
		if c.single[p] {
			n = 1
		}
		n = min(n, len(ids), statDepth(core.PriorityPrefetch, p.statLimiter.limit(), false))
		batch := ids[:n:n]
		ids = ids[n:]
		return batch
	}
	for range min(c.conns(p), len(ids)) {
		wg.Go(func() {
			n := prefetchStatPipelineLimit
			if thin {
				n = 1
			}
			for batch := next(n); batch != nil; batch = next(prefetchStatPipelineLimit) {
				got, conn, err := p.copyStat(ctx, batch)
				no := &copyNo{at: time.Now(), conn: conn}
				mu.Lock()
				for id, present := range got {
					if answers[id] = nil; !present {
						answers[id] = no
						stop = stop || decides[id]
					}
				}
				switch {
				case err == nil, errors.Is(err, errRetryStatSequential):
					c.single[p] = c.single[p] || err != nil
					ids = append(slices.DeleteFunc(batch, func(id string) bool { _, ok := got[id]; return ok }), ids...)
				default:
					stop = true
					c.fail(p, err)
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return answers
}

// confirm checks p's claims to have arts by reading bodies: every one if all
// is set, otherwise until enough in a row held.
func (c *copyCheck) confirm(ctx context.Context, p *pool, arts []copyAsk, all bool) {
	for len(arts) > 0 && !c.down[p] && !c.halted(ctx) {
		n := min(c.conns(p), len(arts))
		if !all && c.held[p] >= copyClaimsHeld {
			n = 1
			mid := len(arts) / 2
			arts[0], arts[mid] = arts[mid], arts[0]
		}
		batch := arts[:n]
		arts = arts[n:]
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i, q := range batch {
			wg.Go(func() { errs[i] = c.read(ctx, p, q.l.id, q.a.groups, nil) })
		}
		wg.Wait()
		for i, q := range batch {
			switch err := errs[i]; {
			case err == nil:
				c.found(q.a)
				c.held[p]++
			case meaningOf(err) != saysNothing:
				c.refused(q.l, p, copyNo{proven: true, broken: meaningOf(err) == saysDamaged})
				c.caught(p)
			default:
				c.fail(p, err)
			}
		}
		// Nothing more is read once an article may decide the check.
		if slices.ContainsFunc(batch, func(q copyAsk) bool { return c.may(q.a) }) {
			return
		}
		if !all && !c.down[p] && c.held[p] >= copyClaimsHeld {
			c.trust(p, arts)
			return
		}
	}
}

// conns is how many connections the check uses on p, one spared for playback.
func (c *copyCheck) conns(p *pool) int {
	return max(1, min(copyCheckConns, p.target()-1, p.sem.stats().PrefetchMax))
}

// copyCheckKey marks the requests of a copy check, see copyRequest.
type copyCheckKey struct{}

// copyRequest reports whether a request belongs to a copy check. It gets one
// try, plus one when a used connection turns out closed, and its timeouts and
// lost connections do not count against the provider.
func copyRequest(ctx context.Context) bool { return ctx.Value(copyCheckKey{}) != nil }

// copyStat sends one bundle of STATs and returns the answers, which may be
// fewer, and the connection. errRetryStatSequential: the connection took the
// bundle and stalled or dropped; the answers before that stand. Unlike
// statMany it records nothing playback reads, and playback may interrupt it
// like any other command of a check.
func (p *pool) copyStat(ctx context.Context, ids []string) (got map[string]bool, conn *Conn, err error) {
	err = p.withConn(ctx, core.PriorityPrefetch, false, 2, func(ctx context.Context, c *Conn) (err error) {
		n := len(ids)
		if c.recoveryProbe != 0 {
			n = 1 // no pipeline on an unproven connection
		}
		conn = c
		reused := c.uses > 1 || !c.idleSince.IsZero()
		got, err = c.StatMany(ctx, ids[:n])
		if err == nil {
			p.noteMissTime(got, c.lastRTT)
		} else if n > 1 && ctx.Err() == nil && isStatPipelineStallOrDrop(err) &&
			(len(got) > 0 || !reused || isTimeoutError(err)) {
			return errors.Join(errRetryStatSequential, err)
		}
		return err
	})
	return got, conn, err
}

// copyAvoidKey names the connection a second look should not use again, if
// the pool has another one idle.
type copyAvoidKey struct{}

// read reads the start of an article's body, recording nothing playback reads
// (see checkBodyHeader). A start it cannot make out is read again whole, with
// the decoder playback uses: ErrCorrupt then means playback cannot read it
// either.
func (c *copyCheck) read(ctx context.Context, p *pool, id string, groups []string, avoid *Conn) error {
	if avoid != nil {
		ctx = context.WithValue(ctx, copyAvoidKey{}, avoid)
	}
	body := func(read func(ctx context.Context, conn *Conn) error) error {
		return p.withConn(ctx, core.PriorityPrefetch, false, 2, func(ctx context.Context, conn *Conn) error {
			if p.o.UseGroup && len(groups) > 0 && !slices.Contains(groups, conn.CurrentGroup()) {
				if c.halted(ctx) {
					return errPlaybackCheckDeferred
				}
				// A "no" to the group says nothing about the article.
				if err := conn.Group(ctx, groups[0]); err != nil && !errors.Is(err, ErrNoSuchGroup) && !errors.Is(err, ErrNoSuchArticle) {
					return err
				}
			}
			return p.readCheckBody(ctx, conn, func() error { return read(ctx, conn) })
		})
	}
	err := body(func(ctx context.Context, conn *Conn) error {
		reader, err := conn.Body(ctx, id)
		if err != nil {
			return err
		}
		return probeBodyHeader(conn, reader, p.o.MaxArticleSize, core.ArticlePart{}, false)
	})
	if !errors.Is(err, ErrCorrupt) {
		return err
	}
	if c.halted(ctx) {
		return errPlaybackCheckDeferred
	}
	return body(func(ctx context.Context, conn *Conn) error {
		_, err := conn.BodyDecode(ctx, id, &yenc.DecodeOptions{MaxSize: p.o.MaxArticleSize})
		return err
	})
}

func (p *pool) noteMissTime(answers map[string]bool, took time.Duration) {
	misses := 0
	for _, present := range answers {
		if !present {
			misses++
		}
	}
	if misses == 0 {
		return
	}
	p.latMu.Lock()
	p.missing.add(max(took/time.Duration(misses), 1))
	p.latMu.Unlock()
}

// missTime is how long one missing article takes here, 0 until timed.
func (p *pool) missTime() time.Duration {
	p.latMu.Lock()
	defer p.latMu.Unlock()
	return time.Duration(p.missing.v)
}

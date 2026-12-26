package newznab

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// sourceRequests counts what one Keep search is charged at one source.
type sourceRequests struct {
	charged atomic.Int32
	limit   int32       // 0 for none
	known   atomic.Bool // answered from what an earlier search left

	mu    sync.Mutex
	again time.Time // the first known time one that was refused can be sent
	near  bool      // one was refused only to keep the pace, and its turn is near
	named bool      // the source said that one can be sent at another time
}

type sourceRequestsKey struct{}

func requestsOf(ctx context.Context) *sourceRequests {
	r, _ := ctx.Value(sourceRequestsKey{}).(*sourceRequests)
	return r
}

// RequestsSpent reports whether a search with core.WithFewRequests has been
// charged all it may at this source. A backend asks before each request and
// ends with what it has: that is its whole answer.
func RequestsSpent(ctx context.Context) bool {
	r := requestsOf(ctx)
	return r != nil && r.limit > 0 && r.charged.Load() >= r.limit
}

// Search implements core.Indexer. It counts what a Keep search is charged and
// records whether this source answered it (core.WithSourceAnswers).
func (c *Client) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	if !keepFlight(ctx) {
		return c.search(ctx, req)
	}
	asked := &sourceRequests{}
	if core.FewRequests(ctx) {
		asked.limit = 2
		if cfg := c.Config(); cfg.IsAddon() || cfg.IsStremio() {
			asked.limit = 1
		}
	}
	ctx, missed := core.WithSearchCoverage(context.WithValue(ctx, sourceRequestsKey{}, asked))
	list := core.ListSearch(ctx) && asked.limit == 0 && c.hosts != nil
	if list {
		started := time.Now()
		err := c.hosts.pacer(c.fewPace()).waitList(ctx)
		if noteLocalWait(ctx, time.Since(started)); err != nil {
			return nil, err
		}
	}
	rows, err := c.search(ctx, req)
	asked.refused(ctx, err, c.now())
	if asked.charged.Load() > 0 && c.hosts != nil {
		if p := c.hosts.pacer(c.fewPace()); asked.limit > 0 {
			p.noteFew()
		} else if list {
			p.noteList()
		}
	}
	how, until, kinds := asked.part(rows, err, missed)
	near := false
	if err != nil || missed.Incomplete() {
		until, near = asked.missing(until)
		if how != core.SourceRefused {
			core.NoteSourceMissing(ctx, sourceOf(c.Config(), c.indexerID()))
		}
	}
	if asked.named && !until.IsZero() {
		core.NoteSourceNamed(ctx, how, until, kinds...)
	} else {
		core.NoteSourceAnswer(ctx, how, until, kinds...)
	}
	if near {
		core.NoteSourceNear(ctx)
	}
	return rows, err
}

// turnNear is how near the turn of an indexer is that is worth waiting for, and turnSoon
// how soon one is asked again that is busy with another request of Ether's: that does not
// say when.
const (
	turnNear = time.Minute
	turnSoon = 30 * time.Second
)

// noteRefused records on ctx's Keep search when a request of it can be sent that was
// refused with err. The search can go on, or end with what it has, and forget that one.
func (c *Client) noteRefused(ctx context.Context, err error) {
	if r := requestsOf(ctx); r != nil {
		r.refused(ctx, err, c.now())
	}
}

func (r *sourceRequests) refused(ctx context.Context, err error, now time.Time) {
	var share *core.KeepShareError
	var gap *searchGapError
	var at time.Time
	near := false
	var cooldown *core.SourceCooldownError
	named := errors.As(err, &cooldown) && cooldown.Named
	switch retry := core.SourceRetryAt(err); {
	case err == nil:
		return
	case errors.As(err, &share):
		at = share.Until
	case errors.As(err, &gap):
		at = gap.until
	case !retry.IsZero():
		at = retry
	case errors.Is(err, core.ErrIndexerHostBusy) && ctx.Err() == nil: // else its time ran out
		turn, known := PacedRetryAfter(err)
		if !known {
			turn = turnSoon
		}
		at, near = now.Add(turn), turn <= turnNear
	default:
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.near, r.named = r.near || near, r.named || named
	if r.again.IsZero() || at.Before(r.again) {
		r.again = at
	}
}

// missing is the first known time that what is missing can be asked for, of until and of
// what was refused (refused).
func (r *sourceRequests) missing(until time.Time) (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if until.IsZero() || !r.again.IsZero() && r.again.Before(until) {
		until = r.again
	}
	return until, r.near
}

// part is how the source took part in the search that ended with rows and err
// and missed what missed says. Only one that was asked nothing was held or
// refused: a request that finds a site signed out is a try without an answer.
func (r *sourceRequests) part(rows []core.Release, err error, missed *core.SearchCoverage) (how core.SourceAnswer, until time.Time, kinds []string) {
	charged := r.charged.Load() > 0
	if err != nil {
		// The error says what the fleet makes of it (noteSearchMiss).
		var ctx context.Context
		ctx, missed = core.WithSearchCoverage(core.WithKeptBackground(context.Background()))
		noteSearchMiss(ctx, err)
	}
	kinds = missed.KeepCoverage()
	until, held := missed.KeepGapUntil()
	held = held || errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, ErrIndexerPaused) || errors.Is(err, core.ErrIndexerHostBusy)
	switch {
	case err == nil && (len(rows) > 0 || !missed.Incomplete() && (charged || r.known.Load())):
		return core.SourceAnswered, time.Time{}, kinds
	case charged:
		return core.SourceFailed, time.Time{}, kinds
	case missed.KeepPolicyOnly():
		return core.SourceRefused, time.Time{}, kinds
	case held:
		return core.SourceHeld, until, kinds
	case missed.Incomplete():
		return core.SourceFailed, time.Time{}, kinds
	}
	return core.SourceUnused, time.Time{}, nil
}

// withSourcePart has the search of one source record its part apart, until done
// adds it to ctx's record. One that ended with an error before it came to the
// source, as when its time ran out, is a source that did not answer.
func withSourcePart(ctx context.Context, of core.IndexerSource) (source context.Context, done func(error)) {
	source, part := core.WithSourceAnswers(ctx)
	return source, func(err error) {
		if err != nil && !part.Noted() {
			core.NoteSourceAnswer(source, core.SourceFailed, time.Time{})
			core.NoteSourceMissing(source, of)
		}
		core.NoteSourcePart(ctx, of, part)
	}
}

// noteKnown records that the search was answered without a request of its own.
func noteKnown(ctx context.Context) {
	if r := requestsOf(ctx); r != nil {
		r.known.Store(true)
	}
}

// countRequest counts a charged search request, until finish says that it was
// not sent. Capabilities are not the search's.
func countRequest(ctx context.Context, kind string, finish func(bool) error) func(bool) error {
	r := requestsOf(ctx)
	if _, _, caps := capsRequest(ctx); r == nil || caps || kind != "hit" {
		return finish
	}
	r.charged.Add(1)
	return func(sent bool) error {
		if !sent {
			r.charged.Add(-1)
		}
		return finish(sent)
	}
}

// fewKey sets what a search with few requests found apart from what a full
// one finds. It reads that first, and never leaves its own in its place.
const fewKey = "|few"

// listKey sets a request for a list of titles, or for one that only lists want
// (core.WithListSearch), apart from the same one that is under way for somebody else, empty
// for none: its share is smaller, so another must not get its refusal. What it found is
// anybody's.
func listKey(ctx context.Context) string {
	switch {
	case core.SlowList(ctx):
		return "|slow"
	case core.ListSearch(ctx):
		return "|list"
	}
	return ""
}

// fewAttempts are the first query by ID and the plain query by the main title,
// of attempts in their usual order.
func fewAttempts(attempts []url.Values) []url.Values {
	var out []url.Values
	first := func(is func(url.Values) bool) bool {
		i := slices.IndexFunc(attempts, is)
		if i >= 0 {
			out = append(out, attempts[i])
		}
		return i >= 0
	}
	first(func(v url.Values) bool { return v.Get("q") == "" })
	if !first(func(v url.Values) bool { return v.Get("q") != "" && v.Get("t") == "search" }) {
		first(func(v url.Values) bool { return v.Get("q") != "" })
	}
	return out
}

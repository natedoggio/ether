package keep

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// addStats are Keep's add measures on this node since it started: presses,
// and per provider kind the adds that left and the adds that missed. Each
// fact is counted in one place, after its commit, and nothing waits on
// them:
//   - a press is a job created (AddJob): every Keep, Retry, Search or pick
//     starts exactly one;
//   - an add is a dispatch charged, a miss a charged dispatch closed with
//     no bind (both in SettleDispatch, the one place a dispatch is charged
//     or closed).
//
// Waits and refusals that sent nothing are neither.
type addStats struct {
	mu      sync.Mutex
	presses int64
	kinds   map[string]*AddCount
}

// AddCount is one provider kind's adds and misses.
type AddCount struct {
	Adds   int64 `json:"adds"`
	Misses int64 `json:"misses"`
}

// AddStatus is Keep's add measures on this node since it started.
type AddStatus struct {
	Presses   int64               `json:"presses"`
	Providers map[string]AddCount `json:"providers"`
}

func (a *addStats) pressed(n int) {
	if a == nil || n == 0 {
		return
	}
	a.mu.Lock()
	a.presses += int64(n)
	a.mu.Unlock()
}

func (a *addStats) settled(kind string, add, miss bool) {
	if a == nil || !add && !miss {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.kinds == nil {
		a.kinds = map[string]*AddCount{}
	}
	c := a.kinds[kind]
	if c == nil {
		c = &AddCount{}
		a.kinds[kind] = c
	}
	if add {
		c.Adds++
	}
	if miss {
		c.Misses++
	}
}

// AddStatus reports Keep's add measures on this node since it started.
func (s *Store) AddStatus() AddStatus {
	out := AddStatus{Providers: map[string]AddCount{}}
	a := s.adds
	if a == nil {
		return out
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out.Presses = a.presses
	for kind, c := range a.kinds {
		out.Providers[kind] = *c
	}
	return out
}

// measures are the add measures one transaction made, counted once it
// commits (addStats.apply): presses and settled dispatches.
type measures struct {
	presses int
	settled []settledFact
	// replaced are the copies that got a better one in their place (replaced.go).
	replaced []Displaced
}

// measured hands on what a transaction measured, after its commit.
func (s *Store) measured(m measures) {
	s.adds.apply(m)
	s.changes.replaced.add(m.replaced)
}

type settledFact struct {
	kind      string
	add, miss bool
}

func (a *addStats) apply(m measures) {
	a.pressed(m.presses)
	for _, f := range m.settled {
		a.settled(f.kind, f.add, f.miss)
	}
}

// measure records a measure made in tx, counted once tx commits: with the
// transaction's evidence when Store.tx owns it (applied after its commit),
// else on the caller's view (WithTx) until its Changed. Every transaction
// is one or the other.
func (s *Store) measure(tx *sql.Tx, record func(*measures)) {
	h := s.changes
	h.mu.Lock()
	p := h.owned[tx]
	if p != nil {
		record(&p.measures)
	}
	h.mu.Unlock()
	if p == nil && s.caller != nil {
		record(&s.caller.measures)
	}
}

// pressed sees to a job that is a person's from tx on, made or taken over from a
// season (AddJob, takeOver): it is counted, and what the season of its episode
// decided before is over.
func (s *Store) pressed(ctx context.Context, tx *sql.Tx, keep int64, title core.RatingKey, at time.Time) error {
	s.measure(tx, func(m *measures) { m.presses++ })
	return s.WithTx(tx).seasonTaken(ctx, keep, title, at)
}

// settledIn counts a dispatch settled in tx: charged (an add) and closed
// after a charge with no bind (a miss).
func (s *Store) settledIn(tx *sql.Tx, kind string, add, miss bool) {
	s.measure(tx, func(m *measures) { m.settled = append(m.settled, settledFact{kind, add, miss}) })
}

// committedMeasures is what the owned transaction tx measured.
func (h *changeHook) committedMeasures(tx *sql.Tx) measures {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.owned[tx]; p != nil {
		return p.measures
	}
	return measures{}
}

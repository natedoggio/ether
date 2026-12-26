package runner

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Round is one search that was made for a title: its sources were asked in the step of one
// version, for all others as well that were to be searched for then. Each of these has one turn
// right after, in which it goes by the answer (Join). A search for a title in one version is a
// round with no others.
type Round struct {
	// Versions are the jobs of the others, as they were when it began. One that is another by
	// now, for its version was changed, taken away or pressed for, is out of it, and has a turn
	// of its own.
	Versions []keep.Job
	// Read is the answer, for whichever of these versions (core.KeepAnswer.Read).
	Read func(ctx context.Context, t *core.Title, as core.KeepAsker) (core.KeepReview, error)

	title       core.RatingKey
	at          time.Time
	came, waits bool // something came of it, and a version waits for an account after it
}

// Searcher is a step that can do without a search.
type Searcher interface {
	Step
	// Join is the turn of another version of the title in the round of. It goes by the answer
	// of that alone: it has nobody to ask.
	Join(ctx context.Context, j keep.Job, of *Round) Result
	// Rest is a turn that makes no search before that time. If it would make one the job looks
	// again then (LooksAt).
	Rest(ctx context.Context, j keep.Job, until time.Time) Result
}

// LooksAt is what becomes of a job whose title is not searched for before that time. It keeps
// its place, and has none in the line of its account until then.
func LooksAt(j keep.Job, until time.Time) Result {
	r := Result{Verdict: Retry, Err: &core.SourceCooldownError{Until: until, Cause: core.ErrWaitingForSlot}, Rests: true}
	if j.WaitsForAccount() {
		r.WaitProviderID, r.WaitAccountFP = j.WaitProviderID, j.WaitAccountFP
	}
	return r
}

// Join is the turn of j in the round. A step that is no Searcher makes no rounds.
func (r *Round) Join(ctx context.Context, s Step, j keep.Job) Result {
	of, ok := s.(Searcher)
	if !ok {
		return LooksAt(j, r.at.Add(vainFor))
	}
	out := of.Join(ctx, j, r)
	r.heard(out)
	return out
}

// heard notes what became of a turn: something came of the search if an add was sent, a copy was
// found or an NZB was tried. One that was refused a release goes on at once with what is left.
func (r *Round) heard(of Result) {
	sent := of.Settle != nil && of.Settle.Receipt.Outcome != keep.ReceiptUnsent
	r.came = r.came || sent || of.Tried || of.Verdict == Matched
	r.waits = r.waits || !of.Rests && of.Verdict != Refused && of.WaitAccountFP != ""
}

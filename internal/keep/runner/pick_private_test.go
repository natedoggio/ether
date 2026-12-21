package runner

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// A pick seen private once in a claim is stored private when the claim
// ends, whichever result the runner finally writes: the step's own, or
// the retry it writes in place of a publication or settlement that rolled
// back.
func TestPickPrivateAcrossRetries(t *testing.T) {
	stale := func(context.Context, *keep.Store, keep.Job) error { return keep.ErrStale }
	for _, tc := range []struct {
		name   string
		result Result
	}{
		{"written as returned", Result{Verdict: Retry}},
		{"publication rolled back", Result{Verdict: Matched, Publish: stale}},
		{"settlement of a missing add", Result{Verdict: Downloading, Settle: &keep.Settlement{DispatchID: "gone"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := testStore(store.OpenTest(t))
			w := worker{store: s, node: "local"}
			j := seed(t, s)
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pick
			j = must(s.UpdateJob(ctx, j))
			j = must(w.advance(ctx, j, claim, Result{}))
			r := tc.result
			r.PickPrivate = true
			err := w.run(ctx, j, stepFunc(func(context.Context, keep.Job) Result { return r }), nil, nil)
			if err != nil && !errors.Is(err, keep.ErrStale) && !errors.Is(err, keep.ErrNotFound) {
				t.Fatal(err)
			}
			got := must(s.Job(ctx, j.ID))
			var p struct {
				Private bool `json:"private"`
			}
			if json.Unmarshal([]byte(got.ResumeRelease), &p) != nil || !p.Private || got.Reason != keep.ReasonPicked || got.OwnerNode != "" {
				t.Fatalf("after the claim: %+v", got)
			}
		})
	}
}

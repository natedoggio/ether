package match

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Whose add leaves the free download place of an account to others: what a person asked for
// takes it, and what the server does by itself does not.
func TestUnattended(t *testing.T) {
	s, _ := execution(t)
	ctx := t.Context()
	kept := func(id int64) keep.Keep {
		return must(s.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(id)}, keep.Reason{Reason: keep.ReasonOwner, Source: "1"}))
	}
	person, list, both := kept(501), kept(502), kept(503)
	for _, k := range []keep.Keep{list, both} { // only a list's own turn writes this reason
		must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, k.ID))
	}
	must(s.Store.Add(ctx, keep.Keep{TitleKey: both.TitleKey}, keep.Reason{Reason: keep.ReasonRequest, Source: "2"}))
	p := s.NewPass().(*pass)
	for _, tc := range []struct {
		name string
		keep int64
		job  keep.Job
		want bool
	}{
		{"kept by a person", person.ID, keep.Job{Kind: keep.JobAdd, Batch: "b"}, false},
		{"searched by a person", person.ID, keep.Job{Kind: keep.JobRetry, Batch: "b"}, false},
		{"kept by a list", list.ID, keep.Job{Kind: keep.JobAdd, Batch: "b"}, true},
		{"kept by a list and searched by a person", list.ID, keep.Job{Kind: keep.JobRetry, Batch: "b"}, false},
		{"kept by a list and asked for", both.ID, keep.Job{Kind: keep.JobAdd, Batch: "b"}, false},
		{"put back", person.ID, keep.Job{Kind: keep.JobPutBack}, true},
		{"the season loop", person.ID, keep.Job{Kind: keep.JobSeason}, true},
		{"an upgrade", person.ID, keep.Job{Kind: keep.JobUpgrade}, true},
		{"an upgrade that a person pressed for", list.ID, keep.Job{Kind: keep.JobUpgrade, Batch: "b"}, false},
	} {
		tc.job.KeepID = tc.keep
		if got := must(p.unattended(ctx, tc.job)); got != tc.want {
			t.Errorf("%s: %t", tc.name, got)
		}
	}
}

// The add of a list's title says so, and that of a person's title does not.
func TestUnattendedAdd(t *testing.T) {
	for _, list := range []bool{false, true} {
		s, j := execution(t)
		if list {
			must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, j.KeepID))
		}
		var adds []bool
		s.Add = func(_ context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			adds = append(adds, q.Unattended)
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrWaitingForSlot
		}
		s.NewPass().Run(t.Context(), j)
		if len(adds) != 1 || adds[0] != list {
			t.Errorf("wanted by a list only %t: nobody waits for the adds %t", list, adds)
		}
	}
}

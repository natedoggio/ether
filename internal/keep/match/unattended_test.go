package match

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// Whose add leaves the free download place of an account to others: what a person asked for
// takes it, and what the server does by itself does not.
func TestUnattended(t *testing.T) {
	s, _ := execution(t)
	ctx := t.Context()
	kept := func(id int64) keep.Keep {
		return must(s.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(id)}, keep.Reason{Reason: keep.ReasonOwner, Source: "1"}))
	}
	person, list, both, asked := kept(501), kept(502), kept(503), kept(504)
	for _, k := range []keep.Keep{list, both} { // only a list's own turn writes this reason
		must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, k.ID))
	}
	must(s.Store.Add(ctx, keep.Keep{TitleKey: both.TitleKey}, keep.Reason{Reason: keep.ReasonRequest, Source: "2"}))
	must(s.Store.Add(ctx, keep.Keep{TitleKey: asked.TitleKey}, keep.Reason{Reason: keep.ReasonRequest, Source: "2"}))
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
		{"came with an import", person.ID, keep.Job{Kind: keep.JobAdd, Batch: "import-b"}, true},
		{"came with an import and asked for", asked.ID, keep.Job{Kind: keep.JobAdd, Batch: "import-b"}, false},
		{"came with an import and pressed", person.ID, keep.Job{Kind: keep.JobRetry, Batch: "b"}, false},
		{"picked", list.ID, keep.Job{Kind: keep.JobRetry, Batch: "b", Reason: keep.ReasonPicked}, false},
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

// A title that waits for a download place is not searched for each time somebody looks for
// one: with its first look, once a day, and when an account that may take it has a place.
// What a person waits for goes on as before.
func TestNoSearchForWantOfAPlace(t *testing.T) {
	const none, often = 10 * time.Minute, 145
	for _, tc := range []struct {
		name     string
		person   bool
		imported bool
		accounts []string
		free     string // this account says that it has a place
		set      string // of the job, after its first look
		usenet   bool
		cached   bool // the server takes only what is cached
		searches int  // in a day
	}{
		{name: "of a list", accounts: []string{"one"}, searches: 1},
		{name: "of an import", person: true, imported: true, accounts: []string{"one"}, searches: 1},
		{name: "beside Usenet", accounts: []string{"one"}, usenet: true, searches: 1},
		{name: "two accounts", accounts: []string{"one", "two"}, searches: 1},
		{name: "one has a place", accounts: []string{"one", "two"}, free: "two", searches: often},
		{name: "on which it failed", accounts: []string{"one", "two"}, free: "two", set: `attempts='[{"release_id":"x","outcome":"failed","account":"two user"}]'`, searches: 1},
		{name: "only what is cached", accounts: []string{"one"}, cached: true, searches: often},
		{name: "somebody waits for it", person: true, accounts: []string{"one"}, searches: often},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			ctx, db := t.Context(), dbOf(s.Store)
			if !tc.person {
				must(db.ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, j.KeepID))
			}
			if tc.imported {
				must(db.ExecContext(ctx, `UPDATE keep_jobs SET batch='import-b' WHERE id=?`, j.ID))
			}
			if tc.usenet {
				usenet(t, &s, nil)
			}
			h := newHousehold(t, &s, tc.accounts...)
			s.Download = func() bool { return !tc.cached }
			searches := 0
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
				searches++
				return rankedRows(1), nil
			}
			s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(h.now.Add(none), core.ErrWaitingForSlot)
			}
			s.Place = func(_ context.Context, id string) time.Time {
				if id == tc.free {
					return time.Time{}
				}
				return h.now.Add(none)
			}
			look := func() {
				j = must(s.Store.Job(ctx, j.ID))
				j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "node", h.now.Add(time.Hour)
				j = must(s.Store.UpdateJob(ctx, j))
				r := s.NewPass().Run(ctx, j)
				must(s.Store.Advance(ctx, j, "node", 0, func(tx *keep.Store, j keep.Job, now time.Time, _ bool) (keep.Job, error) {
					next, err := runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now)
					if err != nil {
						return next, err
					}
					return next, tx.RecordStep(ctx, j, next, runner.SearchSaid(next, r), now)
				}))
				j = must(s.Store.Job(ctx, j.ID))
				if j.Outcome != keep.JobWaiting || j.Reason != keep.ReasonWaitingForSlot || !j.WaitingSince.Equal(executionTime) {
					t.Fatalf("at %s: %+v", h.now.Sub(executionTime), j)
				}
				h.now = j.WaitUntil
			}
			look()
			if tc.set != "" {
				must(db.ExecContext(ctx, `UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, j.ID))
			}
			for h.now.Before(executionTime.Add(24 * time.Hour)) {
				look()
			}
			if searches < tc.searches-2 || searches > tc.searches {
				t.Errorf("%d searches in a day, want %d", searches, tc.searches)
			}
			before := searches
			if look(); searches != before+1 {
				t.Errorf("after a day %d more searches", searches-before)
			}
		})
	}
}

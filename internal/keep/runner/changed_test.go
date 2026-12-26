package runner

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A title that waits for its copy is looked for by the profile that it has now, whatever its
// job was at when that changed, and at once: the job begins anew. A pick stays one. What nobody
// wants any more, or has its copy, ends.
func TestJobAfterAnotherProfile(t *testing.T) {
	const day = 24 * time.Hour
	waits := func(until time.Duration, r Result) func(*harness) Result {
		return func(h *harness) Result {
			r.Err = &core.SourceCooldownError{Until: h.now().Add(until), Cause: core.ErrSourceUnavailable}
			return r
		}
	}
	for _, tc := range []struct {
		name  string
		first func(*harness) Result // of the step before the change; nil: the change comes in the middle of it
		pick  bool
		copy  bool // the title had one when the job was made
		gone  bool // nobody wants the title when the job is looked at
		bound bool // or it has got a copy by then
	}{
		{name: "after a search that found nothing", first: func(*harness) Result { return Result{Verdict: NoRelease} }},
		{name: "while it waits for an account", first: waits(day, Result{Verdict: Retry, WaitAccountFP: "a", WaitProviderID: "p"})},
		{name: "while it waits for a source", first: waits(day, Result{Verdict: Retry})},
		{name: "in the middle of a step"},
		{name: "of a pick", pick: true, first: waits(day, Result{Verdict: Retry})},
		{name: "of a pick beside a copy", pick: true, copy: true, first: waits(day, Result{Verdict: Retry})},
		{name: "and nobody wants it", first: waits(day, Result{Verdict: Retry}), gone: true},
		{name: "and it has a copy", first: waits(day, Result{Verdict: Retry}), bound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			key := core.MovieKey(1)
			k := must(h.s.Add(ctx, keep.Keep{TitleKey: key, Profile: "HD"}, reason))
			bind := func() {
				hold := must(h.s.PutHold(ctx, keep.Hold{Protocol: "torrent", ContentKey: "other"}))
				b := must(h.view.Bindings(ctx, k.ID))[0]
				b.HoldID, b.BoundBy = hold.ID, keep.BoundByDelivery
				check(t, h.s.Bind(ctx, b))
			}
			if tc.copy {
				bind()
			}
			first := keep.Job{KeepID: k.ID, Kind: keep.JobAdd}
			if tc.pick {
				first.Reason, first.ResumeRelease = keep.ReasonPicked, pick
			}
			j := must(h.s.AddJob(ctx, first))
			change := func() {
				check(t, keep.Service{Store: h.s}.SetVersions(ctx, keep.Principal{ID: 1, Owner: true}, key, []keep.Version{{ID: keep.AutoSlot, Profile: "4K"}}, nil))
			}
			var looks []keep.Job
			var profiles []string
			h.step = func(ctx context.Context, j keep.Job) Result {
				looks = append(looks, j)
				profiles = append(profiles, must(h.view.Get(ctx, j.KeepID)).Profile)
				switch {
				case len(looks) > 1:
					return waits(day, Result{Verdict: Retry})(h)
				case tc.first == nil:
					change()
					<-ctx.Done()
					return Result{Err: ctx.Err()}
				}
				r := tc.first(h)
				r.Attempts = []keep.Attempt{{ReleaseID: "old", Outcome: "refused"}}
				return r
			}
			h.start()
			h.settle()
			if tc.bound {
				bind()
				h.settle() // else the sleep after this could be taken for the one after the change
			}
			switch {
			case tc.gone: // its first row stands for no version any more
				must(h.db.ExecContext(ctx, `UPDATE keep_titles SET has_version=0,profile='4K',revision=revision+1`))
				must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0,revision=revision+1`))
				h.s.Changed(ctx)
				h.settle()
			case tc.first != nil:
				change()
				h.settle()
			}
			h.stop()
			open := 0
			for _, now := range must(h.view.Jobs(ctx, k.ID)) {
				switch now.Status {
				case keep.JobParked, keep.JobQueued, keep.JobRunning:
					open++
					if now.ID == j.ID || now.KeepRevision != must(h.view.Get(ctx, k.ID)).Revision {
						t.Errorf("it goes on with %+v", now)
					}
				}
			}
			if tc.gone || tc.bound {
				if open != 0 || len(looks) != 1 {
					t.Errorf("%d open jobs after %d looks", open, len(looks))
				}
				return
			}
			if open != 1 || len(looks) != 2 {
				t.Fatalf("%d open jobs after %d looks", open, len(looks))
			}
			if again := looks[1]; profiles[1] != "4K" || len(again.Attempts) != 0 || again.Adds != 0 || (again.Reason == keep.ReasonPicked) != tc.pick || tc.pick && again.ResumeRelease != pick || !tc.pick && again.ResumeRelease != "" {
				t.Errorf("it is looked for by %s, with %+v", profiles[1], again)
			}
		})
	}
}

// An edit of the household has all titles that wait looked for anew at once. What somebody presses
// for meanwhile has its turn before the rest of them.
func TestPressBeforeAnotherProfile(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	service, me := keep.Service{Store: h.s}, keep.Principal{ID: 1, Owner: true}
	press := func(n int64) {
		k := must(h.s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(n), Profile: "HD"}, reason))
		must(h.s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "pressed"}))
	}
	edited := false
	var order []int64
	h.step = func(ctx context.Context, j keep.Job) Result {
		switch n := j.TitleKey.TMDB(); {
		case n == 8: // all in the time of one step
			for n := range int64(5) {
				check(t, service.SetVersions(ctx, me, core.MovieKey(n+1), []keep.Version{{ID: keep.AutoSlot, Profile: "4K"}}, nil))
			}
			edited = true
		case edited:
			if order = append(order, n); len(order) == 2 {
				press(9)
			}
		}
		return Result{Verdict: NoRelease}
	}
	for n := range int64(5) {
		press(n + 1)
	}
	h.start()
	h.settle()
	press(8)
	h.settle()
	h.stop()
	if want := []int64{1, 2, 9, 3, 4, 5}; !slices.Equal(order, want) {
		t.Errorf("the turns are of %v, want %v", order, want)
	}
}

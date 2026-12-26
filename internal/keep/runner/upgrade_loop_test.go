package runner_test

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

type stepFunc func(context.Context, keep.Job) runner.Result

func (f stepFunc) Run(ctx context.Context, j keep.Job) runner.Result { return f(ctx, j) }

// The leader's own loop takes an upgrade that nobody pressed for once, and then sleeps
// until that has something to do, if it has: whether it is over, an add of it is on its
// way, no account answers, or the title may not have it any more.
func TestUpgradeNobodyPressedForInTheLoop(t *testing.T) {
	later := func(why error) error {
		return &core.SourceCooldownError{Until: time.Now().Add(100 * 365 * 24 * time.Hour), Cause: why}
	}
	for _, tc := range []struct {
		name   string
		chosen bool // the copy, by a person
		result runner.Result
		status keep.JobStatus
		steps  int
		sleeps bool // until a time
	}{
		{"nothing serves", false, runner.Result{Verdict: runner.Exhausted}, keep.JobFailed, 1, false},
		{"its add goes on", false, runner.Result{Verdict: runner.Downloading}, keep.JobParked, 1, true},
		{"no account answers", false, runner.Result{Verdict: runner.AccountUnreadable}, keep.JobParked, 1, true},
		{"its account is paused", false, runner.Result{Verdict: runner.Retry, Err: later(core.ErrDownloadPaused), Found: "x", WaitProviderID: "one", WaitAccountFP: "a"}, keep.JobParked, 1, true},
		{"its account has a pace", false, runner.Result{Verdict: runner.Retry, Err: later(core.ErrWaitingForSlot), Found: "x", WaitProviderID: "one", WaitAccountFP: "a", WaitNeed: keep.NeedAdd}, keep.JobParked, 1, true},
		{"a source is down", false, runner.Result{Verdict: runner.Retry, Err: later(core.ErrSourceUnavailable)}, keep.JobParked, 1, true},
		{"a person chose the copy", true, runner.Result{}, keep.JobCancelled, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, w := t.Context(), newPostsWorld(t, 1)
			w.store.IndexList(func() keep.ListAccounts {
				return keep.ListAccounts{Configured: map[string]string{keep.UsenetProvider: w.set}}
			})
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := w.db.ExecContext(ctx, q, args...); err != nil {
					t.Fatal(err)
				}
			}
			k, err := w.store.Find(ctx, core.MovieKey(1), keep.ScopeTitle, keep.AutoSlot)
			if err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			j, err := w.store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, ResumeRelease: `{"answer":[{"v":1,"release":"x","content":"c"}]}`})
			if err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE keep_jobs SET kind='upgrade',rank=1 WHERE id=?`, j.ID)
			if tc.chosen {
				exec(`UPDATE keep_bindings SET bound_by=? WHERE keep_id=?`, keep.BoundByPick, k.ID)
			}
			steps := 0
			wait := runner.SleepsAfter(ctx, runner.Runner{Store: w.store, Enabled: func() bool { return true }, AddsOn: func() bool { return true },
				Cluster: cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil),
				NewPass: func(*keep.Store) runner.Step {
					return stepFunc(func(_ context.Context, j keep.Job) runner.Result {
						if steps++; !j.Automatic() {
							t.Errorf("job %+v", j)
						}
						return tc.result
					})
				}}, func() time.Time { return w.now })
			got, err := w.store.Job(ctx, j.ID)
			if got.WaitAccountFP != tc.result.WaitAccountFP || !got.FlagAt.IsZero() || got.Status == keep.JobRunning || got.Status == keep.JobQueued {
				t.Errorf("the next cannot begin: %+v", got)
			}
			if err != nil || got.Status != tc.status || steps != tc.steps || (wait > 0) != tc.sleeps {
				t.Errorf("%d steps, sleeps %s, %v: %+v", steps, wait, err, got)
			}
		})
	}
}

package match

import (
	"context"
	"fmt"
	"github.com/braedonsaunders/ether/internal/vault"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

func TestAccountFullRetry(t *testing.T) {
	for _, tc := range []struct {
		name           string
		age, threshold time.Duration
		err            error
	}{
		{"storage", 0, 24 * time.Hour, debrid.ErrStoredLimit},
		{"recent", time.Hour, 6 * time.Hour, debrid.ErrDownloadLimit},
		{"boundary", 14 * 24 * time.Hour, 6 * time.Hour, core.ErrDownloadLimit},
		{"older", 14*24*time.Hour + time.Millisecond, 24 * time.Hour, core.ErrDownloadLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			now := executionTime
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			title := episode
			if tc.age > 0 {
				title.Released = now.Add(-tc.age)
			}
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &title, nil }
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(1), nil }
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, tc.err
			}
			for send, elapsed := range []time.Duration{0, tc.threshold - time.Millisecond, tc.threshold} {
				now = executionTime.Add(elapsed)
				j = leaseJob(t, s, j)
				j = settle(t, s, j, s.NewPass().Run(ctx, j))
				want := keep.JobWaiting
				if elapsed >= tc.threshold {
					want = keep.JobWaitedTooLong
				}
				if j.Adds != send+1 || terminal(j)["r000"] || j.Outcome != want || j.Status != keep.JobParked || !j.WaitUntil.Equal(now.Add(6*time.Hour)) || len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) != 0 {
					t.Fatalf("after %v: %+v", elapsed, j)
				}
			}
		})
	}
}

func TestSearchState(t *testing.T) {
	for _, tc := range []struct{ name, state string }{
		{"empty", "not-held/no-release"}, {"off", "not-held/adds-off"}, {"no accounts", "not-held/adds-off"},
		{"incomplete", "not-held/waiting"}, {"spent", "needs-you/nothing-added"},
		{"stopped", "needs-you/select-files"}, {"bad target", "needs-you/select-files"}, {"transport", "not-held/waiting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			j.ResumeRelease = Resume{Version: 1, Source: "old", Release: "stale"}.encode()
			s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
			}
			switch tc.name {
			case "no accounts":
				s.Inventories = func(context.Context) []debrid.KeepInventory { return nil }
			case "empty":
				s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return nil, nil }
			case "incomplete":
				s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
					return nil, core.ErrSourceUnavailable
				}
			case "spent":
				j.Attempts = []keep.Attempt{{ReleaseID: "r000", Outcome: "refused"}}
				s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(1), nil }
			}
			r := s.NewPass().Run(ctx, j)
			if tc.name == "stopped" || tc.name == "bad target" || tc.name == "transport" {
				d := keep.Dispatch{ProviderKind: "realdebrid", InstallID: s.InstallID}
				if tc.name == "bad target" {
					d.Target = "{"
				}
				s.ResumeSelection = func(context.Context, string, debrid.KeepResume) error {
					if tc.name == "transport" {
						return debrid.ErrTransport
					}
					return debrid.ErrBlockedFile
				}
				r = s.newPass().resume(ctx, j, d)
			}
			got := must(runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, executionTime))
			got.OwnerNode = j.OwnerNode
			got = must(s.Store.UpdateJob(ctx, got))
			if tc.name == "stopped" && got.SelectionStop != "no selectable file" || tc.name == "bad target" && got.SelectionStop != "invalid stored file target" || tc.name == "transport" && got.SelectionStop != "" {
				t.Fatal(got)
			}
			state := must(s.Store.Page(ctx, 0, 1, keep.Evidence{})).Keeps[0].Rows[0].State
			if state.String() != tc.state || tc.name == "empty" && got.ResumeRelease != "" || tc.name == "off" && got.ResumeRelease == "" {
				t.Fatalf("state %s, want %s, job %+v", state, tc.state, got)
			}
		})
	}
}

func TestAccountFullCap(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	j.Adds = keep.MaxAdds - 1
	j = must(s.Store.UpdateJob(ctx, j))
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
	}
	j = settle(t, s, j, s.NewPass().Run(ctx, j))
	if j.Adds != keep.MaxAdds || j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || !j.FlagAt.IsZero() || terminal(j)["r000"] {
		t.Fatal(j)
	}
}

func TestAccountWaitIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, provider, user string
		flagged, clear       bool
	}{
		{"swap before flag", "one", "other", false, true}, {"swap after flag", "one", "other", true, true},
		{"same", "one", "account", false, false}, {"rotate at floor", "one", "account", false, false},
		{"alias", "two", "other", true, false}, {"removed", "one", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			current := func() bool { return true }
			check(t, s.Store.RememberAccount(ctx, "one", "cred", "account", current))
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				if tc.name == "rotate at floor" {
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
				}
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, &core.SourceCooldownError{Until: executionTime.Add(48 * time.Hour), Cause: core.ErrDownloadLimit}
			}
			j = settle(t, s, j, s.NewPass().Run(ctx, j))
			delay := 48 * time.Hour
			if tc.name == "rotate at floor" {
				delay = 6 * time.Hour
			}
			if j.FlagAt.IsZero() || !j.WaitUntil.Equal(executionTime.Add(delay)) {
				t.Fatal(j)
			}
			if tc.flagged {
				s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return j.FlagAt, nil })
				must(s.Store.FlagAccountWaits(ctx, j.FlagAt))
			} else {
				s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.Add(time.Hour), nil })
			}
			before := must(s.Store.Job(ctx, j.ID))
			check(t, s.Store.PrepareAccountReads(ctx, map[string]string{"one": "rotated"}))
			if pending := must(s.Store.Job(ctx, j.ID)); pending.Revision != before.Revision {
				t.Fatal("unknown account released a paid wait", pending)
			}
			if tc.user == "" {
				check(t, s.Store.PrepareAccountReads(ctx, map[string]string{}))
			} else {
				check(t, s.Store.RememberAccount(ctx, tc.provider, "rotated", tc.user, current))
			}
			due := false
			_, err := s.Store.WalkDueJobs(ctx, 1, func(keep.Job) error { due = true; return nil })
			check(t, err)
			got := must(s.Store.Job(ctx, j.ID))
			if due != tc.clear || got.Adds != 1 || got.ResumeRelease != j.ResumeRelease {
				t.Fatal("unexpected retry or charge", got)
			}
			if !tc.clear {
				if got.Revision != before.Revision || !got.WaitUntil.Equal(before.WaitUntil) || !got.FlagAt.Equal(before.FlagAt) || !got.WaitingSince.Equal(before.WaitingSince) {
					t.Fatal("lost account wait", got)
				}
			} else if got.Outcome == keep.JobWaitedTooLong || !got.WaitUntil.IsZero() || !got.RetryAt.IsZero() || got.WaitAccountFP != "" || !got.FlagAt.IsZero() {
				t.Fatal(got)
			}
		})
	}
}

// found is the fact execution records: a ranked eligible release whose add
// did not put it on an account. Each row runs the production pass and
// settles its result as the runner does.
func TestFoundAfterSettlement(t *testing.T) {
	unsent := func(err error) func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *Sources, j *keep.Job)
		found bool
		job   string // status, outcome, reason and park as settled
	}{
		{"cached add ok", func(t *testing.T, s *Sources, j *keep.Job) {
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Outcome: debrid.KeepReady, ItemID: "item", Sent: true, ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
		}, false, "done "},
		{"account full", func(t *testing.T, s *Sources, j *keep.Job) {
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
			}
		}, true, "waiting waiting"},
		{"paused", func(t *testing.T, s *Sources, j *keep.Job) { s.Add = unsent(core.ErrDownloadPaused) }, true, "waiting waiting"},
		{"paced", func(t *testing.T, s *Sources, j *keep.Job) {
			s.Add = unsent(&core.SourceCooldownError{Until: executionTime.Add(time.Hour), Cause: fmt.Errorf("paced: %w", core.ErrWaitingForSlot)})
		}, true, "waiting waiting waiting for a free slot"},
		{"waiting for slot", func(t *testing.T, s *Sources, j *keep.Job) { s.Add = unsent(core.ErrWaitingForSlot) }, true, "waiting waiting waiting for a free slot"},
		{"rate limited", func(t *testing.T, s *Sources, j *keep.Job) { s.Add = unsent(debrid.ErrRateLimited) }, true, "waiting waiting"},
		{"transport error", func(t *testing.T, s *Sources, j *keep.Job) { s.Add = unsent(debrid.ErrTransport) }, true, "waiting waiting"},
		{"rejected, refused", func(t *testing.T, s *Sources, j *keep.Job) {
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, debrid.ErrAddRefused
			}
		}, false, "waiting waiting"},
		{"refused unsent", func(t *testing.T, s *Sources, j *keep.Job) { s.Add = unsent(debrid.ErrAddRefused) }, false, "waiting waiting"},
		{"failed with error", func(t *testing.T, s *Sources, j *keep.Job) {
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepFailed, ItemID: "item", ClaimID: "claim"}, debrid.ErrTransport
			}
		}, false, "waiting waiting"},
		{"not arrived", func(t *testing.T, s *Sources, j *keep.Job) {
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ClaimID: "claim", Origin: "created", Proof: "strong"}, debrid.ErrTransport
			}
		}, false, "waiting waiting"},
		{"empty search", func(t *testing.T, s *Sources, j *keep.Job) {
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return nil, nil }
		}, false, "waiting no-release"},
		{"search error", func(t *testing.T, s *Sources, j *keep.Job) {
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
				return nil, core.ErrSourceUnavailable
			}
		}, false, "waiting waiting"},
		{"account unreadable", func(t *testing.T, s *Sources, j *keep.Job) {
			a := s.Inventories(t.Context())[0]
			a.Err = debrid.ErrListIncomplete
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
		}, false, "waiting waiting account-unreadable"},
		{"unverified", func(t *testing.T, s *Sources, j *keep.Job) {
			k := must(s.Vault.Put(t.Context(), vault.PutRequest{Release: core.Release{ID: "parent", IndexerID: "idx"}, NZB: []byte(packNZB)}))
			check(t, s.Vault.SetLayout(t.Context(), k, vault.Layout{Members: []vault.Member{{Name: member, Size: 1 << 30}}}))
			check(t, s.Vault.MarkHealth(t.Context(), k, vault.HealthOK))
			s.UsenetFingerprint = "server"
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
				return []core.Release{{ID: "parent", IndexerID: "idx"}}, nil
			}
		}, false, "waiting waiting health-unverified evidence"},
		{"permanent park", func(t *testing.T, s *Sources, j *keep.Job) {
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
				return nil, runner.Permanent(core.ErrSourceUnavailable)
			}
		}, false, "waiting waiting permanent"},
		{"put back", func(t *testing.T, s *Sources, j *keep.Job) { j.Kind = keep.JobPutBack }, false, "waiting waiting awaiting-add"},
		{"unusable pick", func(t *testing.T, s *Sources, j *keep.Job) { j.Reason, j.ResumeRelease = keep.ReasonPicked, "" }, false, "waiting waiting picked permanent"},
		{"pick finds nothing", func(t *testing.T, s *Sources, j *keep.Job) {
			gone := pack
			gone.ID, gone.IndexerID = "gone", "gone"
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(gone).encode()
		}, false, "failed exhausted picked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(1), nil }
			s.Add = unsent(debrid.ErrKeepAddsOff)
			tc.setup(t, &s, &j)
			if r := s.NewPass().Run(ctx, j); r.Settle != nil {
				j = settle(t, s, j, r)
			} else {
				// No add opened: the runner finishes the job with r.
				got := must(runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, executionTime))
				got.OwnerNode = j.OwnerNode
				j = must(s.Store.UpdateJob(ctx, got))
			}
			row := must(s.Store.Page(ctx, 0, 1, keep.Evidence{})).Keeps[0].Rows[0]
			settled := strings.Join(strings.Fields(fmt.Sprint(j.Status, " ", j.Outcome, " ", j.Reason, " ", j.Park)), " ")
			// The spend rows must record a spent send; nothing else spends.
			spends := tc.name == "rejected, refused" || tc.name == "refused unsent" || tc.name == "failed with error"
			if keep.Spent(j.Attempts, "r000") != spends {
				t.Fatalf("spent %v, attempts %+v", !spends, j.Attempts)
			}
			if got := row.Active != nil && keep.Found(*row.Active); got != tc.found || j.Found != tc.found || settled != strings.TrimSpace(tc.job) {
				t.Fatalf("found %v, want %v; job %+v", got, tc.found, j)
			}
		})
	}
}

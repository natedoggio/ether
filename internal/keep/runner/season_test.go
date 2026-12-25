package runner

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What a verdict makes of a season's job. While an add of it is open it goes on,
// whatever a step finds. Once it has sent, or its release cannot be had, it is
// over. Whatever else it waits for lasts a day at the most.
func TestSeasonJobVerdicts(t *testing.T) {
	now := time.Unix(1000000, 0)
	hash := fmt.Sprintf("%040x", 1)
	release := keep.Pick{Version: 1, Source: "ix", Release: "pack", Content: hash}
	note := func(outcome, account string) []keep.Attempt {
		return []keep.Attempt{{ReleaseID: "pack", Content: hash, Outcome: outcome, Account: account}}
	}
	until := func(d time.Duration, why error) error {
		return &core.SourceCooldownError{Until: now.Add(d), Cause: why}
	}
	for _, tc := range []struct {
		name   string
		result Result
		had    []keep.Attempt
		adds   int
		want   string // without an open add, a minute after it was made
		end    keep.SeasonEnd
		late   keep.SeasonEnd // a day after it was made, if it was still waiting
		until  time.Time      // and until when, with EndNoRoom
	}{
		{name: "matched", result: Result{Verdict: Matched}, want: "done "},
		{name: "somebody else's download", result: Result{Verdict: Downloading}, want: "waiting downloading", late: keep.EndAccount},
		{name: "does not fit", result: Result{Verdict: NoRelease, Attempts: note(keep.AttemptUnfit, "")}, want: "failed no-release", end: keep.EndEpisode},
		{name: "refused", result: Result{Verdict: Refused, Attempts: note("refused", "")}, want: "failed no-release", end: keep.EndRelease},
		{name: "passed over", result: Result{Verdict: Refused, Attempts: []keep.Attempt{keep.HeldNote("pack", hash, now.Add(time.Hour))}}, want: "failed no-release", end: keep.EndAccount},
		{name: "nobody to add it", result: Result{Verdict: AwaitingAdd, Attempts: note("not-held", "")}, want: "failed no-release", end: keep.EndAccount},
		{name: "not out", result: Result{Verdict: Unreleased}, want: "failed no-release"},
		{name: "renumbered", result: Result{Verdict: Renumbered}, want: "failed no-release"},
		{name: "never to be answered", result: Result{Err: Permanent(errors.New("no title"))}, want: "failed no-release"},
		{name: "no answer", result: Result{Err: core.ErrSourceUnavailable}, want: "waiting waiting", late: keep.EndAccount},
		{name: "adds off", result: Result{Verdict: AddsOff}, want: "waiting adds-off", late: keep.EndAccount},
		{name: "account unreadable", result: Result{Verdict: AccountUnreadable}, want: "waiting waiting", late: keep.EndAccount},
		{name: "account full before the send", result: Result{WaitProviderID: "rd", WaitAccountFP: "acct"}, want: "waiting waiting", late: keep.EndNoRoom},
		{name: "account full until then", result: Result{WaitProviderID: "rd", WaitAccountFP: "acct", Err: until(time.Hour, core.ErrDownloadLimit)}, want: "waiting waiting", late: keep.EndNoRoom, until: now.Add(time.Hour)},
		{name: "account paused for long", result: Result{WaitProviderID: "rd", WaitAccountFP: "acct", Err: until(48*time.Hour, core.ErrDownloadPaused)}, want: "waiting waiting", late: keep.EndNoRoom, until: now.Add(keep.HeldFor)},
		{name: "no place", result: Result{Err: until(10*time.Minute, core.ErrWaitingForSlot)}, want: "waiting waiting", late: keep.EndNoRoom, until: now.Add(10 * time.Minute)},
		{name: "no place, nobody says until when", result: Result{Err: fmt.Errorf("adds are paced: %w", core.ErrWaitingForSlot)}, want: "waiting waiting", late: keep.EndNoRoom, until: now},
		{name: "account unreadable for want of a turn", result: Result{Verdict: AccountUnreadable, Err: core.ErrWaitingForSlot}, want: "waiting waiting", late: keep.EndAccount},
		{name: "no place now, sent before", adds: 1, had: note("failed", "acct"), result: Result{Err: core.ErrWaitingForSlot}, want: "failed no-release", end: keep.EndAccount},
		{name: "refused, no place elsewhere", result: Result{Verdict: Refused, Attempts: note("refused", ""), Err: core.ErrWaitingForSlot}, want: "failed no-release", end: keep.EndRelease},
		{name: "health not known", result: Result{Verdict: Unverified}, want: "waiting waiting", late: keep.EndAccount},
		{name: "a trial that would stay", result: Result{Verdict: Unverified, SelectionStop: keep.StopTrial, StopUntil: now.Add(6 * time.Hour)}, want: "waiting selection-stopped", late: keep.EndAccount},
		{name: "a stop without a time", result: Result{Verdict: Unverified, SelectionStop: keep.StopAddsOff}, want: "waiting selection-stopped", late: keep.EndAccount},
		{name: "failed, sent", adds: 1, had: note("failed", ""), want: "failed no-release", end: keep.EndRelease},
		{name: "failed on one account, sent", adds: 1, had: note("failed", "acct"), want: "failed no-release", end: keep.EndAccount},
		{name: "stood still, sent", adds: 1, had: note("stalled", "acct"), want: "failed no-release", end: keep.EndAccount},
		{name: "answer lost, sent", adds: 1, had: note("unconfirmed-miss", ""), want: "failed no-release", end: keep.EndAccount},
		{name: "every account full", result: Result{NoRoom: now.Add(time.Hour)}, want: "failed no-release", end: keep.EndNoRoom},
		{name: "another said no beside a full one, sent", adds: 1, had: note("failed", "acct"), result: Result{NoRoom: now.Add(time.Hour)}, want: "failed no-release", end: keep.EndNoRoom},
		{name: "account full, sent, without keep/46", adds: 1, had: note("account-full", ""), want: "failed no-release", end: keep.EndAccount},
		{name: "without its file", adds: 1, had: note(keep.AttemptNoFile, ""), want: "failed no-release", end: keep.EndEpisode},
	} {
		for _, at := range []struct {
			name   string
			age    time.Duration
			adding bool
		}{{"at once", time.Minute, false}, {"a day later", keep.SeasonJobWait, false}, {"its add open", 9 * keep.SeasonJobWait, true}} {
			t.Run(tc.name+", "+at.name, func(t *testing.T) {
				made := now.Add(-at.age)
				j := keep.Job{ID: 1, Kind: keep.JobSeason, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), ResumeRelease: release.Encode(), Attempts: tc.had, Adds: tc.adds, CreatedAt: made}
				got, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: tc.result, adding: at.adding})
				if !ok || !keep.SamePick(got.ResumeRelease, release.Encode()) || got.OwnerNode != "" {
					t.Fatalf("%+v", got)
				}
				want, end := tc.want, tc.end
				if at.age == keep.SeasonJobWait && tc.late != "" {
					want, end = "failed no-release", tc.late
				}
				if at.adding && tc.result.Verdict != Matched {
					if got.Status != keep.JobParked {
						t.Errorf("it left its add: %+v", got)
					}
					return
				}
				if s := fmt.Sprint(got.Status, " ", got.Outcome); s != want {
					t.Fatalf("%q, want %q: %+v", s, want, got)
				}
				if what, until := got.SeasonEnd(); what != end || !tc.until.IsZero() && got.Status == keep.JobFailed && !until.Equal(tc.until) {
					t.Errorf("about %q until %s, want %q, %s", what, until, end, tc.until)
				}
				last := made.Add(keep.SeasonJobWait)
				if got.Status == keep.JobParked && (got.Park != "" || got.WaitUntil.After(last) || got.RetryAt.After(last)) {
					t.Errorf("nobody looks at it by %s: %+v", last, got)
				}
				if got.Status == keep.JobFailed && (got.Park != "" || !got.WaitUntil.IsZero() || !got.RetryAt.IsZero() || got.Reason != "" || got.SelectionStop != "" || got.WaitAccountFP != "") {
					t.Errorf("it is over and waits: %+v", got)
				}
			})
		}
	}
}

// A job whose time is over is not claimed for work, so nothing is sent then; one
// with an add open is, and so is one in time.
func TestSeasonJobClaimedTooLate(t *testing.T) {
	now := time.Unix(1000000, 0)
	release := keep.Pick{Version: 1, Source: "ix", Release: "pack", Content: fmt.Sprintf("%040x", 1)}.Encode()
	for _, tc := range []struct {
		name   string
		kind   keep.JobKind
		age    time.Duration
		adding bool
		job    keep.Job
		want   keep.JobStatus
		end    keep.SeasonEnd
		until  time.Time
	}{
		{"in time", keep.JobSeason, keep.SeasonJobWait - time.Second, false, keep.Job{}, keep.JobRunning, "", time.Time{}},
		{"too late", keep.JobSeason, keep.SeasonJobWait, false, keep.Job{}, keep.JobFailed, keep.EndAccount, now.Add(keep.HeldFor)},
		{"too late, it waited for a place", keep.JobSeason, keep.SeasonJobWait, false, keep.Job{Reason: keep.ReasonWaitingForSlot, RetryAt: now.Add(-time.Minute)}, keep.JobFailed, keep.EndNoRoom, now},
		{"too late, it waited for a full account", keep.JobSeason, keep.SeasonJobWait, false, keep.Job{WaitAccountFP: "acct"}, keep.JobFailed, keep.EndNoRoom, now},
		{"too late, it waited for a place and had sent", keep.JobSeason, keep.SeasonJobWait, false, keep.Job{Reason: keep.ReasonWaitingForSlot, Adds: 1}, keep.JobFailed, keep.EndAccount, now.Add(keep.HeldFor)},
		{"its add open", keep.JobSeason, 9 * keep.SeasonJobWait, true, keep.Job{}, keep.JobRunning, "", time.Time{}},
		{"an ordinary one", keep.JobAdd, 9 * keep.SeasonJobWait, false, keep.Job{}, keep.JobRunning, "", time.Time{}},
	} {
		j := tc.job
		j.ID, j.Kind, j.Status, j.ResumeRelease, j.CreatedAt = 1, tc.kind, keep.JobQueued, release, now.Add(-tc.age)
		got, ok := transition(j, event{action: claim, node: "a", now: now, current: true, adding: tc.adding})
		what, until := got.SeasonEnd()
		if over := tc.want == keep.JobFailed; !ok || got.Status != tc.want || over != (got.OwnerNode == "") || what != tc.end || !until.Equal(tc.until) {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

// How a settlement goes on: an add that closes ends the job, whatever the step
// said, and one that stays open does not.
func TestSeasonJobContinuation(t *testing.T) {
	now := time.Unix(1000000, 0)
	hash := fmt.Sprintf("%040x", 1)
	for action, over := range map[keep.DispatchAction]bool{keep.DispatchClose: true, keep.DispatchWait: false, keep.DispatchFollow: false, keep.DispatchResume: false} {
		j := keep.Job{ID: 1, Kind: keep.JobSeason, Status: keep.JobParked, Adds: 1, ResumeRelease: keep.Pick{Version: 1, Source: "ix", Release: "pack", Content: hash}.Encode(),
			Attempts: []keep.Attempt{{ReleaseID: "pack", Content: hash, Outcome: "failed"}}, CreatedAt: now.Add(-9 * keep.SeasonJobWait)}
		got, err := Continuation(Result{Verdict: NoRelease})(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: action}, EndedBy: keep.StopInstallation}, now)
		if what, _ := got.SeasonEnd(); err != nil || over != (got.Status == keep.JobFailed) || over && what != keep.EndAccount {
			t.Errorf("action %v: %+v, %v", action, got, err)
		}
	}
}

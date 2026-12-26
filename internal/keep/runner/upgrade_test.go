package runner

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What every verdict makes of an upgrade. While an add of it is open it goes on.
// Without one it is over with any answer, and lasts a day where there is none. It asks
// nobody for anything: it waits for no account, has no time to be flagged at, and
// ends with an outcome that warns nobody.
func TestUpgradeVerdicts(t *testing.T) {
	now := time.Unix(1000000, 0)
	const again, over = "waiting", "failed"
	want := map[Verdict]string{
		Retry: again, Matched: "done", Downloading: again, Unreleased: over, AwaitingAdd: over, NoRelease: over, AddsOff: over,
		AccountUnreadable: again, Picked: over, Unverified: over, Exhausted: over, Refused: again, Renumbered: over,
	}
	account := Result{WaitProviderID: "rd", WaitAccountFP: "acct", ReleaseDate: now.Add(-time.Hour)}
	type row struct {
		name   string
		result Result
		want   string
	}
	rows := []row{
		{"never to be answered", Result{Err: Permanent(errors.New("no title"))}, over},
		{"a source is away", Result{Err: core.ErrSourceUnavailable}, again},
		{"every account full", Result{NoRoom: now.Add(time.Hour)}, again},
		{"every account full, and NZBs that said all", Result{NoRoom: now.Add(time.Hour), Goes: true}, again},
		{"a trial that would stay", Result{Verdict: Unverified, SelectionStop: keep.StopTrial, StopUntil: now.Add(6 * time.Hour)}, over},
		{"a stop without a time", Result{Verdict: Unverified, SelectionStop: keep.StopAddsOff}, over},
	}
	for v := range verdicts {
		if want[v] == "" {
			t.Errorf("verdict %d has no place in this table: does an upgrade end with it?", v)
		}
		r := account
		r.Verdict = v
		rows = append(rows, row{fmt.Sprintf("verdict %d", v), Result{Verdict: v}, want[v]}, row{fmt.Sprintf("verdict %d, for an account", v), r, want[v]})
	}
	var tried []keep.Attempt
	for i := range 10 {
		tried = append(tried, keep.Attempt{ReleaseID: fmt.Sprint(i), Outcome: keep.NZBIncomplete})
	}
	// Its history cannot take what became of an NZB, which is tried only without an add.
	j, _ := transition(keep.Job{ID: 1, Kind: keep.JobUpgrade, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), CreatedAt: now}, event{action: finish, node: "a", now: now, current: true, result: Result{Verdict: Exhausted, Full: true, Goes: true}})
	if j.Status != keep.JobFailed || j.Outcome != keep.JobNoRelease {
		t.Errorf("a full history: %+v", j)
	}
	tried = append(tried, keep.Attempt{ReleaseID: "y", Content: "d", Outcome: "refused"})
	const offer = `{"answer":[{"v":1,"release":"y","content":"d"},{"v":1,"release":"x","content":"c"}]}`
	for _, tc := range rows {
		for _, at := range []struct {
			name   string
			age    time.Duration
			adding bool
		}{{"at once", time.Minute, false}, {"a day later", keep.SeasonJobWait, false}, {"its add open", 9 * keep.SeasonJobWait, true}} {
			t.Run(tc.name+", "+at.name, func(t *testing.T) {
				batch := "b"
				for range 2 { // of a person's press, and of nobody's
					made := now.Add(-at.age)
					j := keep.Job{ID: 1, Kind: keep.JobUpgrade, Batch: batch, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), ResumeRelease: offer, Attempts: tried, CreatedAt: made}
					got, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: tc.result, adding: at.adding})
					want := tc.want
					if at.age == keep.SeasonJobWait && want == again {
						want = over
					}
					if at.adding && want != "done" {
						want = again
					}
					if !ok || string(got.Status) != want {
						t.Fatalf("%s, want %s: %+v", got.Status, want, got)
					}
					if !got.FlagAt.IsZero() || want == over && got.WaitAccountFP != "" {
						t.Errorf("it warns of an account: %+v", got)
					}
					last := made.Add(keep.SeasonJobWait)
					if want == again && !at.adding && (got.Park != "" || got.WaitUntil.After(last) || got.RetryAt.After(last)) {
						t.Errorf("nobody looks at it by %s: %+v", last, got)
					}
					if want == over && (got.Outcome != keep.JobNoRelease || got.Reason != "" || got.Park != "" || got.SelectionStop != "" || !got.WaitUntil.IsZero() || !got.RetryAt.IsZero()) {
						t.Errorf("it is over and says something: %+v", got)
					}
					// Its end says nothing of what it did not come to: the next one that
					// nobody presses for tries that.
					if len(got.Attempts) != len(tried) {
						t.Errorf("batch %q: noted %+v", batch, got.Attempts[len(tried):])
					}
					if picks, _ := got.Answer(); len(picks) != 2 {
						t.Errorf("it was offered %+v", picks)
					}
					batch = ""
				}
			})
		}
	}
}

// The search of an upgrade that found something better and ends without it says why in the
// history: its job says of every end the same. Any other search is told as it is.
func TestUpgradeSaysWhatStoppedIt(t *testing.T) {
	over := keep.Job{Kind: keep.JobUpgrade, Status: keep.JobFailed, Outcome: keep.JobNoRelease}
	for _, tc := range []struct {
		name string
		next keep.Job
		r    Result
		want string
	}{
		{"adds are off", over, Result{Verdict: AddsOff}, "adds-off"},
		{"nobody adds yet", over, Result{Verdict: AwaitingAdd}, "awaiting-add"},
		{"an account cannot be read", over, Result{Verdict: AccountUnreadable}, "account-unreadable"},
		{"nor what it has", over, Result{Verdict: NoRelease, Unread: true}, "account-unreadable"},
		{"each was tried", over, Result{Verdict: Exhausted}, "exhausted"},
		{"none is the title's", over, Result{Verdict: NoRelease}, "exhausted"},
		{"every account is full", over, Result{NoRoom: time.Unix(1, 0)}, "exhausted"},
		{"its files are not selected", over, Result{Verdict: Unverified, SelectionStop: keep.StopTrial}, "selection-stopped"},
		{"it goes on", keep.Job{Kind: keep.JobUpgrade, Status: keep.JobQueued}, Result{Verdict: AddsOff}, ""},
		{"another job", keep.Job{Kind: keep.JobAdd, Status: keep.JobFailed}, Result{Verdict: AddsOff}, ""},
	} {
		tc.r.Search = &keep.HistorySearch{Found: 2, Name: "a"}
		if got := SearchSaid(tc.next, tc.r); got.Ended != tc.want || got.Found != 2 || got.Name != "a" || tc.r.Search.Ended != "" {
			t.Errorf("%s: %+v, want %q", tc.name, got, tc.want)
		}
	}
	if SearchSaid(over, Result{}) != nil {
		t.Error("said without a search")
	}
}

// An upgrade whose day is over is not claimed for work, unless an add of it is open.
// One that no account took goes on at once if there is an NZB left, and never waits
// for room.
func TestUpgradeGoesOnWithinItsDay(t *testing.T) {
	now := time.Unix(1000000, 0)
	for _, tc := range []struct {
		name   string
		age    time.Duration
		adding bool
		others time.Duration // for that long it may still wait for another version
		want   keep.JobStatus
	}{
		{"in time", keep.SeasonJobWait - time.Second, false, 0, keep.JobRunning},
		{"too late", keep.SeasonJobWait, false, 0, keep.JobFailed},
		{"its add open", 9 * keep.SeasonJobWait, true, 0, keep.JobRunning},
		{"it waits for another version", 2 * keep.SeasonJobWait, false, time.Hour, keep.JobRunning},
		{"and does so no more", 4 * keep.SeasonJobWait, false, -time.Hour, keep.JobFailed},
	} {
		j := keep.Job{ID: 1, Kind: keep.JobUpgrade, Status: keep.JobQueued, CreatedAt: now.Add(-tc.age)}
		if tc.others != 0 {
			j.OthersUntil = now.Add(tc.others)
		}
		if got, ok := transition(j, event{action: claim, node: "a", now: now, current: true, adding: tc.adding}); !ok || got.Status != tc.want {
			t.Errorf("%s: %+v", tc.name, got)
		}
		j.ResumeRelease = `{"answer":[{"v":1,"release":"x","content":"c"}]}`
		if got, ok := transition(j, event{action: claim, node: "a", now: now, current: true, adding: tc.adding}); !ok || got.Status != tc.want || len(got.Attempts) != 0 {
			t.Errorf("%s, for nobody: %+v", tc.name, got)
		}
	}
	// After its day it goes on only as long as it may wait for another version, whatever its
	// steps say, and the time for that is set once.
	cannot := Result{Verdict: AccountUnreadable, Err: core.ErrSourceUnavailable}
	rests := Result{Verdict: Retry, Err: &core.SourceCooldownError{Until: now.Add(time.Hour)}, Rests: true}
	for _, tc := range []struct {
		name   string
		others time.Duration
		result Result
		want   keep.JobStatus
	}{
		{"it waits on", time.Hour, Result{Verdict: Downloading, Others: true}, keep.JobParked},
		{"the account cannot be read", time.Hour, cannot, keep.JobParked},
		{"an account rests", time.Hour, rests, keep.JobParked},
		{"that was nothing for it", time.Hour, Result{Verdict: Exhausted}, keep.JobFailed},
		{"its time is over", 0, Result{Verdict: Downloading}, keep.JobFailed},
		{"and the account cannot be read", 0, cannot, keep.JobFailed},
		{"and an account rests", 0, rests, keep.JobFailed},
	} {
		j := keep.Job{ID: 1, Kind: keep.JobUpgrade, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), CreatedAt: now.Add(-2 * keep.SeasonJobWait),
			Outcome: keep.JobDownloading, ResumeRelease: `{"answer":[]}`, OthersUntil: now.Add(tc.others)}
		got, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: tc.result})
		if !ok || got.Status != tc.want || !got.OthersUntil.Equal(j.OthersUntil) || got.Status == keep.JobParked && (!later(got.RetryAt, got.WaitUntil).After(now) || got.WaitUntil.After(j.OthersUntil)) {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
	for _, tc := range []struct {
		name string
		goes bool
		none time.Time // every account is full
		want keep.JobStatus
	}{
		{"another account has room", false, time.Time{}, keep.JobParked},
		{"all are full", false, now.Add(time.Hour), keep.JobParked},
		{"all are full, an NZB is left", true, now.Add(time.Hour), keep.JobParked},
	} {
		j := keep.Job{ID: 1, Kind: keep.JobUpgrade, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), CreatedAt: now.Add(-time.Minute)}
		r := Result{Settle: &keep.Settlement{FullUntil: now.Add(time.Hour)}, NoRoom: tc.none, Goes: tc.goes, WaitProviderID: "rd", WaitAccountFP: "acct"}
		got, err := Continuation(r)(j, keep.Settled{Current: true, Full: true, Decision: keep.DispatchDecision{Action: keep.DispatchClose}}, now)
		if err != nil || got.Status != tc.want || !got.FlagAt.IsZero() || got.WaitUntil.After(now) != (!tc.goes && !tc.none.IsZero()) {
			t.Errorf("%s: %+v, %v", tc.name, got, err)
		}
	}
}

// An upgrade that has its turn after others waits for that no longer than its day, as for
// anything else.
func TestUpgradeRestsWithinItsDay(t *testing.T) {
	now := time.Unix(1000000, 0)
	for _, account := range []string{"", "acct"} {
		j := keep.Job{ID: 1, Kind: keep.JobUpgrade, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), CreatedAt: now.Add(time.Hour - keep.SeasonJobWait)}
		r := Result{Rests: true, WaitAccountFP: account, Err: &core.SourceCooldownError{Until: now.Add(6 * time.Hour), Cause: core.ErrSourceUnavailable}}
		if got, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: r}); !ok || !got.WaitUntil.Equal(now.Add(time.Hour)) {
			t.Errorf("account %q: %+v", account, got)
		}
	}
}

// For its day an upgrade goes on whatever keeps something better from it, also for room, and is
// looked at when it holds out no more. The answer that it was lent goes with the add that it
// waited for, whatever the step says beside that.
func TestUpgradeWaitsForItsDay(t *testing.T) {
	now := time.Unix(1000000, 0)
	made := now.Add(-time.Hour)
	for _, r := range []Result{
		{Verdict: Retry, Err: &core.SourceCooldownError{Until: now.Add(100 * time.Hour)}},
		{Verdict: Retry, NoRoom: now.Add(100 * time.Hour), Err: &core.SourceCooldownError{Until: now.Add(100 * time.Hour), Cause: core.ErrDownloadLimit}, WaitAccountFP: "a", WaitProviderID: "p"},
		{Verdict: AccountUnreadable, Err: core.ErrSourceUnavailable},
	} {
		j := keep.Job{ID: 1, Kind: keep.JobUpgrade, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), CreatedAt: made, ResumeRelease: `{"answer":[{"v":1,"release":"x"}]}`}
		got, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: r})
		if at := later(got.RetryAt, got.WaitUntil); !ok || got.Status != keep.JobParked || at.After(made.Add(keep.UpgradeHolds)) || !at.After(now) {
			t.Errorf("%+v: %+v", r, got)
		}
	}
}

func TestLentAnswerGoesWithTheAdd(t *testing.T) {
	now := time.Unix(1000000, 0)
	for verdict := range verdicts {
		for _, over := range []bool{false, true} {
			for _, rests := range []bool{false, true} {
				j := keep.Job{ID: 1, Kind: keep.JobAdd, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), CreatedAt: now, ResumeRelease: keep.WithAnswer("", []keep.Pick{{Version: 1, Release: "x"}}, true)}
				r := Result{Verdict: verdict, Anew: over, Rests: rests}
				if rests {
					r.Err = &core.SourceCooldownError{Until: now.Add(time.Hour)}
				}
				got, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: r})
				if !ok || got.Status == keep.JobParked && got.Lent() == over {
					t.Errorf("verdict %d, over %t, rests %t: %+v", verdict, over, rests, got)
				}
			}
		}
	}
}

// A job whose time for another version's add is over, and whose title rests, waits until that is
// over: it downloads nothing. The wait for others does not begin anew, and an upgrade is looked at
// at its own time still.
func TestRestAfterTheWaitForAnotherVersion(t *testing.T) {
	now := time.Unix(1000000, 0)
	for _, kind := range []keep.JobKind{keep.JobAdd, keep.JobUpgrade} {
		for _, anew := range []bool{false, true} {
			j := keep.Job{ID: 1, Kind: kind, Batch: "b", Status: keep.JobRunning, Outcome: keep.JobDownloading, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), CreatedAt: now.Add(-19 * time.Hour), OthersUntil: now}
			until := now.Add(50 * time.Minute)
			if kind == keep.JobUpgrade {
				j.CreatedAt = now.Add(10*time.Minute - keep.UpgradeHolds)
				until = now.Add(10 * time.Minute)
			}
			r := LooksAt(j, now.Add(50*time.Minute))
			r.Anew = anew
			want := map[bool]keep.JobOutcome{false: keep.JobDownloading, true: keep.JobWaiting}[anew]
			got, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: r})
			if !ok || got.Status != keep.JobParked || got.Outcome != want || !got.WaitUntil.Equal(until) || !got.OthersUntil.Equal(now) {
				t.Errorf("%s, over %t: %+v", kind, anew, got)
			}
		}
	}
}

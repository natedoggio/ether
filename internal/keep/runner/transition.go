package runner

import (
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

const (
	lease      = 90 * time.Second
	renewEvery = 30 * time.Second
)

// Verdict is the result of a Keep step.
type Verdict uint8

const (
	Retry Verdict = iota
	Matched
	Downloading
	Unreleased
	AwaitingAdd
	NoRelease
	AddsOff
	AccountUnreadable
	Picked
	Unverified
	Exhausted
	Refused // a remembered refusal, without a send
)

// Permanent marks a step error that only a change or an owner action can
// clear: a pick whose identity is unusable, a title missing from the
// catalogue, a keep that is gone. The job then waits passively, with no
// deadline (keep.ParkPermanent), until a settings or binding change on its
// title, a rekey of its hold, a successor job, or the runner's next start.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// IsPermanent reports whether err was marked Permanent.
func IsPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

// Result carries only new verdicts. ResumeRelease is opaque to the runner.
// Publish receives the latest leased revision after any renewals.
type Result struct {
	Verdict        Verdict
	Attempts       []keep.Attempt
	ResumeRelease  string
	ReleaseDate    time.Time
	WaitProviderID string
	WaitAccountFP  string
	SelectionStop  string
	Err            error
	Publish        Publication
	// Coverage lists, sorted and comma-joined, the Keep refusals the
	// search met (core.KeepCoverage kinds). A verdict records it.
	Coverage string
	// Release drops temporary local resources after commit, rollback or cancellation.
	Release func()
	// Found names the eligible release execution selected whose add did
	// not put it on an account. Settlement records it unless spent.
	Found string
	// PickPrivate reports that the pass saw a picked job's release as
	// private (the review or any sighting): resolve stores the pick as
	// private whatever else the result carries.
	PickPrivate bool
	// Settle settles the step's open dispatch, in place of Publish: the
	// runner applies it and the job's continuation (Continuation) in one
	// transaction, keep.SettleDispatch, under the job's latest lease.
	Settle *keep.Settlement
}

type action uint8

const (
	claim action = iota
	renew
	finish
	cancel
	recoverExpired
	restart
	settle // a dispatch of the job settled: inline (running) or by reconciliation
)

type event struct {
	action  action
	node    string
	now     time.Time
	current bool
	result  Result
	jitter  float64 // [0,1)
}

// transition returns the replacement for this same job, or false if the
// event is inapplicable. Recovery mirrors the store's set-based updates.
func transition(j keep.Job, e event) (keep.Job, bool) {
	running := j.Status == keep.JobRunning
	if !running && j.Status != keep.JobQueued && j.Status != keep.JobParked {
		return j, false
	}
	if !running && (e.action == renew || e.action == finish) {
		return j, false
	}
	local := e.node != "" && j.OwnerNode == e.node
	live := j.LeaseUntil.After(e.now)
	j.Park = "" // only resolve parks a job
	if e.action == restart || e.action == recoverExpired {
		if !running || live && !(local && e.action == restart) {
			return j, false
		}
		j.Status = keep.JobQueued
	} else if running && (!local || !live) {
		return j, false
	} else if !e.current || e.action == cancel {
		j.Status = keep.JobCancelled
		j.SetAccountWait("", "", e.now, time.Time{})
		j.SetSelectionStop("")
	} else {
		switch e.action {
		case claim:
			if running || e.node == "" || j.RetryAt.After(e.now) || j.Status == keep.JobParked && j.WaitUntil.After(e.now) {
				return j, false
			}
			j.Status, j.OwnerNode, j.Found = keep.JobRunning, e.node, false
			j.LeaseUntil = e.now.Add(lease)
			return j, true
		case renew:
			j.LeaseUntil = e.now.Add(lease)
			return j, true
		case finish, settle:
			j = resolve(j, e)
		default:
			return j, false
		}
	}
	j.OwnerNode, j.LeaseUntil = "", time.Time{}
	return j, true
}

// Continuation is a job's continuation once its open dispatch settled: r
// (the step's result; empty for reconciliation) with the verdict the
// settlement implies. A bind ends the job; a row still open keeps it
// waiting until exactly the row's next reading; a closed row lets it go on
// at once unless the account is full; a release keeps r's verdict. The
// owner's inline settlement and reconciliation both use it. SettleDispatch
// preserves selection waits and makes the job due for adoption or a
// newly actionable selection after reconciliation.
func Continuation(r Result) func(keep.Job, keep.Settled, time.Time) (keep.Job, error) {
	return func(j keep.Job, s keep.Settled, now time.Time) (keep.Job, error) {
		r.Publish = nil
		if r.Settle == nil {
			// Reconciliation: no search ran, so the job's coverage stays.
			r.Coverage = j.Coverage
		}
		until := s.ReadAt
		switch a := s.Decision.Action; a {
		case keep.DispatchBind:
			r.Verdict = Matched
		case keep.DispatchFollow, keep.DispatchResume:
			r.Verdict = Downloading
		case keep.DispatchWait, keep.DispatchClose:
			if a == keep.DispatchClose && r.Settle != nil && r.Settle.AccountFull {
				// The attempt was charged. Leave this release eligible.
				if j.Adds >= keep.MaxAdds {
					r.Verdict = Exhausted
				}
				break
			}
			r.Verdict, r.Err = Retry, nil
			if a == keep.DispatchWait && s.Unreadable {
				r.Verdict = AccountUnreadable
			}
			if until.IsZero() {
				until = now
			}
		}
		next, ok := transition(j, event{action: settle, node: j.OwnerNode, now: now, current: s.Current, result: r})
		if !ok {
			return keep.Job{}, keep.ErrStale
		}
		if next.Status == keep.JobParked && next.Park == "" && !until.IsZero() {
			next.RetryAt, next.WaitUntil = time.Time{}, until
		}
		return next, nil
	}
}

func resolve(j keep.Job, e event) keep.Job {
	r := e.result
	if len(r.Attempts) > 0 {
		last := map[string]string{}
		for _, a := range j.Attempts {
			last[a.ReleaseID] = a.Outcome
		}
		j.Attempts = slices.Clone(j.Attempts)
		// Keep the immutable prefix, including any add receipts. Saturating
		// bounds the diagnostic log without pruning evidence of ownership.
		const historyLimit = 256
		for _, a := range r.Attempts {
			// A refusal spends the candidate even when the note log is full.
			if len(j.Attempts) >= historyLimit && a.Outcome != "refused" {
				continue
			}
			if last[a.ReleaseID] == a.Outcome {
				continue
			}
			if _, ok := last[a.ReleaseID]; !ok {
				j.Tried++
			}
			last[a.ReleaseID] = a.Outcome
			j.Attempts = append(j.Attempts, a)
		}
	}
	j.Found = r.Found != "" && !keep.Spent(j.Attempts, r.Found)
	picked := j.Reason == keep.ReasonPicked
	if picked {
		// A retry may move an exact pick's probe cursor, never its identity;
		// private is sticky (keep.NextPick).
		j.ResumeRelease = keep.NextPick(j.ResumeRelease, r.ResumeRelease, r.PickPrivate)
	}
	if !picked {
		// A definitive search supersedes the previous automatic choice.
		// A transient wait can resume where the last search stopped.
		switch {
		case r.Verdict == Unreleased || r.Verdict == NoRelease:
			j.ResumeRelease = ""
		case r.Verdict == AwaitingAdd || r.ResumeRelease != "":
			j.ResumeRelease = r.ResumeRelease
		}
	}
	wasDownloading := j.Outcome == keep.JobDownloading
	prior := j.Reason
	j.Status, j.Outcome, j.Reason = keep.JobParked, keep.JobWaiting, ""
	j.RetryAt, j.WaitUntil = time.Time{}, time.Time{}
	since := j.WaitingSince
	j.WaitingSince = time.Time{}
	switch r.Verdict {
	case Matched, Unreleased, Unverified, AwaitingAdd, NoRelease, AddsOff, Picked, Downloading, Exhausted:
		// A verdict states what its search covered; a retry keeps the last.
		j.Coverage = r.Coverage
	}
	switch r.Verdict {
	case Matched:
		j.Status, j.Outcome = keep.JobDone, keep.JobNone
	case Unreleased:
		j.Outcome = keep.JobUnreleased
		delay := 7 * 24 * time.Hour
		if !r.ReleaseDate.IsZero() && r.ReleaseDate.Sub(e.now) <= delay {
			delay = 24 * time.Hour
		}
		j.WaitUntil = e.now.Add(delay)
	case Unverified:
		// Passive wait. A successor or fresh evidence must wake this job.
		j.Reason = keep.ReasonUnverified
		j.WaitUntil, j.Park = keep.Passive, keep.ParkEvidence
	case Exhausted:
		j.Outcome = keep.JobExhausted
		if j.Adds >= keep.MaxAdds {
			j.Status = keep.JobFailed
		} else {
			j.WaitUntil = e.now.Add(24 * time.Hour)
		}
	case NoRelease, AddsOff:
		j.Outcome = keep.JobNoRelease
		if r.Verdict == AddsOff {
			j.Outcome = keep.JobAddsOff
		}
		j.WaitUntil = e.now.Add(6 * time.Hour)
	case AwaitingAdd, Picked:
		j.Reason = keep.ReasonAwaitingAdd
		if r.Verdict == Picked {
			j.Reason = keep.ReasonPicked
		}
		j.WaitUntil = e.now.Add(6 * time.Hour)
	case Refused:
		j.WaitUntil = e.now
	case Downloading:
		if since.IsZero() || !wasDownloading {
			since = e.now
		}
		j.WaitingSince = since
		j.Outcome = keep.JobDownloading
		j.WaitUntil = e.now.Add(keep.FollowDelay(e.now.Sub(since), e.jitter))
	default:
		if r.Verdict == AccountUnreadable {
			j.Reason = keep.ReasonAccountUnreadable
		} else if r.WaitAccountFP == "" && errors.Is(r.Err, core.ErrWaitingForSlot) {
			j.Reason = keep.ReasonWaitingForSlot
		}
		if since.IsZero() || !picked && prior != j.Reason {
			since = e.now
		}
		j.WaitingSince = since
		j.RetryAt = core.SourceRetryAt(r.Err)
		if IsPermanent(r.Err) {
			// No timer can fix this: wait for a change instead of retrying.
			j.RetryAt, j.WaitUntil, j.Park = time.Time{}, keep.Passive, keep.ParkPermanent
		} else if j.RetryAt.UnixMilli() > e.now.UnixMilli() {
			// Compared in the stored unit, so the stored deadline is later
			// than the write.
			j.WaitUntil = j.RetryAt
		} else {
			j.RetryAt = time.Time{}
			j.WaitUntil = e.now.Add(keep.Backoff(e.now.Sub(since), e.jitter))
		}
	}
	if picked && (r.Verdict == Refused || r.Verdict == Exhausted || r.Verdict == NoRelease || r.Verdict != Matched && pickSpent(j)) {
		// A pick that cannot be had ends: refused, spent (a charged
		// refusal, a failed send or a definite miss settled for it), out of
		// sends, or gone from a complete search. It never moves to another
		// release and is not searched again on a timer.
		j.Status, j.Outcome = keep.JobFailed, keep.JobExhausted
		j.RetryAt, j.WaitUntil, j.WaitingSince, j.Park = time.Time{}, time.Time{}, time.Time{}, ""
	}
	j.SetSelectionStop(r.SelectionStop)
	j.SetAccountWait(r.WaitProviderID, r.WaitAccountFP, e.now, r.ReleaseDate)
	// A paid retry on a full account uses the normal rematch interval.
	// A short backoff would exhaust the job before it can show the wait.
	if j.Status == keep.JobParked && r.Settle != nil && r.Settle.AccountFull && j.WaitUntil.Before(e.now.Add(6*time.Hour)) {
		j.WaitUntil = e.now.Add(6 * time.Hour)
	}
	if picked && (j.Status == keep.JobParked || j.Status == keep.JobFailed) {
		j.Reason = keep.ReasonPicked
	}
	return j
}

// pickSpent reports whether the picked job j's release has a spent attempt
// (keep.Spent).
func pickSpent(j keep.Job) bool {
	p, ok := keep.ParsePick(j.ResumeRelease)
	return ok && keep.Spent(j.Attempts, p.Release)
}

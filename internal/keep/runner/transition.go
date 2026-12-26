package runner

import (
	"cmp"
	"errors"
	"math/rand/v2"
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
	Refused    // a remembered refusal, without a send
	Renumbered // the title's key is another episode's now, or nobody's
	verdicts   // how many there are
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
	// WaitNeed is what that account has to take (keep.Job.Needs), if the title waits for
	// nothing else.
	WaitNeed string
	// WaitSkip are the accounts that said no in this search (keep.SkipOf).
	WaitSkip string
	// WaitEnds is when something else ends that the title waits for: another title's add, a note.
	// For one that is not in line also a pause of another account. Zero if nothing is known.
	WaitEnds time.Time
	// StepsOut: nothing was sent, and the line would hand the title out again at once
	// (keep.Job.StepOut).
	StepsOut bool
	// Rests: the step did not search, for no account would take what it could find, or others
	// stand before it in the line. The job is as it was, but for its wait. Err names the time of
	// the account.
	Rests         bool
	SelectionStop string
	// StopUntil, with a SelectionStop, is when the title is tried again;
	// zero waits for evidence only.
	StopUntil time.Time
	Err       error
	// Source is when a source can be asked that the step's search went without, zero
	// for none or if nobody knows (lookAgain). Or when a title no longer waits for a better
	// release and takes a lesser one.
	Source time.Time
	// Unheard is what the job keeps of its question that no source answered, zero for none.
	Unheard keep.Unheard
	// Holds is set when the step did nothing with what it found: that source only waits
	// for its turn, which is near.
	Holds bool
	// Nobody is set when no source answered the step's search at all.
	Nobody  bool
	Publish Publication
	// Coverage lists, sorted and comma-joined, the Keep refusals the
	// search met (core.KeepCoverage kinds). A verdict records it.
	Coverage string
	// Release drops temporary local resources after commit, rollback or cancellation.
	Release func()
	// Goes: the job need not wait for an account, there are NZBs. Full: it ends,
	// its history cannot take what became of the release.
	Goes, Full bool
	// Unread: an account cannot be read, and the job went on with an NZB.
	Unread bool
	// Found names the eligible release execution selected whose add did
	// not put it on an account, FoundContent its info hash. Settlement
	// records it unless spent.
	Found, FoundContent string
	// PickPrivate reports that the pass saw a picked job's release as
	// private (the review or any sighting): resolve stores the pick as
	// private whatever else the result carries.
	PickPrivate bool
	// NoRoom: every account that takes adds is full, and until when. With a
	// Settle of an add that was refused for that, the account it went to counts.
	// Of a season's job also: a full one was not asked, and until when.
	NoRoom time.Time
	// Settle settles the step's open dispatch, in place of Publish: the
	// runner applies it and the job's continuation (Continuation) in one
	// transaction, keep.SettleDispatch, under the job's latest lease.
	Settle *keep.Settlement
	// Search is the search this step ran, if it answered, for the title's
	// history: recorded with the result unless BeginDispatch recorded it.
	Search *keep.HistorySearch
	// Others, with Downloading: the job waits for the add of another version of its title
	// (keep.Job.OthersUntil). While that is on its way it goes by Lent, what its search found;
	// nil if it has that already. With its last try it is lent that as well, for it asks nobody
	// after it. Spared: a source was left out of that to spare it for people.
	Others bool
	Lent   []keep.Pick
	Spared bool
	// Anew: that is on its way no more, or what it was lent came to nothing. Whatever else the step says,
	// the job has it no more.
	Anew bool
	// Round is the search that the step made, nil if it asked no source: for it had an answer
	// already, or needed none.
	Round *Round
	// Tried: an NZB was downloaded, whatever it was worth.
	Tried bool
}

type action uint8

const (
	claim action = iota
	take         // a claim of a job in line, whose own time has not come (keep.Job.InLine)
	join         // a claim for a turn in the round of another version (Round), whatever the job waits for
	renew
	finish
	cancel
	recoverExpired
	restart
	settle // a dispatch of the job settled: inline (running) or by reconciliation
)

// jitter is event.jitter for a step that ends now, a variable for tests alone.
var jitter = rand.Float64

type event struct {
	action  action
	node    string
	now     time.Time
	current bool
	result  Result
	jitter  float64 // [0,1)
	// Of a season's job, an upgrade and one that tries what the feeds brought: it has
	// an add open once this is stored. Of a season's: the reason that the one a
	// settlement closed ended for (keep.Settled.EndedBy).
	adding  bool
	endedBy string
	// Only lists want the title: finding no release makes it wait longer.
	listOnly bool
	unsent   bool // a settlement of an add of which nothing was sent
	full     bool // a settlement after which the title waits for an account with room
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
		j.SetAccountWait("", "", "", e.now, time.Time{})
		j.SetSelectionStop("")
	} else {
		switch e.action {
		case claim, take, join:
			if now := e.action == join || e.action == take && j.InLine(); running || e.node == "" || !now && (j.RetryAt.After(e.now) || j.Status == keep.JobParked && j.WaitUntil.After(e.now)) {
				return j, false
			}
			if j.Kind == keep.JobSeason && !e.adding && !e.now.Before(j.CreatedAt.Add(keep.SeasonJobWait)) {
				// Its time is over: nothing is sent now that was not before.
				j.EndSeason(waitedInVain(j, j.WaitAccountFP, e.now))
				break
			}
			if j.Kind == keep.JobUpgrade && !e.adding && !e.now.Before(j.UpgradeUntil()) {
				j.EndUpgrade()
				break
			}
			j.Status, j.OwnerNode = keep.JobRunning, e.node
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
// at once unless every account is full; a release keeps r's verdict. The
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
		full := s.Decision.Action == keep.DispatchClose && r.Settle != nil && !r.Settle.FullUntil.IsZero() && s.Full && !r.NoRoom.IsZero()
		switch a := s.Decision.Action; a {
		case keep.DispatchBind:
			r.Verdict = Matched
		case keep.DispatchFollow, keep.DispatchResume:
			r.Verdict = Downloading
		case keep.DispatchWait, keep.DispatchClose:
			if a == keep.DispatchClose && r.Settle != nil && !r.Settle.FullUntil.IsZero() {
				at := r.NoRoom
				if !s.Full || at.IsZero() {
					at, r.NoRoom = r.Settle.FullUntil, time.Time{}
				}
				r.Err = &core.SourceCooldownError{Until: at, Cause: core.ErrDownloadLimit}
				switch {
				case s.Full && (r.Goes || r.NoRoom.IsZero()):
					until = now // another account may take it now, or an NZB
				case !s.Full && !r.Goes && !j.TriesLeft(0):
					r.Verdict = Exhausted // it was charged, before keep/46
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
		next, ok := transition(j, event{action: settle, node: j.OwnerNode, now: now, current: s.Current, result: r, endedBy: s.EndedBy, listOnly: s.ListOnly,
			unsent: s.Decision.Action == keep.DispatchRelease, full: full, adding: s.Decision.Action != keep.DispatchBind && s.Decision.Action != keep.DispatchClose && s.Decision.Action != keep.DispatchRelease})
		if !ok {
			return keep.Job{}, keep.ErrStale
		}
		if _, fed := j.Fed(); fed {
			if _, fed = next.Fed(); !fed {
				return next, nil // it waits on as before (keep.Job.WaitOn)
			}
		}
		if next.Status == keep.JobParked && next.Park == "" && !until.IsZero() && (!next.InLine() || !until.After(now)) {
			next.RetryAt, next.WaitUntil = time.Time{}, until
		}
		return next, nil
	}
}

func resolve(j keep.Job, e event) keep.Job {
	r := e.result
	if r.Anew {
		j.ResumeRelease = keep.DropLent(j.ResumeRelease)
	}
	if r.Rests {
		return rest(j, e)
	}
	if r.Settle == nil { // the settlement has noted them (Settlement.Notes)
		j = keep.NoteAttempts(j, r.Attempts, e.now)
	}
	j.Found = r.Found != "" && !keep.Spent(j.Attempts, r.Found, r.FoundContent)
	_, fed := j.Fed()
	if fed && !goesOn(j, e) {
		if e.action == finish && (r.Verdict == NoRelease || r.Verdict == Exhausted && j.TriesLeft(0)) {
			j.RefuseFed(e.now) // the step went through all of the offer
		}
		if j.TriesLeft(0) {
			j.WaitOn()
			return j
		}
		r.Verdict, r.Err, r.SelectionStop = Exhausted, nil, "" // its tries are used, as any job's
	}
	searched, _ := j.NextSearch(e.listOnly, r.Nobody, e.now)
	before := j
	picked, season, upgrade := j.Reason == keep.ReasonPicked, j.Kind == keep.JobSeason, j.Kind == keep.JobUpgrade
	_, repairs := j.Repairs()
	if picked || season || repairs {
		// A retry may move an exact pick's probe cursor, never its identity;
		// private is sticky (keep.NextPick).
		j.ResumeRelease = keep.NextPick(j.ResumeRelease, r.ResumeRelease, r.PickPrivate)
	} else if !fed { // else the record is that of its wait
		// A definitive search supersedes the previous automatic choice.
		// A transient wait can resume where the last search stopped.
		record := j.ResumeRelease
		switch {
		case r.Verdict == Unreleased || r.Verdict == AwaitingAdd || r.Verdict == NoRelease || r.ResumeRelease != "":
			j.ResumeRelease = r.ResumeRelease
		}
		j.ResumeRelease = keep.WithAgainAt(keep.KeepAnswer(record, j.ResumeRelease), keep.AgainAt(record))
	}
	if !r.Unheard.At.IsZero() {
		var end time.Time
		if j.Kind == keep.JobUpgrade {
			end = j.UpgradeUntil()
		}
		r.Unheard.At = spread(r.Unheard.At, end, e)
	}
	j.ResumeRelease = keep.WithUnheard(j.ResumeRelease, r.Unheard)
	if r.Others && j.OthersUntil.IsZero() {
		j.OthersUntil = e.now.Add(keep.OthersWait)
	}
	if r.Lent != nil && r.Verdict != Matched {
		j.ResumeRelease = keep.WithAnswer(j.ResumeRelease, r.Lent, true)
		if r.Spared {
			j.ResumeRelease = keep.WithSpared(j.ResumeRelease)
		}
	}
	wasDownloading, foundNone := j.Outcome == keep.JobDownloading, j.Outcome == keep.JobNoRelease
	prior := j.Reason
	j.Status, j.Outcome, j.Reason = keep.JobParked, keep.JobWaiting, ""
	j.RetryAt, j.WaitUntil = time.Time{}, time.Time{}
	since := j.WaitingSince
	if foundNone != (r.Verdict == NoRelease) {
		since = time.Time{} // it was counted from another kind of wait
	}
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
		if r.Full || !upgrade && !j.TriesLeft(0) { // when an upgrade ends, upgradeEnds says
			j.Status = keep.JobFailed
			if r.Full && j.TriesLeft(0) {
				j.Reason = keep.ReasonFull
			}
		} else {
			j.WaitUntil = e.now.Add(24 * time.Hour)
		}
	case NoRelease, AddsOff:
		j.Outcome = keep.JobNoRelease
		if r.Verdict == AddsOff {
			j.Outcome = keep.JobAddsOff
		}
		wait := 6 * time.Hour
		if r.Verdict == NoRelease {
			j.WaitingSince, j.ResumeRelease = searched, keep.WithUnanswered(j.ResumeRelease, r.Nobody)
			wait = keep.NoReleaseWait(e.listOnly, searched, e.now)
		}
		j.WaitUntil = e.now.Add(wait)
	case AwaitingAdd, Picked:
		j.Reason = keep.ReasonAwaitingAdd
		if r.Verdict == Picked {
			j.Reason = keep.ReasonPicked
		}
		j.WaitUntil = e.now.Add(6 * time.Hour)
	case Refused:
		j.WaitUntil = e.now
		if r.Unread {
			j.Reason, j.WaitingSince = keep.ReasonAccountUnreadable, since // it still cannot be read
		}
		// A hold can have ended while the step ran: then it is tried at once.
		if j.Found && keep.HeldUntil(j.Attempts, r.Found, r.FoundContent, time.Time{}).IsZero() {
			// The refusal could not be recorded (attemptNotes), so the same
			// release would be asked again.
			j.WaitUntil = e.now.Add(24 * time.Hour)
		}
	case Renumbered:
		// Without a reason: a server from before keep/30 can lead next, and
		// it closes a job with one it does not know.
		j.WaitUntil = e.now.Add(6 * time.Hour)
	case Downloading:
		if since.IsZero() || !wasDownloading {
			since = e.now
		}
		j.WaitingSince = since
		j.Outcome = keep.JobDownloading
		j.WaitUntil = e.now.Add(keep.FollowDelay(e.now.Sub(since), e.jitter, false))
	default:
		if r.Verdict == AccountUnreadable || r.Unread {
			j.Reason = keep.ReasonAccountUnreadable
		} else if upgrade && r.WaitAccountFP != "" || r.WaitAccountFP == "" && errors.Is(r.Err, core.ErrWaitingForSlot) {
			j.Reason = keep.ReasonWaitingForSlot
		}
		// The wait for an account is one, whatever keeps that from taking the add. Any other of
		// a pick goes on from it: its reason does not tell them apart. For a pick none begins with
		// an answer to an add either: beside an account that cannot be read, a full one would start
		// its short retries anew each time that it says so.
		if of, was := r.WaitAccountFP != "", before.WaitsForAccount(); since.IsZero() || of && !was && (!picked || r.Settle == nil) || !of && !picked && (was || prior != j.Reason) {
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
			wait := keep.Backoff
			if errors.Is(r.Err, core.ErrWaitingForSlot) {
				wait = keep.SlotWait
			}
			j.WaitUntil = e.now.Add(wait(e.now.Sub(since), e.jitter))
		}
	}
	if (picked || repairs) && (r.Verdict == Refused || r.Verdict == Exhausted || r.Verdict == NoRelease || r.Verdict != Matched && pickSpent(j)) {
		// A pick that cannot be had ends: refused, spent (a charged
		// refusal, a failed send or a definite miss settled for it), out of
		// sends, or gone from a complete search. It never moves to another
		// release and is not searched again on a timer. Nor does a release that is
		// put back: when it is tried again its loss says (keep.RepairTorrent).
		j.Status, j.Outcome = keep.JobFailed, keep.JobExhausted
		j.RetryAt, j.WaitUntil, j.WaitingSince, j.Park = time.Time{}, time.Time{}, time.Time{}, ""
	}
	if repairs && !e.adding && j.Status == keep.JobParked && !r.NoRoom.IsZero() {
		j.RepairWithoutRoom(r.NoRoom)
	}
	if repairs && !e.adding && j.Status == keep.JobParked && (j.Sent() || j.Park != "" || !e.now.Before(j.CreatedAt.Add(keep.SeasonJobWait))) {
		// A repair sends once, whatever became of that, and waits a day at most
		// where nothing says until when. Else the other titles of its torrent
		// would wait with it for good: its loss is looked at again by the clock.
		j.Status, j.Outcome, j.Reason = keep.JobFailed, keep.JobExhausted, ""
		j.RetryAt, j.WaitUntil, j.WaitingSince, j.Park = time.Time{}, time.Time{}, time.Time{}, ""
	}
	if season {
		if what, until, over := seasonEnd(j, e); over {
			j.EndSeason(what, until)
			return j
		}
	}
	if at := r.Unheard.At; !at.IsZero() {
		switch asked := !before.Unheard().At.IsZero(); { // by itself: a turn of the list says at its end
		case upgrade && upgradeEnds(j, e) && at.Before(j.UpgradeUntil()):
			j.Outcome, j.WaitingSince, j.RetryAt, j.WaitUntil, j.Park = keep.JobWaiting, time.Time{}, time.Time{}, at, ""
			return j
		case asked && j.Outcome == keep.JobNoRelease && j.Status == keep.JobParked:
			j.RetryAt, j.WaitUntil = time.Time{}, at
		}
	}
	if upgrade && upgradeEnds(j, e) {
		if _, last := before.NextSearch(false, false, e.now); !lookAgain(&j, e, last) {
			j.EndUpgrade()
			return j
		}
		j.Outcome, j.WaitingSince = keep.JobWaiting, time.Time{}
		return j
	}
	j.StopSelection(r.SelectionStop, r.StopUntil)
	switch {
	case r.Holds:
		_, next := before.NextSearch(e.listOnly, false, e.now)
		lookAgain(&j, e, next)
	case e.adding || picked || j.Status != keep.JobParked:
	case r.Verdict == Retry && !j.RetryAt.IsZero(), r.Verdict == AddsOff, r.Verdict == NoRelease, r.Verdict == Unreleased, r.Verdict == Unverified, r.Verdict == Exhausted, r.Verdict == AwaitingAdd, j.Park != "":
		if lookAgain(&j, e, later(j.RetryAt, j.WaitUntil)) {
			r.WaitNeed = "" // it waits for a source as well
		}
	}
	if picked && (j.Status == keep.JobParked || j.Status == keep.JobFailed) {
		j.Reason = keep.ReasonPicked
	}
	j.SetAccountWait(r.WaitProviderID, r.WaitAccountFP, r.WaitNeed, e.now, r.ReleaseDate)
	stand(&j, e)
	switch {
	case e.adding:
	case upgrade:
		lookAtMost(&j, j.UpgradeLook(e.now))
	case season:
		lookAtMost(&j, j.CreatedAt.Add(keep.SeasonJobWait))
	}
	return j
}

// lookAtMost has a job claimed at that time once more, whatever it waits for.
func lookAtMost(j *keep.Job, last time.Time) {
	if j.Status == keep.JobParked && (j.WaitUntil.After(last) || j.RetryAt.After(last)) {
		j.Park, j.WaitUntil = "", last
		if j.RetryAt.After(last) {
			j.RetryAt = last
		}
	}
}

// rest is resolve for a step that did not search (Result.Rests): the job waits for an account,
// as before or from now on, and what it found and was told stays. If the rest names no account,
// the job goes on waiting for what it waited for, until then. An upgrade is over at its
// time (keep.Job.UpgradeUntil), whatever it rests for.
func rest(j keep.Job, e event) keep.Job {
	r := e.result
	if j.Kind == keep.JobUpgrade && !e.adding && !e.now.Before(j.UpgradeUntil()) {
		j.EndUpgrade()
		return j
	}
	if r.WaitAccountFP == "" {
		j.Status, j.Outcome = keep.JobParked, cmp.Or(j.Outcome, keep.JobWaiting)
		if r.Anew && j.Outcome == keep.JobDownloading {
			j.Outcome = keep.JobWaiting // what it waited for is on its way no more
		}
		j.RetryAt, j.WaitUntil = time.Time{}, later(core.SourceRetryAt(r.Err), e.now.Add(time.Second))
		if j.WaitingSince.IsZero() {
			j.WaitingSince = e.now
		}
		if j.Kind == keep.JobUpgrade && !e.adding {
			lookAtMost(&j, j.UpgradeLook(e.now))
		}
		return j
	}
	if j.WaitingSince = j.WaitsSince(); j.WaitingSince.IsZero() {
		j.WaitingSince = e.now
	}
	at := core.SourceRetryAt(r.Err)
	if at.UnixMilli() <= e.now.UnixMilli() {
		at = e.now.Add(time.Second)
	}
	j.Status, j.Outcome, j.RetryAt, j.WaitUntil = keep.JobParked, keep.JobWaiting, at, at
	switch {
	case j.Kind == keep.JobUpgrade:
		j.Reason = keep.ReasonWaitingForSlot
		lookAtMost(&j, j.UpgradeLook(e.now))
	case j.Reason != keep.ReasonPicked:
		j.Reason = ""
	}
	j.SetAccountWait(r.WaitProviderID, r.WaitAccountFP, r.WaitNeed, e.now, r.ReleaseDate)
	stand(&j, e)
	return j
}

// stand has the job stand in line if that is all that it waits for, or step out of it.
func stand(j *keep.Job, e event) {
	if !j.TriesLeft(0) && j.InLine() {
		j.WaitNeed = "" // no account can serve it
	}
	r := e.result
	j.Stand(r.WaitSkip, r.WaitEnds, e.now)
	if r.StepsOut && j.InLine() {
		j.StepOut(e.now.Add(vainFor))
	}
}

// goesOn reports whether a job that tries what the feeds brought (keep.Job.Fed) is
// still at it: it has a copy or an add open, or waits for that of another version, or its
// step was refused a release, or sent one in vain, and there can be another. After anything
// else it waits on as before the try, which ends as well with an add that a reading saw end
// later, and when no account is left with room: the leader sees to that.
func goesOn(j keep.Job, e event) bool {
	switch r := e.result; {
	case e.adding, r.Verdict == Matched, r.Others:
		return true
	case e.action == settle:
		return !e.unsent && !e.full && (r.Settle != nil || !j.TriesLeft(0))
	case r.Verdict == Refused:
		return !j.Found || !keep.HeldUntil(j.Attempts, r.Found, r.FoundContent, time.Time{}).IsZero()
	}
	return false
}

// seasonEnd is the one rule for how a season's job ends, what that is about and
// until when. It goes on while an add of it is open. Without one it is over once
// it has sent its release, whatever became of that, once the release cannot be
// had or its title cannot use it, and SeasonJobWait after it was made (waitedInVain). With
// a full account that was not asked (NoRoom) that is about the room.
func seasonEnd(j keep.Job, e event) (what keep.SeasonEnd, until time.Time, over bool) {
	r := e.result
	if r.Verdict == Matched || e.adding {
		return "", time.Time{}, false
	}
	if len(j.NZBs()) > 0 {
		return nzbsEnd(j, e)
	}
	last, _ := j.LastAttempt()
	switch {
	case !r.NoRoom.IsZero():
		return keep.EndNoRoom, r.NoRoom, true
	case j.Sent():
	case r.Verdict == Unreleased, r.Verdict == Renumbered, IsPermanent(r.Err) && r.SelectionStop == "":
		return keep.EndNothing, time.Time{}, true
	case r.Verdict == NoRelease, r.Verdict == Refused, r.Verdict == Exhausted, r.Verdict == AwaitingAdd, pickSpent(j), last.Holds(e.now):
	case !e.now.Before(j.CreatedAt.Add(keep.SeasonJobWait)):
		what, until = waitedInVain(j, r.WaitAccountFP, e.now)
		return what, until, true
	default:
		return "", time.Time{}, false
	}
	what, until = keep.EndOf(last, e.endedBy, e.now)
	return what, until, true
}

// waitedInVain is how the season's job j ends that has waited long enough, account the one
// that it waited for. If it has sent nothing for want of room, that is about the room, as
// with a full account that was not asked: all places of an account are taken, or the
// one that is left is for people (keep.ReasonWaitingForSlot), its adds are paced or
// paused, or it is full. It lasts as long as the last step was told, HeldFor at most.
func waitedInVain(j keep.Job, account string, now time.Time) (keep.SeasonEnd, time.Time) {
	if j.Sent() || j.Reason != keep.ReasonWaitingForSlot && account == "" {
		return keep.EndOf(keep.Attempt{}, "", now)
	}
	until := j.RetryAt
	if most := now.Add(keep.HeldFor); until.After(most) {
		until = most
	} else if until.Before(now) {
		until = now
	}
	return keep.EndNoRoom, until
}

// nzbsWait is how long a season's job with NZBs waits at a time. That is enough for a play
// to end, or another job's download of the same.
const nzbsWait = 10 * time.Minute

// nzbsEnd is seasonEnd for a job with NZBs, which goes on as a film's job does: with the
// next after one that is no good, and once a play is over. But it does not hold its place for
// longer than nzbsWait, whoever it waits for. The season has other releases, and comes back
// to these then.
func nzbsEnd(j keep.Job, e event) (what keep.SeasonEnd, until time.Time, over bool) {
	switch r := e.result; {
	case r.Verdict == Unreleased, r.Verdict == Renumbered, IsPermanent(r.Err):
		return keep.EndNothing, time.Time{}, true
	case r.Verdict == NoRelease, r.Verdict == Exhausted, r.Verdict == AwaitingAdd:
		return keep.EndEpisode, time.Time{}, true
	case !e.now.Before(j.CreatedAt.Add(keep.SeasonJobWait)):
		return keep.EndAccount, e.now.Add(keep.HeldFor), true
	case j.Park != "": // for a change that nobody can name a time for
		return keep.EndAccount, e.now.Add(keep.HeldFor), true
	}
	until = later(j.RetryAt, j.WaitUntil)
	return keep.EndAccount, until, until.After(e.now.Add(nzbsWait))
}

// lookAgain is the one rule for a source that was missing when a step ended with nothing
// to go on with, for a job that is looked at next at that time. It has j wait for the one
// look of its round (keep.Job.MayLook), spread a little. Without a look to come the round is over, and the record says no more of it.
// It is not over for a title that waits for room, for adds or for an account: that can be
// woken before its time, and has found something.
func lookAgain(j *keep.Job, e event, next time.Time) bool {
	at := e.result.Source
	switch {
	case j.Status == keep.JobParked && j.Park == "" && j.MayLook(at, next, e.now):
		at = spread(at, next, e)
		j.RetryAt, j.WaitUntil = time.Time{}, at
	case j.Park == "" && (e.result.Verdict == Retry || e.result.Verdict == AddsOff):
		return false
	default:
		at = time.Time{}
	}
	j.ResumeRelease = keep.WithAgainAt(j.ResumeRelease, at)
	return !at.IsZero()
}

// spread is at, or now, and a little more, so that jobs that wait for one source do not wake
// together, but never the end of what the job waits in, if it has one: at itself is before that.
func spread(at, end time.Time, e event) time.Time {
	d := max(0, at.Sub(e.now))
	later := e.now.Add(d + time.Duration(e.jitter*float64(min(d/32, 5*time.Minute)+time.Second)))
	if at = e.now.Add(d); !end.IsZero() && !later.Before(end) {
		return at
	}
	return later
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// upgradeEnds is the one rule for when an upgrade is over without a copy. It goes on
// while an add of it is open, and else for a day, or for as long as it may wait for another
// version (keep.Job.UpgradeUntil), while there is something left to try or to wait for: a
// release was refused, one is on its way for another title, a source or an account did not
// answer, or none has room. Anything else is an answer.
func upgradeEnds(j keep.Job, e event) bool {
	r := e.result
	switch {
	case r.Verdict == Matched, e.adding:
		return false
	case IsPermanent(r.Err), !e.now.Before(j.UpgradeUntil()):
		return true
	}
	switch r.Verdict {
	case Retry, Refused, Downloading, AccountUnreadable:
		return false
	}
	return true
}

// SearchSaid is the search of a step with result r for the history, nil without one. next
// is the job after it: of an upgrade that is over and had found something better, it has why
// that came to nothing.
func SearchSaid(next keep.Job, r Result) *keep.HistorySearch {
	if r.Search == nil || next.Kind != keep.JobUpgrade || next.Status != keep.JobFailed {
		return r.Search
	}
	said := *r.Search
	switch {
	case r.SelectionStop != "":
		said.Ended = string(keep.JobSelectionStopped)
	case r.Verdict == AddsOff:
		said.Ended = string(keep.JobAddsOff)
	case r.Verdict == AwaitingAdd:
		said.Ended = keep.ReasonAwaitingAdd
	case r.Verdict == AccountUnreadable || r.Unread:
		said.Ended = keep.ReasonAccountUnreadable
	default:
		said.Ended = string(keep.JobExhausted)
	}
	return &said
}

// pickSpent reports whether the exact release of job j has a spent attempt
// (keep.Spent).
func pickSpent(j keep.Job) bool {
	p, ok := keep.ParsePick(j.ResumeRelease)
	return ok && keep.Spent(j.Attempts, p.Release, p.Content)
}

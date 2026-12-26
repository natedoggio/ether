package keep

import "time"

// Kind is the state a kept title shows: Ready, Not held yet, or Needs you.
type Kind uint8

const (
	Ready Kind = iota + 1
	NotHeld
	NeedsYou
)

// Detail says what is happening while a title is not held yet.
type Detail uint8

const (
	NoDetail       Detail = iota
	Looking               // searching or adding
	LookingAnother        // the chosen release was lost or failed: finding another
	Downloading           // an uncached release is downloading on an account
	Waiting               // behind a Play, a paused account or provider pacing
	NotReleased           // nothing to find yet
	NoRelease
	AddsOff
	LeftList    // it left its list: nothing wants it, and nothing comes in place of a copy that went
	Unconfirmed // a kept NZB that is still to be found on the present providers
	Refused     // a person blocked its copy, and nothing gets it another now
)

// Need is the one reason a title needs the owner.
type Need uint8

const (
	NoNeed                Need = iota
	NeedNothingAdded           // every acceptable release was tried or the cap was reached
	NeedGoneFromAccount        // the chosen release left the account and nothing is putting it back
	NeedAccountFullPaused      // waited on a full or paused account past the bound on waits
	NeedPinUnavailable         // the title's pinned release cannot be had
	NeedRemovedRepeatedly      // lost again and again: put back once a day at most
	NeedSelectFiles
	NeedFailedOnAccount // the provider marks the chosen release's copy failed and nothing is replacing it
	NeedRenumbered      // its number is another episode's now, or nobody's, and its own cannot be followed
)

// State is a kept title's state: Detail is set for NotHeld, Need for
// NeedsYou, neither for Ready.
type State struct {
	Kind   Kind
	Detail Detail
	Need   Need
}

var (
	kindNames   = [...]string{"", "ready", "not-held", "needs-you"}
	detailNames = [...]string{"", "looking", "looking-another", "downloading", "waiting", "not-released", "no-release", "adds-off", "left", "unconfirmed", "refused"}
	needNames   = [...]string{"", "nothing-added", "gone-from-account", "account-full-or-paused", "pin-unavailable", "removed-repeatedly", "select-files", "failed-on-account", string(needRenumbered)}
)

// String is the stored and logged form: "ready", "not-held/looking",
// "needs-you/gone-from-account".
func (s State) String() string {
	name := func(names []string, i int) string {
		if i < len(names) {
			return names[i]
		}
		return "unknown"
	}
	switch s.Kind {
	case NotHeld:
		return name(kindNames[:], int(s.Kind)) + "/" + name(detailNames[:], int(s.Detail))
	case NeedsYou:
		return name(kindNames[:], int(s.Kind)) + "/" + name(needNames[:], int(s.Need))
	}
	return name(kindNames[:], int(s.Kind))
}

// RouteStatus is what the last account reads said about one route.
type RouteStatus string

const (
	RoutePresent RouteStatus = "present" // listed on the account, or served at once
	RouteCached  RouteStatus = "cached"  // a service without items says it can serve it
	RoutePending RouteStatus = "pending" // added, still downloading
	RouteFailed  RouteStatus = "failed"  // listed, marked failed by two whole reads
	RouteGone    RouteStatus = "gone"    // absent from two complete reads: lost
)

// JobOutcome is the latest word from the keep's job.
type JobOutcome string

const (
	JobNone             JobOutcome = ""                // no job, or it finished
	JobLooking          JobOutcome = "looking"         // searching or adding
	JobLookingAnother   JobOutcome = "looking-another" // replacing a lost or failed release
	JobDownloading      JobOutcome = "downloading"     // left an uncached release downloading
	JobWaiting          JobOutcome = "waiting"         // a wait: behind a Play, paused account, pacing
	JobWaitedTooLong    JobOutcome = "waited-too-long" // the wait outlasted its bound
	JobExhausted        JobOutcome = "exhausted"       // nothing could be added
	JobNoRelease        JobOutcome = "no-release"
	JobAddsOff          JobOutcome = "adds-off"
	JobSelectionStopped JobOutcome = "selection-stopped"
	JobUnreleased       JobOutcome = "unreleased" // the title is not out yet
)

var jobOutcomes = []JobOutcome{JobNone, JobLooking, JobLookingAnother, JobDownloading, JobWaiting, JobWaitedTooLong, JobExhausted, JobUnreleased, JobNoRelease, JobAddsOff, JobSelectionStopped}

// Pin is the title's pin as the keep sees it.
type Pin uint8

const (
	PinNone        Pin = iota // no pin
	PinHeld                   // a pin that resolves
	PinUnavailable            // a strict pin whose release cannot be had
)

// Loss rules: the third loss of a kept title within the window is told to the
// owner, and from then on it is put back once a day at most.
const (
	RepeatedLosses = 3
	LossWindow     = 30 * 24 * time.Hour
)

// FileRoute describes a single route for the bound file. A selection
// from another route cannot supply coverage for this one.
type FileRoute struct {
	Status RouteStatus
	Covers bool
}

// Repair is what becomes of a title whose copy is gone and that has no job.
type Repair uint8

const (
	RepairNone    Repair = iota // nothing puts it back by itself
	RepairQueued                // it has its turn later
	RepairAddsOff               // the account takes no adds
	RepairLost                  // the account it was lost on is not in use any more
	RepairAnother               // it gets another release
)

// Input is everything State reads. Routes are the bound hold's routes
// (empty when nothing is bound); Losses is LossesWithin's count.
type Input struct {
	Bound   bool
	Routes  []FileRoute
	Job     JobOutcome
	Pin     Pin
	Payload bool // the release's payload (torrent descriptor or NZB) is stored
	Losses  int
	Repair  Repair
	// Unconfirmed: the bound file of an NZB is not known to be whole on the present
	// Usenet providers (TitleRow.NZB): they are others now, an article was missing
	// once, or the stored NZB describes the file otherwise.
	Unconfirmed bool
	// Refused: a person blocked the copy (TitleLoss.Cause). It is none, wherever it is.
	Refused bool
	// Renumbered: the title waits for the owner since its episode was
	// renumbered (TitleRow.RenumberedAt).
	Renumbered bool
	// Rests: nothing wants the title, a list only keeps what is held of it (restsSQL).
	Rests bool
}

// held is the routes taken together.
type held uint8

const (
	heldNone      held = iota // no route recorded
	heldPresent               // some route present or cached
	heldPending               // only downloading
	heldGone                  // every route lost, or every one that had this file
	heldUncovered             // no known selection, lost ones included, has this file
	heldFailed                // the covering copies left are failed on the provider
)

var heldNames = [...]string{"none", "present", "pending", "gone", "uncovered", "failed"}

func (h held) String() string { return heldNames[h] }

// routesHeld takes the routes together. A single miss preserves the
// previous status, including a pending download.
func routesHeld(routes []FileRoute) held {
	if len(routes) == 0 {
		return heldNone
	}
	left, lost, pending, failed := false, false, false, false
	for _, r := range routes {
		left = left || r.Status != RouteGone
		switch {
		case !r.Covers:
		case r.Status == RoutePresent, r.Status == RouteCached:
			return heldPresent
		case r.Status == RoutePending:
			pending = true
		case r.Status == RouteFailed:
			failed = true
		case r.Status == RouteGone:
			lost = true
		}
	}
	switch {
	case pending:
		return heldPending
	case failed:
		return heldFailed
	case left && !lost:
		return heldUncovered
	}
	return heldGone
}

// view is Input with the routes taken together: the whole of what the
// rules read.
type view struct {
	bound   bool
	held    held
	job     JobOutcome
	pin     Pin
	payload bool
	losses  int
	repair  Repair
	moved   bool
	rests   bool
	unsure  bool
	refused bool
}

// StateOf is a kept title's state. It is pure: no clock, no I/O.
func StateOf(in Input) State {
	return decide(view{bound: in.Bound, held: routesHeld(in.Routes), job: in.Job, pin: in.Pin, payload: in.Payload, losses: in.Losses, repair: in.Repair, moved: in.Renumbered, rests: in.Rests, unsure: in.Unconfirmed, refused: in.Refused})
}

// decide applies the rules in order; the first that matches wins.
func decide(v view) State {
	needs := func(n Need) State { return State{Kind: NeedsYou, Need: n} }
	notHeld := func(d Detail) State { return State{Kind: NotHeld, Detail: d} }
	gone, failed := v.bound && v.held == heldGone, v.bound && v.held == heldFailed
	ready := v.bound && v.held == heldPresent && v.payload && !v.moved && !v.refused
	switch {
	// Nobody has anything to see to where nothing is wanted.
	case v.rests && ready && v.pin != PinUnavailable:
		return State{Kind: Ready}
	case v.rests && v.held == heldPending && !v.refused:
		return notHeld(Downloading)
	case v.rests:
		return notHeld(LeftList)
	// A strict pin comes first: the keep cannot hold anything else.
	case v.pin == PinUnavailable:
		return needs(NeedPinUnavailable)
	// Bound, on an account, payload stored: plays without a search.
	case ready:
		return State{Kind: Ready}
	case v.job == JobSelectionStopped:
		return needs(NeedSelectFiles)
	case v.job == JobExhausted:
		return needs(NeedNothingAdded)
	case v.job == JobWaitedTooLong:
		return needs(NeedAccountFullPaused)
	// Before what became of the copy: it may be another episode's.
	case v.job == JobNone && v.moved:
		return needs(NeedRenumbered)
	case v.job == JobNone && (gone || !v.bound) && v.losses >= RepeatedLosses:
		return needs(NeedRemovedRepeatedly)
	case v.bound && v.held == heldNone && v.job == JobNone && v.repair == RepairLost:
		return needs(NeedGoneFromAccount)
	case v.bound && (v.held != heldPending || v.refused) && v.job == JobNone && v.repair == RepairAnother:
		return notHeld(LookingAnother)
	case v.refused && v.job == JobNone && v.repair == RepairQueued:
		return notHeld(Waiting)
	case v.refused && v.job == JobNone && v.repair == RepairAddsOff:
		return notHeld(AddsOff)
	case v.refused && v.job == JobNone:
		return notHeld(Refused)
	case v.bound && v.job == JobNone && v.unsure:
		return notHeld(Unconfirmed)
	case (gone || failed) && v.job == JobNone && v.repair == RepairQueued:
		return notHeld(Waiting)
	case (gone || v.bound && v.held == heldNone) && v.job == JobNone && v.repair == RepairAddsOff:
		return notHeld(AddsOff)
	case gone && v.job == JobNone:
		return needs(NeedGoneFromAccount)
	case failed && v.job == JobNone:
		return needs(NeedFailedOnAccount)
	case v.job == JobUnreleased && !v.bound:
		return notHeld(NotReleased)
	case v.job == JobDownloading, v.held == heldPending && !v.refused:
		return notHeld(Downloading)
	case v.job == JobNoRelease:
		return notHeld(NoRelease)
	case v.job == JobAddsOff:
		return notHeld(AddsOff)
	case v.job == JobWaiting:
		return notHeld(Waiting)
	case v.job == JobLookingAnother, gone, failed, v.refused:
		return notHeld(LookingAnother)
	}
	return notHeld(Looking)
}

// LossesWithin counts the losses inside the window ending at now.
func LossesWithin(losses []time.Time, now time.Time) int {
	n := 0
	for _, at := range losses {
		if !at.After(now) && now.Sub(at) < LossWindow {
			n++
		}
	}
	return n
}

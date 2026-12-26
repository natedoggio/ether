package match

import (
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What becomes of a release follows from what each account is for it, and never from
// the order of the accounts. That only says who is asked first (whoseTurn). So there are
// three steps: stand has one word for each account, tally makes a set of them, and
// decide, which sees no more than that, has the rule.

// stand is what an account is for one release.
type stand int

const (
	isFree     stand = iota // it may be asked
	saidNoToIt              // to an add of this job or its season; until: a season asks it again
	hasIt                   // it answered an add that the torrent is there, under an item that is not Keep's
	keptOut                 // it did not get it done, or said no, for another job (keep.Exclusion)
	unfinished              // that, and its unfinished item is there: nothing is sent
	stoppedIt               // it has its add open for another title, stopped at the file selection
	isUnread                // it cannot be read, or did not say before the add whether it can take one
	isFull                  // it has no room
	roomSoon                // it has room in the time that a title waits for that
	isPaused                // it takes no add before a time
	noAddLeft               // it had the release, and the job has no add left for another
	holdsIt                 // hasIt, said before anything was sent
	refusesIt               // it does not take the release, said before anything was sent
	takesNone               // it takes no add now
	trialStays              // that, for a setting (debrid.KeepStopTrial)
	neverTakes              // no title waits for it (debrid.KeepInventory.NoAdds)
	notCached               // it has no items, and does not have it cached now (served.go). until: it said nothing of it
	stands
)

// accountStand is what the account a is, until when if that is known, and why.
type accountStand struct {
	a     debrid.KeepInventory
	is    stand
	until time.Time
	why   error
	met   string // for a pick: what the account had done with the torrent for others (keep.Exclusion.Reason)
}

// stand is what a is for the release before it is asked, by all that this step knows.
func (p *pass) stand(j keep.Job, a debrid.KeepInventory, id, hash string, size int64, w *walk, now time.Time) accountStand {
	as := func(is stand, until time.Time) accountStand { return accountStand{a: a, is: is, until: until} }
	if a.Cached != nil { // it is asked, and nothing is ever sent to it
		switch {
		case a.NoAdds:
			return as(neverTakes, time.Time{})
		case a.Left:
			return accountStand{a: a, is: isUnread, why: fmt.Errorf("keep: the account %s cannot be read: %w", a.ProviderID, a.Err)}
		}
		return as(isFree, time.Time{})
	}
	there, picked := p.stands(a, hash), j.Reason == keep.ReasonPicked
	x, out := p.excluded[keep.OpenContent{ContentKey: hash, AccountFP: a.Fingerprint}]
	if x.SendOnly() && (x.Passed || there) {
		out = false // what is there is followed, and nothing is sent (keep.BeginDispatch)
	}
	if !a.NoAdds {
		if !there {
			if is, until := toldSeason(j, a.Fingerprint, now); is != isFree {
				return as(is, until)
			}
			if !picked && j.SaidNo(id, hash, size, a.Fingerprint) {
				return as(saidNoToIt, now.Add(keep.ExcludedFor))
			}
			if !j.TriesLeft(0) {
				return as(noAddLeft, time.Time{}) // whatever ends there, it is not asked again
			}
			if at := j.There(id, hash, a.Fingerprint); at.After(now) {
				return as(hasIt, at)
			}
		}
		switch {
		case !out || x.Passed || x.Over:
		case x.Until.IsZero() && j.SaidNo(id, hash, size, a.Fingerprint):
			return as(saidNoToIt, time.Time{}) // to this pick
		default:
			return as(keptOut, x.Until) // no time: for this pick, though it said no to no add of it
		}
		if a.Left {
			return accountStand{a: a, is: isUnread, why: fmt.Errorf("keep: the account %s cannot be read: %w", a.ProviderID, a.Err)}
		}
	}
	if w.stopped[keep.OpenContent{ContentKey: hash, AccountFP: a.Fingerprint}] {
		return as(stoppedIt, now.Add(keep.HeldFor)) // before the add: it costs nothing and clears no shared note
	}
	if a.NoAdds {
		return as(isFree, time.Time{}) // it says itself that it takes none
	}
	if out && there {
		return p.unfinished(a, x, picked, now)
	}
	if until := w.rooms.full[a.CredentialFP]; !until.IsZero() {
		if !soon(until, p.waitsSince()) {
			return as(isFull, until)
		}
		return as(roomSoon, until)
	}
	return as(isFree, time.Time{})
}

// unfinished: a still has the unfinished item that it does not get done, and nothing is
// sent. A pick has met that there now, and does not ask there again. Any other title
// looks again as rarely as for a release passed over.
func (p *pass) unfinished(a debrid.KeepInventory, x keep.Exclusion, picked bool, now time.Time) accountStand {
	if picked {
		return accountStand{a: a, is: unfinished, met: x.Reason}
	}
	return accountStand{a: a, is: unfinished, until: now.Add(keep.HeldFor)}
}

// toldSeason is what the account answered an add of the torrent in an earlier job of
// j's season, and until when it is not asked again, whatever is allowed by now; isFree
// if it did not.
func toldSeason(j keep.Job, account string, now time.Time) (stand, time.Time) {
	if j.Kind != keep.JobSeason {
		return isFree, time.Time{}
	}
	of, _ := keep.ParsePick(j.ResumeRelease)
	for _, n := range of.No {
		switch until := n.Ends(); {
		case n.Account != account || !until.After(now):
		case n.No == keep.NoThere:
			return hasIt, until
		default:
			return saidNoToIt, until
		}
	}
	return isFree, time.Time{}
}

// tally is what the accounts are for a release as a set: whether there is one of a
// kind, and the earliest that this ends.
type tally struct {
	is [stands]bool
	at [stands]time.Time
}

func tallied(of []accountStand) (t tally) {
	for _, s := range of {
		if t.is[s.is] = true; !s.until.IsZero() {
			t.at[s.is] = sooner(t.at[s.is], s.until)
		}
	}
	return t
}

// answered reports that an account answered an add of the release with a no, or that
// the torrent is there already, and may have used its turn with that. A refusal before
// anything is sent is none.
func (t tally) answered() bool { return t.is[saidNoToIt] || t.is[hasIt] || t.is[noAddLeft] }

// whoseTurn is the account to ask now, or that the job waits for now; -1: none. This is the
// one place in which the order of the accounts counts, and it is the owner's.
//
// The exception: while no account has answered an add of the job, for this release or
// another one, the first one that is paused or has room soon has its turn as a free one
// has, and the whole job waits for it, though one after it may be free. The owner's
// first account is worth a wait of a few minutes (waitedFor), whatever it cannot take the
// add for, and all its waits together, for the title waits since then. For longer the next
// one that is free is asked, and if none is, the job waits for the one that takes an add
// first. Once one has answered, the free ones are all asked first, and what is left of the
// others is a question for decide.
func whoseTurn(of []accountStand, answered bool, since time.Time) int {
	answered = answered || tallied(of).answered()
	next := slices.IndexFunc(of, func(s accountStand) bool {
		return s.is == isFree || !answered && (s.is == roomSoon || s.is == isPaused && soon(s.until, since))
	})
	if next < 0 && !answered && tallied(of).is[isPaused] { // with none but full ones other releases have their turn
		for i, s := range of {
			if (s.is == isPaused || s.is == isFull) && (next < 0 || s.until.Before(of[next].until)) {
				next = i
			}
		}
	}
	return next
}

// soon reports that a title that has waited since then still waits until then for an account,
// and asks no other one meanwhile.
func soon(until, since time.Time) bool { return !until.After(since.Add(waitedFor)) }

// asker is what decide knows beside the accounts: whose release it is, and the rules of
// the job itself.
type asker struct {
	picked, season bool
	others         time.Time // until when it waits for what cannot be asked, once one has answered (keep.Job.WaitsForOthers)
	unread         bool      // an NZB need not wait any more for an account that cannot be read
	room           time.Time // the first full account has room, for any release
	now            time.Time
}

// fate is what becomes of a release that no account is asked for now.
type fate int

const (
	goesOn     fate = iota // it may be taken at a time, or once an account can be read. The next release has its turn
	nothing                // no account is left for it: the next release, and nothing is noted
	waitsRoom              // the job waits for room
	waitsPause             // or for a paused account
	waitsRead              // or until an account can be read
	rests                  // the season's job is over, and asks for the release again at a time
	passedOver             // that is noted, for a time
	isSpent                // no account takes it
	waitsTrial             // a setting keeps it from being tried
	pickFails              // the pick failed wherever it could go
	addsOff                // no account takes an add
)

// ruling is what decide says of a release.
type ruling struct {
	fate
	until  time.Time
	by     stand // what ends then
	unread bool  // goesOn: an account that cannot be read may take it, and is waited for
	room   bool  // goesOn: a full one may
}

// decide is the rule for a release that no account is asked for now.
//
//	who is left                      | somebody answered an add  | nobody has
//	---------------------------------+---------------------------+------------------------------
//	full                             | goes on; waits for it     | the same
//	room soon                        | the same                  | the job waits for it (whoseTurn)
//	kept out by another job          | goes on; at its end       | goes on; looks after 6 hours
//	has it, by its answer            | goes on; at its end       |
//	paused for up to 15 minutes      | goes on; for 6 hours      | the job waits for it (whoseTurn)
//	paused for longer                | the same                  | the next free one is asked, and
//	                                 |                           | without one the job waits for it
//	unread, stopped, unfinished, or  | goes on; for 6 hours      | the job waits for it, or for
//	has it before a send             |                           | 6 hours it is passed over
//	nobody                           | nothing, or spent         | spent
//	nobody, but a service without    | nothing: the next search  | the same
//	items does not have it cached    | asks it again             |
//	the same, and it said nothing    | goes on; is asked again   | the same
//	of it                            | soon                      |
//
// This is of the release. The six hours after an answer run from the first no in the
// job, for all that cannot be asked and for all its releases together. A job looks after
// six hours at the latest at what another job keeps out. A pick goes on to nothing: it
// waits, and fails if a service without items is all there is to take it. A season's job ends, and its season goes on.
func decide(t tally, q asker) ruling {
	v := decideAdds(t, q)
	if !t.is[notCached] {
		return v
	}
	switch v.fate {
	case nothing, isSpent, waitsTrial, pickFails, addsOff: // the others do not take it
		switch {
		case q.picked && (t.is[takesNone] || v.fate != addsOff):
			return v
		case q.picked:
			return ruling{fate: pickFails}
		}
		v = ruling{fate: nothing}
	}
	if at := t.at[notCached]; !at.IsZero() && (v.fate == nothing || v.fate == goesOn && (v.until.IsZero() || at.Before(v.until))) {
		v.fate, v.until, v.by = goesOn, at, notCached // not every account has answered
	}
	return v
}

// decideAdds is decide for the accounts that take an add.
func decideAdds(t tally, q asker) ruling {
	later := q.now.Add(keep.HeldFor)
	kept, at := t.at[keptOut], time.Time{}
	if kept.After(later) && !q.season {
		kept = later
	}
	by := isFree
	add := func(is stand, until time.Time) {
		if t.is[is] && !until.IsZero() && (at.IsZero() || until.Before(at)) {
			at, by = until, is
		}
	}
	full := t.is[isFull] || t.is[roomSoon]
	off := t.is[takesNone] || t.is[trialStays]
	if t.answered() && !q.picked {
		add(hasIt, t.at[hasIt])
		add(keptOut, kept)
		add(isFull, q.room)
		add(roomSoon, q.room)
		waits := false // for what cannot be asked
		for _, is := range []stand{isPaused, stoppedIt, unfinished, holdsIt, isUnread} {
			waits = waits || t.is[is]
		}
		over := !q.season && !q.others.IsZero() && !q.others.After(q.now)
		if waits && !over {
			add(isPaused, t.at[isPaused])
			add(stoppedIt, later)
			add(unfinished, later)
			add(holdsIt, t.at[holdsIt])
			if q.season {
				add(isUnread, later)
			}
			if !q.season && !at.IsZero() && at.After(q.others) && !q.others.IsZero() {
				at = q.others
			}
		}
		if q.season && !full {
			if add(saidNoToIt, t.at[saidNoToIt]); at.IsZero() {
				at = later
			}
			return ruling{fate: rests, until: at, by: by}
		}
		if unread := t.is[isUnread] && !over && !q.season; unread || !at.IsZero() {
			return ruling{fate: goesOn, until: at, by: by, unread: unread, room: full}
		}
		if (t.is[refusesIt] || off) && !waits {
			return ruling{fate: isSpent}
		}
		return ruling{fate: nothing} // the history says who is not asked again; another account may come
	}
	// As long as nobody has answered an add, and for a pick.
	barred := t.is[keptOut] || t.is[unfinished] || q.picked && t.is[saidNoToIt]
	free := kept
	if t.is[unfinished] && (free.IsZero() || t.at[unfinished].Before(free)) {
		free = t.at[unfinished]
	}
	here := t.at[hasIt] // a pick's
	if t.is[holdsIt] {
		here = sooner(here, t.at[holdsIt])
	}
	if barred && !q.picked && (t.is[refusesIt] || !here.IsZero()) {
		// It is noted as what ends: it must not be asked for again before, on any way
		// back to this release, nor be spent for the account it is barred from now.
		here = sooner(here, free)
	}
	add(keptOut, free)
	add(unfinished, free)
	add(holdsIt, here)
	add(hasIt, here)
	add(stoppedIt, later)
	add(isPaused, t.at[isPaused])
	switch {
	case full && !t.is[isUnread]:
		// It was not asked, so whatever the others said the release is neither spent nor
		// held. It is not noted either: to ask them again sends nothing, and there may be
		// another account by then.
		if q.picked {
			return ruling{fate: waitsRoom, until: at, by: by}
		}
		if at.IsZero() || q.room.Before(at) {
			at, by = q.room, isFull
		}
		return ruling{fate: goesOn, until: at, by: by, room: true}
	case t.is[isPaused]:
		if t.is[isUnread] && later.Before(at) {
			at, by = later, isUnread
		}
		return ruling{fate: waitsPause, until: at, by: by}
	case t.is[stoppedIt] && (q.picked || !barred || !t.is[refusesIt]):
		return ruling{fate: goesOn, until: later, by: stoppedIt}
	case !here.IsZero():
		return ruling{fate: passedOver, until: here, by: hasIt}
	case t.is[isUnread] && full && q.season:
		return ruling{fate: waitsRoom} // it ends, and not for its release
	case t.is[isUnread]:
		// Another release may go to an account that can be read. This one is not
		// refused: not every account was asked.
		if (t.is[refusesIt] || t.is[notCached] || barred || q.unread) && !q.picked {
			return ruling{fate: goesOn, unread: true}
		}
		return ruling{fate: waitsRead}
	case barred && !q.picked:
		return ruling{fate: goesOn, until: free, by: keptOut}
	case t.is[refusesIt]:
		return ruling{fate: isSpent}
	case t.is[trialStays]:
		return ruling{fate: waitsTrial}
	case barred && !off:
		return ruling{fate: pickFails}
	case t.is[noAddLeft]:
		return ruling{fate: nothing}
	}
	return ruling{fate: addsOff}
}

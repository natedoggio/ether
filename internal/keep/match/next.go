package match

import (
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// state is what may be done with a candidate now.
type state int

const (
	canGo    state = iota
	there          // another version of the title has it, or gets it, or it is an NZB that is stored: it costs nothing
	busy           // as every NZB until a known time: somebody plays, or no provider answers
	waits          // until a known time, and its quality is worth the wait, but for what is there
	unproven       // only without a proof that it is whole, and so after all others
	notNow         // not taken now, whatever the reason, and only an upgrade holds out for it
	theirs         // another version has it where it cannot be seen now, and the upgrade still waits for those (keep.Job.OthersUntil)
	spent          // never by this job
)

// choice is a candidate as next sees it.
type choice struct {
	state   state
	quality int       // equal for releases the profile holds for one quality
	until   time.Time // when a candidate that waits or is not taken now may be; zero: not known
}

// hunt says what a job does while the best that it found cannot be had now.
type hunt int

const (
	misses   hunt = iota // the title has no copy: it waits for little, and takes what another version has
	holdsOut             // an upgrade, for most of its day: it takes nothing lesser, whatever the reason
	takesAny             // an upgrade after that: the best that can be had now
)

// hunts is what the job j does.
func (p *pass) hunts(j keep.Job, now time.Time) hunt {
	switch {
	case p.up == nil || p.up.lost:
		return misses
	case now.Before(j.HoldsUntil()):
		return holdsOut
	}
	return takesAny
}

// next is the candidate to take now, -1 for none. all is ranked, and qualities
// come in the order of their best candidate, though they may be mixed. Of a
// quality, the best that can go is taken; if none can and one is waited for,
// nothing lesser is taken either. again is the earliest time one of the others
// may be taken.
//
// What nobody can prove comes after all that is there, can go or is waited for, of
// whatever quality: a lesser copy that is whole can still be upgraded.
//
// What is there goes before the others of its quality, for it costs neither an add nor a
// download. A title that misses its copy takes it once none of a higher one can go now, also
// while one of those is waited for: a better one can come by an upgrade. But not while a better
// one is busy: that is soon over. holding: an upgrade takes nothing because it holds out for a
// better one.
func next(all []choice, h hunt) (take int, again time.Time, holding bool) {
	for _, c := range all {
		if (c.state == busy || c.state == waits || c.state == notNow || c.state == theirs) && !c.until.IsZero() {
			again = sooner(again, c.until)
		}
	}
	best := func(quality int, s state) int {
		for i, c := range all {
			if c.quality == quality && c.state == s {
				return i
			}
		}
		return -1
	}
	seen, waited, last := map[int]bool{}, false, -1
	for _, c := range all {
		if seen[c.quality] {
			continue
		}
		seen[c.quality] = true
		if take = best(c.quality, there); take >= 0 {
			return take, again, false
		}
		if waited {
			continue
		}
		if take = best(c.quality, canGo); take >= 0 {
			return take, again, false
		}
		stays := best(c.quality, busy) >= 0
		waited = best(c.quality, waits) >= 0
		switch {
		case best(c.quality, theirs) >= 0:
			return -1, again, true
		case h == holdsOut && (stays || waited):
			return -1, again, true
		case h == misses && stays:
			return -1, again, false
		case h == misses && waited:
			continue // from here on only for what is there
		}
		waited = false
		if last < 0 {
			last = best(c.quality, unproven)
		}
		if h == holdsOut && best(c.quality, notNow) >= 0 {
			return -1, again, true
		}
	}
	if waited {
		return -1, again, false
	}
	return last, again, false
}

// choices is what j may do with each candidate, after what this step has
// learned (w). nzbs: the list has one Keep could take, eligible: it has any
// release at all that Keep could take.
func (p *pass) choices(j keep.Job, candidates []core.Release, w *walk, now time.Time) (all []choice, nzbs, eligible bool) {
	all = make([]choice, len(candidates))
	same := p.sameQuality()
	var kinds []int                                            // the best candidate of each quality
	addsOff := w.off != nil && w.off.Verdict == runner.AddsOff // by a setting: nobody holds out for that
	for i, rel := range candidates {
		c := &all[i]
		c.quality = i
		if same != nil {
			for _, k := range kinds {
				if same(w.profile, candidates[k], rel) {
					c.quality = k
					break
				}
			}
		}
		if c.quality == i {
			kinds = append(kinds, i)
		}
		usenet := rel.Protocol == core.ProtocolUsenet
		c.state = spent
		if usenet && !p.nzbs() || !usenet && (rel.Protocol != core.ProtocolTorrent || !torrentHash(rel.TorrentInfoHash())) {
			continue
		}
		eligible, nzbs = eligible || w.put == "" || rel.TorrentInfoHash() != w.put, nzbs || usenet
		if c.state = notNow; usenet && w.there {
			continue
		}
		hash := ""
		if !usenet {
			if hash = rel.TorrentInfoHash(); !p.marked.Allows(hash, "") || p.wrong[hash] {
				c.state = spent // never added and never waited for: match has noted it (keep.WrongFile)
				continue
			}
		}
		if p.up != nil && !j.MayTry(rel.ID, hash) {
			c.state = spent
			continue
		}
		held := keep.HeldUntil(j.Attempts, rel.ID, hash, now)
		learned, known := w.learned[i]
		if _, has := w.offers[hash]; has || p.others[hash] && len(w.open[hash]) > 0 && !known {
			c.state = there // not if it was tried and its account cannot be read
			if !has && j.OthersOver(now) {
				c.state = spent
			}
			continue
		}
		if p.others[hash] && len(w.open[hash]) == 0 && p.up != nil && !p.up.lost {
			// Its account cannot be read now, or this step would see it. It is not added once more.
			if c.until = now.Add(time.Hour); j.OthersUntil.After(now) {
				c.state = theirs
			}
			continue
		}
		if !usenet && (j.OthersOver(now) && len(w.open[hash]) > 0 || p.loading[hash]) {
			c.state = spent // it is another's, and the job has waited for those (keep.Job.OthersUntil)
			continue
		}
		behind := isUnproven(j.Attempts, rel) && j.Reason != keep.ReasonPicked
		if p.up == nil && !j.TriesLeft(0) && !behind || behind && j.Kind == keep.JobSeason {
			// It takes what is there or has cost its try, and tries nothing more. A season's
			// job leaves one that nobody can prove to the season, which may have another.
			c.state = spent
			continue
		}
		w.unasked = w.unasked || !usenet && !j.Refused(rel.ID, hash) && !keep.Spent(j.Attempts, rel.ID, hash)
		shut, isShut := w.closed[rel.IndexerID]
		isShut = isShut && usenet && !w.stored[i]
		switch {
		case !held.IsZero() && usenet && !behind && !young(j, rel, now):
			c.state, c.until = waits, held
		case !held.IsZero():
			c.until = held
		case isShut && !behind && !shut.never && now.Before(j.CreatedAt.Add(waitsBetter)):
			c.state = waits // nobody knows when it can be had by whom it is for then
		case isShut:
			if shut.never {
				c.state = spent // nobody holds out for that
			}
		case known:
			if c.until = learned; w.no[i] || !usenet && addsOff {
				c.state = spent
			}
		case keep.Spent(j.Attempts, rel.ID, hash):
			c.state = spent
		case !usenet && addsOff:
			c.state = spent
		case !usenet && !w.any && (w.off != nil || w.unread):
		case !usenet && !w.rooms.none.IsZero():
			c.until = w.rooms.none
		case behind && !w.nzbs.IsZero():
			c.until = w.nzbs // nothing waits for it
		case usenet && !w.nzbs.IsZero():
			c.state, c.until = busy, w.nzbs
		case behind, usenet && slices.ContainsFunc(j.NZBs(), func(p keep.Pick) bool { return p.Unproven && p.Release == rel.ID }):
			c.state = unproven
		case w.stored[i]:
			c.state = there
		default:
			c.state = canGo
		}
	}
	return all, nzbs, eligible
}

// waitsBetter is how long after its job was made a title takes nothing lesser because the indexer
// of something better hands out no NZB: one can have none left whenever it is asked. The better
// one can come by an upgrade then.
const waitsBetter = 24 * time.Hour

// closed says of an indexer that it hands out no NZB today to whom it is for, and whether that is
// so on any day. It is known for one step, and never noted: who waits for a title changes.
type closed struct{ never bool }

// young reports whether rel is held as a new post that lacks an article (nzbSpreads). It is
// looked at once more then, and nothing waits for it: a better one can come by an upgrade.
func young(j keep.Job, rel core.Release, now time.Time) bool {
	return slices.ContainsFunc(j.Attempts, func(a keep.Attempt) bool { return a.ReleaseID == rel.ID && a.Saved && a.Holds(now) })
}

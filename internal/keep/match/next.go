package match

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// state is what may be done with a candidate now.
type state int

const (
	canGo    state = iota
	there          // another version of the title has it, or gets it: no add of its own
	busy           // as every NZB until a known time: somebody plays, or no provider answers
	waits          // until a known time, and its quality is worth the wait, but for what is there
	unproven       // only without a proof that it is whole, and so after all others
	notNow         // not taken now, and nothing lesser waits for it
	spent          // never by this job
)

// choice is a candidate as next sees it.
type choice struct {
	state   state
	quality int       // equal for releases the profile holds for one quality
	until   time.Time // when a candidate that waits or is not taken now may be; zero: not known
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
// What another version has goes before the others of its quality, for it costs no add. It
// is taken once none of a higher one can go now, also while one of those is waited for: a
// better one can come by an upgrade. But not while a better one is busy: that is soon over.
func next(all []choice) (take int, again time.Time) {
	for _, c := range all {
		if (c.state == busy || c.state == waits || c.state == notNow) && !c.until.IsZero() {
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
			return take, again
		}
		if waited {
			continue
		}
		if take = best(c.quality, canGo); take >= 0 {
			return take, again
		}
		if best(c.quality, busy) >= 0 {
			return -1, again
		}
		waited = best(c.quality, waits) >= 0 // from here on only for what is there
		if last < 0 {
			last = best(c.quality, unproven)
		}
	}
	if waited {
		return -1, again
	}
	return last, again
}

// choices is what j may do with each candidate, after what this step has
// learned (w). nzbs: the list has one Keep could take, eligible: it has any
// release at all that Keep could take.
func (p *pass) choices(j keep.Job, candidates []core.Release, w *walk, now time.Time) (all []choice, nzbs, eligible bool) {
	all = make([]choice, len(candidates))
	same := p.sameQuality()
	var kinds []int // the best candidate of each quality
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
		c.state = notNow
		if usenet && !p.nzbs() || !usenet && (rel.Protocol != core.ProtocolTorrent || !torrentHash(rel.TorrentInfoHash())) {
			continue
		}
		eligible, nzbs = eligible || w.put == "" || rel.TorrentInfoHash() != w.put, nzbs || usenet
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
			continue
		}
		behind := usenet && keep.Unproven(j.Attempts, rel.ID) && j.Reason != keep.ReasonPicked
		switch {
		case !held.IsZero() && usenet && !behind:
			c.state, c.until = waits, held
		case !held.IsZero():
			c.until = held
		case known:
			c.until = learned
		case keep.Spent(j.Attempts, rel.ID, hash):
			c.state = spent
		case !usenet && (w.off != nil || w.unread):
		case !usenet && j.AddsSpent():
			if j.CountsAnew() {
				c.until = w.rooms.soon // zero: never
			}
		case !usenet && !w.rooms.none.IsZero():
			c.until = w.rooms.none
		case behind && !w.nzbs.IsZero():
			c.until = w.nzbs // nothing waits for it
		case usenet && !w.nzbs.IsZero():
			c.state, c.until = busy, w.nzbs
		case behind:
			c.state = unproven
		default:
			c.state = canGo
		}
	}
	return all, nzbs, eligible
}

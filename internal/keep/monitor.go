package keep

import (
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Policy is what of a show is kept.
type Policy struct {
	All      bool  // every season, new ones too
	Seasons  []int // without All: these seasons, each with the episodes it is still to get
	Future   bool  // and whatever airs from the day of Since on
	Since    time.Time
	Specials bool // season 0, which nothing else brings in
}

// Member is an episode of a show as a policy sees it.
type Member struct {
	Season int
	Choice *bool // the episode's own on or off
	// AirsAt is the latest the episode can have come out, or will: what a
	// policy's Since is held against (see members). Zero is not known.
	AirsAt time.Time
	Out    bool // it is out already, whatever AirsAt says
}

// Clause is the part of a policy that decided about an episode.
type Clause string

const (
	ByChoice   Clause = "choice"
	BySpecials Clause = "specials"
	BySeason   Clause = "season"
	ByFuture   Clause = "future"
	// ByAbsence: the catalogue does not list the episode, so no policy wants it.
	ByAbsence Clause = "not-listed"
)

// Monitored is the one rule for whether a policy keeps an episode, aired or
// not, and the clause that decided. An episode that is left out as old stays
// so when it is released or the show ends; only a date filled in or corrected
// later can change the answer.
func Monitored(p Policy, m Member) (bool, Clause) {
	switch {
	case m.Choice != nil:
		return *m.Choice, ByChoice
	case m.Season == 0:
		return p.Specials, BySpecials
	case p.chooses(m.Season):
		return true, BySeason
	case !p.Future:
		return false, BySeason
	}
	// Most dates are whole days: what is dated the day of Since may be out
	// only later that day. What is out and has no date is not to come, and a
	// release of it that is found later does not make it new.
	return !m.Out && (m.AirsAt.IsZero() || !m.AirsAt.Before(p.Since.UTC().Truncate(24*time.Hour))), ByFuture
}

// chooses reports whether the policy keeps the season as a whole.
func (p Policy) chooses(season int) bool {
	if season == 0 {
		return p.Specials
	}
	return p.All || slices.Contains(p.Seasons, season)
}

// Aired reports whether the episode is out at now.
func (m Member) Aired(now time.Time) bool {
	return m.Out || !m.AirsAt.IsZero() && !m.AirsAt.After(now)
}

// members are the episodes of a stored list as a policy sees them, and for
// each of its seasons what an episode missing from it is like. It keeps two
// facts apart.
//
// The latest an episode can have come out is its date, or when a playable
// release of it was recorded if that was earlier. A release says no more than
// that: it may be found long after. So for an episode without a date it is the
// earliest of its release and of what is known the same way of every episode
// after it, of its season or a later one. Specials are not numbered in the
// order they air, so the others tell nothing about them.
//
// An episode is out once that time has passed. One without a date is out also
// when the show has ended or it was entered by hand, even if a later episode
// has a date to come. An episode whose date cannot be read is dated by its
// release and the later episodes in the same way, but it does have a date:
// that the show ended or it was entered by hand does not say it is out.
func members(l core.EpisodeList) (episodes []Member, missing map[int]Member) {
	episodes = make([]Member, len(l.Episodes))
	missing = make(map[int]Member, len(l.Seasons))
	var next time.Time // the earliest of the episodes gone through
	for i := len(l.Episodes) - 1; i >= 0; i-- {
		e := l.Episodes[i]
		m := Member{Season: e.Season, AirsAt: earliest(e.AirDate, e.PlayableAt)}
		if e.Season > 0 {
			next = earliest(next, m.AirsAt)
		}
		if e.AirDate.IsZero() {
			if e.Season > 0 {
				m.AirsAt = next
			}
			m.Out = !e.Unread && (l.Ended || e.Manual)
		}
		episodes[i] = m
	}
	next, i := time.Time{}, len(l.Episodes)-1
	for _, s := range slices.Backward(l.Seasons) {
		m := Member{Season: s.Season}
		if s.Season > 0 {
			for ; i >= 0 && l.Episodes[i].Season > s.Season; i-- {
				next = earliest(next, earliest(l.Episodes[i].AirDate, l.Episodes[i].PlayableAt))
			}
			m.AirsAt = next
		}
		missing[s.Season] = m
	}
	return episodes, missing
}

// earliest is the earlier of two times; zero is not known.
func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

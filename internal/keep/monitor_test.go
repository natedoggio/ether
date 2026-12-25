package keep

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func day(n int) time.Time { return time.Date(2026, 1, n, 0, 0, 0, 0, time.UTC) }

// Which episodes a policy keeps, clause by clause: an episode's own choice,
// then specials, then its season, then what is new.
func TestMonitored(t *testing.T) {
	on, off := true, false
	since := day(10).Add(15 * time.Hour)
	all := Policy{All: true}
	second := Policy{Seasons: []int{2}}
	secondAndNew := Policy{Seasons: []int{2}, Future: true, Since: since}
	onlyNew := Policy{Future: true, Since: since}
	for _, tc := range []struct {
		name string
		p    Policy
		m    Member
		want bool
		by   Clause
	}{
		{"its own on wins over the season", second, Member{Season: 1, Choice: &on, AirsAt: day(1)}, true, ByChoice},
		{"its own off wins over all seasons", all, Member{Season: 1, Choice: &off, AirsAt: day(1)}, false, ByChoice},
		{"its own on wins over no specials", all, Member{Choice: &on}, true, ByChoice},
		{"its own off wins over specials", Policy{All: true, Specials: true}, Member{Choice: &off}, false, ByChoice},

		{"all seasons are not the specials", all, Member{AirsAt: day(1)}, false, BySpecials},
		{"a new special is not a new episode", onlyNew, Member{AirsAt: day(20)}, false, BySpecials},
		{"season 0 is no chosen season", Policy{Seasons: []int{0}}, Member{AirsAt: day(1)}, false, BySpecials},
		{"specials", Policy{Specials: true}, Member{AirsAt: day(1)}, true, BySpecials},
		{"specials to come", Policy{Specials: true}, Member{}, true, BySpecials},

		{"all seasons, out", all, Member{Season: 7, AirsAt: day(1)}, true, BySeason},
		{"all seasons, to come, future off", all, Member{Season: 7, AirsAt: day(20)}, true, BySeason},
		{"a chosen season, out", second, Member{Season: 2, AirsAt: day(1)}, true, BySeason},
		{"a chosen season, to come", second, Member{Season: 2, AirsAt: day(20)}, true, BySeason},
		{"a chosen season, no date", second, Member{Season: 2}, true, BySeason},
		{"a chosen season, before since", secondAndNew, Member{Season: 2, AirsAt: day(1)}, true, BySeason},
		{"another season, to come, future off", second, Member{Season: 3, AirsAt: day(20)}, false, BySeason},
		{"specials are no season", Policy{Specials: true}, Member{Season: 1, AirsAt: day(1)}, false, BySeason},
		{"nothing chosen", Policy{}, Member{Season: 1}, false, BySeason},

		{"another season, out before", secondAndNew, Member{Season: 1, AirsAt: day(1)}, false, ByFuture},
		{"out the day before", onlyNew, Member{Season: 1, AirsAt: day(10).Add(-time.Second)}, false, ByFuture},
		{"dated that day", onlyNew, Member{Season: 1, AirsAt: day(10)}, true, ByFuture},
		{"after it", onlyNew, Member{Season: 1, AirsAt: since.Add(time.Second)}, true, ByFuture},
		{"no time known", onlyNew, Member{Season: 3}, true, ByFuture},
		{"out, no time known", onlyNew, Member{Season: 3, Out: true}, false, ByFuture},
		{"out, a release of it found after", onlyNew, Member{Season: 3, AirsAt: day(20), Out: true}, false, ByFuture},
		{"out, no time known, a chosen season", secondAndNew, Member{Season: 2, Out: true}, true, BySeason},
		{"out, no time known, all seasons", Policy{All: true, Future: true, Since: since}, Member{Season: 2, Out: true}, true, BySeason},
		{"out, no time known, its own on", onlyNew, Member{Season: 3, Choice: &on, Out: true}, true, ByChoice},
	} {
		if got, by := Monitored(tc.p, tc.m); got != tc.want || by != tc.by {
			t.Errorf("%s: %v by %q, want %v by %q", tc.name, got, by, tc.want, tc.by)
		}
	}
}

// When an episode is out: by its date, by a release of it, or by what aired
// after it.
func TestMembersAired(t *testing.T) {
	now := day(15)
	ep := func(season, episode int, date time.Time) core.ListedEpisode {
		return core.ListedEpisode{Season: season, Episode: episode, AirDate: date}
	}
	playable := func(e core.ListedEpisode, at time.Time) core.ListedEpisode { e.PlayableAt = at; return e }
	manual := func(e core.ListedEpisode) core.ListedEpisode { e.Manual = true; return e }
	unread := func(e core.ListedEpisode) core.ListedEpisode { e.Unread = true; return e }
	none := time.Time{}
	for _, tc := range []struct {
		name  string
		ended bool
		eps   []core.ListedEpisode // the first is asked about
		at    time.Time
		aired bool
	}{
		{name: "a past date", eps: []core.ListedEpisode{ep(1, 1, day(1))}, at: day(1), aired: true},
		{name: "this moment", eps: []core.ListedEpisode{ep(1, 1, now)}, at: now, aired: true},
		{name: "a date to come", eps: []core.ListedEpisode{ep(1, 1, day(20))}, at: day(20)},
		{name: "a date to come, in a show that ended", ended: true, eps: []core.ListedEpisode{ep(1, 1, day(20))}, at: day(20)},
		{name: "released before its date", eps: []core.ListedEpisode{playable(ep(1, 1, day(20)), day(14))}, at: day(14), aired: true},
		{name: "released after its date", eps: []core.ListedEpisode{playable(ep(1, 1, day(2)), day(14))}, at: day(2), aired: true},
		{name: "no date, released", eps: []core.ListedEpisode{playable(ep(1, 1, none), day(14))}, at: day(14), aired: true},
		{name: "no date, released, a later one was out before", eps: []core.ListedEpisode{playable(ep(1, 1, none), day(14)), ep(1, 2, day(3))}, at: day(3), aired: true},
		{name: "no date, released, a later season was out before", eps: []core.ListedEpisode{playable(ep(1, 1, none), day(14)), ep(2, 1, day(3))}, at: day(3), aired: true},
		{name: "no date, released, a later one was released before", eps: []core.ListedEpisode{playable(ep(1, 1, none), day(14)), playable(ep(1, 2, none), day(12))}, at: day(12), aired: true},
		{name: "dated, a later one was out before", eps: []core.ListedEpisode{ep(1, 1, day(14)), ep(1, 2, day(3))}, at: day(14), aired: true},
		{name: "no date", eps: []core.ListedEpisode{ep(1, 1, none)}},
		{name: "no date, only an earlier one is out", eps: []core.ListedEpisode{ep(1, 2, none), ep(1, 1, day(1))}},
		{name: "no date, a later one is out", eps: []core.ListedEpisode{ep(1, 1, none), ep(1, 2, none), ep(1, 3, day(9)), ep(1, 4, day(12))}, at: day(9), aired: true},
		{name: "no date, a later one is to come", eps: []core.ListedEpisode{ep(1, 1, none), ep(1, 2, day(20))}, at: day(20)},
		{name: "no date, a later season is out", eps: []core.ListedEpisode{ep(1, 9, none), ep(2, 1, day(3))}, at: day(3), aired: true},
		{name: "no date, a special is out", eps: []core.ListedEpisode{ep(1, 1, none), ep(0, 5, day(3))}},
		{name: "no date, the show ended", ended: true, eps: []core.ListedEpisode{ep(1, 3, none), ep(1, 1, day(1)), ep(1, 2, day(8))}, aired: true},
		{name: "no date in a show that ended", ended: true, eps: []core.ListedEpisode{ep(1, 1, none), ep(1, 2, none)}, aired: true},
		{name: "no date, the show ended, a later one is to come", ended: true, eps: []core.ListedEpisode{ep(1, 1, none), ep(1, 2, day(20))}, at: day(20), aired: true},
		{name: "no date, by hand, a later one is to come", eps: []core.ListedEpisode{manual(ep(1, 1, none)), manual(ep(1, 2, day(20)))}, at: day(20), aired: true},
		{name: "a date nobody can read, by hand", eps: []core.ListedEpisode{unread(manual(ep(1, 1, none)))}},
		{name: "a date nobody can read, the show ended", ended: true, eps: []core.ListedEpisode{unread(ep(1, 1, none))}},
		{name: "a date nobody can read, a later one is out", eps: []core.ListedEpisode{unread(ep(1, 1, none)), ep(1, 2, day(9))}, at: day(9), aired: true},
		{name: "no date, by hand", eps: []core.ListedEpisode{manual(ep(1, 1, none))}, aired: true},
		{name: "a date to come, by hand", eps: []core.ListedEpisode{manual(ep(1, 1, day(20)))}, at: day(20)},
		{name: "a special with a date", eps: []core.ListedEpisode{ep(0, 1, day(2))}, at: day(2), aired: true},
		{name: "a special without, a later number is out", eps: []core.ListedEpisode{ep(0, 1, none), ep(0, 2, day(2)), ep(1, 1, day(2))}},
		{name: "a special without, released, a later number was out before", eps: []core.ListedEpisode{playable(ep(0, 1, none), day(14)), ep(0, 2, day(2))}, at: day(14), aired: true},
		{name: "a special without, the show ended", ended: true, eps: []core.ListedEpisode{ep(0, 1, none), ep(1, 1, day(2))}, aired: true},
	} {
		l := core.EpisodeList{Ended: tc.ended, Episodes: sortedEpisodes(tc.eps)}
		got, _ := members(l)
		for i, e := range l.Episodes {
			if e.Season != tc.eps[0].Season || e.Episode != tc.eps[0].Episode {
				continue
			}
			if m := got[i]; m.Season != e.Season || !m.AirsAt.Equal(tc.at) || m.Aired(now) != tc.aired {
				t.Errorf("%s: %+v aired %v, want %v aired %v", tc.name, m, m.Aired(now), tc.at, tc.aired)
			}
		}
	}
}

// The episodes missing from a season are as old as the seasons after it say.
// That the show ended does not date them: the last dates may be missing too.
func TestMissingEpisodesAreDatedByLaterSeasons(t *testing.T) {
	l := core.EpisodeList{Ended: true, Seasons: []core.ListedSeason{{Season: 0}, {Season: 1}, {Season: 2}, {Season: 3}},
		Episodes: []core.ListedEpisode{{Season: 2, Episode: 1, AirDate: day(4)}, {Season: 2, Episode: 2, AirDate: day(6)}}}
	_, missing := members(l)
	for season, at := range map[int]time.Time{0: {}, 1: day(4), 2: {}, 3: {}} {
		if m, ok := missing[season]; !ok || m.Season != season || !m.AirsAt.Equal(at) || m.Out {
			t.Errorf("season %d: %+v, want %v", season, m, at)
		}
	}
}

// However what is known of a show grows - a release is found, the show ends,
// time passes, in any order - an episode that was left out as old never
// becomes wanted, and one that is out never is to come again.
func TestMonitoredHoldsAsEvidenceGrows(t *testing.T) {
	p := Policy{Future: true, Since: day(10)}
	released := func(i int) func(*core.EpisodeList, time.Time) {
		return func(l *core.EpisodeList, now time.Time) {
			if l.Episodes[i].PlayableAt.IsZero() {
				l.Episodes[i].PlayableAt = now
			}
		}
	}
	steps := []func(*core.EpisodeList, time.Time){released(0), released(1), released(2), released(3),
		func(l *core.EpisodeList, _ time.Time) { l.Ended = true }}
	dates := []time.Time{{}, day(3), day(9), day(14), day(30)}
	var orders func(done, left []int, use func([]int))
	orders = func(done, left []int, use func([]int)) {
		if len(left) == 0 {
			use(done)
		}
		for i := range left {
			rest := append(append([]int{}, left[:i]...), left[i+1:]...)
			orders(append(append([]int{}, done...), left[i]), rest, use)
		}
	}
	for _, manual := range []bool{false, true} {
		for _, second := range dates {
			for _, third := range dates {
				orders(nil, []int{0, 1, 2, 3, 4}, func(order []int) {
					l := core.EpisodeList{Episodes: []core.ListedEpisode{{Season: 0, Episode: 1, Manual: manual}, {Season: 1, Episode: 1, Manual: manual},
						{Season: 1, Episode: 2, AirDate: second, Manual: manual}, {Season: 2, Episode: 1, AirDate: third, Manual: manual}}}
					var old, out [4]bool
					for n := 0; n <= len(order); n++ {
						now := day(8 + 2*n)
						if n > 0 {
							steps[order[n-1]](&l, now)
						}
						ms, _ := members(l)
						for i, m := range ms {
							kept, _ := Monitored(p, m)
							if i > 0 && old[i] && kept {
								t.Fatalf("dates %v %v, steps %v: after %d the old episode %d is wanted: %+v", second, third, order, n, i, m)
							}
							if out[i] && !m.Aired(now) {
								t.Fatalf("dates %v %v, steps %v: after %d episode %d is to come again: %+v", second, third, order, n, i, m)
							}
							old[i], out[i] = !kept, m.Aired(now)
						}
					}
				})
			}
		}
	}
}

func sortedEpisodes(eps []core.ListedEpisode) []core.ListedEpisode {
	out := append([]core.ListedEpisode(nil), eps...)
	for i := range out {
		for j := i; j > 0 && (out[j].Season < out[j-1].Season || out[j].Season == out[j-1].Season && out[j].Episode < out[j-1].Episode); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

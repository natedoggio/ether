package keep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// updateWorld is a term's ShowUpdates and a catalogue that notes what it is asked.
type updateWorld struct {
	*ShowUpdates
	t       *testing.T
	clock   *testClock
	lists   map[core.RatingKey]core.EpisodeList
	next    map[core.RatingKey]time.Duration // how long a refreshed show is fresh
	failing map[core.RatingKey]error
	asked   []string
}

func newUpdateWorld(t *testing.T) *updateWorld {
	s, _, clock := newTestStore(t)
	w := &updateWorld{t: t, clock: clock, lists: map[core.RatingKey]core.EpisodeList{}, next: map[core.RatingKey]time.Duration{}, failing: map[core.RatingKey]error{}}
	w.term(s)
	return w
}

// term begins another term of the leader, which knows nothing of the last one.
func (w *updateWorld) term(s *Store) {
	w.ShowUpdates = &ShowUpdates{Store: s,
		Episodes: func(_ context.Context, show core.RatingKey) (core.EpisodeList, error) {
			l, there := w.lists[show]
			if !there {
				return l, core.ErrNotFound
			}
			l.Seasons = slices.Clone(l.Seasons)
			return l, nil
		},
		Refresh: func(_ context.Context, show core.RatingKey) (time.Time, error) {
			w.asked = append(w.asked, fmt.Sprintf("refresh %d", show.TMDB()))
			next := w.next[show]
			if next == 0 {
				return time.Time{}, w.failing[show]
			}
			return w.clock.db.Add(next), w.failing[show]
		},
		Load: func(_ context.Context, show core.RatingKey, seasons []int) (int, error) {
			loaded := 0
			for i, s := range w.lists[show].Seasons {
				if slices.Contains(seasons, s.Season) && s.Count > 0 && w.failing[core.SeasonKey(show.TMDB(), s.Season)] == nil {
					w.lists[show].Seasons[i].Whole = true
					loaded++
				}
			}
			w.asked = append(w.asked, fmt.Sprintf("load %d %v", show.TMDB(), seasons))
			var failed error
			for _, n := range seasons {
				failed = errors.Join(failed, w.failing[core.SeasonKey(show.TMDB(), n)])
			}
			return loaded, failed
		}}
}

// keep keeps a show of which so many seasons are known and none is loaded.
func (w *updateWorld) keep(n int64, p Policy, seasons int) Keep {
	w.t.Helper()
	l := core.EpisodeList{Show: core.ShowKey(n), Listed: true}
	for i := range seasons {
		l.Seasons = append(l.Seasons, core.ListedSeason{Season: i + 1, Count: 2})
	}
	w.lists[l.Show] = l
	return must(w.Store.keepShow(w.t.Context(), Keep{TitleKey: l.Show, Profile: "HD"}, ShowPolicy{Policy: p, Feeds: true, Auto: true}, keeper.reason(), nil))
}

// work has turns until none is due, and returns what was asked and how long there
// is nothing to do.
func (w *updateWorld) work() (string, time.Duration) {
	w.t.Helper()
	w.asked = nil
	for range 99 {
		did, wait, err := w.Next(w.t.Context())
		if err != nil {
			w.t.Fatal(err)
		}
		if !did {
			return strings.Join(w.asked, ", "), wait
		}
	}
	w.t.Fatal("the work does not end")
	return "", 0
}

func (w *updateWorld) expect(when, asked string, wait time.Duration) {
	w.t.Helper()
	if got, d := w.work(); got != asked || d != wait {
		w.t.Errorf("%s: %q, then %s; want %q, then %s", when, got, d, asked, wait)
	}
}

func (w *updateWorld) sleep(d time.Duration) { w.clock.db = w.clock.db.Add(d) }

func (w *updateWorld) looks(k Keep) (looks int64) {
	w.t.Helper()
	check(w.t, w.Store.db.QueryRowContext(w.t.Context(), `SELECT looks FROM keep_titles WHERE id=?`, k.ID).Scan(&looks))
	return looks
}

var allSeasons = Policy{All: true, Future: true, Since: testEpoch}

// A show that is kept is refreshed and gets the seasons its policy wants at once,
// is looked at for it, and has its next turn a day later.
func TestShowUpdatesLoadWhatIsWanted(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name   string
		policy Policy
		asked  string
	}{
		{"all", allSeasons, "refresh 1, load 1 [1 2 3]"},
		{"one season", Policy{Seasons: []int{2}}, "refresh 1, load 1 [2]"},
		// When their episodes came out is known only once they are loaded.
		{"what is new", Policy{Future: true, Since: testEpoch}, "refresh 1, load 1 [1 2 3]"},
		{"specials nobody lists", Policy{Specials: true}, "refresh 1"},
	} {
		w := newUpdateWorld(t)
		w.expect(tc.name+": before", "", 0)
		k := w.keep(1, tc.policy, 3)
		before := w.looks(k)
		w.expect(tc.name, tc.asked, day)
		if got := w.looks(k); got != before+1 {
			t.Errorf("%s: looked at %d times", tc.name, got-before)
		}
		w.sleep(day)
		w.expect(tc.name+": a day later", "refresh 1", day)
	}
}

// What is known of old episodes keeps a season from being loaded for new ones.
func TestShowUpdatesPassOverOldSeasons(t *testing.T) {
	w := newUpdateWorld(t)
	w.keep(1, Policy{Future: true, Since: testEpoch}, 2)
	l := w.lists[core.ShowKey(1)]
	l.Episodes = []core.ListedEpisode{{Key: core.EpisodeKey(1, 2, 1), Season: 2, Episode: 1, AirDate: testEpoch.AddDate(-1, 0, 0)}}
	w.lists[l.Show] = l
	if got, _ := w.work(); got != "refresh 1, load 1 [2]" {
		t.Error(got)
	}
}

// A season that lacks episodes for good is offered to the catalogue at each turn,
// which has it already and is asked for nothing: that starts no turn of its own.
func TestShowUpdatesEnd(t *testing.T) {
	w := newUpdateWorld(t)
	k := w.keep(1, allSeasons, 1)
	w.lists[k.TitleKey].Seasons[0].Count = 0
	w.expect("announced", "refresh 1, load 1 [1]", 24*time.Hour)
	check(t, w.Store.LookAt(t.Context(), k.TitleKey))
	w.sleep(updatePause)
	w.expect("looked at", "load 1 [1]", 24*time.Hour-updatePause)
}

// A round of many shows has a pause after each, that no wake cuts short, and
// begins with what was kept last. A show that a person changes meanwhile has the
// next turn, and one that ended long ago is refreshed when its time has come.
func TestShowUpdatesRound(t *testing.T) {
	const day = 24 * time.Hour
	w := newUpdateWorld(t)
	var keeps []Keep
	for n := range int64(4) {
		k := w.keep(n+1, Policy{Seasons: []int{1}}, 0)
		w.lists[k.TitleKey] = core.EpisodeList{Show: k.TitleKey, Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: 2, Whole: true}, {Season: 2, Count: 2}}}
		keeps = append(keeps, k)
	}
	w.next[core.ShowKey(3)] = 180 * day
	w.expect("first", "refresh 4", updatePause)
	w.sleep(updatePause - time.Millisecond)
	check(t, w.Store.LookAt(t.Context(), core.ShowKey(4))) // a wake
	w.expect("a wake in the pause", "", time.Millisecond)
	w.sleep(time.Millisecond)
	w.expect("second", "refresh 3", updatePause)
	w.sleep(updatePause)
	all := allSeasons
	must(Service{Store: w.Store}.EditShow(t.Context(), actor(2, "sources.manage"), keeps[0].ID, must(w.Store.Get(t.Context(), keeps[0].ID)).Revision, ShowEdit{Policy: &all}))
	w.expect("a person", "refresh 1, load 1 [2]", updatePause)
	w.sleep(updatePause)
	w.expect("last", "refresh 2", day-3*updatePause)
	for _, want := range []string{"refresh 4", "refresh 1", "refresh 2", "refresh 4"} {
		_, wait := w.work()
		w.sleep(wait)
		if got, _ := w.work(); got != want {
			t.Errorf("the next days: %q, want %q", got, want)
		}
	}
	w.sleep(180 * day)
	var got []string
	for range 4 {
		asked, wait := w.work()
		got = append(got, asked)
		w.sleep(wait)
	}
	if !slices.Contains(got, "refresh 3") {
		t.Errorf("half a year later: %v", got)
	}
	// Whoever leads next goes round again, and nobody asks for a show that is not
	// kept any more.
	must(w.Store.pool.Exec(`DELETE FROM keep_reasons WHERE keep_id<>?`, keeps[1].ID))
	w.term(w.Store)
	w.expect("a new term", "refresh 2", day)
	must(w.Store.pool.Exec(`DELETE FROM keep_reasons`))
	w.expect("nothing kept", "", 0)
}

// A provider that fails, for the show or for one of its seasons, puts the show off
// by one rule. What did load is looked at, and what is fresh is not asked for
// again. A wake is no reason to try, a change of the show is one, once.
func TestShowUpdatesPutOff(t *testing.T) {
	away := errors.New("away")
	for _, tc := range []struct {
		name          string
		key           core.RatingKey
		first, again  string
		looks, repeat int64
	}{
		{"the show", core.ShowKey(1), "refresh 1", "refresh 1", 0, 0},
		{"a season", core.SeasonKey(1, 2), "refresh 1, load 1 [1 2]", "load 1 [2]", 1, 0},
	} {
		w := newUpdateWorld(t)
		k := w.keep(1, allSeasons, 2)
		w.failing[tc.key] = away
		before := w.looks(k)
		w.expect(tc.name, tc.first, 10*time.Minute)
		if got := w.looks(k) - before; got != tc.looks {
			t.Errorf("%s: looked at %d times", tc.name, got)
		}
		w.sleep(updatePause)
		w.expect(tc.name+", a wake", "", 10*time.Minute-updatePause)
		check(t, w.Store.LookAt(t.Context(), k.TitleKey))
		w.expect(tc.name+", a change", tc.again, 20*time.Minute)
		waits := []time.Duration{40 * time.Minute, 80 * time.Minute, 160 * time.Minute, 320 * time.Minute, 640 * time.Minute, 1280 * time.Minute, 24 * time.Hour, 24 * time.Hour}
		at := 20 * time.Minute
		for _, wait := range waits[:6] { // within the day the show itself is fresh
			w.sleep(at)
			w.expect(tc.name+", again", tc.again, wait)
			at = wait
		}
		for _, wait := range waits[6:] {
			w.sleep(at)
			if got, d := w.work(); got == "" || d != wait {
				t.Errorf("%s: %q, then %s, want %s", tc.name, got, d, wait)
			}
			at = wait
		}
		delete(w.failing, tc.key)
		w.sleep(at)
		if _, d := w.work(); d > 24*time.Hour || d <= time.Hour {
			t.Errorf("%s: once it is back the next turn is in %s", tc.name, d)
		}
	}
}

// A show that is put into another order has its list in that one loaded at once.
func TestShowUpdatesOtherOrder(t *testing.T) {
	w := newUpdateWorld(t)
	k := w.keep(1, allSeasons, 1)
	w.work()
	l := w.lists[k.TitleKey]
	l.Order = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	l.Seasons = nil
	w.lists[k.TitleKey] = l
	check(t, w.Store.LookAt(t.Context(), k.TitleKey))
	w.sleep(updatePause)
	w.expect("another order", "refresh 1", 24*time.Hour)
}

// While something is kept by the ids of the order before, all of the new one is
// loaded, whatever the policy wants of it: only all of it tells which episode is
// which. Afterwards no more than before.
func TestShowUpdatesLoadAnotherOrder(t *testing.T) {
	w := newUpdateWorld(t)
	ctx, s := t.Context(), w.Store
	k := w.keep(1, Policy{Seasons: []int{1}}, 3)
	w.work()
	one := must(s.Add(ctx, Keep{TitleKey: core.EpisodeKey(1, 1, 1), Profile: "HD"}, showReason(k.ID)))
	must(s.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:11' WHERE keep_id=?`, one.ID))
	turn := func(name, want string) {
		t.Helper()
		l := w.lists[k.TitleKey]
		for i := range l.Seasons {
			l.Seasons[i].Whole = false
		}
		check(t, s.LookAt(ctx, k.TitleKey))
		w.sleep(updatePause)
		if got, _ := w.work(); got != want {
			t.Errorf("%s: asked for %q, want %q", name, got, want)
		}
	}
	turn("one order", "load 1 [1]")
	l := w.lists[k.TitleKey]
	l.Order = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	w.lists[k.TitleKey] = l
	turn("another", "refresh 1, load 1 [1 2 3]")
	l.Seasons = append(l.Seasons, core.ListedSeason{Season: 0, Count: 2})
	w.lists[k.TitleKey] = l
	turn("specials that nobody asked for", "load 1 [1 2 3]")
	must(s.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tvdb:21' WHERE keep_id=?`, one.ID))
	turn("known there", "load 1 [1]")
	must(s.db.ExecContext(ctx, `UPDATE keep_titles SET title_key=? WHERE id=?`, core.EpisodeKey(1, 0, 1), one.ID))
	must(s.db.ExecContext(ctx, `UPDATE keep_bindings SET title_key=?,story='tmdb:11' WHERE keep_id=?`, core.EpisodeKey(1, 0, 1), one.ID))
	turn("TMDB's special, at the key of another in this order", "load 1 [1 2 3 0]")
	l.Episodes = []core.ListedEpisode{{Key: core.EpisodeKey(1, 0, 1), Episode: 1, IDs: core.IDs{TMDB: 11}, Beside: true}}
	w.lists[k.TitleKey] = l
	turn("TMDB's special, shown beside", "load 1 [1]")
	own := must(s.Add(ctx, Keep{TitleKey: core.EpisodeKey(1, 2, 1), Profile: "HD"}, owner))
	must(s.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:12' WHERE keep_id=?`, own.ID))
	turn("a person's own", "load 1 [1 2 3]")
}

// Another order for a library is one for any of its shows: all that are kept have their
// turn, each by itself, and only one that has another order now asks for anything.
func TestAllShowsAreLookedAt(t *testing.T) {
	w := newUpdateWorld(t)
	one, two := w.keep(1, Policy{Seasons: []int{1}}, 1), w.keep(2, Policy{Seasons: []int{1}}, 1)
	w.work()
	l := w.lists[two.TitleKey]
	l.Order = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	w.lists[two.TitleKey] = l
	before := []int64{w.looks(one), w.looks(two)}
	check(t, w.Store.LookAtShows(t.Context()))
	if w.looks(one) != before[0]+1 || w.looks(two) != before[1]+1 {
		t.Errorf("looked at %d and %d, before %v", w.looks(one), w.looks(two), before)
	}
	w.sleep(updatePause)
	if got, _ := w.work(); got != "refresh 2" {
		t.Errorf("asked for %q", got)
	}
}

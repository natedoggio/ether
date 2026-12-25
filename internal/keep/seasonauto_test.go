package keep

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// autoFixture is a seasonFixture whose search also says what its sources did.
type autoFixture struct {
	*seasonFixture
	few []bool // whether each search was held to few requests
	// part is how the one source took part, and why.
	part  core.SourceAnswer
	until time.Time
	why   string
	// unranked: the episodes could not be ranked.
	unranked bool
}

func newAutoFixture(t *testing.T) *autoFixture {
	f := &autoFixture{seasonFixture: newSeasonFixture(t)}
	f.sources(f.seasonFixture)
	return f
}

// sources has the searches of n say what the sources of f did.
func (f *autoFixture) sources(n *seasonFixture) {
	review := handed(n.svc.ReviewSeason)
	n.svc.ReviewSeason = handedOn(func(ctx context.Context, episodes []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		f.few = append(f.few, core.FewRequests(core.WithKeptBackground(ctx)))
		if f.why != "" {
			core.NoteSourceAnswer(ctx, f.part, f.until, f.why)
		} else {
			core.NoteSourceAnswer(ctx, f.part, f.until)
		}
		found, err := review(ctx, episodes)
		for i := range found {
			found[i].Ranked = !found[i].Strict && !f.unranked
		}
		return found, err
	})
}

func (f *autoFixture) auto(numbers ...int) SeasonSearch {
	f.Helper()
	return must(searchAuto(f.Context(), f.svc, 1, missingEps(numbers...)))
}

// seenNow has a season of the show be as a look sees it now.
func seenNow(ctx context.Context, s *Store, season int) int64 {
	must(s.db.ExecContext(ctx, `INSERT INTO keep_seasons(show_key,season) VALUES(?,?) ON CONFLICT DO NOTHING`, core.ShowKey(5), season))
	return must(s.readSeason(ctx, seasonKey{core.ShowKey(5), season})).marks
}

func searchAuto(ctx context.Context, svc Service, season int, missing []MissingEpisode) (SeasonSearch, error) {
	return svc.SearchSeasonAuto(ctx, core.ShowKey(5), season, seenNow(ctx, svc.Store, season), missing)
}

// missingEps are episodes that were out when they were kept, at the epoch.
func missingEps(numbers ...int) (missing []MissingEpisode) {
	for _, key := range seasonEps(numbers...) {
		missing = append(missing, MissingEpisode{key, testEpoch.AddDate(-1, 0, 0), testEpoch})
	}
	return missing
}

func seasonEps(numbers ...int) (keys []core.RatingKey) {
	for _, n := range numbers {
		keys = append(keys, seasonEp(n))
	}
	return keys
}

func (f *autoFixture) wait(n int) SeasonWait {
	f.Helper()
	return must(f.s.SeasonWaits(f.Context(), core.ShowKey(5), 1))[must(f.s.Find(f.Context(), seasonEp(n), ScopeTitle, AutoSlot)).ID]
}

func nothing(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
	return make([]core.KeepSeasonReview, len(e)), nil
}

func silent(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
	return slices.Repeat([]core.KeepSeasonReview{{Err: core.ErrSourceUnavailable}}, len(e)), nil
}

func TestSeasonWaitNext(t *testing.T) {
	const day = 24 * time.Hour
	at := func(d time.Duration) time.Time { return testEpoch.Add(d) }
	for _, tc := range []struct {
		name string
		wait SeasonWait
		next time.Time // zero for none
	}{
		{"out when it was kept", SeasonWait{Out: at(-day), Kept: at(0)}, at(0)},
		{"out since", SeasonWait{Out: at(day), Kept: at(0)}, at(2 * day)},
		{"not out", SeasonWait{Kept: at(0)}, time.Time{}},
		{"ranked once", SeasonWait{Out: at(-day), Kept: at(0), Searches: 1, Searched: at(day)}, at(4 * day)},
		{"ranked twice", SeasonWait{Out: at(-day), Kept: at(0), Searches: 2, Searched: at(day)}, at(5 * day)},
		{"ranked three times", SeasonWait{Out: at(-day), Kept: at(0), Searches: 3, Searched: at(day)}, time.Time{}},
		{"ranked for a person before it was due", SeasonWait{Out: at(10 * day), Kept: at(0), Searches: 1, Searched: at(day)}, at(11 * day)},
		{"no answer", SeasonWait{Out: at(-day), Kept: at(0), Tries: 1, Tried: at(day)}, at(day + time.Hour)},
		{"no answer twice", SeasonWait{Out: at(-day), Kept: at(0), Tries: 2, Tried: at(day)}, at(day + 6*time.Hour)},
		{"no answer six times", SeasonWait{Out: at(-day), Kept: at(0), Tries: 6, Tried: at(day)}, at(2 * day)},
		{"no answer seven times", SeasonWait{Out: at(-day), Kept: at(0), Tries: 7, Tried: at(day)}, at(4 * day)},
		{"no answer after a search", SeasonWait{Out: at(-day), Kept: at(0), Searches: 1, Searched: at(day), Tries: 1, Tried: at(4 * day)}, at(4*day + time.Hour)},
		{"nobody to ask", SeasonWait{Out: at(-day), Kept: at(0), Tries: 1, Tried: at(day), Unasked: at(2 * day)}, at(2 * day)},
		{"nobody to ask, but not due before", SeasonWait{Out: at(-day), Kept: at(0), Searches: 1, Searched: at(day), Unasked: at(2 * day)}, at(4 * day)},
		{"nobody to ask, after three", SeasonWait{Out: at(-day), Kept: at(0), Searches: 3, Searched: at(day), Unasked: at(2 * day)}, time.Time{}},
		{"no answer soon after a search", SeasonWait{Out: at(-day), Kept: at(0), Searches: 1, Searched: at(day), Tries: 1, Tried: at(day + time.Minute)}, at(4 * day)},
		{"no answer seven times after two searches", SeasonWait{Out: at(-day), Kept: at(0), Searches: 2, Searched: at(day), Tries: 7, Tried: at(9 * day)}, time.Time{}},
	} {
		if next, ok := tc.wait.Next(); !next.Equal(tc.next) || ok == tc.next.IsZero() {
			t.Errorf("%s: %s, %v; want %s", tc.name, next, ok, tc.next)
		}
	}
}

// Whatever the sources that were asked bring, each search is due later than the
// one before, and there are none after three times seven.
func TestSeasonWaitsEnd(t *testing.T) {
	type state struct{ searches, tries int }
	seen := map[state]bool{}
	var most int
	var follow func(w SeasonWait, before time.Time, n int)
	follow = func(w SeasonWait, before time.Time, n int) {
		most = max(most, n)
		next, ok := w.Next()
		if !ok || seen[state{w.Searches, w.Tries}] {
			return
		}
		seen[state{w.Searches, w.Tries}] = true
		if n > 0 && !next.After(before) || n > 3*maxSeasonTries {
			t.Fatalf("search %d is due at %s, after one at %s: %+v", n+1, next, before, w)
		}
		began := w.settled()
		began.Tries, began.Tried = began.Tries+1, next
		follow(began, next, n+1) // no answer, or the server stopped
		began.Searches, began.Searched, began.Tries, began.Tried = began.Searches+1, next, 0, time.Time{}
		follow(began, next, n+1)
	}
	follow(SeasonWait{Out: testEpoch, Kept: testEpoch}, time.Time{}, 0)
	if most != 3*maxSeasonTries {
		t.Errorf("%d searches at most, want %d", most, 3*maxSeasonTries)
	}
}

// Only the missing episodes named are counted, with few requests, and each is
// told apart; the others are ranked beside them. A person's search counts for all
// it ranked.
func TestSeasonAuto(t *testing.T) {
	f := newAutoFixture(t)
	f.titles[seasonEp(3)].Released = testEpoch.Add(time.Hour)
	got := f.auto(3, 2, 4)
	if !got.Started || got.Outcome != SeasonAnswered || !slices.Equal(got.Ranked, seasonEps(2)) || !slices.Equal(got.NotRanked, seasonEps(3, 4)) {
		t.Fatalf("%+v", got)
	}
	if !reflect.DeepEqual(f.asked, [][]int{{1, 2}}) || !f.few[0] {
		t.Errorf("ranked for %v, few %v", f.asked, f.few)
	}
	if l := f.read(2); l.State != CandidatesReady || len(l.Eligible) != 3 || l.Eligible[0].Token == "" || !l.NextSearchAt.IsZero() {
		t.Errorf("the list %+v", l)
	}
	if l := f.read(1); l.State != CandidatesReady || len(l.Eligible) != 2 {
		t.Errorf("another's %+v", l)
	}
	want := SeasonWait{Searches: 1, Searched: f.clock.db}
	if w := f.wait(2); w.Searches != 1 || !w.Searched.Equal(want.Searched) || w.Tries != 0 || !w.Tried.IsZero() {
		t.Errorf("ranked: %+v", w)
	}
	if w := f.wait(3); w.Searches != 0 || w.Tries != 1 || !w.Tried.Equal(f.clock.db) {
		t.Errorf("not out: %+v", w)
	}
	if w := f.wait(1); w != (SeasonWait{}) {
		t.Errorf("not named: %+v", w)
	}
	f.clock.db = f.clock.db.Add(time.Minute)
	f.press(1) // it does not rest for a person
	if f.few[1] || f.searched.Load() != 2 {
		t.Errorf("a press: few %v, %d searches", f.few, f.searched.Load())
	}
	for n, searches := range map[int]int{1: 1, 2: 2, 3: 0} {
		if w := f.wait(n); w.Searches != searches {
			t.Errorf("after the press, episode %d: %+v", n, w)
		}
	}
}

// A press in the same millisecond as one in the background is a person's search
// all the same: it rests, and its list is let be.
func TestSeasonPressAtOnceAfterAuto(t *testing.T) {
	f := newAutoFixture(t)
	f.auto(1)
	if l := f.press(1); !l.NextSearchAt.Equal(testEpoch.Add(seasonRest)) {
		t.Errorf("the next is at %s", l.NextSearchAt)
	}
	f.press(1)
	if f.searched.Load() != 2 {
		t.Errorf("%d searches", f.searched.Load())
	}
	f.clock.db = testEpoch.Add(candidateWindow - time.Millisecond)
	if got := f.auto(1); got.Started || !got.NotBefore.Equal(testEpoch.Add(candidateWindow)) {
		t.Errorf("%+v", got)
	}
}

// What came of a search, for the caller and in the rows.
func TestSeasonAutoOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      func(*autoFixture)
		outcome  string
		why      []string
		searches int
		state    string
		missed   bool // it was not ranked
	}{
		{"nothing found", func(f *autoFixture) { f.review = nothing }, SeasonAnswered, nil, 1, SeasonDone, false},
		{"nothing found, another source down", func(f *autoFixture) { f.review = silent }, SeasonAnswered, nil, 0, SeasonFailed, false},
		{"no answer", func(f *autoFixture) { f.review, f.part = silent, core.SourceFailed }, SeasonUnanswered, nil, 0, SeasonFailed, false},
		{"broken", func(f *autoFixture) {
			f.part = core.SourceFailed
			f.review = func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) { return nil, errors.New("down") }
		}, SeasonUnanswered, nil, 0, SeasonFailed, true},
		{"refused", func(f *autoFixture) {
			f.review, f.part, f.why = nothing, core.SourceRefused, core.KeepCoverageSignedOut
		}, SeasonUnasked, []string{core.KeepCoverageSignedOut}, 0, SeasonFailed, false},
		{"signed out when asked", func(f *autoFixture) {
			f.review, f.part, f.why = nothing, core.SourceFailed, core.KeepCoverageSignedOut
		}, SeasonUnanswered, []string{core.KeepCoverageSignedOut}, 0, SeasonDone, false},
		{"no source", func(f *autoFixture) { f.review, f.part = nothing, core.SourceUnused }, SeasonUnasked, []string{UnaskedNoSource}, 0, SeasonFailed, false},
		{"numbers not known", func(f *autoFixture) {
			f.review, f.part, f.unranked = silent, core.SourceUnused, true
		}, SeasonUnanswered, nil, 0, SeasonFailed, true},
		{"pinned", func(f *autoFixture) {
			must(f.db.ExecContext(f.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, seasonEp(1)))
		}, SeasonUnanswered, nil, 0, SeasonFailed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAutoFixture(t)
			tc.set(f)
			got := f.auto(1)
			if !got.Started || got.Outcome != tc.outcome || !slices.Equal(got.Why, tc.why) || (len(got.Ranked) == 0) != tc.missed || len(got.Ranked)+len(got.NotRanked) != 1 {
				t.Errorf("%+v", got)
			}
			tries := 1 - tc.searches
			if tc.outcome == SeasonUnasked {
				tries = 0
			}
			if w := f.wait(1); w.Searches != tc.searches || w.Tries != tries || w.NoSource != (tc.name == "no source") || w.Unasked.Equal(testEpoch.Add(unaskedFor)) != (tc.outcome == SeasonUnasked && !w.NoSource) {
				t.Errorf("counted %+v", w)
			}
			if l := f.read(1); l.Search != tc.state {
				t.Errorf("state %s, want %s", l.Search, tc.state)
			}
		})
	}
}

// A person's search of a season counts for the episodes that it could find something for.
func TestSeasonPressWithoutASource(t *testing.T) {
	f := newAutoFixture(t)
	f.s.SetSeasonSources(func(profile string) (bool, bool) { return profile != "only Usenet", true })
	f.profile(2, "only Usenet")
	f.press(1)
	if one, two := f.wait(1), f.wait(2); one.Searches != 1 || two.Searches+two.Tries != 0 {
		t.Errorf("counted %+v and %+v", one, two)
	}
}

// The search in the background takes along the episodes beside those that are due if they
// have a profile of these, for that asks no other source. Those of another profile are not
// asked for an episode that is not due.
func TestSeasonAutoLeavesOtherProfilesOut(t *testing.T) {
	f := newAutoFixture(t)
	f.keep(3)
	f.profile(3, "4K")
	if got := f.auto(1); !got.Started || len(f.asked) != 1 || !slices.Equal(f.asked[0], []int{1, 2}) {
		t.Errorf("%+v, asked for %v", got, f.asked)
	}
}

// That nobody could be asked is so for every episode with that profile, also for one that was
// not due.
func TestNobodyToAskForTheSeason(t *testing.T) {
	f := newAutoFixture(t)
	f.review, f.part = nothing, core.SourceUnused
	f.auto(1)
	if one, two := f.wait(1), f.wait(2); !one.NoSource || !two.NoSource {
		t.Errorf("%+v and %+v", one, two)
	}
}

// A person's search is for all of the season. It counts for an episode only if one of its
// own sources answered.
func TestSeasonPressWithSilentSources(t *testing.T) {
	f := newAutoFixture(t)
	f.profile(2, "4K")
	review := handed(f.svc.ReviewSeason)
	f.svc.ReviewSeason = handedOn(func(ctx context.Context, episodes []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		out, err := review(ctx, episodes)
		for i, e := range episodes {
			out[i].Ranked, out[i].Silent = true, e.Profile == "4K"
		}
		return out, err
	})
	f.press(1)
	if one, two := f.wait(1), f.wait(2); one.Searches != 1 || two.Searches+two.Tries != 0 {
		t.Errorf("counted %+v and %+v", one, two)
	}
}

// Of a season with episodes of two profiles those are left out whose own has no source of
// torrents, due or beside: they are not asked for and not counted, and are due as before
// once there is a source.
func TestSeasonAutoWithoutASource(t *testing.T) {
	f := newAutoFixture(t)
	without := true
	f.s.SetSeasonSources(func(profile string) (bool, bool) { return !without || profile != "only Usenet", true })
	f.keep(3)
	f.profile(2, "only Usenet")
	f.profile(3, "only Usenet")
	if got := f.auto(2); got.Started || len(f.asked) != 0 {
		t.Errorf("alone: %+v, asked for %v", got, f.asked)
	}
	if got := f.auto(1, 2); !got.Started || !slices.Equal(got.Ranked, seasonEps(1)) || !slices.Equal(got.NotRanked, seasonEps(2)) || len(f.asked) != 1 || !slices.Equal(f.asked[0], []int{1}) {
		t.Errorf("%+v, asked for %v", got, f.asked)
	}
	if one, two := f.wait(1), f.wait(2); one.Searches != 1 || two.Searches+two.Tries != 0 {
		t.Errorf("counted %+v and %+v", one, two)
	}
	without = false
	f.clock.db = f.clock.db.Add(seasonPace)
	if got := f.auto(1, 2); !got.Started || !slices.Equal(got.Ranked, seasonEps(2)) || f.wait(2).Searches != 1 {
		t.Errorf("with a source: %+v, %+v", got, f.wait(2))
	}
}

// A search that could ask no source is none of an episode's tries, however
// often that happens, and is due again when a source can be asked, at the latest
// after a day. When one can, all the searches are still there.
func TestSeasonAutoUnasked(t *testing.T) {
	f := newAutoFixture(t)
	first := f.press(1)
	f.keep(4)
	f.clock.db = f.clock.db.Add(candidateWindow)
	f.review, f.part = silent, core.SourceFailed
	f.auto(4)
	tried := f.wait(4)
	f.clock.db = f.clock.db.Add(time.Hour)
	f.part, f.why = core.SourceHeld, core.KeepCoverageIndexerShare
	for _, tc := range []struct {
		name  string
		until time.Duration // 0: not known
		next  time.Duration
	}{
		{"for three days", 72 * time.Hour, unaskedFor},
		{"for two", 48 * time.Hour, unaskedFor},
		{"for one", unaskedFor, unaskedFor},
		{"for an hour or so", 90 * time.Minute, 90 * time.Minute},
		{"nobody knows", 0, unaskedHeld},
	} {
		now := f.clock.db
		f.until = time.Time{}
		if tc.until > 0 {
			f.until = now.Add(tc.until)
		}
		got := f.auto(4)
		if got.Outcome != SeasonUnasked || !got.NotBefore.Equal(now.Add(tc.next)) || !slices.Equal(got.Why, []string{core.KeepCoverageIndexerShare}) {
			t.Errorf("%s: %+v", tc.name, got)
		}
		w := f.wait(4)
		if w.Searches != tried.Searches || w.Tries != tried.Tries || !w.Tried.Equal(tried.Tried) || !w.Searched.Equal(tried.Searched) {
			t.Errorf("%s: counted %+v, before %+v", tc.name, w, tried)
		}
		f.clock.db = now.Add(tc.next - time.Millisecond)
		if got := f.auto(4); got.Started || !got.NotBefore.Equal(now.Add(tc.next)) {
			t.Errorf("%s: too early %+v", tc.name, got)
		}
		if l := f.read(1); !reflect.DeepEqual(names(l.Eligible), names(first.Eligible)) {
			t.Errorf("%s: the list went: %+v", tc.name, l)
		}
		f.clock.db = now.Add(tc.next)
	}
	f.part, f.why, f.until = core.SourceAnswered, "", time.Time{}
	f.review = nothing
	if got := f.auto(4); got.Outcome != SeasonAnswered || !got.NotBefore.IsZero() {
		t.Errorf("then %+v", got)
	}
	if w := f.wait(4); w.Searches != 1 || w.Tries != 0 || !w.Unasked.IsZero() {
		t.Errorf("then %+v", w)
	}
}

// Of the missing episodes only those that are due are ranked and counted.
func TestSeasonAutoDue(t *testing.T) {
	f := newAutoFixture(t)
	f.press(1)
	count := func(n, searches, tries int) {
		must(f.db.ExecContext(t.Context(), `UPDATE keep_season_candidates SET searches=?,searched_at=?,tries=?,tried_at=? WHERE title_key=?`, searches, ms(testEpoch), tries, ms(testEpoch), seasonEp(n)))
	}
	count(1, 3, 0) // rests for good
	count(2, 1, 0) // due after three days
	count(3, 1, 7) // the seven are the second one
	for _, tc := range []struct {
		after time.Duration
		ask   []int
		ranks []int
		until time.Duration // of a search that does not start
	}{
		{candidateWindow, []int{1}, nil, 0},
		{candidateWindow, []int{1, 2, 3}, nil, 72 * time.Hour},
		{72 * time.Hour, []int{1, 3, 2}, []int{2}, 0},
		{96 * time.Hour, []int{1, 2, 3}, []int{3}, 0},
	} {
		f.clock.db = testEpoch.Add(tc.after)
		got := f.auto(tc.ask...)
		until := time.Time{}
		if tc.until > 0 {
			until = testEpoch.Add(tc.until)
		}
		if got.Started != (tc.ranks != nil) || !slices.Equal(got.Ranked, seasonEps(tc.ranks...)) || !got.NotBefore.Equal(until) {
			t.Errorf("%v after %s: %+v", tc.ask, tc.after, got)
		}
	}
	for n, searches := range map[int]int{1: 3, 2: 2, 3: 3} {
		if w := f.wait(n); w.Searches != searches || w.Tries != 0 {
			t.Errorf("episode %d: %+v", n, w)
		}
	}
	f.clock.db = f.clock.db.Add(seasonPace)
	if _, err := searchAuto(t.Context(), f.svc, 1, missingEps(4)); !errors.Is(err, ErrNotFound) {
		t.Errorf("one nobody keeps: %v", err)
	}
	count(2, 0, 7)
	f.press(2)
	if w := f.wait(2); w.Searches != 2 || w.Tries != 0 {
		t.Errorf("seven tries and a press: %+v", w)
	}
}

// An episode with an allocated key that the show's order does not have is searched
// for by the number the key was made for.
func TestSeasonAutoAllocated(t *testing.T) {
	f := newAutoFixture(t)
	key := core.RatingKey(core.AllocatedEpisodeBase + 7)
	f.titles[key] = &core.Title{Key: key, ShowKey: core.ShowKey(5), Type: core.TypeEpisode, Season: 1, Episode: 9, Released: testEpoch.AddDate(-1, 0, 0)}
	must(f.svc.Keep(t.Context(), Principal{Owner: true, ID: 1}, key))
	must(f.db.ExecContext(t.Context(), `INSERT INTO catalog_allocated_child(key,show_key,parent_key,kind,season,episode) VALUES(?,?,?,?,1,9)`, key, core.ShowKey(5), core.SeasonKey(5, 1), core.KindEpisode))
	f.svc.EpisodeNumbers = nil
	got := must(searchAuto(t.Context(), f.svc, 1, []MissingEpisode{{key, testEpoch.AddDate(-1, 0, 0), testEpoch}}))
	if !got.Started || !slices.Equal(got.Ranked, []core.RatingKey{key}) {
		t.Errorf("%+v", got)
	}
}

// A search for a new episode is ranked for every other one without a copy: one
// whose own searches are over gets a list too, and one that has a list keeps what
// is still there of it. It counts for the new one alone, is one search, and is none
// when only the others could be ranked.
func TestSeasonAutoBeside(t *testing.T) {
	ctx := t.Context()
	f := newAutoFixture(t)
	f.keep(4)
	first := f.press(1) // 1 to 4; a release of a list can be barred for days
	pin := func(n int) {
		must(f.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, seasonEp(n)))
	}
	pin(3)
	trackedCopy(t, f.s, 99, "p", "a", "item")
	must(f.db.ExecContext(ctx, `UPDATE keep_bindings SET hold_id=(SELECT MAX(id) FROM keep_holds) WHERE title_key=?`, seasonEp(4)))
	must(f.db.ExecContext(ctx, `UPDATE keep_season_candidates SET searches=3 WHERE title_key=?`, seasonEp(1)))
	must(f.db.ExecContext(ctx, `UPDATE keep_season_candidates SET searches=0 WHERE title_key=?`, seasonEp(2)))
	f.clock.db = f.clock.db.Add(candidateWindow)
	before := map[int]SeasonWait{1: f.wait(1), 3: f.wait(3), 4: f.wait(4)}
	got := f.auto(1, 2, 3)
	if !got.Started || !slices.Equal(got.Ranked, seasonEps(2)) || !slices.Equal(got.NotRanked, seasonEps(1, 3)) || f.searched.Load() != 2 || !slices.Equal(f.asked[1], []int{1, 2}) {
		t.Fatalf("%+v, ranked for %v", got, f.asked)
	}
	if l := f.read(1); l.State != CandidatesReady || !slices.Equal(names(l.Eligible), names(first.Eligible)) {
		t.Errorf("one whose searches are over: %+v", l)
	}
	if w := f.wait(2); w.Searches != 1 || !w.Searched.Equal(f.clock.db) {
		t.Errorf("the new one: %+v", w)
	}
	for n, w := range before {
		if now := f.wait(n); now != w {
			t.Errorf("episode %d: %+v, was %+v", n, now, w)
		}
	}
	for _, n := range []int{3, 4} {
		if l := f.read(n); len(l.Eligible) != 0 {
			t.Errorf("episode %d has %+v", n, l)
		}
	}

	pin(2)
	f.clock.db = f.clock.db.Add(4 * 24 * time.Hour)
	if got := f.auto(2); !got.Started || len(got.Ranked) != 0 || f.searched.Load() != 2 {
		t.Errorf("only others can be ranked: %+v, %d searches", got, f.searched.Load())
	}
}

// One that gets another release for a copy that it lost for good is ranked too.
func TestSeasonAutoBesideLost(t *testing.T) {
	ctx := t.Context()
	f := newAutoFixture(t)
	trackedCopy(t, f.s, 99, "p", "a", "item")
	must(f.db.ExecContext(ctx, `UPDATE keep_bindings SET hold_id=(SELECT MAX(id) FROM keep_holds) WHERE title_key IN (?,?)`, seasonEp(1), seasonEp(3)))
	must(f.db.ExecContext(ctx, `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,why) SELECT keep_id,hold_id,'a','gone',1,? FROM keep_bindings WHERE title_key=?`, lossAnother, seasonEp(3)))
	if got := f.auto(2); !slices.Equal(got.Ranked, seasonEps(2)) || !slices.Equal(f.asked[0], []int{2, 3}) {
		t.Errorf("%+v, ranked for %v", got, f.asked)
	}
}

// Seven tries without an answer are one search with the next start.
func TestSeasonAutoTries(t *testing.T) {
	f := newAutoFixture(t)
	f.review, f.part = silent, core.SourceFailed
	for range maxSeasonTries {
		f.auto(1)
		f.clock.db = f.clock.db.Add(24 * time.Hour)
	}
	last := f.clock.db.Add(-24 * time.Hour)
	if w := f.wait(1); w.Searches != 0 || w.Tries != maxSeasonTries {
		t.Fatalf("%+v", w)
	}
	if got := f.auto(1); got.Started || !got.NotBefore.Equal(last.Add(72*time.Hour)) {
		t.Errorf("a day later %+v", got)
	}
	f.clock.db = last.Add(72 * time.Hour)
	f.auto(1)
	if w := f.wait(1); w.Searches != 1 || !w.Searched.Equal(last) || w.Tries != 1 {
		t.Errorf("the next start: %+v", w)
	}
}

// A long season is searched once for all of its episodes that are due: one question, a
// list for each that something was found for, counted for all, and no search after it for the rest.
func TestSeasonAutoMany(t *testing.T) {
	for name, found := range map[string]bool{"found": true, "nothing": false} {
		f := newAutoFixture(t)
		all := f.long(150)
		if f.review = nothing; found {
			f.review = f.packAndSingles
		}
		if got := f.auto(all...); !slices.Equal(got.Ranked, seasonEps(all...)) || len(got.NotRanked) != 0 {
			t.Errorf("%s: %d ranked, not %v", name, len(got.Ranked), got.NotRanked)
		}
		for _, n := range all {
			if w, l := f.wait(n), f.read(n); w.Searches != 1 || w.Tries != 0 || l.Unranked || (len(l.Eligible) > 0) != found {
				t.Fatalf("%s: episode %d counted %+v, list %+v", name, n, w, l)
			}
		}
		f.clock.db = f.clock.db.Add(seasonPace)
		if again := f.auto(all...); again.Started || !again.NotBefore.Equal(testEpoch.Add(72*time.Hour)) || len(f.asked) != 1 || len(f.asked[0]) != len(all) {
			t.Errorf("%s: another one %+v, %d questions", name, again, len(f.asked))
		}
	}
}

// When a search in the background does not start, until when, and that it then
// leaves everything as it was.
func TestSeasonAutoHeldBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func(*autoFixture)
		until time.Duration // from the epoch
	}{
		{"a list of a person's", func(f *autoFixture) { f.press(1) }, candidateWindow},
		{"an empty list of a person's", func(f *autoFixture) { f.review = nothing; f.press(1) }, candidateWindow},
		{"a press that failed", func(f *autoFixture) {
			f.review = silent
			_, _ = f.svc.SearchSeason(f.Context(), f.manager, seasonEp(1))
		}, seasonRest},
		{"a press on a server that stopped", func(f *autoFixture) { f.crash() }, seasonRest},
		{"another in the background", func(f *autoFixture) { f.auto(1) }, seasonPace},
		{"one on a server that stopped", func(f *autoFixture) { f.crashAuto() }, seasonAutoDeadline},
		{"one for another season", func(f *autoFixture) {
			next := core.EpisodeKey(5, 2, 1)
			must(f.svc.Keep(f.Context(), Principal{Owner: true, ID: 1}, next))
			must(searchAuto(f.Context(), f.svc, 2, []MissingEpisode{{next, testEpoch.AddDate(-1, 0, 0), testEpoch}}))
		}, seasonPace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAutoFixture(t)
			tc.first(f)
			f.keep(4)
			before, list, wait := f.searched.Load(), f.readAny(1), f.wait(1)
			f.clock.db = testEpoch.Add(tc.until - time.Millisecond)
			got := f.auto(4)
			if got.Started || !got.NotBefore.Equal(testEpoch.Add(tc.until)) || !slices.Equal(got.NotRanked, seasonEps(4)) || f.searched.Load() != before {
				t.Errorf("%+v, %d searches", got, f.searched.Load()-before)
			}
			if after := f.readAny(1); !reflect.DeepEqual(after.Eligible, list.Eligible) || f.wait(1) != wait {
				t.Errorf("it changed the list %+v or %+v", after, f.wait(1))
			}
			f.clock.db = testEpoch.Add(tc.until)
			f.review = nothing
			if got := f.auto(4); !got.Started || got.Outcome != SeasonAnswered {
				t.Errorf("then %+v", got)
			}
		})
	}
}

func (f *autoFixture) readAny(n int) SeasonCandidates {
	f.Helper()
	return must(f.svc.SeasonCandidates(f.Context(), f.manager, seasonEp(n)))
}

// crashAuto leaves a search in the background as a server does that stops in it.
func (f *autoFixture) crashAuto() {
	f.Helper()
	if _, reserved, err := f.s.startSeason(f.Context(), seasonKey{core.ShowKey(5), 1}, "gone in the background", nil, nil, &automaticStart{missing: missingEps(1), seen: seenNow(f.Context(), f.s, 1)}); err != nil || !reserved {
		f.Fatal(reserved, err)
	}
}

// A search a server did not finish counts nothing: the episode is due again,
// when the household's pace lets it. A press takes its place at once.
func TestSeasonAutoCrash(t *testing.T) {
	f := newAutoFixture(t)
	f.crashAuto()
	if w := f.wait(1); w != (SeasonWait{}) {
		t.Errorf("%+v", w)
	}
	if l := f.read(1); l.Search != SeasonSearching {
		t.Errorf("state %s", l.Search)
	}
	f.clock.db = f.clock.db.Add(seasonAutoDeadline)
	if l := f.read(1); l.Search != SeasonFailed || !l.NextSearchAt.IsZero() {
		t.Errorf("later %+v", l)
	}
	if l := f.press(1); l.State != CandidatesReady || f.searched.Load() != 1 {
		t.Errorf("a press %+v, %d searches", l, f.searched.Load())
	}
	f = newAutoFixture(t)
	f.crashAuto()
	f.clock.db = f.clock.db.Add(seasonAutoDeadline)
	if got := f.auto(1); !got.Started || !slices.Equal(got.Ranked, seasonEps(1)) {
		t.Errorf("then %+v", got)
	}
}

// What a search makes of the counts there are: seven tries are one search first,
// six are none.
func TestSeasonAutoCounts(t *testing.T) {
	for _, tc := range []struct {
		searches, tries int
		answered        bool
		want            SeasonWait
	}{
		{0, 0, true, SeasonWait{Searches: 1}},
		{0, 0, false, SeasonWait{Tries: 1}},
		{1, 6, true, SeasonWait{Searches: 2}},
		{1, 6, false, SeasonWait{Searches: 1, Tries: 7}},
		{1, 7, true, SeasonWait{Searches: 3}},
		{1, 7, false, SeasonWait{Searches: 2, Tries: 1}},
	} {
		f := newAutoFixture(t)
		must(f.db.ExecContext(t.Context(), `INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) VALUES(?,1,'before',1,'failed')`, core.ShowKey(5)))
		must(f.db.ExecContext(t.Context(), `INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile,searches,searched_at,tries,tried_at) VALUES(?,?,?,1,1,1,'tv',?,1,?,2)`,
			f.kept[1].ID, seasonEp(1), core.ShowKey(5), tc.searches, tc.tries))
		f.review = nothing
		if !tc.answered {
			f.review, f.part = silent, core.SourceFailed
		}
		if got := f.auto(1); !got.Started {
			t.Fatalf("%+v: %+v", tc, got)
		}
		if w := f.wait(1); w.Searches != tc.want.Searches || w.Tries != tc.want.Tries || tc.answered && !w.Searched.Equal(testEpoch) || !tc.answered && !w.Tried.Equal(testEpoch) {
			t.Errorf("%+v: %+v", tc, w)
		}
	}
}

// A press takes the place of a search in the background at any point of it: it
// searches at once, and the other stores and counts nothing, whether the press
// finds anything or not.
func TestSeasonPressDuringAuto(t *testing.T) {
	for _, tc := range []struct {
		point string
		hook  func(auto *autoFixture, press func())
		held  bool // the press came before the start, which is then none
	}{
		{"before the start", func(a *autoFixture, press func()) { a.catalogue = press }, true},
		{"while titles are read", func(a *autoFixture, press func()) {
			read := a.svc.CatalogTitle
			a.svc.CatalogTitle = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
				press()
				return read(ctx, key)
			}
		}, false},
		{"while accounts are read", func(a *autoFixture, press func()) {
			read := a.svc.HeldOn
			a.svc.HeldOn = func(ctx context.Context) (map[string][]Place, bool) {
				press()
				return read(ctx)
			}
		}, false},
		{"during the search", func(a *autoFixture, press func()) { a.before = press }, false},
		{"while it is ranked", func(a *autoFixture, press func()) {
			review := a.svc.ReviewSeason
			a.svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
				return review(ctx, of, func(r core.KeepSeasonReview) error {
					err := use(r)
					press()
					return err
				})
			}
		}, false},
	} {
		for _, finds := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, finds %v", tc.point, finds), func(t *testing.T) {
				f := newAutoFixture(t)
				f.press(1)
				must(f.db.ExecContext(t.Context(), `UPDATE keep_season_candidates SET searches=0,searched_at=0,tries=3,tried_at=?`, ms(testEpoch)))
				before := f.wait(2)
				list := f.read(1)
				f.clock.db = testEpoch.Add(24 * time.Hour)
				if !finds {
					f.review, f.part = silent, core.SourceFailed
				}
				auto := &autoFixture{seasonFixture: f.node()}
				auto.sources(auto.seasonFixture)
				var pressed SeasonCandidates
				var pressErr error
				once := false
				tc.hook(auto, func() {
					if !once {
						once = true
						pressed, pressErr = f.svc.SearchSeason(t.Context(), f.manager, seasonEp(1))
					}
				})
				if got := auto.auto(2, 3); got.Started == tc.held {
					t.Errorf("%+v", got)
				}
				if !once || f.searched.Load() != 2 || (pressErr == nil) != finds {
					t.Fatalf("the press: %v, %d searches", pressErr, f.searched.Load())
				}
				got := f.read(1)
				if finds && !reflect.DeepEqual(got, pressed) {
					t.Errorf("then %+v\nwant %+v", got, pressed)
				}
				if !finds && !reflect.DeepEqual(names(got.Eligible), names(list.Eligible)) {
					t.Errorf("the list went: %+v", got)
				}
				want := before
				if finds {
					want = SeasonWait{Searches: 1, Searched: f.clock.db}
				}
				if w := f.wait(2); w.Searches != want.Searches || w.Tries != want.Tries || !w.Tried.Equal(want.Tried) || !w.Searched.Equal(want.Searched) {
					t.Errorf("counted %+v, want %+v", w, want)
				}
			})
		}
	}
}

// None starts while a person's search runs, on this server or another.
func TestSeasonAutoDuringPress(t *testing.T) {
	f := newAutoFixture(t)
	other := f.node()
	f.before = func() {
		for name, svc := range map[string]Service{"same": f.svc, "another": other.svc} {
			got, err := searchAuto(t.Context(), svc, 1, missingEps(1))
			if err != nil || got.Started || !got.NotBefore.Equal(testEpoch.Add(seasonRest)) {
				t.Errorf("%s server: %+v, %v", name, got, err)
			}
		}
	}
	f.press(1)
	if f.searched.Load() != 1 || other.searched.Load() != 0 {
		t.Errorf("%d and %d searches", f.searched.Load(), other.searched.Load())
	}
}

// A server that does not lead any more starts none and leaves no trace. Before
// the step there are none, and a press works; its list is a person's after it,
// also when a later search failed.
func TestSeasonAutoRefused(t *testing.T) {
	f := newAutoFixture(t)
	led := f.svc
	led.Store = f.s.AsLeader("gone", 7)
	_, err := searchAuto(t.Context(), led, 1, missingEps(1))
	var rows int
	check(t, f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_season_searches`).Scan(&rows))
	if !errors.Is(err, ErrNotLeader) || f.searched.Load() != 0 || rows != 0 {
		t.Errorf("%v, %d searches, %d rows", err, f.searched.Load(), rows)
	}

	ctx := t.Context()
	db := must(openOlder(ctx, seasonAutoStep-1))
	defer db.Close()
	must(db.ExecContext(ctx, pinsTable))
	old := &seasonFixture{T: t, db: db, clock: &testClock{t: testEpoch, db: testEpoch}, manager: f.manager, kept: map[int]Keep{}, titles: f.titles}
	old.s = old.clock.store(db)
	old.service(old.s)
	old.review = old.packAndSingles
	old.keep(1)
	if _, err := old.svc.SearchSeasonAuto(ctx, core.ShowKey(5), 1, 0, missingEps(1)); !errors.Is(err, ErrPending) {
		t.Errorf("before the step: %v", err)
	}
	if l := old.press(1); l.State != CandidatesReady || l.NextSearchAt.IsZero() {
		t.Errorf("a press before the step: %+v", l)
	}
	old.clock.db = testEpoch.Add(seasonRest)
	old.review = silent
	_, _ = old.svc.SearchSeason(ctx, old.manager, seasonEp(1))
	if store.DialectOf(db) == store.Postgres {
		db.SetMaxIdleConns(0)
		db.SetMaxIdleConns(2)
	}
	check(t, store.Migrate(ctx, db))
	old.s = old.clock.store(db)
	old.service(old.s)
	old.clock.db = testEpoch.Add(2 * seasonRest)
	if got := must(searchAuto(ctx, old.svc, 1, missingEps(1))); got.Started || !got.NotBefore.Equal(testEpoch.Add(candidateWindow)) {
		t.Errorf("after the step: %+v", got)
	}
}

// The household's last start is read from its index.
func TestSeasonPacePlan(t *testing.T) {
	f := newAutoFixture(t)
	if store.DialectOf(f.db) == store.Postgres {
		t.Skip("a table this small is read whole on PostgreSQL")
	}
	for n := range 50 {
		must(f.db.ExecContext(t.Context(), `INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state,auto_started_at) VALUES(?,1,'',1,'done',?)`, n+100, n))
	}
	rows := must(f.db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+lastAutomaticSQL, 40))
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		check(t, rows.Scan(&id, &parent, &unused, &detail))
		plan += fmt.Sprintln(detail)
	}
	if want := "keep_season_searches_auto"; !strings.Contains(plan, want) {
		t.Errorf("plan without %s:\n%s", want, plan)
	}
}

// A press and a start in the background that wait for the same row: whichever
// has it first, the person's search runs and its list stays. The one in the
// background read the clock before the press did, and does not take that for a
// search of the future.
func TestSeasonPressAndAutoAtTheLock(t *testing.T) {
	for _, first := range []string{"press", "background"} {
		t.Run(first+" first", func(t *testing.T) {
			f := newAutoFixture(t)
			if store.DialectOf(f.db) != store.Postgres {
				t.Skip("on SQLite writers take turns from their beginning")
			}
			auto := &autoFixture{seasonFixture: f.node()}
			auto.sources(auto.seasonFixture)
			var clock atomic.Int64
			for _, s := range []*Store{f.s, auto.s} {
				s.SetDatabaseClock(func(context.Context) (time.Time, error) { return fromMS(clock.Load()), nil })
			}
			at := func(seconds int) { clock.Store(ms(testEpoch.Add(time.Duration(seconds) * time.Second))) }

			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			defer stop()
			// Each search lasts until the other side is through.
			pressDone, autoDone := make(chan struct{}), make(chan struct{})
			until := func(done chan struct{}) func() {
				return func() {
					select {
					case <-done:
					case <-ctx.Done():
						t.Error("the other did not come through")
					}
				}
			}
			var pressed SeasonCandidates
			var searched SeasonSearch
			var pressErr, autoErr error
			press := func() {
				defer close(pressDone)
				pressed, pressErr = f.svc.SearchSeason(ctx, f.manager, seasonEp(1))
			}
			background := func() {
				defer close(autoDone)
				searched, autoErr = searchAuto(ctx, auto.svc, 1, missingEps(1, 2))
			}

			blocker := must(f.db.BeginTx(ctx, nil))
			defer blocker.Rollback()
			must(blocker.ExecContext(ctx, `SELECT id FROM keep_titles WHERE id=? FOR UPDATE`, f.kept[1].ID))
			waiting := func(n int) {
				t.Helper()
				for have := 0; have < n; time.Sleep(time.Millisecond) {
					if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0`).Scan(&have); err != nil {
						stop()
						t.Fatalf("%d of %d wait: %v", have, n, err)
					}
				}
			}
			if first == "press" {
				f.before = until(autoDone)
				at(1)
				go press()
				waiting(1)
				at(0)
				go background()
			} else {
				auto.before = until(pressDone)
				at(0)
				go background()
				waiting(1)
				at(1)
				go press()
			}
			waiting(2)
			at(2)
			check(t, blocker.Commit())
			<-pressDone
			<-autoDone

			if pressErr != nil || pressed.State != CandidatesReady || f.searched.Load() != 1 {
				t.Errorf("the press: %+v, %v, %d searches", pressed, pressErr, f.searched.Load())
			}
			if autoErr != nil || searched.Started != (first == "background") {
				t.Errorf("in the background: %+v, %v", searched, autoErr)
			}
			if want := testEpoch.Add(time.Second + seasonRest); first == "press" && !searched.NotBefore.Equal(want) {
				t.Errorf("not before %s, want %s", searched.NotBefore, want)
			}
			if l := f.read(1); !reflect.DeepEqual(l, pressed) {
				t.Errorf("then %+v\nwant %+v", l, pressed)
			}
			if w := f.wait(2); w.Searches != 1 || w.Tries != 0 {
				t.Errorf("counted %+v", w)
			}
		})
	}
}

// An episode that was searched often enough has no next search.
func TestSeasonSpent(t *testing.T) {
	for searches := range maxSeasonSearches + 2 {
		for tries := range maxSeasonTries + 2 {
			w := SeasonWait{Out: testEpoch, Kept: testEpoch, Searches: searches, Tries: tries}
			spent := searches >= maxSeasonSearches || searches == maxSeasonSearches-1 && tries >= maxSeasonTries
			if _, more := w.Next(); spent != w.spent() || more == spent {
				t.Errorf("%d searches, %d tries: spent %t, another one %t", searches, tries, w.spent(), more)
			}
		}
	}
}

// A search ends also what an older server noted of the season: it would go by that again if it
// led next.
func TestSearchEndsAnOlderNote(t *testing.T) {
	w := newTurnWorld(t, 2)
	w.search(1)
	w.exec(`UPDATE keep_season_searches SET unasked_until=-1`)
	w.clock.db = w.clock.db.Add(seasonPace)
	must(w.svc.SearchSeason(t.Context(), actor(2, "sources.manage"), sxe(1, 1)))
	var left int64
	if check(t, w.db.QueryRowContext(t.Context(), `SELECT MIN(unasked_until) FROM keep_season_searches`).Scan(&left)); left != 0 {
		t.Errorf("%d is left", left)
	}
}

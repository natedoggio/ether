package keep

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// newFedUsenet is a household with Usenet beside its account, whose feeds list NZBs too (posts).
// stored are those that are stored here, by what the test calls them.
func newFedUsenet(t *testing.T, stored ...string) *fedHousehold {
	t.Helper()
	w := newFedHousehold(t)
	w.usenet(stored...)
	return w
}

// usenet has the household keep NZBs, of which those named are stored.
func (w *fedHousehold) usenet(stored ...string) {
	feeds := w.feeds()
	feeds.Later = func(r core.Release) (core.Release, bool) { return r, true }
	w.seasons.Stored = func(_ context.Context, rows []core.Release) ([]bool, error) {
		w.asked = append(w.asked, len(rows))
		out := make([]bool, len(rows))
		for i, r := range rows {
			out[i] = slices.Contains(stored, r.GUID)
		}
		return out, nil
	}
	rank := feeds.Rank
	feeds.Rank = func(ctx context.Context, asks []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) []core.KeepSeasonReview {
		step := map[string]int{}
		for _, r := range w.rows {
			step[r.ID] = r.step
		}
		rows = slices.Clone(rows)
		slices.SortStableFunc(rows, func(a, b core.Release) int { return cmp.Compare(step[b.ID], step[a.ID]) })
		return rank(ctx, asks, rows, giveWay)
	}
	w.seasons.NZBs = func() string { return "set" }
}

// posts has a feed list an NZB now, as brings does a torrent.
func (w *fedHousehold) posts(what, source, name string, step int) {
	w.rows = append(w.rows, fedRow{first: w.clock.db, step: step, Release: core.Release{ID: what + "@" + source, IndexerID: source, Name: name, GUID: what, NZBURL: "https://" + source + ".invalid/" + what,
		Protocol: core.ProtocolUsenet, Size: 9, Info: releaseparse.Parse(name)}})
}

// gets are the releases that job j is to try, NZBs with their source.
func (w *fedHousehold) gets(j Job) string {
	w.t.Helper()
	picks, _ := must(w.s.Job(w.t.Context(), j.ID)).Fed()
	var names []string
	for _, p := range picks {
		names = append(names, cmp.Or(w.names[p.Content], p.Release))
	}
	return strings.Join(names, " ")
}

// full has no account take an add for so long.
func (w *fedHousehold) full(d time.Duration) {
	w.t.Helper()
	w.seasons.Takers = func() []string { return []string{"cred"} }
	must(w.db.ExecContext(w.t.Context(), `INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, ms(w.clock.db.Add(d))))
}

// closed has the indexer give nothing until then, to those that nobody waits for alone if alone is set.
func (w *fedHousehold) closed(until time.Time, alone bool) {
	w.seasons.Indexers = func(_ context.Context, unattended bool) map[string]core.KeepIndexer {
		if alone && !unattended {
			return map[string]core.KeepIndexer{"one": {}}
		}
		return map[string]core.KeepIndexer{"one": {Until: until}}
	}
}

// A film and an episode that are kept by themselves are offered the NZBs of the feeds beside the
// torrents, best first. Of one quality an NZB that is stored comes first and one that would be
// downloaded last. Nothing is offered that cannot be had now.
func TestFedNZBsOfTitles(t *testing.T) {
	tomorrow := testEpoch.Add(100 * 24 * time.Hour)
	for _, tc := range []struct {
		name   string
		stored []string
		set    func(*fedHousehold)
		job    func(*Job)
		want   string
	}{
		{name: "beside an account", want: "n3@one t n2@one n1@one"},
		{name: "one is stored", stored: []string{"n2"}, want: "n3@one n2@one t n1@one"},
		{name: "Usenet alone", set: func(w *fedHousehold) { w.adds = false }, want: "n3@one n2@one n1@one"},
		{name: "the accounts are full", set: func(w *fedHousehold) { w.full(time.Hour) }, want: "n3@one n2@one n1@one"},
		{name: "no account is there", set: func(w *fedHousehold) { w.seasons.Takers = func() []string { return nil } }, want: "n3@one n2@one n1@one"},
		{name: "without Usenet", set: func(w *fedHousehold) { w.seasons.NZBs = nil }, want: "t"},
		{name: "beside an older server", set: func(w *fedHousehold) {
			w.seasons.TitleNZBsKnown = func(context.Context) (bool, error) { return false, nil }
		}, want: "t"},
		{name: "the indexer's day is over", set: func(w *fedHousehold) { w.closed(tomorrow, false) }, want: "t"},
		{name: "it is over, and one is stored", stored: []string{"n2"}, set: func(w *fedHousehold) { w.closed(tomorrow, false) }, want: "n2@one t"},
		{name: "its limits leave nothing, and one is stored", stored: []string{"n1"}, set: func(w *fedHousehold) {
			w.seasons.Indexers = func(context.Context, bool) map[string]core.KeepIndexer {
				return map[string]core.KeepIndexer{"one": {Never: true}}
			}
		}, want: "t n1@one"},
		{name: "the indexer is gone", stored: []string{"n2"}, set: func(w *fedHousehold) {
			w.seasons.Indexers = func(context.Context, bool) map[string]core.KeepIndexer { return map[string]core.KeepIndexer{} }
		}, want: "t"},
		{name: "with all tries behind it", job: func(j *Job) { j.Adds = FirstTries }, want: ""},
		{name: "in line for an account", job: func(j *Job) { j.WaitAccountFP, j.Outcome = "a", JobWaiting }, want: ""},
	} {
		for _, key := range []core.RatingKey{core.MovieKey(1), core.EpisodeKey(1, 1, 1)} {
			w := newFedUsenet(t, tc.stored...)
			j := w.waiting(key, tc.job)
			if tc.set != nil {
				tc.set(w)
			}
			w.work()
			name := filmName(1)
			if key.Kind() == core.KindEpisode {
				name = "Series.Number1.S01E01.1080p.WEB.H264-GRP"
			}
			w.brings("t", "one", name, 2)
			for n, what := range []string{"n1", "n2", "n3"} {
				w.posts(what, "one", name, n+1)
			}
			w.told()
			if got := w.gets(j); got != tc.want {
				t.Errorf("%s, %v: offered %q, want %q", tc.name, key.Kind(), got, tc.want)
			}
		}
	}
}

// An offer has as many of each kind as a search writes down.
func TestFedNZBsAtMost(t *testing.T) {
	w := newFedUsenet(t)
	j := w.waiting(core.MovieKey(1), nil)
	for n := range 15 {
		w.brings("t"+string(rune('a'+n)), "one", filmName(1), 2)
		w.posts("n"+string(rune('a'+n)), "one", filmName(1), 2)
	}
	w.told()
	picks, _ := must(w.s.Job(t.Context(), j.ID)).Fed()
	if n := slices.IndexFunc(picks, func(p Pick) bool { return p.Protocol == UsenetProtocol }); n != askedTorrents || len(picks) != askedTorrents+AskedNZBs {
		t.Errorf("%d torrents of %d", n, len(picks))
	}
}

// What is stored costs nothing, so it is not left out behind ten that cost a download.
func TestFedStoredNZBIsNotLeftOut(t *testing.T) {
	w := newFedUsenet(t, "stored")
	j := w.waiting(core.MovieKey(1), nil)
	for n := range 12 {
		w.posts("n"+string(rune('a'+n)), "one", filmName(1), 2)
	}
	w.posts("stored", "one", filmName(1), 2)
	w.told()
	if got := strings.Fields(w.gets(j)); len(got) != AskedNZBs+1 || got[0] != "stored@one" {
		t.Errorf("offered %q", got)
	}
	if fmt.Sprint(w.asked) != "[13]" {
		t.Errorf("the store was asked for %v at once", w.asked)
	}
}

// What an indexer has left for people is there for a title of a list as soon as a person wants
// it: neither the hint nor the title's job waits for the next day.
func TestFedPersonComesToAList(t *testing.T) {
	for _, after := range []time.Duration{time.Second, hintEvery} {
		w := newFedUsenet(t)
		film := w.waitingFor(byList, core.MovieKey(1), nil)
		w.work()
		w.closed(w.clock.db.Add(9*time.Hour), true)
		w.posts("n", "one", filmName(1), 2)
		if w.told(); w.gets(film) != "" {
			t.Fatalf("for the list it is offered %q", w.gets(film))
		}
		w.later(after)
		must(wishes(w.s).Keep(t.Context(), actor(2, "sources.manage"), film.TitleKey))
		j := must(w.s.Job(t.Context(), film.ID))
		if !j.WaitUntil.IsZero() {
			t.Fatalf("its job still waits: %+v", j)
		}
		wait := w.work() // while its job searches
		j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, w.clock.db.Add(6*time.Hour)
		must(w.s.UpdateJob(t.Context(), j))
		if wait <= 0 || wait > hintEvery {
			t.Errorf("a person %s later: the next look is in %s", after, wait)
		}
		w.later(hintEvery)
		if w.work(); w.gets(film) != "n@one" {
			t.Errorf("a person %s later: then offered %q", after, w.gets(film))
		}
	}
}

type countingDB struct {
	querier
	n int
}

func (c *countingDB) QueryContext(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
	c.n++
	return c.querier.QueryContext(ctx, q, a...)
}

// Turns that follow each other cost no more the more titles are hinted at.
func TestTurnCostsTheSameWithManyHints(t *testing.T) {
	const turns = 5
	var few int
	for _, n := range []int64{10, 10 * moveChunk} {
		w := newFedUsenet(t)
		w.work()
		c := &countingDB{querier: w.s.db}
		w.s.db = c
		w.seasons.hints.due = map[seasonKey]time.Time{}
		for i := range n {
			w.seasons.hints.due[seasonKey{core.MovieKey(i + 1), aTitle}] = w.clock.db
		}
		for range turns {
			if did, _, err := w.seasons.Next(t.Context()); err != nil || !did {
				t.Fatal(did, err)
			}
		}
		if few == 0 {
			few = c.n
		} else if more := c.n - few; more > int(n)/moveChunk {
			t.Errorf("%d turns with %d hints read %d times more than with a few", turns, n, more)
		}
	}
}

// What cannot be had now has its title looked at again right when it can, and no job is woken
// before. A row that comes in between has it looked at too, and does not make that forgotten.
func TestFedNZBsComeBack(t *testing.T) {
	const wait = 3 * time.Hour
	for name, set := range map[string]func(*fedHousehold, *Job){
		"the indexer opens again": func(w *fedHousehold, _ *Job) { w.closed(w.clock.db.Add(wait), false) },
		"it is checked again": func(w *fedHousehold, j *Job) {
			a := HeldNote("n@one", "", w.clock.db.Add(wait))
			a.Saved = true
			j.Attempts = append(j.Attempts, a)
		},
		"an account is read again": func(w *fedHousehold, _ *Job) {
			w.seasons.Unread = func() bool { return true }
			w.seasons.unread = w.clock.db.Add(wait - UnreadHolds)
		},
	} {
		w := newFedUsenet(t)
		film := w.waiting(core.MovieKey(1), func(j *Job) { set(w, j); j.WaitUntil = w.clock.db.Add(100 * time.Hour) })
		w.work()
		end := w.clock.db.Add(wait)
		w.posts("n", "one", filmName(1), 2)
		w.told()
		w.later(time.Hour)
		w.posts("bad", "one", filmName(1), 0) // the ranking refuses it
		w.told()
		before := must(w.s.Job(t.Context(), film.ID))
		if _, fed := before.Fed(); fed || before.Revision != film.Revision {
			t.Errorf("%s: woken early: %+v", name, before)
		}
		w.later(end.Sub(w.clock.db) - time.Minute)
		if w.work(); w.gets(film) != "" {
			t.Errorf("%s: a minute early", name)
		}
		w.later(max(time.Minute, hintEvery)) // the sweep can have looked at it just now
		if w.work(); w.gets(film) != "n@one" {
			t.Errorf("%s: then offered %q", name, w.gets(film))
		}
	}
}

// What an indexer leaves for those that nobody waits for closes it to no one else: neither what
// it says itself, nor what a season's job was told of it.
func TestFedNZBsByWhoWaits(t *testing.T) {
	for name, set := range map[string]func(*fedHousehold){
		"the indexer":    func(w *fedHousehold) { w.closed(w.clock.db.Add(9*time.Hour), true) },
		"a season's job": func(w *fedHousehold) { w.seasons.heard = map[string]time.Time{"one": w.clock.db.Add(9 * time.Hour)} },
	} {
		for who, want := range map[Reason]string{owner: "n@one", byList: ""} {
			w := newFedUsenet(t)
			film := w.waitingFor(who, core.MovieKey(1), nil)
			w.work()
			set(w)
			w.posts("n", "one", filmName(1), 2)
			if w.told(); w.gets(film) != want {
				t.Errorf("%s, for %s: offered %q, want %q", name, who.Reason, w.gets(film), want)
			}
		}
	}
}

// Two indexers can call two posts the same. Each is one of its own: both are offered, and what
// was said of one says nothing of the other.
func TestFedNZBsOfTwoIndexers(t *testing.T) {
	w := newFedUsenet(t)
	film := w.waiting(core.MovieKey(1), nil)
	w.posts("n", "one", filmName(1), 2)
	w.posts("n", "two", filmName(1), 2)
	if w.told(); w.gets(film) != "n@one n@two" {
		t.Fatalf("offered %q", w.gets(film))
	}
	j := must(w.s.Job(t.Context(), film.ID))
	w.cannotNow(NoteAttempts(j, []Attempt{{ReleaseID: "n@one", Outcome: NZBIncomplete}}, w.clock.db))
	w.work()
	w.later(seasonRetry)
	if w.work(); w.gets(film) != "n@two" {
		t.Fatalf("then offered %q", w.gets(film))
	}
	w.comesToNothing(film)
	w.later(24 * time.Hour)
	if w.told(); w.gets(film) != "" {
		t.Errorf("offered %q again", w.gets(film))
	}
}

// The age of a post is that of its first listing, as each says itself: when it was posted, or
// else when it was published, and what is still to come says nothing. That is asked of all rows,
// and an old post does not come again with a new one.
func TestFedNZBAge(t *testing.T) {
	ago := func(d time.Duration) time.Time { return testEpoch.Add(-d) }
	type dates struct{ first, posted, published time.Time }
	for name, tc := range map[string]struct {
		rows []dates
		want time.Time
	}{
		"nobody says":              {rows: []dates{{first: ago(time.Hour)}}, want: ago(time.Hour)},
		"when it was posted":       {rows: []dates{{ago(time.Hour), ago(3 * time.Hour), ago(9 * time.Hour)}}, want: ago(3 * time.Hour)},
		"that is still to come":    {rows: []dates{{ago(time.Hour), ago(-time.Hour), ago(9 * time.Hour)}}, want: ago(9 * time.Hour)},
		"the other listing is old": {rows: []dates{{ago(time.Hour), ago(2 * time.Hour), ago(time.Hour)}, {first: ago(5 * time.Hour)}}, want: ago(5 * time.Hour)},
		"older than what is kept":  {rows: []dates{{first: ago(time.Hour)}, {first: ago(fedFor + time.Hour)}}},
	} {
		w := newFedUsenet(t)
		film := w.waiting(core.MovieKey(1), nil)
		for _, d := range tc.rows {
			w.posts("n", "one", filmName(1), 2)
			row := &w.rows[len(w.rows)-1]
			row.first, row.UsenetDate, row.PubDate = d.first, d.posted, d.published
		}
		w.told()
		picks, _ := must(w.s.Job(t.Context(), film.ID)).Fed()
		if tc.want.IsZero() {
			if len(picks) != 0 {
				t.Errorf("%s: offered %+v", name, picks)
			}
		} else if len(picks) != 1 || picks[0].Listed != ms(tc.want) {
			t.Errorf("%s: %+v, want %v", name, picks, tc.want)
		}
	}
}

// A post that a feed lists twice is as old as the first time, whichever row comes first.
func TestFedNZBListedTwice(t *testing.T) {
	for _, turned := range []bool{false, true} {
		w := newFedUsenet(t)
		film := w.waiting(core.MovieKey(1), nil)
		first := w.clock.db
		w.posts("n", "one", filmName(1), 2)
		w.later(3 * time.Hour)
		w.posts("n", "one", filmName(1), 2)
		if turned {
			slices.Reverse(w.rows)
		}
		w.told()
		if picks, _ := must(w.s.Job(t.Context(), film.ID)).Fed(); len(picks) != 1 || picks[0].Listed != ms(first) {
			t.Errorf("turned %t: %+v", turned, picks)
		}
	}
}

// Whatever kept an NZB from its turn, somebody who plays for example, it is tried again ten
// minutes later and not before, also while no account has room.
func TestFedNZBNotTriedAgainAtOnce(t *testing.T) {
	for _, full := range []bool{false, true} {
		w := newFedUsenet(t)
		film := w.waiting(core.MovieKey(1), nil)
		if full {
			w.full(100 * time.Hour)
		}
		w.posts("n", "one", filmName(1), 2)
		if w.told(); w.gets(film) == "" {
			t.Fatal("nothing was offered")
		}
		w.cannotNow(must(w.s.Job(t.Context(), film.ID)))
		w.work()
		w.later(seasonRetry - time.Second)
		if w.work(); w.gets(film) != "" {
			t.Errorf("full %t: again at once", full)
		}
		w.later(time.Second)
		if w.work(); w.gets(film) != "n@one" {
			t.Errorf("full %t: then offered %q", full, w.gets(film))
		}
	}
}

// What a person wants does not wait for what is being tried for a list, but the other way round.
func TestFedPersonBeforeAList(t *testing.T) {
	for _, tc := range []struct {
		first, second Reason
		beside        bool
	}{{byList, owner, true}, {owner, byList, false}, {byList, byList, false}} {
		w := newFedUsenet(t)
		one, two := w.waitingFor(tc.first, core.MovieKey(1), nil), w.waitingFor(tc.second, core.MovieKey(2), nil)
		w.posts("a", "one", filmName(1), 2)
		w.told()
		w.posts("b", "one", filmName(2), 2)
		if w.told(); w.gets(one) != "a@one" || (w.gets(two) == "b@one") != tc.beside {
			t.Errorf("%s, then %s: offered %q and %q", tc.first.Reason, tc.second.Reason, w.gets(one), w.gets(two))
		}
	}
}

// Once the last older server is gone the titles that wait are gone through at once: nothing had
// hinted at what they are offered from then on.
func TestFedNZBsOnceAllServersKnow(t *testing.T) {
	w := newFedUsenet(t)
	known := false
	w.seasons.TitleNZBsKnown = func(context.Context) (bool, error) { return known, nil }
	film := w.waiting(core.MovieKey(1), nil)
	w.posts("n", "one", filmName(1), 2)
	if w.told(); w.gets(film) != "" {
		t.Fatalf("beside an older server: offered %q", w.gets(film))
	}
	known = true
	w.later(hintEvery)
	if w.work(); w.gets(film) != "n@one" {
		t.Errorf("then offered %q", w.gets(film))
	}
}

// stops ends job j after its tries.
func (w *fedHousehold) stops(j Job) {
	w.t.Helper()
	j = must(w.s.Job(w.t.Context(), j.ID))
	j.Adds, j.Status, j.Outcome, j.WaitUntil, j.RetryAt = FirstTries, JobFailed, JobExhausted, time.Time{}, time.Time{}
	must(w.s.UpdateJob(w.t.Context(), j))
}

// lookedAt has the leader work, a second for each turn, and is how often it ranked something.
func (w *fedHousehold) lookedAt() int {
	w.t.Helper()
	before := len(w.parts)
	w.seasons.FeedsRead()
	for range 20 {
		did, _, err := w.seasons.Next(w.t.Context())
		if check(w.t, err); !did {
			return len(w.parts) - before
		}
		w.later(time.Second)
	}
	w.t.Fatalf("no end after %d looks", len(w.parts)-before)
	return 0
}

// A title that nobody waits for is not looked at again and again for what an indexer has that is
// closed: who waits is what its jobs say, not who keeps it. One that a raised number of tries put
// back is a person's and waits as a list's.
func TestFedHintGoesByTheJobs(t *testing.T) {
	ctx := t.Context()
	w := newFedUsenet(t)
	j := w.waiting(core.MovieKey(1), nil)
	w.work()
	w.stops(j)
	w.later(time.Minute)
	w.posts("late", "one", filmName(1), 9)
	if w.told(); w.gets(j) != "" {
		t.Fatalf("after its tries it is offered %q", w.gets(j))
	}
	w.s.SetTries(func() int { return 20 }, func(context.Context) (bool, error) { return true, nil })
	_, _, err := w.s.FollowTries(ctx, FirstTries)
	check(t, err)
	if j = must(w.s.Job(ctx, j.ID)); j.Status != JobQueued {
		t.Fatalf("it does not go on: %+v", j)
	}
	j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, w.clock.db.Add(6*time.Hour)
	must(w.s.UpdateJob(ctx, j))
	w.later(10 * time.Minute)
	w.closed(w.clock.db.Add(time.Hour), true)
	w.posts("shut", "one", filmName(1), 8)
	if n := w.lookedAt(); n > 2 {
		t.Errorf("looked at %d times", n)
	}
	if of := must(w.seasons.ofLists(ctx, nil, w.clock.db.Add(time.Hour))); !of[j.TitleKey] {
		t.Error("a person waits for it")
	}

	// Nor if a person waits for another version, which has tried what there is.
	v := newFedUsenet(t)
	jobs := v.missesIn(core.MovieKey(1))
	must(v.db.ExecContext(ctx, `UPDATE keep_jobs SET batch='list-tries',rank=1 WHERE id=?`, jobs[0].ID))
	v.work()
	v.later(time.Hour)
	v.closed(v.clock.db.Add(5*time.Hour), true)
	v.posts("first", "one", filmName(1), 9)
	must(v.s.UpdateJob(ctx, NoteAttempts(must(v.s.Job(ctx, jobs[1].ID)), []Attempt{{ReleaseID: "first@one", Outcome: NZBIncomplete}}, v.clock.db)))
	if n := v.lookedAt(); n > 2 {
		t.Errorf("beside another version it is looked at %d times", n)
	}
	if of := must(v.seasons.ofLists(ctx, nil, v.clock.db.Add(time.Hour))); of[jobs[1].TitleKey] {
		t.Error("nobody waits for the other version")
	}
}

// A title that an import added is nobody's for the feeds as for a search: an indexer that has only
// the people's part of its day left gives it nothing.
func TestFedNZBOfAnImport(t *testing.T) {
	for _, tc := range []struct {
		batch string
		gets  string
	}{{"", "n@one"}, {importBatch + "1", ""}} { // nobody waits for what an import makes
		w := newFedUsenet(t)
		film := w.waiting(core.MovieKey(1), nil)
		must(w.db.ExecContext(t.Context(), `UPDATE keep_jobs SET batch=? WHERE id=?`, tc.batch, film.ID))
		w.closed(w.clock.db.Add(time.Hour), true)
		w.posts("n", "one", filmName(1), 2)
		if w.told(); w.gets(film) != tc.gets {
			t.Errorf("batch %q: offered %q, want %q", tc.batch, w.gets(film), tc.gets)
		}
	}
	// An episode of a show that an import is still at gets what that has. What the feeds have
	// stays for later. One that only a person keeps is none of the import's.
	w := newCopyHousehold(t)
	w.usenet()
	w.keep(1, 1)
	w.settles()
	its := must(w.s.Find(t.Context(), core.EpisodeKey(1, 1, 1), ScopeTitle, AutoSlot))
	j := must(w.s.AddJob(t.Context(), Job{KeepID: its.ID, TitleKey: its.TitleKey, Kind: JobAdd}))
	j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, w.clock.db.Add(24*time.Hour)
	j = must(w.s.UpdateJob(t.Context(), j))
	other := w.waiting(core.EpisodeKey(2, 1, 1), func(j *Job) { j.WaitUntil = w.clock.db.Add(24 * time.Hour) })
	end := w.importing(1)
	w.posts("e", "one", "Series.Number1.S01E01.1080p.WEB.H264-GRP", 2)
	w.posts("o", "one", "Series.Number2.S01E01.1080p.WEB.H264-GRP", 2)
	for _, gets := range []string{"", "e@one"} {
		w.told()
		w.later(2 * hintEvery)
		if w.work(); w.gets(j) != gets || w.gets(other) != "o@one" {
			t.Errorf("offered %q and %q, want %q first", w.gets(j), w.gets(other), gets)
		}
		end()
	}
}

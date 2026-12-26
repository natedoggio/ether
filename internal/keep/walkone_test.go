package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// oneWorld is a household in which titles are looked for at the indexer "ix". What that
// has is by the title: "t1 n1" for a torrent and an NZB.
type oneWorld struct {
	*fedHousehold
	of     *OneSource // nil: it was removed
	has    map[core.RatingKey]string
	how    func(core.RatingKey) (core.SourceAnswer, time.Time) // nil: it answers
	notOut bool
	asks   []string
	from   []string // the source of each of asks
	kind   string   // of the refusal, if how says that it is none of the source's own
	anime  map[core.RatingKey]bool
}

const theOne, theOther = "ix", "ix2"

func newOneWorld(t *testing.T, feeds bool) *oneWorld {
	t.Helper()
	w := &oneWorld{fedHousehold: newFedHousehold(t), has: map[core.RatingKey]string{}}
	w.of = &OneSource{ID: theOne, Name: "One", On: true, Torrents: true, NZBs: true, MayAsk: func(as core.KeepAsker) bool { return as.Profile != "Elsewhere" }}
	if !feeds {
		w.feeds = nil
	}
	w.again()
	return w
}

// again begins a new term of the leader.
func (w *oneWorld) again() {
	w.term()
	svc := w.svc
	title := svc.CatalogTitle
	svc.Source = func(_ context.Context, id string) (OneSource, error) {
		if w.of == nil || id != theOne && id != theOther {
			return OneSource{}, ErrSourceGone
		}
		of := *w.of
		of.ID = id
		return of, nil
	}
	svc.StoredTitle = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		if key.Kind() == core.KindMovie {
			film := fedFilm(key)
			if w.anime[key] {
				film.Keywords = []string{"anime"}
			}
			return &film, nil
		}
		return title(ctx, key)
	}
	svc.Review = func(ctx context.Context, t *core.Title, _ core.KeepAsker) (r core.KeepReview, err error) {
		if !w.hears(ctx, t.Key, fmt.Sprint("film ", t.Key.TMDB())) {
			return r, core.ErrSourceUnavailable
		}
		r.Ranked = true
		for _, name := range strings.Fields(w.has[t.Key]) {
			rel := core.Release{ID: name, IndexerID: theOne, Name: filmName(t.Key.TMDB()), Size: 9, Protocol: core.ProtocolTorrent, InfoHash: fedHash(name)}
			if w.names[rel.InfoHash] = name; name[0] == 'n' {
				rel.Protocol, rel.InfoHash, rel.GUID, rel.NZBURL = core.ProtocolUsenet, "", "guid-"+name, "https://ix.invalid/"+name
			}
			r.Eligible, r.Steps = append(r.Eligible, rel), append(r.Steps, 1)
		}
		return r, nil
	}
	svc.ReviewVersions = func(ctx context.Context, t *core.Title, of []core.KeepAsker) ([]core.KeepSeasonReview, error) {
		r, err := svc.Review(ctx, t, of[0])
		return slices.Repeat([]core.KeepSeasonReview{{KeepReview: r, Err: err}}, len(of)), nil
	}
	seasons := svc.ReviewSeason
	svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		season := of[0].Title.Key.Parent()
		if !w.hears(ctx, season, fmt.Sprintf("season %d/%d", season.Parent().TMDB(), of[0].Title.Season)) {
			return core.ErrSourceUnavailable
		}
		searches, at, ranked, offers := w.searches, w.at, w.ranked, w.offers
		w.offers = func(e core.ListedEpisode) string { return w.has[e.Key] }
		err := seasons(ctx, of, use)
		w.searches, w.at, w.ranked, w.offers = searches, at, ranked, offers
		return err
	}
	w.seasons.One = &AtOne{Service: svc, When: func(context.Context, *core.Title) (time.Time, func(core.Release) bool, error) {
		if w.notOut {
			return time.Time{}, nil, nil
		}
		return time.Time{}, func(core.Release) bool { return true }, nil
	}, Later: func() func(core.Release) (core.Release, bool) {
		return func(r core.Release) (core.Release, bool) { return r, true }
	}}
}

// hears notes that the source is asked, and says whether it answers.
func (w *oneWorld) hears(ctx context.Context, key core.RatingKey, what string) bool {
	w.t.Helper()
	from := slices.DeleteFunc([]string{theOne, theOther, "another"}, func(id string) bool { return core.IndexerSkipped(ctx, id) })
	if !core.SlowList(ctx) || len(from) != 1 || from[0] == "another" {
		w.t.Fatalf("%s: %v are asked, or in a hurry", what, from)
	}
	w.asks, w.from = append(w.asks, what), append(w.from, from[0])
	how, until := core.SourceAnswered, time.Time{}
	if w.how != nil {
		how, until = w.how(key)
	}
	if until.IsZero() || w.kind != "" {
		core.NoteSourceAnswer(ctx, how, until, slices.DeleteFunc([]string{w.kind}, func(k string) bool { return k == "" })...)
	} else {
		core.NoteSourceNamed(ctx, how, until)
	}
	return how == core.SourceAnswered
}

func (w *oneWorld) search(keys ...core.RatingKey) Walk {
	w.t.Helper()
	var titles []WalkTitle
	for _, key := range keys {
		t := WalkTitle{Key: key}
		if key.Kind() == core.KindSeason {
			t = WalkTitle{key.Parent(), key.Season()}
		}
		titles = append(titles, t)
	}
	l, _, err := w.svc.SearchTitles(w.t.Context(), keeper, theOne, titles)
	check(w.t, err)
	return l
}

func (w *oneWorld) list() Walk {
	w.t.Helper()
	return must(w.s.walk(w.t.Context(), theOne))
}

// asSaved has the person's service know the source too.
func (w *oneWorld) asSaved() {
	of := w.seasons.One.Service
	w.svc.Source, w.svc.StoredTitle, w.svc.Enabled = of.Source, of.StoredTitle, func() bool { return true }
}

// waitOn has each job that is due look again, in vain, as its own loop would.
func (w *oneWorld) waitOn() {
	w.t.Helper()
	at := ms(w.clock.db.Add(6 * time.Hour))
	must(w.db.ExecContext(w.t.Context(), `UPDATE keep_jobs SET wait_until=?,due_at=? WHERE status='waiting' AND outcome='no-release' AND due_at>0 AND due_at<=?`, at, at, ms(w.clock.db)))
}

// ends works until the list has ended, wakes only when something is due, and has each offer
// come to nothing. each is called before each waking.
func (w *oneWorld) ends(each func()) Walk {
	w.t.Helper()
	for range 5000 {
		w.waitOn()
		wait := w.work()
		if try := w.seasons.One.try; try != nil {
			if j := must(w.s.Job(w.t.Context(), try.job)); isFed(j) {
				w.comesToNothing(j)
				continue
			}
		}
		if l := w.list(); !l.Ended.IsZero() {
			return l
		}
		if wait <= 0 {
			w.t.Fatalf("it waits for nothing: %+v", w.list())
		}
		if w.later(wait); each != nil {
			each()
		}
	}
	w.t.Fatalf("no end: %+v", w.list())
	return Walk{}
}

// isFed reports whether the job has an offer to try.
func isFed(j Job) bool { _, ok := j.Fed(); return ok }

// A film with a job that waits is looked for at the one source, and its job is offered what
// there is, NZBs too, whether there are feeds or not. Nothing of the job counts as searched,
// and it waits on as before.
func TestLookForAtOneSource(t *testing.T) {
	for _, feeds := range []bool{true, false} {
		w := newOneWorld(t, feeds)
		film := w.waiting(core.MovieKey(1), nil)
		w.has[film.TitleKey] = "t1 n1 n2"
		w.search(film.TitleKey)
		w.work()
		j := must(w.s.Job(t.Context(), film.ID))
		picks, _ := j.Fed()
		var got []string
		for _, p := range picks {
			got = append(got, fmt.Sprint(p.Release, " ", p.Protocol, " ", p.GUID))
		}
		if !slices.Equal(w.asks, []string{"film 1"}) || !slices.Equal(got, []string{"t1  ", "n1 usenet guid-n1", "n2 usenet guid-n2"}) || !j.Unattended(false) || j.OfList() {
			t.Errorf("feeds %v: asked %v, offered %v, %+v", feeds, w.asks, got, j)
		}
		w.comesToNothing(j)
		l := w.ends(nil)
		if j = must(w.s.Job(t.Context(), film.ID)); !j.WaitUntil.Equal(film.WaitUntil) || j.Outcome != film.Outcome || j.Unattended(false) || len(w.asks) != 1 {
			t.Errorf("feeds %v: it does not wait as before: %+v, %v", feeds, j, w.asks)
		}
		if l.Searched != 1 || l.Began != 1 || len(l.Passed) != 0 {
			t.Errorf("feeds %v: %+v", feeds, l)
		}
	}
}

// Only what misses its copy and can use an answer is looked for: for no other title is the
// source asked.
func TestNotLookedForAtOneSource(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(w *oneWorld, j Job)
		want Passed
	}{
		"it has its copy by now": {func(w *oneWorld, j Job) { w.names["c"] = "c"; w.tie(j.KeepID, fedHash("c")) }, PassedCopied},
		"it is at work": {func(w *oneWorld, j Job) {
			must(w.db.ExecContext(w.t.Context(), `UPDATE keep_jobs SET status='queued',due_at=0 WHERE id=?`, j.ID))
		}, PassedBusy},
		"it waits for a person": {func(w *oneWorld, j Job) {
			j.Reason = ReasonPicked
			must(w.s.UpdateJob(w.t.Context(), j))
		}, PassedBusy},
		"it is not kept": {func(w *oneWorld, j Job) { must(w.s.RemoveReason(w.t.Context(), j.KeepID, owner)) }, PassedUnwanted},
		"its profile may not use it": {func(w *oneWorld, j Job) {
			must(w.db.ExecContext(w.t.Context(), `UPDATE keep_titles SET profile='Elsewhere' WHERE id=?`, j.KeepID))
		}, PassedNoSource},
		"it is not out at home": {func(w *oneWorld, _ Job) { w.notOut = true }, PassedNotOut},
	} {
		w := newOneWorld(t, false)
		j := w.waiting(core.MovieKey(1), nil)
		w.has[j.TitleKey] = "t1"
		tc.set(w, j)
		w.search(j.TitleKey)
		if l := w.ends(nil); len(w.asks) != 0 || l.Passed[tc.want] != 1 || l.Searched != 0 {
			t.Errorf("%s: asked %v, %+v", name, w.asks, l)
		}
	}
}

// A title in several versions is one search there, ranked for each version that may use the
// indexer, also beside one with the same profile. One that does not answer is not asked again
// for the next version.
func TestVersionsAtOneSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		first, far bool // who may use it
		silent     bool
	}{
		{"both may", true, true, false}, {"the further one alone", false, true, false}, {"the first alone", true, false, false}, {"nobody", false, false, false}, {"it does not answer", true, true, true},
	} {
		w := newOneWorld(t, false)
		film := w.waiting(core.MovieKey(1), nil)
		const profile = "HD"
		must(w.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile=? WHERE id=?`, profile, film.KeepID))
		keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, profile}, {"far", profile}})
		second := versionRow(t, w.s, film.TitleKey, "far")
		for _, id := range []int64{film.KeepID, second.ID} { // both wait, whatever that began
			jobs := must(w.s.Jobs(t.Context(), id))
			if len(jobs) == 0 {
				jobs = []Job{must(w.s.AddJob(t.Context(), Job{KeepID: id, TitleKey: film.TitleKey, Kind: JobAdd}))}
			}
			j := jobs[len(jobs)-1]
			j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, w.clock.db.Add(6*time.Hour)
			must(w.s.UpdateJob(t.Context(), j))
		}
		w.has[film.TitleKey] = "t1"
		w.of.MayAsk = func(as core.KeepAsker) bool {
			return as.Profile == profile && (as.Version == "" && tc.first || as.Version == "far" && tc.far)
		}
		if tc.silent {
			w.how = func(core.RatingKey) (core.SourceAnswer, time.Time) { return core.SourceFailed, time.Time{} }
		}
		w.search(film.TitleKey)
		turned(w.seasons.Next(t.Context()))
		if once := tc.first || tc.far; len(w.asks) != map[bool]int{true: 1}[once] || (len(w.seasons.One.titles) > 0) != (once && !tc.silent) {
			t.Errorf("%s: asked %v, found for %d titles", tc.name, w.asks, len(w.seasons.One.titles))
		}
		for _, found := range w.seasons.One.titles {
			_, one := found.picks[film.KeepID]
			if _, two := found.picks[second.ID]; one != tc.first || two != tc.far {
				t.Errorf("%s: offered to the first: %v, to the further one: %v", tc.name, one, two)
			}
		}
	}
}

// What one version got is offered if the ranking for another one failed: the source is not asked
// again for it.
func TestOneVersionFailsAtOneSource(t *testing.T) {
	for _, all := range []bool{false, true} {
		w := newOneWorld(t, false)
		film := w.waiting(core.MovieKey(1), nil)
		must(w.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='HD' WHERE id=?`, film.KeepID))
		keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "HD"}, {"far", "4K"}})
		second := versionRow(t, w.s, film.TitleKey, "far")
		jobs := must(w.s.Jobs(t.Context(), second.ID))
		if len(jobs) == 0 {
			jobs = []Job{must(w.s.AddJob(t.Context(), Job{KeepID: second.ID, TitleKey: film.TitleKey, Kind: JobAdd}))}
		}
		j := jobs[len(jobs)-1]
		j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, w.clock.db.Add(6*time.Hour)
		must(w.s.UpdateJob(t.Context(), j))
		w.has[film.TitleKey] = "t1"
		one := w.seasons.One
		review := one.Service.ReviewVersions
		one.Service.ReviewVersions = func(ctx context.Context, title *core.Title, of []core.KeepAsker) ([]core.KeepSeasonReview, error) {
			out, err := review(ctx, title, of)
			for i, as := range of {
				if all || as.Version == "far" {
					out[i] = core.KeepSeasonReview{Err: errors.New("it cannot be ranked")}
				}
			}
			return out, err
		}
		w.search(film.TitleKey)
		_, _, err := w.seasons.Next(t.Context())
		got := false
		for _, found := range one.titles {
			got = len(found.picks[film.KeepID]) > 0 && len(found.picks) == 1
		}
		if len(w.asks) != 1 || err == nil || got == all {
			t.Errorf("all fail %v: asked %v, the first was offered something: %v, %v", all, w.asks, got, err)
		}
	}
}

// One search a minute, whatever it brings, and nothing where nobody uses it.
func TestOneSourceIsAskedSlowly(t *testing.T) {
	w := newOneWorld(t, true)
	var keys []core.RatingKey
	for n := range int64(4) {
		keys = append(keys, w.waiting(core.MovieKey(n+1), nil).TitleKey)
	}
	w.work()
	if len(w.asks) != 0 {
		t.Fatalf("asked without a list: %v", w.asks)
	}
	w.search(keys...)
	for n := range keys {
		if wait := w.work(); len(w.asks) != n+1 || n+1 < len(keys) && wait != onePace {
			t.Fatalf("after %d minutes %v, waits %s", n, w.asks, wait)
		}
		w.later(onePace)
	}
	if l := w.ends(nil); l.Searched != 4 || l.Began != 0 {
		t.Errorf("%+v", l)
	}
}

// Two indexers have their turns one after the other, and the end of one list is not that of
// the other.
func TestTwoSourcesTakeTurns(t *testing.T) {
	w := newOneWorld(t, true)
	var titles []WalkTitle
	for n := range int64(3) {
		titles = append(titles, WalkTitle{Key: w.waiting(core.MovieKey(n+1), nil).TitleKey})
	}
	w.search(titles[0].Key, titles[1].Key, titles[2].Key)
	_, _, err := w.svc.SearchTitles(t.Context(), keeper, theOther, titles[:2])
	check(t, err)
	for n := range 5 {
		if w.work(); len(w.asks) != n+1 {
			t.Fatalf("after %d minutes %v", n, w.asks)
		}
		w.later(onePace)
	}
	w.work()
	if want := []string{theOne, theOther, theOne, theOther, theOne}; !slices.Equal(w.from, want) {
		t.Errorf("asked %v, want %v", w.from, want)
	}
	for source, n := range map[string]int{theOne: 3, theOther: 2} {
		if l := must(w.s.walk(t.Context(), source)); l.Ended.IsZero() || l.Searched != n {
			t.Errorf("%s: %+v", source, l)
		}
	}
}

// What nothing was said of is offered again, and what was said is final.
func TestFoundAtOneSourceIsOfferedAgain(t *testing.T) {
	w := newOneWorld(t, false)
	film := w.waiting(core.MovieKey(1), nil)
	w.has[film.TitleKey] = "n1 n2"
	w.search(film.TitleKey)
	w.work()
	job := func() Job { return must(w.s.Job(t.Context(), film.ID)) }
	w.cannotNow(job()) // somebody played
	if wait := w.work(); isFed(job()) || wait <= 0 || wait > seasonRetry {
		t.Fatalf("offered again at once, or waits %s", wait)
	}
	w.later(seasonRetry)
	w.work()
	if picks, _ := job().Fed(); len(picks) != 2 {
		t.Fatalf("offered again: %+v", picks)
	}
	j := NoteAttempts(job(), []Attempt{{ReleaseID: "n1", Outcome: NZBIncomplete}}, w.clock.db)
	w.cannotNow(j)
	w.later(seasonRetry)
	w.work()
	if picks, _ := job().Fed(); len(picks) != 1 || picks[0].Release != "n2" {
		t.Errorf("then %+v", picks)
	}
	w.comesToNothing(job())
	w.later(seasonRetry)
	if w.work(); isFed(job()) || len(w.asks) != 1 || w.seasons.One.titles[titleFound{film.TitleKey, theOne}] != nil {
		t.Errorf("offered once more, or asked %v", w.asks)
	}
}

// A title whose job waits for another version holds up no other one of the list.
func TestWaitForAVersionHoldsNoList(t *testing.T) {
	w := newOneWorld(t, false)
	first, second := w.waiting(core.MovieKey(1), nil), w.waiting(core.MovieKey(2), nil)
	w.has[first.TitleKey], w.has[second.TitleKey] = "a", "b"
	w.search(first.TitleKey, second.TitleKey)
	w.work()
	j := must(w.s.Job(t.Context(), first.ID))
	if !isFed(j) || isFed(must(w.s.Job(t.Context(), second.ID))) {
		t.Fatalf("offered %+v", j)
	}
	j.Outcome, j.WaitUntil, j.OthersUntil = JobDownloading, w.clock.db.Add(time.Hour), w.clock.db.Add(OthersWait)
	must(w.s.UpdateJob(t.Context(), j))
	for n := 0; n < 5 && !isFed(must(w.s.Job(t.Context(), second.ID))); n++ {
		w.later(w.work())
	}
	if at := w.clock.db.Sub(testEpoch); !isFed(must(w.s.Job(t.Context(), second.ID))) || at >= seasonRetry {
		t.Errorf("the other one waits for it, after %s", at)
	}
}

// While its one source does not answer, a list waits for it as a whole, and is over after a
// week. A title that alone gets no answer is passed over.
func TestOneSourceDoesNotAnswer(t *testing.T) {
	const day = 24 * time.Hour
	for name, tc := range map[string]struct {
		how  func(w *oneWorld, key core.RatingKey, first time.Time) (core.SourceAnswer, time.Time)
		set  func(w *oneWorld)
		want Walk
		days int
		most int // searches
	}{
		"it is away for good": {
			how: func(*oneWorld, core.RatingKey, time.Time) (core.SourceAnswer, time.Time) {
				return core.SourceFailed, time.Time{}
			},
			want: Walk{Passed: map[Passed]int{PassedSilent: 3}}, days: 7, most: 7 * 48,
		},
		"it says when": {
			how: func(w *oneWorld, _ core.RatingKey, _ time.Time) (core.SourceAnswer, time.Time) {
				return core.SourceHeld, w.clock.db.Truncate(day).Add(day)
			},
			want: Walk{Passed: map[Passed]int{PassedSilent: 3}}, days: 7, most: 8,
		},
		"it is back after five days": {
			how: func(w *oneWorld, _ core.RatingKey, first time.Time) (core.SourceAnswer, time.Time) {
				if w.clock.db.Sub(first) < 5*day {
					return core.SourceFailed, time.Time{}
				}
				return core.SourceAnswered, time.Time{}
			},
			want: Walk{Searched: 3}, days: 5, most: 5*48 + 3,
		},
		"it fails for one title": {
			how: func(_ *oneWorld, key core.RatingKey, _ time.Time) (core.SourceAnswer, time.Time) {
				if key.TMDB() == 1 {
					return core.SourceFailed, time.Time{}
				}
				return core.SourceAnswered, time.Time{}
			},
			want: Walk{Searched: 2, Passed: map[Passed]int{PassedSilent: 1}}, days: 0, most: 5,
		},
		"it asks for patience at one title, again and again": {
			how: func(w *oneWorld, key core.RatingKey, first time.Time) (core.SourceAnswer, time.Time) {
				if key.TMDB() == 1 && w.clock.db.Sub(first) < 3*time.Hour {
					return core.SourceFailed, w.clock.db.Add(20 * time.Minute)
				}
				return core.SourceAnswered, time.Time{}
			},
			want: Walk{Searched: 3}, days: 0, most: 13,
		},
		"it is off for a month, and then removed": {
			set:  func(w *oneWorld) { w.of.On = false },
			want: Walk{Passed: map[Passed]int{PassedNoSource: 3}}, days: 30,
		},
		"it may never be asked": {
			set:  func(w *oneWorld) { w.of.Limited = true },
			want: Walk{Passed: map[Passed]int{PassedNoSource: 3}},
		},
	} {
		for _, restarts := range []bool{false, true} {
			w := newOneWorld(t, false)
			w.clock.db = w.clock.db.Truncate(day)
			first := w.clock.db
			if tc.how != nil {
				w.how = func(key core.RatingKey) (core.SourceAnswer, time.Time) { return tc.how(w, key, first) }
			}
			if tc.set != nil {
				tc.set(w)
			}
			w.search(w.waiting(core.MovieKey(1), nil).TitleKey, w.waiting(core.MovieKey(2), nil).TitleKey, w.waiting(core.MovieKey(3), nil).TitleKey)
			today := first
			l := w.ends(func() {
				if d := w.clock.db.Truncate(day); restarts && !d.Equal(today) {
					today = d
					w.again()
				}
				if w.clock.db.Sub(first) >= 30*day {
					w.of = nil
				}
			})
			if l.Searched != tc.want.Searched || !mapsEqual(l.Passed, tc.want.Passed) || int(l.Ended.Sub(first)/day) != tc.days || len(w.asks) > tc.most {
				t.Errorf("%s, with restarts %v: %+v after %v, asked %d times", name, restarts, l, l.Ended.Sub(first), len(w.asks))
			}
		}
	}
}

func mapsEqual(a, b map[Passed]int) bool { return fmt.Sprint(a) == fmt.Sprint(b) || len(a)+len(b) == 0 }

// Once the sources are edited the list does not wait any longer.
func TestOneSourceEdited(t *testing.T) {
	w := newOneWorld(t, false)
	down := true
	w.how = func(core.RatingKey) (core.SourceAnswer, time.Time) {
		if down {
			return core.SourceHeld, w.clock.db.Add(20 * time.Hour)
		}
		return core.SourceAnswered, time.Time{}
	}
	w.search(w.waiting(core.MovieKey(1), nil).TitleKey)
	w.work()
	w.later(onePace)
	if wait := w.work(); wait != 20*time.Hour-onePace {
		t.Fatalf("it waits %s", wait)
	}
	w.later(time.Hour)
	if w.work(); len(w.asks) != 1 {
		t.Fatalf("asked meanwhile: %v", w.asks)
	}
	down = false
	check(t, w.s.SourcesEdited(t.Context()))
	if l := w.ends(nil); l.Searched != 1 || len(w.asks) != 2 || !l.Ended.Equal(w.clock.db) {
		t.Errorf("%+v, asked %v", l, w.asks)
	}
}

// What is found for a season goes to its turn, as what the feeds bring does: it has a lead at
// once, though the season rests, and nothing of this counts as a search of the season. That
// is so without feeds, and for a show that takes none.
func TestSeasonAtOneSource(t *testing.T) {
	season := func(n int64) core.RatingKey { return core.SeasonKey(n, 1) }
	saves := func(w *oneWorld) {
		w.of.Torrents, w.seasons.NZBs = false, func() string { return "set" }
	}
	for name, tc := range map[string]struct {
		feeds bool
		set   func(w *oneWorld, show Keep)
		ask   int
		sent  bool
		want  Passed
	}{
		"with feeds":                  {feeds: true, ask: 1, sent: true},
		"without feeds":               {ask: 1, sent: true},
		"a show that takes none":      {feeds: true, set: func(w *oneWorld, k Keep) { w.edit(k, ShowEdit{Feeds: new(bool)}) }, ask: 1, sent: true},
		"a show without automatic":    {feeds: true, set: func(w *oneWorld, k Keep) { w.edit(k, ShowEdit{Auto: new(bool)}) }, want: PassedUnwanted},
		"a source that has NZBs only": {set: func(w *oneWorld, _ Keep) { saves(w) }, ask: 1, sent: true},
		"and somewhere a server that knows none of a season": {set: func(w *oneWorld, _ Keep) {
			saves(w)
			w.seasons.NZBsKnown = func(context.Context) (bool, error) { return false, nil }
		}, want: PassedNoSource},
		"no profile may use it": {set: func(w *oneWorld, k Keep) { w.set(k.TitleKey.TMDB(), 0, "Elsewhere") }, want: PassedNoSource},
		"all is there": {set: func(w *oneWorld, k Keep) {
			w.names[fedHash("pack")] = "pack"
			for e := 1; e <= 3; e++ {
				w.tie(w.episode3(k, e), fedHash("pack"))
			}
		}, want: PassedCopied},
	} {
		w := newOneWorld(t, tc.feeds)
		show := w.keep(1, 3)
		w.settles()
		if tc.set != nil {
			tc.set(w, show)
			w.settles()
		}
		for e := 1; e <= 3; e++ {
			if w.has[core.EpisodeKey(1, 1, e)] = "pack:2*"; !w.of.Torrents {
				w.has[core.EpisodeKey(1, 1, e)] = "nzb:2*"
			}
		}
		before := w.searched(1, 1)
		w.search(season(1))
		l := w.ends(nil)
		w.work()
		if len(w.asks) != tc.ask || (slices.Contains(w.sent, "pack") || slices.Contains(w.sent, "nzb")) != tc.sent || tc.sent && (l.Searched != 1 || l.Began != 1) || !tc.sent && l.Passed[tc.want] != 1 {
			t.Errorf("%s: asked %v, sent %v, %+v", name, w.asks, w.sent, l)
		}
		if after := w.searched(1, 1); tc.sent && after != before {
			t.Errorf("%s: it counts as a search: %+v, before %+v", name, after, before)
		}
	}
}

func (w *oneWorld) episode3(show Keep, e int) int64 {
	return w.household.of(show.TitleKey.TMDB(), 1, e).ID
}

// What was found for a season is joined to its episodes for seven days, whether or not a list
// goes on meanwhile.
func TestSeasonsFindsAreOldAfterAWeek(t *testing.T) {
	for _, tc := range []struct {
		after time.Duration
		joins bool
	}{{0, true}, {fedFor - time.Second, true}, {fedFor, false}} {
		season, now := seasonKey{show: core.ShowKey(1), season: 1}, time.UnixMilli(1_900_000_000_000)
		o := &AtOne{seasons: map[seasonKey][]foundSeason{season: {{source: "one", at: now, episodes: []foundEpisode{{keep: 7, as: core.KeepAsker{Profile: "HD"}}}}}}}
		f := &seasonFacts{now: now.Add(tc.after), missing: []missingEpisode{{KeepID: 7, KeepAsker: core.KeepAsker{Profile: "HD"}}}}
		if some := o.joinTo(f, season, []int{0}); some != tc.joins || o.found() != tc.joins {
			t.Errorf("after %s: joined %v, still there %v", tc.after, some, o.found())
		}
	}
}

// The list that a person begins has what misses its copy, seasons first, then what people
// keep, then what lists do. What a show does not get by itself is left out, and counted.
func TestWhatIsLookedForAtOneSource(t *testing.T) {
	w := newOneWorld(t, false)
	nameTables(t, w.db)
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.inUse()} })
	ctx := t.Context()
	w.airs(1, 0, 1, day(1))
	w.keep(1, 2, 1)
	w.keep(2, 3)
	w.edit(must(w.s.Find(ctx, core.ShowKey(2), ScopeShow, AutoSlot)), ShowEdit{Auto: new(bool)})
	listed := w.waitingFor(Reason{Reason: "list", Source: "l"}, core.MovieKey(7), nil)
	film := w.waiting(core.MovieKey(8), nil)
	there := w.waiting(core.MovieKey(9), nil)
	w.names["c"] = "c"
	w.tie(there.KeepID, fedHash("c"))
	elsewhere := w.waiting(core.MovieKey(10), nil)
	must(w.db.ExecContext(ctx, `UPDATE keep_titles SET profile='Elsewhere' WHERE id=?`, elsewhere.KeepID))
	check(t, newListWorker().read(ctx, w.s))
	titles, notAuto, unread, err := w.svc.missing(ctx, *w.of, time.Time{})
	check(t, err)
	var got []WalkTitle
	for _, a := range titles {
		got = append(got, a.WalkTitle)
	}
	want := []WalkTitle{{core.ShowKey(1), 1}, {core.ShowKey(1), 2}, {film.TitleKey, 0}, {elsewhere.TitleKey, 0}, {listed.TitleKey, 0}}
	if !slices.Equal(got, want) || notAuto != 3 || unread != 0 {
		t.Errorf("%v, left out %d, unread %d, want %v", got, notAuto, unread, want)
	}
	w.asSaved()
	w.of.Limited, w.of.Day = true, 2
	p := must(w.svc.PreviewSearch(ctx, keeper, SearchFor{Source: theOne}))
	if p.Films != 3 || p.Seasons != 2 || p.NotAuto != 3 || p.Passed[PassedNoSource] != 1 || p.Searches() != 4 || len(p.Sources) != 1 || p.Days(p.Sources[0]) != 2 {
		t.Errorf("%+v", p)
	}
	l, added, err := w.svc.BeginSearch(ctx, keeper, SearchFor{Source: theOne})
	if check(t, err); added != 4 || l.Source != theOne {
		t.Errorf("%+v, %d", l, added)
	}
	for state, set := range map[WalkState]func(){
		WalkRunning: func() {}, WalkSourceOff: func() { w.of.On = false }, WalkAddsOff: func() { w.of.Torrents, w.of.NZBs = false, false },
	} {
		w.of.On, w.of.Torrents, w.of.NZBs = true, true, true
		set()
		if is := must(w.svc.Walks(ctx, keeper)); len(is) != 1 || is[0].State != state {
			t.Errorf("%s: %+v", state, is)
		}
	}
	if _, _, err := w.svc.BeginSearch(ctx, keeper, SearchFor{Source: "another"}); !errors.Is(err, ErrSourceGone) {
		t.Errorf("a source that is not there: %v", err)
	}
	check(t, w.svc.StopWalk(ctx, keeper, theOne))
	if l := w.list(); l.Ended.IsZero() || w.ends(nil).Searched != 0 {
		t.Errorf("it was stopped: %+v", l)
	}
}

// What two sources have is offered from both, whichever answers first: what one finds does
// not take the place of what waits from the other.
func TestTwoSourcesFind(t *testing.T) {
	t.Run("a film whose NZB has to wait", func(t *testing.T) {
		w := newOneWorld(t, false)
		film := w.waiting(core.MovieKey(1), nil)
		w.how = func(core.RatingKey) (core.SourceAnswer, time.Time) {
			w.has[film.TitleKey] = map[string]string{theOne: "n1", theOther: "n2"}[w.from[len(w.from)-1]]
			return core.SourceAnswered, time.Time{}
		}
		w.search(film.TitleKey)
		_, _, err := w.svc.SearchTitles(t.Context(), keeper, theOther, []WalkTitle{{Key: film.TitleKey}})
		check(t, err)
		offered := map[string]int{}
		for range 60 {
			w.work()
			j := must(w.s.Job(t.Context(), film.ID))
			if picks, ok := j.Fed(); ok {
				for _, p := range picks {
					offered[p.Release]++
				}
				w.cannotNow(j)
			}
			w.later(time.Minute)
		}
		if len(w.asks) != 2 || offered["n1"] < 2 || offered["n2"] < 2 {
			t.Errorf("asked %v, offered %v", w.from, offered)
		}
	})
	for _, two := range []bool{false, true} {
		t.Run(fmt.Sprint("a season that has more than its leads, two sources ", two), func(t *testing.T) {
			w := newOneWorld(t, false)
			w.keep(1, 8)
			w.settles()
			w.how = func(core.RatingKey) (core.SourceAnswer, time.Time) {
				for e := 1; e <= 8; e++ {
					name := fmt.Sprintf("e%d:2", e)
					if w.from[len(w.from)-1] == theOther {
						if name = ""; e == 8 {
							name = "e8other:2"
						}
					}
					w.has[core.EpisodeKey(1, 1, e)] = name
				}
				return core.SourceAnswered, time.Time{}
			}
			w.search(core.SeasonKey(1, 1))
			if two {
				_, _, err := w.svc.SearchTitles(t.Context(), keeper, theOther, []WalkTitle{{core.ShowKey(1), 1}})
				check(t, err)
			}
			for range 2 { // before an add has come to anything
				for did := true; did; {
					var err error
					did, _, err = w.seasons.Next(t.Context())
					check(t, err)
				}
				w.later(time.Minute)
			}
			for range 60 {
				w.work()
				w.later(5 * time.Minute)
			}
			for e := 1; e <= 7; e++ {
				if !slices.Contains(w.sent, fmt.Sprint("e", e)) {
					t.Errorf("episode %d is not sent: %v", e, w.sent)
				}
			}
			if !slices.Contains(w.sent, "e8") && !slices.Contains(w.sent, "e8other") {
				t.Errorf("episode 8 is not sent: %v", w.sent)
			}
		})
	}
}

// Whatever is the matter with the source, all of the list waits for it, and says until when
// and why. A restart knows it, nobody is asked meanwhile, and a used-up day is no silence.
func TestOneSourceRests(t *testing.T) {
	const hour = time.Hour
	for name, tc := range map[string]struct {
		how    core.SourceAnswer
		until  time.Duration // zero if it does not say
		kind   string
		state  WalkState
		rests  []time.Duration // one after the other
		silent bool
	}{
		"its day is used up":  {how: core.SourceHeld, until: 9 * hour, kind: core.KeepCoverageIndexerShare, state: WalkDayUsed, rests: []time.Duration{9 * hour, 9 * hour, 9 * hour}},
		"a plugin's hour is":  {how: core.SourceHeld, until: 20 * time.Minute, kind: core.KeepCoverageSourceShare, state: WalkDayUsed, rests: []time.Duration{20 * time.Minute, 20 * time.Minute}},
		"it does not answer":  {how: core.SourceFailed, state: WalkNoAnswer, rests: []time.Duration{hour / 2, hour / 2, hour, 2 * hour, 4 * hour, 6 * hour, 6 * hour}, silent: true},
		"it says when":        {how: core.SourceHeld, until: 3 * hour, state: WalkNoAnswer, rests: []time.Duration{3 * hour, 3 * hour}, silent: true},
		"it says in a moment": {how: core.SourceHeld, until: time.Second, state: WalkNoAnswer, rests: []time.Duration{walkRetry}, silent: true},
		"it says in a month":  {how: core.SourceHeld, until: 720 * hour, state: WalkNoAnswer, rests: []time.Duration{walkLongest}, silent: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newOneWorld(t, false)
			w.asSaved()
			w.kind = tc.kind
			w.how = func(core.RatingKey) (core.SourceAnswer, time.Time) {
				if tc.until == 0 {
					return tc.how, time.Time{}
				}
				return tc.how, w.clock.db.Add(tc.until)
			}
			var keys []core.RatingKey
			for n := range int64(9) {
				keys = append(keys, w.waiting(core.MovieKey(n+1), nil).TitleKey)
			}
			w.search(keys...)
			for i, rest := range tc.rests {
				w.waitOn()
				w.work()
				if len(w.asks) != i+1 {
					t.Fatalf("asked %d times after %d rests", len(w.asks), i)
				}
				is := must(w.svc.Walks(t.Context(), keeper))
				if len(is) != 1 || is[0].State != tc.state || !is[0].Until.Equal(w.clock.db.Add(rest)) || is[0].Waits != 9 || is[0].Left() != 9 {
					t.Fatalf("rest %d: %+v at %v, want %s", i, is, w.clock.db, rest)
				}
				w.later(rest / 2)
				w.again()
				w.asSaved()
				w.waitOn()
				if wait := w.work(); len(w.asks) != i+1 || wait != rest-rest/2 {
					t.Fatalf("rest %d: a new leader asked %d times, waits %s", i, len(w.asks), wait)
				}
				w.later(rest - rest/2)
			}
			if tc.silent {
				return
			}
			for range 40 {
				w.waitOn()
				w.work()
				w.later(tc.until)
			}
			if l := w.list(); !l.Ended.IsZero() || l.Left() != 9 || l.Silent != 0 {
				t.Errorf("in the end %+v", l)
			}
		})
	}
}

// The list waits, and loses nothing, while the source is off, this server has not heard of
// it, or it cannot be read; once it is gone the list ends.
func TestOneSourceIsNotThere(t *testing.T) {
	w := newOneWorld(t, false)
	w.asSaved()
	w.search(w.waiting(core.MovieKey(1), nil).TitleKey)
	broken := error(nil)
	for _, svc := range []*Service{&w.svc, &w.seasons.One.Service} {
		source := svc.Source
		svc.Source = func(ctx context.Context, id string) (OneSource, error) {
			if broken != nil {
				return OneSource{}, broken
			}
			return source(ctx, id)
		}
	}
	for _, tc := range []struct {
		name  string
		set   func()
		state WalkState
		rests time.Duration
	}{
		{"not heard of yet", func() { w.of.On, w.of.Unheard = true, true }, WalkResting, walkRetry},
		{"cannot be read", func() { broken = errors.New("the database is away") }, WalkResting, walkRetry},
		{"off", func() { broken, w.of.On = nil, false }, WalkSourceOff, walkRest},
	} {
		tc.set()
		wait := w.work()
		is := must(w.svc.Walks(t.Context(), keeper))
		if wait != tc.rests || len(w.asks) != 0 || is[0].State != tc.state || is[0].Left() != 1 {
			t.Errorf("%s: waits %s, asked %v, %+v", tc.name, wait, w.asks, is)
		}
		w.later(wait)
	}
	broken, w.of = nil, nil
	if l := w.ends(nil); l.Passed[PassedNoSource] != 1 || len(w.asks) != 0 {
		t.Errorf("gone: %+v", l)
	}
}

// One that this server never hears of is as one that does not answer: the list ends after a
// week, whoever edits something meanwhile. Once it is heard of the list goes on at once.
func TestOneSourceIsNeverHeardOf(t *testing.T) {
	for _, heard := range []bool{false, true} {
		w := newOneWorld(t, false)
		w.asSaved()
		w.of.Unheard = true
		first, looks := w.clock.db, 0
		w.search(w.waiting(core.MovieKey(1), nil).TitleKey)
		l := w.ends(func() {
			if looks++; looks%100 == 0 {
				check(t, w.s.SourcesEdited(t.Context()))
			}
			if heard && w.clock.db.Sub(first) > time.Hour && w.of.Unheard {
				w.of.Unheard = false
				check(t, w.s.SourcesEdited(t.Context()))
				if w.work(); len(w.asks) != 1 {
					t.Error("it is not asked at once")
				}
			}
		})
		if days := l.Ended.Sub(first).Hours() / 24; !heard && (l.Passed[PassedSilent] != 1 || days < 7 || days > 7.1 || looks > 7*24*6+20) || heard && l.Searched != 1 {
			t.Errorf("heard of %v: %+v after %.1f days, looked %d times", heard, l, days, looks)
		}
	}
}

// Ten titles have failed once each, and the source answered for others in between. Whatever
// is the matter with it then, none of them goes for that.
func TestAnOutageDropsNoTitle(t *testing.T) {
	const titles = 10
	for name, tc := range map[string]struct {
		how  core.SourceAnswer
		said time.Duration // zero if it does not say when
		kind string
	}{
		"it fails":                  {how: core.SourceFailed},
		"it is paused":              {how: core.SourceHeld, said: 5 * time.Minute, kind: core.KeepCoverageSignedOut},
		"too many requests":         {how: core.SourceFailed, said: 2 * time.Minute, kind: core.KeepCoverageSignedOut},
		"it says when":              {how: core.SourceFailed, said: 2 * time.Hour},
		"its day is used up":        {how: core.SourceHeld, said: 9 * time.Hour, kind: core.KeepCoverageIndexerShare},
		"it is used up on the way":  {how: core.SourceFailed, said: 9 * time.Hour, kind: core.KeepCoverageIndexerShare},
		"it fails, and is edited":   {how: core.SourceFailed},
		"it is paused without time": {how: core.SourceHeld},
	} {
		t.Run(name, func(t *testing.T) {
			w := newOneWorld(t, false)
			tried, down, turns := map[core.RatingKey]bool{}, false, 0
			w.how = func(key core.RatingKey) (core.SourceAnswer, time.Time) {
				w.kind = ""
				if !down {
					if n := key.TMDB(); n%2 == 1 && !tried[key] {
						tried[key] = true
						return core.SourceFailed, time.Time{}
					}
					return core.SourceAnswered, time.Time{}
				}
				turns++
				if w.kind = tc.kind; tc.said == 0 {
					return tc.how, time.Time{}
				}
				return tc.how, w.clock.db.Add(tc.said)
			}
			var keys []core.RatingKey
			for n := range int64(2 * titles) {
				keys = append(keys, w.waiting(core.MovieKey(n+1), nil).TitleKey)
			}
			w.search(keys...)
			for w.list().Searched < titles {
				w.waitOn()
				w.later(max(w.work(), time.Second))
			}
			if l := w.list(); len(tried) != titles || l.Left() != titles || len(l.Passed) != 0 {
				t.Fatalf("before the outage %+v, %d failed once", l, len(tried))
			}
			down = true
			for began := w.clock.db; w.clock.db.Sub(began) < 4*24*time.Hour; {
				w.waitOn()
				w.later(max(w.work(), time.Second))
				if strings.HasSuffix(name, "edited") {
					check(t, w.s.SourcesEdited(t.Context()))
				}
			}
			if l := w.list(); l.Left() != titles || len(l.Passed) != 0 || turns < 5 {
				t.Errorf("after the outage %+v, asked %d times", l, turns)
			}
			down = false
			check(t, w.s.SourcesEdited(t.Context()))
			if l := w.ends(nil); l.Searched != 2*titles || len(l.Passed) != 0 {
				t.Errorf("in the end %+v", l)
			}
		})
	}
}

// An episode that is kept by itself says nothing of what comes for its season.
func TestOwnEpisodeIsNotOfItsSeason(t *testing.T) {
	ctx := t.Context()
	w := newOneWorld(t, false)
	nameTables(t, w.db)
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.inUse()} })
	w.asSaved()
	show := w.keep(1, 2)
	w.set(1, 0, "Elsewhere")
	own := w.episode3(show, 2)
	must(w.s.add(ctx, must(w.s.Get(ctx, own)), owner, ""))
	must(w.db.ExecContext(ctx, `UPDATE keep_titles SET profile='HD' WHERE id=?`, own))
	check(t, newListWorker().read(ctx, w.s))
	p := must(w.svc.PreviewSearch(ctx, keeper, SearchFor{Source: theOne}))
	if p.Seasons != 1 || p.Episodes != 1 || p.Passed[PassedNoSource] != 1 || p.Searches() != 1 {
		t.Errorf("%+v, %d searches", p, p.Searches())
	}
}

// A source that has nothing it could be asked for the titles costs no request and no time.
func TestOneSourceHasNothingToAsk(t *testing.T) {
	w := newOneWorld(t, false)
	w.how = func(core.RatingKey) (core.SourceAnswer, time.Time) { return core.SourceUnused, time.Time{} }
	var keys []core.RatingKey
	for n := range int64(70) { // more than are passed over in one go
		keys = append(keys, w.waiting(core.MovieKey(n+1), nil).TitleKey)
	}
	w.keep(1, 2)
	w.settles()
	first := w.clock.db
	w.search(append(keys, core.SeasonKey(1, 1))...)
	if l := w.ends(nil); l.Passed[PassedNoSource] != 71 || !l.Ended.Equal(first) {
		t.Errorf("%+v took %s", l, l.Ended.Sub(first))
	}
}

// What something can come for from a source: the count, a start and the turn of the list go
// by it alike.
func TestWhatOneSourceServes(t *testing.T) {
	ctx := t.Context()
	w := newOneWorld(t, false)
	nameTables(t, w.db)
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.inUse()} })
	w.asSaved()
	w.keep(1, 2)
	film, anime := w.waiting(core.MovieKey(8), nil).TitleKey, w.waiting(core.MovieKey(9), nil).TitleKey
	w.anime = map[core.RatingKey]bool{anime: true}
	check(t, newListWorker().read(ctx, w.s))
	season := WalkTitle{core.ShowKey(1), 1}
	for name, tc := range map[string]struct {
		set  func(*OneSource)
		want []WalkTitle // that something can come for
		err  error       // of a start
	}{
		"torrents and NZBs":     {func(*OneSource) {}, []WalkTitle{season, {Key: film}, {Key: anime}}, nil},
		"torrents":              {func(o *OneSource) { o.NZBs = false }, []WalkTitle{season, {Key: film}, {Key: anime}}, nil},
		"NZBs":                  {func(o *OneSource) { o.Torrents = false }, []WalkTitle{season, {Key: film}, {Key: anime}}, nil},
		"nothing that is taken": {func(o *OneSource) { o.Torrents, o.NZBs = false, false }, nil, ErrWalkEmpty},
		"only anime":            {func(o *OneSource) { o.Anime = true }, []WalkTitle{{Key: anime}}, nil},
		"for no profile":        {func(o *OneSource) { o.MayAsk = func(core.KeepAsker) bool { return false } }, nil, ErrWalkEmpty},
		"no day":                {func(o *OneSource) { o.Limited = true }, []WalkTitle{season, {Key: film}, {Key: anime}}, ErrSourceDay},
		"not heard of yet":      {func(o *OneSource) { o.Unheard = true }, []WalkTitle{season, {Key: film}, {Key: anime}}, nil},
		"off":                   {func(o *OneSource) { o.On = false }, []WalkTitle{season, {Key: film}, {Key: anime}}, ErrSourceOff},
	} {
		was := *w.of
		tc.set(w.of)
		p := must(w.svc.PreviewSearch(ctx, keeper, SearchFor{Source: theOne}))
		if p.Searches() != len(tc.want) || p.Films != 2 || p.Seasons != 1 || p.Passed[PassedNoSource] != 3-len(tc.want) {
			t.Errorf("%s: %+v, %d searches", name, p, p.Searches())
		}
		_, added, err := w.svc.BeginSearch(ctx, keeper, SearchFor{Source: theOne})
		if !errors.Is(err, tc.err) || err == nil && added != len(tc.want) {
			t.Errorf("%s: a start adds %d, %v", name, added, err)
		}
		if err == nil {
			var got []WalkTitle
			check(t, w.s.each(ctx, `SELECT title_key,season FROM keep_walk_titles ORDER BY id`, func(rows *sql.Rows) error {
				var t WalkTitle
				err := rows.Scan(&t.Key, &t.Season)
				got = append(got, t)
				return err
			}))
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s: the list has %v, want %v", name, got, tc.want)
			}
			check(t, w.svc.StopWalk(ctx, keeper, theOne))
		}
		*w.of = was
	}
}

// Each episode that misses a copy is counted once: with its season, by itself if it is kept
// so, or as one that is left out. Seasons that people keep come before those of lists.
func TestEpisodesAtOneSourceCountOnce(t *testing.T) {
	ctx := t.Context()
	w := newOneWorld(t, false)
	nameTables(t, w.db)
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.inUse()} })
	w.asSaved()
	show := func(n int64, who Reason, auto bool, episodes int) {
		t.Helper()
		for e := range episodes {
			w.airs(n, 1, e+1, day(1))
		}
		w.airs(n, 0, 1, day(1))
		k := must(wishes(w.s).KeepShow(ctx, keeper, core.ShowKey(n), &Policy{All: true, Specials: true}))
		if !auto {
			w.edit(k, ShowEdit{Auto: new(bool)})
		}
		if who != owner {
			must(w.db.ExecContext(ctx, `UPDATE keep_reasons SET reason=?,source=? WHERE keep_id=?`, who.Reason, who.Source, k.ID))
		}
		w.pass(k)
	}
	single := func(n int64, e int) core.RatingKey {
		k := must(w.s.Find(ctx, core.EpisodeKey(n, 1, e), ScopeTitle, AutoSlot))
		must(w.s.add(ctx, k, owner, ""))
		return k.TitleKey
	}
	show(1, Reason{Reason: "list", Source: "l"}, true, 3)
	show(2, owner, true, 3)
	show(3, owner, true, 1)
	show(4, owner, false, 3)
	kept := []core.RatingKey{single(2, 1), single(3, 1), single(4, 1)}
	check(t, newListWorker().read(ctx, w.s))
	p := must(w.svc.PreviewSearch(ctx, keeper, SearchFor{Source: theOne}))
	// Specials of shows with automatic: 3, which nothing here looks for. Of show 4 its special
	// and two episodes.
	if p.Seasons != 2 || p.Episodes != 6 || p.Passed[PassedNoSource] != 3 || p.Searches() != 5 || p.NotAuto != 3 {
		t.Errorf("%+v, %d searches", p, p.Searches())
	}
	titles, _, _, err := w.svc.missing(ctx, *w.of, time.Time{})
	check(t, err)
	var got []WalkTitle
	for _, a := range titles {
		if w.of.serves(a) {
			got = append(got, a.WalkTitle)
		}
	}
	if want := []WalkTitle{{core.ShowKey(2), 1}, {core.ShowKey(1), 1}, {Key: kept[0]}, {Key: kept[1]}, {Key: kept[2]}}; !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}

// In a search at one source for all that misses a copy a person's title goes before a list's, also
// one that has stopped: who waits for what is so for the feeds alone.
func TestSearchAtOneSourceHasAPersonsStoppedTitleFirst(t *testing.T) {
	w := newOneWorld(t, false)
	nameTables(t, w.db)
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.inUse()} })
	lists, persons := core.MovieKey(1), core.MovieKey(2)
	w.waitingFor(byList, lists, nil)
	j := w.waiting(persons, nil)
	w.stops(j)
	check(t, newListWorker().read(t.Context(), w.s))
	asked, _, _, err := w.svc.missing(t.Context(), *w.of, time.Time{})
	if err != nil || len(asked) != 2 || asked[0].Key != persons {
		t.Errorf("%v, %+v", err, asked)
	}
}

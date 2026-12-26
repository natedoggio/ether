package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// waiting keeps a title by itself, whose job has searched and waits.
func (w *fedHousehold) waiting(key core.RatingKey, set func(*Job)) Job {
	w.t.Helper()
	return w.waitingFor(owner, key, set)
}

func (w *fedHousehold) waitingFor(who Reason, key core.RatingKey, set func(*Job)) Job {
	w.t.Helper()
	if key.Kind() == core.KindEpisode {
		w.airs(key.TMDB(), key.Season(), key.Episode(), day(1))
	}
	k := must(w.s.add(w.t.Context(), Keep{TitleKey: key}, who, ""))
	j := must(w.s.AddJob(w.t.Context(), Job{KeepID: k.ID, TitleKey: key, Kind: JobAdd}))
	j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, w.clock.db.Add(6*time.Hour)
	if set != nil {
		set(&j)
	}
	return must(w.s.UpdateJob(w.t.Context(), j))
}

// offered are the releases that job j is to try, by their names in the test.
func (w *fedHousehold) offered(j Job) (names []string) {
	w.t.Helper()
	j = must(w.s.Job(w.t.Context(), j.ID))
	picks, ok := j.Fed()
	for _, p := range picks {
		names = append(names, w.names[p.Content])
	}
	if ok != (len(picks) > 0) || ok != (j.Status == JobParked && j.WaitUntil.IsZero() && j.RetryAt.IsZero()) {
		w.t.Errorf("%+v", j)
	}
	return names
}

// comesToNothing ends the try that job j is at: it takes nothing of the offer.
func (w *fedHousehold) comesToNothing(j Job) {
	w.t.Helper()
	j = must(w.s.Job(w.t.Context(), j.ID))
	j.RefuseFed(w.clock.db)
	w.cannotNow(j)
}

// cannotNow ends the try of job j before anything is said of its offer.
func (w *fedHousehold) cannotNow(j Job) {
	w.t.Helper()
	j.WaitOn()
	must(w.s.UpdateJob(w.t.Context(), j))
}

// tries does all there is to do, while no try comes to anything, and says by title
// what was offered.
func (w *fedHousehold) tries() (offers map[core.RatingKey][]string, wait time.Duration) {
	w.t.Helper()
	offers = map[core.RatingKey][]string{}
	for {
		wait = w.work()
		id := w.trying()
		if id == 0 {
			return offers, wait
		}
		j := must(w.s.Job(w.t.Context(), id))
		if offers[j.TitleKey] != nil {
			w.t.Fatalf("offered twice: %+v", j)
		}
		offers[j.TitleKey] = w.offered(j)
		w.comesToNothing(j)
	}
}

// trying is the job that the others wait for, 0 if there is none.
func (w *fedHousehold) trying() int64 {
	for _, try := range w.seasons.hints.tries {
		if try.next.IsZero() {
			return try.job
		}
	}
	return 0
}

func filmName(n int64) string { return fmt.Sprintf("Film.Number%d.2020.1080p.WEB.H264-GRP", n) }

// A page brings a film and an episode that wait, each with a job of its own. One
// after the other runs now with just that, in the ranking's order, and waits on as
// before if it comes to nothing.
func TestFedTitles(t *testing.T) {
	w := newFedHousehold(t)
	since := w.clock.db.Add(-time.Hour)
	film := w.waiting(core.MovieKey(1), func(j *Job) {
		j.Outcome, j.WaitingSince, j.RetryAt, j.ResumeRelease = JobWaiting, since, w.clock.db.Add(5*time.Hour), `{"v":1,"offset":40,"share_waits":3,"answer":[]}`
	})
	episode := w.waiting(core.EpisodeKey(2, 1, 3), nil)
	other := w.waiting(core.MovieKey(3), nil)
	w.work()
	w.brings("film", "one", filmName(1), 2)
	w.brings("another", "one", filmName(1), 3)
	w.rows[1].Private, w.rows[1].TitleIDs = true, core.IDs{IMDB: "tt0000001"}
	w.brings("e3", "one", "Series.Number2.S01E03.1080p.WEB.H264-GRP", 2)
	w.brings("e4", "one", "Series.Number2.S01E04.1080p.WEB.H264-GRP", 2)
	if wait := w.told(); !slices.Equal(w.offered(film), []string{"film", "another"}) || w.offered(episode) != nil || wait <= 0 || wait > time.Minute {
		t.Fatalf("the film is offered %v, the episode %v beside it, waits %s", w.offered(film), w.offered(episode), wait)
	}
	j := must(w.s.Job(t.Context(), film.ID))
	if picks, _ := j.Fed(); !strings.Contains(picks[1].Target, `"reportedIds":{"imdb":"tt0000001"}`) || strings.Contains(picks[0].Target, "tt") {
		t.Errorf("whose release it is, by its source: %+v", picks)
	}
	if picks, _ := j.Fed(); !picks[1].Private || picks[0].Private {
		t.Errorf("%+v", picks)
	}
	j.Reason, j.Outcome, j.WaitAccountFP, j.SelectionStop, j.Park = ReasonUnverified, JobDownloading, "a", StopHeld, ParkEvidence
	j.WaitOn()
	if j.Status != JobParked || j.Outcome != film.Outcome || j.Reason != "" || !j.WaitUntil.Equal(film.WaitUntil) || !j.RetryAt.Equal(film.RetryAt) || !j.WaitingSince.Equal(since) ||
		j.WaitAccountFP != "" || j.SelectionStop != "" || j.Park != "" || j.ResumeRelease != film.ResumeRelease {
		t.Errorf("it does not wait as before: %+v", j)
	}
	w.comesToNothing(film)
	if offers, _ := w.tries(); len(offers) != 1 || !slices.Equal(offers[episode.TitleKey], []string{"e3"}) || w.offered(other) != nil {
		t.Errorf("then offered %v", offers)
	}
}

// The next title waits while the job of the last still tries, also when it is due a
// moment later. It does not once that has an add open, however long, or ten minutes on.
func TestFedOneTryAtATime(t *testing.T) {
	for name, tc := range map[string]struct {
		open  bool
		after time.Duration
		next  bool
	}{
		"it goes on in a moment": {},
		"nearly ten minutes":     {after: seasonRetry - time.Second},
		"it never ends":          {after: seasonRetry, next: true},
		"it has an add open":     {open: true, next: true},
	} {
		w := newFedHousehold(t)
		first, second := w.waiting(core.MovieKey(1), nil), w.waiting(core.MovieKey(2), nil)
		w.work()
		w.brings("one", "one", filmName(1), 2)
		w.brings("two", "one", filmName(2), 2)
		w.told()
		j := must(w.s.Job(t.Context(), first.ID))
		if tc.open { // whose files the account does not let it select
			j.Reason, j.Park, j.WaitUntil = ReasonUnverified, ParkEvidence, Passive
			must(w.db.ExecContext(t.Context(), `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 VALUES('d','p','k','a','c','h','keep',?,?,?,'','','','sent',0,0,0)`, j.ID, j.KeepID, int64(j.TitleKey)))
		} else {
			j.WaitUntil = w.clock.db.Add(time.Millisecond)
		}
		if j = must(w.s.UpdateJob(t.Context(), j)); w.offeredNow(second) || j.ResumeRelease == "" {
			t.Fatalf("%s: both at once: %+v", name, j)
		}
		w.later(tc.after)
		if w.work(); w.offeredNow(second) != tc.next {
			t.Errorf("%s: the second is offered something: %t", name, !tc.next)
		}
	}
}

// A release of which something was said, by an account or by the job, is not offered
// again, and one of which nothing was said is ten minutes later.
func TestFedTryEnds(t *testing.T) {
	note := func(what, outcome string) func(*fedHousehold, *Job) {
		return func(_ *fedHousehold, j *Job) {
			j.Attempts = append(j.Attempts, Attempt{ReleaseID: "x", Content: fedHash(what), Outcome: outcome})
		}
	}
	both := []string{"one", "two"}
	for _, tc := range []struct {
		name string
		ends func(*fedHousehold, *Job)
		want []string
	}{
		{"nothing was said", func(*fedHousehold, *Job) {}, both},
		{"it takes neither", func(w *fedHousehold, j *Job) { j.RefuseFed(w.clock.db) }, nil},
		{"it takes neither, with a long history", func(w *fedHousehold, j *Job) {
			for n := range attemptNotes {
				j.Attempts = append(j.Attempts, Attempt{ReleaseID: fmt.Sprint(n), Outcome: "not-held"})
			}
			j.RefuseFed(w.clock.db)
		}, nil},
		{"one was refused", note("one", "refused"), both[1:]},
		{"one has no file for it", note("one", AttemptNoFile), both[1:]},
		{"one account did not get one done", func(_ *fedHousehold, j *Job) {
			j.Attempts = append(j.Attempts, Attempt{ReleaseID: "x", Content: fedHash("one"), Outcome: attemptFailed, Account: "a"})
		}, both},
		{"a search saw another's file in one", note("one", WrongFile), both},
	} {
		w := newFedHousehold(t)
		film := w.waiting(core.MovieKey(1), nil)
		w.brings("one", "one", filmName(1), 2)
		w.brings("two", "one", filmName(1), 3)
		if w.told(); !slices.Equal(w.offered(film), both) {
			t.Fatalf("%s: first %v", tc.name, w.offered(film))
		}
		j := must(w.s.Job(t.Context(), film.ID))
		tc.ends(w, &j)
		w.cannotNow(j)
		w.work()
		w.later(seasonRetry - time.Second)
		if w.work(); w.offeredNow(film) {
			t.Errorf("%s: again at once", tc.name)
		}
		w.later(time.Second)
		if w.work(); !slices.Equal(w.offered(film), tc.want) {
			t.Errorf("%s: then %v, want %v", tc.name, w.offered(film), tc.want)
		}
	}
	// One without an info hash is known by its ID.
	j := Job{Attempts: []Attempt{{ReleaseID: "r", Outcome: AttemptUnfit}}}
	if _, ok := j.openTo(Pick{Release: "r"}, testEpoch); ok {
		t.Error("offered again without a hash")
	}
}

// Films of one page that cannot be added now have their turns one after the other.
func TestFedTurns(t *testing.T) {
	w := newFedHousehold(t)
	var order []core.RatingKey
	for n := range int64(3) {
		w.waiting(core.MovieKey(n+1), nil)
		w.brings(fmt.Sprint("film", n), "one", filmName(n+1), 2)
	}
	w.seasons.FeedsRead()
	for end := w.clock.db.Add(2*seasonRetry - time.Minute); w.clock.db.Before(end); w.later(time.Minute) {
		for w.work(); w.trying() != 0; w.work() {
			j := must(w.s.Job(t.Context(), w.trying()))
			order = append(order, j.TitleKey)
			w.cannotNow(j)
			w.later(time.Second)
		}
	}
	if one, two, three := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3); !slices.Equal(order, []core.RatingKey{one, two, three, one, two, three}) {
		t.Errorf("%v", order)
	}
}

// The first of an offer is on its way for hours, and ends in vain. The rest is offered
// then, for the others did not wait for that.
func TestFedTryEndsLater(t *testing.T) {
	w := newFedHousehold(t)
	first, second := w.waiting(core.MovieKey(1), nil), w.waiting(core.MovieKey(2), nil)
	w.brings("one", "one", filmName(1), 2)
	w.brings("two", "one", filmName(1), 3)
	w.brings("other", "one", filmName(2), 2)
	w.told()
	j := must(w.s.Job(t.Context(), first.ID))
	must(w.db.ExecContext(t.Context(), `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 VALUES('d','p','k','a','c','h','keep',?,?,?,'','','','sent',0,0,0)`, j.ID, j.KeepID, int64(j.TitleKey)))
	if w.work(); !w.offeredNow(second) {
		t.Fatal("the second waits for the first's add")
	}
	w.comesToNothing(second)
	w.later(3 * time.Hour)
	w.work()
	must(w.db.ExecContext(t.Context(), `DELETE FROM keep_dispatches`))
	j = must(w.s.Job(t.Context(), first.ID))
	j.Attempts = append(j.Attempts, Attempt{ReleaseID: "x", Content: fedHash("one"), Outcome: attemptFailed})
	j.WaitUntil = w.clock.db.Add(time.Hour)
	w.cannotNow(j)
	for range 3 {
		w.later(seasonRetry)
		w.work()
	}
	if got := w.offered(first); !slices.Equal(got, []string{"two"}) {
		t.Errorf("then %v", got)
	}
}

// A row can come while the leader reads, for a title that has just begun to wait. It
// is not passed over: whoever read of the row knows of the title.
func TestFedTitleBeginsToWait(t *testing.T) {
	w := newFedHousehold(t)
	feeds := w.seasons.Feeds()
	since, film := feeds.Since, Job{}
	feeds.Since = func(ctx context.Context, after core.FeedMark, n int) ([]core.FeedNews, error) {
		if film.ID == 0 {
			film = w.waiting(core.MovieKey(1), nil)
			w.brings("film", "one", filmName(1), 2)
		}
		return since(ctx, after, n)
	}
	w.seasons.Feeds = func() *Feeds { return feeds }
	if w.told(); !w.offeredNow(film) {
		t.Error("it is not offered the row")
	}
}

func (w *fedHousehold) offeredNow(j Job) bool {
	_, fed := must(w.s.Job(w.t.Context(), j.ID)).Fed()
	return fed
}

// Without a release for it nothing is written, and nobody is asked.
func TestFedTitleFalseHint(t *testing.T) {
	w := newFedHousehold(t)
	film := w.waiting(core.MovieKey(1), func(j *Job) {
		j.Attempts = []Attempt{{ReleaseID: "x", Content: fedHash("spent"), Outcome: "refused"}, {ReleaseID: "y", Content: fedHash("held"), Outcome: attemptHeld, Until: ms(w.clock.db.Add(time.Hour))}}
	})
	w.work()
	commits := 0
	w.s.commit = func(tx *sql.Tx) error { commits++; return tx.Commit() }
	w.brings("refused", "one", filmName(1), 0)
	w.brings("spent", "one", filmName(1), 2)
	w.brings("held", "one", filmName(1), 2)
	w.brings("another's", "one", filmName(2), 2)
	w.told()
	if got := must(w.s.Job(t.Context(), film.ID)); commits != 0 || got.Revision != film.Revision || w.reads.rows != 1 {
		t.Errorf("%d commits, %d looks, %+v", commits, w.reads.rows, got)
	}
}

// Only a title that waits for a release is offered one, and only while an account
// can take it.
func TestFedTitleNotNow(t *testing.T) {
	for name, set := range map[string]func(*Job){
		"a pick": func(j *Job) {
			j.Reason = ReasonPicked
			j.ResumeRelease = Pick{Version: 1, Source: "s", Release: "r", Content: fedHash("p")}.Encode()
		},
		"an account is unreadable":   func(j *Job) { j.Outcome, j.Reason = JobWaiting, ReasonAccountUnreadable },
		"no evidence":                func(j *Job) { j.Reason, j.Park, j.WaitUntil = ReasonUnverified, ParkEvidence, Passive },
		"it has sent all it may":     func(j *Job) { j.Adds = FirstTries },
		"it is looked at right now":  func(j *Job) { j.WaitUntil = testEpoch },
		"it is about to be replaced": func(j *Job) { j.Outcome = JobNoRelease },
	} {
		w := newFedHousehold(t)
		film := w.waiting(core.MovieKey(1), set)
		if name == "it is about to be replaced" {
			must(w.db.ExecContext(t.Context(), `UPDATE keep_titles SET revision=revision+1`))
		}
		w.brings("film", "one", filmName(1), 2)
		w.told()
		if got := must(w.s.Job(t.Context(), film.ID)); got.Revision != film.Revision || w.reads.rows != 0 {
			t.Errorf("%s: %d looks, %+v", name, w.reads.rows, got)
		}
	}

	// The first of many finds that no account has room. Then none is offered
	// anything until there is, and that one again.
	w := newFedHousehold(t)
	var films []Job
	for n := int64(1); n <= 20; n++ {
		films = append(films, w.waiting(core.MovieKey(n), nil))
		w.brings(fmt.Sprint("film", n), "one", filmName(n), 2)
	}
	w.told()
	check(t, w.s.WithLeaderTx(t.Context(), func(tx *sql.Tx) error {
		return w.s.WithTx(tx).noteFull(t.Context(), "cred", w.clock.db.Add(time.Hour), w.clock.db)
	}))
	w.cannotNow(must(w.s.Job(t.Context(), films[0].ID)))
	if offers, wait := w.tries(); len(offers) != 0 || wait <= 0 || wait > time.Hour {
		t.Fatalf("offered %v with no room, waits %s", offers, wait)
	}
	w.later(2 * hintEvery)
	must(w.s.AccountsEdited(t.Context()))
	if offers, _ := w.tries(); len(offers) != len(films) {
		t.Errorf("%d are offered something once there is room", len(offers))
	}
}

// A look that could not read or write is made again, and is over after that.
func TestFedTitleError(t *testing.T) {
	for name, set := range map[string]func(*fedHousehold){
		"the title": func(w *fedHousehold) { w.bad = core.MovieKey(1) },
		"the rows":  func(w *fedHousehold) { w.unread = errors.New("no database") },
	} {
		w := newFedHousehold(t)
		film := w.waiting(core.MovieKey(1), nil)
		w.work()
		w.brings("film", "one", filmName(1), 2)
		set(w)
		w.seasons.FeedsRead()
		if _, _, err := w.seasons.Next(t.Context()); err == nil {
			t.Errorf("%s: nobody was told", name)
		}
		if wait := w.work(); wait <= 0 || wait > seasonRetry || w.offered(film) != nil {
			t.Errorf("%s: waits %s", name, wait)
		}
		w.bad, w.unread = 0, nil
		w.later(seasonRetry)
		if offers, _ := w.tries(); len(offers) != 1 {
			t.Errorf("%s: offered %v", name, offers)
		}
	}
}

// A person's own search ends the offer with the job, whichever comes first.
func TestFedTitleAndSearch(t *testing.T) {
	w := newFedHousehold(t)
	film := w.waiting(core.MovieKey(1), nil)
	picks := []Pick{{Version: 1, Source: "s", Release: "r", Content: fedHash("p")}}
	must(w.s.SupersedeJob(t.Context(), film, JobRetry))
	if ok, err := w.s.offerFed(t.Context(), film, picks, false); ok || err != nil {
		t.Errorf("offered to a job that is over: %v", err)
	}
	film = w.waiting(core.MovieKey(2), nil)
	if ok, err := w.s.offerFed(t.Context(), film, picks, false); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := w.s.offerFed(t.Context(), must(w.s.Job(t.Context(), film.ID)), picks, false); ok {
		t.Error("offered twice: how it waited is lost")
	}
	next := must(w.s.SupersedeJob(t.Context(), must(w.s.Job(t.Context(), film.ID)), JobRetry))
	if _, fed := next.Fed(); fed {
		t.Error("the new job has the offer of the old one")
	}
}

// A job that waits for another version with what it was offered holds up no other try, and its
// own is not over: what comes of it is heard at the end, and the rest is offered again then.
func TestTryThatWaitsForAVersion(t *testing.T) {
	w := newFedHousehold(t)
	film := w.waiting(core.MovieKey(1), nil)
	w.work()
	w.brings("film", "one", filmName(1), 2)
	if w.told(); w.trying() != film.ID {
		t.Fatal("nothing was offered")
	}
	waits := must(w.s.Job(t.Context(), film.ID))
	waits.Outcome, waits.Status, waits.WaitUntil, waits.OthersUntil = JobDownloading, JobParked, w.clock.db.Add(5*time.Minute), w.clock.db.Add(OthersWait)
	waits = must(w.s.UpdateJob(t.Context(), waits))
	for range 3 {
		on, _, _, err := w.seasons.tries(t.Context(), true, w.clock.db)
		if err != nil || on || len(w.seasons.hints.tries) != 1 || w.trying() != 0 {
			t.Fatalf("the others wait %t, tries %+v, %v", on, w.seasons.hints.tries, err)
		}
		w.clock.db = w.clock.db.Add(seasonRetry)
	}
	waits = must(w.s.Job(t.Context(), waits.ID))
	if picks, fed := waits.Fed(); !fed || len(picks) != 1 {
		t.Errorf("its offer is gone: %+v", waits)
	}
	w.cannotNow(waits)
	if on, _, _, err := w.seasons.tries(t.Context(), true, w.clock.db); err != nil || on || len(w.seasons.hints.tries) != 0 {
		t.Errorf("then tries %+v, %v", w.seasons.hints.tries, err)
	}
	if _, again := w.seasons.hints.due[seasonKey{film.TitleKey, aTitle}]; !again {
		t.Error("nothing was said of the release, and the title is not looked at again")
	}
}

// What no hint found is found within a day: every title that waits is gone through,
// some at a time, and only what feeds brought is read for it. One that cannot be
// read and one whose numbers are not loaded do not hold up the others.
func TestFedSweep(t *testing.T) {
	w := newFedHousehold(t)
	const films = 2*sweepPart + 7
	week := func(j *Job) { j.WaitUntil = w.clock.db.Add(7 * 24 * time.Hour) }
	w.cold = true
	w.waiting(core.EpisodeKey(900, 1, 1), week)
	for n := int64(1); n <= films; n++ {
		w.waiting(core.MovieKey(n), week)
	}
	w.bad = core.MovieKey(3)
	w.work()
	w.brings("first", "one", filmName(1), 2)
	w.brings("last", "one", filmName(films), 2)
	seen, failed := map[core.RatingKey]bool{}, 0
	for end := w.clock.db.Add(sweepFirst + time.Hour); w.clock.db.Before(end); {
		did, wait, err := w.seasons.Next(t.Context())
		if err != nil {
			failed++
		}
		if id := w.trying(); id != 0 {
			j := must(w.s.Job(t.Context(), id))
			if w.offered(j) != nil {
				seen[j.TitleKey] = true
				w.comesToNothing(j)
			}
		}
		if !did {
			if wait <= 0 {
				t.Fatal("nobody comes back")
			}
			w.later(wait)
		}
	}
	if len(seen) != 2 || !seen[core.MovieKey(1)] || !seen[core.MovieKey(films)] {
		t.Errorf("offered %v", seen)
	}
	if failed == 0 || failed > 7 || w.reads.loads == 0 || w.reads.loads > 3 || w.reads.rows < films-1 || w.reads.rows > films+10 {
		t.Errorf("%d errors, %d loads, %d looks", failed, w.reads.loads, w.reads.rows)
	}
}

// Many films do not hold up a season: its hint comes first, and so does its lead.
func TestFedSeasonsFirst(t *testing.T) {
	w := newFedHousehold(t)
	w.keep(1, 2)
	w.settles()
	var films []Job
	for n := int64(1); n <= 30; n++ {
		films = append(films, w.waiting(core.MovieKey(n), nil))
		w.brings(fmt.Sprint("film", n), "one", filmName(n), 2)
	}
	w.brings("pack", "one", fedPack, 2)
	w.seasons.FeedsRead()
	for range 10 {
		turned(w.seasons.Next(t.Context()))
		if w.jobs() > 0 {
			break
		}
	}
	offered := 0
	for _, j := range films {
		if w.offered(j) != nil {
			offered++
		}
	}
	if !slices.Equal(w.sent, []string{"pack"}) || offered != 0 {
		t.Errorf("sent %v after %d films", w.sent, offered)
	}
	if offers, _ := w.tries(); len(offers) != len(films) {
		t.Errorf("%d films are offered something", len(offers))
	}
}

// What only lists want is offered something after all that people want, also after
// their searches of seasons, and not while titles leave their lists: then its hint
// stays, without a time.
func TestFedTitlesOfLists(t *testing.T) {
	const searched = 9
	w := newFedHousehold(t)
	w.keep(searched, 1)
	w.listed(8, 1)
	w.settles()
	must(w.db.ExecContext(t.Context(), `UPDATE keep_titles SET monitor=REPLACE(monitor,'"auto":true','"auto":true,"feeds":true') WHERE scope='show'`))
	list := w.waitingFor(byList, core.MovieKey(21), nil)
	w.brings("list", "one", filmName(21), 2)
	w.brings("season", "one", "Series.Number8.S01E01.1080p.WEB.H264-GRP", 2)
	w.later(time.Second)
	person, episode := w.waiting(core.MovieKey(22), nil), w.waiting(core.EpisodeKey(23, 1, 1), nil)
	w.brings("person", "one", filmName(22), 2)
	w.brings("episode", "one", "Series.Number23.S01E01.1080p.WEB.H264-GRP", 2)
	waits := func(what string) {
		t.Helper()
		must(w.db.ExecContext(t.Context(), `UPDATE keep_seasons SET look_at=NULL,waits=? WHERE show_key=?`, what, core.ShowKey(searched)))
	}
	waits(SeasonWaitsSearch)
	w.departs(0)
	w.seasons.FeedsRead()
	for more := true; more; {
		var err error
		more, err = w.seasons.readHints(t.Context(), w.clock.db)
		check(t, err)
	}
	next := func() (key core.RatingKey, may string) {
		t.Helper()
		season, may, at, err := w.seasons.choose(t.Context(), w.clock.db)
		if check(t, err); season == nil {
			if !at.IsZero() && !at.After(w.clock.db) {
				t.Fatalf("waits until %v, which is over", at)
			}
			return 0, ""
		}
		if may == mayHint {
			delete(w.seasons.hints.due, *season)
		}
		return season.show, may
	}
	is := func(what string, key core.RatingKey, want string) {
		t.Helper()
		if got, may := next(); got != key || may != want {
			t.Fatalf("%s: %v (%s), want %v", what, got, may, key)
		}
	}
	of := map[core.RatingKey]bool{}
	first, _ := next()
	of[first] = true
	is("a person's search in turn", core.ShowKey(searched), SeasonWaitsSearch)
	second, _ := next()
	of[second] = true
	if !of[person.TitleKey] || !of[episode.TitleKey] {
		t.Fatalf("people's first: %v and %v", first, second)
	}
	waits(SeasonWaitsRelease)
	is("while titles leave", 0, "")
	check(t, w.seasons.sweep(t.Context(), w.clock.db))
	w.departs(ms(w.clock.db.Add(time.Hour)))
	waits(SeasonWaitsSearch)
	w.seasons.hints.turn = false
	is("a person's search first", core.ShowKey(searched), SeasonWaitsSearch)
	waits(SeasonWaitsRelease)
	is("the list's season", core.ShowKey(8), mayHint)
	is("then its film", list.TitleKey, mayHint)
}

// Of the titles of a list only those it keeps are offered what the feeds bring: not one
// that was there before, that has left it, with a copy or since it lost that, or that
// was stopped.
func TestFedTitlesByState(t *testing.T) {
	ctx := t.Context()
	kept, stopped, held, gone, before := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4), core.MovieKey(5)
	w := newListsWorld(t, ListChoice{}, kept, stopped, held, gone)
	w.svc.ReadSource = w.feeder.Read
	offered := func(what string, want ...core.RatingKey) {
		t.Helper()
		w.finish()
		if keys, _, err := w.s.waitingTitles(ctx, 0, 0, w.clock.db); err != nil || !slices.Equal(keys, want) {
			t.Errorf("%s: %v wait for what the feeds bring, want %v: %v", what, keys, want, err)
		}
	}
	w.feed()
	offered("all are kept", kept, stopped, held, gone)
	w.hold(held)
	must(w.svc.Stop(ctx, keeper, stopped))
	offered("one has a copy, one is stopped", kept, gone)
	w.read(kept, stopped)
	w.exec(`UPDATE keep_bindings SET hold_id=NULL`)
	offered("two have left", kept)
	w.has = []core.RatingKey{kept, stopped, before}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
	w.feed()
	w.is("then", map[core.RatingKey]ListState{kept: ListKept, stopped: ListStopped, held: ListLeft, before: ListBefore})
	offered("from now on", kept)
}

// However long a title waits for its next search, a row of the feeds has it look at once.
func TestFedEndsALongWait(t *testing.T) {
	for _, who := range []Reason{owner, byList} {
		w := newFedHousehold(t)
		film := w.waitingFor(who, core.MovieKey(1), func(j *Job) {
			j.WaitUntil, j.WaitingSince = w.clock.db.Add(NoReleaseWait(who == byList, w.clock.db.Add(-1000*time.Hour), w.clock.db)), w.clock.db.Add(-1000*time.Hour)
		})
		if _, due := w.s.rankNow(t, film); due || film.WaitUntil.Sub(w.clock.db) < 24*time.Hour {
			t.Fatalf("%s: %+v", who.Reason, film)
		}
		w.brings("film", "one", filmName(1), 2)
		w.told()
		if _, due := w.s.rankNow(t, film); !due || len(w.offered(film)) != 1 {
			t.Errorf("%s: due %t, offered %q", who.Reason, due, w.offered(film))
		}
	}
}

// Whoever wants a title now does not wait as the list did, also if it was just trying
// what the feeds brought. Else a try changes nothing of how a list's title waits.
func TestPressDuringTry(t *testing.T) {
	for _, now := range []struct {
		name string
		set  func(*Job, time.Time)
	}{
		{"offered", func(*Job, time.Time) {}},
		{"at work", func(j *Job, at time.Time) { j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "n", at.Add(time.Hour) }},
		{"its add is open", func(j *Job, at time.Time) {
			j.Outcome, j.WaitUntil, j.WaitingSince = JobDownloading, at.Add(time.Minute), at
		}},
		{"it waits for another version", func(j *Job, at time.Time) {
			j.Outcome, j.WaitUntil, j.WaitingSince = JobDownloading, at.Add(time.Minute), at
			j.OthersUntil = at.Add(OthersWait)
		}},
	} {
		for _, tc := range []struct {
			outcome        JobOutcome
			press, hurried bool
		}{{JobNoRelease, true, true}, {JobNoRelease, false, false}, {JobWaiting, true, true}} {
			w := newFedHousehold(t)
			film := w.waitingFor(byList, core.MovieKey(1), func(j *Job) {
				j.Outcome, j.WaitUntil, j.WaitingSince = tc.outcome, w.clock.db.Add(48*time.Hour), w.clock.db.Add(-42*time.Hour)
				j.ResumeRelease = WithAgainAt("", j.WaitUntil) // for a source that was missing
			})
			w.brings("film", "one", filmName(1), 2)
			if w.told(); w.offered(film) == nil {
				t.Fatal("nothing was offered")
			}
			j := must(w.s.Job(t.Context(), film.ID))
			now.set(&j, w.clock.db)
			must(w.s.UpdateJob(t.Context(), j))
			if tc.press {
				must(wishes(w.s).Keep(t.Context(), actor(2, "sources.manage"), film.TitleKey))
			}
			if picks, _ := must(w.s.Job(t.Context(), film.ID)).Fed(); len(picks) != 1 {
				t.Errorf("%s, %+v: the try is over", now.name, tc)
			}
			if left := must(w.s.Job(t.Context(), film.ID)).OthersUntil; !left.Equal(j.OthersUntil) {
				t.Errorf("%s, %+v: it waits for others until %v", now.name, tc, left)
			}
			w.comesToNothing(film)
			got := must(w.s.Job(t.Context(), film.ID))
			want := film
			if tc.hurried {
				want.WaitUntil = time.Time{}
			}
			if tc.hurried && tc.outcome == JobNoRelease {
				want.WaitingSince = time.Time{}
			}
			if _, due := w.s.rankNow(t, got); due != tc.hurried || got.Outcome != tc.outcome || !got.WaitUntil.Equal(want.WaitUntil) || !got.WaitingSince.Equal(want.WaitingSince) {
				t.Errorf("%s, %+v: due %t, %+v", now.name, tc, due, got)
			}
			// The search that comes before that look is not the look.
			if at := w.clock.db; got.LooksAgain() == tc.hurried || !got.MayLook(at.Add(time.Minute), at.Add(time.Hour), at) {
				t.Errorf("%s, %+v: the look is over: %+v", now.name, tc, got)
			}
		}
	}
}

// Among 20,000 films that wait, as many that do not, and their jobs of before, a
// part of them, those of one title and the job that is offered something are found
// by an index. All of them are read as the database likes.
func TestWaitingPlans(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx, now := t.Context(), ms(testEpoch)
	const films = 20000
	exec := func(q string) {
		t.Helper()
		must(db.ExecContext(ctx, `WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<`+fmt.Sprint(2*films)+`) `+q))
	}
	key, at := fmt.Sprint(int64(core.MovieKey(0)))+`+n`, fmt.Sprint(now)+`+n`
	exec(`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) SELECT n,` + key + `,'film',0,0 FROM n`)
	exec(`INSERT INTO keep_bindings(keep_id,title_key) SELECT n,` + key + ` FROM n`)
	exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at) SELECT n,` + key + `,1,1,'add','done',0,0 FROM n`)
	exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,reason,wait_until,due_at,created_at,updated_at)
 SELECT n,` + key + `,1,1,'add','waiting','no-release',CASE WHEN n%2=0 THEN '' ELSE 'picked' END,` + at + `,` + at + `,0,0 FROM n`)
	exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 SELECT 'd'||n,'p','k','a','c','h'||n,'keep',n,` + fmt.Sprint(2*films) + `+n,n,'','','','sent',0,n,0 FROM n`)

	exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,due,why) SELECT ` + fmt.Sprint(3*films) + `+n,n,'a','gone',1,` + at + `,'another' FROM n WHERE n<=2000`)

	const film = 2*5000 + 2
	job := must(s.waitingJobs(ctx, core.MovieKey(film), testEpoch))
	if len(job) != 1 || job[0].KeepID != film || job[0].as != core.KeepAskerFor("", "film") {
		t.Fatalf("%+v", job)
	}
	keys, last, err := s.waitingTitles(ctx, film, sweepPart, testEpoch)
	if err != nil || len(keys) != sweepPart || keys[0] != core.MovieKey(film+2) || last != film+2*sweepPart {
		t.Errorf("%d titles, the last keep is %d: %v", len(keys), last, err)
	}
	if keys, _, err := s.waitingTitles(ctx, 0, 0, testEpoch); err != nil || len(keys) != films {
		t.Errorf("%d titles in all: %v", len(keys), err)
	}
	// What a batch of new rows reads for them.
	for range 3 {
		began := time.Now()
		if may := must(s.mayWait(ctx, testEpoch)); len(may) != films {
			t.Errorf("%d titles may wait", len(may))
		}
		t.Logf("the titles that may wait: %s", time.Since(began))
	}

	pg := store.DialectOf(db) == store.Postgres
	// Not even by all deadlines, which are as many.
	whole := regexp.MustCompile(`(?m)^SCAN (keep_\w+|[a-z])\b.*|^.*Seq Scan on keep_\w+.*|^.*keep_jobs_due.*`)
	reasons := regexp.MustCompile(`(?m)^.*\bkeep_reasons\b.*$`)
	sends := regexp.MustCompile(`(?m)^.*Seq Scan on keep_dispatches\b.*$`)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			for _, table := range []string{"keep_titles", "keep_bindings", "keep_jobs", "keep_dispatches", "keep_losses"} {
				must(db.ExecContext(ctx, `ANALYZE `+table))
			}
		} else if pg {
			continue // it knows nothing of the tables yet
		}
		for _, q := range []planRow{
			{"a part of the titles", "keep_jobs_active", waitingTitlesSQL + limit(sweepPart), []any{now, film}},
			{"the jobs of a title", "keep_jobs_active", waitingJobsSQL, []any{now, int64(core.MovieKey(film)), int64(core.MovieKey(film))}},
			{"the ranks of titles", "keep_titles_title_key|sqlite_autoindex_keep_titles", hintRankSQL + ` IN (?,?)`, []any{int64(core.MovieKey(film)), int64(core.MovieKey(film + 2))}},
			{"those of a batch that wait", "keep_jobs_active|keep_jobs_latest", theyWaitSQL + ` IN (?,?)`, []any{now, film, film + 2}},
			{"an offer", "keep_jobs_pkey|INTEGER PRIMARY KEY", offerFedSQL, []any{"", now, job[0].ID, 1, now}},
		} {
			plans := []string{explain(t, db, q.query, q.args)}
			if pg {
				plans = append(plans, genericPlan(t, db, q.query))
			}
			for _, plan := range plans {
				if strings.HasPrefix(q.query, hintRankSQL) { // the few reasons are read as the database likes
					plan = reasons.ReplaceAllString(plan, "")
				}
				if q.name == "a part of the titles" && strings.Contains(plan, "Hash Anti Join") { // PostgreSQL reads all sends once for the part
					plan = sends.ReplaceAllString(plan, "")
				}
				bad := whole.FindString(plan)
				if bad == "" && !slices.ContainsFunc(strings.Split(q.index, "|"), func(index string) bool { return strings.Contains(plan, index) }) {
					bad = "without " + q.index
				}
				if bad != "" {
					t.Errorf("%s (statistics %t): %s, in\n%s", q.name, analyzed, bad, plan)
				}
			}
		}
	}
}

// When says what a title may be offered: a film before its home release, or an
// episode whose job does not know yet that it aired, waits as "unreleased". Without
// anything the rows are not read; what it does not take is not ranked.
func TestFedTitleWhen(t *testing.T) {
	since := testEpoch.Add(-time.Hour)
	for name, tc := range map[string]struct {
		takes func(core.Release) bool
		err   error
		want  []string
		reads int
	}{
		"nothing yet":     {},
		"one of them":     {takes: func(r core.Release) bool { return r.InfoHash == fedHash("web") }, want: []string{"web"}, reads: 1},
		"none of them":    {takes: func(core.Release) bool { return false }, reads: 1},
		"nobody can tell": {err: errors.New("no database")},
	} {
		w := newFedHousehold(t)
		film := w.waiting(core.MovieKey(1), func(j *Job) { j.Outcome = JobUnreleased })
		feeds := w.seasons.Feeds()
		rank := feeds.Rank
		feeds.When = func(_ context.Context, title *core.Title) (time.Time, func(core.Release) bool, error) {
			if title.Key != film.TitleKey {
				t.Errorf("%s: asked of %v", name, title.Key)
			}
			return since, tc.takes, tc.err
		}
		feeds.Rank = func(ctx context.Context, titles []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) []core.KeepSeasonReview {
			if len(rows) != len(tc.want) || !titles[0].HomeSince.Equal(since) {
				t.Errorf("%s: %d rows are ranked since %v", name, len(rows), titles[0].HomeSince)
			}
			return rank(ctx, titles, rows, giveWay)
		}
		w.seasons.Feeds = func() *Feeds { return feeds }
		w.work()
		w.brings("web", "one", filmName(1), 2)
		w.brings("cam", "one", filmName(1), 2)
		for i := range w.rows {
			w.rows[i].PubDate = testEpoch
		}
		w.seasons.FeedsRead()
		if _, _, err := w.seasons.Next(t.Context()); (err != nil) != (tc.err != nil) {
			t.Errorf("%s: %v", name, err)
		}
		if got := w.offered(film); !slices.Equal(got, tc.want) || w.reads.rows != tc.reads {
			t.Errorf("%s: offered %v after %d reads", name, got, w.reads.rows)
		}
		if picks, _ := must(w.s.Job(t.Context(), film.ID)).Fed(); len(picks) > 0 && picks[0].Posted != testEpoch.UnixMilli() {
			t.Errorf("%s: %+v", name, picks)
		}
		w.comesToNothing(film)
		if j := must(w.s.Job(t.Context(), film.ID)); j.Outcome != JobUnreleased || !j.WaitUntil.Equal(film.WaitUntil) {
			t.Errorf("%s: it waits otherwise: %+v", name, j)
		}
	}
}

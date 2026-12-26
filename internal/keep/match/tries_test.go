package match

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// triedBy is a title that so many accounts try to get in one way, with a number of tries.
type triedBy struct {
	*household
	news  *news
	job   keep.Job
	tries int
}

// tryIn has every account and every NZB fail in the given way. rows are the torrents, and as
// many NZBs where the way has any.
func tryIn(t *testing.T, way string, accounts, rows, tries int) *triedBy {
	t.Helper()
	s, j := execution(t)
	n := usenet(t, &s, map[string]upload{})
	w := &triedBy{household: newHousehold(t, &s, []string{"one", "two", "three"}[:accounts]...), news: n, job: j, tries: tries}
	s.Store.SetTries(func() int { return w.tries }, func(context.Context) (bool, error) { return true, nil })
	var found []core.Release
	for i := range rows {
		if way != "bad NZB" {
			found = append(found, torrentRow(i, 1080))
		}
		if way == "bad NZB" || way == "mixed" {
			id := fmt.Sprintf("n%03d", i)
			n.uploads[id] = upload{verdict: core.CopyMissing}
			found = append(found, nzbRow(id, 1080))
		}
	}
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return found, nil }
	for i, id := range w.order {
		switch why := []error{core.ErrNotCached, debrid.ErrAddRefused, nil}[i]; way {
		case "not cached":
			w.answer[id] = says(true, core.ErrNotCached)
		case "refused":
			w.answer[id] = says(true, debrid.ErrAddRefused)
		case "mixed":
			if why != nil {
				w.answer[id] = says(true, why)
			}
		}
	}
	return w
}

// goes follows the title for so long, by its own times. An add that is on its way is of no use
// ten minutes later.
func (w *triedBy) goes(long time.Duration) {
	w.Helper()
	for last := w.now.Add(long); ; {
		w.job, _ = turn(w.T, *w.s, w.job)
		if open := must(w.s.Store.TitleDispatches(w.Context(), w.job.KeepID, w.job.TitleKey)); len(open) != 0 {
			w.now = w.now.Add(10 * time.Minute)
			must(w.s.Store.SettleDispatch(w.Context(), keep.Settler{Node: "leader"}, keep.Settlement{DispatchID: open[0].ID,
				Reading: keep.Reading{State: keep.ReadLookup, At: w.now, Item: keep.ItemUnusable, ItemID: open[0].ItemID}}, runner.Continuation(runner.Result{})))
			w.job = must(w.s.Store.Job(w.Context(), w.job.ID))
		}
		if w.job.Status != keep.JobParked {
			return
		}
		if next := goesAt(w.T, *w.s, w.job); next.After(last) {
			w.now = last
			return
		} else if next.After(w.now) {
			w.now = next.Add(time.Second)
		}
	}
}

// used is what the title has tried here: each add that was sent and each NZB that was had.
func (w *triedBy) used() int { return len(w.sent) + len(w.news.fetched) }

// A title makes as many tries as the number says, over all its accounts and in whatever way each of them
// comes to nothing, and then it ends. With fewer releases it goes on waiting.
func TestTriesOverAllAccounts(t *testing.T) {
	for _, accounts := range []int{1, 3} {
		for _, way := range []string{"not cached", "refused", "stuck", "bad NZB", "mixed"} {
			for _, tc := range []struct{ tries, before int }{{10, 0}, {10, 7}, {10, 9}, {10, 10}, {3, 0}} {
				w := tryIn(t, way, accounts, 14, tc.tries)
				w.job.Adds = tc.before
				w.job = must(w.s.Store.UpdateJob(t.Context(), w.job))
				w.goes(24 * time.Hour)
				if w.job.Status != keep.JobFailed || w.job.Outcome != keep.JobExhausted || w.job.Reason != "" || w.used() != tc.tries-tc.before || w.job.Adds != tc.tries {
					t.Errorf("%d accounts, %s, %+v: sent to %v, %d NZBs: %+v", accounts, way, tc, w.sent, len(w.news.fetched), w.job)
				}
			}
			w := tryIn(t, way, accounts, 1, 10)
			w.goes(4 * time.Hour)
			if w.job.Status != keep.JobParked || w.used() == 0 || w.used() >= 10 || w.job.Adds != w.used() {
				t.Errorf("%d accounts, %s, one release: sent to %v, %d NZBs: %+v", accounts, way, w.sent, len(w.news.fetched), w.job)
			}
		}
	}
}

// The number is changed while a title rests, and the server starts again before it is looked
// at. A lower one ends the title at that look, without a question to anybody. A higher one has
// it go on with what is left of it.
func TestTriesChangedWhileATitleRests(t *testing.T) {
	for _, restart := range []bool{false, true} {
		w := tryIn(t, "refused", 3, 1, 10)
		w.goes(4 * time.Hour)
		if w.job.Status != keep.JobParked || w.job.Adds != 3 {
			t.Fatalf("it does not rest: %+v", w.job)
		}
		again := func() {
			if restart {
				remembered.Delete(w.s.Store)
				must(w.s.Store.Requeue(t.Context(), "node"))
				w.job = must(w.s.Store.Job(t.Context(), w.job.ID))
			}
		}
		more, asked := w.s.Search, len(w.asked)
		w.s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			t.Error("a search")
			return nil, nil
		}
		w.tries = 3
		again()
		w.goes(24 * time.Hour)
		if w.job.Status != keep.JobFailed || w.job.Outcome != keep.JobExhausted || w.job.Adds != 3 || len(w.asked) != asked {
			t.Fatalf("with a lower number: asked %v, %+v", w.asked, w.job)
		}

		w.s.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
			rows, err := more(ctx, title, as)
			return append(rows, rankedRows(9)[1:]...), err
		}
		w.tries = 12
		again()
		if n, woken, err := w.s.Store.FollowTries(t.Context(), 3); err != nil || n != 12 || woken != 1 {
			t.Fatalf("the number is %d, %d go on, %v", n, woken, err)
		}
		w.job = must(w.s.Store.Job(t.Context(), w.job.ID))
		w.goes(24 * time.Hour)
		if w.job.Status != keep.JobFailed || w.job.Outcome != keep.JobExhausted || w.job.Adds != 12 || w.used() != 12 {
			t.Errorf("with a higher number: sent to %v, %+v", w.sent, w.job)
		}
	}
}

// The pace of an account and the share of a source hold as before, however many tries there
// are, and a wait for either is none.
func TestPaceAndShareAreNoTries(t *testing.T) {
	w := tryIn(t, "not cached", 1, 40, keep.MostTries)
	if _, _, err := w.s.Store.FollowTries(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	minute, sent := time.Time{}, 0
	w.answer["one"] = func() (bool, error) { // four adds a minute
		if at := w.now.Truncate(time.Minute); !at.Equal(minute) {
			minute, sent = at, 0
		}
		if sent++; sent > 4 {
			return false, until(minute.Add(time.Minute), core.ErrWaitingForSlot)
		}
		return true, core.ErrNotCached
	}
	start := w.now
	for w.job.Status != keep.JobFailed && len(w.sent) < 24 && w.now.Sub(start) < time.Hour {
		w.goes(time.Minute)
	}
	if took := w.now.Sub(start); len(w.sent) < 24 || took < 5*time.Minute || w.job.Adds != len(w.sent) || len(w.asked) == len(w.sent) {
		t.Errorf("after %s: %d sent, %d asked: %+v", took, len(w.sent), len(w.asked), w.job)
	}

	w = tryIn(t, "bad NZB", 1, 2, keep.MostTries)
	for id := range w.news.uploads { // the source's part of the day is used up
		w.news.uploads[id] = upload{refuse: fetchError{end: core.KeepFetchLater, until: w.now.Add(20 * time.Hour)}}
	}
	w.goes(time.Hour)
	if w.job.Adds != 0 || w.job.Status != keep.JobParked {
		t.Errorf("without a share left: %+v", w.job)
	}
}

// An NZB that nobody can prove whole, and that is saved, has cost its try. With no try left it is
// still there to be taken, once nothing better is: without a search, without a download, and not
// before what another version is loading.
func TestUnprovenWithNoTryLeft(t *testing.T) {
	denies := upload{why: core.ErrCopyProviderContradicts}
	for _, tc := range []struct {
		name     string
		rows     []core.Release
		upload   upload
		before   []keep.Attempt // what the job knows of it already
		gone     bool           // it is not saved any more
		plays    bool           // somebody plays for an hour, once it is known
		secret   bool           // its address cannot be written down
		want     string
		searches int
		fetched  int
	}{
		{name: "the last try", rows: []core.Release{nzbRow("a", 1080)}, upload: denies, want: "a", searches: 1, fetched: 1},
		{name: "somebody plays then", rows: []core.Release{nzbRow("a", 1080)}, upload: denies, plays: true, want: "a", searches: 1, fetched: 1},
		{name: "its address cannot be written down", rows: []core.Release{nzbRow("a", 1080)}, upload: denies, secret: true, want: "a", searches: 1, fetched: 1},
		{name: "known before the last try", rows: []core.Release{nzbRow("a", 1080), torrentRow(1, 720)}, upload: denies,
			before: []keep.Attempt{{ReleaseID: "a", Outcome: keep.NZBUnproven}}, want: "a", searches: 1},
		{name: "not saved any more", rows: []core.Release{nzbRow("a", 1080), torrentRow(1, 720)}, upload: denies,
			before: []keep.Attempt{{ReleaseID: "a", Outcome: keep.NZBUnproven}}, gone: true, searches: 1},
		{name: "not whole", rows: []core.Release{nzbRow("a", 1080)}, upload: upload{verdict: core.CopyMissing}, searches: 1, fetched: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			now := must(s.Store.DatabaseTime(t.Context()))
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			n := usenet(t, &s, map[string]upload{"a": tc.upload})
			if tc.before != nil && !tc.gone {
				n.put(nzbRow("a", 1080))
			}
			s.Usenet.Later = func(r core.Release) (core.Release, bool) { return r, !tc.secret }
			s.Offered = func(_ context.Context, _ *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
				if tc.secret && r.GUID+r.NZBURL != "" {
					t.Errorf("its address was written down: %q, %q", r.GUID, r.NZBURL)
				}
				return []core.Release{r}, nil
			}
			searches := 0
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				searches++
				return tc.rows, nil
			}
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, debrid.ErrAddRefused
			}
			j.Adds, j.Attempts = keep.FirstTries-1, tc.before
			must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET adds=?,attempts=? WHERE id=?`, j.Adds, string(must(json.Marshal(tc.before))), j.ID))
			j = must(s.Store.Job(t.Context(), j.ID))
			if tc.plays {
				j, _ = turn(t, s, j)
				n.playing = true
				if j = follow(t, s, j); j.Status != keep.JobParked {
					t.Fatalf("while somebody plays: %+v", j)
				}
				n.playing, now = false, now.Add(time.Hour)
			}
			j = follow(t, s, j)
			if got := bound(t, s, j); got != tc.want || searches != tc.searches || len(n.fetched) != tc.fetched {
				t.Errorf("it has %q after %d searches and the downloads %v: %+v", got, searches, n.fetched, j)
			}
			if tc.want == "" && (j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted) {
				t.Errorf("without a copy: %+v", j)
			}
		})
	}
}

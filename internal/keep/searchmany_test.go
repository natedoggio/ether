package keep

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// searches is Search for the title at key, as a press or as a title of a list.
func (s Service) searches(ctx context.Context, key core.RatingKey, list bool) (j Job, err error) {
	ask, err := s.askSearch(ctx, key)
	if err != nil {
		return Job{}, err
	}
	ask.list = list
	err = s.Store.personTx(ctx, func(tx *sql.Tx) (err error) {
		j, err = s.actIn(ctx, tx, key, ActionSearch, ask, 1)
		return err
	})
	return j, err
}

// A title of a list is searched for as by a press on it: the same job begins, and the
// same is refused. Only a copy at its profile's target stays, and a title that waits
// because nothing was found goes on with the count of that, while it is told to be
// looked for.
func TestSearchOfAListIsThePress(t *testing.T) {
	since := testEpoch.Add(-20 * time.Hour)
	waits := func(outcome JobOutcome) func(*readyWorld, Keep) {
		return func(w *readyWorld, k Keep) {
			w.exec(`UPDATE keep_jobs SET status='waiting',outcome=?,waiting_since=?,wait_until=?,due_at=? WHERE keep_id=? AND status<>'done'`, string(outcome), ms(since), ms(testEpoch.Add(time.Hour)), ms(testEpoch.Add(time.Hour)), k.ID)
		}
	}
	below := core.KeepTarget{State: core.KeepTargetBelow}
	for _, tc := range []struct {
		name    string
		held    bool
		target  core.KeepTarget
		change  func(*readyWorld, Keep)
		kind    JobKind
		press   error
		list    error
		carries bool
	}{
		{name: "nothing found so far", change: waits(JobNoRelease), kind: JobRetry, carries: true},
		{name: "no account takes adds", change: waits(JobAddsOff), kind: JobRetry},
		{name: "it waits for an account", change: waits(JobWaiting), kind: JobRetry},
		{name: "not out", change: waits(JobUnreleased), kind: JobRetry},
		{name: "given up", change: func(w *readyWorld, k Keep) {
			w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',due_at=NULL WHERE keep_id=?`, k.ID)
		}, kind: JobRetry},
		{name: "at work", change: func(w *readyWorld, k Keep) {
			w.exec(`UPDATE keep_jobs SET status='running',owner_node='a' WHERE keep_id=?`, k.ID)
		}, press: ErrBusy, list: ErrBusy},
		{name: "a copy below the target", held: true, target: below, kind: JobUpgrade},
		{name: "a copy with no target", held: true, target: core.KeepTarget{State: core.KeepTargetNone}, kind: JobUpgrade},
		{name: "a copy at the target", held: true, target: core.KeepTarget{State: core.KeepTargetReached}, kind: JobUpgrade, list: ErrReached},
		{name: "a copy that is not replaced", held: true, target: core.KeepTarget{State: core.KeepTargetOff}, press: ErrUpgradesOff, list: ErrUpgradesOff},
		{name: "a copy that a person chose", held: true, target: below, change: func(w *readyWorld, k Keep) {
			w.exec(`UPDATE keep_bindings SET bound_by=? WHERE keep_id=?`, string(BoundByPick), k.ID)
		}, press: ErrPicked, list: ErrPicked},
	} {
		for _, list := range []bool{false, true} {
			w := newReadyWorld(t)
			nameTables(t, w.db)
			ctx := t.Context()
			w.account("p", "c", "a")
			w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.configured()} })
			var k Keep
			if tc.held {
				k, _ = w.readyFilm(1, "p", "a")
				w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			} else {
				k = must(w.s.add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, owner, "press"))
			}
			if tc.change != nil {
				tc.change(w, k)
			}
			svc, want, kind := w.upgrades(), tc.press, tc.kind
			svc.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) { return tc.target, nil }
			if list {
				want = tc.list
			}
			if want != nil {
				kind = ""
			}
			j, err := svc.searches(ctx, k.TitleKey, list)
			if !errors.Is(err, want) || j.Kind != kind {
				t.Errorf("%s, of a list %v: %+v, %v; want %q, %v", tc.name, list, j, err, kind, want)
				continue
			}
			if err != nil {
				continue
			}
			carries := list && tc.carries
			if j.Status != JobQueued || j.Batch == "" || j.OfList() != list || j.Outcome == JobNoRelease != carries || j.WaitingSince.Equal(since) != carries {
				t.Errorf("%s, of a list %v: %+v", tc.name, list, j)
			}
			for _, status := range []JobStatus{JobQueued, JobRunning} {
				w.exec(`UPDATE keep_jobs SET status=? WHERE id=?`, string(status), j.ID)
				if _, says := jobOutcome(new(must(w.s.Job(ctx, j.ID))), j.BindingRevision); tc.kind == JobRetry && says != JobLooking {
					t.Errorf("%s, of a list %v: %s says %q", tc.name, list, status, says)
				}
			}
		}
	}
}

// What a title waited for the episode that was at its key before counts for nothing.
func TestSearchOfAListForAnotherEpisode(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	service, _ := w.service()
	w.season(1, 2, 10)
	k := must(w.s.add(ctx, Keep{TitleKey: ep(1), Profile: "HD"}, owner, "press"))
	w.exec(`UPDATE keep_bindings SET story='tmdb:10'`)
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',waiting_since=?`, ms(testEpoch.Add(-20*time.Hour)))
	w.half = true
	w.season(1, 2, 99)
	w.check()
	w.later(SecondLook)
	w.check()
	j := must(service.searches(ctx, ep(1), true))
	if j.KeepID != k.ID || j.Outcome != "" || !j.WaitingSince.IsZero() {
		t.Errorf("it goes on with %+v", j)
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story='tmdb:99'`); n != 1 {
		t.Error("it is not about the episode of now")
	}
}

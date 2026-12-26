package match

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// Whose add leaves the free download place of an account to others: what a person asked for
// takes it, and what the server does by itself does not.
func TestUnattended(t *testing.T) {
	s, _ := execution(t)
	ctx := t.Context()
	kept := func(id int64) keep.Keep {
		return must(s.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(id)}, keep.Reason{Reason: keep.ReasonOwner, Source: "1"}))
	}
	person, list, both, asked := kept(501), kept(502), kept(503), kept(504)
	for _, k := range []keep.Keep{list, both} { // only a list's own turn writes this reason
		must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, k.ID))
	}
	must(s.Store.Add(ctx, keep.Keep{TitleKey: both.TitleKey}, keep.Reason{Reason: keep.ReasonRequest, Source: "2"}))
	must(s.Store.Add(ctx, keep.Keep{TitleKey: asked.TitleKey}, keep.Reason{Reason: keep.ReasonRequest, Source: "2"}))
	p := s.NewPass().(*pass)
	for _, tc := range []struct {
		name string
		keep int64
		job  keep.Job
		want bool
	}{
		{"kept by a person", person.ID, keep.Job{Kind: keep.JobAdd, Batch: "b"}, false},
		{"searched by a person", person.ID, keep.Job{Kind: keep.JobRetry, Batch: "b"}, false},
		{"kept by a list", list.ID, keep.Job{Kind: keep.JobAdd, Batch: "b"}, true},
		{"kept by a list and searched by a person", list.ID, keep.Job{Kind: keep.JobRetry, Batch: "b"}, false},
		{"kept by a list and asked for", both.ID, keep.Job{Kind: keep.JobAdd, Batch: "b"}, false},
		{"came with an import", person.ID, keep.Job{Kind: keep.JobAdd, Batch: "import-b"}, true},
		{"came with an import and asked for", asked.ID, keep.Job{Kind: keep.JobAdd, Batch: "import-b"}, false},
		{"came with an import and pressed", person.ID, keep.Job{Kind: keep.JobRetry, Batch: "b"}, false},
		{"picked", list.ID, keep.Job{Kind: keep.JobRetry, Batch: "b", Reason: keep.ReasonPicked}, false},
		{"put back", person.ID, keep.Job{Kind: keep.JobPutBack}, true},
		{"the season loop", person.ID, keep.Job{Kind: keep.JobSeason}, true},
		{"an upgrade", person.ID, keep.Job{Kind: keep.JobUpgrade}, true},
		{"an upgrade that a person pressed for", list.ID, keep.Job{Kind: keep.JobUpgrade, Batch: "b"}, false},
	} {
		tc.job.KeepID = tc.keep
		if got := must(p.unattended(ctx, tc.job)); got != tc.want {
			t.Errorf("%s: %t", tc.name, got)
		}
	}
}

// The add of a list's title says so, and that of a person's title does not.
func TestUnattendedAdd(t *testing.T) {
	for _, list := range []bool{false, true} {
		s, j := execution(t)
		if list {
			must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, j.KeepID))
		}
		var adds []bool
		s.Add = func(_ context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			adds = append(adds, q.Unattended)
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrWaitingForSlot
		}
		s.NewPass().Run(t.Context(), j)
		if len(adds) != 1 || adds[0] != list {
			t.Errorf("wanted by a list only %t: nobody waits for the adds %t", list, adds)
		}
	}
}

// A title that waits for a download place is not searched for each time somebody looks for
// one: with its first look, once a day, and when an account that may take it has a place.
// What a person waits for goes on as before.
func TestNoSearchForWantOfAPlace(t *testing.T) {
	const none, often = 10 * time.Minute, 145
	for _, tc := range []struct {
		name     string
		person   bool
		imported bool
		accounts []string
		free     string // this account says that it has a place
		set      string // of the job, after its first look
		usenet   bool
		cached   bool // the server takes only what is cached
		searches int  // in a day
	}{
		{name: "of a list", accounts: []string{"one"}, searches: 1},
		{name: "of an import", person: true, imported: true, accounts: []string{"one"}, searches: 1},
		{name: "beside Usenet", accounts: []string{"one"}, usenet: true, searches: 1},
		{name: "two accounts", accounts: []string{"one", "two"}, searches: 1},
		{name: "one has a place", accounts: []string{"one", "two"}, free: "two", searches: often},
		{name: "on which it failed", accounts: []string{"one", "two"}, free: "two", set: `attempts='[{"release_id":"x","outcome":"failed","account":"two user"}]'`, searches: 1},
		{name: "only what is cached", accounts: []string{"one"}, cached: true, searches: often},
		{name: "somebody waits for it", person: true, accounts: []string{"one"}, searches: often},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			ctx, db := t.Context(), dbOf(s.Store)
			if !tc.person {
				must(db.ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, j.KeepID))
			}
			if tc.imported {
				must(db.ExecContext(ctx, `UPDATE keep_jobs SET batch='import-b' WHERE id=?`, j.ID))
			}
			if tc.usenet {
				usenet(t, &s, nil)
			}
			h := newHousehold(t, &s, tc.accounts...)
			s.Download = func() bool { return !tc.cached }
			searches := 0
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
				searches++
				return rankedRows(1), nil
			}
			s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(h.now.Add(none), debrid.ErrKeepNoPlace)
			}
			s.Place = func(_ context.Context, id string) time.Time {
				if id == tc.free {
					return time.Time{}
				}
				return h.now.Add(none)
			}
			look := func() {
				j = waitStep(t, s, j, h.now)
				outcome, reason := keep.JobWaiting, keep.ReasonWaitingForSlot
				if h.now.Sub(executionTime) >= 24*time.Hour { // and it goes on waiting
					outcome, reason = keep.JobWaitedTooLong, ""
				}
				if j.Outcome != outcome || j.Reason != reason || !j.WaitingSince.Equal(executionTime) {
					t.Fatalf("at %s: %+v", h.now.Sub(executionTime), j)
				}
				h.now = j.WaitUntil
			}
			look()
			if tc.set != "" {
				must(db.ExecContext(ctx, `UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, j.ID))
			}
			for h.now.Before(executionTime.Add(24 * time.Hour)) {
				look()
			}
			if searches < tc.searches-2 || searches > tc.searches {
				t.Errorf("%d searches in a day, want %d", searches, tc.searches)
			}
			before := searches
			if look(); searches != before+1 {
				t.Errorf("after a day %d more searches", searches-before)
			}
		})
	}
}

// waitStep has j looked at once now, and writes down what the step says as the runner does.
func waitStep(t *testing.T, s Sources, j keep.Job, now time.Time) keep.Job {
	t.Helper()
	ctx := t.Context()
	j = must(s.Store.Job(ctx, j.ID))
	j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "node", now.Add(time.Hour)
	j = must(s.Store.UpdateJob(ctx, j))
	r := s.NewPass().Run(ctx, j)
	if title := must(s.Title(ctx, j.TitleKey)); r.NoPlace && !r.ReleaseDate.Equal(title.Released) {
		t.Errorf("it waits for a place, released %s, want %s", r.ReleaseDate, title.Released)
	}
	must(s.Store.Advance(ctx, j, "node", 0, func(tx *keep.Store, j keep.Job, now time.Time, _ bool) (keep.Job, error) {
		next, err := runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now)
		if err != nil {
			return next, err
		}
		return next, tx.RecordStep(ctx, j, next, runner.SearchSaid(next, r), now)
	}))
	return must(s.Store.Job(ctx, j.ID))
}

// The search of the day is this version's own, by its job. What the history shows of the
// title is for people: another version's search, that every version of the title is told of,
// puts off none of this one's, and a history that is gone brings none sooner.
func TestSearchForAPlaceIsTheVersionsOwn(t *testing.T) {
	const none, days = 10 * time.Minute, 4
	for name, history := range map[string]string{
		"another version is searched for all the time": `UPDATE keep_history SET version='4k',at=?`,
		"the history is gone":                          `DELETE FROM keep_history WHERE at<=?`,
	} {
		s, j := execution(t)
		ctx, db := t.Context(), dbOf(s.Store)
		must(db.ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, j.KeepID))
		h := newHousehold(t, &s, "one")
		s.Download = func() bool { return true }
		var searches []time.Duration
		s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
			searches = append(searches, h.now.Sub(executionTime))
			return rankedRows(1), nil
		}
		s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(h.now.Add(none), debrid.ErrKeepNoPlace)
		}
		s.Place = func(context.Context, string) time.Time { return h.now.Add(none) }
		for h.now.Before(executionTime.Add(days * 24 * time.Hour)) {
			must(db.ExecContext(ctx, history, h.now.UnixMilli()))
			j = waitStep(t, s, j, h.now)
			h.now = j.WaitUntil
		}
		if len(searches) != days {
			t.Errorf("%s: searched after %v, want once in each of %d days", name, searches, days)
		}
	}
}

// Waiting for a place is waiting for an account: the job names it from its first look on, and
// when that has lasted a day it is told of as any other such wait. It goes on waiting, with a
// search a day, and takes the place that comes. With two accounts it is the same one all the
// time, though now one and now the other is looked at again first.
func TestWaitForAPlaceIsToldOf(t *testing.T) {
	const none = 10 * time.Minute
	for _, accounts := range [][]string{{"one"}, {"one", "two"}} {
		s, j := execution(t)
		ctx := t.Context()
		must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, j.KeepID))
		h := newHousehold(t, &s, accounts...)
		s.Download = func() bool { return true }
		dated := s.Title
		s.Title = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
			title, err := dated(ctx, key)
			if err == nil {
				old := *title
				old.Released = executionTime.AddDate(0, -2, 0)
				title = &old
			}
			return title, err
		}
		searches, looks, place := 0, 0, false
		s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
			searches++
			return rankedRows(1), nil
		}
		add := s.Add
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			if place {
				return add(ctx, id, q)
			}
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(h.now.Add(none), debrid.ErrKeepNoPlace)
		}
		s.Place = func(_ context.Context, id string) time.Time {
			if place {
				return time.Time{}
			}
			if looks++; looks%3 == 0 && id == accounts[len(accounts)-1] {
				return h.now.Add(none / 2)
			}
			return h.now.Add(none)
		}
		var told time.Time
		for h.now.Before(executionTime.Add(72 * time.Hour)) {
			j = waitStep(t, s, j, h.now)
			if j.WaitProviderID != "one" || j.WaitAccountFP != "one user" || !j.WaitingSince.Equal(executionTime) {
				t.Fatalf("%v, after %s: %+v", accounts, h.now.Sub(executionTime), j)
			}
			if j.Outcome == keep.JobWaitedTooLong && told.IsZero() {
				told = h.now
			} else if (j.Outcome == keep.JobWaitedTooLong) == told.IsZero() {
				t.Fatalf("%v, after %s: %s", accounts, h.now.Sub(executionTime), j.Outcome)
			}
			h.now = j.WaitUntil
		}
		if after := told.Sub(executionTime); told.IsZero() || after < 6*time.Hour || after > 24*time.Hour+none {
			t.Errorf("%v: told of after %s", accounts, after)
		}
		if searches != 3 {
			t.Errorf("%v: %d searches in three days", accounts, searches)
		}
		place = true
		if j = waitStep(t, s, j, h.now); len(h.sent) != 1 {
			t.Errorf("%v: with a place: %+v, sent to %v", accounts, j, h.sent)
		}
	}
}

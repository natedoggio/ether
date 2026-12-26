package match

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// waiters are films of a household that wait for a full account.
type waiters struct {
	*household
	Sources
	jobs     []int64
	searches map[core.RatingKey]int
	vain     runner.Vain
}

func newWaiters(t *testing.T, films int, accounts ...string) *waiters {
	s, first := execution(t)
	must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE id=?`, first.ID))
	w := &waiters{Sources: s, searches: map[core.RatingKey]int{}, vain: runner.Vain{}}
	w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key, Type: core.TypeMovie, Title: "Film", Year: 1999}, nil
	}
	w.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
		w.searches[title.Key]++
		return []core.Release{{ID: fmt.Sprint("r", title.Key), IndexerID: "idx", Name: "Film.1999.1080p", Size: 2_000_000_000, Protocol: core.ProtocolTorrent, InfoHash: fmt.Sprintf("%040x", int64(title.Key))}}, nil
	}
	w.household = newHousehold(t, &w.Sources, accounts...)
	for i := range films {
		k := must(w.Store.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(int64(100 + i)), Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"}))
		w.jobs = append(w.jobs, must(w.Store.AddJob(t.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "b"})).ID)
	}
	return w
}

// turns has every job that is due or has its turn in line take its steps, as the runner
// claims them, and says in how long an account may take what one in line needs.
func (w *waiters) turns() (in time.Duration) {
	w.Helper()
	ctx := w.Context()
	for range 10_000 {
		again := false
		_, left, err := w.Store.WalkJobs(ctx, 64, keep.Between{}, func(j keep.Job, inLine bool) (bool, error) {
			j = must(w.Store.Job(ctx, j.ID))
			if !slices.Contains(w.jobs, j.ID) || j.Status != keep.JobQueued && j.Status != keep.JobParked || !inLine && (j.WaitUntil.After(w.now) || j.RetryAt.After(w.now)) {
				return false, nil
			}
			again = true
			j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "node", w.now.Add(time.Hour)
			j = must(w.Store.UpdateJob(ctx, j))
			r := w.vain.Run(ctx, w.NewPass(), j, j.PressedAt(must(w.Store.Unattended(ctx, j))), w.now)
			w.vain.Over(r.Round) // whoever it is for as well has its own turn here
			next := runner.Continuation(r)
			if r.Settle != nil {
				must(w.Store.SettleDispatch(ctx, keep.Settler{Node: "node", Owner: j}, *r.Settle, next))
				return true, nil
			}
			must(w.Store.Advance(ctx, j, "node", 0, func(_ *keep.Store, j keep.Job, now time.Time, _ bool) (keep.Job, error) {
				return next(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now)
			}))
			return true, nil
		}, w.NewPass().(runner.Liner).Line)
		if check(w.T, err); !again && !left.Again {
			return left.In
		}
	}
	w.Fatal("the turns have no end")
	return 0
}

// pass lets the time pass until then, one wait after the other.
func (w *waiters) pass(until time.Time) {
	w.Helper()
	for {
		due := until
		if in := w.turns(); in > 0 {
			due = sooner(due, w.now.Add(in))
		}
		for _, id := range w.jobs {
			if j := must(w.Store.Job(w.Context(), id)); j.Status == keep.JobParked {
				at := j.WaitUntil
				if j.RetryAt.After(at) {
					at = j.RetryAt
				}
				due = sooner(due, at)
			}
		}
		if !due.Before(until) {
			w.now = until
			return
		}
		w.now = due
	}
}

// Eight films wait for a day for an account that stays full. The household asks it every
// half an hour, with the film that goes first. No other one searches again: not with a Usenet
// provider that has nothing whole, and not with a second account that says no. What the account
// says is about itself: it takes no try of a film.
func TestSearchesWhileAccountsAreFull(t *testing.T) {
	const films = 8
	for _, tc := range []struct {
		name     string
		accounts []string
		set      func(*waiters)
		most     int // searches of the film that goes first
	}{
		{"one account", []string{"one"}, func(*waiters) {}, 48 + 4},
		{"and Usenet without a hit", []string{"one"}, func(w *waiters) {
			find, add := w.Search, w.Add
			usenet(w.T, &w.Sources, map[string]upload{"a": {verdict: core.CopyMissing}})
			w.Add = add
			w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
				out, err := find(ctx, title, as)
				return append(out, nzbRow("a", 720)), err
			}
		}, 2*48 + 4}, // after the account's no the NZBs have their turn, a moment later
		{"and another that says no", []string{"one", "two"}, func(w *waiters) {
			w.answer["two"] = says(true, core.ErrNotCached)
		}, 2*48 + 4}, // here the other account
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, films, tc.accounts...)
			w.answer["one"] = says(true, core.ErrDownloadLimit)
			tc.set(w)
			w.pass(executionTime.Add(24 * time.Hour))
			all, asked := 0, 0
			for i := range films {
				n := w.searches[core.MovieKey(int64(100+i))]
				if all += n; i > 0 && n > 2 {
					t.Errorf("film %d searched %d times", i, n)
				}
			}
			for _, id := range w.household.sent {
				if id == "one" {
					asked++
				}
			}
			t.Logf("%d searches of %d films, the first %d; the full account was asked %d times", all, films, w.searches[core.MovieKey(100)], asked)
			if n := w.searches[core.MovieKey(100)]; n > tc.most {
				t.Errorf("the first film searched %d times", n)
			}
			if asked < 47 || asked > 49 {
				t.Errorf("the full account was asked %d times", asked)
			}
			for i, id := range w.jobs {
				if j := must(w.Store.Job(t.Context(), id)); tc.name == "one account" && j.Adds != 0 {
					t.Errorf("film %d has used %d tries", i, j.Adds)
				}
			}
		})
	}
}

// While an account paces its adds nobody searches for it, but the first who is told so. The
// films wait for it also while the next account is free, as the owner's order has it, until an
// account has said no: then they all go on there. Once it takes adds each film searches. Here it
// puts off its pause each minute, for ten: a film that was told so twice is out for the rest of
// the hour, and then the next one is told.
func TestSearchesWhileAddsArePaced(t *testing.T) {
	const films = 8
	for _, tc := range []struct {
		name     string
		accounts []string
		set      func(*waiters)
		searches int
		on       string // the account that takes them all at once, if one does
	}{
		{"one account", []string{"one"}, func(*waiters) {}, 2, ""},
		{"another that is full", []string{"one", "two"}, func(w *waiters) { w.known("two", w.now.Add(fullFor)) }, 2, ""},
		{"another that is free, before one said no", []string{"one", "two"}, func(*waiters) {}, 2, ""}, // the owner's order
		{"another that is free, once one said no", []string{"no", "one", "two"}, func(w *waiters) { w.answer["no"] = says(true, core.ErrNotCached) }, 2, "two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, films, tc.accounts...)
			paced := time.Time{} // until when, by what the account said last
			w.answer["one"] = func() (bool, error) {
				paced = w.now.Truncate(time.Minute).Add(time.Minute)
				return false, until(paced, core.ErrWaitingForSlot)
			}
			w.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
				if id == "one" && paced.After(w.now) {
					return paced.Sub(w.now)
				}
				return 0
			}
			tc.set(w)
			most := func(searches int) {
				t.Helper()
				for i := 1; i < films; i++ {
					if n := w.searches[core.MovieKey(int64(100+i))]; n > searches {
						t.Errorf("film %d searched %d times", i, n)
					}
				}
			}
			on := tc.on
			if w.turns(); on == "" {
				on = "one"
				w.pass(executionTime.Add(10*time.Minute + time.Second))
				if most(tc.searches); slices.Contains(w.asked, "two") {
					t.Error("the second account was asked")
				}
				w.answer["one"] = nil
				w.pass(executionTime.Add(11 * time.Minute))
				tc.searches++
			}
			w.turns()
			most(tc.searches)
			out := 0
			for _, id := range w.jobs {
				j := must(w.Store.Job(t.Context(), id))
				if tc.on == "" && j.Outcome == keep.JobWaiting && !j.InLine() && !j.WaitUntil.After(executionTime.Add(70*time.Minute)) {
					out++
					continue
				}
				w.took(j, on)
			}
			if out > 5 { // two of the ten minutes each
				t.Errorf("%d films are out", out)
			}
		})
	}
}

// A title makes its first search once an add can leave, so it needs one, whoever wants it and
// however long that takes. One that an NZB may serve searches at once: then it does not wait
// for the account, and its first search is its only one.
func TestFirstSearchWaitsForThePace(t *testing.T) {
	const films = 8
	for _, tc := range []struct {
		name  string
		list  bool
		wait  time.Duration
		set   func(*waiters)
		first int // searches of each film while the account takes no add, and
		all   int // in the end; 1 beside a first of 1: the title is there by then
	}{
		{"a list", true, time.Minute, nil, 0, 1},
		{"a person", false, time.Minute, nil, 0, 1},
		{"a list, for an hour", true, time.Hour, nil, 0, 1},
		{"a list, with Usenet", true, time.Minute, func(w *waiters) {
			find, add := w.Search, w.Add
			usenet(w.T, &w.Sources, nil)
			w.Search, w.Add = find, add
		}, 1, 2},
		{"a list, with an NZB for each", true, time.Minute, func(w *waiters) {
			find, add, files := w.Search, w.Add, map[string]upload{}
			w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
				out, err := find(ctx, title, as)
				nzb := core.Release{ID: fmt.Sprint("n", title.Key), IndexerID: "news", Name: "Film.1999.1080p", Private: true}
				files[nzb.ID] = upload{files: "Film.1999.1080p.mkv"}
				return append(out, nzb), err
			}
			usenet(w.T, &w.Sources, files)
			w.Add = add
		}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, films, "one")
			if tc.set != nil {
				tc.set(w)
			}
			if tc.list {
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_reasons SET reason=?`, keep.ReasonList))
			}
			paced := w.now.Add(tc.wait)
			w.answer["one"] = func() (bool, error) { return false, until(paced, core.ErrWaitingForSlot) }
			w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration {
				if paced.After(w.now) {
					return paced.Sub(w.now)
				}
				return 0
			}
			count := func(want int) {
				t.Helper()
				for i := range films {
					if n := w.searches[core.MovieKey(int64(100+i))]; n != want {
						t.Errorf("film %d searched %d times, want %d", i, n, want)
					}
				}
			}
			w.turns()
			if count(tc.first); tc.first == tc.all {
				for _, id := range w.jobs {
					if j := must(w.Store.Job(t.Context(), id)); j.Status != keep.JobDone {
						t.Errorf("not there from Usenet: %+v", j)
					}
				}
				return
			}
			w.answer["one"] = nil
			w.pass(paced.Add(time.Second))
			w.turns()
			count(tc.all)
			for _, id := range w.jobs {
				w.took(must(w.Store.Job(t.Context(), id)), "one")
			}
		})
	}
}

// An account that cannot take an add is waited for up to waitedFor, full or paused; for longer
// the next one that is free gets it. Without one the title waits for it, however long. That is
// so for whatever a list or a person brings; what is put back waits for the account that lost it.
func TestHowLongAnAccountIsWaitedFor(t *testing.T) {
	base, first := execution(t)
	base.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
	for _, full := range []bool{false, true} {
		for _, wait := range []time.Duration{10 * time.Minute, waitedFor, time.Hour} {
			for _, free := range []bool{true, false} {
				for _, list := range []bool{false, true} {
					t.Run(fmt.Sprintf("full %t for %s, another free %t, of a list %t", full, wait, free, list), func(t *testing.T) {
						s, accounts, end := base, []string{"one"}, executionTime.Add(wait)
						if free {
							accounts = append(accounts, "two")
						}
						h := newHousehold(t, &s, accounts...)
						reason := keep.ReasonOwner
						if list {
							reason = keep.ReasonList
						}
						must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, reason, first.KeepID))
						j := h.anew(first)
						if full {
							h.known("one", end)
						} else {
							h.answer["one"] = says(false, until(end, core.ErrWaitingForSlot))
						}
						j, _ = turn(t, s, j)
						if free && wait > waitedFor {
							h.took(j, "two")
						} else if len(h.sent) != 0 || j.Status != keep.JobParked || !goesAt(t, s, j).Equal(end) {
							t.Errorf("sent to %v: %+v", h.sent, j)
						}
					})
				}
			}
		}
	}
}

// An account that has room again: when it was last said to be full until, every film goes on.
func TestAllGoOnWithRoom(t *testing.T) {
	w := newWaiters(t, 8, "one")
	w.answer["one"] = says(true, core.ErrDownloadLimit)
	w.pass(executionTime.Add(40 * time.Minute))
	w.answer["one"] = nil
	w.pass(executionTime.Add(time.Hour))
	w.turns()
	for i, id := range w.jobs {
		if j := must(w.Store.Job(t.Context(), id)); j.Outcome != keep.JobDownloading {
			t.Errorf("film %d waits: %+v", i, j)
		}
	}
}

// What can bring a film something new ends its rest at once, or is seen at its next look.
func TestWhatEndsARest(t *testing.T) {
	film := core.MovieKey(101) // not the one that asks the account
	for _, tc := range []struct {
		name   string
		then   func(*waiters)
		after  time.Duration
		usenet bool
		want   int // searches of the film since
	}{
		{"nothing", func(*waiters) {}, 0, false, 0},
		{"nothing, at its next look", func(*waiters) {}, 26 * time.Minute, false, 0},
		{"other sources, providers or profiles", func(w *waiters) { must(w.Store.SearchesEdited(w.Context())) }, 0, false, 0}, // it asks who would take it
		{"that, with Usenet", func(w *waiters) { must(w.Store.SearchesEdited(w.Context())) }, 0, true, 1},
		{"nothing, with Usenet", func(*waiters) {}, 26 * time.Minute, true, 0},
		{"other accounts", func(w *waiters) { must(w.Store.AccountsEdited(w.Context())) }, 0, false, 0}, // the first film has asked them
		{"a person's search", func(w *waiters) {
			must(keep.Service{Store: w.Store}.Act(w.Context(), keep.Principal{ID: 1, Owner: true}, film, keep.ActionSearch))
			k := must(w.Store.Find(w.Context(), film, keep.ScopeTitle, keep.AutoSlot))
			jobs := must(w.Store.Jobs(w.Context(), k.ID))
			w.jobs[1] = jobs[len(jobs)-1].ID
		}, 0, false, 0},
		{"an account that could not be read", func(w *waiters) { w.left = nil }, 26 * time.Minute, false, 0}, /* the first film has asked it */
		{"a new leader", func(w *waiters) { term := *w.Store; w.Store = &term }, 26 * time.Minute, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, 2, "one", "two")
			w.answer["one"], w.answer["two"] = says(true, core.ErrDownloadLimit), says(true, core.ErrDownloadLimit)
			if tc.usenet { // it has searched, and there is nothing whole
				find, add := w.Search, w.Add
				usenet(w.T, &w.Sources, nil)
				w.Search, w.Add = find, add
			}
			w.left = map[string]bool{"two": true}
			w.pass(executionTime.Add(5 * time.Minute))
			before := w.searches[film]
			if before > 1 || tc.usenet != (before == 1) {
				t.Fatalf("it has searched %d times", before)
			}
			tc.then(w)
			w.pass(w.now.Add(tc.after))
			if n := w.searches[film] - before; n != tc.want {
				t.Errorf("%d searches, want %d", n, tc.want)
			}
		})
	}
}

// The search for a film that only lists want leaves a part of Keep's share of an indexer's
// day to people. One that a person keeps too, or pressed for, does not.
func TestSearchesForListsAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  keep.JobKind
		who   []string
		lists bool
	}{
		{"a list", keep.JobAdd, []string{keep.ReasonList}, true},
		{"a person", keep.JobAdd, []string{keep.ReasonOwner}, false},
		{"both", keep.JobAdd, []string{keep.ReasonList, keep.ReasonOwner}, false},
		{"a press for a list's film", keep.JobRetry, []string{keep.ReasonList}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, 1)
			ctx := t.Context()
			j := must(w.Store.Job(ctx, w.jobs[0]))
			must(dbOf(w.Store).ExecContext(ctx, `UPDATE keep_jobs SET kind=? WHERE id=?`, tc.kind, j.ID))
			must(dbOf(w.Store).ExecContext(ctx, `DELETE FROM keep_reasons WHERE keep_id=?`, j.KeepID))
			for _, reason := range tc.who {
				must(dbOf(w.Store).ExecContext(ctx, `INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,'1',0)`, j.KeepID, reason))
			}
			var asked []bool
			search := w.Search
			w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
				asked = append(asked, core.ListSearch(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)))
				return search(ctx, title, as)
			}
			w.turns()
			if len(asked) != 1 || asked[0] != tc.lists {
				t.Errorf("searched %v, want for lists alone %v", asked, tc.lists)
			}
		})
	}
}

// While no account can take an add a long list stops after its first titles, however long
// that lasts and whatever holds the accounts up. It goes
// on once they can, and one account that takes adds is enough for that.
func TestLongListWhileAccountsTakeNothing(t *testing.T) {
	const titles, ahead = 100, 20
	end := executionTime.Add(5 * time.Hour)
	for _, tc := range []struct {
		name     string
		accounts []string
		why      error // of the first
		all      bool
	}{
		{"paused", []string{"one"}, core.ErrDownloadPaused, false},
		{"too many requests", []string{"one"}, core.ErrDebridThrottled, false},
		{"its pace", []string{"one"}, core.ErrWaitingForSlot, false},
		{"full", []string{"one"}, core.ErrDownloadLimit, false},
		{"too many requests, and another takes adds", []string{"one", "two"}, core.ErrDebridThrottled, true},
		{"full, and another takes adds", []string{"one", "two"}, core.ErrDownloadLimit, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, 0, tc.accounts...)
			ctx := t.Context()
			w.answer["one"] = func() (bool, error) {
				if w.now.Before(end) {
					return errors.Is(tc.why, core.ErrDownloadLimit), until(end, tc.why)
				}
				return true, nil
			}
			w.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
				if id == "one" && w.now.Before(end) && !errors.Is(tc.why, core.ErrDownloadLimit) {
					return end.Sub(w.now)
				}
				return 0
			}
			var of []core.RatingKey
			for i := range titles {
				of = append(of, core.MovieKey(int64(100+i)))
			}
			profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
			lists := &keep.Lists{Store: w.Store, Profile: profile, Takes: w.Takes(true), Read: func(context.Context, string) (keep.ListReading, error) {
				return keep.ListReading{Titles: of, Stamp: keep.ListStamp{"a": "1"}}, nil
			}}
			must(keep.Service{Store: w.Store, ProfileFor: profile, ListNeeds: func(context.Context) ([]keep.ListNeed, error) { return nil, nil }}.
				SwitchOnList(ctx, keep.Principal{ID: 1, Owner: true}, keep.ListChoice{Source: "a:1"}))
			goes := func(until time.Time) {
				for ; w.now.Before(until); w.now = w.now.Add(10 * time.Minute) {
					for did := true; did; {
						var err error
						did, _, err = lists.Next(ctx)
						check(t, err)
					}
					// What is on its way arrives.
					must(dbOf(w.Store).ExecContext(ctx, `UPDATE keep_jobs SET status='done',outcome='',due_at=NULL WHERE outcome='downloading'`))
					w.jobs = nil
					rows := must(dbOf(w.Store).QueryContext(ctx, `SELECT id FROM keep_jobs WHERE status IN ('queued','waiting') ORDER BY id`))
					for rows.Next() {
						var id int64
						check(t, rows.Scan(&id))
						w.jobs = append(w.jobs, id)
					}
					check(t, errors.Join(rows.Err(), rows.Close()))
					w.turns()
				}
			}
			goes(end)
			if n := len(w.searches); tc.all != (n == titles) || !tc.all && n > ahead {
				t.Errorf("%d titles were searched for meanwhile", n)
			}
			if goes(end.Add(3 * time.Hour)); len(w.searches) != titles {
				t.Errorf("%d titles in all", len(w.searches))
			}
		})
	}
}

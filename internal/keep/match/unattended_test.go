package match

import (
	"cmp"
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// The add of a list's title says that nobody waits for it, and that of a person's title does not.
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

// noPlace has the accounts say, before an add and to it, that they have no download place for
// what nobody waits for, for as long at a time as it says.
func (w *waiters) noPlace(none func(account string) time.Duration) {
	w.Download = func() bool { return true }
	accounts := w.Inventories
	w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		of := accounts(ctx)
		for i := range of { // what is on its way has no files yet
			of[i].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, nil }
		}
		return of
	}
	w.AddIn = func(_ context.Context, id string, need debrid.KeepNeed) time.Duration {
		if need.Unattended && (need.Download || need.MayDownload) {
			return none(id)
		}
		return 0
	}
	for _, id := range w.order {
		w.answer[id] = func() (bool, error) {
			if d := none(id); d > 0 {
				return false, until(w.now.Add(d), debrid.ErrKeepNoPlace)
			}
			return true, nil
		}
	}
}

// searchedUntilSent counts the searches until an account has taken an add. What is on its way
// is looked for with a search too, here.
func (w *waiters) searchedUntilSent() *int {
	n, search, add, taken := new(int), w.Search, w.Add, false
	w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
		if !taken {
			*n++
		}
		return search(ctx, title, as)
	}
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		r, err := add(ctx, id, q)
		taken = taken || err == nil
		return r, err
	}
	return n
}

// kind has all accounts be of that service, if it is not empty.
func (w *waiters) kind(kind string) {
	accounts := w.Inventories
	w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		of := accounts(ctx)
		for i := range of {
			of[i].Kind = cmp.Or(kind, of[i].Kind)
		}
		return of
	}
}

// ofAList has only lists want the titles, whose jobs stand behind those of people then.
func (w *waiters) ofAList() {
	must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_reasons SET reason=?`, keep.ReasonList))
	must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_jobs SET rank=1`))
}

// A title that nobody waits for and that needs a download place is not searched for each time
// somebody looks for one, and goes on once an account that may take it has a place. Once a day
// it is searched for all the same, if only a download is missing and it could be had without
// one: from Usenet, or as an account says itself what it holds cached. What a person waits for
// goes at once.
func TestNoSearchForWantOfAPlace(t *testing.T) {
	const none = 10 * time.Minute
	for _, tc := range []struct {
		name     string
		person   bool
		imported bool
		accounts []string
		kind     string // of the accounts, else Real-Debrid
		free     string // this account has a place
		no       bool   // and does not take it
		left     string // this one cannot be read
		full     bool   // no account takes anything
		usenet   bool
		cached   bool // the server takes only what is cached
		searches int  // in a day without a place
		days     int  // and in the three days after that
	}{
		{name: "of a list", accounts: []string{"one"}},
		{name: "of an import", imported: true, accounts: []string{"one"}},
		{name: "beside Usenet", accounts: []string{"one"}, usenet: true, searches: 1, days: 3},
		{name: "beside Usenet, and nothing at all is taken", accounts: []string{"one"}, usenet: true, full: true, searches: 1},
		{name: "on TorBox", kind: "torbox", accounts: []string{"one"}, days: 3},
		{name: "on TorBox, another cannot be read", kind: "torbox", accounts: []string{"one", "two"}, left: "two"},
		{name: "on TorBox, which takes nothing at all", kind: "torbox", accounts: []string{"one"}, full: true},
		{name: "two accounts", accounts: []string{"one", "two"}},
		// Once more after the add that failed, for another release, and then once a day.
		{name: "on which it failed", accounts: []string{"one", "two"}, free: "two", no: true, searches: 2, days: 3},
		{name: "one has a place", accounts: []string{"one", "two"}, free: "two", searches: 1},
		{name: "only what is cached", accounts: []string{"one"}, cached: true, searches: 1},
		{name: "somebody waits for it", person: true, accounts: []string{"one"}, searches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, 1, tc.accounts...)
			if tc.usenet {
				find, add := w.Search, w.Add
				usenet(t, &w.Sources, nil)
				w.Search, w.Add = find, add
			}
			place, searches := false, w.searchedUntilSent()
			w.noPlace(func(id string) time.Duration {
				if place || id == tc.free {
					return 0
				}
				return none
			})
			if tc.cached {
				w.Download = func() bool { return false }
			}
			if tc.no {
				w.answer[tc.free] = says(true, core.ErrNotCached)
			}
			if tc.full {
				w.known("one", w.now.AddDate(0, 0, 5))
			}
			w.left = map[string]bool{tc.left: true}
			w.kind(tc.kind)
			if tc.person {
				w.answer["one"] = nil // it is not asked for a place
			} else if tc.imported {
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET batch='import-b',rank=1`))
			} else {
				w.ofAList()
			}
			w.pass(executionTime.Add(24 * time.Hour))
			if *searches != tc.searches {
				t.Errorf("%d searches in a day, want %d", *searches, tc.searches)
			}
			w.pass(w.now.AddDate(0, 0, 3))
			if n := *searches - tc.searches; n != tc.days {
				t.Errorf("%d searches in three days more, want %d", n, tc.days)
			}
			if tc.no {
				return
			}
			place = true
			must(dbOf(w.Store).ExecContext(t.Context(), `DELETE FROM keep_account_full`))
			w.pass(w.now.Add(lineLook))
			w.turns()
			if len(w.sent) != 1 {
				t.Errorf("sent to %v", w.sent)
			}
		})
	}
}

// The search of the day is this version's own, by its job. What the history shows of the title
// is for people: another version's search, that every version of the title is told of, puts off
// none of this one's, and a history that is gone brings none sooner.
func TestSearchForAPlaceIsTheVersionsOwn(t *testing.T) {
	const none, days = 10 * time.Minute, 4
	for name, history := range map[string]string{
		"another version is searched for all the time": `UPDATE keep_history SET version='4k',at=?`,
		"the history is gone":                          `DELETE FROM keep_history WHERE at<=?`,
	} {
		w := newWaiters(t, 1, "one")
		w.ofAList()
		w.noPlace(func(string) time.Duration { return none })
		w.kind("torbox")
		searches := w.searchedUntilSent()
		for w.now.Before(executionTime.Add(days * 24 * time.Hour)) {
			must(dbOf(w.Store).ExecContext(t.Context(), history, w.now.UnixMilli()))
			w.pass(w.now.Add(time.Hour))
		}
		if *searches != days-1 {
			t.Errorf("%s: %d searches while there was no place, want one after each of the first %d days", name, *searches, days-1)
		}
		w.noPlace(func(string) time.Duration { return 0 })
		if w.pass(w.now.Add(none)); *searches != days || len(w.sent) != 1 {
			t.Errorf("%s: with a place %d searches, sent to %v", name, *searches, w.sent)
		}
	}
}

// Waiting for a place is waiting for an account: the job names it from its first look on, and
// when that has lasted a day it is told of as any other such wait. It goes on waiting, and
// takes the place that comes.
func TestWaitForAPlaceIsToldOf(t *testing.T) {
	const none = 10 * time.Minute
	for _, accounts := range [][]string{{"one"}, {"one", "two"}} {
		w := newWaiters(t, 1, accounts...)
		w.ofAList()
		w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeMovie, Title: "Film", Year: 1999, Released: executionTime.AddDate(0, -2, 0)}, nil
		}
		place, looks := false, 0
		w.noPlace(func(id string) time.Duration {
			if place {
				return 0
			}
			if looks++; looks%3 == 0 && id == accounts[len(accounts)-1] {
				return none / 2
			}
			return none
		})
		var told time.Time
		for w.now.Before(executionTime.Add(72 * time.Hour)) {
			w.pass(w.now.Add(none))
			j := must(w.Store.Job(t.Context(), w.jobs[0]))
			if j.WaitProviderID == "" || j.WaitAccountFP == "" || !j.WaitingSince.Equal(executionTime) || !j.InLine() {
				t.Fatalf("%v, after %s: %+v", accounts, w.now.Sub(executionTime), j)
			}
			if j.Outcome == keep.JobWaitedTooLong && told.IsZero() {
				told = w.now
			}
		}
		if after := told.Sub(executionTime); told.IsZero() || after < 6*time.Hour || after > 24*time.Hour+2*none {
			t.Errorf("%v: told of after %s", accounts, after)
		}
		place = true
		if w.pass(w.now.Add(none)); len(w.sent) != 1 {
			t.Errorf("%v: with a place: %+v, sent to %v", accounts, must(w.Store.Job(t.Context(), w.jobs[0])), w.sent)
		}
	}
}

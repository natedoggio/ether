package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// places has each account take so many adds, and none past that for five hours. It returns the
// films in the order in which their torrents went out, each as "account film".
func (w *waiters) places(free map[string]int) *[]string {
	var sent []string
	add := w.Add
	w.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
		if free[id] > 0 {
			return 0
		}
		return 5 * time.Hour
	}
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if free[id] <= 0 {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(w.now.Add(5*time.Hour), core.ErrWaitingForSlot)
		}
		r, err := add(ctx, id, q)
		if r.Sent && err == nil {
			free[id]--
		}
		for i := range w.jobs {
			if r.Sent && q.Release.InfoHash == fmt.Sprintf("%040x", int64(core.MovieKey(int64(100+i)))) {
				sent = append(sent, fmt.Sprint(id, " ", i))
			}
		}
		return r, err
	}
	return &sent
}

func (w *waiters) searched() (n int) {
	for _, of := range w.searches {
		n += of
	}
	return n
}

// Whoever leaves the line takes nothing along that another one needs: in whatever way the first
// one went, two places have the next two served in the same turn.
func TestLeavingTheLine(t *testing.T) {
	for name, leave := range map[string]string{
		"cancelled":          `UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE id=?`,
		"failed":             `UPDATE keep_jobs SET status='failed',due_at=NULL WHERE id=?`,
		"removed":            `DELETE FROM keep_jobs WHERE id=?`,
		"wanted by a list":   `UPDATE keep_jobs SET rank=1 WHERE id=?`,
		"waits for a choice": `UPDATE keep_jobs SET selection_stop='files' WHERE id=?`,
		"parked":             `UPDATE keep_jobs SET park='show' WHERE id=?`,
		"no release":         `UPDATE keep_jobs SET outcome='no-release',wait_provider_id='',wait_account_fp='',wait_need='' WHERE id=?`,
		"runs elsewhere":     `UPDATE keep_jobs SET status='running',owner_node='other',lease_until=4000000000000 WHERE id=?`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaiters(t, 6, "one")
			free := map[string]int{}
			sent := w.places(free)
			if w.turns(); len(*sent) != 0 || w.searched() != 0 {
				t.Fatalf("%v, %d searches", *sent, w.searched())
			}
			must(dbOf(w.Store).ExecContext(t.Context(), leave, w.jobs[0]))
			free["one"] = 2
			w.turns()
			if fmt.Sprint(*sent) != "[one 1 one 2]" || w.searched() != 2 {
				t.Errorf("%v, %d searches", *sent, w.searched())
			}
		})
	}
}

// No place stays free while a title waits that it may serve, whoever stands before that one: an
// account that said no to the first three serves the fourth, and another one those three.
func TestNoPlaceIsLeft(t *testing.T) {
	w := newWaiters(t, 6, "one", "two", "three")
	free := map[string]int{}
	sent := w.places(free)
	w.turns()
	for i, skip := range []string{"one user", "one user,two user", "one user"} {
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_skip=? WHERE id=?`, skip, w.jobs[i]))
	}
	for _, step := range []struct {
		account string
		want    string
	}{{"one", "[one 3]"}, {"two", "[one 3 two 0]"}, {"three", "[one 3 two 0 three 1]"}, {"three", "[one 3 two 0 three 1 three 2]"}} {
		free[step.account] = 1
		if w.turns(); fmt.Sprint(*sent) != step.want {
			t.Errorf("%v, want %s", *sent, step.want)
		}
	}
	if w.searched() != 4 {
		t.Errorf("%d searches", w.searched())
	}
}

// An account that refuses a title before a send has left nothing in its record, and takes other
// titles. It is not taken for one that takes this one: no search again before the title's day.
func TestRefusedBeforeASendInLine(t *testing.T) {
	w := newWaiters(t, 1, "one", "two")
	w.known("two", w.now.Add(30*24*time.Hour))
	w.answer["one"] = says(false, core.ErrNotCached)
	w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration { return 0 }
	w.turns()
	first := w.searched()
	w.pass(executionTime.Add(23 * time.Hour))
	if j := must(w.Store.Job(t.Context(), w.jobs[0])); w.searched() != first || !keep.Skips(j.WaitSkip, "one user") {
		t.Errorf("%d searches more: %+v", w.searched()-first, j)
	}
	if w.pass(executionTime.Add(25 * time.Hour)); w.searched() != first+1 {
		t.Errorf("%d searches on its day", w.searched()-first)
	}
}

// Nothing says when a play ends or an account can be read again. The leader looks by itself
// while a title waits, and the title goes some minutes later.
func TestTheLineIsLookedAt(t *testing.T) {
	w := newWaiters(t, 2, "one")
	free := map[string]int{}
	sent := w.places(free)
	in := w.turns()
	if in <= 0 || in > lineLook {
		t.Fatalf("looks again in %s", in)
	}
	free["one"], w.now = 2, w.now.Add(in)
	if in = w.turns(); len(*sent) != 2 {
		t.Errorf("sent %v", *sent)
	}
	if in != 0 {
		t.Errorf("nobody waits, and it looks again in %s", in)
	}
}

// The day on which a title looks again, after a no, comes in a short pause of all accounts: it
// has its search when the pause ends and not a day later, and none while they stay full.
func TestTheDayComesInAPause(t *testing.T) {
	w := newWaiters(t, 1, "one", "two")
	w.known("two", w.now.Add(30*24*time.Hour))
	w.answer["one"] = says(true, core.ErrNotCached)
	var paused time.Time
	w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration { return max(0, paused.Sub(w.now)) }
	w.turns()
	first, day := w.searched(), executionTime.Add(24*time.Hour)
	paused = day.Add(3 * time.Hour)
	if w.pass(paused.Add(-time.Second)); w.searched() != first {
		t.Errorf("%d searches in the pause", w.searched()-first)
	}
	if w.pass(paused.Add(time.Second)); w.searched() != first+1 {
		t.Errorf("%d searches after the pause", w.searched()-first)
	}
}

// Who is passed over for a title is who said no in the search that just ended, and nobody else,
// for one, two and three accounts however they stand: never the one that it waits for, never
// one that was not asked, and none for what it said before. The next one that takes an add has
// the title then, in the same turn.
func TestWhoIsPassedOver(t *testing.T) {
	const (
		free = iota
		paused
		full
		notCached      // it says so before a send
		saysNo         // to an add
		failedBefore   // full, and a download of yesterday failed there
		hadItElsewhere // full, and it does not have the torrent under another item any more
		kinds
	)
	words := []string{"free", "paused", "full", "not cached", "says no", "failed before", "had it elsewhere"}
	names := []string{"one", "two", "three"}
	base, _ := execution(t)
	n := 0
	for of := 1; of <= len(names); of++ {
		sets := 1
		for range of {
			sets *= kinds
		}
		for set := range sets {
			var as []int
			for i, left := 0, set; i < of; i, left = i+1, left/kinds {
				as = append(as, left%kinds)
			}
			if n++; n%5 != 0 && of == 3 && fewer(base.Store) {
				continue
			}
			var name []string
			for _, a := range as {
				name = append(name, words[a])
			}
			t.Run(strings.Join(name, ", "), func(t *testing.T) {
				w := newWaiters(t, 1, names[:of]...)
				ends := map[string]time.Time{}
				var before []keep.Attempt
				var first time.Time
				for i, a := range as {
					id := names[i]
					old := keep.Attempt{ReleaseID: "x", Content: fmt.Sprintf("%040x", 7+i), Outcome: "failed", Account: id + " user"}
					switch a {
					case paused:
						ends[id] = w.now.Add(time.Duration(5+i) * time.Minute)
					case notCached:
						w.answer[id] = says(false, core.ErrNotCached)
					case saysNo:
						w.answer[id] = says(true, core.ErrNotCached)
					case failedBefore:
						before = append(before, old)
					case hadItElsewhere:
						old.No, old.Until = keep.NoThere, w.now.Add(-18*time.Hour).UnixMilli()
						before = append(before, old)
					}
					if a == full || a == failedBefore || a == hadItElsewhere {
						ends[id] = w.now.Add(time.Duration(5+i) * time.Hour)
						w.known(id, ends[id])
					}
					if at := ends[id]; !at.IsZero() {
						first = sooner(first, at)
					}
				}
				if before != nil {
					must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET attempts=? WHERE id=?`, string(must(json.Marshal(before))), w.jobs[0]))
				}
				var took []string
				add := w.Add
				w.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
					return max(0, ends[id].Sub(w.now))
				}
				w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					if ends[id].After(w.now) {
						return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(ends[id], core.ErrWaitingForSlot)
					}
					r, err := add(ctx, id, q)
					if r.Sent && err == nil {
						took = append(took, id)
					}
					return r, err
				}
				w.turns()
				j := must(w.Store.Job(t.Context(), w.jobs[0]))
				if first.IsZero() || len(took) != 0 {
					if j.InLine() || len(took) == 0 != !slices.Contains(as, free) {
						t.Errorf("%v took it: %+v", took, j)
					}
					return
				}
				if !j.InLine() || ends[strings.TrimSuffix(j.WaitAccountFP, " user")].IsZero() {
					t.Fatalf("it is not in line for one that has no room now: %+v", j)
				}
				for i, a := range as {
					said := (a == notCached || a == saysNo) && slices.Contains(w.asked, names[i])
					if got := keep.Skips(j.WaitSkip, names[i]+" user"); got != said {
						t.Errorf("%s (%s) is passed over: %t, it said no: %t", names[i], words[a], got, said)
					}
				}
				if keep.Answered(j.WaitSkip) != (len(w.sent) != 0) {
					t.Errorf("%q, sent %v", j.WaitSkip, w.sent)
				}
				searches := w.searched()
				w.now = first.Add(-time.Second)
				if w.turns(); w.searched() != searches {
					t.Errorf("%d searches while nobody has room", w.searched()-searches)
				}
				w.now = first
				if w.turns(); len(took) != 1 || w.searched() != searches+1 {
					t.Errorf("%v took it, %d searches: %+v", took, w.searched()-searches, must(w.Store.Job(t.Context(), w.jobs[0])))
				}
			})
		}
	}
}

// While no account takes adds the line stands, and nobody searches, not on the title's day
// either. Once one takes them again the first in line goes.
func TestTheLineWithoutAccounts(t *testing.T) {
	for name, set := range map[string]func(w *waiters, off bool){
		"unread":        func(w *waiters, off bool) { w.left = map[string]bool{"one": off, "two": off} },
		"take none":     func(w *waiters, off bool) { w.noAdds["one"], w.noAdds["two"] = off, off },
		"disconnected":  func(w *waiters, off bool) { w.order = map[bool][]string{false: {"one", "two"}}[off] },
		"one of a kind": func(w *waiters, off bool) { w.left, w.noAdds["two"] = map[string]bool{"one": off}, off },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaiters(t, 3, "one", "two")
			free := map[string]int{}
			sent := w.places(free)
			w.turns()
			set(w, true)
			free["one"] = 1
			if in := w.turns(); in <= 0 || in > lineLook {
				t.Errorf("looks again in %s", in)
			}
			if w.pass(executionTime.Add(50 * time.Hour)); w.searched() != 0 || len(*sent) != 0 {
				t.Errorf("%d searches, sent %v", w.searched(), *sent)
			}
			set(w, false)
			if w.turns(); fmt.Sprint(*sent) != "[one 0]" || w.searched() != 1 {
				t.Errorf("%d searches, sent %v", w.searched(), *sent)
			}
		})
	}
}

// The line does not go by the job that the pass had before: one that puts a copy back on one
// account does not make the others look free.
func TestTheLineAfterAnotherJob(t *testing.T) {
	w := newWaiters(t, 2, "one", "two")
	w.known("one", w.now.Add(5*time.Hour))
	w.known("two", w.now.Add(6*time.Hour))
	w.turns()
	p := w.newPass()
	p.repairs, p.repair, p.up, p.job, p.now = true, Resume{Account: "one user"}, &upgrading{}, keep.Job{Kind: keep.JobPutBack}, w.now.Add(-9*time.Hour)
	if j, ok, in, err := p.Line(t.Context(), 0, nil); err != nil || ok || in <= 0 || in > lineLook {
		t.Errorf("%+v %t in %s, %v", j, ok, in, err)
	}
}

// The row says in short what a title needs, and its search goes by more. Whatever that is and
// however the two differ, a title searches once an hour, and an account
// that comes free has it within the hour. Here is one that takes an add as far as is known, and
// takes nothing for the title, for a day.
func TestTurnsForNothing(t *testing.T) {
	var noDownload, hasIt error
	for _, err := range debrid.KeepPreSendErrors() {
		if debrid.KeepNeedsDownload(err) {
			noDownload = err
		} else if debrid.KeepPreSendOf(err) == debrid.KeepPreSendHeld {
			hasIt = err
		}
	}
	const day = 24 * time.Hour
	fullFor := func(w *waiters, id string, d time.Duration) { w.known(id, w.now.Add(d)) }
	const twice, once = 48, 25                                      // searches in a day at most: by the bound (runner.Vain), and where the row says it at once. An account that cannot be read is asked every half an hour as ever
	pausedFor := func(w *waiters, id string, spell time.Duration) { // it has always just begun another pause of that length
		w.answer[id] = func() (bool, error) { return false, until(w.now.Add(spell), core.ErrWaitingForSlot) }
	}
	for _, tc := range []struct {
		name string
		most int
		set  func(w *waiters)
	}{
		{"it says that it takes one, and does not", once, func(w *waiters) {
			fullFor(w, "two", 2*day)
			w.answer["one"] = func() (bool, error) { return false, until(w.now.Add(time.Minute), core.ErrWaitingForSlot) }
		}},
		{"it takes no download, and the other is full", once, func(w *waiters) {
			fullFor(w, "two", 2*day)
			w.answer["one"] = func() (bool, error) { return false, until(w.now.Add(time.Hour), noDownload) }
		}},
		{"it takes no download, and the other is paused", once, func(w *waiters) {
			w.answer["one"] = func() (bool, error) { return false, until(w.now.Add(time.Hour), noDownload) }
			w.answer["two"] = func() (bool, error) { return false, until(w.now.Add(30*time.Minute), core.ErrWaitingForSlot) }
		}},
		{"a no, and another title's add on an unread account", 72, func(w *waiters) {
			fullFor(w, "two", 2*day)
			w.order, w.left = append(w.order, "three"), map[string]bool{"three": true}
			w.adds("three", w.first("open"))
			w.answer["one"] = says(false, core.ErrNotCached)
		}},
		{"it has one release for an hour, and says so each time", once, func(w *waiters) {
			fullFor(w, "two", 2*day)
			w.first("there")
			w.answer["one"] = func() (bool, error) {
				if len(w.asked)%2 == 1 {
					return false, until(w.now.Add(time.Hour), hasIt)
				}
				return false, core.ErrNotCached
			}
		}},
		{"it stops in the middle", once, func(w *waiters) {
			w.first("other")
			w.answer["one"] = says(false, core.ErrNotCached)
			w.answer["two"] = func() (bool, error) { return false, until(w.now.Add(10*time.Minute), core.ErrWaitingForSlot) }
		}},
		{"it says so by its own rule, longer each time", twice, func(w *waiters) { // as debrid.Service.noteTurned has it
			fullFor(w, "two", 2*day)
			w.answer["one"] = func() (bool, error) { return false, until(w.now.Add(time.Second), core.ErrWaitingForSlot) }
			w.AddIn = nil
			w.Sources = remembers(w.Sources)
		}},
		{"two pause in turn", twice, func(w *waiters) {
			pausedFor(w, "one", time.Minute)
			pausedFor(w, "two", time.Minute)
			w.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
				if (w.now.Sub(executionTime)/time.Minute%2 == 0) == (id == "one") {
					return time.Minute
				}
				return 0
			}
		}},
		{"a no, and two that put off their pauses", 2, func(w *waiters) {
			w.order = append(w.order, "three")
			w.answer["one"] = says(false, core.ErrNotCached)
			w.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
				return map[string]time.Duration{"two": 2 * time.Minute, "three": 3 * time.Minute}[id]
			}
			pausedFor(w, "two", 2*time.Minute)
			pausedFor(w, "three", 3*time.Minute)
		}},
		{"it spaces its adds by seconds", twice, func(w *waiters) {
			fullFor(w, "two", 2*day)
			w.answer["one"] = func() (bool, error) {
				defer func() { w.now = w.now.Add(3 * time.Second) }() // the walk takes longer than that
				return false, until(w.now.Add(2*time.Second), core.ErrWaitingForSlot)
			}
		}},
		{"it is told only when the add may leave", twice, func(w *waiters) { // the step ends with a settlement
			fullFor(w, "two", 2*day)
			add := w.Add
			w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if w.answer["one"] == nil {
					return add(ctx, id, q)
				}
				check(w.T, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}))
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(w.now.Add(time.Minute), core.ErrWaitingForSlot)
			}
			pausedFor(w, "one", time.Minute)
		}},
	} {
		for _, rank := range []int{0, 1} { // a person's title, and one of a list
			t.Run(fmt.Sprintf("%s %d", tc.name, rank), func(t *testing.T) {
				w := newWaiters(t, 1, "one", "two")
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET rank=? WHERE id=?`, rank, w.jobs[0]))
				w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration { return 0 }
				tc.set(w)
				w.pass(executionTime.Add(day - time.Second))
				j := must(w.Store.Job(t.Context(), w.jobs[0]))
				t.Logf("%d searches", w.searched())
				if n := w.searched(); n > tc.most || len(w.sent) != 0 {
					t.Errorf("%d searches in a day, sent %v: %+v", n, w.sent, j)
				}
				if j.WaitUntil.After(w.now.Add(day)) || !j.InLine() && j.WaitUntil.After(w.now.Add(time.Hour)) {
					t.Errorf("after %s it waits until %s: %+v", w.now.Sub(executionTime), j.WaitUntil, j)
				}
				w.answer["one"] = nil
				for end := w.now.Add(time.Hour + 5*time.Minute); len(w.sent) == 0 && w.now.Before(end); w.now = w.now.Add(time.Minute) {
					w.turns()
				}
				if !slices.Contains(w.sent, "one") {
					t.Errorf("the free one did not have it within the hour: %+v", must(w.Store.Job(t.Context(), w.jobs[0])))
				}
			})
		}
	}
}

// first has a search find another release before the one of the title, and returns its torrent.
func (w *waiters) first(id string) string {
	hash, find := fmt.Sprintf("%040x", 99), w.Search
	w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
		out, err := find(ctx, title, as)
		rel := out[0]
		rel.ID, rel.InfoHash = id, hash
		return append([]core.Release{rel}, out...), err
	}
	return hash
}

// adds has the add of a torrent for another title open on the account.
func (w *waiters) adds(id, hash string) {
	w.Helper()
	ctx := w.Context()
	k := must(w.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(900), Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"}))
	j := must(w.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "b"}))
	j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "node", w.now.Add(1000*time.Hour)
	j = must(w.Store.UpdateJob(ctx, j))
	d := rcDispatch(nil)
	d.JobID, d.KeepID, d.TitleKey, d.Node, d.Purpose = j.ID, k.ID, j.TitleKey, "node", "keep-new"
	d.ProviderID, d.AccountFP, d.CredentialFP, d.ContentKey = id, id+" user", id+" cred", hash
	must(w.Store.BeginDispatch(ctx, d))
}

// A list and an import begin no title while no account takes adds, and look again soon.
func TestTakesWithoutAccounts(t *testing.T) {
	w := newWaiters(t, 0, "one", "two")
	for _, left := range []bool{false, true} {
		w.left = map[string]bool{"one": left, "two": left}
		at, _, err := w.Takes(true)(t.Context(), w.now)
		if check(t, err); left != at.Equal(w.now.Add(time.Minute)) || !left && !at.IsZero() {
			t.Errorf("unread %t: at %s", left, at)
		}
	}
}

// What the line has just handed out does not ask it again, for people and for lists, also if
// the other line was asked in between.
func TestHandedOut(t *testing.T) {
	w := newWaiters(t, 2, "one")
	free := map[string]int{}
	w.places(free)
	w.turns()
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET rank=1 WHERE id=?`, w.jobs[1]))
	free["one"] = 1
	p := w.newPass()
	for rank, id := range w.jobs {
		if j, ok, _, err := p.Line(t.Context(), rank, nil); err != nil || !ok || j.ID != id {
			t.Fatalf("rank %d: %+v, %v", rank, j, err)
		}
	}
	if p.handed != [2]int64{w.jobs[0], w.jobs[1]} {
		t.Errorf("%v", p.handed)
	}
}

// An account whose pause ends while the title searches is worth another turn: the title stands
// in line and has it in the next pass. One that took adds all the time and sent nothing is not.
func TestFreeOnlySinceTheSearch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accounts []string
		paused   time.Duration // the last account, from the start
		out      bool
	}{
		{"one account, free since", []string{"two"}, 20 * time.Second, false},
		{"another one said no", []string{"one", "two"}, 20 * time.Second, false},
		{"free before and after, and paused for a moment", []string{"two"}, -1, false},
		{"free all the time", []string{"two"}, 0, true},
		{"and another one said no", []string{"one", "two"}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, 1, tc.accounts...)
			w.answer["one"] = says(false, core.ErrNotCached)
			ends := w.now.Add(tc.paused)
			w.answer["two"] = func() (bool, error) { // it says so, and the walk goes on for a while
				defer func() { w.now = w.now.Add(30 * time.Second) }()
				if tc.paused < 0 {
					return false, until(w.now.Add(3*time.Second), core.ErrWaitingForSlot)
				}
				return false, until(w.now.Add(time.Minute), core.ErrWaitingForSlot)
			}
			searching := false
			w.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
				if id == "two" && searching {
					return max(0, ends.Sub(w.now))
				}
				return 0
			}
			find := w.Search
			w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
				searching = true // the pause begins with the search
				return find(ctx, title, as)
			}
			j := must(w.Store.Job(t.Context(), w.jobs[0]))
			j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "node", w.now.Add(time.Hour)
			j = must(w.Store.UpdateJob(t.Context(), j))
			r := w.NewPass().Run(t.Context(), j)
			if r.WaitAccountFP != "two user" || r.WaitNeed == "" || r.StepsOut != tc.out {
				t.Fatalf("it steps out: %t, %+v", r.StepsOut, r)
			}
			j = must(w.Store.Advance(t.Context(), j, "node", 0, func(_ *keep.Store, j keep.Job, now time.Time, _ bool) (keep.Job, error) {
				return runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now)
			}))
			if j.InLine() == tc.out || tc.out && !j.WaitUntil.Equal(w.now.Add(time.Hour)) {
				t.Errorf("%+v", j)
			}
			if _, ok, _, err := w.newPass().Line(t.Context(), 0, nil); err != nil || ok == tc.out {
				t.Errorf("the line hands it out: %t, %v", ok, err)
			}
		})
	}
}

// The first account that is paused for a few minutes is waited for, also while a later one takes
// adds, until an account has answered an add of the title. A no before a send is no such answer.
// So the third one is not lost when it frees first: it has the title if the pause of the second
// becomes longer than the 15 minutes (whoseTurn).
func TestThirdAccountFreesFirst(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sent  bool // the first account's no is to an add
		taker string
		after time.Duration
	}{
		{"a no before a send", false, "two", 10 * time.Minute},
		{"a no to an add", true, "three", 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, 1, "one", "two", "three")
			w.answer["one"] = says(tc.sent, core.ErrNotCached)
			ends := map[string]time.Time{"two": w.now.Add(10 * time.Minute), "three": w.now.Add(5 * time.Minute)}
			for id, at := range ends {
				w.answer[id] = func() (bool, error) {
					if at.After(w.now) {
						return false, until(at, core.ErrWaitingForSlot)
					}
					return true, nil
				}
			}
			w.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
				return max(0, ends[id].Sub(w.now))
			}
			w.turns()
			// After a no to an add the release waits for two accounts, and the title has the earlier time.
			if j := must(w.Store.Job(t.Context(), w.jobs[0])); j.InLine() == tc.sent || !tc.sent && j.WaitSkip != "one user" {
				t.Fatalf("%+v", j)
			}
			w.sent = nil
			for ; len(w.sent) == 0 && w.now.Before(executionTime.Add(20*time.Minute)); w.turns() {
				w.now = w.now.Add(time.Minute)
			}
			if after := w.now.Sub(executionTime); !slices.Equal(w.sent, []string{tc.taker}) || after != tc.after {
				t.Errorf("%v took it after %s, want %s after %s", w.sent, after, tc.taker, tc.after)
			}
		})
	}
}

// An account is passed over for its no to all releases that were tried, and not if it only has
// to wait for one of them.
func TestSkippedForAllReleases(t *testing.T) {
	no, sentNo, waits := says(false, core.ErrNotCached), says(true, core.ErrNotCached), func() (bool, error) {
		return false, until(executionTime.Add(time.Hour), core.ErrWaitingForSlot)
	}
	for _, tc := range []struct {
		name          string
		first, second func() (bool, error)
		skip          string
	}{
		{"no to both", no, no, "one user"},
		{"no to both, one an add", sentNo, no, "!one user"},
		{"no to the first alone", sentNo, waits, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiters(t, 1, "one", "two")
			w.known("two", w.now.Add(5*time.Hour))
			hash, paused := w.first("first"), false
			add := w.Add
			w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if w.answer["one"] = tc.second; q.Release.InfoHash == hash {
					w.answer["one"] = tc.first
				}
				r, err := add(ctx, id, q)
				paused = paused || errors.Is(err, core.ErrWaitingForSlot)
				return r, err
			}
			w.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
				if id == "one" && paused {
					return max(0, executionTime.Add(time.Hour).Sub(w.now))
				}
				return 0
			}
			w.turns()
			if j := must(w.Store.Job(t.Context(), w.jobs[0])); !j.InLine() || j.WaitSkip != tc.skip || len(w.asked) != 2 {
				t.Errorf("asked %v, want %q: %+v", w.asked, tc.skip, j)
			}
		})
	}
}

// What the title waits for beside the accounts has the first time that is known, also if one of
// them has none; and the pauses count only for a title that is not in line.
func TestWhatEndsFirst(t *testing.T) {
	at := func(h int) time.Time { return executionTime.Add(time.Duration(h) * time.Hour) }
	a := func(id string) debrid.KeepInventory { return debrid.KeepInventory{Fingerprint: id} }
	var w walk
	w.heard([]accountStand{{a: a("one"), is: holdsIt, until: at(5)}, {a: a("two"), is: keptOut}, {a: a("three"), is: isPaused, until: at(2)}})
	w.heard([]accountStand{{a: a("one"), is: hasIt, until: at(3)}, {a: a("two"), is: keptOut}, {a: a("three"), is: isPaused}})
	if !w.ends.Equal(at(3)) || !w.endOf("one").Equal(at(2)) || !w.endOf("three").Equal(at(3)) {
		t.Errorf("%s, %s, %s", w.ends, w.endOf("one"), w.endOf("three"))
	}
}

// An account is asked what it takes only for a title that is in line, by rank and need: the
// question can cost it a count of its downloads.
func TestNobodyInLineAsksNothing(t *testing.T) {
	w := newWaiters(t, 0, "one")
	var asked []debrid.KeepNeed
	w.AddIn = func(_ context.Context, _ string, need debrid.KeepNeed) time.Duration {
		asked = append(asked, need)
		return time.Minute
	}
	line := func() int {
		asked = nil
		for rank := range 2 {
			if _, ok, _, err := w.NewPass().(runner.Liner).Line(t.Context(), rank, nil); ok || err != nil {
				t.Error(ok, err)
			}
		}
		return len(asked)
	}
	if n := line(); n != 0 {
		t.Errorf("%d questions for nobody: %+v", n, asked)
	}
	k := must(w.Store.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(100), Profile: "HD"}, keep.Reason{Reason: keep.ReasonOwner, Source: "1"}))
	w.jobs = []int64{must(w.Store.AddJob(t.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "b"})).ID}
	w.ofAList()
	w.turns()
	if n := line(); n != 1 || !asked[0].Unattended {
		t.Errorf("%d questions for one title: %+v", n, asked)
	}
}

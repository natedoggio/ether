package match

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A title that waits for an account names it from the first minute on, whatever the account
// says and whether it says so at once or a minute at a time, so that an edit wakes it. It is
// flagged a day after that, once the wait is longer than waitedFor.
func TestWaitNamesItsAccount(t *testing.T) {
	for _, why := range []error{core.ErrWaitingForSlot, core.ErrDebridThrottled, core.ErrDebridAddPaced, core.ErrSourceUnavailable} {
		for name, ahead := range map[string]time.Duration{"for an hour": time.Hour, "a minute at a time": time.Minute} {
			t.Run(why.Error()+" "+name, func(t *testing.T) {
				w := newWaiters(t, 3, "one")
				ends := time.Time{}
				w.answer["one"] = func() (bool, error) {
					if ends = w.now.Add(ahead); ahead == time.Hour {
						ends = w.now.Truncate(time.Hour).Add(time.Hour)
					}
					return false, until(ends, why)
				}
				w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration {
					if ends.After(w.now) {
						return ends.Sub(w.now)
					}
					return 0
				}
				named := func(flagged bool) {
					t.Helper()
					for i, id := range w.jobs {
						if j := must(w.Store.Job(t.Context(), id)); j.WaitAccountFP != "one user" || j.FlagAt.IsZero() == flagged || flagged && !j.FlagAt.Equal(j.WaitingSince.Add(24*time.Hour)) {
							t.Errorf("film %d: %+v", i, j)
						}
					}
				}
				start := w.now
				if w.turns(); ahead == time.Minute {
					w.pass(start.Add(waitedFor - 2*time.Minute))
					named(true)
				}
				w.pass(start.Add(waitedFor + 35*time.Minute)) // by then each has looked again
				named(true)
				if n := must(w.Store.SearchesEdited(t.Context())); n != 3 {
					t.Errorf("%d titles were woken", n)
				}
				w.turns()
				w.pass(start.Add(26 * time.Hour))
				for i, id := range w.jobs {
					if j := must(w.Store.Job(t.Context(), id)); j.Outcome != keep.JobWaitedTooLong {
						t.Errorf("film %d is not flagged: %+v", i, j)
					}
				}
			})
		}
	}
}

// A title of a list for which there was nothing keeps its growing wait while the account
// takes no add just when it looks.
func TestNothingFoundKeepsItsWait(t *testing.T) {
	look := func(paced bool) int {
		w, n, looks, until := newWaiters(t, 1, "one"), 0, 0, time.Time{}
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_reasons SET reason=?`, keep.ReasonList))
		w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { n++; return nil, nil }
		w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration {
			if n > looks { // the first look after each search
				looks, until = n, w.now.Add(30*time.Second)
			}
			if paced && until.After(w.now) {
				return until.Sub(w.now)
			}
			return 0
		}
		w.turns()
		w.pass(w.now.Add(10 * 24 * time.Hour))
		return n
	}
	if a, b := look(false), look(true); a != b {
		t.Errorf("%d searches in ten days, and %d beside an account with a pace", a, b)
	}
}

// Who takes an add of a title is one rule, before its search and after it: the first of the
// accounts, in the owner's order, if it takes one within waitedFor of the start of the wait,
// else the first that takes one now, else the one that does first. An account that said no is
// asked for nothing while the title waits for another one.
func TestWhoTakes(t *testing.T) {
	const now, minute, hour, full = 0, time.Minute, time.Hour, -time.Hour // full: for an hour
	for _, tc := range []struct {
		name     string
		accounts []time.Duration // until when each takes nothing
		since    time.Duration   // how long the title has waited; negative: it does not wait yet
		no       string          // the account that said no to it
		upgrade  bool
		want     string // the account, and until when it takes none
		at       time.Duration
	}{
		{"free", []time.Duration{now, now}, -1, "", false, "one", now},
		{"the first is soon", []time.Duration{minute, now}, -1, "", false, "one", minute},
		{"soon again and again", []time.Duration{minute, now}, 15 * time.Minute, "", false, "two", now},
		{"for an upgrade", []time.Duration{minute, now}, -1, "", true, "two", now},
		{"the first is late", []time.Duration{hour, now}, -1, "", false, "two", now},
		{"full", []time.Duration{full, now}, -1, "", false, "two", now},
		{"full, and the other is soon", []time.Duration{full, minute}, -1, "", false, "two", minute},
		{"both late", []time.Duration{2 * hour, hour}, -1, "", false, "two", hour},
		{"both alike", []time.Duration{hour, full}, -1, "", false, "one", hour},
		{"the free one said no", []time.Duration{now, full, 2 * hour}, minute, "one", false, "two", hour},
		{"the last one said no", []time.Duration{2 * hour, hour, now}, minute, "three", false, "two", hour},
		{"nobody", nil, -1, "", false, "", now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := []string{"one", "two", "three"}[:len(tc.accounts)]
			s, j := execution(t)
			h := newHousehold(t, &s, names...)
			for i, of := range tc.accounts {
				if of == full {
					h.known(names[i], h.now.Add(hour))
				}
			}
			s.AddIn = func(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
				if d := tc.accounts[map[string]int{"one": 0, "two": 1, "three": 2}[id]]; d > 0 {
					return d
				}
				return 0
			}
			if tc.since >= 0 {
				j.Outcome, j.WaitAccountFP, j.WaitNeed, j.WaitingSince = keep.JobWaiting, "two user", keep.NeedAdd, h.now.Add(-tc.since)
			}
			skip := ""
			if tc.no != "" {
				skip = keep.SkipOf(map[string]bool{tc.no + " user": true})
				j.Attempts = []keep.Attempt{{ReleaseID: "x", Outcome: "failed", Account: tc.no + " user", Counted: true, No: keep.NoUncached, Until: h.now.Add(keep.HeldFor).UnixMilli()}}
			}
			p := s.newPass()
			if p.job, p.now = j, h.now; tc.upgrade {
				p.up = &upgrading{}
			}
			check(t, p.load(t.Context(), p.now))
			at, ok, err := p.whoTakes(t.Context(), debrid.KeepNeed{}, skip, p.waitsSince())
			check(t, err)
			if ok != (tc.want != "") || at.a.ProviderID != tc.want || !(tc.at == now && at.until.IsZero() || at.until.Equal(h.now.Add(tc.at))) {
				t.Errorf("%v %q at %s", ok, at.a.ProviderID, at.until)
			}
			if tc.upgrade {
				return
			}
			// The line goes by the same rule.
			if got := serves(must(p.ready(t.Context(), debrid.KeepNeed{}, p.now)), skip, p.waitsSince()); got != (ok && at.is == isFree) {
				t.Errorf("in line: %t", got)
			}
		})
	}
}

// What the accounts are asked for: a title of a list may have to be downloaded, what is known
// not to be cached has to be, and only what nobody waits for leaves a place to people.
func TestWhatATitleNeeds(t *testing.T) {
	for _, tc := range []struct {
		list      bool
		waits     string
		downloads bool
		want      debrid.KeepNeed
	}{
		{false, "", true, debrid.KeepNeed{}},
		{true, "", true, debrid.KeepNeed{MayDownload: true, Unattended: true}},
		{true, "", false, debrid.KeepNeed{Unattended: true}},
		{false, keep.NeedDownload, true, debrid.KeepNeed{Download: true}},
		{true, keep.NeedDownload, true, debrid.KeepNeed{Download: true, MayDownload: true, Unattended: true}},
	} {
		w := newWaiters(t, 1, "one")
		if tc.list {
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_reasons SET reason=?`, keep.ReasonList))
		}
		if tc.waits != "" {
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET outcome='waiting',wait_account_fp='one user',wait_need=? WHERE id=?`, tc.waits, w.jobs[0]))
		}
		var got []debrid.KeepNeed
		w.Download = func() bool { return tc.downloads }
		w.AddIn = func(_ context.Context, _ string, need debrid.KeepNeed) time.Duration {
			got = append(got, need)
			return time.Hour
		}
		if w.turns(); len(got) == 0 || got[0] != tc.want || len(w.searches) != 0 {
			t.Errorf("%+v: asked for %+v, %d searches", tc, got, len(w.searches))
		}
	}
}

// Three accounts, of which the first says no and the others are full for a day: the title
// searches when one of them may have room, and not because the first is free.
func TestOneSaysNoAndTheOthersAreFull(t *testing.T) {
	w := newWaiters(t, 4, "one", "two", "three")
	w.answer["one"] = says(true, core.ErrNotCached)
	w.known("two", w.now.Add(24*time.Hour))
	w.known("three", w.now.Add(25*time.Hour))
	w.pass(executionTime.Add(24*time.Hour - time.Minute))
	for i, id := range w.jobs {
		j := must(w.Store.Job(t.Context(), id))
		if n := w.searches[core.MovieKey(int64(100+i))]; n > 2 || j.WaitAccountFP != "two user" || !j.WaitingSince.Equal(executionTime) || j.FlagAt.IsZero() {
			t.Errorf("film %d: %d searches, %+v", i, n, j)
		}
	}
	w.pass(executionTime.Add(24*time.Hour + time.Minute))
	for _, id := range w.jobs {
		w.took(must(w.Store.Job(t.Context(), id)), "two")
	}
}

// An older server that leads for a while writes what it knows, and leaves what the title
// needed: that says nothing once the job does not wait for an account.
func TestNeedThatAnOlderServerLeft(t *testing.T) {
	for _, tc := range []struct {
		set      string
		searches int
	}{
		{`outcome='waiting'`, 1}, // for a source
		{`outcome='no-release'`, 1},
		{`outcome='waiting',wait_account_fp='two user'`, 1}, // it looks by itself, and finds out who said no
	} {
		w := newWaiters(t, 1, "one", "two")
		w.known("two", w.now.Add(time.Hour))
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',wait_need='add',attempts=?,`+tc.set+` WHERE id=?`,
			`[{"release_id":"x","outcome":"failed","account":"one user","counted":true,"no":"not-cached"}]`, w.jobs[0]))
		if w.turns(); w.searches[core.MovieKey(100)] != tc.searches {
			t.Errorf("%s: %d searches, want %d", tc.set, w.searches[core.MovieKey(100)], tc.searches)
		}
	}
}

// Forty titles of a person wait for an account that takes one every second. Each place
// costs a few looks, and not one of every title that waits, and they go in their order.
func TestALineIsServed(t *testing.T) {
	const films = 40
	w := newWaiters(t, films, "one")
	var paced time.Time
	looks := 0
	w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration {
		looks++
		return max(0, paced.Sub(w.now))
	}
	var order []string // of the torrents, that are numbered as the films
	add := w.Add
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if paced.After(w.now) {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(paced, core.ErrWaitingForSlot)
		}
		r, err := add(ctx, id, q)
		if r.Sent {
			paced = w.now.Add(time.Second)
			order = append(order, q.Release.InfoHash)
		}
		return r, err
	}
	w.pass(executionTime.Add(films*time.Second + time.Second))
	for i, id := range w.jobs {
		j := must(w.Store.Job(t.Context(), id))
		if n := w.searches[core.MovieKey(int64(100+i))]; n != 1 {
			t.Errorf("film %d: %d searches, %+v", i, n, j)
		}
		w.took(j, "one")
	}
	if len(order) != films || !slices.IsSorted(order) || looks > 16*films {
		t.Errorf("%d adds after %d looks: %v", len(order), looks, order)
	}
}

// A title that one account said no to, while another one has no room for days, searches once a
// day: the first may take a release that has come since.
func TestANoHoldsForADay(t *testing.T) {
	const days = 3
	w := newWaiters(t, 2, "one", "two")
	w.answer["one"] = says(true, core.ErrNotCached)
	w.known("two", w.now.Add(30*24*time.Hour))
	w.turns()
	first := w.searches[core.MovieKey(100)]
	for day := range days {
		w.pass(executionTime.Add(time.Duration(day+1)*24*time.Hour + time.Minute))
		for i := range w.jobs {
			if n := w.searches[core.MovieKey(int64(100+i))] - first; n != day+1 {
				t.Errorf("film %d, day %d: %d more searches", i, day+1, n)
			}
		}
	}
}

// An add that has its record and is not sent, as the account can take none after all, says
// that the title waits for that account alone only if nothing else may have something for it.
func TestNeedAfterAnAddThatWasNotSent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accounts []string
		nzb      bool
		need     string
	}{
		{"nothing else", []string{"one"}, false, keep.NeedAdd},
		{"another account is free", []string{"one", "two"}, false, ""},
		{"an NZB", []string{"one"}, true, ""},
	} {
		s, j := execution(t)
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
		if tc.nzb {
			usenet(t, &s, map[string]upload{"a": {verdict: core.CopyMissing}})
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return append(rankedRows(1), nzbRow("a", 720)), nil
			}
		}
		h := newHousehold(t, &s, tc.accounts...)
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}))
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(h.now.Add(time.Hour), core.ErrWaitingForSlot)
		}
		r := s.NewPass().Run(t.Context(), j)
		if r.Settle == nil || r.WaitAccountFP != "one user" || r.WaitNeed != tc.need {
			t.Errorf("%s: need %q of %q, %+v", tc.name, r.WaitNeed, r.WaitAccountFP, r)
		}
	}
}

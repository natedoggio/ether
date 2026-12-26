package match

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// How the other two accounts of TestAfterANo stand to every release.
const (
	freeOne   = iota
	noOne     // says no to an add as well
	fullOne   // has no room, for as long as the test goes
	lapsedOne // its login is refused
	unreadOne // does not say before an add whether it can take one
	pausedOne
	otherOnes
)

var otherWords = []string{"free", "says no", "full", "lapsed", "unread", "paused"}

func (h *household) stands(id string, as int) {
	switch as {
	case noOne:
		h.answer[id] = says(true, core.ErrNotCached)
	case fullOne:
		h.known(id, h.now.Add(fullFor))
		h.answer[id] = says(true, core.ErrDownloadLimit)
	case lapsedOne:
		if h.left == nil {
			h.left = map[string]bool{}
		}
		h.left[id] = true
	case unreadOne:
		h.answer[id] = says(false, core.ErrDebridAuth)
	case pausedOne:
		h.answer[id] = func() (bool, error) { return false, until(h.now.Add(fullFor), core.ErrDownloadPaused) }
	}
}

// How an account of TestAddsOverTime stands to the releases, and what becomes of that.
type standing struct {
	name  string
	until time.Duration // it is free from then on; zero: it stays as it is
	set   func(h *household, id string, end time.Time)
}

var standings = []standing{
	{name: "free", set: func(*household, string, time.Time) {}},
	{name: "says no", set: func(h *household, id string, _ time.Time) { h.stands(id, noOne) }},
	{name: "full", set: func(h *household, id string, _ time.Time) { h.stands(id, fullOne) }},
	{name: "full for a day", until: 24 * time.Hour, set: func(h *household, id string, _ time.Time) { h.stands(id, fullOne) }},
	{name: "lapsed", set: func(h *household, id string, _ time.Time) { h.stands(id, lapsedOne) }},
	{name: "lapsed for three hours", until: 3 * time.Hour, set: func(h *household, id string, _ time.Time) { h.stands(id, lapsedOne) }},
	{name: "unread", set: func(h *household, id string, _ time.Time) { h.stands(id, unreadOne) }},
	{name: "paused", set: func(h *household, id string, _ time.Time) { h.stands(id, pausedOne) }},
	{name: "paused for three hours", until: 3 * time.Hour, set: func(h *household, id string, end time.Time) {
		h.answer[id] = func() (bool, error) { return false, until(end, core.ErrDownloadPaused) }
	}},
}

// A title over time, with three accounts in every order and in each way to stand to its
// eleven releases, until its job has ended, has a copy on its way, or nine days are over.
// Whatever comes in between, no account says no to the same release twice, ten releases
// are the most, no add stays open, and an account that can take one is asked.
//
// Every seventh row is enough for fewer: in those each way to stand comes up on each
// account, and both before and after one that says no. That is checked, for a new way
// to stand can need another number.
func TestAddsOverTime(t *testing.T) {
	const releases = keep.FirstTries + 1
	base, first := execution(t)
	base.Usenet = nil
	base.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return rankedRows(releases), nil
	}
	beside := base // an NZB that comes to nothing
	usenet(t, &beside, map[string]upload{"a": {verdict: core.CopyMissing}})
	beside.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return append(rankedRows(releases), nzbRow("a", 720)), nil
	}
	has := heldError(t)
	standings := append(slices.Clone(standings), standing{name: "has it", set: func(h *household, id string, _ time.Time) { h.answer[id] = says(true, has) }})
	noes := []error{core.ErrNotCached, debrid.ErrAddRefused, debrid.ErrBlockedHash}
	k, came := len(standings), map[string]bool{}
	defer func() {
		for _, a := range standings {
			for _, how := range []string{a.name + " on 0", a.name + " on 1", a.name + " on 2", "before a no " + a.name, "after a no " + a.name} {
				if !came[how] {
					t.Errorf("no row has %q", how)
				}
			}
		}
	}()
	for n := range 2 * k * k * k {
		as, pick := []standing{standings[n%k], standings[n/k%k], standings[n/k/k%k]}, n >= k*k*k
		no := noes[(n+n/k+n/k/k)%len(noes)]
		if !slices.ContainsFunc(as, func(a standing) bool { return a.name == "says no" || a.name == "has it" }) {
			continue
		}
		if n%(k*k*k)%7 != 0 && fewer(base.Store) {
			continue
		}
		for i, a := range as {
			came[fmt.Sprint(a.name, " on ", i)] = true
			for _, b := range as[i+1:] {
				came["before a no "+a.name] = came["before a no "+a.name] || b.name == "says no"
				came["after a no "+b.name] = came["after a no "+b.name] || a.name == "says no"
			}
		}
		nzb := !pick && n%3 == 0
		t.Run(fmt.Sprintf("%s, %s, %s, pick %t, nzb %t, %v", as[0].name, as[1].name, as[2].name, pick, nzb, debrid.KeepNoOf(no)), func(t *testing.T) {
			s, j := base, first
			if nzb {
				s = beside
			}
			if j.Reason, j.ResumeRelease = "", ""; pick {
				j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
			}
			h := newHousehold(t, &s, "one", "two", "three")
			j = h.anew(j)
			start, long := h.now, 9*24*time.Hour
			if pick {
				long = 30 * time.Hour // it waits on, and looks every half an hour
			}
			for i, a := range as {
				if a.set(h, h.order[i], start.Add(a.until)); a.name == "says no" {
					h.answer[h.order[i]] = says(true, no)
				}
			}
			s.Download = func() bool { return n%2 == 0 } // a no is one either way
			told, takes := map[string]int{}, 0
			add := s.Add
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				r, err := add(ctx, id, q)
				if r.Sent && err == nil {
					takes++
				} else if r.Sent && !errors.Is(err, core.ErrDownloadLimit) && !debrid.KeepHeld(err) {
					if told[id+" "+q.Release.ID]++; told[id+" "+q.Release.ID] == 2 {
						t.Errorf("%s says no to %s again after %s", id, q.Release.ID, h.now.Sub(start))
					}
				}
				return r, err
			}
			// A full account is asked every half an hour. That takes a step for the no of each,
			// two here at most, and one that waits.
			most := 3*int(long/activeFullFor) + 100
			for steps := 0; h.now.Sub(start) < long; steps++ {
				if steps == most {
					t.Fatalf("no end after %s: %+v", h.now.Sub(start), j)
				}
				for i, a := range as {
					if a.until != 0 && h.now.Sub(start) >= a.until {
						delete(h.left, h.order[i])
						delete(h.answer, h.order[i])
					}
				}
				ctx := t.Context()
				j = leaseJob(t, s, j)
				r := s.NewPass().Run(ctx, j)
				next := runner.Continuation(r)
				var err error
				if r.Settle != nil {
					if _, err = s.Store.SettleDispatch(ctx, keep.Settler{Node: j.OwnerNode, Owner: j}, *r.Settle, next); err == nil {
						j, err = s.Store.Job(ctx, j.ID)
					}
				} else {
					j, err = s.Store.Advance(ctx, j, j.OwnerNode, 0, func(_ *keep.Store, j keep.Job, now time.Time, _ bool) (keep.Job, error) {
						return next(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now)
					})
				}
				if err != nil {
					t.Fatalf("after %s: %v", h.now.Sub(start), err)
				}
				if j.Adds > keep.FirstTries {
					t.Fatalf("%d adds", j.Adds)
				}
				if j.Status != keep.JobParked || j.Outcome == keep.JobDownloading {
					break
				}
				at := j.WaitUntil
				if j.RetryAt.After(at) {
					at = j.RetryAt
				}
				if at.After(h.now) {
					h.now = at.Add(time.Second)
				}
			}
			free := slices.ContainsFunc(as, func(a standing) bool { return a.name == "free" })
			comes := slices.ContainsFunc(as, func(a standing) bool { return a.until != 0 })
			full := slices.ContainsFunc(as, func(a standing) bool { return a.name == "full" })
			ago, open := h.now.Sub(start), must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))
			for key := range told {
				if pick && !strings.HasSuffix(key, " r000") {
					t.Errorf("a pick sent %s", key)
				}
			}
			switch {
			case takes == 0 && !free && j.Adds == keep.FirstTries: // whoever could take it later
				if len(open) != 0 || j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted {
					t.Errorf("no try is left after %s: %+v", ago, j)
				}
			case free || comes:
				if takes != 1 || len(open) != 1 || j.Outcome != keep.JobDownloading {
					t.Errorf("no account has it after %s: %+v", ago, j)
				} else if free && ago != 0 {
					t.Errorf("the free account had to wait %s", ago)
				}
			case len(open) != 0 || takes != 0:
				t.Errorf("open %+v", open)
			case full && j.Status != keep.JobParked:
				t.Errorf("it does not wait for room: %+v", j)
			case nzb && !full && (j.Status != keep.JobParked || j.Outcome != keep.JobExhausted):
				t.Errorf("it does not wait for another NZB: %+v", j)
			case !nzb && !full && !pick && (j.Status != keep.JobFailed || ago > 7*time.Hour):
				t.Errorf("not over after %s: %+v", ago, j)
			}
		})
	}
}

// What becomes of a release after one account has said no, by the rule: the next free
// account has it at once. Else a search and a season go on with the next release, and
// a pick waits for one that is full or cannot be asked.
//
// Of the seasons, which take nearly all of the time, every fifth pair is enough for
// fewer: each way to stand comes up in those.
func TestAfterANo(t *testing.T) {
	base, first := execution(t)
	base.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(2), nil }
	for n := range otherOnes * otherOnes {
		others := []int{n % otherOnes, n / otherOnes}
		for i, no := range []error{core.ErrNotCached, debrid.ErrAddRefused, debrid.ErrBlockedHash, debrid.ErrTooLarge} {
			for _, kind := range []string{"search", "pick", "season"} {
				if kind == "season" && (i != (n+n/otherOnes)%4 || others[0] > others[1]) {
					continue // a week of one takes seconds: each answer has its share, and each pair one order
				}
				if kind == "season" && n%5 != 0 && fewer(base.Store) {
					continue
				}
				t.Run(fmt.Sprintf("%s, %v, the others %s and %s", kind, debrid.KeepNoOf(no), otherWords[others[0]], otherWords[others[1]]), func(t *testing.T) {
					if kind == "season" {
						seasonAfterANo(t, no, others)
						return
					}
					s, j := base, first
					if j.Reason, j.ResumeRelease = "", ""; kind == "pick" {
						j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					}
					h := newHousehold(t, &s, "one", "two", "three")
					j = h.anew(j)
					h.answer["one"] = says(true, no)
					for i, as := range others {
						h.stands(h.order[i+1], as)
					}
					out := h.goesOut()
					for range 12 { // all that can be done now
						if j, _ = turn(t, s, j); j.Status != keep.JobParked || goesAt(t, s, j).After(h.now) {
							break
						}
					}
					// The first release goes to one and to each other up to a free one.
					want, free := []string{"one r000"}, false
					for i, as := range others {
						if as == freeOne || as == noOne {
							want = append(want, h.order[i+1]+" r000")
						}
						if free = as == freeOne; free {
							break
						}
					}
					var got []string
					for _, a := range *out {
						got = append(got, a.account+" "+a.release)
					}
					open := slices.ContainsFunc(others, func(as int) bool { return as >= fullOne })
					if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
						t.Fatalf("sent %v, want %v first", got, want)
					}
					switch {
					case free:
						if h.took(j, h.order[slices.Index(others, freeOne)+1]); len(got) != len(want) {
							t.Errorf("sent %v", got)
						}
					case kind == "search":
						if !slices.Contains(got, "one r001") {
							t.Errorf("the next release had no turn: %v", got)
						}
					case len(got) != len(want) || (j.Status == keep.JobParked) != open:
						t.Errorf("sent %v, open %t: %+v", got, open, j)
					}
					if j.Adds != len(got) { // each add, whichever account it was for
						t.Errorf("%d adds, want %d: %+v", j.Adds, len(got), j)
					}
				})
			}
		}
	}
}

// seasonAfterANo follows a season with twelve releases for a week, and a day more: then
// each account may be asked again.
func seasonAfterANo(t *testing.T, no error, others []int) {
	const releases = 12
	w := newTurning(t, 2, 2)
	w.Download = func() bool { return (others[0]+others[1])%2 == 0 } // a no is one either way
	w.found = func(ep int) (rows []core.Release, steps []int) {
		for i := range releases {
			r := packFor(ep, rankedHash(i+1))
			r.ID, r.Info.FullSeason, r.Info.Seasons = fmt.Sprintf("r%03d", i), true, []int{1}
			rows, steps = append(rows, r), append(steps, 100-i)
		}
		return rows, steps
	}
	h := newHousehold(t, &w.Sources, "one", "two", "three")
	h.answer["one"] = says(true, no)
	for i, as := range others {
		h.stands(h.order[i+1], as)
	}
	type sent struct {
		account, hash string
		at            time.Time
	}
	var out []sent
	add := w.Add
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		r, err := add(ctx, id, q)
		if r.Sent && !errors.Is(err, core.ErrDownloadLimit) { // that is no add
			out = append(out, sent{id, q.Release.InfoHash, h.now})
		}
		return r, err
	}
	start := h.now
	const week = keep.ExcludedFor
	for h.now.Sub(start) < week+24*time.Hour {
		wait := w.turns()
		var at int
		check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs WHERE kind='season' AND status IN ('queued','running','waiting')`).Scan(&at))
		if free := slices.Contains(others, freeOne); at != 0 != free {
			t.Fatalf("%d places held after %s", at, h.now.Sub(start))
		}
		if wait <= 0 {
			break
		}
		h.now = h.now.Add(wait + time.Second)
	}
	each, first, day, again := map[string]time.Time{}, map[string]time.Time{}, map[string]int{}, 0
	for _, a := range out {
		if last, had := each[a.account+a.hash]; had && a.at.Sub(last) < week {
			t.Errorf("%s got %s again after %s", a.account, a.hash[36:], a.at.Sub(start))
		} else if each[a.account+a.hash] = a.at; had {
			again++
			continue
		} else if a.at.Sub(start) >= week {
			continue // a release that had no turn in the first week
		}
		if _, had := first[a.hash]; !had {
			first[a.hash] = a.at
		}
		if a.at.Sub(start) < time.Hour {
			day[a.account]++
		}
	}
	if slices.Contains(others, freeOne) {
		if len(first) != 1 || out[len(out)-1].account != h.order[slices.Index(others, freeOne)+1] || !out[len(out)-1].at.Equal(start) {
			t.Errorf("sent %+v", out)
		}
		return
	}
	if again == 0 {
		t.Error("nobody was asked again after a week")
	}
	// The next has its turn at once, and ten of them there are at a time.
	if second := first[rankedHash(2)]; !second.Equal(start) || day["one"] != keep.FirstTries {
		t.Errorf("the second at %s, %v in the first hour", second.Sub(start), day)
	}
	if len(first) != releases { // the season rests for a day after ten, or until there may be room
		t.Errorf("%d releases in a week, want %d", len(first), releases)
	}
	t.Logf("%d adds in a week, %d releases; %v in the first hour", len(out), len(first), day)
}

// All accounts of a season say no to its release. One that has the torrent already is
// asked again after six hours, one that said no after a week, and an account that is
// added in between has its turn at once.
func TestSeasonAfterAllSaidNo(t *testing.T) {
	for _, added := range []bool{false, true} {
		w := newTurning(t, 2, 2)
		h := newHousehold(t, &w.Sources, "one", "two", "three")
		h.order = []string{"one", "two"}
		h.answer["one"], h.answer["two"] = says(true, core.ErrNotCached), says(true, heldError(t))
		out, start := h.goesOut(), h.now
		follow := func(long time.Duration) (got []string) {
			*out = nil
			for last := h.now.Add(long); ; {
				wait := w.turns()
				if wait <= 0 || h.now.Add(wait).After(last) {
					h.now = last
					break
				}
				h.now = h.now.Add(wait + time.Second)
			}
			for _, a := range *out {
				got = append(got, a.account)
			}
			return got
		}
		if got := follow(5 * time.Hour); !slices.Equal(got, []string{"one", "two"}) {
			t.Fatalf("sent %v", got)
		}
		if added {
			h.order = append(h.order, "three")
			must(w.Store.AccountsEdited(t.Context()))
			if got := follow(time.Minute); !slices.Equal(got, []string{"three"}) {
				t.Errorf("the new account: %v", got)
			}
			continue
		}
		got := follow(6 * 24 * time.Hour)
		if len(got) < 2 || slices.Contains(got, "one") {
			t.Errorf("in the first week then: %v", got)
		}
		if h.answer["one"] = nil; !slices.Contains(follow(2*24*time.Hour), "one") {
			t.Errorf("not asked again until %s", h.now.Sub(start))
		}
	}
}

// The other account is left alone for days, as it said no for another title. With tries left
// the job looks every six hours, for there may be something else. With none it ends.
func TestKeptOutAfterTheTenth(t *testing.T) {
	for _, releases := range []int{keep.FirstTries, 2} {
		s, j := execution(t)
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return rankedRows(releases), nil
		}
		s.Usenet = nil
		h := newHousehold(t, &s, "one", "two")
		h.answer["one"] = says(true, core.ErrNotCached)
		start := h.now
		for i := range releases {
			must(dbOf(s.Store).ExecContext(t.Context(), `INSERT INTO keep_exclusions(account_fp,content_key,reason,until) VALUES('two user',?,'blocked',?)`, rankedHash(i), start.Add(50*time.Hour).UnixMilli()))
		}
		j = follow(t, s, j)
		if j.Adds != releases || len(h.sent) != releases || slices.Contains(h.sent, "two") {
			t.Fatalf("sent %v: %+v", h.sent, j)
		}
		if ends := releases == keep.FirstTries; ends && (j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted) || !ends && (j.Status != keep.JobParked || !j.WaitUntil.Equal(start.Add(keep.HeldFor))) {
			t.Errorf("after %d adds it waits until %s: %+v", releases, j.WaitUntil.Sub(start), j)
		}
	}
}

// With Usenet a title goes on to its NZBs when an account cannot be read, though titles
// still wait for that one. The torrents that the other said no to wait for it for six
// hours from the first no, as for any that cannot be asked, and not without end.
func TestUnreadBesideAnNZB(t *testing.T) {
	for _, releases := range []int{keep.FirstTries, 2} {
		s, j := execution(t)
		usenet(t, &s, map[string]upload{"a": {verdict: core.CopyMissing}})
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return append(rankedRows(releases), nzbRow("a", 720)), nil
		}
		h := newHousehold(t, &s, "one", "two")
		h.answer["one"] = says(true, core.ErrNotCached)
		h.known("two", h.now.Add(time.Hour))
		start, list := h.now, s.Inventories
		s.Inventories = func(ctx context.Context) []debrid.KeepInventory {
			all := list(ctx)
			if h.now.After(start.Add(30 * time.Minute)) {
				all[1].Err = errors.New("no answer")
				bad := all[1]
				all[1].Refresh = func(context.Context) debrid.KeepInventory { return bad }
			}
			return all
		}
		for steps := 0; h.now.Sub(start) < 30*time.Hour; steps++ {
			if steps == 300 {
				t.Fatalf("no end: %+v", j)
			}
			if j, _ = turn(t, s, j); j.Status != keep.JobParked {
				break
			}
			at := goesAt(t, s, j)
			if at.After(h.now) {
				if h.now.Sub(start) > 7*time.Hour && j.Reason == keep.ReasonAccountUnreadable {
					t.Fatalf("%d releases: it still waits for the account after %s", releases, h.now.Sub(start))
				}
				h.now = at.Add(time.Second)
			}
		}
		if tries := min(releases+1, keep.FirstTries); len(h.sent) != releases || j.Adds != tries { // the NZB is one
			t.Errorf("sent %v, want %d tries: %+v", h.sent, tries, j)
		}
	}
}

// The tenth add of a title is the fifth release at a second account, beside a full one that
// is not asked: that one may still get the copy, and nobody gets an eleventh.
func TestTenthAddBesideAFullAccount(t *testing.T) {
	for _, had := range []bool{true, false} {
		s, j := execution(t)
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return rankedRows(keep.FirstTries), nil
		}
		s.Usenet = nil
		h := newHousehold(t, &s, "one", "two", "three")
		h.answer["one"] = says(true, core.ErrNotCached)
		h.stands("two", fullOne)
		third := 0
		h.answer["three"] = func() (bool, error) {
			if third++; third < keep.FirstTries/2 || !had {
				return true, core.ErrNotCached
			}
			return true, nil
		}
		for range 3 * keep.FirstTries {
			if j, _ = turn(t, s, j); j.Status != keep.JobParked || goesAt(t, s, j).After(h.now) {
				break
			}
		}
		if had {
			h.took(j, "three")
		} else if j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted {
			t.Errorf("no try is left: %+v", j)
		}
		if third != keep.FirstTries/2 || j.Adds != keep.FirstTries {
			t.Errorf("%d at the third, %+v", third, j)
		}
	}
}

// Another account has an item of the release that stood still more than a week ago. It
// is not sent there, and the season neither waits for it nor asks the first again.
func TestSeasonBesideAStall(t *testing.T) {
	w := newTurning(t, 2, 2)
	w.Download = func() bool { return false }
	w.found = func(ep int) (rows []core.Release, steps []int) {
		for i := range 3 {
			r := packFor(ep, rankedHash(i+1))
			r.ID, r.Info.FullSeason, r.Info.Seasons = fmt.Sprintf("r%03d", i), true, []int{1}
			rows, steps = append(rows, r), append(steps, 100-i)
		}
		return rows, steps
	}
	w.account.State = func(_ context.Context, hash, _ string) debrid.KeepLookup {
		return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: hash, State: debrid.ObservedTransfer}
	}
	h := newHousehold(t, &w.Sources, "one", "two")
	h.answer["one"], h.answer["two"] = says(true, core.ErrNotCached), says(true, core.ErrNotCached)
	h.items = map[string]map[string][]debrid.KeepItem{"two": {rankedHash(1): {{ID: "still", State: debrid.ObservedTransfer}}}}
	must(dbOf(w.Store).ExecContext(t.Context(), `INSERT INTO keep_exclusions(account_fp,content_key,reason,until) VALUES('two user',?,'stalled',?)`, rankedHash(1), h.now.Add(-time.Hour).UnixMilli()))
	sent := h.goesOut()
	start := h.now
	for h.now.Sub(start) < 6*24*time.Hour {
		wait := w.turns()
		if wait <= 0 {
			break
		}
		h.now = h.now.Add(wait + time.Second)
	}
	got := map[string]int{}
	for _, a := range *sent {
		got[a.account+" "+a.release[:4]]++
		if a.at.Sub(start) > time.Minute {
			t.Errorf("%s got %s after %s", a.account, a.release, a.at.Sub(start))
		}
	}
	want := map[string]int{"one r000": 1, "one r001": 1, "one r002": 1, "two r001": 1, "two r002": 1}
	if !maps.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
}

// An account says itself that it has the torrent or gets it, which no list showed, and
// nothing is noted, as another account may still take it. The title comes back to it: an
// account clean-up is told so until then.
func TestRecordNamesWhatAnAccountHas(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func() (bool, error)
		full   bool // the other account
		want   bool
	}{
		"it has it, the other is full":     {says(false, heldError(t)), true, true},
		"it has it":                        {says(false, heldError(t)), false, true},
		"it refuses it, the other is full": {says(false, core.ErrNotCached), true, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(2), nil }
			s.Usenet = nil
			h := newHousehold(t, &s, "one", "two")
			h.answer["one"], h.answer["two"] = tc.answer, says(false, core.ErrNotCached)
			if tc.full {
				h.known("two", h.now.Add(48*time.Hour))
			}
			j = follow(t, s, j)
			wanted, seen, err := s.Store.WantedTorrents(t.Context(), []string{rankedHash(0), rankedHash(1)})
			check(t, err)
			for i := range 2 {
				if got := wanted[rankedHash(i)] || seen[rankedHash(i)]; tc.want && !got {
					t.Errorf("release %d is not named: %s, %+v", i, j.ResumeRelease, j.Attempts)
				}
				if tc.full && wanted[rankedHash(i)] != tc.want && i > 0 {
					t.Errorf("release %d waited for: %t", i, !tc.want)
				}
			}
		})
	}
}

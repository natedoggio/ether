package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What follows for an open loss. Whatever the facts are, it ends, waits for work,
// is repaired now, has its turn later or gets a time that lies ahead: nothing is
// looked at twice for the same thing.
func TestLossNext(t *testing.T) {
	now := testEpoch
	day, begun := now.Add(24*time.Hour), now.Add(-time.Hour)
	lost := lossFacts{proves: true, times: 1, takes: true, patience: day}
	with := func(set func(*lossFacts)) lossFacts { f := lost; set(&f); return f }
	bar := func(why string) lossFacts { return with(func(f *lossFacts) { f.bar = why }) }
	never := func(why string, more ...func(*lossFacts)) lossFacts {
		return with(func(f *lossFacts) {
			f.never = why
			for _, set := range more {
				set(f)
			}
		})
	}
	cannot := func(why string, more ...func(*lossFacts)) lossFacts {
		return with(func(f *lossFacts) {
			f.cannot, f.patience = why, now
			for _, set := range more {
				set(f)
			}
		})
	}
	others := func(f *lossFacts) { f.others = true }
	exact, off := func(f *lossFacts) { f.exact = true }, func(f *lossFacts) { f.takes = false }
	goes := func(why string) lossNext { return lossNext{another: true, why: why} }
	posting := func(times int, at time.Time) func(*lossFacts) {
		return func(f *lossFacts) { f.posting, f.times, f.patience = true, times, at.Add(lossRest) }
	}
	for _, tc := range []struct {
		name string
		in   lossFacts
		want lossNext
	}{
		{"lost", lost, lossNext{}},
		{"has a copy again", bar(lossBack), lossNext{end: true, why: "back"}},
		{"has a copy again, its job at work", with(func(f *lossFacts) { f.bar, f.working = lossBack, true }), lossNext{end: true, why: "back"}},
		{"bound to another torrent", bar(lossReplaced), lossNext{end: true, why: "replaced"}},
		{"its job at work", with(func(f *lossFacts) { f.working = true }), lossNext{wait: true}},
		{"its torrent on its way, the account frozen", with(func(f *lossFacts) { f.working, f.cannot = true, lossFrozen }), lossNext{wait: true}},
		{"failed", never(lossFailedCopy), goes("failed")},
		{"its NZB is gone", never(lossNoArticles, posting(1, begun)), goes("articles-missing")},
		{"so is that of a pick", never(lossNoArticles, posting(1, begun), exact), lossNext{until: day, why: "articles-missing"}},
		{"its third NZB is gone", never(lossNoArticles, posting(3, begun)), lossNext{until: begun.Add(24 * time.Hour), why: "once-a-day"}},
		{"its third NZB, a day later", never(lossNoArticles, posting(3, now.Add(-24*time.Hour))), goes("articles-missing")},
		{"a pick failed", never(lossFailedCopy, exact), lossNext{until: day, why: "failed"}},
		{"failed, its account frozen", never(lossFailedCopy, func(f *lossFacts) { f.cannot = lossFrozen }), lossNext{until: day, why: "frozen"}},
		{"failed, no account takes adds", never(lossFailedCopy, off), lossNext{until: day, why: "adds-off"}},
		{"failed, a job of its own used up its adds", never(lossFailedCopy, func(f *lossFacts) { f.tried = begun }), lossNext{another: true, until: begun.Add(missesRest), why: "failed"}},
		{"failed, its season has it", never(lossFailedCopy, func(f *lossFacts) { f.tried, f.season = begun, true }), goes("failed")},
		{"blocked", never(lossBlocked), goes("blocked")},
		{"refused", never(lossRefused), goes("refused")},
		{"refused, its season has it", never(lossRefused, func(f *lossFacts) { f.season = true }), goes("refused")},
		{"refused, a strict pin of it counts", never(lossRefused, exact), lossNext{until: day, why: "refused"}},
		{"pinned to another", never(lossBlocked, exact), lossNext{until: day, why: "blocked"}},
		{"its account takes no adds, another does", cannot(lossAddsOff, others), goes("adds-off")},
		{"its account takes no adds since an hour, another does", cannot(lossAddsOff, others, func(f *lossFacts) { f.patience = now.Add(23 * time.Hour) }), lossNext{until: now.Add(23 * time.Hour), why: "adds-off"}},
		{"a pick, its account takes no adds", cannot(lossAddsOff, others, exact), lossNext{until: day, why: "adds-off"}},
		{"no account takes adds", cannot(lossAddsOff, off), lossNext{until: day, why: "adds-off"}},
		{"failed, its account takes no adds since an hour", cannot(lossAddsOff, others, func(f *lossFacts) { f.never, f.patience = lossFailedCopy, day }), goes("failed")},
		{"gone on, by its season", with(func(f *lossFacts) { f.another, f.season = true, true }), lossNext{until: day, why: "another"}},
		{"gone on, by itself", with(func(f *lossFacts) { f.another = true }), goes("another")},
		{"gone on, no account takes adds any more", with(func(f *lossFacts) { f.another, f.takes = true, false }), lossNext{until: day, why: "adds-off"}},
		{"gone on, tried an hour ago", with(func(f *lossFacts) { f.another, f.tried = true, begun }), lossNext{another: true, until: begun.Add(missesRest), why: "another"}},
		{"gone on, tried a week ago", with(func(f *lossFacts) { f.another, f.tried = true, now.Add(-missesRest) }), goes("another")},
		{"gone on, then picked", with(func(f *lossFacts) { f.another, f.exact = true, true }), lossNext{}},
		{"gone on, then frozen", with(func(f *lossFacts) { f.another, f.cannot = true, lossFrozen }), lossNext{until: day, why: "frozen"}},
		{"gone on, frozen since a day, another account can", cannot(lossFrozen, others, func(f *lossFacts) { f.another = true }), goes("another")},
		{"frozen since a day, another account can", cannot(lossFrozen, others), goes("frozen")},
		{"a pick, frozen since a day", cannot(lossFrozen, others, exact), lossNext{until: day, why: "frozen"}},
		{"due as the account freezes", cannot(lossFrozen), lossNext{until: day, why: "frozen"}},
		{"its account is full", with(func(f *lossFacts) { f.room = now.Add(2 * time.Hour) }), lossNext{until: now.Add(2 * time.Hour), why: "account-wait"}},
		{"full, another has room", with(func(f *lossFacts) {
			f.room, f.others, f.patience = now.Add(48*time.Hour), true, begun.Add(24*time.Hour)
		}), lossNext{until: begun.Add(24 * time.Hour), why: "account-wait"}},
		{"full for a day, another has room", with(func(f *lossFacts) { f.room, f.others, f.patience = day, true, now }), goes("account-wait")},
		{"refused for room, another has some", with(func(f *lossFacts) { f.record.until, f.record.outcome, f.others, f.patience = day, lossWait, true, now }), goes("account-wait")},
		{"full for a day, no other has room", with(func(f *lossFacts) { f.room, f.patience = day, now }), lossNext{until: day, why: "account-wait-long"}},
		{"a pick, full for a day", with(func(f *lossFacts) { f.room, f.others, f.exact, f.patience = day, true, true, now }), lossNext{until: day, why: "account-wait-long"}},
		{"cannot be read for a day", cannot(lossWait), lossNext{until: day, why: "account-wait-long"}},
		{"another account now", never(lossNoAccount), goes("no-account")},
		{"a pick, another account now", never(lossNoAccount, exact), lossNext{until: day, why: "no-account"}},
		{"automatic is off", bar(lossAutoOff), lossNext{until: day, why: "auto-off"}},
		{"an earlier add is open", with(func(f *lossFacts) { f.addOpen = true }), lossNext{until: now.Add(time.Hour), why: "add-open"}},
		{"sent twice", with(func(f *lossFacts) { f.record.sends = 2 }), lossNext{}},
		{"sent twice, no proof", with(func(f *lossFacts) { f.record.sends, f.proves = 2, false }), goes("sent-twice")},
		{"a pick sent twice, no proof", with(func(f *lossFacts) { f.record.sends, f.proves, f.exact = 2, false, true }), lossNext{until: day, why: "sent-twice"}},
		{"sent once, no proof", with(func(f *lossFacts) { f.record.sends, f.proves = 1, false }), lossNext{}},
		{"refused today", with(func(f *lossFacts) { f.record.until, f.record.outcome = now.Add(2*time.Hour), lossGivenUp }), goes("given-up")},
		{"a pick refused today", with(func(f *lossFacts) {
			f.record.until, f.record.outcome, f.exact = now.Add(2*time.Hour), lossGivenUp, true
		}), lossNext{until: now.Add(2 * time.Hour), why: "given-up"}},
		{"left out there", with(func(f *lossFacts) { f.dead = now.Add(time.Hour) }), goes("given-up")},
		{"there without its file", with(func(f *lossFacts) { f.partly = true }), goes("unfit")},
		{"a pick, there without its file", with(func(f *lossFacts) { f.partly, f.exact = true, true }), lossNext{}},
		{"the account named a week, on the day of the loss", with(func(f *lossFacts) {
			f.record.started, f.record.until, f.record.outcome = begun, now.Add(7*24*time.Hour), lossWait
		}), lossNext{until: day, why: "account-wait"}},
		{"the account named a week, a day later", with(func(f *lossFacts) {
			f.record.started, f.patience = begun, now
			f.record.until, f.record.outcome = now.Add(7*24*time.Hour), lossWait
		}), lossNext{until: now.Add(7 * 24 * time.Hour), why: "account-wait-long"}},
		{"the account has the torrent already", with(func(f *lossFacts) {
			f.record.started, f.record.until, f.record.outcome = begun, day, repairHeld
		}), lossNext{until: day, why: "account-wait"}},
		{"it had nothing for this title", with(func(f *lossFacts) { f.record.until, f.record.outcome, f.unfit = day, lossDaily, true }), goes("unfit")},
		{"it had nothing for a pick", with(func(f *lossFacts) { f.record.until, f.record.outcome, f.unfit, f.exact = day, lossDaily, true, true }), lossNext{until: day, why: "unfit"}},
		{"it had nothing for another title", with(func(f *lossFacts) { f.record.until, f.record.outcome = day, lossDaily }), lossNext{until: day, why: "once-a-day"}},
		{"refused before", with(func(f *lossFacts) { f.record.until, f.record.outcome = now, lossGivenUp }), lossNext{}},
		{"the third loss, never repaired", with(func(f *lossFacts) { f.times = 3 }), lossNext{}},
		{"the third loss, begun today", with(func(f *lossFacts) { f.times, f.record.started = 3, begun }), lossNext{until: begun.Add(24 * time.Hour), why: "once-a-day"}},
		{"the third loss, begun yesterday", with(func(f *lossFacts) { f.times, f.record.started = 3, now.Add(-24*time.Hour) }), lossNext{}},
		{"the second loss, begun today", with(func(f *lossFacts) { f.times, f.record.started = 2, begun }), lossNext{}},
	} {
		if got := tc.in.next(now); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
	bars := []string{"", lossBack, lossReplaced, lossFrozen, lossAddsOff}
	for bits := range len(bars) << 12 {
		on := func(n int) bool { return bits>>n&1 == 1 }
		f := lossFacts{working: on(0), addOpen: on(1), proves: on(2), unfit: on(3), exact: on(8), another: on(9), takes: on(10), others: on(11)}
		if why := bars[bits>>12]; why == lossFrozen || why == lossAddsOff {
			f.cannot = why
		} else {
			f.bar = why
		}
		if on(4) {
			f.record.sends = 2
		}
		if on(5) {
			f.record.until, f.record.outcome = now.Add(time.Minute), lossGivenUp
		}
		if on(6) {
			f.times, f.record.started = 3, now
		}
		if on(7) {
			f.dead = now.Add(time.Minute)
		}
		n, kinds := f.next(now), 0
		for _, is := range []bool{n.end, n.wait, n.another, !n.another && n.until.After(now), n == (lossNext{})} {
			if is {
				kinds++
			}
		}
		if kinds != 1 {
			t.Fatalf("%+v: %+v", f, n)
		}
	}
}

// How many are lost at once decides whether the account is believed. One that is has all
// of them put back, or go on with another release, without an allowance of its own: what
// the account takes a minute is what paces their adds.
func TestLostTogether(t *testing.T) {
	for _, tc := range []struct {
		reading          string
		putBack, another int
		losses           string
	}{
		{"1- 199+", 1, 0, "gone work"},
		{"30- 170+", 30, 0, "gone work"},
		{"49- 151+", 49, 0, "gone work"},
		{"50- 150+", 0, 0, ""},
		{"60- 140+", 0, 0, ""},
		{"200-", 0, 0, ""},
		{"30! 170+", 0, 30, "failed work"},
	} {
		w, hashes := lossWorld(t, 200)
		for range 2 {
			w.outageReading(tc.reading, hashes)
		}
		begun := w.repairs(RepairEnv{})
		if len(begun) != tc.putBack || w.said(EventRepairAnother) != tc.another || strings.Count(losses(t, w.s), "work") != tc.putBack+tc.another || tc.losses != "" && !strings.Contains(losses(t, w.s), tc.losses) {
			t.Errorf("%s: %d put back, %d go on: %s", tc.reading, len(begun), w.said(EventRepairAnother), losses(t, w.s))
		}
		if tc.putBack < 30 {
			continue
		}
		// What a person presses for meanwhile goes before all of them.
		k := must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(9000)}, owner))
		j := must(w.s.AddJob(t.Context(), Job{KeepID: k.ID, Kind: JobAdd, Batch: "b"}))
		var order []int64
		must(w.s.WalkDueJobs(t.Context(), 9, Between{}, func(j Job) (bool, error) { order = append(order, j.ID); return false, nil }))
		if len(order) != tc.putBack+1 || order[0] != j.ID {
			t.Errorf("%s: job %d of a person among %v", tc.reading, j.ID, order)
		}
		// None begins twice, over a restart too.
		w.restart()
		if again := w.repairs(RepairEnv{}); len(again) != 0 {
			t.Errorf("%s: %v again", tc.reading, again)
		}
	}
}

func TestLossLeads(t *testing.T) {
	order := []lossLead{
		{listed: true, at: 5, id: 9}, {listed: true, at: 7, id: 2}, {listed: true, id: 1}, {at: 3, id: 3}, {at: 4, id: 4},
		{exact: true, listed: true, at: 1, id: 5}, {exact: true, at: 1, id: 6}, {unfit: true, listed: true, at: 1, id: 8},
	}
	got := slices.Clone(order)
	slices.Reverse(got)
	slices.SortFunc(got, lossLead.leads)
	if !slices.Equal(got, order) {
		t.Errorf("%+v", got)
	}
}

var (
	unproven = RepairEnv{Proves: func(string) bool { return false }}
	noAdds   = RepairEnv{TakesAdds: func(string) bool { return false }}
)

// losses are the open losses and how the others ended, in the order they were
// opened: the title, and what it waits or rests for.
func losses(t *testing.T, s *Store) string {
	t.Helper()
	var out []string
	check(t, s.each(t.Context(), `SELECT l.keep_id,l.cause,COALESCE(l.due,-1),l.why,l.ended IS NOT NULL FROM keep_losses l ORDER BY l.id`, func(rows *sql.Rows) error {
		var keep, due int64
		var cause, why string
		var ended bool
		err := rows.Scan(&keep, &cause, &due, &why, &ended)
		word := why
		switch {
		case ended:
			word = "ended:" + why
		case due == -1:
			word = "work"
		case due == 0:
			word = "due"
		}
		if out = append(out, fmt.Sprintf("%d %s %s", keep, cause, word)); err == nil && !ended && due > 0 && why == "" {
			t.Errorf("%d rests for nothing", keep)
		}
		return err
	}))
	return strings.Join(out, ", ")
}

func wantLosses(t *testing.T, s *Store, step, want string) {
	t.Helper()
	if got := losses(t, s); got != want {
		t.Fatalf("%s: %s, want %s", step, got, want)
	}
}

// repairs looks at what is due as the leader does, until nothing is, and returns
// the titles that lead the repairs that began. Those that go on with another
// release are not among them (goesOn).
func (w *readyWorld) repairs(env RepairEnv) (begun []int64) {
	w.t.Helper()
	w.s.SetRepairs(env)
	return repairs(w.t, w.s, w.db)
}

func repairs(t *testing.T, s *Store, db *sql.DB) (begun []int64) {
	t.Helper()
	ctx := t.Context()
	for range 1000 {
		due := must(s.DueLosses(ctx, 20))
		if len(due) == 0 {
			now := must(s.DatabaseTime(ctx))
			if at := must(s.NextLoss(ctx)); !at.IsZero() && !at.After(now) {
				t.Fatalf("nothing is due at %v, but the next look is at %v", now, at)
			}
			return begun
		}
		for _, lost := range due {
			before := must(s.readIDs(ctx, `SELECT COALESCE(MAX(id),0) FROM keep_jobs`))[0]
			must(s.RepairTorrent(ctx, lost))
			begun = append(begun, must(s.readIDs(ctx, `SELECT keep_id FROM keep_jobs WHERE kind='put-back' AND resume_release<>'' AND id>?`, before))...)
		}
	}
	t.Fatal("the losses are looked at for ever")
	return nil
}

// ended ends the repair at work of a title as a step of the runner would.
func (w *readyWorld) ended(keep int64, status JobStatus, outcome string) {
	w.t.Helper()
	ctx := w.t.Context()
	j := must(w.s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND status IN ('queued','running','waiting')`, keep))[0]
	p, _ := ParsePick(j.ResumeRelease)
	if j.Status = status; status == JobFailed {
		j.Outcome = JobExhausted
	}
	if outcome != "" {
		j.Attempts = append(j.Attempts, Attempt{ReleaseID: p.Release, Content: p.Content, Outcome: outcome})
	}
	must(w.s.UpdateJob(ctx, j))
}

// lossWorld keeps films 1 to n, each with a copy of its own on account a.
func lossWorld(t *testing.T, films int) (*readyWorld, []string) {
	w, _ := newListWorld(t)
	var hashes []string
	for i := 1; i <= films; i++ {
		_, h := w.readyFilm(i, "p", "a")
		hashes = append(hashes, h.ContentKey)
	}
	return w, hashes
}

func (w *readyWorld) said(what string) int {
	w.t.Helper()
	var n int
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT COUNT(*) FROM keep_history WHERE event=?`, what).Scan(&n))
	return n
}

// What readings open and end. A first miss, a cut reading, an outage and an
// account that belongs to somebody else open nothing.
func TestLossRows(t *testing.T) {
	w, hashes := lossWorld(t, 20)
	check(t, w.s.PutRoute(t.Context(), Route{HoldID: 2, ProviderID: "q", AccountFP: "b", ItemID: "x", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	for _, step := range []struct{ do, want string }{
		{"2- 18+", ""},
		{"cut 20-", ""},
		{"2- 18+", "1 gone due"}, // the second film has another copy
		{"2- 1! 17+", "1 gone due"},
		{"2- 1! 17+", "1 gone due, 3 failed due"},
		{"3- 17+", "1 gone due, 3 failed due"}, // removed after it had failed
		{"3- 17+", "1 gone due, 3 failed due"},
		{"3- 17-", "1 gone due, 3 failed due"},
		{"3- 17-", "1 gone due, 3 failed due"}, // frozen
	} {
		w.outageReading(step.do, hashes)
		wantLosses(t, w.s, step.do, step.want)
	}
	if !frozenAccount(t, w.s) {
		t.Fatal("not frozen")
	}
	if got := w.repairs(RepairEnv{TakesAdds: func(p string) bool { return p == "p" }}); len(got) != 0 {
		t.Fatalf("a frozen account began %v", got)
	}
	wantLosses(t, w.s, "frozen", "1 gone frozen, 3 failed frozen")
	w.outageReading("20+", hashes)
	wantLosses(t, w.s, "thawed", "1 gone due, 3 failed due")
	if got := w.repairs(RepairEnv{}); len(got) != 0 || w.said(EventRepairAnother) != 0 {
		t.Fatalf("copies that are back began %v", got)
	}
	wantLosses(t, w.s, "all back", "1 gone ended:back, 3 failed ended:back")
	// The account is somebody else's now: what it does not have was never lost.
	w.account("p", "cred", "c")
	for range 3 {
		w.clock.db = w.clock.db.Add(accountInterval)
		check(t, w.s.CompleteRead(t.Context(), must(w.s.StartRead(t.Context(), "p", "c")), whole(nil)))
	}
	wantLosses(t, w.s, "swapped", "1 gone ended:back, 3 failed ended:back")
}

// The owner confirms a set: what is missing is gone and what failed has failed,
// and all of it is put back, each once, over a restart too.
func TestLossesConfirmed(t *testing.T) {
	w, hashes := lossWorld(t, 25)
	for range 2 {
		w.outageReading("24- 1!", hashes)
	}
	wantLosses(t, w.s, "frozen", "")
	check(t, (Service{Store: w.s}).ConfirmAccountLoss(t.Context(), Principal{ID: 1, Owner: true}, "a", setOf(t, w.s, "a")))
	if n := strings.Count(losses(t, w.s), "gone due"); n != 24 {
		t.Fatalf("%d of 24 lost: %s", n, losses(t, w.s))
	}
	for round, want := range []int{24, 0} {
		w.restart()
		if begun := w.repairs(RepairEnv{}); len(begun) != want {
			t.Fatalf("round %d: %d repairs began, want %d", round+1, len(begun), want)
		}
	}
	if n := w.said(EventRepairStarted); n != 24 {
		t.Errorf("the history tells of %d repairs", n)
	}
}

// Of 300 torrents that were lost and 100 that are refused, the 200 good ones are back
// after one try each, and the others have gone on.
func TestDeadTorrents(t *testing.T) {
	const lost = 300
	w, hashes := lossWorld(t, lost+1)
	ctx := t.Context()
	for range 2 {
		w.outageReading(fmt.Sprint(lost, "- 1+"), hashes)
	}
	check(t, (Service{Store: w.s}).ConfirmAccountLoss(ctx, Principal{ID: 1, Owner: true}, "a", setOf(t, w.s, "a")))
	back := 0
	for range 2 {
		for _, id := range w.repairs(RepairEnv{}) {
			if id%3 == 0 {
				w.ended(id, JobFailed, "refused")
				continue
			}
			hold := must(w.s.Bindings(ctx, id))[0].HoldID
			check(t, w.s.PutRoute(ctx, Route{HoldID: hold, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("new", id), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: w.clock.db}))
			w.ended(id, JobDone, "matched")
			back++
		}
	}
	if n := w.said(EventRepairAnother); back != 200 || n != 100 {
		t.Errorf("%d of 200 are back, %d of 100 go on", back, n)
	}
}

// packWorld keeps n episodes of one torrent on account a, the first by a person's
// pick, and has the torrent gone.
func packWorld(t *testing.T, n int) (w *readyWorld, ids []int64, route Route) {
	w, _ = newListWorld(t)
	ctx := t.Context()
	key := w.descriptor(1, 7)
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "pack", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: key, Name: "Show.S01", Size: 24 << 10}))
	route = Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "item1", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}
	check(t, w.s.PutRoute(ctx, route))
	for e := 1; e <= n; e++ {
		k := must(w.s.Add(ctx, Keep{TitleKey: core.EpisodeKey(9, 1, e)}, owner))
		by := BoundByMatch
		if e == 1 {
			by = BoundByPick
		}
		check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, ReleaseID: fmt.Sprint("e", e), BoundBy: by, FilePath: fmt.Sprintf("Show/e%d.mkv", e), FileSize: int64(e)}))
		ids = append(ids, k.ID)
	}
	for range 2 {
		w.next(whole(nil))
	}
	route.ItemID = "item2"
	return w, ids, route
}

// A pack of 24 that is gone is one repair. All its episodes end with it.
func TestRepairPack(t *testing.T) {
	w, ids, route := packWorld(t, 24)
	ctx := t.Context()
	if got := w.repairs(RepairEnv{}); !slices.Equal(got, ids[1:2]) { // the pick does not lead
		t.Fatalf("began for %v", got)
	}
	j := must(w.s.Jobs(ctx, ids[1]))[0]
	p, ok := j.Repairs()
	if !ok || p.Content != hashOf(1) || p.Release != "e2" || p.By != BoundByMatch || p.FileSize != 2 || !strings.Contains(p.Target, `"exactFile":"Show/e2.mkv"`) {
		t.Fatalf("job %+v", j)
	}
	if n := strings.Count(losses(t, w.s), "gone work"); n != 24 {
		t.Fatal(losses(t, w.s))
	}
	// The others say that they wait for the one that leads, and until when it does.
	j.Status, j.Outcome, j.WaitUntil, j.RetryAt = JobParked, JobWaiting, w.clock.db.Add(20*time.Minute), w.clock.db.Add(30*time.Minute)
	must(w.s.UpdateJob(ctx, j))
	for _, id := range ids {
		l, leads := w.shown(id).Loss, id == ids[1]
		if leads && l.Waits != "" || !leads && (l.Waits != lossWithPack || !l.Next.Equal(j.RetryAt)) {
			t.Errorf("title %d waits for %q until %v", id, l.Waits, l.Next)
		}
	}
	w.exact("while one leads")
	// Each day one title leads, although the torrent has nothing for any of them, and
	// goes on with another release.
	for day := 1; day <= 3; day++ {
		w.ended(ids[day], JobFailed, AttemptNoFile)
		if got := w.repairs(RepairEnv{}); len(got) != 0 {
			t.Fatalf("day %d: then for %v", day, got)
		}
		if got := losses(t, w.s); strings.Count(got, "gone work") != day || strings.Count(got, "once-a-day") != 24-day {
			t.Fatalf("day %d: %s", day, got)
		}
		w.clock.db = w.clock.db.Add(lossRest)
		if got := w.repairs(RepairEnv{}); !slices.Equal(got, ids[day+1:day+2]) {
			t.Fatalf("day %d: next for %v", day, got)
		}
	}
	// It is refused: nobody asks for it again before a day has passed. All go on with
	// another release but the pick, which says that nothing puts it back.
	w.ended(ids[4], JobFailed, "refused")
	if got := w.repairs(RepairEnv{}); len(got) != 0 {
		t.Fatalf("after a refusal for %v", got)
	}
	for i, id := range ids {
		state, warns, waits := "not-held/looking-another", "", lossAnother
		if i == 0 {
			state, warns, waits = "needs-you/gone-from-account", "gone-from-account", lossGivenUp
		}
		if row := w.shown(id); row.State.String() != state || row.Warning != warns || row.Loss.Waits != waits {
			t.Errorf("title %d: %s, warns of %q, %+v", id, row.State, row.Warning, row.Loss)
		}
	}
	if n := w.said(EventRepairAnother); n != 23 {
		t.Errorf("the history tells of %d that went on", n)
	}
	// The history tells when the reason changes, for the title that led.
	if started, ended := w.said(EventRepairStarted), w.said(EventRepairEnded); started != 1 || ended != 2 {
		t.Errorf("the history tells of %d starts and %d ends", started, ended)
	}
	w.exact("refused")
	w.clock.db = w.clock.db.Add(lossRest)
	if got := w.repairs(RepairEnv{}); len(got) != 0 {
		t.Fatalf("a day later for %v, although the torrent is left out there", got)
	}
	w.clock.db = w.clock.db.Add(ExcludedFor)
	begun := w.repairs(RepairEnv{})
	if !slices.Equal(begun, ids[:1]) {
		t.Fatalf("a week later for %v", begun)
	}
	if warns := must(w.s.readIDs(ctx, `SELECT keep_id FROM keep_bindings WHERE job_need='gone-from-account'`)); !slices.Equal(warns, ids[:1]) {
		t.Errorf("%v warn while it is tried again", warns)
	}
	// It is there again, for all of them: what they have under way ends unsent.
	check(t, w.s.PutRoute(ctx, route))
	w.ended(begun[0], JobDone, "matched")
	w.repairs(RepairEnv{})
	for _, id := range ids[1:] {
		j := must(w.s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND status='queued'`, id))[0]
		if must(w.s.RepairClaimed(ctx, j, false)) {
			t.Errorf("title %d goes on although it has its copy", id)
		}
	}
	if got := losses(t, w.s); strings.Count(got, "ended:back") != 24 || len(must(w.s.DueLosses(ctx, 9))) != 0 {
		t.Fatal(got)
	}
	if warned, _, err := w.s.Attention(ctx); err != nil || warned {
		t.Errorf("warns %t %v", warned, err)
	}
	w.exact("at the end")
}

// A title keeps its loss, whatever keeps it from being repaired, and is repaired
// as soon as that ends.
func TestRepairRests(t *testing.T) {
	ground := func(w *readyWorld) {
		w.s.SetRepairs(RepairEnv{})
		check(t, w.s.RepairGroundChanged(t.Context()))
	}
	picked := func(w *readyWorld, k Keep) {
		must(w.db.ExecContext(t.Context(), `UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=?`, k.ID))
	}
	for _, tc := range []struct {
		name  string
		env   RepairEnv
		set   func(w *readyWorld, k Keep)
		want  string
		state string
		warns string
		end   func(w *readyWorld, k Keep)
	}{
		{"adds are off", noAdds, nil, lossAddsOff, "not-held/adds-off", "", func(w *readyWorld, _ Keep) { ground(w) }},
		{"a pin to another", RepairEnv{Bars: func(key core.RatingKey, r core.Release) bool { return key != 0 && r.InfoHash != "" }}, picked, lossBlocked, "needs-you/gone-from-account", "gone-from-account",
			func(w *readyWorld, k Keep) { w.clock.db = w.clock.db.Add(lossRest) }},
		{"the account is full", RepairEnv{}, func(w *readyWorld, _ Keep) {
			check(t, w.s.noteFull(t.Context(), w.creds["p"], w.clock.db.Add(HeldFor), w.clock.db))
		}, lossWait, "not-held/waiting", "", func(w *readyWorld, _ Keep) { must(w.s.AccountsEdited(t.Context())) }},
		{"an older server", RepairEnv{}, func(w *readyWorld, k Keep) { check(t, w.s.HoldLosses(t.Context())) }, lossOlder, "needs-you/gone-from-account", "", func(w *readyWorld, _ Keep) { ground(w) }},
		{"a pick could not be had", RepairEnv{}, func(w *readyWorld, k Keep) {
			p := Pick{Version: 1, Source: "s", Release: "r", Content: hashOf(77), Name: "Other"}
			must(w.s.AddJob(t.Context(), Job{KeepID: k.ID, Kind: JobRetry, Reason: ReasonPicked, ResumeRelease: p.Encode()}))
			w.ended(k.ID, JobFailed, "refused")
		}, lossPick, "needs-you/nothing-added", "nothing-added", func(w *readyWorld, k Keep) {
			check(t, Service{Store: w.s}.ClearPick(t.Context(), Principal{ID: 1, Owner: true}, k.TitleKey))
		}},
		{"a job of a person's", RepairEnv{}, func(w *readyWorld, k Keep) {
			must(w.s.AddJob(t.Context(), Job{KeepID: k.ID, Kind: JobRetry}))
		}, "work", "not-held/looking-another", "", func(w *readyWorld, k Keep) { w.ended(k.ID, JobCancelled, "") }},
		{"the account is not in use", RepairEnv{}, func(w *readyWorld, k Keep) { picked(w, k); w.account("p", "cred", "c") }, lossNoAccount, "needs-you/gone-from-account", "gone-from-account",
			func(w *readyWorld, _ Keep) { w.account("p", "cred", "a"); ground(w) }},
		{"the account is frozen, and another one is used then", RepairEnv{}, func(w *readyWorld, k Keep) {
			picked(w, k)
			must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
			if got := w.repairs(RepairEnv{}); len(got) != 0 {
				t.Fatalf("began %v", got)
			}
			wantLosses(t, w.s, "frozen", "1 gone "+lossFrozen)
			before := must(w.s.RepairGround(t.Context()))
			w.account("p", "cred", "c")
			if must(w.s.RepairGround(t.Context())) == before {
				t.Error("another account does not make the loss due")
			}
			ground(w)
		}, lossNoAccount, "needs-you/gone-from-account", "gone-from-account", func(w *readyWorld, _ Keep) {
			must(w.db.ExecContext(t.Context(), `DELETE FROM keep_account_freezes`))
			w.account("p", "cred", "a")
			ground(w)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, hashes := lossWorld(t, 5)
			for range 2 {
				w.outageReading("1- 4+", hashes)
			}
			k := must(w.s.Get(t.Context(), 1))
			if tc.set != nil {
				tc.set(w, k)
			}
			if got := w.repairs(tc.env); len(got) != 0 {
				t.Fatalf("began %v", got)
			}
			wantLosses(t, w.s, "at rest", "1 gone "+tc.want)
			if row := w.shown(k.ID); row.State.String() != tc.state || row.Warning != tc.warns {
				t.Errorf("shows %s and warns of %q, want %s and %q", row.State, row.Warning, tc.state, tc.warns)
			}
			if tc.want != lossNoAccount { // the list was read with the account it had
				w.exact("at rest")
			}
			tc.end(w, k)
			if got := w.repairs(RepairEnv{}); !slices.Equal(got, []int64{1}) {
				t.Fatalf("then began %v", got)
			}
			wantLosses(t, w.s, "after it", "1 gone work")
		})
	}
}

func (w *readyWorld) shown(keep int64) TitleRow {
	w.t.Helper()
	return must(w.s.Page(w.t.Context(), keep-1, 1, Evidence{Configured: w.configured()})).Keeps[0].Rows[0]
}

// A title that has waited a day for the account to take back its copy says so as one
// does that waits with a job of its own, and it is told of the account.
func TestLostWaitsTooLong(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	ctx := t.Context()
	alone := RepairEnv{TakesAdds: func(provider string) bool { return provider == "p" }}
	for range 2 {
		w.outageReading("1- 4+", hashes)
	}
	full := func() {
		check(t, w.s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			return w.s.WithTx(tx).noteFull(ctx, w.creds["p"], w.clock.db.Add(HeldFor), w.clock.db)
		}))
		if got := w.repairs(alone); len(got) != 0 {
			t.Fatalf("began %v", got)
		}
	}
	for hours := 0; hours <= 24; hours += 6 {
		full()
		warns := ""
		if hours == 24 {
			warns = "account-full-or-paused"
		}
		row := w.shown(1)
		if row.State.String() != "not-held/waiting" || row.Loss.Waits != "account-wait" || row.Warning != warns {
			t.Fatalf("after %d hours: %s, %+v, warns of %q", hours, row.State, row.Loss, row.Warning)
		}
		w.exact("full")
		// A show with it has no problem: it goes on by itself.
		var turn int
		if check(t, w.db.QueryRowContext(ctx, `SELECT `+lossTurnSQL+` FROM keep_bindings b WHERE keep_id=1`).Scan(&turn)); turn != lossRests {
			t.Errorf("after %d hours it goes on as %d", hours, turn)
		}
		w.clock.db = w.clock.db.Add(HeldFor)
	}
	told := must(w.s.warnings(ctx, ``))
	if len(told) != 1 || told[0].thing != (alertThing{AlertAccount, "a"}) || told[0].provider != "p" {
		t.Errorf("tells of %+v", told)
	}
	if got := w.repairs(alone); !slices.Equal(got, []int64{1}) {
		t.Fatalf("with room began %v", got)
	}
	if row := w.shown(1); row.Warning != "" {
		t.Errorf("still warns of %q", row.Warning)
	}
}

// After an edit of the accounts a lost copy whose try the account could not take is
// tried again at once. An answer that the torrent is there already stays good.
func TestEditAfterATry(t *testing.T) {
	for _, tc := range []struct {
		last Attempt
		want []int64
	}{{Attempt{Outcome: "no-account"}, []int64{1}}, {Attempt{Outcome: attemptFull}, []int64{1}}, {Attempt{Outcome: attemptHeld, Until: ms(testEpoch.Add(30 * 24 * time.Hour))}, nil}, {Attempt{Outcome: "refused"}, nil}} {
		w, hashes := lossWorld(t, 5)
		for range 2 {
			w.outageReading("1- 4+", hashes)
		}
		pick := func(j *Job) {
			p, _ := ParsePick(j.ResumeRelease)
			tc.last.ReleaseID, tc.last.Content = p.Release, p.Content
			j.Status, j.Outcome, j.Attempts = JobFailed, JobExhausted, []Attempt{tc.last}
		}
		must(w.db.ExecContext(t.Context(), `UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=1`))
		if got := w.repairs(RepairEnv{}); len(got) != 1 {
			t.Fatalf("%s: began %v", tc.last.Outcome, got)
		}
		j := atWork(t, w.s, 1)
		pick(&j)
		must(w.s.UpdateJob(t.Context(), j))
		if got := w.repairs(RepairEnv{}); len(got) != 0 {
			t.Fatalf("%s: tried again at once: %v", tc.last.Outcome, got)
		}
		must(w.s.AccountsEdited(t.Context()))
		if got := w.repairs(RepairEnv{}); !slices.Equal(got, tc.want) {
			t.Errorf("%s: after the edit %v, want %v: %s", tc.last.Outcome, got, tc.want, losses(t, w.s))
		}
	}
}

// A picked copy that failed is told of: only a person can end that.
func TestPickFailedIsTold(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	must(w.db.ExecContext(t.Context(), `UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=1`))
	for range 2 {
		w.outageReading("1! 4+", hashes)
	}
	w.repairs(RepairEnv{})
	wantLosses(t, w.s, "a pick", "1 failed failed")
	if row := w.shown(1); row.State.String() != "needs-you/failed-on-account" || row.Warning != "gone-from-account" {
		t.Errorf("shows %s and warns of %q", row.State, row.Warning)
	}
	w.exact("told")
}

// The third loss in 30 days is told once, stays told while the title is put back,
// and has one repair a day.
func TestRepeatedLoss(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	ctx := t.Context()
	need := func() (need string) {
		check(t, w.db.QueryRowContext(ctx, `SELECT job_need FROM keep_bindings WHERE keep_id=1`).Scan(&need))
		return need
	}
	for n := 1; n <= 3; n++ {
		for range 2 {
			w.outageReading("1- 4+", hashes)
		}
		begun := w.repairs(RepairEnv{})
		row := w.shown(1)
		if row.Loss == nil || row.Loss.Times != n || (need() == "removed-repeatedly") != (n == 3) || (row.Warning == "removed-repeatedly") != (n == 3) || (row.State.Need == NeedRemovedRepeatedly) != (n == 3) {
			t.Fatalf("loss %d: %+v, %s, warns of %q and %q", n, row.Loss, row.State, need(), row.Warning)
		}
		if n == 3 { // the second repair began half a day ago
			if len(begun) != 0 || row.Loss.Waits != lossDaily {
				t.Fatalf("the third time %v, waits for %s", begun, row.Loss.Waits)
			}
			w.exact("the third time")
			w.clock.db = w.clock.db.Add(12 * time.Hour)
			begun = w.repairs(RepairEnv{})
			if row = w.shown(1); row.State.String() != "not-held/looking-another" || row.Warning != "removed-repeatedly" || need() != "removed-repeatedly" {
				t.Fatalf("while it is put back: %s, %q", row.State, need())
			}
		}
		if !slices.Equal(begun, []int64{1}) {
			t.Fatalf("loss %d: began %v", n, begun)
		}
		w.ended(1, JobDone, "matched")
		w.outageReading("5+", hashes)
		w.repairs(RepairEnv{})
		if row = w.shown(1); row.State.Kind != Ready || row.Warning != "" || row.Loss != nil || need() != "" {
			t.Fatalf("loss %d, back: %s, warns of %q", n, row.State, row.Warning)
		}
	}
}

// On an account whose list proves nothing a torrent is sent twice, whichever title
// leads and whatever becomes of the one that did. Then the titles go on.
func TestSentTwice(t *testing.T) {
	for name, leaves := range map[string]func(w *readyWorld, k Keep){
		"the leader stays":       func(*readyWorld, Keep) {},
		"the leader is let go":   func(w *readyWorld, k Keep) { must(w.s.RemoveReason(t.Context(), k.ID, owner)) },
		"the leader has another": func(w *readyWorld, k Keep) { w.elsewhere(k) },
	} {
		t.Run(name, func(t *testing.T) {
			w, ids, _ := packWorld(t, 5)
			ctx := t.Context()
			for try := 1; try <= 4; try++ {
				begun := w.repairs(unproven)
				if (len(begun) == 1) != (try < 3) {
					t.Fatalf("try %d: %v", try, begun)
				}
				if try < 3 {
					check(t, w.s.repairSent(ctx, hashOf(1), "a", 1))
					w.ended(begun[0], JobFailed, unconfirmedMiss)
				}
				if try == 2 {
					leaves(w, must(w.s.Get(ctx, begun[0])))
				}
				w.repairs(unproven)
				w.clock.db = w.clock.db.Add(lossRest)
			}
			if got := losses(t, w.s); strings.Count(got, "sent-twice") != 1 || strings.Count(got, "gone work") < 3 {
				t.Error(got)
			}
			if row := w.shown(ids[0]); row.Warning != "gone-from-account" {
				t.Errorf("warns of %q", row.Warning)
			}
		})
	}
}

// elsewhere binds a title to another torrent that is there.
func (w *readyWorld) elsewhere(k Keep) {
	w.t.Helper()
	ctx := w.t.Context()
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "other", Protocol: core.ProtocolTorrent, ContentKey: hashOf(2), Name: "Other", Size: 1}))
	check(w.t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "another", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: w.clock.db}))
	b := must(w.s.Bindings(ctx, k.ID))[0]
	k = must(w.s.Get(ctx, k.ID))
	check(w.t, w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: b.Revision, HoldID: h.ID, ReleaseID: "other", BoundBy: BoundByPick, FilePath: "f", FileSize: 1}))
}

// A row follows its title: one that is bound to another torrent and loses that
// too has a new row, and so has one whose copy came back and went again before the
// leader looked.
func TestLossFollowsTitle(t *testing.T) {
	w, _, _ := packWorld(t, 1)
	ctx := t.Context()
	k := must(w.s.Get(ctx, 1))
	w.elsewhere(k)
	for range 2 {
		w.next(whole(nil))
	}
	wantLosses(t, w.s, "the other went", "1 gone ended:replaced, 1 gone due")
	other := map[string]ListedCopy{"another": {Hash: hashOf(2), Status: RoutePresent}}
	w.next(whole(other))
	wantLosses(t, w.s, "it is back", "1 gone ended:replaced, 1 gone due")
	for range 2 {
		w.next(whole(nil))
	}
	wantLosses(t, w.s, "it went again", "1 gone ended:replaced, 1 gone ended:back, 1 gone due")
	if l := w.shown(1).Loss; l.Times != 3 {
		t.Errorf("the %d. loss", l.Times)
	}
}

// A person goes first: Search takes a repair's place, and no repair takes that of
// a search.
func TestRepairAndPerson(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	ctx := t.Context()
	owner := Principal{ID: 1, Owner: true}
	for range 2 {
		w.outageReading("1- 4+", hashes)
	}
	w.repairs(RepairEnv{})
	if _, err := (Service{Store: w.s}).Act(ctx, owner, core.MovieKey(1), ActionSearch); err != nil {
		t.Fatal("a search beside a repair:", err)
	}
	jobs := must(w.s.Jobs(ctx, 1))
	if old, j := jobs[len(jobs)-2], jobs[len(jobs)-1]; old.Status != JobCancelled || j.Kind != JobRetry || j.Status != JobQueued {
		t.Fatalf("jobs %+v", jobs)
	}
	if got := w.repairs(RepairEnv{}); len(got) != 0 {
		t.Fatalf("beside the search began %v", got)
	}
	// A search that found nothing and waits for its next time goes on as well: the
	// loss says so, and is looked at when that search has ended.
	search := jobs[len(jobs)-1]
	search.Status, search.Outcome, search.WaitUntil = JobParked, JobNoRelease, w.clock.db.Add(6*time.Hour)
	search = must(w.s.UpdateJob(ctx, search))
	if got := w.repairs(RepairEnv{}); len(got) != 0 {
		t.Fatalf("beside a search that waits began %v", got)
	}
	if l := w.shown(1).Loss; l.Waits != lossSearch || !l.Next.Equal(search.WaitUntil) {
		t.Errorf("waits for %q until %v", l.Waits, l.Next)
	}
	w.exact("beside a search")
	w.ended(1, JobCancelled, "")
	if got := w.repairs(RepairEnv{}); !slices.Equal(got, []int64{1}) {
		t.Fatalf("after the search began %v", got)
	}
}

// The record of a torrent begins anew when a reading sees the torrent on the
// account, also if its title was not waiting for it: it had a copy elsewhere.
func TestRecordBeginsAnew(t *testing.T) {
	w, _, route := packWorld(t, 1)
	ctx := t.Context()
	w.repairs(unproven)
	check(t, w.s.repairSent(ctx, hashOf(1), "a", 2))
	w.ended(1, JobFailed, "not-arrived")
	elsewhere := route
	elsewhere.ProviderID, elsewhere.AccountFP = "q", "b"
	check(t, w.s.PutRoute(ctx, elsewhere))
	w.repairs(unproven)
	wantLosses(t, w.s, "there on another account", "1 gone ended:back")
	record := func() repairRecord { return must(w.s.repairRecord(ctx, hashOf(1), "a")) }
	check(t, w.s.PutRoute(ctx, route)) // what an add said, and no reading
	if r := record(); r.sends != 2 || r.outcome != lossGivenUp {
		t.Fatalf("before a reading %+v", r)
	}
	w.next(whole(map[string]ListedCopy{"item2": {Hash: hashOf(1), Status: RoutePresent}}))
	if r := record(); r.sends != 0 || !r.until.IsZero() || r.outcome != "" || r.started.IsZero() {
		t.Errorf("the record %+v", r)
	}
}

// Of two items of a torrent one is gone and was refused. Neither a restart, whose
// walk finds the other as it is stored, nor a reading that sees that one ends the
// day's rest.
func TestRestOutlivesRestart(t *testing.T) {
	w, ids, _ := packWorld(t, 2)
	ctx := t.Context()
	must(w.db.ExecContext(ctx, `DELETE FROM keep_losses`))
	h := must(w.s.Bindings(ctx, ids[0]))[0].HoldID
	must(w.db.ExecContext(ctx, `DELETE FROM keep_routes`))
	for i, item := range []string{"one", "two"} {
		check(t, w.s.PutRoute(ctx, Route{HoldID: h, ProviderID: "p", AccountFP: "a", ItemID: item, Origin: OriginMatched, Status: RoutePresent, Selection: Selection{Paths: []string{fmt.Sprintf("Show/e%d.mkv", i+1)}}, SeenAt: w.clock.db}))
	}
	two := map[string]ListedCopy{"two": {Hash: hashOf(1), Status: RoutePresent}}
	for range 2 {
		w.next(whole(two))
	}
	wantLosses(t, w.s, "one is gone", "1 gone due")
	if got := w.repairs(RepairEnv{}); !slices.Equal(got, ids[:1]) {
		t.Fatalf("began %v", got)
	}
	check(t, w.s.repairSent(ctx, hashOf(1), "a", 1))
	w.ended(ids[0], JobFailed, "refused")
	want := must(w.s.repairRecord(ctx, hashOf(1), "a"))
	for _, step := range []string{"restart", "reading"} {
		if step == "restart" {
			w.restart()
			must2(w.s.FindLosses(ctx, 0))
		} else {
			w.next(whole(two))
		}
		if got := must(w.s.repairRecord(ctx, hashOf(1), "a")); got != want || want.until.IsZero() || want.sends != 1 {
			t.Errorf("after a %s %+v, want %+v", step, got, want)
		}
		if got := w.repairs(RepairEnv{}); len(got) != 0 {
			t.Errorf("after a %s began %v", step, got)
		}
	}
}

// The title that leads is let go while its add is open. The others wait for what
// becomes of the add, and then as long as the torrent rests: not at all if the
// account has it as another item.
func TestSettledWithoutTitle(t *testing.T) {
	for name, there := range map[string]bool{"refused": false, "there as another item": true} {
		t.Run(name, func(t *testing.T) { settledWithoutTitle(t, there) })
	}
}

func settledWithoutTitle(t *testing.T, there bool) {
	w, ids, _ := packWorld(t, 4)
	ctx := t.Context()
	w.repairs(RepairEnv{})
	j := must(w.s.Jobs(ctx, ids[1]))[0]
	j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "n", w.clock.db.Add(time.Hour)
	j = must(w.s.UpdateJob(ctx, j))
	d := must(w.s.BeginDispatch(ctx, Dispatch{ProviderID: "p", ProviderKind: "realdebrid", AccountFP: "a", CredentialFP: "cred", ContentKey: hashOf(1), ReleaseID: "r", Purpose: purposeRestore, ClaimID: "c", InstallID: "i", JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: "n"}))
	must(w.s.RemoveReason(ctx, ids[1], owner))
	if got := w.repairs(RepairEnv{}); len(got) != 0 || w.shown(ids[2]).Loss.Waits != lossAddOpen {
		t.Fatalf("beside the add began %v; %s", got, losses(t, w.s))
	}
	in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}
	if there {
		w.clock.db = w.clock.db.Add(2 * time.Hour)
		in.Receipt, in.Reading = Receipt{}, complete(w.clock.db, ItemUsable, "other")
	}
	out := must(w.s.SettleDispatch(ctx, Settler{Node: "n"}, in, func(j Job, _ Settled, _ time.Time) (Job, error) { return j, nil }))
	if out.Decision.Action != DispatchClose {
		t.Fatalf("%+v", out)
	}
	if there {
		if r := must(w.s.repairRecord(ctx, hashOf(1), "a")); r.sends != 1 || r.outcome != "" || !r.until.IsZero() {
			t.Fatalf("the record %+v", r)
		}
		return
	}
	if r := must(w.s.repairRecord(ctx, hashOf(1), "a")); r.sends != 1 || r.outcome != lossGivenUp || !r.until.Equal(w.clock.db.Add(lossRest)) {
		t.Fatalf("the record %+v", r)
	}
	w.clock.db = w.clock.db.Add(time.Hour)
	if got := w.repairs(RepairEnv{}); len(got) != 0 {
		t.Fatalf("after the refusal began %v", got)
	}
	w.clock.db = w.clock.db.Add(ExcludedFor)
	if got := w.repairs(RepairEnv{}); !slices.Equal(got, ids[:1]) { // the pick; the others go on
		t.Fatalf("a week later began %v", got)
	}
}

// A title that is bound to a copy that is there is warned of no more at once.
func TestBindingEndsTheWarning(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	ctx := t.Context()
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET bound_by='pick'`))
	for range 2 {
		w.outageReading("1- 4+", hashes)
	}
	w.repairs(RepairEnv{})
	w.ended(1, JobFailed, AttemptUnfit)
	w.repairs(RepairEnv{})
	need := func() (need string) {
		check(t, w.db.QueryRowContext(ctx, `SELECT job_need FROM keep_bindings WHERE keep_id=1`).Scan(&need))
		return need
	}
	if got := need(); got != "gone-from-account" {
		t.Fatalf("warns of %q", got)
	}
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "new", Protocol: core.ProtocolTorrent, ContentKey: hashOf(50)}))
	check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "new", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: w.clock.db}))
	w.bind(must(w.s.Get(ctx, 1)), h, false)
	if got := need(); got != "" {
		t.Errorf("warns of %q", got)
	}
}

// A title the torrent had nothing for can lead again once its profile is another.
func TestProfileEndsUnfit(t *testing.T) {
	w, ids, _ := packWorld(t, 1)
	ctx := t.Context()
	w.repairs(RepairEnv{})
	w.ended(ids[0], JobFailed, AttemptUnfit)
	w.repairs(RepairEnv{})
	wantLosses(t, w.s, "outside the profile", "1 gone unfit")
	k := must(w.s.Get(ctx, ids[0]))
	k.Profile = "1080p"
	must(w.s.Update(ctx, k))
	w.repairs(RepairEnv{})
	wantLosses(t, w.s, "another profile", "1 gone once-a-day")
	w.exact("another profile")
}

// Of a pack the title without a search of its own leads.
func TestRepairLeavesSearch(t *testing.T) {
	w, ids, _ := packWorld(t, 3)
	ctx := t.Context()
	j := must(w.s.AddJob(ctx, Job{KeepID: ids[1], Kind: JobRetry}))
	j.Status, j.Outcome, j.WaitUntil = JobParked, JobNoRelease, w.clock.db.Add(6*time.Hour)
	must(w.s.UpdateJob(ctx, j))
	if got := w.repairs(RepairEnv{}); !slices.Equal(got, ids[2:]) {
		t.Errorf("began for %v", got)
	}
}

// A lost copy is put back from its own torrent: what the feeds bring is not offered to
// the job that does that, whatever it waits for. It is offered to one that never had
// a copy, to a person's search beside a loss, and to one that has gone on.
func TestLostTitleIsOffered(t *testing.T) {
	w, ids, _ := packWorld(t, 3)
	ctx := t.Context()
	waits := func(j Job, outcome JobOutcome) {
		j.Status, j.Outcome, j.WaitUntil = JobParked, outcome, w.clock.db.Add(6*time.Hour)
		must(w.s.UpdateJob(ctx, j))
	}
	waits(must(w.s.AddJob(ctx, Job{KeepID: ids[2], Kind: JobRetry})), JobNoRelease)
	if got := w.repairs(RepairEnv{}); !slices.Equal(got, ids[1:2]) {
		t.Fatalf("began for %v", got)
	}
	never := must(w.s.Add(ctx, Keep{TitleKey: core.EpisodeKey(9, 1, 7)}, owner))
	waits(must(w.s.AddJob(ctx, Job{KeepID: never.ID, Kind: JobAdd})), JobNoRelease)
	for _, outcome := range []JobOutcome{JobWaiting, JobNoRelease, JobExhausted} {
		waits(must(w.s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND kind='put-back'`, ids[1]))[0], outcome)
		if keys, _, err := w.s.waitingTitles(ctx, 0, 0, w.clock.db); err != nil || !slices.Equal(keys, []core.RatingKey{core.EpisodeKey(9, 1, 3), never.TitleKey}) {
			t.Errorf("%s: %v wait for what the feeds bring, %v", outcome, keys, err)
		}
	}
	w.ended(ids[1], JobFailed, "refused")
	w.repairs(RepairEnv{})
	waits(must(w.s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND status='queued'`, ids[1]))[0], JobNoRelease)
	if keys, _, err := w.s.waitingTitles(ctx, 0, 0, w.clock.db); err != nil || len(keys) != 3 {
		t.Errorf("then %v wait for what the feeds bring, %v", keys, err)
	}
}

// Losses from before the server wrote them down are found once a term, have no
// date and come after those that have one. An account that was replaced since has
// lost nothing.
func TestFindLosses(t *testing.T) {
	w, hashes := lossWorld(t, 20)
	for range 2 {
		w.outageReading("2- 18+", hashes)
	}
	must(w.db.ExecContext(t.Context(), `DELETE FROM keep_losses`))
	for range 2 {
		w.outageReading("3- 17+", hashes)
	}
	find := func() {
		for after, more := int64(0), true; more; {
			var err error
			if after, more, err = w.s.FindLosses(t.Context(), after); err != nil {
				t.Fatal(err)
			}
		}
	}
	find()
	find()
	wantLosses(t, w.s, "found", "3 gone due, 1 gone due, 2 gone due")
	if undated := must(w.s.readIDs(t.Context(), `SELECT keep_id FROM keep_losses WHERE at=0 AND found_at=? ORDER BY keep_id`, ms(w.clock.db))); !slices.Equal(undated, []int64{1, 2}) {
		t.Errorf("found today: %v", undated)
	}
	if got := w.repairs(RepairEnv{}); !slices.Equal(got, []int64{3, 1, 2}) {
		t.Fatalf("began %v", got)
	}
	if l := w.shown(1).Loss; !l.At.IsZero() || l.Times != 0 {
		t.Errorf("an old loss has a date: %+v", l)
	}
	must(w.db.ExecContext(t.Context(), `DELETE FROM keep_losses`))
	ground := must(w.s.RepairGround(t.Context()))
	must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
	find()
	wantLosses(t, w.s, "frozen", "")
	if must(w.s.RepairGround(t.Context())) == ground {
		t.Error("a freeze does not start the walk again")
	}
	must(w.db.ExecContext(t.Context(), `DELETE FROM keep_account_freezes`))
	w.account("p", "cred", "c")
	if must(w.s.RepairGround(t.Context())) == ground {
		t.Error("another account does not start the walk again")
	}
	find()
	wantLosses(t, w.s, "replaced", "")
}

// The walk over 20,000 titles that lost nothing reads the bindings by their key
// and the routes by their hold, and writes nothing. What a turn asks when nothing
// is lost goes by the partial index of the open losses.
func TestLossPlans(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	const titles = 20000
	series := `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000) `
	for _, q := range []string{
		`INSERT INTO keep_titles(id,title_key,created_at,updated_at) ` + series + `SELECT i,i,1,1 FROM n`,
		`INSERT INTO keep_holds(id,protocol,content_key,created_at) ` + series + `SELECT i,'torrent',CAST(i AS TEXT),1 FROM n`,
		`INSERT INTO keep_bindings(keep_id,title_key,hold_id) ` + series + `SELECT i,i,i FROM n`,
		`INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,updated_at) ` + series + `SELECT i,'p','a',CAST(i AS TEXT),'matched','present',1 FROM n`,
		`ANALYZE`,
	} {
		must(db.ExecContext(ctx, q))
	}
	pages := 0
	for after, more := int64(0), true; more; pages++ {
		var err error
		if after, more, err = s.FindLosses(ctx, after); err != nil {
			t.Fatal(err)
		}
	}
	if pages > titles/lossPage+1 {
		t.Errorf("%d pages", pages)
	}
	wantLosses(t, s, "nothing lost", "")
	for _, q := range []struct {
		query string
		args  []any
		index string
	}{
		{lossPageEnd, []any{int64(5000), lossPage - 1}, "keep_bindings"},
		{lossPageSQL, []any{int64(5000), int64(6000)}, "keep_routes"},
		{lossSort + dueLossesSQL, []any{int64(1)}, "keep_losses_due"},
		{lossSort + waitedSQL, nil, "keep_losses_due"},
		{anyLostSQL, nil, "keep_losses_"},
		{lossJobsSQL, nil, "keep_losses_due"},
		{repairedSQL, []any{"a"}, "keep_repairs_started"},
	} {
		plan := explain(t, db, q.query, q.args)
		if store.DialectOf(db) == store.SQLite && (!strings.Contains(plan, q.index) || strings.Contains(plan, "SCAN b") || strings.Contains(plan, "SCAN r")) {
			t.Errorf("%s\n%s", q.query, plan)
		}
		// PostgreSQL reads a table that is empty whole, whatever its indexes are, and
		// for a page of the walk the routes: that is cheaper than a thousand lookups.
		if store.DialectOf(db) == store.Postgres && (strings.Contains(plan, "Seq Scan on keep_bindings") || q.query != lossPageSQL && strings.Contains(plan, "Seq Scan on keep_routes")) {
			t.Errorf("%s\n%s", q.query, plan)
		}
	}
	// Old records are deleted while a thousand losses are open.
	for _, q := range []string{
		`INSERT INTO keep_losses(hold_id,account_fp,keep_id,cause,at,times,due,why) ` + series + `SELECT i,'a',i,'gone',1,1,1,'' FROM n WHERE i<=1000`,
		`INSERT INTO keep_repairs(content_key,account_fp,started) ` + series + `SELECT CAST(i AS TEXT),'a',1 FROM n WHERE i<=2000`,
		`ANALYZE`,
	} {
		must(db.ExecContext(ctx, q))
	}
	if plan := explain(t, db, pruneRepairsSQL, []any{int64(5), int64(5)}); store.DialectOf(db) == store.SQLite && !strings.Contains(plan, "(protocol=? AND content_key=?)") || strings.Contains(plan, "Seq Scan on keep_holds") {
		t.Errorf("a record's hold is not looked up:\n%s", plan)
	}
	if must(db.ExecContext(ctx, pruneRepairsSQL, 5, 5)); len(must(s.readIDs(ctx, `SELECT started FROM keep_repairs`))) != 1000 {
		t.Error("the records of open losses are deleted, or the others are not")
	}
}

// What may be put back is one question, at the claim and at the send: a job whose
// loss is over, or whose account is not as it was, ends without a send. What was
// sent is seen through.
func TestRepairMay(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(w *readyWorld)
		want bool
	}{
		{"nothing changed", func(*readyWorld) {}, true},
		{"the account is frozen", func(w *readyWorld) {
			must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
		}, false},
		{"another account in its place", func(w *readyWorld) { w.account("p", "cred", "c") }, false},
		{"the account is switched off", func(w *readyWorld) { w.s.SetRepairs(noAdds) }, false},
		{"the release is blocked", func(w *readyWorld) {
			w.s.SetRepairs(RepairEnv{Bars: func(core.RatingKey, core.Release) bool { return true }})
		}, false},
		// The same torrent was there on another account since, and is lost there.
		{"another account has lost it since", func(w *readyWorld) {
			must(w.db.ExecContext(t.Context(), `UPDATE keep_losses SET ended=1`))
			must(w.db.ExecContext(t.Context(), `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,due) SELECT keep_id,hold_id,'b','gone',at,2,0 FROM keep_losses`))
			must(w.db.ExecContext(t.Context(), `INSERT INTO keep_repairs(content_key,account_fp,started) SELECT content_key,'b',1 FROM keep_repairs`))
			w.account("q", "cred", "b")
			must(w.db.ExecContext(t.Context(), `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,gone_at,updated_at) SELECT hold_id,'q','b','x','matched','gone',2,2 FROM keep_losses LIMIT 1`))
		}, false},
		{"it is over", func(w *readyWorld) { must(w.db.ExecContext(t.Context(), `UPDATE keep_losses SET ended=1`)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, hashes := lossWorld(t, 5)
			ctx := t.Context()
			for range 2 {
				w.outageReading("1- 4+", hashes)
			}
			w.repairs(RepairEnv{})
			j := must(w.s.Jobs(ctx, 1))[0]
			tc.set(w)
			if got := must(w.s.RepairClaimed(ctx, j, false)); got != tc.want || !must(w.s.RepairClaimed(ctx, j, true)) {
				t.Errorf("claimed %t", got)
			}
			j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "n", w.clock.db.Add(time.Hour)
			j = must(w.s.UpdateJob(ctx, j))
			d := Dispatch{ProviderID: "p", ProviderKind: "realdebrid", AccountFP: "b", CredentialFP: "cred", ContentKey: hashes[0], ReleaseID: "r", Purpose: "restore", ClaimID: "c", InstallID: "i", JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: "n"}
			if _, err := w.s.BeginDispatch(ctx, d); !errors.Is(err, ErrStale) {
				t.Errorf("sent to another account: %v", err)
			}
			d.AccountFP = "a"
			if _, err := w.s.BeginDispatch(ctx, d); (err == nil) != tc.want || err != nil && !errors.Is(err, ErrStale) {
				t.Errorf("the send: %v", err)
			}
			if r := must(w.s.repairRecord(ctx, hashes[0], "a")); (r.sends == 1) != tc.want {
				t.Errorf("%d sends", r.sends)
			}
		})
	}
}

// atWork is the title's job that is queued, running or waiting; none is an error.
func atWork(t *testing.T, s *Store, keep int64) Job {
	t.Helper()
	jobs := must(s.jobs(t.Context(), `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND status IN ('queued','running','waiting')`, keep))
	if len(jobs) != 1 {
		t.Fatalf("title %d has %d jobs at work", keep, len(jobs))
	}
	return jobs[0]
}

// A writer that takes the leadership too has the losses first: while it waits for
// one it does not hold what comes after them.
func TestLossesBeforeWhatFollows(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	for range 2 {
		w.outageReading("1- 4+", hashes)
	}
	if got := w.repairs(RepairEnv{}); len(got) != 1 {
		t.Fatalf("began %v", got)
	}
	must(w.db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,1,'n',0)`))
	lead := w.s.AsLeader("n", 1)
	j := atWork(t, w.s, 1)
	j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "n", w.clock.db.Add(time.Hour)
	j = must(w.s.UpdateJob(ctx, j))
	probe := func(name, lock, free string, id int64, run func(context.Context, *Store) error) {
		t.Helper()
		blocker, done := blockedWriter(t, w.db, lock, id, func(ctx context.Context, tx *sql.Tx) error { return run(ctx, lead.WithTx(tx)) })
		if _, err := blocker.ExecContext(ctx, free+` FOR UPDATE NOWAIT`); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		check(t, blocker.Rollback())
		check(t, <-done)
	}
	probe("a repair that fails", `SELECT id FROM keep_losses WHERE keep_id=? FOR UPDATE`, `SELECT 1 FROM cluster_leader`, 1, func(ctx context.Context, s *Store) error {
		_, err := s.Advance(ctx, j, "n", 1, func(_ *Store, cur Job, _ time.Time, _ bool) (Job, error) {
			cur.Status, cur.Outcome = JobFailed, JobExhausted
			cur.Attempts = append(cur.Attempts, Attempt{ReleaseID: "r", Content: hashes[0], Outcome: AttemptUnfit})
			return cur, nil
		})
		return err
	})
	must(w.db.ExecContext(ctx, `UPDATE keep_losses SET ended=1 WHERE keep_id=1`))
	must(w.db.ExecContext(ctx, `UPDATE keep_repairs SET started=1,until=0`))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_seasons(show_key,season,seen_at) VALUES(1,1,1)`))
	walk := func(ctx context.Context, s *Store) error {
		_, _, err := s.PruneHistory(ctx, math.MaxInt64-1)
		return err
	}
	probe("the walk, at a loss", `SELECT id FROM keep_losses WHERE keep_id=? FOR UPDATE`, `SELECT 1 FROM keep_seasons`, 1, walk)
	must(w.db.ExecContext(ctx, `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,ended) VALUES(1,1,'a','gone',1,1)`))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_repairs(content_key,account_fp,started) VALUES('x','a',1)`))
	probe("the walk, at the leadership", `SELECT id FROM cluster_leader WHERE id=? FOR UPDATE`, `SELECT 1 FROM keep_repairs`, 1, walk)
}

// Losses that count no more go in portions, all of them in one walk.
func TestOldLossesGo(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	must(db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,ended) SELECT i,1,'a','gone',1,CASE WHEN i=1 THEN CAST(? AS BIGINT) ELSE 1 END FROM n`, 2*historyPrune+8, ms(clock.db)))
	if steps := pruneAll(t, s); steps != 3 {
		t.Errorf("%d steps", steps)
	}
	if left := must(s.readIDs(ctx, `SELECT keep_id FROM keep_losses`)); !slices.Equal(left, []int64{1}) {
		t.Errorf("%d are left", len(left))
	}
}

// A job that no claim accepts is closed. The torrent rests for that if the job was to
// put it back, or if nobody can read what it was for and the title does not go on with
// another release.
func TestInvalidRepair(t *testing.T) {
	for _, tc := range []struct {
		name, reading, record string // the record it is given, if any
		rests                 bool
	}{
		{"a repair", "1- 4+", "", true},
		{"a repair, its record is broken", "1- 4+", "{", true},
		{"another release", "1! 4+", "", false},
		{"another release, its record is broken", "1! 4+", "{", false},
		{"what the feeds brought", "1! 4+", `{"fed":{"picks":[]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, hashes := lossWorld(t, 5)
			ctx := t.Context()
			for range 2 {
				w.outageReading(tc.reading, hashes)
			}
			w.repairs(RepairEnv{})
			j := atWork(t, w.s, 1)
			must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET attempts='{' WHERE id=?`, j.ID))
			if tc.record != "" {
				must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET resume_release=? WHERE id=?`, tc.record, j.ID))
			}
			if !must(w.s.CloseInvalid(ctx, j.ID, j.Revision)) {
				t.Fatal("not closed")
			}
			if r := must(w.s.repairRecord(ctx, hashes[0], "a")); r.until.IsZero() == tc.rests {
				t.Errorf("the record %+v", r)
			}
			if n := w.said(EventRepairEnded); (n == 1) != tc.rests {
				t.Errorf("told %d times", n)
			}
		})
	}
}

// A send that cannot be counted is not made.
func TestSendNeedsRecord(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	ctx := t.Context()
	for range 2 {
		w.outageReading("1- 4+", hashes)
	}
	w.repairs(RepairEnv{})
	j := must(w.s.Jobs(ctx, 1))[0]
	j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "n", w.clock.db.Add(time.Hour)
	j = must(w.s.UpdateJob(ctx, j))
	must(w.db.ExecContext(ctx, `DELETE FROM keep_repairs`))
	if _, err := w.s.BeginDispatch(ctx, Dispatch{ProviderID: "p", ProviderKind: "realdebrid", AccountFP: "a", CredentialFP: "cred", ContentKey: hashes[0], ReleaseID: "r", Purpose: purposeRestore, ClaimID: "c", InstallID: "i", JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: "n"}); !errors.Is(err, ErrStale) {
		t.Error(err)
	}
}

// The turn beside whatever else writes about the same torrent, each first: they
// wait for one another and never in a circle, and the later one sees what the
// other did. PostgreSQL shows it; SQLite runs them in turn.
func TestRepairTurnBeside(t *testing.T) {
	film := core.MovieKey(1)
	turn := func(w *copyWorld) func(*Store) error {
		return func(s *Store) error {
			_, err := s.RepairTorrent(t.Context(), LostTorrent{w.hold(1), "fp-p"})
			return err
		}
	}
	for _, tc := range []struct {
		name  string
		other func(w *copyWorld) func(*Store) error
		jobs  [2]int // repairs with the turn first, and second
		want  [2]string
	}{
		{"a reading that finds it", func(w *copyWorld) func(*Store) error {
			w.lists("p", 1)
			w.clock.db = w.clock.db.Add(accountInterval)
			start := must(w.s.StartRead(t.Context(), "p", "fp-p"))
			return func(s *Store) error {
				return s.CompleteRead(t.Context(), start, Listing{Items: map[string]ListedCopy{"1": {Hash: hash(1), Status: RoutePresent}}, CanMiss: true, Current: func() bool { return true }})
			}
		}, [2]int{1, 0}, [2]string{"1 gone ended:back", "1 gone ended:back"}},
		{"a copy that is written", func(w *copyWorld) func(*Store) error {
			r := w.route(1, "q", RoutePresent, "f")
			return func(s *Store) error { return s.PutRoute(t.Context(), r) }
		}, [2]int{1, 0}, [2]string{"1 gone ended:back", "1 gone ended:back"}},
		{"a confirmation of another account", func(w *copyWorld) func(*Store) error {
			w.put(1, "q", RoutePresent, "f")
			must(w.db.ExecContext(t.Context(), `UPDATE keep_routes SET misses=1,first_miss_at=1 WHERE account_fp='fp-q'`))
			must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('fp-q',7)`))
			return func(s *Store) error { return w.confirm(s, "fp-q") }
		}, [2]int{1, 1}, [2]string{"1 gone ended:back, 1 gone work", "1 gone ended:back, 1 gone work"}},
		{"the last reason goes", func(w *copyWorld) func(*Store) error {
			return func(s *Store) error { _, err := s.RemoveReason(t.Context(), 1, owner); return err }
		}, [2]int{0, 0}, [2]string{"1 gone ended:let-go", "1 gone ended:let-go"}},
	} {
		for i, order := range []string{"the turn first", "the turn second"} {
			t.Run(tc.name+", "+order, func(t *testing.T) {
				w := newCopyWorld(t)
				w.keep(film, "", 1, "f")
				w.put(1, "p", RoutePresent, "f")
				w.read("p", 1)
				w.lose("p", 1)
				wantLosses(t, w.s, "lost", "1 gone due")
				first, next := turn(w), tc.other(w)
				if i == 1 {
					first, next = next, first
				}
				w.overlap(first, next)
				for range 5 {
					for _, hold := range must(w.s.DueLosses(t.Context(), 20)) {
						must(w.s.RepairTorrent(t.Context(), hold))
					}
				}
				var jobs int
				check(t, w.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs WHERE kind='put-back'`).Scan(&jobs))
				if got := losses(t, w.s); jobs != tc.jobs[i] || got != tc.want[i] {
					t.Errorf("%d repairs, %s; want %d, %s", jobs, got, tc.jobs[i], tc.want[i])
				}
			})
		}
	}
}

// Two servers that both believe they lead: one repair.
func TestRepairTurnTwice(t *testing.T) {
	w := newCopyWorld(t)
	w.keep(core.MovieKey(1), "", 1, "f")
	w.put(1, "p", RoutePresent, "f")
	w.read("p", 1)
	w.lose("p", 1)
	hold, begun := LostTorrent{w.hold(1), "fp-p"}, [2]bool{}
	turn := func(i int) func(*Store) error {
		return func(s *Store) (err error) {
			begun[i], err = s.RepairTorrent(t.Context(), hold)
			return err
		}
	}
	w.overlap(turn(0), turn(1))
	if begun != [2]bool{true, false} {
		t.Errorf("began %v", begun)
	}
	wantLosses(t, w.s, "after both", "1 gone work")
}

// An episode only its show keeps: with automatic off nothing begins, the loss
// says so, and it is due once automatic is on again or a person keeps it too.
func TestRepairOfAShow(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name string
		then func(w *showWorld)
	}{
		{"automatic on again", func(w *showWorld) { w.change(ShowEdit{Auto: &yes}) }},
		{"a person keeps it", func(w *showWorld) {
			k := w.find(sxe(1, 1))
			must(w.s.Add(t.Context(), Keep{TitleKey: k.TitleKey, Scope: k.Scope, Slot: k.Slot, Profile: k.Profile}, owner))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := heldShow(t, 3)
			ctx := t.Context()
			nameTables(t, w.db)
			w.change(ShowEdit{Auto: &no})
			w.exec(`UPDATE keep_routes SET status='gone',gone_at=1`)
			must2(w.s.FindLosses(ctx, 0))
			look := func() (begun bool) {
				for _, hold := range must(w.s.DueLosses(ctx, 9)) {
					begun = must(w.s.RepairTorrent(ctx, hold)) || begun
				}
				return begun
			}
			lost := func() string { s := losses(t, w.s); return s[strings.Index(s, " ")+1:] }
			if look() || lost() != "gone auto-off" {
				t.Fatalf("with automatic off: %s", lost())
			}
			tc.then(w)
			if !look() || lost() != "gone work" {
				t.Fatalf("then: %s", lost())
			}
		})
	}
	t.Run("not wanted any more", func(t *testing.T) {
		w, _ := heldShow(t, 3)
		nameTables(t, w.db)
		w.exec(`UPDATE keep_routes SET status='gone',gone_at=1`)
		must2(w.s.FindLosses(t.Context(), 0))
		w.stop()
		for _, hold := range must(w.s.DueLosses(t.Context(), 9)) {
			if must(w.s.RepairTorrent(t.Context(), hold)) {
				t.Errorf("began: %s", losses(t, w.s))
			}
		}
	})
}

// Of a season two episodes have lost their torrent and the third never had a copy.
// The season's turn gets the third one a release and has nothing to do with the
// others, whoever comes first: each episode has one job, and a torrent that both
// want is sent by one of them.
func TestSeasonBesideRepair(t *testing.T) {
	for _, first := range []string{"the season", "the repair"} {
		for _, offered := range []string{"q:2*", "p:2*"} { // another torrent, the lost one
			t.Run(first+" first, "+offered, func(t *testing.T) {
				h := newHousehold(t)
				ctx := t.Context()
				h.offers = func(e core.ListedEpisode) string {
					if e.Episode == 3 {
						return ""
					}
					return "p:2*"
				}
				h.files = func(release string, e core.ListedEpisode) bool { return release != "p" || e.Episode != 3 }
				k := h.keep(1, 3)
				h.work()
				h.want("before", len(h.searches), []string{"p"}, len(h.reads), 1)
				must(h.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone',gone_at=1,selection=?`, string(must(json.Marshal(Selection{All: true})))))
				must2(h.s.FindLosses(ctx, 0))
				h.offers = func(core.ListedEpisode) string { return offered }
				h.clock.db = h.clock.db.Add(30 * 24 * time.Hour)
				h.clock.t = h.clock.db
				h.pass(k)
				// jobs are those at work, by episode.
				jobs := func() string {
					var out []string
					check(t, h.s.each(ctx, `SELECT title_key,kind FROM keep_jobs WHERE status IN ('queued','running','waiting') ORDER BY title_key`, func(rows *sql.Rows) error {
						var key core.RatingKey
						var kind string
						err := rows.Scan(&key, &kind)
						out = append(out, fmt.Sprint(key.Episode(), " ", kind))
						return err
					}))
					return strings.Join(out, ", ")
				}
				season := func() {
					for did := true; did; {
						var err error
						did, _, err = h.seasons.Next(ctx)
						check(t, err)
					}
				}
				repair := func() { repairs(t, h.s, h.db) }
				steps := []func(){season, repair}
				if first == "the repair" {
					steps = []func(){repair, season}
				}
				for range 2 {
					for _, step := range steps {
						step()
					}
				}
				if got := jobs(); got != "1 put-back, 3 season" {
					t.Fatalf("at work: %s; losses %s", got, losses(t, h.s))
				}
				if offered != "p:2*" {
					return
				}
				// Both are about to send the same torrent to the same account.
				send := func(kind JobKind, purpose string) error {
					id := must(h.s.readIDs(ctx, `SELECT id FROM keep_jobs WHERE kind=? AND status='queued'`, kind))[0]
					j := must(h.s.Job(ctx, id))
					j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "n", h.clock.db.Add(time.Hour)
					j = must(h.s.UpdateJob(ctx, j))
					p, _ := ParsePick(j.ResumeRelease)
					_, err := h.s.BeginDispatch(ctx, Dispatch{ProviderID: "rd", ProviderKind: "realdebrid", AccountFP: "a", CredentialFP: "cred", ContentKey: p.Content, ReleaseID: p.Release, Purpose: purpose, ClaimID: "c", InstallID: "i", JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: "n"})
					return err
				}
				sends := []func() error{func() error { return send(JobSeason, "keep-new") }, func() error { return send(JobPutBack, purposeRestore) }}
				if first == "the repair" {
					slices.Reverse(sends)
				}
				if one, other := sends[0](), sends[1](); one != nil || !errors.Is(other, ErrDispatchOpen) {
					t.Errorf("sent: %v, and %v", one, other)
				}
			})
		}
	}
}

// A Usenet copy is no loss of this kind, and a title that gets one in place of its
// lost torrent has none any more.
func TestUsenetIsNoLoss(t *testing.T) {
	w, _, _ := packWorld(t, 1)
	ctx := t.Context()
	nzb := must(w.s.PutHold(ctx, Hold{ReleaseID: "nzb", Protocol: UsenetProtocol, ContentKey: "nzb:" + hashOf(3), Name: "Show.S01E01", Size: 1}))
	b := must(w.s.Bindings(ctx, 1))[0]
	k := must(w.s.Get(ctx, 1))
	check(t, w.s.PutRoute(ctx, Route{HoldID: nzb.ID, ProviderID: UsenetProvider, AccountFP: "set", ItemID: "member:1", Origin: OriginServed, Status: RoutePresent, Selection: Selection{Paths: []string{"f"}}, SeenAt: w.clock.db}))
	check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: b.Revision, HoldID: nzb.ID, ReleaseID: "nzb", BoundBy: BoundByMatch, FilePath: "f", FileSize: 1}))
	if got := w.repairs(RepairEnv{}); len(got) != 0 {
		t.Fatalf("began %v", got)
	}
	wantLosses(t, w.s, "bound to an NZB", "1 gone ended:replaced")
	// Its record is not there, or not whole any more: it does not play, and says so
	// as before.
	if row := w.shown(1); row.State.String() != "not-held/looking" || row.Loss != nil || row.Warning != "" {
		t.Errorf("shows %s, warns of %q, %+v", row.State, row.Warning, row.Loss)
	}
	must(w.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone',gone_at=1 WHERE hold_id=?`, nzb.ID))
	must2(w.s.FindLosses(ctx, 0))
	wantLosses(t, w.s, "its NZB is gone", "1 gone ended:replaced")
}

// Until when a repair that failed keeps the next one off, and what the losses rest
// for: a time that an account named counts as it is.
func TestRestAfter(t *testing.T) {
	now, day := testEpoch, 24*time.Hour
	for _, tc := range []struct {
		name string
		last Attempt
		want time.Duration
		why  string
	}{
		{"refused", Attempt{Outcome: "refused"}, day, lossGivenUp},
		{"failed", Attempt{Outcome: "failed"}, day, lossGivenUp},
		{"did not arrive", Attempt{Outcome: "not-arrived"}, day, lossGivenUp},
		{"held for two hours", Attempt{Outcome: "held", Until: ms(now.Add(2 * time.Hour))}, 2 * time.Hour, repairHeld},
		{"held for a week", Attempt{Outcome: "held", Until: ms(now.Add(7 * day))}, 7 * day, repairHeld},
		{"stalled there", Attempt{Outcome: "stalled", Account: "a"}, ExcludedFor, lossGivenUp},
		{"failed there", Attempt{Outcome: "failed", Account: "a"}, ExcludedFor, lossGivenUp},
		{"the account full", Attempt{Outcome: "account-full"}, HeldFor, lossWait},
		{"no file for the title", Attempt{Outcome: AttemptNoFile}, day, lossDaily},
		{"not fit for the title", Attempt{Outcome: AttemptUnfit}, day, lossDaily},
	} {
		if until, why := restAfter(tc.last, now); until.Sub(now) != tc.want || why != tc.why {
			t.Errorf("%s: %s, %s", tc.name, until.Sub(now), why)
		}
	}
}

// A reading, an edit and a confirmation lock the losses they change once, by ID:
// while a reading waits for the first of them it holds no other.
func TestReadingLocksLossesOnce(t *testing.T) {
	w := newCopyWorld(t)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("SQLite has one writer")
	}
	ctx := t.Context()
	for i := 1; i <= 3; i++ {
		w.keep(core.MovieKey(int64(i)), "", i, "f")
		w.put(i, "p", RoutePresent, "f")
	}
	w.read("p", 1)
	w.lose("p", 3)
	w.lose("p", 1) // its hold is the lower, its loss the higher
	w.lists("p", 1)
	w.lists("p", 3)
	w.clock.db = w.clock.db.Add(accountInterval)
	start := must(w.s.StartRead(ctx, "p", "fp-p"))
	items := map[string]ListedCopy{}
	for id, hash := range w.listed["p"] {
		items[id] = ListedCopy{Hash: hash, Status: RoutePresent}
	}
	blocker := must(w.db.BeginTx(ctx, nil))
	defer blocker.Rollback()
	must(blocker.ExecContext(ctx, `SELECT 1 FROM keep_losses WHERE id=(SELECT MIN(id) FROM keep_losses) FOR UPDATE`))
	done := make(chan error, 1)
	go func() {
		done <- w.s.CompleteRead(ctx, start, Listing{Items: items, CanMiss: true, Current: func() bool { return true }})
	}()
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatal("the reading took no lock of the loss", err)
		default:
		}
		check(t, w.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')`).Scan(&waiting))
	}
	if _, err := blocker.ExecContext(ctx, `SELECT 1 FROM keep_losses FOR UPDATE NOWAIT`); err != nil {
		t.Error("the reading holds a loss while it waits for another:", err)
	}
	check(t, blocker.Rollback())
	check(t, <-done)
}

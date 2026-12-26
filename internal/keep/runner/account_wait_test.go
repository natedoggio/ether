package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Crossing the flag deadline during a provider cooldown changes only
// what the page says. A handoff must preserve both deadlines.
func TestAccountWaitLeader(t *testing.T) {
	for _, tc := range []struct {
		name       string
		age, delay time.Duration
	}{
		{"recent", time.Hour, 6 * time.Hour}, {"old", 15 * 24 * time.Hour, 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			start := h.now()
			retry := start.Add(48 * time.Hour)
			h.step = func(_ context.Context, j keep.Job) Result {
				if j.Outcome == keep.JobWaitedTooLong {
					return Result{Verdict: Matched}
				}
				return Result{WaitAccountFP: "a", ReleaseDate: start.Add(-tc.age), Err: &core.SourceCooldownError{Until: retry, Cause: core.ErrDownloadPaused}}
			}
			j := h.job(1, keep.Job{Reason: keep.ReasonPicked, ResumeRelease: pick})
			h.start()
			first := h.settle()
			if first.wait != tc.delay {
				t.Fatal(first)
			}
			h.c.cycle(t)
			if next := h.settle(); !next.deadline.Equal(first.deadline) {
				t.Fatal(next)
			}
			h.elapse(first)
			next := h.settle()
			got := must(h.view.Job(ctx, j.ID))
			if !next.deadline.Equal(retry) || got.Outcome != keep.JobWaitedTooLong || got.Reason != keep.ReasonPicked || got.ResumeRelease != pick || h.visited(j.ID) != 1 || h.dueAt(j.ID).Int64 != retry.UnixMilli() {
				t.Fatal(next, got)
			}
			h.elapse(next)
			h.quiet(h.idle())
			got = must(h.view.Job(ctx, j.ID))
			if got.Status != keep.JobDone || !got.FlagAt.IsZero() || got.WaitAccountFP != "" {
				t.Fatal(got)
			}
		})
	}
}

func TestAccountWaitChanges(t *testing.T) {
	start := time.Unix(1900000000, 0)
	first := resolve(keep.Job{}, event{now: start, result: Result{WaitAccountFP: "a", ReleaseDate: start.Add(-14 * 24 * time.Hour), Err: &core.SourceCooldownError{Until: start.Add(time.Hour), Cause: core.ErrDownloadPaused}}})
	now := start.Add(6 * time.Hour)
	for _, tc := range []struct {
		name string
		r    Result
		want keep.JobOutcome
		flag time.Time
	}{
		{"same account", Result{WaitAccountFP: "a"}, keep.JobWaitedTooLong, now},
		{"same account via another entry", Result{WaitProviderID: "second", WaitAccountFP: "a"}, keep.JobWaitedTooLong, now},
		{"another account", Result{WaitAccountFP: "b"}, keep.JobWaitedTooLong, now}, // it is one wait
		{"slot", Result{Err: core.ErrWaitingForSlot}, keep.JobWaiting, time.Time{}},
		{"release", Result{Verdict: NoRelease}, keep.JobNoRelease, time.Time{}},
		{"matched", Result{Verdict: Matched}, keep.JobNone, time.Time{}},
		{"transport", Result{Verdict: AccountUnreadable}, keep.JobWaiting, time.Time{}},
	} {
		got := resolve(first, event{now: now, result: tc.r})
		if got.Outcome != tc.want || !got.FlagAt.Equal(tc.flag) || got.WaitAccountFP != tc.r.WaitAccountFP || got.WaitProviderID != tc.r.WaitProviderID {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

func TestAccountWaitPage(t *testing.T) {
	h := newHarness(t)
	start := h.now()
	retry := start.Add(2 * 24 * time.Hour)
	for i := 1; i <= 65; i++ {
		h.job(int64(i), keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitAccountFP: "a", FlagAt: start, WaitUntil: retry})
	}
	h.step = func(context.Context, keep.Job) Result {
		t.Error("claimed before cooldown ended")
		return Result{Verdict: Matched}
	}
	h.start()
	if next := h.settle(); !next.deadline.Equal(retry) {
		t.Fatal(next)
	}
	var count int
	check(t, h.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM keep_jobs WHERE outcome='waited-too-long' AND due_at=?", retry.UnixMilli()).Scan(&count))
	if count != 65 {
		t.Fatal(count)
	}
}

func TestAccountWaitPriority(t *testing.T) {
	for _, tc := range []struct {
		name  string
		waits int
	}{
		{"before walk", 65}, {"refused", 449}, {"stale", 64}, {"store failure", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if h.hooks == nil && tc.name != "before walk" {
				t.Skip("SQLite trigger")
			}
			ctx := t.Context()
			start := h.now()
			for i := 1; i <= tc.waits; i++ {
				h.job(int64(i), keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitAccountFP: "a", FlagAt: start, WaitUntil: start.Add(48 * time.Hour)})
			}
			count := func() int {
				var n int
				check(t, h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM keep_jobs WHERE outcome='waited-too-long'").Scan(&n))
				return n
			}
			if tc.name == "stale" {
				must(h.db.ExecContext(ctx, `CREATE TRIGGER swap_wait AFTER UPDATE ON keep_jobs WHEN NEW.id=1 BEGIN UPDATE keep_jobs SET revision=revision+1,status='cancelled',flag_at=NULL,due_at=NULL WHERE id=2; END`))
				if _, err := h.s.FlagAccountWaits(ctx, start); err != nil || count() != 63 {
					t.Fatal(err, count())
				}
				return
			}
			j := h.job(500, keep.Job{})
			if tc.name == "store failure" {
				refuse(t, h, j)
				h.failing("AND flag_at<=")
				w := worker{store: h.s, node: "a"}
				v := w.turn(ctx, new(bool), func() Step { return stepFunc(h.step) })
				if v.err == nil || v.left || errors.Is(v.err, errLeft) {
					t.Fatal(v)
				}
				return
			}
			if tc.name == "refused" {
				refuse(t, h, j)
			}
			h.step = func(context.Context, keep.Job) Result {
				if got := count(); got != tc.waits {
					t.Errorf("walk before flags: %d", got)
				}
				return Result{Verdict: Matched}
			}
			h.start()
			h.settle()
			if got := count(); got != tc.waits {
				t.Fatal("first sleep with flags left", got)
			}
		})
	}
}

// An edit of the accounts has the full ones asked anew and wakes who waits, once.
// One that a server heard of before it led was seen to by the leader of then.
func TestAccountsEditedOnce(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	start := h.now()
	h.rec = &Reconcile{Credentials: func() map[string]string { return map[string]string{"p": "cred"} }, Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
		panic("unexpected account read")
	}}
	wait := core.SourceCooldownError{Until: start.Add(6 * time.Hour), Cause: core.ErrDownloadLimit}
	h.step = func(context.Context, keep.Job) Result {
		return Result{WaitProviderID: "p", WaitAccountFP: "a", Err: &wait}
	}
	full := func() (n int) {
		check(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_account_full`).Scan(&n))
		return n
	}
	if _, err := h.db.ExecContext(ctx, `INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, wait.Until.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitProviderID: "p", WaitAccountFP: "a", FlagAt: start.Add(24 * time.Hour), WaitUntil: wait.Until})
	r := Runner{Store: h.s, Reconcile: h.rec}
	r.AccountsChanged(ctx)
	h.rec.edited.Store(time.Now().Add(-editedFor - time.Minute).UnixNano())
	h.start()
	if h.settle(); full() != 1 || h.visited(j.ID) != 0 {
		t.Fatalf("an old edit: %d full, looked at %d times", full(), h.visited(j.ID))
	}
	r.AccountsChanged(ctx)
	if h.settle(); full() != 0 || h.visited(j.ID) != 1 {
		t.Fatalf("an edit: %d full, looked at %d times", full(), h.visited(j.ID))
	}
	for i, edit := range []func(){func() { r.AccountsChanged(ctx) }, func() { r.AccountsChanged(ctx) }, func() { r.SearchesChanged(ctx, "one"); r.SearchesChanged(ctx, "two") }} {
		edit() // each has it searched for, however often it was in vain within the hour (Vain)
		h.settle()
		if n := h.visited(j.ID); n != i+2 {
			t.Errorf("edit %d: looked at %d times", i+2, n)
		}
	}
	if got := must(h.view.Job(ctx, j.ID)); !got.FlagAt.Equal(start.Add(24*time.Hour)) || !got.WaitUntil.Equal(wait.Until) {
		t.Errorf("%+v", got)
	}
}

// Another set of sources, providers or profiles has the titles search anew that wait for an
// account, once. The accounts that are full stay so, and what is said first is no edit.
func TestSearchesChangedOnce(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	start := h.now()
	h.rec = &Reconcile{Credentials: func() map[string]string { return map[string]string{"p": "cred"} }, Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
		panic("unexpected account read")
	}}
	wait := core.SourceCooldownError{Until: start.Add(6 * time.Hour), Cause: core.ErrDownloadLimit}
	h.step = func(context.Context, keep.Job) Result {
		return Result{WaitProviderID: "p", WaitAccountFP: "a", Err: &wait}
	}
	must(h.db.ExecContext(ctx, `INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, wait.Until.UnixMilli()))
	j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitProviderID: "p", WaitAccountFP: "a", FlagAt: start.Add(24 * time.Hour), WaitUntil: wait.Until})
	r := Runner{Store: h.s, Reconcile: h.rec, Seasons: &Seasons{}}
	h.start()
	h.settle()
	for i, tc := range []struct {
		asks    string
		visited int
	}{{"one", 0}, {"one", 0}, {"two", 1}, {"two", 1}, {"one", 2}} {
		before := h.visited(j.ID)
		if r.SearchesChanged(ctx, tc.asks); tc.visited != before {
			h.settle() // the same again wakes nobody
		}
		if told := r.Seasons.edited.Swap(false); told != (tc.visited != before) {
			t.Errorf("%d: the seasons are told: %t", i, told)
		}
		if h.visited(j.ID) != tc.visited {
			t.Errorf("%d: looked at %d times, want %d", i, h.visited(j.ID), tc.visited)
		}
	}
	var full int
	if check(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_account_full`).Scan(&full)); full != 1 {
		t.Errorf("%d full", full)
	}
}

// A server that begins to lead sees to an edit, of the searches or the accounts, that it saw a
// short time before, for the one that led may not have. An older one was seen to.
func TestEditedBeforeATerm(t *testing.T) {
	for _, accounts := range []bool{false, true} {
		editedBeforeATerm(t, accounts, editedFor-time.Minute, 1)
		editedBeforeATerm(t, accounts, editedFor+time.Minute, 0)
	}
}

func editedBeforeATerm(t *testing.T, accounts bool, ago time.Duration, want int) {
	t.Helper()
	{
		h := newHarness(t)
		ctx := t.Context()
		h.rec = &Reconcile{Credentials: func() map[string]string { return map[string]string{"p": "cred"} }, Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
			panic("unexpected account read")
		}}
		wait := core.SourceCooldownError{Until: h.now().Add(6 * time.Hour), Cause: core.ErrDownloadLimit}
		h.step = func(context.Context, keep.Job) Result {
			return Result{WaitProviderID: "p", WaitAccountFP: "a", Err: &wait}
		}
		j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitProviderID: "p", WaitAccountFP: "a", WaitUntil: wait.Until})
		must(h.db.ExecContext(ctx, `INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, wait.Until.UnixMilli()))
		r := Runner{Store: h.s, Reconcile: h.rec}
		r.SearchesChanged(ctx, "one")
		if r.SearchesChanged(ctx, "two"); h.rec.anew.Load() == 0 {
			t.Fatal("the edit was not seen")
		}
		h.rec.anew.Store(time.Now().Add(-ago).UnixNano())
		if accounts {
			h.rec.anew.Store(0)
			if r.AccountsChanged(ctx); h.rec.edited.Load() == 0 {
				t.Fatal("the edit was not seen")
			}
			h.rec.edited.Store(time.Now().Add(-ago).UnixNano())
		}
		h.start()
		if h.settle(); h.visited(j.ID) != want {
			t.Errorf("an edit (of the accounts %t) %s before: looked at %d times, want %d", accounts, ago, h.visited(j.ID), want)
		}
	}
}

// A title waits for an account from when it first does: not from when it began to wait for a
// source, and through all that keeps the account from taking the add. That is the same for a pick.
func TestAccountWaitBegins(t *testing.T) {
	start := time.Unix(1900000000, 0)
	paused := func(d time.Duration) Result {
		return Result{WaitAccountFP: "a", WaitNeed: keep.NeedAdd, Err: &core.SourceCooldownError{Until: start.Add(d), Cause: core.ErrDownloadPaused}}
	}
	for _, reason := range []string{"", keep.ReasonPicked} {
		j := keep.Job{ID: 1, Kind: keep.JobAdd, Reason: reason}
		for _, step := range []struct {
			at    time.Duration
			r     Result
			since time.Duration
		}{
			{0, Result{Verdict: Retry, Err: &core.SourceCooldownError{Until: start.Add(20 * time.Minute), Cause: core.ErrSourceUnavailable}}, 0},
			{20 * time.Minute, paused(21 * time.Minute), 20 * time.Minute},
			{21 * time.Minute, Result{WaitAccountFP: "a", Err: core.ErrWaitingForSlot}, 20 * time.Minute},
			{22 * time.Minute, Result{WaitAccountFP: "b", Err: &core.SourceCooldownError{Until: start.Add(23 * time.Minute)}, Rests: true}, 20 * time.Minute},
			{23 * time.Minute, paused(time.Hour), 20 * time.Minute},
		} {
			j = resolve(j, event{now: start.Add(step.at), result: step.r})
			if got := j.WaitingSince.Sub(start); got != step.since || j.WaitsForAccount() != (step.at > 0) || j.Reason != reason {
				t.Fatalf("%q after %s: waits since %s, %+v", reason, step.at, got, j)
			}
		}
		if want := start.Add(20*time.Minute + 24*time.Hour); !j.FlagAt.Equal(want) {
			t.Errorf("%q warns at %s, want %s", reason, j.FlagAt, want)
		}
	}
}

package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What a crash left between the settings and the database is made good before the first
// job, also while Keep is off, and what somebody writes late before the next one.
func TestProfilesMoveBeforeJobs(t *testing.T) {
	h := newHarness(t)
	h.off.Store(true)
	h.profiles = func() []keep.ProfileMove { return []keep.ProfileMove{{From: "HD", To: "Full HD", Renamed: true}} }
	profile := func(id int64) string { return must(h.view.Get(t.Context(), id)).Profile }
	seen := make(chan string, 8)
	h.step = func(ctx context.Context, j keep.Job) Result {
		seen <- profile(j.KeepID)
		return Result{Verdict: Matched}
	}
	kept := func(n int64) keep.Keep {
		return must(h.s.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(n), Profile: "HD"}, reason))
	}
	first := kept(1)
	must(h.s.AddJob(t.Context(), keep.Job{KeepID: first.ID, Kind: keep.JobAdd}))
	h.start()
	h.idle()
	if got := profile(first.ID); got != "Full HD" || len(seen) != 0 {
		t.Fatalf("with Keep off %q, %d jobs", got, len(seen))
	}
	h.off.Store(false)
	h.s.Changed(t.Context())
	h.settle()
	if got := <-seen; got != "Full HD" {
		t.Errorf("the job ran with %q", got)
	}
	late := kept(2)
	must(h.s.AddJob(t.Context(), keep.Job{KeepID: late.ID, Kind: keep.JobAdd}))
	if got := <-seen; got != "Full HD" {
		t.Errorf("the late one ran with %q", got)
	}
	h.settle()
}

// A job of a title whose profile this server does not know, or not yet, waits and tries
// again, however often: it does not fail and nothing counts against it.
func TestUnknownProfileWaits(t *testing.T) {
	h := newHarness(t)
	h.step = func(context.Context, keep.Job) Result { return Result{Err: errors.New("no such quality profile")} }
	j := h.job(1, keep.Job{})
	h.start()
	s := h.settle()
	for n := 1; n <= 6; n++ {
		got := must(h.view.Job(t.Context(), j.ID))
		if h.visited(j.ID) != n || got.Status != keep.JobParked || got.Outcome == keep.JobExhausted || got.Adds != 0 || len(got.Attempts) != 0 || !got.WaitUntil.After(h.now()) || got.WaitUntil.After(h.now().Add(25*time.Hour)) {
			t.Fatalf("after %d tries (%d): %+v", n, h.visited(j.ID), got)
		}
		h.elapse(s)
		s = h.settle()
	}
}

// The titles of a version that has another profile get it before a job runs, also with Keep
// off, and also one that is written later with the former profile.
func TestVersionsAreFollowed(t *testing.T) {
	h := newHarness(t)
	h.off.Store(true)
	film := must(h.s.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(1), Profile: "HD", Versions: []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}}, reason))
	var now atomic.Pointer[string]
	now.Store(new("8K"))
	h.versions = func() []keep.Version { return []keep.Version{{ID: "uhd", Profile: *now.Load()}} }
	profile := func() string { return must(h.view.Find(t.Context(), film.TitleKey, keep.ScopeTitle, "uhd")).Profile }
	h.start()
	h.idle()
	if got := profile(); got != "8K" {
		t.Errorf("after the start %q", got)
	}
	must(h.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='4K' WHERE slot='uhd'`))
	h.s.Changed(t.Context())
	h.settle()
	if got := profile(); got != "8K" {
		t.Errorf("written with what was read before the change: %q", got)
	}
	now.Store(new("SD"))
	h.s.Changed(t.Context())
	h.settle()
	if got := profile(); got != "SD" {
		t.Errorf("after a change %q", got)
	}
}

// The other versions that a search was for have their turn right after it, whatever they wait
// for, and it is one in that round.
func TestTurnsWithinARound(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	film := must(h.s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1), Profile: "HD", Versions: []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}, {ID: "small", Profile: "SD"}}}, reason))
	jobs := map[string]int64{}
	for _, version := range []string{keep.AutoSlot, "uhd", "small"} {
		k := must(h.s.Find(ctx, film.TitleKey, keep.ScopeTitle, version))
		if of := must(h.s.Jobs(ctx, k.ID)); len(of) > 0 {
			jobs[version] = of[0].ID
		} else {
			jobs[version] = must(h.s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "b"})).ID
		}
	}
	later := h.now().Add(20 * time.Hour).UnixMilli()
	must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=?,due_at=? WHERE id=?`, later, later, jobs["small"]))
	must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting',outcome='waiting',wait_provider_id='p',wait_account_fp='a',wait_need='add',waiting_since=1,wait_until=?,due_at=? WHERE id=?`, later, later, jobs["uhd"]))
	var mu sync.Mutex
	var turns []string
	var made *Round
	h.step = func(ctx context.Context, j keep.Job) Result {
		mu.Lock()
		defer mu.Unlock()
		turns = append(turns, fmt.Sprint(j.ID, " ", false))
		r := Result{Verdict: NoRelease}
		if j.ID == jobs[keep.AutoSlot] {
			made = &Round{Versions: []keep.Job{must(h.view.Job(ctx, jobs["uhd"])), must(h.view.Job(ctx, jobs["small"]))}}
			r.Round = made
		}
		return r
	}
	h.join = func(j keep.Job, of *Round) Result {
		mu.Lock()
		defer mu.Unlock()
		turns = append(turns, fmt.Sprint(j.ID, " ", of == made))
		return Result{Verdict: NoRelease}
	}
	h.start()
	h.settle()
	mu.Lock()
	defer mu.Unlock()
	if want := []string{fmt.Sprint(jobs[keep.AutoSlot], " false"), fmt.Sprint(jobs["uhd"], " true"), fmt.Sprint(jobs["small"], " true")}; !slices.Equal(turns, want) {
		t.Errorf("%v, want %v", turns, want)
	}
}

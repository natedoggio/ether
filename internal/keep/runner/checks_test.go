package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// One look after the other, with a rest after each; none while somebody plays or
// Keep has nothing to do with Usenet.
func TestCheckLoop(t *testing.T) {
	h := newHarness(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: h.db}))
	for i := range 2 {
		k := must(h.view.Add(ctx, keep.Keep{TitleKey: core.MovieKey(int64(i + 1))}, keep.Reason{Reason: "owner"}))
		key := "nzb:" + strings.Repeat(string(rune('a'+i)), 64)
		hold := must(h.view.PutHold(ctx, keep.Hold{ReleaseID: key, Protocol: core.ProtocolUsenet, ContentKey: key, VaultKey: key}))
		check(t, h.view.PutRoute(ctx, keep.Route{HoldID: hold.ID, ProviderID: keep.UsenetProvider, AccountFP: "s", ItemID: keep.NZBItem("f.mkv"), Origin: keep.OriginServed, Status: keep.RoutePresent,
			Selection: keep.Selection{Paths: []string{"f.mkv"}}, SeenAt: epoch, CheckedAt: epoch, CheckAgain: epoch.Add(time.Duration(i+1) * time.Hour)}))
		check(t, h.view.Bind(ctx, keep.Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: hold.ID, FilePath: "f.mkv", FileSize: 9, BoundBy: keep.BoundByMatch}))
	}
	var set string
	var plays, gaveWay bool
	var broken error
	looks, took := 0, 20*time.Second
	type rest struct {
		wait time.Duration
		over chan time.Time
	}
	rests := make(chan rest)
	r := Runner{Store: h.s, Enabled: func() bool { return !h.off.Load() }, Checks: &Checks{
		Set: func() string { return set }, Playing: func() bool { return plays },
		Look: func(_ context.Context, _ *keep.Store, c keep.NZBCheck, on string) (keep.NZBResult, bool, error) {
			if looks++; on != set || c.File != "f.mkv" {
				t.Errorf("%q %+v", on, c)
			}
			h.clock.add(took)
			return keep.NZBResult{Answer: keep.NZBThere, Whole: true}, !gaveWay, broken
		}}, seams: &seams{now: h.clock.now, armChecks: func(wait time.Duration) (<-chan time.Time, func() bool) {
		over := make(chan time.Time)
		rests <- rest{wait, over}
		return over, func() bool { return true }
	}}}

	// Neither held back nor switched off is anything read.
	before := h.count()
	for _, off := range []bool{false, true} {
		h.off.Store(off)
		if set = ""; off {
			set = "s"
		}
		if wait, wakes, err := r.checkOne(ctx, h.s, &nzbFile{}); wait != 0 || !wakes || err != nil {
			t.Fatal(wait, wakes, err)
		}
	}
	if n := h.count(); n != before || looks != 0 {
		t.Fatal(n-before, "statements,", looks, "looks")
	}
	h.off.Store(false)

	wake, done := newSignal(), make(chan struct{})
	go func() { defer close(done); r.checkLoop(ctx, h.s, wake) }()
	sleeps := func(want time.Duration, wantLooks int) rest {
		t.Helper()
		select {
		case got := <-rests:
			if got.wait != want || looks != wantLooks {
				t.Fatalf("sleeps %v after %d looks, want %v after %d", got.wait, looks, want, wantLooks)
			}
			return got
		case <-time.After(hang):
			t.Fatal("does not sleep")
			return rest{}
		}
	}
	sleeps(time.Hour, 0)
	h.clock.add(time.Hour)
	plays = true
	wake.poke()
	playing := sleeps(time.Minute, 0)
	plays, gaveWay = false, true
	wake.poke() // and no wake goes on with it
	playing.over <- time.Time{}
	yielded := sleeps(time.Minute, 1)
	gaveWay, broken = false, errors.New("out of order")
	yielded.over <- time.Time{}
	failed := sleeps(retryFirst, 2)
	failed.over <- time.Time{}
	failed = sleeps(checkRest, 3) // twice for the same file: no answer, and the next one's turn
	broken = nil
	failed.over <- time.Time{}
	waits := sleeps(30*time.Minute, 3)
	h.clock.add(30 * time.Minute)
	waits.over <- time.Time{}
	rested := sleeps(checkRest, 4)
	rested.over <- time.Time{}
	sleeps(30*time.Minute-4*took, 4)
	set = "other" // asked of both, one after the other
	wake.poke()
	rested = sleeps(checkRest, 5)
	rested.over <- time.Time{}
	sleeps(checkRest, 6)
	stop()
	<-done
}

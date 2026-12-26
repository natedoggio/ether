package match

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// TestReduceMotion: how far the add's item is reaches the settlement from an
// answer about the item. Only an unfinished item has it, and the account's
// list says nothing of it.
func TestReduceMotion(t *testing.T) {
	const transfer, queue = debrid.ObservedTransfer, debrid.ObservedQueue
	const turn, waits = debrid.KeepPhaseTransfer, debrid.KeepPhaseWaits
	for _, tc := range []struct {
		name     string
		kind     debrid.ItemKind
		state    debrid.ObservedState
		phase    debrid.KeepPhase
		progress float64
		want     keep.Motion
	}{
		{"its turn, with a progress", 0, transfer, turn, 12.3456785, keep.Motion{State: keep.MotionTransferring, Told: true, Progress: 12345678}},
		{"nothing yet", 0, transfer, turn, 0, keep.Motion{State: keep.MotionTransferring, Told: true}},
		{"no progress told", 0, transfer, turn, -1, keep.Motion{State: keep.MotionTransferring}},
		{"it waits", 0, transfer, waits, 0, keep.Motion{State: keep.MotionWaiting, Told: true}},
		{"a progress alone", 0, transfer, 0, 7, keep.Motion{State: keep.MotionUnknown, Told: true, Progress: 7e6}},
		{"nothing said", 0, transfer, 0, -1, keep.Motion{State: keep.MotionUnknown}},
		{"a queue entry, which has no progress", queue, transfer, waits, -1, keep.Motion{State: keep.MotionWaiting}},
		{"failed", 0, debrid.ObservedFailed, 0, 7, keep.Motion{}},
		{"waits for its selection", 0, debrid.ObservedAwaitSelection, 0, 0, keep.Motion{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := rcDispatch(func(d *keep.Dispatch) { d.ItemID, d.State, d.Charged = "I1", keep.DispatchPending, true })
			if tc.kind == queue {
				d.ItemID, d.QueueID = "", "Q1"
			}
			ev := byIDAnswer(debrid.KeepPresent, rcHash, tc.state)
			ev.Lookup.Phase, ev.Lookup.Progress = tc.phase, tc.progress
			if got := Reduce(d, ev).Reading.Motion; got != tc.want {
				t.Errorf("%+v, want %+v", got, tc.want)
			}
		})
	}
	t.Run("in the list", func(t *testing.T) {
		d := rcDispatch(func(d *keep.Dispatch) { d.ItemID, d.State, d.Charged = "I1", keep.DispatchPending, true })
		ev := byIDAnswer(debrid.KeepGone, "", 0)
		ev.Reading = rcReading(debrid.CoverageComplete, nil, torrent("I2", transfer))
		if got := Reduce(d, ev).Reading; got.Item != keep.ItemTransfer || got.Motion != (keep.Motion{}) {
			t.Errorf("%+v", got)
		}
	})
	// Neither does one that the account refused to give in full: no add stalls
	// by it, and none has failed.
	for name, err := range map[string]error{"the login refused": debrid.ErrAuth, "told to wait": &core.SourceCooldownError{Until: rcAt.Add(time.Minute), Cause: debrid.ErrRateLimited}, "out of time": context.DeadlineExceeded} {
		t.Run("in a list in part, "+name, func(t *testing.T) {
			d := rcDispatch(func(d *keep.Dispatch) { d.ItemID, d.State, d.Charged = "I1", keep.DispatchPending, true })
			ev := byIDAnswer(debrid.KeepUnsupported, "", 0)
			for state, want := range map[debrid.ObservedState]keep.Reading{
				transfer:                {State: keep.ReadLookup, At: rcAt, Item: keep.ItemTransfer, ItemID: "I1"},
				debrid.ObservedFailed:   {State: keep.ReadFailed, At: rcAt},
				debrid.ObservedTooLarge: {State: keep.ReadFailed, At: rcAt},
			} {
				ev.Reading = rcReading(debrid.CoveragePartial, err, torrent("I1", state))
				if got := Reduce(d, ev).Reading; got != want {
					t.Errorf("state %v: %+v, want %+v", state, got, want)
				}
			}
		})
	}
}

// TestReduceTooLarge: a torrent larger than the account takes has failed there,
// whether the add's item says so by its id or in the list. That is this account's
// no, and says nothing of the torrent on another.
func TestReduceTooLarge(t *testing.T) {
	d := rcDispatch(func(d *keep.Dispatch) { d.ItemID, d.State, d.Charged = "I1", keep.DispatchPending, true })
	listed := byIDAnswer(debrid.KeepUnsupported, "", 0)
	listed.Reading = rcReading(debrid.CoverageComplete, nil, torrent("I1", debrid.ObservedTooLarge))
	for name, ev := range map[string]Evidence{"by id": byIDAnswer(debrid.KeepPresent, rcHash, debrid.ObservedTooLarge), "in the list": listed} {
		if got := Reduce(d, ev); got.Reading.Item != keep.ItemFailed || got.Reading.ItemID != "I1" || got.No != keep.NoTooLarge {
			t.Errorf("%s: %+v", name, got)
		}
		ev.Content.Dead = true
		if got := Reduce(d, ev); got.Reading.Item != keep.ItemUnusable || got.No != "" {
			t.Errorf("%s, dead content: %+v", name, got)
		}
	}
	listed.Reading = rcReading(debrid.CoveragePartial, debrid.ErrListIncomplete, torrent("I1", debrid.ObservedTooLarge))
	if got := Reduce(d, listed).Reading; got.State != keep.ReadPartial || got.Item != keep.ItemAbsent {
		t.Errorf("a list in part ends no add: %+v", got)
	}
	other := byIDAnswer(debrid.KeepPresent, rcHash, debrid.ObservedTooLarge)
	other.Reading = rcReading(debrid.CoverageComplete, nil, torrent("I2", debrid.ObservedTransfer))
	if got := Reduce(d, other).Reading; got.Item != keep.ItemTransfer || got.ItemID != "I2" {
		t.Errorf("another item is on its way: %+v", got)
	}
}

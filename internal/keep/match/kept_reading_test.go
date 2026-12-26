package match

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// The accounts a pass sees may have been read hours ago. An item is bound,
// followed or passed over by what its account says of it now: one that had not
// finished is asked for by its id, and one that ended is not held.
func TestMatchAsksForListedItems(t *testing.T) {
	const listedMoving, listedFinished = debrid.ObservedTransfer, debrid.ObservedFinished
	broken := errors.New("no answer")
	for _, tc := range []struct {
		name    string
		listed  debrid.ObservedState
		now     debrid.ObservedState
		err     error
		verdict runner.Verdict
		added   bool
	}{
		{"moving still", listedMoving, debrid.ObservedTransfer, nil, runner.Downloading, false},
		{"finished since", listedMoving, debrid.ObservedFinished, nil, runner.Matched, false},
		{"failed or gone since", listedMoving, debrid.ObservedFailed, nil, 0, true},
		{"no answer about it", listedMoving, debrid.ObservedUnknown, broken, runner.AccountUnreadable, false},
		{"finished", listedFinished, debrid.ObservedFinished, nil, runner.Matched, false},
		{"finished, gone since", listedFinished, debrid.ObservedFailed, nil, 0, true},
	} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, ", picked ", picked), func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				rows := rankedRows(1)
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rows[0]).encode()
					j = must(s.Store.UpdateJob(ctx, j))
				}
				hash := rows[0].TorrentInfoHash()
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
				a := s.Inventories(ctx)[0]
				files := a.Files
				a.Items = map[string][]debrid.KeepItem{hash: {{ID: "item", State: tc.listed}}}
				a.State = func(_ context.Context, h, id string) debrid.KeepLookup {
					if h != hash || id != "item" || tc.listed == listedFinished {
						t.Errorf("asked for %s %s", h, id)
					}
					return stateOf(h, tc.now, tc.err)
				}
				a.Files = func(ctx context.Context, h, id string) ([]debrid.KeepFile, error) {
					if tc.now == debrid.ObservedFailed {
						return nil, fmt.Errorf("read: %w", debrid.ErrGone)
					}
					return files(ctx, h, id)
				}
				a.Refresh = func(context.Context) debrid.KeepInventory { return a }
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
				added := false
				s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					check(t, authorize(ctx, id, q))
					added = true
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "new"}, nil
				}
				if r := s.NewPass().Run(ctx, j); !added && r.Verdict != tc.verdict || added != tc.added {
					t.Errorf("%v, added %t: %v", r.Verdict, added, r.Err)
				}
			})
		}
	}
}

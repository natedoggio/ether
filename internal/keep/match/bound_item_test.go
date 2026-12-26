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

// stateOf is a provider's answer about an item of hash; failed is gone.
func stateOf(hash string, state debrid.ObservedState, err error) debrid.KeepLookup {
	switch {
	case err != nil:
		return debrid.KeepLookup{Err: err}
	case state == debrid.ObservedFailed:
		return debrid.KeepLookup{Answer: debrid.KeepGone}
	}
	return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: hash, State: state}
}

func goneState(context.Context, string, string) debrid.KeepLookup {
	return debrid.KeepLookup{Answer: debrid.KeepGone}
}

// A torrent Keep has bound on an account is asked for by its id before another
// one is added, though the account's list does not reach it. Only the
// provider's word that it is gone lets the add go.
func TestMatchAsksForItemsKeepHasBound(t *testing.T) {
	broken := errors.New("no answer")
	for _, tc := range []struct {
		name    string
		account string // of the bound item
		noAdds  bool   // the account takes none
		now     debrid.ObservedState
		err     error
		verdict runner.Verdict
		asked   int
		added   bool
	}{
		{"there", "account", false, debrid.ObservedFinished, nil, runner.Matched, 1, false},
		{"moving again", "account", false, debrid.ObservedTransfer, nil, runner.Downloading, 1, false},
		{"gone", "account", false, debrid.ObservedFailed, nil, 0, 1, true},
		{"no answer", "account", false, debrid.ObservedUnknown, broken, runner.AccountUnreadable, 1, false},
		{"a state Ether does not know", "account", false, debrid.ObservedUnknown, nil, runner.AccountUnreadable, 1, false},
		{"guard: on another account", "another", false, debrid.ObservedFinished, nil, 0, 0, true},
		{"no answer, takes no adds", "account", true, debrid.ObservedUnknown, broken, 0, 1, true},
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
				h := must(s.Store.PutHold(ctx, keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: hash, ReleaseID: "earlier"}))
				check(t, s.Store.PutRoute(ctx, keep.Route{HoldID: h.ID, ProviderID: "one", AccountFP: tc.account, ItemID: "item", Origin: keep.OriginAdded, Status: keep.RoutePresent,
					Selection: keep.Selection{Paths: []string{"another.mkv"}}}))
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
				asked := 0
				a := s.Inventories(ctx)[0]
				a.NoAdds = tc.noAdds
				a.State = func(_ context.Context, h, id string) debrid.KeepLookup {
					if asked++; h != hash || id != "item" {
						t.Errorf("asked for %s %s", h, id)
					}
					return stateOf(h, tc.now, tc.err)
				}
				a.Refresh = func(context.Context) debrid.KeepInventory { return a }
				accounts := []debrid.KeepInventory{a}
				if tc.noAdds { // another account does
					o := a
					o.NoAdds, o.ProviderID, o.Fingerprint = false, "two", "other"
					accounts = append(accounts, o)
				}
				s.Inventories = func(context.Context) []debrid.KeepInventory { return accounts }
				added := false
				s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					check(t, authorize(ctx, id, q))
					added = true
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "new"}, nil
				}
				if r := s.NewPass().Run(ctx, j); !added && r.Verdict != tc.verdict || added != tc.added || asked != tc.asked {
					t.Errorf("%v, added %t, asked %d times: %v", r.Verdict, added, asked, r.Err)
				}
			})
		}
	}
}

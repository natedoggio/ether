package match

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A file in a replacement frame can have the same path but different size.
// Neither an ordinary match nor a new provider item can certify it.
func TestBindingFrame(t *testing.T) {
	for _, mode := range []string{"match", "private", "created", "adopt", "changed match", "changed created", "changed adopt"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rel := rankedRows(1)[0]
			rel.Private = mode == "private"
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{rel}, nil
			}
			a := s.Inventories(ctx)[0]
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				if mode == "adopt" || mode == "changed adopt" {
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item"}, nil
				}
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			if mode == "adopt" || mode == "changed adopt" {
				j = leaseJob(t, s, settle(t, s, j, s.NewPass().Run(ctx, j)))
			}
			if mode != "created" && mode != "changed created" {
				a.Items = map[string][]debrid.KeepItem{rel.InfoHash: {{ID: "item", State: debrid.ObservedFinished}}}
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			}
			r := s.NewPass().Run(ctx, j)
			if r.Release == nil {
				t.Fatal("no verified descriptor", r)
			}
			defer r.Release()
			changed := strings.HasPrefix(mode, "changed")
			if changed {
				must(s.Vault.Put(ctx, vault.TorrentRecord(rel, []vault.TorrentFile{{Path: member, Size: 7}}, nil)))
			}
			var err error
			if r.Settle != nil {
				_, err = s.Store.SettleDispatch(ctx, keep.Settler{Node: j.OwnerNode, Owner: j}, *r.Settle, runner.Continuation(r))
			} else {
				err = r.Publish(ctx, s.Store, j)
			}
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			if changed {
				if !errors.Is(err, keep.ErrStale) || b.HoldID != 0 {
					t.Fatal("replacement bound", b, err)
				}
				return
			}
			check(t, err)
			h := must(s.Store.Hold(ctx, b.HoldID))
			h.ReleaseID = "another episode"
			must(s.Store.PutHold(ctx, h))
			check(t, s.Store.RememberAccount(ctx, a.ProviderID, a.CredentialFP, a.Fingerprint, func() bool { return true }))
			configured := map[string]string{a.ProviderID: a.CredentialFP}
			page := must(s.Store.Page(ctx, 0, 1, keep.Evidence{Configured: configured}))
			row := page.Keeps[0].Rows[0]
			if row.State.Kind != keep.Ready || row.Hold.ReleaseID != rel.ID {
				t.Fatalf("page = %v, release = %q", row.State, row.Hold.ReleaseID)
			}
			m := &keep.Mirror{Configured: func() map[string]string { return configured }}
			runCtx, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); m.Run(runCtx, s.Store, nil, nil) }()
			for deadline := time.Now().Add(30 * time.Second); !m.Status().Built; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("Ready record not built", m.Status())
				}
			}
			stop()
			<-done
			if got := m.LookupAll(j.TitleKey, nil); len(got) != 1 || got[0].ReleaseID != rel.ID {
				t.Error("Ready record used another release", got)
			}
		})
	}
}

package runner_test

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The turn in which an upgrade gets its copy also removes the one that the title had. While
// somebody watches, the leader sleeps until it asks again. With Keep off nothing is removed.
func TestReplacedInTheLoop(t *testing.T) {
	for _, tc := range []struct {
		name          string
		playing, off  bool
		removed, left int
		sleeps        time.Duration
	}{
		{name: "removed", removed: 1},
		{name: "somebody watches", playing: true, left: 1, sleeps: 10 * time.Minute},
		{name: "switched off since", off: true, left: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, w := t.Context(), newPostsWorld(t, 1)
			w.store.IndexList(func() keep.ListAccounts {
				return keep.ListAccounts{Configured: map[string]string{keep.UsenetProvider: w.set, "one": "c"}}
			})
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := w.db.ExecContext(ctx, q, args...); err != nil {
					t.Fatal(err)
				}
			}
			ok := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			const hash = "00000000000000000000000000000000000000aa"
			k, err := w.store.Find(ctx, core.MovieKey(1), keep.ScopeTitle, keep.AutoSlot)
			ok(err)
			var nzb string
			ok(w.db.QueryRowContext(ctx, `SELECT content_key FROM keep_holds`).Scan(&nzb))
			old, err := w.store.PutHold(ctx, keep.Hold{ReleaseID: "old", Protocol: core.ProtocolTorrent, ContentKey: hash, VaultKey: "bt:" + hash, Name: "Old"})
			ok(err)
			ok(w.store.RememberAccount(ctx, "one", "c", "a", func() bool { return true }))
			exec(`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,5,'','',0,0,0,'','{}')`, "bt:"+hash)
			exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,seen_at,updated_at,claim_id) VALUES(?,'one','a','item','{"all":true}','added','present',1,1,'claim')`, old.ID)
			exec(`UPDATE keep_bindings SET hold_id=?,payload_crc=5`, old.ID)
			exec(`UPDATE keep_routes SET next_due=NULL WHERE provider_id=?`, keep.UsenetProvider) // nobody has the NZB any more
			exec(`UPDATE keep_holds SET attached=1 WHERE id=?`, old.ID)
			exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			j, err := w.store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, ResumeRelease: `{"answer":[{"v":1,"release":"x","content":"c"}]}`})
			ok(err)
			exec(`UPDATE keep_jobs SET kind='upgrade',batch='press' WHERE id=?`, j.ID)

			on, removed := true, 0
			wait := runner.SleepsAfter(ctx, runner.Runner{Store: w.store, Enabled: func() bool { return on }, AddsOn: func() bool { return true },
				Cluster: cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil),
				Replaced: &runner.Replaced{Goes: func(string) (bool, bool) { return true, true }, Playing: func() bool { return tc.playing }, Set: func() string { return w.set },
					Remove: func(ctx context.Context, c debrid.Replaced) (debrid.CleanupResult, error) {
						if err := c.Last(ctx, func(context.Context) error { return nil }); err != nil {
							return debrid.CleanupResult{Outcome: debrid.CleanupNotSent}, err
						}
						if removed++; c.ClaimID != "claim" || c.Old.ID != "item" || c.Old.Hash != hash || len(c.Old.Files) != 1 || c.New.ID != "" {
							t.Errorf("asked to remove %+v", c)
						}
						return debrid.CleanupResult{Outcome: debrid.CleanupRemoved}, nil
					}},
				NewPass: func(s *keep.Store) runner.Step {
					return stepFunc(func(ctx context.Context, j keep.Job) runner.Result {
						b := keep.Binding{FilePath: "f.mkv", FileSize: 9, BoundBy: keep.BoundByMatch, Better: core.KeepWhyQuality, Beside: j.BindingRevision}
						if !b.Verify(ctx, w.vault, vault.Key(nzb)) {
							t.Error("not covered")
						}
						if err := s.Publish(ctx, j, keep.Hold{ReleaseID: "0", Protocol: core.ProtocolUsenet, ContentKey: nzb, VaultKey: nzb, Name: "New"},
							keep.Route{ProviderID: keep.UsenetProvider, AccountFP: w.set, ItemID: keep.NZBItem("f.mkv"), Origin: keep.OriginServed, Status: keep.RoutePresent,
								Selection: keep.Selection{Paths: []string{"f.mkv"}}, SeenAt: w.now, CheckedAt: w.now, CheckAgain: w.now.Add(48 * time.Hour)}, b); err != nil {
							t.Error(err)
						}
						on = !tc.off
						return runner.Result{Verdict: runner.Matched}
					})
				}}, func() time.Time { return w.now })
			var gone, told, waits int
			ok(w.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM keep_routes WHERE item_id='item' AND status='gone'),(SELECT COUNT(*) FROM keep_history WHERE event IN ('old-removed','old-stays')),(SELECT COUNT(*) FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE h.content_key=?)`, nzb).Scan(&gone, &told, &waits))
			if waits != 1 {
				t.Fatal("the upgrade came to nothing")
			}
			if removed != tc.removed || gone != tc.removed || told != tc.removed {
				t.Errorf("removed %d times, %d items gone, %d events", removed, gone, told)
			}
			if tc.sleeps > 0 && wait != tc.sleeps {
				t.Errorf("sleeps %s", wait)
			}
			if _, now, at := w.store.NextReplaced(w.now); (now || !at.IsZero()) != (tc.left > 0) {
				t.Errorf("waits %v until %s", now, at)
			}
		})
	}
}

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
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// TestPackListedAgain: both titles of a pack are lost with its item, and the
// account then lists the torrent under a new one. A search for the first
// title records all its files. An account reading that is not told the
// second one's size records the first alone and asks again, until a later
// answer says it or that title is searched. None of it adds anything.
func TestPackListedAgain(t *testing.T) {
	const first = "Signal.S01E01.mkv"
	for _, by := range []string{"a search", "readings", "its own search"} {
		t.Run(by, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			s := keep.NewStore(db, nil)
			now := executionTime
			s.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			check(t, s.RememberAccount(ctx, "p", "cred", "user", func() bool { return true }))
			item := "old"
			src := Sources{Vault: must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})), Store: s, RemovalStarted: noRemoval,
				Inventories: func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "user", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: item, State: debrid.ObservedFinished}}},
						Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
							return []debrid.KeepFile{file(first), file(member)}, nil
						}}}
				}}
			run := func(n int, j keep.Job) {
				t.Helper()
				title, rel := episode, pack
				title.Episode, title.Key = n, core.EpisodeKey(2, 1, n)
				rel.Target = &core.ReleaseTarget{Season: 1, Episode: n}
				src.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &title, nil }
				src.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					return []core.Release{rel}, nil
				}
				j = leaseJob(t, src, j)
				if j = finish(t, src, j, src.NewPass().Run(ctx, j)); j.Status != keep.JobDone || j.Adds != 0 {
					t.Fatalf("episode %d: %+v", n, j)
				}
			}
			states := func(when, want string) {
				t.Helper()
				got := ""
				for _, k := range must(s.Page(ctx, 0, 9, keep.Evidence{Configured: map[string]string{"p": "cred"}})).Keeps {
					got += k.Rows[0].State.String() + " "
				}
				if got != want {
					t.Errorf("%s: %s, want %s", when, got, want)
				}
			}
			read := func(second keep.CopyFact, ids ...string) {
				t.Helper()
				now = now.Add(7 * time.Hour)
				l := keep.Listing{Items: map[string]keep.ListedCopy{}, CanMiss: true, Current: func() bool { return true },
					CopyFacts: func(_, _ string, bound []keep.BoundFile) []keep.CopyFact {
						out := make([]keep.CopyFact, len(bound))
						for i, b := range bound {
							if out[i] = keep.CopyHas; b.Path == member {
								out[i] = second
							}
						}
						return out
					}}
				l.Items["other"] = keep.ListedCopy{Hash: strings.Repeat("b", 40), Status: keep.RoutePresent} // an empty account loses nothing
				for _, id := range ids {
					l.Items[id] = keep.ListedCopy{Hash: fixtureHash, Status: keep.RoutePresent}
				}
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "user")), l))
			}
			act := func(n int, a keep.Action) error {
				key := core.EpisodeKey(2, 1, n)
				if _, err := (keep.Service{Store: s}).Act(ctx, keep.Principal{ID: 1, Owner: true}, key, a); err != nil {
					return err
				}
				var id int64
				check(t, db.QueryRowContext(ctx, `SELECT MAX(id) FROM keep_jobs WHERE title_key=?`, key).Scan(&id))
				run(n, must(s.Job(ctx, id)))
				return nil
			}
			for n := 1; n <= 2; n++ {
				k := must(s.Add(ctx, keep.Keep{TitleKey: core.EpisodeKey(2, 1, n)}, keep.Reason{Reason: "owner"}))
				run(n, must(s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})))
			}
			const ready, lost = "ready ", "not-held/waiting "
			states("kept", ready+ready)
			read(keep.CopyHas)
			read(keep.CopyHas)
			states("after two misses", lost+lost)
			item = "new"
			if err := act(2, keep.ActionRetry); !errors.Is(err, keep.ErrNotEligible) {
				t.Errorf("a lost title has nothing to retry, got %v", err)
			}
			if by == "a search" {
				check(t, act(1, keep.ActionSearch))
				states("the first one searched", ready+ready)
				return
			}
			read(keep.CopyUnknown, "new")
			read(keep.CopyUnknown, "new")
			states("the second one's size not said", ready+lost)
			if by == "its own search" {
				check(t, act(2, keep.ActionSearch))
				states("the second one searched", ready+ready)
				return
			}
			read(keep.CopyHas, "new")
			states("the size said", ready+ready)
		})
	}
}

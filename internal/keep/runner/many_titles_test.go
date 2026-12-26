package runner_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Many titles are kept at once whose torrents a service holds cached, while three viewers
// each start a film of their own every hour. All of them are there in the time that the
// adds a minute take which Keep has on the account, and nothing else holds them up. What a
// person keeps meanwhile goes before them. While no add can leave nobody searches.
func TestManyTitlesAtTheAccountsPace(t *testing.T) {
	const titles = 100
	for _, tc := range []struct {
		name, kind string
		hints      int // an earlier search says that every so many are cached; 0: none
		perMinute  int
	}{
		{"TorBox", config.DebridTorBox, 0, 31},                      // 125 requests, four for each
		{"Real-Debrid, all hinted", config.DebridRealDebrid, 1, 20}, // 60 requests, three for each here
		{"Real-Debrid, half of them hinted", config.DebridRealDebrid, 2, 5},
		{"Real-Debrid, none hinted", config.DebridRealDebrid, 0, 2}, // at the pace of any add there
		{"AllDebrid", config.DebridAllDebrid, 0, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			a := &countedAccount{kind: tc.kind, seen: map[string]int{}, sent: map[string]int{}, at: time.UnixMilli(1_900_000_000_000)}
			db := store.OpenTest(t)
			if store.DialectOf(db) != store.SQLite {
				t.Skip("the pace does not depend on the database")
			}
			st := keep.NewStore(db, a.now)
			st.SetDatabaseClock(func(context.Context) (time.Time, error) { return a.now(), nil })
			v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
			check(t, err)
			add := func(id int, list bool) int64 {
				k, err := st.Add(ctx, keep.Keep{TitleKey: core.MovieKey(int64(id)), Profile: "HD"}, keep.Reason{Reason: keep.ReasonOwner, Source: "1"})
				check(t, err)
				if list { // only a list's own turn writes this reason
					_, err = db.ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, k.ID)
					check(t, err)
				}
				j, err := st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "b"})
				check(t, err)
				return j.ID
			}
			for i := range titles {
				add(i+1, true)
			}
			const install = "0123456789abcdef0123456789abcdef"
			svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: tc.kind, Enabled: true, APIKey: "test-key-123"}}},
				debrid.Options{DB: db, InstallID: install, Now: a.now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
					ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: a}, ReadyPolls: 1, PollInterval: time.Millisecond}})
			t.Cleanup(svc.Close)
			check(t, svc.SetKeepAdds(true, tc.kind))
			yes, searches := func() bool { return true }, 0
			r := runner.Runner{Store: st, Enabled: yes,
				NewPass: match.Sources{Store: st, Vault: v, InstallID: install, Download: yes,
					Title: func(_ context.Context, k core.RatingKey) (*core.Title, error) {
						return &core.Title{Key: k, Type: core.TypeMovie, Title: "Film", Year: 1999}, nil
					},
					Search: func(ctx context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
						searches++
						row := core.Release{ID: fmt.Sprintf("r%d", title.Key), IndexerID: "idx", Name: "Film.1999.1080p", Size: 2_000_000_000, Protocol: core.ProtocolTorrent, InfoHash: fmt.Sprintf("%040x", int64(title.Key))}
						if tc.hints > 0 && int(title.Key)%tc.hints == 0 {
							hint := row
							hint.DebridCached = []string{tc.kind}
							svc.ApplyHints(ctx, []core.Release{hint})
						}
						return []core.Release{row}, nil
					},
					Inventories: svc.KeepInventories, Add: svc.AcquireForKeep, ResumeSelection: svc.ResumeKeepSelection,
					Claim: svc.ReadKeepClaim, RemovalStarted: svc.KeepAdoptionRemovalStarted, AddIn: svc.KeepAddIn,
				}.LeaderPass,
				Reconcile: &runner.Reconcile{Credentials: svc.KeepCredentials, Observe: svc.ObserveKeepAccount, RemovalStarted: svc.KeepAdoptionRemovalStarted,
					Evidence: match.ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Last: svc.LastKeepReading, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: st.DatabaseTime, Download: yes, Content: match.Content(v, nil)}.Pass}}
			began, played, turn := a.now(), 0, runner.TermNext(r, "node")
			var person int64 // the job of a title that a person keeps when the line is there already
			var asked time.Time
			for open := titles; open > 0; {
				if hour := int(a.now().Sub(began) / time.Hour); hour >= played/3 {
					for range 3 {
						played++
						hash := fmt.Sprintf("%040x", 1<<40+played)
						_, err := svc.Acquire(core.WithExplicitPlay(ctx), core.Release{ID: hash, Name: "Film.1999.1080p", Protocol: core.ProtocolTorrent, InfoHash: hash, Size: 2_000_000_000})
						if err != nil && !errors.Is(err, debrid.ErrPending) {
							t.Fatal(err)
						}
					}
				}
				next, err := turn(ctx)
				check(t, err)
				if person == 0 {
					person, asked = add(titles+1, false), a.now()
				} else if !asked.IsZero() {
					if j, err := st.Job(ctx, person); err != nil || j.Status == keep.JobDone {
						check(t, err)
						asked = time.Time{}
					} else if waits := a.now().Sub(asked); waits > 90*time.Second {
						t.Fatalf("a person waits %s behind a list: %+v", waits, j)
					}
				}
				var due int64
				check(t, db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(due_at),0) FROM keep_jobs WHERE status<>'done'`).Scan(&open, &due))
				at := time.UnixMilli(due)
				if !next.IsZero() && next.Before(at) {
					at = next // the line has its turn
				}
				if at.After(a.now()) {
					a.advance(at.Sub(a.now()))
				}
				if a.now().Sub(began) > 1000*time.Hour {
					t.Fatalf("%d are open", open)
				}
			}
			took := a.now().Sub(began)
			t.Logf("%s: %d titles in %s, %d searches", tc.name, titles, took.Round(time.Minute), searches)
			// One for each, and a few that are told only then how long their add has to wait.
			if most := titles * 5 / 4; searches > most {
				t.Errorf("%d searches, want %d at most", searches, most)
			}
			// A title that found the minute used up asks again within ten.
			if most := titles*time.Minute/time.Duration(tc.perMinute) + 12*time.Minute; took > most {
				t.Errorf("%d titles in %s, want %s at most", titles, took, most)
			}
		})
	}
}

package runner_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Whoever a job is for decides which part of a source's day its searches and its downloads
// may use, whoever runs its step and however.
func TestWhoPaysASource(t *testing.T) {
	const people, nobody = "people", "nobody"
	nzb := keep.Pick{Version: 1, Protocol: keep.UsenetProtocol, Source: "news", Release: "a", GUID: "a", Link: "https://news.invalid/a", Name: "Show.S01E01.1080p.WEB.H264-GRP"}
	for _, tc := range []struct {
		name   string
		reason string
		job    keep.Job
		want   []string // its download, and its search if it makes one
	}{
		{"kept by a person", keep.ReasonOwner, keep.Job{Kind: keep.JobAdd, Batch: "b"}, []string{"download " + people, "search " + people}},
		{"kept by a list", keep.ReasonList, keep.Job{Kind: keep.JobAdd, Batch: "b"}, []string{"download " + nobody, "search " + nobody}},
		{"kept by a list, and pressed for", keep.ReasonList, keep.Job{Kind: keep.JobRetry, Batch: "b"}, []string{"download " + people, "search " + people}},
		{"one of many that are searched for", keep.ReasonOwner, keep.Job{Kind: keep.JobRetry, Batch: "list-b"}, []string{"download " + nobody, "search " + nobody}},
		{"of a person's season", keep.ReasonOwner, keep.Job{Kind: keep.JobSeason, ResumeRelease: nzb.Encode()}, []string{"download " + nobody}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, now := t.Context(), store.OpenTest(t), time.UnixMilli(1_900_000_000_000)
			clock := func() time.Time { return now }
			st := keep.NewStore(db, clock)
			st.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
			check(t, err)
			key := core.EpisodeKey(1, 1, 1)
			var k keep.Keep
			if tc.job.Kind == keep.JobSeason {
				show, err := st.Add(ctx, keep.Keep{TitleKey: core.ShowKey(1), Scope: keep.ScopeShow, Profile: "HD"}, keep.Reason{Reason: tc.reason, Source: "1"})
				check(t, err)
				_, _, err = st.ReconcileShow(ctx, show.ID, func(context.Context, core.RatingKey) (core.EpisodeList, error) {
					return core.EpisodeList{Show: core.ShowKey(1), Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: 1, Whole: true}},
						Episodes: []core.ListedEpisode{{Key: key, Season: 1, Episode: 1, AirDate: now.AddDate(-1, 0, 0)}}}, nil
				}, 50)
				check(t, err)
				k, err = st.Find(ctx, key, keep.ScopeTitle, keep.AutoSlot)
				check(t, err)
			} else {
				k, err = st.Add(ctx, keep.Keep{TitleKey: key, Profile: "HD"}, keep.Reason{Reason: keep.ReasonOwner, Source: "1"})
				check(t, err)
				_, err = db.ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, tc.reason, k.ID)
				check(t, err)
			}
			// The season makes its job itself, and that is not here.
			kind := tc.job.Kind
			if tc.job.KeepID = k.ID; kind == keep.JobSeason {
				tc.job.Kind = keep.JobAdd
			}
			j, err := st.AddJob(ctx, tc.job)
			check(t, err)
			_, err = db.ExecContext(ctx, `UPDATE keep_jobs SET kind=?,resume_release=? WHERE id=?`, kind, tc.job.ResumeRelease, j.ID)
			check(t, err)

			var asked []string
			by := func(what string, alone bool) {
				who := people
				if alone {
					who = nobody
				}
				asked = append(asked, what+" "+who)
			}
			row := core.Release{ID: "a", IndexerID: "news", GUID: "a", NZBURL: nzb.Link, Name: nzb.Name, Size: 1 << 30, Protocol: core.ProtocolUsenet, Target: &core.ReleaseTarget{Season: 1, Episode: 1}}
			yes := func() bool { return true }
			r := runner.Runner{Store: st, Enabled: yes, AddsOn: yes, NewPass: match.Sources{Store: st, Vault: v, InstallID: "0123456789abcdef0123456789abcdef", Download: yes,
				Add: func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
					return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
				},
				Claim: func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
					return debrid.KeepClaim{}, false, nil
				},
				Title: func(_ context.Context, k core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: k, Type: core.TypeEpisode, Title: "Show", Season: 1, Episode: 1}, nil
				},
				Search: func(ctx context.Context, _ *core.Title, _ core.KeepAsker) ([]core.Release, error) {
					by("search", core.ListSearch(ctx))
					return []core.Release{row}, nil
				},
				Offered: func(context.Context, *core.Title, core.KeepAsker, core.Release) ([]core.Release, error) {
					return []core.Release{row}, nil
				},
				RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil },
				Inventories:    func(context.Context) []debrid.KeepInventory { return nil },
				Usenet: &match.Usenet{Set: func() string { return "set" }, Playing: func() bool { return false },
					SameQuality: func(string, core.Release, core.Release) bool { return true },
					Names:       func(r core.Release) (string, []string) { return r.IndexerID, []string{r.ID} },
					Stored:      func(context.Context, core.Release) (vault.Key, error) { return "", nil },
					Fetch: func(ctx context.Context, _ core.Release) (vault.Key, error) {
						by("download", core.KeepGrabFrom(ctx).Unattended())
						return "", errors.New("the day is over")
					},
					End: func(error, bool) (core.KeepFetchEnd, time.Time) { return core.KeepFetchDay, now.Add(time.Hour) }},
			}.LeaderPass}
			check(t, runner.TurnOnce(ctx, r, "node"))
			slices.Sort(asked) // it can look a second time
			if asked = slices.Compact(asked); !slices.Equal(asked, tc.want) {
				var how string
				check(t, db.QueryRowContext(ctx, `SELECT status||' '||outcome||' '||reason||' '||CAST(attempts AS TEXT) FROM keep_jobs WHERE id=?`, j.ID).Scan(&how))
				t.Errorf("%v, want %v; %s", asked, tc.want, fmt.Sprint(how))
			}
		})
	}
}

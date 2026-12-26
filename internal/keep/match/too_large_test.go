package match

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A torrent larger than an account takes is that account's no and nothing more,
// at the add, when its item is read right after it, and in a later reading. The
// release is not spent: the next account has its turn, for a pick too, and no other
// title asks the first for it for a week.
func TestTooLargeIsOneAccountsNo(t *testing.T) {
	rd, ad, tb := config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox
	magnet := func(status int) string {
		return fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":77,"hash":"%s","statusCode":%d}]}}`, rankedHash(0), status)
	}
	const large = 8 // AllDebrid's status for it
	for _, tc := range []struct {
		name, first, second string
		add                 func() (int, string) // the first account's answer to the add
		item, later         int                  // its item's status then, and in a later reading
	}{
		{"Real-Debrid, at the add", rd, tb, func() (int, string) { return 413, `{"error":"torrent_too_big","error_code":29}` }, 0, 0},
		{"TorBox, at the add", tb, ad, func() (int, string) {
			return 400, `{"success":false,"error":"DOWNLOAD_TOO_LARGE","detail":"too large"}`
		}, 0, 0},
		{"AllDebrid, at the add", ad, tb, func() (int, string) {
			return 200, `{"status":"error","error":{"code":"MAGNET_TOO_LARGE","message":"too large"}}`
		}, 0, 0},
		{"AllDebrid, right after it", ad, tb, func() (int, string) {
			return 200, `{"status":"success","data":{"magnets":[{"id":77,"ready":false}]}}`
		}, large, 0},
		{"AllDebrid, in a later reading", ad, tb, func() (int, string) {
			return 200, `{"status":"success","data":{"magnets":[{"id":77,"ready":false}]}}`
		}, 1, large},
	} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, picked %t", tc.name, picked), func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
				s.Download = func() bool { return true }
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					j = must(s.Store.UpdateJob(ctx, j))
				}
				now, first, second, status := executionTime, 0, 0, tc.item
				adds := map[string]string{rd: "/torrents/addMagnet", ad: "/v4/magnet/upload", tb: "/torrents/createtorrent"}
				svc := accounts(t, s, &now, scriptedProvider(t, s, j, tc.second, "ready", &second), func(r *http.Request) (int, string, bool) {
					switch {
					case r.URL.Path == adds[tc.first]:
						first++
						code, body := tc.add()
						return code, body, true
					case tc.first == ad && r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") != "":
						return 200, magnet(status), true
					}
					return 0, "", false
				}, tc.first, tc.second)
				s.Inventories, s.Add, s.Claim = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim
				step := func() { // as leading
					j = leaseJob(t, s, j)
					r := s.NewPass().Run(leading(t, s), j)
					j = settle(t, s, j, r)
				}
				step()
				if tc.later != 0 {
					if j.Outcome != keep.JobDownloading {
						t.Fatalf("not on its way: %+v", j)
					}
					status, now = tc.later, now.Add(keep.DownloadRecheck)
					d := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0]
					in, err := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem,
						Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime}.Pass()(ctx, d)
					check(t, err)
					must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
					j = must(s.Store.Job(ctx, j.ID))
				}
				if first != 1 || second != 0 || j.Status != keep.JobParked || j.Adds != 1 || keep.Spent(j.Attempts, "r000", rankedHash(0)) {
					t.Fatalf("%d and %d adds: %+v", first, second, j)
				}
				fp := must(s.Store.AccountIdentity(ctx, "account-0", svc.KeepCredentials()["account-0"]))
				out := must(s.Store.Exclusions(ctx, keep.Job{}, []string{fp}, []string{rankedHash(0)}, now))
				if x := out[keep.OpenContent{ContentKey: rankedHash(0), AccountFP: fp}]; x.Reason != keep.NoTooLarge || !x.Until.Equal(now.Add(keep.ExcludedFor)) {
					t.Errorf("left out: %+v", out)
				}
				if step(); first != 1 || second != 1 {
					t.Errorf("then %d and %d adds: %+v", first, second, j)
				}
			})
		}
	}
}

// A pack that is listed with the size of the one file is too large. That size says
// nothing: an episode of its own that is larger than it is asked for.
func TestTooLargePackBesideAnEpisode(t *testing.T) {
	const gb = 1 << 30
	for _, file := range []string{"Signal.S01E02.mkv", ""} { // without it the size is the torrent's
		s, j := execution(t)
		rows := rankedRows(2)
		rows[0].Name, rows[0].Size = "Signal.S01.1080p", 4*gb
		rows[0].Target = &core.ReleaseTarget{Season: 1, Episode: 2, FileName: file}
		rows[1].Size = 8 * gb
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
		h := newHousehold(t, &s, "one")
		h.answer["one"] = func() (bool, error) {
			if len(h.sent) == 0 {
				return true, debrid.ErrTooLarge
			}
			return true, nil
		}
		if j = follow(t, s, j); (len(h.sent) == 2) != (file != "") {
			t.Errorf("file %q: sent %d: %+v", file, len(h.sent), j)
		}
	}
}

// An account that found a release too large is not asked for one as large or larger in
// the same job, so any number of those does not use up the ten: a smaller one has its
// turn, at once and weeks later. A pick has failed. One account or two are the same.
func TestTooLargeForAll(t *testing.T) {
	const gb = 1 << 30
	for _, accounts := range [][]string{{"one"}, {"one", "two"}} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v, picked %t", accounts, picked), func(t *testing.T) {
				s, j := execution(t)
				rows := rankedRows(15)
				for i := range rows {
					rows[i].Size = int64(60+i) * gb
				}
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					j = must(s.Store.UpdateJob(t.Context(), j))
				}
				h := newHousehold(t, &s, accounts...)
				for _, id := range accounts {
					h.answer[id] = says(true, debrid.ErrTooLarge)
				}
				j = h.followFor(j, 28*24*time.Hour)
				if !slices.Equal(h.sent, accounts) || (j.Status == keep.JobFailed) != picked || j.Adds != len(accounts) {
					t.Fatalf("sent %v: %+v", h.sent, j)
				}
				if picked {
					return
				}
				small := rankedRows(17)[15:]
				small[0].Size, small[1].Size = 59*gb, 20*gb
				rows, h.sent = append(rows, small...), nil
				h.answer["one"] = func() (bool, error) {
					if len(h.sent) == 0 {
						return true, debrid.ErrTooLarge
					}
					return true, nil
				}
				h.now = h.now.Add(24 * time.Hour)
				j = follow(t, s, j)
				if h.took(j, "one"); j.Adds != 2*len(accounts)+1 || len(h.sent) != len(accounts)+1 {
					t.Errorf("then sent %v: %+v", h.sent, j)
				}
			})
		}
	}
}

package match

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// uaAccount is what reconciliation finds on the account of an open add:
// its listing (Coverage, Rows), the by-id answer for a recorded item, the
// add's claims record and whether the account is still configured.
type uaAccount struct {
	cov     debrid.Coverage
	rows    []debrid.ObservedItem
	lookup  debrid.KeepLookup
	claim   *debrid.KeepClaim
	removed bool
	// presenceOnly: the provider's listing cannot prove absence.
	presenceOnly bool
	observed     int
	lookedUp     int
}

func (a *uaAccount) sources(s Sources) ReconcileSources {
	return ReconcileSources{
		Configured: func(string, string, string) bool { return !a.removed },
		Observe: func(ctx context.Context, providerID string, clock func(context.Context) (time.Time, error)) debrid.Observation {
			a.observed++
			o := debrid.Observation{ProviderID: providerID, Kind: "realdebrid", AccountFP: "account", CredentialFP: "cred", At: must(clock(ctx)),
				Coverage: a.cov, Absence: !a.presenceOnly, Rows: a.rows, Current: func() bool { return true }}
			if a.cov == debrid.CoverageFailed {
				o.Err = errors.New("provider down")
			}
			return o
		},
		Lookup: func(context.Context, string, string, debrid.ItemKind, string) debrid.KeepLookup {
			a.lookedUp++
			return a.lookup
		},
		Claim: func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
			if a.claim != nil {
				return *a.claim, true, nil
			}
			return debrid.KeepClaim{}, false, nil
		},
		Clock: s.Store.DatabaseTime,
	}
}

// The owner's rule for an add whose send is uncertain, from the add through
// reconciliation to the job's next run. The account is checked for the
// add's own item (by id or claim). There: followed or adopted. Another
// add's finished or downloading item closes the add, and the job goes on
// with that item. A clean miss
// of an add never seen on the account, by a listing with the provider's
// authority to prove absence and begun after the send window
// ("unconfirmed-miss", read twice: the first reading waits), sends the same
// release again at once; the third such miss of a release in one job
// spends it and the next candidate is tried. Without that authority the
// miss spends the release, as before. A miss of an add that was
// seen (a recorded item, or an answered claim naming one) and an account
// removed from configuration spend the release as before. While the check
// cannot be made the add stays open and nothing is sent. A recorded id
// that now names other content is checked by hash in the account's
// reading; a failed by-id lookup is not. Every miss is charged once.
func TestUncertainAddRule(t *testing.T) {
	uncertain := func(int) debrid.KeepReceipt { return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepUncertain} }
	pending := func(int) debrid.KeepReceipt {
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}
	}
	miss := uaAccount{cov: debrid.CoverageComplete}
	held := []debrid.ObservedItem{{Kind: debrid.ObservedTorrent, ID: "item2", Hash: rankedHash(0), State: debrid.ObservedTransfer}}
	odd := func(hash string) uaAccount {
		return uaAccount{cov: debrid.CoverageComplete, rows: []debrid.ObservedItem{{Kind: debrid.ObservedTorrent, ID: "odd", Hash: hash, State: debrid.ObservedUnknown}}}
	}
	for _, tc := range []struct {
		name       string
		candidates int
		receipt    func(int) debrid.KeepReceipt
		account    []uaAccount // one per reconciliation, after each send
		sends      []string    // every release sent, the final run's included
		open       string      // the add left open at the end, following this item ("-": no item)
		verdict    runner.Verdict
		outcomes   []string
		observed   int // account readings the last reconciliation took, the premature-absence gate's included
		adds       int // charged sends, when not one per recorded outcome
	}{
		{name: "unconfirmed miss: the same release again", candidates: 3, receipt: uncertain, account: []uaAccount{miss},
			sends: []string{"r000", "r000"}, outcomes: []string{"unconfirmed-miss"}, observed: 3},
		{name: "two unconfirmed misses: the same release a third time", candidates: 3, receipt: uncertain, account: []uaAccount{miss, miss},
			sends: []string{"r000", "r000", "r000"}, outcomes: []string{"unconfirmed-miss", "unconfirmed-miss"}, observed: 3},
		{name: "third unconfirmed miss: spent, the next candidate", candidates: 3, receipt: uncertain, account: []uaAccount{miss, miss, miss},
			sends: []string{"r000", "r000", "r000", "r001"}, outcomes: []string{"unconfirmed-miss", "unconfirmed-miss", "unconfirmed-miss"}, observed: 3},
		{name: "one candidate: sent again, not exhausted", candidates: 1, receipt: uncertain, account: []uaAccount{miss},
			sends: []string{"r000", "r000"}, outcomes: []string{"unconfirmed-miss"}, observed: 3},
		{name: "one candidate, three unconfirmed misses: exhausted", candidates: 1, receipt: uncertain, account: []uaAccount{miss, miss, miss},
			sends: []string{"r000", "r000", "r000"}, verdict: runner.Exhausted, outcomes: []string{"unconfirmed-miss", "unconfirmed-miss", "unconfirmed-miss"}, observed: 3},
		// A complete listing that cannot prove absence (presence-only,
		// rolling) closes the add as before: spent, the next candidate, never
		// the same release again, and without waiting for the send window.
		{name: "clean miss on a listing that cannot prove absence: spent, the next candidate", candidates: 3, receipt: uncertain,
			account: []uaAccount{{cov: debrid.CoverageComplete, presenceOnly: true}},
			sends:   []string{"r000", "r001"}, outcomes: []string{"not-arrived"}, observed: 2},
		{name: "answered claim naming an item, then a miss: spent", candidates: 3, receipt: uncertain,
			account: []uaAccount{{cov: debrid.CoverageComplete, claim: &debrid.KeepClaim{ClaimID: "claim", InstallID: "local", State: "acked", ItemID: "item", Lane: "keep-add", Origin: "created", Proof: "strong"}}},
			sends:   []string{"r000", "r001"}, outcomes: []string{"not-arrived"}, observed: 2},
		{name: "recorded item, then gone: spent", candidates: 3, receipt: pending, account: []uaAccount{{cov: debrid.CoverageComplete, lookup: debrid.KeepLookup{Answer: debrid.KeepGone}}},
			sends: []string{"r000", "r001"}, outcomes: []string{"sent", "not-arrived", "sent"}, adds: 2},
		{name: "account removed: spent", candidates: 3, receipt: uncertain, account: []uaAccount{{removed: true}},
			sends: []string{"r000", "r001"}, outcomes: []string{"no-account"}},
		{name: "account unreadable for two passes, then a clean miss: nothing sent meanwhile, then the same release", candidates: 3, receipt: uncertain,
			account: []uaAccount{{cov: debrid.CoverageFailed}, {cov: debrid.CoverageFailed}, miss},
			sends:   []string{"r000", "r000"}, outcomes: []string{"unconfirmed-miss"}, observed: 2},
		{name: "unconfirmed misses up to the cap: three per release, then exhausted", candidates: 5, receipt: uncertain,
			account: slices.Repeat([]uaAccount{miss}, keep.FirstTries),
			sends:   []string{"r000", "r000", "r000", "r001", "r001", "r001", "r002", "r002", "r002", "r003"}, verdict: runner.Exhausted,
			outcomes: slices.Repeat([]string{"unconfirmed-miss"}, keep.FirstTries), observed: 3},
		{name: "another item in an unknown state: the same release again", candidates: 3, receipt: uncertain, account: []uaAccount{odd(strings.Repeat("f", 40))},
			sends: []string{"r000", "r000"}, outcomes: []string{"unconfirmed-miss"}, observed: 3},
		{name: "this release in an unknown state: stays open, nothing sent", candidates: 3, receipt: uncertain, account: []uaAccount{odd(rankedHash(0))},
			sends: []string{"r000"}, open: "-", verdict: runner.AccountUnreadable, observed: 1},
		{name: "account unreadable: stays open, nothing sent", candidates: 3, receipt: uncertain, account: []uaAccount{{cov: debrid.CoverageFailed}},
			sends: []string{"r000"}, open: "-", observed: 1},
		// Another add's item is never the open add's: the add closes, and the
		// job follows the download on its own.
		{name: "another add's item, downloading: the add closes, nothing sent", candidates: 3, receipt: uncertain, account: []uaAccount{{cov: debrid.CoverageComplete, rows: held}},
			sends: []string{"r000"}, verdict: runner.Downloading, outcomes: []string{"unconfirmed-miss"}, observed: 2},
		{name: "recorded id names other content: another add's item downloading: the add closes, nothing sent", candidates: 3, receipt: pending,
			account: []uaAccount{{cov: debrid.CoverageComplete, rows: held, lookup: debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: rankedHash(9), State: debrid.ObservedTransfer}}},
			sends:   []string{"r000"}, verdict: runner.Downloading, outcomes: []string{"sent", "unconfirmed-miss"}, adds: 1, observed: 2},
		{name: "recorded id names other content, hash not on the account: spent", candidates: 3, receipt: pending,
			account: []uaAccount{{cov: debrid.CoverageComplete, lookup: debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: rankedHash(9), State: debrid.ObservedTransfer}}},
			sends:   []string{"r000", "r001"}, outcomes: []string{"sent", "not-arrived", "sent"}, adds: 2, observed: 2},
		{name: "failed by-id lookup: waits, the hash is not read", candidates: 3, receipt: pending,
			account: []uaAccount{{cov: debrid.CoverageComplete, rows: held, lookup: debrid.KeepLookup{Answer: debrid.KeepUnknown, Err: errors.New("throttled")}}},
			sends:   []string{"r000"}, open: "item", verdict: runner.Downloading, outcomes: []string{"sent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return rankedRows(tc.candidates), nil
			}
			a := s.Inventories(ctx)[0]
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return nil, debrid.ErrListIncomplete // no item here has finished
			}
			var last *uaAccount
			s.Inventories = func(context.Context) []debrid.KeepInventory {
				if last != nil && last.rows != nil {
					a.Items = map[string][]debrid.KeepItem{last.rows[0].Hash: {{ID: last.rows[0].ID, State: last.rows[0].State}}}
				}
				return []debrid.KeepInventory{a}
			}
			var sends []string
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				// Nothing is sent while an add of the title is open.
				if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) != 0 {
					t.Fatalf("send %s while %d add(s) open", q.Release.ID, len(open))
				}
				check(t, authorize(ctx, id, q))
				sends = append(sends, q.Release.ID)
				return tc.receipt(len(sends)), nil
			}
			for i := range tc.account {
				r := s.NewPass().Run(ctx, j)
				switch {
				case r.Settle != nil:
					j = settle(t, s, j, r)
				case i == 0 || !errors.Is(r.Err, keep.ErrTitleAddOpen):
					t.Fatalf("round %d: no add settled: %+v", i, r)
				default:
					// The runner parks a job that waits on an open add.
					j = must(s.Store.Job(ctx, j.ID))
					j.Status = keep.JobParked
					j = must(s.Store.UpdateJob(ctx, j))
				}
				rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				if len(rows) != 1 {
					t.Fatalf("open adds %v", rows)
				}
				// The leader reads the account once the row's reading is due;
				// a miss read before the premature-absence gate (authorization
				// plus DispatchSendBound and DispatchReadAfter) waits for a
				// reading at the gate, and one that would send the release
				// again for a reading after the send window; it is read again
				// at each.
				last = &tc.account[i]
				resendAt := rows[0].AuthorizedAt.Add(keep.DispatchSendBound + keep.DispatchSendWindow + keep.DispatchReadAfter)
				gate := rows[0].AuthorizedAt.Add(keep.DispatchSendBound + keep.DispatchReadAfter)
				for {
					now := rows[0].ReadAt.Add(time.Second)
					s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
					in, _ := last.sources(s).Pass()(ctx, rows[0])
					must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
					open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
					if len(open) != 1 || !open[0].ReadAt.Equal(resendAt) && !open[0].ReadAt.Equal(gate) || !now.Before(open[0].ReadAt) {
						break
					}
					rows = open
				}
				j = leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
			}
			before := len(sends)
			r := s.NewPass().Run(ctx, j)
			if r.Settle != nil {
				j = settle(t, s, j, r)
			}
			open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			switch {
			case !slices.Equal(sends, tc.sends):
				t.Fatalf("sends %v, want %v", sends, tc.sends)
			case tc.open != "" && (len(sends) != before || len(open) != 1):
				t.Fatalf("open add: sent %v, open %v", sends[before:], open)
			case tc.open != "" && open[0].ItemID != strings.TrimPrefix(tc.open, "-"):
				t.Fatalf("open add follows %q, want %q", open[0].ItemID, tc.open)
			case tc.open != "" && (tc.open != "-" || tc.verdict != 0) && r.Verdict != tc.verdict:
				t.Fatalf("verdict %v, want %v", r.Verdict, tc.verdict)
			case tc.open == "-" && tc.verdict == 0 && !errors.Is(r.Err, keep.ErrTitleAddOpen):
				t.Fatalf("final run %+v, want the open add's wait", r)
			case tc.open == "" && tc.verdict != 0 && r.Verdict != tc.verdict:
				t.Fatalf("verdict %v, want %v", r.Verdict, tc.verdict)
			case last.observed != tc.observed:
				t.Fatalf("account read %d times, want %d", last.observed, tc.observed)
			}
			var outcomes []string
			for _, a := range must(s.Store.Job(ctx, j.ID)).Attempts {
				// The settlement's records only, not the search's notes.
				if slices.Contains([]string{"sent", "arrived", "refused", "failed", "not-arrived", "no-account", "unconfirmed-miss"}, a.Outcome) {
					outcomes = append(outcomes, a.Outcome)
				}
			}
			if want := tc.outcomes; !slices.Equal(outcomes, want) {
				t.Fatalf("attempts %v, want %v", outcomes, want)
			}
			// Each miss is charged once, as each followed add is (once, not
			// again when it later closes).
			want := cmp.Or(tc.adds, len(tc.outcomes))
			if adds := must(s.Store.Job(ctx, j.ID)).Adds; adds != want {
				t.Fatalf("adds %d, want %d", adds, want)
			}
		})
	}
}

// Unkeep then Keep while the old job's uncertain add is open. The new job
// may send other content at once (the old add is outside its gate). The
// same release to the same account is refused at authorization: nothing
// leaves, the release stays found and the job retries on its own backoff
// (the old add's close does not wake it). Once the old add closes, the new
// job sends that release; the old job's misses do not count for it.
func TestUncertainAddRekept(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first int // the new job's first candidate
		sends []string
	}{
		{"same release, same account: not asked for until the old add closes", 0, []string{"r000", "r000"}},
		{"another release: sent at once", 1, []string{"r000", "r001"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rows := rankedRows(3)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
			var sends []string
			refused := 0
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if err := authorize(ctx, id, q); err != nil {
					refused++
					return debrid.KeepReceipt{}, err
				}
				sends = append(sends, q.Release.ID)
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepUncertain}, nil
			}
			j = settle(t, s, j, s.NewPass().Run(ctx, j))
			old := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			if len(old) != 1 {
				t.Fatalf("open adds %v", old)
			}
			// Unkeep, then Keep again: a new keep and a new job.
			must(s.Store.RemoveReason(ctx, j.KeepID, keep.Reason{Reason: "owner", Source: "1"}))
			k := must(s.Store.Add(ctx, keep.Keep{TitleKey: episode.Key, Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"}))
			j2 := leaseJob(t, s, must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})))
			rows = rankedRows(3)[tc.first:]
			r := s.NewPass().Run(ctx, j2)
			if tc.first != 0 {
				if r.Settle == nil || !slices.Equal(sends, tc.sends) {
					t.Fatalf("sends %v, result %+v", sends, r)
				}
				return
			}
			if r.Settle != nil || refused != 0 || len(sends) != 1 || r.Verdict != runner.Retry || !errors.Is(r.Err, keep.ErrDispatchOpen) || r.Found != "r000" {
				t.Fatalf("while the old add is open: sends %v, refused %d, result %+v", sends, refused, r)
			}
			// The old add's clean miss closes it (its job is gone), once a
			// reading after the send window shows it.
			now := old[0].AuthorizedAt.Add(keep.DispatchSendBound + keep.DispatchSendWindow + keep.DispatchReadAfter + time.Second)
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			a := uaAccount{cov: debrid.CoverageComplete}
			in, _ := a.sources(s).Pass()(ctx, old[0])
			must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
			if open := must(s.Store.TitleDispatches(ctx, k.ID, episode.Key)); len(open) != 0 {
				t.Fatalf("still open %v", open)
			}
			r = s.NewPass().Run(ctx, leaseJob(t, s, must(s.Store.Job(ctx, j2.ID))))
			if r.Settle == nil || !slices.Equal(sends, tc.sends) || refused != 0 {
				t.Fatalf("after the close: sends %v, refused %d, result %+v", sends, refused, r)
			}
		})
	}
}

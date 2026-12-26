package match

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// pickOf is the resume record a hand pick of r starts with: its whole
// identity (source, release, normalized hash, file target as stored).
func pickOf(r core.Release) Resume {
	p := Resume{Version: 1, Source: r.IndexerID, Release: r.ID, Content: r.TorrentInfoHash(), Name: r.Name, Size: r.Size}
	if r.Protocol == core.ProtocolUsenet {
		p.Protocol = keep.UsenetProtocol
	}
	if r.Target != nil {
		b, _ := json.Marshal(r.Target)
		p.Target = string(b)
	}
	return p
}

// pickRows is the search for a pick of rankedRows(3)[1]: the picked row
// among rows that share part of its identity, none of which a pick may take.
func pickRows() (rows []core.Release, picked core.Release) {
	rows = rankedRows(3)
	picked = rows[1]
	twin := picked // the same release ID from another indexer
	twin.IndexerID = "idx-b"
	rehashed := picked // the same source and ID with other content
	rehashed.InfoHash = rankedHash(7)
	other := picked // the same release, another episode of the pack
	other.Target = &core.ReleaseTarget{Season: 1, Episode: 3, PackID: "parent"}
	return append([]core.Release{twin, rehashed, other}, rows...), picked
}

// heldItems puts the item "item" for each hash on the account.
func heldItems(s *Sources, hashes ...string) {
	a := s.Inventories(context.Background())[0]
	a.Items = map[string][]debrid.KeepItem{}
	for _, h := range hashes {
		a.Items[h] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
	}
	a.Refresh = func(context.Context) debrid.KeepInventory { return a }
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
}

// finish settles r into j: through the add's settlement when one opened,
// else as the runner finishes a job with no add, publishing a match.
func finish(t *testing.T, s Sources, j keep.Job, r runner.Result) keep.Job {
	t.Helper()
	if r.Settle != nil {
		return settle(t, s, j, r)
	}
	if r.Release != nil {
		defer r.Release()
	}
	if r.Publish != nil {
		check(t, r.Publish(t.Context(), s.Store, j))
	}
	settled := keep.DispatchRelease // nothing is open: r's verdict stands
	if _, repairs := j.Repairs(); (j.Kind == keep.JobSeason || repairs) && len(must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))) > 0 {
		settled = keep.DispatchFollow
	}
	got := must(runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: settled}}, must(s.Store.DatabaseTime(t.Context()))))
	got.OwnerNode = j.OwnerNode
	got = must(s.Store.UpdateJob(t.Context(), got))
	doneHasACopy(t, s, got)
	return got
}

// A pick adds or binds only its exact release (source, release, content,
// file), never another row, and keeps its identity through every wait. It
// fails, without moving on, when the provider refuses it, the add fails,
// or a complete search no longer lists it.
func TestPickExecution(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, s *Sources) // before the first pass
		search func(rows []core.Release) ([]core.Release, error)
		add    debrid.KeepOutcome // "" leaves adds off
		passes int
		want   string // status outcome after the passes
		adds   int
		sends  int // when more than adds: a send whose result is not known
		bound  bool
	}{
		{name: "added", add: debrid.KeepReady, passes: 1, want: "done ", adds: 1, bound: true},
		{name: "held while adds off", setup: func(t *testing.T, s *Sources) { heldItems(s, rankedHash(1), rankedHash(7)) }, passes: 1, want: "done ", bound: true},
		{name: "only a look-alike held", setup: func(t *testing.T, s *Sources) { heldItems(s, rankedHash(7)) }, passes: 1, want: "waiting adds-off"},
		{name: "adds off", passes: 2, want: "waiting adds-off"},
		{name: "refused", add: debrid.KeepRejected, passes: 1, want: "failed exhausted", adds: 1},
		{name: "add failed", add: debrid.KeepFailed, passes: 1, want: "failed exhausted", adds: 1},
		{name: "pending", add: debrid.KeepPending, passes: 1, want: "waiting downloading", adds: 1},
		{name: "uncertain send", add: debrid.KeepUncertain, passes: 1, want: "waiting waiting", sends: 1},
		{name: "gone", search: func(rows []core.Release) ([]core.Release, error) { return rows[:3], nil }, passes: 1, want: "failed exhausted"},
		{name: "gone from a partial search", search: func(rows []core.Release) ([]core.Release, error) { return rows[:3], core.ErrSourceUnavailable }, passes: 1, want: "waiting waiting"},
		{name: "catalogue refreshed", add: debrid.KeepReady, search: func(rows []core.Release) ([]core.Release, error) {
			r := rows[4]
			r.Target = &core.ReleaseTarget{Season: 1, Episode: 2, PackID: "parent", EpisodeTitle: "Low Tide", AirDate: "2030-01-01", ExpectedIDs: core.IDs{TVDB: 9}}
			return []core.Release{rows[0], r}, nil
		}, passes: 1, want: "done ", adds: 1, bound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rows, picked := pickRows()
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(picked).encode()
			j = must(s.Store.UpdateJob(ctx, j))
			want := pickOf(picked)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				if tc.search != nil {
					return tc.search(rows)
				}
				return rows, nil
			}
			if tc.setup != nil {
				tc.setup(t, &s)
			}
			sends := 0
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if tc.add == "" {
					return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
				}
				if q.Release.ID != picked.ID || q.Release.IndexerID != picked.IndexerID || q.Release.TorrentInfoHash() != picked.TorrentInfoHash() || keep.TargetKeyOf(q.Release.Target) != keep.TargetKeyOf(picked.Target) {
					t.Fatalf("added another release %+v", q.Release)
				}
				check(t, authorize(ctx, id, q))
				sends++
				r := debrid.KeepReceipt{Sent: true, Outcome: tc.add, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}
				if tc.add == debrid.KeepRejected || tc.add == debrid.KeepFailed {
					r.ItemID = ""
				}
				return r, nil
			}
			for pass := range tc.passes {
				if pass > 0 {
					if j.Status != keep.JobParked {
						break
					}
					j = leaseJob(t, s, j)
				}
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
			}
			if got := fmt.Sprint(j.Status, " ", j.Outcome); got != tc.want || j.Adds != tc.adds || sends != max(tc.adds, tc.sends) {
				t.Fatalf("got %q adds %d sends %d, want %q %d; job %+v", got, j.Adds, sends, tc.want, tc.adds, j)
			}
			if open := len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) > 0; open != (tc.add == debrid.KeepPending || tc.add == debrid.KeepUncertain) {
				t.Fatalf("open add %v", open)
			}
			if j.Status != keep.JobDone {
				if j.Reason != keep.ReasonPicked || !keep.SamePick(j.ResumeRelease, want.encode()) {
					t.Fatalf("the pick was lost: %q %s", j.Reason, j.ResumeRelease)
				}
			}
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			if tc.bound != (b.HoldID != 0) || tc.bound && (b.ReleaseID != picked.ID || b.BoundBy != keep.BoundByPick || must(s.Store.Hold(ctx, b.HoldID)).ContentKey != picked.TorrentInfoHash()) {
				t.Fatalf("binding %+v", b)
			}
		})
	}
}

// Adds switched on after a pick waited with adds off: the same job adds
// the exact release on its next run, a restart in between included.
func TestPickAddsSwitchedOn(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	rows, picked := pickRows()
	j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(picked).encode()
	j = must(s.Store.UpdateJob(ctx, j))
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
	on := false
	var added []string
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if !on {
			return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
		}
		check(t, authorize(ctx, id, q))
		added = append(added, q.Release.IndexerID+"/"+q.Release.ID+"/"+q.Release.TorrentInfoHash())
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	j = finish(t, s, j, s.NewPass().Run(ctx, j))
	if j.Status != keep.JobParked || j.Outcome != keep.JobAddsOff || j.Reason != keep.ReasonPicked {
		t.Fatalf("adds off: %+v", j)
	}
	row := must(s.Store.Page(ctx, 0, 1, keep.Evidence{})).Keeps[0].Rows[0]
	if row.Pick == nil || row.Pick.Status != keep.PickWaiting || row.Pick.Outcome != string(keep.JobAddsOff) || row.Pick.Name != picked.Name {
		t.Fatalf("summary %+v", row.Pick)
	}
	on = true
	j = leaseJob(t, s, j)
	j = finish(t, s, j, s.NewPass().Run(ctx, j)) // a new pass: as after a restart
	if j.Status != keep.JobDone || len(added) != 1 || added[0] != picked.IndexerID+"/"+picked.ID+"/"+picked.TorrentInfoHash() {
		t.Fatalf("job %+v, added %v", j, added)
	}
	if row := must(s.Store.Page(ctx, 0, 1, keep.Evidence{})).Keeps[0].Rows[0]; row.Pick != nil {
		t.Fatalf("summary after the bind %+v", row.Pick)
	}
}

// A release gone from the search while the pick's own add is still open
// is never a failure: a confirmed item on the account is bound as the
// pick, an unconfirmed one keeps waiting. A finished item whose files are
// not the title ends the add as a failed one (TestFollowedAddUnusableContent).
// An episode that got another number since keeps the number that the file is
// chosen by.
func TestPickGoneWithOpenAdd(t *testing.T) {
	for _, tc := range []struct{ arrived, private, unusable, renumbered bool }{{}, {arrived: true}, {arrived: true, renumbered: true}, {arrived: true, private: true}, {arrived: true, unusable: true}} {
		arrived := tc.arrived
		t.Run(fmt.Sprint("arrived ", arrived, " private ", tc.private, " unusable ", tc.unusable, " renumbered ", tc.renumbered), func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rows, picked := pickRows()
			if tc.private {
				picked.Private = true
				rows[4].Private = true
				t.Cleanup(core.ForgetPrivateHashes)
			}
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(picked).encode()
			j = must(s.Store.UpdateJob(ctx, j))
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			j = finish(t, s, j, s.NewPass().Run(ctx, j))
			if j.Outcome != keep.JobDownloading || len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) != 1 {
				t.Fatalf("pending: %+v", j)
			}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows[:3], nil }
			if tc.renumbered {
				now := episode
				now.Episode, now.IDs.TMDB = 7, 5
				s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { t := now; return &t, nil }
			}
			if arrived {
				heldItems(&s, picked.TorrentInfoHash())
				// Everything the recovery reads is Keep background work.
				a := s.Inventories(ctx)[0]
				files := a.Files
				a.Files = func(ctx context.Context, h, id string) ([]debrid.KeepFile, error) {
					if !core.KeptBackground(ctx) {
						t.Error("recovery read without the Keep background mark")
					}
					if tc.unusable {
						return []debrid.KeepFile{{Path: "Signal.S01E05.mkv", Size: 1000000000, Selected: true}}, nil
					}
					return files(ctx, h, id)
				}
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			} else {
				a := s.Inventories(ctx)[0]
				a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, debrid.ErrListIncomplete }
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			}
			j = leaseJob(t, s, j)
			r := s.NewPass().Run(ctx, j)
			if r.Release != nil {
				defer r.Release()
			}
			if tc.unusable {
				if r.Settle == nil {
					t.Fatalf("unusable: %+v", r)
				}
				j = settle(t, s, j, r)
				if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) != 0 || !keep.Spent(j.Attempts, picked.ID, "") || j.Reason != keep.ReasonPicked {
					t.Fatalf("unusable: open %+v, job %+v", open, j)
				}
				return
			}
			if arrived {
				if r.Verdict != runner.Matched {
					t.Fatalf("arrived: %+v", r)
				}
				if j = finish(t, s, j, r); j.Status != keep.JobDone {
					t.Fatalf("arrived: %+v", j)
				}
				b := must(s.Store.Bindings(ctx, j.KeepID))[0]
				if b.ReleaseID != picked.ID || b.BoundBy != keep.BoundByPick {
					t.Fatalf("binding %+v", b)
				}
				if entry := must(s.Vault.Entry(core.WithExplicitPlay(ctx), vault.Key(must(s.Store.Hold(ctx, b.HoldID)).VaultKey))); entry.Private != tc.private {
					t.Fatalf("stored record private %v, want %v", entry.Private, tc.private)
				}
				v, _ := testDBs.Load(s.Store)
				var number string
				if err := v.(*sql.DB).QueryRowContext(ctx, `SELECT story_number FROM keep_bindings`).Scan(&number); err != nil || number != "s1e2" || b.FilePath != member {
					t.Errorf("bound %s as %q, %v", b.FilePath, number, err)
				}
				return
			}
			if r.Verdict != runner.Downloading || r.Publish != nil {
				t.Fatalf("not arrived: %+v", r)
			}
		})
	}
}

// A pick on a title that is already bound keeps the old release bound
// until the picked one is published, and the old hold stays while its
// route is there. Picking the bound release itself, or the same content
// from another indexer, rebinds the same copy as a pick and leaves it
// protected.
func TestPickOnBoundTitle(t *testing.T) {
	for _, tc := range []struct {
		name string
		pick func(rows []core.Release) core.Release
		same bool // the picked content is the bound copy's
	}{
		{"another release", func(rows []core.Release) core.Release { return rows[4] }, false},
		{"the bound release", func(rows []core.Release) core.Release { return rows[3] }, true},
		{"the bound content from another indexer", func(rows []core.Release) core.Release {
			r := rows[3]
			r.IndexerID = "idx-b"
			return r
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rows, _ := pickRows()
			picked := tc.pick(rows)
			heldItems(&s, rows[3].TorrentInfoHash(), rows[4].TorrentInfoHash())
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows[3:], nil }
			j = finish(t, s, j, s.NewPass().Run(ctx, j))
			old := must(s.Store.Bindings(ctx, j.KeepID))[0]
			if j.Status != keep.JobDone || old.ReleaseID != rows[3].ID || old.BoundBy != keep.BoundByMatch {
				t.Fatalf("first bind %+v %+v", j, old)
			}
			next := must(s.Store.AddJob(ctx, keep.Job{KeepID: j.KeepID, TitleKey: j.TitleKey, Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: pickOf(picked).encode()}))
			if next.BindingRevision != old.Revision {
				t.Fatalf("job revision %d, binding %d", next.BindingRevision, old.Revision)
			}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return append(rows, picked), nil
			}
			next = leaseJob(t, s, next)
			r := s.NewPass().Run(ctx, next)
			if r.Verdict != runner.Matched {
				t.Fatalf("pick: %+v", r)
			}
			if b := must(s.Store.Bindings(ctx, j.KeepID))[0]; b.HoldID != old.HoldID || b.Revision != old.Revision || b.BoundBy != keep.BoundByMatch {
				t.Fatal("the binding moved before publication")
			}
			if next = finish(t, s, next, r); next.Status != keep.JobDone {
				t.Fatalf("pick job %+v", next)
			}
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			h := must(s.Store.Hold(ctx, b.HoldID))
			if b.ReleaseID != picked.ID || b.BoundBy != keep.BoundByPick || h.ContentKey != picked.TorrentInfoHash() || (b.HoldID == old.HoldID) != tc.same {
				t.Fatalf("binding after the pick %+v, hold %+v (old hold %d)", b, h, old.HoldID)
			}
			if len(must(s.Store.AllRoutes(ctx, b.HoldID))) == 0 || !must(s.Store.ItemProtected(ctx, keep.ItemRef{ProviderID: "one", InfoHash: picked.TorrentInfoHash()})) {
				t.Fatal("the picked copy is not protected")
			}
			if former, err := s.Store.Hold(ctx, old.HoldID); err != nil || len(must(s.Store.AllRoutes(ctx, former.ID))) == 0 {
				t.Fatalf("old hold %+v, %v", former, err)
			}
		})
	}
}

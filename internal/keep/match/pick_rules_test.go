package match

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// testDBs maps a fixture's store to its database.
var testDBs sync.Map

func dbOf(s *keep.Store) *sql.DB {
	db, _ := testDBs.Load(s)
	return db.(*sql.DB)
}

// privatePick is r's pick record with the review's private flag set.
func privatePick(r core.Release) string {
	m := map[string]any{}
	if err := json.Unmarshal([]byte(pickOf(r).encode()), &m); err != nil {
		panic(err)
	}
	m["private"] = true
	b, _ := json.Marshal(m)
	return string(b)
}

// isPrivate reports the private flag of a stored resume record.
func isPrivate(raw string) bool {
	var m struct {
		Private bool `json:"private"`
	}
	return json.Unmarshal([]byte(raw), &m) == nil && m.Private
}

// A picked search ends in one of three ways, in a single pass: the exact row goes on; a
// complete search without it and with no open add is gone; anything else (a source is
// missing, an error) waits with the identity, however often: until that source can be
// asked, or with the usual back-off. It never ends a pick and never sends.
func TestPickPartialSearch(t *testing.T) {
	for _, g := range gapKinds {
		for _, adds := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, adds %v", g.name, adds), func(t *testing.T) {
				now := executionTime
				s, j := execution(t)
				s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
				rows, picked := pickRows()
				j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(picked).encode()
				j = must(s.Store.UpdateJob(t.Context(), j))
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					return rows[:3], g.err(now)
				}
				s.Add = nil
				if adds {
					s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
						t.Error("an add")
						return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
					}
				}
				for pass := 1; pass <= 8; pass++ {
					j = leaseJob(t, s, j)
					j = finish(t, s, j, s.NewPass().Run(t.Context(), j))
					d := j.WaitUntil.Sub(now)
					least, most := g.until, g.until+g.until/32+time.Second
					if g.until == 0 {
						most = 30 * time.Minute
					}
					if j.Status != keep.JobParked || j.Outcome != keep.JobWaiting || j.Reason != keep.ReasonPicked || !keep.SamePick(j.ResumeRelease, pickOf(picked).encode()) || d < least || d > most {
						t.Fatalf("pass %d waits %v: %+v", pass, d, j)
					}
					now = j.WaitUntil
				}
			})
		}
	}
}

// A pick's file is the one its review chose: a later search of the same
// release only has to name the same source, release, content and target
// key; a changed hint (here the language preference of a dual-version
// film) never moves the file.
func TestPickStoredTarget(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	film := core.Title{Key: j.TitleKey, Type: core.TypeMovie, Title: "Film", Year: 2029}
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
	reviewed := core.Release{ID: "film", IndexerID: "idx", InfoHash: rankedHash(0), Protocol: core.ProtocolTorrent, Name: "Film.2029.MULTi.1080p",
		Target: &core.ReleaseTarget{WantedLanguages: []string{"german"}}}
	later := reviewed
	later.Target = &core.ReleaseTarget{WantedLanguages: []string{"english"}}
	if keep.TargetKeyOf(later.Target) != keep.TargetKeyOf(reviewed.Target) {
		t.Fatal("the language preference is a key field")
	}
	j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(reviewed).encode()
	j = must(s.Store.UpdateJob(ctx, j))
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{later}, nil
	}
	const german, english = "Film.2029.GERMAN.1080p.mkv", "Film.2029.ENGLISH.1080p.mkv"
	heldItems(&s, reviewed.InfoHash)
	a := s.Inventories(ctx)[0]
	a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return []debrid.KeepFile{file(english), file(german)}, nil
	}
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
	j = finish(t, s, j, s.NewPass().Run(ctx, j))
	if b := must(s.Store.Bindings(ctx, j.KeepID))[0]; j.Status != keep.JobDone || b.FilePath != german {
		t.Fatalf("job %+v, bound %q", j, b.FilePath)
	}
}

// Private is part of the pick and sticky: private when the review or any
// later sighting says so. Every release Keep builds for the pick carries
// it, each run on a new pass (as after a restart or a leader change): the
// send, the stored record of a held copy, the rebuild from an open add,
// the recovered selection, and the record a later sighting leaves.
func TestPickPrivateBuilders(t *testing.T) {
	for _, name := range []string{"send", "held copy", "rebuild from an open add", "recovered selection", "later sighting"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rows, picked := pickRows()
			s.Download = func() bool { return true }
			j.Reason, j.ResumeRelease = keep.ReasonPicked, privatePick(picked)
			if name == "later sighting" {
				j.ResumeRelease = pickOf(picked).encode()
			}
			j = must(s.Store.UpdateJob(ctx, j))
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
			var sent []debrid.KeepAdd
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				sent = append(sent, q)
				switch name {
				case "rebuild from an open add":
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
				case "recovered selection":
					check(t, q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "item", FileIDs: []string{"old"}}))
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepInterrupted, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
				}
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			entryPrivate := func() bool {
				b := must(s.Store.Bindings(ctx, j.KeepID))[0]
				return must(s.Vault.Entry(core.WithExplicitPlay(ctx), vault.Key(must(s.Store.Hold(ctx, b.HoldID)).VaultKey))).Private
			}
			switch name {
			case "send":
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				if len(sent) != 1 || !sent[0].Release.Private || sent[0].Download {
					t.Fatalf("sent %+v", sent)
				}
			case "held copy":
				heldItems(&s, picked.TorrentInfoHash())
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				if j.Status != keep.JobDone || !entryPrivate() {
					t.Fatalf("job %+v, private record %v", j, j.Status == keep.JobDone && entryPrivate())
				}
			case "rebuild from an open add":
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				// The row as an older add left it: no private flag.
				must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_dispatches SET private=0`))
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows[:3], nil }
				heldItems(&s, picked.TorrentInfoHash())
				j = leaseJob(t, s, j)
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				if j.Status != keep.JobDone || !entryPrivate() {
					t.Fatalf("job %+v", j)
				}
			case "recovered selection":
				j = settle(t, s, j, s.NewPass().Run(ctx, j))
				must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_dispatches SET private=0`))
				j = proveSelectionNeeded(t, s, j)
				var got *debrid.KeepResume
				s.ResumeSelection = func(ctx context.Context, id string, q debrid.KeepResume) error {
					got = &q
					return q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "item", FileIDs: []string{"new"}})
				}
				s.NewPass().Run(ctx, j)
				if got == nil || !got.Release.Private {
					t.Fatalf("selection %+v", got)
				}
			case "later sighting":
				seen := rows
				seen[4].Private = true
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return seen, nil }
				s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
					return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
				}
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				if !isPrivate(j.ResumeRelease) || !keep.SamePick(j.ResumeRelease, pickOf(picked).encode()) {
					t.Fatalf("after the sighting %s", j.ResumeRelease)
				}
				public, _ := pickRows()
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return public, nil }
				s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					check(t, authorize(ctx, id, q))
					sent = append(sent, q)
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
				}
				j = leaseJob(t, s, j)
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				if len(sent) != 1 || !sent[0].Release.Private || sent[0].Download {
					t.Fatalf("sent %+v", sent)
				}
			}
		})
	}
}

// proveSelectionNeeded settles, at the open add's reading time, the
// reconciliation reading that proves its file selection is still needed
// (DispatchResumeReady), and returns the job leased for the next pass. No
// selection resumes before that reading.
func proveSelectionNeeded(t *testing.T, s Sources, j keep.Job) keep.Job {
	t.Helper()
	ctx := t.Context()
	row := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0]
	s.ResumeSelection = func(context.Context, string, debrid.KeepResume) error {
		t.Fatal("resumed before reconciliation")
		return nil
	}
	j = leaseJob(t, s, j)
	_ = s.NewPass().Run(ctx, j)
	must(s.Store.Requeue(ctx, j.OwnerNode))
	readyAt := row.ReadAt
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return readyAt, nil })
	in := keep.Settlement{DispatchID: row.ID, CanResume: true,
		Reading: keep.Reading{State: keep.ReadLookup, At: readyAt, Item: keep.ItemSelect, ItemID: row.ItemID},
		Claim: keep.Claim{State: keep.ClaimAcked, Origin: keep.ClaimOriginCreated, Proof: keep.ClaimProofStrong,
			KeepLane: true, ClaimID: row.ClaimID, InstallID: row.InstallID, ItemID: row.ItemID}}
	if out := must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "node"}, in, runner.Continuation(runner.Result{}))); out.Decision.Action != keep.DispatchResume {
		t.Fatalf("selection was not handed off: %+v", out)
	}
	return leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
}

// A recovered selection runs only for the pick it belongs to: a picked job
// whose identity is missing or names another release never selects files
// on its open add.
func TestPickSelectionIdentity(t *testing.T) {
	for _, name := range []string{"same pick", "identity lost", "another release"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rows, picked := pickRows()
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(picked).encode()
			j = must(s.Store.UpdateJob(ctx, j))
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				check(t, q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "item", FileIDs: []string{"old"}}))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepInterrupted, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			j = proveSelectionNeeded(t, s, settle(t, s, j, s.NewPass().Run(ctx, j)))
			switch name {
			case "identity lost":
				j.ResumeRelease = ""
			case "another release":
				j.ResumeRelease = pickOf(rows[5]).encode()
			}
			called := false
			s.ResumeSelection = func(ctx context.Context, id string, q debrid.KeepResume) error {
				called = true
				return q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "item", FileIDs: []string{"new"}})
			}
			s.NewPass().Run(ctx, j)
			if called != (name == "same pick") {
				t.Fatalf("selection ran: %v", called)
			}
		})
	}
}

// Picking the content the title is already bound to keeps the bound
// record as it is until publication: a privacy-only difference does not
// rewrite it, so a failed adoption leaves the title exactly as Ready as
// before, and a successful one rebinds the same hold as a pick. When the
// record does not cover the picked file it must be rewritten first; the
// title's proof is carried over (keep.Store.CarryProofs), so it stays Ready
// on its old file.
func TestPickSameContentAsBound(t *testing.T) {
	const alt = "Signal.S01E02.REPACK.mkv"
	for _, tc := range []struct {
		name          string
		adoptionFails bool
		otherFile     bool
		ready         bool
	}{
		{"adoption fails", true, false, true},
		{"adoption succeeds", false, false, true},
		{"record lacks the file, adoption fails", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rows, _ := pickRows()
			bound := rows[3]
			heldItems(&s, bound.TorrentInfoHash())
			a := s.Inventories(ctx)[0]
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{bound}, nil
			}
			j = finish(t, s, j, s.NewPass().Run(ctx, j))
			old := must(s.Store.Bindings(ctx, j.KeepID))[0]
			check(t, s.Store.RememberAccount(ctx, a.ProviderID, a.CredentialFP, a.Fingerprint, func() bool { return true }))
			ready := func() bool {
				return must(s.Store.Page(ctx, 0, 1, keep.Evidence{Configured: map[string]string{a.ProviderID: a.CredentialFP}})).Keeps[0].Rows[0].State.Kind == keep.Ready
			}
			if j.Status != keep.JobDone || !ready() {
				t.Fatalf("first bind %+v", j)
			}
			// The same content from a private tracker, under its own name.
			picked := bound
			picked.ID, picked.IndexerID, picked.Name, picked.Private = "tracker-1", "tracker", "Signal.S01.1080p.WEB", true
			if tc.otherFile {
				picked.Target = &core.ReleaseTarget{Season: 1, Episode: 2, PackID: "parent", ExactFile: alt}
				a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
					return []debrid.KeepFile{file(member), file(alt)}, nil
				}
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{picked}, nil
			}
			next := must(s.Store.AddJob(ctx, keep.Job{KeepID: j.KeepID, TitleKey: j.TitleKey, Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: privatePick(picked)}))
			if tc.adoptionFails {
				s.RemovalStarted = func(context.Context, string, string, string) (bool, error) {
					return false, errors.New("removal state unreadable")
				}
			}
			next = leaseJob(t, s, next)
			next = finish(t, s, next, s.NewPass().Run(ctx, next))
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			if ready() != tc.ready {
				t.Fatalf("ready %v, want %v; job %+v, binding %+v", !tc.ready, tc.ready, next, b)
			}
			switch {
			case tc.adoptionFails:
				if next.Status == keep.JobDone || b.HoldID != old.HoldID || b.Revision != old.Revision || b.BoundBy != keep.BoundByMatch {
					t.Fatalf("a failed adoption moved the binding %+v (job %+v)", b, next)
				}
			default:
				if next.Status != keep.JobDone || b.HoldID != old.HoldID || b.BoundBy != keep.BoundByPick {
					t.Fatalf("binding %+v, job %+v", b, next)
				}
			}
		})
	}
}

// A pick seen private is stored private on every exit of the pass that saw
// it, not only on exits that return a resume record: the next pass (as
// after a restart) sends it private from a public row.
func TestPickPrivateEveryExit(t *testing.T) {
	for _, exit := range []string{"pending", "account issue", "search error", "missing", "adoption fails"} {
		t.Run(exit, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rows, picked := pickRows()
			s.Download = func() bool { return true }
			season := pickOf(picked)
			season.Season = true // sticky like the private flag
			j.Reason, j.ResumeRelease = keep.ReasonPicked, season.encode()
			j = must(s.Store.UpdateJob(ctx, j))
			seen := slices.Clone(rows)
			seen[4].Private = true
			var searchErr error
			if exit == "search error" {
				searchErr = errors.New("one indexer failed")
			}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return seen, searchErr }
			s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
			}
			empty := s.Inventories(ctx)[0]
			vaultStore, removal := s.Vault, s.RemovalStarted
			switch exit {
			case "pending":
				a := empty
				a.Items = map[string][]debrid.KeepItem{picked.TorrentInfoHash(): {{ID: "item", State: debrid.ObservedTransfer}}}
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			case "account issue":
				a := empty
				a.Err = errors.New("listing failed")
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			case "missing":
				heldItems(&s, picked.TorrentInfoHash())
				s.Vault = missingPayload{s.Vault}
			case "adoption fails":
				heldItems(&s, picked.TorrentInfoHash())
				s.RemovalStarted = func(context.Context, string, string, string) (bool, error) {
					return false, errors.New("removal state unreadable")
				}
			}
			j = finish(t, s, j, s.NewPass().Run(ctx, j))
			if j.Status == keep.JobDone || !isPrivate(j.ResumeRelease) || !keep.SamePick(j.ResumeRelease, pickOf(picked).encode()) {
				t.Fatalf("after the %s exit: %+v", exit, j)
			}
			if p, _ := keep.ParsePick(j.ResumeRelease); !p.Season {
				t.Errorf("the %s exit lost the season: %s", exit, j.ResumeRelease)
			}
			// The next pass: a public row, nothing on the account.
			s.Vault, s.RemovalStarted = vaultStore, removal
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{empty} }
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
			var sent []debrid.KeepAdd
			s.Add = func(_ context.Context, _ string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				sent = append(sent, q)
				return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
			}
			j = leaseJob(t, s, j)
			r := s.NewPass().Run(ctx, j)
			if len(sent) != 1 || !sent[0].Release.Private || sent[0].Download {
				t.Fatalf("next pass sent %+v (%+v)", sent, r)
			}
		})
	}
}

// The bound-copy guard holds on the add path too: a private namesake of
// the bound public copy that the inventory missed is added, the add
// answers ready, adoption fails, and the title is still Ready.
func TestPickBoundCopyOnReadyAdd(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	rows, _ := pickRows()
	bound := rows[3]
	heldItems(&s, bound.TorrentInfoHash())
	a := s.Inventories(ctx)[0]
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{bound}, nil
	}
	j = finish(t, s, j, s.NewPass().Run(ctx, j))
	old := must(s.Store.Bindings(ctx, j.KeepID))[0]
	check(t, s.Store.RememberAccount(ctx, a.ProviderID, a.CredentialFP, a.Fingerprint, func() bool { return true }))
	ready := func() bool {
		return must(s.Store.Page(ctx, 0, 1, keep.Evidence{Configured: map[string]string{a.ProviderID: a.CredentialFP}})).Keeps[0].Rows[0].State.Kind == keep.Ready
	}
	if j.Status != keep.JobDone || !ready() {
		t.Fatalf("first bind %+v", j)
	}
	picked := bound
	picked.ID, picked.IndexerID, picked.Name, picked.Private = "tracker-1", "tracker", "Signal.S01.1080p.WEB", true
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{picked}, nil
	}
	missed := a
	missed.Items, missed.State = map[string][]debrid.KeepItem{}, goneState
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{missed} }
	adds := 0
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		adds++
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	s.RemovalStarted = func(context.Context, string, string, string) (bool, error) {
		return false, errors.New("removal state unreadable")
	}
	next := must(s.Store.AddJob(ctx, keep.Job{KeepID: j.KeepID, TitleKey: j.TitleKey, Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: privatePick(picked)}))
	next = leaseJob(t, s, next)
	next = finish(t, s, next, s.NewPass().Run(ctx, next))
	b := must(s.Store.Bindings(ctx, j.KeepID))[0]
	if adds != 1 || !ready() || b.HoldID != old.HoldID || b.Revision != old.Revision {
		t.Fatalf("adds %d, ready %v, binding %+v, job %+v", adds, ready(), b, next)
	}
}

// A private pick of the content the title is bound to as a public copy,
// added because the inventory missed it, binds through its own private
// add: at the answer, or when the followed item has finished. The stored
// record turns private only once the item is protected, so a pass that
// fails before that leaves the old copy Ready, and a later one binds.
func TestPickPrivateAddOfBoundCopy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome debrid.KeepOutcome
		blocked int // passes whose removal check fails
		lost    int // the pass whose settlement is never applied
	}{
		{"bound at the answer", debrid.KeepReady, 0, 0},
		{"protection fails at the answer", debrid.KeepReady, 1, 0},
		{"followed, then finished", debrid.KeepPending, 0, 0},
		{"followed, protection fails once", debrid.KeepPending, 2, 0},
		{"followed, the settlement is lost once", debrid.KeepPending, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core.ForgetPrivateHashes()
			t.Cleanup(core.ForgetPrivateHashes)
			ctx := t.Context()
			s, j := execution(t)
			rows, _ := pickRows()
			bound := rows[3]
			heldItems(&s, bound.TorrentInfoHash())
			a := s.Inventories(ctx)[0]
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{bound}, nil
			}
			j = finish(t, s, j, s.NewPass().Run(ctx, j))
			old := must(s.Store.Bindings(ctx, j.KeepID))[0]
			check(t, s.Store.RememberAccount(ctx, a.ProviderID, a.CredentialFP, a.Fingerprint, func() bool { return true }))
			state := func() keep.State {
				return must(s.Store.Page(ctx, 0, 1, keep.Evidence{Configured: map[string]string{a.ProviderID: a.CredentialFP}})).Keeps[0].Rows[0].State
			}
			entryPrivate := func() bool {
				return must(s.Vault.Entry(core.WithExplicitPlay(ctx), vault.Key(must(s.Store.Hold(ctx, old.HoldID)).VaultKey))).Private
			}
			if j.Status != keep.JobDone || state().Kind != keep.Ready || entryPrivate() {
				t.Fatalf("first bind %+v", j)
			}
			picked := bound
			picked.ID, picked.IndexerID, picked.Name, picked.Private = "tracker-1", "tracker", "Signal.S01.1080p.WEB", true
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{picked}, nil
			}
			missed := a
			missed.Items, missed.State = map[string][]debrid.KeepItem{}, goneState
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{missed} }
			adds, pass := 0, 0
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				adds++
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: tc.outcome, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			s.RemovalStarted = func(context.Context, string, string, string) (bool, error) {
				if pass <= tc.blocked {
					return false, errors.New("removal state unreadable")
				}
				return false, nil
			}
			next := must(s.Store.AddJob(ctx, keep.Job{KeepID: j.KeepID, TitleKey: j.TitleKey, Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: privatePick(picked)}))
			now := executionTime
			for pass = 1; pass <= 4; pass++ {
				if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) != 0 {
					// The leader finds the item finished and hands it over.
					now = now.Add(time.Hour)
					s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
					in := keep.Settlement{DispatchID: open[0].ID, Reading: keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemUsable, ItemID: "item"},
						Claim: keep.Claim{State: keep.ClaimAcked, Origin: keep.ClaimOriginCreated, Proof: keep.ClaimProofStrong, KeepLane: true, ClaimID: open[0].ClaimID, InstallID: open[0].InstallID, ItemID: "item"}}
					must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
					next = must(s.Store.Job(ctx, next.ID))
				}
				next = leaseJob(t, s, next)
				r := s.NewPass().Run(ctx, next)
				if pass == tc.lost {
					if r.Settle == nil || !entryPrivate() {
						t.Fatalf("pass %d: nothing to lose: %+v", pass, r)
					}
					must(s.Store.Requeue(ctx, next.OwnerNode))
					next = must(s.Store.Job(ctx, next.ID))
					t.Logf("the bound copy after a lost settlement: %+v", state())
				} else if r.Settle != nil {
					// Applied as the runner does: a refused settlement leaves
					// the job to its next run.
					if _, err := s.Store.SettleDispatch(ctx, keep.Settler{Node: next.OwnerNode, Owner: next}, *r.Settle, runner.Continuation(r)); err != nil {
						t.Logf("pass %d: %v", pass, err)
						must(s.Store.Requeue(ctx, next.OwnerNode))
					}
					next = must(s.Store.Job(ctx, next.ID))
				} else {
					next = finish(t, s, next, r)
				}
				if r.Release != nil {
					r.Release()
				}
				if next.Status == keep.JobDone {
					break
				}
				if pass <= tc.blocked && (state().Kind != keep.Ready || entryPrivate()) {
					t.Fatalf("pass %d: the bound copy changed before protection: %+v, private %v", pass, state(), entryPrivate())
				}
			}
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			entry := must(s.Vault.Entry(core.WithExplicitPlay(ctx), vault.Key(must(s.Store.Hold(ctx, b.HoldID)).VaultKey)))
			if next.Status != keep.JobDone || adds != 1 || next.Adds != 1 || len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) != 0 {
				t.Fatalf("not bound after %d passes: sent %d, job %+v", pass, adds, next)
			}
			if b.ReleaseID != picked.ID || b.BoundBy != keep.BoundByPick || b.HoldID != old.HoldID || !entry.Private || state().Kind != keep.Ready {
				t.Fatalf("binding %+v, private %v, state %+v", b, entry.Private, state())
			}
		})
	}
}

// Targets without a file index choose the file by what it is: a reordered
// list chooses the same file. The position decides only (i) for an
// index-only target, (ii) for an indexed pack selection, which checks an
// exact file or broadcast date when the target has one but not the episode
// number, and (iii) between versions that tie on every ranking input
// (language score, height, size): the last row pins that limit, so a fix
// of it shows here.
func TestFileIdentityNotPosition(t *testing.T) {
	film := core.Title{Type: core.TypeMovie, Title: "Film", Year: 2029}
	single := core.Release{Name: "Film.2029.1080p", Target: &core.ReleaseTarget{}}
	versions := core.Release{Name: "Film.2029.MULTi.1080p", Target: &core.ReleaseTarget{WantedLanguages: []string{"german"}}}
	for _, tc := range []struct {
		name  string
		title core.Title
		rel   core.Release
		files []string
		want  string
		limit bool // a documented limit: the order decides
	}{
		{"single file", film, single, []string{"Film.2029.1080p.mkv", "Film.2029.1080p.nfo"}, "Film.2029.1080p.mkv", false},
		{"pack episode", episode, pack, []string{"Signal.S01E01.mkv", member, "Signal.S01E03.mkv"}, member, false},
		{"multi-version film", film, versions, []string{"Film.2029.ENGLISH.1080p.mkv", "Film.2029.GERMAN.1080p.mkv"}, "Film.2029.GERMAN.1080p.mkv", false},
		{"versions that tie", film, versions, []string{"Film.2029.1080p.x264.mkv", "Film.2029.1080p.x265.mkv"}, "", true},
	} {
		chosen := map[string]bool{}
		for _, order := range []string{"listed", "reversed"} {
			names := slices.Clone(tc.files)
			if order == "reversed" {
				slices.Reverse(names)
			}
			var files []debrid.KeepFile
			for _, n := range names {
				files = append(files, file(n))
			}
			got, _, ok := choose(&tc.title, tc.rel, files, false)
			if !ok || !tc.limit && got.Path != tc.want {
				t.Errorf("%s, %s: %q %v, want %q", tc.name, order, got.Path, ok, tc.want)
			}
			chosen[got.Path] = true
		}
		if tc.limit && len(chosen) != 2 {
			t.Errorf("%s: the order no longer decides (%v); update the stated limit", tc.name, chosen)
		}
	}
}

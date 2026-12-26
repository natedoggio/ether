package match

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// restarts has the server stop while the job of a version runs, and begin again.
func (w *manyVersions) restarts(name string) {
	w.Helper()
	j := leaseJob(w.T, w.Sources, w.job(name))
	if _, _, err := w.Store.RequeueAt(w.Context(), j.OwnerNode); err != nil {
		w.Fatal(err)
	}
	if j = w.job(name); j.Status != keep.JobQueued {
		w.Fatalf("after a restart it is %+v", j)
	}
}

// passes lets that much time go by, in which the jobs have their looks. Every other look
// begins with a restart.
func (w *manyVersions) passes(d time.Duration) {
	w.Helper()
	for end, n := w.now.Add(d), 0; w.now.Before(end); n++ {
		w.now = w.now.Add(min(2*time.Hour, end.Sub(w.now)))
		for _, name := range w.names {
			if j := w.job(name); n%2 == 0 && j.Status == keep.JobParked && j.Park == "" && !goesAt(w.T, w.Sources, j).After(w.now) {
				w.restarts(name)
			}
		}
		w.work()
		w.looks()
	}
}

// looks has a new leader see what has come for versions that another one can have (BindBeside),
// and then the jobs that this is for.
func (w *manyVersions) looks() {
	w.Helper()
	with := w.Sources
	if with.Better == nil {
		with.Better = func(*core.Title, string, core.KeepCopy, core.KeepCopy) (core.KeepComparison, error) {
			return core.KeepComparison{}, nil
		}
	}
	seasons := &keep.Seasons{Store: w.Store, BindBeside: with.BindBeside}
	for did := true; did; {
		var err error
		did, _, err = seasons.Next(w.Context())
		check(w.T, err)
	}
	w.work()
}

// goesOn has the server run until that is so.
func (w *manyVersions) goesOn(what string, ok func() bool) {
	w.Helper()
	w.Sources = remembers(w.Sources)
	w.loop(what, ok)
}

// closes ends every add without a word of what became of it, as when its version is switched
// off: the account goes on loading.
func (w *manyVersions) closes() {
	w.Helper()
	must(dbOf(w.Store).ExecContext(w.Context(), `DELETE FROM keep_dispatches`))
}

// lands has everything on the account loaded.
func (w *manyVersions) lands() {
	w.state = debrid.ObservedFinished
	for hash := range w.items {
		w.items[hash][0].State = debrid.ObservedFinished
	}
}

// fills has the job of a version have said as much as one may of what its searches saw.
func (w *manyVersions) fills(name string) {
	w.Helper()
	var said []keep.Attempt
	for n := range 256 {
		said = append(said, keep.Attempt{ReleaseID: fmt.Sprint("seen ", n), Outcome: "not-held", Content: fmt.Sprintf("%040x", 1<<20+n)})
	}
	must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_jobs SET attempts=? WHERE id=?`, string(must(json.Marshal(said))), w.job(name).ID))
}

// While the best release of a version is on its way for another one the version waits, and the
// wait is neither lost nor begun anew: whatever happens to the account, the settings, the
// history of the job or the server, it has the copy once that is there, and it goes on without
// it after three days.
func TestWaitForAnotherVersionsAdd(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	// lost: the first version has the release after more than a day, and then the account cannot
	// be read for some hours. more is what there is beside it.
	lost := func(more ...debrid.KeepInventory) func(*testing.T, *manyVersions) {
		return func(t *testing.T, w *manyVersions) {
			w.passes(30 * time.Hour)
			w.lands()
			w.closes()
			w.now = w.now.Add(10 * time.Minute)
			must(w.service().OfVersion(keep.AutoSlot).Act(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, keep.ActionSearch))
			if turn(t, w.Sources, w.job(keep.AutoSlot)); w.has() != "1, 8" {
				t.Fatalf("the first one has %s", w.has())
			}
			fails, one := true, w.Inventories
			w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				a := one(ctx)[0]
				if fails {
					a.Err, a.Left, a.Items = debrid.ErrTransport, true, nil
				}
				a.Refresh = func(context.Context) debrid.KeepInventory { return a }
				return append([]debrid.KeepInventory{a}, more...)
			}
			w.passes(6 * time.Hour)
			if j := w.job("uhd"); j.Status != keep.JobParked || len(w.added) != 1 {
				t.Fatalf("it is over, with the adds %v: %+v", w.added, j)
			}
			fails = false
			if w.passes(4 * time.Hour); !strings.HasSuffix(w.has(), " 1") || len(w.added) != 1 {
				t.Errorf("they have %s, with the adds %v", w.has(), w.added)
			}
		}
	}
	other := debrid.KeepInventory{ProviderID: "two", Kind: "realdebrid", Fingerprint: "account 2", CredentialFP: "cred 2"}
	other.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, nil }
	other.Refresh = func(context.Context) debrid.KeepInventory { return other }
	for _, tc := range []struct {
		name string
		had  bool // both have a copy, and look for a better one
		then func(*testing.T, *manyVersions)
	}{
		{"the first one has it after the day, and then the account cannot be read", true, lost()},
		{"and another account would take the next choice", true, lost(other)},
		{"the version whose add it is was switched off", false, func(t *testing.T, w *manyVersions) {
			check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, []keep.Version{{ID: "uhd", Profile: uhd}}, nil))
			w.names = w.names[1:]
			w.closes()
			looks, asked, version, title := 0, 0, w.Version, w.Title
			w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
				asked++
				return version(ctx, title, q)
			}
			w.Title = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
				looks++
				return title(ctx, key)
			}
			for range 24 * 6 {
				w.now = w.now.Add(10 * time.Minute)
				w.work()
			}
			if looks < 20 || asked != 0 || !w.waits("uhd") {
				t.Fatalf("%d looks and %d searches in a day: %+v", looks, asked, w.job("uhd"))
			}
			inventories := w.Inventories // one step cannot read the account, and the next asks once more
			w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				a := inventories(ctx)[0]
				a.Err, a.Left, a.Items = debrid.ErrTransport, true, nil
				return []debrid.KeepInventory{a}
			}
			w.next()
			w.work()
			for w.Inventories = inventories; !w.waits("uhd"); {
				w.next()
				w.work()
			}
			if w.passes(24 * time.Hour); asked != 1 {
				t.Errorf("%d searches after a look that failed", asked)
			}
			if w.passes(9 * time.Hour); len(w.added) != 1 {
				t.Fatalf("the adds %v before its time is over", w.added)
			}
			if w.passes(20 * time.Hour); !slices.Equal(w.added, []string{"r001", "r002"}) {
				t.Errorf("the adds %v: %+v", w.added, w.job("uhd"))
			}
		}},
		{"its history is full", false, func(t *testing.T, w *manyVersions) {
			w.fills("uhd")
			w.closes()
			if w.passes(60 * time.Hour); len(w.added) != 1 {
				t.Fatalf("the adds %v before its time is over", w.added)
			}
			if w.passes(20 * time.Hour); !slices.Contains(w.added, "r002") {
				t.Errorf("the adds %v: %+v", w.added, w.job("uhd"))
			}
		}},
		{"the add stays open for ever", false, func(t *testing.T, w *manyVersions) {
			asked, version := 0, w.Version
			w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
				if q.Profile == uhd {
					asked++
				}
				return version(ctx, title, q)
			}
			if w.passes(60 * time.Hour); len(w.added) != 1 || asked != 0 {
				t.Fatalf("the adds %v and %d searches before its time is over", w.added, asked)
			}
			if w.passes(20 * time.Hour); !slices.Equal(w.added, []string{"r001", "r002"}) {
				t.Errorf("the adds %v: %+v", w.added, w.job("uhd"))
			}
		}},
		{"its profile is removed", false, func(t *testing.T, w *manyVersions) {
			check(t, w.Store.MoveProfiles(t.Context(), []keep.ProfileMove{{From: uhd, To: "another"}}))
			w.goesOn("with the best of the other profile", func() bool { return w.hasAdded("r001", "r002") })
		}},
		{"its profile is removed while it looks, and the release is there", false, func(t *testing.T, w *manyVersions) {
			w.lands()
			w.state = debrid.ObservedFinished
			far := w.now.Add(100 * time.Hour).UnixMilli() // the first one does not look, so its add stays open
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=?,due_at=? WHERE id=?`, far, far, w.job(keep.AutoSlot).ID))
			offered, once := w.Offered, sync.Once{}
			w.Offered = func(ctx context.Context, title *core.Title, as core.KeepAsker, r core.Release) ([]core.Release, error) {
				once.Do(func() { check(t, w.Store.MoveProfiles(ctx, []keep.ProfileMove{{From: uhd, To: "another"}})) })
				return offered(ctx, title, as, r)
			}
			w.now = w.now.Add(time.Hour)
			w.goesOn("with the best of the other profile", func() bool { return strings.HasSuffix(w.has(), " 2") })
		}},
		{"its profile is removed while its job runs, and the server restarts then", false, func(t *testing.T, w *manyVersions) {
			w.now = w.now.Add(time.Hour)
			j := leaseJob(t, w.Sources, w.job("uhd"))
			check(t, w.Store.MoveProfiles(t.Context(), []keep.ProfileMove{{From: uhd, To: "another"}}))
			if _, _, err := w.Store.RequeueAt(t.Context(), j.OwnerNode); err != nil {
				t.Fatal(err)
			}
			w.goesOn("with the best of the other profile", func() bool { return w.hasAdded("r001", "r002") })
		}},
		{"the add fails while adds are switched off, and later something else is there", false, func(t *testing.T, w *manyVersions) {
			w.closes()
			clear(w.items)
			w.add = func(core.Release) error { return debrid.ErrKeepAddsOff }
			if w.passes(8 * time.Hour); len(w.added) != 1 {
				t.Fatalf("the adds %v", w.added)
			}
			w.lists[uhd] = append([]ranked{{4, 5}}, w.lists[uhd]...)
			w.items[w.release(4).InfoHash] = []debrid.KeepItem{{ID: "item r004", State: debrid.ObservedFinished}}
			if w.passes(12 * time.Hour); !strings.HasSuffix(w.has(), " 4") {
				t.Errorf("they have %s: %+v", w.has(), w.job("uhd"))
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			if tc.had {
				w.lists = map[string][]ranked{first: {{7, 1}}, uhd: {{8, 1}}}
				w.better()
			}
			w.lists = map[string][]ranked{first: {{1, 3}}, uhd: {{1, 3}, {2, 2}}, "another": {{2, 3}, {1, 2}}}
			w.state = debrid.ObservedTransfer
			if tc.had {
				w.search()
			}
			if w.work(); !slices.Equal(w.added, []string{"r001"}) || w.job("uhd").Outcome != keep.JobDownloading {
				t.Fatalf("the adds %v: %+v", w.added, w.job("uhd"))
			}
			tc.then(t, w)
		})
	}
}

// A version that waits with what a feed brought keeps that at each look, whether it finds the
// torrent on the account or in the ledger alone. If it is there the version has it, and if it
// comes to nothing the next one has its turn.
func TestOfferWaitsForAnotherVersion(t *testing.T) {
	first := profileOf(keep.AutoSlot)
	for _, comes := range []bool{true, false} {
		for _, seen := range []bool{true, false} {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{first: {{1, 3}}}
			w.state = debrid.ObservedTransfer
			if w.work(); !slices.Equal(w.added, []string{"r001"}) || w.job("uhd").Outcome != keep.JobNoRelease {
				t.Fatalf("the adds %v: %+v", w.added, w.job("uhd"))
			}
			items := maps.Clone(w.items)
			if !seen {
				clear(w.items)
			}
			j := w.job("uhd")
			record := fedRecord(j, w.release(1), w.release(2))
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET resume_release=?,outcome='waiting',wait_until=0,due_at=0 WHERE id=?`, record, j.ID))
			for n := range 4 {
				w.now = w.now.Add(10 * time.Minute)
				turn(t, w.Sources, w.job("uhd"))
				if picks, fed := w.job("uhd").Fed(); !fed || len(picks) != 2 || !w.waits("uhd") {
					t.Fatalf("seen %t, look %d: %+v", seen, n, w.job("uhd"))
				}
			}
			w.closes()
			w.state = debrid.ObservedFinished
			want := "2"
			if clear(w.items); comes {
				maps.Copy(w.items, items)
				w.lands()
				want = "1"
			} else {
				w.add = func(r core.Release) error {
					if r.ID == "r001" {
						return core.ErrNotCached
					}
					return nil
				}
			}
			w.now = w.now.Add(time.Hour)
			w.goesOn("in the end", func() bool { return strings.HasSuffix(w.has(), " "+want) })
			if (len(w.added) == 1) != comes || len(w.added) > 2 {
				t.Errorf("comes %t, seen %t: the adds %v", comes, seen, w.added)
			}
		}
	}
}

// With another profile it goes on without the offer.
func TestOfferEndsWithTheProfile(t *testing.T) {
	first := profileOf(keep.AutoSlot)
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists = map[string][]ranked{first: {{1, 3}}, "another": {{2, 3}, {1, 2}}}
	w.state = debrid.ObservedTransfer
	w.work()
	j := w.job("uhd")
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET resume_release=?,outcome='waiting',wait_until=0,due_at=0 WHERE id=?`, fedRecord(j, w.release(1), w.release(2)), j.ID))
	if turn(t, w.Sources, w.job("uhd")); !w.waits("uhd") {
		t.Fatalf("%+v", w.job("uhd"))
	}
	check(t, w.Store.MoveProfiles(t.Context(), []keep.ProfileMove{{From: profileOf("uhd"), To: "another"}}))
	w.goesOn("with the best of the other profile", func() bool { return w.hasAdded("r001", "r002") })
}

// However many releases are before it, the one that a version waits for is in what it was lent,
// and nobody is asked again while that is on its way.
func TestWaitForTheEleventh(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists = map[string][]ranked{first: {{11, 1}}}
	for n := range 11 {
		w.lists[uhd] = append(w.lists[uhd], ranked{n + 1, 20 - n})
	}
	w.state = debrid.ObservedTransfer
	w.add = func(r core.Release) error {
		if r.ID != "r011" {
			return core.ErrNotCached
		}
		return nil
	}
	asked, version := 0, w.Version
	w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
		if q.Profile == uhd {
			asked++
		}
		return version(ctx, title, q)
	}
	if w.work(); !w.waits("uhd") || asked == 0 {
		t.Fatalf("after %d searches: %+v", asked, w.job("uhd"))
	}
	asked = 0
	if w.passes(12 * time.Hour); asked != 0 || !w.waits("uhd") || len(w.added) != 1 {
		t.Errorf("%d more searches, and the adds %v: %+v", asked, w.added, w.job("uhd"))
	}
}

// A version whose last try came to nothing has what another one loads all the same, if it may have
// that: once it is there, and without a search, a try or an add. Nothing else becomes of it.
func TestLastTryLeavesWhatAnotherVersionLoads(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, tc := range []struct {
		name  string
		finds []ranked
		comes bool
		want  string
	}{
		{"it comes", []ranked{{2, 5}, {1, 3}}, true, "1, 1"},
		{"it fails", []ranked{{2, 5}, {1, 3}}, false, "waiting no-release, failed exhausted"},
		{"it does not fit", []ranked{{2, 5}}, true, "1, failed exhausted"},
	} {
		for _, later := range []bool{false, true} { // when the last add ends: in its step or after it
			t.Run(fmt.Sprint(tc.name, ", later ", later), func(t *testing.T) {
				w := newVersions(t, keep.AutoSlot, "uhd")
				w.lists = map[string][]ranked{first: {{1, 3}}, uhd: tc.finds}
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET adds=? WHERE id=?`, keep.FirstTries-1, w.job("uhd").ID))
				w.state = debrid.ObservedTransfer
				asked, version := 0, w.Version // the first version's own searches do not count
				w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
					if q.Profile == uhd {
						asked++
					}
					return version(ctx, title, q)
				}
				add := w.Add
				w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					if q.Release.ID != "r002" || later {
						return add(ctx, id, q)
					}
					check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: w.credOf(id), InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "refused", CachedOnly: !q.Download}))
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected, ClaimID: "refused"}, core.ErrNotCached
				}
				w.work()
				if later {
					if !slices.Equal(w.added, []string{"r001", "r002"}) {
						t.Fatalf("the adds %v", w.added)
					}
					w.now = w.now.Add(time.Hour)
					delete(w.items, w.release(2).InfoHash)
					w.ends("uhd", keep.ItemFailed)
					w.passes(time.Hour)
				}
				if j := w.job("uhd"); j.Adds != keep.FirstTries || j.Status != keep.JobFailed {
					t.Fatalf("after its last try: %+v", j)
				}
				w.passes(12 * time.Hour)
				if tc.comes {
					w.lands()
				} else {
					clear(w.items)
					w.lists[first] = nil
				}
				w.closes()
				w.passes(4 * time.Hour)
				if w.has() != tc.want || asked != 0 || len(w.added) > 2 {
					t.Errorf("they have %s, want %s, after %d searches and the adds %v: %+v", w.has(), tc.want, asked, w.added, w.job("uhd"))
				}
			})
		}
	}
}

// So it is if an NZB was the last try, whichever step downloaded it: that takes the try once it is
// known to be of no use. One that was never handed over takes none, and the job goes on.
func TestLastTryOfAnNZBLeavesWhatAnotherVersionLoads(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, tc := range []struct {
		name      string
		nzb       upload
		before    bool // an earlier step downloaded it
		rounds    int  // so many said nothing of it before
		downloads int
		left      bool   // it took no try
		fails     string // what it has if the other version's download comes to nothing
	}{
		{name: "downloaded in the same step", nzb: upload{verdict: core.CopyMissing}, downloads: 1},
		{name: "downloaded before", nzb: upload{verdict: core.CopyMissing}, before: true},
		{name: "that nobody can prove", nzb: upload{why: core.ErrCopyProviderContradicts}, downloads: 1},
		{name: "that nobody can prove, and the other one fails", nzb: upload{why: core.ErrCopyProviderContradicts}, downloads: 1, fails: "a"},
		{name: "never handed over", nzb: upload{refuse: fetchError{end: core.KeepFetchLater}}, rounds: nzbRounds - 1, downloads: 1, left: true},
	} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		w.lists = map[string][]ranked{first: {{1, 3}}, uhd: {{1, 3}}}
		add := w.Add
		n := usenet(t, &w.Sources, map[string]upload{"a": tc.nzb})
		w.Usenet.Later = func(r core.Release) (core.Release, bool) { return r, true }
		w.Add, w.extra = add, []core.Release{nzbRow("a", 720)}
		if tc.before {
			n.put(w.extra[0])
		}
		nzbFirst := func(r core.KeepReview, as core.KeepAsker) core.KeepReview {
			if as.Profile == uhd {
				slices.Reverse(r.Eligible)
				r.Steps = []int{2, 1}
			}
			return r
		}
		version := w.Version
		w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
			r, err := version(ctx, title, q)
			if read := r.Read; read != nil {
				r.Read = func(ctx context.Context, title *core.Title, as core.KeepAsker) (core.KeepReview, error) {
					r, err := read(ctx, title, as)
					return nzbFirst(r, as), err
				}
			}
			r.KeepReview = nzbFirst(r.KeepReview, q.KeepAsker)
			return r, err
		}
		notes := []keep.Attempt{}
		for i := range tc.rounds {
			note := keep.HeldNote("a", "", w.now.Add(time.Duration(i-tc.rounds)*time.Hour))
			note.Account = keep.UsenetProvider
			notes = append(notes, note)
		}
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET adds=?,attempts=? WHERE id=?`, keep.FirstTries-1, string(must(json.Marshal(notes))), w.job("uhd").ID))
		w.state = debrid.ObservedTransfer
		w.work()
		waits := tc.left || tc.nzb.why != nil // it can still get something
		if j := w.job("uhd"); (j.Status == keep.JobFailed) == waits || j.TriesLeft(0) != tc.left || len(n.fetched) != tc.downloads || tc.left != slices.ContainsFunc(j.Attempts, func(a keep.Attempt) bool { return a.Outcome == keep.NZBRefused }) {
			t.Fatalf("%s: after its last NZB, with the downloads %v: %+v", tc.name, n.fetched, j)
		}
		if w.lands(); tc.fails != "" {
			clear(w.items)
			w.names = w.names[1:]
		}
		w.closes()
		if w.passes(4 * time.Hour); w.has() != cmp.Or(tc.fails, "1, 1") || len(w.added) != 1 {
			t.Errorf("%s: they have %s, with the adds %v: %+v", tc.name, w.has(), w.added, w.job("uhd"))
		}
	}
}

// ends has the open add of a version end so.
func (w *manyVersions) ends(name string, as keep.ItemState) {
	w.Helper()
	for _, d := range must(w.Store.TitleDispatches(w.Context(), w.row(name).ID, episode.Key)) {
		must(w.Store.SettleDispatch(w.Context(), keep.Settler{Node: "node"}, keep.Settlement{DispatchID: d.ID, CanResume: true,
			Claim:   keep.Claim{State: keep.ClaimAcked, Origin: keep.ClaimOriginCreated, Proof: keep.ClaimProofStrong, KeepLane: true, ClaimID: d.ClaimID, InstallID: "local", ItemID: d.ItemID},
			Reading: keep.Reading{State: keep.ReadComplete, At: w.now, Item: as, ItemID: d.ItemID}}, runner.Continuation(runner.Result{})))
	}
}

// What a version of a list was lent can lack a source that was left out for people. Once somebody
// presses for the title it asks anew, though the add that it waits for is still open. The end of
// that wait stays when it was.
func TestPressTakesWhatAListWasLent(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, spared := range []bool{false, true} {
		t.Run(fmt.Sprint("a source was left out ", spared), func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{first: {{1, 3}}, uhd: {{1, 3}}}
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_reasons SET reason='list',source='1'`))
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET kind='add',batch='',rank=1 WHERE status='queued'`))
			w.state = debrid.ObservedTransfer
			asked := 0 // by the version that waits
			version, read := w.Version, func(ctx context.Context) {
				if spared && core.ListSearch(ctx) {
					part, answers := core.WithSourceAnswers(ctx)
					core.NoteSourceAnswer(part, core.SourceHeld, time.Time{}, core.KeepCoverageSourceLimit)
					core.NoteSourcePart(ctx, core.IndexerSource{ID: "a"}, answers)
				}
			}
			w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
				if q.Profile == uhd {
					asked++
				}
				r, err := version(ctx, title, q)
				read(ctx)
				if of := r.Read; of != nil {
					r.Read = func(ctx context.Context, title *core.Title, as core.KeepAsker) (core.KeepReview, error) {
						read(ctx)
						return of(ctx, title, as)
					}
				}
				return r, err
			}
			w.work()
			lent := w.job("uhd")
			if !w.waits("uhd") || !lent.Lent() || asked != 0 {
				t.Fatalf("it asked %d times: %+v", asked, lent)
			}
			w.now = w.now.Add(time.Minute)
			must(w.Store.Add(t.Context(), keep.Keep{TitleKey: episode.Key, Profile: first}, keep.Reason{Reason: "owner", Source: "1"}))
			if j := w.job("uhd"); j.Lent() == spared || !j.OthersUntil.Equal(lent.OthersUntil) {
				t.Errorf("after the press it has %+v", j)
			}
			if w.work(); asked != map[bool]int{true: 1}[spared] || !w.waits("uhd") || !w.job("uhd").OthersUntil.Equal(lent.OthersUntil) {
				t.Errorf("it asked %d times: %+v", asked, w.job("uhd"))
			}
		})
	}
}

// While something better is on its way for another version, an upgrade does not take a lesser
// release that is there already.
func TestUpgradeLeavesWhatIsLesser(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, refused := range []bool{false, true} { // whether there is one before it that no account takes
		w := newVersions(t, keep.AutoSlot, "uhd")
		w.lists = map[string][]ranked{first: {{7, 1}}, uhd: {{8, 1}}}
		w.better()
		w.lists = map[string][]ranked{first: {{1, 3}}, uhd: {{1, 3}, {6, 2}}}
		if refused {
			w.lists[uhd] = append([]ranked{{3, 5}}, w.lists[uhd]...)
		}
		w.add = func(r core.Release) error {
			if r.ID == "r003" {
				return core.ErrNotCached
			}
			return nil
		}
		w.state = debrid.ObservedTransfer
		w.search()
		if w.work(); !w.waits("uhd") {
			t.Fatalf("it has %s: %+v", w.has(), w.job("uhd"))
		}
		w.items[w.release(6).InfoHash] = []debrid.KeepItem{{ID: "item r006", State: debrid.ObservedFinished}}
		if w.passes(30 * time.Hour); w.has() != "7, 8" {
			t.Fatalf("refused %t: they have %s: %+v", refused, w.has(), w.job("uhd"))
		}
		w.lands()
		w.closes()
		if w.passes(4 * time.Hour); !strings.HasSuffix(w.has(), " 1") || len(w.added) != 1 {
			t.Errorf("refused %t: they have %s, with the adds %v: %+v", refused, w.has(), w.added, w.job("uhd"))
		}
	}
}

// An upgrade holds out for the best that it found for most of its day, whatever keeps that from
// it now, and then takes the best that it can have.
func TestUpgradeHoldsOutForTheBest(t *testing.T) {
	small, uhd := profileOf("small"), profileOf("uhd")
	for _, tc := range []struct {
		name string
		set  func(*testing.T, *manyVersions)
	}{
		{"an NZB rests, and the account cannot be read", func(t *testing.T, w *manyVersions) {
			add := w.Add
			usenet(t, &w.Sources, map[string]upload{"4k": {}})
			w.Add = add
			w.extra = []core.Release{nzbRow("4k", 2160)}
			w.lists = map[string][]ranked{uhd: {{5, 1}}}
			version := w.Version
			ranks := func(r core.KeepReview, profile string) core.KeepReview {
				if profile != uhd {
					return core.KeepReview{}
				}
				slices.Reverse(r.Eligible)
				r.Steps = []int{3, 1}
				return r
			}
			w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
				r, err := version(ctx, title, q)
				if read := r.Read; read != nil {
					r.Read = func(ctx context.Context, title *core.Title, as core.KeepAsker) (core.KeepReview, error) {
						r, err := read(ctx, title, as)
						return ranks(r, as.Profile), err
					}
				}
				r.KeepReview = ranks(r.KeepReview, q.Profile)
				return r, err
			}
			w.accounts(func(a *debrid.KeepInventory) { a.Left, a.Err = true, debrid.ErrAuth })
			held := string(must(json.Marshal([]keep.Attempt{keep.HeldNote("4k", "", w.now.Add(300*time.Hour))})))
			w.search()
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET attempts=? WHERE id=?`, held, w.job("uhd").ID))
		}},
		{"another release was refused, and the accounts are paused anew", func(t *testing.T, w *manyVersions) {
			w.lists = map[string][]ranked{uhd: {{2, 4}, {3, 3}, {5, 1}}}
			one := w.Inventories
			w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				a, b := one(ctx)[0], one(ctx)[0]
				b.ProviderID, b.Fingerprint, b.CredentialFP, b.Items = "two", "account 2", "cred 2", nil
				b.Refresh = func(context.Context) debrid.KeepInventory { return b }
				return []debrid.KeepInventory{a, b}
			}
			add := w.Add
			w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if q.Release.ID == "r002" && id == "one" {
					return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrNotCached
				}
				if q.Release.ID != "r005" {
					return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(w.now.Add(time.Hour), core.ErrDownloadPaused)
				}
				return add(ctx, id, q)
			}
			w.search()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "small", "uhd")
			w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{7, 1}}, small: {{5, 1}}, uhd: {{8, 1}}}
			w.better()
			tc.set(t, w)
			has := func() string { return w.has()[strings.LastIndex(w.has(), " ")+1:] }
			w.work()
			for n := 0; n < 9; n++ {
				if has() != "8" || w.job("uhd").Status != keep.JobParked {
					t.Fatalf("after %d hours it has %s: %+v", 2*n, has(), w.job("uhd"))
				}
				w.passes(2 * time.Hour)
			}
			if w.passes(4 * time.Hour); has() != "5" || len(w.added) != 0 {
				t.Errorf("after most of the day it has %s, with the adds %v: %+v", has(), w.added, w.job("uhd"))
			}
		})
	}
}

// The same for every state of one account or two, whether the lesser release is the torrent of
// another version, an own one or an NZB, and for a title in one version as in two. If the best
// can come meanwhile that is what the title gets, and nothing else was added for it.
func TestUpgradeHoldsOutWhateverTheReason(t *testing.T) {
	type account struct {
		says func(now time.Time) error // to an add of the better release
		all  bool                      // and of any other
		sent bool                      // the add was sent to it before it said so
		full bool
		left bool // it cannot be read
	}
	later := func(why error) func(time.Time) error {
		return func(now time.Time) error { return until(now.Add(time.Hour), why) }
	}
	accounts := map[string]account{
		"refuses it":          {says: func(time.Time) error { return core.ErrNotCached }},
		"is paused":           {says: later(core.ErrDownloadPaused), all: true},
		"is paused for long":  {says: func(now time.Time) error { return until(now.Add(300*time.Hour), core.ErrDownloadPaused) }, all: true},
		"is paused for ever":  {says: func(time.Time) error { return core.ErrDownloadPaused }, all: true},
		"has used its share":  {says: later(core.ErrWaitingForSlot), all: true},
		"refuses the sign-in": {says: later(core.ErrDebridAuth), all: true},
		"gives no answer":     {says: func(time.Time) error { return debrid.ErrTransport }, all: true},
		"refuses the add":     {says: func(time.Time) error { return core.ErrNotCached }, sent: true},
		"says it is full":     {says: func(time.Time) error { return core.ErrDownloadLimit }, all: true, sent: true},
		"cannot be read":      {left: true},
		"is full":             {full: true},
	}
	for _, are := range [][]string{
		{"refuses it"}, {"is paused"}, {"is paused for long"}, {"is paused for ever"}, {"has used its share"}, {"refuses the sign-in"}, {"gives no answer"}, {"cannot be read"}, {"is full"},
		{"refuses it", "refuses it"}, {"refuses it", "is paused"}, {"refuses it", "is full"}, {"refuses it", "cannot be read"}, {"is full", "is full"}, {"is full", "is paused"}, {"cannot be read", "is paused"},
		{"says it is full"}, {"says it is full", "says it is full"}, {"refuses the add", "is paused for long"}, {"refuses the add", "cannot be read"},
	} {
		// begins has a version with the copy 8 look for the release 3, with a lesser one beside.
		begins := func(t *testing.T, names []string, lesser string) (w *manyVersions, frees func()) {
			w = newVersions(t, names...)
			w.creds = map[string]string{"two": "cred 2"}
			w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
				r, err := w.version(ctx, title, core.KeepRound{KeepAsker: as, Now: w.now})
				return r.Eligible, err
			}
			first, own := profileOf(keep.AutoSlot), profileOf(names[len(names)-1])
			w.lists[first] = []ranked{{5, 1}}
			w.lists[own] = []ranked{{8, 1}}
			w.better()
			w.lists = map[string][]ranked{own: {{3, 5}}}
			switch lesser {
			case "5":
				w.lists[own] = append(w.lists[own], ranked{5, 3})
			case "6":
				w.lists[own] = append(w.lists[own], ranked{6, 3})
			default:
				add := w.Add
				usenet(t, &w.Sources, map[string]upload{"6": {}})
				w.Usenet.Later = func(r core.Release) (core.Release, bool) { return r, true }
				w.Usenet.SameQuality = func(_ string, a, b core.Release) bool { return a.ID == b.ID }
				w.Add, w.extra = add, []core.Release{nzbRow("6", 480)}
			}
			free, sends, inventories, add := false, 0, w.Inventories, w.Add
			w.Inventories = func(ctx context.Context) (out []debrid.KeepInventory) {
				for i, is := range are {
					a := inventories(ctx)[0]
					if i > 0 {
						a.ProviderID, a.Fingerprint, a.CredentialFP, a.Items = "two", "account 2", "cred 2", nil
					}
					if accounts[is].left && !free {
						a.Left, a.Err = true, debrid.ErrAuth
					}
					b := a
					a.Refresh = func(context.Context) debrid.KeepInventory { return b }
					out = append(out, a)
				}
				return out
			}
			for i, is := range are {
				if accounts[is].full {
					must(dbOf(w.Store).ExecContext(t.Context(), `INSERT INTO keep_account_full(credential_fp,until) VALUES(?,?)`, []string{"cred", "cred 2"}[i], w.now.Add(300*time.Hour).UnixMilli()))
				}
			}
			w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				is := accounts[are[0]]
				if id == "two" {
					is = accounts[are[1]]
				}
				if is.says != nil && !free && (is.all || q.Release.ID == "r003") {
					if is.sent {
						sends++
						claim := fmt.Sprint("refused ", sends)
						check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: w.credOf(id), InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: claim, CachedOnly: !q.Download}))
						return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected, ClaimID: claim}, is.says(w.now)
					}
					return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, is.says(w.now)
				}
				return add(ctx, id, q)
			}
			w.search()
			w.work()
			return w, func() {
				free = true
				must(dbOf(w.Store).ExecContext(t.Context(), `DELETE FROM keep_account_full`))
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0 WHERE status='waiting'`))
			}
		}
		takes := slices.ContainsFunc(are, func(is string) bool { return !accounts[is].all && !accounts[is].full && !accounts[is].left })
		refused := !slices.ContainsFunc(are, func(is string) bool { return is != "refuses it" })
		for _, names := range [][]string{{keep.AutoSlot}, {keep.AutoSlot, "uhd"}} {
			for _, lesser := range []string{"5", "6", "NZB"} {
				if lesser == "5" && len(names) == 1 || lesser == "6" && len(names) == 2 || lesser == "NZB" && len(are) != len(names) {
					continue // one version has nobody's, and the others say the same again
				}
				own, want := names[len(names)-1], lesser
				if lesser == "NZB" {
					want = "6"
				}
				has := func(w *manyVersions) string { return w.has()[strings.LastIndex(w.has(), " ")+1:] }
				t.Run(fmt.Sprintf("%s/%d versions, %s", strings.Join(are, ", "), len(names), lesser), func(t *testing.T) {
					w, _ := begins(t, names, lesser)
					if refused {
						if w.passes(2 * time.Hour); has(w) != want {
							t.Errorf("nothing better can come, and it has %s: %+v", has(w), w.job(own))
						}
						return
					}
					began := w.now
					at := func(hour time.Duration) { w.now = began.Add(hour * time.Hour); w.work() }
					for _, hour := range []time.Duration{0, 9, 19} {
						at(hour)
						if j := w.job(own); has(w) != "8" || j.Status != keep.JobParked || len(w.added) != 0 {
							t.Fatalf("after %d hours it has %s, with the adds %v: %+v", hour, has(w), w.added, j)
						}
					}
					want := want
					if lesser == "6" && !takes {
						want = "8" // for nobody takes that either
					}
					at(20)
					if at(26); has(w) != want || w.job(own).Status == keep.JobParked {
						t.Errorf("in the end it has %s, want %s, with the adds %v: %+v", has(w), want, w.added, w.job(own))
					}
					if slices.Contains(are, "refuses it") || slices.Contains(are, "is paused for long") {
						return // the time that an account named stands
					}
					w, frees := begins(t, names, lesser)
					w.now = w.now.Add(4 * time.Hour)
					w.work()
					frees()
					w.now = w.now.Add(8 * time.Hour)
					if w.work(); has(w) != "3" || !slices.Equal(w.added, []string{"r003"}) {
						t.Errorf("once it can come it has %s, with the adds %v: %+v", has(w), w.added, w.job(own))
					}
				})
			}
		}
	}
}

package match

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// refusesAll has the account refuse every add but those of these releases.
func (w *manyVersions) refusesAll(but ...string) {
	add := w.Add
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		for _, r := range but {
			if q.Release.ID == r {
				return add(ctx, id, q)
			}
		}
		claim := "refused " + q.Release.ID
		check(w.T, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: w.credOf(id), InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: claim, CachedOnly: !q.Download}))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected, ClaimID: claim}, core.ErrNotCached
	}
}

// A search for a better copy that has used what it may try is over for a version. What another one
// gets by the same search is better for it too, and takes the place of its copy.
func TestLastBetterCopyOfAnotherVersion(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists = map[string][]ranked{first: {{7, 1}}, uhd: {{8, 1}}}
	w.better()
	w.lists = map[string][]ranked{first: {{4, 3}}, uhd: {{1, 5}, {2, 4}, {3, 3}, {4, 2}}}
	w.state = debrid.ObservedTransfer
	w.search()
	w.refusesAll("r004")
	w.work()
	w.passes(time.Hour)
	w.lands()
	w.ends(keep.AutoSlot, keep.ItemUsable)
	searches := w.searches
	w.passes(3 * time.Hour)
	if w.has() != "4, 4" || w.searches != searches || len(w.added) != 1 {
		t.Errorf("they have %s, after %d more searches and the adds %v", w.has(), w.searches-searches, w.added)
	}
}

// The first version of a round takes its only try before the other one has its turn, and gets what
// that one adds then.
func TestLastTryBeforeTheOtherVersionsAdd(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.Store.SetTries(func() int { return 1 }, nil)
	w.lists = map[string][]ranked{first: {{1, 5}, {2, 4}}, uhd: {{2, 4}}}
	w.state = debrid.ObservedTransfer
	w.refusesAll("r002")
	w.runs(w.job(keep.AutoSlot))
	w.work()
	w.lands()
	w.ends("uhd", keep.ItemUsable)
	w.passes(2 * time.Hour)
	w.is("2, 2", 1, 1)
}

// What comes for one version is had by another one whatever has become of its own search: it has
// nothing to try and waits for days, waits for an account, or is over. Nobody is asked for that,
// and nothing is sent. What its profile does not take, what a person refused for it, and a title
// that nobody wants any more are left.
func TestWhatAnotherVersionGot(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	both := map[string][]ranked{first: {{1, 3}}, uhd: {{1, 3}}}
	for _, tc := range []struct {
		name, set string
		lists     map[string][]ranked
		then      func(w *manyVersions)
		want      string
	}{
		{"it waits for its next search", `status='waiting',outcome='no-release'`, both, nil, "1, 1"},
		{"it waits for an account", `status='waiting',outcome='waiting',wait_provider_id='one',wait_account_fp='account',wait_need='any'`, both, nil, "1, 1"},
		{"it has no tries left", `status='failed',outcome='exhausted',adds=10,due_at=NULL`, both, nil, "1, 1"},
		{"its profile does not take that", `status='failed',outcome='exhausted',adds=10,due_at=NULL`, map[string][]ranked{first: {{1, 3}}, uhd: {{2, 3}}}, nil, "1, failed exhausted"},
		{"its pick failed", `status='failed',outcome='exhausted',reason='picked',adds=10,due_at=NULL`, both, nil, "1, failed exhausted"},
		{"it is blocked", `status='failed',outcome='exhausted',adds=10,due_at=NULL`, both, func(w *manyVersions) {
			w.Bars = func(core.RatingKey, core.Release) bool { return true }
		}, "1, failed exhausted"},
		{"it is blocked, and waits", `status='waiting',outcome='no-release'`, both, func(w *manyVersions) {
			w.Bars = func(core.RatingKey, core.Release) bool { return true }
		}, "1, waiting no-release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{first: tc.lists[first]}
			w.runs(w.job(keep.AutoSlot)) // nothing in it is for the other one
			w.lists = tc.lists
			at := w.now.Add(5 * day).UnixMilli()
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=?,due_at=? WHERE id=?`, at, at, w.job("uhd").ID))
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, w.job("uhd").ID))
			j, searches := w.job("uhd"), w.searches
			if w.has() == "1, 1" {
				t.Fatal("it has that already")
			}
			if tc.then != nil {
				tc.then(w)
			}
			w.looks()
			if w.has() != tc.want || w.searches != searches || len(w.added) != 1 || w.job("uhd").Adds != j.Adds {
				t.Errorf("they have %s, want %s, after %d more searches and the adds %v: %+v", w.has(), tc.want, w.searches-searches, w.added, w.job("uhd"))
			}
			revision := must(w.Store.Bindings(t.Context(), w.row("uhd").ID))[0].Revision
			w.looks() // a new leader finds nothing, and writes nothing
			if is := must(w.Store.Bindings(t.Context(), w.row("uhd").ID))[0].Revision; is != revision || w.searches != searches {
				t.Errorf("a new leader writes: revision %d, and was %d; %d more searches", is, revision, w.searches-searches)
			}
		})
	}
}

// prefers has the versions compare copies by such an order of theirs, the best first.
func (w *manyVersions) prefers(of map[string][]string) {
	w.Better = func(_ *core.Title, profile string, held, c core.KeepCopy) (core.KeepComparison, error) {
		place := func(is core.KeepCopy) int {
			return slices.Index(of[profile], strings.TrimPrefix(is.Name, "Signal.S01E02."))
		}
		return core.KeepComparison{Better: place(c) >= 0 && (place(held) < 0 || place(c) < place(held)), Why: core.KeepWhyQuality}, nil
	}
}

// All versions of a title choose among what they have before one is bound to another torrent. So
// two that prefer the other one's copy exchange them, and each ends with the best of all, however they
// stand. Then it is over: the next looks find nothing.
func TestEachVersionTakesTheBestOfAll(t *testing.T) {
	first, small, uhd := profileOf(keep.AutoSlot), profileOf("small"), profileOf("uhd")
	const over = `status='failed',outcome='exhausted',adds=10,due_at=NULL`
	for _, tc := range []struct {
		name    string
		has     map[string]int // the release that each has, if any
		prefers map[string][]string
		set     string // the job of one that has none
		then    func(w *manyVersions)
		want    string
	}{
		{"two have each other's", map[string]int{first: 7, small: 8, uhd: 8}, map[string][]string{first: {"8", "7"}, small: {"7", "8"}, uhd: {"8", "7"}}, "", nil, "8, 7, 8"},
		{"and the other way round", map[string]int{first: 8, small: 8, uhd: 7}, map[string][]string{first: {"7", "8"}, small: {"8", "7"}, uhd: {"8", "7"}}, "", nil, "7, 8, 8"},
		{"three in a circle", map[string]int{first: 7, small: 8, uhd: 9}, map[string][]string{first: {"8", "9", "7"}, small: {"9", "7", "8"}, uhd: {"7", "8", "9"}}, "", nil, "8, 9, 7"},
		{"the best of two", map[string]int{first: 7, small: 8, uhd: 9}, map[string][]string{first: {"9", "8", "7"}, small: {"8"}, uhd: {"9"}}, "", nil, "9, 8, 9"},
		{"all want one", map[string]int{first: 7, small: 8, uhd: 9}, map[string][]string{first: {"9", "7"}, small: {"9", "8"}, uhd: {"9"}}, "", nil, "9, 9, 9"},
		{"one that has none", map[string]int{first: 7, small: 8}, map[string][]string{first: {"8", "7"}, small: {"7", "8"}, uhd: {"8", "7"}}, over, nil, "8, 7, 8"},
		{"one that has none, by its job", map[string]int{first: 7, small: 8}, map[string][]string{first: {"8", "7"}, small: {"7", "8"}, uhd: {"8", "7"}}, `status='waiting',outcome='no-release'`, nil, "8, 7, 8"},
		{"its job wants what another one would leave", map[string]int{small: 8, uhd: 7}, map[string][]string{first: {"8"}, small: {"7", "8"}, uhd: {"7"}}, `status='waiting',outcome='no-release'`, nil, "8, 7, 7"},
		{"one may not have the other's", map[string]int{first: 7, small: 8, uhd: 9}, map[string][]string{first: {"8", "7"}, small: {"7", "8"}, uhd: {"9"}}, "", func(w *manyVersions) {
			w.MayCome = func(_ core.RatingKey, as core.KeepAsker, _ core.Release) bool { return as.Profile != small }
		}, "8, 8, 9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "small", "uhd")
			w.lists = map[string][]ranked{}
			for profile, n := range tc.has {
				w.lists[profile] = []ranked{{n, 1}}
			}
			w.RankHeld = func(_ context.Context, _ *core.Title, _ core.KeepAsker, held []core.Release) ([]core.Release, error) {
				return held, nil // each is good enough
			}
			w.better()
			w.prefers(tc.prefers)
			if tc.set != "" {
				for _, name := range w.names {
					if tc.has[profileOf(name)] == 0 {
						at := w.now.Add(5 * day).UnixMilli()
						must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=?,due_at=? WHERE id=?`, at, at, w.job(name).ID))
						must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, w.job(name).ID))
					}
				}
			}
			if tc.then != nil {
				tc.then(w)
			}
			// They have what they had by a search of each, whatever one of them saw then.
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_bindings SET beside_at=1,beside_from=? WHERE keep_id=?`, w.now.UnixMilli(), w.row("small").ID))
			for range 3 {
				w.looks()
				w.now = w.now.Add(2 * time.Hour)
			}
			if w.has() != tc.want || w.searches != 0 || len(w.added) != 0 {
				t.Errorf("they have %s, want %s, after %d searches and the adds %v", w.has(), tc.want, w.searches, w.added)
			}
			revisions := func() (out []int64) {
				for _, name := range w.names {
					out = append(out, must(w.Store.Bindings(t.Context(), w.row(name).ID))[0].Revision)
				}
				return out
			}
			was := revisions()
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_bindings SET beside_at=1`))
			if w.looks(); !slices.Equal(revisions(), was) {
				t.Errorf("one look more writes: revisions %v, and they were %v", revisions(), was)
			}
		})
	}
}

// What a version may have is asked at the end once more, by the settings as they are then, whether
// it misses its copy or has one: Keep is on, and the version takes torrents.
func TestSwitchedOffWhileTheFilesAreRead(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, tc := range []struct{ name, set string }{
		{"it has none", `status='failed',outcome='exhausted',adds=10,due_at=NULL`},
		{"it has a worse one", ""},
	} {
		for _, keepOff := range []bool{false, true} {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{first: {{1, 3}}}
			had := "1, "
			if tc.set == "" {
				w.lists[uhd], had = []ranked{{8, 1}}, "1, 8"
			}
			w.better()
			w.lists[uhd] = []ranked{{1, 3}}
			if tc.set != "" {
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, w.job("uhd").ID))
			}
			on := true
			w.On = func() bool { return on || !keepOff }
			w.MayCome = func(_ core.RatingKey, as core.KeepAsker, _ core.Release) bool {
				return on || keepOff || as.Profile != uhd
			}
			old := w.Inventories
			w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				of := old(ctx)
				files := of[0].Files
				of[0].Files = func(ctx context.Context, item, hash string) ([]debrid.KeepFile, error) {
					on = false
					return files(ctx, item, hash)
				}
				return of
			}
			w.looks()
			if on {
				t.Errorf("%s: nobody read the files", tc.name)
			}
			if !strings.HasPrefix(w.has(), had) || w.has() == "1, 1" {
				t.Errorf("%s, and Keep is off %t: they have %s", tc.name, keepOff, w.has())
			}
			if !keepOff {
				continue
			}
			w.Inventories, on = old, true // and once Keep is on again it has it
			w.now = w.now.Add(2 * time.Hour)
			if w.looks(); w.has() != "1, 1" {
				t.Errorf("%s: Keep is on again, and they have %s", tc.name, w.has())
			}
		}
	}
}

// So it is when a job takes the copy: what its step found is not bound then.
func TestSwitchedOffBeforeAJobBinds(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, keepOff := range []bool{false, true} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		w.lists = map[string][]ranked{first: {{1, 3}}}
		w.work()
		w.lists[uhd] = []ranked{{1, 3}}
		on := true
		w.On = func() bool { return on || !keepOff }
		w.MayCome = func(_ core.RatingKey, as core.KeepAsker, _ core.Release) bool {
			return on || keepOff || as.Profile != uhd
		}
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',outcome='no-release',park='',wait_until=0,retry_at=0,due_at=0 WHERE id=?`, w.job("uhd").ID))
		s := remembers(w.Sources)
		j := leaseJob(t, s, w.job("uhd"))
		r := s.NewPass().Run(t.Context(), j)
		if r.Verdict != runner.Matched || r.Publish == nil {
			t.Fatalf("it takes nothing: %+v", r)
		}
		on = false
		if err := r.Publish(t.Context(), w.Store, j); !errors.Is(err, keep.ErrStale) || !strings.HasPrefix(w.has(), "1, running") {
			t.Errorf("Keep is off %t: %v, and they have %s", keepOff, err, w.has())
		}
	}
}

// exchange has two versions of a title that prefer each other's copy: the first has 7, the other 8.
func exchange(t *testing.T) *manyVersions {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists = map[string][]ranked{first: {{7, 1}}, uhd: {{8, 1}}}
	w.better()
	w.lists = map[string][]ranked{first: {{8, 2}, {7, 1}}, uhd: {{7, 2}, {8, 1}}}
	w.prefers(map[string][]string{first: {"8", "7"}, uhd: {"7", "8"}})
	return w
}

// What one version cannot judge just now the other does not leave, so the exchange is only put off.
// If that never comes, the other goes on without it once nobody looks for it any more.
func TestNobodyLeavesWhatAnotherCannotJudge(t *testing.T) {
	uhd := profileOf("uhd")
	for _, tc := range []struct {
		name string
		not  func(w *manyVersions, off *bool)
	}{
		{"its files cannot be read", func(w *manyVersions, off *bool) {
			old := w.Inventories
			w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				of := old(ctx)
				files := of[0].Files
				of[0].Files = func(ctx context.Context, hash, id string) ([]debrid.KeepFile, error) {
					if *off && hash == rankedHash(7) {
						return nil, core.ErrWaitingForSlot
					}
					return files(ctx, hash, id)
				}
				return of
			}
		}},
		{"it cannot be ranked", func(w *manyVersions, off *bool) {
			rank := w.RankHeld
			w.RankHeld = func(ctx context.Context, title *core.Title, as core.KeepAsker, held []core.Release) ([]core.Release, error) {
				if *off && as.Profile == uhd {
					return nil, core.ErrSourceUnavailable
				}
				return rank(ctx, title, as, held)
			}
		}},
		{"its comparison waits", func(w *manyVersions, off *bool) {
			better := w.Better
			w.Better = func(title *core.Title, profile string, held, c core.KeepCopy) (core.KeepComparison, error) {
				if *off && profile == uhd {
					return core.KeepComparison{}, keep.ErrPending
				}
				return better(title, profile, held, c)
			}
		}},
	} {
		for _, back := range []bool{true, false} {
			w, off := exchange(t), true
			tc.not(w, &off)
			w.passes(4 * time.Hour)
			if w.has() != "7, 8" {
				t.Errorf("%s: they have %s", tc.name, w.has())
			}
			want := "8, 8"
			if back {
				off, want = false, "8, 7"
				w.passes(4 * time.Hour)
			} else {
				w.passes(4 * day)
			}
			if w.has() != want || len(w.added) != 0 {
				t.Errorf("%s, and it is back %t: they have %s, want %s, after the adds %v", tc.name, back, w.has(), want, w.added)
			}
		}
	}
}

// While Keep is off nothing is a no: a version that was ranked then has the copy once Keep is on.
func TestSwitchedOffWhileItIsRanked(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists = map[string][]ranked{first: {{1, 3}}}
	w.runs(w.job(keep.AutoSlot))
	w.lists[uhd] = w.lists[first]
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='failed',outcome='exhausted',adds=10,due_at=NULL WHERE id=?`, w.job("uhd").ID))
	on := true
	w.On = func() bool { return on }
	rank := w.RankHeld
	w.RankHeld = func(ctx context.Context, title *core.Title, as core.KeepAsker, held []core.Release) ([]core.Release, error) {
		on = false
		return rank(ctx, title, as, held)
	}
	if w.looks(); on || w.has() == "1, 1" {
		t.Fatalf("Keep is on %t, and they have %s", on, w.has())
	}
	w.RankHeld, on = rank, true
	w.now = w.now.Add(2 * time.Hour)
	if w.looks(); w.has() != "1, 1" {
		t.Errorf("Keep is on again, and they have %s", w.has())
	}
}

// What a version may have is asked however its copy was found: here by the search that it shares
// with the first one, which has just got it.
func TestSwitchedOffAfterASharedSearch(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, keepOff := range []bool{false, true} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		w.lists = map[string][]ranked{first: {{1, 3}}, uhd: {{1, 3}}}
		_, r := turnIn(t.Context(), t, w.Sources, w.job(keep.AutoSlot), nil, nil)
		if r.Round == nil || w.has() == "1, 1" {
			t.Fatalf("they have %s after the round %v", w.has(), r.Round)
		}
		on := true
		w.On = func() bool { return on || !keepOff }
		w.MayCome = func(_ core.RatingKey, as core.KeepAsker, _ core.Release) bool {
			return on || keepOff || as.Profile != uhd
		}
		old := w.Inventories
		w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
			of := old(ctx)
			files := of[0].Files
			of[0].Files = func(ctx context.Context, hash, id string) ([]debrid.KeepFile, error) {
				on = false
				return files(ctx, hash, id)
			}
			return of
		}
		turnIn(t.Context(), t, w.Sources, w.job("uhd"), nil, r.Round)
		if on || w.has() == "1, 1" {
			t.Errorf("Keep is off %t: they have %s, and the files were read %t", keepOff, w.has(), !on)
		}
		w.Inventories, on = old, true
		if w.passes(4 * time.Hour); w.has() != "1, 1" || len(w.added) != 1 {
			t.Errorf("Keep was off %t: they have %s after the adds %v", keepOff, w.has(), w.added)
		}
	}
}

// A download that ends when its version takes no torrents any more is not bound, and its add is
// over: the job does not come back to it for ever. What a person picked is bound all the same.
func TestNoTorrentsBeforeTheDownloadEnds(t *testing.T) {
	first := profileOf(keep.AutoSlot)
	for _, picked := range []bool{false, true} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		w.lists = map[string][]ranked{first: {{1, 3}}}
		w.state = debrid.ObservedTransfer
		j := w.job(keep.AutoSlot)
		if picked {
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(w.release(1)).encode()
			w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{w.release(1)}, nil
			}
			j = must(w.Store.UpdateJob(t.Context(), j))
		}
		w.runs(j)
		if len(w.added) != 1 {
			t.Fatalf("picked %t: the adds %v", picked, w.added)
		}
		w.MayCome = func(core.RatingKey, core.KeepAsker, core.Release) bool { return false }
		w.lists = nil
		w.lands()
		w.ends(keep.AutoSlot, keep.ItemUsable)
		w.passes(6 * time.Hour)
		if open := must(w.Store.TitleDispatches(t.Context(), j.KeepID, episode.Key)); strings.HasPrefix(w.has(), "1, ") != picked || len(open) != 0 {
			t.Errorf("picked %t: it has %s, and %d adds are open", picked, w.has(), len(open))
		}
	}
}

// A torrent that is put back for one version is new to another one that misses its copy, though
// the first is bound to the same hold as before.
func TestPutBackIsForTheOtherVersionsToo(t *testing.T) {
	w, two, _ := lost(t, nil)
	db, ctx := dbOf(w.Store), t.Context()
	must(db.ExecContext(ctx, `INSERT INTO keep_titles(title_key,scope,slot,profile,version_of,created_at,updated_at) SELECT title_key,scope,'small',profile,id,created_at,updated_at FROM keep_titles WHERE id=?`, two.KeepID))
	must(db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) SELECT id,title_key FROM keep_titles WHERE slot='small'`))
	w.answers(debrid.KeepReady, nil)
	j, ok := w.repair()
	if !ok || j.KeepID != two.KeepID {
		t.Fatalf("no repair: %+v", j)
	}
	if j = w.run(w.NewPass(), j); j.Status != keep.JobDone || w.binding(j).HoldID != two.HoldID {
		t.Fatalf("not put back: %+v", j)
	}
	var at int64
	check(t, db.QueryRowContext(ctx, `SELECT beside_at FROM keep_bindings WHERE keep_id=(SELECT id FROM keep_titles WHERE slot='small')`).Scan(&at))
	if at == 0 {
		t.Error("the other version is not to look")
	}
}

// Two versions that exchange their copies leave nothing that may be removed: each copy is that of
// the other one now. The copy that none of them has any more may go.
func TestExchangedCopiesStay(t *testing.T) {
	first, small, uhd := profileOf(keep.AutoSlot), profileOf("small"), profileOf("uhd")
	for _, tc := range []struct {
		name    string
		prefers map[string][]string
		has     string
		why     map[string]string // of the replaced ones
	}{
		{"exchanged", map[string][]string{first: {"8", "7"}, small: {"7", "8"}, uhd: {"9"}}, "8, 7, 9", map[string]string{"item r007": keep.StaysUsed, "item r008": keep.StaysUsed}},
		{"in a circle", map[string][]string{first: {"8", "7"}, small: {"9", "8"}, uhd: {"7", "9"}}, "8, 9, 7", map[string]string{"item r007": keep.StaysUsed, "item r008": keep.StaysUsed, "item r009": keep.StaysUsed}},
		{"left by all", map[string][]string{first: {"9", "7"}, small: {"8"}, uhd: {"9"}}, "9, 8, 9", map[string]string{"item r007": ""}},
	} {
		w := newVersions(t, keep.AutoSlot, "small", "uhd")
		w.lists = map[string][]ranked{first: {{7, 1}}, small: {{8, 1}}, uhd: {{9, 1}}}
		w.RankHeld = func(_ context.Context, _ *core.Title, _ core.KeepAsker, held []core.Release) ([]core.Release, error) {
			return held, nil // each is good enough
		}
		w.better()
		w.prefers(tc.prefers)
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_bindings SET beside_at=1,beside_from=? WHERE keep_id=?`, w.now.UnixMilli(), w.row("small").ID))
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_routes SET origin='added',claim_id='claim'`))
		w.looks()
		got := map[string]string{}
		for {
			c, ok, _ := w.Store.NextReplaced(w.now)
			if !ok {
				break
			}
			ask, why, _, _, err := w.Store.AskReplaced(t.Context(), c, "", func(string) (bool, bool) { return true, true })
			check(t, err)
			got[ask.Old.ItemID] = why
			w.Store.ReplacedLater(c, ask.Old, why, w.now.Add(time.Hour))
		}
		if w.has() != tc.has || !maps.Equal(got, tc.why) {
			t.Errorf("%s: they have %s, and what was replaced stays for %q, want %q", tc.name, w.has(), got, tc.why)
		}
	}
}

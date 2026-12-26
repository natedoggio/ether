package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// upWorld is an episode with a copy at 720p, one account, and an indexer of NZBs.
type upWorld struct {
	*testing.T
	Sources
	*news
	title    core.Title
	keep     int64
	version  string       // that is pressed, "" for the title
	profile  string       // of the row keep
	was      keep.Binding // its copy
	name     string
	account  debrid.KeepInventory
	size     int64 // of the title's file, wherever it is
	grown    int64 // the size its copy was proven to have since, if it was
	adds     []string
	searches int
	no       bool  // the comparison says that nothing is better any more
	fails    error // it cannot compare
	partial  error // of the search
	bars     bool  // a rule of the title keeps every release from it
	clock    time.Time
}

const heldHash = "00000000000000000000000000000000000000ff"

func upTorrent(n, height int) core.Release {
	r := torrentRow(n, height)
	r.Name = fmt.Sprintf("Signal.S01E02.%dp.WEB-DL.H264-G%d", height, n)
	return r
}

func upNZB(id string, height int) core.Release {
	r := nzbRow(id, height)
	r.Name = fmt.Sprintf("Signal.S01E02.%dp.WEB-DL.H264-%s", height, id)
	return r
}

func newUpWorld(t *testing.T, rows ...core.Release) *upWorld {
	t.Helper()
	old := upTorrent(0, 720)
	old.InfoHash, old.ID = heldHash, "old"
	return newHeldWorld(t, old, rows...)
}

// newHeldWorld has the title kept with old, whatever its name.
func newHeldWorld(t *testing.T, old core.Release, rows ...core.Release) *upWorld {
	s, j := execution(t)
	w := &upWorld{T: t, Sources: s, keep: j.KeepID, profile: "HD", title: episode, name: "Signal.S01E02.720p.WEB-DL.H264-OLD", size: 1 << 30, clock: executionTime}
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.clock, nil })
	w.account = w.Inventories(t.Context())[0]
	w.account.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return []debrid.KeepFile{{Path: member, Size: w.size, Selected: true}}, nil
	}
	if old.Protocol == core.ProtocolTorrent {
		w.account.Items = map[string][]debrid.KeepItem{old.InfoHash: {{ID: "old", State: debrid.ObservedFinished}}}
	} else {
		w.account.Items = map[string][]debrid.KeepItem{}
	}
	w.account.Refresh = func(context.Context) debrid.KeepInventory { return w.account }
	w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{w.account} }
	w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &w.title, nil }
	old.Name = w.name
	w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{old}, nil
	}
	w.news = usenet(t, &w.Sources, map[string]upload{})
	w.Download = func() bool { return true }
	if j = follow(t, w.Sources, j); j.Status != keep.JobDone {
		t.Fatalf("no copy: %+v", j)
	}
	w.was = w.binding()
	w.Store.IndexList(func() keep.ListAccounts {
		return keep.ListAccounts{Configured: map[string]string{"one": "cred", keep.UsenetProvider: "set"}}
	})
	check(t, w.Store.RememberAccount(t.Context(), "one", "cred", "account", func() bool { return true }))

	w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		t.Error("another search")
		return nil, nil
	}
	w.Review = func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
		w.searches++
		return core.KeepReview{Eligible: slices.Clone(rows)}, w.partial
	}
	w.Offered = func(_ context.Context, _ *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
		i := slices.IndexFunc(rows, func(o core.Release) bool { return o.ID == r.ID })
		if i < 0 {
			t.Errorf("offered %+v", r)
		}
		if i < 0 || w.bars {
			return nil, nil
		}
		row := rows[i]
		row.GUID, row.NZBURL = r.GUID, r.NZBURL
		return []core.Release{row}, nil
	}
	w.Usenet.Later = func(r core.Release) (core.Release, bool) {
		r.GUID, r.NZBURL = r.ID, "https://news.test/"+r.ID
		return r, true
	}
	// Better by the height the name says, and never below half the size.
	w.Better = func(_ *core.Title, profile string, held, c core.KeepCopy) (core.KeepComparison, error) {
		if w.fails != nil {
			return core.KeepComparison{}, w.fails
		}
		if w.no {
			return core.KeepComparison{Why: core.KeepWhyOff}, nil
		}
		if profile != w.profile || held.Name != w.name || held.File != w.was.FilePath || held.Size != w.was.FileSize && (w.grown == 0 || held.Size != w.grown) {
			t.Errorf("compared with %+v for %s", held, profile)
		}
		if h := releaseparse.Parse(held.Name).Height; releaseparse.Parse(c.Name).Height <= h {
			return core.KeepComparison{Why: core.KeepWhySame}, nil
		}
		if c.Size > 0 && 2*c.Size < held.Size {
			return core.KeepComparison{Why: core.KeepWhySize}, nil
		}
		return core.KeepComparison{Better: true, Why: core.KeepWhyQuality}, nil
	}
	w.Bars = func(core.RatingKey, core.Release) bool { return w.bars }
	w.takes(debrid.KeepReady)
	return w
}

// takes has the account answer every add with outcome.
func (w *upWorld) takes(outcome debrid.KeepOutcome) {
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if err := authorize(ctx, id, q); err != nil {
			return debrid.KeepReceipt{}, err
		}
		w.adds = append(w.adds, q.Release.ID)
		r := debrid.KeepReceipt{Sent: true, Outcome: outcome, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}
		if outcome == debrid.KeepRejected || outcome == debrid.KeepFailed {
			r.ItemID = ""
			return r, core.ErrReleaseRejected
		}
		return r, nil
	}
}

func (w *upWorld) exec(q string, args ...any) {
	w.Helper()
	must(dbOf(w.Store).ExecContext(w.Context(), q, args...))
}

func (w *upWorld) binding() keep.Binding {
	return must(w.Store.Bindings(w.Context(), w.keep))[0]
}

// service is the API's, whose Search starts the upgrade.
func (w *upWorld) service() keep.Service {
	return keep.Service{Store: w.Store, StoredTitle: w.Title, Target: func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
		return core.KeepTarget{State: core.KeepTargetReached}, nil // a search all the same
	}}
}

func (w *upWorld) press() keep.Job {
	w.Helper()
	must(w.service().OfVersion(w.version).Act(w.Context(), keep.Principal{ID: 1, Owner: true}, w.title.Key, keep.ActionSearch))
	jobs := must(w.Store.Jobs(w.Context(), w.keep))
	j := slices.MaxFunc(jobs, func(a, b keep.Job) int { return int(a.ID - b.ID) })
	if j.Kind != keep.JobUpgrade {
		w.Fatalf("a job %+v", j)
	}
	return j
}

// offer is the upgrade that nobody presses for, with what a feed brought.
func (w *upWorld) offer(rows ...core.Release) keep.Job {
	w.Helper()
	var picks []keep.Pick
	for _, r := range rows {
		if r.Protocol == core.ProtocolUsenet {
			r, _ = w.Usenet.Later(r)
		}
		picks = append(picks, keep.FoundPick(r))
	}
	w.exec(`UPDATE keep_jobs SET batch='',rank=1,resume_release=? WHERE id=?`, string(must(json.Marshal(map[string][]keep.Pick{"answer": picks}))), w.press().ID)
	jobs := must(w.Store.Jobs(w.Context(), w.keep))
	if j := jobs[len(jobs)-1]; !j.Automatic() {
		w.Fatalf("a job %+v", j)
	}
	return jobs[len(jobs)-1]
}

func (w *upWorld) open() []keep.Dispatch {
	return must(w.Store.TitleDispatches(w.Context(), w.keep, w.title.Key))
}

// read is the leader's reading of the one open add, whose item shows as is.
func (w *upWorld) read(is keep.ItemState) {
	w.Helper()
	open := w.open()
	if len(open) != 1 {
		w.Fatalf("open %+v", open)
	}
	w.clock = w.clock.Add(time.Hour)
	w.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{ClaimID: open[0].ClaimID, InstallID: "local", State: "acked", Origin: "created", Proof: "strong", Lane: "keep-add", ItemID: "item"}, true, nil
	}
	must(w.Store.SettleDispatch(w.Context(), keep.Settler{Node: "node"}, keep.Settlement{DispatchID: open[0].ID, CanResume: true,
		Claim:   keep.Claim{State: keep.ClaimAcked, Origin: keep.ClaimOriginCreated, Proof: keep.ClaimProofStrong, KeepLane: true, ClaimID: open[0].ClaimID, InstallID: "local", ItemID: "item"},
		Reading: keep.Reading{State: keep.ReadComplete, At: w.clock, Item: is, ItemID: "item"}}, runner.Continuation(runner.Result{})))
}

// proven has a check find the kept NZB with a file of another size, as it is described now.
func (w *upWorld) proven(size int64) {
	w.Helper()
	ctx := w.Context()
	key := vault.Key(must(w.Store.Hold(ctx, w.was.HoldID)).VaultKey)
	check(w.T, w.Vault.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{{Name: w.was.FilePath, Size: size, Stored: true, Extents: []vault.Extent{{Size: size}}}}}))
	must(w.Store.RecordChanged(ctx, key))
	b := keep.Binding{FilePath: w.was.FilePath, FileSize: size}
	if !b.Verify(ctx, w.Vault, key) {
		w.Fatal("not covered")
	}
	check(w.T, w.Store.WriteNZBCheck(ctx, nextCheck(w.T, w.Sources, w.set), w.set, keep.NZBResult{Answer: keep.NZBThere, Whole: true, Proof: &b}, 1))
}

func (w *upWorld) replaced() string {
	var out []string
	rows := must(dbOf(w.Store).QueryContext(w.Context(), `SELECT content_key,name,why FROM keep_replaced WHERE keep_id=? AND at>0`, w.keep))
	defer rows.Close()
	for rows.Next() {
		var content, name, why string
		check(w.T, rows.Scan(&content, &name, &why))
		out = append(out, content+" "+name+" "+why)
	}
	return strings.Join(out, ", ")
}

// lose has the copy gone from the account, as a reading writes it down.
func (w *upWorld) lose() {
	w.Helper()
	w.exec(`UPDATE keep_routes SET status='gone',gone_at=? WHERE hold_id=?`, w.clock.UnixMilli(), w.was.HoldID)
	delete(w.account.Items, heldHash)
	if _, more, err := w.Store.FindLosses(w.Context(), 0); err != nil || more {
		w.Fatal(more, err)
	}
}

// look is the leader's at what was lost.
func (w *upWorld) look() {
	w.Helper()
	for _, lost := range must(w.Store.DueLosses(w.Context(), 20)) {
		must(w.Store.RepairTorrent(w.Context(), lost))
	}
}

// run has the runner take j up until it ends or waits. A step that is refused for
// what changed meanwhile is made again.
func (w *upWorld) run(j keep.Job) keep.Job {
	w.Helper()
	ctx := w.Context()
	for range 20 {
		j = must(w.Store.Job(ctx, j.ID))
		if j.Status != keep.JobQueued && j.Status != keep.JobParked && j.Status != keep.JobRunning || j.WaitUntil.After(w.clock) {
			doneHasACopy(w.T, w.Sources, j)
			return j
		}
		if j.Status == keep.JobRunning { // its step was refused
			j.Status = keep.JobQueued
			j = must(w.Store.UpdateJob(ctx, j))
		}
		j = must(w.Store.Advance(ctx, j, "node", 0, func(_ *keep.Store, j keep.Job, now time.Time, current bool) (keep.Job, error) {
			if j.Status = keep.JobCancelled; current {
				j.Status, j.OwnerNode, j.LeaseUntil, j.WaitUntil = keep.JobRunning, "node", now.Add(time.Hour), time.Time{}
			}
			return j, nil
		}))
		if j.Status != keep.JobRunning {
			return j
		}
		r := w.NewPass().Run(ctx, j)
		var err error
		if j = must(w.Store.Job(ctx, j.ID)); j.Status != keep.JobRunning {
			return j // it was ended meanwhile
		}
		if r.Settle != nil {
			_, err = w.Store.SettleDispatch(ctx, keep.Settler{Node: "node", Owner: j}, *r.Settle, runner.Continuation(r))
		} else {
			_, err = w.Store.Advance(ctx, j, "node", 0, func(tx *keep.Store, j keep.Job, now time.Time, current bool) (keep.Job, error) {
				if !current {
					j.Status = keep.JobCancelled
					return j, nil
				}
				next, err := runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now)
				if err == nil {
					err = tx.RecordStep(ctx, j, next, runner.SearchSaid(next, r), now)
				}
				if err == nil && r.Publish != nil {
					err = r.Publish(ctx, tx, j)
				}
				return next, err
			})
		}
		if r.Release != nil {
			r.Release()
		}
		if err != nil && !errors.Is(err, keep.ErrStale) {
			w.Fatal(err)
		}
	}
	w.Fatalf("no end: %+v", j)
	return j
}

// What is best goes first, whatever it is: a torrent that is on the account does not go before a
// better NZB that is stored, nor before one that has only to be downloaded.
func TestUpgradeTakesTheBestOfBothKinds(t *testing.T) {
	for _, fed := range []bool{false, true} {
		for _, stored := range []bool{true, false} {
			lesser, best := upTorrent(1, 1080), upNZB("a", 2160)
			w := newUpWorld(t, best, lesser)
			w.account.Items[lesser.InfoHash] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
			if stored {
				w.put(best)
			}
			begin := w.press
			if fed {
				begin = func() keep.Job { return w.offer(best, lesser) }
			}
			w.run(begin())
			if got := must(w.Store.BoundCopy(t.Context(), w.keep, w.title.Key)).Hold.Name; got != best.Name {
				t.Errorf("from a feed %t, stored %t: bound to %s", fed, stored, got)
			}
		}
	}
}

// An NZB of the feeds needs no account: a better one is taken while all are full, or none takes adds.
func TestUpgradeToAnNZBWithoutAnAccount(t *testing.T) {
	for _, full := range []bool{true, false} {
		w := newUpWorld(t, upNZB("a", 2160), upTorrent(1, 1080))
		if full {
			w.exec(`INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, w.clock.Add(48*time.Hour).UnixMilli())
		} else {
			w.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepAddsOff
			}
		}
		if j := w.run(w.offer(upNZB("a", 2160), upTorrent(1, 1080))); w.binding().ReleaseID != "a" || j.Status != keep.JobDone {
			t.Errorf("full %t: bound to %s: %+v", full, w.binding().ReleaseID, j)
		}
	}
}

// The lesser torrent that is on the account has its turn after a better NZB that comes to nothing,
// in the same step, and without an add. One that is still loading there holds up no better NZB.
func TestUpgradeTakesWhatIsThereNext(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rows    []core.Release
		up      upload
		loading bool
		want    string
	}{
		{"the NZB is incomplete", []core.Release{upNZB("a", 2160), upTorrent(1, 1080)}, upload{verdict: core.CopyMissing}, false, "r001"},
		{"it is the lesser one", []core.Release{upTorrent(1, 2160), upNZB("a", 1080)}, upload{}, false, "r001"},
		{"the torrent is loading", []core.Release{upNZB("a", 2160), upTorrent(1, 1080)}, upload{}, true, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newUpWorld(t, tc.rows...)
			w.uploads["a"] = tc.up
			state := debrid.ObservedFinished
			if tc.loading {
				state = debrid.ObservedTransfer
			}
			w.account.Items[rankedHash(1)] = []debrid.KeepItem{{ID: "item", State: state}}
			j := w.run(w.offer(tc.rows...))
			if got := w.binding().ReleaseID; got != tc.want || j.Status != keep.JobDone || j.Adds != 0 {
				t.Errorf("bound to %s: %+v", got, j)
			}
		})
	}
}

// While every account is full an upgrade holds out for the best torrent beside a lesser NZB that it
// could have now: it makes one add and no download if there is room soon, and takes the NZB when it
// has held out for long enough.
func TestUpgradeHoldsOutForRoom(t *testing.T) {
	for _, tc := range []struct {
		full        time.Duration
		want, tries string
		from, to    time.Duration
	}{{10 * time.Minute, "r001", "r001", 0, time.Hour}, {48 * time.Hour, "a", "a", 20 * time.Hour, 21 * time.Hour}} {
		rows := []core.Release{upTorrent(1, 2160), upNZB("a", 1080)}
		w := newUpWorld(t, rows...)
		w.exec(`INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, w.clock.Add(tc.full).UnixMilli())
		began := w.clock
		j := w.run(w.offer(rows...))
		for ; j.Status == keep.JobParked && w.clock.Sub(began) < 25*time.Hour; j = w.run(j) {
			w.clock = w.clock.Add(10 * time.Minute)
		}
		after := w.clock.Sub(began)
		if got := w.binding().ReleaseID; got != tc.want || strings.Join(slices.Concat(w.adds, w.fetched), " ") != tc.tries || after < tc.from || after > tc.to {
			t.Errorf("full for %v: after %v bound to %s, adds %v, fetched %v: %+v", tc.full, after, got, w.adds, w.fetched, j)
		}
	}
}

// A torrent that an account still loads is left to whom it is for. The upgrade that takes a better
// NZB has no add of it, and the add of another title stays as it was. An upgrade with an add of its
// own open follows that to its end, whatever else can be had meanwhile.
func TestUpgradeBesideATorrentThatLoads(t *testing.T) {
	best, lesser := upNZB("a", 2160), upTorrent(1, 1080)
	t.Run("another title's", func(t *testing.T) {
		w := newUpWorld(t, best, lesser)
		w.account.Items[lesser.InfoHash] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedTransfer}}
		w.exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 VALUES('other','one','k','account','cred',?,'keep',99,99,?,'','','','sent',?,0,0)`, lesser.InfoHash, int64(core.EpisodeKey(1, 1, 3)), w.clock.UnixMilli())
		j := w.run(w.offer(best, lesser))
		var state string
		check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT state FROM keep_dispatches WHERE dispatch_id='other'`).Scan(&state))
		if w.binding().ReleaseID != "a" || j.Status != keep.JobDone || len(w.adds) != 0 || len(w.open()) != 0 || state != "sent" {
			t.Errorf("bound to %s, adds %v, open %v, the other add is %s: %+v", w.binding().ReleaseID, w.adds, w.open(), state, j)
		}
	})
	t.Run("its own", func(t *testing.T) {
		w := newUpWorld(t, best, lesser)
		w.takes(debrid.KeepPending)
		w.uploads["a"] = upload{refuse: fetchError{end: core.KeepFetchDay, until: w.clock.Add(48 * time.Hour)}}
		j := w.run(w.offer(best, lesser))
		for began := w.clock; len(w.open()) == 0 && w.clock.Sub(began) < 25*time.Hour; j = w.run(j) {
			w.clock = w.clock.Add(30 * time.Minute)
		}
		w.uploads["a"], w.fetched = upload{}, nil
		w.account.Items[lesser.InfoHash] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedTransfer}}
		w.clock = w.clock.Add(time.Hour)
		if j = w.run(j); len(w.open()) != 1 || j.Status != keep.JobParked {
			t.Fatalf("open %v: %+v", w.open(), j)
		}
		w.account.Items[lesser.InfoHash] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
		w.read(keep.ItemUsable)
		if j = w.run(j); w.binding().ReleaseID != "r001" || j.Status != keep.JobDone || len(w.open()) != 0 || len(w.adds) != 1 || len(w.fetched) != 0 {
			t.Errorf("bound to %s, adds %v, fetched %v, open %v: %+v", w.binding().ReleaseID, w.adds, w.fetched, w.open(), j)
		}
	})
}

// An upgrade holds out for the best NZB while its indexer hands out none to it today, and looks
// again at least each half hour, for nobody knows when that changes. It holds out for none of an
// indexer that never gives it any. A new post that lacks an article is held out for as well.
func TestUpgradeBesideAClosedIndexer(t *testing.T) {
	day, never := upload{refuse: fetchError{end: core.KeepFetchDay, until: executionTime.Add(9 * time.Hour)}}, upload{refuse: fetchError{end: core.KeepFetchNever, none: true}}
	lesser := upNZB("b", 1080)
	lesser.IndexerID = "other"
	for name, tc := range map[string]struct {
		rows  []core.Release
		up    upload
		held  bool          // the torrent among them was refused for some hours
		opens time.Duration // when it can be had, if it can
		want  string
		at    time.Duration // when it is over, at the latest
	}{
		"today":                     {rows: []core.Release{upNZB("a", 2160), lesser}, up: day, want: "b", at: 21 * time.Hour},
		"today, and it opens":       {rows: []core.Release{upNZB("a", 2160), lesser}, up: day, opens: 8 * time.Hour, want: "a", at: 9 * time.Hour},
		"today, and nothing lesser": {rows: []core.Release{upNZB("a", 2160)}, up: day, want: "old", at: 24 * time.Hour},
		"never":                     {rows: []core.Release{upNZB("a", 2160), lesser}, up: never, want: "b"},
		"never, and nothing lesser": {rows: []core.Release{upNZB("a", 2160)}, up: never, want: "old"},
		"a new post":                {rows: []core.Release{upNZB("a", 2160), lesser}, up: upload{verdict: core.CopyMissing, posted: executionTime}, opens: time.Hour, want: "a", at: 2 * time.Hour},
		"a new post, and a torrent that was refused": {rows: []core.Release{upNZB("a", 2160), upTorrent(1, 1080)}, up: upload{verdict: core.CopyMissing, posted: executionTime}, held: true, opens: time.Hour, want: "a", at: 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			w := newUpWorld(t, tc.rows...)
			w.uploads["a"] = tc.up
			j := w.offer(tc.rows...)
			if tc.held {
				w.exec(`UPDATE keep_jobs SET attempts=? WHERE id=?`, string(must(json.Marshal([]keep.Attempt{keep.HeldNote(tc.rows[1].ID, tc.rows[1].TorrentInfoHash(), w.clock.Add(15*time.Hour))}))), j.ID)
			}
			for j = w.run(j); j.Status == keep.JobParked; j = w.run(j) {
				if w.clock.Sub(executionTime) > 25*time.Hour {
					t.Fatalf("no end: %+v", j)
				}
				w.clock = w.clock.Add(30 * time.Minute)
				if tc.opens != 0 && w.clock.Sub(executionTime) == tc.opens {
					w.uploads["a"] = upload{}
				}
			}
			if tc.opens != 0 && slices.Contains(w.fetched, "b") {
				t.Errorf("fetched %v", w.fetched)
			}
			if got := must(w.Store.BoundCopy(t.Context(), w.keep, w.title.Key)).Hold.ReleaseID; got != tc.want || w.clock.Sub(executionTime) > tc.at {
				t.Errorf("after %v it has %s: %+v", w.clock.Sub(executionTime), got, j)
			}
		})
	}
}

// If neither the NZB nor its indexer says how old a post is, the feed that brought it does, for an
// upgrade as for a title that misses its copy.
func TestUpgradeToANewPostByItsFeed(t *testing.T) {
	for _, tc := range []struct {
		listed time.Duration // before now; 0: no feed says
		want   string
	}{{time.Hour, "a"}, {3 * time.Hour, "b"}, {0, "b"}} {
		best, lesser := upNZB("a", 2160), upNZB("b", 1080)
		w := newUpWorld(t, best, lesser)
		w.uploads["a"] = upload{verdict: core.CopyMissing}
		j := w.offer(best, lesser)
		picks, _ := j.Answer()
		if tc.listed != 0 {
			picks[0].Listed = w.clock.Add(-tc.listed).UnixMilli()
		}
		w.exec(`UPDATE keep_jobs SET resume_release=? WHERE id=?`, keep.WithAnswer("", picks, false), j.ID)
		if j = w.run(j); j.Status == keep.JobParked {
			w.uploads["a"], w.clock = upload{}, w.clock.Add(time.Hour)
			j = w.run(j)
		}
		if got := w.binding().ReleaseID; got != tc.want || strings.Count(strings.Join(w.fetched, " "), "a") != 1 {
			t.Errorf("listed %v ago: bound to %s, fetched %v: %+v", tc.listed, got, w.fetched, j)
		}
	}
}

// Whichever way a copy comes to the title, it is compared with what the title has,
// and only a better one replaces that. An add that loses is closed, and what it
// brought stays on the account.
func TestUpgradeBindsOnlyTheBetter(t *testing.T) {
	hash := rankedHash(1)
	there := []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
	const same = "the same copy"
	content := func(w *upWorld, r core.Release) string {
		if r.Protocol == core.ProtocolUsenet {
			return string(w.put(r))
		}
		return r.TorrentInfoHash()
	}
	ways := []struct {
		name string
		row  core.Release
		// run has the release come to the title by the job j; meanwhile is called when
		// all that is left is the last look before the copy is bound.
		run func(w *upWorld, j keep.Job, meanwhile func()) keep.Job
	}{
		{"on the account", upTorrent(1, 1080), func(w *upWorld, j keep.Job, meanwhile func()) keep.Job {
			w.account.Items[hash] = there
			w.RemovalStarted = func(context.Context, string, string, string) (bool, error) { meanwhile(); return false, nil }
			return w.run(j)
		}},
		{"added at once", upTorrent(1, 1080), func(w *upWorld, j keep.Job, meanwhile func()) keep.Job {
			w.RemovalStarted = func(context.Context, string, string, string) (bool, error) { meanwhile(); return false, nil }
			return w.run(j)
		}},
		{"added, and finished later", upTorrent(1, 1080), func(w *upWorld, j keep.Job, meanwhile func()) keep.Job {
			w.takes(debrid.KeepPending)
			if j = w.run(j); len(w.adds) == 0 {
				return j
			}
			w.account.Items[hash] = there
			w.read(keep.ItemUsable)
			meanwhile()
			return w.run(j)
		}},
		{"NZB", upNZB("a", 1080), func(w *upWorld, j keep.Job, meanwhile func()) keep.Job {
			w.during = func(string) { meanwhile() }
			return w.run(j)
		}},
	}
	for _, tc := range []struct {
		name      string
		before    func(w *upWorld, r core.Release)
		meanwhile func(w *upWorld)
		better    bool
	}{
		{name: "better", better: true},
		{name: "worse by its size", before: func(w *upWorld, r core.Release) {
			w.size = 1 << 28
			w.uploads["a"] = upload{size: 1 << 28}
		}},
		{name: same}, // by another name
		{name: "one it let go before", before: func(w *upWorld, r core.Release) {
			w.exec(`INSERT INTO keep_replaced(keep_id,protocol,content_key,name,why,at) VALUES(?,?,?,'before','quality',0)`, w.keep, r.Protocol, content(w, r))
		}},
		{name: "a person chose its copy meanwhile", meanwhile: func(w *upWorld) {
			w.exec(`UPDATE keep_bindings SET bound_by=? WHERE keep_id=?`, keep.BoundByPick, w.keep)
		}},
		{name: "pinned meanwhile", meanwhile: func(w *upWorld) {
			w.exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1) ON CONFLICT DO NOTHING`, int64(w.title.Key))
		}},
		{name: "blocked meanwhile", meanwhile: func(w *upWorld) { w.bars = true }},
		{name: "not better any more", meanwhile: func(w *upWorld) { w.no = true }},
	} {
		for i := range 2 * len(ways) {
			by, fed, name := ways[i%len(ways)], i >= len(ways), "/for a person"
			if fed {
				name = "/for nobody"
			}
			t.Run(tc.name+"/"+by.name+name, func(t *testing.T) {
				w := newUpWorld(t, by.row)
				if tc.name == same {
					w = newHeldWorld(t, by.row, by.row)
				}
				if tc.before != nil {
					tc.before(w, by.row)
				}
				begin, searches := w.press, 1
				if fed {
					begin, searches = func() keep.Job { return w.offer(by.row) }, 0
				}
				j := by.run(w, begin(), func() {
					if tc.meanwhile != nil {
						tc.meanwhile(w)
					}
				})
				if tc.name == "worse by its size" && by.name == "added at once" && len(w.open()) != 0 {
					t.Error("the add it lost by is open")
				}
				if len(w.open()) != 0 { // the leader reads it, and hands it to the job if that is still there
					w.account.Items[hash] = there
					w.read(keep.ItemUsable)
					j = w.run(j)
				}
				b := w.binding()
				switch {
				case w.searches != searches:
					t.Errorf("%d searches", w.searches)
				case len(w.open()) != 0:
					t.Errorf("open: %+v", w.open())
				case tc.better && (b.HoldID == w.was.HoldID || b.ReleaseID != by.row.ID || j.Status != keep.JobDone || w.replaced() != heldHash+" "+w.name+" quality"):
					t.Errorf("bound to %+v, let go %q: %+v", b, w.replaced(), j)
				case !tc.better && (b.HoldID != w.was.HoldID || b.FilePath != w.was.FilePath || j.Status == keep.JobDone || w.replaced() != ""):
					t.Errorf("bound to %+v, let go %q: %+v", b, w.replaced(), j)
				}
				told := 0
				for _, e := range must(w.service().TitleHistory(t.Context(), keep.Principal{Owner: true}, w.title.Key)) {
					if e.Event == keep.EventReplaced && e.Name == w.name && e.Result == "quality" {
						told++
					}
				}
				if told != map[bool]int{true: 1}[tc.better] {
					t.Errorf("told %d times", told)
				}
				if tc.name == "worse by its size" && !strings.HasSuffix(tried(j), by.row.ID+" "+keep.AttemptUnfit) {
					t.Errorf("tried %q", tried(j))
				}
			})
		}
	}
}

// The copy that a title has is proven to be larger while a better one is on its way. What
// comes is judged by the size of today: beside 3 GiB one of 1 GiB is not better any more.
func TestUpgradeOfACopyThatIsLarger(t *testing.T) {
	there := []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
	for name, row := range map[string]core.Release{"on the account": upTorrent(1, 1080), "added at once": upTorrent(1, 1080), "NZB": upNZB("a", 1080)} {
		for _, grows := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, grows %v", name, grows), func(t *testing.T) {
				w := newHeldWorld(t, upNZB("old", 720), row)
				if name == "on the account" {
					w.account.Items[row.TorrentInfoHash()] = there
				}
				meanwhile := func() {
					if !grows || w.grown != 0 {
						return
					}
					w.grown = 3 << 30
					w.proven(w.grown)
				}
				w.RemovalStarted = func(context.Context, string, string, string) (bool, error) { meanwhile(); return false, nil }
				w.during = func(string) { meanwhile() }
				j := w.run(w.press())
				if len(w.open()) != 0 { // the leader reads it, and hands it to the job
					w.account.Items[row.TorrentInfoHash()] = there
					w.read(keep.ItemUsable)
					j = w.run(j)
				}
				b := w.binding()
				if grows && (b.HoldID != w.was.HoldID || b.FileSize != w.grown || w.replaced() != "") {
					t.Errorf("bound to %+v, let go %q: %+v", b, w.replaced(), j)
				}
				if grows && !strings.HasSuffix(tried(j), row.ID+" "+keep.AttemptUnfit) {
					t.Errorf("not judged anew: tried %q, %+v", tried(j), j)
				}
				if !grows && (b.HoldID == w.was.HoldID || j.Status != keep.JobDone) {
					t.Errorf("bound to %+v: %+v", b, j)
				}
			})
		}
	}
}

// A Search for one version compares with the copy that this version has, by its profile, and
// leaves the other version's copy alone.
func TestUpgradeOfOneVersion(t *testing.T) {
	const own = "00000000000000000000000000000000000000ee"
	for _, tc := range []struct {
		version string
		row     core.Release
		better  bool
	}{
		{"uhd", upTorrent(1, 1080), false}, // better than the first version's alone
		{"uhd", upTorrent(1, 2160), true},
		{keep.AutoSlot, upTorrent(1, 1080), true},
	} {
		t.Run(tc.version+"/"+tc.row.Name, func(t *testing.T) {
			w := newUpWorld(t, tc.row)
			ctx, first := t.Context(), w.keep
			check(t, w.service().SetVersions(ctx, keep.Principal{ID: 1, Owner: true}, w.title.Key, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
			second := must(w.Store.Find(ctx, w.title.Key, keep.ScopeTitle, "uhd"))
			mine := upTorrent(2, 1080)
			mine.InfoHash, mine.Name = own, "Signal.S01E02.1080p.WEB-DL.H264-OWN"
			w.account.Items[own] = []debrid.KeepItem{{ID: "own", State: debrid.ObservedFinished}}
			w.Version = func(_ context.Context, _ *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
				return core.KeepAnswer{KeepReview: core.KeepReview{Eligible: []core.Release{mine}, Steps: []int{0}}}, nil
			}
			if j := follow(t, w.Sources, must(w.Store.Jobs(ctx, second.ID))[0]); j.Status != keep.JobDone {
				t.Fatalf("no copy: %+v", j)
			}
			other := second.ID
			if w.version = tc.version; tc.version == "uhd" {
				w.keep, w.profile, w.name, other = second.ID, "4K", mine.Name, first
				w.was = w.binding()
			}
			before := must(w.Store.Bindings(ctx, other))[0]
			w.Version = func(_ context.Context, _ *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
				return core.KeepAnswer{KeepReview: core.KeepReview{Eligible: []core.Release{tc.row}, Steps: []int{0}}}, nil
			}
			w.account.Items[tc.row.InfoHash] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
			j := w.run(w.press())
			if got := w.binding(); (got.HoldID != w.was.HoldID) != tc.better || (j.Status == keep.JobDone) != tc.better {
				t.Errorf("bound to %+v: %+v", got, j)
			}
			if after := must(w.Store.Bindings(ctx, other))[0]; after.HoldID != before.HoldID || after.Revision != before.Revision {
				t.Errorf("the other version has %+v, before %+v", after, before)
			}
		})
	}
}

// A loss comes before a better copy, at whatever point it is found, whether the leader
// has looked at it yet or not. Only an add that is open is seen through: what it brings
// is bound as for any title without a copy.
func TestUpgradeEndsWithALoss(t *testing.T) {
	hash := rankedHash(1)
	for _, looked := range []bool{false, true} {
		for _, tc := range []struct {
			name string
			run  func(w *upWorld, lose func()) keep.Job
			adds int
			want keep.JobStatus
		}{
			{"before the claim", func(w *upWorld, lose func()) keep.Job {
				j := w.press()
				lose()
				return w.run(j)
			}, 0, keep.JobCancelled},
			{"before the send", func(w *upWorld, lose func()) keep.Job {
				add := w.Add
				w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					lose()
					return add(ctx, id, q)
				}
				return w.run(w.press())
			}, 0, keep.JobCancelled},
			{"before the copy is bound", func(w *upWorld, lose func()) keep.Job {
				w.account.Items[hash] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
				w.RemovalStarted = func(context.Context, string, string, string) (bool, error) { lose(); return false, nil }
				return w.run(w.press())
			}, 0, keep.JobCancelled},
			{"with an add open", func(w *upWorld, lose func()) keep.Job {
				w.takes(debrid.KeepPending)
				j := w.run(w.press())
				lose()
				if j = w.run(j); j.Status != keep.JobParked {
					w.Errorf("not followed: %+v", j)
				}
				w.account.Items[hash] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
				w.no = true // nothing would be better
				w.read(keep.ItemUsable)
				return w.run(j)
			}, 1, keep.JobDone},
		} {
			t.Run(fmt.Sprintf("%s/looked at %v", tc.name, looked), func(t *testing.T) {
				w := newUpWorld(t, upTorrent(1, 1080))
				once := false
				j := tc.run(w, func() {
					if once {
						return
					}
					once = true
					if w.lose(); looked {
						w.look()
					}
				})
				if j.Status != tc.want || len(w.adds) != tc.adds || w.replaced() != "" {
					t.Errorf("sent %v, let go %q: %+v", w.adds, w.replaced(), j)
				}
				if b := w.binding(); (b.ReleaseID == "r001") != (tc.want == keep.JobDone) {
					t.Errorf("bound to %+v", b)
				}
				w.look()
				working := 0
				for _, j := range must(w.Store.Jobs(t.Context(), w.keep)) {
					if j.Kind == keep.JobPutBack && j.Status == keep.JobQueued {
						working++
					}
				}
				if working != map[bool]int{true: 1}[tc.want == keep.JobCancelled] {
					t.Errorf("%d jobs for the loss", working)
				}
			})
		}
	}
}

// One search, and then what that found: three releases are tried at most, whatever
// they are, and nothing is asked of the title's own copy.
func TestUpgradeTries(t *testing.T) {
	missing := upload{verdict: core.CopyMissing}
	for _, tc := range []struct {
		name    string
		rows    []core.Release
		uploads map[string]upload
		takes   debrid.KeepOutcome
		tried   string
		bound   string
		off     bool   // nothing is added
		said    string // of its search, by the step that ran it
	}{
		{name: "nothing better", said: "none-better", rows: []core.Release{upTorrent(1, 720), upNZB("a", 480)}},
		{name: "nothing at all", said: "none-better"},
		{name: "only the better ones", said: "adding", rows: []core.Release{upTorrent(1, 720), upTorrent(2, 1080)}, tried: "r002 arrived", bound: "r002"},
		{name: "adds are off", rows: []core.Release{upTorrent(1, 1080)}, off: true, said: "adds-off"},
		{name: "torrents", said: "adding", rows: []core.Release{upTorrent(1, 1080), upTorrent(2, 1080), upTorrent(3, 1080), upTorrent(4, 1080)}, takes: debrid.KeepRejected, tried: "r001 refused, r002 refused, r003 refused"},
		{name: "NZBs", said: "waiting", rows: []core.Release{upNZB("a", 1080), upNZB("b", 1080), upNZB("c", 1080), upNZB("d", 1080)}, uploads: map[string]upload{"a": missing, "b": missing, "c": missing},
			tried: "a articles-missing, b articles-missing, c articles-missing"},
		{name: "both", said: "waiting", rows: []core.Release{upNZB("a", 1080), upTorrent(1, 1080), upNZB("b", 1080), upTorrent(2, 1080)}, uploads: map[string]upload{"a": missing, "b": missing}, takes: debrid.KeepRejected,
			tried: "a articles-missing, r001 refused, b articles-missing"},
		{name: "an NZB that cannot be proven", said: "waiting", rows: []core.Release{upNZB("a", 1080), upNZB("b", 1080)}, uploads: map[string]upload{"a": {why: core.ErrCopyProviderContradicts}}, tried: "a unproven, b matched", bound: "b"},
		{name: "only one that cannot be proven", said: "waiting", rows: []core.Release{upNZB("a", 1080)}, uploads: map[string]upload{"a": {why: core.ErrCopyProviderContradicts}}, tried: "a unproven"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newUpWorld(t, tc.rows...)
			w.uploads = tc.uploads
			if tc.takes != "" {
				w.takes(tc.takes)
			}
			if tc.off {
				w.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
					return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepAddsOff
				}
			}
			j := w.run(w.press())
			if got := tried(j); got != tc.tried || w.searches != 1 {
				t.Errorf("tried %q, want %q, %d searches", got, tc.tried, w.searches)
			}
			b := w.binding()
			if tc.bound == "" && (b.HoldID != w.was.HoldID || j.Status != keep.JobFailed) || tc.bound != "" && (b.ReleaseID != tc.bound || j.Status != keep.JobDone) {
				t.Errorf("bound to %+v: %+v", b, j)
			}
			searched := ""
			for _, e := range must(w.service().TitleHistory(t.Context(), keep.Principal{Owner: true}, w.title.Key)) {
				if e.Event == keep.EventAddEnded && e.Name == "" {
					t.Errorf("without a name: %+v", e)
				}
				if e.Event == keep.EventSearched && searched == "" { // the newest comes first
					searched = e.Result
				}
			}
			if searched != tc.said {
				t.Errorf("its search is said to be %q, want %q", searched, tc.said)
			}
		})
	}
}

// A comparison that cannot be made ends no add of itself: the profile can be there again,
// and Keep be switched on. But when the day of the upgrade is over the add ends as one
// that is not better, and no file selection is sent for it.
func TestUpgradeEndsWithoutAComparison(t *testing.T) {
	for _, why := range []error{errors.New("no such profile"), errors.New("no scorer"), errors.New("keep is off"), nil} {
		for _, is := range []keep.ItemState{keep.ItemUsable, keep.ItemSelect} {
			t.Run(fmt.Sprintf("%v/selected %v", why, is == keep.ItemSelect), func(t *testing.T) {
				w := newUpWorld(t, upTorrent(1, 1080))
				w.takes(debrid.KeepPending)
				w.ResumeSelection = func(context.Context, string, debrid.KeepResume) error {
					t.Error("files selected")
					return nil
				}
				began := w.clock
				j := w.run(w.press())
				w.account.Items[rankedHash(1)] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
				if is == keep.ItemSelect {
					w.account.Items[rankedHash(1)][0].State = debrid.ObservedTransfer
				}
				w.fails, w.no = why, why == nil // or it is not better any more
				for len(w.open()) != 0 && w.clock.Before(began.Add(30*time.Hour)) {
					w.read(is)
					if j = w.run(j); why != nil && len(w.open()) == 0 && w.clock.Before(j.CreatedAt.Add(keep.SeasonJobWait)) {
						t.Fatalf("closed after %v", w.clock.Sub(began))
					}
				}
				ends := began.Add(time.Hour)
				if why != nil {
					ends = began.Add(keep.SeasonJobWait)
				}
				if len(w.open()) != 0 || w.clock.After(ends) || !strings.HasSuffix(tried(j), "r001 "+keep.AttemptUnfit) || w.binding().HoldID != w.was.HoldID {
					t.Errorf("after %v open %+v, tried %q", w.clock.Sub(began), w.open(), tried(j))
				}
				w.fails, w.no = nil, false
				if w.clock = w.clock.Add(keep.SeasonJobWait); w.run(j).Status != keep.JobFailed {
					t.Errorf("not over: %+v", j)
				}
				w.press()
			})
		}
	}
}

// Of a search that went without a source, too, an upgrade takes nothing but what is
// better, and that at once. With nothing better it looks once more, within its day, when
// the source can be asked. Then it is over, and the history says that one was missing.
func TestUpgradeOfAnUnansweredSearch(t *testing.T) {
	gap := func(d time.Duration, spaced bool) func(time.Time) error {
		return func(now time.Time) error {
			return &core.KeepGapError{Until: now.Add(d), Near: spaced, Err: core.ErrSourceUnavailable}
		}
	}
	unknown := func(time.Time) error { return core.ErrSourceUnavailable }
	for _, tc := range []struct {
		name     string
		gap      func(time.Time) error
		better   bool
		held     bool // an account has it already
		searches int
		after    time.Duration // when it is over, at least
	}{
		{"nobody knows when", unknown, false, false, 1, 0},
		{"paused", gap(time.Hour, false), false, false, 2, time.Hour},
		{"for most of the day", gap(20*time.Hour, false), false, false, 2, 20 * time.Hour},
		{"for longer than its day", gap(48*time.Hour, false), false, false, 1, 0},
		{"spaced", gap(30*time.Second, true), false, false, 2, 30 * time.Second},
		{"something better, nobody knows when", unknown, true, false, 1, 0},
		{"something better, paused", gap(time.Hour, false), true, false, 1, 0},
		{"something better, spaced", gap(30*time.Second, true), true, false, 2, 30 * time.Second},
		{"something better at hand, spaced", gap(30*time.Second, true), true, true, 1, 0},
	} {
		for _, rows := range []bool{false, true} { // some source had rows, whatever they are
			t.Run(fmt.Sprintf("%s, rows %v", tc.name, rows), func(t *testing.T) {
				w := newUpWorld(t, upTorrent(1, map[bool]int{false: 720, true: 1080}[tc.better]), upNZB("a", 480))
				if tc.held {
					w.account.Items[rankedHash(1)] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
				}
				review, began := w.Review, w.clock
				w.Review = func(ctx context.Context, t *core.Title, as core.KeepAsker) (core.KeepReview, error) {
					w.partial = tc.gap(w.clock)
					out, err := review(ctx, t, as)
					if out.IndexerRows = 0; rows {
						out.IndexerRows = len(out.Eligible)
					}
					return out, err
				}
				j := w.run(w.press())
				for n := 0; j.Status == keep.JobParked && n < 5; n++ {
					if j.Outcome != keep.JobWaiting || !j.LooksAgain() {
						t.Fatalf("it waits as %+v", j)
					}
					w.clock = j.WaitUntil
					j = w.run(j)
				}
				if after := w.clock.Sub(began); w.searches != tc.searches || after < tc.after || after > tc.after+time.Hour || len(w.fetched) != 0 ||
					j.Status != map[bool]keep.JobStatus{false: keep.JobFailed, true: keep.JobDone}[tc.better] || (w.binding().HoldID != w.was.HoldID) != tc.better {
					t.Errorf("%d searches, over after %v: %+v", w.searches, after, j)
				}
				told := false
				for _, e := range must(w.service().TitleHistory(t.Context(), keep.Principal{Owner: true}, w.title.Key)) {
					if e.Event == keep.EventSearched && !told {
						told = true
						if !e.Detail.Missing || !tc.better && e.Result != keep.NoneBetter {
							t.Errorf("the history says %+v", e)
						}
					}
				}
				if !told {
					t.Error("the history says nothing")
				}
			})
		}
	}
}

// A torrent that a feed named is taken for what its own file says, as for any title
// that takes what feeds bring; what a person searches for goes by the choice alone. A
// film that has no home release any more, by its date, gets nothing of a feed.
func TestUpgradeOfTheFeedsIsCareful(t *testing.T) {
	// An add whose file is another's is over at once, whether the account answers with it or
	// has it later.
	for _, later := range []bool{false, true} {
		w := newUpWorld(t, upTorrent(1, 1080))
		w.account.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{{Path: "Harbour.Lights.S01E02.mkv", Size: w.size, Selected: true}, {Path: "Signal.S01E03.mkv", Size: w.size, Selected: true}}, nil
		}
		if later {
			w.takes(debrid.KeepPending)
		}
		began := w.clock
		j := w.run(w.offer(upTorrent(1, 1080)))
		if later {
			w.account.Items[rankedHash(1)] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
			w.read(keep.ItemUsable)
			j = w.run(j)
		}
		if len(w.open()) != 0 || !strings.Contains(tried(j), "r001 "+keep.AttemptUnfit) || strings.Contains(tried(j), "failed") || w.clock.Sub(began) > time.Hour ||
			j.Status != keep.JobFailed || w.binding().HoldID != w.was.HoldID {
			t.Errorf("later %v: open %+v, tried %q, %s", later, w.open(), tried(j), j.Status)
		}
	}
	early := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "The Signal", Year: 2026, Released: executionTime.AddDate(0, 0, -20), HomeReleaseChecked: true, HomeVideoReleased: executionTime.AddDate(0, 0, 60)}
	for _, tc := range []struct {
		name        string
		set         func(*upWorld)
		person, own bool // whether it replaces the copy
	}{
		{"its own", func(*upWorld) {}, true, true},
		{"named as another show's", func(w *upWorld) {
			w.account.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{{Path: "Harbour.Lights.S01E02.mkv", Size: w.size, Selected: true}, {Path: "Signal.S01E03.mkv", Size: w.size, Selected: true}}, nil
			}
		}, false, false},
	} {
		for _, fed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, by a feed %v", tc.name, fed), func(t *testing.T) {
				row := upTorrent(1, 1080)
				w := newUpWorld(t, row)
				tc.set(w)
				begin, want := w.press, tc.person
				if fed {
					begin, want = func() keep.Job { return w.offer(row) }, tc.own
				}
				j := w.run(begin())
				if got := w.binding().HoldID != w.was.HoldID; got != want {
					t.Errorf("replaced %v, want %v: %+v", got, want, j)
				}
			})
		}
	}
	row := upTorrent(1, 1080)
	row.Name = "The.Signal.2026.1080p.WEB-DL.H264-GRP"
	w := newUpWorld(t, row)
	w.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{}, nil }
	for _, tc := range []struct {
		begin func() keep.Job
		want  int
	}{{func() keep.Job { return w.offer(row) }, 0}, {func() keep.Job { j := w.offer(row); j.Batch = "b"; return j }, 1}} {
		p := w.newPass()
		p.up = &upgrading{lost: true}
		j := tc.begin()
		l, err := p.look(t.Context(), j, &early, false, false, executionTime)
		check(t, err)
		rows, err := l.search(t.Context(), &early, core.KeepAsker{Profile: "HD"})
		if err != nil || len(rows) != tc.want {
			t.Errorf("a film that is not out, batch %q: %+v, %v", j.Batch, rows, err)
		}
	}
}

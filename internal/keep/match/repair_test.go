package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// lost is a show of six episodes of which the second and the third are bound to
// one torrent that is gone from the account. A person keeps the second.
func lost(t *testing.T, before func(w *seasonShow, two keep.Binding)) (w *seasonShow, two, three keep.Binding) {
	w = newSeasonShow(t, 6, 6)
	ctx := t.Context()
	two = w.binding(w.run(w.NewPass(), w.give(2, fixtureHash)))
	three = w.binding(w.run(w.NewPass(), w.give(3, fixtureHash)))
	if two.HoldID == 0 || three.HoldID != two.HoldID {
		t.Fatalf("bound %+v and %+v", two, three)
	}
	k := w.of(2)
	must(w.Store.Add(ctx, keep.Keep{TitleKey: k.TitleKey, Scope: k.Scope, Profile: k.Profile}, keep.Reason{Reason: "owner", Source: "2"}))
	if before != nil {
		before(w, two)
	}
	must(dbOf(w.Store).ExecContext(ctx, `UPDATE keep_routes SET status='gone',gone_at=? WHERE hold_id=?`, executionTime.UnixMilli(), two.HoldID))
	w.account.Items = nil
	w.account.State = func(context.Context, string, string) debrid.KeepLookup {
		return debrid.KeepLookup{Answer: debrid.KeepGone}
	}
	if _, more, err := w.Store.FindLosses(ctx, 0); err != nil || more {
		t.Fatal(more, err)
	}
	w.lists = 0
	clear(w.asked)
	return w, two, three
}

// repair looks at the torrent as the leader does, and returns the job that puts it
// back, if one began.
func (w *seasonShow) repair() (keep.Job, bool) {
	w.Helper()
	j, ok := w.goesOn()
	_, repairs := j.Repairs()
	return j, ok && repairs
}

// goesOn is repair for any job that began for a lost copy.
func (w *seasonShow) goesOn() (keep.Job, bool) {
	w.Helper()
	ctx := w.Context()
	begun := false
	for _, lost := range must(w.Store.DueLosses(ctx, 20)) {
		begun = must(w.Store.RepairTorrent(ctx, lost)) || begun
	}
	for _, ep := range []int{2, 3} {
		for _, j := range must(w.Store.Jobs(ctx, w.of(ep).ID)) {
			if begun && j.Kind == keep.JobPutBack && j.Status == keep.JobQueued {
				return j, true
			}
		}
	}
	return keep.Job{}, false
}

// Of a torrent that is put back only the kind counts, wherever it was listed once.
func TestSourcesOfARepair(t *testing.T) {
	for _, may := range []bool{true, false} {
		w, _, _ := lost(t, nil)
		w.MayCome = func(_ core.RatingKey, _ core.KeepAsker, rel core.Release) bool {
			if rel.IndexerID != "" || rel.Protocol != core.ProtocolTorrent {
				t.Errorf("asked about %+v", rel)
			}
			return may
		}
		var asked, refused int
		w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			asked++
			err := q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download})
			if errors.Is(err, keep.ErrStale) {
				refused++
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
			}
			check(t, err)
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected, ClaimID: "claim"}, nil
		}
		start, ok := w.repair()
		if !ok {
			t.Fatal("no repair")
		}
		w.NewPass().Run(w.Context(), leaseJob(t, w.Sources, start))
		if asked != 1 || (refused == 0) != may {
			t.Errorf("may come %v: %d adds, %d of them refused", may, asked, refused)
		}
	}
}

// The lost torrent is added once, as what it was: no search, the same hold, the
// same file, and a person's pick stays one. What cannot be had ends the job.
func TestRepairJob(t *testing.T) {
	for _, tc := range []struct {
		name    string
		before  func(w *seasonShow, two keep.Binding)
		setup   func(w *seasonShow)
		outcome debrid.KeepOutcome
		want    keep.JobStatus
		sent    int
		note    string
		by      keep.BoundBy
	}{
		{name: "added", outcome: debrid.KeepReady, want: keep.JobDone, sent: 1, note: "arrived", by: keep.BoundByMatch},
		{name: "picked by a person", before: func(w *seasonShow, two keep.Binding) {
			for _, ep := range []int{2, 3} {
				must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=?`, w.of(ep).ID))
			}
		}, outcome: debrid.KeepReady, want: keep.JobDone, sent: 1, note: "arrived", by: keep.BoundByPick},
		{name: "somebody put it back", setup: func(w *seasonShow) {
			w.account.Items = map[string][]debrid.KeepItem{fixtureHash: {{ID: "again", State: debrid.ObservedFinished}}}
		}, want: keep.JobDone, note: "matched", by: keep.BoundByMatch},
		{name: "refused", outcome: debrid.KeepRejected, want: keep.JobFailed, sent: 1, note: "refused", by: keep.BoundByMatch},
		{name: "blocked for the title", setup: func(w *seasonShow) {
			w.Bars = func(key core.RatingKey, _ core.Release) bool { return key == core.EpisodeKey(2, 1, 2) }
		}, want: keep.JobFailed, note: keep.AttemptUnfit, by: keep.BoundByMatch},
		{name: "another account comes first", setup: func(w *seasonShow) {
			first := w.has("two", nil)
			w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{first, w.account} }
		}, outcome: debrid.KeepReady, want: keep.JobDone, sent: 1, note: "arrived", by: keep.BoundByMatch},
		{name: "outside the profile now, picked by a person too", before: func(w *seasonShow, two keep.Binding) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_bindings SET bound_by='pick'`))
		}, setup: func(w *seasonShow) {
			w.WithinLimits = func(title *core.Title, _ core.KeepAsker, rel core.Release) (bool, error) {
				if f := file(epFile(title.Episode)); rel.Size != f.Size {
					t.Errorf("asked about %d bytes", rel.Size)
				}
				return title.Episode != 2, nil
			}
		}, want: keep.JobFailed, note: keep.AttemptUnfit, by: keep.BoundByPick},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, two, three := lost(t, tc.before)
			if tc.setup != nil {
				tc.setup(w)
			}
			sent := w.answers(tc.outcome, nil)
			add, purposes := w.Add, []string{}
			w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				purposes = append(purposes, q.Purpose)
				if id != "one" {
					t.Errorf("sent to %s", id)
				}
				if !q.Download {
					t.Error("only if it is cached")
				}
				return add(ctx, id, q)
			}
			start, ok := w.repair()
			if !ok || start.KeepID != two.KeepID {
				t.Fatalf("began %+v", start)
			}
			j := w.run(w.NewPass(), start)
			last, _ := j.LastAttempt()
			if j.Status != tc.want || len(*sent) != tc.sent || last.Outcome != tc.note {
				t.Fatalf("%s %s, sent %v, attempts %+v", j.Status, j.Outcome, *sent, j.Attempts)
			}
			if fmt.Sprint(purposes) != fmt.Sprint([]string{debrid.KeepPurposeRestore}[:tc.sent]) {
				t.Errorf("added as %v", purposes)
			}
			if w.lists > 2 {
				t.Errorf("%d readings of the account", w.lists)
			}
			if b := w.binding(j); b.HoldID != two.HoldID || b.FilePath != two.FilePath || b.FileSize != two.FileSize || b.BoundBy != tc.by {
				t.Errorf("binding %+v, was %+v", b, two)
			}
			if follows, more := w.repair(); more {
				t.Fatalf("then %+v", follows)
			}
			at := must(w.Store.NextLoss(t.Context()))
			if day := executionTime.Add(24 * time.Hour); tc.want == keep.JobDone && !at.IsZero() || tc.want == keep.JobFailed && !at.Equal(day) {
				t.Errorf("looked at again at %v", at)
			}
			if tc.want == keep.JobFailed { // the other one leads then, unless the torrent was refused: that goes on
				w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
				if follows, more := w.repair(); more != (tc.note == keep.AttemptUnfit) || more && follows.KeepID != three.KeepID {
					t.Errorf("a day later %v %+v", more, follows)
				}
			}
		})
	}
}

// A repair whose account has no room is none: no send, no place, no day, and it goes
// to no other account. Its loss waits for the room, and what makes room wakes it.
func TestRepairWithoutRoom(t *testing.T) {
	for _, known := range []bool{false, true} { // the account says so, or the job finds it known
		t.Run(fmt.Sprintf("known %t", known), func(t *testing.T) {
			w, two, _ := lost(t, nil)
			ctx, db := t.Context(), dbOf(w.Store)
			now := executionTime
			w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			other := w.has("two", nil)
			w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{w.account, other} }
			sent := w.answers(debrid.KeepRejected, core.ErrDownloadLimit)
			start, ok := w.repair()
			if !ok {
				t.Fatal("no repair")
			}
			if known {
				must(db.ExecContext(ctx, `INSERT INTO keep_account_full(credential_fp,until) VALUES('one cred',?)`, now.Add(fullFor).UnixMilli()))
			}
			j := w.run(w.NewPass(), start)
			if want := map[bool]int{false: 1, true: 0}[known]; len(*sent) != want || j.Status != keep.JobFailed || j.Adds != 0 {
				t.Fatalf("sent %v, %+v", *sent, j)
			}
			rests := func(what string, at time.Time) {
				t.Helper()
				if again, more := w.repair(); more {
					t.Fatalf("%s: began %+v", what, again)
				}
				var sends, started int64
				var why string
				check(t, db.QueryRowContext(ctx, `SELECT sends,started,(SELECT why FROM keep_losses WHERE keep_id=?) FROM keep_repairs`, two.KeepID).Scan(&sends, &started, &why))
				if sends != 0 || started != 0 || why != "account-wait" || !must(w.Store.NextLoss(ctx)).Equal(at) {
					t.Errorf("%s: %d sends, begun at %d, waits for %q until %v", what, sends, started, why, must(w.Store.NextLoss(ctx)))
				}
			}
			rests("full", now.Add(map[bool]time.Duration{true: fullFor, false: activeFullFor}[known]))
			must(w.Store.AccountsEdited(ctx))
			if start, ok = w.repair(); !ok {
				t.Fatal("no repair once there may be room")
			}
			w.run(w.NewPass(), start)
			rests("full again", now.Add(activeFullFor))
			now = now.Add(activeFullFor)
			sent = w.answers(debrid.KeepReady, nil)
			if start, ok = w.repair(); !ok {
				t.Fatal("no repair after the time")
			}
			if j := w.run(w.NewPass(), start); j.Status != keep.JobDone || len(*sent) != 1 {
				t.Errorf("sent %v, %+v", *sent, j)
			}
		})
	}
}

// The torrent is back, but its file is another one now: the title does not take
// it, and nothing else in its place.
func TestRepairOtherFile(t *testing.T) {
	w, two, _ := lost(t, nil)
	f := w.files[1]
	f.Size++
	w.files[1] = f
	w.answers(debrid.KeepPending, nil)
	start, _ := w.repair()
	j := w.run(w.NewPass(), w.arrives(w.run(w.NewPass(), start), fixtureHash))
	last, _ := j.LastAttempt()
	if j.Status != keep.JobFailed || last.Outcome != keep.AttemptNoFile {
		t.Fatalf("job %+v", j)
	}
	if b := w.binding(j); b.FileSize != two.FileSize {
		t.Errorf("binding %+v", b)
	}
}

// A sent torrent that is still on its way is followed, however often its job
// runs, and is bound when it is there.
func TestRepairOnItsWay(t *testing.T) {
	w, two, _ := lost(t, nil)
	w.answers(debrid.KeepPending, nil)
	start, _ := w.repair()
	j := w.run(w.NewPass(), start)
	if j.Status != keep.JobParked || j.Outcome != keep.JobDownloading || j.Adds != 1 {
		t.Fatalf("sent: %+v", j)
	}
	if _, more := w.repair(); more {
		t.Error("another began meanwhile")
	}
	j = w.run(w.NewPass(), w.arrives(j, fixtureHash))
	if b := w.binding(j); j.Status != keep.JobDone || j.Adds != 1 || b.HoldID != two.HoldID || b.FilePath != two.FilePath {
		t.Fatalf("there: %+v, binding %+v", j, b)
	}
}

// A pack is back for the titles whose own files are in it: one of another size
// leaves its title without a copy.
func TestRepairSibling(t *testing.T) {
	w, _, three := lost(t, nil)
	f := w.files[2]
	f.Size++
	w.files[2] = f
	w.answers(debrid.KeepReady, nil)
	start, _ := w.repair()
	if j := w.run(w.NewPass(), start); j.Status != keep.JobDone {
		t.Fatalf("job %+v", j)
	}
	w.repair()
	var left int64
	check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT SUM(keep_id) FROM keep_losses WHERE ended IS NULL`).Scan(&left))
	if left != three.KeepID {
		t.Errorf("left without a copy: %d, want %d", left, three.KeepID)
	}
}

// The torrent is just being sent to the account for another title, seen before the
// send or only by it: a repair and a season's job wait for what comes of that, and
// neither writes down that the torrent cannot be had.
func TestSendsBesideAnother(t *testing.T) {
	for _, kind := range []keep.JobKind{keep.JobPutBack, keep.JobSeason} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, late %t", kind, late), func(t *testing.T) {
				w, _, _ := lost(t, nil)
				ctx, db := t.Context(), dbOf(w.Store)
				start, ok := w.repair()
				if !ok {
					t.Fatal("no repair")
				}
				if kind == keep.JobSeason {
					start = w.give(4, fixtureHash)
				}
				other := func() {
					must(db.ExecContext(ctx, `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at) VALUES('d','one','realdebrid','one user','one cred',?,'keep-new',999,?,?,'l','i','n','pending',?,?,1)`,
						fixtureHash, w.of(5).ID, int64(w.of(5).TitleKey), executionTime.UnixMilli(), executionTime.Add(time.Hour).UnixMilli()))
				}
				if !late {
					other()
				}
				sent := 0
				w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					if late {
						other()
					}
					err := q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download})
					if err == nil {
						sent++
					}
					return debrid.KeepReceipt{}, err
				}
				j := w.run(w.NewPass(), start)
				if j.Status != keep.JobParked || j.Outcome != keep.JobWaiting || sent != 0 || j.Adds != 0 || max(j.RetryAt.UnixMilli(), j.WaitUntil.UnixMilli()) <= executionTime.UnixMilli() {
					t.Errorf("%d sent, job %+v", sent, j)
				}
				if last, _ := j.LastAttempt(); last.Outcome != "not-held" || keep.Spent(j.Attempts, last.ReleaseID, fixtureHash) {
					t.Errorf("wrote down %+v", last) // only that no account had it yet
				}
				var sends, until int64
				var outcome string
				check(t, db.QueryRowContext(ctx, `SELECT sends,until,outcome FROM keep_repairs`).Scan(&sends, &until, &outcome))
				if sends != 0 || until != 0 || outcome != "" {
					t.Errorf("the record: %d sends, %q until %d", sends, outcome, until)
				}
			})
		}
	}
}

// What was lost goes back to its own account, so it waits for that one however long it is
// paused, though another account that comes first is free.
func TestRepairWaitsForItsAccount(t *testing.T) {
	for _, wait := range []time.Duration{10 * time.Minute, time.Hour} {
		w, _, _ := lost(t, nil)
		start, ok := w.repair()
		if !ok {
			t.Fatal("no repair")
		}
		other := w.has("two", nil)
		w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{other, w.account} }
		var asked []string
		w.Add = func(_ context.Context, id string, _ debrid.KeepAdd) (debrid.KeepReceipt, error) {
			asked = append(asked, id)
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(executionTime.Add(wait), core.ErrWaitingForSlot)
		}
		j := w.run(w.NewPass(), start)
		if at := executionTime.Add(wait); !slices.Equal(asked, []string{"one"}) || j.Status != keep.JobParked || !j.WaitUntil.Equal(at) && !j.RetryAt.Equal(at) {
			t.Errorf("%s: asked %v: %+v", wait, asked, j)
		}
	}
}

// A title that goes on with another release: what is held is taken first, without a
// search. Else its lost torrent is the first of what its search finds, and is not
// sent again where it was refused. A person's Search beside a loss goes the same way.
func TestAnotherRelease(t *testing.T) {
	const other = 7
	for _, tc := range []struct {
		name     string
		setup    func(w *seasonShow)
		person   bool // presses Search in place of the repair
		pinned   bool // a strict pin chooses the other one
		searches int
		sent     []string // the account and the torrent
	}{
		{name: "one account", searches: 1, sent: []string{"one " + rankedHash(other)}},
		{name: "another account takes the lost one", setup: func(w *seasonShow) {
			second := w.has("two", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
			w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{w.account, second} }
		}, searches: 1, sent: []string{"two " + fixtureHash}},
		{name: "the profile does not take the lost one", setup: func(w *seasonShow) {
			second := w.has("two", nil)
			w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{w.account, second} }
			w.WithinLimits = func(_ *core.Title, _ core.KeepAsker, rel core.Release) (bool, error) {
				return rel.InfoHash != fixtureHash, nil
			}
		}, searches: 1, sent: []string{"one " + rankedHash(other)}},
		{name: "another pack is held", setup: func(w *seasonShow) {
			w.account.Items = map[string][]debrid.KeepItem{rankedHash(5): {{ID: "five", State: debrid.ObservedFinished}}}
			w.account.State = nil
			if j := w.run(w.NewPass(), w.give(5, rankedHash(5))); j.Status != keep.JobDone {
				w.Fatalf("no other pack: %+v", j)
			}
		}},
		{name: "a pin chooses the other one", pinned: true, searches: 1, sent: []string{"one " + rankedHash(other)}},
		{name: "a person searches", person: true, searches: 1, sent: []string{"one " + fixtureHash}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, two, _ := lost(t, func(w *seasonShow, two keep.Binding) { // the title is no show's any more
				must(dbOf(w.Store).ExecContext(w.Context(), `DELETE FROM keep_reasons WHERE reason='monitor' AND (keep_id=? OR ?=1)`, two.KeepID, store.BoolInt(tc.pinned)))
			})
			var j keep.Job
			if tc.pinned {
				raw := must(json.Marshal(core.Release{ID: "other", Protocol: core.ProtocolTorrent, InfoHash: rankedHash(other)}))
				must(dbOf(w.Store).ExecContext(t.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'other',?,1)`, core.EpisodeKey(2, 1, 2), string(raw)))
				w.Bars = func(key core.RatingKey, r core.Release) bool {
					return key == core.EpisodeKey(2, 1, 2) && r.InfoHash != rankedHash(other)
				}
				w.Store.SetRepairs(keep.RepairEnv{Bars: w.Bars})
			}
			if tc.person {
				j = must(w.Store.AddJob(t.Context(), keep.Job{KeepID: two.KeepID, Kind: keep.JobRetry}))
			} else if tc.pinned {
				w.goesOn()
				for _, own := range must(w.Store.Jobs(t.Context(), two.KeepID)) {
					if own.Kind == keep.JobPutBack && own.Status == keep.JobQueued {
						j = own
					}
				}
				if _, repairs := j.Repairs(); j.ID == 0 || repairs {
					t.Fatalf("it has no job of its own: %+v", j)
				}
			} else {
				w.answers(debrid.KeepRejected, nil)
				start, ok := w.repair()
				if !ok {
					t.Fatal("no repair")
				}
				w.run(w.NewPass(), start)
				if j, ok = w.goesOn(); !ok || j.KeepID != two.KeepID {
					t.Fatalf("it does not go on: %+v", j)
				}
			}
			if tc.setup != nil {
				tc.setup(w)
			}
			searches := 0
			w.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
				searches++
				return []core.Release{packFor(title.Episode, rankedHash(other))}, nil
			}
			w.answers(debrid.KeepReady, nil)
			add, sent := w.Add, []string(nil)
			w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if q.Purpose != debrid.KeepPurposeNew {
					t.Errorf("sent as %s", q.Purpose)
				}
				sent = append(sent, id+" "+q.Release.InfoHash)
				return add(ctx, id, q)
			}
			j = w.run(w.NewPass(), j)
			if j.Status != keep.JobDone || searches != tc.searches || !slices.Equal(sent, tc.sent) {
				t.Fatalf("%d searches, sent %v, job %+v", searches, sent, j)
			}
			if w.goesOn(); must(w.Store.LostRelease(t.Context(), two.KeepID)).Content != "" {
				t.Error("its loss is still open")
			}
		})
	}
}

// A lost copy is replaced while a source is missing: by what the others have, or by
// the lost torrent on another account, at once. With neither it is a title without a
// release, for nobody found the lost torrent, and is looked for as one until the source
// is back. The account that refused the lost torrent is not asked for it again.
func TestLostCopyWithASourceMissing(t *testing.T) {
	const other, missing = 7, 4
	for _, g := range gapKinds {
		for _, tc := range []struct {
			name   string
			second bool // another account takes the lost one
			found  bool // a source that answers has another release
			sent   string
		}{
			{"another release", false, true, "one " + rankedHash(other)},
			{"another account", true, false, "two " + fixtureHash},
			{"nothing until the source is back", false, false, "one " + rankedHash(other)},
		} {
			t.Run(g.name+"/"+tc.name, func(t *testing.T) {
				w, two, _ := lost(t, func(w *seasonShow, two keep.Binding) { // the title is no show's any more
					must(dbOf(w.Store).ExecContext(w.Context(), `DELETE FROM keep_reasons WHERE reason='monitor' AND keep_id=?`, two.KeepID))
				})
				ctx, now := t.Context(), executionTime
				w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
				var sent []string
				refuses, takes := w.answersAs(debrid.KeepRejected), w.answersAs(debrid.KeepReady)
				w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					sent = append(sent, id+" "+q.Release.InfoHash)
					if id == "one" && q.Release.InfoHash == fixtureHash {
						return refuses(ctx, id, q)
					}
					return takes(ctx, id, q)
				}
				start, ok := w.repair()
				if !ok {
					t.Fatal("no repair")
				}
				w.run(w.NewPass(), start)
				j, ok := w.goesOn()
				if !ok || j.KeepID != two.KeepID {
					t.Fatalf("it does not go on: %+v", j)
				}
				if tc.second {
					second := w.has("two", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
					w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{w.account, second} }
				}
				searches := 0
				w.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) (rows []core.Release, err error) {
					if searches++; searches <= missing {
						err = g.err(now)
					}
					if tc.found || err == nil {
						rows = []core.Release{packFor(title.Episode, rankedHash(other))}
					}
					return rows, err
				}
				most := missing + 1
				if tc.found || tc.second {
					if most = 1; g.spaced && tc.found { // it may have something better
						most = 2
					}
				}
				for j = w.run(w.NewPass(), j); j.Status != keep.JobDone; j = w.run(w.NewPass(), j) {
					d := j.WaitUntil.Sub(now)
					t.Logf("pass %d at %v: %s for %v, sent %v", searches, now.Sub(executionTime), j.Outcome, d, sent)
					if j.Status != keep.JobParked || j.Outcome != map[bool]keep.JobOutcome{true: keep.JobWaiting, false: keep.JobNoRelease}[tc.found] || d <= 0 || d > 24*time.Hour+5*time.Minute || searches >= most {
						t.Fatalf("after %d searches: %+v", searches, j)
					}
					now = j.WaitUntil
					if again, ok := w.goesOn(); ok {
						t.Fatalf("a second job beside it: %+v", again)
					}
				}
				if want := []string{"one " + fixtureHash, tc.sent}; searches != most || !slices.Equal(sent, want) {
					t.Errorf("%d searches, want %d; sent %v, want %v", searches, most, sent, want)
				}
				if w.goesOn(); must(w.Store.LostRelease(ctx, two.KeepID)).Content != "" {
					t.Error("its loss is still open")
				}
			})
		}
	}
}

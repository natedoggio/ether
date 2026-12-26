package keep

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A search for a title is for its other versions as well, but for none that would have no turn
// with the answer: whoever it is for pays for it.
func TestWhoASearchIsForAsWell(t *testing.T) {
	film := core.MovieKey(1)
	for _, tc := range []struct {
		name string
		do   func(w *walkWorld, second Keep)
		with bool
	}{
		{"it waits for its next search", func(*walkWorld, Keep) {}, true},
		{"it has another profile since its job was made", func(w *walkWorld, k Keep) {
			w.exec(`UPDATE keep_titles SET profile='SD',revision=revision+1 WHERE id=?`, k.ID)
		}, false},
		{"it has another copy since", func(w *walkWorld, k Keep) {
			w.exec(`UPDATE keep_bindings SET revision=revision+1 WHERE keep_id=?`, k.ID)
		}, false},
		{"it is wanted in this version no more", func(w *walkWorld, k Keep) { w.exec(`UPDATE keep_titles SET has_version=0 WHERE id=?`, k.ID) }, false},
		{"it has no try left", func(w *walkWorld, k Keep) { w.exec(`UPDATE keep_jobs SET adds=? WHERE keep_id=?`, FirstTries, k.ID) }, false},
		{"a list of titles has its turn for it still to come", func(w *walkWorld, k Keep) {
			w.search([]WalkTitle{{Key: core.MovieKey(90)}, {Key: film}})
			w.next()
		}, false},
		{"that list rests", func(w *walkWorld, k Keep) {
			off := false
			w.svc.AddsOn = func() bool { return !off }
			w.term()
			w.search([]WalkTitle{{Key: core.MovieKey(90)}, {Key: film}})
			w.next()
			off = true
			w.next()
		}, true},
	} {
		w := newWalkWorld(t)
		w.films(90, 1)
		must(w.svc.Keep(t.Context(), w.one, film))
		check(t, w.svc.SetVersions(t.Context(), w.one, film, []Version{{ID: AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
		first, second := must(w.s.Find(t.Context(), film, ScopeTitle, AutoSlot)), must(w.s.Find(t.Context(), film, ScopeTitle, "uhd"))
		w.waits(first.ID, JobNoRelease, 6*time.Hour)
		w.waits(second.ID, JobNoRelease, 6*time.Hour)
		tc.do(w, second)
		if with := must(w.s.Searching(t.Context(), activeJobs(t, w.s, first)[0])); (len(with) == 1) != tc.with {
			t.Errorf("%s: for %d more", tc.name, len(with))
		}
	}
}

// What the search of a list went without, to spare it for people, is asked for once a person
// presses. An answer that lacks nothing stays, and the step that was at work when the press came
// writes nothing over it.
func TestPressAndTheAnswerOfAList(t *testing.T) {
	for _, spared := range []bool{true, false} {
		for _, running := range []bool{true, false} {
			s, _, _ := newTestStore(t)
			ctx, film := t.Context(), core.MovieKey(1)
			k := must(s.add(ctx, Keep{TitleKey: film, Profile: "HD"}, byList, "b"))
			j := must(s.Jobs(ctx, k.ID))[0]
			j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", testEpoch.Add(time.Hour)
			j = must(s.UpdateJob(ctx, j))
			picks := []Pick{{Version: 1, Source: "idx", Release: "r"}}
			check(t, s.NoteAnswer(ctx, j, picks, spared))
			if !running {
				now := must(s.Job(ctx, j.ID))
				now.Status, now.Outcome, now.LeaseUntil, now.WaitUntil = JobParked, JobUnreleased, time.Time{}, testEpoch.Add(7*24*time.Hour)
				must(s.UpdateJob(ctx, now))
			}
			must(wishes(s).Keep(ctx, actor(1, "sources.manage"), film))
			now := must(s.Job(ctx, j.ID))
			if _, has := now.Answer(); has == spared {
				t.Errorf("spared %t, at work %t: it has an answer %t", spared, running, has)
			}
			if (spared || running) && !now.Due(testEpoch) || now.Status == JobRunning {
				t.Errorf("spared %t, at work %t: %+v", spared, running, now)
			}
			if err := s.NoteAnswer(ctx, j, picks, true); running && err == nil {
				t.Error("the step that it was taken from writes its answer")
			}
		}
	}
}

// A step asks only for what its title is wanted for when the question leaves, and for whom.
func TestStands(t *testing.T) {
	for _, tc := range []struct {
		name           string
		by             Reason
		do             func(s *Store, k Keep)
		stands, nobody bool
	}{
		{"a person's", Reason{Reason: ReasonOwner, Source: "2"}, func(*Store, Keep) {}, true, false},
		{"a list's", byList, func(*Store, Keep) {}, true, true},
		{"a person keeps it too", byList, func(s *Store, k Keep) { must(wishes(s).Keep(t.Context(), actor(1, "sources.manage"), k.TitleKey)) }, false, false},
		{"a list takes it over", Reason{Reason: ReasonOwner, Source: "2"}, func(s *Store, k Keep) {
			must(s.db.ExecContext(t.Context(), `UPDATE keep_reasons SET reason=?,source=? WHERE keep_id=?`, byList.Reason, byList.Source, k.ID))
		}, true, true},
		{"it is wanted in this version no more", byList, func(s *Store, k Keep) {
			must(s.db.ExecContext(t.Context(), `UPDATE keep_titles SET has_version=0 WHERE id=?`, k.ID))
		}, false, false},
		{"it has another profile", byList, func(s *Store, k Keep) {
			must(s.db.ExecContext(t.Context(), `UPDATE keep_titles SET revision=revision+1 WHERE id=?`, k.ID))
		}, false, false},
	} {
		s, _, _ := newTestStore(t)
		ctx := t.Context()
		k := must(s.add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, tc.by, "b"))
		j := must(s.Jobs(ctx, k.ID))[0]
		j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", testEpoch.Add(time.Hour)
		j = must(s.UpdateJob(ctx, j))
		tc.do(s, k)
		if stands, nobody, err := s.Stands(ctx, j); err != nil || stands != tc.stands || nobody != tc.nobody {
			t.Errorf("%s: stands %t, for nobody %t, %v", tc.name, stands, nobody, err)
		}
	}
}

// Another profile, for one title or for all, is no press. What is looked for by the new one is for
// whom it was before, since when it was, and in the same place: a job of a list stays one.
// So it is whether the old job ends at its next look, or with an add that was on its way.
func TestAnotherProfileIsNoPress(t *testing.T) {
	person := Reason{Reason: ReasonOwner, Source: "2"}
	for _, tc := range []struct {
		name  string
		by    Reason
		batch string
		kind  JobKind
		rank  int
	}{
		{"kept by a person", person, "b", JobAdd, 0},
		{"by a list", byList, "b", JobAdd, 1},
		{"of a list of titles", person, listBatch + "b", JobRetry, 1},
		{"pressed for beside a list", byList, pressBatch + "b", JobAdd, 0},
		{"made by itself", person, "", JobAdd, 0},
	} {
		for _, adding := range []bool{false, true} {
			s, _, clock := newTestStore(t)
			ctx := t.Context()
			k := must(s.add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, tc.by, "b"))
			must(s.db.ExecContext(ctx, `DELETE FROM keep_jobs`))
			j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: tc.kind, Batch: tc.batch}))
			clock.db = clock.db.Add(time.Hour)
			j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", clock.db.Add(time.Hour)
			j = must(s.UpdateJob(ctx, j))
			var d Dispatch
			if adding {
				d = must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
				j = must(s.Job(ctx, j.ID))
			}
			j.Status, j.LeaseUntil, j.WaitUntil = JobParked, time.Time{}, clock.db.Add(time.Hour)
			j = must(s.UpdateJob(ctx, j))
			check(t, s.tx(ctx, func(tx *sql.Tx) error { return s.WithTx(tx).giveProfile(ctx, []int64{k.ID}, "4K") }))
			j = must(s.Job(ctx, j.ID))
			clock.db = clock.db.Add(10 * time.Minute)
			if adding {
				gone := Settlement{DispatchID: d.ID, Reading: Reading{At: clock.db, State: ReadComplete, Item: ItemAbsent, Proven: true}}
				must(s.SettleDispatch(ctx, leader, gone, park))
			} else {
				must(s.Advance(ctx, j, "a", 0, func(_ *Store, j Job, _ time.Time, current bool) (Job, error) {
					if current {
						return j, errors.New("it is as it was")
					}
					j.Status = JobCancelled
					return j, nil
				}))
			}
			all := must(s.Jobs(ctx, k.ID))
			next := all[len(all)-1]
			if rank, _ := s.rankNow(t, next); len(all) != 2 || !next.active() || next.Batch != tc.batch || next.Kind != tc.kind || !next.CreatedAt.Equal(j.CreatedAt) || rank != tc.rank {
				t.Errorf("%s, with an add %t: %d jobs, rank %d, %+v", tc.name, adding, len(all), rank, next)
			}
			if slices.ContainsFunc(all[:len(all)-1], Job.active) {
				t.Errorf("%s, with an add %t: the old one goes on", tc.name, adding)
			}
		}
	}
}

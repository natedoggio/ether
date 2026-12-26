package keep

import (
	"context"
	"slices"
	"sync/atomic"
)

// How many releases Keep tries for a title in one version before it stops is one number, the
// owner's (SetTries), and what a job has used of it is one count, its adds: every add that was
// sent to an account, also when another account had the same release, and every NZB that was
// downloaded and is no good (NoteAttempts). A copy that was there, a question whether something
// is cached, an add that never left and a wait are none. TriesLeft is the one question whether
// a job may go on. With no try left it waits for nothing, stands in no line and asks no source:
// it takes what is there already, or ends.
//
// A season's job has one release, and its season counts those that came to nothing in a row
// against the same number (seasonFacts.tries). An upgrade has a few tries of its own (upgradeTries).
// The pace of the accounts and the shares of a day count what was sent themselves, and know
// nothing of this.
const (
	// FirstTries is the number while the owner has set none.
	FirstTries = 10
	// MostTries is the most that can be set, and what no job is ever past.
	MostTries = 50
	// TriesStep is what every server knows that takes a job with more than FirstTries.
	TriesStep = waitNeedStep
)

// triesSetting is what the Store knows of the setting.
type triesSetting struct {
	of    func() int
	known func(context.Context) (bool, error)
	all   atomic.Bool // every server that is up takes a job with more than FirstTries
}

// SetTries has the Store go by the setting of, 0 while there is none. An older server ends a job
// with more than FirstTries as one that it does not understand, so more counts only once known
// says that none is up (FollowTries).
func (s *Store) SetTries(of func() int, known func(context.Context) (bool, error)) {
	s.changes.tries.of, s.changes.tries.known = of, known
}

// tries is the number that counts now.
func (s *Store) tries() int {
	set := &s.changes.tries
	if set.of == nil {
		return FirstTries
	}
	n := set.of()
	if n < 1 || n > FirstTries && !set.all.Load() {
		return FirstTries
	}
	return min(n, MostTries)
}

// TriesUsed is how many tries the job has used.
func (j Job) TriesUsed() int {
	if j.Kind == JobUpgrade {
		return j.Adds + len(j.nzbsTried())
	}
	return j.Adds
}

// TriesLeft reports whether the job may try one more release beside as many adds of it that
// are open and not counted yet.
func (j Job) TriesLeft(open int) bool {
	n := j.tries
	switch {
	case j.Kind == JobUpgrade:
		n = upgradeTries
	case n < 1:
		n = FirstTries
	}
	return j.TriesUsed()+open < n
}

// countsNZB reports whether the note a is of an NZB that takes a try of the job: one that was
// downloaded and gave no copy. One that its indexer did not hand over was not.
func (j Job) countsNZB(a Attempt) bool {
	ended := func(a Attempt) bool { return a.nzb() && a.Outcome != NZBRefused || a.Outcome == NZBUnproven }
	return j.Kind != JobSeason && j.Kind != JobUpgrade && ended(a) &&
		!slices.ContainsFunc(j.Attempts, func(o Attempt) bool { return o.ReleaseID == a.ReleaseID && ended(o) })
}

// FollowTries is the leader's look at the setting: it counts from here on, and is the number
// returned. If it is more than last, the one that this leader went by before, 0 for none, the
// titles that have stopped with fewer tries than that go on where they were (moreTries). With a lower
// one nothing is written: the jobs that have used as many end at their next look.
func (s *Store) FollowTries(ctx context.Context, last int) (n, woken int, err error) {
	set := &s.changes.tries
	if set.of != nil && set.of() > FirstTries && !set.all.Load() {
		all := true
		if set.known != nil {
			if all, err = set.known(ctx); err != nil {
				return last, 0, err
			}
		}
		set.all.Store(all)
	}
	if n = s.tries(); n <= last {
		return n, 0, nil
	}
	woken, err = s.fenced(ctx, func(st *Store) (int64, error) {
		jobs, err := st.lockIDs(ctx, stoppedSQL, n)
		if err != nil {
			return 0, err
		}
		return st.moreTries(ctx, jobs)
	})
	if err != nil {
		return last, 0, err
	}
	return n, woken, nil
}

// stoppedSQL are the titles that have no copy and whose last job j ended after its tries with
// fewer than so many (lacksCopySQL), whatever was changed about them since: one that is not for what
// is wanted now ends at its next look, and another follows that has all its tries. A pick, a
// copy that is put back and a job whose history was full say so (reason, Job.Repairs), and are
// none of them.
var stoppedSQL = `SELECT j.id FROM keep_jobs j
 WHERE j.id IN (SELECT (SELECT MAX(n.id) FROM keep_jobs n WHERE n.keep_id=b.keep_id AND n.title_key=b.title_key) FROM keep_bindings b)
 AND j.status='failed' AND j.outcome='exhausted' AND j.reason='' AND j.kind IN ('add','retry','put-back') AND j.adds>0 AND j.adds<? AND ` + lacksCopySQL("")

// moreTriesSQL has a job that ended after its tries go on with all that it knows of its releases, in
// the place of one that a list of titles made: behind what people wait for, and on the lists'
// part of a source's day.
const moreTriesSQL = `UPDATE keep_jobs SET status='queued',outcome='',batch='` + listBatch + `tries',rank=1,park='',selection_stop='',wait_until=0,waiting_since=0,retry_at=0,due_at=0,
 wait_provider_id='',wait_account_fp='',wait_need='',wait_skip='',flag_at=NULL,owner_node='',lease_until=0,revision=revision+1,updated_at=? WHERE status='failed' AND id`

// moreTries puts these jobs back in work, which are locked and the last of their titles.
func (s *Store) moreTries(ctx context.Context, jobs []int64) (int64, error) {
	n, err := s.byIDs(ctx, moreTriesSQL, jobs)
	if err != nil {
		return 0, err
	}
	return n, inChunks(jobs, func(in string, args []any) error {
		keeps, err := s.readIDs(ctx, `SELECT keep_id FROM keep_jobs WHERE id`+in, args...)
		for _, id := range keeps {
			s.touchKeep(id)
		}
		return err
	})
}

package keep

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The titles that wait for an account stand in line, by their rank and how long they wait.
// Nobody wakes them, and their rows name no time but one of their own, a day on. The leader
// knows from memory which accounts take an add now, and takes the first title that one of them
// may serve, one after the other (WalkJobs, match.pass.Line). So whoever leaves the line, for
// whatever reason, takes nothing along that another one needs.
//
// A row says what its title needs (wait_need), and which accounts are passed over for it
// (wait_skip): those that said no in the title's last search, and no other one. The next search
// begins with none.
const lineSQL = `status='waiting' AND park='' AND selection_stop='' AND wait_account_fp<>'' AND outcome IN ('waiting','waited-too-long') AND kind IN ('add','retry') AND wait_need<>''`

// InLine reports whether the leader takes the job when an account takes what it needs. A
// season's job, an upgrade and a lost copy have times of their own.
func (j Job) InLine() bool {
	return (j.Kind == JobAdd || j.Kind == JobRetry) && j.Status == JobParked && j.Needs() != ""
}

// lineDay is how often a title in line looks by itself: an account that said no may take a
// release that has come since, and an older server knows no line.
const lineDay = 24 * time.Hour

// Stand has a job that waits for nothing but an account stand in line, past the accounts of
// skip (SkipOf). It looks by itself when something else ends that it waits for, or on its day.
// When no account takes anything then, those of skip count like the others from then on
// (match.pass.rests).
func (j *Job) Stand(skip string, ends, now time.Time) {
	if j.WaitSkip = ""; !j.InLine() {
		return
	}
	j.WaitSkip = skip
	since := j.WaitingSince
	j.RetryAt, j.WaitUntil = time.Time{}, since.Add((max(0, now.Sub(since))/lineDay+1)*lineDay)
	for _, a := range j.Attempts { // one that has the torrent under another item is asked again then
		if at := fromMS(a.Until); a.No == NoThere && at.After(now) && (at.Before(ends) || !ends.After(now)) {
			ends = at
		}
	}
	if ends.After(now) && ends.Before(j.WaitUntil) {
		j.WaitUntil = ends
	}
}

// OnItsDay reports whether the job, which stood in line, looks by itself now as its day is over
// (Stand).
func (j Job) OnItsDay(now time.Time) bool {
	stood := j.WaitUntil.Sub(j.WaitingSince)
	return j.Needs() != "" && !j.WaitUntil.After(now) && stood > 0 && stood%lineDay == 0
}

// StepOut has a job look again at that time and not before, with its place, when its searches
// come to nothing.
func (j *Job) StepOut(until time.Time) {
	if j.InLine() {
		j.WaitNeed, j.WaitSkip = "", ""
	}
	if j.WaitUntil = until; !j.RetryAt.IsZero() {
		j.RetryAt = until
	}
}

// SkipOf is a job's wait_skip: the accounts that said no in its search, by whether one said so
// to an add. Those stand with a mark, for the first account is waited for only as long as no
// add of the title was answered (Answered).
func SkipOf(noes map[string]bool) string {
	var of []string
	for account, sent := range noes {
		if sent {
			account = "!" + account
		}
		of = append(of, account)
	}
	slices.Sort(of)
	return strings.Join(of, ",")
}

// Skips reports whether skip, of a row, names the account.
func Skips(skip, account string) bool {
	of := strings.Split(skip, ",")
	return slices.Contains(of, account) || slices.Contains(of, "!"+account)
}

// Answered reports whether one of skip said no to an add.
func Answered(skip string) bool { return strings.Contains(skip, "!") }

// WaitsSince is since when the job waits for an account without a break, zero if it does not.
// One that a person's press replaced keeps its place (supersede).
func (j Job) WaitsSince() time.Time {
	if j.WaitsForAccount() || j.Outcome == "" && j.Kind == JobRetry {
		return j.WaitingSince
	}
	return time.Time{}
}

// inLineSQL is one job of the line: of those that need the same and skip the same accounts the
// first by its order. SQLite's planner can take another index by its statistics, or for want of
// them, and that would walk all that waits.
func inLineSQL(d store.Dialect, after, order string) string {
	from := `keep_jobs`
	if d != store.Postgres {
		from += ` INDEXED BY keep_jobs_line`
	}
	return `SELECT id,keep_id,revision,wait_skip,waiting_since FROM ` + from + ` WHERE ` + lineSQL + ` AND rank=? AND wait_need=?` + after + ` ORDER BY ` + order + ` LIMIT 1`
}

// The first of the first such set, that of the set after one, and who follows one in its set.
func firstInLineSQL(d store.Dialect) string { return inLineSQL(d, ``, `wait_skip,waiting_since,id`) }
func nextInLineSQL(d store.Dialect) string {
	return inLineSQL(d, ` AND wait_skip>?`, `wait_skip,waiting_since,id`)
}
func behindInLineSQL(d store.Dialect) string {
	return inLineSQL(d, ` AND wait_skip=? AND (waiting_since,id)>(?,?)`, `waiting_since,id`)
}

// FirstInLine is the first job of the rank that needs this and that an account may serve now,
// but for those of had, which had their turn; passed reports that it went past one of them.
// serves says of the accounts that skip leaves whether one of them takes an add for a title that
// waits since then.
func (s *Store) FirstInLine(ctx context.Context, rank int, need string, had map[int64]bool, serves func(skip string, since time.Time) bool) (first Job, ok, passed bool, err error) {
	if ready, err := s.applied(ctx, "keep", waitNeedStep); err != nil || !ready {
		return first, false, false, err
	}
	d := store.DialectOf(s.pool)
	query, args := firstInLineSQL(d), []any{rank, need}
	of := "" // the set that is gone through
	for {
		var j Job
		var since int64
		err := s.db.QueryRowContext(ctx, query, args...).Scan(&j.ID, &j.KeepID, &j.Revision, &j.WaitSkip, &since)
		switch ends := errors.Is(err, sql.ErrNoRows); {
		case ends && len(args) == 5:
			query, args = nextInLineSQL(d), []any{rank, need, of}
			continue
		case ends:
			return first, ok, passed, nil
		case err != nil:
			return first, false, false, err
		}
		of = j.WaitSkip
		query, args = nextInLineSQL(d), []any{rank, need, of}
		if j.WaitingSince = fromMS(since); !serves(j.WaitSkip, j.WaitingSince) {
			continue
		}
		if had[j.ID] {
			passed = true
			query, args = behindInLineSQL(d), []any{rank, need, of, since, j.ID}
		} else if !ok || j.Before(first) {
			first, ok = j, true
		}
	}
}

// Before reports that j stands before o in the line.
func (j Job) Before(o Job) bool {
	return j.WaitingSince.Before(o.WaitingSince) || j.WaitingSince.Equal(o.WaitingSince) && j.ID < o.ID
}

// LineFunc is the first job of the rank (0: of people, 1: of lists) that an account takes now
// what it needs for, but for those of had, which had their turn in this walk. If there is none,
// in is how long until an account may do so for one that waits, zero if nobody knows.
type LineFunc func(ctx context.Context, rank int, had map[int64]bool) (j Job, ok bool, in time.Duration, err error)

// LineLeft is what a walk leaves of the line: that somebody can still be served, or in how long
// an account may, zero for never.
type LineLeft struct {
	Again bool
	In    time.Duration
}

func (l *LineLeft) sooner(in time.Duration) {
	if in > 0 && (l.In == 0 || in < l.In) {
		l.In = in
	}
}

// lineMost is how many of the line have their turn in one walk: what else the leader does comes
// in between.
const lineMost = 64

// walkLine visits those of the rank that an account takes something for, each once and by a new
// question, for the one before may have used up what there was. One that waits as before after its
// turn holds nobody up. had are all that had theirs in this walk.
func (s *Store) walkLine(ctx context.Context, rank int, line LineFunc, had map[int64]bool, left *LineLeft, visit func(Job) error) error {
	for range lineMost {
		j, ok, in, err := line(ctx, rank, had)
		if err != nil {
			return err
		}
		if !ok {
			left.sooner(in)
			return nil
		}
		had[j.ID] = true
		if err := visit(j); err != nil {
			return err
		}
	}
	left.Again = true
	return nil
}

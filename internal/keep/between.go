package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Between is what has its turn between the jobs that are due in one pass (WalkDueJobs).
type Between struct {
	// Changed reports whether anybody may have pressed for a title since it was asked
	// last. It reads nothing: the leader is woken by every change. nil: always.
	Changed func() bool
	// Title is the job of the title that has its turn in a list of titles that are
	// searched for (Walks.Next), and Search takes a step of it. More reports whether that
	// list goes on at once, and Vain whether that title had no answer from any source, so
	// that the next one can have its turn too. nil: there is no list.
	Title  func(context.Context) (j Job, ok bool, err error)
	Search func(Job) (claimed bool, err error)
	More   func() bool
	Vain   func() bool
}

// pressedSQL are the jobs that people pressed for and that nobody has begun, after an
// id, in no order, also for a title that only lists want: what these want by themselves is
// an add. A press makes a new job, so one that comes later has the higher id. It is written
// for each database so that it does not go through all jobs after the id instead.
func pressedSQL(d store.Dialect) string {
	index, after := ` INDEXED BY keep_jobs_rank`, `id>?`
	if d == store.Postgres {
		index, after = ``, `(due_at,id)>(0,?)`
	}
	return `SELECT id,keep_id,revision,batch FROM keep_jobs` + index + ` WHERE rank IN (0,1) AND due_at IS NOT NULL AND due_at=0 AND ` + after + ` AND status='queued' AND batch<>'' AND (rank=0 OR kind<>'add')`
}

// atOnce is how many steps of a job a pass takes one after the other, as long as the
// next is due when one ends.
const atOnce = 16

// turns is Between in one pass.
type turns struct {
	Between
	s     *Store
	visit func(Job) (claimed bool, err error)
	after int64          // the highest id of a press that was seen
	went  map[int64]bool // what had its turn here
	begun bool
	// listed: the list had a turn. ran: a job of people ran since.
	listed, ran bool
}

// next gives a turn to every press that came since it was called last, and then to one
// title of the list. It is called before each of the other jobs of people that are due, j:
// so a press waits for one job, and the jobs that run and the list take turns. over reports
// that j had its turn already.
func (b *turns) next(ctx context.Context, j Job) (over bool, err error) {
	if err := b.presses(ctx); err != nil || b.went[j.ID] {
		return true, err
	}
	if b.Title != nil && (b.ran || !b.listed) {
		// What was pressed for during the turn of the list goes before j too.
		if err := b.title(ctx); err != nil {
			return true, err
		}
		if err := b.presses(ctx); err != nil {
			return true, err
		}
	}
	return b.went[j.ID], nil
}

// before is line with turns before each job that it finds. If something had one, it is asked
// again: that may have taken what the job waited for.
func (b *turns) before(line LineFunc, turns func(context.Context) error) LineFunc {
	return func(ctx context.Context, rank int, had map[int64]bool) (Job, bool, time.Duration, error) {
		j, ok, in, err := line(ctx, rank, had)
		if err != nil || !ok {
			return j, ok, in, err
		}
		went := len(b.went)
		if err := turns(ctx); err != nil || len(b.went) == went {
			return j, err == nil, in, err
		}
		return line(ctx, rank, had)
	}
}

// title gives a turn to the list: to one title, and to the next ones as long as they have
// their turns in vain.
func (b *turns) title(ctx context.Context) error {
	b.listed, b.ran = true, false
	if b.Title == nil {
		return nil
	}
	for range walkVain {
		j, ok, err := b.Title(ctx)
		if err == nil && ok {
			_, err = b.through(ctx, j, b.Search, b.presses)
		}
		if err != nil || !ok || b.Vain == nil || !b.Vain() {
			return err
		}
	}
	return nil
}

// presses gives a turn to what was pressed for. What is pressed for in that turn has the
// next one: however many people press, a pass ends, and the jobs of lists come after it.
func (b *turns) presses(ctx context.Context) error {
	if changed := b.Changed == nil || b.Changed(); b.begun && !changed {
		return nil
	}
	b.begun = true
	var jobs []Job
	if err := b.s.each(ctx, pressedSQL(store.DialectOf(b.s.pool)), func(rows *sql.Rows) error {
		var j Job
		err := rows.Scan(&j.ID, &j.KeepID, &j.Revision, &j.Batch)
		jobs = append(jobs, j)
		return err
	}, b.after); err != nil {
		return err
	}
	slices.SortFunc(jobs, func(a, b Job) int { return cmp.Compare(a.ID, b.ID) })
	for _, j := range jobs {
		b.after = j.ID
		if j.OfList() {
			continue
		}
		if _, err := b.through(ctx, j, b.visit, nil); err != nil {
			return err
		}
	}
	return nil
}

// through visits j, and again as long as that began something and the job is due
// already: a release was refused, and the next one is tried at once. between has its turn
// after each step, if it is set.
func (b *turns) through(ctx context.Context, j Job, visit func(Job) (bool, error), between func(context.Context) error) (claimed bool, err error) {
	b.went[j.ID] = true
	for range atOnce {
		did, err := visit(j)
		if err == nil && between != nil {
			err = between(ctx)
		}
		if err != nil || !did {
			return claimed, err
		}
		claimed = true
		clock, args, err := b.s.clockSQL(ctx)
		if err != nil {
			return claimed, err
		}
		before := j.Revision
		err = b.s.db.QueryRowContext(ctx, `SELECT revision FROM keep_jobs WHERE id=? AND due_at IS NOT NULL AND due_at<=`+clock, append([]any{j.ID}, args...)...).Scan(&j.Revision)
		if errors.Is(err, sql.ErrNoRows) || err == nil && j.Revision == before {
			return claimed, nil
		}
		if err != nil {
			return claimed, err
		}
	}
	return claimed, nil
}

package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// CheckLease lets a long step notice Unkeep, replacement, changed settings, or
// that nothing may be done for the title any more (permitted),
// between renewals. Advance rechecks under lock before committing any result.
func (s *Store) CheckLease(ctx context.Context, j Job) error {
	clock, args, err := s.clockSQL(ctx)
	if err != nil {
		return err
	}
	var one int
	err = s.db.QueryRowContext(ctx, `SELECT 1 FROM keep_jobs j JOIN keep_titles k ON k.id=j.keep_id
 JOIN keep_bindings b ON b.keep_id=j.keep_id AND b.title_key=j.title_key
 WHERE j.id=? AND j.revision=? AND j.status='running' AND j.owner_node=?
 AND j.keep_revision=k.revision AND j.binding_revision=b.revision AND j.lease_until>`+clock, append([]any{j.ID, j.Revision, j.OwnerNode}, args...)...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStale
	}
	if err != nil {
		return err
	}
	if ok, err := s.permitted(ctx, j); err != nil || !ok {
		return cmp.Or(err, ErrStale)
	}
	return nil
}

// Advance serializes a worker update with settings, supersession, and
// publication. The callback runs under lock, so only do local writes there.
// A nonzero cluster epoch fences the transaction on a PostgreSQL cluster
// (ErrNotLeader). The runner's own writes here announce no change.
func (s *Store) Advance(ctx context.Context, expected Job, node string, epoch int64, change func(*Store, Job, time.Time, bool) (Job, error)) (Job, error) {
	var out Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet = true
		lock := store.ForUpdate(store.DialectOf(s.pool))
		var settings, binding int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM keep_titles WHERE id=?`+lock, expected.KeepID).Scan(&settings); err != nil {
			return err
		}
		j, err := s.scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`+lock, expected.ID))
		if err != nil {
			return err
		}
		if j.KeepID != expected.KeepID || j.Revision != expected.Revision || !j.active() {
			return ErrStale
		}
		if j.Status == JobRunning && j.OwnerNode != node {
			return ErrStale
		}
		choice := `SELECT revision FROM keep_bindings WHERE keep_id=? AND title_key=?`
		if err := tx.QueryRowContext(ctx, choice+lock, j.KeepID, j.TitleKey).Scan(&binding); err != nil {
			return err
		}
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		st.stepAt = now
		current := settings == j.KeepRevision && binding == j.BindingRevision
		if current { // a job for what nobody wants ends here
			if current, err = st.permitted(ctx, j); err != nil {
				return err
			}
		}
		next, err := change(st, j, now, current)
		if err != nil {
			return err
		}
		if !current && next.Status != JobCancelled {
			return ErrStale
		}
		if next.Status != JobRunning {
			next.OwnerNode = j.OwnerNode
		}
		if err := st.lockRepaired(ctx, next); err != nil {
			return err
		}
		if err := checkLeader(ctx, tx, s.pool, node, epoch); err != nil {
			return err
		}
		out, err = st.UpdateJob(ctx, next)
		if err != nil {
			return err
		}
		if !current && out.Status == JobCancelled {
			if err := st.beginAnew(ctx, j, binding); err != nil {
				return err
			}
		}
		// Publishing a pending download can advance the choice while parking.
		if out.Status == JobParked {
			before := out.BindingRevision
			err = tx.QueryRowContext(ctx, `UPDATE keep_jobs SET binding_revision=(`+choice+`) WHERE id=? RETURNING binding_revision`, j.KeepID, j.TitleKey, j.ID).Scan(&out.BindingRevision)
			if err == nil && out.BindingRevision != before {
				err = st.refreshNeeds(ctx, oneBinding, j.KeepID, j.TitleKey)
			}
			if err != nil {
				return err
			}
		}
		return ctx.Err()
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	}
	if err != nil {
		return Job{}, err
	}
	return out, nil
}

// beginAnew has the title of j, which just ended because the title was changed since the job was
// made, looked for by what is wanted now, so that none stands still without a copy. A pick stays
// one, also beside a copy, while nothing else was chosen (binding: the revision of the choice).
// Not of a season, an upgrade and a lost copy: whoever makes those jobs sees to the title again.
// It is no press: whom the job was for and since when stays, and it is due since then. An edit of the
// household does this to all titles at once, and what somebody presses for, which is due since ever,
// has its turn before them.
func (s *Store) beginAnew(ctx context.Context, j Job, binding int64) error {
	if j.Kind != JobAdd && j.Kind != JobRetry {
		return nil
	}
	if ok, err := s.wanted(ctx, j.KeepID); err != nil || !ok {
		return err
	}
	picked := j.Reason == ReasonPicked && j.BindingRevision == binding
	if missing, err := s.HasNoCopy(ctx, j.KeepID, j.TitleKey); err != nil || !missing && !picked {
		return err
	}
	next := Job{KeepID: j.KeepID, TitleKey: j.TitleKey, Kind: j.Kind, Batch: j.Batch, CreatedAt: j.CreatedAt, RetryAt: j.CreatedAt}
	if picked {
		next.Reason, next.ResumeRelease = j.Reason, j.ResumeRelease
	}
	_, err := s.addJob(ctx, next)
	return err
}

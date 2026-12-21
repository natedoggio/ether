package keep

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const accountInterval = 6 * time.Hour

// The earliest bound route sets the deadline for the whole account. A
// later bind cannot move it out. All its routes advance together. This
// also keeps unbound history out of both the deadline and the read.
func (s *Store) trackHold(ctx context.Context, id int64, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=?,updated_at=?
 WHERE hold_id=? AND (next_due IS NULL OR next_due=0) AND item_id<>'' AND status IN ('present','gone')
 AND EXISTS(SELECT 1 FROM keep_bindings WHERE hold_id=?)
 AND EXISTS(SELECT 1 FROM keep_holds WHERE id=? AND protocol='torrent')`, ms(now.Add(accountInterval)), ms(now), id, id, id)
	return err
}

const earliestAccountSQL = `SELECT next_due,provider_id,account_fp,hold_id FROM keep_routes
 WHERE next_due>=0 ORDER BY next_due,provider_id,account_fp,hold_id LIMIT 1`

// NextAccountRead returns the one deadline for the runner to merge.
// A zero stored millisecond is upgrade work, distinct from no deadline.
func (s *Store) NextAccountRead(ctx context.Context) (time.Time, string, string, int64, error) {
	var provider, fp string
	var at, hold int64
	err := s.db.QueryRowContext(ctx, earliestAccountSQL).Scan(&at, &provider, &fp, &hold)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, "", "", 0, nil
	}
	return time.UnixMilli(at), provider, fp, hold, err
}

// Invalidate the old account's deadline and warning together. Rematch
// without carrying the old cooldown onto the replacement account.
const waitingAccounts = `wait_account_fp<>'' AND status='waiting'`
const nextWaitingProvider = `SELECT wait_provider_id FROM keep_jobs WHERE ` + waitingAccounts + ` AND wait_provider_id>? ORDER BY wait_provider_id LIMIT 1`
const resetWaitsSQL = `UPDATE keep_jobs SET wait_provider_id='',wait_account_fp='',flag_at=NULL,
 outcome='looking',park='',retry_at=0,wait_until=0,waiting_since=0,due_at=0,updated_at=?,revision=revision+1
 WHERE ` + waitingAccounts + ` AND wait_provider_id=? AND wait_account_fp<>?`

// resetWaits adds the jobs it reset to ids; the caller refreshes their
// bindings once all its job writes are done.
func (s *Store) resetWaits(ctx context.Context, provider, current string, ids *[]int64) error {
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	return s.each(ctx, resetWaitsSQL+` RETURNING id`, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		*ids = append(*ids, id)
		return err
	}, ms(now), provider, current)
}

// PrepareAccountReads revisits replaced accounts on leadership or settings
// change. No application request needs to walk the library.
func (s *Store) PrepareAccountReads(ctx context.Context, configured map[string]string) error {
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		// Seek once per waiting provider, including removed entries.
		var ids []int64
		for provider := ""; configured != nil; {
			// Rotation alone says nothing about the user. RememberAccount
			// handles a confirmed change, including after a key rotation.
			if _, present := configured[provider]; !present {
				if err := st.resetWaits(ctx, provider, "", &ids); err != nil {
					return 0, err
				}
			}
			err := st.db.QueryRowContext(ctx, nextWaitingProvider, provider).Scan(&provider)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return 0, err
			}
		}
		if err := st.refreshJobs(ctx, ids); err != nil {
			return 0, err
		}
		_, err := st.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=0 WHERE next_due=-1`)
		return 0, err
	})
	return err
}

// SeedAccountRead arms only bound copies left by an earlier version.
func (s *Store) SeedAccountRead(ctx context.Context, hold int64) error {
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		if err = st.trackHold(ctx, hold, now); err != nil {
			return 0, err
		}
		_, err = st.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=NULL WHERE hold_id=? AND next_due=0`, hold)
		return 0, err
	})
	return err
}

// AccountIdentity returns the last identified user only for the configured
// credential. Consumers supply the current credential fingerprint.
func (s *Store) AccountIdentity(ctx context.Context, provider, credential string) (string, error) {
	var fp string
	err := s.db.QueryRowContext(ctx, `SELECT account_fp FROM keep_identities WHERE provider_id=? AND credential_fp=?`, provider, credential).Scan(&fp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return fp, err
}

// RememberAccount records a resolved user even if the listing fails.
// Only a different user moves routes off the schedule. Current rejects
// readings from an entry replaced while the request was in flight.
func (s *Store) RememberAccount(ctx context.Context, provider, credential, fp string, current func() bool) error {
	if provider == "" || credential == "" || fp == "" || current == nil || !current() {
		return ErrStale
	}
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		var old, user string
		err := st.db.QueryRowContext(ctx, `SELECT credential_fp,account_fp FROM keep_identities WHERE provider_id=?`+store.ForUpdate(store.DialectOf(st.pool)), provider).Scan(&old, &user)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if old == credential && user == fp {
			return 0, nil
		}
		if user != fp {
			var ids []int64
			if err = st.resetWaits(ctx, provider, fp, &ids); err == nil {
				err = st.refreshJobs(ctx, ids)
			}
			if err != nil {
				return 0, err
			}
		}
		if user != "" && user != fp {
			now, err := st.DatabaseTime(ctx)
			if err != nil {
				return 0, err
			}
			if _, err = st.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=CASE WHEN account_fp=? THEN CAST(? AS BIGINT) ELSE -1 END
 WHERE provider_id=? AND account_fp IN (?,?) AND next_due IS NOT NULL`, fp, ms(now.Add(accountInterval)), provider, user, fp); err != nil {
				return 0, err
			}
		}
		if !current() {
			return 0, ErrStale
		}
		if _, err = st.db.ExecContext(ctx, `INSERT INTO keep_identities(provider_id,credential_fp,account_fp) VALUES(?,?,?) ON CONFLICT(provider_id) DO UPDATE SET credential_fp=excluded.credential_fp,account_fp=excluded.account_fp`, provider, credential, fp); err != nil {
			return 0, err
		}
		// Which routes Ready counts follows the identity: every title.
		return 0, st.evidence(ctx, st.db, "")
	})
	return err
}

// FinishAccountRead moves the deadline even when no evidence was obtained.
// Only a replaced account sleeps until configuration or leadership changes.
func (s *Store) FinishAccountRead(ctx context.Context, a ReadStart, retry time.Time, swapped bool) error {
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		due := max(ms(now.Add(accountInterval)), ms(retry))
		if swapped {
			due = -1
		}
		_, err = st.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=? WHERE account_fp=? AND provider_id=? AND next_due>0`, due, a.fp, a.provider)
		return 0, err
	})
	return err
}

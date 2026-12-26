package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// What Keep remembers of an account that does not get a torrent done:
//
//   - on the open add (keep_dispatches), what its unfinished item did at the
//     last reading and since when it stands still. It ends with the add;
//   - keep_exclusions: a torrent of one of Keep's adds that the account
//     declared failed, or that stalled there. It is not sent to that account
//     again until the time is over. Every other account is free, and a
//     finished copy is used all the same. What the account did not take
//     while a full one was not asked is there too, for a shorter time
//     (Settlement.No).
//
// An item that somebody else added is not watched.
const stallStep = 28

func init() {
	store.Register("keep", stallStep, `
ALTER TABLE keep_dispatches ADD COLUMN motion TEXT;
ALTER TABLE keep_dispatches ADD COLUMN motion_progress BIGINT;
ALTER TABLE keep_dispatches ADD COLUMN motion_since BIGINT;
ALTER TABLE keep_dispatches ADD COLUMN motion_readings INTEGER;
ALTER TABLE keep_dispatches ADD COLUMN motion_read_at BIGINT;
CREATE TABLE keep_exclusions(
 account_fp TEXT NOT NULL,
 content_key TEXT NOT NULL,
 reason TEXT NOT NULL,
 stalled_at BIGINT,
 until BIGINT NOT NULL,
 PRIMARY KEY(account_fp,content_key)
);
CREATE INDEX keep_exclusions_stalled ON keep_exclusions(account_fp,stalled_at) WHERE stalled_at IS NOT NULL;
CREATE INDEX keep_exclusions_until ON keep_exclusions(until);`)
}

const (
	// ExcludedFor is how long a torrent is not sent again to an account
	// where it failed or stalled.
	ExcludedFor = 7 * 24 * time.Hour
	// exclusionKept is how long the row stays after that (Exclusion.Over).
	exclusionKept = 90 * 24 * time.Hour

	stallProgress = 24 * time.Hour // standing still at a known progress, while it has its turn
	stallState    = 48 * time.Hour // in any other way
	stallReadings = 3
	stallApart    = 4 * time.Hour  // between two readings that count
	stallGap      = 24 * time.Hour // without a reading, nobody saw it stand still
	// stallsAtOnce bounds the stalled adds that close on one account in
	// stallsWithin. The rest keep waiting: an account whose downloads all
	// stand still must not use up every title's sends at once.
	stallsAtOnce = 5
	stallsWithin = 6 * time.Hour
)

// attemptStalled is the attempt record of an add whose item stood still. The
// item stays on the account, claimed as the add's own.
const attemptStalled = "stalled"

// Motion is how far an account says it is with an unfinished item. Two that
// are equal say that nothing moved. The zero Motion says nothing: the item was
// not asked for.
type Motion struct {
	State    string // one of the three below
	Told     bool   // Progress is known
	Progress int64  // in millionths of a percent
}

const (
	MotionTransferring = "transferring" // it has its turn
	MotionWaiting      = "waiting"      // for a slot, for its metadata, paused
	MotionUnknown      = "unknown"      // the account does not say
)

// transfer is what an open add remembers of its unfinished item, whatever id
// the account gives that: a queue entry becomes a torrent.
type transfer struct {
	Motion
	since, readAt int64 // readAt: the last reading that counts
	readings      int
}

// next is t after a reading at at that shows m, and whether that is worth a
// write. Readings close together are one.
func (t transfer) next(m Motion, at int64) (transfer, bool) {
	switch {
	case t.readings == 0 || t.Motion != m || at-t.readAt > stallGap.Milliseconds():
		return transfer{Motion: m, since: at, readAt: at, readings: 1}, true
	case at-t.readAt < stallApart.Milliseconds():
		return t, false
	}
	t.readAt = at
	t.readings++
	return t, true
}

// stalled reports that the item has not moved for long enough at at.
func (t transfer) stalled(at int64) bool {
	limit := stallState
	if t.Told && t.State == MotionTransferring {
		limit = stallProgress
	}
	return t.readings >= stallReadings && at-t.since >= limit.Milliseconds()
}

const (
	motionSQL = `SELECT COALESCE(motion,''),motion_progress,COALESCE(motion_since,0),COALESCE(motion_readings,0),COALESCE(motion_read_at,0) FROM keep_dispatches WHERE dispatch_id=?`
	watchSQL  = `UPDATE keep_dispatches SET motion=?,motion_progress=?,motion_since=?,motion_readings=?,motion_read_at=? WHERE dispatch_id=?`
	// A new failure starts the time again, and none ends it sooner. When the torrent stalled there
	// stays: that is counted (stallsSQL), whatever becomes of it later.
	excludeSQL = `INSERT INTO keep_exclusions(account_fp,content_key,reason,stalled_at,until) VALUES(?,?,?,?,?)
ON CONFLICT(account_fp,content_key) DO UPDATE SET stalled_at=COALESCE(excluded.stalled_at,keep_exclusions.stalled_at),
 reason=CASE WHEN keep_exclusions.until>excluded.until OR keep_exclusions.reason='stalled' AND excluded.reason IN ('declined','not-cached','too-large') THEN keep_exclusions.reason ELSE excluded.reason END,
 until=CASE WHEN keep_exclusions.until>excluded.until THEN keep_exclusions.until ELSE excluded.until END`
	excludedSQL   = `SELECT until,reason FROM keep_exclusions WHERE account_fp=? AND content_key=? AND until>?`
	stallsSQL     = `SELECT COUNT(*) FROM keep_exclusions WHERE account_fp=? AND stalled_at>?`
	endSQL        = `UPDATE keep_exclusions SET reason='',until=? WHERE reason<>'' AND content_key=? AND account_fp IN (`
	pruneExcluded = `DELETE FROM keep_exclusions WHERE (account_fp,content_key) IN (SELECT account_fp,content_key FROM keep_exclusions WHERE until<=? ORDER BY until LIMIT ?)`
)

// stalledAdd is how d ends at a reading of its own unfinished item, "" when
// it goes on waiting. The caller has locked d's row, and settleRules lets no
// reading through that is older than the last one.
func (s *Store) stalledAdd(ctx context.Context, d Dispatch, r Reading, at time.Time) (string, error) {
	if r.Motion.State == "" {
		return "", nil
	}
	if ok, err := s.applied(ctx, "keep", stallStep); err != nil || !ok {
		return "", err
	}
	var t transfer
	var progress sql.NullInt64
	if err := s.db.QueryRowContext(ctx, motionSQL, d.ID).Scan(&t.State, &progress, &t.since, &t.readings, &t.readAt); err != nil {
		return "", err
	}
	t.Told, t.Progress = progress.Valid, progress.Int64
	t, write := t.next(r.Motion, ms(r.At))
	if write {
		if err := changed(s.db.ExecContext(ctx, watchSQL, t.State, sql.NullInt64{Int64: t.Progress, Valid: t.Told}, t.since, t.readings, t.readAt, d.ID)); err != nil {
			return "", err
		}
	}
	if !t.stalled(ms(r.At)) {
		return "", nil
	}
	var n int
	if err := s.db.QueryRowContext(ctx, stallsSQL, d.AccountFP, ms(at.Add(-stallsWithin))).Scan(&n); err != nil || n >= stallsAtOnce {
		return "", err
	}
	return attemptStalled, nil
}

// What an account said to an add that was sent, when that is about the account
// alone (Settlement.No). The job does not ask it again (Job.SaidNo). For others
// NoDeclined and NoUncached count for HeldFor, and the rest for ExcludedFor.
const (
	NoDeclined = "declined"
	NoUncached = "not-cached" // it says nothing to an add of another job that may download
	NoBlocked  = attemptFailed
	NoTooLarge = "too-large"
	NoThere    = "there" // it has the torrent, under an item that is not Keep's: only this job asks it for HeldFor no more
)

// exclude leaves account out for the torrent content. The caller holds the
// leadership and has checked the step (locks.go).
func (s *Store) exclude(ctx context.Context, account, content, why string, at time.Time) error {
	until := at.Add(ExcludedFor)
	if why == NoDeclined || why == NoUncached {
		until = at.Add(HeldFor)
	}
	_, err := s.db.ExecContext(ctx, excludeSQL, account, content, why, sql.NullInt64{Int64: ms(at), Valid: why == attemptStalled}, ms(until))
	return err
}

// Arrived ends the exclusions of a torrent on accounts where a title has a
// finished copy of it now. Its caller has written everything else that comes
// before the leadership (locks.go).
func (s *Store) Arrived(ctx context.Context, content string, accounts []string) error {
	if len(accounts) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := checkLeader(ctx, tx, s.pool, s.leader, s.epoch); err != nil {
			return err
		}
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		return s.WithTx(tx).endExclusions(ctx, content, accounts, at)
	})
}

// endExclusions ends what is known of a torrent on accounts, but for when it
// stalled there. The caller holds the leadership.
func (s *Store) endExclusions(ctx context.Context, content string, accounts []string, at time.Time) error {
	if ok, err := s.applied(ctx, "keep", stallStep); err != nil || !ok {
		return err
	}
	_, err := s.db.ExecContext(ctx, endSQL+marks(len(accounts))+`)`, append([]any{ms(at), content}, anys(accounts)...)...)
	return err
}

// made reports that the add has an item or a queue entry to follow, and that
// no answer says it was there before.
func (dec DispatchDecision) made(in Settlement) bool {
	before := func(o ClaimOrigin) bool { return o == ClaimOriginReused || o == ClaimOriginReconciled }
	return (dec.Action == DispatchFollow || dec.Action == DispatchResume) && (dec.ItemID != "" || dec.QueueID != "") &&
		!before(in.Receipt.Origin) && !before(in.Claim.Origin)
}

// Exclusion is a torrent that failed or stalled on an account, or that it said no
// to.
type Exclusion struct {
	Until  time.Time // zero: not again for this job
	Reason string    // the outcome of an attempt that met it, or NoDeclined, NoUncached, NoTooLarge
	// Over: that time has ended, but the torrent stalled there and has neither
	// arrived nor got a new item since. It may be sent. The item that stood still
	// can be there still, so nobody waits for an unfinished one.
	Over bool
	// Passed: the job sends it there all the same, a pick by hand that has not
	// met this itself. It does not wait for what is there.
	Passed bool
}

// SendOnly reports that x is a no to an add and says nothing of an item: one that
// is there, finished or under way, counts as any other.
func (x Exclusion) SendOnly() bool {
	return x.Reason == NoDeclined || x.Reason == NoUncached || x.Reason == NoTooLarge
}

func exclusionsSQL(contents int) string {
	return `SELECT content_key,until,reason FROM keep_exclusions WHERE account_fp=? AND content_key IN (` + marks(contents) + `)`
}

// Exclusions are those of the given torrents on the given accounts, as job j
// meets them at now (excluded).
func (s *Store) Exclusions(ctx context.Context, j Job, accounts, contents []string, now time.Time) (map[OpenContent]Exclusion, error) {
	out := map[OpenContent]Exclusion{}
	said := map[OpenContent]string{} // an attempt has no word for it (settlement)
	ok, err := s.applied(ctx, "keep", stallStep)
	if err != nil {
		return nil, err
	}
	if ok {
		for _, account := range accounts {
			for part := range slices.Chunk(contents, 100) {
				if err := s.each(ctx, exclusionsSQL(len(part)), func(rows *sql.Rows) error {
					on := OpenContent{AccountFP: account}
					var until int64
					x := Exclusion{Passed: j.Reason == ReasonPicked}
					err := rows.Scan(&on.ContentKey, &until, &x.Reason)
					x.Until, x.Over = fromMS(until), until <= ms(now)
					if !x.Over || x.Reason == attemptStalled {
						out[on] = x
					}
					if x.SendOnly() {
						said[on] = x.Reason
					}
					return err
				}, append([]any{account}, anys(part)...)...); err != nil {
					return nil, err
				}
			}
		}
	}
	if j.Reason == ReasonPicked {
		for _, a := range j.Attempts {
			if a.there() && a.No != NoThere {
				on := OpenContent{ContentKey: a.Content, AccountFP: a.Account}
				out[on] = Exclusion{Reason: cmp.Or(said[on], a.Outcome)}
			}
		}
	}
	return out, nil
}

// ExcludedError refuses an add of a torrent to an account where it failed or
// stalled. Nothing was sent, and another account may take it.
type ExcludedError struct {
	Until time.Time // zero: not again for this job
}

func (e *ExcludedError) Error() string {
	if e.Until.IsZero() {
		return "keep: the account did not get this torrent done for the picked release"
	}
	return fmt.Sprintf("keep: the account did not get this torrent done, not sent there again before %s", e.Until.UTC().Format(time.RFC3339))
}

// excluded is the one question before an add leaves: may job j send d's content
// to its account. None sends it where it was told no (Job.SaidNo). A pick by hand
// passes what other jobs met, and is refused only by an attempt of its own.
func (s *Store) excluded(ctx context.Context, j Job, d Dispatch, at time.Time) error {
	account, release, content := d.AccountFP, d.ReleaseID, d.ContentKey
	if j.SaidNo(release, content, d.ReleaseSize, account) {
		return &ExcludedError{}
	}
	if until := j.There(release, content, account); until.After(at) {
		return &ExcludedError{Until: until}
	}
	if j.Reason == ReasonPicked {
		if failedOn(j.Attempts, release, content, account) {
			return &ExcludedError{}
		}
		return nil
	}
	if ok, err := s.applied(ctx, "keep", stallStep); err != nil || !ok {
		return err
	}
	var until int64
	var why string
	switch err := s.db.QueryRowContext(ctx, excludedSQL, account, content, ms(at)).Scan(&until, &why); {
	case errors.Is(err, sql.ErrNoRows), err == nil && why == NoUncached && !d.CachedOnly:
		return nil
	case err != nil:
		return err
	}
	return &ExcludedError{Until: fromMS(until)}
}

// failedOn reports that an attempt on the release id of content hash ended
// because account did not get it done.
func failedOn(attempts []Attempt, id, hash, account string) bool {
	for _, a := range attempts {
		if a.there() && a.Account == account && a.No != NoThere && a.about(id, hash) {
			return true
		}
	}
	return false
}

// PruneExclusions deletes a portion of the exclusions that ended long ago
// (exclusionKept). more: there can be others. A step commits only under the
// leader's epoch.
func (s *Store) PruneExclusions(ctx context.Context) (more bool, err error) {
	if ok, err := s.applied(ctx, "keep", stallStep); err != nil || !ok {
		return false, err
	}
	const portion = 500
	err = s.tx(ctx, func(tx *sql.Tx) error {
		// The leadership first, as every writer of the table (locks.go).
		if err := checkLeader(ctx, tx, s.pool, s.leader, s.epoch); err != nil {
			return err
		}
		now, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		n, err := changedRows(tx.ExecContext(ctx, pruneExcluded, ms(now.Add(-exclusionKept)), portion))
		more = n == portion
		return err
	})
	return more && err == nil, err
}

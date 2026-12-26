package keep

import (
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An account that refused an add because it is full takes none before a time.
// That is about the account, not the title, so it is kept once, for every job of
// the household, in the transaction that settles the refusal, and the add counts
// as none. It ends at its time, when one of Keep's downloads there is over
// (freesRoom), and when somebody edits the accounts (AccountsEdited). It is known
// by the account's credential: another key is asked anew.
//
// Pauses before a send are not kept here. The provider layer knows them, and to
// ask it again sends nothing.
const roomStep = 46

func init() {
	store.Register("keep", roomStep, `
CREATE TABLE keep_account_full(
 credential_fp TEXT PRIMARY KEY,
 until BIGINT NOT NULL
);`)
}

// FullAccounts are those of the accounts with these credentials that are known
// to be full at now, each with the time until when.
func (s *Store) FullAccounts(ctx context.Context, credentials []string, now time.Time) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if len(credentials) == 0 {
		return out, nil
	}
	if ok, err := s.applied(ctx, "keep", roomStep); err != nil || !ok {
		return out, err
	}
	return out, s.each(ctx, `SELECT credential_fp,until FROM keep_account_full WHERE until>? AND credential_fp IN (`+marks(len(credentials))+`)`, func(rows *sql.Rows) error {
		var credential string
		var until int64
		err := rows.Scan(&credential, &until)
		out[credential] = fromMS(until)
		return err
	}, append([]any{ms(now)}, anys(credentials)...)...)
}

// NoRoom is the one question whether an account is left for an add: takers are
// the credentials of the accounts that take adds and that a title waits for, full
// those that are full and until when. It is zero while one of them has room, or
// if there is none at all, else the earliest time.
func NoRoom(takers []string, full map[string]time.Time) (until time.Time) {
	for _, credential := range takers {
		at := full[credential]
		if at.IsZero() {
			return time.Time{}
		}
		until = earliest(until, at)
	}
	return until
}

// What a title waits for from an account (Job.WaitNeed).
const (
	NeedAdd      = "add"      // that it takes one. Nobody knows whether it holds the release cached, or it does
	NeedDownload = "download" // that it starts another download: it does not hold it
)

// AccountWaited is how long a title waits for the first of its accounts although another one
// would take it. Copies should not scatter over the accounts for a few minutes.
const AccountWaited = 15 * time.Minute

const waitNeedStep = searchesStep

const waitNeedColumns = `
ALTER TABLE keep_jobs ADD COLUMN wait_need TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_jobs ADD COLUMN wait_skip TEXT NOT NULL DEFAULT '';
CREATE INDEX keep_jobs_line ON keep_jobs(rank,wait_need,wait_skip,waiting_since,id) WHERE ` + lineSQL + `;`

// UnreadHolds is how long an account that cannot be read keeps a title from an NZB: a
// finished copy may be there.
const UnreadHolds = time.Hour

// pausedLong is how long a pause of an account may be that a season waits out with its lead
// there. A film waits as long before it names the account.
const pausedLong = 15 * time.Minute

// noRoom is until when no account takes an add of a season, zero if one does. One that takes
// none for longer than pausedLong, whatever the reason, is as good as full.
func (s *Store) noRoom(ctx context.Context, can seasonMeans, now time.Time) (time.Time, error) {
	full, err := s.FullAccounts(ctx, can.takers, now)
	if err != nil {
		return time.Time{}, err
	}
	for account, until := range can.pauses {
		if until.After(now.Add(pausedLong)) && until.After(full[account]) {
			full[account] = until
		}
	}
	return NoRoom(can.takers, full), nil
}

// inTheWay counts the titles of the jobs j that wait for their turn or for an account, most at
// most, each once in however many versions it waits: with so many a list has nothing more begun. More
// rows are read while those that were are of too few titles. While an account takes a new title (takes) what waits
// for one need not hold up the next, but for the titles in line that need an add as it does:
// those are before it (as of openWork). jobs is what follows FROM, and the caller has checked
// the step.
func (s *Store) inTheWay(ctx context.Context, takes bool, now time.Time, most int, jobs string, args ...any) (n int, err error) {
	if takes {
		jobs, args = jobs+behindSQL, append(slices.Clone(args), ms(now))
	}
	titles := map[core.RatingKey]bool{}
	for limit := 4 * most; ; limit *= 8 {
		rows := 0
		if err := s.each(ctx, `SELECT j.title_key FROM `+jobs+` LIMIT `+strconv.Itoa(limit), func(r *sql.Rows) error {
			var title core.RatingKey
			err := r.Scan(&title)
			rows++
			titles[title] = true
			return err
		}, args...); err != nil || rows < limit || len(titles) >= most {
			return min(most, len(titles)), err
		}
	}
}

// behindSQL leaves out of the jobs j those that wait for an account, but not those that listLineSQL
// has.
const behindSQL = ` AND (j.wait_account_fp='' OR j.outcome NOT IN ('waiting','waited-too-long') OR j.due_at<=?
 OR ` + lineSQL + ` AND j.wait_need='` + NeedAdd + `' AND j.wait_skip='')`

// noteFull keeps that the account is full until then, and removes what is over.
// The caller holds the leadership and has checked the step (locks.go).
func (s *Store) noteFull(ctx context.Context, credential string, until, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_account_full WHERE until<=?`, ms(at)); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO keep_account_full(credential_fp,until) VALUES(?,?) ON CONFLICT(credential_fp) DO UPDATE SET until=excluded.until`, credential, ms(until))
	return err
}

// freesRoom reports that the open add d, whose row is still there, ends because a
// reading shows its download over: finished, failed or gone. Only one that a
// reading saw under way was a download (Motion), and what Keep says of its files
// makes no room.
func (s *Store) freesRoom(ctx context.Context, d Dispatch, in Settlement) (bool, error) {
	if !d.Charged || in.Receipt.Outcome != ReceiptNone || in.Reading.Item != ItemUsable && in.Reading.Item != ItemFailed && in.Reading.Item != ItemAbsent {
		return false, nil
	}
	if ok, err := s.applied(ctx, "keep", stallStep, roomStep); err != nil || !ok {
		return false, err
	}
	var seen bool
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(motion,'')<>'' FROM keep_dispatches WHERE dispatch_id=?`, d.ID).Scan(&seen)
	return seen, err
}

// hasRoom ends that the account is full, if it was, and with it that torrents to be
// put back there rest for that (their losses are told by wakeForRoom). The caller holds
// the leadership and has checked the step.
func (s *Store) hasRoom(ctx context.Context, credential, account string) (bool, error) {
	n, err := changedRows(s.db.ExecContext(ctx, `DELETE FROM keep_account_full WHERE credential_fp=?`, credential))
	if err != nil || n == 0 {
		return false, err
	}
	return true, s.repairsHaveRoom(ctx, `started=0 AND account_fp=?`, account)
}

const (
	waitsForAccount   = `status='waiting' AND park='' AND selection_stop='' AND wait_account_fp<>''`
	waitForAccountSQL = `SELECT id FROM keep_jobs WHERE ` + waitsForAccount
	notInLine         = ` AND NOT (kind IN ('add','retry') AND wait_need<>'')`
	// The warning's own time (flag_at) stays: nobody knows yet that there is room.
	wakeForAccount = `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0,revision=revision+1,updated_at=? WHERE ` + waitsForAccount + notInLine + ` AND id`
	wakeToSearch   = `UPDATE keep_jobs SET wait_need='',wait_skip='',wait_until=0,retry_at=0,due_at=0,revision=revision+1,updated_at=? WHERE ` + waitsForAccount + ` AND id`
	// Who has something of an edit of the accounts, beside the titles in line, for whom the leader
	// asks them anyway.
	waitForAccountsSQL = `SELECT id FROM keep_jobs WHERE status='waiting' AND park='' AND selection_stop='' AND wait_account_fp<>''` + notInLine
	wakeForAccounts    = `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0,revision=revision+1,updated_at=? WHERE status='waiting' AND park='' AND selection_stop='' AND id`
	anyInLine          = `SELECT id FROM keep_jobs WHERE ` + lineSQL + ` LIMIT 1`
	firstForRoom       = waitForAccountSQL + notInLine + ` AND kind<>'upgrade' AND due_at>? ORDER BY rank,CASE WHEN kind='season' THEN 1 ELSE 0 END,waiting_since,id LIMIT 1`
)

// wakeForRoom has what waits for room, and is not in line (line.go), look again now that an
// account has some: the first of the titles that wait for something else too, by the rank of the
// jobs and then the one that has waited longest, the lost copies that wait for this account,
// and the seasons if no title waits. It has a transaction of its own (locks.go). Without it they
// come at their time. For the titles in line the leader is woken and nothing is written.
func (s *Store) wakeForRoom(ctx context.Context, account string) {
	_, err := s.fenced(ctx, func(st *Store) (told int64, err error) {
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		first, err := st.readIDs(ctx, firstForRoom, ms(at))
		if err != nil {
			return 0, err
		}
		if len(first) > 0 {
			if first, err = st.lockIDs(ctx, waitForAccountSQL+` AND id=?`, first[0]); err != nil {
				return 0, err
			}
			if told, err = st.byIDs(ctx, wakeForAccount, first); err != nil {
				return 0, err
			}
		}
		if err := st.changeLosses(ctx, lossChange{where: `account_fp=? AND ` + waitsForRoomSQL, args: []any{account}}); err != nil || told > 0 {
			return told, err
		}
		if inLine, err := st.readIDs(ctx, anyInLine); err != nil || len(inLine) > 0 {
			return 0, err
		}
		return 0, st.askForAccounts(ctx)
	})
	if err != nil {
		slog.Warn("keep: nobody was told that an account has room", "error", err)
		return
	}
	s.wake(ctx)
}

// askForAccounts is askAccounts now, in a caller's transaction.
func (s *Store) askForAccounts(ctx context.Context) error {
	if ok, err := s.applied(ctx, "keep", seasonTurnStep); err != nil || !ok {
		return err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	return s.changeSeasons(ctx, at, openToAccounts, waitsOnAccounts)
}

// SearchesEdited has the titles that wait for an account search again after somebody edited
// what a search asks or goes by: that can find what needs no room there. The accounts that
// are full stay so. None of them waits for an account alone any more, for another search, or
// Usenet that was not asked yet, may have something for it. The seasons that wait for an indexer
// look again too, also those that are in line for something else meanwhile: it can have other
// limits now.
func (s *Store) SearchesEdited(ctx context.Context) (int, error) {
	return s.fenced(ctx, func(st *Store) (int64, error) {
		ids, err := st.lockIDs(ctx, waitForAccountSQL)
		if err != nil {
			return 0, err
		}
		n, err := st.byIDs(ctx, wakeToSearch, ids)
		if err != nil {
			return 0, err
		}
		if ok, err := st.applied(ctx, "keep", seasonTurnStep); err != nil || !ok {
			return n, err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		seasons, err := st.askWhere(ctx, at, `(waits=? OR waits=? AND look_at IS NOT NULL)`, SeasonWaitsIndexer, SeasonWaitsLead)
		return n + int64(seasons), err
	})
}

// AccountsEdited has the full accounts asked anew after somebody edited the
// accounts, and what waits for one look again, titles, lost copies and seasons,
// for another account may be there. All in one transaction, of the jobs' loop alone.
func (s *Store) AccountsEdited(ctx context.Context) (int, error) {
	return s.fenced(ctx, func(st *Store) (int64, error) {
		ids, err := st.lockIDs(ctx, waitForAccountsSQL) // all at once, in the order of their ids (locks.go)
		if err != nil {
			return 0, err
		}
		n, err := st.byIDs(ctx, wakeForAccounts, ids)
		if err != nil {
			return 0, err
		}
		if err := st.changeLosses(ctx, lossChange{where: waitsForRoomSQL}); err != nil {
			return 0, err
		}
		if err := st.askForAccounts(ctx); err != nil {
			return 0, err
		}
		if ok, err := st.applied(ctx, "keep", roomStep); err != nil || !ok {
			return n, err
		}
		// The leadership before the table (locks.go).
		if err := checkLeader(ctx, st.db.(*sql.Tx), st.pool, st.leader, st.epoch); err != nil {
			return 0, err
		}
		if _, err := st.db.ExecContext(ctx, `DELETE FROM keep_account_full`); err != nil {
			return 0, err
		}
		return n, st.repairsHaveRoom(ctx, `1=1`)
	})
}

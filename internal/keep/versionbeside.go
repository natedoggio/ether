package keep

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What one version of a title gets can be what another one of it would have as well: that one
// misses its copy, or has one that is worse by its own profile. A step finds that by itself while
// it is at work (match/versions.go), but the versions do not end in one moment. So whoever binds a
// version to a torrent notes in the same transaction that the others of its title are to look
// (markBeside), but for those that have the same one. The leader then has all versions of the title
// choose among all that they have (match.Sources.BindBeside), whatever has become of their own jobs.
// Nobody is searched for, nothing is added to an account, and no try is used.
//
// The note is on the binding of the version that is to look: beside_at is when, 0 for not, and
// beside_from when it looked first, if that was not the end of it. It stays until a look has gone
// by all that is there (sawBeside), so a term that ends leaves nothing behind. A server from before
// it notes nothing.

const besideStep = sharedStep

func init() {
	store.Register("keep", besideStep, `
ALTER TABLE keep_bindings ADD COLUMN beside_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_bindings ADD COLUMN beside_from BIGINT NOT NULL DEFAULT 0;
CREATE INDEX keep_bindings_beside ON keep_bindings(beside_at,title_key) WHERE beside_at>0;`)
}

const (
	// besideDueSQL is the title that has waited for the longest. It is written for the index
	// keep_bindings_beside.
	besideDueSQL   = `SELECT b.title_key,b.beside_at FROM keep_bindings b WHERE b.beside_at>0`
	besideFirstSQL = ` ORDER BY b.beside_at,b.title_key LIMIT 1`
	besideAnySQL   = `SELECT 1 FROM keep_bindings WHERE beside_at>0`
	// besideRowsSQL are the rows of a title with the torrents that they are bound to, "" for none.
	besideRowsSQL = `SELECT k.id,k.has_version,b.revision,b.beside_at,b.beside_from,COALESCE((SELECT h.content_key FROM keep_holds h WHERE h.id=b.hold_id AND h.protocol='torrent'),'')
 FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key WHERE k.title_key=? AND k.scope='title' ORDER BY k.id`
)

// markBesideSQL is for rows that were just bound (their ids follow).
const markBesideSQL = `UPDATE keep_bindings SET beside_at=?,beside_from=0 WHERE keep_id IN (SELECT v.id FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key
 JOIN keep_holds h ON h.id=b.hold_id AND h.protocol='torrent' JOIN keep_titles v ON v.title_key=k.title_key AND v.scope='title' AND v.has_version=1 AND v.id<>k.id JOIN keep_bindings o ON o.keep_id=v.id
 WHERE (o.hold_id IS NULL OR o.hold_id<>b.hold_id) AND k.id`

// besideKnown reports whether every step that it goes by is there.
func (s *Store) besideKnown(ctx context.Context) (bool, error) {
	return s.applied(ctx, "keep", everHeldStep, renumberStep, lossStep, upgradeStep, versionIndexStep, besideStep)
}

// markBeside has the other versions of the titles of these rows, which were just bound, look at
// what they have, but for those that are bound to the same. The bindings of all rows are locked.
func (s *Store) markBeside(ctx context.Context, bound []int64) error {
	if ok, err := s.besideKnown(ctx); err != nil || !ok || len(bound) == 0 {
		return err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	return inChunks(bound, func(in string, args []any) error {
		_, err := s.db.ExecContext(ctx, markBesideSQL+in+`)`, append([]any{ms(now)}, args...)...)
		return err
	})
}

// besideDue is a title whose versions are to look now, 0 for none, and then when there is one.
// Those of a show that an import has just kept come after that.
func (t *Seasons) besideDue(ctx context.Context, now time.Time) (title core.RatingKey, next time.Time, err error) {
	if t.BindBeside == nil {
		return 0, next, nil
	}
	if ok, err := t.Store.besideKnown(ctx); err != nil || !ok {
		return 0, next, err
	}
	importing, err := t.Store.showIDs(ctx, t.importing)
	if err != nil {
		return 0, next, err
	}
	query, args := besideDueSQL, []any(nil)
	if len(importing) > 0 {
		query += ` AND NOT EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=` + titleSQL("b.keep_id") + ` AND r.reason='` + ReasonMonitor + `' AND r.source IN (` + marks(len(importing)) + `))`
		for _, show := range importing {
			args = append(args, showReason(show).Source)
		}
	}
	var at int64
	if err := t.Store.db.QueryRowContext(ctx, query+besideFirstSQL, args...).Scan(&title, &at); errors.Is(err, sql.ErrNoRows) {
		return 0, next, nil
	} else if err != nil {
		return 0, next, err
	}
	if next = fromMS(at); next.After(now) {
		return 0, next, nil
	}
	if t.UpgradesKnown != nil {
		if known, err := t.UpgradesKnown(ctx); err != nil || !known {
			return 0, now.Add(knownRetry), err
		}
	}
	return title, time.Time{}, nil
}

// besideRow is a row of a title as a look found it.
type besideRow struct {
	keep, revision int64
	stands         bool
	content        string
}

// takeBeside has the versions of a title look at what they have. did says that this is noted.
func (t *Seasons) takeBeside(ctx context.Context, title core.RatingKey, now time.Time) (did bool, err error) {
	var rows []besideRow
	var keeps []int64
	var contents []string
	from, anew := int64(0), false // something came since the last look
	if err := t.Store.each(ctx, besideRowsSQL, func(r *sql.Rows) error {
		var b besideRow
		var at, since int64
		err := r.Scan(&b.keep, &b.stands, &b.revision, &at, &since, &b.content)
		if rows, from, anew = append(rows, b), max(from, since), anew || at > 0 && since == 0; b.stands {
			if keeps = append(keeps, b.keep); b.content != "" && !slices.Contains(contents, b.content) {
				contents = append(contents, b.content)
			}
		}
		return err
	}, int64(title)); err != nil {
		return false, err
	}
	if anew {
		from = ms(now)
	}
	// Whoever cannot tell yet, or can have nothing yet, looks again, and not for ever.
	past := now.Sub(fromMS(from))
	looks := func(is Filled) bool {
		return is == FilledUnclear && past < packGives || is == FilledWaits && past < packsFrom
	}
	var got map[int64]Filled
	var errs error
	if len(keeps) > 1 && len(contents) > 0 {
		got, errs = t.BindBeside(ctx, title, contents, keeps, looks)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var unjudged *UnjudgedError // of a few, and the others were seen to
	unclear := errs != nil && !errors.As(errs, &unjudged)
	var due, again []int64
	for _, id := range keeps {
		if got[id] == FilledByJob {
			due = append(due, id)
		}
	}
	if len(due) > 0 {
		if err := t.Store.lookBeside(ctx, due); err != nil {
			unclear, errs = true, errors.Join(errs, err)
		}
	}
	for _, id := range keeps {
		if looks(got[id]) || unclear && looks(FilledUnclear) {
			again = append(again, id)
		}
	}
	err = t.Store.sawBeside(ctx, title, rows, again, now.Add(packRetry), from)
	return err == nil, errors.Join(errs, err)
}

// sawBeside ends a look at the rows of a title: none of them is to look again but those of again,
// at that time. If one of the rows was bound since they were read, by the look or by anybody else,
// or is another title's now (its marks went with it), all stays as it is, and there is another look
// at once.
func (s *Store) sawBeside(ctx context.Context, title core.RatingKey, rows []besideRow, again []int64, at time.Time, from int64) error {
	keeps, was := make([]int64, len(rows)), map[int64]int64{}
	for i, r := range rows {
		keeps[i], was[r.keep] = r.keep, r.revision
	}
	if len(keeps) == 0 {
		return nil
	}
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		is, err := st.lockStories(ctx, keeps...)
		if err != nil || len(is) != len(rows) || slices.ContainsFunc(is, func(r storyRow) bool { return r.key != title || was[r.keep] != r.revision }) {
			return 0, err
		}
		if _, err := st.db.ExecContext(ctx, `UPDATE keep_bindings SET beside_at=0,beside_from=0 WHERE beside_at<>0 AND keep_id IN (`+marks(len(keeps))+`)`, anys(keeps)...); err != nil || len(again) == 0 {
			return 0, err
		}
		_, err = st.db.ExecContext(ctx, `UPDATE keep_bindings SET beside_at=?,beside_from=? WHERE keep_id IN (`+marks(len(again))+`)`, append([]any{ms(at), from}, anys(again)...)...)
		return 0, err
	})
	return err
}

// MissingCopy is a version that misses its copy, as it was read, and the job that is at work for it.
type MissingCopy struct {
	Vacancy
	// Job is one that waits for its next search, or for an account: its own step takes what is
	// there. Busy: another job, or an add, that is seen to its end first.
	Job  int64
	Busy bool
}

// takesBesideSQL is whether the job j waits so that it is to look now for what is there: it has
// found nothing to try, or waits for an account or for its film to be out. Any other wait is one of
// moments, or for a download, and ends by itself.
const takesBesideSQL = `j.status='waiting' AND j.kind IN ('add','retry') AND j.reason<>'` + ReasonPicked + `' AND j.park='' AND j.selection_stop='' AND (j.outcome IN ('no-release','exhausted','unreleased') OR j.wait_account_fp<>'')
 AND NOT EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.keep_id=j.keep_id)`

var (
	missingCopiesSQL = `SELECT k.id,k.title_key,k.slot,k.profile,b.story,k.revision,b.revision,` + openWorkSQL + `,COALESCE((SELECT MAX(j.id) FROM keep_jobs j WHERE j.keep_id=b.keep_id AND j.title_key=b.title_key AND ` + takesBesideSQL + `),0)
 FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key WHERE k.scope='title' AND k.has_version=1 AND k.id IN (`
	jobBesideSQL = `UPDATE keep_jobs AS j SET wait_until=0,retry_at=0,due_at=0,revision=revision+1,updated_at=? WHERE ` + takesBesideSQL + ` AND j.keep_id`
)

// MissingCopies are those of the keeps, a few versions of one title.
func (s *Store) MissingCopies(ctx context.Context, keeps []int64) (out []MissingCopy, err error) {
	if len(keeps) == 0 {
		return nil, nil
	}
	return out, s.each(ctx, missingCopiesSQL+marks(len(keeps))+`) AND `+missesSQL+steadySQL+` ORDER BY k.id`, func(rows *sql.Rows) error {
		var c MissingCopy
		var slot, profile, story string
		err := rows.Scan(&c.KeepID, &c.TitleKey, &slot, &profile, &story, &c.KeepRevision, &c.revision, &c.Busy, &c.Job)
		c.KeepAsker, c.About = core.KeepAskerFor(slot, profile), parseStory(story, "")
		c.Busy = c.Busy && c.Job == 0
		out = append(out, c)
		return err
	}, anys(keeps)...)
}

// lookBeside has such jobs of these keeps look now (MissingCopy.Job).
func (s *Store) lookBeside(ctx context.Context, keeps []int64) error {
	n, err := s.fenced(ctx, func(st *Store) (int64, error) {
		if err := st.lockKeeps(ctx, keeps); err != nil {
			return 0, err
		}
		return st.byIDs(ctx, jobBesideSQL, keeps)
	})
	if err == nil && n > 0 {
		s.wake(ctx)
	}
	return err
}

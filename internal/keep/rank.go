package keep

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// People come first. A job has the rank of its title (jobRankSQL): 0 when a person wants the
// title, or a show it belongs to, and 1 when only lists do or an import (importedStep). The
// leader does all due jobs of rank 0 before those of rank 1, and looks for new ones between two
// of these (WalkDueJobs).

// The longest wait of a title that has no release, for one that a person wants and for
// one that only lists want.
const (
	maxNoRelease     = 24 * time.Hour
	maxNoReleaseList = 72 * time.Hour
)

// NoReleaseWait is how long a title waits after a search that found no release: a day,
// for what comes out meanwhile is in the feeds, and twice as long after every such search
// in a row, up to the longest wait. since is when the first of them ended.
func NoReleaseWait(listOnly bool, since, now time.Time) time.Duration {
	wait, longest := 24*time.Hour, maxNoRelease
	if listOnly {
		longest = maxNoReleaseList
	}
	if since.IsZero() {
		return wait
	}
	for spent := wait; wait < longest && now.Sub(since) >= spent; spent += wait {
		wait = min(2*wait, longest)
	}
	return wait
}

// importedStep marks the reasons that an import wrote in the name of the person who began it, with
// the time when one last did (keep_reasons.imported; 0 for any other). Such a reason is that
// person's in all else: the title does not leave with a list, and the person can take it back. But
// nobody waits for one title of hundreds, so for the rank it is as that of a list, until somebody
// presses for the title (insertReason).
const importedStep = importIntoStep

const importedColumn = `
ALTER TABLE keep_reasons ADD COLUMN imported BIGINT NOT NULL DEFAULT 0;`

// ImportedStep is the version of Keep's schema that every server has to know before there is an
// import: the first that knows whose a choice for an episode is (keep_show_choices.import_id). One
// with importedStep alone changes a choice and leaves the import's number there, and the end of the
// import would take back what a person said. An older one still would write an import's reasons
// without the mark, and go by when it read a film of a collection first, and not by when that came
// out.
const ImportedStep = checkLineStep

// afterImportSQL is whether an episode m came out after an import last came to the show of the reason
// r. Then the person waits for it, as with a show that they kept themselves; what was out by then
// is of the import, however late the show brings it. Most dates are whole days, and an episode that
// is dated the day of the import counts as after it, as for a policy (Policy.Since). One without a
// date (keep_members.dated, out) counts as out already. The rank of a job does not change if the
// date is corrected later: it has the new one with the next change of who wants the title, or with
// the next job.
func afterImportSQL(r string) string {
	return `m.dated=1 AND m.out=0 AND m.airs_at>=` + r + `.imported-` + r + `.imported%86400000`
}

// rankSQL is the rank of the keep that an expression names, from its reasons. A statement with it
// goes through ranked.
func rankSQL(keep string) string { return rankButSQL(keep, `0=1`) }

// rankButSQL is rankSQL, but where the condition front holds an import's reason w of the title
// itself is the person's.
func rankButSQL(keep, front string) string {
	// w is a reason of the title itself, v that of a show for which it is kept.
	of := map[string]string{
		"w": `(w.imported>0 AND NOT ` + front + `)`,
		"v": `(v.imported>0 AND NOT EXISTS(SELECT 1 FROM keep_members m WHERE m.show_id=v.keep_id AND m.title_key=(SELECT mt.title_key FROM keep_titles mt WHERE mt.id=w.keep_id) AND ` + afterImportSQL("v") + `))`,
	}
	title := titleSQL(keep)
	return `CASE WHEN ` + reasonThatSQL(title, func(r string) string {
		return `(` + r + `.reason IN (` + listReasons + `) OR ` + r + `.reason IN (` + peopleReasons + `) AND ` + of[r] + `)`
	}) + ` AND NOT ` + reasonThatSQL(title, func(r string) string {
		return r + `.reason IN (` + peopleReasons + `) AND NOT ` + of[r]
	}) + ` THEN 1 ELSE 0 END`
}

var noneImported = strings.NewReplacer(`w.imported`, `0`, `v.imported`, `0`)

// ranked is a statement with rankSQL in it as it can be asked now: before importedStep has run no
// reason is an import's.
func (s *Store) ranked(ctx context.Context, query string) (string, error) {
	ok, err := s.applied(ctx, "keep", importedStep)
	if !ok {
		query = noneImported.Replace(query)
	}
	return query, err
}

// importRankSQL is the rank of the keep that an expression names, for the job of an import
// (onlyLists). It differs from rankSQL where one person kept the title before, and waits for it:
// a further version of hundreds that somebody kept already would all go before what people
// press for. So one person who wants the title counts for nothing here, and a second one does.
func importRankSQL(keep string) string {
	title := titleSQL(keep)
	return `CASE WHEN (SELECT COUNT(*) FROM keep_reasons w WHERE w.keep_id=` + title + ` AND w.reason IN (` + peopleReasons + `))
 +(SELECT COUNT(*) FROM keep_reasons w JOIN keep_reasons v ON v.keep_id=CASE WHEN w.reason='monitor' THEN CAST(w.source AS BIGINT) END
 WHERE w.keep_id=` + title + ` AND v.reason IN (` + peopleReasons + `))<=1 THEN 1 ELSE 0 END`
}

// Unattended is the one rule for whether nobody waits for what the job gets: whether it leaves
// people the last place on an account and the last part of a source's day, for its searches and
// its downloads, and but for a season's job whether it is of rank 1. lists says that only
// lists want its title, or an import (onlyLists). One that puts a lost copy back, which nobody pressed for, is never
// before what people wait for, and an upgrade is a person's if one pressed for it, and comes
// last of all if none did. A press, a pick or one more version is a person's, whoever wants the title. What a
// list of titles that are searched for made or found is not, however few they are and whoever
// began it: one title that somebody presses for goes before all of these.
func (j Job) Unattended(lists bool) bool {
	switch {
	case j.Kind == JobSeason, j.Kind == JobPutBack, j.Automatic(), j.OfList():
		return true
	case j.Kind == JobRetry, j.Kind == JobUpgrade:
		return j.triesListed()
	}
	return lists && !strings.HasPrefix(j.Batch, pressBatch) || j.triesListed()
}

// Unattended is Job.Unattended with who wants the title now, and with that the one word on who pays
// for what j asks: the lists, or people.
func (s *Store) Unattended(ctx context.Context, j Job) (bool, error) {
	lists, err := s.onlyLists(ctx, j)
	return j.Unattended(lists), err
}

// onlyLists is ListOnly for the title of j. An import counts as a list: what it says is to be
// there it says of hundreds at once, in the name of the person who began it. So one person who
// wants the title of its job is that one, and a second one waits for it.
func (s *Store) onlyLists(ctx context.Context, j Job) (bool, error) {
	if !j.Imported() {
		return s.ListOnly(ctx, j.KeepID)
	}
	if ok, err := s.applied(ctx, "keep", listStep); err != nil || !ok {
		return false, err
	}
	var rank int
	err := s.db.QueryRowContext(ctx, `SELECT `+importRankSQL("CAST(? AS BIGINT)"), j.KeepID, j.KeepID).Scan(&rank)
	return rank == 1, err
}

// Stands reports whether the job j, which is at work, is for what its title is wanted for now, and
// was not taken from its step, and whether nobody waits for what it gets (Unattended).
func (s *Store) Stands(ctx context.Context, j Job) (stands, nobody bool, err error) {
	var now Job
	if err := s.db.QueryRowContext(ctx, `SELECT j.status,j.owner_node,j.batch,vu.revision,b.revision FROM keep_jobs j JOIN keep_titles vu ON vu.id=j.keep_id
 JOIN keep_bindings b ON b.keep_id=j.keep_id AND b.title_key=j.title_key WHERE j.id=?`, j.ID).Scan(&now.Status, &now.OwnerNode, &now.Batch, &now.KeepRevision, &now.BindingRevision); errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	} else if err != nil {
		return false, false, err
	}
	if now.Status != j.Status || now.OwnerNode != j.OwnerNode || now.KeepRevision != j.KeepRevision || now.BindingRevision != j.BindingRevision {
		return false, false, nil
	}
	if stands, err = s.permitted(ctx, j); err != nil || !stands {
		return false, false, err
	}
	j.Batch = now.Batch
	nobody, err = s.Unattended(ctx, j)
	return true, nobody, err
}

// PressedAt is when a person began the search of j, zero if it is one that nobody waits for
// (nobody, as Unattended says) or that Ether made by itself: an answer or a count from before
// that is none for it. The batch alone says nothing of it, for a list names one too.
func (j Job) PressedAt(nobody bool) time.Time {
	if nobody || j.Batch == "" {
		return time.Time{}
	}
	return j.CreatedAt
}

// triesListed reports whether the job tries what was found for a list of titles.
func (j Job) triesListed() bool {
	o := j.fedOffer()
	return o != nil && o.List
}

// behind reports whether the job is of rank 1. That is by Unattended, but a season's job goes by
// the rank of its show, and what a job tries for a moment does not move it.
func (j Job) behind(lists bool) bool {
	if j.ResumeRelease = ""; j.Kind == JobSeason {
		j.Kind = JobAdd
	}
	return j.Unattended(lists)
}

// jobRankSQL is the rank of a job, as Job.behind has it (WalkDueJobs).
var jobRankSQL = `CASE WHEN keep_jobs.kind='` + string(JobPutBack) + `' OR keep_jobs.kind='` + string(JobUpgrade) + `' AND keep_jobs.batch='' OR substr(keep_jobs.batch,1,5)='` + listBatch + `' THEN 1
 WHEN keep_jobs.kind IN ('` + string(JobRetry) + `','` + string(JobUpgrade) + `') OR substr(keep_jobs.batch,1,6)='` + pressBatch + `' THEN 0
 WHEN keep_jobs.kind='` + string(JobAdd) + `' AND substr(keep_jobs.batch,1,7)='` + importBatch + `' THEN ` + importRankSQL("keep_jobs.keep_id") + ` ELSE ` + rankSQL("keep_jobs.keep_id") + ` END`

// ListOnly reports whether only lists want the title of keep id, or an import. Its rank then is
// 1, that of every other 0.
func (s *Store) ListOnly(ctx context.Context, id int64) (bool, error) {
	if ok, err := s.applied(ctx, "keep", listStep); err != nil || !ok {
		return false, err
	}
	var rank int
	query, err := s.ranked(ctx, `SELECT `+rankSQL("CAST(? AS BIGINT)"))
	if err == nil {
		err = s.db.QueryRowContext(ctx, query, id, id).Scan(&rank)
	}
	return rank == 1, err
}

// rerank gives the active jobs of the keeps where selects (a condition on
// keep_id) the rank their titles have now. It follows every change of reasons, in
// its transaction, which has the titles, or the show, locked. A title that a
// person wants from now on is due at once, whatever it waits for: an account may have a
// place for a person, and an indexer more of its day. One that stands in line for an
// account goes among those of people by its rank alone, and one that waits for an add, a
// file selection or the rest of a new post goes on as it was. The revision goes up,
// so that nobody claims the job by what it was. One at work is taken from its step, which
// began for a list (press); one that is a list's by now keeps it, and its lease. up reports whether
// some job is a person's now that was not before, which is a change to notify of.
func (s *Store) rerank(ctx context.Context, where string, args ...any) (up bool, err error) {
	if ok, err := s.applied(ctx, "keep", listStep); err != nil || !ok {
		return false, err
	}
	query, err := s.ranked(ctx, `SELECT id,rank FROM keep_jobs WHERE status IN ('queued','running','waiting') AND rank<>`+jobRankSQL+` AND `+where+` ORDER BY id`+store.ForUpdate(store.DialectOf(s.pool)))
	if err != nil {
		return false, err
	}
	moved := map[bool][]int64{}
	if err := s.each(ctx, query, func(rows *sql.Rows) error {
		var id int64
		var rank int
		err := rows.Scan(&id, &rank)
		moved[rank > 0] = append(moved[rank > 0], id)
		return err
	}, args...); err != nil {
		return false, err
	}
	for toPerson, ids := range moved {
		for part := range slices.Chunk(ids, 256) {
			if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`UPDATE keep_jobs SET rank=%d,revision=revision+CASE WHEN status='running' THEN 0 ELSE 1 END WHERE id IN (`, store.BoolInt(!toPerson))+marks(len(part))+`)`, anys(part)...); err != nil {
				return false, err
			}
			if !toPerson {
				continue
			}
			at, err := s.DatabaseTime(ctx)
			if err != nil {
				return false, err
			}
			if _, err := s.byIDs(ctx, requeueSQL, part); err != nil {
				return false, err
			}
			if err := s.hurry(ctx, part, at); err != nil {
				return false, err
			}
		}
	}
	return len(moved[true]) > 0, nil
}

// waitsItself is a job that waits for its own time alone: for no account, no add, no person,
// nothing that it names, and not for its title to be out, which is so for everybody.
const waitsItself = `status='waiting' AND park='' AND reason='' AND selection_stop='' AND wait_account_fp='' AND outcome IN ('no-release','exhausted','waiting')`

// wakeForPeople ends that wait.
const wakeForPeople = `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0,revision=revision+1,updated_at=? WHERE ` + waitsItself + ` AND NOT EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.keep_id=keep_jobs.keep_id) AND id`

// openWithin are the open jobs of the title of keep id, in whatever version, that a person's
// press on it changes: behind are those that look for a copy and that nobody waits for, as only a
// list wants it or a list of titles has it searched for, and fed those that try what the feeds or
// such a list found (hurryOffers).
func (s *Store) openWithin(ctx context.Context, id int64) (behind, fed []int64, err error) {
	ok, err := s.applied(ctx, "keep", listStep, listRankStep)
	if err != nil {
		return nil, nil, err
	}
	unattended := `0`
	if ok {
		unattended = unattendedSQL
	}
	return behind, fed, s.each(ctx, `SELECT id,`+unattended+`,CASE WHEN resume_release LIKE '{"fed":%' THEN 1 ELSE 0 END FROM keep_jobs
 WHERE keep_id IN (`+rowsSQL(`?`)+`) AND status IN ('queued','running','waiting') ORDER BY id`, func(rows *sql.Rows) error {
		var job int64
		var waited, tries bool
		if err := rows.Scan(&job, &waited, &tries); err != nil {
			return err
		}
		if waited {
			behind = append(behind, job)
		}
		if tries {
			fed = append(fed, job)
		}
		return nil
	}, id)
}

const unattendedSQL = `CASE WHEN rank=1 AND kind IN ('add','retry') AND reason<>'picked' THEN 1 ELSE 0 END`

// press makes these jobs, which were of rank 1, those of a person who has just pressed for their
// title, as if they were made now: the title is searched for anew, by people's share of the
// sources and before the lists, and its place in line stays. One at work is taken from its step,
// as after a restart: that began for a list. If it had sent an add that is read later. were
// reports whether there was one.
func (s *Store) press(ctx context.Context, jobs []int64) (were bool, err error) {
	if len(jobs) == 0 {
		return false, nil
	}
	if jobs, err = s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE status IN ('queued','running','waiting') AND id IN (`+marks(len(jobs))+`)`, anys(jobs)...); err != nil || len(jobs) == 0 {
		return false, err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, err
	}
	if _, err := s.byIDs(ctx, requeueSQL, jobs); err != nil {
		return false, err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_jobs SET batch=?,rank=0,created_at=?,revision=revision+1 WHERE id IN (`+marks(len(jobs))+`)`, append([]any{rand.Text(), ms(at)}, anys(jobs)...)...); err != nil {
		return false, err
	}
	return true, s.hurry(ctx, jobs, at)
}

// hurry is for jobs, 256 at most, that people wait for from now on. An answer that a list had
// without a source, to spare that for people, is none for them (dropSpared).
func (s *Store) hurry(ctx context.Context, jobs []int64, at time.Time) error {
	if err := s.dropSpared(ctx, jobs); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, hurrySQL+` AND id IN (`+marks(len(jobs))+`)`, append([]any{ms(at)}, anys(jobs)...)...); err != nil {
		return err
	}
	if _, err := s.byIDs(ctx, wakeForAccount, jobs); err != nil {
		return err
	}
	if _, err := s.byIDs(ctx, wakeForPeople, jobs); err != nil {
		return err
	}
	return s.hurryOffers(ctx, true, `id IN (`+marks(len(jobs))+`)`, anys(jobs)...)
}

// hurrySQL ends the wait for the next search, and with it the count of those
// before (NoReleaseWait).
const hurrySQL = `UPDATE keep_jobs SET wait_until=0,waiting_since=0,due_at=retry_at,revision=revision+1,updated_at=?
 WHERE status='waiting' AND park='' AND outcome='no-release'`

// rerankKeep is rerank after a reason of a keep came or went: for a show, of the
// episodes it keeps, and of each title in all its versions.
func (s *Store) rerankKeep(ctx context.Context, id int64, scope Scope) (up bool, err error) {
	if scope == ScopeShow {
		return s.rerank(ctx, `keep_id IN (`+showRowsSQL+`)`, showReason(id).Source)
	}
	return s.rerank(ctx, `keep_id IN (`+rowsSQL(`?`)+`)`, id)
}

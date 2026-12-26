package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A person can have many kept titles searched for at once. They become a list, and the
// leader goes through it one title at a time: each gets the Search that a press on it
// would begin (searchAsk.list), and the next one follows when that has asked. keep_walks
// has a row for the list, with what became of it, and keep_walk_titles one for each title
// that is still to do. Both are empty where nobody uses this. A title is in a list once.
//
// A list can be for one source (walkone.go): then all of it rests while that cannot be
// asked, and the row says until when and why.
const walkStep = searchesStep

// WalkStep is the version of Keep's schema every server has to know before a list is
// begun: an older leader would leave it alone.
const WalkStep = walkStep

// source is empty for what a person chose. total is how many titles the list had, searched
// how many of them had their Search, began how many of these had a copy or a download
// then, and passed counts the others by why (Passed). turn_at is when the last turn
// ended that searched for a title or that no source answered, and silent_for how long the
// list has gone on without an answer then (Walk.silentAt). rests_until and rests_why are
// Walk.Rests and Walk.Why.
//
// season is that of a show whose season is searched for, 0 for a film or an episode,
// and begun_at when the turn of the title began, 0 before. due_at is when it can have
// that, 0 for a title that had none yet: these come first. silent is how many turns
// brought no answer from any source. With missing a film or an episode is searched for
// only in the versions that miss a copy, and never for a better one. asked counts how
// often the title was added while it was here, and seen is what that was when its turn began:
// a turn takes it off only if they are the same (addToWalk).
//
// The index of keep_jobs has those that walkWaitingSQL counts.
const walkTables = `
CREATE TABLE keep_walks(
 source TEXT PRIMARY KEY,
 by_id INTEGER NOT NULL,
 created_at BIGINT NOT NULL,
 total INTEGER NOT NULL DEFAULT 0,
 searched INTEGER NOT NULL DEFAULT 0,
 began INTEGER NOT NULL DEFAULT 0,
 passed TEXT NOT NULL DEFAULT '{}',
 turn_at BIGINT NOT NULL DEFAULT 0,
 silent_for BIGINT NOT NULL DEFAULT 0,
 ended_at BIGINT NOT NULL DEFAULT 0,
 rests_until BIGINT NOT NULL DEFAULT 0,
 rests_why TEXT NOT NULL DEFAULT ''
);
CREATE TABLE keep_walk_titles(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 source TEXT NOT NULL,
 title_key INTEGER NOT NULL,
 season INTEGER NOT NULL DEFAULT 0,
 begun_at BIGINT NOT NULL DEFAULT 0,
 due_at BIGINT NOT NULL DEFAULT 0,
 silent INTEGER NOT NULL DEFAULT 0,
 missing INTEGER NOT NULL DEFAULT 0,
 asked INTEGER NOT NULL DEFAULT 0,
 seen INTEGER NOT NULL DEFAULT 0,
 UNIQUE(source,title_key,season)
);
CREATE INDEX keep_walk_titles_next ON keep_walk_titles(source,begun_at,due_at,id);
CREATE INDEX keep_jobs_walk ON keep_jobs(due_at) WHERE due_at IS NOT NULL AND substr(batch,1,5)='list-' AND (status='queued' OR wait_account_fp<>'');
`

// SearchMany is the source of the list of titles that people chose.
const SearchMany = ""

// WalkTitle is a title of a list: a film or an episode, or a season of a show.
type WalkTitle struct {
	Key    core.RatingKey
	Season int
}

// Passed is why a title of a list was passed over.
type Passed string

const (
	PassedTarget   Passed = "target"       // its copy is what its profile wants
	PassedOff      Passed = "upgrades_off" // its profile replaces no copy
	PassedChosen   Passed = "picked"       // a person or a strict pin chose its release
	PassedBusy     Passed = "busy"         // it is at work already
	PassedLine     Passed = "waits"        // no source answered: it stands in line for an account, and is searched for then
	PassedUnwanted Passed = "not_wanted"   // it is not kept, or nothing is wanted of it, any more
	PassedUnknown  Passed = "unknown"      // nobody can tell what would be better, or what it is
	PassedFrozen   Passed = "account_frozen"
	PassedRecent   Passed = "searched"  // a person searched its season in the last minutes
	PassedNoSource Passed = "no_source" // no source may ever be asked for it
	PassedSilent   Passed = "no_answer" // no source answered, however often it was tried
	PassedCopied   Passed = "has_copy"  // it misses no copy any more
	PassedNotOut   Passed = "not_out"   // nothing is looked for yet: it is not out at home
	PassedFailed   Passed = "failed"    // an error of Ether's own kept it from being searched
)

// passes are the refusals of a Search for which a list passes a title over. Any other error
// is one of Ether's own, and the title is tried again (Walks.failedTurn).
var passes = []struct {
	err  error
	what Passed
}{
	{ErrReached, PassedTarget},
	{ErrUpgradesOff, PassedOff},
	{ErrPicked, PassedChosen}, // ErrChosen is one
	{ErrBusy, PassedBusy},
	{ErrNotFound, PassedUnwanted},
	{ErrNotEligible, PassedUnwanted},
	{ErrProfileGone, PassedUnwanted},
	{ErrUnknownTarget, PassedUnknown},
	{ErrUnknownCopy, PassedUnknown},
	{ErrRenumbered, PassedUnknown},
	{ErrAccountFrozen, PassedFrozen},
	{errCopied, PassedCopied},
}

func passedFor(err error) (Passed, bool) {
	for _, p := range passes {
		if errors.Is(err, p.err) {
			return p.what, true
		}
	}
	return "", false
}

// Walk is a list of titles that are searched for, and how far it is.
type Walk struct {
	Source   string
	By       int64
	At       time.Time // when it was begun
	Total    int
	Searched int
	Began    int
	Passed   map[Passed]int
	Turned   time.Time     // when the last turn ended that Silent goes by
	Silent   time.Duration // how long no source had answered for any title then
	Ended    time.Time     // zero while titles are left
	// Rests is until when a list at one source has no title looked for, for that cannot be
	// asked, and Why says what is the matter (restList).
	Rests time.Time
	Why   WalkState
}

// silentAt is how long the list has gone on at now without an answer for any title. That
// begins anew when one is searched for, and counts the time from one turn without an answer
// to the next. No title waits longer than walkLongest for its turn, so a longer gap is one in
// which the list rested, or no server went on with it, and counts as that.
func (w Walk) silentAt(now time.Time) time.Duration {
	return w.Silent + max(0, min(now.Sub(w.Turned), walkLongest))
}

// goesUnanswered notes that nobody answered at now either, and is how long that is so.
func (w *Walk) goesUnanswered(now time.Time) time.Duration {
	w.Silent, w.Turned = max(w.silentAt(now), time.Millisecond), now // from now on it is silent
	return w.Silent
}

// rest has the list rest until then, for why.
func (w *Walk) rest(why WalkState, until, now time.Time) {
	w.Why, w.Rests = why, latest(until, now.Add(walkRetry))
	if last := now.Add(walkLongest); w.Rests.After(last) {
		w.Rests = last
	}
}

// pass counts n titles that were passed over.
func (w *Walk) pass(why Passed, n int) {
	if w.Passed == nil {
		w.Passed = map[Passed]int{}
	}
	w.Passed[why] += n
}

// Left is how many titles are still to do.
func (w Walk) Left() int {
	if !w.Ended.IsZero() {
		return 0
	}
	left := w.Total - w.Searched
	for _, n := range w.Passed {
		left -= n
	}
	return max(0, left)
}

const walkColumns = `source,by_id,created_at,total,searched,began,passed,turn_at,silent_for,ended_at,rests_until,rests_why`

// walk reads the list of source, locked where the caller has its lock; ErrNotFound for none.
func (s *Store) walk(ctx context.Context, source string) (w Walk, err error) {
	var passed string
	var at, turned, silent, ended, rests int64
	err = s.db.QueryRowContext(ctx, `SELECT `+walkColumns+` FROM keep_walks WHERE source=?`, source).
		Scan(&w.Source, &w.By, &at, &w.Total, &w.Searched, &w.Began, &passed, &turned, &silent, &ended, &rests, &w.Why)
	if errors.Is(err, sql.ErrNoRows) {
		return Walk{}, ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal([]byte(passed), &w.Passed)
	}
	w.At, w.Turned, w.Silent, w.Ended, w.Rests = fromMS(at), fromMS(turned), time.Duration(silent)*time.Millisecond, fromMS(ended), fromMS(rests)
	return w, err
}

// putWalk writes the list as it is now.
func (s *Store) putWalk(ctx context.Context, w Walk) error {
	if w.Passed == nil {
		w.Passed = map[Passed]int{}
	}
	passed, err := json.Marshal(w.Passed)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO keep_walks(`+walkColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(source) DO UPDATE SET
 by_id=excluded.by_id,created_at=excluded.created_at,total=excluded.total,searched=excluded.searched,began=excluded.began,passed=excluded.passed,turn_at=excluded.turn_at,silent_for=excluded.silent_for,ended_at=excluded.ended_at,rests_until=excluded.rests_until,rests_why=excluded.rests_why`,
		w.Source, w.By, ms(w.At), w.Total, w.Searched, w.Began, string(passed), ms(w.Turned), w.Silent.Milliseconds(), ms(w.Ended), ms(w.Rests), w.Why)
	return err
}

// lockWalk is taken by whoever changes the list of source, before any title (locks.go).
func (s *Store) lockWalk(ctx context.Context, tx *sql.Tx, source string) error {
	return store.LockKey(ctx, store.DialectOf(s.pool), tx, "keep/walk/"+source)
}

// changeWalk runs a person's change of the list of source in one transaction and wakes
// the leader.
func (s Service) changeWalk(ctx context.Context, p Principal, source string, change func(st *Store, now time.Time) error) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	if ok, err := s.Store.applied(ctx, "keep", walkStep); err != nil || !ok {
		return cmp.Or(err, ErrPending)
	}
	err := s.Store.personTx(ctx, func(tx *sql.Tx) error {
		if err := s.Store.lockWalk(ctx, tx, source); err != nil {
			return err
		}
		st := s.Store.WithTx(tx)
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := change(st, now); err != nil {
			return err
		}
		return s.Store.notify(ctx, tx)
	})
	if err == nil {
		s.Store.wake(ctx)
	}
	return err
}

// walkMost is how many titles one list can have.
const walkMost = 100_000

// ErrWalkEmpty refuses a list without a title, ErrWalkMany one with too many.
var (
	ErrWalkEmpty = errors.New("keep: there is no title to search for")
	ErrWalkMany  = errors.New("keep: too many titles to search for at once")
)

// SearchTitles has these titles searched for, in their order and after those that are in
// the list already, and says how many of them were not. What becomes of each is decided at
// its turn. Those that wait for a source are due as well. source is SearchMany, or the one
// that they are looked for at.
func (s Service) SearchTitles(ctx context.Context, p Principal, source string, titles []WalkTitle) (w Walk, added int, err error) {
	switch {
	case len(titles) == 0:
		return Walk{}, 0, ErrWalkEmpty
	case len(titles) > walkMost:
		return Walk{}, 0, ErrWalkMany
	}
	if s.WalksKnown != nil {
		if known, err := s.WalksKnown(ctx); err != nil || !known {
			return Walk{}, 0, cmp.Or(err, ErrOlderServer)
		}
	}
	err = s.changeWalk(ctx, p, source, func(st *Store, now time.Time) error {
		err := st.walkWaitsOver(ctx, source, now)
		if err != nil {
			return err
		}
		w, added, err = st.growWalk(ctx, source, p.ID, now, titles, false)
		return err
	})
	return w, added, err
}

// growWalk adds the titles to the list of source, which is locked, and begins it for by if
// there is none that goes on.
func (s *Store) growWalk(ctx context.Context, source string, by int64, now time.Time, titles []WalkTitle, missing bool) (w Walk, added int, err error) {
	if w, err = s.walk(ctx, source); err != nil && !errors.Is(err, ErrNotFound) {
		return w, 0, err
	} else if err != nil || !w.Ended.IsZero() {
		w = Walk{Source: source, By: by, At: now, Turned: now}
	}
	if added, err = s.addToWalk(ctx, source, titles, missing); err != nil || added == 0 {
		return w, 0, err
	}
	w.Total += added
	return w, added, s.putWalk(ctx, w)
}

// walkWaitsOver makes the titles of the list of source due that wait for an answer, after
// those that had no turn yet, and forgets how long nobody answered.
func (s *Store) walkWaitsOver(ctx context.Context, source string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE keep_walk_titles SET due_at=1,silent=0 WHERE source=? AND begun_at=0 AND due_at>1`, source)
	if err == nil {
		_, err = s.db.ExecContext(ctx, `UPDATE keep_walks SET turn_at=?,silent_for=0,rests_until=0,rests_why='' WHERE source=? AND ended_at=0`, ms(now), source)
	}
	return err
}

// SourcesEdited has all lists that wait for a source go on: the sources are others now, or
// have other limits. One at a single source that has not answered is not younger for that, or
// it would never end where something is edited every week.
func (s *Store) SourcesEdited(ctx context.Context) error {
	if ok, err := s.applied(ctx, "keep", walkStep); err != nil || !ok {
		return err
	}
	var open []string
	if err := s.each(ctx, `SELECT source FROM keep_walks WHERE ended_at=0 ORDER BY source`, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		open = append(open, source)
		return err
	}); err != nil || len(open) == 0 {
		return err
	}
	err := s.personTx(ctx, func(tx *sql.Tx) error {
		for _, source := range open {
			if err := s.lockWalk(ctx, tx, source); err != nil {
				return err
			}
			st := s.WithTx(tx)
			if source != SearchMany {
				if _, err := st.db.ExecContext(ctx, `UPDATE keep_walks SET rests_until=0,rests_why='' WHERE source=? AND ended_at=0`, source); err != nil {
					return err
				}
				continue
			}
			now, err := st.DatabaseTime(ctx)
			if err := cmp.Or(err, st.walkWaitsOver(ctx, source, now)); err != nil {
				return err
			}
		}
		return s.notify(ctx, tx)
	})
	if err == nil {
		s.wake(ctx)
	}
	return err
}

// addToWalk adds those of the titles that the list of source does not have, and says how
// many these are. With missing they are searched for only where they miss a copy. The caller
// has the list locked.
//
// One that the list has waits no longer, and is searched for whole if either asks for that. Its
// turn can have begun, or be about to, and has not seen then what it is added for: a version it
// got just now, or a better copy. So it is counted (asked), and a turn that did not begin with
// this number leaves the title another one, however it ends (takeOff). That one is only for what
// was added since: the turn that began has seen to the rest, for its jobs are written with that.
func (s *Store) addToWalk(ctx context.Context, source string, titles []WalkTitle, missing bool) (added int, err error) {
	there := map[WalkTitle]bool{} // one statement changes no row twice
	titles = slices.DeleteFunc(slices.Clone(titles), func(t WalkTitle) bool {
		twice := there[t]
		there[t] = true
		return twice
	})
	for part := range slices.Chunk(titles, 100) {
		args := make([]any, 0, 4*len(part))
		for _, t := range part {
			args = append(args, source, int64(t.Key), t.Season, store.BoolInt(missing))
		}
		if err := s.each(ctx, `INSERT INTO keep_walk_titles(source,title_key,season,missing) VALUES `+values(len(part), 4)+`
 ON CONFLICT(source,title_key,season) DO UPDATE SET asked=keep_walk_titles.asked+1,silent=0,
 missing=CASE WHEN keep_walk_titles.begun_at>0 AND keep_walk_titles.asked=keep_walk_titles.seen THEN excluded.missing ELSE keep_walk_titles.missing*excluded.missing END,
 due_at=CASE WHEN keep_walk_titles.due_at>1 THEN 1 ELSE keep_walk_titles.due_at END RETURNING asked`, func(rows *sql.Rows) error {
			var asked int
			err := rows.Scan(&asked)
			added += store.BoolInt(asked == 0)
			return err
		}, args...); err != nil {
			return 0, err
		}
	}
	return added, nil
}

// StopWalk ends the list of source. What is searched for already goes on to its end.
func (s Service) StopWalk(ctx context.Context, p Principal, source string) error {
	return s.changeWalk(ctx, p, source, func(st *Store, now time.Time) error {
		w, err := st.walk(ctx, source)
		if err != nil {
			return err
		}
		if _, err := st.db.ExecContext(ctx, `DELETE FROM keep_walk_titles WHERE source=?`, source); err != nil || !w.Ended.IsZero() {
			return err
		}
		w.Ended = now
		return st.putWalk(ctx, w)
	})
}

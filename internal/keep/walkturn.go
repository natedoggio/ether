package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Walks goes through the list of titles that people had searched for (Next). It is of one
// term of the leader, and used by the goroutine that works off the jobs.
type Walks struct {
	// Service begins the searches, on the leader's store.
	Service Service
	// Changed is Between.Changed. Without a list nothing is read until it says so.
	Changed func() bool
	// Better compares a release with the copy that a title has (resolver.CompareForKeep),
	// and Later returns what gives an NZB as it is written down (FoundPicks), nil while
	// none is kept. Without Better a season's search is for what misses alone.
	Better func(t *core.Title, profile string, held, candidate core.KeepCopy) (core.KeepComparison, error)
	Later  func() func(core.Release) (core.Release, bool)
	// NZBsKnown is Seasons.NZBsKnown.
	NZBsKnown func(context.Context) (bool, error)
	// Told tells the loop of the seasons that one of them has its turn (Season).
	Told func()

	read   bool // whether there is a list was looked up
	some   bool
	next   walkNext
	turn   walkTurn
	held   walkHeld
	failed map[int64]int // how often the turn of a title could not be begun
	pause  time.Time     // until when none begins (walkVain)

	vain         atomic.Int32              // turns in a row in which no source answered
	vainAt       atomic.Int64              // when the last of them ended (Walk.Turned)
	season       atomic.Pointer[walkTitle] // the season that has its turn (Season)
	seasonFailed map[int64]int             // failed, of its loop
}

// walkTurn is what the steps of the title at work have said in this term (Stepped).
type walkTurn struct {
	id     int64
	asked  bool                // a source answered one, or it did something without
	line   bool                // one stands in line for an account, and has asked nobody
	silent *core.SourceAnswers // of those that no source answered
	passed Passed

	upgrade bool // one was of a search for a better copy
}

// walkHeld is until when the title at work can hold up the others, waiting for its next
// step (walkHold).
type walkHeld struct {
	id    int64
	until time.Time
}

// walkNext is when the list goes on.
type walkNext struct {
	now bool
	at  time.Time // else, zero for a change
}

const (
	// walkWaiting is how many of its titles can wait for room or for a download of an NZB
	// before a list rests: more would only find what cannot be had yet.
	walkWaiting = 20
	// walkRest is when a list looks again that rests for that, walkRetry one after an
	// error.
	walkRest  = 10 * time.Minute
	walkRetry = time.Minute
	// walkVain is after how many turns in a row that no source answered a list pauses, for
	// walkPause. Each title finds out for itself what its sources say, since they can be
	// others than those of the one before. So this is what a long list costs: the leader is
	// free for most of the time, even if a turn takes it a tenth of a second, and 10,000
	// titles are gone through in about half an hour.
	walkVain  = 50
	walkPause = 10 * time.Second
	// walkHold is how long a title at work waits at most between its steps, all together,
	// whatever these say. That is for a host that is busy for a moment. After it the turn is
	// over.
	walkHold = time.Minute
	// walkLongest is how long a title waits at most for a source.
	walkLongest = 24 * time.Hour
	// walkSilent is how long a list goes on without an answer for any title, whatever they
	// wait for (Walk.silentAt).
	walkSilent = 7 * 24 * time.Hour
	// walkPasses is how many titles are passed over in one go.
	walkPasses = 50
	// walkTries is how often the turn of a title is tried to be begun. What cannot be read
	// of one title must not hold up the others for good.
	walkTries = 3
)

// walkSilences is how long a title waits at least after a turn in which no source answered,
// by how many such turns it had. After one more it is passed over.
var walkSilences = []time.Duration{30 * time.Minute, 6 * time.Hour}

// errWalkChanged: somebody took the title out of the list meanwhile, or added it again.
var errWalkChanged = errors.New("keep: the title is not in the list as it was read")

// says notes when the list began that says when its titles are searched for (putsOff), zero for
// none.
func (w *Walks) says(began time.Time) { w.Service.Store.changes.walks.Store(ms(began)) }

// More reports whether the list goes on at once, and else when, zero for a change or
// without a list.
func (w *Walks) More() (now bool, at time.Time) { return w.next.now, w.next.at }

// Next is the job of the title that has its turn, if it is due: one at a time. That is the
// job of the last one until it has asked, or that of the next one, which it begins.
// Titles that a Search would refuse are passed over. One that no source could be asked for
// waits by itself, and the others go on.
func (w *Walks) Next(ctx context.Context) (j Job, ok bool, err error) {
	if changed := w.Changed == nil || w.Changed(); changed {
		w.read = false
	}
	w.next = walkNext{}
	if w.says(time.Time{}); w.read && !w.some {
		return Job{}, false, nil
	}
	s := w.Service.Store
	defer func() {
		if err != nil && w.next == (walkNext{}) && !errors.Is(err, ErrNotLeader) && ctx.Err() == nil {
			if at, terr := s.DatabaseTime(ctx); terr == nil {
				w.next = walkNext{at: at.Add(walkRetry)}
			}
		}
	}()
	if known, err := s.applied(ctx, "keep", walkStep); err != nil || !known {
		return Job{}, false, err
	}
	list, err := s.walk(ctx, SearchMany)
	if none := errors.Is(err, ErrNotFound); none || err == nil && !list.Ended.IsZero() {
		w.read, w.some = true, false
		return Job{}, false, nil
	} else if err != nil {
		return Job{}, false, err
	}
	w.read, w.some = true, true
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return Job{}, false, err
	}
	if ms(list.Turned) != w.vainAt.Load() { // a source answered since, or a person changed the list or a source
		w.vain.Store(0)
		w.pause = time.Time{}
	}
	why, until, err := w.Service.walkRests(ctx, now)
	if err != nil {
		return Job{}, false, err
	}
	if why == "" {
		w.says(list.At)
	}
	begun, err := s.walkTitle(ctx, SearchMany, true)
	if err == nil && begun.Season != 0 {
		w.hand(begun)
		return Job{}, false, nil
	} else if err == nil {
		held := w.held
		if held.id != begun.id {
			held = walkHeld{begun.id, now.Add(walkHold)}
		}
		var over bool
		if j, over, w.next, err = s.walkJob(ctx, begun, now, held.until); err != nil || !over {
			if j.ID == 0 && !w.next.at.IsZero() {
				w.held = held
			}
			if j.ID != 0 && w.turn.id != begun.id {
				w.turn = walkTurn{id: begun.id}
			}
			return j, j.ID != 0, err
		}
		if err := w.overTurn(ctx, begun, now); err != nil {
			return Job{}, false, err
		}
		if why, until, err = w.Service.walkRests(ctx, now); err != nil { // its job can wait for room now
			return Job{}, false, err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return Job{}, false, err
	}
	if why != "" {
		w.says(time.Time{})
		w.next = walkNext{at: until}
		return Job{}, false, nil
	}
	if w.vain.Load() >= walkVain {
		w.vain.Store(0)
		w.pause = now.Add(walkPause)
	}
	for range walkPasses {
		t, err := s.walkTitle(ctx, SearchMany, false)
		if errors.Is(err, ErrNotFound) {
			return Job{}, false, w.end(ctx)
		} else if err != nil {
			return Job{}, false, err
		} else if t.due.After(now) {
			w.next = walkNext{at: t.due}
			return Job{}, false, nil
		}
		if w.pause.After(now) {
			w.next = walkNext{at: w.pause}
			return Job{}, false, nil
		}
		j, err := w.begin(ctx, t, list, now)
		why, passes := passedFor(err)
		switch {
		case err == nil && t.Season != 0:
			w.hand(t)
			return Job{}, false, nil
		case err == nil:
			w.next, w.turn, w.held = walkNext{now: true}, walkTurn{id: t.id}, walkHeld{}
			return j, true, nil
		case errors.Is(err, errWalkChanged):
			continue
		case !passes:
			written, err := s.failedTurn(ctx, &w.failed, t, err)
			if written {
				w.next = walkNext{now: true}
			}
			return Job{}, false, err
		}
		if err := s.endTurn(ctx, t, walkEnd{passed: why}); err != nil {
			return Job{}, false, err
		}
	}
	w.next = walkNext{now: true}
	return Job{}, false, nil
}

// putsOffSQL is whether the list that began then still goes on, and when the turn of a title
// began that is in it. putsOffSeasonSQL is whether the season of an episode is in it, or had
// its search since then.
const (
	putsOffSQL = `SELECT EXISTS(SELECT 1 FROM keep_walks WHERE source=? AND created_at=? AND ended_at=0),
 (SELECT begun_at FROM keep_walk_titles WHERE source=? AND title_key=? AND season=0)`
	putsOffSeasonSQL = `SELECT EXISTS(SELECT 1 FROM keep_walk_titles WHERE source=? AND title_key=? AND season=?)
 OR EXISTS(SELECT 1 FROM keep_season_searches WHERE show_key=? AND season=? AND substr(search_id,1,5)='` + listBatch + `' AND started_at>=?)`
)

// PutsOff reports whether the job j, which is due, is to wait another day, and puts that
// down in it. The caller has the title locked, and st is its transaction.
func (w *Walks) PutsOff(ctx context.Context, st *Store, j *Job, now time.Time) (bool, error) {
	off, err := st.putsOff(ctx, *j)
	if off {
		j.RetryAt, j.WaitUntil, j.ResumeRelease = time.Time{}, now.Add(maxNoRelease), WithAgainAt(j.ResumeRelease, time.Time{})
	}
	return off, err
}

// putsOff is the one rule for whether a list of titles that are searched for has its own turn for j.
// While a list goes on it alone says when its titles are searched for: one that
// looked again by itself would use up the day of the sources for another that had no turn yet.
// So it is for a job that only waits for a release, of a title that is in line or that this
// list had searched for, but for a version that its turn heard nothing for beside another one
// (Unheard). What follows a download or has another release to try goes on. While
// the list rests for another reason than its sources, and after its end, all look by
// themselves.
func (s *Store) putsOff(ctx context.Context, j Job) (bool, error) {
	clock := fromMS(s.changes.walks.Load())
	if clock.IsZero() || j.Status != JobParked || j.Outcome != JobNoRelease || j.WaitUntil.IsZero() {
		return false, nil
	}
	var goesOn bool
	var begun sql.NullInt64
	if err := s.db.QueryRowContext(ctx, putsOffSQL, SearchMany, ms(clock), SearchMany, int64(j.TitleKey)).Scan(&goesOn, &begun); err != nil || !goesOn || begun.Int64 > 0 {
		return false, err // it was stopped, or it is its turn
	}
	its := begun.Valid || j.ofListSince(clock) && !j.asksOn()
	if !its && j.TitleKey.Kind() == core.KindEpisode && !j.TitleKey.Allocated() {
		show, season := int64(j.TitleKey.Parent().Parent()), j.TitleKey.Season()
		if err := s.db.QueryRowContext(ctx, putsOffSeasonSQL, SearchMany, show, season, show, season, ms(clock)).Scan(&its); err != nil {
			return false, err
		}
	}
	return its, nil
}

// WalkState is what a list does now.
type WalkState string

const (
	WalkRunning   WalkState = "running"
	WalkResting   WalkState = "resting"      // each title that is left waits for a source, or for a moment
	WalkRoom      WalkState = "room"         // walkWaiting of its titles wait for their turn or for room
	WalkAddsOff   WalkState = "adds_off"     // nothing takes adds
	WalkOlder     WalkState = "older_server" // a server of an older version is there
	WalkOff       WalkState = "off"          // Keep is switched off
	WalkSourceOff WalkState = "source_off"   // the one source it is for is
	WalkDayUsed   WalkState = "day_used"     // its share of the day of that is used up
	WalkNoAnswer  WalkState = "no_answer"    // that does not answer
	WalkFinished  WalkState = "finished"
)

// walkRests is the one rule for whether the list has no title begun now, whichever is next,
// why, and until when that is looked at again.
func (s Service) walkRests(ctx context.Context, now time.Time) (why WalkState, until time.Time, err error) {
	if s.WalksKnown != nil {
		if known, err := s.WalksKnown(ctx); err != nil || !known {
			return WalkOlder, now.Add(knownRetry), err
		}
	}
	if s.AddsOn != nil && !s.AddsOn() {
		return WalkAddsOff, now.Add(walkRest), nil
	}
	takes := false // some account takes a new title
	if s.Takes != nil {
		// A title that no account takes now is not searched for, but stands in line
		// (match.ready). With each one that is left the list would be over at once.
		until, usenet, err := s.Takes(ctx, now)
		if err != nil {
			return "", time.Time{}, err
		}
		if takes = until.IsZero(); !takes && !usenet {
			return WalkRoom, earliest(until, now.Add(walkRest)), nil
		}
	} else if s.Takers != nil {
		takers := s.Takers()
		full, err := s.Store.FullAccounts(ctx, takers, now)
		if err != nil {
			return "", time.Time{}, err
		}
		takes = len(takers) > 0 && NoRoom(takers, full).IsZero()
	}
	if waiting, err := s.Store.inTheWay(ctx, takes, now, walkWaiting, walkWaitingSQL); err != nil || waiting < walkWaiting {
		return "", time.Time{}, err
	}
	if s.ListShares != nil && !takes { // it saves requests, where a day has only so many
		if shares, err := s.ListShares(ctx); err != nil || len(shares) == 0 {
			return "", time.Time{}, err
		}
	}
	return WalkRoom, now.Add(walkRest), nil
}

// walkWaitingSQL are the titles of lists that wait for their turn to get what was found for
// them, or for room (inTheWay).
const walkWaitingSQL = `keep_jobs j WHERE j.due_at IS NOT NULL AND ` + ofListSQL + ` AND (j.status='queued' OR j.wait_account_fp<>'')`

type walkTitle struct {
	id     int64
	source string // of its list
	WalkTitle
	due     time.Time // when it can have its turn, zero for at once
	silent  int       // turns without an answer
	missing bool      // only in the versions that miss a copy
	whole   bool      // its turn was for a better copy too, and no source answered (silentTurn)
	asked   int       // what its turn began with, or would (addToWalk)
}

// walkNextSQL is written with an order that the index alone has: by the id the databases
// would go through the titles of all lists.
const (
	walkBegunSQL = `SELECT id,title_key,season,due_at,silent,missing,seen FROM keep_walk_titles WHERE source=? AND begun_at>0 LIMIT 1`
	walkNextSQL  = `SELECT id,title_key,season,due_at,silent,missing,asked FROM keep_walk_titles WHERE source=? AND begun_at<1 ORDER BY begun_at,due_at,id LIMIT 1`
)

// walkTitle is the title of the list whose turn has begun, or the one that is due first;
// ErrNotFound for none.
func (s *Store) walkTitle(ctx context.Context, source string, begun bool) (t walkTitle, err error) {
	q := walkBegunSQL
	if !begun {
		q = walkNextSQL
	}
	var due int64
	err = s.db.QueryRowContext(ctx, q, source).Scan(&t.id, &t.Key, &t.Season, &due, &t.silent, &t.missing, &t.asked)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	t.source, t.due = source, fromMS(due)
	return t, err
}

// walkJobsSQL are the active jobs of a title that a list made, one for each version.
const walkJobsSQL = `SELECT j.id,j.keep_id,j.revision,j.batch,j.status,j.due_at,j.wait_until,j.resume_release FROM keep_titles k JOIN keep_jobs j ON j.keep_id=k.id AND j.title_key=k.title_key
 WHERE k.title_key=? AND k.scope='title' AND j.status IN ('queued','running','waiting') ORDER BY j.id`

// walkJob is what the turn of t is at: a job of it that is due (j), one that is looked at
// again until held (next), or nothing any more (over). Another job took the place of one
// if a person had something else done with the title, and that is none of the list's.
func (s *Store) walkJob(ctx context.Context, t walkTitle, now, held time.Time) (j Job, over bool, next walkNext, err error) {
	over = true
	err = s.each(ctx, walkJobsSQL, func(rows *sql.Rows) error {
		var one Job
		var due sql.NullInt64
		var until int64
		if err := rows.Scan(&one.ID, &one.KeepID, &one.Revision, &one.Batch, &one.Status, &due, &until, &one.ResumeRelease); err != nil {
			return err
		}
		one.WaitUntil = fromMS(until)
		switch {
		case !one.OfList() || j.ID != 0:
		case due.Valid && due.Int64 <= ms(now):
			j, over, next = one, false, walkNext{now: true}
		case one.Status == JobRunning: // its lease ends it
			over = false
		case one.LooksAgain() && !one.WaitUntil.After(held):
			over, next = false, walkNext{at: earliest(next.at, one.WaitUntil)}
		}
		return nil
	}, int64(t.Key))
	return j, over && err == nil, next, err
}

// hand has the loop of the seasons do the turn of t.
func (w *Walks) hand(t walkTitle) {
	if w.season.CompareAndSwap(nil, &t) && w.Told != nil {
		w.Told()
	}
}

// begin begins the turn of t: its Search, or for a season only that it has its turn.
func (w *Walks) begin(ctx context.Context, t walkTitle, list Walk, now time.Time) (j Job, err error) {
	service, s := w.Service, w.Service.Store
	var ask searchAsk
	if t.Season == 0 {
		if ask, err = service.askSearch(ctx, t.Key); err != nil {
			return Job{}, err
		}
		ask.list, ask.missing, ask.since = true, t.missing, list.At
	}
	err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockWalk(ctx, tx, t.source); err != nil {
			return err
		}
		n, err := changedRows(tx.ExecContext(ctx, `UPDATE keep_walk_titles SET begun_at=?,seen=asked WHERE id=? AND begun_at=0 AND asked=?`, ms(now), t.id, t.asked))
		if err != nil || n == 0 {
			return errors.Join(err, errWalkChanged)
		}
		if t.Season != 0 {
			return nil
		}
		if j, err = service.actIn(ctx, tx, t.Key, ActionSearch, ask, list.By); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err != nil {
		return Job{}, err
	}
	if t.Season == 0 {
		s.wake(ctx)
	}
	return j, nil
}

// changeTurn runs the leader's change of the list of source and of a title of it in one
// transaction, under the lock of the list. change begins with whether the title is still
// there: a list can be stopped, and another begun, in the middle of a turn.
func (s *Store) changeTurn(ctx context.Context, source string, change func(st *Store, list *Walk) error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockWalk(ctx, tx, source); err != nil {
			return err
		}
		st := s.WithTx(tx)
		list, err := st.walk(ctx, source)
		if errors.Is(err, ErrNotFound) || err == nil && !list.Ended.IsZero() {
			return nil // it was stopped
		}
		if err == nil {
			err = change(st, &list)
		}
		if err == nil {
			err = st.putWalk(ctx, list)
		}
		return err
	})
}

// walkEnd is how the turn of a title ended: it was passed over, or searched for, and began
// says that something came of that. each are episodes of a season that go on one by one,
// after the others: beside its search, or instead of it if instead is set.
type walkEnd struct {
	passed  Passed
	began   bool
	each    []core.RatingKey
	instead bool
	heard   bool // a source answered one of its versions: each of the others asks by itself
}

// endTurn takes t off the list, or leaves it there for another turn (addToWalk).
func (s *Store) endTurn(ctx context.Context, t walkTitle, end walkEnd) error {
	return s.changeTurn(ctx, t.source, func(st *Store, list *Walk) error { return st.takeOff(ctx, list, t, end) })
}

func (s *Store) takeOff(ctx context.Context, list *Walk, t walkTitle, end walkEnd) error {
	n, err := changedRows(s.db.ExecContext(ctx, `DELETE FROM keep_walk_titles WHERE id=? AND asked=?`, t.id, t.asked))
	if err == nil && n == 0 {
		n, err = changedRows(s.db.ExecContext(ctx, `UPDATE keep_walk_titles SET begun_at=0,due_at=1,silent=0 WHERE id=?`, t.id))
		list.Total += int(n)
	}
	if err != nil || n == 0 {
		return err
	}
	if end.heard {
		if err := s.askOn(ctx, t.Key); err != nil {
			return err
		}
	}
	titles := make([]WalkTitle, len(end.each))
	for i, key := range end.each {
		titles[i].Key = key
	}
	added, err := s.addToWalk(ctx, t.source, titles, false)
	list.Total += added
	switch {
	case err != nil:
	case end.instead:
		list.Total--
	case end.passed != "":
		list.pass(end.passed, 1)
	default:
		if list.Searched++; end.began {
			list.Began++
		}
		list.Silent = 0
		list.Turned, err = s.DatabaseTime(ctx)
	}
	return err
}

// unheardSQL are the jobs of a title that keep a question which no source answered, and askOnSQL
// has one of them wait to ask it.
const (
	unheardSQL = `SELECT ` + jobColumns + ` FROM keep_jobs WHERE keep_id IN (SELECT id FROM keep_titles WHERE title_key=? AND scope='title')
 AND status='waiting' AND park='' AND resume_release LIKE '%"unheard"%' ORDER BY id`
	askOnSQL = `UPDATE keep_jobs SET wait_until=?,retry_at=0,due_at=?,revision=revision+1,updated_at=? WHERE id=? AND revision=?`
)

// askOn has those of the title that a list made go on by themselves (Unheard).
func (s *Store) askOn(ctx context.Context, title core.RatingKey) error {
	jobs, err := s.jobs(ctx, unheardSQL, int64(title))
	if err != nil || len(jobs) == 0 {
		return err
	}
	now, err := s.DatabaseTime(ctx)
	for _, j := range jobs {
		if at := ms(j.Unheard().At); err == nil && at != 0 && j.OfList() && !j.asksOn() {
			_, err = s.db.ExecContext(ctx, askOnSQL, at, at, ms(now), j.ID, j.Revision)
		}
	}
	return err
}

// walkBeganSQL reports whether the last job of a title that this list made got it a copy, or
// has a download under way. What a list before it began is not this one's.
const walkBeganSQL = `SELECT EXISTS(SELECT 1 FROM keep_titles k JOIN keep_jobs j ON j.id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=k.id AND title_key=k.title_key)
 WHERE k.title_key=? AND k.scope='title' AND (j.status='done' OR j.status IN ('queued','running','waiting') AND j.outcome='downloading') AND ` + ofListSQL + `
 AND j.created_at>=(SELECT w.created_at FROM keep_walks w WHERE w.source=?))`

// endWalk ends the list of source, which has no title left.
func (s *Store) endWalk(ctx context.Context, source string) error {
	return s.changeTurn(ctx, source, func(st *Store, list *Walk) error {
		if _, err := st.walkTitle(ctx, source, false); !errors.Is(err, ErrNotFound) {
			return err // one came meanwhile
		}
		now, err := st.DatabaseTime(ctx)
		list.Ended = now
		return err
	})
}

func (w *Walks) end(ctx context.Context) error {
	err := w.Service.Store.endWalk(ctx, SearchMany)
	if err == nil {
		w.read, w.next = false, walkNext{now: true} // or one came
		w.says(time.Time{})
	}
	return err
}

// backTurn puts t back, as it is, to have its turn at until, or a moment after now. One that
// was added again meanwhile waits for nothing.
func (s *Store) backTurn(ctx context.Context, t walkTitle, now, until time.Time) error {
	return s.changeTurn(ctx, t.source, func(st *Store, _ *Walk) error { return st.putBack(ctx, t, now, until) })
}

// putBack is backTurn in a change of the list. What nobody answered is still asked for (whole),
// also if something was added meanwhile, whose turn would be for that alone (addToWalk).
func (s *Store) putBack(ctx context.Context, t walkTitle, now, until time.Time) error {
	until = turnAt(until, now)
	_, err := s.db.ExecContext(ctx, `UPDATE keep_walk_titles SET begun_at=0,due_at=CASE WHEN asked=? THEN CAST(? AS BIGINT) ELSE 1 END,silent=CASE WHEN asked=? THEN ? ELSE 0 END,missing=missing*? WHERE id=?`, t.asked, ms(until), t.asked, t.silent, store.BoolInt(!t.whole), t.id)
	return err
}

// turnAt is until, but a moment after now at the least and walkLongest at the most.
func turnAt(until, now time.Time) time.Time {
	if least := now.Add(walkRetry); until.Before(least) {
		return least
	} else if last := now.Add(walkLongest); until.After(last) {
		return last
	}
	return until
}

// silentUntil is the one rule for when a question is asked again that no source answered, which
// a says, after so many silent turns: when a source can be asked that it only waited for, however
// often, else after walkSilences, or it is over. more is how many silent turns there are now.
func silentUntil(a *core.SourceAnswers, silent int, now time.Time) (until time.Time, more int, over bool) {
	unasked, _, _ := a.Unasked()
	until, near := a.Again()
	switch waits := a.Waits(); {
	case near && unasked:
		return until, silent, false
	case !waits.IsZero():
		return waits, silent, false
	case silent >= len(walkSilences):
		return time.Time{}, silent, true
	}
	return latest(until, now.Add(walkSilences[silent])), silent + 1, false
}

// vainUpgradeSQL deletes the upgrade that the turn of a title made and that tried nothing, also one
// that would ask again by itself (Unheard).
const vainUpgradeSQL = `DELETE FROM keep_jobs WHERE keep_id IN (SELECT id FROM keep_titles WHERE title_key=? AND scope='title')
 AND kind='upgrade' AND (status='failed' OR status='waiting' AND resume_release LIKE '%"unheard"%') AND adds=0 AND tried=0 AND attempts='[]' AND substr(batch,1,5)='` + listBatch + `' AND created_at>=(SELECT begun_at FROM keep_walk_titles WHERE id=? AND begun_at>0)`

// silentTurn ends a turn of t in which no source answered, which a says. upgrade says that
// it was a search for a better copy too: nothing came of that, and its job goes, as there
// would be one for each such turn. It is the one rule for films, episodes and seasons:
//   - What nobody can ever be asked for is passed over.
//   - Where only Keep's share of a source's day is spent, a source said when it can be asked
//     again, or one is busy, the title waits for that, however often.
//   - Else a source was asked in vain, or is not asked after it failed. The title is tried
//     again, and passed over after len(walkSilences) more such turns.
//   - After walkSilent without an answer for any title of the list, all that are left are
//     passed over. So it ends, however long it is and whatever becomes of its sources.
//
// Where all of a list is for one source it is the list that waits (restList).
func (s *Store) silentTurn(ctx context.Context, t walkTitle, a *core.SourceAnswers, upgrade bool, now time.Time) error {
	unasked, held, _ := a.Unasked()
	return s.changeTurn(ctx, t.source, func(st *Store, list *Walk) error {
		var there bool
		if err := st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_walk_titles WHERE id=?)`, t.id).Scan(&there); err != nil || !there {
			return err
		}
		if t.whole = upgrade; upgrade {
			if _, err := st.db.ExecContext(ctx, vainUpgradeSQL, int64(t.Key), t.id); err != nil {
				return err
			}
		}
		if unasked && !held {
			return st.takeOff(ctx, list, t, walkEnd{passed: PassedNoSource})
		}
		if t.source != SearchMany {
			return st.restList(ctx, list, t, a, now)
		}
		list.Silent, list.Turned = list.silentAt(now), now
		if list.Silent >= walkSilent {
			return st.passRest(ctx, list, PassedSilent, now)
		}
		until, silent, over := silentUntil(a, t.silent, now)
		if over {
			return st.takeOff(ctx, list, t, walkEnd{passed: PassedSilent})
		}
		t.silent = silent
		return st.putBack(ctx, t, now, until)
	})
}

// restList has a list at one source rest, for that gave no answer for t: the others would
// hear the same. This is the one rule for how long, and it is written down, so a restart
// knows it:
//   - Where Keep's share of the source's day is spent, or it is busy, the list waits for that,
//     however often. That is no silence.
//   - Else it waits as long as the source has been silent, or as that says itself, and has
//     another title then. After walkSilent it ends.
//
// What the source says of itself is nothing of t. If it only failed for t, while it answered
// for others, that counts at t, and the third time t is passed over. The list rests then too:
// the source may be away from now on, and the next ones shall not go for that. The last one of
// a list has no others that could tell.
func (s *Store) restList(ctx context.Context, list *Walk, t walkTitle, a *core.SourceAnswers, now time.Time) error {
	unasked, _, until := a.Unasked()
	_, near := a.Again()
	if a.ShareSpent() {
		list.rest(WalkDayUsed, a.Waits(), now)
		list.Turned = list.Rests
		return nil
	} else if near && unasked {
		list.rest(WalkResting, until, now)
		list.Turned = list.Rests
		return nil
	}
	if !unasked && until.IsZero() && (list.Silent == 0 || t.silent == len(walkSilences) && list.Left() == 1) {
		if t.silent++; t.silent > len(walkSilences) {
			if err := s.takeOff(ctx, list, t, walkEnd{passed: PassedSilent}); err != nil || list.Left() == 0 {
				return err
			}
		}
	}
	silent := list.goesUnanswered(now)
	if silent >= walkSilent {
		return s.passRest(ctx, list, PassedSilent, now)
	}
	if waits := a.Waits(); !waits.IsZero() {
		until = waits
	} else {
		until = latest(until, now.Add(min(max(silent.Truncate(time.Second), walkSilences[0]), walkSilences[1])))
	}
	list.rest(WalkNoAnswer, until, now)
	return s.putBack(ctx, t, now, now)
}

// restUnheard has the list of source rest, for this server does not know the source yet, or
// cannot read what it is. It hears of that by itself, and SourcesEdited ends the rest; one
// that it never hears of is a silent one. next is until when, zero if the list is over.
func (s *Store) restUnheard(ctx context.Context, source string, now time.Time) (next time.Time, err error) {
	err = s.changeTurn(ctx, source, func(st *Store, list *Walk) error {
		silent := list.goesUnanswered(now)
		if silent >= walkSilent {
			return st.passRest(ctx, list, PassedSilent, now)
		}
		list.rest(WalkResting, now.Add(min(silent.Truncate(time.Second), walkRest)), now)
		next = list.Rests
		return nil
	})
	return next, err
}

// passRest passes over all that is left of the list, which ends with that.
func (s *Store) passRest(ctx context.Context, list *Walk, why Passed, now time.Time) error {
	n, err := changedRows(s.db.ExecContext(ctx, `DELETE FROM keep_walk_titles WHERE source=?`, list.Source))
	list.pass(why, int(n))
	list.Ended = now
	return err
}

// silentTurn is Store.silentTurn for the list of what people chose, and counts for its pause.
func (w *Walks) silentTurn(ctx context.Context, t walkTitle, a *core.SourceAnswers, upgrade bool, now time.Time) error {
	w.vain.Add(1)
	w.vainAt.Store(ms(now))
	return w.Service.Store.silentTurn(ctx, t, a, upgrade, now)
}

// failedTurn ends a turn of t that an error of Ether's own cut off: it is tried again in a
// moment, and passed over in the end. tries counts that for this term. written is false if
// that could not be written down either.
func (s *Store) failedTurn(ctx context.Context, tries *map[int64]int, t walkTitle, err error) (written bool, _ error) {
	if errors.Is(err, ErrNotLeader) || ctx.Err() != nil {
		return false, err
	}
	now, werr := s.DatabaseTime(ctx)
	if *tries == nil {
		*tries = map[int64]int{}
	}
	if (*tries)[t.id]++; werr != nil {
	} else if (*tries)[t.id] < walkTries {
		werr = s.backTurn(ctx, t, now, time.Time{})
	} else if werr = s.endTurn(ctx, t, walkEnd{passed: PassedFailed}); werr == nil {
		delete(*tries, t.id)
	}
	return werr == nil, errors.Join(err, werr)
}

// Vain reports whether the turn of the title at work, which has had its steps, was in vain:
// no source answered. It took next to nothing then, and the next title can have its turn.
func (w *Walks) Vain() bool { return w.turn.silent != nil && !w.turn.asked }

// Stepped hears what a step of the title at work came to, one of the job j: what a records of
// the sources, whether it did something for the title, and else why it asked nobody: for one
// that stands in line for an account that is PassedLine.
func (w *Walks) Stepped(j Job, a *core.SourceAnswers, did bool, unasked Passed) {
	w.turn.upgrade = w.turn.upgrade || j.Kind == JobUpgrade
	switch {
	case did || a.Answered():
		w.turn.asked = true
	case !a.Noted() && unasked == PassedLine:
		w.turn.line = true
	case !a.Noted():
		w.turn.passed = unasked
	case w.turn.silent == nil:
		w.turn.silent = a
	default: // of another version
		all, sum := core.WithSourceAnswers(context.Background())
		core.NoteSourceAnswers(all, w.turn.silent)
		core.NoteSourceAnswers(all, a)
		w.turn.silent = sum
	}
}

// overTurn ends the turn of the film or episode t, whose jobs have had their steps. In
// several versions it was searched for if one was, and else waits for an account if one does: it
// is searched for once it is its turn there, whatever becomes of the list. If no step of it was in this term, a
// server stopped meanwhile: unless something came of it, it has its turn again. One that
// nobody was asked for is passed over, and not counted as searched for.
func (w *Walks) overTurn(ctx context.Context, t walkTitle, now time.Time) error {
	s := w.Service.Store
	end := walkEnd{}
	if err := s.db.QueryRowContext(ctx, walkBeganSQL, int64(t.Key), t.source).Scan(&end.began); err != nil {
		return err
	}
	switch turn := w.turn; {
	case end.began || turn.id == t.id && turn.asked:
		w.vain.Store(0)
		end.heard = true
	case turn.id != t.id:
		return s.backTurn(ctx, t, now, time.Time{})
	case turn.silent != nil:
		return w.silentTurn(ctx, t, turn.silent, turn.upgrade, now)
	case turn.line:
		w.vain.Store(0)
		end.passed = PassedLine
	default:
		why, err := w.Service.unaskedFor(ctx, t.Key)
		if err != nil {
			return err
		}
		// If there was no step at all, a person had something else done with it.
		end.passed = cmp.Or(why, turn.passed, PassedBusy)
	}
	return s.endTurn(ctx, t, end)
}

// unaskedFor is why nobody can be asked for the title at key, in any of its versions: it is
// not kept any more, or the settings leave nobody. It is empty if somebody can.
func (s Service) unaskedFor(ctx context.Context, key core.RatingKey) (Passed, error) {
	why := PassedUnwanted // unless one is found
	err := s.Store.each(ctx, `SELECT slot,profile FROM keep_titles WHERE title_key=? AND scope='title' AND has_version=1`, func(rows *sql.Rows) error {
		var slot, profile string
		err := rows.Scan(&slot, &profile)
		if s.NoSources == nil || !s.NoSources(core.KeepAskerFor(slot, profile)) {
			why = ""
		} else if why != "" {
			why = PassedNoSource
		}
		return err
	}, int64(key))
	return why, err
}

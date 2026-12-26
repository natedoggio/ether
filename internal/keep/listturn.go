package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Lists has the lists keep what is on them, one piece at a time (Next). It is of
// one term of the leader, and used by one goroutine. Each piece is one
// transaction, so an import that is cut off anywhere goes on where it was.
//
// A list of any length is one import, and its titles become keeps a few at a
// time, the first ones first: when the work for those before is mostly done.
// Whoever has no list pays one look at an empty table.
type Lists struct {
	Store *Store // the leader's (AsLeader)
	// Read is what a list has by what Ether has stored. It asks nobody.
	Read func(ctx context.Context, source string) (ListReading, error)
	// Profile is Service.ProfileFor.
	Profile ProfileFor
	// InVersions is Service.InVersions; optional.
	InVersions func(context.Context, Keep, List) Keep
	// Waits is Service.ListsWait, asked once a turn; optional.
	Waits func(context.Context) ([]int64, error)
	// AddsOn reports whether some account takes an add, or there is Usenet. While none does, nothing
	// new is kept: it would only be searched for.
	AddsOn func() bool
	// Takes is WhoTakes for the next title, nil for nobody knows.
	Takes WhoTakes
	// Known reports whether every live server knows ShowStep. While one does not,
	// nothing is done.
	Known func(context.Context) (bool, error)
	// MaySee is Service.MaySee, for the watchlists that ask (asks).
	MaySee func(ctx context.Context, viewer int64, key core.RatingKey) (bool, error)
	// Active reports whether a viewer is switched on, nil for all: the watchlist of one who
	// is not asks for nothing meanwhile.
	Active func(ctx context.Context, viewer int64) (bool, error)
	// ViewerOf is Service.ViewerOf.
	ViewerOf func(source string) int64

	filling filling
	quiet   bool // Quiet
	asked   bool // the last turn began with the watchlists that ask
}

const (
	// listAhead is how much work for lists is made at most, and listMostlyDone how
	// little of it is left when more is, so that a list of any length does not fill the
	// table of jobs. A film is one and a show is one, whatever number of its seasons wait:
	// they take turns with those of the others (inLine).
	listAhead      = 20
	listMostlyDone = 5
	// listRows is how many jobs are read for that at first: a title has one for each of its
	// versions, and there may be any number of these (openWork).
	listRows = 8 * listAhead
	// listTitleRetry is when a title is tried again that the catalogue does not
	// know, listProfileRetry when a list goes on for which there is no profile, and
	// listErrorRetry when one, or a title, that could not be read or written.
	listTitleRetry   = 24 * time.Hour
	listProfileRetry = time.Hour
	listErrorRetry   = 10 * time.Minute
	// listWaitsRetry is when it is asked again whether an older server is still there that
	// lists wait for (Waits).
	listWaitsRetry = time.Minute
)

// Next does one piece of work, if there is any: it sees to a title that has left its
// list, reads a list whose time has come, or keeps a title that waits, and in turns with
// that it does the same for watchlists that ask (asks). did says that there may be more,
// also beside an error, which is told of and holds up nothing else. Else wait is how long
// until the next piece is due, zero for a change or for the end of other work.
func (l *Lists) Next(ctx context.Context) (did bool, wait time.Duration, err error) {
	l.quiet = false
	turns := []func(context.Context) (bool, time.Duration, error){l.asks, func(ctx context.Context) (bool, time.Duration, error) { return l.next(ctx, true) }}
	if l.asked = !l.asked; !l.asked {
		slices.Reverse(turns)
	}
	for _, turn := range turns {
		did, due, err := turn(ctx)
		if did || err != nil {
			return did, due, err
		}
		if wait == 0 || due > 0 && due < wait {
			wait = due
		}
	}
	return false, wait, nil
}

// Depart is Next for the titles that have left their lists alone. They come before
// all else that is done for lists: until then nothing begins for a title that only
// lists want (Departures).
func (l *Lists) Depart(ctx context.Context) (did bool, wait time.Duration, err error) {
	l.quiet = false
	return l.next(ctx, false)
}

// Quiet reports whether the last piece was a reading that gave no title another state,
// of which nobody has to hear.
func (l *Lists) Quiet() bool { return l.quiet }

func (l *Lists) next(ctx context.Context, all bool) (did bool, wait time.Duration, err error) {
	s := l.Store
	if err := s.listsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return false, 0, err
	}
	var some bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_lists)`).Scan(&some); err != nil || !some {
		return false, 0, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, 0, err
	}
	piece, next, err := s.nextListPiece(ctx, now, l.room, l.Waits, all)
	if err != nil {
		return false, 0, err
	}
	if piece == nil {
		if !next.IsZero() {
			wait = max(next.Sub(now), time.Millisecond)
		}
		return false, wait, nil
	}
	if l.Known != nil {
		if known, err := l.Known(ctx); err != nil || !known {
			return false, listErrorRetry, err
		}
	}
	switch {
	case piece.title == 0:
		var in ListReading
		if in, err = l.Read(ctx, piece.list.Source); err == nil {
			var changes bool
			changes, err = s.ReadList(ctx, piece.list, in)
			l.quiet = err == nil && !changes
		} else if errors.Is(err, ErrListGone) {
			err = s.endList(ctx, piece.list)
		}
	case piece.state == ListLeaving:
		err = s.listLeaves(ctx, *piece)
	default:
		k := Keep{TitleKey: piece.title, Scope: scopeOf(piece.title), Slot: AutoSlot}
		if k.Profile, err = (Service{ProfileFor: l.Profile}).profile(ctx, Principal{ID: piece.list.By}, piece.title); err == nil {
			if l.InVersions != nil {
				k = l.InVersions(ctx, k, piece.list)
			}
			var viewer int64
			if l.ViewerOf != nil {
				viewer = l.ViewerOf(piece.list.Source)
			}
			err = s.keepListed(ctx, *piece, k, viewer)
		}
	}
	switch {
	case err == nil, errors.Is(err, errListMoved):
		return true, 0, nil
	case ctx.Err() != nil || errors.Is(err, ErrNotLeader):
		return false, 0, err
	case errors.Is(err, ErrOlderServer): // it came since the choice, and from the next turn on its list waits
		return false, listWaitsRetry, nil
	}
	later := s.putOffListed(ctx, *piece, err)
	return later == nil, 0, errors.Join(err, later)
}

// endList switches a list off whose source is gone, as a person would.
func (s *Store) endList(ctx context.Context, l List) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		now, err := st.lockListAt(ctx, l)
		if err != nil {
			return err
		}
		st.tellList()
		return st.switchOff(ctx, now)
	})
}

// listPiece is what is done next: a list to be read, or one title of it. list is as
// it was when the piece was chosen, and nothing of the piece is written once a
// person has chosen something else (lockListAt).
type listPiece struct {
	list  List
	title core.RatingKey
	state ListState
}

const (
	dueListSQL      = `SELECT id FROM keep_lists WHERE look_at IS NOT NULL AND look_at<=? ORDER BY look_at,id LIMIT 1`
	leavingTitleSQL = `SELECT list_id,title_key FROM keep_list_titles WHERE state='leaving' AND after_at<=? ORDER BY list_id,title_key LIMIT 1`
	// One that waits does so for the time its list rests, too.
	ofListsSQL = `SELECT t.list_id,t.title_key FROM keep_list_titles t WHERE t.state='waiting' AND t.after_at<=?
 AND NOT EXISTS(SELECT 1 FROM keep_lists x WHERE x.id=t.list_id AND x.rest_until>?)`
	firstWaitingSQL = ` ORDER BY t.place,t.list_id LIMIT 1`
	waitingTitleSQL = ofListsSQL + firstWaitingSQL
	nextListSQL     = `SELECT look_at,rest_until FROM keep_lists WHERE look_at IS NOT NULL OR rest_until>0`
	nextAfterSQL    = `SELECT after_at FROM keep_list_titles WHERE after_at>0 AND after_at>? ORDER BY after_at LIMIT 1`
)

// Departures reports whether titles that have left their lists are to be seen to
// now. While there are, nothing begins for a title that only lists want: it can be
// one of them. What is at work already ends the step it is in. One that failed is
// put off and holds up nothing.
func (s *Store) Departures(ctx context.Context) (due bool, err error) {
	if ok, err := s.applied(ctx, "keep", listStep); err != nil || !ok {
		return false, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, err
	}
	return due, s.db.QueryRowContext(ctx, `SELECT EXISTS(`+leavingTitleSQL+`)`, ms(now)).Scan(&due)
}

// nextListPiece is the next piece of work, or when there is one again. room is
// asked only for a title that waits, and waits, which may be nil, says which lists keep
// nothing just now. Without all it is a title that is leaving, or
// nothing.
func (s *Store) nextListPiece(ctx context.Context, now time.Time, room func(context.Context, time.Time) (bool, time.Time, error), waits func(context.Context) ([]int64, error), all bool) (*listPiece, time.Time, error) {
	of := func(id int64, title core.RatingKey, state ListState) (*listPiece, time.Time, error) {
		l, err := scanList(s.db.QueryRowContext(ctx, `SELECT `+listColumns+` FROM keep_lists WHERE id=?`, id))
		return &listPiece{list: l, title: title, state: state}, time.Time{}, err
	}
	var id int64
	var title core.RatingKey
	var next time.Time
	err := s.db.QueryRowContext(ctx, leavingTitleSQL, ms(now)).Scan(&id, &title)
	if err == nil {
		return of(id, title, ListLeaving)
	}
	if !all && errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		if err = s.db.QueryRowContext(ctx, dueListSQL, ms(now)).Scan(&id); err == nil {
			return of(id, 0, "")
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		query, args := waitingTitleSQL, []any{ms(now), ms(now)}
		if waits != nil {
			lists, err := waits(ctx)
			if err != nil {
				return nil, time.Time{}, err
			}
			if len(lists) > 0 {
				query, args = ofListsSQL+` AND t.list_id NOT IN (`+marks(len(lists))+`)`+firstWaitingSQL, append(args, anys(lists)...)
				next = now.Add(listWaitsRetry)
			}
		}
		if err = s.db.QueryRowContext(ctx, query, args...).Scan(&id, &title); err == nil {
			ok, from, err := room(ctx, now)
			if err != nil {
				return nil, time.Time{}, err
			} else if ok {
				return of(id, title, ListWaiting)
			}
			next = earliest(next, from)
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, err
	}
	if err := s.each(ctx, nextListSQL, func(rows *sql.Rows) error {
		var look sql.NullInt64
		var rest int64
		err := rows.Scan(&look, &rest)
		for _, at := range []int64{look.Int64, rest} {
			if at > ms(now) {
				next = earliest(next, fromMS(at))
			}
		}
		return err
	}); err != nil {
		return nil, time.Time{}, err
	}
	var after int64
	if err := s.db.QueryRowContext(ctx, nextAfterSQL, ms(now)).Scan(&after); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, err
	}
	return nil, earliest(next, fromMS(after)), nil
}

// room reports whether another title may be kept now, and from when if no account takes one.
func (l *Lists) room(ctx context.Context, now time.Time) (bool, time.Time, error) {
	return roomFor(ctx, l.AddsOn, l.Takes, &l.filling, l.Store.listWork, now)
}

// WhoTakes is until when no account takes an add of a title that was not searched for yet, zero
// if one does now, and whether Usenet may have the title anyway (match.Sources.Takes).
type WhoTakes func(ctx context.Context, now time.Time) (until time.Time, usenet bool, err error)

func roomFor(ctx context.Context, on func() bool, takes WhoTakes, f *filling, count func(context.Context, bool, time.Time) (int, error), now time.Time) (bool, time.Time, error) {
	if on != nil && !on() {
		return false, time.Time{}, nil
	}
	var until time.Time
	if takes != nil {
		var usenet bool
		var err error
		if until, usenet, err = takes(ctx, now); err != nil || !until.IsZero() && !usenet {
			return false, until, err
		}
	}
	work, err := count(ctx, until.IsZero(), now)
	if err == nil && f.room(work) {
		return true, time.Time{}, nil
	}
	return false, until, err
}

// filling reports that the work before was mostly done: more is added up to listAhead.
type filling bool

func (f *filling) room(work int) bool {
	switch {
	case work >= listAhead:
		*f = false
	case work < listMostlyDone:
		*f = true
	}
	return bool(*f)
}

// The work that is under way for lists, each count up to a limit: jobs that are
// due, or tried again within the hour because something failed or was in the way,
// those that wait for an account while none takes anything (listJobsWaitSQL), and shows
// only lists want: those that are to be looked at, or have seasons that wait for their turn
// to be searched or to get a release (inLine), or are to be looked at, as a show's pass
// leaves them. A title that is not out, has no release or is downloading is not work, nor
// is a season that waits for anything else or that could not be looked at (putOff).
const listJobsDueSQL = `keep_jobs j WHERE ` + rankLists + `due_at IS NOT NULL AND due_at<=? AND (due_at<=? OR outcome IN ('waiting','waited-too-long'))`

// listShowsSQL are the shows at work: those to be looked at, and those with seasons that
// are, or are in line, each of its own index. A season in line has no time.
var listShowsSQL = func() (shows [3]string) {
	for i, which := range []string{`look_at IS NOT NULL AND look_at<=?`, `waits='` + SeasonWaitsLead + `'`, `waits='` + SeasonWaitsSearch + `'`} {
		shows[i] = `SELECT DISTINCT show_key FROM keep_seasons WHERE ` + which + ` AND ` + seasonRankSQL + `=1 LIMIT ?`
	}
	return shows
}()

var (
	showRankSQL     = rankSQL("keep_titles.id")
	listShowsDueSQL = `SELECT title_key FROM keep_titles WHERE look_at IS NOT NULL AND look_at<=? AND ` + showRankSQL + `=1 LIMIT ?`
)

func listJobsWaitSQL(d store.Dialect) string {
	from := `keep_jobs j`
	if d == store.SQLite { // its statistics favour the jobs of the rank
		from += ` INDEXED BY keep_jobs_wait_account`
	}
	return from + ` WHERE ` + rankLists + `wait_account_fp<>'' AND status='waiting' AND due_at>?`
}

// While an account takes a new title (takes), what waits for one is no work, but for the titles
// in line that need an add as it does: those are before it (listLineSQL). A download, or an add of
// what another account said no to, does not hold it up.
const (
	aheadSQL    = ` AND NOT (j.wait_account_fp<>'' AND j.outcome IN ('waiting','waited-too-long') AND j.due_at>?)`
	listLineSQL = `keep_jobs WHERE rank=1 AND ` + lineSQL + ` AND wait_need='` + NeedAdd + `' AND wait_skip=''`
)

// showsInto adds to titles the shows of episodes whose keys do not say it, as the catalogue has
// them. One that it does not know stands for itself.
func (s *Store) showsInto(ctx context.Context, episodes []core.RatingKey, titles map[core.RatingKey]bool) error {
	for part := range store.Chunks(episodes, 200) {
		shows := map[core.RatingKey]core.RatingKey{}
		if err := s.each(ctx, `SELECT key,show_key FROM catalog_titles WHERE key IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var key, show core.RatingKey
			err := rows.Scan(&key, &show)
			shows[key] = show
			return err
		}, anys(part)...); err != nil {
			return err
		}
		for _, key := range part {
			titles[cmp.Or(shows[key], key)] = true
		}
	}
	return nil
}

func (s *Store) listWork(ctx context.Context, takes bool, now time.Time) (work int, err error) {
	return s.openWork(ctx, takes, now, func(count string) string { return count })
}

// allWork is listWork for whoever wants the titles.
func (s *Store) allWork(ctx context.Context, takes bool, now time.Time) (int, error) {
	return s.openWork(ctx, takes, now, ofAnyRank)
}

// ofAnyRank is a count of openWork for whoever wants the titles. Those in line keep a condition
// on the rank, for it is what their index begins with.
var ofAnyRank = strings.NewReplacer(`rank=1 AND `+lineSQL, `rank IN (0,1) AND `+lineSQL, `rank=1 AND `, ``, ` AND rank=1`, ``, ` AND `+seasonRankSQL+`=1`, ``, ` AND `+showRankSQL+`=1`, ``).Replace

// openWork counts the titles, each once in however many versions it waits, also if one is due and
// another waits for an account, and a show once with all of its seasons and episodes. Which show
// an episode is of is in the catalogue: the key says it only of one that TMDB has there. More rows
// are read while those that were are of too few titles.
func (s *Store) openWork(ctx context.Context, takes bool, now time.Time, of func(count string) string) (_ int, err error) {
	hence := ms(now.Add(time.Hour))
	titles := map[core.RatingKey]bool{}
	count := func(jobs string, args ...any) error {
		for limit := listRows; ; limit *= 8 {
			n, unsaid := 0, []core.RatingKey(nil)
			err := s.each(ctx, `SELECT title_key FROM `+of(jobs)+` LIMIT `+strconv.Itoa(limit), func(rows *sql.Rows) error {
				var title core.RatingKey
				err := rows.Scan(&title)
				if n++; title.Kind() == core.KindEpisode { // as its seasons count below
					if title.Allocated() {
						unsaid = append(unsaid, title)
						return err
					}
					title = core.ShowKey(title.TMDB())
				}
				titles[title] = true
				return err
			}, args...)
			if err == nil {
				err = s.showsInto(ctx, unsaid, titles)
			}
			if err != nil || n < limit || len(titles) >= listAhead {
				return err
			}
		}
	}
	if takes {
		if err = count(listJobsDueSQL+aheadSQL, hence, ms(now), ms(now)); err == nil {
			err = count(listLineSQL)
		}
	} else if err = count(listJobsDueSQL, hence, ms(now)); err == nil {
		err = count(listJobsWaitSQL(store.DialectOf(s.pool)), hence)
	}
	if err != nil {
		return 0, err
	}
	for _, q := range []struct {
		query string
		args  []any
	}{{listShowsDueSQL, []any{ms(now), listAhead}}, {listShowsSQL[0], []any{ms(now), listAhead}}, {listShowsSQL[1], []any{listAhead}}, {listShowsSQL[2], []any{listAhead}}} {
		query, err := s.ranked(ctx, of(q.query))
		if err != nil {
			return 0, err
		}
		if err := s.each(ctx, query, func(rows *sql.Rows) error {
			var show core.RatingKey
			err := rows.Scan(&show)
			titles[show] = true
			return err
		}, q.args...); err != nil {
			return 0, err
		}
	}
	return len(titles), nil
}

// listTitle has do work on the title of a piece, with its list locked, in a
// transaction of the leader that tells nobody to start: the leader itself goes on.
// errListMoved if the title or the list is not as it was when the piece was chosen.
func (s *Store) listTitle(ctx context.Context, p listPiece, do func(st *Store, l List, t titleOnList) (ListState, error)) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet = true
		l, err := st.lockListAt(ctx, p.list)
		if err != nil {
			return err
		}
		t := titleOnList{key: p.title}
		err = tx.QueryRowContext(ctx, `SELECT place,state,on_list,missed_at,missed FROM keep_list_titles WHERE list_id=? AND title_key=?`, l.ID, p.title).Scan(&t.place, &t.state, &t.on, &t.since, &t.times)
		if errors.Is(err, sql.ErrNoRows) || err == nil && t.state != p.state {
			return errListMoved
		}
		if err != nil {
			return err
		}
		if t.state, err = do(st, l, t); err != nil {
			return err
		}
		st.tellList()
		if t.state == "" {
			return st.writeListed(ctx, l.ID, nil, []core.RatingKey{t.key})
		}
		return st.writeListed(ctx, l.ID, []titleOnList{t}, nil)
	})
}

// keepListed keeps the title k, which waits. One that somebody wants already gets the list
// as another reason and keeps its profile. Of a show that a person wants no more is
// kept for it, and one that only lists want has what any of them does (together). One
// that rested goes on as if it were new. viewer is whose own list it is, 0 for none: what
// they asked for has its yes with it.
func (s *Store) keepListed(ctx context.Context, p listPiece, k Keep, viewer int64) error {
	return s.listTitle(ctx, p, func(st *Store, l List, _ titleOnList) (ListState, error) {
		if l.Trouble == ListNoProfile {
			if _, err := st.db.ExecContext(ctx, `UPDATE keep_lists SET trouble='' WHERE id=?`, l.ID); err != nil {
				return "", err
			}
		}
		if viewer != 0 {
			if err := st.approveListed(ctx, viewer, l, p.title); err != nil {
				return "", err
			}
		}
		if k.Scope == ScopeShow {
			_, err := st.keepShow(ctx, k, ShowPolicy{Policy: l.Shows, Feeds: true, Auto: true}, l.reason(), nil)
			return ListKept, err
		}
		_, err := st.add(ctx, k, l.reason(), rand.Text())
		return ListKept, err
	})
}

// listLeaves sees to a title that its list wants no more, with the title locked, as
// an Unkeep does to a person's (nextListed). An open add of it ends as one of a
// title that nobody keeps.
func (s *Store) listLeaves(ctx context.Context, p listPiece) error {
	return s.listTitle(ctx, p, func(st *Store, l List, t titleOnList) (ListState, error) {
		f := listFacts{state: ListLeaving, on: t.on, locked: true, now: l.On && l.Now, back: t.times == listWasGone}
		k, err := scanKeep(st.db.QueryRowContext(ctx, `UPDATE keep_titles SET revision=revision WHERE title_key=? AND scope=? AND slot=? RETURNING `+keepColumns, p.title, scopeOf(p.title), AutoSlot))
		if errors.Is(err, ErrNotFound) {
			next, _ := nextListed(f)
			return next, nil
		}
		if err != nil {
			return "", err
		}
		r := l.reason()
		if err := st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=? AND reason<>? AND NOT (reason=? AND source=?))`, k.ID, ReasonLeft, r.Reason, r.Source).Scan(&f.others); err != nil {
			return "", err
		}
		if f.stays, err = st.holdsOn(ctx, k); err != nil {
			return "", err
		}
		next, move := nextListed(f)
		if move == listRest {
			return next, st.leave(ctx, k, r)
		}
		_, _, err = st.removeReason(ctx, k.ID, r)
		return next, err
	})
}

// holdsOn reports whether a keep stays although nothing wants it: it has or had a
// copy, in any version, or it is a show of which nobody else keeps an episode that does, or in which
// a person switched one off: that is to be known when the show comes back. What a
// show had before somebody stopped it is about to end and does not count.
func (s *Store) holdsOn(ctx context.Context, k Keep) (yes bool, err error) {
	if k.Scope != ScopeShow {
		return yes, s.db.QueryRowContext(ctx, `SELECT `+titleHeldSQL(`?`), k.ID).Scan(&yes)
	}
	return yes, s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_show_choices WHERE show_id=? AND choice=?)
 OR EXISTS(SELECT 1 FROM keep_reasons r WHERE `+showOnlySQL+` AND r.source=? AND `+titleHeldSQL("r.keep_id")+`)
 AND NOT EXISTS(SELECT 1 FROM keep_titles WHERE id=? AND narrowed=?)`, k.ID, choiceOff, showReason(k.ID).Source, k.ID, anew).Scan(&yes)
}

// putOffListed has a piece of work that failed with why done later, and says of the
// list what is the matter. Without a profile the list waits, not each title of it.
func (s *Store) putOffListed(ctx context.Context, p listPiece, why error) error {
	err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		if _, err := st.lockListAt(ctx, p.list); err != nil {
			return err
		}
		if p.title != 0 {
			var as bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_list_titles WHERE list_id=? AND title_key=? AND state=?)`, p.list.ID, p.title, p.state).Scan(&as); err != nil {
				return err
			} else if !as { // stopped, say: why it failed is of no account
				return errListMoved
			}
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		switch {
		case p.title == 0:
			_, err = tx.ExecContext(ctx, `UPDATE keep_lists SET trouble=?,look_at=CASE WHEN look_at=? THEN CAST(? AS BIGINT) ELSE look_at END WHERE id=? AND enabled=1`,
				ListUnread, p.list.lookAt, ms(at.Add(listErrorRetry)), p.list.ID)
		case errors.Is(why, errNoHomeProfile):
			_, err = tx.ExecContext(ctx, `UPDATE keep_lists SET trouble=?,rest_until=? WHERE id=?`, ListNoProfile, ms(at.Add(listProfileRetry)), p.list.ID)
		default:
			wait := listErrorRetry
			if errors.Is(why, core.ErrNotFound) {
				wait = listTitleRetry
			}
			_, err = tx.ExecContext(ctx, `UPDATE keep_list_titles SET after_at=? WHERE list_id=? AND title_key=?`, ms(at.Add(wait)), p.list.ID, p.title)
		}
		st.tellList()
		return err
	})
	if errors.Is(err, errListMoved) {
		return nil
	}
	return err
}

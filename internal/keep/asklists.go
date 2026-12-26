package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A watchlist can ask for what its viewer adds to it instead of keeping it. It is read by
// the rules of a list that keeps what is added from now on (List.Now): what it has at its
// beginning asks for nothing, and a title is gone from it only after several readings
// without it. A title that a list would begin to keep is asked for instead, the oldest
// ones first and AsksOpen at a time. Of its states ListKept is one that was asked for.
//
// A source keeps, asks or does neither. Whoever chooses one ends the other
// (AskFromWatchlist, SwitchOnList), and while a source keeps nothing is asked for it. What
// was asked by then stays to be answered; a list that begins to keep such a title is the
// yes to it (approveListed).
const (
	viaWatchlist = "watchlist"
	// askRetry is when a title is tried again that cannot be asked for: it is kept, not
	// to be seen by the viewer, or not in the catalogue.
	askRetry = 24 * time.Hour
	// asksAtOnce is how many titles of a watchlist one piece of work looks at.
	asksAtOnce = 50
)

// AskList is a watchlist that asks.
type AskList struct {
	Source  string
	Viewer  int64
	Name    string // what the viewer is called
	ReadAt  time.Time
	Trouble ListTrouble
	// Gathering: it was not read whole yet, and what it has asks for nothing.
	Gathering bool
	// Waiting is how many titles wait until the viewer has fewer than AsksOpen open
	// requests, 0 while they have.
	Waiting int

	id, lookAt int64
	list       List // as the rules of lists read it
}

const askListColumns = `id,viewer_id,source,stamp,stamped_at,settled_at,read_at,look_at,trouble`

func scanAskList(row interface{ Scan(...any) error }) (AskList, error) {
	l := AskList{list: List{On: true, Now: true}}
	var stamp string
	var stamped, settled, read int64
	err := row.Scan(&l.id, &l.Viewer, &l.Source, &stamp, &stamped, &settled, &read, &l.lookAt, &l.Trouble)
	if errors.Is(err, sql.ErrNoRows) {
		return AskList{}, ErrNotFound
	}
	if err != nil {
		return AskList{}, err
	}
	if stamp != "" {
		if err := json.Unmarshal([]byte(stamp), &l.list.stamp); err != nil {
			return AskList{}, fmt.Errorf("keep: watchlist of viewer %d: %w", l.Viewer, err)
		}
	}
	l.ReadAt, l.Gathering = fromMS(read), settled == 0
	l.list.NewAt, l.list.SettledAt = fromMS(stamped), fromMS(settled)
	return l, nil
}

// AskFromWatchlist has a viewer's watchlist ask for what is added to it from now on, or
// ends that. What was asked by then stays to be answered. One that keeps its titles is switched off with it, as by SwitchOffList.
func (s Service) AskFromWatchlist(ctx context.Context, p Principal, source string, asks bool) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	var viewer int64
	if s.ViewerOf != nil {
		viewer = s.ViewerOf(source)
	}
	if viewer == 0 {
		return ErrListSource
	}
	if err := s.mayChoose(ctx, p, source); err != nil {
		return err
	}
	if err := s.Store.requestsReady(ctx); err != nil {
		return err
	}
	if !asks {
		return s.changeRequests(ctx, func(st *Store) error {
			if _, err := st.lockAsks(ctx); err != nil {
				return err
			}
			return st.endAsking(ctx, source)
		})
	}
	if s.RequestsKnown != nil {
		if known, err := s.RequestsKnown(ctx); err != nil || !known {
			return cmp.Or(err, ErrOlderServer)
		}
	}
	if s.ReadSource != nil {
		if _, err := s.ReadSource(ctx, source); err != nil {
			return err
		}
	}
	return s.changeLists(ctx, p, func(st *Store) error {
		keeps, err := st.keeping(ctx, source)
		if err != nil {
			return err
		}
		if keeps != 0 {
			if l, err := st.lockList(ctx, keeps); err != nil {
				return err
			} else if l.On {
				if err := st.switchOff(ctx, l); err != nil {
					return err
				}
			}
		}
		now, err := st.lockAsks(ctx)
		if err != nil {
			return err
		}
		// Somebody can have switched it on since, before they had this lock.
		if keeps, err := st.keeping(ctx, source); err != nil {
			return err
		} else if keeps != 0 {
			return ErrStale
		}
		_, err = st.db.ExecContext(ctx, `INSERT INTO keep_ask_lists(viewer_id,source,look_at,created_at) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, viewer, source, ms(now), ms(now))
		return err
	})
}

// keeping is the list that keeps what a source has, 0 for none.
func (s *Store) keeping(ctx context.Context, source string) (id int64, err error) {
	return id, s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM keep_lists WHERE source=? AND enabled=1`, source).Scan(&id)
}

// stopAsking is endAsking with the lock taken, for whoever has the source's list locked. It
// does nothing while people cannot ask yet.
func (s *Store) stopAsking(ctx context.Context, source string) error {
	if err := s.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return err
	}
	if _, err := s.lockAsks(ctx); err != nil {
		return err
	}
	return s.endAsking(ctx, source)
}

// endAsking has a source ask no more, with the lock of requests held. Its titles that wait
// for room were never asked for and go with it.
func (s *Store) endAsking(ctx context.Context, source string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_ask_lists WHERE source=?`, source)
	return err
}

// approveListed closes a viewer's open request for a title that their own list begins to
// keep, with that list locked and the title not yet: whoever chose that it keeps said yes.
func (s *Store) approveListed(ctx context.Context, viewer int64, l List, title core.RatingKey) error {
	if err := s.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return err
	}
	const open = ` FROM keep_request_people WHERE viewer_id=? AND state='open' AND request_id IN (SELECT id FROM keep_requests WHERE title_key=?)`
	var asked bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+open+`)`, viewer, title).Scan(&asked); err != nil || !asked {
		return err
	}
	now, err := s.lockAsks(ctx)
	if err != nil {
		return err
	}
	var wish []byte
	if title.Kind() == core.KindShow { // they wait for what the list keeps of it
		if wish, err = storedWish(l.Shows.since(Policy{}, now)); err != nil {
			return err
		}
	}
	ids, err := requestIDs(ctx, s.db, `UPDATE keep_request_people SET state=?,answered_at=?,answered_by=?,wish=? WHERE viewer_id=? AND state=? AND request_id IN (SELECT id FROM keep_requests WHERE title_key=?) RETURNING request_id`,
		RequestApproved, ms(now), l.By, string(wish), viewer, RequestOpen, title)
	if err != nil || len(ids) == 0 {
		return err
	}
	return settleRequests(ctx, s.db, now, ids...)
}

// withdraw takes back what a viewer's watchlist asks for and nobody answered, with the
// lock of requests held: all of it, or what more selects by the title. An answer stays.
func (s *Store) withdraw(ctx context.Context, viewer int64, now time.Time, more string, args ...any) error {
	ids, err := requestIDs(ctx, s.db, `DELETE FROM keep_request_people WHERE viewer_id=? AND via=? AND state=? AND request_id IN (SELECT id FROM keep_requests WHERE opened_at>0`+more+`) RETURNING request_id`,
		append([]any{viewer, viaWatchlist, RequestOpen}, args...)...)
	if err != nil || len(ids) == 0 {
		return err
	}
	s.tellList()
	return settleRequests(ctx, s.db, now, ids...)
}

// Asking are the watchlists that ask and that p may see; with a source that one alone. One
// that also keeps, which an older server can bring about, asks for nothing.
func (s Service) Asking(ctx context.Context, p Principal, source string) (out []AskList, err error) {
	if !p.allows("sources.view") {
		return nil, ErrForbidden
	}
	if err := s.Store.requestsReady(ctx); errors.Is(err, ErrPending) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err := s.Store.each(ctx, `SELECT `+askListColumns+` FROM keep_ask_lists l WHERE (?='' OR source=?) AND`+noKeepSQL+` ORDER BY viewer_id`, func(rows *sql.Rows) error {
		l, err := scanAskList(rows)
		out = append(out, l)
		return err
	}, source, source); err != nil {
		return nil, err
	}
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	out = slices.DeleteFunc(out, func(l AskList) bool { return s.sees(ctx, p, l.Source) != nil })
	for i := range out {
		l := &out[i]
		if err := s.Store.db.QueryRowContext(ctx, askWaitingSQL, l.id, ms(now), AsksOpen).Scan(&l.Waiting); err != nil {
			return nil, err
		}
		if s.Person != nil {
			if l.Name, err = s.Person(ctx, l.Viewer); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

const (
	// A source that keeps asks for nothing: a server that knows no requests can have
	// switched that on.
	noKeepSQL     = ` NOT EXISTS(SELECT 1 FROM keep_lists k WHERE k.source=l.source AND k.enabled=1)`
	dueAskListSQL = `SELECT ` + askListColumns + ` FROM keep_ask_lists l WHERE look_at<=? AND` + noKeepSQL + ` ORDER BY look_at,id LIMIT 1`
	// The last places of a watchlist are what was added first.
	nextAskSQL = `SELECT l.id,l.viewer_id FROM keep_ask_lists l WHERE l.trouble<>'` + string(ListRests) + `' AND` + noKeepSQL + ` AND NOT ` + askFullSQL + `
 AND EXISTS(SELECT 1 FROM keep_ask_titles t WHERE t.list_id=l.id AND t.state='waiting' AND t.after_at<=?) ORDER BY l.id LIMIT 1`
	askTitlesSQL = `SELECT title_key FROM keep_ask_titles WHERE list_id=? AND state='waiting' AND after_at<=? ORDER BY place DESC,title_key LIMIT ?`
	// askFullSQL is whether the viewer of a watchlist l has AsksOpen open requests.
	askFullSQL = `((SELECT COUNT(*) FROM keep_request_people p WHERE p.viewer_id=l.viewer_id AND p.state='open')>=?)`
	// askWaitingSQL counts what waits for an answer to those alone: what is put off for
	// another reason has not its turn. One that the last reading did not have (ListBeyond)
	// is not gone yet.
	askWaitingSQL = `SELECT COUNT(*) FROM keep_ask_lists l JOIN keep_ask_titles t ON t.list_id=l.id WHERE l.id=? AND t.state IN ('waiting','beyond') AND t.after_at<=? AND ` + askFullSQL
	askAgainSQL   = `SELECT COALESCE(MIN(at),0) FROM (SELECT MIN(look_at) AS at FROM keep_ask_lists l WHERE look_at>? AND` + noKeepSQL + `
 UNION ALL SELECT MIN(after_at) FROM keep_ask_titles WHERE after_at>0 AND after_at>?) AS times`
)

// asks does one piece of work for the watchlists that ask, as Next does for lists: it
// reads one whose time has come, or asks for a title that waits. A person with AsksOpen
// open requests waits for an answer, which wakes the leader.
func (l *Lists) asks(ctx context.Context) (did bool, wait time.Duration, err error) {
	s := l.Store
	if err := s.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return false, 0, err
	}
	var some bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_ask_lists)`).Scan(&some); err != nil || !some {
		return false, 0, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, 0, err
	}
	of, err := scanAskList(s.db.QueryRowContext(ctx, dueAskListSQL, ms(now)))
	if err == nil {
		if rests, err := l.rests(ctx, of); rests || err != nil {
			return err == nil, 0, err
		}
		return l.readAsking(ctx, of)
	}
	if !errors.Is(err, ErrNotFound) {
		return false, 0, err
	}
	err = s.db.QueryRowContext(ctx, nextAskSQL, AsksOpen, ms(now)).Scan(&of.id, &of.Viewer)
	if err == nil {
		if rests, err := l.rests(ctx, of); rests || err != nil {
			return err == nil, 0, err
		}
		var titles []core.RatingKey
		if err := s.each(ctx, askTitlesSQL, func(rows *sql.Rows) error {
			var key core.RatingKey
			err := rows.Scan(&key)
			titles = append(titles, key)
			return err
		}, of.id, ms(now), asksAtOnce); err != nil {
			return false, 0, err
		}
		return l.askFor(ctx, of, titles)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, 0, err
	}
	var next int64
	if err := s.db.QueryRowContext(ctx, askAgainSQL, ms(now), ms(now)).Scan(&next); err != nil || next == 0 {
		return false, 0, err
	}
	return false, max(fromMS(next).Sub(now), time.Millisecond), nil
}

// rests reports whether the viewer of a watchlist is switched off. Then it is looked at
// again with its next reading, and goes on from where it was once they are back.
func (l *Lists) rests(ctx context.Context, of AskList) (bool, error) {
	if l.Active == nil {
		return false, nil
	}
	if on, err := l.Active(ctx, of.Viewer); err != nil || on {
		return false, err
	}
	l.quiet = true
	return true, l.Store.askTx(ctx, func(st *Store, now time.Time) error {
		_, err := st.db.ExecContext(ctx, `UPDATE keep_ask_lists SET trouble=?,look_at=? WHERE id=?`, ListRests, ms(now.Add(listLookEvery)), of.id)
		return err
	})
}

func (l *Lists) readAsking(ctx context.Context, of AskList) (did bool, wait time.Duration, err error) {
	in, why := l.Read(ctx, of.Source)
	if ctx.Err() != nil {
		return false, 0, ctx.Err()
	}
	changes := false
	err = l.Store.askTx(ctx, func(st *Store, now time.Time) error {
		at, err := scanAskList(st.db.QueryRowContext(ctx, `SELECT `+askListColumns+` FROM keep_ask_lists WHERE id=?`, of.id))
		switch {
		case errors.Is(err, ErrNotFound): // it was ended meanwhile
			return nil
		case err != nil:
			return err
		case errors.Is(why, ErrListGone):
			// The viewer is gone, and nobody is there to hear an answer.
			if err := st.withdraw(ctx, at.Viewer, now, ``); err != nil {
				return err
			}
			return st.endAsking(ctx, of.Source)
		case why != nil:
			_, err := st.db.ExecContext(ctx, `UPDATE keep_ask_lists SET trouble=?,look_at=CASE WHEN look_at=? THEN CAST(? AS BIGINT) ELSE look_at END WHERE id=?`, ListUnread, of.lookAt, ms(now.Add(listErrorRetry)), of.id)
			return err
		}
		changes, err = st.takeInAsks(ctx, at, in, of.lookAt, now)
		return err
	})
	if errors.Is(why, ErrListGone) {
		why = nil
	}
	l.quiet = err == nil && why == nil && !changes
	return err == nil, 0, errors.Join(why, err)
}

// askTx is a transaction of the leader about what watchlists ask for.
func (s *Store) askTx(ctx context.Context, do func(*Store, time.Time) error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet = true // the leader itself goes on
		now, err := st.lockAsks(ctx)
		if err != nil {
			return err
		}
		return do(st, now)
	})
}

// takeInAsks gives every title of a watchlist that asks and of its reading the next state,
// by the rule of lists (nextListed). What is gone from it and has no answer is asked for
// no more, and nobody is told. lookAt is when the reading was due.
func (s *Store) takeInAsks(ctx context.Context, l AskList, in ListReading, lookAt int64, at time.Time) (changes bool, err error) {
	rows := map[core.RatingKey]titleOnList{}
	if err := s.each(ctx, `SELECT title_key,place,state,missed_at,missed FROM keep_ask_titles WHERE list_id=?`, func(r *sql.Rows) error {
		var t titleOnList
		err := r.Scan(&t.key, &t.place, &t.state, &t.since, &t.times)
		rows[t.key] = t
		return err
	}, l.id); err != nil {
		return false, err
	}
	places := map[core.RatingKey]int{}
	for _, key := range in.Titles {
		if _, twice := places[key]; !twice && (key.Kind() == core.KindMovie || key.Kind() == core.KindShow) {
			places[key] = len(places)
			if _, known := rows[key]; !known {
				rows[key] = titleOnList{key: key}
			}
		}
	}
	news := in.Stamp.beside(l.list.stamp)
	imports, settled := l.list.begins(in, false, at)
	var write []titleOnList
	var gone []core.RatingKey
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		t := rows[key]
		place, on := places[key]
		f := listFacts{state: t.state, on: on, counts: on, imports: imports, now: true}
		next := titleOnList{key: key, place: t.place}
		if !on {
			news := in.absent(news, 0, false)
			next.missing = t.missing.after(news, at)
			f.gone = in.gone(key, t.missing, next.missing, news, at)
		}
		if next.state, _ = nextListed(f); next.state == ListWaiting {
			next.place = place
		}
		switch {
		case next.state == "", next.state == ListLeaving:
			gone = append(gone, key)
		case next != t:
			write = append(write, next)
		}
		changes = changes || next.state != t.state
	}
	if err := s.writeAsks(ctx, l, write, gone, at); err != nil {
		return false, err
	}
	stamp, err := json.Marshal(in.Stamp)
	if err != nil {
		return false, err
	}
	set, args := `read_at=?,trouble=?,settled_at=?,look_at=CASE WHEN look_at=? THEN CAST(? AS BIGINT) ELSE look_at END`, []any{ms(at), l.list.trouble(in, at), ms(settled), lookAt, ms(at.Add(listLookEvery))}
	if news != listSame {
		set, args = set+`,stamp=?,stamped_at=?`, append(args, string(stamp), ms(at))
	}
	return changes, changed(s.db.ExecContext(ctx, `UPDATE keep_ask_lists SET `+set+` WHERE id=?`, append(args, l.id)...))
}

func (s *Store) writeAsks(ctx context.Context, l AskList, rows []titleOnList, gone []core.RatingKey, now time.Time) error {
	for part := range slices.Chunk(rows, membersPage) {
		args := make([]any, 0, 6*len(part))
		for _, t := range part {
			args = append(args, l.id, t.key, t.place, t.state, t.since, t.times)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_ask_titles(list_id,title_key,place,state,missed_at,missed) VALUES `+values(len(part), 6)+`
 ON CONFLICT(list_id,title_key) DO UPDATE SET after_at=CASE WHEN keep_ask_titles.state=excluded.state THEN keep_ask_titles.after_at ELSE 0 END,
 place=excluded.place,state=excluded.state,missed_at=excluded.missed_at,missed=excluded.missed`, args...); err != nil {
			return err
		}
	}
	for part := range slices.Chunk(gone, membersPage) {
		in := ` title_key IN (` + marks(len(part)) + `)`
		if err := s.withdraw(ctx, l.Viewer, now, ` AND`+in, anys(part)...); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_ask_titles WHERE list_id=? AND`+in, append([]any{l.id}, anys(part)...)...); err != nil {
			return err
		}
	}
	return nil
}

// askFor asks for the titles of a watchlist that wait, asksAtOnce of them in one
// transaction, until the viewer has AsksOpen open requests. What cannot be asked for now is
// tried again, and holds up nothing else.
func (l *Lists) askFor(ctx context.Context, of AskList, titles []core.RatingKey) (did bool, wait time.Duration, err error) {
	later := map[core.RatingKey]time.Duration{} // of those that are not asked for
	var why error
	for _, title := range titles {
		may, err := false, error(ErrClosing)
		if l.MaySee != nil {
			may, err = l.MaySee(ctx, of.Viewer, title)
		}
		if ctx.Err() != nil {
			return false, 0, ctx.Err()
		}
		switch {
		case err != nil && !errors.Is(err, core.ErrNotFound):
			why, later[title] = err, listErrorRetry
		case err != nil || !may:
			later[title] = askRetry
		}
	}
	err = l.Store.askTx(ctx, func(st *Store, now time.Time) error {
		waits, err := st.waitToAsk(ctx, of.id, now, titles)
		if err != nil {
			return err
		}
		full := false
		for _, title := range titles {
			after, not := later[title]
			switch {
			case !waits[title]:
				continue
			case !not && full:
				continue
			case !not:
				switch err := st.ask(ctx, of.Viewer, title, Asked{Via: viaWatchlist}); {
				case err == nil, errors.Is(err, ErrAnsweredNo):
					if err := changed(st.db.ExecContext(ctx, `UPDATE keep_ask_titles SET state=?,after_at=0 WHERE list_id=? AND title_key=?`, ListKept, of.id, title)); err != nil {
						return err
					}
					continue
				case errors.Is(err, ErrAsksFull):
					full = true
					continue
				case !errors.Is(err, ErrKeptAlready):
					return err
				}
				after = askRetry
			}
			if err := changed(st.db.ExecContext(ctx, `UPDATE keep_ask_titles SET after_at=? WHERE list_id=? AND title_key=?`, ms(now.Add(after)), of.id, title)); err != nil {
				return err
			}
		}
		return nil
	})
	return err == nil, 0, errors.Join(why, err)
}

// waitToAsk are those of some titles whose turn it is on a watchlist that asks.
func (s *Store) waitToAsk(ctx context.Context, list int64, now time.Time, titles []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := map[core.RatingKey]bool{}
	if len(titles) == 0 { // the viewer has gone meanwhile
		return out, nil
	}
	return out, s.each(ctx, `SELECT title_key FROM keep_ask_titles WHERE list_id=? AND state='waiting' AND after_at<=? AND title_key IN (`+marks(len(titles))+`)`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		out[key] = true
		return err
	}, append([]any{list, ms(now)}, anys(titles)...)...)
}

// askAgain has the watchlists of those who were told no ask for the title again.
func (s *Store) askAgain(ctx context.Context, request int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE keep_ask_titles SET state='waiting',after_at=0 WHERE state=? AND title_key=(SELECT title_key FROM keep_requests WHERE id=?)
 AND list_id IN (SELECT l.id FROM keep_ask_lists l JOIN keep_request_people p ON p.viewer_id=l.viewer_id WHERE p.request_id=? AND p.state=?)`, ListKept, request, request, RequestDeclined)
	return err
}

// lookAtAsking has a watchlist that asks read as soon as may be, as LookAtList does for a
// list, and reports whether there is one.
func (s *Store) lookAtAsking(ctx context.Context, source string) (bool, error) {
	if err := s.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return false, err
	}
	asked := false
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_ask_lists WHERE source=?)`, source).Scan(&asked); err != nil || !asked {
		return false, err
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := changed(tx.ExecContext(ctx, `UPDATE keep_ask_lists SET look_at=CASE WHEN look_at<=? THEN look_at-1 ELSE CAST(? AS BIGINT) END WHERE source=?`, ms(at), ms(at), source)); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	return true, err
}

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
	"github.com/braedonsaunders/ether/internal/store"
)

// ListChoice is what a person chooses when a list is switched on.
type ListChoice struct {
	Source string
	// Shows is how much of each show is kept; nil is all of it and what is still
	// to come, as a press on a show asks for. It counts for shows nobody keeps yet.
	Shows *Policy
	// First keeps only so many of the first titles; 0 is the whole list.
	First int
	// Now keeps only what is added to the list from now on. It does not go with
	// First, for what is among the first ones changes without anything being added.
	Now bool
	// Versions are the versions that new titles of the list are kept in, no others;
	// none has the household decide. What is kept already stays in its own, and so does what
	// the list brought before this choice.
	Versions []ListVersion
	// Seen is how many titles the list had in the preview that was shown, nil
	// without one. A list that grew suddenly since is refused (ErrListChanged).
	Seen *int
	// Revision is that of the list as it was shown, 0 for one that was never switched
	// on; nil without one. Another one since is ErrStale.
	Revision *int64
}

// shows is the policy for the list's shows.
func (c ListChoice) shows() Policy {
	if c.Shows != nil {
		return *c.Shows
	}
	return Policy{All: true, Future: true}
}

// part reports whether c counts only some of the list, which takes one that was read
// to its end.
func (c ListChoice) part() bool { return c.Now || c.First > 0 }

// mayChoose refuses the list of another viewer, and all that is done to it, to whoever
// may not change what is that viewer's, or not even see that list (sees). Like sees it
// asks outside of any transaction.
func (s Service) mayChoose(ctx context.Context, p Principal, source string) error {
	if v := s.ofAnother(p, source); v != 0 && !p.Owner && (!p.allows("viewers.manage") || s.MayTarget == nil || !s.MayTarget(ctx, v, true)) {
		return ErrOtherViewer
	}
	return s.sees(ctx, p, source)
}

// sees refuses the list of another viewer to whoever does not see it in the console
// (seesWatchlist).
func (s Service) sees(ctx context.Context, p Principal, source string) error {
	if v := s.ofAnother(p, source); v != 0 && !s.seesWatchlist(ctx, p, v) {
		return ErrOtherViewer
	}
	return nil
}

// seesWatchlist reports whether p sees in the console what a viewer has on their
// watchlist, and so what they ask for: the viewer's page needs one permission, and the
// watchlist on it the other, and some viewers are not for everybody who has both
// (MayTarget).
func (s Service) seesWatchlist(ctx context.Context, p Principal, viewer int64) bool {
	return p.Owner || viewer == p.ID || p.allows("viewers.view") && p.allows("library.view") && s.MayTarget != nil && s.MayTarget(ctx, viewer, false)
}

// ofAnother is the viewer whose own list a source is, 0 for p's and for one that is
// nobody's.
func (s Service) ofAnother(p Principal, source string) int64 {
	if s.ViewerOf == nil {
		return 0
	}
	if v := s.ViewerOf(source); v != p.ID {
		return v
	}
	return 0
}

// seen is the list id, or ErrNotFound: one that p may not see is not there.
func (s Service) seen(ctx context.Context, p Principal, id int64) (List, error) {
	if err := s.Store.listsReady(ctx); err != nil {
		return List{}, err
	}
	l, err := scanList(s.Store.db.QueryRowContext(ctx, `SELECT `+listColumns+` FROM keep_lists WHERE id=?`, id))
	if err == nil && s.sees(ctx, p, l.Source) != nil {
		err = ErrNotFound
	}
	return l, err
}

// mayChange is mayChoose for a list that p names by its ID. The source of a list never
// changes, so it is asked before the list is locked.
func (s Service) mayChange(ctx context.Context, p Principal, id int64) error {
	l, err := s.seen(ctx, p, id)
	if err != nil {
		return err
	}
	return s.mayChoose(ctx, p, l.Source)
}

// changeList is changeLists for one list, which is locked, that p may change.
func (s Service) changeList(ctx context.Context, p Principal, id int64, change func(*Store, List) error) error {
	if err := s.mayChange(ctx, p, id); err != nil {
		return err
	}
	return s.changeLists(ctx, p, func(st *Store) error {
		l, err := st.lockList(ctx, id)
		if err != nil {
			return err
		}
		return change(st, l)
	})
}

// SwitchOnList has a list keep what is on it now and what is added later, or
// changes what was chosen for one that does. Whoever does it confirms all that is on
// it: the reading it was checked with is taken in with the choice, so what comes later
// was added later. Nothing of it is asked about; only with Now what waits for a yes
// goes on waiting. What was stopped by hand stays so.
//
// A watchlist that asked for what is added to it does so no more (AskFromWatchlist). A
// list does not begin while something is missing for lists (ListNeeds). The list is
// returned with what became of its titles.
func (s Service) SwitchOnList(ctx context.Context, p Principal, c ListChoice) (l List, err error) {
	if !p.allows("sources.manage") {
		return List{}, ErrForbidden
	}
	if c.Source == "" || c.First < 0 || c.First > 0 && c.Now {
		return List{}, errors.New("keep: a list needs a source, and a number that is not negative, or what is added from now on")
	}
	if err := s.mayChoose(ctx, p, c.Source); err != nil {
		return List{}, err
	}
	was, err := s.Store.ListAt(ctx, c.Source)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return List{}, err
	}
	if !was.On {
		if err := s.needLists(ctx); err != nil {
			return List{}, err
		}
	}
	if c.Versions, err = s.mayName(ctx, c.Versions, was); err != nil {
		return List{}, err
	}
	versions, err := storedVersions(c.Versions)
	if err != nil {
		return List{}, err
	}
	in, err := s.confirmed(ctx, c, was)
	if err != nil {
		return List{}, err
	}
	policy, err := json.Marshal(ShowPolicy{Policy: c.shows(), Feeds: true, Auto: true})
	if err != nil {
		return List{}, err
	}
	err = s.changeLists(ctx, p, func(st *Store) error {
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		n, err := changedRows(st.db.ExecContext(ctx, `INSERT INTO keep_lists(source,by_id,policy,most,now_on,versions,look_at,created_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(source) DO NOTHING`, c.Source, p.ID, string(policy), c.First, store.BoolInt(c.Now), versions, ms(at), ms(at)))
		if err != nil {
			return err
		}
		var id int64
		if err := st.db.QueryRowContext(ctx, `SELECT id FROM keep_lists WHERE source=?`, c.Source).Scan(&id); err != nil {
			return err
		}
		if l, err = st.lockList(ctx, id); err != nil {
			return err
		}
		if err := st.stopAsking(ctx, c.Source); err != nil {
			return err
		}
		if n == 0 {
			if c.Revision != nil && *c.Revision != l.Revision || was.On && !l.On {
				return ErrStale
			}
			if err := st.choose(ctx, &l, p, c, string(policy), versions, at); err != nil {
				return err
			}
		}
		if in != nil {
			// What changed at the source since it was read is read soon: the time of
			// the next reading stays.
			if _, err := st.takeIn(ctx, l, *in, -1, true); err != nil {
				return err
			}
			if l, err = st.lockList(ctx, id); err != nil {
				return err
			}
		}
		return st.countTitles(ctx, map[int64]*List{id: &l}, ` WHERE list_id=?`, id)
	})
	return l.shownTo(p), err
}

// ErrListVersion refuses a version that the household does not give to titles, or no more.
var ErrListVersion = errors.New("keep: the household does not give this version to titles")

// mayName refuses versions that the list was cannot name, and returns them as they are stored.
// What it names already while it is on is not judged: that stays while something else is changed.
func (s Service) mayName(ctx context.Context, want []ListVersion, was List) ([]ListVersion, error) {
	var out, named []ListVersion
	if was.On {
		named = was.Versions
	}
	anew := false
	for _, v := range want {
		of := func(o ListVersion) bool { return o.ID == v.ID }
		if !VersionID(v.ID) || slices.ContainsFunc(out, of) {
			return nil, ErrListQuery
		}
		if i := slices.IndexFunc(named, of); i >= 0 {
			v.Name = cmp.Or(v.Name, named[i].Name)
		} else if _, gone := s.named([]ListVersion{v}, ""); len(gone) > 0 {
			return nil, ErrListVersion
		} else {
			anew = true
		}
		out = append(out, v)
	}
	if !anew || s.ListVersionsKnown == nil {
		return out, nil
	}
	known, err := s.ListVersionsKnown(ctx)
	if err == nil && !known {
		err = ErrOlderServer
	}
	return out, err
}

// VersionsGone are those of the versions that a list names which the household does not give to
// titles any more. all: none is left, so its new titles go by the household.
func (s Service) VersionsGone(of []ListVersion) (gone []ListVersion, all bool) {
	left, gone := s.named(of, "")
	return gone, len(gone) > 0 && len(left) == 0
}

// storedVersions are the versions of a list as keep_lists has them.
func storedVersions(of []ListVersion) (string, error) {
	if len(of) == 0 {
		return "", nil
	}
	out, err := json.Marshal(of)
	return string(out), err
}

// follow switches on the list source for the person by, to keep of its films what comes out
// after today (List.Releases), and takes in in, its first reading. Those of its films that leave
// says are left alone whenever they come out, also ones that it does not show yet. A list that is
// there, on or off, stays as a person left it.
func (s *Store) follow(ctx context.Context, by int64, source string, in ListReading, leave func(core.RatingKey) bool) error {
	films := distinct(slices.Concat(in.Titles, in.Later))
	if len(films) == 0 || !in.Settled || in.Gaps || in.Longer || in.Stamp.unread() {
		return fmt.Errorf("%w: not all of the collection is known yet", ErrListUnread)
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	policy, err := json.Marshal(ShowPolicy{Policy: ListChoice{}.shows(), Feeds: true, Auto: true})
	if err != nil {
		return err
	}
	n, err := changedRows(s.db.ExecContext(ctx, `INSERT INTO keep_lists(source,by_id,policy,now_on,releases,look_at,created_at) VALUES(?,?,?,1,?,?,?) ON CONFLICT(source) DO NOTHING`, source, by, string(policy), ms(at), ms(at), ms(at)))
	if err != nil || n == 0 {
		return err
	}
	l, err := scanList(s.db.QueryRowContext(ctx, `SELECT `+listColumns+` FROM keep_lists WHERE source=?`, source))
	if err != nil {
		return err
	}
	var rows []titleOnList
	for _, key := range films {
		if leave(key) {
			rows = append(rows, titleOnList{key: key, state: ListBefore})
		}
	}
	if err := s.writeListed(ctx, l.ID, rows, nil); err != nil {
		return err
	}
	_, err = s.takeIn(ctx, l, in, l.lookAt, true)
	return err
}

// confirmed is the reading that whoever chooses c says yes to, once it is as they saw
// it. A list that is on can be changed while its source cannot be read; then there is
// none, and the next one says what the choice comes to.
func (s Service) confirmed(ctx context.Context, c ListChoice, was List) (*ListReading, error) {
	if s.ReadSource == nil {
		return nil, nil
	}
	in, err := s.ReadSource(ctx, c.Source)
	switch {
	case errors.Is(err, ErrListUnread) && !errors.Is(err, ErrListGone) && was.On && c.Now == was.Now:
		return nil, nil
	case err != nil:
		return nil, err
	case c.part() && in.Stamp.unread():
		return nil, ErrListNeverRead // the rest of it would be added later, or come before the first ones
	case c.Seen != nil && !c.Now && grewSuddenly(*c.Seen, len(distinct(in.Titles))-*c.Seen):
		return nil, ErrListChanged
	}
	return &in, nil
}

// choose writes another choice for the list l, which is locked.
func (s *Store) choose(ctx context.Context, l *List, p Principal, c ListChoice, policy, versions string, at time.Time) error {
	again := !l.On
	if again {
		l.By, l.stamp, l.SettledAt, l.Had = p.ID, nil, time.Time{}, 0
	}
	if again && !c.Now {
		// What was leaving and is not seen to yet has not left: readings say whether
		// it does.
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE list_id=? AND state=?`, ListKept, l.ID, ListLeaving); err != nil {
			return err
		}
	}
	const waits = ` WHERE list_id=? AND state IN ('waiting','asking','beyond')`
	switch {
	case c.Now && (again || !l.Now):
		// It begins now: what is known of it and not kept was there before. What is
		// held of a title that had left stays the list's.
		l.stamp, l.SettledAt = nil, time.Time{}
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_list_titles SET state='left',after_at=0`+waits+` AND EXISTS(SELECT 1 FROM keep_titles k JOIN keep_reasons r ON r.keep_id=k.id WHERE k.title_key=keep_list_titles.title_key AND r.reason=? AND r.source=?)`,
			l.ID, l.left().Reason, l.left().Source); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_list_titles SET state='before',after_at=0`+waits, l.ID); err != nil {
			return err
		}
	case again || l.First != c.First || l.Now != c.Now:
		// Which of them count is another question now, for the next reading.
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_list_titles SET state='beyond',after_at=0`+waits, l.ID); err != nil {
			return err
		}
	}
	releases := int64(0)
	if c.Now && !l.Releases.IsZero() { // it goes on by the films, from today if it was off
		if releases = ms(l.Releases); again {
			releases = ms(at)
		}
	}
	stamp, err := json.Marshal(l.stamp)
	if err != nil {
		return err
	}
	if err := changed(s.db.ExecContext(ctx, `UPDATE keep_lists SET enabled=1,by_id=?,policy=?,most=?,now_on=?,versions=?,releases=?,stamp=?,settled_at=?,had=?,look_at=?,rest_until=0,trouble='',revision=revision+1 WHERE id=?`,
		l.By, policy, c.First, store.BoolInt(c.Now), versions, releases, string(stamp), ms(l.SettledAt), l.Had, ms(at), l.ID)); err != nil {
		return err
	}
	*l, err = s.lockList(ctx, l.ID)
	return err
}

// countTitles has each list say what became of its titles.
func (s *Store) countTitles(ctx context.Context, lists map[int64]*List, where string, args ...any) error {
	for _, l := range lists {
		l.Titles = map[ListState]int{}
	}
	return s.each(ctx, `SELECT list_id,state,COUNT(*) FROM keep_list_titles`+where+` GROUP BY list_id,state`, func(rows *sql.Rows) error {
		var id int64
		var state ListState
		var n int
		err := rows.Scan(&id, &state, &n)
		if l := lists[id]; l != nil {
			l.Titles[state] = n
		}
		return err
	}, args...)
}

// SwitchOffList ends a list. The leader sees to its titles one by one, before it
// begins anything else for a list (listLeaves): what nothing holds is not kept any
// more, unless somebody else wants it; what is held stays (LetGoOfLeft). A list that
// is off already changes nothing. A watchlist whose list ends does nothing from then on: it
// asks no more either, should it do both (AskFromWatchlist).
func (s Service) SwitchOffList(ctx context.Context, p Principal, id int64) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	return s.changeList(ctx, p, id, func(st *Store, l List) error {
		if !l.On {
			return nil
		}
		if err := st.stopAsking(ctx, l.Source); err != nil {
			return err
		}
		return st.switchOff(ctx, l)
	})
}

// switchOff is SwitchOffList for a list that is locked and on.
func (s *Store) switchOff(ctx context.Context, l List) error {
	l.On = false
	if _, err := s.sortList(ctx, l, ListReading{}, time.Time{}, false); err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, `UPDATE keep_lists SET enabled=0,look_at=NULL,rest_until=0,trouble='',revision=revision+1 WHERE id=?`, l.ID))
}

// AnswerList answers for all titles of a list that wait for a yes because it grew
// suddenly: with yes they are as any other title of it, and the next reading, which
// comes at once, says which of them count; with no they are stopped.
// revision is the list's as it was shown; if more have come to wait since, it is
// ErrStale.
func (s Service) AnswerList(ctx context.Context, p Principal, id, revision int64, yes bool) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	return s.changeList(ctx, p, id, func(st *Store, l List) error {
		if l.Revision != revision {
			return ErrStale
		}
		next := ListStopped
		if yes {
			next = ListBeyond
		}
		if _, err := st.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE list_id=? AND state=?`, next, id, ListAsking); err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		return changed(st.db.ExecContext(ctx, `UPDATE keep_lists SET look_at=CASE WHEN enabled=1 THEN CAST(? AS BIGINT) END,revision=revision+1 WHERE id=?`, ms(at), id))
	})
}

// LetGoOfLeft ends the list's part in the titles it wants no more and that
// stayed because something of them is held, and returns how many. Nothing is
// deleted from an account. seen is how many of them the person saw: with more it is
// ErrListChanged, and those that leave the list from then on are not among them. It goes
// through them one by one: called again after a failure it goes on.
func (s Service) LetGoOfLeft(ctx context.Context, p Principal, id int64, seen int) (n int, err error) {
	if !p.allows("sources.manage") {
		return 0, ErrForbidden
	}
	var keys []core.RatingKey
	if err := s.mayChange(ctx, p, id); err != nil {
		return 0, err
	}
	if err := s.Store.personTx(ctx, func(tx *sql.Tx) error {
		keys = nil
		st := s.Store.WithTx(tx)
		if _, err := st.lockList(ctx, id); err != nil {
			return err
		}
		return st.each(ctx, `SELECT title_key FROM keep_list_titles WHERE list_id=? AND state=? ORDER BY title_key`, func(rows *sql.Rows) error {
			var key core.RatingKey
			err := rows.Scan(&key)
			keys = append(keys, key)
			return err
		}, id, ListLeft)
	}); err != nil {
		return 0, err
	}
	if len(keys) > seen {
		return 0, ErrListChanged
	}
	for _, key := range keys {
		var did bool
		err := s.changeLists(ctx, p, func(st *Store) error {
			did = false
			l, err := st.lockList(ctx, id)
			if err != nil {
				return err
			}
			t := titleOnList{key: key}
			if err := st.db.QueryRowContext(ctx, `SELECT place,on_list,missed_at,missed FROM keep_list_titles WHERE list_id=? AND title_key=? AND state=?`, id, key, ListLeft).Scan(&t.place, &t.on, &t.since, &t.times); errors.Is(err, sql.ErrNoRows) {
				return nil // the list wants it again
			} else if err != nil {
				return err
			}
			if k, err := st.Find(ctx, key, scopeOf(key), AutoSlot); err == nil {
				if _, _, err := st.removeReason(ctx, k.ID, l.left()); err != nil {
					return err
				}
				did = true
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			switch t.state = ListBeyond; {
			case l.On && l.Now && t.times != listWasGone: // it would be kept again, also when it is only missing
				t.state = ListBefore
			case !t.on:
				return st.writeListed(ctx, id, nil, []core.RatingKey{key})
			}
			return st.writeListed(ctx, id, []titleOnList{t}, nil)
		})
		if err != nil {
			return n, err
		}
		n += store.BoolInt(did)
	}
	return n, nil
}

// Stop ends for a film, an episode or a show what p, lists and requests want of
// it, and reports whether another person or a show still keeps it. No list that
// has it now brings it back, only a person's press does. What a list has of it but
// nothing keeps yet is stopped too. ErrNotFound when there was nothing to stop.
// Nothing is deleted from an account.
func (s Service) Stop(ctx context.Context, p Principal, key core.RatingKey) (stillKept bool, err error) {
	if !p.allows("sources.manage") {
		return false, ErrForbidden
	}
	// Whoever writes what a list says of a title holds the list. One that came to
	// have this one meanwhile is locked in another try.
	for range 3 {
		if stillKept, err = s.stop(ctx, p, key); !errors.Is(err, errListMoved) {
			break
		}
	}
	return stillKept, err
}

func (s Service) stop(ctx context.Context, p Principal, key core.RatingKey) (stillKept bool, err error) {
	err = s.changeLists(ctx, p, func(st *Store) error {
		stillKept = false
		// The lists before the title (locks.go).
		lists, err := st.lockListsOf(ctx, key)
		if err != nil {
			return err
		}
		k, err := st.Find(ctx, key, scopeOf(key), AutoSlot)
		if err == nil {
			k, err = scanKeep(st.db.QueryRowContext(ctx, `UPDATE keep_titles SET revision=revision WHERE id=? RETURNING `+keepColumns, k.ID))
		}
		ended := false
		if err == nil {
			reasons, err := st.Reasons(ctx, k.ID)
			if err != nil {
				return err
			}
			for _, r := range reasons {
				if r != p.reason() && !r.ofList() && r.Reason != ReasonRequest {
					stillKept = true
					continue
				}
				if _, _, err := st.removeReason(ctx, k.ID, r); err != nil {
					return err
				}
				ended = true
			}
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		for _, id := range lists {
			n, err := changedRows(st.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE list_id=? AND title_key=? AND state<>?`, ListStopped, id, key, ListStopped))
			if err != nil {
				return err
			}
			ended = ended || n > 0
		}
		var more bool
		if err := st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_list_titles WHERE title_key=? AND state<>?)`, key, ListStopped).Scan(&more); err != nil {
			return err
		}
		switch {
		case more:
			return errListMoved
		case !ended:
			return ErrNotFound
		}
		return nil
	})
	return stillKept && err == nil, err
}

// lockListsOf locks the lists that have a title, before any row of titles (locks.go): what they
// say of it changes under that lock alone.
func (s *Store) lockListsOf(ctx context.Context, key core.RatingKey) ([]int64, error) {
	return s.readIDs(ctx, `SELECT id FROM keep_lists WHERE id IN (SELECT list_id FROM keep_list_titles WHERE title_key=?) ORDER BY id`+store.ForUpdate(store.DialectOf(s.pool)), key)
}

// LookAtList has a list read as soon as may be: something changed at its source.
// For one that is off, or that nobody switched on, it does nothing.
func (s *Store) LookAtList(ctx context.Context, source string) error {
	if err := s.listsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			return nil
		}
		return err
	}
	if asks, err := s.lookAtAsking(ctx, source); err != nil {
		return err
	} else if asks {
		s.wake(ctx)
	}
	// Every build and every sync comes by here, and hardly any has a list: only then
	// is something written.
	asked := false
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_lists WHERE source=? AND enabled=1)`, source).Scan(&asked); err != nil || !asked {
		return err
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		// Another time than before in any case: a reading that is under way began
		// before this and puts off only the time it began by.
		n, err := changedRows(tx.ExecContext(ctx, `UPDATE keep_lists SET look_at=CASE WHEN look_at<=? THEN look_at-1 ELSE CAST(? AS BIGINT) END WHERE source=? AND enabled=1`, ms(at), ms(at), source))
		if asked = err == nil && n > 0; !asked {
			return err
		}
		return s.notify(ctx, tx)
	})
	if asked && err == nil {
		s.wake(ctx)
	}
	return err
}

// shownTo is l as p is told of it: who switched it on is for the owner alone, as it is in
// the history.
func (l List) shownTo(p Principal) List {
	if !p.Owner {
		l.By = 0
	}
	return l
}

// Lists are the lists that are or were switched on and that p may see, with what
// became of their titles.
func (s Service) Lists(ctx context.Context, p Principal) (out []List, err error) {
	if !p.allows("sources.view") {
		return nil, ErrForbidden
	}
	if err := s.Store.listsReady(ctx); err != nil {
		return nil, err
	}
	err = s.Store.snapshot(ctx, func(st *Store) error {
		lists := map[int64]*List{}
		if err := st.each(ctx, `SELECT `+listColumns+` FROM keep_lists`, func(rows *sql.Rows) error {
			l, err := scanList(rows)
			lists[l.ID] = &l
			return err
		}); err != nil {
			return err
		}
		if err := st.countTitles(ctx, lists, ""); err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(lists)) {
			out = append(out, lists[id].shownTo(p))
		}
		return nil
	})
	return slices.DeleteFunc(out, func(l List) bool { return s.sees(ctx, p, l.Source) != nil }), err
}

// ListSource is what a source is now, for the page of a collection or of a viewer.
type ListSource struct {
	Source, Name string
	Titles       int
	NeverRead    bool    // some of it was never read: only all of it can be chosen
	Why          ListWhy // it cannot be kept now; empty if it can
	List         *List   // nil if it was never switched on
}

// SourceNow is what a source is now. ErrListSource if it is written in no known way.
func (s Service) SourceNow(ctx context.Context, p Principal, source string) (ListSource, error) {
	if !p.allows("sources.view") {
		return ListSource{}, ErrForbidden
	}
	if err := s.sees(ctx, p, source); err != nil {
		return ListSource{}, err
	}
	if s.ReadSource == nil {
		return ListSource{}, ErrListUnread
	}
	out := ListSource{Source: source}
	l, err := s.Store.ListAt(ctx, source)
	if err == nil {
		out.List, out.Name = &l, l.Name
		err = s.Store.countTitles(ctx, map[int64]*List{l.ID: &l}, ` WHERE list_id=?`, l.ID)
		l = l.shownTo(p)
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return ListSource{}, err
	}
	in, err := s.ReadSource(ctx, source)
	out.Name = cmp.Or(in.Name, out.Name)
	var unread *UnreadError
	switch {
	case err == nil:
		out.Titles, out.NeverRead = len(distinct(in.Titles)), in.Stamp.unread()
	case errors.Is(err, ErrListSource):
		return ListSource{}, err
	case errors.Is(err, ErrListGone):
		out.Why = ListGone
	case errors.As(err, &unread):
		out.Why = unread.Why
	case errors.Is(err, ErrListUnread):
		out.Why = ListNotRead
	default:
		return ListSource{}, err
	}
	return out, nil
}

// ListTitles are up to n titles of a list in one state, after a key and in the order of
// their keys, which does not change with the list. ErrNotFound for a list that p may not
// see.
func (s Service) ListTitles(ctx context.Context, p Principal, id int64, state ListState, after core.RatingKey, n int) (out []core.RatingKey, err error) {
	if !p.allows("sources.view") {
		return nil, ErrForbidden
	}
	if _, err := s.seen(ctx, p, id); err != nil {
		return nil, err
	}
	err = s.Store.each(ctx, `SELECT title_key FROM keep_list_titles WHERE list_id=? AND state=? AND title_key>? ORDER BY title_key`+limit(n), func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		out = append(out, key)
		return err
	}, id, state, after)
	return out, err
}

// AllowAgain takes back that a title was stopped, for one list. The person asks for the
// title, so the list has it as one that was said yes to: the next reading, which comes
// at once, says whether it counts. A list that is off forgets it. ErrNotFound if the
// title is not stopped for the list.
func (s Service) AllowAgain(ctx context.Context, p Principal, id int64, key core.RatingKey) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	return s.changeList(ctx, p, id, func(st *Store, l List) error {
		change, args := `DELETE FROM keep_list_titles`, []any{}
		if l.On {
			change, args = `UPDATE keep_list_titles SET state=?,after_at=0,missed_at=0,missed=0`, []any{ListBeyond}
		}
		n, err := changedRows(st.db.ExecContext(ctx, change+` WHERE list_id=? AND title_key=? AND state=?`, append(args, id, key, ListStopped)...))
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if !l.On {
			return nil
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		return changed(st.db.ExecContext(ctx, `UPDATE keep_lists SET look_at=? WHERE id=?`, ms(at), id))
	})
}

// ListsAsk is how many lists that p may see have titles that wait for a yes.
func (s Service) ListsAsk(ctx context.Context, p Principal) (n int, err error) {
	if err := s.Store.listsReady(ctx); errors.Is(err, ErrPending) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	var sources []string
	err = s.Store.each(ctx, `SELECT source FROM keep_lists l WHERE EXISTS(SELECT 1 FROM keep_list_titles t WHERE t.list_id=l.id AND t.state='asking')`, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		sources = append(sources, source)
		return err
	})
	for _, source := range sources {
		if s.sees(ctx, p, source) == nil {
			n++
		}
	}
	return n, err
}

// changeLists runs a person's change of lists in one transaction, tells of it
// under their name and wakes the leader.
func (s Service) changeLists(ctx context.Context, p Principal, change func(*Store) error) error {
	if err := s.Store.listsReady(ctx); err != nil {
		return err
	}
	if err := s.asOne(ctx, func(st *Store) error {
		st.by = p.ID
		if err := change(st); err != nil {
			return err
		}
		st.tellList()
		return nil
	}); err != nil {
		return fmt.Errorf("keep: change lists: %w", err)
	}
	return nil
}

// asOne runs a change of a person's in one transaction, tells of it once, and wakes the
// leader. change can run twice (personTx).
func (s Service) asOne(ctx context.Context, change func(*Store) error) error {
	err := s.Store.personTx(ctx, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		st.quiet = true
		if err := change(st); err != nil {
			return err
		}
		return s.Store.notify(ctx, tx)
	})
	if err == nil {
		s.Store.wake(ctx)
	}
	return err
}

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
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A list (a watchlist, a collection from outside) that is switched on keeps
// what is on it: it is one more reason of ordinary keeps. keep_lists has the
// lists, keep_list_titles what each one has and what became of it (ListState).
const (
	listStep     = 50
	listRankStep = 51
	// listVersionsStep has versions: those that a list keeps its titles in (ListVersion), or
	// nothing while it goes by the household (List.Versions).
	listVersionsStep = importIntoStep
	// listReleasesStep has releases: since when a list of films keeps only what comes out later,
	// 0 for any other list (List.Releases).
	listReleasesStep = importIntoStep
	// listLookEvery is how often a list is read when nothing tells of a change
	// (LookAtList). It is a reading of what Ether has stored.
	listLookEvery = time.Hour
	// listOldAfter is how long the sources of a list can give nothing new before that
	// is told as its trouble: a collection is built once a week at the least.
	listOldAfter = 14 * 24 * time.Hour
)

// ListVersionsStep is what every server has to know before a list names versions: an older
// one that leads would keep its titles as if it had not.
const ListVersionsStep = listVersionsStep

const listVersionColumns = `
ALTER TABLE keep_lists ADD COLUMN versions TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_lists ADD COLUMN releases BIGINT NOT NULL DEFAULT 0;`

func init() {
	// A list's row stays when it is switched off (enabled): what was stopped by
	// hand and what is still held are told by its titles. source is who can read
	// it, in the reader's own words; by_id who switched it on; policy how much of
	// a show it keeps; most how many of its first titles count, 0 for all;
	// now_on that only those count that are added from now on.
	// stamp is that of its last new reading (ListStamp), stamped_at when that was and
	// had how many titles it had then; read_at when it was last read, new or not, and
	// name what a person called it by then; settled_at when its beginning was over (List.SettledAt), 0 until then.
	// revision is the version of the list: a person's choice raises it, and so do
	// titles that begin to wait for a yes. Nothing that began at another one is
	// written. asked is the one at which they began to wait while none did, so that
	// the owner is told once of a question. trouble is why it does not go on
	// (ListTrouble), rest_until until when none of its titles is kept.
	//
	// Of a title: place is where it was on the list while it waited; on_list that
	// the last reading had it; missed_at and missed since when and how often it is
	// missing (missing); after_at until when it is put off.
	//
	// A job's rank is 0 when a person wants its title, 1 when only lists do
	// (rankSQL): people come first. Its index has a step of its own, so that it is
	// built while the server runs.
	store.Register("keep", listStep, `
CREATE TABLE keep_lists(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 source TEXT NOT NULL UNIQUE,
 enabled INTEGER NOT NULL DEFAULT 1,
 by_id INTEGER NOT NULL DEFAULT 0,
 policy TEXT NOT NULL,
 most INTEGER NOT NULL DEFAULT 0,
 now_on INTEGER NOT NULL DEFAULT 0,
 stamp TEXT NOT NULL DEFAULT '',
 stamped_at BIGINT NOT NULL DEFAULT 0,
 settled_at BIGINT NOT NULL DEFAULT 0,
 had INTEGER NOT NULL DEFAULT 0,
 name TEXT NOT NULL DEFAULT '',
 read_at BIGINT NOT NULL DEFAULT 0,
 look_at BIGINT,
 rest_until BIGINT NOT NULL DEFAULT 0,
 trouble TEXT NOT NULL DEFAULT '',
 revision INTEGER NOT NULL DEFAULT 1,
 asked INTEGER NOT NULL DEFAULT 0,
 created_at BIGINT NOT NULL
);
CREATE TABLE keep_list_titles(
 list_id INTEGER NOT NULL REFERENCES keep_lists(id) ON DELETE CASCADE,
 title_key INTEGER NOT NULL,
 place INTEGER NOT NULL,
 state TEXT NOT NULL,
 on_list INTEGER NOT NULL DEFAULT 1,
 missed_at BIGINT NOT NULL DEFAULT 0,
 missed INTEGER NOT NULL DEFAULT 0,
 after_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(list_id,title_key)
);
CREATE INDEX keep_list_titles_key ON keep_list_titles(title_key);
CREATE INDEX keep_list_titles_state ON keep_list_titles(list_id,state,title_key);
CREATE INDEX keep_list_titles_waiting ON keep_list_titles(place,list_id) WHERE state='waiting';
CREATE INDEX keep_list_titles_asking ON keep_list_titles(list_id) WHERE state='asking';
CREATE INDEX keep_list_titles_leaving ON keep_list_titles(list_id,title_key) WHERE state='leaving';
CREATE INDEX keep_list_titles_after ON keep_list_titles(after_at) WHERE after_at>0;
ALTER TABLE keep_jobs ADD COLUMN rank INTEGER NOT NULL DEFAULT 0;
`+historyListColumns)
	store.Register("keep", listRankStep, `
CREATE INDEX keep_jobs_rank ON keep_jobs(rank,due_at,id) WHERE due_at IS NOT NULL;
`)
}

// ListTrouble is why a list does not go on by itself just now.
type ListTrouble string

const (
	ListFine      ListTrouble = ""
	ListUnread    ListTrouble = "unread"     // its source could not be read
	ListNeverRead ListTrouble = "never-read" // one of its sources was never read, or not to its end: nothing goes
	ListOld       ListTrouble = "old"        // one of its sources was not read anew for long
	ListNoProfile ListTrouble = "no-profile" // there is no profile to keep its titles with
	ListRests     ListTrouble = "rests"      // the viewer of a watchlist that asks is switched off
)

// ListVersion is a version that a list names. Name is what the household called it then, for
// a page once the settings do not have it any more.
type ListVersion struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// List is a list that keeps titles.
type List struct {
	ID     int64
	Source string // whose it is and which, in the words of its reader
	On     bool
	By     int64  // who switched it on, whose profile its titles get
	Shows  Policy // how much of a show it keeps; a show somebody wants already stays as it is
	Now    bool   // only what is added from now on counts
	// Releases is, for a list of films with Now, when it was switched on to keep only what comes
	// out after that day, whenever it was read first. Zero for a list that goes by the reading.
	Releases time.Time
	First    int // only so many of its first titles; 0 for all
	// Versions are those that a title is kept in which the list brings and nobody keeps yet, as
	// they were chosen; none for those of the household (Service.InVersions).
	Versions []ListVersion
	// SettledAt is when its sources had all been read anew since it was switched on,
	// zero until then: what turns up before and by that reading was there from the
	// beginning, and was only not told yet. Where nothing is gathered, its first reading
	// is that (ListReading.Settled).
	SettledAt time.Time
	// Name is what a person calls the collection or the viewer, as of ReadAt: also of
	// one that is gone. NewAt is when all its sources had last been read anew.
	Name          string
	ReadAt, NewAt time.Time
	Had           int // how many titles it had at its last new reading
	Trouble       ListTrouble
	Revision      int64
	CreatedAt     time.Time
	// Titles counts its titles by what became of them.
	Titles map[ListState]int

	lookAt int64     // when it was to be read, as it was stored
	stamp  ListStamp // of its last new reading; none since it was switched on: empty
}

// ListReading is what a list has: its films and shows in its order. Nobody has to
// know whether that is all: what it has counts at once, and what it does not have only
// after several new ones (missing), unless the list says who took it off (Exact).
type ListReading struct {
	Name   string // of the collection or the viewer
	Titles []core.RatingKey
	Stamp  ListStamp
	// Settled: nothing of this list is still being gathered, so that the reading a
	// person confirms is its whole beginning (List.SettledAt).
	Settled bool
	// Longer: it goes on after Titles, and nobody knows with what (absent). InOrder: what
	// is there comes after all of them.
	Longer, InOrder bool
	// Gaps: some of what is on it is missing, and nobody knows where (absent).
	Gaps bool
	// Here: nothing of it comes from outside, so that it can be old and right.
	Here bool
	// Later are titles that are on it and that it does not show yet, as a film that is not
	// out: none is added by that, and none that the list knows is missing.
	Later []core.RatingKey
	// Out is when the films of a TMDB collection come out. One without a date is not there.
	Out map[core.RatingKey]time.Time
	// Exact: what a person put on it, and nobody took off, is in Titles or in Hidden, which
	// are those that it does not show just now. So what is in neither was taken off by a
	// person. Nobody can say that of a list from outside.
	Exact  bool
	Hidden []core.RatingKey
}

const listColumns = `id,source,enabled,by_id,policy,most,now_on,stamp,stamped_at,settled_at,had,name,read_at,trouble,COALESCE(look_at,0),revision,created_at,versions,releases`

func scanList(row interface{ Scan(...any) error }) (List, error) {
	var l List
	var on, now, stamped, settled, read, created, releases int64
	var policy, stamp, versions string
	err := row.Scan(&l.ID, &l.Source, &on, &l.By, &policy, &l.First, &now, &stamp, &stamped, &settled, &l.Had, &l.Name, &read, &l.Trouble, &l.lookAt, &l.Revision, &created, &versions, &releases)
	if errors.Is(err, sql.ErrNoRows) {
		return List{}, ErrNotFound
	}
	if err != nil {
		return List{}, err
	}
	var shows ShowPolicy
	if err := json.Unmarshal([]byte(policy), &shows); err != nil {
		return List{}, fmt.Errorf("keep: list %d: %w", l.ID, err)
	}
	if stamp != "" {
		if err := json.Unmarshal([]byte(stamp), &l.stamp); err != nil {
			return List{}, fmt.Errorf("keep: list %d: %w", l.ID, err)
		}
	}
	if versions != "" {
		if err := json.Unmarshal([]byte(versions), &l.Versions); err != nil {
			return List{}, fmt.Errorf("keep: list %d: %w", l.ID, err)
		}
	}
	l.Now, l.NewAt, l.ReadAt = now != 0, fromMS(stamped), fromMS(read)
	if releases != 0 {
		l.Releases = fromMS(releases)
	}
	l.On, l.Shows, l.SettledAt, l.CreatedAt = on != 0, shows.Policy, fromMS(settled), fromMS(created)
	return l, nil
}

// reason is why the list's titles are kept, and left why those are that it wants no
// more.
func (l List) reason() Reason {
	return Reason{Reason: ReasonList, Source: strconv.FormatInt(l.ID, 10)}
}

func (l List) left() Reason { return Reason{Reason: ReasonLeft, Source: l.reason().Source} }

// listsReady is nil once lists can keep titles.
func (s *Store) listsReady(ctx context.Context) error {
	ok, err := s.applied(ctx, "keep", renumberStep, everHeldStep, showReasonsStep, showPassStep, seasonTurnStep, listStep, listRankStep, listVersionsStep, listReleasesStep)
	if err == nil && !ok {
		err = ErrPending
	}
	return err
}

// lockList locks a list. It comes before every title: whoever changes what
// became of a list's title holds its list (locks.go).
func (s *Store) lockList(ctx context.Context, id int64) (List, error) {
	return scanList(s.db.QueryRowContext(ctx, `SELECT `+listColumns+` FROM keep_lists WHERE id=?`+store.ForUpdate(store.DialectOf(s.pool)), id))
}

// errListMoved is work for a list that began before a person chose something else
// for it. Nothing of it is written, and the next piece goes by the new choice.
var errListMoved = fmt.Errorf("keep: the list is not as it was: %w", ErrStale)

// lockListAt is lockList for work that began with l (errListMoved).
func (s *Store) lockListAt(ctx context.Context, l List) (List, error) {
	now, err := s.lockList(ctx, l.ID)
	if errors.Is(err, ErrNotFound) || err == nil && now.Revision != l.Revision {
		return List{}, errListMoved
	}
	return now, err
}

// titleOnList is a title of a list as it is stored.
type titleOnList struct {
	key   core.RatingKey
	place int
	state ListState
	on    bool
	missing
}

// ReadList makes what a reading of l says the list's, in one transaction of the
// leader, and reports whether some title has another state; errListMoved if a person
// chose something else for the list since l was read. It writes only rows of the
// list that differ, and the place of a title only while that waits: it is the order
// they are kept in. Its keeps are not touched: one that the list wants no more is
// seen to by itself, as is one that it has again (Lists).
func (s *Store) ReadList(ctx context.Context, l List, in ListReading) (changes bool, err error) {
	err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		now, err := st.lockListAt(ctx, l)
		if err != nil {
			return err
		}
		if !now.On {
			return errListMoved
		}
		changes, err = st.takeIn(ctx, now, in, l.lookAt, false)
		return err
	})
	return changes && err == nil, err
}

// takeIn is ReadList for a list that is locked. lookAt is when the reading was due.
// confirmed: a person saw what is on the list and said yes to it, so that nothing of
// it is asked about.
func (s *Store) takeIn(ctx context.Context, l List, in ListReading, lookAt int64, confirmed bool) (changes bool, err error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, err
	}
	sorted, err := s.sortList(ctx, l, in, at, confirmed)
	if err != nil {
		return false, err
	}
	news, trouble := in.Stamp.beside(l.stamp), l.trouble(in, at)
	// Without a profile the titles that wait go on waiting for one (keepListed).
	set, args := `read_at=?,name=?,trouble=CASE WHEN trouble=? AND EXISTS(SELECT 1 FROM keep_list_titles t WHERE t.list_id=keep_lists.id AND t.state='waiting') THEN trouble ELSE ? END,look_at=CASE WHEN look_at=? THEN CAST(? AS BIGINT) ELSE look_at END`, []any{ms(at), cmp.Or(in.Name, l.Name), ListNoProfile, trouble, lookAt, ms(at.Add(listLookEvery))}
	if _, settled := l.begins(in, confirmed, at); !settled.Equal(l.SettledAt) {
		set, args = set+`,settled_at=?`, append(args, ms(settled))
	}
	if news != listSame {
		stamp, err := json.Marshal(in.Stamp)
		if err != nil {
			return false, err
		}
		set, args = set+`,stamp=?,stamped_at=?`, append(args, string(stamp), ms(at))
	}
	if news != listSame || confirmed {
		set, args = set+`,had=?`, append(args, sorted.titles)
	}
	if sorted.asks { // what a person is asked is another question now
		set += `,revision=revision+1`
		if !sorted.asked {
			set += `,asked=revision+1`
		}
	}
	if sorted.changes || l.Trouble != trouble {
		s.tellList()
	}
	return sorted.changes, changed(s.db.ExecContext(ctx, `UPDATE keep_lists SET `+set+` WHERE id=?`, append(args, l.ID)...))
}

// trouble is what is the matter with the sources of l by a reading of it at at.
func (l List) trouble(in ListReading, at time.Time) ListTrouble {
	switch {
	case in.Stamp.unread():
		return ListNeverRead
	case in.Stamp.beside(l.stamp) == listSame && !in.Here && at.Sub(l.NewAt) >= listOldAfter:
		return ListOld
	}
	return ListFine
}

// sortedList is what sortList did.
type sortedList struct {
	titles  int  // of the reading
	changes bool // titles have another state
	asks    bool // titles began to wait for a yes
	asked   bool // some did before
}

// sortList gives every title of the list l, which is locked, and of a reading its
// next state (nextListed). A list that is being switched off is read as one without any
// title, and all of them are gone at once.
func (s *Store) sortList(ctx context.Context, l List, in ListReading, at time.Time, confirmed bool) (out sortedList, err error) {
	rows := map[core.RatingKey]titleOnList{}
	if err := s.each(ctx, `SELECT title_key,place,state,on_list,missed_at,missed FROM keep_list_titles WHERE list_id=?`, func(r *sql.Rows) error {
		var t titleOnList
		err := r.Scan(&t.key, &t.place, &t.state, &t.on, &t.since, &t.times)
		rows[t.key] = t
		return err
	}, l.ID); err != nil {
		return out, err
	}
	places := map[core.RatingKey]int{}
	for _, key := range in.Titles {
		if _, twice := places[key]; !twice && (key.Kind() == core.KindMovie || key.Kind() == core.KindShow) {
			places[key] = len(places)
		}
	}
	out.titles = len(places)
	kept := 0
	for _, t := range rows {
		if t.state == ListKept {
			kept++
		}
	}
	counted := l.counted(in, places, kept, func(key core.RatingKey) ListState { return rows[key].state })
	news, anew := in.Stamp.beside(l.stamp), 0
	imports, _ := l.begins(in, confirmed, at)
	imports = imports || confirmed && !l.Now
	var unsure []core.RatingKey // that have waited and are not to be kept: they can have left it before
	for key := range places {
		if _, known := rows[key]; !known {
			rows[key] = titleOnList{key: key}
			anew++
		}
	}
	for key, t := range rows {
		if (t.state == ListWaiting || t.state == ListBeyond) && !counted(key) {
			unsure = append(unsure, key)
		}
	}
	left, err := s.leftByList(ctx, l, unsure)
	if err != nil {
		return out, err
	}
	asks := grewSuddenly(l.Had, anew)
	later := map[core.RatingKey]bool{}
	for _, key := range in.Later {
		_, on := places[key]
		later[key] = !on
	}
	var write []titleOnList
	var gone []core.RatingKey
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		t := rows[key]
		out.asked = out.asked || t.state == ListAsking
		if t.state == ListStopped {
			continue
		}
		place, on := places[key]
		f := listFacts{state: t.state, on: on, counts: counted(key), imports: imports, asks: asks, now: l.Now, back: t.times == listWasGone, left: left[key]}
		if !l.Releases.IsZero() {
			f.byRelease(l.Releases, in.Out[key])
		}
		// What is kept is missing also while it is only not among the first ones.
		var away missing
		if !later[key] && !(f.releases && t.state == ListBefore) && (!on || !f.counts && t.state == ListKept) {
			news := in.absent(news, l.First, on)
			away = t.missing.after(news, at)
			// What is not there at the beginning is added when it comes.
			begins := confirmed && l.Now && !in.Longer && (t.state == ListLeft || t.state == ListLeaving || t.state == ListBefore)
			f.gone = !l.On || begins || in.gone(key, t.missing, away, news, at)
		}
		state, _ := nextListed(f)
		// What has left, or is about to, is counted on, until it was gone.
		if state == ListLeaving || state == ListLeft {
			switch {
			case on || !l.On:
				away = missing{}
			case f.gone:
				away.times = listWasGone
			}
		}
		next := titleOnList{key: key, place: t.place, state: state, on: on, missing: away}
		if on && (state == ListWaiting || state == ListAsking) {
			next.place = place
		}
		switch {
		case state == "":
			gone = append(gone, key)
		case next != t:
			write = append(write, next)
		}
		out.changes = out.changes || state != t.state
		out.asks = out.asks || state == ListAsking && t.state != ListAsking
	}
	return out, s.writeListed(ctx, l.ID, write, gone)
}

// leftByList are those of keys that the list keeps and wants no more.
func (s *Store) leftByList(ctx context.Context, l List, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := map[core.RatingKey]bool{}
	r := l.left()
	for part := range slices.Chunk(keys, membersPage) {
		if err := s.each(ctx, `SELECT k.title_key FROM keep_titles k JOIN keep_reasons r ON r.keep_id=k.id WHERE k.title_key IN (`+marks(len(part))+`) AND r.reason=? AND r.source=?`, func(rows *sql.Rows) error {
			var key core.RatingKey
			err := rows.Scan(&key)
			out[key] = true
			return err
		}, append(anys(part), r.Reason, r.Source)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// writeListed writes rows of a list's titles and deletes others. A title in
// another state is not put off any more. One that a person stopped stays as it is.
func (s *Store) writeListed(ctx context.Context, list int64, rows []titleOnList, gone []core.RatingKey) error {
	for part := range slices.Chunk(rows, membersPage) {
		args := make([]any, 0, 7*len(part))
		for _, t := range part {
			args = append(args, list, t.key, t.place, t.state, store.BoolInt(t.on), t.since, t.times)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_list_titles(list_id,title_key,place,state,on_list,missed_at,missed) VALUES `+values(len(part), 7)+`
 ON CONFLICT(list_id,title_key) DO UPDATE SET after_at=CASE WHEN keep_list_titles.state=excluded.state THEN keep_list_titles.after_at ELSE 0 END,
 place=excluded.place,state=excluded.state,on_list=excluded.on_list,missed_at=excluded.missed_at,missed=excluded.missed WHERE keep_list_titles.state<>'`+string(ListStopped)+`'`, args...); err != nil {
			return err
		}
	}
	for part := range slices.Chunk(gone, membersPage) {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_list_titles WHERE list_id=? AND state<>'`+string(ListStopped)+`' AND title_key IN (`+marks(len(part))+`)`, append([]any{list}, anys(part)...)...); err != nil {
			return err
		}
	}
	return nil
}

// tellListed tells in the history of what a list does with a title.
func (s *Store) tellListed(ctx context.Context, r Reason, event string, key core.RatingKey) error {
	e := HistoryEvent{Title: key, Event: event}
	if err := s.tellReason(ctx, &e, r); err != nil {
		return err
	}
	return s.recordNow(ctx, e)
}

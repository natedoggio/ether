package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A request is the question whether a title is to be kept for the people who ask for
// it. Nothing is searched for or kept before somebody who may says yes. Then the title
// is kept for each of them (ReasonRequest), as if they had kept it themselves.
//
// keep_requests has one row for a title, however many ask, and keep_request_people one
// for each of them, with the answer they got. Whether a request is open, since when, and
// when it was answered last, follows from its people alone (settleRequests).
const (
	requestStep      = 55
	requestIndexStep = 56
	// AsksOpen is how many titles a person can ask for at a time: enough for what somebody
	// picks in one evening, and still a list that can be read through by who answers. One
	// that waits costs no request.
	AsksOpen = 50
	// MaxRequestWord bounds what is said with a no.
	MaxRequestWord = 280
)

// RequestStep is the version of Keep's schema every server has to know before a request
// is answered with yes.
const RequestStep = requestIndexStep

func init() {
	// Of a request: revision is raised with every change of its people. opened_at is
	// since when it is open, 0 if it is not, and answered_at when somebody last got an
	// answer. news is since when it is news for whoever can answer, 0 once it was seen
	// (requestsAsk).
	//
	// Of a person: via is how they asked (Asked.Via). wish is how much of a show they
	// asked for, empty for a film. word is what was said with a no. told is when they
	// were told of the answer, 0 if they were not.
	//
	// keep_ask_lists are the watchlists that ask for what their viewers add, and
	// keep_ask_titles what became of their titles, with the columns of keep_lists and
	// keep_list_titles. They are no rows of those: a server that knows no requests would
	// keep what is on them.
	store.Register("keep", requestStep, `
CREATE TABLE keep_requests(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 title_key INTEGER NOT NULL UNIQUE,
 revision INTEGER NOT NULL DEFAULT 1,
 opened_at BIGINT NOT NULL DEFAULT 0,
 answered_at BIGINT NOT NULL DEFAULT 0,
 news BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE keep_request_people(
 request_id INTEGER NOT NULL REFERENCES keep_requests(id) ON DELETE CASCADE,
 viewer_id INTEGER NOT NULL,
 via TEXT NOT NULL,
 wish TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL,
 asked_at BIGINT NOT NULL,
 answered_at BIGINT NOT NULL DEFAULT 0,
 answered_by INTEGER NOT NULL DEFAULT 0,
 word TEXT NOT NULL DEFAULT '',
 told BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(request_id,viewer_id)
);
CREATE TABLE keep_ask_lists(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 viewer_id INTEGER NOT NULL UNIQUE,
 source TEXT NOT NULL UNIQUE,
 stamp TEXT NOT NULL DEFAULT '',
 stamped_at BIGINT NOT NULL DEFAULT 0,
 settled_at BIGINT NOT NULL DEFAULT 0,
 read_at BIGINT NOT NULL DEFAULT 0,
 look_at BIGINT NOT NULL DEFAULT 0,
 trouble TEXT NOT NULL DEFAULT '',
 created_at BIGINT NOT NULL
);
CREATE TABLE keep_ask_titles(
 list_id INTEGER NOT NULL REFERENCES keep_ask_lists(id) ON DELETE CASCADE,
 title_key INTEGER NOT NULL,
 place INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL,
 missed_at BIGINT NOT NULL DEFAULT 0,
 missed INTEGER NOT NULL DEFAULT 0,
 after_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(list_id,title_key)
);
`)
	store.Register("keep", requestIndexStep, `
CREATE INDEX keep_requests_open ON keep_requests(opened_at,id) WHERE opened_at>0;
CREATE INDEX keep_requests_answered ON keep_requests(answered_at,id) WHERE answered_at>0;
CREATE INDEX keep_request_people_viewer ON keep_request_people(viewer_id,state);
CREATE INDEX keep_ask_titles_waiting ON keep_ask_titles(list_id,place) WHERE state='waiting';
CREATE INDEX keep_ask_titles_after ON keep_ask_titles(after_at) WHERE after_at>0;
CREATE INDEX keep_ask_titles_key ON keep_ask_titles(title_key);
`)
	// The lock comes before the first row, and one purge and one merge have both tables.
	// Whether a watchlist asks is chosen for one viewer, not for whom they become.
	tables := []string{"keep_ask_lists", "keep_request_people"}
	askNoMore := func(ctx context.Context, tx *sql.Tx, viewer int64) error {
		if err := lockRequests(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM keep_ask_lists WHERE viewer_id=?`, viewer)
		return err
	}
	store.RegisterViewerPurge("keep", tables, func(ctx context.Context, tx *sql.Tx, viewer int64) error {
		if err := askNoMore(ctx, tx, viewer); err != nil {
			return err
		}
		return changeAskers(ctx, tx, `viewer_id=?`, []any{viewer}, func() error {
			_, err := tx.ExecContext(ctx, `DELETE FROM keep_request_people WHERE viewer_id=?`, viewer)
			return err
		})
	})
	store.RegisterViewerMerge("keep", tables, func(ctx context.Context, tx *sql.Tx, from, into int64) error {
		if err := askNoMore(ctx, tx, from); err != nil {
			return err
		}
		return changeAskers(ctx, tx, `viewer_id=?`, []any{from}, func() error {
			return moveAskers(ctx, tx, "viewer_id", "request_id", from, into)
		})
	})
}

var (
	// ErrKeptAlready: the title is kept already, as far as it is asked for.
	ErrKeptAlready = errors.New("keep: the title is kept already")
	// ErrAsksFull: the person has AsksOpen open requests.
	ErrAsksFull = errors.New("keep: too many open requests")
	// ErrAnsweredNo: the person asked before, and the answer was no.
	ErrAnsweredNo = errors.New("keep: the request was answered with no")
	// ErrAnswer: a yes has a profile and how much of a show, a no has a word.
	ErrAnswer = errors.New("keep: no such answer to a request")
	errAsk    = errors.New("keep: a viewer asks for a film or a show")
)

// RequestState is what became of a person's request.
type RequestState string

const (
	RequestOpen     RequestState = "open"
	RequestApproved RequestState = "approved"
	RequestDeclined RequestState = "declined"
)

// Asked is how a person asks for a title.
type Asked struct {
	// Via is the way it came in: one word in the form of a code, as "watchlist".
	// Nothing here goes by it.
	Via string
	// Shows is how much of a show it is for, nil for all of it and what is to come.
	Shows *Policy
}

// Request is a title that people ask for, or asked for.
type Request struct {
	ID                   int64
	Title                core.RatingKey
	Revision             int64
	OpenedAt, AnsweredAt time.Time // zero if it is not open, or was never answered
	New                  bool      // nobody who can answer has seen it
	People               []Asker   // those who asked first come first
	// Kept is the title's own place on the kept list, 0 for one that is not kept, and
	// Profile what it is kept with, or would be after a yes; empty if there is none.
	Kept    ListStatus
	Profile string
}

// Asker is one person's part in a request.
type Asker struct {
	Viewer              int64 // 0 if whoever reads it may not see that viewer
	Name                string
	CannotSee           bool // they are switched off, or may not see the title any more; never for a Viewer of 0
	Via                 string
	Wish                Policy // of a show
	State               RequestState
	AskedAt, AnsweredAt time.Time
	By                  int64  // who answered, for the owner alone
	Word                string // what was said with a no
}

func (a Asker) reason() Reason {
	return Reason{Reason: ReasonRequest, Source: strconv.FormatInt(a.Viewer, 10)}
}

// requestsReady is nil once people can ask.
func (s *Store) requestsReady(ctx context.Context) error {
	if err := s.listsReady(ctx); err != nil {
		return err
	}
	ok, err := s.applied(ctx, "keep", requestStep, requestIndexStep, versionStep)
	if err == nil && !ok {
		err = ErrPending
	}
	return err
}

// lockRequests is taken by whoever changes requests, after a list and before a title
// (locks.go). It is one lock for all of them, for what goes by several: how many a
// person has open.
func lockRequests(ctx context.Context, tx *sql.Tx) error {
	d, err := store.ViewerTransactionDialect(ctx, tx)
	if err != nil {
		return err
	}
	return store.LockKey(ctx, d, tx, "keep/requests")
}

// lockAsks is lockRequests with the time.
func (s *Store) lockAsks(ctx context.Context) (time.Time, error) {
	tx, ok := s.db.(*sql.Tx)
	if !ok {
		return time.Time{}, errors.New("keep: requests are changed in a transaction")
	}
	if err := lockRequests(ctx, tx); err != nil {
		return time.Time{}, err
	}
	return s.DatabaseTime(ctx)
}

// changeAskers has change write people of requests, and settles the requests of those
// whom where selects.
func changeAskers(ctx context.Context, tx *sql.Tx, where string, args []any, change func() error) error {
	if err := lockRequests(ctx, tx); err != nil {
		return err
	}
	ids, err := requestIDs(ctx, tx, `SELECT DISTINCT request_id FROM keep_request_people WHERE `+where+` ORDER BY request_id`, args...)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := change(); err != nil {
		return err
	}
	return settleRequests(ctx, tx, time.Now(), ids...)
}

func requestIDs(ctx context.Context, q querier, query string, args ...any) (ids []int64, err error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// settleRequests makes requests what their people make of them, after those changed: one
// without any goes, and one that somebody waits for is open since the first of them
// asked. One that opens is news of its own, until it is seen (SeeRequests), answered or
// taken back.
func settleRequests(ctx context.Context, q querier, now time.Time, ids ...int64) error {
	const open = `(SELECT MIN(p.asked_at) FROM keep_request_people p WHERE p.request_id=keep_requests.id AND p.state='` + string(RequestOpen) + `')`
	for part := range slices.Chunk(ids, membersPage) {
		in, args := ` id IN (`+marks(len(part))+`)`, anys(part)
		if _, err := q.ExecContext(ctx, `DELETE FROM keep_requests WHERE`+in+` AND NOT EXISTS(SELECT 1 FROM keep_request_people p WHERE p.request_id=keep_requests.id)`, args...); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE keep_requests SET revision=revision+1,
 news=CASE WHEN `+open+` IS NULL THEN 0 WHEN opened_at=0 THEN CAST(? AS BIGINT) ELSE news END,
 opened_at=COALESCE(`+open+`,0),
 answered_at=(SELECT MAX(p.answered_at) FROM keep_request_people p WHERE p.request_id=keep_requests.id) WHERE`+in,
			append([]any{ms(now)}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// moveAskers gives people's rows another value in one column of their key. Of two that
// become one the row that waits for an answer stays, else the one that was there.
func moveAskers(ctx context.Context, tx *sql.Tx, column, other string, from, to int64) error {
	twin := `EXISTS(SELECT 1 FROM keep_request_people t WHERE t.` + column + `=? AND t.` + other + `=keep_request_people.` + other
	const waits = `state='` + string(RequestOpen) + `'`
	for _, w := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM keep_request_people WHERE ` + column + `=? AND NOT ` + waits + ` AND ` + twin + ` AND t.` + waits + `)`, []any{to, from}},
		{`DELETE FROM keep_request_people WHERE ` + column + `=? AND ` + twin + `)`, []any{from, to}},
		{`UPDATE keep_request_people SET ` + column + `=? WHERE ` + column + `=?`, []any{to, from}},
	} {
		if _, err := tx.ExecContext(ctx, w.query, w.args...); err != nil {
			return fmt.Errorf("keep: move requests: %w", err)
		}
	}
	return nil
}

// RekeyRequests moves what is asked for a title that has another key now, in the
// transaction that moves the title. Two requests that are for one title then become one.
func RekeyRequests(ctx context.Context, tx *sql.Tx, from, to core.RatingKey) error {
	if from == to {
		return nil
	}
	if err := lockRequests(ctx, tx); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM keep_ask_titles WHERE title_key=? AND EXISTS(SELECT 1 FROM keep_ask_titles t WHERE t.title_key=? AND t.list_id=keep_ask_titles.list_id)`,
		`UPDATE keep_ask_titles SET title_key=? WHERE title_key=?`,
	} {
		args := []any{int64(from), int64(to)}
		if strings.HasPrefix(q, "UPDATE") {
			slices.Reverse(args)
		}
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return fmt.Errorf("keep: move what a watchlist asks: %w", err)
		}
	}
	ids, err := requestIDs(ctx, tx, `SELECT id FROM keep_requests WHERE title_key IN (?,?) ORDER BY CASE WHEN title_key=? THEN 0 ELSE 1 END`, int64(from), int64(to), int64(from))
	if err != nil || len(ids) == 0 {
		return err
	}
	if len(ids) == 2 {
		if err := moveAskers(ctx, tx, "request_id", "viewer_id", ids[0], ids[1]); err != nil {
			return err
		}
		return settleRequests(ctx, tx, time.Now(), ids...)
	}
	_, err = tx.ExecContext(ctx, `UPDATE keep_requests SET title_key=?,revision=revision+1 WHERE title_key=?`, int64(to), int64(from))
	return err
}

// Ask has a viewer ask for a film or a show. Asked again before the answer it changes
// nothing. ErrNotFound for one they may not see, ErrKeptAlready for one that is kept as
// far as they ask, ErrAnsweredNo after a no that nobody took back (AllowRequest), and
// ErrAsksFull while they have AsksOpen open ones. It keeps nothing and asks no provider.
func (s Service) Ask(ctx context.Context, viewer int64, key core.RatingKey, how Asked) error {
	if s.MaySee == nil {
		return ErrClosing
	}
	if may, err := s.MaySee(ctx, viewer, key); err != nil {
		return err
	} else if !may {
		return ErrNotFound
	}
	return s.changeRequests(ctx, func(st *Store) error { return st.ask(ctx, viewer, key, how) })
}

// storedWish is a wish as keep_request_people has it.
func storedWish(wish Policy) ([]byte, error) {
	out, err := wish.stored()
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// ask is Ask for a title that the viewer may see, in a transaction.
func (s *Store) ask(ctx context.Context, viewer int64, key core.RatingKey, how Asked) error {
	if kind := key.Kind(); viewer <= 0 || !historyWord.MatchString(how.Via) || kind != core.KindMovie && kind != core.KindShow {
		return errAsk
	}
	now, err := s.lockAsks(ctx)
	if err != nil {
		return err
	}
	wish, stored := Policy{}, []byte(nil)
	if key.Kind() == core.KindShow {
		wish = Policy{All: true, Future: true}
		if how.Shows != nil {
			wish = *how.Shows
		}
		// What is new counts from here on, however long the answer takes.
		wish = wish.since(Policy{}, now)
		if stored, err = storedWish(wish); err != nil {
			return err
		}
	}
	var state RequestState
	err = s.db.QueryRowContext(ctx, `SELECT p.state FROM keep_request_people p JOIN keep_requests r ON r.id=p.request_id WHERE r.title_key=? AND p.viewer_id=?`, key, viewer).Scan(&state)
	switch {
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	case state == RequestOpen:
		return nil
	case state == RequestDeclined:
		return ErrAnsweredNo
	}
	if kept, err := s.keptAsFar(ctx, key, wish); err != nil {
		return err
	} else if kept {
		return ErrKeptAlready
	}
	var open int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_request_people WHERE viewer_id=? AND state=?`, viewer, RequestOpen).Scan(&open); err != nil {
		return err
	}
	if open >= AsksOpen {
		return ErrAsksFull
	}
	var id int64
	if err := s.db.QueryRowContext(ctx, `INSERT INTO keep_requests(title_key) VALUES(?) ON CONFLICT(title_key) DO UPDATE SET title_key=excluded.title_key RETURNING id`, key).Scan(&id); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_request_people(request_id,viewer_id,via,wish,state,asked_at) VALUES(?,?,?,?,?,?)
 ON CONFLICT(request_id,viewer_id) DO UPDATE SET via=excluded.via,wish=excluded.wish,state=excluded.state,asked_at=excluded.asked_at,answered_at=0,answered_by=0,word='',told=0`,
		id, viewer, how.Via, string(stored), RequestOpen, ms(now)); err != nil {
		return err
	}
	s.tellList()
	return settleRequests(ctx, s.db, now, id)
}

// keptAsFar reports whether somebody or something wants the title already, a show at
// least as far as wish does.
func (s *Store) keptAsFar(ctx context.Context, key core.RatingKey, wish Policy) (bool, error) {
	k, err := s.Find(ctx, key, scopeOf(key), AutoSlot)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if k.Scope != ScopeShow {
		is, err := s.standing(ctx, k.ID)
		return is.own, err
	}
	sh, err := s.readShow(ctx, k.ID)
	return err == nil && sh.kept && !sh.left && !wish.narrows(sh.policy.Policy), err
}

// RequestAnswer is what somebody says to a request.
type RequestAnswer struct {
	Revision int64 // the request's, as it was shown
	Yes      bool
	Word     string // what the people are told with a no
	// Profile and Shows are chosen instead of what a yes takes by itself: the profile of
	// the first who asked, and what each of them asked for. A title that is kept already
	// keeps its profile.
	Profile string
	Shows   *Policy
}

// AnswerRequest answers all who wait for one title. With yes it is kept for each of them,
// in the transaction that closes the request, with the profile that the first of them
// would play it with, and a show as far as each asked. Whoever answers has no part in it;
// the history tells of them (HistoryEvent.ApprovedBy). A request that is another one than
// was shown, or that nobody waits for any more, is ErrStale.
func (s Service) AnswerRequest(ctx context.Context, p Principal, id int64, a RequestAnswer) error {
	a.Word = strings.TrimSpace(a.Word)
	switch {
	case !p.allows("sources.manage"):
		return ErrForbidden
	case utf8.RuneCountInString(a.Word) > MaxRequestWord, a.Yes && a.Word != "", !a.Yes && (a.Profile != "" || a.Shows != nil):
		return ErrAnswer
	case a.Profile != "" && s.KnownProfile != nil && !s.KnownProfile(a.Profile):
		return ErrNoProfile
	}
	if a.Yes && s.RequestsKnown != nil {
		if known, err := s.RequestsKnown(ctx); err != nil || !known {
			return cmp.Or(err, ErrOlderServer)
		}
	}
	if err := s.Store.requestsReady(ctx); err != nil {
		return err
	}
	// What asks the catalogue comes before the transaction holds a lock. The revision
	// says in there whether these are still the ones who wait.
	shown, err := s.Store.request(ctx, id)
	if err != nil {
		return err
	}
	yes := Keep{TitleKey: shown.Title, Scope: scopeOf(shown.Title), Slot: AutoSlot}
	var lacking error
	if waits := shown.waiting(); a.Yes && len(waits) > 0 {
		yes.Profile, lacking = s.profile(ctx, Principal{ID: waits[0].Viewer}, shown.Title)
		// A chosen one takes its place, but says nothing of the title in the catalogue.
		if a.Profile != "" && (lacking == nil || errors.Is(lacking, errNoHomeProfile)) {
			yes.Profile, lacking = a.Profile, nil
		}
		yes = s.inVersions(ctx, yes)
	}
	return s.changeRequests(ctx, func(st *Store) error {
		now, err := st.lockAsks(ctx)
		if err != nil {
			return err
		}
		q, err := st.request(ctx, id)
		if err != nil {
			return err
		}
		waits := q.waiting()
		if q.Revision != a.Revision || q.Revision != shown.Revision || len(waits) == 0 {
			return ErrStale
		}
		state := RequestDeclined
		if a.Yes {
			state, st.approves = RequestApproved, p.ID
			for _, who := range waits {
				if a.Shows != nil && q.Title.Kind() == core.KindShow {
					// What they wait for from now on is what they got (wishHere).
					who.Wish = a.Shows.since(Policy{}, who.AskedAt)
					wish, err := storedWish(who.Wish)
					if err != nil {
						return err
					}
					if _, err := st.db.ExecContext(ctx, `UPDATE keep_request_people SET wish=? WHERE request_id=? AND viewer_id=?`, string(wish), id, who.Viewer); err != nil {
						return err
					}
				}
				if err := st.keepAsked(ctx, yes, who, lacking); err != nil {
					return err
				}
			}
		}
		if _, err := st.db.ExecContext(ctx, `UPDATE keep_request_people SET state=?,answered_at=?,answered_by=?,word=? WHERE request_id=? AND state=?`, state, ms(now), p.ID, a.Word, id, RequestOpen); err != nil {
			return err
		}
		st.tellList()
		return settleRequests(ctx, st.db, now, id)
	})
}

// keepAsked keeps the title k for one who asked for it, as a press of theirs would. lacking
// is why there is no profile, if there is none: the error of a title that needs one.
func (s *Store) keepAsked(ctx context.Context, k Keep, who Asker, lacking error) error {
	if k.Scope == ScopeShow {
		_, err := s.keepShow(ctx, k, ShowPolicy{Policy: who.Wish, Feeds: true, Auto: true}, who.reason(), lacking)
		return err
	}
	_, err := s.addExisting(ctx, k, who.reason())
	if errors.Is(err, ErrNotFound) {
		if err = lacking; err == nil {
			_, err = s.add(ctx, k, who.reason(), rand.Text())
		}
	}
	return err
}

// AllowRequest takes back the no that people got for a title: they can ask for it again,
// and a watchlist that asks and still has it does.
// ErrNotFound if nobody got one.
func (s Service) AllowRequest(ctx context.Context, p Principal, id int64) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	return s.changeRequests(ctx, func(st *Store) error {
		now, err := st.lockAsks(ctx)
		if err != nil {
			return err
		}
		if err := st.askAgain(ctx, id); err != nil {
			return err
		}
		n, err := changedRows(st.db.ExecContext(ctx, `DELETE FROM keep_request_people WHERE request_id=? AND state=?`, id, RequestDeclined))
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		st.tellList()
		return settleRequests(ctx, st.db, now, id)
	})
}

// SeeRequests notes that somebody who can answer has seen these requests. What comes from
// then on is news again.
func (s Service) SeeRequests(ctx context.Context, p Principal, ids []int64) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	if len(ids) == 0 {
		return nil
	}
	return s.changeRequests(ctx, func(st *Store) error {
		if _, err := st.lockAsks(ctx); err != nil {
			return err
		}
		n, err := changedRows(st.db.ExecContext(ctx, `UPDATE keep_requests SET news=0 WHERE news<>0 AND id IN (`+marks(len(ids))+`)`, anys(ids)...))
		if n > 0 {
			st.tellList()
		}
		return err
	})
}

// changeRequests runs a change of requests in one transaction and wakes the leader.
func (s Service) changeRequests(ctx context.Context, change func(*Store) error) error {
	if err := s.Store.requestsReady(ctx); err != nil {
		return err
	}
	return s.asOne(ctx, change)
}

// RequestsAt is the request that a page of them goes on after; zero begins.
type RequestsAt struct {
	At time.Time // OpenedAt of an open one, else AnsweredAt
	ID int64
}

// Requests are up to n requests: with open those that wait for an answer, the oldest
// first, else those that were answered, the latest first. Who asks is told only to
// whoever may see that viewer.
func (s Service) Requests(ctx context.Context, p Principal, open bool, after RequestsAt, n int, e Evidence) (out []Request, err error) {
	if !p.allows("sources.view") {
		return nil, ErrForbidden
	}
	if err := s.Store.requestsReady(ctx); err != nil {
		return nil, err
	}
	at, where := ms(after.At), ` WHERE opened_at>0 AND (opened_at,id)>(?,?) ORDER BY opened_at,id`
	if !open {
		where = ` WHERE answered_at>0 AND opened_at=0 AND (answered_at,id)<(?,?) ORDER BY answered_at DESC,id DESC`
		if at == 0 {
			at = math.MaxInt64
		}
	}
	if err := s.Store.snapshot(ctx, func(st *Store) error {
		if out, err = st.requests(ctx, where+limit(n), at, after.ID); err != nil {
			return err
		}
		return st.keptNow(ctx, out, e)
	}); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.introduce(ctx, p, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// introduce fills in what is asked outside of a transaction: who the people are and
// whether those who wait may still see the title, as far as p may know, and the profile
// that a yes would take. A request of one who may not stays: a yes is for p to say.
func (s Service) introduce(ctx context.Context, p Principal, q *Request) error {
	if waits := q.waiting(); q.Profile == "" && len(waits) > 0 && s.ProfileFor != nil {
		profile, err := s.profile(ctx, Principal{ID: waits[0].Viewer}, q.Title)
		if err != nil && !errors.Is(err, core.ErrNotFound) && !errors.Is(err, errNoHomeProfile) {
			return err
		}
		q.Profile = profile
	}
	for i := range q.People {
		a := &q.People[i]
		if !p.Owner {
			a.By = 0
		}
		if !s.seesWatchlist(ctx, p, a.Viewer) {
			a.Viewer = 0
			continue
		}
		if s.Person != nil {
			var err error
			if a.Name, err = s.Person(ctx, a.Viewer); err != nil {
				return err
			}
		}
		if s.MaySee != nil && a.State == RequestOpen {
			may, err := s.MaySee(ctx, a.Viewer, q.Title)
			if err != nil && !errors.Is(err, core.ErrNotFound) { // one that is not in the catalogue is nobody's fault
				return err
			}
			a.CannotSee = err == nil && !may
		}
	}
	return nil
}

// OpenRequests is how many requests wait for an answer.
func (s Service) OpenRequests(ctx context.Context, p Principal) (n int, err error) {
	if !p.allows("sources.view") {
		return 0, ErrForbidden
	}
	if err := s.Store.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return 0, err
	}
	return n, s.Store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_requests WHERE opened_at>0`).Scan(&n)
}

// waiting are those who have no answer yet.
func (q Request) waiting() (out []Asker) {
	for _, a := range q.People {
		if a.State == RequestOpen {
			out = append(out, a)
		}
	}
	return out
}

func (s *Store) request(ctx context.Context, id int64) (Request, error) {
	out, err := s.requests(ctx, ` WHERE id=?`, id)
	if err == nil && len(out) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return Request{}, err
	}
	return out[0], nil
}

// requests reads the requests that where selects, with their people.
func (s *Store) requests(ctx context.Context, where string, args ...any) (out []Request, err error) {
	at := map[int64]int{}
	var ids []int64
	if err := s.each(ctx, `SELECT id,title_key,revision,opened_at,answered_at,news FROM keep_requests`+where, func(rows *sql.Rows) error {
		var q Request
		var opened, answered, news int64
		err := rows.Scan(&q.ID, &q.Title, &q.Revision, &opened, &answered, &news)
		q.OpenedAt, q.AnsweredAt, q.New = fromMS(opened), fromMS(answered), news != 0
		at[q.ID], ids, out = len(out), append(ids, q.ID), append(out, q)
		return err
	}, args...); err != nil || len(out) == 0 {
		return nil, err
	}
	return out, s.each(ctx, `SELECT request_id,viewer_id,via,wish,state,asked_at,answered_at,answered_by,word FROM keep_request_people WHERE request_id IN (`+marks(len(ids))+`) ORDER BY request_id,asked_at,viewer_id`, func(rows *sql.Rows) error {
		var id, asked, answered int64
		var a Asker
		var wish string
		if err := rows.Scan(&id, &a.Viewer, &a.Via, &wish, &a.State, &asked, &answered, &a.By, &a.Word); err != nil {
			return err
		}
		a.AskedAt, a.AnsweredAt = fromMS(asked), fromMS(answered)
		if wish != "" {
			var p ShowPolicy
			if err := json.Unmarshal([]byte(wish), &p); err != nil {
				return fmt.Errorf("keep: request %d: %w", id, err)
			}
			a.Wish = p.Policy
		}
		q := &out[at[id]]
		q.People = append(q.People, a)
		return nil
	}, anys(ids)...)
}

// keptNow says of requests how their titles stand, for those that are kept. That is read
// each time and never stored with a request.
func (s *Store) keptNow(ctx context.Context, out []Request, e Evidence) error {
	if len(out) == 0 {
		return nil
	}
	at, args := map[core.RatingKey]int{}, []any{AutoSlot}
	for i, q := range out {
		at[q.Title], args = i, append(args, q.Title)
	}
	ids, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE slot=? AND title_key IN (`+marks(len(out))+`) ORDER BY id`, args...)
	if err != nil {
		return err
	}
	var page Page
	if err := s.readKeeps(ctx, &page, ids, e); err != nil {
		return err
	}
	for _, k := range page.Keeps {
		q := &out[at[k.TitleKey]]
		if q.Profile = k.Profile; k.Sum != nil {
			q.Kept = k.Sum.Status
		} else if len(k.Rows) > 0 {
			q.Kept, q.Profile = k.Lead().Status(), k.Rows[0].Profile
		}
	}
	return nil
}

// requestsAsk are the requests that nobody who can answer has seen. Each is a thing of its
// own that is told once, so that none can hold up another; what is due at a time is one
// message (DueAlerts).
func (s *Store) requestsAsk(ctx context.Context) (map[alertThing]*alertNow, error) {
	out := map[alertThing]*alertNow{}
	return out, s.each(ctx, `SELECT news,id,title_key FROM keep_requests WHERE opened_at>0 AND news<>0`, func(rows *sql.Rows) error {
		var news, id int64
		n := &alertNow{count: 1}
		err := rows.Scan(&news, &id, &n.first.key)
		out[alertThing{AlertRequests, fmt.Sprintf("%013d/%d", news, id)}] = n // in the order of their time
		return err
	})
}

// pruneRequests forgets old approvals; what was kept by them stays so. One that the
// person was not told of yet stays while its title is kept: it can still come. A no is
// never forgotten: the title is not asked for again until somebody allows it.
func (s *Store) pruneRequests(ctx context.Context, now time.Time) error {
	if err := s.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return err
	}
	tx, ok := s.db.(*sql.Tx)
	if !ok {
		return errors.New("keep: requests are changed in a transaction")
	}
	const old = `state='` + string(RequestApproved) + `' AND answered_at<=?
 AND (told>0 OR NOT EXISTS(SELECT 1 FROM keep_requests r JOIN keep_titles k ON k.title_key=r.title_key JOIN keep_reasons n ON n.keep_id=k.id WHERE r.id=keep_request_people.request_id))`
	args := []any{ms(now.Add(-historyAfter))}
	return changeAskers(ctx, tx, old, args, func() error {
		_, err := tx.ExecContext(ctx, `DELETE FROM keep_request_people WHERE `+old, args...)
		return err
	})
}

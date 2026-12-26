package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// hereSQL is whether something can be played of the title of a request r: a film, or
// something of a show. Whether that is of what one of them asked for says wishHere.
var hereSQL = `EXISTS(SELECT 1 FROM keep_titles k JOIN keep_list i ON i.keep_id=k.id WHERE k.title_key=r.title_key AND ` + listedHereSQL + `)`

// wishedSQL are the episodes of a show, by its key, that are bound to a copy in some
// version, by their first rows.
const wishedSQL = `SELECT DISTINCT COALESCE(k.version_of,k.id),m.season,m.airs_at,m.out FROM keep_titles s CROSS JOIN keep_members m CROSS JOIN keep_titles k CROSS JOIN keep_bindings b
 WHERE s.title_key=? AND s.scope='show' AND s.slot='` + AutoSlot + `' AND m.show_id=s.id AND k.title_key=m.title_key AND k.scope='title'
 AND b.keep_id=k.id AND b.title_key=k.title_key AND b.hold_id IS NOT NULL ORDER BY 1`

// wishHere is for a title that is here (hereSQL), and reports whether something can be played
// of what was asked for with wish, as it is stored: who asks for the second season is not told
// of the first. A film has no wish, and who asks for a whole show has all of it.
func (s *Store) wishHere(ctx context.Context, title core.RatingKey, wish string) (bool, error) {
	var p ShowPolicy
	if title.Kind() != core.KindShow || wish == "" {
		return true, nil
	}
	if err := json.Unmarshal([]byte(wish), &p); err != nil || p.All {
		return err == nil, err
	}
	accounts, known := s.listAccounts()
	if !known {
		return false, nil
	}
	var bound []int64
	if err := s.each(ctx, wishedSQL, func(rows *sql.Rows) error {
		var m Member
		var id, airs int64
		err := rows.Scan(&id, &m.Season, &airs, &m.Out)
		m.AirsAt = fromMS(airs)
		if yes, _ := Monitored(p.Policy, m); yes {
			bound = append(bound, id)
		}
		return err
	}, title); err != nil {
		return false, err
	}
	for part := range slices.Chunk(bound, calendarPart) {
		var page Page
		if err := s.readKeeps(ctx, &page, part, Evidence{Configured: accounts.Configured, StateOnly: true}); err != nil {
			return false, err
		}
		for _, k := range page.Keeps {
			if slices.ContainsFunc(k.Rows, TitleRow.Plays) {
				return true, nil
			}
		}
	}
	return false, nil
}

// OwnRequest is what a viewer sees of what they asked for.
type OwnRequest struct {
	Title   core.RatingKey
	State   RequestState
	Here    bool // approved, and there is something to play of what they asked for
	Word    string
	AskedAt time.Time
}

// OwnRequests are up to n of a viewer's own requests, the latest first.
func (s *Store) OwnRequests(ctx context.Context, viewer int64, n int) (out []OwnRequest, err error) {
	if err := s.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return nil, err
	}
	var wishes []string
	if err := s.each(ctx, `SELECT r.title_key,p.state,p.state='approved' AND `+hereSQL+`,p.word,p.asked_at,p.wish FROM keep_request_people p JOIN keep_requests r ON r.id=p.request_id
 WHERE p.viewer_id=? ORDER BY p.asked_at DESC,r.id DESC`+limit(n), func(rows *sql.Rows) error {
		var q OwnRequest
		var asked int64
		var wish string
		err := rows.Scan(&q.Title, &q.State, &q.Here, &q.Word, &asked, &wish)
		q.AskedAt = fromMS(asked)
		out, wishes = append(out, q), append(wishes, wish)
		return err
	}, viewer); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Here {
			if out[i].Here, err = s.wishHere(ctx, out[i].Title, wishes[i]); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// TellAskers has tell say to each viewer, once, that what they asked for is here or was
// refused. It is noted before it is told, so that nothing is told twice, and an answer
// that could not be told, or that nobody wants to hear, is over with that. The rest of a
// request does not change by it, so it takes no lock of theirs. A call looks at askersPart
// of them.
func (s *Store) TellAskers(ctx context.Context, tell func(ctx context.Context, viewer int64, q OwnRequest) error) error {
	if err := s.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return err
	}
	type one struct {
		OwnRequest
		at   askedPlace
		wish string
	}
	after := s.changes.asked.swap(askedPlace{})
	var due []one
	if err := s.each(ctx, `SELECT p.request_id,p.viewer_id,p.answered_at,r.title_key,p.state,p.word,p.wish FROM keep_request_people p JOIN keep_requests r ON r.id=p.request_id
 WHERE p.told=0 AND (p.state='declined' OR p.state='approved' AND `+hereSQL+`) AND (p.answered_at,p.request_id,p.viewer_id)>(?,?,?) ORDER BY p.answered_at,p.request_id,p.viewer_id`+limit(askersPart), func(rows *sql.Rows) error {
		var o one
		err := rows.Scan(&o.at.request, &o.at.viewer, &o.at.answered, &o.Title, &o.State, &o.Word, &o.wish)
		o.Here = o.State == RequestApproved
		due = append(due, o)
		return err
	}, after.answered, after.request, after.viewer); err != nil || len(due) == 0 {
		return err
	}
	type part struct {
		title core.RatingKey
		wish  string
	}
	heres := map[part]bool{}
	var failed []error
	for _, o := range due {
		if of := (part{o.Title, o.wish}); o.Here {
			here, known := heres[of]
			if !known {
				var err error
				if here, err = s.wishHere(ctx, o.Title, o.wish); err != nil {
					return errors.Join(append(failed, err)...)
				}
				heres[of] = here
			}
			if !here {
				continue
			}
		}
		at, err := s.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		n, err := changedRows(s.db.ExecContext(ctx, `UPDATE keep_request_people SET told=? WHERE request_id=? AND viewer_id=? AND told=0 AND state=? AND answered_at=?`, ms(at), o.at.request, o.at.viewer, o.State, o.at.answered))
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if err := tell(ctx, o.at.viewer, o.OwnRequest); err != nil {
			failed = append(failed, err)
		}
		if ctx.Err() != nil {
			return errors.Join(failed...)
		}
	}
	if len(due) == askersPart {
		s.changes.asked.swap(due[len(due)-1].at)
	}
	return errors.Join(failed...)
}

// askersPart is how many answers one call of TellAskers looks at. Those whose part of a show
// is not there yet wait among them, so the next call goes on after the last one (askedPlace),
// and after all of them from the first.
const askersPart = 100

// askedPlace is the place of an answer in their order.
type askedPlace struct{ answered, request, viewer int64 }

// nextAsked is where the next TellAskers goes on.
type nextAsked struct {
	mu sync.Mutex
	at askedPlace
}

func (n *nextAsked) swap(at askedPlace) (was askedPlace) {
	n.mu.Lock()
	defer n.mu.Unlock()
	was, n.at = n.at, at
	return was
}

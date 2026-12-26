package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/store"
)

// ErrListQuery is a list query with a search, sort, direction or status the
// list does not take.
var ErrListQuery = errors.New("keep: invalid list query")

// maxListText is the longest search, in characters.
const maxListText = 100

// listSorts is the column of keep_list each sort orders by.
// unknownLast are those that can be null.
var listSorts = map[string]string{"kept": "kept_at", "title": "title", "status": "status", "quality": "quality", "size": "size", "account": "service"}

var unknownLast = []string{"title", "quality", "size", "service"}

// ListQuery is a search, filter and order of the kept list; the zero value
// is every title in the order they were kept.
type ListQuery struct {
	words   []string // each is part of some word of a row's search text
	status  ListStatus
	missing bool // those that have no copy to play: statusMissing
	warning bool
	order   string // a column of keep_list
	desc    bool
}

// NewListQuery checks a query as a request gives it. Each word of text must
// be part of a title's name, year or shown release name, or of its show's
// name; blank is no search. An empty sort is kept, an empty direction asc
// and an empty status every status.
func NewListQuery(text, status, sort, dir string, warning bool) (ListQuery, error) {
	q := ListQuery{warning: warning, order: listSorts[cmp.Or(sort, "kept")], desc: dir == "desc"}
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) > maxListText || q.order == "" || dir != "" && dir != "asc" && dir != "desc" {
		return ListQuery{}, ErrListQuery
	}
	if q.missing = status == statusMissing; status != "" && !q.missing {
		i := slices.Index(statusNames[:], status)
		if i < 0 {
			return ListQuery{}, ErrListQuery
		}
		q.status = ListStatus(i)
	}
	for _, w := range searchWords(text) {
		if !slices.Contains(q.words, w) {
			q.words = append(q.words, w)
		}
	}
	if len(q.words) == 0 && strings.TrimSpace(text) != "" {
		q.words = []string{"\x01"} // no letter or digit: in no row
	}
	return q, nil
}

// statusMissing is the filter for the titles that have no copy, whatever is done about it
// but a download.
const statusMissing = "missing"

func (s ListStatus) missing() bool {
	return s == StatusProblem || s == StatusLooking || s == StatusWaiting
}

// searched is the condition of the search alone.
func (q ListQuery) searched() (string, []any) {
	where, args := ` WHERE status<>0`, []any{}
	for _, w := range q.words {
		// A word is letters and digits: it has no pattern characters.
		where += ` AND search LIKE ?`
		args = append(args, "%"+w+"%")
	}
	return where, args
}

func (q ListQuery) countsSQL() (string, []any) {
	where, args := q.searched()
	return `SELECT status,warning,COUNT(*) FROM keep_list` + where + ` GROUP BY status,warning`, args
}

// chosen is the condition of the whole query.
func (q ListQuery) chosen() (string, []any) {
	where, args := q.searched()
	if q.status != 0 {
		where, args = where+` AND status=?`, append(args, q.status)
	}
	if q.missing {
		where, args = where+` AND status IN (?,?,?)`, append(args, StatusProblem, StatusLooking, StatusWaiting)
	}
	if q.warning {
		where += ` AND warning=1`
	}
	return where, args
}

// pageSQL selects the keeps of a page. What is unknown is last in both
// directions, and equal rows stay in the order they were kept; newest first
// is that order from its end.
func (q ListQuery) pageSQL(d store.Dialect, page, limit int) (string, []any) {
	where, args := q.chosen()
	column := cmp.Or(q.order, listSorts["kept"])
	by := column
	if d == store.Postgres && (by == "title" || by == "service") {
		by += ` COLLATE "C"` // as SQLite orders text
	}
	if q.desc {
		by += ` DESC`
	}
	if slices.Contains(unknownLast, column) {
		by = column + ` IS NULL,` + by
	}
	by += `,keep_id`
	if q.desc && column == listSorts["kept"] {
		by += ` DESC`
	}
	return `SELECT keep_id FROM keep_list` + where + ` ORDER BY ` + by + ` LIMIT ? OFFSET ?`, append(args, limit, (page-1)*limit)
}

// KeptList is one page of the kept list.
type KeptList struct {
	Page
	Total    int                // what the query selects
	Statuses map[ListStatus]int // what the search alone selects, by status
	Warnings int                // and how many of those carry a warning
	Frozen   []FrozenAccount
}

// FrozenAccount is a configured account whose losses and failures are held back until
// the owner confirms them or the copies are seen again.
type FrozenAccount struct {
	ProviderID      string
	At              time.Time
	Missing, Failed int    // torrents, by what the account says of them
	Set             string // names just these copies, for ConfirmLoss
}

// Query returns the given page (from 1) of up to limit keeps that q selects, films,
// episodes that somebody keeps by themselves and shows, with its totals, in one
// snapshot. The index chooses and orders them; what is said of a title is read as
// Page reads it, and a show has its Sum in the place of rows.
func (s Service) Query(ctx context.Context, p Principal, q ListQuery, page, limit int, e Evidence) (out KeptList, err error) {
	if !p.allows("sources.view") {
		return out, ErrForbidden
	}
	if page < 1 || limit < 1 {
		return out, ErrListQuery
	}
	err = s.Store.snapshot(ctx, func(st *Store) error { return st.readList(ctx, &out, q, page, limit, e) })
	if err != nil {
		return KeptList{}, err
	}
	return out, nil
}

func (s *Store) readList(ctx context.Context, out *KeptList, q ListQuery, page, limit int, e Evidence) error {
	ok, err := s.applied(ctx, "keep", 18, 25, everHeldStep, versionStep)
	if ok {
		var done int64
		_, done, err = s.listReads(ctx)
		ok = done > 0
	}
	if err != nil || !ok {
		return cmp.Or(err, ErrPending)
	}
	out.Statuses = map[ListStatus]int{}
	query, args := q.countsSQL()
	err = s.each(ctx, query, func(rows *sql.Rows) error {
		var status ListStatus
		var warning bool
		var n int
		err := rows.Scan(&status, &warning, &n)
		out.Statuses[status] += n
		if warning {
			out.Warnings += n
		}
		if (q.status == 0 || q.status == status) && (!q.missing || status.missing()) && (warning || !q.warning) {
			out.Total += n
		}
		return err
	}, args...)
	if err != nil {
		return err
	}
	var ids []int64
	if (page-1)*limit < out.Total {
		query, args = q.pageSQL(store.DialectOf(s.pool), page, limit)
		err = s.each(ctx, query, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			ids = append(ids, id)
			return err
		}, args...)
		if err != nil {
			return err
		}
	}
	if out.Frozen, err = s.frozenAccounts(ctx, e.Configured); err != nil {
		return err
	}
	return s.readKeeps(ctx, &out.Page, ids, e)
}

// frozenAccounts are the configured providers whose account is frozen.
func (s *Store) frozenAccounts(ctx context.Context, configured map[string]string) (out []FrozenAccount, err error) {
	if configured == nil {
		return nil, nil // none is known to be in use
	}
	frozen, err := s.freezes(ctx, configured)
	if err != nil || len(frozen) == 0 {
		return nil, err
	}
	failures, err := s.applied(ctx, "keep", failedAtStep)
	if err != nil {
		return nil, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	sets := map[string]frozenSet{}
	for _, f := range frozen {
		set, done := sets[f.account]
		if !done {
			if set, err = s.frozenSet(ctx, f.account, f.at, now, failures); err != nil {
				return nil, err
			}
			sets[f.account] = set
		}
		a := FrozenAccount{ProviderID: f.provider, At: fromMS(f.at), Set: set.id}
		a.Missing, a.Failed = set.torrents()
		out = append(out, a)
	}
	return out, nil
}

// readKeeps reads the keeps of ids, in that order, the films and the episodes as
// readPage reads its page. One that is gone is left out, and so are a show nobody
// keeps any more and the further versions of a title, which its entry has.
func (s *Store) readKeeps(ctx context.Context, p *Page, ids []int64, e Evidence) error {
	if len(ids) == 0 {
		return nil
	}
	in, args := ` IN (`+marks(len(ids))+`)`, anys(ids)
	keeps := map[int64]Keep{}
	err := s.each(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE version_of IS NULL AND id`+in, func(rows *sql.Rows) error {
		k, err := scanKeep(rows)
		keeps[k.ID] = k
		return err
	}, args...)
	if err != nil || len(keeps) == 0 {
		return err
	}
	var accounts map[string]string
	if slices.ContainsFunc(slices.Collect(maps.Values(keeps)), func(k Keep) bool { return k.Scope == ScopeShow }) {
		if accounts, err = s.accountsNow(ctx, e, ``); err != nil {
			return err
		}
		if ok, err := s.applied(ctx, "keep", showPassStep, seasonTurnStep); err != nil || !ok {
			return cmp.Or(err, ErrPending)
		}
	}
	found := make([]int64, 0, len(keeps))
	for _, id := range ids {
		k, ok := keeps[id]
		if !ok {
			continue
		}
		entry := Entry{Keep: k}
		if k.Scope == ScopeShow {
			progress, err := s.showProgress(ctx, id, accounts)
			if err != nil {
				return err
			}
			if progress == nil {
				continue
			}
			sum := progress.sum()
			entry.Sum, entry.Warnings, entry.seasons, entry.InVersions = &sum, progress.warns, progress.seasons, progress.versions
			entry.here = sum.Held == 0 && progress.here
		}
		p.Keeps = append(p.Keeps, entry)
		found = append(found, id)
	}
	if len(found) == 0 {
		return nil // PostgreSQL takes no empty list
	}
	in, args = ` IN (`+marks(len(found))+`)`, anys(found)
	if err = s.readReasons(ctx, p, in, args...); err != nil {
		return err
	}
	return s.readPageRows(ctx, p, e, found)
}

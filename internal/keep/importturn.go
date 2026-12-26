package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Imports brings in what the imports have, one piece at a time (Next). It is of one term
// of the leader, and used by one goroutine. Each piece ends in one transaction, so an
// import that is cut off anywhere goes on where it was.
type Imports struct {
	Store *Store   // the leader's (AsLeader)
	Takes WhoTakes // as of Lists, of a title that a person wants
	// Resolve is the title's key by its ids, ErrNotFound if there is none by them; any
	// other error says that nobody could tell.
	Resolve func(ctx context.Context, show bool, ids core.IDs) (core.RatingKey, error)
	// Read reads of a title of the server source what is not known yet: a show's episodes
	// and files, and what each file is a link to.
	Read func(ctx context.Context, source string, item int, t ImportTitle) (ImportTitle, error)
	// Came says how files came in, by the server's ids of them (ImportCopy.File): of each
	// its hash, name and paths. One that is missing has no record, or whole is false: the
	// server did not say all.
	Came func(ctx context.Context, source string, files map[int]bool) (_ map[int]ImportCopy, whole bool, _ error)
	// Episodes is what the catalogue has stored of a show. Load has it read these seasons
	// from their provider.
	Episodes func(context.Context, core.RatingKey) (core.EpisodeList, error)
	Load     func(ctx context.Context, show core.RatingKey, seasons []int) error
	// Find looks for copies on the accounts and adds nothing (match.Finder). Prepare is
	// said while a server is read, Forget once there is no import any more.
	Find    func(context.Context, []ImportWant) (ImportFound, error)
	Prepare func(context.Context)
	Forget  func()
	// Profile is Service.ProfileFor, AddsOn as with Lists, Known whether every live server
	// knows ImportStep.
	Profile ProfileFor
	AddsOn  func() bool
	Known   func(context.Context) (bool, error)

	filling   filling
	forgotten time.Time // when what was never confirmed was last looked for
}

// ImportWant is a title to look for by what a server knows of its file.
type ImportWant struct {
	Title core.RatingKey
	Copy  ImportCopy
}

// ImportFound is what is on the accounts, until it is closed.
type ImportFound interface {
	Has(core.RatingKey) bool
	// Unclear is why some of those it does not have may be there, for all that is known: a
	// torrent of which an account that can be read does not say enough. Nil for none.
	Unclear() error
	// Bindings proves the copies of these titles.
	Bindings(context.Context, []core.RatingKey) ([]ImportBinding, error)
	Close()
}

// ImportBinding binds titles to one torrent that was found. Of the vacancy of each only
// the title is known.
type ImportBinding struct {
	Hold   Hold
	Routes []Route
	Fills  []Fill
	Check  func() error
}

// bindFound binds those of the titles that miss a copy. What is not monitored there is to
// be left alone (alone): it is bound as if a person had picked just that copy, so nothing
// replaces it.
func (s *Store) bindFound(ctx context.Context, show int64, b ImportBinding, vacant map[int64]Vacancy, alone map[core.RatingKey]bool) ([]int64, error) {
	by := map[core.RatingKey]Vacancy{}
	for _, v := range vacant {
		by[v.TitleKey] = v
	}
	var fills []Fill
	for _, f := range b.Fills {
		if v, ok := by[f.TitleKey]; ok {
			if f.Vacancy = v; alone[v.TitleKey] {
				f.Binding.BoundBy = BoundByPick
			}
			fills = append(fills, f)
		}
	}
	return s.bindPage(ctx, show, SeasonSeen{}, []*boundTo{{hold: b.Hold, routes: b.Routes, fills: fills}}, b.Check)
}

const (
	// importWait is how long a title is put off whose account or server did not answer,
	// importSoon after a first failure of another kind. For an account it is twice as long
	// each time in a row, up to importWaitMost, so that one which works again by itself is
	// noticed the same day. Once the accounts are edited it is tried at once (AccountsEdited).
	importWait     = 10 * time.Minute
	importWaitMost = 6 * time.Hour
	importSoon     = time.Minute
	// importTries is how often a title is read there before it is left out.
	importTries = 3
	// importTurns is how often in a row bringing a title in can fail before its copies are
	// looked for no more (importRow.after).
	importTurns = 10
	// importForget is how long an import waits for its confirmation.
	importForget = 7 * 24 * time.Hour
	// importForgets is how often that is looked at.
	importForgets = time.Hour
	importPage    = 100
)

// AccountsUnread is why an import cannot tell yet whether a copy is there: these accounts,
// by their provider ids, cannot be read now.
type AccountsUnread struct {
	Providers []string
	Err       error
}

func (e *AccountsUnread) Error() string { return "keep: an account cannot be read: " + e.Err.Error() }
func (e *AccountsUnread) Unwrap() error { return e.Err }

type importRow struct {
	id     int64
	source string
	item   int
	key    core.RatingKey
	by     int64
	step   int
	tries  int
	disk   bool
	ImportTitle
	profile string
}

// importTurn is what comes after a title that was confirmed could not be brought in.
type importTurn int

const (
	tryAgain   importTurn = iota // it waits and is tried again
	lookNoMore                   // its copies are looked for no more: it is kept as a missing one
	letGo                        // its row goes: it cannot be kept, or is kept already
)

// after says what comes after r failed because of why. An account is waited for as long as
// it takes, until it can be read, or a person removes it or stops the import: what is still
// there of that (ImportTitle.Stopped) waits for nothing. Anything else
// may fail importTurns times in a row, and once more without the look. (What is unclear of
// one torrent never comes that far: look goes on without it before.)
func (r importRow) after(why error) importTurn {
	var unread *AccountsUnread
	switch {
	case r.Stopped:
		return letGo
	case errors.As(why, &unread) || r.tries+1 < importTurns:
		return tryAgain
	case r.tries+1 == importTurns && r.step != ImportKept:
		return lookNoMore
	}
	return letGo
}

const importColumns = `id,source,item,title_key,by_id,step,tries,disk,profile,detail`

func scanImport(row interface{ Scan(...any) error }) (r importRow, err error) {
	var detail string
	if err = row.Scan(&r.id, &r.source, &r.item, &r.key, &r.by, &r.step, &r.tries, &r.disk, &r.profile, &detail); err == nil {
		err = json.Unmarshal([]byte(detail), &r.ImportTitle)
	}
	return r, err
}

// importing are the shows that an import has kept and not bound yet. Nothing is searched
// for them until then. They are one or two at most: a show goes on before the next is kept.
func (s *Store) importing(ctx context.Context) (map[core.RatingKey]bool, error) {
	if ok, err := s.applied(ctx, "keep", importStep); err != nil || !ok {
		return nil, err
	}
	var out map[core.RatingKey]bool
	return out, s.each(ctx, `SELECT title_key FROM keep_imports WHERE step=?`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		if out == nil {
			out = map[core.RatingKey]bool{}
		}
		out[key] = true
		return err
	}, ImportKept)
}

// showIDs are the keeps of these shows.
func (s *Store) showIDs(ctx context.Context, shows map[core.RatingKey]bool) ([]int64, error) {
	if len(shows) == 0 {
		return nil, nil
	}
	return s.readIDs(ctx, `SELECT id FROM keep_titles WHERE scope='show' AND slot='`+AutoSlot+`' AND title_key IN (`+marks(len(shows))+`)`, anys(slices.Sorted(maps.Keys(shows)))...)
}

// Next does one piece of work, if there is any. did says that there may be more, also
// beside an error, which is told of and holds up nothing else. Else wait is how long until
// the next piece is due, zero for a change.
func (i *Imports) Next(ctx context.Context) (did bool, wait time.Duration, err error) {
	s := i.Store
	if err := s.importReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return false, 0, err
	}
	var some bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_imports)`).Scan(&some); err != nil {
		return false, 0, err
	}
	if !some {
		i.Forget()
		return false, 0, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, 0, err
	}
	if i.Known != nil {
		if known, err := i.Known(ctx); err != nil || !known {
			return false, importWait, err
		}
	}
	if now.Sub(i.forgotten).Abs() >= importForgets {
		if err := s.forgetImports(ctx, now); err != nil {
			return false, 0, err
		}
		i.forgotten = now
	}
	room, from, err := i.room(ctx, now)
	if err != nil {
		return false, 0, err
	}
	r, next, err := s.nextImport(ctx, now, room)
	if err != nil {
		return false, 0, err
	}
	if r == nil {
		if next = earliest(next, from); !next.IsZero() {
			wait = max(next.Sub(now), time.Millisecond)
		}
		return false, wait, nil
	}
	switch r.step {
	case ImportRead:
		err = i.read(ctx, *r)
	case ImportHistory:
		err = i.history(ctx, *r)
	default:
		err = i.bring(ctx, r, now, room)
	}
	switch {
	case err == nil || errors.Is(err, errImportMoved):
		return true, 0, nil
	case ctx.Err() != nil || errors.Is(err, ErrNotLeader):
		return false, 0, err
	}
	told, later := s.putOffImport(ctx, *r, now, err)
	return later == nil, 0, errors.Join(told, later)
}

// room reports whether a title may be kept now that is not on the accounts: while there
// is little work of any kind (Lists.room). Its job is a person's, so that nothing else
// lets those of others go first.
func (i *Imports) room(ctx context.Context, now time.Time) (bool, time.Time, error) {
	return roomFor(ctx, i.AddsOn, i.Takes, &i.filling, i.Store.allWork, now)
}

// importNextSQL is when the next row of a step is due that waits: by the index
// keep_imports_step, which leads with the step.
const importNextSQL = `SELECT MIN(after_at) FROM keep_imports WHERE step=? AND after_at>?`

// nextImport is the row whose turn it is, or when there is one again: what a person waits
// to see first, then a show that is half brought in, then what is to be looked for, then
// what waits for room. A server's history is read once all of its titles are.
func (s *Store) nextImport(ctx context.Context, now time.Time, room bool) (*importRow, time.Time, error) {
	order := []int{ImportRead, ImportHistory, ImportKept, ImportConfirmed}
	if room {
		order = append(order, ImportMissing)
	}
	for _, step := range order {
		q := `SELECT ` + importColumns + ` FROM keep_imports i WHERE step=? AND after_at<=?`
		if step == ImportHistory {
			q += fmt.Sprintf(` AND NOT EXISTS(SELECT 1 FROM keep_imports x WHERE x.source=i.source AND x.step=%d)`, ImportRead)
		}
		r, err := scanImport(s.db.QueryRowContext(ctx, q+` ORDER BY after_at,id LIMIT 1`, step, ms(now)))
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return &r, time.Time{}, err
		}
	}
	var next sql.NullInt64
	for _, step := range []int{ImportRead, ImportHistory, ImportConfirmed, ImportMissing, ImportKept} {
		var at sql.NullInt64
		if err := s.db.QueryRowContext(ctx, importNextSQL, step, ms(now)).Scan(&at); err != nil {
			return nil, time.Time{}, err
		}
		if at.Valid && (!next.Valid || at.Int64 < next.Int64) {
			next = at
		}
	}
	var err error
	if !room {
		var waiting bool
		err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_imports WHERE step=?)`, ImportMissing).Scan(&waiting)
		if at := ms(now.Add(importSoon)); waiting && (!next.Valid || next.Int64 > at) {
			next = sql.NullInt64{Int64: at, Valid: true} // what room there is nobody tells
		}
	}
	return nil, fromMS(next.Int64), err
}

// errImportMoved is work for a title of an import that is not as it was when it began.
var errImportMoved = fmt.Errorf("keep: the import is not as it was: %w", ErrStale)

// importTx has do write what becomes of a row in a transaction of the leader, with the
// import of its server locked before any title (locks.go). errImportMoved if a person
// stopped the import meanwhile. r gets the profile that its row has now: it can have been
// renamed since r was read.
func (s *Store) importTx(ctx context.Context, r *importRow, do func(*Store) error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet = true
		if err := st.lockImport(ctx, tx, r.source); err != nil {
			return err
		}
		now, err := scanImport(tx.QueryRowContext(ctx, `SELECT `+importColumns+` FROM keep_imports WHERE id=? AND step=?`, r.id, r.step))
		if errors.Is(err, sql.ErrNoRows) || err == nil && now.Stopped != r.Stopped {
			return errImportMoved
		} else if err != nil {
			return err
		}
		r.profile = cmp.Or(now.profile, r.profile)
		return do(st)
	})
}

// importOver is the one rule for an import that nobody confirmed in time, a condition on
// its rows with the arguments of overBy: it is no longer there for whoever looks or wants
// to confirm it, a clean-up does not wait for it, and it is dropped.
const importOver = `(step<=? AND created_at<?)`

func overBy(now time.Time) []any { return []any{ImportReady, ms(now.Add(-importForget))} }

// forgetImports drops those that are over.
func (s *Store) forgetImports(ctx context.Context, now time.Time) error {
	const old = ` FROM keep_imports WHERE ` + importOver
	var sources []string
	if err := s.each(ctx, `SELECT DISTINCT source`+old, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		sources = append(sources, source)
		return err
	}, overBy(now)...); err != nil {
		return err
	}
	for _, source := range sources {
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			if err := s.lockImport(ctx, tx, source); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE`+old+` AND source=?`, append(overBy(now), source)...)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) endImport(ctx context.Context, r importRow) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE id=?`, r.id)
	return err
}

// endShowImport ends the row of a show that is kept. An episode that is on for nothing but
// its copy, and has none after all, is switched off, and a show that is kept for such ones
// alone is not kept any more if none has: nothing of them may be searched for. So it is let
// go of right here (chooseEpisode): before its pass the season could have its turn.
func (s *Store) endShowImport(ctx context.Context, r importRow) error {
	if err := s.endImport(ctx, r); err != nil || len(r.Only) == 0 {
		return err
	}
	sh, err := s.lockShow(ctx, `title_key=? AND slot=?`, r.key, AutoSlot)
	if errors.Is(err, ErrNotFound) {
		return nil // it was let go meanwhile
	} else if err != nil {
		return err
	}
	var keys []int64
	for _, o := range r.Only {
		keys = append(keys, int64(o.Key))
	}
	bound := map[core.RatingKey]bool{}
	if err := inChunks(keys, func(in string, args []any) error {
		return s.each(ctx, `SELECT title_key FROM keep_bindings WHERE hold_id IS NOT NULL AND title_key`+in, func(rows *sql.Rows) error {
			var key core.RatingKey
			err := rows.Scan(&key)
			bound[key] = true
			return err
		}, args...)
	}); err != nil {
		return err
	}
	if p := sh.policy.Policy; !r.Wanted && len(bound) == 0 && !p.All && !p.Future && !p.Specials && len(p.Seasons) == 0 {
		_, err := s.RemoveReason(ctx, sh.id, Principal{ID: r.by}.reason())
		return err
	}
	keeps, err := s.readShowKeeps(ctx, sh.id)
	if err != nil {
		return err
	}
	var off []int64
	for _, k := range keeps {
		if !bound[k.key] && slices.ContainsFunc(r.Only, func(o importOnly) bool { return o.Key == k.key }) {
			off = append(off, k.id)
		}
	}
	if slices.Sort(off); len(off) > 0 {
		if err := s.lockKeeps(ctx, off); err != nil {
			return err
		}
		if _, err := s.lockTitles(ctx, off, titleLocks{}); err != nil {
			return err
		}
	}
	changed := len(off) > 0
	for _, o := range r.Only {
		if bound[o.Key] {
			continue
		}
		if err := s.say(ctx, sh.id, o.Who, choiceOff); err != nil {
			return err
		}
		changed = true
	}
	if len(off) > 0 {
		if err := s.letGo(ctx, sh, off, false); err != nil {
			return err
		}
	}
	if !changed {
		return nil
	}
	return s.showChanged(ctx, sh.id)
}

func (s *Store) stepImport(ctx context.Context, r importRow, step int) error {
	r.Waits, r.Waited = nil, 0
	detail, err := json.Marshal(r.ImportTitle)
	if err != nil {
		return err
	}
	tries := 0
	if r.tries >= importTurns {
		tries = r.tries // it is looked for no more
	}
	_, err = s.db.ExecContext(ctx, `UPDATE keep_imports SET step=?,title_key=?,detail=?,after_at=0,tries=? WHERE id=?`, step, r.key, string(detail), tries, r.id)
	return err
}

// AccountsEdited has what is put off tried again at once, for somebody edited the accounts,
// and what was read of them counts no more. How often a title waited stays as it is.
func (i *Imports) AccountsEdited(ctx context.Context) error {
	s := i.Store
	if err := s.importReady(ctx); errors.Is(err, ErrPending) {
		return nil
	} else if err != nil {
		return err
	}
	i.Forget()
	var sources []string
	if err := s.each(ctx, `SELECT DISTINCT source FROM keep_imports WHERE step>? AND after_at>0`, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		sources = append(sources, source)
		return err
	}, ImportReady); err != nil {
		return err
	}
	for _, source := range sources { // the import before its rows (locks.go)
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			if err := s.lockImport(ctx, tx, source); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE keep_imports SET after_at=0 WHERE source=? AND step>? AND after_at>0`, source, ImportReady)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// putOffImport does what comes after a failure, and returns what is to be told of it.
func (s *Store) putOffImport(ctx context.Context, r importRow, now time.Time, why error) (told, err error) {
	wait, next, try := importWait, tryAgain, 1
	if r.tries == 0 && r.step <= ImportHistory || errors.Is(why, ErrStale) {
		wait = importSoon
	}
	waited := r.Waited
	told, r.Waits, r.Waited = why, nil, 0
	if r.step >= ImportConfirmed {
		next = r.after(why)
		var unread *AccountsUnread
		if errors.As(why, &unread) {
			wait = min(importWait<<min(waited, 10), importWaitMost)
			r.Waits, r.Waited, try = unread.Providers, waited+1, 0
		}
	}
	switch { // without %w: one that was stale is told of too
	case next == lookNoMore || next == letGo && r.step == ImportKept:
		told = fmt.Errorf("keep: the import looks no more for the copies of %q: %v", r.Name, why)
	case next == letGo:
		told = fmt.Errorf("keep: the import cannot bring in %q: %v", r.Name, why)
	}
	detail, err := json.Marshal(r.ImportTitle)
	if err != nil {
		return told, err
	}
	err = s.importTx(ctx, &r, func(st *Store) (err error) {
		switch at := ms(now.Add(wait)); {
		case next == letGo && r.step == ImportKept:
			return st.endShowImport(ctx, r)
		case next == letGo:
			return st.endImport(ctx, r)
		case next == lookNoMore:
			_, err = st.db.ExecContext(ctx, `UPDATE keep_imports SET after_at=0,tries=?,detail=? WHERE id=?`, importTurns, string(detail), r.id)
		case r.step == ImportHistory: // it is read for all of them
			_, err = st.db.ExecContext(ctx, `UPDATE keep_imports SET after_at=?,tries=tries+1 WHERE source=? AND step=?`, at, r.source, r.step)
		default:
			_, err = st.db.ExecContext(ctx, `UPDATE keep_imports SET after_at=?,tries=tries+?,detail=? WHERE id=?`, at, try, string(detail), r.id)
		}
		return err
	})
	if errors.Is(err, errImportMoved) {
		return why, nil
	}
	return told, err
}

// read finds out which title it is and what the server has of it. One that is kept
// already is not read any further, and one that cannot be read is left out in the end.
func (i *Imports) read(ctx context.Context, r importRow) error {
	last := r.tries+1 >= importTries
	leave := func(why ImportProblem) error {
		r.Problem, r.key = why, 0
		return i.Store.importTx(ctx, &r, func(st *Store) error { return st.stepImport(ctx, r, ImportReady) })
	}
	i.Prepare(ctx)
	key, err := i.Resolve(ctx, r.Show, r.IDs)
	switch {
	case errors.Is(err, core.ErrNotFound):
		return leave(ImportUnknown)
	case err != nil && last && ctx.Err() == nil:
		return leave(ImportUnread)
	case err != nil:
		return err
	}
	r.key = key
	if kept, err := i.Store.keptAlready(ctx, key); err != nil {
		return err
	} else if kept {
		return i.Store.importTx(ctx, &r, func(st *Store) error { return st.stepImport(ctx, r, ImportReady) })
	}
	t, err := i.Read(ctx, r.source, r.item, r.ImportTitle)
	if err == nil && key.Kind() == core.KindShow {
		err = i.tell(ctx, key, &t)
	}
	if err != nil {
		if last && ctx.Err() == nil {
			return leave(ImportUnread)
		}
		return err
	}
	r.ImportTitle = t
	step := ImportReady
	if len(t.Copies) > 0 {
		step = ImportHistory
	}
	return i.Store.importTx(ctx, &r, func(st *Store) error { return st.stepImport(ctx, r, step) })
}

// tell notes which episodes of t nobody here can tell. Those of a season that the
// catalogue has not loaded are asked for once.
func (i *Imports) tell(ctx context.Context, show core.RatingKey, t *ImportTitle) error {
	for loaded := false; ; loaded = true {
		list, err := i.Episodes(ctx, show)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		t.Lost = 0
		var seasons []int
		for n, at := range importedEpisodes(t.Episodes, list.Episodes) {
			e := &t.Episodes[n]
			if e.Lost = at < 0; !e.Lost {
				continue
			}
			t.Lost++
			if !slices.Contains(seasons, e.Season) && !slices.ContainsFunc(list.Seasons, func(l core.ListedSeason) bool { return l.Season == e.Season && l.Whole }) {
				seasons = append(seasons, e.Season)
			}
		}
		if loaded || len(seasons) == 0 {
			t.cutLost()
			return nil
		}
		if err := i.Load(ctx, show, seasons); err != nil {
			return err
		}
	}
}

func (s *Store) keptAlready(ctx context.Context, key core.RatingKey) (kept bool, err error) {
	return kept, s.db.QueryRowContext(ctx, `SELECT `+strings.Replace(importKeptSQL, `i.title_key`, `?`, 1), key).Scan(&kept)
}

// history has all titles of a server know how their files came in.
func (i *Imports) history(ctx context.Context, first importRow) error {
	var rows []importRow
	files := map[int]bool{}
	if err := i.Store.each(ctx, `SELECT `+importColumns+` FROM keep_imports WHERE source=? AND step=? ORDER BY id`, func(q *sql.Rows) error {
		r, err := scanImport(q)
		for _, c := range r.Copies {
			files[c.File] = true
		}
		rows = append(rows, r)
		return err
	}, first.source, ImportHistory); err != nil {
		return err
	}
	came, whole, err := i.Came(ctx, first.source, files)
	if err != nil {
		return err
	}
	for part := range slices.Chunk(rows, importPage) {
		if err := i.Store.importTx(ctx, &part[0], func(st *Store) error {
			for _, r := range part {
				for n, c := range r.Copies {
					how, said := came[c.File]
					r.Unsaid = r.Unsaid || !said && !whole
					c.Hash, c.Other = how.Hash, how.Other
					if c.Name == "" {
						c.Name = how.Name
					}
					c.From = append(how.From, c.From...)
					r.Copies[n] = c
				}
				if err := st.stepImport(ctx, r, ImportReady); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// bring looks for the copies of a title and then keeps it: what is found is bound, and
// what is not is missing like that of any other title. One that is not wanted there is
// kept only for what is found of it, and one that is kept here already stays as it is.
func (i *Imports) bring(ctx context.Context, r *importRow, now time.Time, room bool) error {
	s := i.Store
	// The row has no name of its own, so only the leader's next turn follows a rename.
	named := r.profile == ""
	if r.step != ImportKept {
		if kept, err := s.keptAlready(ctx, r.key); err != nil {
			return err
		} else if kept {
			return s.importTx(ctx, r, func(st *Store) error { return st.endImport(ctx, *r) })
		}
		if r.profile == "" {
			var err error
			if r.profile, err = (Service{ProfileFor: i.Profile}).profile(ctx, Principal{ID: r.by}, r.key); err != nil {
				return err
			}
		}
	}
	if r.key.Kind() == core.KindShow {
		return i.bringShow(ctx, r, now, room)
	}
	var c ImportCopy
	if len(r.Copies) > 0 {
		c = r.Copies[0]
	}
	found, err := i.look(ctx, *r, []ImportWant{{r.key, c}})
	if err != nil {
		return err
	}
	defer found.Close()
	missing := !found.Has(r.key)
	wanted := r.Wanted && (r.disk || len(r.Copies) == 0 || c.Known())
	switch {
	case missing && !wanted:
		return s.importTx(ctx, r, func(st *Store) error { return st.endImport(ctx, *r) })
	case missing && !room && r.step != ImportMissing:
		return s.importTx(ctx, r, func(st *Store) error { return st.stepImport(ctx, *r, ImportMissing) })
	}
	var bs []ImportBinding
	if !missing {
		if bs, err = found.Bindings(ctx, []core.RatingKey{r.key}); err != nil {
			return err
		}
	}
	err = s.importTx(ctx, r, func(st *Store) error {
		if kept, err := st.keptAlready(ctx, r.key); err != nil || kept {
			return cmp.Or(err, errImportMoved)
		}
		k, err := st.add(ctx, Keep{TitleKey: r.key, Scope: ScopeTitle, Slot: AutoSlot, Profile: r.profile}, Principal{ID: r.by}.reason(), "")
		if errors.Is(err, ErrAlreadyKept) {
			return errImportMoved // at another profile
		}
		if err != nil {
			return err
		}
		if reasons, err := st.Reasons(ctx, k.ID); err != nil || len(reasons) > 1 {
			return cmp.Or(err, errImportMoved) // somebody kept it just now
		}
		if missing {
			// Due now it comes after what people asked for before.
			at, err := st.DatabaseTime(ctx)
			if err != nil {
				return err
			}
			if _, err := st.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Batch: importBatch + rand.Text(), RetryAt: at}); err != nil {
				return err
			}
			return st.endImport(ctx, *r)
		}
		vacant, err := st.Vacancies(ctx, []int64{k.ID})
		if err != nil {
			return err
		}
		for _, b := range bs {
			if bound, err := st.bindFound(ctx, 0, b, vacant, map[core.RatingKey]bool{r.key: !r.Wanted}); err != nil && !errors.Is(err, errBindsNobody) {
				return err
			} else if len(bound) > 0 {
				return st.endImport(ctx, *r)
			}
		}
		return ErrStale // and nothing of it is written
	})
	if err == nil && (missing || named) {
		s.wake(ctx) // its job is due, or its profile can have another name since
	}
	return err
}

// look is Find without the titles there is nothing to look for by. It finds nothing for a
// row that failed too often. What is unclear of single torrents is an error up to the last
// of the tries, and then those titles are missing; at once if a person stopped it.
func (i *Imports) look(ctx context.Context, r importRow, wants []ImportWant) (ImportFound, error) {
	if r.tries >= importTurns {
		return nothingFound{}, nil
	}
	wants = slices.DeleteFunc(wants, func(w ImportWant) bool { return !w.Copy.Known() })
	if len(wants) == 0 {
		return nothingFound{}, nil
	}
	found, err := i.Find(ctx, wants)
	if err == nil && r.tries+1 < importTurns && !r.Stopped {
		if err = found.Unclear(); err != nil {
			found.Close()
		}
	}
	return found, err
}

type nothingFound struct{}

func (nothingFound) Has(core.RatingKey) bool { return false }
func (nothingFound) Unclear() error          { return nil }
func (nothingFound) Bindings(context.Context, []core.RatingKey) ([]ImportBinding, error) {
	return nil, nil
}
func (nothingFound) Close() {}

// bringShow keeps a show with its flags, has its pass make the episodes and binds what
// was found of them. Until its row is gone nothing is searched for it (importing).
func (i *Imports) bringShow(ctx context.Context, r *importRow, now time.Time, room bool) error {
	s := i.Store
	list, err := i.Episodes(ctx, r.key)
	if err != nil {
		return err
	}
	var wants []ImportWant
	at := importedEpisodes(r.Episodes, list.Episodes)
	copies := r.copies()
	for n, e := range r.Episodes {
		if c := copies[e.File]; c != nil && at[n] >= 0 {
			wants = append(wants, ImportWant{list.Episodes[at[n]].Key, *c})
		}
	}
	found, err := i.look(ctx, *r, wants)
	if err != nil {
		return err
	}
	defer found.Close()
	if r.step != ImportKept {
		on, only, lacks := map[core.RatingKey]bool{}, map[core.RatingKey]bool{}, false
		none := !slices.ContainsFunc(wants, func(w ImportWant) bool { return found.Has(w.Title) })
		for n, e := range r.Episodes {
			if at[n] < 0 {
				continue
			}
			key, c := list.Episodes[at[n]].Key, copies[e.File]
			has := found.Has(key)
			wanted := r.Wanted && e.Wanted && (c == nil || r.disk || c.Known())
			on[key], only[key] = has || wanted, has && !wanted
			aired := list.Episodes[at[n]].AirDate
			lacks = lacks || on[key] && !has && !aired.IsZero() && !aired.After(now)
		}
		// What is there is kept and bound at once. What such a show lacks takes its turn like
		// that of any other: only one of which nothing is there waits for room.
		end, waits := !r.Wanted && none, lacks && none && !room && r.step != ImportMissing
		if err := s.importTx(ctx, r, func(st *Store) error {
			if end {
				return st.endImport(ctx, *r)
			}
			if waits {
				return st.stepImport(ctx, *r, ImportMissing)
			}
			kept, err := st.keepImported(ctx, *r, list, on, slices.Contains(at, -1), now)
			if errors.Is(err, ErrStale) {
				return st.endImport(ctx, *r) // somebody keeps it since
			} else if err != nil {
				return err
			}
			r.Only = slices.DeleteFunc(kept, func(o importOnly) bool { return !only[o.Key] })
			return st.stepImport(ctx, *r, ImportKept)
		}); err != nil || end || waits {
			return err
		}
		if r.step = ImportKept; r.tries < importTurns {
			r.tries = 0 // as stepImport has it
		}
	}
	sh, err := s.findShow(ctx, r.key)
	if err != nil {
		return err
	}
	end := func() error {
		err := s.importTx(ctx, r, func(st *Store) error { return st.endShowImport(ctx, *r) })
		if err == nil {
			s.wake(ctx) // it has its turn now, for what it lacks
		}
		return err
	}
	if !sh.kept { // or it was let go meanwhile
		return end()
	}
	for done := false; !done; {
		if _, done, err = s.ReconcileShow(ctx, sh.id, i.Episodes, importPage); err != nil {
			return err
		}
	}
	keeps, err := s.readShowKeeps(ctx, sh.id)
	if err != nil {
		return err
	}
	var ids []int64
	for _, k := range keeps {
		if found.Has(k.key) {
			ids = append(ids, k.id)
		}
	}
	vacant, err := s.Vacancies(ctx, ids)
	if err != nil {
		return err
	}
	var open []core.RatingKey
	for _, v := range vacant {
		open = append(open, v.TitleKey)
	}
	slices.Sort(open)
	bs, err := found.Bindings(ctx, open)
	if err != nil {
		return err
	}
	alone := map[core.RatingKey]bool{}
	for _, o := range r.Only {
		alone[o.Key] = true
	}
	for _, b := range bs {
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			_, err := s.WithTx(tx).bindFound(ctx, sh.id, b, vacant, alone)
			return err
		}); err != nil && !errors.Is(err, errBindsNobody) {
			return err
		}
	}
	return end()
}

// keepImported keeps the show of r as it is wanted there. on are the episodes of the list
// that the server has, and whether each comes: one that the policy says something else of
// is switched on or off by itself. If it has some that nobody can tell (lost), any other
// one of the list that is out can be one of those, so it does not come either. It returns
// the episodes that come. ErrStale if somebody keeps the show since.
func (s *Store) keepImported(ctx context.Context, r importRow, list core.EpisodeList, on map[core.RatingKey]bool, lost bool, now time.Time) (come []importOnly, _ error) {
	want := ShowPolicy{Feeds: true, Auto: true}
	if r.Wanted {
		want.Policy = r.Shows.since(Policy{}, now)
	}
	k, err := s.keepShowAs(ctx, Keep{TitleKey: r.key, Scope: ScopeShow, Slot: AutoSlot, Profile: r.profile}, want, Principal{ID: r.by}.reason(), nil, true)
	if err != nil {
		return nil, err
	}
	e := showRow{key: r.key, by: list.Order.Normalized().Source, policy: want, kept: true}.with(list, nil, nil)
	for _, m := range inOrder(e.members) {
		yes, there := on[m.key]
		if yes {
			come = append(come, importOnly{m.key, m.who()})
		}
		out := Member{AirsAt: fromMS(m.airsAt), Out: m.out}.Aired(now)
		if !there && !(lost && out) || yes == e.wants(want.Policy, m) {
			continue
		}
		choice := choiceOff
		if yes {
			choice = choiceOn
		}
		if err := s.say(ctx, k.ID, m.who(), choice); err != nil {
			return nil, err
		}
	}
	return come, nil
}

// importedEpisodes says which episode of the show's list each of from is: the one with
// its TVDB id; where not both have an id the one with its number, if it came out on the
// same day, or a day off while nothing else in the list is of that very day (a date can be
// the day there or in UTC). It guesses nothing: -1 for any other. An episode of the list
// is only one of from.
func importedEpisodes(from []ImportEpisode, list []core.ListedEpisode) []int {
	type number struct{ season, episode int }
	byID, byNumber, days := map[int64]int{}, map[number]int{}, map[string]bool{}
	day := func(e core.ListedEpisode) time.Time { return e.AirDate.UTC().Truncate(24 * time.Hour) }
	for i, e := range list {
		if e.IDs.TVDB > 0 {
			byID[e.IDs.TVDB] = i
		}
		byNumber[number{e.Season, e.Episode}] = i
		if !e.AirDate.IsZero() {
			days[day(e).Format(time.DateOnly)] = true
		}
	}
	out, taken := make([]int, len(from)), map[int]bool{}
	for i, e := range from {
		out[i] = -1
		at, ok := byID[e.TVDB]
		if !ok || e.TVDB <= 0 {
			if at, ok = byNumber[number{e.Season, e.Episode}]; ok {
				aired, err := time.Parse(time.DateOnly, strings.TrimSpace(e.Aired))
				off := day(list[at]).Sub(aired).Abs()
				ok = (e.TVDB <= 0 || list[at].IDs.TVDB <= 0) && err == nil && !list[at].AirDate.IsZero() &&
					(off == 0 || off == 24*time.Hour && !days[aired.Format(time.DateOnly)])
			}
		}
		if ok && !taken[at] {
			out[i], taken[at] = at, true
		}
	}
	return out
}

// importBatch begins the batch of a job that an import made for a title that was missing.
const importBatch = "import-"

// Imported reports whether the job is of an import, which adds hundreds of titles at once:
// nobody waits for one of them. A press on it makes another job.
func (j Job) Imported() bool { return j.Kind == JobAdd && strings.HasPrefix(j.Batch, importBatch) }

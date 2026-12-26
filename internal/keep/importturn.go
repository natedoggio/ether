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
	// Profile is Service.ProfileFor, Version Service.FurtherVersion, AddsOn as with Lists,
	// Known whether every live server knows ImportedStep, the newest of what an import writes: an older
	// one that leads would search for what came from Usenet, say.
	Profile ProfileFor
	Version func(id string) (Version, bool)
	// InVersions is Service.InVersions, for an import into no version; optional.
	InVersions func(context.Context, Keep, List) Keep
	// Follow makes a collection of films here, if there is none that is all of it, and reads it.
	// It may be asked again for one that it had begun with.
	Follow func(ctx context.Context, name string, c ImportCollection) (ImportList, error)
	AddsOn func() bool
	Known  func(context.Context) (bool, error)

	filling   filling
	forgotten time.Time // when what was never confirmed was last looked for
	library   importLibrary
}

// ImportList is a collection here that is to be a list.
type ImportList struct {
	Source string
	// There: it is a list already, on or off, and stays as a person left it. Nothing below is
	// of such a one.
	There   bool
	Reading ListReading
	// Still reports, in the transaction that switches it on, whether it is still all of the
	// collection and nothing else.
	Still func(context.Context, *sql.Tx) (bool, error)
}

// importLibrary are the films that a server has, of the row they were read from.
type importLibrary struct {
	row int64
	has map[core.RatingKey]bool
}

// ImportWant is a title to look for by what a server knows of its file.
type ImportWant struct {
	Title core.RatingKey
	Copy  ImportCopy
	// Loose is an episode that is not monitored there: the show does not wait for Usenet to
	// say what only that one can be from.
	Loose bool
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

// ImportBinding binds titles to one torrent or NZB that was found. Of the vacancy of each only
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

// canBind notes which titles of b can be bound to it in a version, as bindPage will see it.
func (s *Store) canBind(ctx context.Context, b ImportBinding, slot string, can map[core.RatingKey]bool) error {
	h := b.Hold
	if there, err := s.holdOf(ctx, h); err == nil {
		h.ID, h.Name = there.ID, cmp.Or(there.Name, h.Name) // blocks may name it by that
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	var keys []any
	for _, f := range b.Fills {
		keys = append(keys, f.TitleKey)
	}
	if len(keys) == 0 {
		return nil
	}
	rows := map[core.RatingKey]int64{} // it can have had a copy there
	if err := s.each(ctx, `SELECT id,title_key FROM keep_titles WHERE scope='title' AND slot=? AND title_key IN (`+marks(len(keys))+`)`, func(q *sql.Rows) error {
		var id int64
		var key core.RatingKey
		err := q.Scan(&id, &key)
		rows[key] = id
		return err
	}, append([]any{slot}, keys...)...); err != nil {
		return err
	}
	may, err := s.mayBind(ctx, h, b.Fills)
	if err != nil {
		return err
	}
	for _, f := range b.Fills {
		f.KeepID = rows[f.TitleKey]
		can[f.TitleKey] = can[f.TitleKey] || may(f) // one of its copies is enough
	}
	return b.Check()
}

const (
	// importWait is how long a title is put off whose account or server did not answer,
	// importSoon after a first failure of another kind. For an account it is twice as long
	// each time in a row, up to importWaitMost, so that one which works again by itself is
	// noticed the same day. Once the accounts are edited it is tried at once (AccountsEdited).
	importWait     = 10 * time.Minute
	importWaitMost = 6 * time.Hour
	importSoon     = time.Minute
	// importWaits is how long a show that is kept waits for its copies at most.
	importWaits = 24 * time.Hour
	// importTries is how often a title is read there before it is left out.
	importTries = 3
	// importTurns is how often in a row bringing a title in can fail before its copies are
	// looked for no more (importRow.after).
	importTurns = 10
	// importLasts is how long what is no title is tried without any of it done.
	importLasts = 24 * time.Hour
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
	whole  bool
	again  bool
	ImportTitle
	// profile is the one of its version, home that of the title's first version: the same
	// but for a further one.
	profile, home string
	version       string
	// further are the versions that a title gets beside the first one if none was named
	// (Imports.InVersions).
	further []Version
	// over: the row went as it was judged (importTx).
	over bool
}

// slot is the row of a title that the import is for.
func (r importRow) slot() string { return cmp.Or(r.version, AutoSlot) }

// into is what the title is kept in if nobody keeps it yet.
func (r importRow) into(scope Scope) Keep {
	k := Keep{TitleKey: r.key, Scope: scope, Slot: AutoSlot, Profile: r.home}
	switch {
	case r.slot() != AutoSlot:
		k.Versions = []Version{{r.version, r.profile}}
	case len(r.further) > 0:
		k.Versions = append([]Version{{AutoSlot, r.home}}, r.further...)
	}
	return k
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
// there of that (ImportTitle.Stopped) waits for nothing. So is an older server, and whoever
// plays while Usenet would have to be asked. Anything else
// may fail importTurns times in a row, and once more without the look. (What is unclear of
// one torrent never comes that far: look goes on without it before.) A show that is kept waits for
// nothing longer than importWaits, for nothing is searched for it meanwhile.
func (r importRow) after(why error, now time.Time) importTurn {
	var unread *AccountsUnread
	switch {
	case r.Stopped, r.step == ImportKept && r.Kept != 0 && now.Sub(fromMS(r.Kept)) >= importWaits:
		return letGo
	case r.step > ImportKept && r.Since != 0 && now.Sub(fromMS(r.Since)) >= importLasts:
		return letGo
	case r.step > ImportKept:
		return tryAgain
	case errors.As(why, &unread) || noTry(why) || r.tries+1 < importTurns:
		return tryAgain
	case r.tries+1 == importTurns && r.step != ImportKept:
		return lookNoMore
	}
	return letGo
}

// noTry reports what a title waits for that has nothing to do with it.
func noTry(why error) bool {
	return errors.Is(why, ErrOlderServer) || errors.Is(why, core.ErrPlaybackFirst)
}

const importColumns = `id,source,item,title_key,by_id,step,tries,disk,whole,usenet,profile,version,detail`

func scanImport(row interface{ Scan(...any) error }, more ...any) (r importRow, err error) {
	var detail string
	if err = row.Scan(append([]any{&r.id, &r.source, &r.item, &r.key, &r.by, &r.step, &r.tries, &r.disk, &r.whole, &r.again, &r.profile, &r.version, &detail}, more...)...); err == nil {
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

// importingKeep reports whether a title is an episode of one of these shows.
func (s *Store) importingKeep(ctx context.Context, keep int64) (bool, error) {
	open, err := s.importing(ctx)
	if err != nil || len(open) == 0 {
		return false, err
	}
	shows, err := s.showIDs(ctx, open)
	if err != nil {
		return false, err
	}
	reasons, err := s.Reasons(ctx, keep)
	return slices.Contains(shows, ShowOf(reasons)), err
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
	var some, beside bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_imports WHERE step<?),EXISTS(SELECT 1 FROM keep_imports WHERE step>? AND step<?)`, ImportGivenUp, ImportKept, ImportGivenUp).Scan(&some, &beside); err != nil {
		return false, 0, err
	}
	if !some {
		i.library = importLibrary{}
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
	r, next, err := s.nextImport(ctx, now, room, beside)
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
	case ImportCollecting:
		err = i.collect(ctx, r)
	default:
		err = i.bring(ctx, r, now, room)
	}
	switch {
	case err == nil || errors.Is(err, ErrImportMoved):
		return true, 0, nil
	case ctx.Err() != nil || errors.Is(err, ErrNotLeader):
		return false, 0, err
	}
	told, later := s.putOffImport(ctx, *r, now, err)
	return later == nil, 0, errors.Join(told, later)
}

// collect switches on the list of a collection, with its first reading: what the server has of
// the films of that one, or never takes in, is left alone, and so is what is out by then.
func (i *Imports) collect(ctx context.Context, r *importRow) error {
	s := i.Store
	has, err := i.has(ctx, r.source)
	if err != nil {
		return err
	}
	l, err := i.Follow(ctx, r.Name, *r.Collection)
	if err != nil {
		return err
	}
	return s.importTx(ctx, r, func(st *Store) error {
		if !l.There {
			if tx, ok := st.db.(*sql.Tx); ok && l.Still != nil {
				if still, err := l.Still(ctx, tx); err != nil || !still {
					return cmp.Or(err, ErrImportMoved) // it is looked for once more
				}
			}
			if err := st.follow(ctx, r.by, l.Source, l.Reading, func(key core.RatingKey) bool { return has[key] || slices.Contains(r.Collection.Excluded, key) }); err != nil {
				return err
			}
		}
		if err := st.endImport(ctx, *r); err != nil {
			return err
		}
		return st.dropLibrary(ctx, r.source)
	})
}

// has are the films that the server of an import has. They are read once for all of its
// collections: they do not change while the import has its row.
func (i *Imports) has(ctx context.Context, source string) (map[core.RatingKey]bool, error) {
	var row int64
	if err := i.Store.db.QueryRowContext(ctx, `SELECT id FROM keep_imports WHERE source=? AND item=?`, source, ImportLibraryItem).Scan(&row); errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("keep: nobody knows what the server has")
	} else if err != nil || row == i.library.row {
		return i.library.has, err
	}
	var detail string
	var t ImportTitle
	if err := i.Store.db.QueryRowContext(ctx, `SELECT detail FROM keep_imports WHERE id=?`, row).Scan(&detail); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(detail), &t); err != nil {
		return nil, err
	}
	i.library = importLibrary{row, make(map[core.RatingKey]bool, len(t.Library))}
	for _, id := range t.Library {
		i.library.has[core.MovieKey(id)] = true
	}
	return i.library.has, nil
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
// what waits for room. A server's history is read once all of its titles are. beside: there are
// rows that are no titles.
func (s *Store) nextImport(ctx context.Context, now time.Time, room, beside bool) (*importRow, time.Time, error) {
	order := []int{ImportRead, ImportHistory, ImportKept, ImportConfirmed}
	waits := []int{ImportRead, ImportHistory, ImportConfirmed, ImportMissing, ImportKept}
	if beside {
		order, waits = append(order, ImportCollecting), append(waits, ImportCollecting)
	}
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
	for _, step := range waits {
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

// ErrImportMoved is work for a title of an import that is not as it was when it began.
var ErrImportMoved = fmt.Errorf("keep: the import is not as it was: %w", ErrStale)

// importTx has do write what becomes of a row, and is the one way for that: all that was read or
// judged before is a proposal. It is a transaction of the leader, with the import of its server
// locked and then the lists that have the title, which whoever stops it holds (locks.go).
// ErrImportMoved if a person stopped the import meanwhile. A title that was not begun with and
// that somebody stopped does not come: its row goes, and r is over without do. r gets
// the profile that its row has now: it can have been renamed since r was read.
func (s *Store) importTx(ctx context.Context, r *importRow, do func(*Store) error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet, st.ofImport = true, true
		if err := st.lockImport(ctx, tx, r.source); err != nil {
			return err
		}
		begins, stopped := r.step == ImportConfirmed || r.step == ImportMissing, false
		if begins {
			if _, err := st.lockListsOf(ctx, r.key); err != nil {
				return err
			}
		}
		now, err := scanImport(tx.QueryRowContext(ctx, `SELECT `+importColumns+`,`+importStoppedSQL+` FROM keep_imports i WHERE id=? AND step=?`, r.id, r.step), &stopped)
		if errors.Is(err, sql.ErrNoRows) || err == nil && now.Stopped != r.Stopped {
			return ErrImportMoved
		} else if err != nil {
			return err
		}
		if r.over = begins && stopped; r.over {
			return st.endImport(ctx, *r)
		}
		if now.profile != "" {
			r.profile, r.home = now.profile, now.profile // only the first version's is there
		}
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
			if _, err := tx.ExecContext(ctx, `DELETE`+old+` AND source=?`, append(overBy(now), source)...); err != nil {
				return err
			}
			return s.WithTx(tx).dropLibrary(ctx, source)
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

// endShowImport ends the row of a show that is kept, and only now anything is searched for it
// (filledBy). In one that was kept before it changes nothing. In one that the import began an episode
// that is on for nothing but its copy (ImportTitle.onlyCopied) and has none after all is switched off,
// also one that the catalogue learned of meanwhile, and the show is not kept any more if it was for
// such ones alone and none has. That goes by the choices that the import itself wrote: what a person
// said since stays, whatever it is. What is switched off is let go of right here (chooseEpisode).
func (s *Store) endShowImport(ctx context.Context, r importRow) error {
	if err := s.endImport(ctx, r); err != nil {
		return err
	}
	sh, err := s.lockShow(ctx, `title_key=? AND slot=?`, r.key, AutoSlot)
	if errors.Is(err, ErrNotFound) {
		return nil // it was let go meanwhile
	} else if err != nil {
		return err
	}
	copies := r.copies()
	if !r.Began || !slices.ContainsFunc(r.Episodes, func(e ImportEpisode) bool { return r.onlyCopied(e, copies[e.File], r.disk, r.again) }) {
		return s.showChanged(ctx, sh.id)
	}
	stored, choices := map[core.RatingKey]memberRow{}, map[string]saying{}
	if err := errors.Join(s.readMembers(ctx, stored, sh.id, ``), s.readChoices(ctx, choices, sh.id, ``)); err != nil {
		return err
	}
	imported := func(who string) bool { return choices[who].by == r.id }
	var keys []int64
	for _, e := range r.Episodes {
		if e.Key != 0 {
			keys = append(keys, int64(e.Key))
		}
	}
	bound := map[core.RatingKey]bool{}
	// A copy counts in each version that the show is kept in: another import can have brought it.
	if err := inChunks(keys, func(in string, args []any) error {
		return s.each(ctx, `SELECT title_key FROM keep_bindings WHERE hold_id IS NOT NULL AND title_key`+in+`
 AND (SELECT vu.slot FROM keep_titles vu WHERE vu.id=keep_id) IN (SELECT v.slot FROM keep_titles v WHERE v.id=? AND v.has_version=1 OR v.version_of=?)`, func(rows *sql.Rows) error {
			var key core.RatingKey
			err := rows.Scan(&key)
			bound[key] = true
			return err
		}, append(args, sh.id, sh.id)...)
	}); err != nil {
		return err
	}
	// Those that lost their copy, or never had one, by who they are.
	off, some := map[string]core.RatingKey{}, false
	for _, e := range r.Episodes {
		if !r.onlyCopied(e, copies[e.File], r.disk, r.again) {
			continue
		}
		who := e.Who
		if m, ok := stored[e.Key]; ok {
			who = m.who()
		} else if who == "" {
			if e.TVDB <= 0 {
				continue // nobody can ever tell which one it was
			}
			who = Story{By: core.MetadataTVDB, ID: e.TVDB}.id()
		}
		if bound[e.Key] {
			some = true
			continue
		}
		// One that had no choice then, for nobody could tell it, gets one now.
		if _, said := choices[who]; imported(who) || !said && e.Who == "" {
			off[who] = e.Key
		}
	}
	said := func(who string) bool { return choices[who].choice == choiceOn && !imported(who) }
	if p := sh.policy.Policy; !some && !r.Wanted && !p.All && !p.Future && !p.Specials && len(p.Seasons) == 0 && !slices.ContainsFunc(slices.Collect(maps.Keys(choices)), said) {
		_, err := s.RemoveReason(ctx, sh.id, Principal{ID: r.by}.reason())
		return err
	}
	var keeps []showKeep
	if len(off) > 0 {
		if keeps, err = s.readShowKeeps(ctx, sh.id); err != nil {
			return err
		}
	}
	var gone []int64
	for _, k := range keeps {
		if slices.Contains(slices.Collect(maps.Values(off)), k.key) {
			gone = append(gone, k.id)
		}
	}
	if slices.Sort(gone); len(gone) > 0 {
		if err := s.lockKeeps(ctx, gone); err != nil {
			return err
		}
		if _, err := s.lockTitles(ctx, gone, titleLocks{}); err != nil {
			return err
		}
	}
	say := map[string]string{}
	for who := range off {
		say[who] = choiceOff
	}
	if err := s.sayImported(ctx, sh.id, say, r.id); err != nil {
		return err
	}
	// What came stays on, as the show says or by its choice.
	policy, _ := sh.wants(nil)
	e := newShowEpisodes(sh.by, stored, nil)
	for _, key := range slices.Sorted(maps.Keys(stored)) {
		m := stored[key]
		if _, not := off[m.who()]; not || !imported(m.who()) || choices[m.who()].choice != choiceOn || !e.wants(policy, m) {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_show_choices WHERE show_id=? AND episode=?`, sh.id, m.who()); err != nil {
			return err
		}
	}
	if len(gone) > 0 {
		if err := s.letGo(ctx, sh, gone, false); err != nil {
			return err
		}
	}
	return s.showChanged(ctx, sh.id)
}

func (s *Store) stepImport(ctx context.Context, r importRow, step int) error {
	r.Waits, r.Waited, r.Since = nil, 0, 0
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
	if r.step > ImportKept && r.Since == 0 {
		r.Since = ms(now)
	}
	if r.step >= ImportConfirmed {
		next = r.after(why, now)
		var unread *AccountsUnread
		if errors.As(why, &unread) {
			wait = min(importWait<<min(waited, 10), importWaitMost)
			r.Waits, r.Waited, try = unread.Providers, waited+1, 0
			if r.step == ImportKept && r.Kept != 0 { // nothing is searched for it meanwhile
				wait = max(min(wait, fromMS(r.Kept).Add(importWaits).Sub(now)), importSoon)
			}
		} else if noTry(why) {
			try = 0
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
		case next == letGo && r.step > ImportKept:
			return st.stepImport(ctx, r, ImportGivenUp)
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
	if errors.Is(err, ErrImportMoved) {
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
	if kept, err := i.Store.keptAlready(ctx, key, r.version); err != nil {
		return err
	} else if kept {
		return i.Store.importTx(ctx, &r, func(st *Store) error { return st.stepImport(ctx, r, ImportReady) })
	}
	t, err := i.Read(ctx, r.source, r.item, r.ImportTitle)
	if err == nil && key.Kind() == core.KindShow {
		if err = i.tell(ctx, key, &t); err == nil && r.version != "" {
			err = i.beside(ctx, key, &t)
		}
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

// beside marks what a show is kept with that is kept in other versions, and compares it with
// what the server does not list. It clears the marks of one that is not kept.
func (i *Imports) beside(ctx context.Context, key core.RatingKey, t *ImportTitle) error {
	list, err := i.Episodes(ctx, key)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	s := i.Store
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	t.Beside = nil
	sh, err := s.findShow(ctx, key)
	if err != nil || !sh.kept {
		return err
	}
	before, err := s.wantedBefore(ctx, sh, list)
	if err != nil {
		return err
	}
	at, lost := map[core.RatingKey]int{}, false
	for n, m := range importedEpisodes(t.Episodes, list.Episodes) {
		if m >= 0 {
			at[list.Episodes[m].Key] = n
		}
		lost = lost || m < 0
		t.Episodes[n].Was, t.Episodes[n].Out, t.Episodes[n].Off, t.Episodes[n].Lost = false, false, false, m < 0
	}
	out := &ImportBeside{was: map[core.RatingKey]bool{}}
	policy := t.Shows.since(Policy{}, now)
	for _, m := range before.members {
		member := Member{Season: m.season, AirsAt: fromMS(m.airsAt), Out: m.out}
		was, aired := before.on(m), member.Aired(now)
		out.was[m.key] = was
		if n, listed := at[m.key]; listed {
			t.Episodes[n].Was, t.Episodes[n].Out, t.Episodes[n].Off = was, aired, !was && before.said[m.who()]
			continue
		}
		wanted := false
		if t.Wanted && len(t.Episodes) > 0 && !(lost && aired) { // any of those can be this one
			wanted, _ = Monitored(policy, member)
		}
		switch {
		case was && !wanted:
			if out.Lacks++; aired {
				out.Searched++
			}
		case !was && wanted && aired:
			out.Added++
		}
	}
	t.Beside = out
	return nil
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

// keptAlready reports whether somebody keeps a title in that version.
func (s *Store) keptAlready(ctx context.Context, key core.RatingKey, version string) (kept bool, err error) {
	return kept, s.db.QueryRowContext(ctx, `SELECT `+importKeptSQL+` FROM (SELECT CAST(? AS BIGINT) AS title_key,CAST(? AS TEXT) AS version) i`, key, version).Scan(&kept)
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
					c.Hash, c.Other, c.NZBs = how.Hash, how.Other, how.NZBs
					if c.Name == "" {
						c.Name = how.Name
					}
					c.From = append(how.From, c.From...)
					if c.Size > 0 { // else only the name in its .strm says which file it is
						c.Download, c.At = how.Download, ImportPaths(append(c.At, how.At...)...)
					}
					if !c.unstored() {
						c.Download, c.At = "", nil
					}
					r.Copies[n] = c
				}
				if err := errors.Join(st.stepImport(ctx, r, ImportReady), st.holdNZBs(ctx, r)); err != nil {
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

// holdNZBs has the vault keep the NZBs that the files of r can be from.
func (s *Store) holdNZBs(ctx context.Context, r importRow) error {
	keys := map[string]bool{}
	for _, c := range r.Copies {
		for _, n := range c.NZBs {
			keys[n.Key] = true
		}
	}
	for part := range slices.Chunk(slices.Sorted(maps.Keys(keys)), 256) {
		var args []any
		for _, key := range part {
			args = append(args, r.id, key)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_import_nzbs(import_id,vault_key) VALUES `+values(len(part), 2)+` ON CONFLICT DO NOTHING`, args...); err != nil {
			return err
		}
	}
	return nil
}

// bring looks for the copies of a title and then keeps it: what is found is bound, and
// what is not is missing like that of any other title. One that is not wanted there is
// kept only for what is found of it, and one that is kept here already, in the version of the
// import, stays as it is.
func (i *Imports) bring(ctx context.Context, r *importRow, now time.Time, room bool) error {
	s := i.Store
	// The row has no name of its own, so only the leader's next turn follows a rename.
	named := r.profile == ""
	if r.step != ImportKept {
		if kept, err := s.keptAlready(ctx, r.key, r.version); err != nil {
			return err
		} else if kept {
			return s.importTx(ctx, r, func(st *Store) error { return st.endImport(ctx, *r) })
		}
		if r.home = r.profile; r.home == "" {
			var err error
			if r.home, err = (Service{ProfileFor: i.Profile}).profile(ctx, Principal{ID: r.by}, r.key); err != nil {
				return err
			}
			r.profile = r.home
		}
		if r.slot() != AutoSlot {
			v, there := Version{}, false
			if i.Version != nil {
				v, there = i.Version(r.version)
			}
			if !there {
				return errors.Join(fmt.Errorf("keep: the import from %q ends: the version that it is for is not there any more", r.source), s.dropImport(ctx, r))
			}
			r.profile = v.Profile
		} else if r.version == "" && r.Wanted && i.InVersions != nil {
			// What is not monitored there is kept for its copy alone.
			k := i.InVersions(ctx, r.into(scopeOf(r.key)), List{})
			if k.unready != nil {
				return k.unready
			}
			r.further = slices.DeleteFunc(k.Versions, func(v Version) bool { return v.ID == AutoSlot })
		}
	}
	if r.key.Kind() == core.KindShow {
		return i.bringShow(ctx, r, now, room)
	}
	var c ImportCopy
	if len(r.Copies) > 0 {
		c = r.Copies[0]
	}
	found, err := i.look(ctx, *r, []ImportWant{{Title: r.key, Copy: c}})
	if err != nil {
		return err
	}
	defer found.Close()
	missing, several := !found.Has(r.key), len(r.further) > 0
	wanted := r.Wanted && (r.disk || len(r.Copies) == 0 || c.Known())
	switch {
	case missing && wanted && c.Other && !r.again:
		return s.leaveOut(ctx, r)
	case missing && !wanted:
		return s.importTx(ctx, r, func(st *Store) error { return st.endImport(ctx, *r) })
	case (missing || several) && !room && r.step != ImportMissing: // something is searched for
		return s.importTx(ctx, r, func(st *Store) error { return st.stepImport(ctx, *r, ImportMissing) })
	}
	var bs []ImportBinding
	if !missing {
		if bs, err = found.Bindings(ctx, []core.RatingKey{r.key}); err != nil {
			return err
		}
	}
	removals, err := s.importRemovals(ctx, *r)
	if err != nil {
		return err
	}
	err = s.importTx(ctx, r, func(st *Store) error {
		st.removals = removals
		row, err := st.keepImportedFilm(ctx, *r, bs)
		if err != nil {
			return err
		}
		if row == 0 {
			return st.endImport(ctx, *r)
		}
		search := func(rows []int64) error {
			// Due now it comes after what people asked for before.
			at, err := st.DatabaseTime(ctx)
			if err != nil {
				return err
			}
			batch := importBatch + rand.Text()
			for _, id := range rows {
				if _, err := st.AddJob(ctx, Job{KeepID: id, Kind: JobAdd, Batch: batch, RetryAt: at}); err != nil {
					return err
				}
			}
			return st.endImport(ctx, *r)
		}
		rows := []int64{row}
		if several {
			if rows, err = st.allRows(ctx, rows); err != nil {
				return err
			}
		}
		if missing {
			return search(rows)
		}
		vacant, err := st.Vacancies(ctx, []int64{row})
		if err != nil {
			return err
		}
		for _, b := range bs {
			if bound, err := st.bindFound(ctx, 0, b, vacant, map[core.RatingKey]bool{r.key: !r.Wanted}); err != nil && !errors.Is(err, errBindsNobody) {
				return err
			} else if len(bound) > 0 && several {
				return search(slices.DeleteFunc(rows, func(id int64) bool { return id == row }))
			} else if len(bound) > 0 {
				return st.endImport(ctx, *r)
			}
		}
		return ErrStale // and nothing of it is written
	})
	if err == nil && (missing || several || named) {
		s.wake(ctx) // its job is due, or its profile can have another name since
	}
	return err
}

// leaveOut ends the row of a film that nobody keeps yet, for a copy from Usenet that cannot
// be brought over: the person has it, and nobody searches for that again unasked. A later
// import finds it anew.
func (s *Store) leaveOut(ctx context.Context, r *importRow) error {
	if err := s.importTx(ctx, r, func(st *Store) error { return st.endImport(ctx, *r) }); err != nil {
		return err
	}
	return fmt.Errorf("keep: the import leaves out %q: its copy is from Usenet, and Ether cannot tell which one it is", r.Name)
}

// dropImport ends the import that r is of, but for a show that it has kept already.
func (s *Store) dropImport(ctx context.Context, r *importRow) error {
	return s.importTx(ctx, r, func(st *Store) error {
		_, err := st.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE source=? AND step<>?`, r.source, ImportKept)
		return err
	})
}

// importRemovals is lookForRemovals for a film whose first version an import has stand again.
func (s *Store) importRemovals(ctx context.Context, r importRow) (map[accountItem]removal, error) {
	if r.version != AutoSlot {
		return nil, nil
	}
	ids, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE title_key=? AND scope='title' AND slot='`+AutoSlot+`' AND has_version=0`, r.key)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return s.lookForRemovals(ctx, ids)
}

// keepImportedFilm keeps the film of r in the version of its import, beside those it is kept
// in, and returns the row that is to get a copy: none if the version has its former one again.
// found is the copy that it is to be bound to then.
func (s *Store) keepImportedFilm(ctx context.Context, r importRow, found []ImportBinding) (row int64, err error) {
	if kept, err := s.keptAlready(ctx, r.key, r.version); err != nil || kept {
		return 0, cmp.Or(err, ErrImportMoved)
	}
	by := Principal{ID: r.by}.reason()
	var k Keep
	if err = ErrNotFound; r.version != "" {
		k, err = s.Find(ctx, r.key, ScopeTitle, AutoSlot)
	}
	switch {
	case errors.Is(err, ErrNotFound):
		if k, err = s.add(ctx, r.into(ScopeTitle), by, ""); errors.Is(err, ErrAlreadyKept) {
			return 0, ErrImportMoved // at another profile
		} else if err != nil {
			return 0, err
		}
		if reasons, err := s.Reasons(ctx, k.ID); err != nil || len(reasons) > 1 {
			return 0, cmp.Or(err, ErrImportMoved) // somebody kept it just now
		}
		if r.version == "" {
			return k.ID, nil
		}
		if err := s.versionsSet(ctx, true, k.ID); err != nil {
			return 0, err
		}
		rows, err := s.inVersion(ctx, []int64{k.ID}, r.slot())
		if err != nil || len(rows) == 0 {
			return 0, cmp.Or(err, ErrStale)
		}
		return rows[0], nil
	case err != nil:
		return 0, err
	}
	tx, ok := s.db.(*sql.Tx)
	if !ok {
		return 0, errors.New("keep: an import keeps a title in a transaction")
	}
	if k, err = lockKeep(ctx, tx, k.ID); err != nil {
		return 0, err
	}
	locks := titleLocks{found: found}
	if r.slot() == AutoSlot {
		locks.back = []int64{k.ID}
	}
	if _, err := s.lockTitles(ctx, []int64{k.ID}, locks); err != nil {
		return 0, err
	}
	if _, err := s.insertReason(ctx, tx, k, by, ms(s.now()), ""); err != nil {
		return 0, err
	}
	there := false
	did, err := s.changeVersions(ctx, []int64{k.ID}, func(now []Version) []Version {
		if there = slices.ContainsFunc(now, func(v Version) bool { return v.ID == r.slot() }); there {
			return now
		}
		return with(Version{r.slot(), r.profile})(now)
	})
	if err == nil && there {
		return 0, ErrImportMoved // a person gave it that version just now, with a profile of their own
	}
	if err == nil {
		err = s.versionsSet(ctx, true, k.ID)
	}
	if err == nil {
		err = s.recordVersions(ctx, did, r.by)
	}
	if err == nil {
		err = s.evidence(ctx, tx, EvidenceKeep(k.ID))
	}
	if err != nil || len(did.missing) == 0 {
		return 0, err
	}
	return did.missing[0], nil
}

// inVersion are the rows for one version of the titles with these first rows.
func (s *Store) inVersion(ctx context.Context, titles []int64, slot string) (out []int64, err error) {
	if slot == AutoSlot {
		return titles, nil
	}
	for part := range slices.Chunk(titles, 256) {
		ids, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE version_of IN (`+marks(len(part))+`) AND slot=? ORDER BY id`, append(anys(part), slot)...)
		if err != nil {
			return nil, err
		}
		out = append(out, ids...)
	}
	return out, nil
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
	r.Beside = nil
	if r.step != ImportKept && r.version != "" {
		if err := i.beside(ctx, r.key, &r.ImportTitle); err != nil { // by what it is kept with now
			return err
		}
	}
	var wants []ImportWant
	at := importedEpisodes(r.Episodes, list.Episodes)
	for n, m := range at {
		if r.Episodes[n].Lost = m < 0; m >= 0 {
			r.Episodes[n].Key = list.Episodes[m].Key // which the end goes by as well
		}
	}
	copies := r.copies()
	for n, e := range r.Episodes {
		if c := copies[e.File]; c != nil && at[n] >= 0 {
			wants = append(wants, ImportWant{list.Episodes[at[n]].Key, *c, !r.Wanted || !e.Wanted})
		}
	}
	found, err := i.look(ctx, *r, wants)
	if err != nil {
		return err
	}
	defer found.Close()
	has := func(key core.RatingKey) bool { return found.Has(key) }
	var bs []ImportBinding
	if r.step != ImportKept {
		joined := r.Beside != nil
		if r.version != "" {
			// What it is kept with gets the version for good, also an episode that a person
			// keeps by itself. So the copies are proven before. What is not monitored, and new
			// to a show that is kept, does not come for its copy (ImportTitle.brings), nor does
			// what somebody has off.
			var keys []core.RatingKey
			for n, m := range at {
				if m >= 0 && found.Has(list.Episodes[m].Key) && (!joined || r.Episodes[n].Was || r.Wanted && r.Episodes[n].Wanted && !r.Episodes[n].Off) {
					keys = append(keys, list.Episodes[m].Key)
				}
			}
			if bs, err = found.Bindings(ctx, keys); err != nil {
				return err
			}
			proven := map[core.RatingKey]bool{}
			for _, b := range bs {
				if err := s.canBind(ctx, b, r.slot(), proven); err != nil {
					return err
				}
			}
			has = func(key core.RatingKey) bool { return proven[key] }
		}
		if !r.again { // the person has it, and nobody searches for that again unasked
			r.switchOff(func(n int, c ImportCopy) bool { return c.Other && !has(list.Episodes[at[n]].Key) })
		}
		on, only, lacks := map[core.RatingKey]bool{}, map[core.RatingKey]bool{}, false
		none, part := true, false
		for n, e := range r.Episodes {
			if at[n] < 0 {
				continue
			}
			key, has := list.Episodes[at[n]].Key, has(list.Episodes[at[n]].Key)
			wanted := r.wants(e, copies[e.File], r.disk)
			none = none && !has
			// One that is kept for its copy alone is searched for in every other version.
			on[key], only[key] = wanted || has && len(r.further) == 0, has && r.onlyCopied(e, copies[e.File], r.disk, r.again)
			aired := list.Episodes[at[n]].AirDate
			lacks = lacks || (on[key] || e.Was) && !has && !aired.IsZero() && !aired.After(now)
		}
		if joined {
			is := r.brings(r.disk, func(n int) bool { return at[n] >= 0 && has(list.Episodes[at[n]].Key) })
			part, lacks = is.Lacks > 0, lacks || is.Searched > 0
		}
		// What is there is kept and bound at once. What such a show lacks takes its turn like
		// that of any other: only one of which nothing is there waits for room.
		end := part && !r.whole || !part && !r.Wanted && none
		waits := lacks && none && !room && r.step != ImportMissing
		if err := s.importTx(ctx, r, func(st *Store) error {
			if end {
				return st.endImport(ctx, *r)
			}
			if waits {
				return st.stepImport(ctx, *r, ImportMissing)
			}
			err := st.keepImported(ctx, r, list, on, only, slices.Contains(at, -1), now)
			if errors.Is(err, ErrStale) && r.version == "" {
				return st.endImport(ctx, *r) // somebody keeps it since
			} else if err != nil {
				return err
			}
			r.Kept, r.Began = ms(now), !joined
			return st.stepImport(ctx, *r, ImportKept)
		}); err != nil || end || waits || r.over {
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
	for done, again := false, 0; !done; {
		_, done, err = s.ReconcileShow(ctx, sh.id, i.Episodes, importPage)
		if errors.Is(err, ErrStale) && again < 3 {
			again++ // it came to an episode that somebody keeps in fewer versions
		} else if err != nil {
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
	if ids, err = s.inVersion(ctx, ids, r.slot()); err != nil {
		return err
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
	if bs == nil {
		if bs, err = found.Bindings(ctx, open); err != nil {
			return err
		}
	}
	alone := map[core.RatingKey]bool{} // whatever the show was kept with before
	for n, e := range r.Episodes {
		if at[n] >= 0 && !(r.Wanted && e.Wanted) {
			alone[list.Episodes[at[n]].Key] = true
		}
	}
	for _, b := range bs {
		if err := s.importTx(ctx, r, func(st *Store) error {
			_, err := st.bindFound(ctx, sh.id, b, vacant, alone)
			return err
		}); err != nil && !errors.Is(err, errBindsNobody) {
			return err
		}
	}
	return end()
}

// showBefore is what a show was kept with.
type showBefore struct {
	members []memberRow
	on      func(memberRow) bool
	stored  map[core.RatingKey]memberRow
	choices map[string]saying
	said    map[string]bool // whose choice is a person's
}

// wantedBefore says which episodes, of the list and of those it knows, a show is kept with.
func (s *Store) wantedBefore(ctx context.Context, sh showRow, list core.EpisodeList) (out showBefore, err error) {
	out.stored, out.choices = map[core.RatingKey]memberRow{}, map[string]saying{}
	if err := errors.Join(s.readMembers(ctx, out.stored, sh.id, ``), s.readChoices(ctx, out.choices, sh.id, ``)); err != nil {
		return out, err
	}
	out.said = map[string]bool{}
	for who, c := range out.choices {
		out.said[who] = c.by == 0
	}
	policy, _ := sh.wants(nil)
	e := sh.with(list, out.stored, out.choices)
	for from, to := range e.renamed {
		out.said[to] = out.said[to] || out.said[from]
	}
	out.members, out.on = inOrder(e.members), func(m memberRow) bool { return e.wants(policy, m) }
	return out, nil
}

// keepImported keeps the show of r as it is wanted there. on are the episodes of the list
// that the server has, and whether each comes: one that the policy says something else of
// is switched on or off by itself. If it has some that nobody can tell (lost), any other
// one of the list that is out can be one of those, so it does not come either. Those that only
// says come for nothing but their copy: their choice is written as the import's own, whatever the
// policy says of them. ErrStale if somebody keeps the show since, in the version of r.
//
// A show that is kept in other versions gets this one beside them, in the same transaction, and
// wants what it wanted and what the server wants, whichever came first: the policies are
// joined, and an episode that was on stays on. ErrImportMoved if it is not kept any more as it
// was when it was compared (beside).
func (s *Store) keepImported(ctx context.Context, r *importRow, list core.EpisodeList, on, only map[core.RatingKey]bool, lost bool, now time.Time) error {
	want, by := ShowPolicy{Feeds: true, Auto: true}, Principal{ID: r.by}.reason()
	if r.Wanted {
		want.Policy = r.Shows.since(Policy{}, now)
	}
	sh := showRow{key: r.key, by: list.Order.Normalized().Source, policy: want, kept: true}
	before, joined := showBefore{on: func(memberRow) bool { return false }}, r.Beside != nil
	if r.version != "" {
		was, err := s.lockShow(ctx, `title_key=? AND slot=?`, r.key, AutoSlot)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		} else if (err == nil) != joined {
			return ErrImportMoved
		}
		if kept, err := s.keptAlready(ctx, r.key, r.version); err != nil || kept {
			return cmp.Or(err, ErrImportMoved)
		}
		if joined {
			if before, err = s.wantedBefore(ctx, was, list); err != nil {
				return err
			}
			if slices.ContainsFunc(before.members, func(m memberRow) bool { return r.Beside.was[m.key] != before.on(m) }) {
				return ErrImportMoved
			}
			if err := s.lockShowWrite(ctx, was); err != nil {
				return err
			}
		}
	}
	k, err := s.keepShowAs(ctx, r.into(ScopeShow), want, by, nil, !joined)
	if err != nil {
		return err
	}
	if joined {
		if sh, err = s.readShow(ctx, k.ID); err != nil {
			return err
		}
		if err := s.changeShowVersions(ctx, sh, r.by, with(Version{r.slot(), r.profile})); err != nil {
			return err
		}
	}
	if r.version != "" {
		if err := s.versionsSet(ctx, true, k.ID); err != nil {
			return err
		}
	}
	e := sh.with(list, before.stored, before.choices)
	for n := range r.Episodes {
		if m, ok := e.members[r.Episodes[n].Key]; ok {
			r.Episodes[n].Who = m.who()
		}
	}
	say := map[string]string{}
	for _, m := range e.members {
		if before.said[m.who()] {
			continue // a person's, also one of this very moment
		}
		yes, there := on[m.key]
		if yes && only[m.key] && !joined { // the end looks at no other show
			say[m.who()] = choiceOn
			continue
		}
		out := Member{AirsAt: fromMS(m.airsAt), Out: m.out}.Aired(now)
		if yes = yes || before.on(m); !there && !(lost && out) || yes == e.wants(sh.policy.Policy, m) {
			continue
		}
		choice := choiceOff
		if yes {
			choice = choiceOn
		}
		say[m.who()] = choice
	}
	return s.sayImported(ctx, k.ID, say, r.id)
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

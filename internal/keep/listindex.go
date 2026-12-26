package keep

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// keep_list has one row for each listed film or episode keep (Listed) and for
// each kept show: what the kept list searches, filters, sorts and counts by. It is an index:
// besides the list only the libraries of kept titles read it (LibraryTitles), for what
// is here. What a row of the page says is read again from its sources
// (readRows), so a row here that is behind can misplace a title for a
// moment and never says anything wrong of it.
//
// Rows are written by listFlush alone, at the end of the transaction whose
// writes touched the keep. What changes without a write of Keep's (pins,
// vault records, credentials, a catalogue name, an older server) is found
// by the list's worker (listWorker), which reads again what the Ready
// record heard of and has the rows that differ written (RefreshList): so are
// all rows after an upgrade or a restore. A show's row says what its episodes come
// to, so a write to one of those has it read again by the worker as well, once for
// many of them, and not in the transaction. keep_list_reads counts the full
// reads asked for and the last of them that finished; until the first has,
// the list answers ErrPending.
//
// There is no foreign key: it would lock the title after the rows a writer
// already holds (locks.go).
func init() {
	store.Register("keep", 25, `
CREATE TABLE keep_list(
 keep_id INTEGER NOT NULL PRIMARY KEY,
 state TEXT NOT NULL DEFAULT '',
 status INTEGER NOT NULL DEFAULT 0,
 warning INTEGER NOT NULL DEFAULT 0,
 kept_at INTEGER NOT NULL DEFAULT 0,
 title TEXT,
 quality INTEGER,
 size INTEGER,
 service TEXT,
 search TEXT NOT NULL DEFAULT ''
);
CREATE TABLE keep_list_reads(
 id INTEGER NOT NULL PRIMARY KEY,
 asked INTEGER NOT NULL,
 done INTEGER NOT NULL
);
INSERT INTO keep_list_reads(id,asked,done) VALUES(1,1,0);
`)
	// A dump's rows can be older than the rule, or than what they index:
	// the list is built anew.
	store.RegisterRestore("keep_list", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO keep_list_reads(id,asked,done) VALUES(1,1,0)
 ON CONFLICT(id) DO UPDATE SET asked=keep_list_reads.asked+1,done=0`)
			return err
		}, nil
	})
}

// ListStatus is the one word a kept title's state comes to on the list.
type ListStatus uint8

const (
	StatusProblem ListStatus = iota + 1 // nothing moves it without the owner
	StatusDownloading
	StatusLooking
	StatusWaiting
	StatusReady
)

// statusNames are in the order a sort by status lists them.
var statusNames = [...]string{"", "problem", "downloading", "looking", "waiting", "ready"}

func (s ListStatus) String() string { return statusNames[s] }

// Status is the row's place on the list: the one rule, for the row shown
// and for the one stored.
func (r TitleRow) Status() ListStatus {
	status, _ := listStatus(r.State, r.Active != nil)
	if status == StatusProblem && r.Version != "" && !r.everHeld && (r.State.Detail == Looking || r.State.Need == NeedNothingAdded) {
		return StatusWaiting // there never was one of this version (bonus)
	}
	return status
}

// listStatus is the status of a state, with or without a job at work on the
// title. A title that is to be looked for with no job to do it stands
// still: that is a problem, not a wait. A detail without a rule here is not
// known: it is shown as a problem, never left out of the list, and
// TestListStatusOfEveryState fails until it has one.
func listStatus(state State, working bool) (status ListStatus, known bool) {
	switch state.Kind {
	case Ready:
		return StatusReady, true
	case NeedsYou:
		return StatusProblem, true
	case NotHeld:
		switch state.Detail {
		case Looking:
			if !working {
				return StatusProblem, true
			}
			return StatusLooking, true
		case LookingAnother:
			return StatusLooking, true
		case Downloading:
			return StatusDownloading, true
		case Waiting, NotReleased, NoRelease, AddsOff, LeftList, Unconfirmed, Refused:
			return StatusWaiting, true
		}
	}
	return StatusProblem, false
}

// ListAccounts is what the list's rows take from the configuration.
type ListAccounts struct {
	// Configured is Evidence.Configured; nil while it is not known, and
	// then no row is written.
	Configured map[string]string
	// Services names the service of each provider, in the owner's order.
	Services []ListService
	Kinds    map[string]string // each account's provider kind, for the history
}

type ListService struct{ ProviderID, Label string }

func (a ListAccounts) equal(b ListAccounts) bool {
	return maps.Equal(a.Configured, b.Configured) && slices.Equal(a.Services, b.Services)
}

// IndexList has the store keep keep_list; accounts reads the running
// configuration. Call it before the store is used. Without it (a store no
// server runs on) nothing is written.
func (s *Store) IndexList(accounts func() ListAccounts) { s.changes.accounts = accounts }

// listAccounts reads the configuration; ok is false when rows cannot be
// computed from it.
func (s *Store) listAccounts() (a ListAccounts, ok bool) {
	if s.changes.accounts != nil {
		a = s.changes.accounts()
	}
	return a, a.Configured != nil
}

// listInline is the most keeps one transaction indexes itself. A write that
// touches more, or everything, leaves them to a full read, which it asks for in its own
// transaction (keep_list_reads).
const listInline = 256

// listMarks are the keeps whose row a transaction's writes can change.
type listMarks struct {
	accounts ListAccounts
	on       bool // rows are kept (listAccounts)
	keeps    map[int64]bool
	holds    map[int64]bool
	shows    map[int64]bool          // whose row the worker is to read again
	seasons  map[core.RatingKey]bool // shows, by key, of which a season's row was written
	changed  bool                    // what the list says changed (OnListChange)
	wrote    bool                    // rows were written from accounts
	left     bool                    // a full read must follow

	// For the history (noteCopies): the accounts in use, the titles whose
	// copies are written, and those an add or a tie is told of.
	current map[string]string
	copies  map[titleVersion]copyNote
	tied    map[int64]bool // by keep
}

// touchKeep and touchHold note a write that can change a keep's row; its
// transaction writes the row before it commits. Evidence keys are notes too.
func (s *Store) touchKeep(id int64) { s.touch(func(m *listMarks) { m.keeps[id] = true }) }
func (s *Store) touchHold(id int64) { s.touch(func(m *listMarks) { m.holds[id] = true }) }

// touchShow and touchSeason note a write that can change what a show comes to.
func (s *Store) touchShow(id int64) { s.touch(func(m *listMarks) { m.shows[id] = true }) }
func (s *Store) touchSeason(show core.RatingKey) {
	s.touch(func(m *listMarks) { m.seasons[show] = true })
}

// tellList notes a write that changes what the list says and no row of it.
func (s *Store) tellList() {
	s.changes.told.Add(1)
	s.touch(func(m *listMarks) { m.changed = true })
}

// Told counts the writes on this node that tellList noted: only when it moved
// can what warns, who keeps a title, or which accounts are frozen or known have
// changed here.
func (s *Store) Told() uint64 { return s.changes.told.Load() }

func (s *Store) touch(note func(*listMarks)) {
	if m := s.listMarks(); m != nil && m.on {
		note(m)
	}
}

// listMarks are the marks of the transaction s writes in, which uses them
// serially; nil outside one that Store.tx began.
func (s *Store) listMarks() *listMarks {
	tx, ok := s.db.(*sql.Tx)
	if !ok {
		return nil
	}
	s.changes.mu.Lock()
	defer s.changes.mu.Unlock()
	if p := s.changes.owned[tx]; p != nil {
		return &p.list
	}
	return nil
}

// OnListChange adds fn to the functions called after a commit that changed
// or removed a row of the list, or who keeps a title, or froze or freed an
// account. fn must not block.
func (s *Store) OnListChange(fn func()) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.listLocal, fn)
}

// onListLeft adds fn to the functions called after a commit that a full
// read must follow.
func (s *Store) onListLeft(fn func()) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.listLeft, fn)
}

// onListShows adds fn to the functions called after a commit with the shows whose
// row is to be read again.
func (s *Store) onListShows(fn func(shows []int64)) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.listShows, fn)
}

func (h *changeHook) applyList(m *listMarks) {
	h.mu.Lock()
	changed, left, shows := h.listLocal, h.listLeft, h.listShows
	h.mu.Unlock()
	if m.wrote {
		// A full read for changed accounts can have passed these rows
		// before they were committed.
		if !h.accounts().equal(m.accounts) {
			m.left = true
		}
	}
	if m.changed {
		for _, fn := range changed {
			(*fn)()
		}
	}
	if m.left {
		for _, fn := range left {
			(*fn)()
		}
	}
	if len(m.shows) > 0 {
		for _, fn := range shows {
			(*fn)(slices.Sorted(maps.Keys(m.shows)))
		}
	}
}

// listFlush writes the rows of the keeps the transaction touched, as its
// last writes. The rows are locked first, in ID order, and only then are
// their sources read: of two transactions that change one title the second
// reads what the first committed. A row that is right is not written.
func (s *Store) listFlush(ctx context.Context, m *listMarks, evidence []string) error {
	if !m.on {
		return nil
	}
	everything := false
	for _, key := range evidence {
		kind, arg, _ := strings.Cut(key, ":")
		id, err := strconv.ParseInt(arg, 10, 64)
		switch {
		case err != nil:
			everything = true
		case kind == "k":
			m.keeps[id] = true
		case kind == "h":
			m.holds[id] = true
		case kind == "s":
			m.shows[id] = true
		}
	}
	if len(m.keeps)+len(m.holds)+len(m.seasons) == 0 && !everything {
		return nil
	}
	if ok, err := s.applied(ctx, "keep", 18, 25); err != nil || !ok {
		return err
	}
	for part := range slices.Chunk(slices.Sorted(maps.Keys(m.seasons)), 256) {
		if err := s.each(ctx, `SELECT id FROM keep_titles WHERE scope='show' AND version_of IS NULL AND title_key IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			m.shows[id] = true
			return err
		}, anys(part)...); err != nil {
			return err
		}
	}
	for part := range slices.Chunk(slices.Sorted(maps.Keys(m.holds)), 256) {
		err := s.each(ctx, `SELECT DISTINCT keep_id FROM keep_bindings WHERE hold_id IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			m.keeps[id] = true
			return err
		}, anys(part)...)
		if err != nil {
			return err
		}
	}
	// A title has one row, that of its first keep, whatever version was written.
	if keeps, err := s.firstRows(ctx, slices.Collect(maps.Keys(m.keeps))); err != nil {
		return err
	} else if len(keeps) > 0 {
		m.keeps = map[int64]bool{}
		for _, id := range keeps {
			m.keeps[id] = true
		}
	}
	// An episode only its show keeps has no row, and gets none here, not even
	// for a moment. A person's press that commits meanwhile can then store a
	// row without this change: the press is heard by the list's worker, which
	// reads the title again.
	for part := range slices.Chunk(slices.Sorted(maps.Keys(m.keeps)), 256) {
		err := s.each(ctx, `SELECT r.keep_id,r.source,CASE WHEN `+showOnlySQL+` AND NOT EXISTS(SELECT 1 FROM keep_list l WHERE l.keep_id=r.keep_id) THEN 1 ELSE 0 END
 FROM keep_reasons r WHERE r.keep_id IN (`+marks(len(part))+`) AND r.reason='monitor'`, func(rows *sql.Rows) error {
			var id int64
			var show string
			var without int
			err := rows.Scan(&id, &show, &without)
			if without != 0 {
				delete(m.keeps, id)
			}
			if id := ShowOf([]Reason{{ReasonMonitor, show}}); id != 0 {
				m.shows[id] = true
			}
			return err
		}, anys(part)...)
		if err != nil {
			return err
		}
	}
	if everything = everything || len(m.keeps) > listInline; everything {
		m.left = true
		_, err := s.db.ExecContext(ctx, `UPDATE keep_list_reads SET asked=asked+1 WHERE id=1`)
		return err
	}
	if len(m.keeps) == 0 {
		return nil
	}
	// A keep can have no row to lock yet. One that is ending gets one too:
	// so it waits for a first row another writer has not committed.
	ids := slices.Sorted(maps.Keys(m.keeps))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_list(keep_id) VALUES `+strings.TrimSuffix(strings.Repeat("(?),", len(ids)), ",")+` ON CONFLICT(keep_id) DO NOTHING`, anys(ids)...); err != nil {
		return err
	}
	stored, err := s.storedList(ctx, ids, store.ForUpdate(store.DialectOf(s.pool)))
	if err != nil {
		return err
	}
	var page Page
	if err := s.readKeeps(ctx, &page, ids, Evidence{Configured: m.accounts.Configured}); err != nil {
		return err
	}
	want, err := s.listRows(ctx, page.Keeps, m.accounts)
	if err != nil {
		return err
	}
	var gone []int64
	var rows []any
	for _, id := range ids {
		row, ok := want[id]
		old, had := stored[id]
		switch {
		case !ok && had:
			gone = append(gone, id)
			m.changed = m.changed || old != listRow{}
		case ok && row != old:
			rows = append(rows, id, row.state, row.status, row.warning, row.keptAt, row.title, row.quality, row.size, row.service, row.search)
		}
	}
	if len(gone) > 0 {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_list WHERE keep_id IN (`+marks(len(gone))+`)`, anys(gone)...); err != nil {
			return err
		}
	}
	m.wrote = len(want) > 0
	if len(rows) == 0 {
		return nil
	}
	m.changed = true
	const columns = 10
	_, err = s.db.ExecContext(ctx, `INSERT INTO keep_list(keep_id,state,status,warning,kept_at,title,quality,size,service,search) VALUES `+
		strings.TrimSuffix(strings.Repeat(`(`+marks(columns)+`),`, len(rows)/columns), ",")+`
 ON CONFLICT(keep_id) DO UPDATE SET state=excluded.state,status=excluded.status,warning=excluded.warning,kept_at=excluded.kept_at,title=excluded.title,
 quality=excluded.quality,size=excluded.size,service=excluded.service,search=excluded.search`, rows...)
	return err
}

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func anys[T any](ids []T) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// listRow is a row of keep_list. What is not known is null, and is last in
// a sort by it.
type listRow struct {
	state   string
	status  ListStatus
	warning int
	keptAt  int64
	title   sql.NullString // an episode's is its show's, with its number
	quality sql.NullInt64
	size    sql.NullInt64
	service sql.NullString
	search  string
}

// storedList reads the stored rows of keeps, in ID order; lock is empty or
// locks them.
func (s *Store) storedList(ctx context.Context, ids []int64, lock string) (map[int64]listRow, error) {
	out := map[int64]listRow{}
	for part := range slices.Chunk(ids, 256) {
		err := s.each(ctx, `SELECT keep_id,state,status,warning,kept_at,title,quality,size,service,search FROM keep_list WHERE keep_id IN (`+marks(len(part))+`) ORDER BY keep_id`+lock, func(rows *sql.Rows) error {
			var id int64
			var r listRow
			err := rows.Scan(&id, &r.state, &r.status, &r.warning, &r.keptAt, &r.title, &r.quality, &r.size, &r.service, &r.search)
			out[id] = r
			return err
		}, anys(part)...)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// listRows are the rows the listed ones of the keeps should have, from what
// the page reads of them and the names the catalogue stores.
func (s *Store) listRows(ctx context.Context, keeps []Entry, a ListAccounts) (map[int64]listRow, error) {
	var keys []int64
	for _, k := range keeps {
		keys = append(keys, int64(k.TitleKey))
	}
	names := map[core.RatingKey]core.Title{}
	for part := range slices.Chunk(keys, 256) {
		err := s.each(ctx, `SELECT key,title,year,show_title,season,episode FROM catalog_titles WHERE key IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var t core.Title
			err := rows.Scan(&t.Key, &t.Title, &t.Year, &t.ShowTitle, &t.Season, &t.Episode)
			names[t.Key] = t
			return err
		}, anys(part)...)
		if err != nil {
			return nil, err
		}
	}
	out := map[int64]listRow{}
	for _, k := range keeps {
		if k.Sum != nil {
			out[k.ID] = k.showRow(names[k.TitleKey])
			continue
		}
		if len(k.Rows) == 0 || !Listed(k.Reasons) {
			continue // not listed, or no binding yet: the write that adds it writes this row
		}
		out[k.ID] = k.listRow(names[k.TitleKey], a.Services)
	}
	return out, nil
}

const (
	// showStateHeld begins the state of a show's row, with how many episodes it holds.
	showStateHeld = "show %d"
	// stateHere ends the state of a row whose status, or number of episodes, does not say
	// that there is a copy: another version misses one, or it is one that TitleRow.Plays
	// counts and the page does not.
	stateHere = " here"
)

// showRow is the row of a show. Its state has the numbers the page shows: when they
// change the list did (OnListChange). Its episodes' files have no one quality, size
// or service.
func (k Entry) showRow(t core.Title) listRow {
	r := listRow{state: fmt.Sprintf(showStateHeld+"/%d %d", k.Sum.Held, k.Sum.Wanted, k.Warnings), status: k.Sum.Status, warning: store.BoolInt(k.Warnings > 0), keptAt: ms(k.CreatedAt), title: sortTitle(t)}
	if k.here {
		r.state += stateHere
	}
	words := searchWords(t.Title)
	if t.Year != 0 {
		words = append(words, strconv.Itoa(t.Year))
	}
	r.search = strings.Join(words, " ")
	return r
}

// listRow is the row of a film or an episode: what its versions come to (Entry.Lead),
// with the picture, size and service of the first one that has a copy, and all by their
// names. Its state has the versions the page shows.
func (k Entry) listRow(t core.Title, services []ListService) listRow {
	r := listRow{status: k.Lead().Status(), keptAt: ms(k.CreatedAt), title: sortTitle(t)}
	row := k.Rows[max(0, slices.IndexFunc(k.Rows, func(r TitleRow) bool { return r.HoldID != 0 }))]
	var states []string
	for _, v := range k.Rows {
		states = append(states, strings.TrimPrefix(v.Version+" "+v.State.String(), " "))
		r.warning = max(r.warning, store.BoolInt(v.Warning != ""))
	}
	r.state = strings.Join(states, "\n")
	if r.status != StatusReady && slices.ContainsFunc(k.Rows, TitleRow.Plays) {
		r.state += stateHere
	}
	words := []string{t.ShowTitle, t.Title}
	if t.Year != 0 {
		words = append(words, strconv.Itoa(t.Year))
	}
	if row.HoldID != 0 {
		// Only a name people see can be found, or put the title in a place.
		for _, v := range k.Rows {
			if name, hidden := ShownName(v.Hold.Name); v.HoldID != 0 && !hidden && !slices.Contains(words, name) {
				words = append(words, name)
			}
		}
		if name, hidden := ShownName(row.Hold.Name); !hidden {
			r.quality = sortQuality(name)
		}
		r.size = sql.NullInt64{Int64: row.Hold.Size, Valid: row.Hold.Size > 0}
		r.service = firstService(row, services)
	}
	for i, w := range words {
		words[i] = strings.Join(searchWords(w), " ")
	}
	r.search = strings.Join(words, "\n")
	return r
}

// searchWords are text's words as the list stores and looks for them: runs
// of letters and digits, folded. An apostrophe is no break: a release name
// leaves it out.
func searchWords(text string) []string {
	return core.FoldSearchWords(apostrophes.Replace(strings.ToValidUTF8(text, " ")))
}

var apostrophes = strings.NewReplacer("'", "", "\u2018", "", "\u2019", "", "\u02bc", "", "\uff07", "", "`", "", "\u00b4", "")

// sortTitle orders titles by their library sort key and episodes, under
// their show, by number. Bytes below a space end a name first.
func sortTitle(t core.Title) sql.NullString {
	name := cmp.Or(t.ShowTitle, t.Title)
	key := strings.ReplaceAll(strings.ToValidUTF8(core.TitleSortKey(name), ""), "\x00", "")
	if key == "" {
		return sql.NullString{}
	}
	key = textclip.Bytes(key, 200)
	if t.ShowTitle != "" {
		key += fmt.Sprintf("\x01%05d%05d", t.Season, t.Episode)
	}
	return sql.NullString{String: key, Valid: true}
}

var sourceOrder = []core.Source{core.SourceCam, core.SourceScreener, core.SourceDVD, core.SourceHDTV, core.SourceWEBRip, core.SourceWEBDL, core.SourceBluRay, core.SourceRemux}

// sortQuality orders releases by what their names say: the picture's
// height, then the source, then the dynamic range.
func sortQuality(name string) sql.NullInt64 {
	info := releaseparse.Parse(name)
	n := info.Height*100 + (slices.Index(sourceOrder, info.Source)+1)*10
	if info.HDR10 {
		n++
	}
	if info.DolbyVision {
		n += 2
	}
	return sql.NullInt64{Int64: int64(n), Valid: info.Height > 0}
}

// firstService is the first service, in the owner's order of accounts, with
// a copy that covers the file.
func firstService(row TitleRow, services []ListService) sql.NullString {
	for _, a := range services {
		for _, r := range row.Routes {
			if r.ProviderID == a.ProviderID && (r.Status == RoutePresent || r.Status == RouteCached) && r.Selection.Covers(row.FilePath) {
				return sql.NullString{String: a.Label, Valid: a.Label != ""}
			}
		}
	}
	return sql.NullString{}
}

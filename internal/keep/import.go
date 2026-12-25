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

// An import brings what a Sonarr or Radarr has into Keep: its titles with their
// flags, and the copy behind each file, if an account has it. keep_imports has a row
// for each title that is still to do, and is empty otherwise. First the leader reads
// about each title there (ImportRead, ImportHistory); then a person sees what there is
// and confirms (ImportReady); then the leader looks for the copies, keeps the titles and
// binds what it found (ImportConfirmed on), and each row goes with its title. Nothing
// is kept before the confirmation. Once it is given the server is not asked any more.
const importStep = 53

// ImportStep is the version of Keep's schema every server has to know before there is
// an import: an older one would search for what a look at the accounts is to find.
const ImportStep = importStep

func init() {
	// source is the connection and item the title there. step is how far it is, after_at
	// until when it is put off and tries how often that was in a row. arr_profile is
	// the profile it has there, profile the one it gets here, empty for the usual one;
	// disk that it is brought in though its file is only on a disk. detail is an
	// ImportTitle.
	store.Register("keep", importStep, `
CREATE TABLE keep_imports(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 source TEXT NOT NULL,
 item INTEGER NOT NULL,
 title_key INTEGER NOT NULL DEFAULT 0,
 by_id INTEGER NOT NULL,
 step INTEGER NOT NULL DEFAULT 0,
 after_at BIGINT NOT NULL DEFAULT 0,
 tries INTEGER NOT NULL DEFAULT 0,
 arr_profile INTEGER NOT NULL DEFAULT 0,
 profile TEXT NOT NULL DEFAULT '',
 disk INTEGER NOT NULL DEFAULT 0,
 detail TEXT NOT NULL,
 created_at BIGINT NOT NULL,
 UNIQUE(source,item)
);
CREATE INDEX keep_imports_step ON keep_imports(step,after_at,id);
`)
}

// The steps of a title, in their order.
const (
	ImportRead      = iota // its files and episodes are to be read
	ImportHistory          // how its files came in is to be read, with those of all others
	ImportReady            // it waits for the confirmation
	ImportConfirmed        // it is to be looked for on the accounts
	ImportMissing          // nothing of it is there, and it is kept once there is room for it
	ImportKept             // the show is kept, and its copies are to be bound
)

// ImportCopy is a file of the server's, and what is known of where it came from.
type ImportCopy struct {
	File int   `json:"file,omitempty"` // the server's id of it
	Size int64 `json:"size,omitempty"`
	// Path is the server's own, until it was looked for a link there.
	Path  string `json:"path,omitempty"`
	Hash  string `json:"hash,omitempty"`  // of its torrent
	Other bool   `json:"other,omitempty"` // it was downloaded, by a client that names no torrent
	Name  string `json:"name,omitempty"`  // of its release
	// From are paths that name the file in its torrent's folder.
	From []string `json:"from,omitempty"`
}

// Known reports whether there is anything to look for the file by. One without is only
// on a disk, as far as anybody can tell.
func (c ImportCopy) Known() bool { return c.Hash != "" || c.Other || c.Name != "" || len(c.From) > 0 }

// ImportEpisode is an episode as the server has it. Which one it is here is told anew
// whenever that is asked (importedEpisodes).
type ImportEpisode struct {
	TVDB    int64  `json:"tvdb,omitempty"`
	Season  int    `json:"s"`
	Episode int    `json:"e"`
	Aired   string `json:"aired,omitempty"` // 2006-01-02
	Wanted  bool   `json:"on,omitempty"`
	File    int    `json:"file,omitempty"`
	Lost    bool   `json:"lost,omitempty"` // nobody here can tell which one it is
}

// ImportTitle is what an import knows of a title.
type ImportTitle struct {
	Name   string `json:"name"`
	Year   int    `json:"year,omitempty"`
	Show   bool   `json:"show,omitempty"`
	IDs    core.IDs
	Wanted bool `json:"on,omitempty"` // the film, or anything of the show by its flags
	// Shows is what is wanted of a show as a whole; single episodes differ (Episodes).
	Shows    Policy
	Copies   []ImportCopy    `json:"copies,omitempty"` // the film's one, or those of a show
	Episodes []ImportEpisode `json:"episodes,omitempty"`
	// Problem is why the title is not brought in at all.
	Problem ImportProblem `json:"problem,omitempty"`
	Folder  string        `json:"folder,omitempty"` // the server's, until its files are read
	// Lost is how many of its episodes there nobody here can tell. Of those at most
	// importLost are in Episodes.
	Lost int `json:"lost,omitempty"`
	// Unsaid: the server's history was not read to its end, and what was says nothing of one
	// of the files.
	Unsaid bool `json:"unsaid,omitempty"`
	// Only are the episodes of a show that is kept already (ImportKept) that are on for
	// nothing but their copy: without it they are switched off again (endShowImport).
	// Stopped is one that a person ended by then: it is looked at once more.
	Only    []importOnly `json:"only,omitempty"`
	Stopped bool         `json:"stopped,omitempty"`
	// Waits are the accounts it is put off for, by their provider ids (AccountsUnread).
	// Waited is how often in a row.
	Waits  []string `json:"waits,omitempty"`
	Waited int      `json:"waited,omitempty"`
}

type importOnly struct {
	Key core.RatingKey `json:"key"`
	Who string         `json:"who"` // as its choice names it (memberRow.who)
}

// ImportProblem is why a title is not brought in.
type ImportProblem string

const (
	ImportUnknown ImportProblem = "unknown" // the catalogue does not know it by its ids
	ImportUnread  ImportProblem = "unread"  // the server or the catalogue did not say what it has
	ImportIdle    ImportProblem = "idle"    // it is not wanted there and has no file: there is nothing to do
)

// importLost is how many episodes that nobody can tell are named for a title.
const importLost = 50

// cutLost lets go of those there are more of, with their files.
func (t *ImportTitle) cutLost() {
	n, files := 0, map[int]bool{}
	t.Episodes = slices.DeleteFunc(t.Episodes, func(e ImportEpisode) bool {
		if e.Lost {
			n++
		}
		if e.Lost && n > importLost {
			return true
		}
		files[e.File] = true
		return false
	})
	t.Copies = slices.DeleteFunc(t.Copies, func(c ImportCopy) bool { return !files[c.File] })
}

// copies are the files of a title by the server's ids.
func (t *ImportTitle) copies() map[int]*ImportCopy {
	out := make(map[int]*ImportCopy, len(t.Copies))
	for i := range t.Copies {
		if c := &t.Copies[i]; c.File != 0 {
			out[c.File] = c
		}
	}
	return out
}

// ImportItem is a title of the server when an import begins.
type ImportItem struct {
	Item       int // the server's id
	ArrProfile int
	ImportTitle
}

var (
	// ErrImporting refuses a second import from a server while one is under way.
	ErrImporting = errors.New("keep: an import from this server is under way")
	// ErrImportUnread refuses the confirmation of what is not read yet.
	ErrImportUnread = errors.New("keep: the import is not read yet")
	// ErrImportProfile refuses a profile that is not there.
	ErrImportProfile = errors.New("keep: there is no such profile")
)

// importMost is how many titles one import can have.
const importMost = 100_000

// importReady is nil once every table of an import is there.
func (s *Store) importReady(ctx context.Context) error {
	if err := s.showReady(ctx); err != nil {
		return err
	}
	ok, err := s.applied(ctx, "keep", seasonTurnStep, listStep, importStep)
	if err == nil && !ok {
		err = ErrPending
	}
	return err
}

// lockImport is taken by whoever changes the import from source, before any title.
func (s *Store) lockImport(ctx context.Context, tx *sql.Tx, source string) error {
	return store.LockKey(ctx, store.DialectOf(s.pool), tx, "keep/import/"+source)
}

// changeImport runs a person's change of an import from source in one transaction and
// wakes the leader.
func (s Service) changeImport(ctx context.Context, p Principal, source string, change func(st *Store, now time.Time) error) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	if err := s.Store.importReady(ctx); err != nil {
		return err
	}
	err := s.Store.personTx(ctx, func(tx *sql.Tx) error {
		if err := s.Store.lockImport(ctx, tx, source); err != nil {
			return err
		}
		st := s.Store.WithTx(tx)
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := change(st, now); err != nil {
			return err
		}
		return s.Store.notify(ctx, tx)
	})
	if err == nil {
		s.Store.wake(ctx)
	}
	return err
}

// BeginImport has the titles of the server source read. What was read before and never
// confirmed is forgotten.
func (s Service) BeginImport(ctx context.Context, p Principal, source string, items []ImportItem) error {
	if len(items) > importMost {
		return errors.New("keep: too many titles")
	}
	if s.ImportKnown != nil {
		if known, err := s.ImportKnown(ctx); err != nil || !known {
			return cmp.Or(err, ErrPending)
		}
	}
	return s.changeImport(ctx, p, source, func(st *Store, now time.Time) error {
		if _, err := st.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE source=? AND step<=?`, source, ImportReady); err != nil {
			return err
		}
		var under bool
		if err := st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_imports WHERE source=?)`, source).Scan(&under); err != nil {
			return err
		} else if under {
			return ErrImporting
		}
		for part := range slices.Chunk(items, 100) {
			var args []any
			for _, i := range part {
				detail, err := json.Marshal(i.ImportTitle)
				if err != nil {
					return err
				}
				step := ImportRead
				if i.Problem != "" {
					step = ImportReady
				}
				args = append(args, source, i.Item, p.ID, step, i.ArrProfile, string(detail), ms(now))
			}
			if _, err := st.db.ExecContext(ctx, `INSERT INTO keep_imports(source,item,by_id,step,arr_profile,detail,created_at) VALUES `+values(len(part), 7)+` ON CONFLICT DO NOTHING`, args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// ImportConfirm is what a person chose for an import.
type ImportConfirm struct {
	// Profiles are the profiles the titles get by the one they have there. A title of
	// another gets the profile a press on it would give it.
	Profiles map[int]string
	// Disk brings in also what is only on a disk there: it is searched for.
	Disk bool
}

// ConfirmImport has the leader bring in what was read.
func (s Service) ConfirmImport(ctx context.Context, p Principal, source string, c ImportConfirm) error {
	for _, name := range c.Profiles {
		if name != "" && s.KnownProfile != nil && !s.KnownProfile(name) {
			return ErrImportProfile
		}
	}
	return s.changeImport(ctx, p, source, func(st *Store, now time.Time) error {
		var unread, ready int
		if err := st.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN step<? THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN step=? THEN 1 ELSE 0 END),0) FROM keep_imports WHERE source=? AND NOT `+importOver, append([]any{ImportReady, ImportReady, source}, overBy(now)...)...).Scan(&unread, &ready); err != nil {
			return err
		}
		switch {
		case unread > 0:
			return ErrImportUnread
		case ready == 0:
			return ErrNotFound
		}
		if _, err := st.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE source=? AND title_key=0`, source); err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(c.Profiles)) {
			if _, err := st.db.ExecContext(ctx, `UPDATE keep_imports SET profile=? WHERE source=? AND arr_profile=?`, c.Profiles[id], source, id); err != nil {
				return err
			}
		}
		_, err := st.db.ExecContext(ctx, `UPDATE keep_imports SET step=?,by_id=?,disk=?,after_at=0,tries=0 WHERE source=? AND step=?`, ImportConfirmed, p.ID, store.BoolInt(c.Disk), source, ImportReady)
		return err
	})
}

// StopImport ends an import. What it kept by then stays kept. A show that is kept and not
// bound yet the leader finishes: without what it was kept for it would be searched for.
// It waits for nothing then (importRow.after).
func (s Service) StopImport(ctx context.Context, p Principal, source string) error {
	return s.changeImport(ctx, p, source, func(st *Store, _ time.Time) error {
		if _, err := st.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE source=? AND step<>?`, source, ImportKept); err != nil {
			return err
		}
		rest := map[int64]ImportTitle{}
		if err := st.each(ctx, `SELECT id,detail FROM keep_imports WHERE source=?`, func(rows *sql.Rows) error {
			var id int64
			var detail string
			var t ImportTitle
			if err := rows.Scan(&id, &detail); err != nil {
				return err
			}
			err := json.Unmarshal([]byte(detail), &t)
			rest[id] = t
			return err
		}, source); err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(rest)) {
			t := rest[id]
			t.Stopped, t.Waits = true, nil
			detail, err := json.Marshal(t)
			if err != nil {
				return err
			}
			if _, err := st.db.ExecContext(ctx, `UPDATE keep_imports SET detail=?,after_at=0 WHERE id=?`, string(detail), id); err != nil {
				return err
			}
		}
		return nil
	})
}

// ImportSummary is how far an import is, and once all is read what it would do. Each title
// is in one of Films, Shows, Loose, Idle, Kept and LeftOut. The numbers below those are of
// films, shows and loose titles, and of recognized episodes alone.
type ImportSummary struct {
	Titles  int  // that are still to do
	Read    int  // that are read
	Ready   bool // it waits for the confirmation
	Running bool // it was given
	Waits   int  // titles that were put off
	// WaitsFor are the providers whose accounts cannot be read that titles were put off for.
	WaitsFor []string

	Films, Shows int // that are wanted there
	Loose        int // titles that are not, with a file to look for: they come if it is found
	Idle         int // titles that are not, without one
	Kept         int // titles that are kept already
	LeftOut      int // titles that nobody here can tell, or that were not read

	Episodes int  // that are wanted there
	Files    int  // of what is wanted, that can be looked for
	Disk     int  // films and episodes that are wanted, and only on a disk
	Unwanted int  // files to look for of what is not wanted
	Unsaid   bool // the server's history was not read to its end, and files may be missing by that

	Unknown  []ImportLeftOut // the titles left out, and those of which episodes are
	Profiles map[int]int     // the films, shows and loose titles by their profile there
}

// ImportLeftOut is a title that is not brought in, or of which Episodes are not.
type ImportLeftOut struct {
	Name     string
	Year     int
	Why      ImportProblem
	Episodes []string // the first of them
	Of       int      // how many they are
}

// Import is the import from source; ErrNotFound without one.
func (s Service) Import(ctx context.Context, p Principal, source string) (out ImportSummary, err error) {
	if !p.allows("sources.manage") {
		return out, ErrForbidden
	}
	if err := s.Store.importReady(ctx); err != nil {
		return out, err
	}
	err = s.Store.snapshot(ctx, func(st *Store) error {
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := st.each(ctx, `SELECT step,COUNT(*),SUM(CASE WHEN after_at>? THEN 1 ELSE 0 END) FROM keep_imports WHERE source=? AND NOT `+importOver+` GROUP BY step`, func(rows *sql.Rows) error {
			var step, n, waits int
			err := rows.Scan(&step, &n, &waits)
			out.Titles += n
			out.Waits += waits
			if step > ImportRead {
				out.Read += n
			}
			out.Running = out.Running || step > ImportReady
			out.Ready = step == ImportReady && out.Titles == n
			return err
		}, append([]any{ms(now), source}, overBy(now)...)...); err != nil {
			return err
		}
		if out.Titles == 0 {
			return ErrNotFound
		}
		if out.Running && out.Waits > 0 {
			return st.importWaits(ctx, source, now, &out)
		}
		if !out.Ready {
			return nil
		}
		return st.sumImport(ctx, source, &out)
	})
	return out, err
}

// importWaits has out say which accounts are waited for, by the titles put off last.
func (s *Store) importWaits(ctx context.Context, source string, now time.Time, out *ImportSummary) error {
	return s.each(ctx, `SELECT detail FROM keep_imports WHERE source=? AND step>? AND after_at>? ORDER BY after_at DESC,id LIMIT 20`, func(rows *sql.Rows) error {
		var detail string
		var t struct{ Waits []string }
		if err := rows.Scan(&detail); err != nil {
			return err
		}
		err := json.Unmarshal([]byte(detail), &t)
		for _, id := range t.Waits {
			if !slices.Contains(out.WaitsFor, id) {
				out.WaitsFor = append(out.WaitsFor, id)
			}
		}
		slices.Sort(out.WaitsFor)
		return err
	}, source, ImportReady, ms(now))
}

// importKeptSQL is whether somebody keeps the title of an import's row i.
const importKeptSQL = `EXISTS(SELECT 1 FROM keep_titles k JOIN keep_reasons r ON r.keep_id=k.id WHERE k.title_key=i.title_key AND k.slot='` + AutoSlot + `')`

func (s *Store) sumImport(ctx context.Context, source string, out *ImportSummary) error {
	out.Profiles = map[int]int{}
	return s.each(ctx, `SELECT title_key,arr_profile,detail,`+importKeptSQL+` FROM keep_imports i WHERE source=? ORDER BY id`, func(rows *sql.Rows) error {
		var key core.RatingKey
		var profile int
		var detail string
		var kept bool
		var t ImportTitle
		if err := rows.Scan(&key, &profile, &detail, &kept); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(detail), &t); err != nil {
			return err
		}
		out.Unsaid = out.Unsaid || t.Unsaid
		switch {
		case t.Problem == ImportIdle:
			out.Idle++
			return nil
		case key == 0 || t.Problem != "":
			out.LeftOut++
			out.Unknown = append(out.Unknown, ImportLeftOut{Name: t.Name, Year: t.Year, Why: t.Problem})
			return nil
		case kept:
			out.Kept++
			return nil
		}
		var lost []string
		for _, e := range t.Episodes {
			if e.Lost {
				lost = append(lost, fmt.Sprintf("S%02dE%02d", e.Season, e.Episode))
			}
		}
		if len(lost) > 0 {
			out.Unknown = append(out.Unknown, ImportLeftOut{Name: t.Name, Year: t.Year, Why: ImportUnknown, Episodes: lost, Of: t.Lost})
		}
		loose, copies := out.Unwanted, t.copies()
		count := func(wanted bool, c *ImportCopy) {
			switch {
			case c != nil && !c.Known() && wanted:
				out.Disk++
			case c != nil && c.Known() && wanted:
				out.Files++
			case c != nil && c.Known():
				out.Unwanted++
			}
		}
		if key.Kind() == core.KindMovie && len(t.Copies) > 0 {
			count(t.Wanted, &t.Copies[0])
		}
		for _, e := range t.Episodes {
			if e.Lost {
				continue
			}
			if e.Wanted {
				out.Episodes++
			}
			count(e.Wanted, copies[e.File])
		}
		switch {
		case t.Wanted && key.Kind() == core.KindMovie:
			out.Films++
		case t.Wanted:
			out.Shows++
		case out.Unwanted > loose:
			out.Loose++
		default:
			out.Idle++
			return nil
		}
		out.Profiles[profile]++
		return nil
	}, source)
}

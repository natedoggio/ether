package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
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

// importVersionStep has version, the one that the titles of an import are kept in: empty while
// nobody named one, AutoSlot for the first, else a further one's id; and whole, whether that
// goes for shows too of which the server has only a part (ImportBeside).
const importVersionStep = importIntoStep

const importVersionColumns = `
ALTER TABLE keep_imports ADD COLUMN version TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_imports ADD COLUMN whole INTEGER NOT NULL DEFAULT 0;`

// ImportVersionStep is what every server has to know before a person names a version for an
// import: an older one that leads would keep its titles as if nobody had.
const ImportVersionStep = importVersionStep

// importNZBStep has what an import knows of copies from Usenet. keep_import_nzbs are the
// stored NZBs that files of a title can be from (ImportCopy.NZBs): the vault lets go of none
// of them while the import has its row. usenet is whether titles are searched for whose copies
// from Usenet cannot be brought over (ImportConfirm.Usenet).
//
// keep_show_choices.import_id is the import that wrote a choice (sayImported), null for a person's:
// at its end it takes back its own ones alone, and no import changes a person's.
//
// keep_routes.check_rank puts the files of kept NZBs in line (NextNZBCheck).
const importNZBStep = importIntoStep

const importNZBTables = `
CREATE TABLE keep_import_nzbs(
 import_id INTEGER NOT NULL REFERENCES keep_imports(id) ON DELETE CASCADE,
 vault_key TEXT NOT NULL,
 PRIMARY KEY(import_id,vault_key)
);
ALTER TABLE keep_imports ADD COLUMN usenet INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_show_choices ADD COLUMN import_id INTEGER;
ALTER TABLE keep_routes ADD COLUMN check_rank INTEGER NOT NULL DEFAULT 1;`

// importNZBIndexStep is the index of that line instead of the one by the dates alone, which would
// be read from its beginning for every line. It is built once the server listens, and nothing waits
// for it.
const importNZBIndexStep = checkLineStep

func init() {
	store.Register("keep", importNZBIndexStep, `
CREATE INDEX keep_routes_nzb_rank ON keep_routes(check_rank,next_due,hold_id,item_id) WHERE next_due IS NOT NULL AND provider_id=' usenet';
DROP INDEX IF EXISTS keep_routes_nzb_due;`)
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
	ImportRead       = iota // its files and episodes are to be read
	ImportHistory           // how its files came in is to be read, with those of all others
	ImportReady             // it waits for the confirmation
	ImportConfirmed         // it is to be looked for on the accounts
	ImportMissing           // nothing of it is there, and it is kept once there is room for it
	ImportKept              // the show is kept, and its copies are to be bound
	ImportCollecting        // a collection is to be kept from now on (ImportCollection)
	ImportGivenUp           // that was tried for a day in vain, and it waits for a person (RetryImport)
	// ImportLibrary is no work and counts nowhere: the films of the server, which the import's
	// collections go by (ImportTitle.Library). It goes with the last of these (dropLibrary).
	ImportLibrary
)

// ImportCopy is a file of the server's, and what is known of where it came from.
type ImportCopy struct {
	File int   `json:"file,omitempty"` // the server's id of it
	Size int64 `json:"size,omitempty"` // 0 if it is not known, or only that of a file that names another
	// Path is the server's own, until it was looked for a link there.
	Path  string `json:"path,omitempty"`
	Hash  string `json:"hash,omitempty"`  // of its torrent
	Other bool   `json:"other,omitempty"` // it came from Usenet, as far as the server says
	Name  string `json:"name,omitempty"`  // of its release
	// From are paths that name the file in its torrent's folder.
	From []string `json:"from,omitempty"`
	// NZBs are the stored ones that it can be from, if it was downloaded from Usenet.
	NZBs []ImportNZB `json:"nzbs,omitempty"`
	// Download is the server's id of the download that it was in, and At are paths under which the
	// program that downloaded it from Usenet can have it, the surest first. Both are there only
	// while Ether has none of its NZBs (UnstoredCopies).
	Download string   `json:"download,omitempty"`
	At       []string `json:"at,omitempty"`
}

// ImportPaths are the paths among these, each once, for ImportCopy.At. A .strm stands for the file
// that has the name without that.
func ImportPaths(paths ...string) (out []string) {
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if n := len(p) - len(".strm"); n > 0 && strings.EqualFold(p[n:], ".strm") {
			p = p[:n]
		}
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// unstored reports whether the file came from Usenet, and Ether has none of the NZBs it can be from:
// it cannot be brought over. Of one that has some that is told when its title has its turn.
func (c ImportCopy) unstored() bool { return c.Other && len(c.NZBs) == 0 }

// MarshalJSON writes nothing down that can hold a key: a server can have an address, with the
// key of an indexer or of Ether in it, where a path or a name belongs. What looks like one is left out
// whole, as the rest of it would be the name of something else.
func (c ImportCopy) MarshalJSON() ([]byte, error) {
	clean := func(s string) string {
		if strings.Contains(s, "://") || logredact.String(s) != s {
			return ""
		}
		return s
	}
	c.Path, c.Name, c.Download = clean(c.Path), clean(c.Name), clean(c.Download)
	all := func(of []string) (out []string) {
		for _, f := range of {
			if clean(pathProbe(f)) != "" {
				out = append(out, f)
			}
		}
		return out
	}
	c.From, c.At = all(c.From), all(c.At)
	type plain ImportCopy
	return json.Marshal(plain(c))
}

// pathProbe is what logredact is asked about for a path from the top of a disk: the folders by which it
// knows the address of an IPTV server, with a user and a password after them, are of films and shows there.
func pathProbe(p string) string {
	if !strings.HasPrefix(p, "/") && (len(p) < 3 || p[1] != ':' || p[2] != '/' && p[2] != '\\') {
		return p
	}
	folders := strings.Split(p, "/")
	for n, f := range folders {
		switch strings.ToLower(f) {
		case "live", "movie", "series":
			folders[n] = "x"
		}
	}
	return strings.Join(folders, "/")
}

// ImportNZB is a stored NZB that a file can be from. That proves nothing: a file is found there by its
// size. Of one without a size only Ether's own record of what it sent the server says which one it is.
type ImportNZB struct {
	Key string `json:"key"` // in the vault
	// Post is by that record the posted file that it is or begins in, counted from 1, and Member what
	// it is called in an archive.
	Post   int    `json:"post,omitempty"`
	Member string `json:"member,omitempty"`
}

// Known reports whether there is anything to look for the file by. One without is only
// on a disk, as far as anybody can tell.
func (c ImportCopy) Known() bool { return c.Hash != "" || c.Other || c.Name != "" || len(c.From) > 0 }

// unstored is that for the wanted copy of a film: without it the film would be searched for though
// the person has it.
func (t ImportTitle) unstored() bool {
	return !t.Show && t.Wanted && len(t.Copies) > 0 && t.Copies[0].unstored()
}

// switchOff has the episodes of a show come as ones that are not wanted and have no file, if
// lacks says that their copy cannot be brought here, and returns which ones they are.
// So the show comes without them: nobody searches for them, and a person sees them switched
// off. What is new of the show comes as ever.
func (t *ImportTitle) switchOff(lacks func(n int, c ImportCopy) bool) (off []int) {
	copies := t.copies()
	for i := range t.Episodes {
		if e := &t.Episodes[i]; t.Wanted && e.Wanted && !e.Lost && !e.Off && copies[e.File] != nil && lacks(i, *copies[e.File]) {
			e.Wanted, e.File = false, 0
			off = append(off, i)
		}
	}
	return off
}

func (e ImportEpisode) name() string { return fmt.Sprintf("S%02dE%02d", e.Season, e.Episode) }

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
	// Key is the one here as its show was kept (ImportKept), and Who what its choice went by.
	Key core.RatingKey `json:"key,omitempty"`
	Who string         `json:"who,omitempty"`
	// Was is one that its show is kept with already, in other versions, and Out one that is out.
	Was bool `json:"was,omitempty"`
	Out bool `json:"out,omitempty"`
	// Off is one that somebody switched off in that show: it stays off.
	Off bool `json:"off,omitempty"`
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
	// Stopped is one that a person ended once it was kept (ImportKept): it is looked at once more.
	// Kept is since when, in milliseconds (importWaits).
	// Began says that the import itself began to keep the show: it writes choices in no other.
	Stopped bool  `json:"stopped,omitempty"`
	Kept    int64 `json:"kept,omitempty"`
	Began   bool  `json:"began,omitempty"`
	// Beside is of a show that is kept already, in other versions: what the server does not
	// list of it. For what it lists the episodes have their marks (ImportEpisode.Was, Out).
	Beside *ImportBeside `json:"beside,omitempty"`
	// Waits are the accounts it is put off for, by their provider ids (AccountsUnread).
	// Waited is how often in a row.
	Waits  []string `json:"waits,omitempty"`
	Waited int      `json:"waited,omitempty"`
	// Collection says that it is no title but a collection that the server follows, and
	// Unread that it is only the word that the server did not say its collections. The items of
	// such rows are below zero, and they have no key.
	Collection *ImportCollection `json:"collection,omitempty"`
	Unread     bool              `json:"unread,omitempty"`
	// Library are the films that the server has, by their TMDB ids, in the one row of that.
	Library []int64 `json:"library,omitempty"`
	// Server is, with Unread, the version of a server that has no such thing.
	Server string `json:"server,omitempty"`
	// Since is when what is no title failed first, with nothing of it done since.
	Since int64 `json:"since,omitempty"`
}

// ImportCollection is a collection of films whose new ones a server takes in by itself. It
// becomes a list of the same films here, of which only what comes out from now on is kept.
type ImportCollection struct {
	TMDB int64 `json:"tmdb"`
	// Excluded are its films that the server never takes in: they are left alone like those that
	// it has (ImportTitle.Library).
	Excluded []core.RatingKey `json:"excluded,omitempty"`
	// Lacks are those that are out and that it does not have and would take in: they are only named.
	Lacks []ImportFilm `json:"lacks,omitempty"`
}

type ImportFilm struct {
	Key  core.RatingKey `json:"key"`
	Name string         `json:"name"`
	Year int            `json:"year,omitempty"`
}

// CollectionItem is the item of a collection's row, and ImportUnreadItem that of the word that
// the server did not say them.
func CollectionItem(tmdb int64) int { return -int(tmdb) }

const ImportUnreadItem = math.MinInt32

// ImportLibraryItem is that of the films that the server has (ImportLibrary).
const ImportLibraryItem = ImportUnreadItem + 1

// ImportBeside is what an import brings of a show that is kept already in other versions
// (ImportTitle.brings). A show has its versions as a whole. So if the import does not bring
// every episode that the show is kept with, the show is only a part there, and stays as it
// is, unless a person said otherwise (ImportConfirm.Whole).
type ImportBeside struct {
	Lacks    int `json:"lacks,omitempty"`    // that it is kept with, and the import does not bring
	Searched int `json:"searched,omitempty"` // of these, that are out: they would be searched for
	Added    int `json:"added,omitempty"`    // that are out, and it is not kept with yet
	Off      int `json:"-"`                  // that the server has monitored, and that are off here
	Found    int `json:"-"`                  // that it is kept with, and that come only as they are found
	Open     int `json:"-"`                  // of these, that are out: searched for if they are not

	was map[core.RatingKey]bool // all that it was kept with as it was compared (Imports.beside)
}

// wants reports whether the import has the episode searched for if it is not found: it is
// monitored there and not off here, and with disk whatever its file came from.
func (t ImportTitle) wants(e ImportEpisode, c *ImportCopy, disk bool) bool {
	return t.Wanted && e.Wanted && !e.Off && (c == nil || disk || c.Known())
}

// brings is the one rule for a show that is kept already. An episode comes if it is found, or
// if it is wanted. What is found and not wanted counts for what the show is kept with alone:
// any other would be searched for in the other versions. Before anybody looked found says
// what can be found.
func (t ImportTitle) brings(disk bool, found func(n int) bool) ImportBeside {
	out := *t.Beside
	copies := t.copies()
	for n, e := range t.Episodes {
		if e.Lost {
			continue
		}
		wanted, has := t.wants(e, copies[e.File], disk), found(n)
		switch {
		case e.Off && t.Wanted && e.Wanted:
			out.Off++
		case e.Was && !wanted && !has:
			if out.Lacks++; e.Out {
				out.Searched++
			}
		case e.Was && !wanted:
			if out.Found++; e.Out {
				out.Open++
			}
		case !e.Was && wanted && e.Out:
			out.Added++
		}
	}
	return out
}

// onlyCopied reports whether an episode that the show was not kept with is on for nothing but its
// copy, and off without it: it is not wanted there, or the copy is from Usenet and nobody said that
// such ones may be searched for (ImportConfirm.Usenet).
func (t ImportTitle) onlyCopied(e ImportEpisode, c *ImportCopy, disk, again bool) bool {
	return !e.Was && c != nil && (!t.wants(e, c, disk) || c.Other && !again)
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
	// ErrImportChanged is returned for a yes to an import that is not the one there is.
	ErrImportChanged = errors.New("keep: the server was read again since")
	// ErrImportUnread refuses the confirmation of what is not read yet.
	ErrImportUnread = errors.New("keep: the import is not read yet")
	// ErrImportProfile refuses a profile that is not there.
	ErrImportProfile = errors.New("keep: there is no such profile")
	// ErrImportVersion refuses a version that the household does not have, or has no more.
	ErrImportVersion = errors.New("keep: there is no such version")
)

// importMost is how many titles one import can have.
const importMost = 100_000

// importReady is nil once every table of an import is there.
func (s *Store) importReady(ctx context.Context) error {
	if err := s.showReady(ctx); err != nil {
		return err
	}
	ok, err := s.applied(ctx, "keep", seasonTurnStep, listStep, importStep, importVersionStep, importNZBStep, listReleasesStep, saidAtStep, importedStep)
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

// importVersion refuses a version that an import cannot keep titles in.
func (s Service) importVersion(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	if id != AutoSlot {
		if s.FurtherVersion == nil {
			return ErrImportVersion
		}
		if _, ok := s.FurtherVersion(id); !ok {
			return ErrImportVersion
		}
	}
	if s.ImportVersionsKnown == nil {
		return nil
	}
	known, err := s.ImportVersionsKnown(ctx)
	if err == nil && !known {
		err = ErrOlderServer
	}
	return err
}

const importsIntoSQL = `SELECT version,COUNT(*) FROM keep_imports WHERE step>? AND item>=0 AND version NOT IN ('',?) GROUP BY version`

// importsInto tells how many titles the imports under way have still to keep in each further
// version. What was read and not confirmed holds up nobody.
func (s *Store) importsInto(ctx context.Context, tell func(version string, titles int)) error {
	if ok, err := s.applied(ctx, "keep", importVersionStep); err != nil || !ok {
		return err
	}
	return s.each(ctx, importsIntoSQL, func(rows *sql.Rows) error {
		var version string
		var titles int
		err := rows.Scan(&version, &titles)
		if err == nil {
			tell(version, titles)
		}
		return err
	}, ImportReady, AutoSlot)
}

// BeginImport has the titles of the server source read, to be kept in version. A title that
// is kept already gets a version beside those it has; with "", which names none, it stays as
// it is, and one that is new is kept in what the household keeps new titles in. What was read before and never confirmed is
// forgotten.
func (s Service) BeginImport(ctx context.Context, p Principal, source, version string, items []ImportItem) error {
	if len(items) > importMost && len(slices.DeleteFunc(slices.Clone(items), func(i ImportItem) bool { return i.Item == ImportLibraryItem })) > importMost {
		return errors.New("keep: too many titles")
	}
	if err := s.importVersion(ctx, version); err != nil {
		return err
	}
	if err := s.importKnown(ctx); err != nil {
		return err
	}
	return s.changeImport(ctx, p, source, func(st *Store, now time.Time) error {
		if _, err := st.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE source=? AND (step<=? OR step>=?)`, source, ImportReady, ImportGivenUp); err != nil {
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
				switch {
				case i.Item == ImportLibraryItem:
					step = ImportLibrary
				case i.Problem != "" || i.Item < 0:
					step = ImportReady
				}
				args = append(args, source, i.Item, p.ID, step, i.ArrProfile, version, string(detail), ms(now))
			}
			if _, err := st.db.ExecContext(ctx, `INSERT INTO keep_imports(source,item,by_id,step,arr_profile,version,detail,created_at) VALUES `+values(len(part), 8)+` ON CONFLICT DO NOTHING`, args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// ImportConfirm is what a person chose for an import.
type ImportConfirm struct {
	// Which is the import that the person saw (ImportSummary.Which); 0 for the one there is.
	Which int64
	// Profiles are the profiles the titles get by the one they have there. A title of
	// another gets the profile a press on it would give it. In a further version all have
	// the one of that.
	Profiles map[int]string
	// Disk brings in also what is only on a disk there: it is searched for.
	Disk bool
	// Usenet brings in also the titles whose copies from Usenet cannot be brought over:
	// these are searched for. Without it such a film is left out, and such an episode is
	// switched off.
	Usenet bool
	// Whole gives the version also to shows of which the server has only a part, and what it
	// lacks is searched for.
	Whole bool
	// Collections has the collections kept from now on that the server follows.
	Collections bool
}

// ConfirmImport has the leader bring in what was read.
func (s Service) ConfirmImport(ctx context.Context, p Principal, source string, c ImportConfirm) error {
	for _, name := range c.Profiles {
		if name != "" && s.KnownProfile != nil && !s.KnownProfile(name) {
			return ErrImportProfile
		}
	}
	if err := s.importKnown(ctx); err != nil {
		return err
	}
	if c.Collections {
		// The films come over also where no list can be switched on.
		if err := s.needLists(ctx); errors.Is(err, ErrListsNotReady) {
			c.Collections = false
		} else if err != nil {
			return err
		}
	}
	return s.changeImport(ctx, p, source, func(st *Store, now time.Time) error {
		var unread, ready int
		var which int64
		var version string
		if err := st.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN step<? THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN step=? THEN 1 ELSE 0 END),0),COALESCE(MAX(version),''),COALESCE(MIN(id),0) FROM keep_imports WHERE source=? AND step<>? AND NOT `+importOver, append([]any{ImportReady, ImportReady, source, ImportLibrary}, overBy(now)...)...).Scan(&unread, &ready, &version, &which); err != nil {
			return err
		}
		switch {
		case ready+unread == 0:
			return ErrNotFound
		case c.Which != 0 && c.Which != which:
			return ErrImportChanged
		case unread > 0:
			return ErrImportUnread
		}
		if err := s.importVersion(ctx, version); err != nil {
			return err
		}
		if version != "" && version != AutoSlot {
			c.Profiles = nil
		}
		without := ImportLibrary // which goes with the collections
		if c.Collections {
			without = ImportRead
			if _, err := st.db.ExecContext(ctx, `UPDATE keep_imports SET step=?,by_id=?,after_at=0,tries=0 WHERE source=? AND item<0 AND item>? AND step=?`, ImportCollecting, p.ID, source, ImportUnreadItem, ImportReady); err != nil {
				return err
			}
		}
		if _, err := st.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE source=? AND title_key=0 AND (step<=? OR step=?)`, source, ImportKept, without); err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(c.Profiles)) {
			if _, err := st.db.ExecContext(ctx, `UPDATE keep_imports SET profile=? WHERE source=? AND arr_profile=? AND item>=0`, c.Profiles[id], source, id); err != nil {
				return err
			}
		}
		_, err := st.db.ExecContext(ctx, `UPDATE keep_imports SET step=?,by_id=?,disk=?,whole=?,usenet=?,after_at=0,tries=0 WHERE source=? AND step=?`, ImportConfirmed, p.ID, store.BoolInt(c.Disk), store.BoolInt(c.Whole), store.BoolInt(c.Usenet), source, ImportReady)
		return err
	})
}

// dropLibrary forgets what an import's collections go by once there is none any more, also none
// that could be tried again.
func (s *Store) dropLibrary(ctx context.Context, source string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE source=? AND step=? AND NOT EXISTS(SELECT 1 FROM keep_imports x WHERE x.source=? AND x.item<0 AND x.step IN (?,?,?))`, source, ImportLibrary, source, ImportReady, ImportCollecting, ImportGivenUp)
	return err
}

// importKnown is nil if every live server knows what an import does (ImportedStep).
func (s Service) importKnown(ctx context.Context) error {
	if s.ImportKnown == nil {
		return nil
	}
	known, err := s.ImportKnown(ctx)
	if err == nil && !known {
		err = ErrOlderServer
	}
	return err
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
// is in one of Films, Shows, Loose, Idle, Kept, Parts, LeftOut, Stopped and Usenet, but a show of Usenet is in another one too. The numbers below those are of
// films, shows and loose titles, and of recognized episodes alone; Disk, Unknown and Profiles are
// of Parts too. Nobody has looked at the accounts yet: they are what it can come to at most.
type ImportSummary struct {
	Which   int64  // it is another one once the server was read again
	Version string // that was named for it
	Titles  int    // that are still to do
	Read    int    // that are read
	Ready   bool   // it waits for the confirmation
	Running bool   // it was given
	Waits   int    // titles that were put off
	// WaitsFor are the providers whose accounts cannot be read that titles were put off for.
	WaitsFor []string

	// Collections are those that the server follows, or once the import runs only how many
	// are still to be switched on. Unread: the server did not say them.
	Collections []ImportFollowed
	Collecting  int
	Unread      bool
	Server      string // the version of a server that is too old to say them
	// GivenUp are the collections that could not be switched on (Service.RetryImport).
	GivenUp []string

	Films, Shows int // that are wanted there
	Loose        int // titles that are not, with a file to look for: they come if it is found
	Idle         int // titles that are not, without one
	Kept         int // titles that are kept already
	LeftOut      int // titles that nobody here can tell, or that were not read
	Stopped      int // titles that a person stopped here (Service.Stop): they do not come
	// Usenet are the films that are wanted there with a copy from Usenet, which are left out,
	// and the shows that come without so many episodes (Of) of the kind. If a person has these
	// searched for the films are in the numbers above, and the shows are as they are there.
	Usenet []ImportLeftOut
	// Parts are the shows of which the server has only a part (ImportBeside), each with the
	// episodes Of it that at most would be searched for if they came in too.
	Parts []ImportLeftOut
	// IfFound are kept shows, of Shows and Loose, that are only a part as well if not all of
	// the copies are found that the server has of episodes it does not monitor. Of is how many
	// of these would be searched for at most.
	IfFound []ImportLeftOut
	// Added are episodes that shows are not kept with yet: they are searched for in the
	// versions that these have already.
	Added int
	// Off are episodes that kept shows have switched off and that the server has monitored: they
	// stay off.
	Off int

	// Unstored are files from Usenet that Ether has no NZB of.
	Unstored int

	Episodes int  // that are wanted there
	Files    int  // of what is wanted, that can be looked for
	Disk     int  // films and episodes that are wanted, and only on a disk
	Unwanted int  // files to look for of what is not wanted
	Untold   int  // of Files, of which the server does not say what download they are from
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
	Added    int      // of Parts: so many of these would be new to the show, in each of its versions
	// Usenet is, of Parts, how many episodes that the show is kept with are left out as their
	// copies are from Usenet: Episodes are the first of these.
	Usenet int
	Part   bool // of Usenet: it is in Parts too, so it does not come unless it is kept whole
}

// ImportFollowed is a collection by its name.
type ImportFollowed struct {
	Name string
	ImportCollection
}

// Import is the import from source, and what it comes to if it is confirmed with Disk and
// Usenet of as; ErrNotFound without one.
func (s Service) Import(ctx context.Context, p Principal, source string, as ImportConfirm) (out ImportSummary, err error) {
	if !p.allows("sources.manage") {
		return out, ErrForbidden
	}
	if err := s.Store.importReady(ctx); err != nil {
		return out, err
	}
	err = s.Store.snapshot(ctx, func(st *Store) error {
		beside, given := 0, false // rows that are no titles
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := st.each(ctx, `SELECT step,COUNT(*),SUM(CASE WHEN after_at>? THEN 1 ELSE 0 END),MAX(version),CASE WHEN item>=0 THEN 1 ELSE 0 END,MIN(id) FROM keep_imports WHERE source=? AND step<>? AND NOT `+importOver+` GROUP BY step,CASE WHEN item>=0 THEN 1 ELSE 0 END`, func(rows *sql.Rows) error {
			var step, n, waits, titles int
			var first int64
			err := rows.Scan(&step, &n, &waits, &out.Version, &titles, &first)
			if out.Which == 0 || first < out.Which {
				out.Which = first
			}
			if titles == 0 {
				switch {
				case step == ImportGivenUp:
					given = true
				case step == ImportCollecting:
					out.Collecting, out.Running = n, true
				case step > ImportReady:
					out.Running = true
				default:
					beside += n
				}
				return err
			}
			out.Titles += n
			out.Waits += waits
			if step > ImportRead {
				out.Read += n
			}
			out.Running = out.Running || step > ImportReady
			out.Ready = step == ImportReady && out.Titles == n
			return err
		}, append([]any{ms(now), source, ImportLibrary}, overBy(now)...)...); err != nil {
			return err
		}
		if given {
			if err := st.importGivenUp(ctx, source, &out); err != nil {
				return err
			}
		}
		if out.Titles == 0 && !out.Running {
			if out.Ready = beside > 0; !out.Ready && !given {
				return ErrNotFound
			}
		}
		if out.Running && out.Waits > 0 {
			return st.importWaits(ctx, source, now, &out)
		}
		if !out.Ready {
			return nil
		}
		return st.sumImport(ctx, source, as, s.Further, &out)
	})
	return out, err
}

// importGivenUp has out name what the import could not do.
func (s *Store) importGivenUp(ctx context.Context, source string, out *ImportSummary) error {
	return s.each(ctx, `SELECT detail FROM keep_imports WHERE source=? AND step=? ORDER BY id`, func(rows *sql.Rows) error {
		var detail string
		var t ImportTitle
		if err := rows.Scan(&detail); err != nil {
			return err
		}
		err := json.Unmarshal([]byte(detail), &t)
		if t.Collection != nil {
			out.GivenUp = append(out.GivenUp, t.Name)
		}
		return err
	}, source, ImportGivenUp)
}

// RetryImport has the leader try again what an import from source could not do (ImportGivenUp).
// Where somebody had that done already there is nothing to do.
func (s Service) RetryImport(ctx context.Context, p Principal, source string) error {
	return s.changeImport(ctx, p, source, func(st *Store, _ time.Time) error {
		_, err := st.db.ExecContext(ctx, `UPDATE keep_imports SET step=?,by_id=?,after_at=0,tries=0 WHERE source=? AND step=?`, ImportCollecting, p.ID, source, ImportGivenUp)
		return err
	})
}

// DismissImport forgets what an import from source could not do, and nothing else of it: that
// can be tried again meanwhile, or another import can be there.
func (s Service) DismissImport(ctx context.Context, p Principal, source string) error {
	return s.changeImport(ctx, p, source, func(st *Store, _ time.Time) error {
		if _, err := st.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE source=? AND step=?`, source, ImportGivenUp); err != nil {
			return err
		}
		return st.dropLibrary(ctx, source)
	})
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

// importKeptSQL is whether somebody keeps the title of an import's row i in the version of
// that, or in any if nobody named one.
const importKeptSQL = `EXISTS(SELECT 1 FROM keep_titles k JOIN keep_reasons r ON r.keep_id=k.id WHERE k.title_key=i.title_key AND k.slot='` + AutoSlot + `'
 AND (i.version='' OR i.version='` + AutoSlot + `' AND k.has_version=1 OR EXISTS(SELECT 1 FROM keep_titles v WHERE v.version_of=k.id AND v.slot=i.version)))`

// importStoppedSQL is whether a person stopped the title of an import's row i (Service.Stop), and
// nobody has kept it since. An import does not bring it back.
const importStoppedSQL = `(EXISTS(SELECT 1 FROM keep_list_titles x WHERE x.title_key=i.title_key AND x.state='` + string(ListStopped) + `')
 AND NOT EXISTS(SELECT 1 FROM keep_titles k JOIN keep_reasons r ON r.keep_id=k.id WHERE k.title_key=i.title_key))`

func (s *Store) sumImport(ctx context.Context, source string, with ImportConfirm, further func(core.RatingKey) []Version, out *ImportSummary) error {
	out.Profiles = map[int]int{}
	return s.each(ctx, `SELECT title_key,arr_profile,detail,`+importKeptSQL+`,`+importStoppedSQL+` FROM keep_imports i WHERE source=? AND step<=? ORDER BY id`, func(rows *sql.Rows) error {
		var key core.RatingKey
		var profile int
		var detail string
		var kept, stopped bool
		var t ImportTitle
		if err := rows.Scan(&key, &profile, &detail, &kept, &stopped); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(detail), &t); err != nil {
			return err
		}
		out.Unsaid = out.Unsaid || t.Unsaid
		if out.Unread, out.Server = out.Unread || t.Unread, cmp.Or(out.Server, t.Server); t.Unread {
			return nil
		} else if t.Collection != nil {
			out.Collections = append(out.Collections, ImportFollowed{t.Name, *t.Collection})
			return nil
		}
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
		if stopped {
			out.Stopped++
			return nil
		}
		for _, c := range t.Copies {
			if c.unstored() {
				out.Unstored++
			}
		}
		if t.unstored() {
			if out.Usenet = append(out.Usenet, ImportLeftOut{Name: t.Name, Year: t.Year}); !with.Usenet {
				return nil
			}
		}
		as := t
		as.Episodes = slices.Clone(t.Episodes)
		off := as.switchOff(func(_ int, c ImportCopy) bool { return c.unstored() })
		if len(off) > 0 {
			if out.Usenet = append(out.Usenet, ImportLeftOut{Name: t.Name, Year: t.Year, Of: len(off)}); with.Usenet {
				off = nil
			} else {
				t = as
			}
		}
		copies, part := t.copies(), false
		if t.Beside != nil {
			b := t.brings(with.Disk, func(n int) bool { c := copies[t.Episodes[n].File]; return c != nil && c.Known() })
			out.Off += b.Off
			if part = b.Lacks > 0; part {
				is := ImportLeftOut{Name: t.Name, Year: t.Year, Of: b.Searched + b.Added + b.Open, Added: b.Added}
				for _, n := range off {
					if e := t.Episodes[n]; e.Was {
						if is.Usenet++; is.Usenet <= importLost {
							is.Episodes = append(is.Episodes, e.name())
						}
					}
				}
				if out.Parts = append(out.Parts, is); len(off) > 0 {
					out.Usenet[len(out.Usenet)-1].Part = true
				}
			} else {
				out.Added += b.Added
				if b.Found > 0 {
					out.IfFound = append(out.IfFound, ImportLeftOut{Name: t.Name, Year: t.Year, Of: b.Open})
				}
			}
		}
		// Of a show in several versions no episode is kept for its copy alone.
		several := t.Beside != nil || out.Version == "" && t.Wanted && further != nil && len(further(key)) > 0
		var lost []string
		for _, e := range t.Episodes {
			if e.Lost {
				lost = append(lost, e.name())
			}
		}
		if len(lost) > 0 {
			out.Unknown = append(out.Unknown, ImportLeftOut{Name: t.Name, Year: t.Year, Why: ImportUnknown, Episodes: lost, Of: t.Lost})
		}
		loose := out.Unwanted
		count := func(wanted bool, c *ImportCopy) {
			switch {
			case c != nil && !c.Known() && wanted:
				out.Disk++
			case part:
			case c != nil && c.Known() && wanted:
				if out.Files++; c.Hash == "" && !c.Other {
					out.Untold++
				}
			case c != nil && c.Known():
				out.Unwanted++
			}
		}
		if key.Kind() == core.KindMovie && len(t.Copies) > 0 {
			count(t.Wanted, &t.Copies[0])
		}
		for _, e := range t.Episodes {
			if e.Lost || e.Off {
				continue
			}
			if e.Wanted && !part {
				out.Episodes++
			}
			if e.Wanted || !several || e.Was {
				count(e.Wanted, copies[e.File])
			}
		}
		switch {
		case part:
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
	}, source, ImportReady)
}

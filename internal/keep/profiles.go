package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Keep stores the profile of a title by its name, and the profiles are in the settings.
// A save that takes a name away says there which one takes its place (config.
// FormerProfile), and MoveProfiles follows that: at once after the save, and at the
// start of every turn of the leader, for what a crash or a slower writer left.

// ErrProfileGone refuses a search for a title whose profile is not there any more.
var ErrProfileGone = errors.New("keep: the title's profile is not there any more")

// ProfileMove gives everything that has the profile From the profile To. Renamed: it is
// the same one under another name, so what was found with it still counts.
type ProfileMove struct {
	From, To string
	Renamed  bool
}

// ProfileUse is what is kept with the profile Name.
type ProfileUse struct {
	Name string
	// Titles are films and episodes, Shows whole shows, and Imports titles that an
	// import from Sonarr or Radarr is still to keep with it.
	Titles, Shows, Imports int
	Gone                   bool // there is no such profile, and none has taken its place
}

// SetProfiles gives the store what tells whether a name is a profile's or leads to one.
func (s *Store) SetProfiles(there func(string) bool) {
	s.changes.mu.Lock()
	s.changes.profile = there
	s.changes.mu.Unlock()
}

// SetSeasonSources gives the store what tells whether the settings leave a version a source
// that can have torrents. known is false if there is no profile of that name.
func (s *Store) SetSeasonSources(of func(core.KeepAsker) (has, known bool)) {
	s.changes.mu.Lock()
	s.changes.sources = of
	s.changes.mu.Unlock()
}

// servedBy is seasonServed for a household that can add torrents, or save NZBs, or both. One
// that can do neither waits for that, and not for a source.
func (s *Store) servedBy(as core.KeepAsker, adds, nzbs bool) (has, known bool) {
	switch has, known = s.seasonSources(as); {
	case !known, !adds && !nzbs, has && adds:
		return true, known
	}
	return nzbs && s.usenetSources(as), known
}

// SetSeasonMeans gives the store what tells whether the household can add torrents, and
// whether it saves NZBs.
func (s *Store) SetSeasonMeans(of func() (adds, nzbs bool)) {
	s.changes.mu.Lock()
	s.changes.means = of
	s.changes.mu.Unlock()
}

// seasonServed is the one answer to whether a season can be searched for titles in a
// version: for torrents, or for NZBs, each if the household gets them. It is a question about
// that and its profile, and not about the household.
func (s *Store) seasonServed(as core.KeepAsker) (has, known bool) {
	s.changes.mu.Lock()
	of, on := s.changes.means, kinds{torrents: true, nzbs: s.changes.usenet != nil}
	s.changes.mu.Unlock()
	if of != nil {
		on.torrents, on.nzbs = of()
	}
	return s.servedFor(as, on)
}

// servedFor is seasonServed for a household that gets these. One that gets neither can still
// be asked whether there are sources of torrents.
func (s *Store) servedFor(as core.KeepAsker, on kinds) (has, known bool) {
	return s.servedBy(as, on.torrents || !on.nzbs, on.nzbs)
}

// seasonSources reports whether the version has a source of torrents. known is false while no
// profile has that name, also when it leads to
// another one: nothing is searched for its titles before they have that. What the store
// was not told of does not stand in the way.
func (s *Store) seasonSources(as core.KeepAsker) (has, known bool) {
	s.changes.mu.Lock()
	of := s.changes.sources
	s.changes.mu.Unlock()
	if known = s.profileThere(as.Profile); of == nil || !known {
		return true, known
	}
	return of(as)
}

// SetUsenetSources gives the store what tells whether the settings leave a version a source
// of NZBs that Keep can save.
func (s *Store) SetUsenetSources(of func(core.KeepAsker) bool) {
	s.changes.mu.Lock()
	s.changes.usenet = of
	s.changes.mu.Unlock()
}

// usenetSources reports that for a version; what the store was not told of does not stand
// in the way. Whether the household saves NZBs at all is asked beside it (takeNZBs).
func (s *Store) usenetSources(as core.KeepAsker) bool {
	s.changes.mu.Lock()
	of := s.changes.usenet
	s.changes.mu.Unlock()
	return of == nil || of(as)
}

// ProfileUses counts what is kept with each profile, by name.
func (s *Store) ProfileUses(ctx context.Context) (out []ProfileUse, err error) {
	if ok, err := s.applied(ctx, "keep", 1); err != nil || !ok {
		return nil, err
	}
	imports, err := s.applied(ctx, "keep", importStep)
	if err != nil {
		return nil, err
	}
	return out, s.each(ctx, profileUsesSQL(imports), func(rows *sql.Rows) error {
		var u ProfileUse
		err := rows.Scan(&u.Name, &u.Titles, &u.Shows, &u.Imports)
		u.Gone = !s.profileThere(u.Name)
		out = append(out, u)
		return err
	})
}

func profileUsesSQL(imports bool) string {
	// A title with the profile in two versions is one, and a first row that stands for no
	// version is kept with none.
	q := `SELECT profile,COUNT(DISTINCT COALESCE(version_of,id)) AS n,scope AS kind FROM keep_titles WHERE profile<>'' AND has_version=1 GROUP BY profile,scope`
	if imports {
		q += ` UNION ALL SELECT profile,COUNT(*),'import' FROM keep_imports WHERE profile<>'' GROUP BY profile`
	}
	return `SELECT profile,SUM(CASE WHEN kind='title' THEN n ELSE 0 END),SUM(CASE WHEN kind='show' THEN n ELSE 0 END),SUM(CASE WHEN kind='import' THEN n ELSE 0 END)
 FROM (` + q + `) u GROUP BY profile ORDER BY profile`
}

// profileThere reports whether name is a profile's or leads to one, as far as the store
// was told (SetProfiles).
func (s *Store) profileThere(name string) bool {
	s.changes.mu.Lock()
	there := s.changes.profile
	s.changes.mu.Unlock()
	return there == nil || there(name)
}

// ProfilesGone are the uses of names that are no profile's any more.
func (s *Store) ProfilesGone(ctx context.Context) (out []ProfileUse, err error) {
	uses, err := s.ProfileUses(ctx)
	for _, u := range uses {
		if u.Gone {
			out = append(out, u)
		}
	}
	return out, err
}

// MoveProfiles follows moves, whose names From are no profiles. Only the name changes:
// a title's revision stays, so no job that waits for a change begins, and nothing is
// written into the history. To do it again changes nothing.
func (s *Store) MoveProfiles(ctx context.Context, moves []ProfileMove) error {
	if len(moves) == 0 {
		return nil
	}
	if ok, err := s.applied(ctx, "keep", 1); err != nil || !ok {
		return err
	}
	imports, err := s.applied(ctx, "keep", importStep)
	if err != nil {
		return err
	}
	used := map[string]bool{}
	names := make([]any, len(moves))
	for i, m := range moves {
		names[i] = m.From
	}
	if err := s.each(ctx, profilesUsedSQL(len(names), imports), func(rows *sql.Rows) error {
		var name string
		err := rows.Scan(&name)
		used[name] = true
		return err
	}, doubled(names, imports)...); err != nil {
		return err
	}
	for _, m := range moves {
		if !used[m.From] {
			continue
		}
		// The imports first: what one keeps until then has the old name and is moved with
		// the titles, and after that its row has the new one (importTx).
		if imports {
			if err := s.moveImports(ctx, m); err != nil {
				return err
			}
		}
		if err := s.moveProfile(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

func doubled(args []any, twice bool) []any {
	if !twice {
		return args
	}
	return append(args[:len(args):len(args)], args...)
}

func profilesUsedSQL(n int, imports bool) string {
	q := `SELECT profile FROM keep_titles WHERE profile IN (` + marks(n) + `)`
	if imports {
		q += ` UNION SELECT profile FROM keep_imports WHERE profile IN (` + marks(n) + `)`
	} else {
		q += ` GROUP BY profile`
	}
	return q
}

func (s *Store) dialect() store.Dialect { return store.DialectOf(s.pool) }

// moveTitlesSQL takes every row, of whatever version and also a first one that stands for
// none, and locks them in the order of all (rowOrder). A profile that was not renamed but
// removed is another one for them, as after an edit of each (giveProfile): a job that was made
// for the old one ends, and the title is looked for anew (beginAnew).
func moveTitlesSQL(d store.Dialect, renamed bool) string {
	set := `UPDATE keep_titles SET profile=?`
	if !renamed {
		set += `,revision=revision+1`
	}
	if d == store.Postgres {
		return set + ` WHERE id IN (SELECT id FROM keep_titles WHERE profile=?` + rowOrder + ` FOR UPDATE)`
	}
	return set + ` WHERE profile=?`
}

// movedWaitsSQL are the jobs of a removed profile's titles that are looked at then: what is on
// its way for another version may not be the best any more, and a permanent park ends with an
// edit. Any other job of so many titles ends at its own next look. The titles are read as a
// whole, as to move them, and their jobs by the index keep_jobs_active.
const movedWaitsSQL = `SELECT id FROM keep_jobs WHERE status IN ('queued','running','waiting') AND status='waiting' AND (park='permanent' OR outcome='downloading') AND keep_id IN (SELECT id FROM keep_titles WHERE profile=?)`

const moveImportsSQL = `UPDATE keep_imports SET profile=? WHERE profile=? AND source=?`

func (s *Store) moveImports(ctx context.Context, m ProfileMove) error {
	var sources []string
	if err := s.each(ctx, `SELECT DISTINCT source FROM keep_imports WHERE profile=? ORDER BY source`, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		sources = append(sources, source)
		return err
	}, m.From); err != nil {
		return err
	}
	for _, source := range sources {
		if err := s.twice(ctx, s.WithLeaderTx, func(tx *sql.Tx) error {
			if err := s.lockImport(ctx, tx, source); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, moveImportsSQL, m.To, m.From, source)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) moveProfile(ctx context.Context, m ProfileMove) error {
	asked, woken := 0, int64(0)
	err := s.twice(ctx, s.WithLeaderTx, func(tx *sql.Tx) error { // a save of the settings begins it
		asked, woken = 0, 0
		st := s.WithTx(tx)
		var shows, waits []int64
		var of []core.KeepAsker // the versions of these shows that have it, as they are then
		if !m.Renamed {         // after a rename there are the sources that there were
			var err error
			// All of them, and not the shows alone: they are locked in one order (rowOrder).
			if err := st.each(ctx, `SELECT CASE WHEN `+showVersionsSQL+` THEN title_key ELSE 0 END,slot FROM keep_titles WHERE profile=?`+rowOrder+store.ForUpdate(s.dialect()), func(rows *sql.Rows) error {
				var show int64
				var slot string
				if err := rows.Scan(&show, &slot); err != nil || show == 0 {
					return err
				}
				shows = append(shows, show)
				if as := core.KeepAskerFor(slot, m.To); !slices.Contains(of, as) {
					of = append(of, as)
				}
				return nil
			}, m.From); err != nil {
				return err
			}
			slices.Sort(shows)
			shows = slices.Compact(shows) // several versions can have it
			if waits, err = st.lockIDs(ctx, movedWaitsSQL, m.From); err != nil {
				return err
			}
		}
		n, err := changedRows(tx.ExecContext(ctx, moveTitlesSQL(s.dialect(), m.Renamed), m.To, m.From))
		if err != nil || n == 0 {
			return err
		}
		if woken, err = st.lookAfterEdit(ctx, waits); err != nil {
			return err
		}
		// What was found with the same profile stays a title's list. With another one
		// it is out of date, by the name it has.
		if m.Renamed {
			if ok, err := st.applied(ctx, "keep", seasonStep); err != nil {
				return err
			} else if ok {
				if err := st.lockSeasonEpisodes(ctx, `profile=?`, m.From); err != nil {
					return err
				}
				// ranked says it once more, as JSON: within a text its quotes are escaped.
				if _, err := tx.ExecContext(ctx, `UPDATE keep_season_candidates SET profile=?,ranked=REPLACE(ranked,?,?) WHERE profile=?`,
					m.To, jsonProfile(m.From), jsonProfile(m.To), m.From); err != nil {
					return err
				}
			}
			if ok, err := st.applied(ctx, "keep", 22); err != nil {
				return err
			} else if ok {
				if err := st.lockRows(ctx, `keep_candidates`, `keep_id,title_key`, `profile=?`, m.From); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE keep_candidates SET profile=? WHERE profile=?`, m.To, m.From); err != nil {
					return err
				}
			}
		}
		// Their seasons last: no row of a title is locked after one of a season (locks.go).
		if asked, err = st.askMoved(ctx, shows, of); err != nil {
			return err
		}
		if asked > 0 || woken > 0 {
			if err := s.notify(ctx, tx); err != nil {
				return err
			}
		}
		return s.evidence(ctx, tx, "") // of any number of titles: all
	})
	if err == nil && (asked > 0 || woken > 0) {
		s.wake(ctx) // nothing else tells the leader that these are due
	}
	return err
}

// askMoved has the seasons looked at that another profile helps, of the shows that just got
// it (askUnasked): what they waited for was said of the one before. A profile that this
// server does not know yet counts as one with sources: the look finds out. versions are
// those of the shows that have it.
func (s *Store) askMoved(ctx context.Context, shows []int64, versions []core.KeepAsker) (int, error) {
	versions = slices.DeleteFunc(versions, func(as core.KeepAsker) bool { has, _ := s.seasonServed(as); return !has })
	if len(versions) == 0 || len(shows) == 0 {
		return 0, nil
	}
	if ok, err := s.applied(ctx, "keep", showReasonsStep, showPassStep, seasonAutoStep, seasonTurnStep); err != nil || !ok {
		return 0, err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return 0, err
	}
	var of []seasonsOfShows
	if err := inChunks(shows, func(in string, args []any) error {
		of = append(of, seasonsOfShows{`show_key` + in, args})
		return nil
	}); err != nil {
		return 0, err
	}
	return s.askUnasked(ctx, at, true, of, versions)
}

func jsonProfile(name string) string {
	b, _ := json.Marshal(name)
	return `"profile":` + string(b)
}

// profileGone is ErrProfileGone for a title that nothing can be searched for.
func (s Service) profileGone(k Keep) error {
	if s.KnownProfile != nil && !s.KnownProfile(k.Profile) {
		return ErrProfileGone
	}
	return nil
}

// ProfileUses is what is kept with each profile.
func (s Service) ProfileUses(ctx context.Context, p Principal) ([]ProfileUse, error) {
	if !p.allows("sources.view") {
		return nil, ErrForbidden
	}
	return s.Store.ProfileUses(ctx)
}

package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The household says which versions a title is kept in when somebody begins to keep it
// (inVersions). What is kept already goes by that in these ways only: the rows of a further
// version have the profile that the household gave it (FollowVersions), and a person can give a
// version to all titles for which nobody chose the versions, or take it from them (GiveVersion,
// LeaveVersion), or do so for titles that they select (VersionForTitles).

// inVersions is k with the versions that the household keeps such a title in, for whoever
// begins to keep it with the profile it has. They count, and so does what is in their way,
// only if nobody keeps the title yet.
func (s Service) inVersions(ctx context.Context, k Keep) Keep {
	if s.Further == nil {
		return k
	}
	if further := s.Further(k.TitleKey); len(further) > 0 {
		k.Versions = append([]Version{{AutoSlot, k.Profile}}, further...)
		k.unready = s.versionsKnown(ctx, k.Versions)
	}
	return k
}

// InVersions is k with the versions that the list l keeps such a title in: just those that it
// names and that are left, whatever titles the household has them for, and by that a person
// chose them. If it names none, or none is left, it goes by the household. The list
// waits while something is in the way (ListsWait).
func (s Service) InVersions(ctx context.Context, k Keep, l List) Keep {
	of, _ := s.named(l.Versions, k.Profile)
	if len(of) == 0 {
		return s.inVersions(ctx, k)
	}
	k.Versions, k.chosen, k.unready = of, true, s.versionsKnown(ctx, of)
	return k
}

// ListsWait are the lists that keep nothing for now: an older server runs beside this one, and
// they keep new titles, or some of them, in a version that it does not know. Each waits as a
// whole, so that nothing is tried in vain title by title.
func (s Service) ListsWait(ctx context.Context) (wait []int64, err error) {
	if s.VersionsKnown == nil {
		return nil, nil
	}
	household := s.Further != nil && len(s.Further(core.MovieKey(1)))+len(s.Further(core.ShowKey(1))) > 0
	err = s.Store.each(ctx, `SELECT `+listColumns+` FROM keep_lists WHERE enabled=1 ORDER BY id`, func(rows *sql.Rows) error {
		l, err := scanList(rows)
		of, _ := s.named(l.Versions, "")
		if len(of) == 0 && household || slices.ContainsFunc(of, func(v Version) bool { return v.ID != AutoSlot }) {
			wait = append(wait, l.ID)
		}
		return err
	})
	if err != nil || len(wait) == 0 {
		return nil, err
	}
	if known, err := s.VersionsKnown(ctx); err != nil || known {
		return nil, err
	}
	return wait, nil
}

// named are the versions that a list names, the first one with the profile, and apart those that
// are gone: the household does not have them any more, or gives them to no title. The first one
// always stays.
func (s Service) named(list []ListVersion, profile string) (of []Version, gone []ListVersion) {
	for _, one := range list {
		v, ok := Version{AutoSlot, profile}, one.ID == AutoSlot
		if !ok && s.VersionToGive != nil {
			v, ok = s.VersionToGive(one.ID)
		}
		if ok {
			of = append(of, v)
		} else {
			gone = append(gone, one)
		}
	}
	return of, gone
}

// ErrOwner is a change of the versions of all that is kept, by somebody who is not the owner.
var ErrOwner = errors.New("keep: only the owner can change the versions of all titles")

// ownVersionsSQL is whether the title of the first row q has versions of its own: a kept show,
// or what somebody keeps beside a show. An episode that only its show keeps goes with that.
var ownVersionsSQL = titleListedSQL("q.id")

const (
	// anyInVersionSQL are the titles with a row r for a further version. They are read in the
	// order of its index, by byVersionOf.
	anyInVersionSQL = ` FROM keep_titles r CROSS JOIN keep_titles q WHERE r.version_of IS NOT NULL AND r.slot=? AND q.id=r.version_of`
	byVersionOf     = `r.version_of`
	// showWithVersionSQL finds the show by its id, which its reason has as text: compared as
	// text SQLite reads all shows for each episode.
	// ofShowSQL is whether the show that keeps the title q has the version of its row r, and
	// ofChosenShowSQL whether somebody chose that for the show.
	ofShowSQL       = `EXISTS(` + showWithVersionSQL + `)`
	ofChosenShowSQL = `EXISTS(` + showWithVersionSQL + ` AND vs.versions_set=1)`

	showWithVersionSQL = `SELECT 1 FROM keep_reasons vr CROSS JOIN keep_titles vs CROSS JOIN keep_titles vf WHERE vr.keep_id=q.id AND vr.reason='monitor'
 AND vs.scope='show' AND vs.id=CASE WHEN vr.reason='monitor' THEN CAST(vr.source AS BIGINT) END AND vf.version_of=vs.id AND vf.slot=r.slot`
)

var (
	// inVersionSQL are these without the episodes that go with a show.
	inVersionSQL = anyInVersionSQL + ` AND ` + ownVersionsSQL
	// leftInVersionSQL are the episodes that go with a show which has the version no more: its
	// next pass takes them from it too, if there is one. Only that knows what one in no other
	// version is kept in then.
	leftInVersionSQL = anyInVersionSQL + ` AND NOT ` + ownVersionsSQL + ` AND NOT ` + ofShowSQL + ` AND NOT ` + aloneSQL("r.slot")
	// leftOfShowSQL are those of one show, whose id follows as text.
	leftOfShowSQL = leftInVersionSQL + ` AND r.version_of IN (` + showEpisodesSQL + `)`
	// notChosenSQL are those for which nobody chose the versions, and that have another one.
	notChosenSQL = inVersionSQL + ` AND NOT ` + versionsChosenSQL + ` AND NOT ` + aloneSQL("r.slot")
	// versionsChosenSQL is whether somebody chose the versions of the title of a row r, or those
	// of a show that keeps it too and has this one: that would give it to the episode again.
	versionsChosenSQL = `(q.versions_set=1 OR ` + ofChosenShowSQL + `)`
	// notInVersionSQL are the others that are kept without this version.
	notInVersionSQL = theseTitlesSQL + ` AND NOT ` + hasVersionSQL
	mayGetSQL       = notInVersionSQL + ` AND q.versions_set=0`
)

// manyTitles is a change of the versions of many titles.
type manyTitles struct {
	begin func(context.Context, func(*sql.Tx) error) error // a transaction
	by    int64                                            // who does it, 0 for nobody
	until time.Time                                        // when it stops, zero for at the end
	where string                                           // selects their first rows q
	// id is the column with the id of q by whose index they are read, q.id if it is empty.
	id     string
	args   []any
	only   func(core.RatingKey) bool // of these, nil for all
	change func([]Version) []Version
	// search has films and episodes that got a version searched for, where they miss a copy,
	// by the list of the titles that people chose. A show's seasons are looked at by themselves.
	search bool
	follow bool // they go with a show, whose history tells of it
	chosen bool // a person chose these titles, and so their versions
}

// householdPart is how many titles one transaction changes the versions of.
const householdPart = 64

// changeMany makes the change for one part of the titles after the other. A show has a
// transaction of its own. There is more if it ran out of time.
func (s *Store) changeMany(ctx context.Context, of manyTitles) (more bool, err error) {
	id := cmp.Or(of.id, `q.id`)
	last := int64(0)
	for after := last; ; {
		if !of.until.IsZero() && !s.now().Before(of.until) {
			return true, nil
		}
		var titles, shows []int64
		some := false
		if err := s.each(ctx, manyTitlesSQL(id, of.where), func(rows *sql.Rows) error {
			var key core.RatingKey
			var scope Scope
			err := rows.Scan(&after, &key, &scope)
			if some = true; of.only != nil && !of.only(key) {
				return err
			}
			if after == last {
				return err // by another of its rows
			}
			if last = after; scope == ScopeShow {
				shows = append(shows, after)
			} else {
				titles = append(titles, after)
			}
			return err
		}, append(slices.Clone(of.args), after)...); err != nil {
			return false, err
		}
		if !some {
			return false, nil
		}
		if len(titles) > 0 {
			if err := s.twice(ctx, of.begin, func(tx *sql.Tx) error { return s.WithTx(tx).changePart(ctx, tx, of, titles) }); err != nil {
				return false, err
			}
		}
		for _, id := range shows {
			if err := s.twice(ctx, of.begin, func(tx *sql.Tx) error {
				st := s.WithTx(tx)
				sh, err := st.lockShow(ctx, `id=?`, id)
				if errors.Is(err, ErrNotFound) {
					return nil // nobody keeps it any more
				} else if err != nil {
					return err
				}
				if still, err := st.stillOf(ctx, of, []int64{id}); err != nil || len(still) == 0 {
					return err
				}
				if of.chosen {
					if err := st.versionsSet(ctx, true, id); err != nil {
						return err
					}
				}
				return st.changeShowVersions(ctx, sh, of.by, of.change)
			}); err != nil {
				return false, err
			}
		}
		if len(titles)+len(shows) > 0 {
			s.wake(ctx)
		}
	}
}

// manyTitlesSQL is the next part of the titles that where selects, in the order of an index.
func manyTitlesSQL(id, where string) string {
	return `SELECT ` + id + `,q.title_key,q.scope` + where + ` AND ` + id + `>? ORDER BY ` + id + limit(householdPart)
}

// stillOf are those of the titles, which are locked, that the change is for.
func (s *Store) stillOf(ctx context.Context, of manyTitles, titles []int64) ([]int64, error) {
	still, err := s.readIDs(ctx, `SELECT q.id`+of.where+` AND q.id IN (`+marks(len(titles))+`) ORDER BY q.id`, append(slices.Clone(of.args), anys(titles)...)...)
	return slices.Compact(still), err
}

// changePart makes the change for films and episodes.
func (s *Store) changePart(ctx context.Context, tx *sql.Tx, of manyTitles, titles []int64) error {
	if of.search {
		if err := s.lockWalk(ctx, tx, SearchMany); err != nil {
			return err
		}
	}
	if err := s.lockKeeps(ctx, titles); err != nil {
		return err
	}
	titles, err := s.stillOf(ctx, of, titles)
	if err != nil || len(titles) == 0 {
		return err
	}
	if of.chosen {
		if err := s.versionsSet(ctx, true, titles...); err != nil {
			return err
		}
	}
	did, err := s.changeVersions(ctx, titles, of.change)
	if err != nil || !did.did {
		return err
	}
	if !of.follow {
		if err := s.recordVersions(ctx, did, of.by); err != nil {
			return err
		}
	}
	if of.search {
		now, err := s.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		search := make([]WalkTitle, len(did.of))
		for i, k := range did.of {
			search[i].Key = k.key
		}
		if _, _, err := s.growWalk(ctx, SearchMany, of.by, now, search, true); err != nil {
			return err
		}
	}
	keys := make([]string, len(titles))
	for i, id := range titles {
		keys[i] = EvidenceKeep(id)
	}
	if err := s.evidence(ctx, tx, keys...); err != nil {
		return err
	}
	return s.notify(ctx, tx)
}

// FollowVersions gives the rows of these further versions the profiles that the household has
// for them, also where somebody chose the versions of a title: that says which it has, and
// not what they are. The leader does it, in every turn: a press can write a row with what it
// read before. The episodes that only their show keeps follow with its pass, unless off says
// that there is none now.
func (s *Store) FollowVersions(ctx context.Context, versions []Version, off bool) error {
	if len(versions) == 0 {
		return nil
	}
	if ok, err := s.applied(ctx, "keep", versionIndexStep); err != nil || !ok {
		return err
	}
	where, args := otherProfilesSQL(versions, off)
	_, err := s.changeMany(ctx, manyTitles{begin: s.WithLeaderTx, id: byVersionOf, where: where, args: args, change: func(now []Version) []Version {
		for i := range now {
			if at := slices.IndexFunc(versions, func(v Version) bool { return v.ID == now[i].ID }); at >= 0 {
				now[i].Profile = versions[at].Profile
			}
		}
		return now
	}})
	return err
}

// otherProfilesSQL are the titles with a row for one of the versions that has another profile,
// each once for each such row, and with all the episodes that go with a show too.
func otherProfilesSQL(versions []Version, all bool) (where string, args []any) {
	where = ` FROM keep_titles r CROSS JOIN keep_titles q WHERE r.version_of IS NOT NULL AND q.id=r.version_of AND (`
	for i, v := range versions {
		if i > 0 {
			where += ` OR `
		}
		where, args = where+`r.slot=? AND r.profile<>?`, append(args, v.ID, v.Profile)
	}
	if where += `)`; !all {
		where += ` AND ` + ownVersionsSQL
	}
	return where, args
}

// VersionUse is what is kept in a further version. Episodes that only their show keeps go
// with it, and are not counted. Left are those of a show that has the version no more.
type VersionUse struct {
	ID, Profile            string
	Films, Episodes, Shows int
	Left                   int
	Chosen                 int // of all these, for how many somebody chose the versions (versionsChosenSQL)
	Only                   int // and how many others are kept in this one alone
	Importing              int // titles that an import under way has still to keep in it
}

var versionUsesSQL = `SELECT r.slot,r.profile,q.title_key,CASE WHEN ` + versionsChosenSQL + ` THEN 1 WHEN ` + aloneSQL("r.slot") + ` THEN 2 ELSE 0 END,CASE WHEN ` + ownVersionsSQL + ` THEN 0 WHEN ` + ofShowSQL + ` THEN 1 ELSE 2 END
 FROM keep_titles r CROSS JOIN keep_titles q WHERE r.version_of IS NOT NULL AND q.id=r.version_of`

// VersionUses is Store.VersionUses for a person.
func (s Service) VersionUses(ctx context.Context, p Principal) ([]VersionUse, error) {
	if !p.allows("sources.view") {
		return nil, ErrForbidden
	}
	return s.Store.VersionUses(ctx)
}

// VersionUses are the further versions that something is kept in, by their ids, also those
// that the household has no more.
func (s *Store) VersionUses(ctx context.Context) (out []VersionUse, err error) {
	if ok, err := s.applied(ctx, "keep", versionIndexStep); err != nil || !ok {
		return nil, err
	}
	uses := map[string]*VersionUse{}
	err = s.each(ctx, versionUsesSQL, func(rows *sql.Rows) error {
		var id, profile string
		var key core.RatingKey
		var stays int // 1 for it was chosen, 2 for it is the only one
		var goes int  // 1 with its show, 2 with one that does not have the version
		if err := rows.Scan(&id, &profile, &key, &stays, &goes); err != nil {
			return err
		}
		u := uses[id]
		if u == nil {
			u = &VersionUse{ID: id, Profile: profile}
			uses[id] = u
		}
		switch {
		case goes > 0:
			u.Left += goes - 1
			return nil
		case key.Kind() == core.KindShow:
			u.Shows++
		case key.Kind() == core.KindMovie:
			u.Films++
		default:
			u.Episodes++
		}
		switch stays {
		case 1:
			u.Chosen++
		case 2:
			u.Only++
		}
		return nil
	})
	if err == nil {
		err = s.importsInto(ctx, func(id string, titles int) {
			if uses[id] == nil {
				uses[id] = &VersionUse{ID: id}
			}
			uses[id].Importing = titles
		})
	}
	for _, id := range slices.Sorted(maps.Keys(uses)) {
		out = append(out, *uses[id])
	}
	return out, err
}

// VersionsInUse are the ids of the further versions that something is kept in.
func (s *Store) VersionsInUse(ctx context.Context) (ids []string, err error) {
	if ok, err := s.applied(ctx, "keep", versionIndexStep); err != nil || !ok {
		return nil, err
	}
	return ids, s.each(ctx, `SELECT DISTINCT slot FROM keep_titles WHERE version_of IS NOT NULL ORDER BY slot`, func(rows *sql.Rows) error {
		var id string
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	})
}

// VersionPreview is what would come of it if all that is kept now got a version (GiveVersion).
type VersionPreview struct {
	// Search has the films, and the episodes that somebody keeps by themselves: they are
	// searched for by the list of the titles that people chose.
	Search SearchPreview
	// Shows get it with their episodes. Their Seasons are searched at Keep's own pace, and
	// have that many Episodes that are out, but for those of the shows that get nothing by
	// themselves (NotAuto).
	Shows, Seasons, Episodes, NotAuto int
	Chosen                            int // how many more there are for which somebody chose the versions
}

// WithoutVersion is how many titles GiveVersion would give a version, with those that a press
// before left.
func (s Service) WithoutVersion(ctx context.Context, p Principal, id string, gets func(core.RatingKey) bool) (n int, err error) {
	if !p.allows("sources.view") {
		return 0, ErrForbidden
	}
	if ok, err := s.Store.applied(ctx, "keep", versionIndexStep); err != nil || !ok {
		return 0, err
	}
	return n, s.Store.each(ctx, `SELECT q.title_key`+mayGetSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		if err == nil && gets(key) {
			n++
		}
		return err
	}, id)
}

// PreviewVersion says what GiveVersion would do, or what it has left.
func (s Service) PreviewVersion(ctx context.Context, p Principal, v Version, gets func(core.RatingKey) bool) (out VersionPreview, err error) {
	if !p.Owner {
		return out, ErrOwner
	}
	if err := s.givesVersion(ctx, v); err != nil {
		return out, err
	}
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return out, err
	}
	var auto []int64
	if err := s.Store.each(ctx, `SELECT q.id,q.title_key,q.versions_set,q.monitor`+notInVersionSQL, func(rows *sql.Rows) error {
		var id int64
		var key core.RatingKey
		var chosen bool
		var monitor sql.NullString
		if err := rows.Scan(&id, &key, &chosen, &monitor); err != nil || !gets(key) {
			return err
		}
		switch kind := key.Kind(); {
		case chosen:
			out.Chosen++
		case kind == core.KindShow:
			out.Shows++
			var policy ShowPolicy
			if json.Unmarshal([]byte(monitor.String), &policy) == nil && !policy.Auto {
				out.NotAuto++
			} else {
				auto = append(auto, id)
			}
		case kind == core.KindMovie:
			out.Search.Films++
		default:
			out.Search.Episodes++
		}
		return nil
	}, v.ID); err != nil {
		return out, err
	}
	if err := inChunks(auto, func(in string, args []any) error {
		var seasons, episodes int
		err := s.Store.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(n),0) FROM (SELECT COUNT(*) AS n FROM keep_members m WHERE m.show_id`+in+` AND m.season>0 AND (m.out<>0 OR m.airs_at BETWEEN 1 AND ?)
 AND EXISTS(SELECT 1 FROM keep_titles k JOIN keep_reasons r ON r.keep_id=k.id WHERE k.title_key=m.title_key AND k.scope='title' AND r.reason='monitor' AND r.source=CAST(m.show_id AS TEXT)) GROUP BY m.show_id,m.season) x`, append(args, ms(now))...).Scan(&seasons, &episodes)
		out.Seasons, out.Episodes = out.Seasons+seasons, out.Episodes+episodes
		return err
	}); err != nil {
		return out, err
	}
	if err := s.Store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_walk_titles WHERE source=?`, SearchMany).Scan(&out.Search.Ahead); err != nil {
		return out, err
	}
	if s.ListShares != nil {
		out.Search.Sources, err = s.ListShares(ctx, core.KeepAskerFor(v.ID, v.Profile))
	}
	return out, err
}

// givesVersion is why no title can get a version now.
func (s Service) givesVersion(ctx context.Context, v Version) error {
	if v.ID == AutoSlot || !VersionID(v.ID) || v.Profile == "" {
		return ErrNotFound
	}
	if ok, err := s.Store.applied(ctx, "keep", versionIndexStep, walkStep); err != nil || !ok {
		return cmp.Or(err, ErrPending)
	}
	return s.versionsKnown(ctx, []Version{v})
}

// GiveVersion has the titles that are kept now, and that gets selects, be kept in a further
// version too, but for those where somebody chose the versions. What misses a copy by that is
// searched for a little at a time. It ends after a while, as LeaveVersion does: PreviewVersion
// tells what is left, and more whether the same press goes on with it.
func (s Service) GiveVersion(ctx context.Context, p Principal, v Version, gets func(core.RatingKey) bool) (more bool, err error) {
	if !p.Owner {
		return false, ErrOwner
	}
	if err := s.givesVersion(ctx, v); err != nil {
		return false, err
	}
	return s.Store.changeMany(ctx, manyTitles{begin: s.Store.tx, by: p.ID, until: s.Store.now().Add(pressTime), where: mayGetSQL, args: []any{v.ID}, only: gets, search: true, change: with(v)})
}

// with and without are what has a title be kept in a version, or not in it any more.
func with(v Version) func([]Version) []Version {
	return func(now []Version) []Version { return append(without(v.ID)(now), v) }
}

func without(id string) func([]Version) []Version {
	return func(now []Version) []Version {
		return slices.DeleteFunc(now, func(v Version) bool { return v.ID == id })
	}
}

// pressTime is how long one press goes on with the titles that are kept.
const pressTime = 8 * time.Second

// LeaveVersion takes a further version from what is kept in it, but for titles where
// somebody chose the versions, and those that are in no other one. Copies stay on their
// accounts. It ends after a while: there is more then, and the same press goes on with it.
// The episodes that only a show keeps lose it after their show, whether Keep is on or not.
func (s Service) LeaveVersion(ctx context.Context, p Principal, id string) (more bool, err error) {
	if !p.Owner {
		return false, ErrOwner
	}
	if id == AutoSlot || !VersionID(id) {
		return false, ErrNotFound
	}
	if ok, err := s.Store.applied(ctx, "keep", versionIndexStep); err != nil || !ok {
		return false, err
	}
	of := s.leaves(p, id)
	of.where = notChosenSQL
	if more, err := s.Store.changeMany(ctx, of); err != nil || more {
		return more, err
	}
	return s.leaveEpisodes(ctx, of, 0)
}

// leaves takes a further version from titles, for some time. Its where selects none that is in
// no other.
func (s Service) leaves(p Principal, id string) manyTitles {
	return manyTitles{begin: s.Store.tx, by: p.ID, until: s.Store.now().Add(pressTime), id: byVersionOf, args: []any{id}, change: without(id)}
}

// leaveEpisodes takes it from the episodes that only a show keeps which has it no more. That is
// part of the press that took it from the show, for with Keep off no pass follows. A press on
// one show asks for its episodes alone, else it is 0.
func (s Service) leaveEpisodes(ctx context.Context, of manyTitles, show int64) (more bool, err error) {
	of.where, of.follow = leftInVersionSQL, true
	if show != 0 {
		of.where, of.args = leftOfShowSQL, append(of.args, showReason(show).Source)
	}
	return s.Store.changeMany(ctx, of)
}

// MaxVersionTitles is how many titles one press can give a version, or take it from.
const MaxVersionTitles = 1000

var (
	// hasVersionSQL is whether the title of the first row q has a further version.
	hasVersionSQL = `EXISTS(SELECT 1 FROM keep_titles r WHERE r.version_of=q.id AND r.slot=?)`
	// theseTitlesSQL are those of the titles named after it that have versions of their own.
	theseTitlesSQL = ` FROM keep_titles q WHERE q.version_of IS NULL AND ` + ownVersionsSQL
)

// aloneSQL is whether the title of the first row q is kept in no version but the further one
// that slot has.
func aloneSQL(slot string) string {
	return `(q.has_version=0 AND NOT EXISTS(SELECT 1 FROM keep_titles o WHERE o.version_of=q.id AND o.slot<>` + slot + `))`
}

// VersionWork is what came of a press on selected titles.
type VersionWork struct {
	Left int  // they are to be done yet
	Only int  // they keep the version, because they have no other
	More bool // the same press goes on
}

// VersionForTitles gives those of the titles that somebody keeps a further version (give), or
// takes it from them. That is a person's choice of each of them, so their versions count as
// chosen from then on, and what was chosen before is no obstacle. Of the films and episodes
// that get it those are searched for that miss a copy, one after the other. It ends after a
// while.
func (s Service) VersionForTitles(ctx context.Context, p Principal, v Version, give bool, titles []core.RatingKey) (out VersionWork, err error) {
	if !p.allows("sources.manage") {
		return out, ErrForbidden
	}
	of := manyTitles{begin: s.Store.tx, by: p.ID, until: s.Store.now().Add(pressTime), search: give, chosen: true}
	where, args := ` AND (q.versions_set=0 OR NOT `+hasVersionSQL+`)`, []any{v.ID}
	if give {
		if err := s.givesVersion(ctx, v); err != nil {
			return out, err
		}
		of.change = with(v)
	} else {
		if v.ID == AutoSlot || !VersionID(v.ID) {
			return out, ErrNotFound
		}
		of.change = without(v.ID)
		where, args = ` AND (q.versions_set=0 OR `+hasVersionSQL+`) AND NOT `+aloneSQL(`?`), []any{v.ID, v.ID}
	}
	for part := range slices.Chunk(titles, 256) {
		in := ` AND q.title_key IN (` + marks(len(part)) + `)`
		of.where, of.args = theseTitlesSQL+in+where, append(anys(part), args...)
		more, err := s.Store.changeMany(ctx, of)
		if err != nil {
			return out, err
		}
		out.More = out.More || more
		var n int
		if err := s.Store.db.QueryRowContext(ctx, `SELECT COUNT(*)`+of.where, of.args...).Scan(&n); err != nil {
			return out, err
		}
		out.Left += n
		if !give {
			if err := s.Store.db.QueryRowContext(ctx, `SELECT COUNT(*)`+theseTitlesSQL+in+` AND `+aloneSQL(`?`), append(anys(part), v.ID)...).Scan(&n); err != nil {
				return out, err
			}
			out.Only += n
		}
	}
	if give || out.More {
		return out, nil
	}
	out.More, err = s.leaveEpisodes(ctx, s.leaves(p, v.ID), 0)
	return out, err
}

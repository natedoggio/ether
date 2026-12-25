package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A title can be kept in several versions, each with a profile and a copy of its own.
//
// Its first row (AutoSlot) is the title: it is there as long as the title is kept, and
// it alone has the reasons. It also stands for the household's first version, or for
// none (has_version 0), when a person wants the title in others only. Every further
// version has a row of its own, whose version_of is the first one and whose slot is the
// name the household gave the version. No row ever gets another id, slot or first row:
// open adds, losses and the reasons of episodes name it by its number.
//
// Its versions_set says that a person chose the versions of this title (SetVersions), also
// where they are those of the household: a change of the household's is not for it. An
// episode that only its show keeps goes by the show's.
//
// So whoever asks who wants a row asks its title (titleSQL). What is asked of the row
// itself is its copy, its job, its loss and its episode. Whether a title ever had a copy
// is asked of all its rows (titleHeldSQL), for an end takes all of them.
//
// The columns are there, and count as there, before a server listens. The index, which the
// end of a first row takes the others along by, is built after that, and nobody writes a
// further version before it is there (setVersions).
const (
	versionStep      = 57
	versionIndexStep = 59
)

// VersionStep is the version of Keep's schema a server has to know before a title gets a
// further version: an older one that leads would take each of its rows for a title.
const VersionStep = seasonUnaskedStep

func init() {
	store.Register("keep", versionStep, `
ALTER TABLE keep_titles ADD COLUMN version_of INTEGER REFERENCES keep_titles(id) ON DELETE CASCADE;
ALTER TABLE keep_titles ADD COLUMN has_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE keep_titles ADD COLUMN versions_set INTEGER NOT NULL DEFAULT 0;`)
	store.Register("keep", versionIndexStep, `CREATE INDEX keep_titles_version ON keep_titles(version_of) WHERE version_of IS NOT NULL;`)
}

// Version is one version a title is kept in.
type Version struct {
	ID      string // the household's name for it: its row's slot, AutoSlot for the first
	Profile string
}

// keepVersion is the version of a row by its slot, as what is told apart by versions has
// it: "" for the first, which is what was written down before there were others.
func keepVersion(slot string) string {
	if slot == AutoSlot {
		return ""
	}
	return slot
}

// inRowOrder is rowOrder for the rows of films and episodes.
func inRowOrder(a, b Keep) int {
	return cmp.Or(cmp.Compare(store.BoolInt(a.Slot != AutoSlot), store.BoolInt(b.Slot != AutoSlot)), cmp.Compare(a.ID, b.ID))
}

// titleSQL is the first row of the title whose row an expression names.
func titleSQL(keep string) string {
	return `(SELECT COALESCE(vt.version_of,vt.id) FROM keep_titles vt WHERE vt.id=` + keep + `)`
}

// standsSQL is whether the row that an expression names stands for a version.
//
// It looks the row up by itself, as titleSQL does and rowsOn: SQLite takes one row of one
// table by its id. Joined, it read all titles for each while its statistics were of a time
// when little was kept. PostgreSQL finds the key that a sub-select names in its index as well.
func standsSQL(keep string) string {
	return `(SELECT vs.has_version FROM keep_titles vs WHERE vs.id=` + keep + `)=1`
}

// rowsOn is whether vu, of keep_titles, is a row of the title whose first row a column
// names. The rows have its key, and the index of the keys has them.
func rowsOn(title string) string {
	return `vu.title_key=(SELECT vf.title_key FROM keep_titles vf WHERE vf.id=` + title + `) AND ` + titleSQL("vu.id") + `=` + title
}

// rowsSQL selects the rows of the title whose first row an expression names.
func rowsSQL(title string) string {
	return `SELECT vu.id FROM (SELECT CAST(` + title + ` AS BIGINT) AS id) va CROSS JOIN keep_titles vu WHERE ` + rowsOn("va.id")
}

// titleHeldSQL is whether the title whose first row an expression names has or had a
// copy, in whatever version. Each binding is looked up by its key, for the reason above.
// The OFFSET has PostgreSQL ask it for each title: as a join it compared every title with
// every copy there is.
func titleHeldSQL(title string) string {
	return `EXISTS(SELECT 1 FROM (SELECT CAST(` + title + ` AS BIGINT) AS id) va CROSS JOIN keep_titles vu WHERE ` + rowsOn("va.id") + `
 AND (SELECT CASE WHEN ` + everHeldSQL + ` THEN 1 ELSE 0 END FROM keep_bindings b WHERE b.keep_id=vu.id AND b.title_key=vu.title_key)=1 LIMIT 1 OFFSET 0)`
}

// showRowsSQL is showEpisodesSQL with the further versions of the episodes.
var showRowsSQL = `SELECT vu.id FROM keep_reasons vr CROSS JOIN keep_titles vu WHERE vr.reason='monitor' AND vr.source=? AND ` + rowsOn("vr.keep_id")

// rowOrder is the order in which the rows of titles are locked: all first rows, those of
// shows and then the others, by their ids, then the further ones. A first row can have a
// higher id than another title's version.
const rowOrder = ` ORDER BY CASE WHEN version_of IS NOT NULL THEN 2 WHEN scope='show' THEN 0 ELSE 1 END,id`

// allRows are the first rows of titles with those of their further versions.
func (s *Store) allRows(ctx context.Context, titles []int64) ([]int64, error) {
	if ok, err := s.applied(ctx, "keep", versionIndexStep); err != nil || !ok {
		return titles, err
	}
	out := slices.Clone(titles)
	for part := range slices.Chunk(titles, 256) {
		further, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE version_of IN (`+marks(len(part))+`) ORDER BY id`, anys(part)...)
		if err != nil {
			return nil, err
		}
		out = append(out, further...)
	}
	return out, nil
}

// firstRows are the first rows of the titles that keeps are rows of, each once and in
// order; a keep that is gone is its own.
func (s *Store) firstRows(ctx context.Context, keeps []int64) ([]int64, error) {
	out := map[int64]bool{}
	for _, id := range keeps {
		out[id] = true
	}
	for part := range slices.Chunk(keeps, 256) {
		if err := s.each(ctx, `SELECT id,version_of FROM keep_titles WHERE version_of IS NOT NULL AND id IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var id, title int64
			err := rows.Scan(&id, &title)
			delete(out, id)
			out[title] = true
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	return slices.Sorted(maps.Keys(out)), nil
}

// versions are those a title or show is kept in, the first one first, by its first row.
func (s *Store) versions(ctx context.Context, title int64) (out []Version, err error) {
	return out, s.each(ctx, `SELECT CASE WHEN version_of IS NULL THEN '`+AutoSlot+`' ELSE slot END,profile FROM keep_titles WHERE id IN (`+rowsSQL(`?`)+`) AND has_version=1`+rowOrder, func(rows *sql.Rows) error {
		var v Version
		err := rows.Scan(&v.ID, &v.Profile)
		out = append(out, v)
		return err
	}, title)
}

func (s *Store) furtherVersions(ctx context.Context, title int64) ([]Version, error) {
	of, err := s.versions(ctx, title)
	return slices.DeleteFunc(of, func(v Version) bool { return v.ID == AutoSlot }), err
}

// lockVersionRows are the rows of a title, whose first row is locked, that stand for a
// version, in their order. They are locked, with their jobs and bindings.
func (s *Store) lockVersionRows(ctx context.Context, title int64) (rows []Keep, err error) {
	ids, err := s.allRows(ctx, []int64{title})
	if err != nil {
		return nil, err
	}
	if err := cmp.Or(s.lockKeeps(ctx, ids[1:]), s.lockWork(ctx, ids)); err != nil {
		return nil, err
	}
	return rows, s.each(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE has_version=1 AND id IN (`+marks(len(ids))+`)`+rowOrder, func(r *sql.Rows) error {
		k, err := scanKeep(r)
		rows = append(rows, k)
		return err
	}, anys(ids)...)
}

// leadRow is the first of a title's rows that stands for a version. What is done for one
// version of a title alone is done for that.
func (s *Store) leadRow(ctx context.Context, title int64) (Keep, error) {
	return scanKeep(s.db.QueryRowContext(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE has_version=1 AND id IN (`+rowsSQL(`?`)+`)`+rowOrder+` LIMIT 1`, title))
}

// versionChange is what setVersions did.
type versionChange struct {
	came, went []string // the versions that some title has now, or has no more
	// missing are the rows that have no copy: the first rows that stand for a version again
	// and found theirs gone, and the new ones.
	missing []int64
	did     bool
}

// othersHaveSQL are n torrents with the slots of the titles that have a copy of one or an
// add of it.
func othersHaveSQL(n int) string {
	in := ` IN (` + marks(n) + `)`
	return `SELECT h.content_key,(SELECT vu.slot FROM keep_titles vu WHERE vu.id=b.keep_id) FROM keep_holds h CROSS JOIN keep_bindings b WHERE b.hold_id=h.id AND h.protocol='torrent' AND h.content_key` + in + `
 UNION SELECT d.content_key,(SELECT vu.slot FROM keep_titles vu WHERE vu.id=d.keep_id) FROM keep_dispatches d WHERE d.content_key` + in
}

// OthersHave are those of these torrents that Keep has, or gets, for other versions alone:
// titles have a copy of one or an add of it open, and none of them is in the version of
// slot. Such a torrent is an offer for that version and nothing it has: it takes it once
// nothing that is still to be tried is of a higher quality for it. So the versions do not
// all end with what the first of them found.
func (s *Store) OthersHave(ctx context.Context, slot string, torrents []string) (map[string]bool, error) {
	out := map[string]bool{}
	for part := range slices.Chunk(torrents, 256) {
		if err := s.each(ctx, othersHaveSQL(len(part)), func(rows *sql.Rows) error {
			var content string
			var of sql.NullString
			err := rows.Scan(&content, &of)
			before, seen := out[content]
			out[content] = of.String != slot && (before || !seen)
			return err
		}, append(anys(part), anys(part)...)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// setVersions has titles, or a show, by their first rows, be kept in just these
// versions: the one way a further row comes, changes or goes, and the only one in which
// a first row begins or ceases to stand for a version. Two may have the same profile;
// they are told apart by their names alone. What a version had stays on its account and
// in the vault. The first rows are locked, and nothing after them.
//
// It begins no work and tells nobody: that is its caller's.
func (s *Store) setVersions(ctx context.Context, titles []int64, want []Version) (out versionChange, err error) {
	first, further := (*Version)(nil), map[string]string{}
	for _, v := range want {
		if _, twice := further[v.ID]; twice || !historyVersion.MatchString(v.ID) || v.ID == AutoSlot && first != nil {
			return out, fmt.Errorf("keep: invalid version %q", v.ID)
		}
		if v.ID == AutoSlot {
			first = &v
		} else {
			further[v.ID] = v.Profile
		}
	}
	if len(want) == 0 || len(titles) == 0 {
		return out, errors.New("keep: a title is kept in one version at least")
	}
	if ok, err := s.applied(ctx, "keep", versionIndexStep); err != nil || !ok {
		return out, cmp.Or(err, ErrPending)
	}
	type row struct {
		id, title int64
		key       core.RatingKey
		scope     Scope
		version   Version
		stands    bool
	}
	var rows []row
	in := `(` + marks(len(titles)) + `)`
	if err := s.each(ctx, `SELECT id,COALESCE(version_of,id),title_key,scope,slot,profile,has_version FROM keep_titles WHERE id IN `+in+` OR version_of IN `+in+rowOrder+store.ForUpdate(store.DialectOf(s.pool)), func(r *sql.Rows) error {
		var k row
		err := r.Scan(&k.id, &k.title, &k.key, &k.scope, &k.version.ID, &k.version.Profile, &k.stands)
		rows = append(rows, k)
		return err
	}, append(anys(titles), anys(titles)...)...); err != nil {
		return out, err
	}
	came, went := map[string]bool{}, map[string]bool{}
	var off, on, over []int64
	edited := map[string][]int64{} // by profile
	there := map[int64]map[string]bool{}
	for _, k := range rows {
		if k.id == k.title {
			there[k.id] = map[string]bool{}
		}
	}
	for _, k := range rows {
		profile, wanted := further[k.version.ID]
		if k.id == k.title {
			if wanted = first != nil; wanted {
				profile = first.Profile
			}
			switch {
			case wanted && !k.stands:
				on, came[AutoSlot] = append(on, k.id), true
			case !wanted && k.stands:
				off, went[AutoSlot] = append(off, k.id), true
			}
		} else if there[k.title][k.version.ID] = true; !wanted {
			over, went[k.version.ID] = append(over, k.id), true
		}
		if wanted && k.version.Profile != profile {
			edited[profile] = append(edited[profile], k.id)
		}
	}
	now := ms(s.now())
	var args []any
	made := 0
	for _, k := range rows {
		if k.id != k.title {
			continue
		}
		for _, id := range slices.Sorted(maps.Keys(further)) {
			if !there[k.id][id] {
				args = append(args, k.key, k.scope, id, further[id], k.id, now, now)
				came[id], made = true, made+1
			}
		}
	}
	out.came, out.went = slices.Sorted(maps.Keys(came)), slices.Sorted(maps.Keys(went))
	if out.did = made+len(off)+len(on)+len(over)+len(edited) > 0; !out.did {
		return out, nil
	}
	changing := slices.Concat(off, on, over)
	for _, ids := range edited {
		changing = append(changing, ids...)
	}
	slices.Sort(changing)
	changing = slices.Compact(changing)
	back, err := s.lockVersions(ctx, changing, on)
	if err != nil {
		return out, err
	}
	for _, step := range []struct {
		ids []int64
		do  func(context.Context, []int64) error
	}{{over, s.endRows}, {off, s.standDown}} {
		if len(step.ids) > 0 {
			if err := step.do(ctx, step.ids); err != nil {
				return out, err
			}
		}
	}
	for _, profile := range slices.Sorted(maps.Keys(edited)) {
		if err := s.giveProfile(ctx, edited[profile], profile); err != nil {
			return out, err
		}
	}
	for _, id := range on {
		if took, err := s.standUp(ctx, id, back[id]); err != nil {
			return out, err
		} else if !took {
			out.missing = append(out.missing, id)
		}
	}
	if made > 0 {
		var ids []int64
		if err := s.each(ctx, `INSERT INTO keep_titles(title_key,scope,slot,profile,version_of,created_at,updated_at) VALUES `+values(made, len(args)/made)+` ON CONFLICT(title_key,scope,slot) DO NOTHING RETURNING id`, func(r *sql.Rows) error {
			var id int64
			err := r.Scan(&id)
			ids = append(ids, id)
			return err
		}, args...); err != nil {
			return out, err
		}
		if len(ids) != made {
			return out, ErrStale // something else is kept in that slot
		}
		slices.Sort(ids)
		out.missing = append(out.missing, ids...)
		// It is for the episode the title is for.
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key,story) SELECT k.id,k.title_key,COALESCE((SELECT b.story FROM keep_bindings b WHERE b.keep_id=k.version_of AND b.title_key=k.title_key),'')
 FROM keep_titles k WHERE k.scope='title' AND k.id IN (`+marks(len(ids))+`)`, anys(ids)...); err != nil {
			return out, err
		}
	}
	for _, id := range titles {
		s.touchKeep(id)
	}
	s.tellList()
	return out, nil
}

// formerCopy is the copy a first row had when it ceased to stand for a version.
type formerCopy struct {
	hold    int64
	key     core.RatingKey
	file    string
	boundBy string
	there   bool // it is on an account in use
}

// lockVersions locks what there is of rows whose versions change, in the order of
// locks.go, with the copies that those of on had, which it returns.
func (s *Store) lockVersions(ctx context.Context, rows, on []int64) (map[int64]formerCopy, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	if err := s.lockWork(ctx, rows); err != nil {
		return nil, err
	}
	back := map[int64]formerCopy{}
	var holds []int64
	if len(on) > 0 {
		if err := s.each(ctx, `SELECT keep_id,title_key,named_hold,file_path,bound_by FROM keep_bindings WHERE hold_id IS NULL AND named_hold<>0 AND bound_by<>'' AND keep_id IN (`+marks(len(on))+`)`, func(r *sql.Rows) error {
			var id int64
			var c formerCopy
			err := r.Scan(&id, &c.key, &c.hold, &c.file, &c.boundBy)
			back[id], holds = c, append(holds, c.hold)
			return err
		}, anys(on)...); err != nil {
			return nil, err
		}
	}
	if err := s.lockCopies(ctx, rows, holds...); err != nil {
		return nil, err
	}
	for id, c := range back {
		var err error
		if c.there, err = s.onAccounts(ctx, c.hold, c.file); err != nil {
			return nil, err
		}
		back[id] = c
	}
	return back, nil
}

// onAccounts reports whether a hold has the file on an account in use, as far as is
// known; on any account while nobody knows which are in use.
func (s *Store) onAccounts(ctx context.Context, hold int64, file string) (yes bool, err error) {
	var now map[string]string
	if m := s.listMarks(); m != nil && m.on {
		if now, err = s.accountsNow(ctx, Evidence{Configured: m.accounts.Configured}, ``); err != nil {
			return false, err
		}
	}
	return yes, s.each(ctx, `SELECT hold_id,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at FROM keep_routes WHERE hold_id=?`, func(rows *sql.Rows) error {
		r, err := scanRoute(rows)
		yes = yes || (now == nil || r.counts(now)) && routesHeld([]FileRoute{{Status: r.Status, Covers: r.Selection.Covers(file)}}) == heldPresent
		return err
	}, hold)
}

// giveProfile gives rows, which are locked, another profile, as an edit of each would
// (Update).
func (s *Store) giveProfile(ctx context.Context, ids []int64, profile string) error {
	in, args := ` IN (`+marks(len(ids))+`)`, anys(ids)
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_titles SET profile=?,revision=revision+1,updated_at=? WHERE id`+in, append([]any{profile, ms(s.now())}, args...)...); err != nil {
		return err
	}
	parked, err := s.lockParked(ctx, `keep_id`+in, args...)
	if err != nil {
		return err
	}
	if _, err := s.byIDs(ctx, releaseSQL, parked); err != nil {
		return err
	}
	return s.lookAgain(ctx, ids...)
}

// standDown has first rows stand for no version, which their work, their losses and
// their copies end with. The choice of the copy stays written down: whoever switches the
// version on again has it back if it is still there (standUp). Everything of them is
// locked.
func (s *Store) standDown(ctx context.Context, ids []int64) error {
	in, args := ` IN (`+marks(len(ids))+`)`, anys(ids)
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_titles SET has_version=0,revision=revision+1,updated_at=? WHERE id`+in, append([]any{ms(s.now())}, args...)...); err != nil {
		return err
	}
	holds, err := s.readIDs(ctx, `SELECT DISTINCT hold_id FROM keep_bindings WHERE hold_id IS NOT NULL AND keep_id`+in+` ORDER BY hold_id`, args...)
	if err != nil {
		return err
	}
	if err := s.dropJobs(ctx, `keep_id`+in, args...); err != nil {
		return err
	}
	// Without ever_held it is as a title that never had a copy: what gets one by itself
	// has to look for it again.
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_bindings SET release_name=CASE WHEN named_hold=hold_id THEN release_name ELSE '' END,named_hold=COALESCE(hold_id,0),hold_id=NULL,ever_held=0,
 renumbered_revision=CASE WHEN renumbered_revision=revision THEN revision+1 END,revision=revision+1 WHERE keep_id`+in, args...); err != nil {
		return err
	}
	if err := s.endLosses(ctx, ids); err != nil {
		return err
	}
	for _, id := range holds {
		if err := s.removeUnused(ctx, id); err != nil {
			return err
		}
	}
	return s.refreshNeeds(ctx, ` WHERE b.keep_id`+in, args...)
}

// standUp has a first row stand for a version again, with the copy it had if that is
// there, and reports whether it is.
func (s *Store) standUp(ctx context.Context, id int64, c formerCopy) (took bool, err error) {
	if err := changed(s.db.ExecContext(ctx, `UPDATE keep_titles SET has_version=1,revision=revision+1,updated_at=? WHERE id=?`, ms(s.now()), id)); err != nil {
		return false, err
	}
	if !c.there {
		_, err := s.db.ExecContext(ctx, `UPDATE keep_bindings SET release_id='',payload_crc=NULL,file_path='',file_size=0,bound_by='',release_name='',named_hold=0,
 renumbered_revision=CASE WHEN renumbered_revision=revision THEN revision+1 END,revision=revision+1 WHERE keep_id=? AND hold_id IS NULL`, id)
		return false, err
	}
	if err := changed(s.db.ExecContext(ctx, `UPDATE keep_bindings SET hold_id=named_hold,bound_at=?,ever_held=1,
 renumbered_revision=CASE WHEN renumbered_revision=revision THEN revision+1 END,revision=revision+1 WHERE keep_id=? AND hold_id IS NULL`, ms(s.now()), id)); err != nil {
		return false, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, err
	}
	if err := s.trackHold(ctx, c.hold, now); err != nil {
		return false, err
	}
	// A kept NZB is asked for its articles again, for nobody did meanwhile.
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=? WHERE hold_id=? AND provider_id=? AND item_id=? AND next_due IS NULL`, ms(now), c.hold, UsenetProvider, NZBItem(c.file)); err != nil {
		return false, err
	}
	if err := s.rebound(ctx, Binding{KeepID: id, HoldID: c.hold}); err != nil {
		return false, err
	}
	if err := s.refreshNeeds(ctx, oneBinding, id, int64(c.key)); err != nil {
		return false, err
	}
	h, err := s.Hold(ctx, c.hold)
	if err != nil {
		return false, err
	}
	return true, s.record(ctx, now, HistoryEvent{Title: c.key, Keep: id, Event: EventTied, Detail: HistoryDetail{Reason: c.boundBy}, Name: h.Name, Size: h.Size})
}

// SetVersions has a film, an episode or a show that somebody keeps be kept in just these
// versions, as a person says. It is the only word on whether its first row stands for one:
// no list, import or feed that brings the title again changes that. A show's episodes
// follow with its pass, those that somebody keeps by themselves do not. So an episode that
// only its show keeps has none of its own (ErrNotEligible). While a server of an older
// version runs there are none (ErrPending).
func (s Service) SetVersions(ctx context.Context, p Principal, key core.RatingKey, want []Version) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	if s.VersionsKnown != nil {
		if known, err := s.VersionsKnown(ctx); err != nil || !known {
			return cmp.Or(err, ErrPending)
		}
	}
	// Only what the person changes is judged: a version whose profile is gone meanwhile
	// keeps nobody from switching off another.
	profiles := func(st *Store, title int64) error {
		now, err := st.versions(ctx, title)
		for _, v := range want {
			if err == nil && !slices.Contains(now, v) && (v.Profile == "" || s.KnownProfile != nil && !s.KnownProfile(v.Profile)) {
				err = ErrNoProfile
			}
		}
		return err
	}
	err := s.Store.personTx(ctx, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		k, err := st.Find(ctx, key, scopeOf(key), AutoSlot)
		if err != nil {
			return err
		}
		if k.Scope == ScopeShow {
			sh, err := st.lockShow(ctx, `id=?`, k.ID)
			if err == nil {
				err = profiles(st, sh.id)
			}
			if err == nil {
				err = st.setShowVersions(ctx, p, sh, want)
			}
			return err
		}
		if k, err = lockKeep(ctx, tx, k.ID); err != nil {
			return err
		}
		is, err := st.standing(ctx, k.ID)
		if err != nil {
			return err
		}
		if !is.listed {
			return ErrNotEligible
		}
		if err := profiles(st, k.ID); err != nil {
			return err
		}
		did, err := st.setVersions(ctx, []int64{k.ID}, want)
		if err == nil {
			err = st.versionsSet(ctx, k.ID, true)
		}
		if err != nil || !did.did {
			return err
		}
		if err := st.recordVersions(ctx, k, did, p.ID); err != nil {
			return err
		}
		if len(did.missing) > 0 && is.own {
			quiet := *st
			quiet.quiet = true // the press is one change
			if err := quiet.searchRows(ctx, did.missing, rand.Text()); err != nil {
				return err
			}
		}
		if err := st.evidence(ctx, tx, EvidenceKeep(k.ID)); err != nil {
			return err
		}
		return st.notify(ctx, tx)
	})
	if err != nil {
		return err
	}
	s.Store.wake(ctx)
	return nil
}

// versionsSet writes down for a first row whether a person chose its title's versions.
func (s *Store) versionsSet(ctx context.Context, title int64, yes bool) error {
	n := store.BoolInt(yes)
	_, err := s.db.ExecContext(ctx, `UPDATE keep_titles SET versions_set=? WHERE id=? AND versions_set<>?`, n, title, n)
	return err
}

// beginVersions gives a show that nobody kept the versions it is to be kept in: whatever
// it was kept in before ended with it, and so did a person's choice of that.
func (s *Store) beginVersions(ctx context.Context, sh showRow, k Keep) error {
	if err := s.versionsSet(ctx, sh.id, false); err != nil {
		return err
	}
	want := k.Versions
	if len(want) == 0 {
		of, err := s.versions(ctx, sh.id)
		if err != nil || len(of) == 1 && of[0].ID == AutoSlot {
			return err
		}
		want = []Version{{AutoSlot, k.Profile}}
	}
	_, err := s.setVersions(ctx, []int64{sh.id}, want)
	return err
}

// setShowVersions is setVersions for a show, which is locked and whose next pass its
// episodes follow.
func (s *Store) setShowVersions(ctx context.Context, p Principal, sh showRow, want []Version) error {
	did, err := s.setVersions(ctx, []int64{sh.id}, want)
	if err == nil {
		err = s.versionsSet(ctx, sh.id, true)
	}
	if err != nil || !did.did {
		return err
	}
	if err := s.recordVersions(ctx, Keep{ID: sh.id, TitleKey: sh.key}, did, p.ID); err != nil {
		return err
	}
	if err := s.askShowLosses(ctx, sh.id); err != nil {
		return err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	if err := s.startOver(ctx, sh.key, at, true, nil); err != nil {
		return err
	}
	return s.showChanged(ctx, sh.id)
}

// recordVersions tells of the versions a person gave a title or took from it.
func (s *Store) recordVersions(ctx context.Context, k Keep, did versionChange, actor int64) error {
	var events []HistoryEvent
	for _, of := range []struct {
		ids   []string
		event string
	}{{did.went, EventVersionOff}, {did.came, EventVersionOn}} {
		for _, id := range of.ids {
			e := HistoryEvent{Title: k.TitleKey, Event: of.event, Actor: actor}
			if id != AutoSlot {
				e.Version = id
			}
			events = append(events, e)
		}
	}
	return s.recordNow(ctx, events...)
}

// readVersions reads what a pass compares: the further versions of a show, and those of
// the episodes it keeps.
func (s *Store) readVersions(ctx context.Context, sh *showRow, keeps []showKeep) error {
	var err error
	if sh.further, err = s.furtherVersions(ctx, sh.id); err != nil {
		return err
	}
	kept := map[int64][]Version{}
	if err := s.each(ctx, `SELECT vr.keep_id,vu.slot,(SELECT vp.profile FROM keep_titles vp WHERE vp.id=vu.id) FROM keep_reasons vr CROSS JOIN keep_titles vu
 WHERE vr.reason='monitor' AND vr.source=? AND `+rowsOn("vr.keep_id")+` AND vu.id<>vr.keep_id ORDER BY vu.id`, func(rows *sql.Rows) error {
		var id int64
		var v Version
		err := rows.Scan(&id, &v.ID, &v.Profile)
		kept[id] = append(kept[id], v)
		return err
	}, showReason(sh.id).Source); err != nil {
		return err
	}
	for i := range keeps {
		keeps[i].further = kept[keeps[i].id]
	}
	return nil
}

// sameVersions reports whether two lists have the same versions, in whatever order.
func sameVersions(a, b []Version) bool {
	order := func(a, b Version) int { return cmp.Compare(a.ID, b.ID) }
	return slices.Equal(slices.SortedFunc(slices.Values(a), order), slices.SortedFunc(slices.Values(b), order))
}

// VersionJob is a job of another version of a title.
type VersionJob struct {
	Job
	Profile string // of its version
}

// searchesSQL are the jobs of the other rows of a title that look for a copy: none that has
// a release of its own to try, that follows a download, or that waits for an account.
var searchesSQL = `SELECT ` + jobColumns + `,(SELECT vu.profile FROM keep_titles vu WHERE vu.id=j.keep_id) FROM keep_jobs j
 WHERE j.keep_id IN (SELECT vu.id FROM keep_titles vu WHERE vu.title_key=? AND vu.scope='title' AND vu.id<>?) AND j.status IN ('queued','waiting')
 AND j.kind IN ('add','retry','put-back') AND j.reason='' AND j.outcome<>'downloading' AND j.park='' AND j.selection_stop='' AND j.wait_account_fp=''
 AND NOT EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.keep_id=j.keep_id) ORDER BY j.id`

// Searching are those jobs for the title of j. One that waits for something else than its
// next search is there once that wait is over.
func (s *Store) Searching(ctx context.Context, j Job) (out []VersionJob, _ error) {
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	return out, s.each(ctx, searchesSQL, func(rows *sql.Rows) error {
		var o VersionJob
		var err error
		if o.Job, err = scanJob(andScan{rows, []any{&o.Profile}}); err != nil {
			return err
		}
		searches := o.Outcome == JobNoRelease || o.Outcome == JobExhausted || o.Outcome == JobWaiting
		if _, repairs := o.Repairs(); !repairs && o.fedOffer() == nil && (searches || o.Due(now)) {
			out = append(out, o)
		}
		return nil
	}, j.TitleKey, j.KeepID)
}

// wakeVersionSQL ends the wait of a job for its next search.
var wakeVersionSQL = `UPDATE keep_jobs AS j SET wait_until=0,retry_at=0,due_at=0,revision=revision+1,updated_at=? WHERE j.id=? AND j.revision=? AND ` + jobWaitsSQL

// WakeVersions has these jobs look for a copy now, and returns those that can, as they are
// then. One that changed since it was read, or that waits for something else, stays as it is.
func (s *Store) WakeVersions(ctx context.Context, jobs []VersionJob) (out []Job, _ error) {
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		out = nil
		for _, o := range jobs { // in the order of their ids, as jobs are locked
			if !o.Due(now) {
				n, err := changedRows(st.db.ExecContext(ctx, wakeVersionSQL, ms(now), o.ID, o.Revision, ms(now)))
				if err != nil {
					return 0, err
				}
				if n == 0 {
					continue
				}
				o.Revision++
			}
			out = append(out, o.Job)
		}
		return int64(len(out)), nil
	})
	return out, err
}

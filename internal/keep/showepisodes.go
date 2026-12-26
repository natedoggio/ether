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

// What a person said of an episode of a kept show, and what is kept of it,
// belongs to the episode. The catalogue's key is only where it is today. So
// today's list (keep_members) says nothing of a person, and what was said is
// written down beside it, by who the episode is (keep_show_choices).
//
// A show has the ids of one provider at a time, the one that numbers it
// (keep_titles.order_by). When another one does, writeList gives every id of the
// show the new one's in one transaction, as far as it is proven which episode it is
// there (core.EpisodeList.Same). The key both lists have it at does not prove it.
// What nobody can prove keeps its id: a choice says nothing then, and what is kept
// is for an episode that the list does not have. So there can be a choice by either id
// once it is proven: the later one holds.
//
// showEpisodes brings list, choices and keeps together. It is the one answer to
// which episode a keep is about and to whether the show wants it, for a pass
// (planShow) as for everything that is about to work for one (wanted).

const (
	choiceOn  = "on"
	choiceOff = "off"
)

// saying is one choice, when it was said, by the database's clock, and the import that wrote it, 0
// for a person's. One from before saidAtStep has no time, and counts as a person's.
type saying struct {
	choice string
	at, by int64
}

// over reports whether it holds, and not the other one of the same episode: the last word does, but
// a person's before an import's.
func (s saying) over(o saying) bool {
	if o.choice == "" || (s.by == 0) != (o.by == 0) {
		return o.choice == "" || s.by == 0
	}
	return s.at > o.at
}

const saidAtStep = 63

func init() {
	store.Register("keep", saidAtStep, `ALTER TABLE keep_show_choices ADD COLUMN said_at BIGINT NOT NULL DEFAULT 0;`)
}

// memberRow is a row of keep_members, an episode of today's list. One that the
// catalogue does not have any more has none.
type memberRow struct {
	key        core.RatingKey
	id         string
	season     int
	episode    int
	airsAt     int64
	dated, out bool
}

// about is who the episode is (Story).
func (r memberRow) about() Story { return parseStory(r.id, "") }

// who is what a choice is written down by: the episode's id, or its key as long
// as it has none.
func (r memberRow) who() string { return cmp.Or(r.id, keyed(r.key)) }

// keyed stands for the episode at a key; no provider's id looks like it.
func keyed(key core.RatingKey) string { return fmt.Sprintf("#%d", key) }

// former reports whether the row is from the order the show had before, and its
// key was not loaded in this one yet. TMDB's specials are shown beside any other.
func (r memberRow) former(by core.MetadataSourceID) bool {
	who := r.about()
	return who.Known() && who.By != by && !r.beside(by)
}

// beside reports whether the row is a special of TMDB's in a list of another provider.
func (r memberRow) beside(by core.MetadataSourceID) bool {
	return r.season == 0 && by != core.MetadataTMDB && r.about().By == core.MetadataTMDB
}

// before is the order of the places of one episode: specials come last.
func (r memberRow) before(o memberRow) int {
	return cmp.Or(cmp.Compare(store.BoolInt(r.season == 0), store.BoolInt(o.season == 0)),
		cmp.Compare(r.season, o.season), cmp.Compare(r.episode, o.episode), cmp.Compare(r.key, o.key))
}

// inOrder are rows with the first place of each episode first.
func inOrder(rows map[core.RatingKey]memberRow) []memberRow {
	return slices.SortedFunc(maps.Values(rows), memberRow.before)
}

// showEpisodes is a show's list with what people said of it.
type showEpisodes struct {
	by      core.MetadataSourceID
	members map[core.RatingKey]memberRow
	places  map[string]place // by who they are; the first one, if it is in the list twice
	choices map[string]saying
}

// newShowEpisodes leaves out what is not of the order by.
func newShowEpisodes(by core.MetadataSourceID, rows map[core.RatingKey]memberRow, choices map[string]saying) *showEpisodes {
	e := &showEpisodes{by: by, members: map[core.RatingKey]memberRow{}, places: map[string]place{}, choices: choices}
	for _, r := range inOrder(rows) {
		if r.former(by) {
			continue
		}
		e.members[r.key] = r
		at := e.places[r.who()]
		e.places[r.who()] = place{cmp.Or(at.key, r.key), at.times + 1}
	}
	return e
}

// find is the episode of the list a keep is about, by its id, or by its key if
// it has none. That is certain only by an id the list has once.
func (e *showEpisodes) find(k showKeep) (r memberRow, there, certain bool) {
	if k.about.Known() {
		at := e.places[k.about.id()]
		return e.members[at.key], at.times > 0, at.times == 1
	}
	r, there = e.members[k.key]
	return r, there, false
}

// place is the episode of the list that a keep, by whomever, is shown at: the first
// place of the one it is about.
func (e *showEpisodes) place(k showKeep) (r memberRow, there bool) {
	if r, there, _ = e.find(k); there {
		r = e.members[e.places[r.who()].key]
	}
	return r, there
}

func (e *showEpisodes) wants(p Policy, r memberRow) bool {
	yes, _ := Monitored(p, Member{Season: r.season, AirsAt: fromMS(r.airsAt), Out: r.out, Choice: e.choice(r)})
	return yes
}

// choice is what a person said of the episode by itself; nil for nothing.
func (e *showEpisodes) choice(r memberRow) *bool {
	choice := e.choices[r.who()].choice
	if choice == "" {
		return nil
	}
	on := choice == choiceOn
	return &on
}

// works reports whether there is work for a keep: for a marked one the episode
// at its key now (About), if that is its first place and no other title is kept
// for it, for any other its own. One with a copy that nobody can tell the
// episode of gets none; where nobody has ids the key tells it. While a show goes over to
// another order, its list is the one before and what it wants goes by that, also for a
// keep that has its new id already: until the list is written each is at its old key.
func (e *showEpisodes) works(p Policy, k showKeep, elsewhere func(Story) (bool, error)) (bool, error) {
	if k.marked {
		r, there := e.members[k.key]
		if !there || e.places[r.who()].key != r.key || !e.wants(p, r) {
			return false, nil
		}
		kept, err := elsewhere(r.about())
		return err == nil && !kept, err
	}
	r, there, certain := e.find(k)
	if !there && k.about.Known() && k.about.By != e.by {
		// It has its id in the new order, and is at its place in the list before.
		if r, there = e.members[k.key]; !there {
			return true, nil // Follower tells first who it is
		}
		return e.wants(p, r), nil
	}
	return there && (certain || r.id == "" || !k.held) && e.wants(p, r), nil
}

// renamed is who an episode is from now on that was somebody else before: one of
// another provider's order that is proven to be one of today's list, and one that had
// no id at the same provider and has one now. was is whose ids stored has.
func renamed(was, by core.MetadataSourceID, stored, today map[core.RatingKey]memberRow, same []core.SameEpisode) map[string]string {
	out := map[string]string{}
	if was == by {
		for key, r := range stored {
			if now, there := today[key]; there && r.id == "" && now.id != "" {
				out[r.who()] = now.who()
			}
		}
	}
	for _, e := range same {
		from := Story{By: e.By, ID: e.ID}.id()
		if from == "" && e.By == was {
			from = keyed(e.Was)
		}
		if now, there := today[e.Key]; there && now.about().is(e) && !now.former(by) && from != "" && from != now.who() {
			out[from] = now.who()
		}
	}
	return out
}

// ofBindingsSQL are the bindings b of a slot, its first argument, that a condition
// after it selects. With the keeps joined, SQLite went through all of them for each
// binding while its statistics were of a time when less was kept; one row of one
// table it looks up by its id.
const ofBindingsSQL = ` FROM keep_bindings b WHERE (SELECT CASE WHEN k.scope='title' AND k.slot=? THEN 1 ELSE 0 END FROM keep_titles k WHERE k.id=b.keep_id)=1`

// ofRowsSQL goes from a show's list, m, to what the show keeps of it: the keep k, its
// reason r and its binding b. Its arguments are the slot, the reason and its source,
// and the show's id. SQLite keeps the order of a CROSS JOIN: by itself it went through
// the whole list for each episode, while its statistics were of a time when less was
// kept.
//
// It goes on from the first row k, that of the title, to all rows vu that stand for a
// version, and has the binding of each.
var (
	ofRowsSQL   = ` FROM keep_members m CROSS JOIN keep_titles k CROSS JOIN keep_reasons r CROSS JOIN keep_titles vu CROSS JOIN keep_bindings b`
	inRowsWhere = ` WHERE k.title_key=m.title_key AND k.scope='title' AND k.slot=? AND r.keep_id=k.id AND r.reason=? AND r.source=? AND ` + rowsOn("k.id") + ` AND ` + standsSQL("vu.id") + ` AND b.keep_id=vu.id AND b.title_key=vu.title_key AND m.show_id=?`
)

const memberColumns = `title_key,external_id,season,episode,airs_at,dated,out`

// readMembers reads those of a show's rows that where selects.
func (s *Store) readMembers(ctx context.Context, into map[core.RatingKey]memberRow, show int64, where string, args ...any) error {
	return s.each(ctx, `SELECT `+memberColumns+` FROM keep_members WHERE show_id=?`+where, func(rows *sql.Rows) error {
		var r memberRow
		var dated, isOut int
		err := rows.Scan(&r.key, &r.id, &r.season, &r.episode, &r.airsAt, &dated, &isOut)
		r.dated, r.out = dated != 0, isOut != 0
		into[r.key] = r
		return err
	}, append([]any{show}, args...)...)
}

func (s *Store) readChoices(ctx context.Context, into map[string]saying, show int64, where string, args ...any) error {
	at := `said_at,COALESCE(import_id,0)`
	if ok, err := s.applied(ctx, "keep", importNZBStep, saidAtStep); err != nil {
		return err
	} else if !ok {
		at = `0,0`
	}
	return s.each(ctx, `SELECT episode,choice,`+at+` FROM keep_show_choices WHERE show_id=?`+where, func(rows *sql.Rows) error {
		var who string
		var said saying
		err := rows.Scan(&who, &said.choice, &said.at, &said.by)
		into[who] = said
		return err
	}, append([]any{show}, args...)...)
}

// readAbout reads of a show's episodes only what decides about keeps: every
// place of each episode one is about or has the key of.
func (s *Store) readAbout(ctx context.Context, sh showRow, keeps []showKeep) (*showEpisodes, error) {
	var keys, ids, who []any
	for _, k := range keeps {
		if k.about.Known() && !k.marked {
			ids = append(ids, k.about.id())
		}
		if !k.about.Known() || k.marked || k.about.By != sh.by {
			keys = append(keys, k.key)
		}
	}
	rows, choices := map[core.RatingKey]memberRow{}, map[string]saying{}
	in := func(column string, args []any, read func(where string, args []any) error) error {
		for part := range slices.Chunk(args, membersPage) {
			if err := read(` AND `+column+` IN (`+marks(len(part))+`)`, part); err != nil {
				return err
			}
		}
		return nil
	}
	members := func(where string, args []any) error { return s.readMembers(ctx, rows, sh.id, where, args...) }
	if err := in(`title_key`, keys, members); err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.id != "" {
			ids = append(ids, r.id)
		}
	}
	if err := in(`external_id`, ids, members); err != nil {
		return nil, err
	}
	for _, r := range rows {
		who = append(who, r.who())
	}
	err := in(`episode`, who, func(where string, args []any) error { return s.readChoices(ctx, choices, sh.id, where, args...) })
	_, choices = sh.wants(choices)
	return newShowEpisodes(sh.by, rows, choices), err
}

// writeList makes today's list, and whose it is, the show's, with the ids it changes
// of the choices. What is kept got its own before (Follower). It is one page, however long the list is, and it raises looks: whoever
// reads the show's rows one after the other sees that they are not of one list.
func (s *Store) writeList(ctx context.Context, sh showRow, p showPlan) error {
	for part := range slices.Chunk(p.rows, membersPage) {
		args := make([]any, 0, 8*len(part))
		for _, r := range part {
			args = append(args, sh.id, r.key, r.id, r.season, r.episode, r.airsAt, store.BoolInt(r.dated), store.BoolInt(r.out))
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_members(show_id,`+memberColumns+`) VALUES `+values(len(part), 8)+`
 ON CONFLICT(show_id,title_key) DO UPDATE SET external_id=excluded.external_id,season=excluded.season,episode=excluded.episode,
 airs_at=excluded.airs_at,dated=excluded.dated,out=excluded.out`, args...); err != nil {
			return err
		}
	}
	for _, from := range slices.Sorted(maps.Keys(p.said)) {
		if err := changed(s.db.ExecContext(ctx, `DELETE FROM keep_show_choices WHERE show_id=? AND episode=?`, sh.id, from)); err != nil {
			return err
		}
		if err := s.write(ctx, sh.id, p.renamed[from], p.said[from]); err != nil {
			return err
		}
	}
	for part := range slices.Chunk(p.drops, membersPage) { // until here their keys are the show's
		if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_members WHERE show_id=? AND title_key IN (`+marks(len(part))+`)`, append([]any{sh.id}, anys(part)...)...); err != nil {
			return err
		}
	}
	return changed(s.db.ExecContext(ctx, `UPDATE keep_titles SET order_by=?,looks=looks+1 WHERE id=?`, p.by, sh.id))
}

// say writes down what a person says of an episode now. The same word said again is the
// last one all the same: whoever calls it has the show changed (showChanged), so that a
// pass that read the choices before does not write over it. It is the person's from then on, also
// if an import had said it.
func (s *Store) say(ctx context.Context, show int64, who, choice string) error {
	return s.sayImported(ctx, show, map[string]string{who: choice}, 0)
}

// sayImported is say for the import with this id, 0 for a person, of any number of episodes. The
// import can take it back (endShowImport), and another import can say otherwise. The number stays
// after its import is gone. One that comes again, as after a move to another database, does no
// harm: a show that begins to be kept has no old choices, and no other is asked for its number.
func (s *Store) sayImported(ctx context.Context, show int64, said map[string]string, by int64) error {
	if len(said) == 0 {
		return nil
	}
	at, err := s.DatabaseTime(ctx)
	for _, who := range slices.Sorted(maps.Keys(said)) {
		if err == nil {
			err = s.write(ctx, show, who, saying{said[who], ms(at), by})
		}
	}
	return err
}

// write has a choice keep the time at which it was said, and whose it is.
func (s *Store) write(ctx context.Context, show int64, who string, said saying) error {
	ok, err := s.applied(ctx, "keep", importNZBStep, saidAtStep)
	if err != nil {
		return err
	}
	if !ok {
		_, err = s.db.ExecContext(ctx, `INSERT INTO keep_show_choices(show_id,episode,choice) VALUES(?,?,?)
 ON CONFLICT(show_id,episode) DO UPDATE SET choice=excluded.choice`, show, who, said.choice)
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO keep_show_choices(show_id,episode,choice,said_at,import_id) VALUES(?,?,?,?,NULLIF(CAST(? AS BIGINT),0))
 ON CONFLICT(show_id,episode) DO UPDATE SET choice=excluded.choice,said_at=excluded.said_at,import_id=excluded.import_id`, show, who, said.choice, said.at, said.by)
	return err
}

// keptFrom reads what of a show is kept, in its slot, for the episodes with ids:
// what the show keeps, and what a person does under a key of its list or as a
// part of a pack of it. Another show may have an episode with the same id; what
// is kept of that one is not this one's to judge or to change.
func (s *Store) keptFrom(ctx context.Context, sh showRow, ids []string, do func(keep int64, key core.RatingKey, story string)) error {
	for part := range slices.Chunk(ids, membersPage) {
		if err := s.each(ctx, `SELECT b.keep_id,b.title_key,b.story,EXISTS(SELECT 1 FROM keep_members m WHERE m.show_id=? AND m.title_key=b.title_key)
 OR EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=b.keep_id AND r.reason='monitor' AND r.source=?)`+ofBindingsSQL+` AND b.story<>'' AND b.story IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var id int64
			var key core.RatingKey
			var story string
			var own bool
			err := rows.Scan(&id, &key, &story, &own)
			if own || !key.Allocated() && key.Parent().Parent() == sh.key {
				do(id, key, story)
			}
			return err
		}, append([]any{sh.id, showReason(sh.id).Source, sh.slot}, anys(part)...)...); err != nil {
			return err
		}
	}
	return nil
}

// keptUnder reads, for episodes of a show, the keys under which titles of it are
// kept for them (keptFrom).
func (s *Store) keptUnder(ctx context.Context, sh showRow, episodes []Story) (map[Story][]core.RatingKey, error) {
	var ids []string
	for _, e := range episodes {
		if e.Known() {
			ids = append(ids, e.id())
		}
	}
	out := map[Story][]core.RatingKey{}
	return out, s.keptFrom(ctx, sh, ids, func(_ int64, key core.RatingKey, story string) {
		who := parseStory(story, "")
		out[who] = append(out[who], key)
	})
}

// errShowChanges is what a question about a show ends with whose rows changed
// every time they were read. It is neither a yes nor a no, and ends no work.
var errShowChanges = errors.New("keep: the show changed while it was read")

// wanted is the one question before anything is done for a title that costs
// something or lasts: when a job is claimed, renewed or finished, before a
// search, an add and a file selection, and at every bind. A title a person
// keeps is, and one of a list as long as that wants it (restsSQL). One only shows
// keep is as long as one of them is kept and has work
// for it (showEpisodes.works), by its policy as it is now, not as the last pass
// left it: a stop and an edit take effect at once. A show that was kept again
// after its end has none before the pass that sees to that end, so nothing
// goes on that was begun for the one before. All that is asked of the title, whichever
// of its rows is meant; a first row that stands for no version is wanted by nobody. The
// shows are read without a lock, for they come before their episodes in the lock order;
// one that changed meanwhile is read again.
func (s *Store) wanted(ctx context.Context, id int64) (bool, error) {
	not, err := s.unwanted(ctx, []int64{id})
	return err == nil && len(not) == 0, err
}

// unwanted are those of ids that are not wanted, in order.
func (s *Store) unwanted(ctx context.Context, ids []int64) ([]int64, error) {
	if ok, err := s.applied(ctx, "keep", renumberStep, showPassStep); err != nil || !ok || len(ids) == 0 {
		return nil, err
	}
	for range 3 {
		if not, same, err := s.unwantedNow(ctx, ids); err != nil || same {
			return not, err
		}
	}
	return nil, errShowChanges
}

// unwantedNow also reports whether all it read was of one state of each show.
func (s *Store) unwantedNow(ctx context.Context, ids []int64) (not []int64, same bool, err error) {
	keeps, looks := map[int64][]showKeep{}, map[int64]int64{}
	for part := range slices.Chunk(ids, membersPage) {
		if err := s.each(ctx, `SELECT k.id,k.title_key,r.source,COALESCE((SELECT b.story FROM keep_bindings b WHERE b.keep_id=k.id AND b.title_key=k.title_key),''),
 EXISTS(SELECT 1 FROM keep_bindings b WHERE b.keep_id=k.id AND b.title_key=k.title_key AND `+currentRenumbered+`),
 `+titleHeldSQL("r.keep_id")+`,COALESCE((SELECT looks FROM keep_titles WHERE id=CAST(r.source AS BIGINT)),0)
 FROM keep_titles k JOIN keep_reasons r ON r.keep_id=COALESCE(k.version_of,k.id) WHERE k.id IN (`+marks(len(part))+`) AND `+showOnlySQL, func(rows *sql.Rows) error {
			var k showKeep
			var source, story string
			var at int64
			err := rows.Scan(&k.id, &k.key, &source, &story, &k.marked, &k.held, &at)
			k.about = parseStory(story, "")
			show := ShowOf([]Reason{{ReasonMonitor, source}})
			if keeps[show] = append(keeps[show], k); len(keeps[show]) == 1 {
				looks[show] = at
			}
			return err
		}, anys(part)...); err != nil {
			return nil, false, err
		}
	}
	works := map[int64]bool{}
	for show, of := range keeps {
		sh, err := s.readShow(ctx, show)
		if err != nil {
			return nil, false, err
		}
		var e *showEpisodes
		if sh.kept && !sh.anew {
			if e, err = s.readAbout(ctx, sh, of); err != nil {
				return nil, false, err
			}
		}
		policy, _ := sh.wants(nil)
		for _, k := range of {
			yes := false
			if e != nil {
				if yes, err = e.works(policy, k, func(who Story) (bool, error) {
					under, err := s.keptUnder(ctx, sh, []Story{who})
					return slices.ContainsFunc(under[who], func(key core.RatingKey) bool { return key != k.key }), err
				}); err != nil {
					return nil, false, err
				}
			}
			works[k.id] = works[k.id] || yes
		}
		var now int64
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT looks FROM keep_titles WHERE id=?),0)`, show).Scan(&now); err != nil {
			return nil, false, err
		}
		if now != looks[show] || now != sh.looks {
			return nil, false, nil
		}
	}
	for id, yes := range works {
		if !yes {
			not = append(not, id)
		}
	}
	for part := range slices.Chunk(ids, membersPage) {
		rest, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE id IN (`+marks(len(part))+`) AND (has_version=0 OR `+restsSQL("keep_titles.id")+`)`, anys(part)...)
		if err != nil {
			return nil, false, err
		}
		not = append(not, rest...)
	}
	slices.Sort(not)
	return slices.Compact(not), true, nil
}

// eligible refuses a person's action on a title nothing may be done for.
func (s *Store) eligible(ctx context.Context, id int64) error {
	ok, err := s.wanted(ctx, id)
	if err == nil && !ok {
		err = ErrNotEligible
	}
	return err
}

// episodeKeep is what is kept of an episode of a show, by the show or by others.
type episodeKeep struct {
	id     int64
	key    core.RatingKey
	byShow bool
}

// episode is the one of a show that a person means: the one at key, or with about
// that one, wherever it is, also one that is not in the list any more of which
// something is still kept. One that the show's rows do not have, because no pass has
// seen it, is looked for in list, today's stored one (nil for none). It reports the
// episode as the show's rows have it, its id in today's list (now), and what is kept of
// it, locked; ErrNotFound for one that neither knows.
func (s *Store) episode(ctx context.Context, sh showRow, list *core.EpisodeList, key core.RatingKey, about Story) (r memberRow, now string, keeps []episodeKeep, err error) {
	k := showKeep{key: key, about: about}
	e, err := s.readAbout(ctx, sh, []showKeep{k})
	if err != nil {
		return memberRow{}, "", nil, err
	}
	r, there, _ := e.find(k)
	now = r.id
	if list = sh.today(list); list != nil && (!there || sh.by != "" && sh.by != list.Order.Normalized().Source) {
		if now, r, there, err = s.unseen(ctx, sh, *list, k, r, there); err != nil {
			return memberRow{}, "", nil, err
		}
	}
	if !there {
		r = memberRow{key: key, id: about.id()}
		now = r.id
	}
	for range 2 { // once more when they are locked: a bind may have changed whom one is for
		if keeps, err = s.keptOf(ctx, sh, r, now, there); err != nil {
			return memberRow{}, "", nil, err
		}
		if len(keeps) == 0 {
			break
		}
		ids := make([]int64, len(keeps))
		for i, k := range keeps {
			ids[i] = k.id
		}
		if err := s.lockKeeps(ctx, ids); err != nil {
			return memberRow{}, "", nil, err
		}
	}
	if !there {
		if len(keeps) == 0 {
			return memberRow{}, "", nil, ErrNotFound
		}
		r.key = keeps[len(keeps)-1].key
	}
	return r, now, keeps, nil
}

// keptOf reads what is kept of the episode r of a show, in its slot, by ID: by whom
// a keep is for, and by its key as long as nobody has said whom it is for (story).
// now is the episode's id in today's list, if a pass has not written that down yet.
// What another show keeps for an episode with the same id is not of this one
// (keptFrom): one at the key of an episode that is listed is.
func (s *Store) keptOf(ctx context.Context, sh showRow, r memberRow, now string, listed bool) (keeps []episodeKeep, err error) {
	return keeps, s.each(ctx, `SELECT k.id,b.title_key,EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=k.id AND r.reason='monitor' AND r.source=?),
 EXISTS(SELECT 1 FROM keep_members m WHERE m.show_id=? AND m.title_key=b.title_key)
 FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id WHERE k.scope='title' AND k.slot=? AND (b.story IN (?,?) AND b.story<>'' OR b.title_key=? AND b.story='') ORDER BY k.id`, func(rows *sql.Rows) error {
		var k episodeKeep
		var member bool
		err := rows.Scan(&k.id, &k.key, &k.byShow, &member)
		if k.byShow || member || listed && k.key == r.key || !k.key.Allocated() && k.key.Parent().Parent() == sh.key {
			keeps = append(keeps, k)
		}
		return err
	}, showReason(sh.id).Source, sh.id, sh.slot, r.id, now, r.key)
}

// ownWish has a person keep an episode of a show by itself, as a press on it does,
// and takes back that it is off. keeps is what is kept of it. It reports whether
// that changed anything, and whether it was off.
func (s *Store) ownWish(ctx context.Context, tx *sql.Tx, sh showRow, r memberRow, keeps []episodeKeep, by Reason) (did, wasOff bool, err error) {
	off, err := changedRows(tx.ExecContext(ctx, `DELETE FROM keep_show_choices WHERE show_id=? AND episode=? AND choice=?`, sh.id, r.who(), choiceOff))
	if err != nil {
		return false, false, err
	}
	batch := rand.Text()
	for _, at := range keeps {
		k, err := s.Get(ctx, at.id)
		if err != nil {
			return false, false, err
		}
		reasons, err := s.Reasons(ctx, at.id)
		if err != nil {
			return false, false, err
		}
		if slices.Contains(reasons, by) {
			continue
		}
		if _, err := s.insertReason(ctx, tx, k, by, ms(s.now()), batch); err != nil {
			return false, false, err
		}
		did = true
	}
	if len(keeps) == 0 {
		k := Keep{TitleKey: r.key, Scope: ScopeTitle, Slot: sh.slot, Profile: sh.profile, story: r.about()}
		if sh.several {
			if k.Versions, err = s.versions(ctx, sh.id); err != nil {
				return false, false, err
			}
		}
		if _, err := s.add(ctx, k, by, batch); err != nil {
			return false, false, err
		}
		did = true
	}
	return did || off > 0, off > 0, nil
}

// unseen finds the episode that k is about in today's list as the next pass will
// have it, and who it is there, now. r is the same one as the show's rows have it, by
// whose name the pass goes on with what was said and kept of it (renamed), if they do:
// was, if it was found there already.
func (s *Store) unseen(ctx context.Context, sh showRow, list core.EpisodeList, k showKeep, was memberRow, found bool) (now string, r memberRow, there bool, err error) {
	stored, choices := map[core.RatingKey]memberRow{}, map[string]saying{}
	if err := errors.Join(s.readMembers(ctx, stored, sh.id, ``), s.readChoices(ctx, choices, sh.id, ``)); err != nil {
		return "", r, false, err
	}
	t := sh.with(list, stored, choices)
	if found {
		return cmp.Or(t.renamed[was.who()], was.id), was, true, nil
	}
	r, there, _ = t.find(k)
	now = r.id
	for _, was := range stored { // it can have been at another key
		if there && t.renamed[was.who()] == now && now != "" {
			return now, was, there, nil
		}
	}
	return now, r, there, nil
}

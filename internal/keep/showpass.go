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
	"github.com/braedonsaunders/ether/internal/store"
)

// A kept show has a policy, its reasons and a time to look at it (look_at).
// ReconcileShow compares what the show wants with what is kept for it, changes
// the difference a page at a time, and moves the time only after the last
// page. A press, an edit, a stop, a restart and an air date all go through it,
// and a pass that stopped anywhere is made again from the start: it finds a
// smaller difference.
//
// What a show wants is worked out anew on every pass (Monitored). What was
// held leaves only by a person: by the episode's own off, at once, by the end
// of the show, or when a narrowing edit takes away what the policy before it
// wanted of today's episodes. That policy is in narrowed until a pass has finished.
// Without today's episodes a pass changes nothing but what a stop asks for.
//
// Every page locks the show first and goes on only while its revision is the
// one the pass read: every edit, press and stop raises it. looks counts the
// times somebody asked for a look, so one asked for during a pass is not lost,
// and the lists written.
const showPassStep = 34

// ShowStep is the version of Keep's schema a server has to know before shows
// are looked at beside it: one that does not lists their episodes one by one,
// and ends a show without them. One that does not know a season's job closes it,
// what a season has tried is lost on it. One that does not know how a season's job
// ends without room (EndNoRoom) counts that as a try, one that does not know what a
// title is offered from the feeds (titleFedStep) searches for it, and one that does not
// know lists goes on with a show that has left them.
const ShowStep = listStep

func init() {
	// keep_members is the catalogue's list as the last pass saw it, kept or not.
	// dated: airs_at is the episode's own time, not one that later episodes set.
	// out: it is out, whatever airs_at says (Member.Out). external_id is who it
	// is at the provider that numbers the show, order_by, or for a row that waits
	// for its season in a new order, at the one before (writeList).
	//
	// keep_show_choices is what people said of single episodes, by who they are
	// (memberRow.who). keep_reasons.policy is what a reason of a show wants of it
	// (showwish.go), and empty for any other.
	store.Register("keep", showPassStep, `
ALTER TABLE keep_titles ADD COLUMN look_at BIGINT;
ALTER TABLE keep_titles ADD COLUMN looks INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_titles ADD COLUMN narrowed TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_titles ADD COLUMN order_by TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_reasons ADD COLUMN policy TEXT NOT NULL DEFAULT '';
CREATE INDEX keep_titles_look ON keep_titles(look_at,id) WHERE look_at IS NOT NULL;
CREATE TABLE keep_members(
 show_id INTEGER NOT NULL REFERENCES keep_titles(id) ON DELETE CASCADE,
 title_key INTEGER NOT NULL,
 external_id TEXT NOT NULL DEFAULT '',
 season INTEGER NOT NULL,
 episode INTEGER NOT NULL,
 airs_at INTEGER NOT NULL DEFAULT 0,
 dated INTEGER NOT NULL DEFAULT 0,
 out INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(show_id,title_key)
);
CREATE INDEX keep_members_id ON keep_members(show_id,external_id);
CREATE TABLE keep_show_choices(
 show_id INTEGER NOT NULL REFERENCES keep_titles(id) ON DELETE CASCADE,
 episode TEXT NOT NULL,
 choice TEXT NOT NULL,
 PRIMARY KEY(show_id,episode)
);
`)
}

const (
	// showPage is the most episodes a page keeps or lets go, membersPage the
	// most rows one statement names.
	showPage    = 64
	membersPage = 256
	// showLookEvery is the longest a show is not looked at. ShowUpdates tells of
	// what it had the catalogue load, and nothing of any other change there.
	showLookEvery = 24 * time.Hour
	// ShowRetry is when a show is looked at again that could not be read or
	// written.
	ShowRetry = 10 * time.Minute
)

// anew is stored in the place of a policy that was narrowed when a show is
// kept again that nobody kept any more: whatever the new policy does not want
// goes, as if the end of the show had been seen to before.
const anew = `"stopped"`

// showRow is a kept show as a pass read it.
type showRow struct {
	id       int64
	key      core.RatingKey
	slot     string
	profile  string
	revision int64
	looks    int64
	by       core.MetadataSourceID // whose ids its rows have; empty before the first list
	policy   ShowPolicy
	narrowed *Policy // the policy before the first narrowing no pass has finished
	anew     bool    // or it was kept again after its end
	kept     bool    // somebody keeps it
	// left: nothing wants it, only lists keep it that did (ReasonLeft). It wants
	// nothing (episodes): it keeps what is held, and nothing takes that away.
	left bool
	// The versions it is kept in beside its profile's, and whether that one is none of
	// them (versions.go). Its episodes have the same. Only a pass reads them.
	further []Version
	none    bool
	several bool // it is not kept in its profile's version alone
	gone    bool // there is no such show any more, only its episodes
}

// wants is the policy the show goes by now, and what people said of single
// episodes: both are over for one that has left its lists.
func (sh showRow) wants(choices map[string]saying) (Policy, map[string]saying) {
	if sh.left {
		return Policy{}, nil
	}
	return sh.policy.Policy, choices
}

// showKeep is an episode's keep that has the show as a reason.
type showKeep struct {
	id      int64
	key     core.RatingKey
	profile string
	about   Story // the episode it is kept for
	marked  bool  // its copy is for another number: its work is for what its key is now (Store.About)
	listed  bool  // somebody else keeps it too
	held    bool  // it has or had a copy, in any version
	working bool  // a job is active, for any version
	further []Version
	none    bool // it does not stand for its profile's version
	chosen  bool // a person chose its versions, read only if some episode lacks one
}

// foreignTo is whether what is kept at a key has the id of another provider than the one
// that numbers the show, so that it is still to be told who it is there. TMDB's specials
// that are shown beside the list keep theirs.
func foreignTo(list *core.EpisodeList) func(key core.RatingKey, about Story) bool {
	by, beside := list.Order.Normalized().Source, map[core.RatingKey]bool{}
	for _, e := range list.Episodes {
		beside[e.Key] = e.Beside
	}
	return func(key core.RatingKey, about Story) bool {
		return about.Known() && about.By != by && !(about.By == core.MetadataTMDB && beside[key])
	}
}

// follows reports whether an episode is kept in the show's versions.
func (k showKeep) follows(sh showRow) bool {
	return k.none == sh.none && (k.none || k.profile == sh.profile) && sameVersions(k.further, sh.further)
}

// lacks reports whether an episode that somebody else keeps too has to get versions of the
// show. The show takes none from it, and changes no profile of it.
func (k showKeep) lacks(sh showRow) bool {
	return !k.chosen && (k.none && !sh.none || slices.ContainsFunc(sh.further, func(v Version) bool { return !hasVersion(k.further, v.ID) }))
}

// showPlan is what a pass has to change.
type showPlan struct {
	by        core.MetadataSourceID // whose ids the list has
	rows      []memberRow           // of the list that are new or not as they were
	drops     []core.RatingKey      // members that have left
	renamed   map[string]string     // who an episode is from now on
	said      map[string]saying     // the choices of those, by who they were
	attach    []memberRow           // to be kept for the show, in key order
	end       []int64               // the show is no reason any more
	endUnheld []int64               // nor for these, if there still never was a copy
	profile   []int64               // to get the show's versions, with their profiles
	give      []int64               // to get those of them that they lack
	next      time.Time             // the next episode wanted airs
}

// lists reports whether the show's list has to be written.
func (p showPlan) lists(sh showRow) bool {
	return p.by != "" && p.by != sh.by || len(p.rows)+len(p.drops)+len(p.said) > 0
}

// renumbers reports whether some number is another episode's now.
func (p showPlan) renumbers(sh showRow, stored map[core.RatingKey]memberRow) bool {
	return sh.by != "" && p.by != sh.by || slices.ContainsFunc(p.rows, func(r memberRow) bool {
		was, there := stored[r.key]
		return there && (was.id != "" && r.id != was.id || r.season != was.season || r.episode != was.episode)
	})
}

// planShow is the one rule for what a show keeps and lets go. Without a list
// (the catalogue has none of the show, or has another one there) only a stop
// changes anything: everything else is asked of today's episodes.
//
// Each keep is judged by the episode it is about, and each episode of the list
// by whether some keep is about it, one by one: a keep that cannot follow its
// episode yet holds up only the one whose place it has.
//
// What has or had a copy ends here only for a certain reason: the show was
// stopped, or a narrowing took away what it is certainly about (find). In any
// other case it stays as it is. An off has ended it when it was said
// (chooseEpisode); one that is only written down says no more than that the
// episode is not wanted.
func planShow(sh showRow, list *core.EpisodeList, stored map[core.RatingKey]memberRow, choices map[string]saying, keeps []showKeep, now time.Time) showPlan {
	var p showPlan
	if !sh.kept {
		for _, k := range keeps {
			p.end = append(p.end, k.id)
		}
		return p
	}
	if list == nil {
		return p
	}
	e := sh.with(*list, stored, choices)
	p.by, p.renamed, p.said = e.by, e.renamed, e.said
	for _, key := range slices.Sorted(maps.Keys(e.rows)) {
		if r := e.rows[key]; r != stored[key] {
			p.rows = append(p.rows, r)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(stored)) {
		if _, there := e.rows[key]; !there {
			p.drops = append(p.drops, key)
		}
	}
	policy, _ := sh.wants(nil)
	// taken are the places of keeps that stay, kept those of the episodes the
	// keeps are about.
	taken, kept := map[core.RatingKey]bool{}, map[core.RatingKey]bool{}
	for _, k := range keeps {
		k = e.told(k)
		r, there, certain := e.find(k)
		if there {
			kept[e.places[r.who()].key] = true
		}
		stays := true
		switch {
		case there && e.wants(policy, r):
			if !k.listed && !k.follows(sh) {
				p.profile = append(p.profile, k.id)
			} else if k.listed && k.lacks(sh) {
				p.give = append(p.give, k.id)
			}
		case sh.anew, !sh.left && certain && sh.narrowed != nil && e.wants(*sh.narrowed, r):
			p.end = append(p.end, k.id)
			stays = false
		case !k.held && (there || e.all || k.about.By == p.by):
			p.endUnheld = append(p.endUnheld, k.id)
			stays = false
		}
		taken[k.key] = taken[k.key] || stays || k.listed
	}
	for _, key := range slices.Sorted(maps.Keys(e.members)) {
		r := e.members[key]
		if e.places[r.who()].key != key || !e.wants(policy, r) || kept[key] || taken[key] {
			continue
		}
		if (Member{AirsAt: fromMS(r.airsAt), Out: r.out}).Aired(now) {
			p.attach = append(p.attach, r)
		} else {
			p.next = earliest(p.next, fromMS(r.airsAt))
		}
	}
	return p
}

// showToday is a show with today's list. What was said and is kept of it is told by
// the ids that its episodes have in that list, whether a pass wrote them down or not.
type showToday struct {
	*showEpisodes
	rows    map[core.RatingKey]memberRow // also those of the order the show had before
	all     bool                         // the list is all there
	renamed map[string]string            // who an episode is from now on, by who it was
	said    map[string]saying            // what was said of these, by who they were
}

func (sh showRow) with(list core.EpisodeList, stored map[core.RatingKey]memberRow, choices map[string]saying) showToday {
	by := list.Order.Normalized().Source
	out := showToday{said: map[string]saying{}}
	out.rows, out.all = today(stored, sh.by, list)
	out.renamed = renamed(sh.by, by, stored, out.rows, list.Same)
	choices = maps.Clone(choices)
	for _, from := range slices.Sorted(maps.Keys(out.renamed)) {
		if was, to := choices[from], out.renamed[from]; was.choice != "" {
			// The last word is the one that holds, by whichever id it was said.
			if now := choices[to]; now.choice == "" || was.at > now.at {
				choices[to] = was
			}
			out.said[from] = choices[to]
			delete(choices, from)
		}
	}
	_, choices = sh.wants(choices)
	out.showEpisodes = newShowEpisodes(by, out.rows, choices)
	return out
}

// told is a keep of the show with the id that its episode has today.
func (t showToday) told(k showKeep) showKeep {
	if now := parseStory(t.renamed[k.about.id()], ""); now.Known() {
		k.about = now
	}
	return k
}

// today is the list as members, of a show whose rows were numbered by was, and
// whether it is all there, so that what it does not have is nowhere.
//
// An episode that is not in it stays one while its season is not known to be all
// there. The numbers of another order say nothing of the seasons here: a row of
// one stays, for whoever is still to be told who it is now (renamed), until all
// the seasons are there.
func today(stored map[core.RatingKey]memberRow, was core.MetadataSourceID, list core.EpisodeList) (out map[core.RatingKey]memberRow, all bool) {
	by := list.Order.Normalized().Source
	airs, _ := members(list)
	out = make(map[core.RatingKey]memberRow, len(airs))
	for i, m := range airs {
		e := list.Episodes[i]
		own := earliest(e.AirDate, e.PlayableAt)
		r := memberRow{key: e.Key, id: listedID(e, list.Order),
			season: e.Season, episode: e.Episode, airsAt: ms(m.AirsAt), dated: !own.IsZero() && own.Equal(m.AirsAt), out: m.Out}
		if before := stored[e.Key]; r.id == "" && !before.former(by) {
			r.id = before.id // the provider's id is missing for now
		}
		out[e.Key] = r
	}
	whole, listed := map[int]bool{}, map[string]bool{}
	all = core.AllThere(list.Listed, list.Seasons)
	for _, s := range list.Seasons {
		whole[s.Season] = s.Whole
	}
	for _, r := range out {
		listed[r.id] = r.id != ""
	}
	for key, r := range stored {
		if _, there := out[key]; there || listed[r.id] {
			continue
		}
		var gone bool
		switch {
		case r.former(by):
			gone = all && r.season > 0
		case was != by && !r.beside(by): // it has no id, and its number is of the other order
			gone = true
		default:
			// Of the specials nothing is said when no season 0 is listed.
			known := false
			if gone, known = whole[r.season]; !known {
				gone = list.Listed && r.season > 0
			}
		}
		if !gone {
			out[key] = r
		}
	}
	return out, all
}

// listedID is who a listed episode is at the provider that numbers the show.
func listedID(e core.ListedEpisode, order core.EpisodeOrder) string {
	return StoryOf(&core.Title{Type: core.TypeEpisode, Beside: e.Beside, IDs: e.IDs, EpisodeOrder: order}).id()
}

// findShow is readShow for the show with a key, the zero value if there is none.
func (s *Store) findShow(ctx context.Context, key core.RatingKey) (showRow, error) {
	if ok, err := s.applied(ctx, "keep", showPassStep); err != nil || !ok {
		return showRow{}, err
	}
	k, err := s.Find(ctx, key, ScopeShow, AutoSlot)
	if errors.Is(err, ErrNotFound) {
		return showRow{}, nil
	}
	if err != nil {
		return showRow{}, err
	}
	return s.readShow(ctx, k.ID)
}

var (
	showColumnsSQL = `SELECT id,title_key,slot,profile,revision,looks,order_by,monitor,narrowed,created_at,has_version=0,has_version=0 OR EXISTS(SELECT 1 FROM keep_titles vs WHERE vs.version_of=keep_titles.id),EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=keep_titles.id),EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=keep_titles.id AND reason<>'` + ReasonLeft + `') FROM keep_titles`
	showSQL        = showColumnsSQL + ` WHERE scope='show' AND id=?`
)

// readShow reads a show; one that is not there is gone.
func (s *Store) readShow(ctx context.Context, id int64) (showRow, error) {
	sh, err := scanShow(s.db.QueryRowContext(ctx, showSQL, id))
	if errors.Is(err, sql.ErrNoRows) {
		return showRow{id: id, gone: true}, nil
	}
	if err != nil {
		return showRow{}, fmt.Errorf("keep: show %d: %w", id, err)
	}
	return sh, nil
}

// scanShow scans showColumnsSQL.
func scanShow(row interface{ Scan(...any) error }) (sh showRow, err error) {
	var monitor, narrowed string
	var created int64
	var wished bool
	err = row.Scan(&sh.id, &sh.key, &sh.slot, &sh.profile, &sh.revision, &sh.looks, &sh.by, &monitor, &narrowed, &created, &sh.none, &sh.several, &sh.kept, &wished)
	if err == nil {
		err = json.Unmarshal([]byte(monitor), &sh.policy)
	}
	if sh.anew = narrowed == anew; err == nil && narrowed != "" && !sh.anew {
		var before ShowPolicy
		err = json.Unmarshal([]byte(narrowed), &before)
		sh.narrowed = &before.Policy
	}
	if err != nil {
		return showRow{}, err
	}
	// Without a time every dated episode would be new.
	if sh.policy.Future && sh.policy.Since.IsZero() {
		sh.policy.Since = fromMS(created)
	}
	sh.left = sh.kept && !wished
	return sh, nil
}

// everHeldSQL is whether a binding b has or had a copy.
const everHeldSQL = `(b.hold_id IS NOT NULL OR b.ever_held=1)`

// missesSQL is whether the title of a binding b misses a copy that its show gets by
// itself: it never had one, or has lost it and is to get another release, with
// nothing under way for it (keep_losses.due).
const missesSQL = `(NOT ` + everHeldSQL + ` OR EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.ended IS NULL AND l.due IS NOT NULL AND l.why='` + lossAnother + `'))`

var keepsSQL = `SELECT k.id,k.title_key,k.profile,k.has_version=0,` + titleListedSQL("k.id") + `,` + titleHeldSQL("k.id") + `,
 COALESCE((SELECT b.story FROM keep_bindings b WHERE b.keep_id=k.id AND b.title_key=k.title_key),''),
 EXISTS(SELECT 1 FROM keep_bindings b WHERE b.keep_id=k.id AND b.title_key=k.title_key AND ` + currentRenumbered + `),
 EXISTS(SELECT 1 FROM keep_jobs j WHERE j.keep_id IN (` + rowsSQL("k.id") + `) AND j.status IN ('queued','running','waiting'))
 FROM keep_titles k WHERE `

var showKeepsSQL = keepsSQL + `k.id IN (` + showEpisodesSQL + `) ORDER BY k.id`

func (s *Store) readShowKeeps(ctx context.Context, show int64) (out []showKeep, err error) {
	return s.showKeeps(ctx, showKeepsSQL, showReason(show).Source)
}

func (s *Store) showKeeps(ctx context.Context, query string, args ...any) (out []showKeep, err error) {
	err = s.each(ctx, query, func(rows *sql.Rows) error {
		var k showKeep
		var story string
		err := rows.Scan(&k.id, &k.key, &k.profile, &k.none, &k.listed, &k.held, &story, &k.marked, &k.working)
		k.about = parseStory(story, "")
		out = append(out, k)
		return err
	}, args...)
	return out, err
}

// ShowEpisodes reads what the catalogue has stored of a show's episodes.
type ShowEpisodes func(context.Context, core.RatingKey) (core.EpisodeList, error)

// ReconcileShow makes one pass over show id, or a part of one: at most pages
// pages that change something, of which it used some. While done is false the
// show stays due and it has to be called again. A show that is gone has its
// episodes let go. Its caller leads (AsLeader). A show that was edited in
// between is ErrStale, and due. Any other failure, of the catalogue or of a
// write, puts the show off (ShowRetry), so that it holds up nothing: then done
// is true beside the error. It is false if not even that could be written.
func (s *Store) ReconcileShow(ctx context.Context, id int64, episodes ShowEpisodes, pages int) (used int, done bool, err error) {
	return s.reconcile(ctx, id, episodes, nil, pages)
}

// comparison compares what is kept of a show with the catalogue (Follower.follow).
type comparison func(ctx context.Context, show core.RatingKey) (followed, error)

func (s *Store) reconcile(ctx context.Context, id int64, episodes ShowEpisodes, compare comparison, pages int) (used int, done bool, err error) {
	sh := showRow{looks: math.MaxInt64} // whatever they are, if it cannot be read
	used, done, err = s.reconcileShow(ctx, id, &sh, episodes, compare, pages)
	if err == nil || errors.Is(err, ErrStale) || ctx.Err() != nil {
		return used, done, err
	}
	var n int64
	later := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		n, err = changedRows(tx.ExecContext(ctx, `UPDATE keep_titles SET look_at=? WHERE scope='show' AND id=? AND looks<=?`, ms(at.Add(ShowRetry)), id, sh.looks))
		return err
	})
	// Without a row it is a lost show, or one that is due again already.
	return used, later == nil && n > 0, errors.Join(err, later)
}

// toCompare reports whether something of a show can be about another episode by now: its
// list is of another order, or what is kept of it (rows, whoever keeps them) has the id of
// another provider, or is marked. What was said of an episode by such an id is a reason
// too, but one nobody can tell stays for good: only when the list has changed. Where nobody
// ever chose another order none is.
func (sh showRow) toCompare(list *core.EpisodeList, stored map[core.RatingKey]memberRow, choices map[string]saying, rows []keptRow) bool {
	by, foreign := list.Order.Normalized().Source, foreignTo(list)
	if sh.by != by || slices.ContainsFunc(rows, func(r keptRow) bool { return r.seen > 0 || foreign(r.key, r.story) }) {
		return true
	}
	today, _ := today(stored, sh.by, *list)
	if maps.Equal(today, stored) {
		return false
	}
	known := map[string]bool{}
	for _, r := range today {
		known[r.who()] = !r.former(by)
	}
	for who := range choices {
		if about := parseStory(who, ""); about.Known() && about.By != by && !known[who] {
			return true
		}
	}
	return false
}

// differs reports whether a show's list, read after the comparison, is of another order
// than was compared, or has an episode that something was said of where the comparison did
// not find it: what was said would not be heard then. The catalogue was written in between.
// It does not last: both are read from the same rows, and the list leaves some of them out.
func (c followed) differs(list *core.EpisodeList, choices map[string]saying) bool {
	if by := list.Order.Normalized().Source; c.layout.By != by {
		return c.layout.By != ""
	}
	said := map[int64]bool{}
	for _, e := range c.layout.Same {
		who := cmp.Or(Story{By: e.By, ID: e.ID}.id(), keyed(e.Was))
		said[e.Is] = said[e.Is] || choices[who].choice != ""
	}
	return slices.ContainsFunc(list.Episodes, func(e core.ListedEpisode) bool {
		at := parseStory(listedID(e, list.Order), "")
		return at.Known() && at.By == c.layout.By && said[at.ID] && c.layout.Episodes[e.Key].ID != at.ID
	})
}

func (s *Store) reconcileShow(ctx context.Context, id int64, read *showRow, episodes ShowEpisodes, compare comparison, pages int) (used int, done bool, err error) {
	var sh showRow
	var stored map[core.RatingKey]memberRow
	var choices map[string]saying
	var keeps []showKeep
	var rows []keptRow
	var now time.Time
	var list *core.EpisodeList
	var last followed
	differs := false
	for asked := 0; ; asked++ {
		stored, choices, list = map[core.RatingKey]memberRow{}, map[string]saying{}, nil
		if err := s.snapshot(ctx, func(st *Store) (err error) {
			if sh, err = st.readShow(ctx, id); err != nil {
				return err
			}
			if err := errors.Join(st.readMembers(ctx, stored, id, ``), st.readChoices(ctx, choices, id, ``)); err != nil {
				return err
			}
			if keeps, err = st.readShowKeeps(ctx, id); err != nil {
				return err
			}
			if err := st.readVersions(ctx, &sh, keeps); err != nil {
				return err
			}
			if asked == 0 && compare != nil && sh.kept {
				if rows, err = st.rowsOf(ctx, sh.key, Layout{}); err != nil {
					return err
				}
			}
			now, err = st.DatabaseTime(ctx)
			return err
		}); err != nil {
			return 0, false, err
		}
		*read = sh
		if !sh.kept {
			break
		}
		l, err := episodes(ctx, sh.key)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return 0, false, err
		}
		if err == nil {
			list = sh.today(&l)
		}
		if asked > 0 {
			differs = list != nil && last.differs(list, choices)
			l.Same = append(l.Same, last.layout.proven()...)
			if !differs || asked == 2 {
				break
			}
		} else if compare == nil || err != nil || l.Show != sh.key || !sh.toCompare(&l, stored, choices, rows) {
			break
		}
		if last, err = compare(ctx, sh.key); err != nil {
			return 0, false, err
		}
		// And all is read again. If the two differ it is compared once more, not without end.
	}
	if (last.open || differs) && sh.kept {
		// Nobody knows yet who an episode is in this order. All stays as it is: what the
		// pass would do by the new list could be to that one. As nothing is written, the
		// next look compares again.
		return 0, true, s.showTx(ctx, sh, func(st *Store) error {
			at := now.Add(cmp.Or(last.wait, showLookEvery))
			if differs {
				at = now.Add(ShowRetry)
			}
			return changed(st.db.ExecContext(ctx, `UPDATE keep_titles SET look_at=? WHERE id=? AND looks=?`, ms(at), sh.id, sh.looks))
		})
	}
	p := planShow(sh, list, stored, choices, keeps, now)
	// A page reports whether it changed anything: only then it is progress.
	run := func(change func(*Store) (bool, error)) error {
		did := false
		err := s.showTx(ctx, sh, func(st *Store) (err error) {
			did, err = change(st)
			return err
		})
		if err == nil && did {
			used++
		}
		return err
	}
	var work []func() error
	page := func(change func(*Store) (bool, error)) {
		work = append(work, func() error { return run(change) })
	}
	for part := range slices.Chunk(p.end, showPage) {
		page(func(st *Store) (bool, error) { return true, st.letGo(ctx, sh, part, false) })
	}
	for part := range slices.Chunk(p.endUnheld, showPage) {
		page(func(st *Store) (bool, error) { return true, st.letGo(ctx, sh, part, true) })
	}
	again := !sh.none && slices.ContainsFunc(keeps, func(k showKeep) bool { return k.none }) // some first versions stand again
	for _, of := range []struct {
		keeps []int64
		give  func(*Store, context.Context, showRow, []int64) error
	}{{p.profile, (*Store).takeProfile}, {p.give, (*Store).giveLacking}} {
		for part := range slices.Chunk(of.keeps, showPage) {
			work = append(work, func() (err error) {
				var removals map[accountItem]removal
				if again {
					if removals, err = s.lookForRemovals(ctx, part); err != nil {
						return err
					}
				}
				return run(func(st *Store) (bool, error) {
					st.removals = removals
					return true, of.give(st, ctx, sh, part)
				})
			})
		}
	}
	for part := range slices.Chunk(p.attach, showPage) {
		page(func(st *Store) (bool, error) { return st.keepForShow(ctx, sh, part) })
	}
	if p.lists(sh) {
		if err := run(func(st *Store) (bool, error) {
			if err := st.writeList(ctx, sh, p); err != nil || !p.renumbers(sh, stored) {
				return true, err
			}
			return true, st.startOver(ctx, sh.key, now, false, nil)
		}); err != nil {
			return used, false, err
		}
		sh.looks++ // as writeList did: a look somebody asked for is one more
		read.looks = sh.looks
	}
	for _, change := range work {
		if used == pages {
			return used, false, nil
		}
		if err := change(); err != nil {
			return used, false, err
		}
	}
	// By what was just written: a job nobody wants ends also if it is parked
	// for good and would never ask.
	var working []int64
	for _, k := range keeps {
		if sh.kept && list != nil && k.working && !k.listed {
			working = append(working, k.id)
		}
	}
	working, err = s.allRows(ctx, working)
	if err != nil {
		return used, false, err
	}
	idle, err := s.unwanted(ctx, working)
	if err != nil {
		return used, false, err
	}
	for part := range slices.Chunk(idle, showPage) {
		if used == pages {
			return used, false, nil
		}
		if err := run(func(st *Store) (bool, error) { return st.endWork(ctx, part) }); err != nil {
			return used, false, err
		}
	}
	if sh.gone {
		return used, true, nil
	}
	if err := s.showTx(ctx, sh, func(st *Store) error {
		if !sh.kept {
			return st.endShow(ctx, sh)
		}
		at := now.Add(showLookEvery)
		if !p.next.IsZero() && p.next.Before(at) {
			at = p.next
		}
		if last.wait > 0 {
			at = earliest(at, now.Add(last.wait))
		}
		st.touchShow(sh.id)
		// A rank follows a press on the show, but not one that comes beside the start
		// of an episode's job.
		if _, err := st.rerank(ctx, `keep_id IN (`+showRowsSQL+`)`, showReason(sh.id).Source); err != nil {
			return err
		}
		over := `narrowed='',`
		if list == nil {
			over = `` // what an edit takes away is still to be seen to
		}
		if err := changed(st.db.ExecContext(ctx, `UPDATE keep_titles SET `+over+`look_at=? WHERE id=? AND looks=?`, ms(at), sh.id, sh.looks)); err != nil {
			return err
		}
		return st.askMissing(ctx, sh, now)
	}); err != nil {
		return used, false, err
	}
	return used, true, nil
}

// showTx runs one page: with the show locked, if it is as the pass read it.
func (s *Store) showTx(ctx context.Context, sh showRow, change func(*Store) error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		if !sh.gone {
			var revision int64
			var profile string // a rename does not count as a revision (MoveProfiles)
			err := tx.QueryRowContext(ctx, `SELECT revision,profile FROM keep_titles WHERE id=?`+store.ForUpdate(store.DialectOf(s.pool)), sh.id).Scan(&revision, &profile)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (revision != sh.revision || profile != sh.profile) {
				return ErrStale
			}
			if err == nil && len(sh.further) > 0 {
				var now []Version
				if now, err = s.WithTx(tx).furtherVersions(ctx, sh.id); err == nil && !sameVersions(now, sh.further) {
					return ErrStale
				}
			}
			if err != nil {
				return err
			}
		}
		return change(s.WithTx(tx))
	})
}

// endShow deletes a show nobody keeps, once no episode has it as a reason.
func (s *Store) endShow(ctx context.Context, sh showRow) error {
	if err := changed(s.db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=? AND looks=? AND NOT EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=keep_titles.id)
 AND NOT EXISTS(`+showEpisodesSQL+`)`, sh.id, sh.looks, showReason(sh.id).Source)); err != nil {
		return err
	}
	return s.evidence(ctx, s.db, EvidenceKeep(sh.id))
}

// showReason is the reason a show is for its episodes.
func showReason(id int64) Reason { return Reason{Reason: ReasonMonitor, Source: fmt.Sprint(id)} }

// values is the placeholders of rows with so many columns.
func values(rows, columns int) string {
	return strings.TrimSuffix(strings.Repeat(`(`+marks(columns)+`),`, rows), ",")
}

// lockKeeps locks the films and episodes a page changes, in their order (locks.go).
func (s *Store) lockKeeps(ctx context.Context, ids []int64) error {
	if store.DialectOf(s.pool) != store.Postgres || len(ids) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `SELECT id FROM keep_titles WHERE id IN (`+marks(len(ids))+`)`+rowOrder+` FOR UPDATE`, anys(ids)...)
	return err
}

// readIDs reads a column of keep IDs.
func (s *Store) readIDs(ctx context.Context, query string, args ...any) (ids []int64, err error) {
	err = s.each(ctx, query, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, args...)
	return ids, err
}

// keepForShow keeps episodes for the show: one that somebody keeps already
// gets the show as another reason and stays as it is, any other a keep in
// the show's versions, no copy and no job. Those that exist are locked by ID
// before new ones are made, in key order. One that a person keeps in the
// middle of this is left to the next pass, which then follows at once. A key
// under which another episode is kept, and an episode of the show that is kept
// under another key, are left alone: Follower brings them to where they are
// now. It reports whether it changed anything.
func (s *Store) keepForShow(ctx context.Context, sh showRow, episodes []memberRow) (bool, error) {
	keys, who, stories := make([]core.RatingKey, len(episodes)), map[core.RatingKey]Story{}, make([]Story, len(episodes))
	for i, r := range episodes {
		keys[i], who[r.key], stories[i] = r.key, r.about(), r.about()
	}
	type keep struct {
		id    int64
		key   core.RatingKey
		first bool // it is kept in the version of its profile
	}
	var all, made []keep
	into := func(out *[]keep) func(*sql.Rows) error {
		return func(rows *sql.Rows) error {
			var k keep
			err := rows.Scan(&k.id, &k.key, &k.first)
			*out = append(*out, k)
			return err
		}
	}
	if err := s.each(ctx, `SELECT id,title_key,has_version FROM keep_titles WHERE scope='title' AND slot=? AND title_key IN (`+marks(len(keys))+`) ORDER BY id`+store.ForUpdate(store.DialectOf(s.pool)), into(&all), append([]any{sh.slot}, anys(keys)...)...); err != nil {
		return false, err
	}
	away := map[core.RatingKey]bool{}
	if err := s.each(ctx, `SELECT b.title_key,b.story`+ofBindingsSQL+` AND b.title_key IN (`+marks(len(keys))+`)`, func(rows *sql.Rows) error {
		var key core.RatingKey
		var id string
		err := rows.Scan(&key, &id)
		away[key] = parseStory(id, "").Other(who[key])
		return err
	}, append([]any{sh.slot}, anys(keys)...)...); err != nil {
		return false, err
	}
	under, err := s.keptUnder(ctx, sh, stories)
	if err != nil {
		return false, err
	}
	for _, key := range keys {
		away[key] = away[key] || slices.ContainsFunc(under[who[key]], func(at core.RatingKey) bool { return at != key })
	}
	keys = slices.DeleteFunc(keys, func(key core.RatingKey) bool { return away[key] })
	all = slices.DeleteFunc(all, func(k keep) bool { return away[k.key] })
	if len(keys) == 0 {
		return false, nil
	}
	var evidence []string
	there, lack := map[core.RatingKey]bool{}, false
	for _, k := range all {
		there[k.key], lack = true, lack || sh.several || !k.first
		evidence = append(evidence, EvidenceKeep(k.id)) // its entry of the Ready record gets a show
	}
	now := ms(s.now())
	var args []any
	for _, key := range keys {
		if !there[key] {
			args = append(args, key, ScopeTitle, sh.slot, sh.profile, now, now)
		}
	}
	if len(args) > 0 {
		if err := s.each(ctx, `INSERT INTO keep_titles(title_key,scope,slot,profile,created_at,updated_at) VALUES `+values(len(args)/6, 6)+`
 ON CONFLICT(title_key,scope,slot) DO NOTHING RETURNING id,title_key,has_version`, into(&made), args...); err != nil {
			return false, err
		}
	}
	if len(made) > 0 {
		args = args[:0]
		for _, k := range made {
			args = append(args, k.id, k.key, who[k.key].id())
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key,story) VALUES `+values(len(made), 3), args...); err != nil {
			return false, err
		}
		if versions, err := s.versions(ctx, sh.id); err != nil {
			return false, err
		} else if !justFirst(versions) {
			ids := make([]int64, len(made))
			for i, k := range made {
				ids[i] = k.id
			}
			if _, err := s.setVersions(ctx, ids, versions); err != nil {
				return false, err
			}
		}
	}
	// Those that somebody keeps already get the versions they lack in the next pass (lacks).
	if all = append(all, made...); len(all) < len(keys) || lack {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_titles SET looks=looks+1 WHERE id=?`, sh.id); err != nil || len(all) == 0 {
			return err == nil, err
		}
	}
	r := showReason(sh.id)
	args = args[:0]
	events := make([]HistoryEvent, 0, len(all))
	for _, k := range all {
		args = append(args, k.id, r.Reason, r.Source, now)
		events = append(events, HistoryEvent{Title: k.key, Event: EventKept, Detail: HistoryDetail{Reason: r.Reason}})
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES `+values(len(all), 4)+` ON CONFLICT DO NOTHING`, args...); err != nil {
		return false, err
	}
	if err := s.recordNow(ctx, events...); err != nil {
		return false, err
	}
	if len(there) > 0 { // those made now have no job
		ids := make([]int64, len(all))
		for i, k := range all {
			ids[i] = k.id
		}
		ids, err := s.allRows(ctx, ids)
		if err != nil {
			return false, err
		}
		if _, err := s.rerank(ctx, `keep_id IN (`+marks(len(ids))+`)`, anys(ids)...); err != nil {
			return false, err
		}
	}
	if len(evidence) == 0 {
		return true, nil // an empty keep makes nothing Ready
	}
	s.tellList()
	return true, s.evidence(ctx, s.db, evidence...)
}

// letGo takes the show from the reasons of keeps; those it leaves without one
// end, in all their versions. With unheld, one that got a copy meanwhile, in any of
// them, stays as it is.
func (s *Store) letGo(ctx context.Context, sh showRow, ids []int64, unheld bool) error {
	if err := s.lockKeeps(ctx, ids); err != nil {
		return err
	}
	without := func(ids, of []int64) []int64 {
		return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return slices.Contains(of, id) })
	}
	if unheld {
		held, err := s.titlesHeld(ctx, ids)
		if err != nil {
			return err
		}
		if ids = without(ids, held); len(ids) == 0 {
			return nil
		}
	}
	r, in := showReason(sh.id), ` IN (`+marks(len(ids))+`)`
	if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_reasons WHERE reason=? AND source=? AND keep_id`+in, append([]any{r.Reason, r.Source}, anys(ids)...)...); err != nil {
		return err
	}
	stay, err := s.readIDs(ctx, `SELECT DISTINCT keep_id FROM keep_reasons WHERE keep_id`+in, anys(ids)...)
	if err != nil {
		return err
	}
	s.tellList() // also of one that ends: its warning goes with it
	if len(stay) > 0 {
		// Of all of them at once, in ID order, before the two parts change theirs.
		all, err := s.allRows(ctx, ids)
		if err != nil {
			return err
		}
		if err := s.lockKeeps(ctx, all[len(ids):]); err != nil {
			return err
		}
		if _, err := s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE keep_id IN (`+marks(len(all))+`)`, anys(all)...); err != nil {
			return err
		}
		if all, err = s.allRows(ctx, stay); err != nil {
			return err
		}
		if _, err := s.rerank(ctx, `keep_id IN (`+marks(len(all))+`)`, anys(all)...); err != nil {
			return err
		}
		if err := s.recordStopped(ctx, stay, r, false); err != nil {
			return err
		}
	}
	if ids = without(ids, stay); len(ids) > 0 {
		if unheld {
			if err := s.tellPicksOf(ctx, sh, ids); err != nil {
				return err
			}
		}
		if err := s.endKeeps(ctx, ids, r); err != nil {
			return err
		}
	}
	return s.evidence(ctx, s.db, EvidenceShow(sh.id))
}

// tellPicksOf tells of the marked ones of titles that a show lets go of which release a
// person had picked for them, in any version: the show's history has it, for the title is
// not there any more.
func (s *Store) tellPicksOf(ctx context.Context, sh showRow, titles []int64) error {
	rows, err := s.allRows(ctx, titles)
	if err != nil {
		return err
	}
	var events []HistoryEvent
	if err := s.each(ctx, `SELECT b.title_key,b.keep_id,j.resume_release FROM keep_bindings b JOIN keep_jobs j ON j.keep_id=b.keep_id AND j.title_key=b.title_key WHERE b.keep_id IN (`+marks(len(rows))+`) AND `+currentRenumbered+`
 AND j.id=(SELECT MAX(o.id) FROM keep_jobs o WHERE o.keep_id=b.keep_id AND o.title_key=b.title_key) AND j.reason='`+ReasonPicked+`' AND j.status='cancelled' AND j.outcome='`+string(needRenumbered)+`' ORDER BY b.keep_id`, func(rows *sql.Rows) error {
		e, err := endedPickEvent(rows)
		e.Title = sh.key // and the version of the row (HistoryEvent.Version)
		events = append(events, e)
		return err
	}, anys(rows)...); err != nil {
		return err
	}
	return s.recordNow(ctx, events...)
}

// titlesHeld are those of titles that have or had a copy, in any version.
func (s *Store) titlesHeld(ctx context.Context, titles []int64) ([]int64, error) {
	return s.readIDs(ctx, `SELECT k.id FROM keep_titles k WHERE k.id IN (`+marks(len(titles))+`) AND `+titleHeldSQL("k.id"), anys(titles)...)
}

// endWork cancels the active jobs of keeps only a show has. One that runs or is
// due ends by itself (wanted); one that is parked for good never would.
func (s *Store) endWork(ctx context.Context, ids []int64) (bool, error) {
	if err := s.lockKeeps(ctx, ids); err != nil {
		return false, err
	}
	jobs, err := s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE keep_id IN (`+marks(len(ids))+`) AND status IN ('queued','running','waiting') AND NOT `+listedSQL("keep_jobs.keep_id"), anys(ids)...)
	if err != nil {
		return false, err
	}
	if _, err := s.byIDs(ctx, cancelActive+` WHERE id`, jobs); err != nil {
		return false, err
	}
	return len(jobs) > 0, s.refreshJobs(ctx, jobs)
}

// takeProfile gives the keeps only the show has its versions, with their profiles, as an
// edit of each would (Update).
func (s *Store) takeProfile(ctx context.Context, sh showRow, ids []int64) error {
	if err := s.lockKeeps(ctx, ids); err != nil {
		return err
	}
	// One a person has taken up meanwhile stays as it is, its job too.
	given, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE id IN (`+marks(len(ids))+`) AND NOT `+titleListedSQL("keep_titles.id")+` ORDER BY id`, anys(ids)...)
	if err != nil || len(given) == 0 {
		return err
	}
	if ok, err := s.applied(ctx, "keep", versionIndexStep); err != nil {
		return err
	} else if !ok { // there is only the one
		if err := s.giveProfile(ctx, given, sh.profile); err != nil {
			return err
		}
	} else if versions, err := s.versions(ctx, sh.id); err != nil {
		return err
	} else if _, err := s.setVersions(ctx, given, versions); err != nil {
		return err
	}
	return s.evidence(ctx, s.db, EvidenceShow(sh.id))
}

// giveLacking gives episodes that somebody else keeps too the versions of the show that they
// lack. One whose versions somebody chose meanwhile stays as it is.
func (s *Store) giveLacking(ctx context.Context, sh showRow, ids []int64) error {
	if err := s.lockKeeps(ctx, ids); err != nil {
		return err
	}
	given, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE id IN (`+marks(len(ids))+`) AND versions_set=0 AND `+titleListedSQL("keep_titles.id")+` ORDER BY id`, anys(ids)...)
	if err != nil || len(given) == 0 {
		return err
	}
	of, err := s.versions(ctx, sh.id)
	if err != nil {
		return err
	}
	if _, err := s.changeVersions(ctx, given, func(now []Version) []Version {
		for _, v := range of {
			if hasVersion(now, v.ID) {
				continue
			} else if v.ID == AutoSlot {
				v.Profile = "" // its own
			}
			now = append(now, v)
		}
		return now
	}); err != nil {
		return err
	}
	return s.evidence(ctx, s.db, EvidenceShow(sh.id))
}

// LookAt has a kept show looked at as soon as may be: something changed that
// its pass goes by. For a show nobody keeps it does nothing.
func (s *Store) LookAt(ctx context.Context, show core.RatingKey) error {
	return s.lookAt(ctx, ` AND title_key=?`, show)
}

// LookAtShows makes all kept shows due, as when a library gets another order.
func (s *Store) LookAtShows(ctx context.Context) error {
	return s.lookAt(ctx, ` AND look_at IS NOT NULL`)
}

func (s *Store) lookAt(ctx context.Context, where string, args ...any) error {
	asked := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		if ok, err := st.applied(ctx, "keep", showPassStep); err != nil || !ok {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		n, err := changedRows(tx.ExecContext(ctx, `UPDATE keep_titles SET looks=looks+1,look_at=? WHERE scope='show' AND version_of IS NULL`+where, append([]any{ms(at)}, args...)...))
		if asked = err == nil && n > 0; !asked {
			return err
		}
		return s.notify(ctx, tx)
	})
	if asked && err == nil {
		s.wake(ctx)
	}
	return err
}

const (
	dueShowsSQL = `SELECT id FROM keep_titles WHERE look_at IS NOT NULL AND look_at<=? ORDER BY look_at,id`
	nextLookSQL = `SELECT look_at FROM keep_titles WHERE look_at IS NOT NULL ORDER BY look_at LIMIT 1`
)

// DueShows are up to n kept shows whose time to be looked at has come, the
// longest due first.
func (s *Store) DueShows(ctx context.Context, n int) ([]int64, error) {
	if ok, err := s.applied(ctx, "keep", everHeldStep, showReasonsStep, showPassStep); err != nil || !ok {
		return nil, err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	return s.readIDs(ctx, dueShowsSQL+limit(n), ms(at))
}

// NextShowLook is when the first kept show is to be looked at; zero for none.
func (s *Store) NextShowLook(ctx context.Context) (time.Time, error) {
	if ok, err := s.applied(ctx, "keep", everHeldStep, showReasonsStep, showPassStep); err != nil || !ok {
		return time.Time{}, err
	}
	var at int64
	err := s.db.QueryRowContext(ctx, nextLookSQL).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return time.UnixMilli(max(at, 1)), err
}

// LostShows are the shows that episodes are kept for and that are gone: a
// server of an older version ends a show without them.
func (s *Store) LostShows(ctx context.Context) ([]int64, error) {
	if ok, err := s.applied(ctx, "keep", everHeldStep, showReasonsStep, showPassStep); err != nil || !ok {
		return nil, err
	}
	lost := map[int64]bool{}
	if err := s.each(ctx, `SELECT DISTINCT source FROM keep_reasons WHERE reason='monitor'`, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		if id := ShowOf([]Reason{{ReasonMonitor, source}}); id != 0 {
			lost[id] = true
		}
		return err
	}); err != nil {
		return nil, err
	}
	for part := range slices.Chunk(slices.Sorted(maps.Keys(lost)), 256) {
		there, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE scope='show' AND id IN (`+marks(len(part))+`)`, anys(part)...)
		if err != nil {
			return nil, err
		}
		for _, id := range there {
			delete(lost, id)
		}
	}
	return slices.Sorted(maps.Keys(lost)), nil
}

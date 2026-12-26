package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// A kept episode follows its story, not its key. When a provider gives a
// show's episodes other numbers, Follower moves the kept rows to where their
// episodes are now: each by an id that is there once. Nothing is ever deleted
// or put together. A row that is not right where it is, and cannot go, is
// marked, with a copy or without: it waits for the owner, and Play does not take
// its copy, until a later look finds it right or the owner searches for it anew. Its
// work ends, also a release that a person picked: the warning names that (endedPick),
// and the history has it.
func init() {
	// story is the episode the row is kept for (Story.id), story_number the
	// number that goes with it (Story.number). While the row's binding revision
	// is in renumbered_revision, renumbered_at says how the row was last seen:
	// above zero it is marked, since then; below zero it was not right at the
	// first look, then, and a second one marks it. renumbered_by is the title
	// in its way, if there is one.
	//
	// The index finds an episode that is still kept under its former number. It
	// is written with a new keep and when a row gets another episode, not when
	// a row moves or a copy of the same episode is bound.
	store.Register("keep", 30, `
ALTER TABLE keep_bindings ADD COLUMN story TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN story_number TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN renumbered_revision BIGINT;
ALTER TABLE keep_bindings ADD COLUMN renumbered_at BIGINT;
ALTER TABLE keep_bindings ADD COLUMN renumbered_by BIGINT;
CREATE INDEX keep_bindings_story ON keep_bindings(story) WHERE story<>'';
`)
}

// ErrRenumbered refuses a request for a key whose kept title is another
// episode's: its show's numbers changed, and Follower has not settled it yet.
var ErrRenumbered = errors.New("keep: the title was renumbered")

const renumberStep = 30

// needRenumbered is job_need for a title whose episode was renumbered, so that
// its copy is not the right one there.
const needRenumbered JobOutcome = "renumbered"

// currentRenumbered selects, on keep_bindings b, such a title.
const currentRenumbered = `b.renumbered_revision=b.revision AND b.renumbered_at>0`

// seenSQL is when a comparison found, on keep_bindings b, that the title is not the episode
// at its key: below 0 the first time, above 0 once it is marked, 0 if none did.
const seenSQL = `CASE WHEN b.renumbered_revision=b.revision THEN COALESCE(b.renumbered_at,0) ELSE 0 END`

// unsettledSQL is whether a title of a binding b is marked, or waits for its second look.
const unsettledSQL = seenSQL + `<>0`

const storiesSQL = `SELECT b.keep_id,b.title_key,b.story,b.story_number,CASE WHEN ` + currentRenumbered + ` THEN b.renumbered_at ELSE 0 END,CASE WHEN ` + currentRenumbered + ` THEN COALESCE(b.renumbered_by,0) ELSE 0 END FROM keep_bindings b`

type storyNote struct {
	story        Story
	renumberedAt time.Time // zero unless it waits for the owner since
	blockedBy    core.RatingKey
}

// storyNotes reads what keep/30 adds to the bindings where (on keep_bindings
// b, with args) selects; none before it.
func (s *Store) storyNotes(ctx context.Context, where string, args ...any) (map[[2]int64]storyNote, error) {
	out := map[[2]int64]storyNote{}
	if ok, err := s.applied(ctx, "keep", renumberStep); err != nil || !ok {
		return out, err
	}
	return out, s.each(ctx, storiesSQL+where, func(rows *sql.Rows) error {
		var k [2]int64
		var id, number string
		var at int64
		var note storyNote
		err := rows.Scan(&k[0], &k[1], &id, &number, &at, &note.blockedBy)
		if note.story = parseStory(id, number); at != 0 {
			note.renumberedAt = time.UnixMilli(at)
		}
		out[k] = note
		return err
	}, args...)
}

// SecondLook is how long after the first look a row still not right is
// marked. A provider's change is written in parts, and what is missing now
// can be there soon.
const SecondLook = time.Hour

// openMost is how long after the first look nobody has to know who an episode of
// another provider's order is. Then its row is marked, whatever is not loaded.
const openMost = 24 * time.Hour

// openFor is how long after its first look a row is open at most that is kept for the
// episode of, in a show that by numbers now.
func openFor(of Story, by core.MetadataSourceID) time.Duration {
	if of.Known() && of.By != by {
		return openMost
	}
	return SecondLook
}

// moveChunk bounds the rows of one statement.
const moveChunk = 200

// Catalogue is what Follower asks about episodes: only what is stored, never a
// provider.
type Catalogue struct {
	// Stories are the catalogued episodes among keys; any other key is left
	// out.
	Stories func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]CatalogueStory, error)
	// Show is all the catalogue has of a show, in one read.
	Show func(ctx context.Context, show core.RatingKey) (Layout, error)
	// Load asks for the rest of a show's order to be loaded, which can cost requests, and
	// for a look at it after that. It does not wait. May be nil.
	Load func(show core.RatingKey)
}

type CatalogueStory struct {
	Show core.RatingKey
	Story
}

// Layout is a show as the catalogue has it.
type Layout struct {
	By       core.MetadataSourceID // who numbers it; empty for a show it does not have
	Episodes map[core.RatingKey]Story
	// Whole says for each season whether it has at least as many episodes as
	// it is said to have.
	Whole map[int]bool
	// All: all regular seasons are there (core.AllThere).
	All bool
	// Keyed: the season in an episode's key is its season.
	Keyed bool
	// Same are the episodes of other providers' orders that are some of these.
	Same []core.SameEpisode
}

// whole reports whether the season is whole that has the episode of a row, or would.
// Where nobody can say which one would, all regular ones have to be. That goes for an
// episode of another provider's order too (foreign).
//
// The specials count for one of them alone. Where two providers' are shown together
// nobody counts them, so one that is gone is never known to be.
func (l Layout) whole(r keptRow) bool {
	own := !r.story.Known() || r.story.By == l.By
	at, there := l.Episodes[r.key]
	switch {
	case own && there:
		return l.Whole[at.Season]
	case own && l.Keyed && !r.key.Allocated():
		return l.Whole[r.key.Season()]
	case r.special() && !l.Whole[0]:
		return false
	}
	return l.All
}

// special reports whether a row is known to be for a special: by the number its file
// was chosen by, or without one by its key.
func (r keptRow) special() bool {
	if r.story.Season != 0 || r.story.Episode != 0 {
		return r.story.Season == 0
	}
	return !r.key.Allocated() && r.key.Season() == 0
}

// foreign reports whether a row still has the id of another provider's order, and is
// none that is shown beside this one.
func (l Layout) foreign(key core.RatingKey, story Story) bool {
	same, _ := l.Episodes[key].Same(story)
	return story.Known() && story.By != l.By && !same
}

// place is where an episode is, and how often the show has it.
type place struct {
	key   core.RatingKey
	times int
}

// places finds a show's episodes by who they are (Story.id), here and, as far as that
// is proven, in the orders of other providers.
func (l Layout) places() map[string]place {
	out := make(map[string]place, len(l.Episodes)+len(l.Same))
	for key, s := range l.Episodes {
		if s.Known() {
			out[s.id()] = place{key, out[s.id()].times + 1}
		}
	}
	for _, e := range l.proven() {
		if e.ID != 0 && e.By != l.By {
			who := Story{By: e.By, ID: e.ID}.id()
			out[who] = place{e.Key, out[who].times + 1}
		}
	}
	return out
}

// proven are the episodes of other orders whose own is at its key here (Story.is).
func (l Layout) proven() []core.SameEpisode {
	return slices.DeleteFunc(slices.Clone(l.Same), func(e core.SameEpisode) bool { return !l.Episodes[e.Key].is(e) })
}

// Follower has the kept episodes follow their episodes.
type Follower struct {
	Store     *Store
	Catalogue Catalogue
	// Moved, if set, hears that rows have another number or episode now, by which blocks
	// can name them.
	Moved func()
	// Daily: Check is part of the day's one walk, and not of one that is made again for
	// what is not settled. Only that has an order loaded for a row that is marked: who it
	// is can be in what is still to come, but nobody waits for it.
	Daily  bool
	loads  bool // what is not loaded is asked for
	passes bool // the show's pass goes on after it, and writes the show's list
}

// followed is what a comparison of a show came to.
type followed struct {
	wait time.Duration // when to look again; 0 for never
	// open: a row has the id of another provider's order, and is neither proven to be an
	// episode of this one nor marked yet.
	open   bool
	layout Layout // that it went by
}

// ReconcileShow is Store.ReconcileShow, which has what is kept of the show compared
// first where that can be about another episode by now. Follower alone gives a kept
// episode another id, and the pass goes by what it left; it waits while a row is open.
func (f Follower) ReconcileShow(ctx context.Context, id int64, episodes ShowEpisodes, pages int) (used int, done bool, err error) {
	f.passes = true
	return f.Store.reconcile(ctx, id, episodes, f.follow, pages)
}

func (f Follower) apply(ctx context.Context, steps []step, clock time.Time) error {
	err := f.Store.apply(ctx, steps, clock)
	if err == nil && f.Moved != nil && slices.ContainsFunc(steps, func(m step) bool { return m.to != m.key || m.now != m.story }) {
		f.Moved()
	}
	return err
}

// RetrySoon is how soon a row held by a running job, or one that changed
// while it was looked at, is looked at again.
const RetrySoon = time.Minute

// keptRow is a kept title as Follower read it.
type keptRow struct {
	keep, hold, revision int64
	title                int64 // the first row of its title
	key                  core.RatingKey
	slot                 string
	story                Story
	seen                 int64          // renumbered_at, for this revision
	by                   core.RatingKey // renumbered_by
}

// step is what becomes of a row, which still has to be as it was read.
type step struct {
	keptRow
	to      core.RatingKey
	now     Story
	at      int64 // renumbered_at from now on
	by      core.RatingKey
	marks   bool           // a second look may mark it: its season is whole
	running bool           // its job runs: nothing happens to it yet
	waits   bool           // it, or one in its way, cannot leave yet
	root    core.RatingKey // the first one that keeps it from going
	forgets bool           // the copy that it remembers (forgetCopies)
}

// stays is the step of a row nothing happens to.
func (r keptRow) stays() step { return step{keptRow: r, to: r.key, now: r.story, at: r.seen, by: r.by} }

// marked reports that m sets the mark.
func (m step) marked() bool { return m.at > 0 && m.seen <= 0 }

// found reports that m takes the mark off a title that has no copy.
func (m step) found() bool { return m.at == 0 && m.seen > 0 && m.hold == 0 }

// renames reports that the row gets another provider's id for the episode it is about.
func (m step) renames() bool {
	return m.story.Known() && m.now.Known() && m.now.By != m.story.By
}

// touches reports that m changes what a job has at hand: the key, the mark or the id.
func (m step) touches() bool { return m.loud() || m.renames() }

// loud reports that readers and jobs have to hear of m.
func (m step) loud() bool { return m.to != m.key || m.at > 0 != (m.seen > 0) }

func (m step) changes() bool {
	return m.loud() || m.now != m.story || m.at != m.seen || m.by != m.keptRow.by
}

const keptColumns = `b.keep_id,b.title_key,COALESCE(b.hold_id,0),b.revision,b.story,b.story_number,
CASE WHEN b.renumbered_revision=b.revision THEN COALESCE(b.renumbered_at,0) ELSE 0 END,CASE WHEN b.renumbered_revision=b.revision THEN COALESCE(b.renumbered_by,0) ELSE 0 END`

// The keep is looked up a row at a time: joined, PostgreSQL may read all of
// keep_titles for one page.
var keptRowsSQL = `SELECT ` + keptColumns + `,
(SELECT k.scope FROM keep_titles k WHERE k.id=b.keep_id),(SELECT k.slot FROM keep_titles k WHERE k.id=b.keep_id),` + titleSQL("b.keep_id") + ` FROM keep_bindings b WHERE `

func (r *keptRow) scan(rows *sql.Rows, more ...any) error {
	var id, number string
	err := rows.Scan(append([]any{&r.keep, &r.key, &r.hold, &r.revision, &id, &number, &r.seen, &r.by}, more...)...)
	r.story = parseStory(id, number)
	return err
}

// keptRows reads kept titles, those only a show keeps as well.
func (s *Store) keptRows(ctx context.Context, where string, args ...any) (out []keptRow, err error) {
	return out, s.each(ctx, keptRowsSQL+where+` ORDER BY b.title_key,b.keep_id`, func(rows *sql.Rows) error {
		var r keptRow
		var scope Scope
		err := r.scan(rows, &scope, &r.slot, &r.title)
		if scope == ScopeTitle {
			out = append(out, r)
		}
		return err
	}, args...)
}

// inChunks calls fn with ids in ascending order, once each, a chunk at a time.
func inChunks[T ~int64](ids []T, fn func(in string, args []any) error) error {
	for part := range slices.Chunk(slices.Compact(slices.Sorted(slices.Values(ids))), moveChunk) {
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = int64(id)
		}
		if err := fn(` IN (`+marks(len(part))+`)`, args); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) rowsAt(ctx context.Context, keys []core.RatingKey) (out []keptRow, err error) {
	return out, inChunks(keys, func(in string, args []any) error {
		rows, err := s.keptRows(ctx, `b.title_key`+in, args...)
		out = append(out, rows...)
		return err
	})
}

// sooner is the shorter of two waits; 0 is none.
func sooner(a, b time.Duration) time.Duration {
	if a == 0 || b != 0 && b < a {
		return b
	}
	return a
}

// StoryPage is how many bindings one step of the check reads.
const StoryPage = 256

// storyEndSQL is the title a step of the check ends with.
const storyEndSQL = `SELECT title_key FROM keep_bindings WHERE title_key>? ORDER BY title_key LIMIT 1 OFFSET ?`

// Check is one step of the walk over everything kept, in key order, for keys
// after one (0 starts it). It returns the key to go on after, more false at
// the end, and wait, when a row wants another look; 0 if none does.
func (f Follower) Check(ctx context.Context, after core.RatingKey) (next core.RatingKey, more bool, wait time.Duration, err error) {
	f.loads = f.Catalogue.Load != nil
	s := f.Store
	if ok, err := s.applied(ctx, "keep", renumberStep); err != nil || !ok {
		return after, false, 0, err
	}
	where, args := `b.title_key>?`, []any{after}
	switch err := s.db.QueryRowContext(ctx, storyEndSQL, after, StoryPage-1).Scan(&next); {
	case err == nil:
		more = true
		where, args = where+` AND b.title_key<=?`, append(args, next)
	case !errors.Is(err, sql.ErrNoRows):
		return after, false, 0, err
	}
	rows, err := s.keptRows(ctx, where, args...)
	if err != nil {
		return after, false, 0, err
	}
	stories, err := f.stories(ctx, rows)
	if err != nil {
		return after, false, 0, err
	}
	wait, err = f.compare(ctx, rows, stories)
	return next, more, wait, err
}

// Keeps reports whether an episode of a show is kept, by whomever.
func (s *Store) Keeps(ctx context.Context, show core.RatingKey) (bool, error) {
	if ok, err := s.applied(ctx, "keep", renumberStep); err != nil || !ok {
		return false, err
	}
	rows, err := s.rowsOf(ctx, show, Layout{})
	return len(rows) > 0, err
}

// Look compares the kept titles at keys, and with one that is another episode
// all of its show, at once. A show among keys is compared itself: its order changed.
func (f Follower) Look(ctx context.Context, keys []core.RatingKey) (wait time.Duration, err error) {
	if ok, err := f.Store.applied(ctx, "keep", renumberStep); err != nil || !ok {
		return 0, err
	}
	rows, err := f.Store.rowsAt(ctx, keys)
	if err != nil {
		return RetrySoon, err
	}
	stories, err := f.stories(ctx, rows)
	if err != nil {
		return RetrySoon, err
	}
	wait, err = f.compare(ctx, rows, stories)
	for _, key := range keys {
		if key.Kind() == core.KindShow {
			c, e := f.follow(ctx, key)
			wait, err = sooner(wait, c.wait), errors.Join(err, e)
		}
	}
	return wait, err
}

// compare gives a row that does not know its episode, as every one from
// before keep/30, the one at its key, and looks at the whole show of a row
// that differs from the catalogue. Where another version of its title knows the episode
// it is that one: the key can be another's by now.
func (f Follower) compare(ctx context.Context, rows []keptRow, stories map[core.RatingKey]CatalogueStory) (wait time.Duration, err error) {
	var learned []step
	var differ, given []core.RatingKey
	titles := map[int64][]storyRow{} // a page has all rows of a key, and so of a title
	for _, r := range rows {
		titles[r.title] = append(titles[r.title], storyRow{keep: r.keep, title: r.title, story: r.story, seen: r.seen})
	}
	for _, r := range rows {
		at, there := stories[r.key]
		switch same, told := at.Same(r.story); {
		case !r.story.Known():
			is := at.Story
			of := titleStory(titles[r.title])
			if same, _ := of.Same(is); of.Known() && !same {
				is = of // also where another provider numbers the show now, as in tellStories
			}
			m := r.learns(is)
			m.forgets = r.hold == 0 && len(titles[r.title]) > 1 && r.story.loses(is, Story{})
			if m.changes() {
				learned = append(learned, m)
			}
		case told && same && r.seen == 0:
		case showOf(r.key, at, there) != 0:
			differ = append(differ, showOf(r.key, at, there))
		default:
			given = append(given, r.key)
		}
	}
	shows, err := f.Store.givenTo(ctx, given)
	if err != nil {
		wait = RetrySoon
	}
	differ = slices.AppendSeq(differ, maps.Values(shows))
	if len(learned) > 0 {
		clock, e := f.Store.DatabaseTime(ctx)
		if e == nil {
			e = f.apply(ctx, learned, clock)
		}
		if e != nil {
			wait, err = RetrySoon, errors.Join(err, e)
		}
	}
	slices.Sort(differ)
	for _, show := range slices.Compact(differ) {
		c, e := f.follow(ctx, show)
		wait, err = sooner(wait, c.wait), errors.Join(err, e)
	}
	return wait, err
}

func (f Follower) stories(ctx context.Context, rows []keptRow) (map[core.RatingKey]CatalogueStory, error) {
	keys := make([]core.RatingKey, 0, len(rows))
	for _, r := range rows {
		if r.key.Kind() == core.KindEpisode {
			keys = append(keys, r.key)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return f.Catalogue.Stories(ctx, slices.Compact(slices.Sorted(slices.Values(keys))))
}

// showOf is the show of an episode's key; 0 for a key the catalogue does not
// have and that does not say it (givenTo).
func showOf(key core.RatingKey, at CatalogueStory, there bool) core.RatingKey {
	if there && at.Show != 0 {
		return at.Show
	}
	return key.Parent().Parent()
}

// givenTo are the shows of episodes whose keys were given out, also of one that the
// catalogue does not have any more: who got the key stays written down.
func (s *Store) givenTo(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.RatingKey, error) {
	keys = slices.DeleteFunc(slices.Clone(keys), func(key core.RatingKey) bool { return !key.Allocated() })
	out := map[core.RatingKey]core.RatingKey{}
	return out, inChunks(keys, func(in string, args []any) error {
		return s.each(ctx, `SELECT key,show_key FROM catalog_allocated_child WHERE show_key<>0 AND key`+in, func(rows *sql.Rows) error {
			var key, show core.RatingKey
			err := rows.Scan(&key, &show)
			out[key] = show
			return err
		}, args...)
	})
}

// rowsOf reads what is kept of a show: under the keys it has or had, those that were
// given out for it, and those of its numbers.
func (s *Store) rowsOf(ctx context.Context, show core.RatingKey, l Layout) ([]keptRow, error) {
	var own []core.RatingKey
	for key := range l.Episodes {
		if key.Allocated() {
			own = append(own, key)
		}
	}
	if err := s.each(ctx, `SELECT key FROM catalog_allocated_child WHERE show_key=? AND kind=?`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		own = append(own, key)
		return err
	}, show, core.KindEpisode); err != nil {
		return nil, err
	}
	rows, err := s.rowsAt(ctx, own)
	if err != nil || show.Allocated() {
		return rows, err
	}
	numbered, err := s.keptRows(ctx, `b.title_key BETWEEN ? AND ?`, int64(core.EpisodeKey(show.TMDB(), 0, 0)), int64(core.EpisodeKey(show.TMDB(), 999, 9999)))
	return append(rows, numbered...), err
}

// follow brings the kept rows of a show to where their episodes are.
//
// Each move is proven by itself, so what cannot leave holds up only what
// would take its place. All that go go in one transaction.
//
// While the list of a kept show is still the one of the order before, nobody goes: a row
// is found in it by its place (showEpisodes.works). They go in the show's pass, right
// before that writes the new list, which it does once no row is open.
func (f Follower) follow(ctx context.Context, show core.RatingKey) (c followed, err error) {
	c = followed{wait: RetrySoon, open: true} // for each error
	s := f.Store
	l, err := f.Catalogue.Show(ctx, show)
	if err != nil {
		return c, err
	}
	rows, err := s.rowsOf(ctx, show, l)
	if err != nil {
		return c, err
	}
	busy := map[int64]bool{}
	if err := s.each(ctx, busySQL, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		busy[id] = true
		return err
	}); err != nil {
		return c, err
	}
	clock, err := s.DatabaseTime(ctx) // the second look can be another node's
	if err != nil {
		return c, err
	}
	now, places, steps := ms(clock), l.places(), make([]step, len(rows))
	if f.loads && !l.All && slices.ContainsFunc(rows, func(r keptRow) bool {
		return (r.seen <= 0 || f.Daily) && r.story.Known() && r.story.By != l.By && places[r.story.id()].times == 0
	}) {
		f.Catalogue.Load(show) // who these are in the new order, all of it tells
	}
	for i, r := range rows {
		steps[i] = r.judge(l, places, now)
		steps[i].running = busy[r.keep]
	}
	if err := s.stayForWork(ctx, steps); err != nil {
		return c, err
	}
	arrange(steps, now)
	wait, open := time.Duration(0), false
	for _, m := range steps {
		unknown := l.By != "" && m.at <= 0 && l.foreign(m.to, m.now)
		open = open || unknown
		if m.waits {
			wait = sooner(wait, RetrySoon)
		} else if left := now0(m.at, now, SecondLook); m.at < 0 && left > 0 {
			wait = sooner(wait, time.Duration(left)*time.Millisecond)
		} else if unknown {
			wait = sooner(wait, max(time.Duration(now0(m.at, now, openFor(m.now, l.By)))*time.Millisecond, RetrySoon))
		}
	}
	held := false
	if goes := func(m step) bool { return m.to != m.key }; (open || !f.passes) && slices.ContainsFunc(steps, goes) {
		sh, err := s.findShow(ctx, show)
		if err != nil {
			return c, err
		}
		if held = sh.kept && sh.by != "" && sh.by != l.By; held {
			for i, m := range steps {
				if goes(m) {
					steps[i].remain()
				}
			}
		}
	}
	steps = slices.DeleteFunc(steps, func(m step) bool { return !m.changes() })
	if err := f.apply(ctx, steps, clock); errors.Is(err, ErrStale) { // changed since it was read
		return c, nil
	} else if err != nil {
		return c, err
	}
	c = followed{wait, open, l}
	if held && !f.passes || slices.ContainsFunc(steps, func(m step) bool { return m.touches() || m.at != m.seen }) {
		// Some have made room for others the show wants, or one is not right
		// that the show may let go of: before a second look marks any.
		return c, s.LookAt(ctx, show)
	}
	return c, nil
}

// busySQL reads the running jobs, of which there are few, from an index that
// has only those.
const busySQL = `SELECT keep_id FROM keep_jobs WHERE status='running' AND lease_until>0`

// stayForWork keeps the marked rows with a job where they are, with the others of their
// titles. The job is the owner's, for the episode at the key now, and would go along to
// another one's.
// Once it has ended the next comparison decides.
func (s *Store) stayForWork(ctx context.Context, steps []step) error {
	titles, works := map[int64]int64{}, map[int64]bool{}
	var keeps []int64
	for _, m := range steps {
		if m.leavesWork() {
			titles[m.keep], keeps = m.title, append(keeps, m.keep)
		}
	}
	err := inChunks(keeps, func(in string, args []any) error {
		return s.each(ctx, workingSQL+in, func(rows *sql.Rows) error {
			var keep int64
			err := rows.Scan(&keep)
			works[titles[keep]] = true
			return err
		}, args...)
	})
	for i, m := range steps {
		if works[m.title] {
			steps[i] = m.stays()
		}
	}
	return err
}

// leavesWork reports that m must not go while its title has a job.
func (m step) leavesWork() bool { return m.seen > 0 && m.to != m.key }

// now0 is how many milliseconds of a time are left since the first look.
func now0(at, now int64, most time.Duration) int64 { return most.Milliseconds() - (now + at) }

// learns is the step of a row that never knew its episode: it is the one at
// its key, unless its copy was chosen by another number.
func (r keptRow) learns(at Story) step {
	m := r.stays()
	m.now = r.story.told(r.hold != 0, at, Story{})
	return m
}

// judge is the one rule for what a row and its show say.
//
// A row goes where its id is, if it is there once. It is marked if its key is
// another episode, or none, at a second look, as a provider's change is written
// in parts; also if its id is there twice, and nobody can say where it goes. A
// row without a copy as well: nothing is searched for it, and only the owner can
// say what it is for now. What cannot be told changes nothing.
//
// After the order of its show changed, a row whose episode is proven to be one of the
// new order gets the id that has there. The number its file was chosen by stays. One that
// nobody can prove to be any is marked as well, at the latest a day after the first look:
// that says no more than that, and the mark goes with the first proof.
func (r keptRow) judge(l Layout, places map[string]place, now int64) step {
	m := r.stays()
	if !r.story.Known() || l.By == "" {
		return m
	}
	at, there := l.Episodes[r.key]
	foreign := l.foreign(r.key, r.story)
	m.marks = l.whole(r) || foreign && r.seen < 0 && now0(r.seen, now, openFor(r.story, l.By)) <= 0
	found := places[r.story.id()]
	switch same, _ := at.Same(r.story); {
	case same:
		m.at, m.by = 0, 0
	case found.times == 1:
		m.to, m.at, m.by = found.key, 0, 0
		if r.story.By != l.By {
			m.now.By, m.now.ID = l.Episodes[found.key].By, l.Episodes[found.key].ID
		}
	default:
		m.by = 0
		if m.at = max(r.seen, 0); r.story.Other(at) || !there && m.marks || foreign {
			m.late(now)
		}
	}
	return m
}

// late notes the row's first look, or marks it at the second. One that may
// not be marked keeps the time: an hour later the owner's Search may take the
// key for what it is now.
func (m *step) late(now int64) {
	switch {
	case m.seen > 0:
		m.at = m.seen
	case m.seen < 0 && now0(m.seen, now, SecondLook) <= 0 && m.marks:
		m.at = now
	default:
		m.at = cmp.Or(m.seen, -now)
	}
}

// seat is where only one kept title can be.
type seat struct {
	key  core.RatingKey
	slot string
}

// arrange decides which titles go to their new place: each with all its rows (versions.go),
// or it stays with all. Nobody goes to where one stays, also not at the end of a chain, and
// in a ring all go. Everyone sets out, and whoever finds a seat kept by one that stays, stays
// too, until there is none. What has no place is marked, by the first one in the way; what
// only waits for a job is not, and neither is who would follow it.
//
// Where the rows of a title are for two episodes, as after a search anew beside a copy of
// the one before, those that would go are marked: only the owner can say what the title is
// for now.
func arrange(steps []step, now int64) {
	at, of := make(map[seat]int, len(steps)), map[int64][]int{}
	var titles []int64
	for i, m := range steps {
		at[seat{m.key, m.slot}] = i
		if of[m.title] == nil {
			titles = append(titles, m.title)
		}
		of[m.title] = append(of[m.title], i)
	}
	stays := map[int64]bool{}
	stay := func(title int64, do func(*step)) {
		stays[title] = true
		for _, i := range of[title] {
			do(&steps[i])
		}
	}
	wait := func(m *step) { m.remain(); m.waits = true }
	for _, title := range titles {
		rows, first := of[title], steps[of[title][0]]
		switch {
		case slices.ContainsFunc(rows, func(i int) bool { return steps[i].running && steps[i].touches() }):
			stay(title, wait)
		case slices.ContainsFunc(rows, func(i int) bool { return steps[i].to != first.to }):
			stay(title, func(m *step) {
				if m.to != m.key {
					m.remain()
					m.late(now)
				}
			})
		case first.to == first.key:
			stays[title] = true
		}
	}

	// Of two that want one seat the first in this order has it. Who sits there now comes
	// before those who want it, and so does all that has to go first: in a ring that is
	// the one that closes it, for otherwise nobody could go.
	var order []int64
	seen := map[int64]bool{}
	var visit func(int64)
	visit = func(title int64) {
		if seen[title] || stays[title] {
			return
		}
		seen[title] = true
		for _, i := range of[title] {
			if j, met := at[seat{steps[i].to, steps[i].slot}]; met {
				visit(steps[j].title)
			}
		}
		order = append(order, title)
	}
	for _, title := range titles {
		visit(title)
	}
	for again := true; again; {
		again = false
		for _, title := range order {
			for _, i := range of[title] {
				j, met := at[seat{steps[i].to, steps[i].slot}]
				if stays[title] || !met || !stays[steps[j].title] {
					continue
				}
				if o := steps[j]; o.waits {
					stay(title, wait)
				} else {
					stay(title, func(m *step) { m.block(cmp.Or(o.root, o.key), now) })
				}
				again = true
			}
		}
		taken := map[seat]bool{}
		for _, title := range order {
			if again || stays[title] {
				continue
			}
			if again = slices.ContainsFunc(of[title], func(i int) bool { return taken[seat{steps[i].to, steps[i].slot}] }); again {
				stay(title, func(m *step) { m.block(m.to, now) })
			}
			for _, i := range of[title] {
				taken[seat{steps[i].to, steps[i].slot}] = true
			}
		}
	}
}

// remain has the row be as it was read, for now.
func (m *step) remain() { m.to, m.now, m.at, m.by = m.key, m.story, m.seen, m.keptRow.by }

// block has the row stay because of the one at by.
func (m *step) block(by core.RatingKey, now int64) {
	m.remain()
	m.root, m.by = by, by
	m.late(now)
}

// apply does steps in one transaction; ErrStale when a row is not as it was
// read. Those that move are first set aside, all of them, under keys nobody
// outside the transaction can see: then no order among them matters.
func (s *Store) apply(ctx context.Context, steps []step, clock time.Time) error {
	if len(steps) == 0 {
		return nil
	}
	slices.SortFunc(steps, func(a, b step) int { return cmp.Compare(a.keep, b.keep) })
	var moved, renamed, loud, marked, found []step
	for _, m := range steps {
		if m.to != m.key {
			moved = append(moved, m)
		}
		if m.renames() {
			renamed = append(renamed, m)
		}
		if m.loud() {
			loud = append(loud, m)
		}
		if m.marked() {
			marked = append(marked, m)
		}
		if m.found() {
			found = append(found, m)
		}
	}
	err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		if err := st.lockSteps(ctx, steps); err != nil {
			return err
		}
		exec := func(query string, args []any) error {
			_, err := tx.ExecContext(ctx, query, args...)
			return err
		}
		if err := inChunks(keepsOf(moved), func(in string, args []any) error { return exec(asideSQL+in, args) }); err != nil {
			return err
		}
		for part := range slices.Chunk(moved, moveChunk) {
			if err := exec(movedSQL(part)); err != nil {
				return err
			}
		}
		for part := range slices.Chunk(steps, moveChunk) {
			if err := exec(boundSQL(part)); err != nil {
				return err
			}
		}
		if err := st.forgetCopies(ctx, keepsOf(slices.DeleteFunc(slices.Clone(steps), func(m step) bool { return !m.forgets }))); err != nil {
			return err
		}
		for part := range slices.Chunk(moved, moveChunk) {
			if err := exec(addsSQL(part)); err != nil {
				return err
			}
		}
		for _, m := range renamed {
			if err := st.renameWritten(ctx, m); err != nil {
				return err
			}
		}
		picks, err := st.settleWork(ctx, moved, renamed, marked)
		if err != nil {
			return err
		}
		var keys []string
		for _, m := range steps {
			if m.loud() || m.now != m.story { // Play compares the episodes
				keys = append(keys, EvidenceKeep(m.keep))
			}
		}
		if err := s.evidence(ctx, tx, keys...); err != nil || len(loud) == 0 {
			return err
		}
		for _, m := range loud {
			st.touchKeep(m.keep)
		}
		if err := inChunks(keepsOf(loud), func(in string, args []any) error { return st.refreshNeeds(ctx, ` WHERE b.keep_id`+in, args...) }); err != nil {
			return err
		}
		if err := st.moveHistory(ctx, moved); err != nil {
			return err
		}
		// Once for a title, in however many versions it is kept.
		var events []HistoryEvent
		told := map[int64]bool{}
		for _, m := range loud {
			if told[m.title] {
				continue
			}
			told[m.title] = true
			e := HistoryEvent{Title: m.to, Event: EventRenumbered, Result: "followed"}
			if m.at > 0 {
				e.Result = "needs-you"
			}
			events = append(events, e)
		}
		if err := st.record(ctx, clock, append(events, picks...)...); err != nil {
			return err
		}
		// The last, for a job locks its season; in the order of those.
		slices.SortFunc(found, func(a, b step) int { return cmp.Compare(a.to, b.to) })
		if err := st.searchFound(ctx, found); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if keyTaken(err) {
		return ErrStale // somebody kept that title just now
	}
	if err == nil && len(loud)+len(renamed) > 0 {
		s.wake(ctx)
	}
	return err
}

func keepsOf(steps []step) []int64 {
	out := make([]int64, len(steps))
	for i, m := range steps {
		out[i] = m.keep
	}
	return out
}

// valuesOf is a VALUES list, one row for each step, whose columns have types.
func valuesOf[T any](steps []T, types string, row func(T) []any) (list string, args []any) {
	one := `(CAST(? AS ` + strings.ReplaceAll(types, ` `, `),CAST(? AS `) + `))`
	for _, m := range steps {
		args = append(args, row(m)...)
	}
	return `(VALUES ` + strings.TrimSuffix(strings.Repeat(one+`,`, len(steps)), `,`) + `) AS v`, args
}

const asideSQL = `UPDATE keep_titles SET title_key=-title_key WHERE id`

func movedSQL(steps []step) (string, []any) {
	list, args := valuesOf(steps, `BIGINT BIGINT`, func(m step) []any { return []any{m.keep, int64(m.to)} })
	return `UPDATE keep_titles SET title_key=v.column2 FROM ` + list + ` WHERE keep_titles.id=v.column1`, args
}

// boundSQL writes what the steps say of their rows. Their jobs and candidates
// get the key with them. A mark ends the row's work.
func boundSQL(steps []step) (string, []any) {
	list, args := valuesOf(steps, `BIGINT BIGINT TEXT TEXT BIGINT BIGINT BIGINT`, func(m step) []any {
		revision := m.revision
		if m.marked() {
			revision++
		}
		return []any{m.keep, int64(m.to), m.now.id(), m.now.number(), revision, m.at, int64(m.by)}
	})
	return `UPDATE keep_bindings SET title_key=v.column2,story=v.column3,story_number=v.column4,revision=v.column5,
renumbered_revision=CASE WHEN v.column6=0 THEN NULL ELSE v.column5 END,renumbered_at=NULLIF(v.column6,0),renumbered_by=NULLIF(v.column7,0)
FROM ` + list + ` WHERE keep_bindings.keep_id=v.column1`, args
}

// storyRow is a row of a film or an episode as far as it says whom the title is for.
type storyRow struct {
	keep, title    int64 // its first row
	key            core.RatingKey
	hold, revision int64
	story          Story
	seen           int64 // as about has it: marked if above 0
}

// titleStory is whom a title is for by all its rows.
func titleStory(rows []storyRow) Story { return titleRow(rows).story }

// titleRow is the row that says whom the title is for: the first one that knows it and is
// not marked, for a marked one has the copy of the episode before; then a marked one. If
// none knows it that row says nothing.
func titleRow(rows []storyRow) storyRow {
	first := func(r storyRow) int { return store.BoolInt(r.keep != r.title) }
	rows = slices.SortedFunc(slices.Values(rows), func(a, b storyRow) int {
		return cmp.Or(cmp.Compare(store.BoolInt(a.seen > 0), store.BoolInt(b.seen > 0)), cmp.Compare(first(a), first(b)), cmp.Compare(a.keep, b.keep))
	})
	for _, r := range rows {
		if r.story.Known() {
			return r
		}
	}
	return storyRow{}
}

func rowsOfSQL(n int) string {
	return `SELECT b.keep_id,` + titleSQL("b.keep_id") + `,b.title_key,COALESCE(b.hold_id,0),b.revision,b.story,b.story_number,` + seenSQL + ` FROM keep_bindings b
 WHERE b.keep_id IN (SELECT vu.id FROM keep_titles vk CROSS JOIN keep_titles vu WHERE vk.id IN (` + marks(n) + `) AND vu.title_key=vk.title_key AND ` + titleSQL("vu.id") + `=COALESCE(vk.version_of,vk.id)) ORDER BY b.keep_id,b.title_key`
}

// lockStories locks the bindings of all rows of the titles that keeps are rows of, in the
// order of locks.go, and reads them. Whoever has them locked waits for nothing.
func (s *Store) lockStories(ctx context.Context, keeps ...int64) ([]storyRow, error) {
	return s.readStories(ctx, store.ForUpdate(store.DialectOf(s.pool)), keeps...)
}

func (s *Store) readStories(ctx context.Context, lock string, keeps ...int64) (out []storyRow, err error) {
	if len(keeps) == 0 {
		return nil, nil
	}
	return out, s.each(ctx, rowsOfSQL(len(keeps))+lock, func(rows *sql.Rows) error {
		var r storyRow
		var id, number string
		err := rows.Scan(&r.keep, &r.title, &r.key, &r.hold, &r.revision, &id, &number, &r.seen)
		r.story = parseStory(id, number)
		out = append(out, r)
		return err
	}, anys(keeps)...)
}

// told is whom a title is for, by one of its rows; what its rows say (titleStory) if of is
// not known. was is the episode before, if the title is given up to this one.
type told struct {
	keep    int64
	of, was Story
}

// tellStories tells all rows of titles whom each is for, so that whoever asks can ask the
// first one. But a copy says what its row is of: one that has the copy of another episode
// goes on saying that, for else its file would pass for the episode that it is not. The
// comparison marks such a row. What a row takes on Story.told says.
//
// The comparison writes stories too, by its steps and with the same rules (compare), and it
// alone gives the rows of a title the id that their episode has in another order.
func (s *Store) tellStories(ctx context.Context, titles ...told) error {
	keeps := make([]int64, len(titles))
	for i, t := range titles {
		keeps[i] = t.keep
	}
	rows, err := s.lockStories(ctx, keeps...)
	if err != nil {
		return err
	}
	of, by := map[int64][]storyRow{}, map[int64]int64{}
	for _, r := range rows {
		of[r.title], by[r.keep] = append(of[r.title], r), r.title
	}
	var changed []storyRow
	var forget []int64
	for _, t := range titles {
		its := of[by[t.keep]]
		if !t.of.Known() {
			t.of = titleStory(its)
		}
		for _, r := range its {
			if r.hold == 0 && r.story.loses(t.of, t.was) {
				forget = append(forget, r.keep)
			}
			if now := r.story.told(r.hold != 0, t.of, t.was); now != r.story {
				r.story = now
				changed = append(changed, r)
			}
		}
	}
	for part := range slices.Chunk(changed, moveChunk) {
		query, args := storySQL(part)
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return s.forgetCopies(ctx, forget)
}

// forgetSQL has bindings without a copy forget the one they remember (standDown).
const forgetSQL = `UPDATE keep_bindings SET release_id='',payload_crc=NULL,file_path='',file_size=0,bound_by='',release_name='',named_hold=0`

// forgetCopies is for rows whose title turns out to be for another episode than the copy
// that they remember: whoever switches the version on again must not get that one. A
// version that is off is not marked any more either. One that stands is until the next
// comparison, which has it searched for then (searchFound).
func (s *Store) forgetCopies(ctx context.Context, keeps []int64) error {
	return inChunks(keeps, func(in string, args []any) error {
		_, err := s.db.ExecContext(ctx, forgetSQL+`,renumbered_at=CASE WHEN keep_id IN (SELECT id FROM keep_titles WHERE has_version=0) THEN NULL ELSE renumbered_at END
 WHERE hold_id IS NULL AND keep_id`+in, args...)
		return err
	})
}

func storySQL(rows []storyRow) (string, []any) {
	list, args := valuesOf(rows, `BIGINT TEXT TEXT`, func(r storyRow) []any { return []any{r.keep, r.story.id(), r.story.number()} })
	return `UPDATE keep_bindings SET story=v.column2,story_number=v.column3 FROM ` + list + ` WHERE keep_bindings.keep_id=v.column1`, args
}

// addsSQL has the open adds go along: they are for the same episodes.
func addsSQL(steps []step) (string, []any) {
	list, args := valuesOf(steps, `BIGINT BIGINT`, func(m step) []any { return []any{m.keep, int64(m.to)} })
	return `UPDATE keep_dispatches SET title_key=v.column2 FROM ` + list + ` WHERE keep_dispatches.keep_id=v.column1`, args
}

// lockSteps locks what steps change, in the order of locks.go, and finds
// every row as it was read. A running job has the old key at hand: it ends
// first, and so does any job of a row that must not take it along.
func (s *Store) lockSteps(ctx context.Context, steps []step) error {
	lock := store.ForUpdate(store.DialectOf(s.pool))
	rows := make(map[int64]step, len(steps))
	var keeps, moved, further []int64
	for _, m := range steps {
		rows[m.keep] = m
		if keeps = append(keeps, m.keep); m.touches() && m.keep == m.title {
			moved = append(moved, m.keep)
		} else if m.touches() {
			further = append(further, m.keep)
		}
	}
	found := 0
	take := func(in string, args []any) error {
		return s.each(ctx, `SELECT id,title_key FROM keep_titles WHERE id`+in+` ORDER BY id`+lock, func(r *sql.Rows) error {
			var keep, key int64
			err := r.Scan(&keep, &key)
			if found++; err == nil && int64(rows[keep].key) != key {
				err = ErrStale
			}
			return err
		}, args...)
	}
	for _, ids := range [][]int64{moved, further} { // in the order of locks.go
		if err := inChunks(ids, take); err != nil {
			return err
		}
	}
	if moved = append(moved, further...); found != len(moved) {
		return ErrStale
	}
	// All jobs, also the ended ones: they get the new key as well.
	var jobs []int64
	if err := inChunks(moved, func(in string, args []any) error {
		return s.each(ctx, `SELECT id FROM keep_jobs WHERE keep_id`+in, func(r *sql.Rows) error {
			var id int64
			err := r.Scan(&id)
			jobs = append(jobs, id)
			return err
		}, args...)
	}); err != nil {
		return err
	}
	if err := inChunks(jobs, func(in string, args []any) error {
		return s.each(ctx, `SELECT keep_id,status FROM keep_jobs WHERE id`+in+` ORDER BY id`+lock, func(r *sql.Rows) error {
			var j Job
			err := r.Scan(&j.KeepID, &j.Status)
			if err == nil && (j.Status == JobRunning || j.active() && rows[j.KeepID].leavesWork()) {
				err = ErrStale
			}
			return err
		}, args...)
	}); err != nil {
		return err
	}
	found = 0
	if err := inChunks(keeps, func(in string, args []any) error {
		return s.each(ctx, `SELECT `+keptColumns+` FROM keep_bindings b WHERE b.keep_id`+in+` ORDER BY b.keep_id,b.title_key`+lock, func(r *sql.Rows) error {
			var now keptRow
			err := now.scan(r)
			was := rows[now.keep].keptRow
			now.slot, now.title = was.slot, was.title
			if found++; err == nil && now != was {
				err = ErrStale
			}
			return err
		}, args...)
	}); err != nil {
		return err
	}
	if found != len(keeps) {
		return ErrStale
	}
	// A lost copy may be put back once its title is right again.
	if err := s.lookAgain(ctx, keeps...); err != nil {
		return err
	}
	if err := inChunks(moved, func(in string, args []any) error {
		return s.each(ctx, `SELECT id FROM keep_dispatches WHERE keep_id`+in+` ORDER BY id`+lock, func(*sql.Rows) error { return nil }, args...)
	}); err != nil {
		return err
	}
	if ok, err := s.applied(ctx, "keep", seasonStep); err != nil || !ok {
		return err
	}
	return inChunks(keeps, func(in string, args []any) error { return s.lockSeasonEpisodes(ctx, `keep_id`+in, args...) })
}

// renameWritten gives all that is written down for a keep under the id of its episode the
// new one: the releases in its jobs (Pick), and the lists offered for it, its own
// (candidateRows) and its season's (seasonRanked). What names another episode stays. The
// rows are locked (lockSteps), and none of the jobs runs.
func (s *Store) renameWritten(ctx context.Context, m step) error {
	episode := func(of Story) string { return `"episode":"` + of.id() + `"` }
	for _, of := range []struct {
		table, column string
		step          int
	}{{`keep_jobs`, `resume_release`, 1}, {`keep_candidates`, `candidates`, 22}, {`keep_season_candidates`, `ranked`, seasonStep}} {
		if ok, err := s.applied(ctx, "keep", of.step); err != nil {
			return err
		} else if !ok {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE `+of.table+` SET `+of.column+`=REPLACE(`+of.column+`,?,?) WHERE keep_id=? AND `+of.column+`<>''`, episode(m.story), episode(m.now), m.keep); err != nil {
			return err
		}
	}
	return nil
}

// settleWork makes the jobs due that waited because their title's key was
// another episode's, or nobody's, also where that got the id of the one there,
// and ends the work of what is marked. All other work goes on under the new
// number. The choices offered for what moved or is marked, in their own lists
// and in their season's, are taken back: they are for files of the old number.
// It returns the picks that it ended.
func (s *Store) settleWork(ctx context.Context, moved, renamed, marked []step) (picks []HistoryEvent, err error) {
	if err := inChunks(keepsOf(marked), func(in string, args []any) error {
		return s.each(ctx, pickedSQL+in+` ORDER BY id`, func(rows *sql.Rows) error {
			e, err := endedPickEvent(rows)
			picks = append(picks, e)
			return err
		}, args...)
	}); err != nil {
		return nil, err
	}
	for _, end := range []struct {
		steps         []step
		which, update string
	}{
		{slices.Concat(moved, renamed), waitingSQL, releaseSet + `revision=revision+1,updated_at=? WHERE status='waiting' AND id`},
		{marked, activeSQL, cancelActiveSQL},
	} {
		var ids []int64
		if err := inChunks(keepsOf(end.steps), func(in string, args []any) error {
			return s.each(ctx, end.which+in, func(rows *sql.Rows) error {
				var id int64
				err := rows.Scan(&id)
				ids = append(ids, id)
				return err
			}, args...)
		}); err != nil {
			return nil, err
		}
		if _, err := s.byIDs(ctx, end.update, ids); err != nil {
			return nil, err
		}
	}
	seasons, err := s.applied(ctx, "keep", seasonStep)
	if err != nil {
		return nil, err
	}
	return picks, inChunks(keepsOf(slices.Concat(moved, marked)), func(in string, args []any) error {
		_, err := s.db.ExecContext(ctx, `DELETE FROM keep_candidates WHERE keep_id`+in, args...)
		if err == nil && seasons {
			_, err = s.db.ExecContext(ctx, `DELETE FROM keep_season_candidates WHERE keep_id`+in, args...)
		}
		return err
	})
}

// endedPickEvent is the event of a pick that ended with the mark, of a row of pickedSQL.
func endedPickEvent(rows *sql.Rows) (HistoryEvent, error) {
	e := HistoryEvent{Event: EventPickEnded, Result: string(needRenumbered)}
	var record string
	err := rows.Scan(&e.Title, &e.Keep, &record)
	p, _ := ParsePick(record)
	e.Name, e.Size, e.Detail.Was = cmp.Or(p.Name, HiddenName), p.Size, p.Episode
	return e, err
}

// searchFound has titles searched for whose mark is gone and that have no copy:
// the mark ended their work. One only a show keeps never had any of its own, and
// one that rests has none until something wants it again (takeUp).
func (s *Store) searchFound(ctx context.Context, found []step) error {
	in, batch := *s, rand.Text()
	in.quiet = true // the comparison is one change
	for _, m := range found {
		if st, err := in.standing(ctx, m.keep); err != nil {
			return err
		} else if !st.own || !st.stands {
			continue
		}
		if _, err := in.AddJob(ctx, Job{KeepID: m.keep, TitleKey: m.to, Kind: JobAdd, Batch: batch}); err != nil {
			return err
		}
	}
	return nil
}

// A job that waits for its title's episode has no reason of its own: a server
// from before keep/30 can lead beside this one, and closes a job whose reason
// it does not know. Like a pick that waits for it, it has not failed and has no
// waiting_since: a retry after a failure has one, and keeps its time and the
// settings it was made for. So does one that waits with a release found, which
// an account refused without a send.
const (
	waitingSQL      = `SELECT id FROM keep_jobs WHERE status='waiting' AND (park='permanent' OR park='' AND outcome='waiting' AND waiting_since=0 AND found=0 AND reason IN ('','` + ReasonPicked + `')) AND keep_id`
	activeSQL       = `SELECT id FROM keep_jobs WHERE status IN ('queued','running','waiting') AND keep_id`
	pickedSQL       = `SELECT title_key,keep_id,resume_release FROM keep_jobs WHERE status IN ('queued','running','waiting') AND reason='` + ReasonPicked + `' AND keep_id`
	workingSQL      = `SELECT keep_id FROM keep_jobs WHERE status IN ('queued','running','waiting') AND keep_id`
	cancelActiveSQL = `UPDATE keep_jobs SET outcome=CASE WHEN reason='` + ReasonPicked + `' THEN '` + string(needRenumbered) + `' ELSE outcome END,status='cancelled',park='',flag_at=NULL,wait_provider_id='',wait_account_fp='',selection_stop='',due_at=NULL,revision=revision+1,owner_node='',lease_until=0,updated_at=?
 WHERE status IN ('queued','running','waiting') AND id`
)

// About is which episode a title is kept for, and whether it is marked: then
// its jobs, which the owner asked for, look for what its key is now. Before
// keep/30 nothing is known.
func (s *Store) About(ctx context.Context, keepID int64, key core.RatingKey) (story Story, marked bool, err error) {
	story, seen, err := s.about(ctx, keepID, key)
	return story, seen > 0, err
}

func (s *Store) about(ctx context.Context, keepID int64, key core.RatingKey) (story Story, seen int64, err error) {
	if ok, err := s.applied(ctx, "keep", renumberStep); err != nil || !ok {
		return Story{}, 0, err
	}
	var id, number string
	err = s.db.QueryRowContext(ctx, `SELECT b.story,b.story_number,`+seenSQL+` FROM keep_bindings b WHERE b.keep_id=? AND b.title_key=?`, keepID, int64(key)).Scan(&id, &number, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return Story{}, 0, nil // a job makes it
	}
	return parseStory(id, number), seen, err
}

// Marked is what a title was marked with; zero for one that is not marked.
func (s *Store) Marked(ctx context.Context, keepID int64, key core.RatingKey) (m Marked, err error) {
	if ok, err := s.applied(ctx, "keep", renumberStep); err != nil || !ok {
		return m, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT h.content_key,b.file_path,CASE WHEN COALESCE(b.renumbered_by,0)<>0 THEN 1 ELSE 0 END FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE b.keep_id=? AND b.title_key=? AND `+currentRenumbered, keepID, int64(key)).Scan(&m.Content, &m.File, &m.elsewhere)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return m, err
}

// ChosenFor are, by the vault key of their copies, the kept titles among titles
// and the stories their files were chosen for, as far as that is recorded.
func (s *Store) ChosenFor(ctx context.Context, titles []core.RatingKey) (map[string]map[core.RatingKey]Story, error) {
	out := map[string]map[core.RatingKey]Story{}
	if ok, err := s.applied(ctx, "keep", renumberStep); err != nil || !ok {
		return out, err
	}
	return out, inChunks(titles, func(in string, args []any) error {
		return s.each(ctx, `SELECT h.vault_key,b.title_key,b.story,b.story_number FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE b.story_number<>'' AND b.title_key`+in, func(rows *sql.Rows) error {
			var record, id, number string
			var title core.RatingKey
			err := rows.Scan(&record, &title, &id, &number)
			if out[record] == nil {
				out[record] = map[core.RatingKey]Story{}
			}
			out[record][title] = parseStory(id, number)
			return err
		}, args...)
	})
}

// aboutTitle is about, for the title that a row is of in all its versions (titleRow).
func (s *Store) aboutTitle(ctx context.Context, keepID int64) (story Story, seen int64, err error) {
	if ok, err := s.applied(ctx, "keep", renumberStep); err != nil || !ok {
		return Story{}, 0, err
	}
	rows, err := s.readStories(ctx, "", keepID)
	of := titleRow(rows)
	return of.story, of.seen, err
}

// asks refuses with ErrRenumbered what is asked of a title for the episode at
// its key, now, while the title is kept for another. givenUp says that the
// title may be given up to this one: it is marked, or was open for as long as it may be
// (openFor). The title is asked, not this row alone, whose copy may not say its episode
// while another version knows it.
func (s *Store) asks(ctx context.Context, keepID int64, now Story) (was Story, givenUp bool, err error) {
	was, seen, err := s.aboutTitle(ctx, keepID)
	if err != nil || !was.Other(now) || seen > 0 {
		return was, err == nil && was.Other(now), err
	}
	if seen < 0 {
		clock, err := s.DatabaseTime(ctx)
		if err != nil || now0(seen, ms(clock), openFor(was, now.By)) <= 0 {
			return was, err == nil, err
		}
	}
	return was, false, ErrRenumbered
}

// searchAnew asks for the owner's Search or Pick. A title that is given up is
// looked for as what its key is now: without a copy it is about that from here
// on, with one it is marked, and is when another copy is bound. So with each of its
// versions. It comes after the job's writes, in the order of locks.go.
func (s *Store) searchAnew(ctx context.Context, keepID int64, key core.RatingKey, now Story, actor int64) error {
	was, givenUp, err := s.asks(ctx, keepID, now)
	if err != nil || !givenUp {
		return err
	}
	title, err := s.firstRows(ctx, []int64{keepID})
	if err != nil {
		return err
	}
	rows, err := s.allRows(ctx, title)
	if err != nil {
		return err
	}
	if err := s.tellStories(ctx, told{keepID, now, was}); err != nil {
		return err
	}
	// One with a copy of the episode before may never have been seen by a comparison, for
	// that did not know its episode.
	clock, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_bindings SET
renumbered_at=CASE WHEN hold_id IS NULL THEN NULL WHEN story<>? THEN renumbered_at WHEN renumbered_revision=revision AND renumbered_at<>0 THEN ABS(renumbered_at) ELSE ? END,
renumbered_revision=CASE WHEN hold_id IS NOT NULL AND story=? THEN revision ELSE renumbered_revision END
WHERE keep_id IN (`+marks(len(rows))+`) AND title_key=?`, slices.Concat([]any{was.id(), ms(clock), was.id()}, anys(rows), []any{int64(key)})...); err != nil {
		return err
	}
	for _, id := range rows {
		if err := s.refreshNeeds(ctx, oneBinding, id, int64(key)); err != nil {
			return err
		}
	}
	if err := s.evidence(ctx, s.db, EvidenceKeep(title[0])); err != nil {
		return err
	}
	return s.recordNow(ctx, HistoryEvent{Title: key, Event: EventRenumbered, Result: "searched-anew", Actor: actor, Detail: HistoryDetail{Was: was.id(), Now: now.id()}})
}

const keptForSQL = `SELECT b.title_key FROM keep_bindings b WHERE b.story=? AND b.story<>'' AND b.title_key<>? ORDER BY b.title_key`

// keptFor are the other keys under which the episode is kept.
func (s *Store) keptFor(ctx context.Context, episode Story, but core.RatingKey) (keys []core.RatingKey, err error) {
	if ok, err := s.applied(ctx, "keep", renumberStep); err != nil || !ok || !episode.Known() {
		return nil, err
	}
	return keys, s.each(ctx, keptForSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		keys = append(keys, key)
		return err
	}, episode.id(), int64(but))
}

// keyTaken reports whether err says that another row has a unique key.
func keyTaken(err error) bool {
	var pg *pgconn.PgError
	var lite *sqlite.Error
	return errors.As(err, &pg) && pg.Code == "23505" || errors.As(err, &lite) && lite.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}

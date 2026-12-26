package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A title that has its copy takes a better one that the feeds bring, without a person
// and without a search. New rows of the feeds hint at the films and shows they can be
// of (seasonHints), as they do for what is missing. When there is nothing else to do
// the leader looks at one of these: what is better than a title's copy by its name,
// and is a release that Keep would take for it, becomes the written answer of an
// upgrade (Job.Automatic). The rest is that of every upgrade.
//
// The next one is begun once an account has taken the release of the one before, or that
// is over: the jobs run one after the other anyway, and more would only fill their table. One
// that downloads, itself or for another version, that waits for its account or holds out for
// something better holds up nobody (Job.AtWork), and a release that is on its way is offered to
// no second title: once it is there betterByPacks sees to the others that it has. Each tries
// upgradeTries releases at most. As long as anything else is due none runs (WalkDueJobs). It is
// offered torrents and NZBs in one order (inFedOrder), once one of them can be had now
// (titleMeans): torrents while an account has room, NZBs while the household has Usenet providers.
// Those that can be had later are offered with it, for the job holds out for the best. What was
// tried or offered is read from the title's own jobs (mayOffer), so a new leader goes on where the
// last one stopped.

const (
	// aCopy is the season of a hint for the titles of a film or show that have their
	// copies.
	aCopy = -2
	// upgradeDay is how long a title is not offered again what its last upgrade was
	// offered in vain, as long as such a job may take (SeasonJobWait).
	upgradeDay = 24 * time.Hour
	// offeredMost is how many releases one of them is offered.
	offeredMost = 10
	// refusedAgain is when a title is looked at again whose copy could not be replaced,
	// for a reason that passes.
	refusedAgain = time.Hour
	// jobsBack is how many jobs of a title are read for what they said.
	jobsBack = 32
)

// HeldCopy is a kept film or episode, in one of its versions, with a copy that a better one
// may take the place of, as it was read.
type HeldCopy struct {
	Vacancy       // the title and its revisions; it misses nothing
	first   int64 // the title's first row, which has its reasons
	Content string
	Copy    core.KeepCopy
	own     bool // somebody keeps the title by itself
	busy    bool // a job or an add of it is open, or its copy is known to be lost
}

// heldSQL is the one rule for that, on keep_bindings b, beside vacantSQL: the title has
// a copy that nobody chose by hand. Whether that can be replaced now is asked of the
// few that there is something better for (Refused). In several versions each has its own copy,
// which is compared and replaced by itself.
const heldSQL = `b.hold_id IS NOT NULL AND b.bound_by<>'` + string(BoundByPick) + `'` + steadySQL

const heldCopySQL = `SELECT k.id,COALESCE(k.version_of,k.id),k.title_key,k.slot,k.profile,b.story,k.revision,b.revision,h.content_key,COALESCE(NULLIF(` + namedSQL + `,''),h.name),b.file_path,b.file_size,
 EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=COALESCE(k.version_of,k.id) AND r.reason NOT IN ('` + ReasonMonitor + `','` + ReasonLeft + `')),
 (` + openWorkSQL + ` OR EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.ended IS NULL AND l.why<>'back'))
 FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key JOIN keep_holds h ON h.id=b.hold_id WHERE k.scope='title' AND k.has_version=1 AND ` + heldSQL + ` AND k.id IN `

// HeldCopies are those of the keeps.
func (s *Store) HeldCopies(ctx context.Context, keeps []int64) (out []HeldCopy, err error) {
	if ok, err := s.applied(ctx, "keep", everHeldStep, renumberStep, lossStep, upgradeStep); err != nil || !ok {
		return nil, err
	}
	for part := range slices.Chunk(keeps, 256) {
		if err := s.each(ctx, heldCopySQL+`(`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var c HeldCopy
			var slot, profile, story string
			err := rows.Scan(&c.KeepID, &c.first, &c.TitleKey, &slot, &profile, &story, &c.KeepRevision, &c.revision, &c.Content, &c.Copy.Name, &c.Copy.File, &c.Copy.Size, &c.own, &c.busy)
			c.KeepAsker, c.About = core.KeepAskerFor(slot, profile), parseStory(story, "")
			out = append(out, c)
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// heldCopies are those of the keeps that a query selects. It is asked first: in one
// statement with it PostgreSQL reads all titles.
func (s *Store) heldCopies(ctx context.Context, query string, args ...any) ([]HeldCopy, error) {
	keeps, err := s.readIDs(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return s.HeldCopies(ctx, keeps)
}

// Refused says whether the copy c may not be replaced now, whoever has a better one, and
// whether that passes. One that is not as it was read has to be compared again.
func (s *Store) Refused(ctx context.Context, c HeldCopy) (Refusal, error) {
	is, err := s.HeldCopies(ctx, []int64{c.KeepID})
	switch {
	case err != nil:
		return "", err
	case len(is) == 0:
		return RefusedEver, nil
	case is[0] != c:
		return RefusedNow, nil
	}
	return s.refused(ctx, c)
}

// refused is Refused for a copy that was just read.
func (s *Store) refused(ctx context.Context, c HeldCopy) (Refusal, error) {
	if c.busy {
		return RefusedNow, nil
	}
	err := s.upgradable(ctx, Job{KeepID: c.KeepID, TitleKey: c.TitleKey})
	if errors.Is(err, errNoCopy) {
		// A pin on another release keeps a title from being Ready as well.
		if pinned, perr := s.strictPin(ctx, c.TitleKey); perr != nil || pinned {
			err = cmp.Or(perr, ErrChosen)
		}
	}
	return refusal(err)
}

// inTitles is the order of copies: those of one title, by their rows, are beside each other.
func inTitles(a, b HeldCopy) int {
	return cmp.Or(cmp.Compare(a.TitleKey, b.TitleKey), cmp.Compare(a.KeepID, b.KeepID))
}

// The keeps of a film, and those of a show's episodes: that the show keeps, and that
// are kept by themselves, by their keys. All have the further versions too.
var (
	ofFilmSQL = `SELECT id FROM keep_titles WHERE title_key=? AND scope='title'`
	ofShowIn  = showRowsSQL + ` UNION SELECT id FROM keep_titles WHERE title_key>=? AND title_key<? AND scope='title'`
)

// fedCopies are the titles with a copy of a film, or of a show, that take what the
// feeds bring (takesFed), those of the last episodes first, and of one title its versions
// in their order.
func (s *Store) fedCopies(ctx context.Context, root core.RatingKey) ([]HeldCopy, error) {
	if root.Kind() != core.KindShow {
		out, err := s.heldCopies(ctx, ofFilmSQL, int64(root))
		slices.SortFunc(out, inTitles)
		return slices.DeleteFunc(out, func(c HeldCopy) bool { return !c.own }), err
	}
	var sh showRow
	k, err := s.Find(ctx, root, ScopeShow, AutoSlot)
	if err == nil {
		sh, err = s.readShow(ctx, k.ID)
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	first, last := core.RatingKey(0), core.RatingKey(0)
	if !root.Allocated() {
		first, last = core.EpisodeKey(root.TMDB(), 0, 0), core.EpisodeKey(root.TMDB()+1, 0, 0)
	}
	all, err := s.heldCopies(ctx, ofShowIn, showReason(k.ID).Source, int64(first), int64(last))
	if err != nil {
		return nil, err
	}
	its := map[int64]bool{}
	if sh.policy.Feeds {
		if its, err = s.filledCopies(ctx, sh, all); err != nil {
			return nil, err
		}
	}
	all = slices.DeleteFunc(all, func(c HeldCopy) bool { return !c.own && !its[c.KeepID] })
	slices.SortFunc(all, func(a, b HeldCopy) int { return cmp.Or(cmp.Compare(b.TitleKey, a.TitleKey), inTitles(a, b)) })
	return all, nil
}

// filledCopies are those of the titles that the show does something for by itself
// (filledBy).
func (s *Store) filledCopies(ctx context.Context, sh showRow, of []HeldCopy) (map[int64]bool, error) {
	its := map[int64]bool{}
	for part := range slices.Chunk(of, 256) {
		ids := make([]int64, len(part))
		for i, c := range part {
			ids[i] = c.KeepID
		}
		filled, err := s.filledBy(ctx, sh, ids)
		if err != nil {
			return nil, err
		}
		for _, id := range filled {
			its[id] = true
		}
	}
	return its, nil
}

// What has copies that the feeds can better, all of it, for the names of its films and
// shows: once for a batch of new rows, however many titles these name. The shows are
// found by the range of their keys.
const (
	// The further versions are found from the first row, which alone has reasons. The reasons
	// come first, for a household has many more episodes that only their show keeps.
	ownCopiesSQL = ownCopySQL + `k.id=r.keep_id UNION ALL ` + ownCopySQL + `k.version_of=r.keep_id`
	ownCopySQL   = `SELECT k.title_key FROM keep_reasons r CROSS JOIN keep_titles k CROSS JOIN keep_bindings b
 WHERE b.keep_id=k.id AND b.title_key=k.title_key AND r.reason<>'monitor' AND r.reason<>'` + ReasonLeft + `' AND k.scope='title' AND k.has_version=1 AND b.hold_id IS NOT NULL AND b.bound_by<>'` + string(BoundByPick) + `' AND `
	copyShowsSQL = `SELECT title_key,monitor FROM keep_titles WHERE title_key>=? AND title_key<? AND scope='show' AND slot=?`
)

var copyShowsArgs = []any{int64(core.ShowKey(0)), int64(core.SeasonKey(0, 0)), AutoSlot}

func (s *Store) copyRoots(ctx context.Context) (map[core.RatingKey]bool, error) {
	out := map[core.RatingKey]bool{}
	behind := *s
	behind.db = store.WorkDB(ctx, s.pool)
	s = &behind
	if ok, err := s.applied(ctx, "keep", upgradeStep); err != nil || !ok {
		return out, err
	}
	if err := s.each(ctx, ownCopiesSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		if root := rootOf(key); root != 0 {
			out[root] = true
		}
		return err
	}); err != nil {
		return nil, err
	}
	return out, s.each(ctx, copyShowsSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		var monitor string
		var policy ShowPolicy
		err := rows.Scan(&key, &monitor)
		if json.Unmarshal([]byte(monitor), &policy) == nil && policy.Auto && policy.Feeds {
			out[key] = true
		}
		return err
	}, copyShowsArgs...)
}

// fedMost is how many keys of rows wait for the end of their batch. While what is kept
// cannot be read twice as many are remembered, and no more are heard.
const fedMost = 50000

// hintCopies hints at the films and shows with copies that the new rows can be of, once
// a batch of them was read. What is kept is read behind everybody else's work. A failure
// is told of, and tried again later: it holds up no other hint.
func (t *Seasons) hintCopies(ctx context.Context, now time.Time) error {
	h, feeds := &t.hints, t.feeds()
	if feeds == nil || t.Better == nil {
		h.fed = nil
	}
	if len(h.fed) == 0 || h.fresh && len(h.fed) < fedMost || now.Before(h.copiesAgain) {
		return nil
	}
	h.copiesAgain = now.Add(seasonRetry) // unless all of this works
	ctx = store.WithBackgroundDB(ctx)
	roots, err := t.Store.copyRoots(ctx)
	if err != nil {
		return err
	}
	if err := h.copies.read(ctx, feeds, slices.Sorted(maps.Keys(roots)), now); err != nil {
		return err
	}
	for key := range h.fed {
		for _, root := range h.copies.names[key] {
			h.hint(seasonKey{root, aCopy}, now)
		}
	}
	h.fed, h.copiesAgain = nil, time.Time{}
	return nil
}

// mayOffer reports whether an upgrade nobody presses for may be offered p, and from
// when, by what the title's jobs before it said (jobsOf). It is not offered again what
// one of them said no to (openTo), and not within a day what one of its own kind was
// offered at all. After that it is offered what is left: those the last one had no try
// for, or did not come to.
func mayOffer(before []Job, p Pick, now time.Time) (from time.Time, ok bool) {
	for _, j := range before {
		at, open := j.openTo(p, now)
		if !open {
			return time.Time{}, false
		}
		if offered, _ := j.Answer(); j.Automatic() && slices.ContainsFunc(offered, func(o Pick) bool { return o.offerKey() == p.offerKey() }) {
			if day := j.CreatedAt.Add(upgradeDay); day.After(at) && day.After(now) {
				at = day
			}
		}
		if at.After(from) {
			from = at
		}
	}
	return from, true
}

// jobsOf are the jobs of a title that count for what it is offered: as long as a row
// of the feeds does (fedFor).
func (s *Store) jobsOf(ctx context.Context, keep int64, title core.RatingKey, now time.Time) ([]Job, error) {
	jobs, err := s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND title_key=? ORDER BY id DESC`+limit(jobsBack), keep, int64(title))
	return slices.DeleteFunc(jobs, func(j Job) bool { return now.Sub(j.UpdatedAt) >= fedFor }), err
}

// upgradeTo begins the upgrade of the title c to one of these releases, best first, if
// it is as it was read and may have one; else no says why not. The caller has seen that
// it is the turn of one. Of a further version the title's first row is locked before its own.
func (s *Store) upgradeTo(ctx context.Context, c HeldCopy, picks []Pick) (j Job, no Refusal, err error) {
	err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		in := s.WithTx(tx)
		no = RefusedEver
		k, err := lockKeep(ctx, tx, c.first)
		if err == nil && c.first != c.KeepID {
			k, err = lockKeep(ctx, tx, c.KeepID)
		}
		if errors.Is(err, ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		if why, err := in.Refused(ctx, c); err != nil || why != "" {
			no = why
			return err
		}
		at, err := in.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		next := Job{KeepID: c.KeepID, TitleKey: c.TitleKey, Kind: JobUpgrade, ResumeRelease: WithAnswer("", picks, false), RetryAt: at}
		if ok, err := in.permitted(ctx, next); err != nil || !ok {
			return err
		}
		var made bool
		if j, made, err = in.startUpgrade(ctx, k, c.TitleKey, searchAsk{now: c.About, better: map[int64]upgradeAsk{c.KeepID: {revision: c.revision, profile: c.Profile}}}, nil, next); err == nil && made {
			no = ""
		}
		return err
	})
	if errors.Is(err, ErrRenumbered) {
		return Job{}, RefusedEver, nil
	}
	if err != nil {
		return Job{}, "", err
	}
	if no == "" {
		s.wake(ctx)
	}
	return j, no, nil
}

// upgradeTurn is what a term knows of the upgrades nobody pressed for. Only the leader
// begins them, so what it has read once it keeps.
type upgradeTurn struct {
	read bool
	last int64 // the one that was begun last, or that is still at work (atWorkSQL); 0 for none
}

// atWorkSQL reads the upgrades that nobody pressed for that are at work, so that the next waits
// for them, by the index keep_jobs_active: one runs or is about to, or has an add of its own
// open that does not download yet. One that waits, for whatever, is not at work.
const atWorkSQL = `SELECT id FROM keep_jobs WHERE status IN ('queued','running','waiting') AND keep_id>0 AND kind='upgrade' AND batch=''
 AND (status<>'waiting' OR outcome<>'downloading' AND EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.job_id=keep_jobs.id))`

// AtWork reports whether the job j, which tries what the feeds brought, is at work: it is not
// over, and neither downloads, itself or for another version (OthersUntil), nor waits for its
// account.
func (j Job) AtWork() bool {
	return j.active() && j.Outcome != JobDownloading && !(j.Outcome == JobWaiting && j.WaitAccountFP != "")
}

func (u *upgradeTurn) readBack(ctx context.Context, s *Store) error {
	if u.read {
		return nil
	}
	ids, err := s.readIDs(ctx, atWorkSQL)
	if err != nil {
		return err
	}
	*u = upgradeTurn{read: true}
	if len(ids) > 0 {
		u.last = slices.Max(ids)
	}
	return nil
}

// upgradeRests is until when no upgrade is begun that nobody pressed for, zero if one
// may be now. room is when an account has some again, which NZBs do not wait for.
func (t *Seasons) upgradeRests(ctx context.Context, room, now time.Time) (until time.Time, err error) {
	if !room.IsZero() && !t.titleNZBs {
		return room, nil
	}
	if t.UpgradesKnown != nil {
		if known, err := t.UpgradesKnown(ctx); err != nil || !known {
			return now.Add(knownRetry), err
		}
	}
	u := &t.upgrades
	if err := u.readBack(ctx, t.Store); err != nil {
		return now.Add(seasonRetry), err
	}
	if u.last != 0 {
		if ids, err := t.Store.readIDs(ctx, atWorkSQL+` AND id=?`, u.last); err != nil || len(ids) > 0 {
			return now.Add(seasonRetry), err // its next step wakes sooner
		}
		u.last = 0
	}
	return time.Time{}, nil
}

// copyHint is the film or show with copies whose hint is due longest, once an upgrade
// may be begun, and when to ask again without one. One that an import brings in has none.
func (t *Seasons) copyHint(ctx context.Context, room, now time.Time) (due *seasonKey, next time.Time, err error) {
	var at time.Time
	for key, when := range t.hints.due {
		if key.season == aCopy && !t.importing[key.show] && (due == nil || cmp.Or(when.Compare(at), cmp.Compare(key.show, due.show)) < 0) {
			due, at = &key, when
		}
	}
	if due == nil {
		return nil, next, nil
	}
	if until, err := t.upgradeRests(ctx, room, now); err != nil || !until.IsZero() {
		return nil, until, err
	}
	if at.After(now) {
		return nil, at, nil
	}
	return due, next, nil
}

// lookAtCopies looks for the copies of a film or show at what the feeds brought, and
// begins the upgrade of one title at most. Without anything better nothing is written.
// After an error the hint stays (Next), but not for a title that cannot be judged by its
// settings: that is told of, and the others go on without it.
func (t *Seasons) lookAtCopies(ctx context.Context, root core.RatingKey, now time.Time) error {
	hint, feeds := seasonKey{root, aCopy}, t.feeds()
	if feeds == nil || t.Better == nil {
		delete(t.hints.due, hint)
		return nil
	}
	held, err := t.Store.fedCopies(ctx, root)
	if err != nil {
		return err
	}
	if len(held) == 0 {
		delete(t.hints.due, hint)
		return nil
	}
	again, loading, err := t.offerCopies(ctx, feeds, root, held, now)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var unjudged *UnjudgedError
	switch {
	case errors.Is(err, errLoading):
		err, loading = nil, true
	case errors.Is(err, core.ErrSourceUnavailable), errors.Is(err, core.ErrNotFound):
		err = nil // nobody can tell, and the next rows ask again
	case errors.As(err, &unjudged):
	case err != nil:
		return err
	}
	if t.hints.looks(hint, now); loading {
		t.hints.loads(hint, now)
	}
	switch {
	case again.IsZero():
	case again.After(now):
		t.hints.hint(hint, again)
	default:
		t.hints.due[hint] = now // one was begun, and the others of the show have their turn next
	}
	return err
}

// UnjudgedError says that some titles could not be compared by their settings. It is
// told of, and these are passed over.
type UnjudgedError struct{ error }

func (e *UnjudgedError) Unwrap() error { return e.error }

// Unjudged says what becomes of a title whose comparison failed with err: it waits for
// what passes, as for Keep to be on, else it is passed over and said has why.
func Unjudged(said *error, err error) Filled {
	no, err := refusal(err)
	if no == RefusedNow {
		return FilledWaits
	}
	if err != nil && *said == nil {
		*said = &UnjudgedError{err}
	}
	return FilledSkipped
}

// fedTitle is a title as the feeds are asked about it, once for all of its versions: nil if
// its key has none now, and without takes for one that may be offered nothing now (Feeds.When).
type fedTitle struct {
	key   core.RatingKey
	title *core.Title
	since time.Time
	takes func(core.Release) bool
}

func (f *Feeds) fedTitle(ctx context.Context, key core.RatingKey) (of fedTitle, err error) {
	of = fedTitle{key: key, takes: func(core.Release) bool { return true }}
	title, err := f.Title(ctx, key)
	if errors.Is(err, core.ErrNotFound) || err == nil && (title == nil || title.Key != key) {
		return of, nil
	} else if err != nil {
		return of, err
	}
	if of.title = title; f.When != nil {
		of.since, of.takes, err = f.When(ctx, title)
	}
	return of, err
}

// titleParts are the copies in parts of fedPart titles, each with all of its versions.
func titleParts(held []HeldCopy) iter.Seq[[]HeldCopy] {
	return func(yield func([]HeldCopy) bool) {
		for len(held) > 0 {
			n, titles := 1, 1
			for ; n < len(held); n++ {
				if held[n].TitleKey == held[n-1].TitleKey {
					continue
				} else if titles++; titles > fedPart {
					break
				}
			}
			if !yield(held[:n:n]) {
				return
			}
			held = held[n:]
		}
	}
}

// offerCopies does so for the copies held of root. again is when to look once more:
// for the other titles after one was begun, or for what may be offered later.
func (t *Seasons) offerCopies(ctx context.Context, feeds *Feeds, root core.RatingKey, held []HeldCopy, now time.Time) (again time.Time, loading bool, err error) {
	giveWay := func() bool { return ctx.Err() != nil }
	rows, err := feeds.find(ctx, root, now, giveWay)
	if err != nil || rows == nil {
		return again, false, err
	}
	if t.titleNZBs {
		rows.offered = append(rows.offered, rows.nzbs...)
	}
	can := t.titleMeans(ctx, now)
	// Where the numbers in a name say nothing sure the last fedPart episodes are asked about
	// whatever these are, for a feed brings mostly those. One before them, of which a long show
	// has a thousand, is asked about only if the name has its number or none (hasNumber).
	named := map[string][]core.Release{} // by their keyOf
	for _, r := range rows.offered {
		named[keyOf(r)] = append(named[keyOf(r)], r)
	}
	coming, err := t.Store.onTheWay(ctx, slices.Collect(maps.Keys(named)), held)
	if err != nil {
		return again, false, err
	}
	var said error
	defer func() { err = cmp.Or(err, said) }()
	last := true
	for part := range titleParts(held) {
		if giveWay() {
			return again, loading, ctx.Err()
		}
		var asks []core.KeepSeasonEpisode
		var copies []HeldCopy
		var better []map[feedName]bool // for each of asks
		all, any := []core.Release(nil), map[feedName]bool{}
		var of fedTitle
		for _, c := range part {
			some, open := false, false // something can be of it, and is not on its way
			for i := 0; i < len(rows.offered) && !open; i++ {
				if r := rows.offered[i]; mayHave(r, c.TitleKey, rows.anime, true) {
					some, open = true, !coming.comes(keyOf(r), c.TitleKey)
				}
			}
			if !some {
				continue
			}
			if c.busy || !open {
				again = earliest(again, now.Add(refusedAgain))
				continue
			}
			if of.key != c.TitleKey {
				if of, err = feeds.fedTitle(ctx, c.TitleKey); err != nil {
					return again, loading, err
				}
			}
			title := of.title
			if title == nil || feedRoot(title) != root || c.About.Other(StoryOf(title)) || of.takes == nil {
				continue // its number is another's now, or nobody's, or it may be offered nothing now
			}
			var its []core.Release
			for _, r := range rows.offered {
				if mayHave(r, c.TitleKey, rows.anime, true) && (last || mayHave(r, c.TitleKey, rows.anime, false) || hasNumber(r.Info, title)) && of.takes(r) {
					its = append(its, r)
				}
			}
			if len(its) == 0 {
				continue
			}
			good, err := t.betterRows(title, c, its, named)
			if err != nil && Unjudged(&said, err) == FilledWaits {
				again = earliest(again, now.Add(refusedAgain))
			}
			if err != nil || len(good) == 0 {
				continue
			}
			left, err := t.Store.Replaced(ctx, c.KeepID)
			if err != nil {
				return again, loading, err
			}
			jobs, err := t.Store.jobsOf(ctx, c.KeepID, c.TitleKey, now)
			if err != nil {
				return again, loading, err
			}
			refusals, err := t.Store.Refusals(ctx, c.TitleKey)
			if err != nil {
				return again, loading, err
			}
			mine := map[feedName]bool{}
			var offers []core.Release
			for _, r := range good {
				if hash := r.TorrentInfoHash(); hash != "" && (hash == c.Content || left[hash]) || refusals.Covers(c.KeepID, c.TitleKey, r, time.Time{}) {
					continue
				}
				from, ok := mayOffer(jobs, FoundPick(r), now)
				if !ok {
					continue
				}
				if !from.IsZero() {
					again = earliest(again, from)
					continue
				}
				mine[nameOf(r)], offers = true, append(offers, r)
			}
			if len(mine) == 0 {
				continue
			}
			no, err := t.Store.Refused(ctx, c)
			if err != nil {
				return again, loading, err
			}
			switch no {
			case RefusedNow:
				again = earliest(again, now.Add(refusedAgain))
			case "":
				for _, r := range offers {
					if !any[nameOf(r)] {
						any[nameOf(r)], all = true, append(all, r)
					}
				}
				asks, copies = append(asks, core.KeepSeasonEpisode{Title: title, KeepAsker: c.KeepAsker, HomeSince: of.since}), append(copies, c)
				better = append(better, mine)
			}
		}
		last = false
		if len(asks) == 0 {
			continue
		}
		found := feeds.rank(ctx, asks, &foundRows{offered: all, private: rows.private, anime: rows.anime}, giveWay)
		gaps := feeds.gaps(ctx, asks, found)
		if can.stored, err = t.storedOf(ctx, nzbsOf(found)); err != nil {
			return again, loading, err
		}
		for i, r := range found {
			loading = loading || errors.Is(r.Err, errLoading)
			if r.Err != nil {
				continue
			}
			var open []fedOpen
			ready := map[string]bool{} // those that can be had now
			for n, rel := range r.Eligible {
				p := fedPick(rel, StoryOf(asks[i].Title))
				p.Private, p.Listed = p.Private || rows.private[p.Content], rows.fedAt[p.offerKey()]
				if !better[i][nameOf(rel)] || !p.usable() || p.Content != "" && slices.Contains(gaps[i], p.Content) || slices.ContainsFunc(open, func(o fedOpen) bool { return o.pick.offerKey() == p.offerKey() }) {
					continue
				}
				until, ever := can.has(ctx, p, true) // nobody waits for a better copy
				if !ever {
					continue
				}
				if coming.comes(p.offerKey(), copies[i].TitleKey) {
					if len(open) == 0 { // the best it could have
						again = earliest(again, now.Add(refusedAgain))
						break
					}
					continue
				}
				if until.After(now) {
					if again = earliest(again, until); can.dark && p.Protocol != UsenetProtocol {
						continue // nobody knows when that ends, and the job would wait for the account with all it has
					}
				}
				ready[p.offerKey()] = !until.After(now)
				open = append(open, can.open(p, r, n))
			}
			picks := inFedOrder(open)
			if picks = picks[:min(len(picks), offeredMost)]; !slices.ContainsFunc(picks, func(p Pick) bool { return ready[p.offerKey()] }) {
				continue
			}
			switch j, no, err := t.Store.upgradeTo(ctx, copies[i], picks); {
			case err != nil:
				return again, loading, err
			case no == RefusedNow:
				again = earliest(again, now.Add(refusedAgain))
			case no == "":
				t.upgrades.last = j.ID
				return now, loading, nil
			}
		}
	}
	return again, loading, nil
}

// onTheWay are the torrents that have an open add, by the titles it is for, and the releases
// that are offered to an upgrade that is not over, all by their keyOf.
type onTheWay struct {
	adds, offered map[string]map[core.RatingKey]bool
}

func (w onTheWay) note(of map[string]map[core.RatingKey]bool, content string, title core.RatingKey) {
	if of[content] == nil {
		of[content] = map[core.RatingKey]bool{}
	}
	of[content][title] = true
}

// comes reports whether the release is on its way for another title: then it is offered to no
// second one. What another version of the title gets is offered, and its job waits for that
// (OthersUntil). What an upgrade of that is only offered is nobody's yet: that has at most one of
// these releases, and the others are next choices that nobody may ever add.
func (w onTheWay) comes(key string, title core.RatingKey) bool {
	if w.adds[key][title] {
		return false
	}
	for of := range w.offered[key] {
		if of != title {
			return true
		}
	}
	return len(w.adds[key]) > 0
}

// onTheWay are those of the releases with these keys that are on their way already: with an open add
// (openAddSQL), or offered to an upgrade of one of the titles held that is not over.
func (s *Store) onTheWay(ctx context.Context, keys []string, held []HeldCopy) (onTheWay, error) {
	coming := onTheWay{adds: map[string]map[core.RatingKey]bool{}, offered: map[string]map[core.RatingKey]bool{}}
	var err error
	for part := range slices.Chunk(keys, 100) {
		err = errors.Join(err, s.each(ctx, `SELECT d.content_key,d.title_key `+openAddSQL+` AND d.content_key IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var content string
			var title core.RatingKey
			err := rows.Scan(&content, &title)
			coming.note(coming.adds, content, title)
			return err
		}, anys(part)...))
	}
	var busy []int64
	for _, c := range held {
		if c.busy {
			busy = append(busy, c.KeepID)
		}
	}
	return coming, errors.Join(err, inChunks(busy, func(in string, args []any) error {
		return s.each(ctx, `SELECT title_key,resume_release FROM keep_jobs WHERE status IN ('queued','running','waiting') AND kind='upgrade' AND keep_id`+in, func(rows *sql.Rows) error {
			var j Job
			err := rows.Scan(&j.TitleKey, &j.ResumeRelease)
			picks, _ := j.Answer()
			for _, p := range picks {
				coming.note(coming.offered, p.offerKey(), j.TitleKey)
			}
			return err
		}, args...)
	}))
}

// keyOf names a release that a feed brought as its Pick does (offerKey), "" for a torrent
// without a hash.
func keyOf(r core.Release) string {
	if r.Protocol != core.ProtocolUsenet {
		return r.TorrentInfoHash()
	}
	return FoundPick(r).offerKey()
}

// feedName is a release by one of the names that feeds call it, at one source. The same
// listing at another source is one more: a version may take nothing from the first.
type feedName struct{ key, name, source string }

func nameOf(r core.Release) feedName {
	return feedName{keyOf(r), r.Name, r.IndexerID}
}

// betterRows are those of rows that are better by their names than the copy c. A
// release under several names has to be better by one of them, and none that says what
// it is may say that it is not: also one that cannot be offered to the title. named has
// all rows by their keyOf.
func (t *Seasons) betterRows(title *core.Title, c HeldCopy, rows []core.Release, named map[string][]core.Release) (good []core.Release, _ error) {
	said := map[string]core.KeepComparison{}
	says := func(name string) (is core.KeepComparison, err error) {
		is, ok := said[name]
		if !ok {
			is, err = t.Better(title, c.Profile, c.Copy, core.KeepCopy{Name: name})
			said[name] = is
		}
		return is, err
	}
	for _, r := range rows {
		key := keyOf(r)
		if key == "" {
			continue
		}
		is, err := says(r.Name)
		if err != nil {
			return nil, err
		}
		for _, o := range named[key] {
			if !is.Better {
				break
			}
			if other, err := says(o.Name); err != nil {
				return nil, err
			} else if !other.Better && other.Why != core.KeepWhyUnknownCandidate {
				is = other
			}
		}
		if is.Better {
			good = append(good, r)
		}
	}
	return good, nil
}

// mayHave reports whether a release can be of the title at key by the numbers in its
// name; the ranking says whether it is. Where these say nothing sure, as without a season or
// where others are used than the title's (others), it is unsure what is said.
func mayHave(r core.Release, key core.RatingKey, others, unsure bool) bool {
	in := r.Info
	switch {
	case key.Kind() == core.KindMovie:
		return true
	case key.Kind() != core.KindEpisode || key.Allocated() || others || len(in.Seasons) == 0 || in.CourRelative:
		return unsure
	}
	return slices.Contains(in.Seasons, key.Season()) && (len(in.Episodes) == 0 || slices.Contains(in.Episodes, key.Episode()))
}

// hasNumber reports whether a name of which mayHave is unsure has the number of t, in its
// season or in the whole show, or no number at all. A date is none that is known here.
func hasNumber(in core.ReleaseInfo, t *core.Title) bool {
	numbers := slices.Concat(in.Episodes, in.AbsoluteEpisodes)
	return in.AirDate == "" && (len(numbers) == 0 || t.Episode > 0 && slices.Contains(numbers, t.Episode) || t.AbsoluteEpisode > 0 && slices.Contains(numbers, t.AbsoluteEpisode))
}

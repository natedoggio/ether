package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The titles that miss their copy can be looked for at one indexer, one that is new for
// example: Keep does not ask it by itself for what it has searched for in vain before. A
// person starts that, and the list has the indexer as its source.
//
// The loop of the seasons goes through it when it has nothing else to do, with one search a
// minute at most, and asks that indexer alone (core.WithSlowList). What it finds is not
// taken here. It goes the ways of what the feeds bring: the job of a film, or of an episode
// that is kept by itself, is offered it (offerFed), and the turn of a season has it beside
// the lists it knows (seasonFacts.join). So it is no search of the season or of the title,
// and who gets nothing by itself gets nothing here.
//
// What was found and not taken yet is in the memory of the leader's term.

// OneSource is an indexer that titles are looked for at.
type OneSource struct {
	ID, Name string
	On       bool
	// Unheard says that it is on, but this server does not search it yet: it was saved a
	// moment ago.
	Unheard bool
	// Day is how many searches such a list may make there in a day. It counts if Limited is
	// set.
	Day     int
	Limited bool
	// Torrents and NZBs are what it can have that something here takes now.
	Torrents, NZBs bool
	// Anime says that it is asked for nothing else.
	Anime bool
	// MayAsk reports whether it may be asked for titles in the version.
	MayAsk func(core.KeepAsker) bool
}

// never reports whether its daily limit leaves nothing for such a list on any day.
func (o OneSource) never() bool { return o.Limited && o.Day == 0 }

// takes reports whether it can have anything that is taken.
func (o OneSource) takes() bool { return o.Torrents || o.NZBs }

// AtOne is what the loop of the seasons knows of these lists, in one term of the leader.
type AtOne struct {
	// Service has the searches, on the leader's store.
	Service Service
	// When is Feeds.When, and Later is Walks.Later.
	When  func(ctx context.Context, t *core.Title) (since time.Time, takes func(core.Release) bool, err error)
	Later func() func(core.Release) (core.Release, bool)

	pace   time.Time // of the next search
	turns  int
	served map[string]int // the turn that a list had last
	failed map[int64]int  // how often the turn of a title could not be done
	// What each source had is kept by itself: what one finds does not replace what another
	// found, and all of it is offered.
	titles  map[titleFound]*foundTitle
	seasons map[seasonKey][]foundSeason
	try     *fedTry
}

// onePace is the time between the starts of two searches.
const onePace = time.Minute

// titleFound is a title, and the source at which something was found for it.
type titleFound struct {
	key    core.RatingKey
	source string
}

func (a titleFound) before(b titleFound) bool {
	return cmp.Or(cmp.Compare(a.key, b.key), cmp.Compare(a.source, b.source)) < 0
}

// foundTitle is what was found for a title with jobs of its own, by their keeps.
type foundTitle struct {
	at, next time.Time // when it was found, and is offered next
	picks    map[int64][]Pick
}

// foundSeason is what was found for a season at a source.
type foundSeason struct {
	source   string
	at       time.Time
	episodes []foundEpisode
}

type foundEpisode struct {
	keep    int64
	as      core.KeepAsker
	about   Story
	review  core.KeepSeasonReview
	lacking []string // the packs that are known not to have it
}

// joinTo joins what was found for a season to the lists of its episodes at these places, as
// what the feeds brought is joined.
func (o *AtOne) joinTo(f *seasonFacts, season seasonKey, at []int) (some bool) {
	for _, one := range o.foundFor(season, f.now) {
		var part []int
		var found []core.KeepSeasonReview
		for _, i := range at {
			e := &f.missing[i]
			k := slices.IndexFunc(one.episodes, func(o foundEpisode) bool {
				return o.keep == e.KeepID && o.as == e.KeepAsker && !o.about.Other(e.About)
			})
			if k < 0 {
				continue
			}
			for _, content := range one.episodes[k].lacking {
				e.lack(content)
			}
			part, found = append(part, i), append(found, one.episodes[k].review)
		}
		if len(part) > 0 {
			f.join(part, found)
			some = true
		}
	}
	return some
}

// foundFor is what was found for a season and is still offered.
func (o *AtOne) foundFor(season seasonKey, now time.Time) []foundSeason {
	if o == nil {
		return nil
	}
	offered := slices.DeleteFunc(o.seasons[season], func(f foundSeason) bool { return now.Sub(f.at) >= fedFor })
	if len(offered) == 0 {
		delete(o.seasons, season)
	} else {
		o.seasons[season] = offered
	}
	return offered
}

// found reports whether something was found for some season that is still offered.
func (o *AtOne) found() bool { return o != nil && len(o.seasons) > 0 }

// any reports whether there is anything to do for such a list.
func (o *AtOne) any(ctx context.Context) (bool, error) {
	if o == nil {
		return false, nil
	}
	lists, err := o.Service.Store.oneLists(ctx)
	return len(lists) > 0 || len(o.titles) > 0 || len(o.seasons) > 0 || o.try != nil, err
}

// oneLists are the sources of the lists that are not through.
func (s *Store) oneLists(ctx context.Context) (sources []string, err error) {
	if ok, err := s.applied(ctx, "keep", walkStep); err != nil || !ok {
		return nil, err
	}
	return sources, s.each(ctx, `SELECT source FROM keep_walks WHERE source<>'`+SearchMany+`' AND ended_at=0 ORDER BY source`, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		sources = append(sources, source)
		return err
	})
}

// atOne does one piece of work for these lists: it offers what was found, or has a title
// looked for. did says so, and next is when there is more to do.
func (t *Seasons) atOne(ctx context.Context, now time.Time) (did bool, next time.Time, err error) {
	o := t.One
	if o == nil {
		return false, next, nil
	}
	lists, err := t.Store.oneLists(ctx)
	if err != nil || len(lists) == 0 && len(o.titles) == 0 && len(o.seasons) == 0 {
		return false, next, err
	}
	for season := range o.seasons {
		o.foundFor(season, now)
	}
	room, err := t.Store.noRoom(ctx, seasonMeans{takers: t.takers(), pauses: t.pauses(ctx)}, now)
	if err != nil {
		return false, next, err
	}
	if did, next, err = o.offerAgain(ctx, room, now); did || err != nil || o.try != nil {
		return did, next, err // the first one shows whether there is room at all
	}
	if len(lists) == 0 {
		return false, next, nil
	}
	if o.pace.After(now) {
		return false, earliest(next, o.pace), nil
	}
	slices.SortStableFunc(lists, func(a, b string) int { return cmp.Compare(o.served[a], o.served[b]) })
	for _, source := range lists {
		did, at, err := t.listAtOne(ctx, source, room, now)
		if did || err != nil {
			return did, next, err
		}
		next = earliest(next, at)
	}
	return false, next, nil
}

// listAtOne has the next title of a list looked for. next is when it can be, else.
func (t *Seasons) listAtOne(ctx context.Context, source string, room, now time.Time) (did bool, next time.Time, err error) {
	o, s := t.One, t.Store
	if list, err := s.walk(ctx, source); err != nil || list.Rests.After(now) {
		return false, list.Rests, err // SourcesEdited ends that
	}
	of, why, until, err := o.Service.sourceRests(ctx, source, room, now)
	switch {
	case errors.Is(err, ErrSourceGone), err == nil && why == "" && of.never():
		return true, next, s.endRest(ctx, source, PassedNoSource)
	case err == nil && why == WalkResting:
		next, err = s.restUnheard(ctx, source, now)
		return next.IsZero(), next, err
	case err != nil || why != "":
		return false, until, err
	}
	for range walkPasses {
		title, err := s.walkTitle(ctx, source, false)
		switch {
		case errors.Is(err, ErrNotFound):
			return true, next, s.endWalk(ctx, source)
		case err != nil:
			return false, next, err
		case title.due.After(now):
			return false, title.due, nil
		}
		var end listedSeason
		var asked bool
		if title.Season != 0 {
			end, asked, err = t.seasonAtOne(ctx, seasonKey{title.Key, title.Season}, of, now)
		} else {
			end, asked, err = o.titleAtOne(ctx, title.Key, of, room, now)
		}
		if asked {
			o.turns++
			if o.served == nil {
				o.served = map[string]int{}
			}
			o.pace, o.served[source] = now.Add(onePace), o.turns
		}
		switch {
		case err != nil:
			did, err := s.failedTurn(ctx, &o.failed, title, err)
			return did, next, err
		case end.silent != nil:
			err = s.silentTurn(ctx, title, end.silent, false, now)
		default:
			err = errors.Join(end.said, s.endTurn(ctx, title, end.walkEnd))
		}
		if asked || err != nil {
			return true, next, err
		}
	}
	return true, next, nil
}

// endRest ends the list of source, and passes over all that is left of it.
func (s *Store) endRest(ctx context.Context, source string, why Passed) error {
	return s.changeTurn(ctx, source, func(st *Store, list *Walk) error {
		now, err := st.DatabaseTime(ctx)
		return cmp.Or(err, st.passRest(ctx, list, why, now))
	})
}

// sourceRests is the one rule for whether a list at one source has a title looked for now,
// why not, and until when that is looked at again. room is NoRoom. ErrSourceGone: there is no
// such source. WalkResting: nobody can tell of it now, or not yet (restUnheard).
func (s Service) sourceRests(ctx context.Context, source string, room, now time.Time) (of OneSource, why WalkState, until time.Time, err error) {
	if s.WalksKnown != nil {
		if known, err := s.WalksKnown(ctx); err != nil || !known {
			return of, WalkOlder, now.Add(knownRetry), err
		}
	}
	if s.Source == nil {
		return of, "", until, ErrSourceGone
	}
	of, err = s.Source(ctx, source)
	switch {
	case errors.Is(err, ErrSourceGone):
	case ctx.Err() != nil:
		err = ctx.Err()
	case err != nil:
		slog.Warn("keep: an indexer that titles are looked for at cannot be read", "indexer", source, "error", err)
		err, why, until = nil, WalkResting, now.Add(walkRetry)
	case !of.On:
		why, until = WalkSourceOff, now.Add(walkRest)
	case of.Unheard:
		why, until = WalkResting, now.Add(walkRetry)
	case !of.takes():
		why, until = WalkAddsOff, now.Add(walkRest)
	case !of.NZBs && !room.IsZero():
		why, until = WalkRoom, room
	}
	return of, why, until, err
}

// searching is the context of a search at one source that has the time most, what records its
// answers, and what has to be called after it.
func (o *AtOne) searching(ctx context.Context, source string, most time.Duration) (context.Context, *core.SourceAnswers, func(), error) {
	ctx, done, ok := o.Service.enter(ctx)
	if !ok {
		return nil, nil, nil, ErrClosing
	}
	ctx, stop := context.WithTimeout(ctx, most)
	ctx, answers := core.WithSourceAnswers(core.WithSlowList(core.WithOnlyIndexer(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep), source)))
	return ctx, answers, func() { stop(); done() }, nil
}

// titleAtOne looks for a film, or an episode that is kept by itself, and offers its jobs
// what there is. asked says that the source was asked, or would have been.
func (o *AtOne) titleAtOne(ctx context.Context, key core.RatingKey, of OneSource, room, now time.Time) (end listedSeason, asked bool, err error) {
	s := o.Service
	pass := func(why Passed) (listedSeason, bool, error) {
		return listedSeason{walkEnd: walkEnd{passed: why}}, false, nil
	}
	if s.StoredTitle == nil || s.Review == nil || s.ReviewVersions == nil {
		return end, false, ErrSearchFailed
	}
	jobs, title, err := o.waiting(ctx, key, now)
	if err != nil {
		return end, false, err
	}
	if len(jobs) == 0 {
		why, err := s.Store.waitsNot(ctx, key)
		end.passed = why
		return end, false, err
	}
	since, takes := time.Time{}, func(core.Release) bool { return true }
	if o.When != nil {
		if since, takes, err = o.When(ctx, title); err != nil {
			return end, false, err
		}
	}
	if takes == nil || title.IsFutureRelease(now) {
		return pass(PassedNotOut)
	}
	if jobs = slices.DeleteFunc(jobs, func(j waitingJob) bool { return !of.MayAsk(j.as) }); len(jobs) == 0 {
		return pass(PassedNoSource)
	}
	search, answers, done, err := o.searching(ctx, of.ID, seasonDeadline)
	if err != nil {
		return end, false, err
	}
	defer done()
	if !since.IsZero() {
		search = core.WithHomeSince(search, since)
	}
	var later func(core.Release) (core.Release, bool)
	if o.Later != nil {
		later = o.Later()
	}
	found := &foundTitle{at: now, next: now, picks: map[int64][]Pick{}}
	var askers []core.KeepAsker
	for _, j := range jobs {
		if !slices.Contains(askers, j.as) {
			askers = append(askers, j.as)
		}
	}
	reviews, failed := s.reviewsOf(search, title, askers)
	if ctx.Err() != nil {
		return end, true, ctx.Err()
	}
	for _, j := range jobs {
		review := reviews[j.as]
		if review.Strict {
			end.passed = PassedChosen
			continue
		}
		picks := FoundPicks(slices.DeleteFunc(slices.Clone(review.Eligible), func(r core.Release) bool { return !takes(r) }), later)
		for i := range picks {
			picks[i].Episode = StoryOf(title).id()
		}
		if picks = slices.DeleteFunc(picks, func(p Pick) bool { return !p.usable() }); len(picks) > 0 {
			found.picks[j.KeepID] = picks
		}
	}
	switch {
	case answers.Noted() && !answers.Answered():
		return listedSeason{silent: answers}, wasAsked(answers), nil
	case failed != nil && len(found.picks) == 0:
		return end, true, failed
	case !answers.Noted():
		end.passed = cmp.Or(end.passed, PassedNoSource)
		return end, false, nil
	}
	end.passed, end.said = "", failed // of one version: what the others got is offered
	if len(found.picks) > 0 {
		if o.titles == nil {
			o.titles = map[titleFound]*foundTitle{}
		}
		at := titleFound{key, of.ID}
		o.titles[at] = found
		_, next, err := o.offer(ctx, key, found, room, now)
		if err != nil {
			next = now.Add(seasonRetry) // it was found, and is offered later
		}
		o.offeredNext(at, next)
		end.began, end.said = !next.IsZero(), errors.Join(failed, err)
	}
	return end, true, nil
}

// reviewsOf is what the sources of ctx have for a title, for each of these versions. They are
// asked once.
func (s Service) reviewsOf(ctx context.Context, title *core.Title, of []core.KeepAsker) (map[core.KeepAsker]core.KeepReview, error) {
	out := make([]core.KeepSeasonReview, len(of))
	err := guarded(func() (err error) {
		if len(of) > 1 {
			out, err = s.ReviewVersions(ctx, title, of)
			return err
		}
		out[0].KeepReview, out[0].Err = s.Review(ctx, title, of[0])
		return nil
	})
	reviews := map[core.KeepAsker]core.KeepReview{}
	for i, r := range out {
		if reviews[of[i]] = r.KeepReview; r.Err != nil && !errors.Is(r.Err, core.ErrSourceUnavailable) && !errors.Is(r.Err, core.ErrKeepUnranked) {
			err = errors.Join(err, r.Err)
		}
	}
	return reviews, err
}

// wasAsked reports whether a source that did not answer was asked, or can be another time. One
// that has nothing it could be asked for the title takes no time.
func wasAsked(a *core.SourceAnswers) bool {
	unasked, held, _ := a.Unasked()
	return !unasked || held
}

// waiting are the jobs that wait for a title and can be offered something, and the title.
func (o *AtOne) waiting(ctx context.Context, key core.RatingKey, now time.Time) ([]waitingJob, *core.Title, error) {
	jobs, err := o.Service.Store.waitingJobs(ctx, key, now)
	if err != nil || len(jobs) == 0 {
		return nil, nil, err
	}
	title, err := o.Service.StoredTitle(ctx, key)
	if errors.Is(err, core.ErrNotFound) || err == nil && (title == nil || title.Key != key) {
		return nil, nil, nil // nobody can tell what it is
	} else if err != nil {
		return nil, nil, err
	}
	return slices.DeleteFunc(jobs, func(j waitingJob) bool { return j.about.Other(StoryOf(title)) }), title, nil
}

// waitsNot is why no job of the title at key can be offered anything.
func (s *Store) waitsNot(ctx context.Context, key core.RatingKey) (Passed, error) {
	rows, err := s.askedRows(ctx, `SELECT id FROM keep_titles WHERE scope='title' AND title_key=?`, int64(key))
	switch {
	case err != nil:
		return "", err
	case len(rows[key]) == 0:
		return PassedUnwanted, nil
	case !(askedTitle{rows: rows[key]}).missing():
		return PassedCopied, nil
	}
	return PassedBusy, nil
}

// offer has a job that waits for the title try what was found for it, one job at a time.
// Without one next is when that can be, zero for never.
func (o *AtOne) offer(ctx context.Context, key core.RatingKey, f *foundTitle, room, now time.Time) (offered bool, next time.Time, err error) {
	s := o.Service.Store
	jobs, _, err := o.waiting(ctx, key, now)
	if err != nil {
		return false, next, err
	}
	for _, j := range jobs {
		var picks []Pick
		for _, p := range f.picks[j.KeepID] {
			from, ok := j.openTo(p, now)
			if p.Protocol != UsenetProtocol {
				from = latest(from, room)
			}
			switch {
			case !ok:
			case from.After(now):
				next = earliest(next, from)
			default:
				picks = append(picks, p)
			}
		}
		if len(picks) == 0 {
			continue
		}
		if ok, err := s.offerFed(ctx, j.Job, picks, true); err != nil {
			return false, next, err
		} else if ok {
			o.try = &fedTry{job: j.ID, picks: picks, since: now}
			return true, now.Add(seasonRetry), nil
		}
	}
	if len(jobs) == 0 {
		why, err := s.waitsNot(ctx, key)
		if err != nil {
			return false, next, err
		}
		if why == PassedBusy {
			next = now.Add(seasonRetry)
		}
	}
	return false, next, nil
}

// offerAgain follows the offer that a job was made last, and offers what nothing was said
// of: somebody played, there was no room or no time, or another job of the title is next. A
// job has an offer to itself until that is over, it has an add open, or for seasonRetry.
func (o *AtOne) offerAgain(ctx context.Context, room, now time.Time) (did bool, next time.Time, err error) {
	s := o.Service.Store
	if o.try != nil {
		j, err := s.Job(ctx, o.try.job)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return false, next, err
		}
		if _, fed := j.Fed(); err == nil && fed && j.AtWork() && now.Before(o.try.since.Add(seasonRetry)) {
			open, err := s.TitleDispatches(ctx, j.KeepID, j.TitleKey)
			if err != nil {
				return false, next, err
			}
			if !slices.ContainsFunc(open, func(d Dispatch) bool { return d.JobID == j.ID }) {
				return false, now.Add(time.Minute), nil // its end wakes sooner
			}
		}
		o.try = nil
	}
	for {
		var due titleFound
		for at, f := range o.titles {
			if now.Sub(f.at) >= fedFor {
				delete(o.titles, at)
			} else if due.key == 0 || f.next.Before(o.titles[due].next) || f.next.Equal(o.titles[due].next) && at.before(due) {
				due = at
			}
		}
		if due.key == 0 {
			return false, next, nil
		}
		f := o.titles[due]
		if f.next.After(now) {
			return false, f.next, nil
		}
		offered, at, err := o.offer(ctx, due.key, f, room, now)
		if err != nil {
			f.next = now.Add(seasonRetry)
			return false, f.next, err
		}
		if o.offeredNext(due, at); offered {
			return true, next, nil
		}
	}
}

// offeredNext notes when what was found is offered next, zero for never.
func (o *AtOne) offeredNext(found titleFound, at time.Time) {
	if at.IsZero() {
		delete(o.titles, found)
	} else {
		o.titles[found].next = at
	}
}

// seasonAtOne looks for the missing episodes of a season with one search. What there is goes
// to the turn of the season, which takes only what it would take by itself: of a show that
// gets its episodes by itself, and NZBs while seasons get them.
func (t *Seasons) seasonAtOne(ctx context.Context, season seasonKey, of OneSource, now time.Time) (end listedSeason, asked bool, err error) {
	o, s := t.One, t.One.Service
	pass := func(why Passed) (listedSeason, bool, error) {
		return listedSeason{walkEnd: walkEnd{passed: why}}, false, nil
	}
	if s.ReviewSeason == nil || s.Season == nil || s.CatalogTitle == nil {
		return end, false, ErrSearchFailed
	}
	numbers, err := s.numbers(ctx, season.show)
	if err != nil {
		return end, false, err
	}
	var members, missing []seasonEpisode
	var takes bool
	if err := s.Store.snapshot(ctx, func(st *Store) (err error) {
		if members, err = st.seasonKeeps(ctx, season, nil, numbers); err != nil {
			return err
		}
		if missing, err = st.withoutCopy(ctx, slices.Clone(members)); err != nil {
			return err
		}
		takes, err = st.showTakes(ctx, season.show)
		return err
	}); err != nil {
		return end, false, err
	}
	switch {
	case len(members) == 0 || !takes:
		return pass(PassedUnwanted)
	case len(missing) == 0:
		return pass(PassedCopied)
	}
	missing = slices.DeleteFunc(missing, func(e seasonEpisode) bool { return !of.MayAsk(e.keep.Asker()) })
	if len(missing) == 0 || !of.Torrents && !(of.NZBs && t.nzbs) {
		return pass(PassedNoSource)
	}
	if missing, _, err = s.Store.vacant(ctx, missing); err != nil {
		return end, false, err
	}
	if len(missing) == 0 {
		return pass(PassedBusy)
	}
	if missing, _ = s.rankedEpisodes(ctx, season, nil, missing); len(missing) == 0 {
		return pass(PassedNotOut)
	}
	search, answers, done, err := o.searching(ctx, of.ID, seasonAutoDeadline)
	if err != nil {
		return end, false, err
	}
	defer done()
	asks := make([]core.KeepSeasonEpisode, len(missing))
	for i, e := range missing {
		asks[i] = core.KeepSeasonEpisode{Title: e.title, KeepAsker: e.keep.Asker()}
	}
	var later func(core.Release) (core.Release, bool)
	if o.Later != nil && t.nzbs {
		later = o.Later()
	}
	var found []core.KeepSeasonReview // with what is offered of each, and no more
	err = guarded(func() error {
		return s.ReviewSeason(search, asks, func(r core.KeepSeasonReview) error {
			found = append(found, core.KeepSeasonReview{KeepReview: offeredOf(r.KeepReview, later)})
			return nil
		})
	})
	switch {
	case ctx.Err() != nil:
		return end, true, ctx.Err()
	case answers.Noted() && !answers.Answered():
		return listedSeason{silent: answers}, wasAsked(answers), nil
	case err != nil:
		return end, true, err
	case len(found) != len(asks):
		return end, true, ErrSearchFailed
	case !answers.Noted():
		return pass(PassedNoSource)
	}
	gaps := (&Feeds{PackEpisodes: s.PackEpisodes}).gaps(ctx, asks, found)
	f := foundSeason{source: of.ID, at: now}
	for i, r := range found {
		if len(r.Eligible) == 0 {
			continue
		}
		f.episodes = append(f.episodes, foundEpisode{keep: missing[i].keep.ID, as: asks[i].KeepAsker, about: StoryOf(asks[i].Title), review: r, lacking: gaps[i]})
	}
	if len(f.episodes) > 0 {
		if o.seasons == nil {
			o.seasons = map[seasonKey][]foundSeason{}
		}
		o.seasons[season] = append(slices.DeleteFunc(o.seasons[season], func(f foundSeason) bool { return f.source == of.ID }), f)
		delete(t.hints.looked, season) // it was not looked at with this
		t.hints.hint(season, now)
		end.began = true
	}
	return end, true, nil
}

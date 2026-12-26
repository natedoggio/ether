package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The season search nobody asked for: SearchSeason's search, store and ranking
// (seasons.go), once an episode of a season is missing and due, with few
// requests (core.WithFewRequests) and never at a person's cost. What it finds is
// ranked for every kept episode of the season without a copy, for it replaces the
// lists of them all, but it is counted only for those that were due. It does not
// start while a person's search runs or rests, nor while a list a person's
// search made can be picked from, because a search that finds something
// replaces the lists of the whole season. A person's press takes its place at
// any time: it then finds itself replaced when it ends, and stores nothing.
//
// One follows the other without a pause. What they may ask is up to each source's
// day (Keep's share of it) and the pace of its host, and nobody waits for them: they
// have a loop of their own.

const (
	// seasonAutoStep is the keep version that adds what is said of searches in
	// the background. Until then a press works as before and there are none.
	seasonAutoStep = 38
	// seasonUnaskedStep says by version which of its sources could not be asked. Its column
	// is there, and counts as there, before a server listens.
	seasonUnaskedStep = 60
	// seasonAutoDeadline and seasonAutoTitles are what seasonDeadline and seasonTitles are
	// for a person's search. Nobody waits for this one, and a season of a thousand
	// episodes takes minutes to rank. It holds nothing meanwhile: no lock, no
	// transaction, and the sources have answered before. A Play goes first.
	seasonAutoDeadline = 5 * time.Minute
	seasonAutoTitles   = time.Minute
	// maxSeasonTries searches in a row that rank an episode with no source's
	// answer count as one that did.
	maxSeasonTries = 7
	// maxSeasonSearches is how many searches with an answer an episode gets.
	maxSeasonSearches = 3
	// unaskedFor is how long a season waits at most when no source could be
	// asked, and unaskedHeld when one can be later and does not say when.
	unaskedFor  = 24 * time.Hour
	unaskedHeld = time.Hour
)

func init() {
	// Of an episode: searches is how many searches that a source answered
	// ranked it, a person's too, and searched_at when the last ended; tries is how
	// many in the background ended for it since without such an answer, and
	// tried_at when the last did (SeasonWait).
	//
	// Of a season: automatic says that its last search was one in the background;
	// unasked_until is not read any more (seasonUnaskedStep). When the last of those began, and when a person's
	// search made the season's lists, is there since keep/31.
	store.Register("keep", seasonAutoStep, `
ALTER TABLE keep_season_candidates ADD COLUMN searches INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_season_candidates ADD COLUMN searched_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_season_candidates ADD COLUMN tries INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_season_candidates ADD COLUMN tried_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_season_searches ADD COLUMN automatic INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_season_searches ADD COLUMN unasked_until BIGINT NOT NULL DEFAULT 0;
`)

	// Of an episode in one version: unasked_until is until when it is not searched for because
	// none of the sources of its profile could be asked by the last search with that, -1 for
	// until there is one. The versions of an episode can have different sources.
	store.Register("keep", seasonUnaskedStep, `ALTER TABLE keep_season_candidates ADD COLUMN unasked_until BIGINT NOT NULL DEFAULT 0;`)
}

// SeasonWait is what decides when a missing episode is searched for next.
type SeasonWait struct {
	Out  time.Time // since when it is out, or known to be; zero while it is not
	Kept time.Time
	// Searches ranked it with a source's answer, the last at Searched; since
	// then Tries began without one, the last at Tried.
	Searches int
	Searched time.Time
	Tries    int
	Tried    time.Time
	// Unasked is until when no source can be asked, as the last search found.
	// That one is not counted. NoSource: it found that there is none at all, so
	// there is no other before one is added.
	// It is also until when one can be asked that the last search went without, when that one
	// found nothing for the episode.
	Unasked  time.Time
	NoSource bool
}

// settled counts maxSeasonTries without an answer as one search with one.
func (w SeasonWait) settled() SeasonWait {
	if w.Tries >= maxSeasonTries {
		w.Searches, w.Searched, w.Tries, w.Tried = w.Searches+1, w.Tried, 0, time.Time{}
	}
	return w
}

// spent reports whether the episode was searched for often enough.
func (w SeasonWait) spent() bool { return w.settled().Searches >= maxSeasonSearches }

// after is w once a search has ended at at: with a source's answer that was
// ranked for the episode, or without.
func (w SeasonWait) after(answered bool, at time.Time) SeasonWait {
	w = w.settled()
	if answered {
		w.Searches, w.Searched, w.Tries, w.Tried = w.Searches+1, at, 0, time.Time{}
	} else {
		w.Tries, w.Tried = w.Tries+1, at
	}
	return w
}

// Next is when a search in the background is due for the episode, the latest of
// these: when it was kept if it was out by then, else a day after it is out; then 3 and 4 days
// after the search before. One that no source answered is repeated after an
// hour, then six, then daily, and one that could ask nobody when the first
// source can be asked again (Unasked). False when there is none any more.
func (w SeasonWait) Next() (time.Time, bool) {
	if w.Out.IsZero() || w.NoSource || w.spent() {
		return time.Time{}, false
	}
	w = w.settled()
	const day = 24 * time.Hour
	at := w.Kept
	if w.Out.After(w.Kept) {
		at = w.Out.Add(day)
	}
	var retry time.Time
	switch w.Tries {
	case 0:
	case 1:
		retry = w.Tried.Add(time.Hour)
	case 2:
		retry = w.Tried.Add(6 * time.Hour)
	default:
		retry = w.Tried.Add(day)
	}
	var again time.Time
	switch w.Searches {
	case 1:
		again = w.Searched.Add(3 * day)
	case 2:
		again = w.Searched.Add(4 * day)
	}
	for _, t := range []time.Time{again, retry, w.Unasked} {
		if t.After(at) {
			at = t
		}
	}
	return at, true
}

// What became of a season search in the background.
const (
	SeasonAnswered   = "answered"   // at least one source answered
	SeasonUnanswered = "unanswered" // none did
	SeasonUnasked    = "unasked"    // none could be asked (Why)
	SeasonReplaced   = "replaced"   // somebody else's search took its place, and it stored nothing
)

// UnaskedNoSource is why no source could be asked when none refused: none of those that the
// settings leave for it knows the title.
const UnaskedNoSource = "no-source"

// MissingEpisode is an episode in one version that a season is searched for: out since Out, or
// known to be (zero while it is not), and kept since Kept. Keep is its row, and only that is
// searched for: another version of the episode can rest, or have a copy or a pick.
type MissingEpisode struct {
	Keep      int64
	Key       core.RatingKey
	Out, Kept time.Time
}

// SeasonSearch is what a season search in the background did.
type SeasonSearch struct {
	// Started is false when it was not its time. NotBefore is when to ask
	// again, then and when no source could be asked; zero then is never.
	Started   bool
	NotBefore time.Time
	Outcome   string
	// Why has the kinds of the sources' refusals (core's KeepCoverage), and
	// UnaskedNoSource when none could be asked and none refused.
	Why []string
	// Ranked are the missing episodes that were due and that the search was ranked
	// for, with a list or with nothing found, whether a source answered (Outcome)
	// or not; NotRanked are the others.
	Ranked, NotRanked []core.RatingKey
	// HeldBack are the sources it went without because they were held back
	// (core.SourceAnswers.HeldBack), if it found nothing for an episode that was due.
	HeldBack []string
}

// SearchSeasonAuto searches a season in the background once some of its missing
// episodes are due (SeasonWait.Next), and ranks what it finds for all of them:
// those due, the longest first, then the others without a copy. One that it had no
// time for counts as one that no source answered for. The caller leads
// (Store.AsLeader) and asks for one season at a time. It starts only while the season is as the caller saw it (seen, the marks
// of keep_seasons), else it is ErrStale, and its end is written only by the same
// leader. What a search did not find is no error.
func (s Service) SearchSeasonAuto(ctx context.Context, show core.RatingKey, number int, seen int64, missing []MissingEpisode) (SeasonSearch, error) {
	if s.ReviewSeason == nil || s.Season == nil || s.CatalogTitle == nil {
		return SeasonSearch{}, ErrSearchFailed
	}
	if ok, err := s.Store.applied(ctx, "keep", 22, seasonStep, seasonAutoStep, seasonTurnStep); err != nil || !ok {
		return SeasonSearch{}, cmp.Or(err, ErrPending)
	}
	ctx, done, ok := s.enter(ctx)
	if !ok {
		return SeasonSearch{}, ErrClosing
	}
	defer done()
	ctx, stop := context.WithTimeout(ctx, seasonAutoDeadline)
	defer stop()
	season := seasonKey{show, number}
	numbers, err := s.numbers(ctx, show)
	if err != nil {
		return SeasonSearch{}, err
	}
	auto := &automaticStart{missing: missing, seen: seen, covers: s.Covers}
	id := rand.Text()
	_, reserved, err := s.Store.startSeason(ctx, season, id, nil, numbers, auto, nil)
	if err != nil || !reserved {
		out := SeasonSearch{NotBefore: auto.notBefore}
		for _, m := range missing {
			if !slices.Contains(out.NotRanked, m.Key) {
				out.NotRanked = append(out.NotRanked, m.Key)
			}
		}
		return out, err
	}
	out := SeasonSearch{Started: true}
	episodes, late := s.rankedEpisodes(ctx, season, nil, slices.Concat(auto.chosen, auto.beside))
	if !slices.ContainsFunc(episodes, auto.due) { // none that it would be counted for
		err = s.Store.finishSeason(ctx, season, id, seasonEnd{auto: auto, several: auto.several})
	} else {
		var end seasonEnd
		end, _, err = s.runSeason(ctx, season, id, seasonEnd{auto: auto, several: auto.several, others: auto.others, episodes: episodes, late: late})
		if out.Why = end.answers.Refusals(); end.noSource() {
			out.Why = []string{UnaskedNoSource}
		}
		out.HeldBack = end.without
	}
	out.Outcome, out.NotBefore = auto.outcome, auto.notBefore
	reached := map[core.RatingKey]bool{}
	for _, e := range episodes {
		reached[e.keep.TitleKey] = reached[e.keep.TitleKey] || e.reached && auto.due(e)
	}
	told := map[core.RatingKey]bool{}
	for _, m := range missing {
		if told[m.Key] {
			continue
		}
		if told[m.Key] = true; reached[m.Key] {
			out.Ranked = append(out.Ranked, m.Key)
		} else {
			out.NotRanked = append(out.NotRanked, m.Key)
		}
	}
	return out, err
}

// automaticStart is what startSeason needs and says of a search in the
// background.
type automaticStart struct {
	missing   []MissingEpisode
	chosen    []seasonEpisode // those due, which it is counted for
	beside    []seasonEpisode // the season's others without a copy: ranked too
	several   bool            // some of the season's episodes are kept in several versions
	others    []int64         // those that nobody is asked for (seasonEnd.others)
	notBefore time.Time       // of a start that was refused, or a search that could ask nobody
	seen      int64
	outcome   string                                               // of the search, once its end is stored
	covers    func(asked []core.KeepAsker, as core.KeepAsker) bool // Service.Covers
	covered   map[core.KeepAsker]bool                              // what asks found
}

// due reports whether the search is one for e.
func (a *automaticStart) due(e seasonEpisode) bool {
	return slices.ContainsFunc(a.chosen, func(c seasonEpisode) bool { return c.keep.ID == e.keep.ID })
}

// asks reports whether the search asks all the sources of that version: it is for the version,
// or for others that may use as much. A person's is for all.
func (a *automaticStart) asks(as core.KeepAsker) bool {
	if a == nil {
		return true
	}
	yes, known := a.covered[as]
	if !known {
		asked := askersOf(a.chosen)
		yes = slices.Contains(asked, as) || a.several && a.covers != nil && a.covers(asked, as)
		if a.covered == nil {
			a.covered = map[core.KeepAsker]bool{}
		}
		a.covered[as] = yes
	}
	return yes
}

// askersOf are the versions and profiles of the episodes, each once.
func askersOf(episodes []seasonEpisode) (of []core.KeepAsker) {
	for _, e := range episodes {
		if as := e.keep.Asker(); !slices.Contains(of, as) {
			of = append(of, as)
		}
	}
	return of
}

// seasonStarts is when a season was last searched, and for whom.
type seasonStarts struct {
	state              string
	automatic          bool // the last search was one in the background
	started, forPerson int64
	choices            bool // its list has a release to choose
}

// runs reports whether the last search still does. One of a server that
// stopped has ended with its deadline.
func (q seasonStarts) runs(now time.Time) bool {
	most, _ := seasonTime(q.automatic)
	age := now.Sub(fromMS(q.started))
	return q.state == SeasonSearching && age >= 0 && age < most
}

// free is until when the season's searches keep one in the background from
// starting, zero when they do not.
func (q seasonStarts) free(now time.Time) (until time.Time) {
	hold := func(from int64, d time.Duration) {
		if at := fromMS(from); from != 0 && !now.Before(at) && now.Before(at.Add(d)) && at.Add(d).After(until) {
			until = at.Add(d)
		}
	}
	if q.runs(now) {
		most, _ := seasonTime(q.automatic)
		hold(q.started, most)
	}
	if !q.automatic {
		hold(q.started, seasonRest)
	}
	hold(q.forPerson, candidateWindow)
	return until
}

// listStart is what keeps a search of the season for a list of titles from starting: a
// person's one, until notBefore, or answered if that has just told what there is.
type listStart struct {
	notBefore time.Time
	answered  bool
}

// forList is what the season's searches are to one for a list. Such a one, or one in the
// background, that has begun and not ended was cut off: both are the leader's. A person's
// one that found nothing, as when no source answered, leaves nothing to choose from.
func (q seasonStarts) forList(now time.Time) (l listStart) {
	if q.automatic {
		q.state = ""
	}
	if !q.choices {
		q.forPerson = 0
	}
	l.notBefore = q.free(now)
	age := now.Sub(fromMS(q.started))
	l.answered = !q.automatic && q.choices && q.state == SeasonDone && age >= 0 && age < seasonRest
	return l
}

// seasonStarts reads the season's row; empty before its first search or before
// the step.
func (s *Store) seasonStarts(ctx context.Context, season seasonKey) (q seasonStarts, err error) {
	if ok, err := s.applied(ctx, "keep", seasonAutoStep); err != nil || !ok {
		return q, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT state,automatic,started_at,person_listed_at,
 EXISTS(SELECT 1 FROM keep_season_candidates c WHERE c.show_key=s.show_key AND c.season=s.season AND c.choices NOT IN ('','null','[]')) FROM keep_season_searches s WHERE show_key=? AND season=?`,
		season.show, season.season).Scan(&q.state, &q.automatic, &q.started, &q.forPerson, &q.choices)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return q, err
}

// unaskedSQL is until when no source can be asked for the episode of the row c: unasked_until,
// and nothing once it has another profile.
const unaskedSQL = `CASE WHEN c.profile=(SELECT profile FROM keep_titles WHERE id=c.keep_id) THEN c.unasked_until ELSE 0 END`

// SeasonWaits is what the searches of a season so far say of its kept episodes, by
// their keeps, without Out and Kept. One that was part of none is missing. Each version of
// an episode has its own: one that came later was not part of what was searched before.
// That no source could be asked was said of the profile that it had then (unaskedSQL).
func (s *Store) SeasonWaits(ctx context.Context, show core.RatingKey, number int) (map[int64]SeasonWait, error) {
	out := map[int64]SeasonWait{}
	err := s.each(ctx, `SELECT c.keep_id,c.searches,c.searched_at,c.tries,c.tried_at,`+unaskedSQL+` FROM keep_season_candidates c WHERE c.show_key=? AND c.season=?`, func(rows *sql.Rows) error {
		var keep int64
		var w SeasonWait
		var searched, tried, unasked int64
		err := rows.Scan(&keep, &w.Searches, &searched, &w.Tries, &tried, &unasked)
		w.Searched, w.Tried, w.Unasked, w.NoSource = fromMS(searched), fromMS(tried), fromMS(max(unasked, 0)), unasked < 0
		out[keep] = w
		return err
	}, show, number)
	return out, err
}

// chooseDue chooses those of the missing episodes that a search that starts now
// is for, and those beside them. Without one it says when the first is due. Of an episode it is
// for the versions that are named, and counts for them alone.
func (s *Store) chooseDue(ctx context.Context, season seasonKey, auto *automaticStart, kept []seasonEpisode, now time.Time) (bool, error) {
	waits, err := s.SeasonWaits(ctx, season.show, season.season)
	if err != nil {
		return false, err
	}
	at := make(map[int64]seasonEpisode, len(kept))
	for _, e := range kept {
		at[e.keep.ID] = e
	}
	due := map[int64]time.Time{}
	known := false
	for _, m := range auto.missing {
		e, there := at[m.Keep]
		delete(at, m.Keep) // named twice, it is searched for once
		known = known || there
		if !there || !e.served {
			continue // nothing is searched for it, and no try counts
		}
		w := waits[m.Keep]
		w.Out, w.Kept = m.Out, m.Kept
		next, ok := w.Next()
		if !ok {
			continue
		}
		if next.After(now) {
			if auto.notBefore.IsZero() || next.Before(auto.notBefore) {
				auto.notBefore = next
			}
			continue
		}
		due[m.Keep] = next
		auto.chosen = append(auto.chosen, e)
	}
	if !known {
		return false, ErrNotFound
	}
	if len(auto.chosen) == 0 {
		return false, nil
	}
	auto.notBefore, auto.covered = time.Time{}, nil
	slices.SortStableFunc(auto.chosen, func(a, b seasonEpisode) int { return due[a.keep.ID].Compare(due[b.keep.ID]) })
	auto.several = inVersions(kept)
	rest, err := s.withoutCopy(ctx, slices.DeleteFunc(slices.Clone(kept), func(e seasonEpisode) bool {
		asks := auto.asks(e.keep.Asker())
		return auto.due(e) || asks && !e.served || !asks && !auto.several
	}))
	// No source is asked for one beside them that is not asked for these too.
	auto.beside, auto.others = nil, nil
	for _, e := range rest {
		if auto.asks(e.keep.Asker()) {
			auto.beside = append(auto.beside, e)
		} else {
			auto.others = append(auto.others, e.keep.ID)
		}
	}
	return true, err
}

// inVersions reports whether some of the episodes are kept in a further version.
func inVersions(kept []seasonEpisode) bool {
	return slices.ContainsFunc(kept, func(e seasonEpisode) bool { return e.keep.Slot != AutoSlot })
}

// vacant are those of the episodes that a copy may be bound to (Vacancies), which are all that
// Keep searches for by itself: not one with a pick that waits or failed, a job at work or an
// open add.
func (s *Store) vacant(ctx context.Context, missing []seasonEpisode) (free, left []seasonEpisode, err error) {
	var ids []int64
	for _, e := range missing {
		ids = append(ids, e.keep.ID)
	}
	may, err := s.Vacancies(ctx, ids)
	for _, e := range missing {
		if _, ok := may[e.keep.ID]; ok {
			free = append(free, e)
		} else {
			left = append(left, e)
		}
	}
	return free, left, err
}

// hasCopySQL is whether the title of a binding b has a copy, and is not to get
// another release for one that it lost.
const hasCopySQL = `b.hold_id IS NOT NULL AND NOT ` + anotherSQL

// withoutCopy are those of the kept episodes that have none.
func (s *Store) withoutCopy(ctx context.Context, kept []seasonEpisode) ([]seasonEpisode, error) {
	var ids []int64
	for _, e := range kept {
		ids = append(ids, e.keep.ID)
	}
	has := map[int64]bool{}
	err := inChunks(ids, func(in string, args []any) error {
		return s.each(ctx, `SELECT b.keep_id FROM keep_bindings b WHERE b.keep_id`+in+` AND `+hasCopySQL, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			has[id] = true
			return err
		}, args...)
	})
	return slices.DeleteFunc(kept, func(e seasonEpisode) bool { return has[e.keep.ID] }), err
}

// countSeason is what the search that ended at at makes of the episodes' counts.
// One with an answer counts for those it was ranked for, a person's too. One in
// the background counts only for those that were due: it is a try for each that it
// was not ranked for or had no answer for, be it that only sources answered that its
// profile may not use, and nothing for one whose own sources could not be asked, nor for one
// that it found nothing for while a source of its profile was held back (goneWithout). Neither counts
// for one whose profile has no source that its season is searched at: a person's can still list
// what no job of its season takes.
// With nothing found and a source missing it is a try too, unless there was one before:
// such a search is repeated once.
func (s *Store) countSeason(ctx context.Context, season seasonKey, end seasonEnd, same []seasonEpisode, at time.Time) (map[int64]SeasonWait, error) {
	out := map[int64]SeasonWait{}
	if end.auto != nil && end.unasked() {
		return out, nil
	}
	waits, err := s.SeasonWaits(ctx, season.show, season.season)
	if err != nil {
		return nil, err
	}
	if end.auto != nil {
		for _, e := range end.auto.chosen {
			if _, without := end.held[e.keep.ID]; !without && !end.unaskedFor(e.keep.Asker()) {
				out[e.keep.ID] = waits[e.keep.ID].after(false, at)
			}
		}
	}
	for _, e := range same {
		if _, without := end.held[e.keep.ID]; !without && e.reached && e.served && !e.silent && end.answered() && !end.unaskedFor(e.keep.Asker()) && (end.auto == nil || end.auto.due(e)) {
			w := waits[e.keep.ID].settled()
			out[e.keep.ID] = w.after(!e.lacked || w.Tries > 0, at)
		}
	}
	return out, nil
}

// goneWithout notes the episodes that were due and that a search in the background found
// nothing for while a source of their profile was held back, by its pace, its share of a day
// or a pause that it asked for: that was no search for them, and they are due again when the
// first of those can be asked. A source that failed holds nothing up.
func (e *seasonEnd) goneWithout() {
	for _, ep := range e.episodes {
		own := e.own[ep.keep.Asker()]
		if !ep.reached || ep.silent || ep.found || own == nil || !own.Answered() || !e.auto.due(ep) {
			continue
		}
		ids, until := own.HeldBack()
		if len(ids) == 0 {
			continue
		}
		if e.held == nil {
			e.held = map[int64]time.Time{}
		}
		e.held[ep.keep.ID] = until
		for _, id := range ids {
			if !slices.Contains(e.without, id) {
				e.without = append(e.without, id)
			}
		}
	}
}

// noSource reports that the search could ask nobody because there is no source
// for it.
func (e seasonEnd) noSource() bool {
	return e.unasked() && !slices.ContainsFunc(slices.Collect(maps.Values(e.own)), func(a *core.SourceAnswers) bool { return !noSourceIn(a) })
}

// noSourceIn reports that nobody could be asked because there is no source: none can be
// asked at another time, and none said why not.
func noSourceIn(a *core.SourceAnswers) bool {
	unasked, held, _ := a.Unasked()
	return unasked && !held && len(a.Refusals()) == 0
}

// unaskedUntil is until when nothing is searched for with a profile of whose sources, a, a
// search at now could ask none, zero if it could: when the first can be asked, at the latest
// after unaskedFor, and -1 for until there is a new one (noSourceIn).
func unaskedUntil(a *core.SourceAnswers, now time.Time) int64 {
	unasked, held, until := a.Unasked()
	switch most := now.Add(unaskedFor); {
	case !unasked:
		return 0
	case noSourceIn(a):
		return -1
	case held && until.IsZero():
		until = now.Add(unaskedHeld)
	case !held || until.After(most):
		until = most
	}
	return ms(until)
}

// outcome is what became of a search in the background that nobody replaced.
func (e seasonEnd) outcome() string {
	switch {
	case e.unasked():
		return SeasonUnasked
	case e.answered():
		return SeasonAnswered
	}
	return SeasonUnanswered
}

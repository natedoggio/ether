package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SearchFor is what a person wants searched for: titles by their keys, or with Query all
// that the kept list shows for it. A show is all of its seasons.
type SearchFor struct {
	Titles []core.RatingKey
	Query  *ListQuery
	// Source is an indexer, by its ID: all that misses its copy is looked for there, and
	// neither of the others counts. Unsaved is one that has no ID yet, for a preview.
	Source  string
	Unsaved *OneSource
}

// ofOne reports whether it is for one source.
func (of SearchFor) ofOne() bool { return of.Source != SearchMany || of.Unsaved != nil }

// SourceShare is how many searches a list of titles may make in a day at a source.
type SourceShare struct {
	ID, Name string
	Day      int
}

// SearchPreview is what a search for many titles would come to, as far as that is known
// without asking anybody.
type SearchPreview struct {
	Films, Episodes, Seasons int
	Listed                   int            // of these, how many are in the list already
	Ahead                    int            // how many are in it in all, which go before the others
	Passed                   map[Passed]int // and how many it would pass over
	Gone                     int            // how many more were named that are not kept
	Unread                   int            // how many there was no time to look at
	// NotAuto is how many episodes miss a copy that nothing is looked for at one source:
	// their show does not get any by itself.
	NotAuto int
	Sources []SourceShare
}

// Searches is how many searches there would be at most, for each source one or a few
// requests.
func (p SearchPreview) Searches() int {
	n := p.Films + p.Episodes + p.Seasons - p.Listed
	for _, passed := range p.Passed {
		n -= passed
	}
	return max(0, n)
}

// Days is about how many days the list takes at s, with what is ahead. It is by the same share
// that the search is held to (core.KeepShare). It takes longer where something else of Keep, or
// playing, uses up a part of the day, and where a search is more than one request; and less
// where not all of the titles are searched for at s. s.Day is not 0.
func (p SearchPreview) Days(s SourceShare) int { return (p.Ahead + p.Searches() + s.Day - 1) / s.Day }

// previewLooks is how long a preview reads what it is asked about. A show that it does not
// come to is one of those that were not looked at (Unread), whatever seasons it has.
const previewLooks = 4 * time.Second

// askedTitle is a title for the list, with the rows of its versions or of its episodes.
type askedTitle struct {
	WalkTitle
	rows   []askedRow
	other  bool             // it is known to be none that the one source is asked for
	each   int              // how many episodes of the season miss a copy and go one by one, as far as known
	show   bool             // it is of a show that is kept
	auto   bool             // which gets its episodes by itself
	misses []core.RatingKey // the season's that miss a copy
}

type askedRow struct {
	keep    int64
	as      core.KeepAsker
	copied  bool
	picked  bool // a person chose its copy
	unasked bool // it is from Usenet, and nobody has asked for it yet (NZBUnasked)
}

func (t askedTitle) missing() bool {
	return slices.ContainsFunc(t.rows, func(r askedRow) bool { return !r.copied })
}

// PreviewSearch says what BeginSearch would do.
func (s Service) PreviewSearch(ctx context.Context, p Principal, of SearchFor) (out SearchPreview, err error) {
	if !p.allows("sources.manage") {
		return out, ErrForbidden
	}
	until := time.Now().Add(previewLooks)
	var one OneSource
	var titles []askedTitle
	if of.ofOne() {
		if one, err = s.oneSource(ctx, of); err != nil {
			return out, err
		}
		titles, out.NotAuto, out.Unread, err = s.missing(ctx, one, until)
	} else {
		titles, out.Gone, out.Unread, err = s.asked(ctx, of, until)
	}
	if err != nil {
		return out, err
	}
	out.Passed = map[Passed]int{}
	listed := map[WalkTitle]bool{}
	if err := s.Store.each(ctx, `SELECT title_key,season FROM keep_walk_titles WHERE source=?`, func(rows *sql.Rows) error {
		var t WalkTitle
		err := rows.Scan(&t.Key, &t.Season)
		listed[t] = true
		return err
	}, of.Source); err != nil {
		return out, err
	}
	if of.Unsaved != nil {
		clear(listed)
	}
	out.Ahead = len(listed)
	var look []askedTitle
	for _, t := range titles {
		switch {
		case t.each > 0 && !listed[t.WalkTitle] && !of.ofOne():
			out.Episodes += t.each
		case t.Season != 0:
			out.Seasons++
		case t.Key.Kind() == core.KindMovie:
			out.Films++
		default:
			out.Episodes++
		}
		if listed[t.WalkTitle] {
			out.Listed++
		} else if of.ofOne() {
			if !one.serves(t) {
				out.Passed[PassedNoSource]++
			}
		} else if !t.missing() {
			look = append(look, t)
		}
	}
	if err := s.previewCopies(ctx, look, until, &out); err != nil {
		return out, err
	}
	switch {
	case !of.ofOne() && s.ListShares != nil:
		out.Sources, err = s.ListShares(ctx)
	case one.Limited:
		out.Sources = []SourceShare{{ID: one.ID, Name: one.Name, Day: one.Day}}
	}
	return out, err
}

// oneSource is the source that of names.
func (s Service) oneSource(ctx context.Context, of SearchFor) (OneSource, error) {
	switch {
	case of.Unsaved != nil:
		return *of.Unsaved, nil
	case s.Source == nil:
		return OneSource{}, ErrSourceGone
	}
	return s.Source(ctx, of.Source)
}

// serves reports whether anything can come from it for the title, in some version that
// misses a copy: it can have what is taken for that, and may be asked. A special that only
// its show keeps has neither a job nor a turn that would take it.
func (o OneSource) serves(t askedTitle) bool {
	return o.takes() && !t.other && !(t.show && t.Season == 0) && slices.ContainsFunc(t.rows, func(r askedRow) bool { return !r.copied && o.MayAsk(r.as) })
}

// missing are the titles that miss a copy and are looked for at the source one: seasons, then
// films and episodes, and of both first what people keep, then what only lists do. An episode
// that is kept by itself is one of its own, and not of its season. notAuto is how many
// episodes it leaves out, for their show gets none by itself.
func (s Service) missing(ctx context.Context, one OneSource, until time.Time) (titles []askedTitle, notAuto, unread int, err error) {
	all, _, unread, err := s.asked(ctx, SearchFor{Query: &ListQuery{missing: true}, Unsaved: &one}, until)
	if err != nil {
		return nil, 0, 0, err
	}
	all = slices.DeleteFunc(all, func(t askedTitle) bool { return !t.missing() })
	single, own := map[core.RatingKey]bool{}, map[int64]bool{} // and by their keeps
	for _, t := range all {
		if !t.show {
			single[t.Key] = true
			for _, r := range t.rows {
				own[r.keep] = true
			}
		}
	}
	for _, t := range all {
		if t.show {
			if t.misses = slices.DeleteFunc(t.misses, func(key core.RatingKey) bool { return single[key] }); len(t.misses) == 0 {
				continue
			} else if !t.auto {
				notAuto += len(t.misses)
				continue
			}
			t.rows = slices.DeleteFunc(t.rows, func(r askedRow) bool { return own[r.keep] })
		}
		if one.Anime && s.StoredTitle != nil {
			if !until.IsZero() && time.Now().After(until) {
				unread++
				continue
			}
			is, err := s.StoredTitle(ctx, t.Key)
			if ctx.Err() != nil {
				return nil, 0, 0, ctx.Err()
			}
			t.other = err == nil && is != nil && !is.IsAnime()
		}
		titles = append(titles, t)
	}
	rank := map[core.RatingKey]int{}
	for _, of := range []struct {
		query  string
		season bool
	}{{keptShowRankSQL, true}, {titleRankSQL, false}} {
		query, err := s.Store.ranked(ctx, of.query)
		if err != nil {
			return nil, 0, 0, err
		}
		keys := map[core.RatingKey]bool{}
		for _, t := range titles {
			if (t.Season != 0) == of.season {
				keys[t.Key] = true
			}
		}
		if err := inChunks(slices.Sorted(maps.Keys(keys)), func(in string, args []any) error {
			return s.Store.each(ctx, query+in, func(rows *sql.Rows) error {
				var key core.RatingKey
				var n int
				err := rows.Scan(&key, &n)
				rank[key] = n
				return err
			}, args...)
		}); err != nil {
			return nil, 0, 0, err
		}
	}
	slices.SortStableFunc(titles, func(a, b askedTitle) int {
		return cmp.Or(cmp.Compare(min(b.Season, 1), min(a.Season, 1)), cmp.Compare(rank[a.Key], rank[b.Key]))
	})
	return titles, notAuto, unread, nil
}

// previewCopies counts those of the titles, which miss nothing, that the list would pass
// over, and why.
func (s Service) previewCopies(ctx context.Context, titles []askedTitle, until time.Time, out *SearchPreview) error {
	for part := range slices.Chunk(titles, 64) {
		if time.Now().After(until) {
			out.Unread += len(part)
			continue
		}
		var keeps []int64
		for _, t := range part {
			for _, r := range t.rows {
				if !r.picked {
					keeps = append(keeps, r.keep)
				}
			}
		}
		copies, err := s.Store.HeldCopies(ctx, keeps)
		if err != nil {
			return err
		}
		held := map[int64]HeldCopy{}
		for _, c := range copies {
			held[c.KeepID] = c
		}
		for _, t := range part {
			var why Passed
			for _, r := range t.rows {
				is := PassedChosen
				if !r.picked {
					is = s.passesCopy(ctx, held[r.keep])
				}
				if why = cmp.Or(why, is); is == "" {
					why = ""
					break
				}
			}
			if why != "" {
				out.Passed[why]++
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

// passesCopy is why no better copy than c would be looked for, empty if one would. c is
// empty for one that is not there as it was read: its turn tells.
func (s Service) passesCopy(ctx context.Context, c HeldCopy) Passed {
	if c.KeepID == 0 {
		return ""
	}
	if s.Target == nil || s.StoredTitle == nil {
		return PassedUnknown
	}
	if _, hidden := ShownName(c.Copy.Name); hidden {
		return PassedUnknown
	}
	t, err := s.StoredTitle(ctx, c.TitleKey)
	if err != nil || t == nil {
		return PassedUnknown
	}
	target, err := s.Target(t, c.Profile, c.Copy.Name)
	switch {
	case err != nil || target.State == core.KeepTargetUnknown:
		return PassedUnknown
	case target.State == core.KeepTargetReached:
		return PassedTarget
	case target.State == core.KeepTargetOff:
		return PassedOff
	}
	return ""
}

// BeginSearch has titles searched for (SearchTitles), or looked for at one source: only if
// that can be asked, and those for which something can come from there.
func (s Service) BeginSearch(ctx context.Context, p Principal, of SearchFor) (w Walk, added int, err error) {
	if !p.allows("sources.manage") {
		return Walk{}, 0, ErrForbidden
	}
	var asked []askedTitle
	if of.ofOne() {
		var one OneSource
		if one, err = s.oneSource(ctx, SearchFor{Source: of.Source}); err != nil {
		} else if !one.On {
			err = ErrSourceOff
		} else if one.never() {
			err = ErrSourceDay
		} else if asked, _, _, err = s.missing(ctx, one, time.Time{}); err == nil {
			asked = slices.DeleteFunc(asked, func(t askedTitle) bool { return !one.serves(t) })
		}
	} else {
		asked, _, _, err = s.asked(ctx, of, time.Time{})
	}
	if err != nil {
		return Walk{}, 0, err
	}
	titles := make([]WalkTitle, len(asked))
	for i, t := range asked {
		titles[i] = t.WalkTitle
	}
	return s.SearchTitles(ctx, p, of.Source, titles)
}

// asked are the titles for the list, each once: films and episodes that are kept by
// themselves, and the seasons of shows. gone is how many of those named are not kept.
// After until, unless it is zero, no more are read, and unread is how many that are.
func (s Service) asked(ctx context.Context, of SearchFor, until time.Time) (out []askedTitle, gone, unread int, err error) {
	if ok, err := s.Store.applied(ctx, "keep", 18, 25, versionStep, walkStep); err != nil || !ok {
		return nil, 0, 0, cmp.Or(err, ErrPending)
	}
	if len(of.Titles) > walkMost {
		return nil, 0, 0, ErrWalkMany
	}
	late := func() bool { return !until.IsZero() && time.Now().After(until) }
	type root struct {
		id  int64
		key core.RatingKey
	}
	var roots []root
	read := func(query string, args ...any) error {
		return s.Store.each(ctx, `SELECT id,title_key FROM keep_titles WHERE version_of IS NULL AND slot='`+AutoSlot+`' AND `+query+` ORDER BY id`, func(rows *sql.Rows) error {
			var r root
			err := rows.Scan(&r.id, &r.key)
			roots = append(roots, r)
			return err
		}, args...)
	}
	only := map[core.RatingKey][]int{} // the seasons that were named of a show
	if of.Query != nil {
		if _, done, err := s.Store.listReads(ctx); err != nil || done == 0 {
			return nil, 0, 0, cmp.Or(err, ErrPending)
		}
		where, args := of.Query.chosen()
		err = read(`id IN (SELECT keep_id FROM keep_list`+where+`)`, args...)
	} else {
		whole := map[core.RatingKey]bool{}
		named := map[core.RatingKey]bool{}
		for _, key := range of.Titles {
			if key.Kind() == core.KindSeason {
				only[key.Parent()] = append(only[key.Parent()], key.Season())
				key = key.Parent()
			} else {
				whole[key] = true
			}
			named[key] = true
		}
		maps.DeleteFunc(only, func(show core.RatingKey, _ []int) bool { return whole[show] })
		for part := range slices.Chunk(slices.Sorted(maps.Keys(named)), 256) {
			if err = read(`title_key IN (`+marks(len(part))+`)`, anys(part)...); err != nil {
				break
			}
		}
		gone = len(named) - len(roots)
	}
	if err != nil {
		return nil, 0, 0, err
	}

	var singles []core.RatingKey
	seasons := map[WalkTitle]bool{}
	for _, r := range roots {
		if r.key.Kind() != core.KindShow {
			singles = append(singles, r.key)
			continue
		}
		if late() {
			unread++
			continue
		}
		its, err := s.askedSeasons(ctx, r.id, r.key, only[r.key])
		if err != nil {
			return nil, 0, 0, err
		}
		for _, t := range its {
			seasons[t.WalkTitle] = true
		}
		out = append(out, its...)
	}
	// The search of a season is for its episodes that somebody keeps by themselves too. At one
	// source these have their own turn, for their jobs.
	singles = slices.DeleteFunc(singles, func(key core.RatingKey) bool {
		return !of.ofOne() && (seasons[WalkTitle{key, 0}] || key.Kind() == core.KindEpisode && !key.Allocated() && seasons[WalkTitle{key.Parent().Parent(), key.Season()}])
	})
	var films []askedTitle
	for part := range slices.Chunk(singles, 256) {
		if late() {
			unread += len(part)
			continue
		}
		rows, err := s.Store.askedRows(ctx, `SELECT id FROM keep_titles WHERE scope='title' AND title_key IN (`+marks(len(part))+`)`, anys(part)...)
		if err != nil {
			return nil, 0, 0, err
		}
		for _, key := range part {
			if its := rows[key]; len(its) > 0 {
				films = append(films, askedTitle{WalkTitle: WalkTitle{Key: key}, rows: its})
			}
		}
	}
	if of.Query != nil && of.Query.missing { // of a show that misses some, the seasons that do
		out = slices.DeleteFunc(out, func(t askedTitle) bool { return !t.missing() })
		// And of the films none that has its copy, which is only to be checked for the first time.
		films = slices.DeleteFunc(films, func(t askedTitle) bool {
			return !t.missing() && slices.ContainsFunc(t.rows, func(r askedRow) bool { return r.unasked })
		})
	}
	return append(films, out...), gone, unread, nil
}

// askedSeasons are the seasons of a kept show with an episode that is wanted, of those in
// only if it is not empty. Specials go one by one: there is no search for all of them.
func (s Service) askedSeasons(ctx context.Context, id int64, show core.RatingKey, only []int) (out []askedTitle, err error) {
	numbers, err := s.numbers(ctx, show)
	if err != nil {
		return nil, err
	}
	first, last := core.RatingKey(0), core.RatingKey(0)
	if !show.Allocated() {
		first, last = core.EpisodeKey(show.TMDB(), 0, 0), core.EpisodeKey(show.TMDB()+1, 0, 0)
	}
	rows, err := s.Store.askedRows(ctx, showRowsSQL+` UNION SELECT id FROM keep_titles WHERE title_key>=? AND title_key<? AND scope='title'`, showReason(id).Source, int64(first), int64(last))
	if err != nil {
		return nil, err
	}
	at, episodes := map[WalkTitle]int{}, map[WalkTitle][]core.RatingKey{}
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		n, ok := numbers[key]
		if !ok {
			n.Season = key.Season()
		}
		if len(only) > 0 && !slices.Contains(only, n.Season) {
			continue
		}
		t := WalkTitle{show, n.Season}
		if n.Season == 0 {
			t = WalkTitle{Key: key}
		}
		if _, ok := at[t]; !ok {
			at[t], out = len(out), append(out, askedTitle{WalkTitle: t, show: true})
		}
		out[at[t]].rows = append(out[at[t]].rows, rows[key]...)
		if slices.ContainsFunc(rows[key], func(r askedRow) bool { return !r.copied }) {
			episodes[t] = append(episodes[t], key)
		}
	}
	// Where nobody would take what is found for the season (searchSeason).
	takes, err := s.Store.showTakes(ctx, show)
	if err != nil {
		return nil, err
	}
	for i, t := range out {
		out[i].auto, out[i].misses = takes, episodes[t.WalkTitle]
		if t.Season != 0 && t.missing() && !(takes && slices.ContainsFunc(t.rows, func(r askedRow) bool {
			has, known := s.Store.seasonServed(r.as)
			return !r.copied && has && known
		})) {
			out[i].each = len(episodes[t.WalkTitle])
		}
	}
	return out, nil
}

// askedRows are the rows that query selects, by their titles, without those that are not
// wanted.
func (s *Store) askedRows(ctx context.Context, query string, args ...any) (map[core.RatingKey][]askedRow, error) {
	ids, err := s.readIDs(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out := map[core.RatingKey][]askedRow{}
	for part := range slices.Chunk(ids, 256) {
		not, err := s.unwanted(ctx, part)
		if err != nil {
			return nil, err
		}
		if err := s.each(ctx, askedRowsSQL+`(`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var key core.RatingKey
			var r askedRow
			var slot, profile string
			err := rows.Scan(&r.keep, &key, &slot, &profile, &r.copied, &r.picked, &r.unasked)
			r.as = core.KeepAskerFor(slot, profile)
			if !slices.Contains(not, r.keep) {
				out[key] = append(out[key], r)
			}
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

const askedRowsSQL = `SELECT k.id,k.title_key,k.slot,k.profile,CASE WHEN ` + hasCopySQL + ` THEN 1 ELSE 0 END,CASE WHEN b.bound_by='` + string(BoundByPick) + `' THEN 1 ELSE 0 END,
 CASE WHEN EXISTS(SELECT 1 FROM keep_routes r WHERE r.hold_id=b.hold_id AND r.account_fp='` + NZBUnasked + `') THEN 1 ELSE 0 END
 FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key WHERE k.has_version=1 AND k.id IN `

// WalkNow is a list and what it does now. Until is when that is looked at again, zero if
// nothing says so. Waits is how many of its titles wait for a source or for a moment.
type WalkNow struct {
	Walk
	State WalkState
	Until time.Time
	Waits int
}

// listRests is why the list of source has no title begun now (walkRests, sourceRests).
func (s Service) listRests(ctx context.Context, source string, now time.Time) (why WalkState, until time.Time, err error) {
	if source == SearchMany {
		return s.walkRests(ctx, now)
	}
	var room time.Time
	if s.Takers != nil {
		full, err := s.Store.FullAccounts(ctx, s.Takers(), now)
		if err != nil {
			return "", until, err
		}
		room = NoRoom(s.Takers(), full)
	}
	if _, why, until, err = s.sourceRests(ctx, source, room, now); errors.Is(err, ErrSourceGone) {
		return "", time.Time{}, nil // it ends at its next turn
	}
	return why, until, err
}

// Walks are the lists of titles that are searched for, with the last one that has ended.
func (s Service) Walks(ctx context.Context, p Principal) (out []WalkNow, err error) {
	if !p.allows("sources.view") {
		return nil, ErrForbidden
	}
	if ok, err := s.Store.applied(ctx, "keep", walkStep); err != nil || !ok {
		return nil, err
	}
	sources := []string{}
	if err := s.Store.each(ctx, `SELECT source FROM keep_walks ORDER BY source`, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		sources = append(sources, source)
		return err
	}); err != nil {
		return nil, err
	}
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	for _, source := range sources {
		w, err := s.Store.walk(ctx, source)
		if err != nil {
			return nil, err
		}
		n := WalkNow{Walk: w, State: WalkFinished}
		if w.Ended.IsZero() && !s.On() {
			n.State = WalkOff
		} else if w.Ended.IsZero() {
			if n.State, n.Until, err = s.listRests(ctx, source, now); err != nil {
				return nil, err
			}
			if err := s.Store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_walk_titles WHERE source=? AND begun_at=0 AND due_at>?`, source, ms(now)).Scan(&n.Waits); err != nil {
				return nil, err
			}
			if (n.State == "" || n.State == WalkResting) && w.Rests.After(now) {
				n.State, n.Until, n.Waits = w.Why, w.Rests, w.Left()
			}
			if n.State == "" && n.Waits > 0 {
				// The one at work, or else the next.
				if _, err := s.Store.walkTitle(ctx, source, true); errors.Is(err, ErrNotFound) {
					next, err := s.Store.walkTitle(ctx, source, false)
					if err != nil && !errors.Is(err, ErrNotFound) {
						return nil, err
					}
					if next.due.After(now) {
						n.State, n.Until = WalkResting, next.due
					}
				} else if err != nil {
					return nil, err
				}
			}
			n.State = cmp.Or(n.State, WalkRunning)
		}
		out = append(out, n)
	}
	return out, nil
}

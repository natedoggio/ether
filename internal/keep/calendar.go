package keep

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The release calendar asks two things of Keep: which titles with a date in its
// window are kept (CalendarTitles), and how each entry of a page stands (CalendarWords).
// The dates of the window find the titles, never what is kept: nothing here goes
// through the kept titles. The day an entry is shown on is the catalogue's.

const calendarStep = 54

func init() {
	// The episodes of kept shows by their own dates. One without a date of its own is
	// on no day.
	store.Register("keep", calendarStep, `CREATE INDEX keep_members_airs ON keep_members(airs_at,show_id) WHERE dated=1;`)
}

const (
	// calendarEarly is how long before its date an episode may have been playable
	// (Member.AirsAt) and its show still be found by that date.
	calendarEarly = 14 * 24 * time.Hour
	// calendarTV is how long before its digital or disc date a film may have been on
	// television and still be found by the former.
	calendarTV = 365 * 24 * time.Hour
	// calendarPart is how many titles one statement of CalendarWords asks for: more than
	// an answer of the calendar has, as each part costs some twenty statements.
	calendarPart = 4096
)

// inWindow is a range of a date column, from its first argument to before its second.
func inWindow(column string) string { return column + `>=? AND ` + column + `<?` }

// wantedWhere leaves the keeps k of a scope that somebody wants: not those that only a
// show keeps, nor those that rest.
func wantedWhere(scope Scope) string {
	return ` AND k.scope='` + string(scope) + `' AND k.slot='` + AutoSlot + `' AND ` + titleListedSQL("k.id") + ` AND NOT ` + titleRestsSQL("k.id")
}

// anyWantedSQL is whether a person or a list wants anything kept.
var anyWantedSQL = `SELECT EXISTS(SELECT 1 FROM keep_reasons r WHERE r.reason IN (` + peopleReasons + `,` + listReasons + `)
 AND EXISTS(SELECT 1 FROM keep_titles k WHERE k.id=r.keep_id AND k.slot='` + AutoSlot + `'))`

// The queries of CalendarTitles. SQLite keeps the order of a CROSS JOIN: from the dates
// to what is kept, whatever its statistics say. +t.adult is no reason for it to take
// an index without the date.
var (
	calendarShowsSQL = `SELECT DISTINCT k.title_key FROM keep_members m CROSS JOIN keep_titles k
 WHERE m.dated=1 AND ` + inWindow("m.airs_at") + ` AND k.id=m.show_id` + keptShowWhere

	keptShowWhere = wantedWhere(ScopeShow)
	// Announced seasons, whose episodes have no dates yet.
	calendarSeasonsSQL = `SELECT DISTINCT k.title_key FROM catalog_titles t CROSS JOIN keep_titles k
 WHERE t.type='season' AND t.release_known=1 AND +t.adult=0 AND t.season>0 AND ` + inWindow("t.released_ts") + ` AND k.title_key=t.show_key` + keptShowWhere
	calendarOrderSeasonsSQL = `SELECT DISTINCT k.title_key FROM catalog_order_seasons p CROSS JOIN keep_titles k
 WHERE p.season>0 AND p.air_date<>'' AND ` + inWindow("p.air_date") + ` AND k.title_key=p.show_key` + keptShowWhere

	keptTitleWhere = wantedWhere(ScopeTitle)
	// Episodes that somebody keeps by themselves, in each place that dates one.
	calendarEpisodesSQL = `SELECT DISTINCT t.show_key FROM catalog_titles t CROSS JOIN keep_titles k
 WHERE t.type='episode' AND +t.adult=0 AND ` + inWindow("t.released_ts") + ` AND k.title_key=t.key` + keptTitleWhere
	calendarAirSQL = `SELECT DISTINCT t.show_key FROM catalog_episode_provider_air p CROSS JOIN keep_titles k CROSS JOIN catalog_titles t
 WHERE p.air_ts<>0 AND ` + inWindow("p.air_ts") + ` AND k.title_key=p.key` + keptTitleWhere + ` AND t.key=p.key`
	calendarOrderEpisodesSQL = `SELECT DISTINCT p.show_key FROM catalog_order_episodes p CROSS JOIN keep_titles k
 WHERE p.season>0 AND p.air_date<>'' AND ` + inWindow("p.air_date") + ` AND k.title_key=p.episode_key` + keptTitleWhere

	calendarCinemaSQL = `SELECT k.title_key FROM catalog_titles t CROSS JOIN keep_titles k
 WHERE t.type='movie' AND +t.adult=0 AND t.release_known=1 AND ` + inWindow("t.released_ts") + ` AND k.title_key=t.key` + keptTitleWhere
	// Counted, not EXISTS: PostgreSQL would read every date of every film for that.
	calendarHomeSQL = `SELECT k.title_key FROM catalog_home_release h CROSS JOIN keep_titles k
 WHERE h.checked=1 AND h.earliest_ts>0 AND ` + inWindow("h.earliest_ts") + ` AND k.title_key=h.key` + keptTitleWhere + `
 AND (h.earliest_ts>=? OR (SELECT COUNT(*) FROM catalog_home_release_dates d WHERE d.key=h.key AND d.kind IN (4,5) AND ` + inWindow("d.released_ts") + `)>0)`
)

// CalendarTitles are the kept titles that can have something in a window.
type CalendarTitles struct {
	Any bool // somebody wants something kept
	// Shows have an episode or an announced season there that is kept, or one that is
	// not: CalendarWords tells them apart.
	Shows []core.RatingKey
	// Films have one of their dates there. Which of them they stand at is not said.
	Films []core.RatingKey
}

// CalendarTitles reads them for [from, until), both midnight UTC. Before the upgrade
// has built the index there are none.
func (s *Store) CalendarTitles(ctx context.Context, from, until time.Time) (out CalendarTitles, err error) {
	if ok, err := s.applied(ctx, "keep", 18, jobColumnsStep, showPassStep, calendarStep); err != nil || !ok {
		return out, err
	}
	if err := s.db.QueryRowContext(ctx, anyWantedSQL).Scan(&out.Any); err != nil || !out.Any {
		return out, err
	}
	read := func(into *[]core.RatingKey, query string, args ...any) error {
		return s.each(ctx, query, func(rows *sql.Rows) error {
			var key core.RatingKey
			err := rows.Scan(&key)
			*into = append(*into, key)
			return err
		}, args...)
	}
	sec := []any{from.Unix(), until.Unix()}
	dates := []any{from.Format(time.DateOnly), until.Format(time.DateOnly)}
	for _, q := range []struct {
		into  *[]core.RatingKey
		query string
		args  []any
	}{
		{&out.Shows, calendarShowsSQL, []any{ms(from.Add(-calendarEarly)), ms(until)}},
		{&out.Shows, calendarSeasonsSQL, sec},
		{&out.Shows, calendarOrderSeasonsSQL, dates},
		{&out.Shows, calendarEpisodesSQL, sec},
		{&out.Shows, calendarAirSQL, sec},
		{&out.Shows, calendarOrderEpisodesSQL, dates},
		{&out.Films, calendarCinemaSQL, sec},
		{&out.Films, calendarHomeSQL, []any{from.Add(-calendarTV).Unix(), until.Unix(), from.Unix(), from.Unix(), until.Unix()}},
	} {
		if err := read(q.into, q.query, q.args...); err != nil {
			return CalendarTitles{}, err
		}
	}
	for _, keys := range []*[]core.RatingKey{&out.Shows, &out.Films} {
		slices.Sort(*keys)
		*keys = slices.Compact(*keys)
	}
	return out, nil
}

// CalendarWord is the one word that the calendar has for how a kept title stands.
type CalendarWord string

const (
	CalendarHere       CalendarWord = "here"
	CalendarComing     CalendarWord = "coming"
	CalendarMissing    CalendarWord = "missing"
	CalendarUnreleased CalendarWord = "unreleased"
)

// calendarWord is the word for a state. idle: nothing is at work on the title, nor will
// be by itself (calendarShow.idle). One that has left its lists (LeftList) is wanted by nobody and has no
// word. A detail without a rule here is not known: TestCalendarWordOfEveryState fails
// until it has one.
func calendarWord(state State, idle bool) (word CalendarWord, known bool) {
	switch state.Kind {
	case Ready:
		return CalendarHere, true
	case NeedsYou:
		return CalendarMissing, true
	case NotHeld:
		switch state.Detail {
		case Looking:
			if idle {
				return CalendarMissing, true
			}
			return CalendarComing, true
		case LookingAnother, Downloading, Waiting, Unconfirmed:
			return CalendarComing, true
		case NoRelease, AddsOff, Refused:
			return CalendarMissing, true
		case NotReleased:
			return CalendarUnreleased, true
		case LeftList:
			return "", true
		}
	}
	return "", false
}

// CalendarEntry is an entry of the calendar: a film, an episode, or an announced season.
type CalendarEntry struct {
	Key    core.RatingKey
	Show   core.RatingKey // of an episode or a season
	Season int            // of a season
	Story  Story          // who an episode is in the catalogue now, if that is known
}

// CalendarWords says how the entries stand that somebody wants kept: by itself, or by
// what its show wants of its episodes now. Any other has no word, also one that is still
// held. It asks no provider and writes nothing.
func (s Service) CalendarWords(ctx context.Context, p Principal, entries []CalendarEntry) (map[core.RatingKey]CalendarWord, error) {
	if !p.MayView() {
		return nil, ErrForbidden
	}
	out := map[core.RatingKey]CalendarWord{}
	if len(entries) == 0 {
		return out, nil
	}
	if ok, err := s.Store.applied(ctx, "keep", 18, jobColumnsStep, showPassStep, seasonTurnStep, calendarStep, versionStep); err != nil || !ok {
		return out, err
	}
	e := s.configured()
	e.StateOnly = true
	return out, s.Store.snapshot(ctx, func(st *Store) error { return st.calendarWords(ctx, out, entries, e) })
}

// calendarShow is a kept show with those of its rows that a page of the calendar has,
// and what each of its seasons waits for.
type calendarShow struct {
	showRow
	policy   Policy
	episodes *showEpisodes
	waits    map[int]string
}

// seasonStands says of what a season waits for (keep_seasons.waits) whether its missing
// episodes stand still by it: until somebody does something, or something new is
// posted. The others end by themselves. TestCalendarWordOfEverySeason fails for one that
// is not here.
var seasonStands = map[string]bool{
	SeasonWaitsRelease: true, SeasonWaitsNothing: true, SeasonWaitsAddsOff: true, SeasonWaitsPin: true,

	"": false, SeasonWaitsLead: false, SeasonWaitsSearch: false, SeasonWaitsAdd: false, SeasonWaitsDue: false, SeasonWaitsPerson: false,
	SeasonWaitsHeld: false, SeasonWaitsAccount: false, SeasonWaitsIndexer: false, SeasonWaitsNoSource: false, SeasonWaitsSends: false, SeasonWaitsRetry: false,
}

// unsearched: nothing is ever searched for the season by itself.
func (sh *calendarShow) unsearched(season int) bool {
	return season == 0 || !sh.showRow.policy.Auto
}

// idle is whether nothing moves the title of row, for which no job is at work: what a
// person or a list keeps has nothing else, and an episode only its show keeps has its
// turn with its season as long as it has no copy.
func (sh *calendarShow) idle(own bool, row TitleRow, season int) bool {
	return row.Active == nil && (own || row.HoldID != 0 || sh.unsearched(season) || seasonStands[sh.waits[season]])
}

func (s *Store) calendarWords(ctx context.Context, out map[core.RatingKey]CalendarWord, entries []CalendarEntry, e Evidence) error {
	shows, err := s.calendarShows(ctx, entries)
	if err != nil {
		return err
	}
	var keys, ids []any
	for _, c := range entries {
		if c.Key.Kind() == core.KindSeason {
			continue
		}
		keys = append(keys, int64(c.Key))
		if who := c.who(shows[c.Show]); who.Known() {
			ids = append(ids, who.id())
		}
	}
	byKey, byID, err := s.calendarKeeps(ctx, keys, ids, e)
	if err != nil {
		return err
	}
	parts, err := s.calendarParts(ctx, entries, shows, byID)
	if err != nil {
		return err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	for _, c := range entries {
		sh := shows[c.Show]
		if c.Key.Kind() == core.KindSeason {
			// Nothing is known to be out of a season that only was announced.
			if sh != nil {
				if yes, _ := Monitored(sh.policy, Member{Season: c.Season}); yes {
					out[c.Key] = CalendarUnreleased
				}
			}
			continue
		}
		var r memberRow
		var wanted bool
		if sh != nil {
			if row, there := sh.episodes.members[c.Key]; there {
				r, wanted = row, sh.episodes.wants(sh.policy, row)
			}
		}
		k := calendarKeep(c, sh, parts, byKey[c.Key], byID[c.who(sh).id()])
		switch own := k != nil && Listed(k.Reasons) && !k.Left; {
		case k != nil && (own || wanted):
			if slices.ContainsFunc(k.Rows, TitleRow.Plays) { // one is enough
				out[c.Key] = CalendarHere
				continue
			}
			row := k.Lead()
			if word, _ := calendarWord(row.State, sh.idle(own, row, r.season)); word != "" {
				out[c.Key] = word
			}
		case !wanted:
		case (Member{AirsAt: fromMS(r.airsAt), Out: r.out}).Aired(now):
			out[c.Key] = CalendarComing // the show's next pass keeps it
			if sh.unsearched(r.season) {
				out[c.Key] = CalendarMissing
			}
		default:
			out[c.Key] = CalendarUnreleased
		}
	}
	return nil
}

// who is who the episode is: by the list of its kept show, else by the catalogue.
func (c CalendarEntry) who(sh *calendarShow) Story {
	if sh != nil && sh.episodes.members[c.Key].id != "" {
		return sh.episodes.members[c.Key].about()
	}
	return c.Story
}

// calendarKeep is what is kept for an entry: by who the episode is, wherever its keep
// is, else what is at its key and is not for another one, or waits there with another
// number. Another show may have an episode with the same id: the keep has to be the
// show's, at a key of it, or at one of its list (parts). At the key of an episode of a
// show that is not kept, a keep counts only if both say who they are, or it does not.
func calendarKeep(c CalendarEntry, sh *calendarShow, parts map[[2]int64]bool, atKey, forID []Entry) *Entry {
	for i, k := range forID {
		if k.TitleKey == c.Key || !k.TitleKey.Allocated() && k.TitleKey.Parent().Parent() == c.Show ||
			sh != nil && (ShowOf(k.Reasons) == sh.id || parts[[2]int64{sh.id, int64(k.TitleKey)}]) {
			return &forID[i]
		}
	}
	for i, k := range atKey {
		row := k.Rows[0]
		same, told := row.Story.Same(c.who(sh))
		if !told {
			same = !row.Story.Known() || sh != nil && !row.Story.Other(c.who(sh))
		}
		if same && !slices.ContainsFunc(k.Rows, func(r TitleRow) bool { return !r.RenumberedAt.IsZero() }) {
			return &atKey[i]
		}
	}
	return nil
}

// calendarParts are the keys given by Ether, of what is kept for the entries, that are
// in the list of the entry's kept show, by show.
func (s *Store) calendarParts(ctx context.Context, entries []CalendarEntry, shows map[core.RatingKey]*calendarShow, byID map[string][]Entry) (map[[2]int64]bool, error) {
	parts := map[[2]int64]bool{}
	var pairs []any
	for _, c := range entries {
		sh := shows[c.Show]
		if sh == nil {
			continue
		}
		for _, k := range byID[c.who(sh).id()] {
			if k.TitleKey != c.Key && k.TitleKey.Allocated() {
				pairs = append(pairs, sh.id, int64(k.TitleKey))
			}
		}
	}
	return parts, s.calendarMembers(ctx, pairs, func(show int64, r memberRow) { parts[[2]int64{show, int64(r.key)}] = true })
}

// calendarMembers reads rows of keep_members by pairs of show and key.
func (s *Store) calendarMembers(ctx context.Context, pairs []any, do func(show int64, r memberRow)) error {
	for part := range slices.Chunk(pairs, 2*calendarPart) {
		if err := s.each(ctx, calendarMembersSQL(len(part)/2), func(q *sql.Rows) error {
			var show int64
			var r memberRow
			var dated, isOut int
			err := q.Scan(&show, &r.key, &r.id, &r.season, &r.episode, &r.airsAt, &dated, &isOut)
			r.dated, r.out = dated != 0, isOut != 0
			do(show, r)
			return err
		}, part...); err != nil {
			return err
		}
	}
	return nil
}

// calendarShows reads the kept shows of the entries that want something, with the rows
// of the entries. One that was kept again after its end wants nothing before its pass.
func (s *Store) calendarShows(ctx context.Context, entries []CalendarEntry) (map[core.RatingKey]*calendarShow, error) {
	of := map[core.RatingKey]bool{}
	var keys []any
	for _, c := range entries {
		if c.Show != 0 && !of[c.Show] {
			of[c.Show], keys = true, append(keys, int64(c.Show))
		}
	}
	kept, ids := map[int64]showRow{}, map[core.RatingKey]int64{}
	for part := range slices.Chunk(keys, calendarPart) {
		if err := s.each(ctx, showColumnsSQL+` WHERE scope='show' AND slot=? AND title_key IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			sh, err := scanShow(rows)
			if err == nil && sh.kept && !sh.anew && !sh.left {
				kept[sh.id], ids[sh.key] = sh, sh.id
			}
			return err
		}, append([]any{AutoSlot}, part...)...); err != nil {
			return nil, err
		}
	}
	rows, choices := map[int64]map[core.RatingKey]memberRow{}, map[int64]map[string]saying{}
	var pairs, shows []any
	for id := range kept {
		rows[id], choices[id] = map[core.RatingKey]memberRow{}, map[string]saying{}
		shows = append(shows, id)
	}
	for _, c := range entries {
		if id := ids[c.Show]; id != 0 && c.Key.Kind() != core.KindSeason {
			pairs = append(pairs, id, int64(c.Key))
		}
	}
	said, asked := []any{}, map[string]bool{}
	if err := s.calendarMembers(ctx, pairs, func(show int64, r memberRow) {
		rows[show][r.key] = r
		if who := r.who(); !asked[who] {
			asked[who], said = true, append(said, who)
		}
	}); err != nil {
		return nil, err
	}
	for part := range slices.Chunk(said, calendarPart) {
		if err := s.each(ctx, `SELECT show_id,episode,choice FROM keep_show_choices WHERE show_id IN (`+marks(len(shows))+`) AND episode IN (`+marks(len(part))+`)`, func(q *sql.Rows) error {
			var show int64
			var who, choice string
			err := q.Scan(&show, &who, &choice)
			choices[show][who] = saying{choice: choice}
			return err
		}, append(slices.Clone(shows), part...)...); err != nil {
			return nil, err
		}
	}
	waits := map[core.RatingKey]map[int]string{}
	for part := range slices.Chunk(keys, calendarPart) {
		if err := s.each(ctx, `SELECT show_key,season,waits FROM keep_seasons WHERE show_key IN (`+marks(len(part))+`)`, func(q *sql.Rows) error {
			var show core.RatingKey
			var season int
			var why string
			err := q.Scan(&show, &season, &why)
			if waits[show] == nil {
				waits[show] = map[int]string{}
			}
			waits[show][season] = why
			return err
		}, part...); err != nil {
			return nil, err
		}
	}
	out := map[core.RatingKey]*calendarShow{}
	for id, sh := range kept {
		policy, said := sh.wants(choices[id])
		out[sh.key] = &calendarShow{showRow: sh, policy: policy, episodes: newShowEpisodes(sh.by, rows[id], said), waits: waits[sh.key]}
	}
	return out, nil
}

// calendarMembersSQL reads n rows of keep_members, each by its show and key.
func calendarMembersSQL(n int) string {
	return `WITH e(show_id,title_key) AS (VALUES ` + strings.TrimSuffix(strings.Repeat(`(CAST(? AS BIGINT),CAST(? AS BIGINT)),`, n), ",") + `)
 SELECT m.show_id,m.title_key,m.external_id,m.season,m.episode,m.airs_at,m.dated,m.out FROM e CROSS JOIN keep_members m WHERE m.show_id=e.show_id AND m.title_key=e.title_key`
}

// calendarKeeps reads the films and episodes kept at keys, and those kept for the
// episodes with ids.
func (s *Store) calendarKeeps(ctx context.Context, keys, ids []any, e Evidence) (byKey map[core.RatingKey][]Entry, byID map[string][]Entry, err error) {
	found := map[int64]bool{}
	for _, by := range []struct {
		where string
		args  []any
	}{{` AND b.title_key IN (`, keys}, {` AND b.story<>'' AND b.story IN (`, ids}} {
		for part := range slices.Chunk(by.args, calendarPart) {
			at, err := s.readIDs(ctx, `SELECT b.keep_id`+ofBindingsSQL+by.where+marks(len(part))+`)`, append([]any{AutoSlot}, part...)...)
			if err != nil {
				return nil, nil, err
			}
			for _, id := range at {
				found[id] = true
			}
		}
	}
	all := make([]int64, 0, len(found))
	for id := range found {
		all = append(all, id)
	}
	slices.Sort(all)
	byKey, byID = map[core.RatingKey][]Entry{}, map[string][]Entry{}
	for part := range slices.Chunk(all, calendarPart) {
		var page Page
		if err := s.readKeeps(ctx, &page, part, e); err != nil {
			return nil, nil, err
		}
		for _, k := range page.Keeps {
			if len(k.Rows) == 0 {
				continue
			}
			byKey[k.TitleKey] = append(byKey[k.TitleKey], k)
			if who := k.Rows[0].Story; who.Known() {
				byID[who.id()] = append(byID[who.id()], k)
			}
		}
	}
	return byKey, byID, nil
}

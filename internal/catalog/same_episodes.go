package catalog

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// factEpisode is an episode as one provider lists it: what that provider says of
// it, and nothing that a person or another provider wrote beside it.
type factEpisode struct {
	key    core.RatingKey
	id     int64 // the provider's own; 0 for one that has none here
	season int
	number int    // in its season
	title  string // normalized (episodeName)
	day    int64  // it aired, in days; 0 unknown
}

// sameEpisodes are the episodes of the other orders that are stored of a show
// which are proven to be one of the order it is shown in.
//
// The key both have is no proof, and neither are the ids beside each other in
// its row: a provider's order is matched to the episodes that are stored by its
// numbers too (writeOrderSeasons), and how is not written down. TMDB's specials that
// are shown beside another order stay TMDB's, and need no proof.
func (c *Catalog) sameEpisodes(ctx context.Context, db identityQueryDB, show *core.Title, order core.EpisodeOrder) ([]core.SameEpisode, error) {
	lists, err := c.factLists(ctx, db, show)
	if err != nil || len(lists) == 0 {
		return nil, err
	}
	own := !show.Key.Allocated() && show.IDs.TMDB > 0
	if own && lists[tmdbAired] == nil {
		if lists[tmdbAired], err = c.ownFacts(ctx, db, show.Key); err != nil {
			return nil, err
		}
	}
	now := lists[order]
	if len(now) == 0 {
		return nil, nil
	}
	type episode struct {
		by  core.MetadataSourceID
		id  int64
		key core.RatingKey // of one without an id
	}
	found := map[episode]core.RatingKey{}
	add := func(by core.MetadataSourceID, e factEpisode, key core.RatingKey) {
		who := episode{by, e.id, 0}
		if e.id == 0 {
			who.key = e.key
		}
		if was, there := found[who]; there && was != key {
			key = 0 // two orders of one provider do not agree
		}
		found[who] = key
	}
	_, loaded, err := c.factSeasons(ctx, db, show, order, now)
	if err != nil {
		return nil, err
	}
	for was, episodes := range lists {
		if was.Source == order.Source {
			continue
		}
		whole, _, err := c.factSeasons(ctx, db, show, was, episodes)
		if err != nil {
			return nil, err
		}
		for i, j := range pairEpisodes(episodes, now, whole, loaded) {
			// Where the order gives no id nobody could tell later who it was.
			if now[j].id != 0 {
				add(was.Source, episodes[i], now[j].key)
			}
		}
	}
	var out []core.SameEpisode
	for who, key := range found {
		if key != 0 {
			out = append(out, core.SameEpisode{By: who.by, ID: who.id, Was: who.key, Key: key})
		}
	}
	slices.SortFunc(out, func(a, b core.SameEpisode) int {
		return cmp.Or(cmp.Compare(a.By, b.By), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Was, b.Was))
	})
	return out, nil
}

// factLists reads the orders that are stored of a show beside the catalogue's own
// numbers. An episode whose id is not the one its order gave it is left out.
func (c *Catalog) factLists(ctx context.Context, db identityQueryDB, show *core.Title) (map[core.EpisodeOrder][]factEpisode, error) {
	rows, err := db.QueryContext(ctx, `SELECT o.provider,o.order_kind,o.season,o.episode,o.episode_key,o.title,o.air_date,t.tmdb_id,t.tvdb,
 COALESCE((SELECT i.provider_id FROM catalog_identity i WHERE i.key=o.episode_key AND i.kind=? AND i.provider=o.provider
  AND i.provider_id=CAST(CASE o.provider WHEN 'tmdb' THEN t.tmdb_id WHEN 'tvdb' THEN t.tvdb ELSE 0 END AS TEXT)),'')
 FROM catalog_order_episodes o JOIN catalog_titles t ON t.key=o.episode_key
 WHERE o.show_key=? AND t.manual_type='' ORDER BY o.provider,o.order_kind,o.season,o.episode`, core.KindEpisode, show.Key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[core.EpisodeOrder][]factEpisode{}
	for rows.Next() {
		var order core.EpisodeOrder
		var e factEpisode
		var title, date, given string
		var ids core.IDs
		if err := rows.Scan(&order.Source, &order.Kind, &e.season, &e.number, &e.key, &title, &date, &ids.TMDB, &ids.TVDB, &given); err != nil {
			return nil, err
		}
		if order.Source == core.MetadataTMDB || order.Source == core.MetadataTVDB {
			if e.id, _ = strconv.ParseInt(given, 10, 64); e.id <= 0 {
				continue
			}
		}
		e.title, e.day = episodeName(title), airDay(metadataDate(date))
		out[order] = append(out[order], e)
	}
	return out, rows.Err()
}

// ownFacts reads the catalogue's own episodes of a show, which are TMDB's. What a
// person wrote over TMDB's title or date is not known here as TMDB's.
func (c *Catalog) ownFacts(ctx context.Context, db identityQueryDB, show core.RatingKey) ([]factEpisode, error) {
	rows, err := db.QueryContext(ctx, `SELECT t.key,t.season,t.episode,t.tmdb_id,CASE WHEN n.key IS NULL THEN t.title ELSE '' END,
 COALESCE(p.air_ts,CASE WHEN d.key IS NOT NULL OR r.earliest_ts=t.released_ts THEN 0 ELSE t.released_ts END)
 FROM catalog_titles t`+c.indexedBy("catalog_titles_show")+`
 LEFT JOIN catalog_episode_provider_air p ON p.key=t.key
 LEFT JOIN catalog_episode_release r ON r.key=t.key
 LEFT JOIN catalog_title_overrides n ON n.key=t.key AND n.field='title'
 LEFT JOIN catalog_title_overrides d ON d.key=t.key AND d.field='releaseDate'
 WHERE t.show_key=? AND t.type='episode' AND t.key<5000000000000000 AND t.tmdb_id>0 AND t.manual_type='' AND `+c.canonicalEpisodeMembership("t", "?")+`
 ORDER BY t.season,t.episode,t.key`, show, show)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []factEpisode{}
	for rows.Next() {
		var e factEpisode
		var title string
		var stamp int64
		if err := rows.Scan(&e.key, &e.season, &e.number, &e.id, &title, &stamp); err != nil {
			return nil, err
		}
		if e.title = episodeName(title); stamp != 0 {
			e.day = airDay(time.Unix(stamp, 0).UTC())
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// factSeasons are the seasons of an order by what of them is among episodes, and
// whether all of it is.
func (c *Catalog) factSeasons(ctx context.Context, db identityQueryDB, show *core.Title, order core.EpisodeOrder, episodes []factEpisode) (whole map[int]bool, all bool, err error) {
	counts, listed, err := c.seasonCounts(ctx, db, show, order)
	if err != nil {
		return nil, false, err
	}
	stored := map[int]int{}
	for _, e := range episodes {
		stored[e.season]++
	}
	seasons := listedSeasons(counts, stored)
	whole = make(map[int]bool, len(seasons))
	for _, s := range seasons {
		whole[s.Season] = s.Whole
	}
	return whole, core.AllThere(listed, seasons), nil
}

// maxAirShift is how far apart, in days, two providers may date all of a season.
const maxAirShift = 31

// maxAirGap is how far apart, in days, two providers may date one episode: they go by
// the clocks of different places.
const maxAirGap = 2

// pairEpisodes finds which episode of now each one of was is, by one of three proofs;
// one that has none is left out. whole says which seasons of was are, and loaded that
// all regular ones of now are.
//
//   - It has the same title and nearly the same date (maxAirGap), and is a regular
//     episode, or a special, in both. In either list no other episode around that time
//     has the title (facts.only). One that only repeats a number (numbered) counts on the
//     same day alone, and where neither list has another episode on that day: the number
//     says nothing.
//   - It is of a whole regular season whose dates prove all of it: there are three
//     episodes at least, and every one has a date, on which either list has no other episode, and now, which is loaded to the
//     end, has them all among its regular episodes. The titles may be in two
//     languages; but one that both lists have once must not be on another day. And
//     the dates fit in one way only: where they would a few days on or back as well,
//     as in a show that never pauses, one list can be off by that much, and each
//     episode would be taken for its neighbour.
//   - It is the one left over on its day (leftOver).
func pairEpisodes(was, now []factEpisode, whole map[int]bool, loaded bool) map[int]int {
	out := map[int]int{}
	old, new := newFacts(was), newFacts(now)
	oldNumbers, newNumbers := numbered(was), numbered(now)
	for i, e := range was {
		j, there := new.only(now, e)
		if _, once := old.only(was, e); !there || !once || (e.season == 0) != (now[j].season == 0) {
			continue
		}
		at := now[j].day
		alone := loaded && whole[e.season] && e.day == at && len(old.days[at]) == 1 && len(new.days[at]) == 1
		if alone || !oldNumbers[i] && !newNumbers[j] && max(e.day-at, at-e.day) <= maxAirGap {
			out[i] = j
		}
	}
	if !loaded {
		return out
	}
	seasons := map[int][]int{}
	for i, e := range was {
		if e.season > 0 && whole[e.season] {
			seasons[e.season] = append(seasons[e.season], i)
		}
	}
	left := leftOver(was, now, old, new, out, seasons)
	for _, season := range seasons {
		pairs := make(map[int]int, len(season))
		for _, i := range season {
			e := was[i]
			j := new.days[e.day]
			if e.day == 0 || len(old.days[e.day]) != 1 || len(j) != 1 || now[j[0]].season == 0 {
				break
			}
			if named := new.titles[e.title]; e.title != "" && len(old.titles[e.title]) == 1 && len(named) == 1 && named[0] != j[0] {
				break
			}
			pairs[i] = j[0]
		}
		if len(season) < 3 || len(pairs) != len(season) || new.fitsShifted(was, season) {
			continue
		}
		maps.Copy(out, pairs)
	}
	maps.Copy(out, left)
	return out
}

// leftOver finds, in seasons that both lists have alike, the one episode of a day that
// is not proven by its title: where all others of the day are, the one left in one list
// is the one left in the other. Alike is a season with the same numbers in both, each
// on the same day in both, of which at least half, and two, are proven, and none at
// another number. Of two that are left on a day nobody can say which is which: they can
// have changed places. A title that the other list has somewhere else says that it is
// another one.
func leftOver(was, now []factEpisode, old, new facts, proven map[int]int, seasons map[int][]int) map[int]int {
	out := map[int]int{}
	from := map[int]int{}
	for i, j := range proven {
		from[j] = i
	}
	rows := map[int]map[int]int{} // of now, by season and number
	for j, e := range now {
		if rows[e.season] == nil {
			rows[e.season] = map[int]int{}
		}
		rows[e.season][e.number] = j
	}
	for season, episodes := range seasons {
		row := rows[season]
		known, left, alike := 0, map[int64][]int{}, len(row) == len(episodes)
		for _, i := range episodes {
			j, there := row[was[i].number]
			if !alike || !there || was[i].day == 0 || now[j].day != was[i].day {
				alike = false
				break
			}
			at, is := proven[i]
			by, taken := from[j]
			if is && at != j || taken && by != i {
				alike = false
				break
			}
			if is {
				known++
			} else {
				left[was[i].day] = append(left[was[i].day], i)
			}
		}
		if !alike || known < 2 || 2*known < len(episodes) {
			continue
		}
		for _, on := range left {
			i := on[0]
			j := row[was[i].number]
			if len(on) == 1 && !new.elsewhere(was[i].title, j) && !old.elsewhere(now[j].title, i) {
				out[i] = j
			}
		}
	}
	return out
}

// numbered are the episodes whose title only repeats a number, as "Episode 5" does:
// its number is the episode's own, or without what stands for the number it is the title
// of more than half of the season. Words for numbers are told by
// that too, in any language, and so a season of "Red Door" and "Red Moon" is taken for
// one of numbers.
func numbered(list []factEpisode) map[int]bool {
	out, seasons := map[int]bool{}, map[int][]int{}
	regular := []int{}
	for i, e := range list {
		if e.title != "" {
			seasons[e.season] = append(seasons[e.season], i)
		}
		if e.season > 0 {
			regular = append(regular, i)
		}
	}
	slices.SortFunc(regular, func(a, b int) int {
		return cmp.Or(cmp.Compare(list[a].season, list[b].season), cmp.Compare(list[a].number, list[b].number))
	})
	running := map[int]int{}
	for n, i := range regular {
		running[i] = n + 1
	}
	for _, season := range seasons {
		forms, count := map[int][]string{}, map[string]int{}
		for _, i := range season {
			forms[i] = withoutNumber(list[i].title)
			for _, form := range forms[i] {
				count[form]++
			}
		}
		for _, i := range season {
			number := lastNumber(list[i].title)
			out[i] = number > 0 && (number == list[i].number || number == running[i])
			for _, form := range forms[i] {
				out[i] = out[i] || 2*count[form] > len(season) && count[form] > 1
			}
		}
	}
	return out
}

const hanNumbers = "\u4e00\u4e8c\u4e09\u56db\u4e94\u516d\u4e03\u516b\u4e5d\u5341\u767e"

// withoutNumber is a title without its digits, first, and then without each of its
// words, if it has more than one.
func withoutNumber(title string) []string {
	var b strings.Builder
	gap := false
	for _, r := range title {
		if digit := unicode.IsDigit(r) || strings.ContainsRune(hanNumbers, r); !digit {
			b.WriteRune(r)
			gap = false
		} else if !gap {
			b.WriteByte('#')
			gap = true
		}
	}
	out := []string{b.String()}
	if words := strings.Fields(title); len(words) > 1 {
		for i := range words {
			out = append(out, strings.Join(slices.Concat(words[:i], []string{"*"}, words[i+1:]), " "))
		}
	}
	return out
}

// lastNumber is the last number that a title has in digits; 0 for none.
func lastNumber(title string) int {
	digits := strings.FieldsFunc(title, func(r rune) bool { return r < '0' || r > '9' })
	if len(digits) == 0 {
		return 0
	}
	n, _ := strconv.Atoi(digits[len(digits)-1])
	return n
}

// facts finds the episodes of a list by what is said of them.
type facts struct {
	days    map[int64][]int
	regular map[int64]bool // a regular episode aired on the day
	titles  map[string][]int
}

func newFacts(list []factEpisode) facts {
	f := facts{map[int64][]int{}, map[int64]bool{}, map[string][]int{}}
	for i, e := range list {
		f.titles[e.title] = append(f.titles[e.title], i)
		if e.day == 0 {
			continue
		}
		f.days[e.day] = append(f.days[e.day], i)
		f.regular[e.day] = f.regular[e.day] || e.season > 0
	}
	return f
}

// fitsShifted reports whether all of a season would find an episode as well if its
// dates were some days later, or earlier.
func (f facts) fitsShifted(list []factEpisode, season []int) bool {
	for shift := int64(-maxAirShift); shift <= maxAirShift; shift++ {
		if shift != 0 && !slices.ContainsFunc(season, func(i int) bool { return !f.regular[list[i].day+shift] }) {
			return true
		}
	}
	return false
}

// only finds the one episode of the list that has the title of e around its date. A
// title can come back every year; within a month, or without a date, nobody can say
// which one is meant.
func (f facts) only(list []factEpisode, e factEpisode) (at int, one bool) {
	if e.day == 0 || e.title == "" {
		return 0, false
	}
	for _, i := range f.titles[e.title] {
		if day := list[i].day; day != 0 && max(day-e.day, e.day-day) > maxAirShift {
			continue
		} else if one || day == 0 {
			return 0, false
		}
		at, one = i, true
	}
	return at, one
}

// elsewhere reports whether the list has a title at another episode than at i.
func (f facts) elsewhere(title string, i int) bool {
	return title != "" && slices.ContainsFunc(f.titles[title], func(j int) bool { return j != i })
}

func airDay(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix() / int64((24 * time.Hour).Seconds())
}

// episodeName is a title as episodes are matched by it (episodeFacts), with the
// number of a part at its end written in one way: "Part 2", "Pt. II" and "(2)".
func episodeName(title string) string {
	fields := strings.Fields(releaseparse.NormalizeTitle(title))
	if slices.Contains(noTitles, strings.Join(fields, " ")) {
		return ""
	}
	if n := len(fields); n > 2 && (fields[n-2] == "part" || fields[n-2] == "pt") {
		number := fields[n-1]
		if i := slices.Index(partNumbers, number); i >= 0 {
			number = strconv.Itoa(i%10 + 1)
		}
		if _, err := strconv.Atoi(number); err == nil {
			fields = append(fields[:n-2], number)
		}
	}
	return strings.Join(fields, " ")
}

// noTitles stand for a title that is not known yet.
var noTitles = []string{"tba", "tbd", "tbc", "to be announced", "to be determined", "untitled"}

var partNumbers = []string{
	"i", "ii", "iii", "iv", "v", "vi", "vii", "viii", "ix", "x",
	"one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten",
}

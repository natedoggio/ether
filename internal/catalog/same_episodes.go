package catalog

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// factEpisode is an episode as one provider lists it: what that provider says of
// it, and nothing that a person or another provider wrote beside it.
type factEpisode struct {
	key    core.RatingKey
	id     int64 // the provider's own; 0 for one that has none here
	season int
	title  string // normalized (episodeName)
	day    int64  // it aired, in days; 0 unknown
}

// sameEpisodes are the episodes of the other orders that are stored of a show
// which are proven to be one of the order it is shown in.
//
// The key both have is no proof, and neither are the ids beside each other in
// its row: a provider's order is matched to the episodes that are stored by its
// numbers too (writeOrderSeasons), and how is not written down.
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
	nowWhole, err := c.wholeSeasons(ctx, db, show, order, now)
	if err != nil {
		return nil, err
	}
	for was, episodes := range lists {
		if was.Source == order.Source {
			continue
		}
		whole, err := c.wholeSeasons(ctx, db, show, was, episodes)
		if err != nil {
			return nil, err
		}
		for i, j := range pairEpisodes(episodes, now, whole, allRegular(nowWhole)) {
			add(was.Source, episodes[i], now[j].key)
		}
	}
	if own && addsSpecials(show, order) {
		// TMDB's specials that the order does not have are shown as they are.
		placed := map[core.RatingKey]bool{}
		for _, e := range now {
			placed[e.key] = true
		}
		for _, e := range lists[tmdbAired] {
			if e.season == 0 && e.id != 0 && !placed[e.key] {
				add(core.MetadataTMDB, e, e.key)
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
	rows, err := db.QueryContext(ctx, `SELECT o.provider,o.order_kind,o.season,o.episode_key,o.title,o.air_date,t.tmdb_id,t.tvdb,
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
		if err := rows.Scan(&order.Source, &order.Kind, &e.season, &e.key, &title, &date, &ids.TMDB, &ids.TVDB, &given); err != nil {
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
	rows, err := db.QueryContext(ctx, `SELECT t.key,t.season,t.tmdb_id,CASE WHEN n.key IS NULL THEN t.title ELSE '' END,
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
		if err := rows.Scan(&e.key, &e.season, &e.id, &title, &stamp); err != nil {
			return nil, err
		}
		if e.title = episodeName(title); stamp != 0 {
			e.day = airDay(time.Unix(stamp, 0).UTC())
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// wholeSeasons says of each season of an order whether all of it is among episodes.
func (c *Catalog) wholeSeasons(ctx context.Context, db identityQueryDB, show *core.Title, order core.EpisodeOrder, episodes []factEpisode) (map[int]bool, error) {
	counts, _, err := c.seasonCounts(ctx, db, show, order)
	if err != nil {
		return nil, err
	}
	stored, out := map[int]int{}, make(map[int]bool, len(counts))
	for _, e := range episodes {
		stored[e.season]++
	}
	for season, n := range counts {
		// One that was only announced has none.
		out[season] = n.whole(stored[season]) || n.published && n.episodes <= 0 && stored[season] == 0
	}
	return out, nil
}

func allRegular(whole map[int]bool) bool {
	regular := false
	for season, all := range whole {
		if season > 0 && !all {
			return false
		}
		regular = regular || season > 0
	}
	return regular
}

// maxAirShift is how far apart, in days, two providers may date all of a season.
const maxAirShift = 31

// pairEpisodes finds which episode of now each one of was is, by one of two proofs;
// one that has none is left out.
//
//   - It has the same date and the same title, which only one episode has in either
//     list.
//   - It is of a whole regular season whose dates prove all of it: every episode has
//     one, on which either list has no other episode, and now, which is loaded to the
//     end, has them all among its regular episodes. The titles may be in two
//     languages; but one that both lists have once must not be on another day. And
//     the dates fit in one way only: where they would a few days on or back as well,
//     as in a show that never pauses, one list can be off by that much, and each
//     episode would be taken for its neighbour.
func pairEpisodes(was, now []factEpisode, whole map[int]bool, loaded bool) map[int]int {
	out := map[int]int{}
	old, new := newFacts(was), newFacts(now)
	for i, e := range was {
		if e.day == 0 || e.title == "" {
			continue
		}
		at := factName{e.day, e.title}
		if j := new.names[at]; len(j) == 1 && len(old.names[at]) == 1 {
			out[i] = j[0]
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
		if len(pairs) != len(season) || new.fitsShifted(was, season) {
			continue
		}
		for i, j := range pairs {
			out[i] = j
		}
	}
	return out
}

type factName struct {
	day   int64
	title string
}

// facts finds the episodes of a list by what is said of them.
type facts struct {
	days    map[int64][]int
	regular map[int64]bool // a regular episode aired on the day
	titles  map[string][]int
	names   map[factName][]int
}

func newFacts(list []factEpisode) facts {
	f := facts{map[int64][]int{}, map[int64]bool{}, map[string][]int{}, map[factName][]int{}}
	for i, e := range list {
		f.titles[e.title] = append(f.titles[e.title], i)
		if e.day == 0 {
			continue
		}
		f.days[e.day] = append(f.days[e.day], i)
		f.regular[e.day] = f.regular[e.day] || e.season > 0
		f.names[factName{e.day, e.title}] = append(f.names[factName{e.day, e.title}], i)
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

var partNumbers = []string{
	"i", "ii", "iii", "iv", "v", "vi", "vii", "viii", "ix", "x",
	"one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten",
}

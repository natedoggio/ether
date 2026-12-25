package catalog

import (
	"cmp"
	"context"
	"maps"
	"regexp"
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
	list, err := c.factList(ctx, db, show, order, now)
	if err != nil {
		return nil, err
	}
	for was, episodes := range lists {
		if was.Source == order.Source {
			continue
		}
		old, err := c.factList(ctx, db, show, was, episodes)
		if err != nil {
			return nil, err
		}
		for i, j := range pairEpisodes(old, list) {
			// Where the order gives no id nobody could tell later who it was.
			if now[j].id != 0 {
				add(was.Source, episodes[i], now[j].key)
			}
		}
	}
	type place struct {
		by  core.MetadataSourceID
		key core.RatingKey
	}
	taken := map[place]int{}
	for who, key := range found {
		taken[place{who.by, key}]++
	}
	var out []core.SameEpisode
	for who, key := range found {
		if key != 0 && taken[place{who.by, key}] == 1 {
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

// factList is an order with what is known of its seasons.
type factList struct {
	episodes []factEpisode
	whole    map[int]bool
	all      bool // all regular seasons are there
}

func (c *Catalog) factList(ctx context.Context, db identityQueryDB, show *core.Title, order core.EpisodeOrder, episodes []factEpisode) (factList, error) {
	counts, listed, err := c.ownSeasonCounts(ctx, db, show, order)
	if err != nil {
		return factList{}, err
	}
	stored := map[int]int{}
	for _, e := range episodes {
		stored[e.season]++
	}
	seasons := listedSeasons(counts, stored)
	l := factList{episodes, make(map[int]bool, len(seasons)), core.AllThere(listed, seasons)}
	for _, s := range seasons {
		l.whole[s.Season] = s.Whole
	}
	return l, nil
}

// tells reports whether two lists have what a proof needs for an episode of a season of
// the old one: all of that season, and in the new list, where it could be any, all regular
// ones. Of the specials all in both. A season that is not loaded can have the very episode.
func tells(was, now factList, season int) bool {
	return was.whole[season] && (now.all || season == 0) && (now.whole[0] || season != 0)
}

// pairEpisodes finds which episode of now each one of was is, by one of two proofs
// (byTitle, bySeason). They are strict: one that has none is marked, and a person can say
// that it is right, but a wrong one would play as another. One old episode is one new
// one, and the other way round; where that does not hold neither is proven.
func pairEpisodes(was, now factList) map[int]int {
	named := byTitle(was, now)
	out := bySeason(was, now, named)
	maps.Copy(out, named)
	times := map[int]int{}
	for _, j := range out {
		times[j]++
	}
	maps.DeleteFunc(out, func(_, j int) bool { return times[j] > 1 })
	return out
}

// maxAirGap is how far apart, in days, two providers may date an episode: they go by the
// clocks of different places.
const maxAirGap = 2

// byTitle proves an episode by a title with a name in it (hasName), which is the same in
// both lists and there once in each without its numbers (withoutNumbers): a story in two
// parts can be one episode in the other list, and a word that nobody knows here can be
// that for "episode". Specials are of the same day.
func byTitle(was, now factList) map[int]int {
	old, new, out := titlesOf(was, withoutNumbers), titlesOf(now, withoutNumbers), map[int]int{}
	for title, i := range old {
		j := new[title]
		if len(i) != 1 || len(j) != 1 {
			continue
		}
		a, b, gap := was.episodes[i[0]], now.episodes[j[0]], int64(maxAirGap)
		if a.season == 0 {
			gap = 0
		}
		if a.title == b.title && hasName(a.title) && (a.season == 0) == (b.season == 0) && tells(was, now, a.season) &&
			a.day != 0 && b.day != 0 && max(a.day-b.day, b.day-a.day) <= gap {
			out[i[0]] = j[0]
		}
	}
	return out
}

// bySeason proves the episodes of regular seasons that both lists have alike, with
// the same numbers on the same days, three at least. All may be one day earlier, or later,
// if no two of the season are that close: else each would be taken for its neighbour. One
// list may have more at the end, of a season that goes on, if two are proven by title
// at their numbers. Nothing may say that it is not alike: no episode of it is proven to be
// at another place (named), and none has at its number another title than here, or none
// there, which is one of some other episode.
//
// Then each is the one with its number, if it is alone on its day, or has the same title
// there, with a name in it that no other has on the day, whatever their numbers are.
func bySeason(was, now factList, named map[int]int) map[int]int {
	from := map[int]int{}
	for i, j := range named {
		from[j] = i
	}
	whole := func(title string) string { return title }
	oldTitles, newTitles := titlesOf(was, whole), titlesOf(now, whole)
	oldNames, newNames := titlesOf(was, withoutNumbers), titlesOf(now, withoutNumbers)
	oldDays, newDays := daysOf(was), daysOf(now)
	new, out := numbersOf(now), map[int]int{}
	for season, a := range numbersOf(was) {
		b := new[season]
		if season == 0 || !tells(was, now, season) || a[0] < 0 || len(b) == 0 || b[0] < 0 {
			continue
		}
		pairs, proven, last := map[int]int{}, 0, 0
		for number, i := range a {
			if j, there := b[number]; there {
				pairs[i], last = j, max(last, number)
				if at, is := named[i]; is && at == j {
					proven++
				}
			}
		}
		if len(pairs) < 3 || !alike(was, now, pairs) {
			continue
		}
		only, between := [2]int{}, false // in one of the lists, and not at the end
		for n, list := range [2]map[int]int{a, b} {
			for number := range list {
				if _, both := [2]map[int]int{b, a}[n][number]; !both {
					only[n], between = only[n]+1, between || number < last
				}
			}
		}
		if between || only[0] > 0 && only[1] > 0 || only[0]+only[1] > 0 && proven < 2 {
			continue
		}
		against := false
		for number, i := range a {
			j, there := b[number]
			at, is := named[i]
			title := was.episodes[i].title
			against = against || is && (!there || at != j) || (!there || now.episodes[j].title != title) && hasName(title) && len(newTitles[title]) > 0
		}
		for number, j := range b {
			i, there := a[number]
			by, is := from[j]
			title := now.episodes[j].title
			against = against || is && (!there || by != i) || (!there || was.episodes[i].title != title) && hasName(title) && len(oldTitles[title]) > 0
		}
		if against {
			continue
		}
		for i, j := range pairs {
			e, o := was.episodes[i], now.episodes[j]
			name := withoutNumbers(e.title)
			if oldDays[e.day] == 1 && newDays[o.day] == 1 || e.title == o.title && hasName(e.title) && was.on(e.day, oldNames[name]) == 1 && now.on(o.day, newNames[name]) == 1 {
				out[i] = j
			}
		}
	}
	return out
}

// alike reports whether two lists have episodes on the same days, or all of them one day
// earlier, or later.
func alike(was, now factList, pairs map[int]int) bool {
	var days []int64
	var by int64
	for i, j := range pairs {
		a, b := was.episodes[i].day, now.episodes[j].day
		if a == 0 || b == 0 || len(days) > 0 && b-a != by {
			return false
		}
		by, days = b-a, append(days, a)
	}
	if by == 0 {
		return true
	}
	slices.Sort(days)
	for i := range days[1:] {
		if days[i+1]-days[i] <= 1 {
			return false
		}
	}
	return by == 1 || by == -1
}

// numbersOf finds the episodes of a list by season and number. A season that has a number
// twice has a -1 at 0.
func numbersOf(l factList) map[int]map[int]int {
	out := map[int]map[int]int{}
	for i, e := range l.episodes {
		if out[e.season] == nil {
			out[e.season] = map[int]int{}
		}
		if _, twice := out[e.season][e.number]; twice {
			i = -1
			out[e.season][0] = i
		}
		out[e.season][e.number] = i
	}
	return out
}

// titlesOf finds the episodes of a list by what of their titles counts.
func titlesOf(l factList, counts func(string) string) map[string][]int {
	out := map[string][]int{}
	for i, e := range l.episodes {
		out[counts(e.title)] = append(out[counts(e.title)], i)
	}
	return out
}

// on counts those of some episodes that are of a day.
func (l factList) on(day int64, episodes []int) (n int) {
	for _, i := range episodes {
		if l.episodes[i].day == day {
			n++
		}
	}
	return n
}

// daysOf counts the episodes and specials of each day.
func daysOf(l factList) map[int64]int {
	out := map[int64]int{}
	for _, e := range l.episodes {
		out[e.day]++
	}
	return out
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

// withoutNumbers is a title without any number in it, and without the words for a part.
// Digits never count, also where they are written together with a word ("Ep01").
func withoutNumbers(title string) string {
	words := slices.DeleteFunc(strings.Fields(title), ordinal.MatchString)
	words = strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsNumber(r) {
			return -1
		}
		return r
	}, strings.Join(words, " ")))
	return strings.Join(slices.DeleteFunc(words, func(word string) bool { return isNumber(word) || partWords[word] }), " ")
}

// hasName reports whether a title says more than which number an episode has, or what
// kind of episode it is: something is left of it without the numbers and those words.
// Several episodes can have such a title in turn, as the lists are changed.
func hasName(title string) bool {
	return slices.ContainsFunc(strings.Fields(withoutNumbers(title)), func(word string) bool { return !labelWords[word] })
}

// isNumber reports whether a word of a title without its digits is a number, in words or
// in Roman, Chinese or Japanese ones, also with the word for an episode that is written
// together with it.
func isNumber(word string) bool {
	return numberWords[word] || romanNumber.MatchString(word) || strings.Trim(word, hanNumbers) == ""
}

// ordinal is a number with what makes it an ordinal ("4th").
var ordinal = regexp.MustCompile(`^[0-9]+\pL{1,4}$`)

var romanNumber = regexp.MustCompile(`^x{0,3}(ix|iv|v?i{0,3})$`)

// hanNumbers are the numbers up to a thousand, and the signs for the number of an
// episode, part or chapter in Chinese, Japanese and Korean.
const hanNumbers = "\u4e00\u4e8c\u4e09\u56db\u4e94\u516d\u4e03\u516b\u4e5d\u5341\u767e\u5343\u96f6\u3007" +
	"\u7b2c\u8a71\u8bdd\u96c6\u56de\u7ae0\u90e8\u4e0a\u4e0b\u4e2d\u524d\u5f8c\u540e\u7de8\u7f16\u7bc7\uc81c\ud654\ud68c\ubd80"

func words(list string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.Fields(list) {
		out[word] = true
	}
	return out
}

var (
	// numberWords count in the languages that most lists are in.
	numberWords = words(`zero one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen twenty thirty forty fifty
first second third fourth fifth sixth seventh eighth ninth tenth
eins zwei drei vier funf fuenf fünf sechs sieben acht neun zehn elf zwolf zwoelf zwölf erste zweite dritte
un une deux trois quatre cinq sept huit neuf dix onze douze premier premiere première deuxieme deuxième
uno una dos tres cuatro cinco seis siete ocho nueve diez primero segundo tercero
due tre quattro cinque sei sette otto nove dieci prima seconda terza primo secondo terzo
um uma dois duas quatro sete oito dez een twee drie vijf zes zeven negen tien`)
	// partWords stand beside the number of a part.
	partWords = words(`part parts pt teil partie parte deel del`)
	// labelWords say what an episode is, and nothing of what is in it.
	labelWords = words(`episode episodes ep eps chapter act volume vol season series number no nr
special specials preview previews trailer teaser recap recaps finale final pilot premiere opening ending bonus extra extras ova oad
behind scenes making of featurette interview interviews clip clips deleted blooper bloopers reunion highlights compilation introduction intro prologue epilogue
to be announced determined confirmed tba tbd tbc untitled unknown title
folge kapitel staffel sonderfolge spezial chapitre épisode saison spécial speciale capitulo capítulo episodio episódio temporada stagione especial capitolo aflevering hoofdstuk avsnitt afsnit odcinek bolum bölüm
エピソード 에피소드
the a an and in on for der die das le la les el los las il lo gli l de du des o os as`)
)

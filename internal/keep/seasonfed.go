package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// What the household's feeds brought of a kept show counts for its seasons like
// the list of a search. It is read anew at each look at a season, before a lead
// is chosen (withFed), so nothing of it is stored, and it causes no request.
//
// New rows of the feeds only hint at the seasons they can be of. A hinted season
// is looked at out of its turn, and that look does nothing but put it in line for
// a lead if there is a release for it. Hints are in the memory of the leader's
// term: a lost one costs time, for each season with something missing is looked at
// once a day (askMissing).

const (
	// hintsFrom is how old the rows are that a new term begins with: what came
	// while no server led, or nobody listened.
	hintsFrom = 72 * time.Hour
	// hintsAgain is how much of what was read is read again, for a row is written
	// down a little after the time it has.
	hintsAgain = 5 * time.Minute
	// hintEvery is how often a season is looked at for hints at the most.
	hintEvery = 5 * time.Minute
	// namesAnew is when the names of all kept shows are read again.
	namesAnew = 24 * time.Hour
	// loadedAfter is when it is asked again for an anime whose names and numbers
	// were not loaded, once; loadingAgain is when that may be done another time.
	loadedAfter  = 30 * time.Minute
	loadingAgain = 20 * time.Hour
	// fedPart is for how many episodes the rows are judged at once: each judgement
	// has all rows, also those that it refuses.
	fedPart = 50
)

// mayHint is what a look at a hinted season may do (Seasons.look).
const mayHint = "hint"

// seasonHints are what a term knows of the feeds' rows.
type seasonHints struct {
	fresh, began bool // rows can have come since they were read last; they were read
	after        core.FeedMark
	first        time.Time                    // of the last row that was read
	again        time.Time                    // after a failure not read before
	heard        map[core.FeedPlace]time.Time // the rows that would be read again

	rootNames                          // of what misses something
	paging    bool                     // in the middle of new rows, with the titles that may wait
	titles    map[int64]core.RatingKey // by their keeps
	filled    map[core.RatingKey]bool  // the shows that take what feeds bring for their seasons

	// The same for the titles that have their copies, which nothing above waits for
	// (hintCopies): the names, the keys of the new rows, and when to try again.
	copies      rootNames
	fed         map[string]bool
	copiesAgain time.Time

	// due is when to look at a hinted season, or title that is kept by itself: that
	// has its own key and the season aTitle (titlefed.go). Of a film or show with copies
	// it is aCopy, which only copyHint sees.
	due     map[seasonKey]time.Time
	looked  map[seasonKey]time.Time // when the feeds were asked for one last
	loading map[seasonKey]time.Time // when something of one was not loaded
	turn    bool                    // the last turn was a hint's, not a search's

	ranks    map[core.RatingKey]bool      // which of the hinted only lists want (ofLists)
	ranksAt  time.Time                    // when these were read
	ranksOld bool                         // and that was before this turn
	kept     map[core.RatingKey]bool      // the titles whose hint stays while their job is at work (keep)
	rounds   map[core.RatingKey]*fedRound // of titles in several versions, while some have still to have their turn
	tries    []fedTry
	sweepAt  time.Time // when the titles that wait are gone through next, or on
	swept    int64     // the keep of the last of them
}

// rootNames are the names of films and shows.
type rootNames struct {
	shows   map[core.RatingKey]showNames
	names   map[string][]core.RatingKey // those that have a key
	namesAt time.Time                   // when all names were read
}

// showNames are the keys that a row of a show can have, as far as its names are
// known.
type showNames struct {
	keys []string
	all  bool
	year int // a film's, 0 for a show
}

// FeedsRead says that feeds brought rows.
func (t *Seasons) FeedsRead() { t.hints.fresh = true }

// feeds are the household's, nil without any.
func (t *Seasons) feeds() *Feeds {
	if t.Feeds == nil {
		return nil
	}
	return t.Feeds()
}

// withFed joins what feeds brought, and what was found at one source (AtOne), to the lists of
// the episodes that a lead could be for, and decides anew. asked says that there were such. An error is told
// of; the season goes on without them, until its next look.
func (t *Seasons) withFed(ctx context.Context, st seasonState, show showRow, f *seasonFacts, step seasonMove) (_ seasonMove, asked bool, err error) {
	feeds, h, found := t.feeds(), &t.hints, len(t.One.foundFor(st.seasonKey, f.now)) > 0
	if !show.policy.Feeds {
		feeds = nil
	}
	if len(step.open) == 0 {
		return step, false, nil
	}
	var at []int
	for i, e := range f.missing {
		if slices.Contains(step.open, e.KeepID) {
			at = append(at, i)
		}
	}
	if feeds != nil || found {
		h.looks(st.seasonKey, f.now)
	}
	t.One.joinTo(f, st.seasonKey, at)
	var rows *foundRows
	var loading bool
	if feeds != nil {
		rows, err = feeds.find(ctx, st.show, f.now, func() bool { return ctx.Err() != nil })
		loading = errors.Is(err, errLoading)
	}
	// What is stored is had whatever its indexer gives out and whether feeds are read or not.
	if serr := t.storedFor(ctx, f, at, rows); serr != nil {
		return step, true, serr
	}
	if rows != nil && err == nil {
		loading, err = feeds.joinTo(ctx, f, st.show, at, rows)
	}
	if loading {
		h.loads(st.seasonKey, f.now)
	}
	switch {
	case errors.Is(err, core.ErrSourceUnavailable), errors.Is(err, core.ErrNotFound):
		return nextStep(*f), true, nil // nobody can tell, and the next look asks again
	case err != nil:
		return step, true, err
	}
	return nextStep(*f), feeds != nil || found, nil
}

// storedFor asks once which NZBs are stored of those that the episodes at these places have in
// their lists, and of the rows of the feeds.
func (t *Seasons) storedFor(ctx context.Context, f *seasonFacts, at []int, rows *foundRows) (err error) {
	if !f.nzbs {
		return nil
	}
	picks := map[string]Pick{}
	if rows != nil {
		for _, r := range rows.nzbs {
			p := FoundPick(r)
			picks[p.offerKey()] = p
		}
	}
	for _, i := range at {
		for _, o := range f.missing[i].offers {
			if o.nzb() {
				picks[o.key()] = o.pick
			}
		}
	}
	f.stored, err = t.storedOf(ctx, picks)
	return err
}

// storedOf are those of the NZBs picked that are stored, by their offerKey. The store is asked
// once for all of them.
func (t *Seasons) storedOf(ctx context.Context, picks map[string]Pick) (map[string]bool, error) {
	if t.Stored == nil || len(picks) == 0 {
		return nil, nil
	}
	keys := slices.Sorted(maps.Keys(picks))
	rows := make([]core.Release, len(keys))
	for i, key := range keys {
		rows[i] = picks[key].release()
	}
	has, err := t.Stored(ctx, rows)
	if err != nil {
		return nil, err
	}
	stored := map[string]bool{}
	for i, key := range keys {
		stored[key] = has[i]
	}
	return stored, nil
}

// joinTo joins the rows that feeds brought of a show to the missing episodes at these
// places of its season's facts. They are judged for a part of
// the episodes at a time. loading says that something of an anime is not known yet.
func (f *Feeds) joinTo(ctx context.Context, facts *seasonFacts, show core.RatingKey, at []int, rows *foundRows) (loading bool, err error) {
	giveWay := func() bool { return ctx.Err() != nil }
	facts.knowPrivate(rows.private)
	facts.fedAt = rows.fedAt
	if facts.nzbs {
		both := *rows
		both.offered, rows = slices.Concat(rows.offered, rows.nzbs), &both
	}
	for part := range slices.Chunk(at, fedPart) {
		if giveWay() {
			return loading, ctx.Err()
		}
		found, err := f.forMissing(ctx, facts, show, part, rows, giveWay)
		if err != nil {
			return loading, err
		}
		loading = loading || slices.ContainsFunc(found, func(r core.KeepSeasonReview) bool { return errors.Is(r.Err, errLoading) })
		facts.join(part, found)
	}
	return loading, nil
}

// forMissing are the answers of the feeds for the missing episodes at these
// places, each for the one a keep is about. The packs among them that are known
// not to have an episode are noted with it.
func (f *Feeds) forMissing(ctx context.Context, facts *seasonFacts, show core.RatingKey, at []int, rows *foundRows, giveWay func() bool) ([]core.KeepSeasonReview, error) {
	out := make([]core.KeepSeasonReview, len(at))
	var asks []core.KeepSeasonEpisode
	var places []int // of the asks in out
	for n, i := range at {
		v := facts.missing[i].Vacancy
		switch t, err := f.Title(ctx, v.TitleKey); {
		case errors.Is(err, core.ErrNotFound) || err == nil && (t == nil || t.Key != v.TitleKey || feedRoot(t) != show || v.About.Other(StoryOf(t))):
			out[n].Err = core.ErrNotFound // its number is another's now, or nobody's
		case err != nil:
			return nil, err
		default:
			asks, places = append(asks, core.KeepSeasonEpisode{Title: t, KeepAsker: v.KeepAsker}), append(places, n)
		}
	}
	if len(asks) == 0 {
		return out, nil
	}
	found := f.rank(ctx, asks, rows, giveWay)
	for k, n := range places {
		if out[n].Err = core.ErrSourceUnavailable; k < len(found) {
			out[n] = found[k]
		}
	}
	for k, gaps := range f.gaps(ctx, asks, found) {
		for _, content := range gaps {
			facts.missing[at[places[k]]].lack(content)
		}
	}
	return out, ctx.Err()
}

// gaps are, for each of asks, the packs found for it that do not have it, as far
// as their files are known. A pack is asked for a title once, whatever versions it is for.
func (f *Feeds) gaps(ctx context.Context, asks []core.KeepSeasonEpisode, found []core.KeepSeasonReview) map[int][]string {
	if f.PackEpisodes == nil {
		return nil
	}
	type offered struct {
		rows   []core.Release
		titles []*core.Title
		asks   [][]int // of each title
	}
	packs := map[string]*offered{}
	for i, r := range found {
		for _, rel := range r.Eligible {
			// A number of another order is not what the files are named by.
			if _, plain := packNumber(rel); !plain || rel.TorrentInfoHash() == "" || !SeveralEpisodes(rel.Name) {
				continue
			}
			p := packs[rel.TorrentInfoHash()]
			if p == nil {
				p = &offered{}
				packs[rel.TorrentInfoHash()] = p
			}
			if n := slices.IndexFunc(p.titles, func(t *core.Title) bool { return t.Key == asks[i].Title.Key }); n >= 0 && !slices.Contains(p.asks[n], i) {
				p.asks[n] = append(p.asks[n], i)
				continue
			}
			p.rows, p.titles, p.asks = append(p.rows, rel), append(p.titles, asks[i].Title), append(p.asks, []int{i})
		}
	}
	gaps := map[int][]string{}
	for hash, p := range packs {
		has, known, err := f.PackEpisodes(ctx, p.rows, p.titles)
		if err != nil || !known {
			continue
		}
		for i, yes := range has {
			if yes {
				continue
			}
			for _, ask := range p.asks[i] {
				gaps[ask] = append(gaps[ask], hash)
			}
		}
	}
	return gaps
}

// knowPrivate notes torrents that are private, whoever lists them.
func (f *seasonFacts) knowPrivate(private map[string]bool) {
	if f.private == nil {
		f.private = map[string]bool{}
	}
	maps.Copy(f.private, private)
}

// join joins what feeds brought, for the missing episodes at these places, to the
// lists of the last search. It is the one way in for what the season did not search for
// itself. NZBs come as Service.Later gives them. A release is there once for an episode, with all that
// either knows: private if one of them says so, not for an episode that its files
// are known not to have, and of the better step. Of two torrents that are as good
// the one that the search listed comes first.
func (f *seasonFacts) join(at []int, found []core.KeepSeasonReview) {
	f.knowPrivate(nil)
	for _, r := range found {
		for _, rel := range r.Eligible {
			f.private[rel.TorrentInfoHash()] = f.private[rel.TorrentInfoHash()] || rel.Private
		}
		for _, out := range r.RuledOut {
			f.private[out.Release.TorrentInfoHash()] = f.private[out.Release.TorrentInfoHash()] || out.Release.Private
		}
		delete(f.private, "") // each NZB says that for itself
	}
	for n, i := range at {
		e, r := &f.missing[i], found[n].KeepReview
		e.offers = slices.DeleteFunc(e.offers, func(o seasonOffered) bool { return e.lacking[o.key()] })
		if found[n].Err != nil {
			continue
		}
		stored := map[string]seasonOffered{}
		for _, o := range e.offers {
			if had, ok := stored[o.key()]; !ok || o.step > had.step {
				stored[o.key()] = o
			}
		}
		listed, fed := slices.Clone(e.offers), []seasonOffered(nil)
		for k, rel := range r.Eligible {
			o := seasonOffered{pick: fedPick(rel, e.About), pack: SeveralEpisodes(rel.Name), onAccount: f.onAccount[rel.TorrentInfoHash()]}
			content := o.key()
			if k >= len(r.Steps) || !o.pick.usable() || o.nzb() && (o.pick.GUID == "" || o.pick.Link == "") || e.lacking[content] || slices.ContainsFunc(fed, func(o seasonOffered) bool { return o.key() == content }) {
				continue
			}
			o.step = r.Steps[k]
			if had, ok := stored[content]; ok {
				if had.step >= o.step {
					continue
				}
				listed = slices.DeleteFunc(listed, func(o seasonOffered) bool { return o.key() == content })
				o.pack, o.onAccount = o.pack || had.pack, o.onAccount || had.onAccount
			}
			fed = append(fed, o)
		}
		e.offers = make([]seasonOffered, 0, len(listed)+len(fed))
		for _, o := range fed {
			for len(listed) > 0 && listed[0].step >= o.step {
				e.offers, listed = append(e.offers, listed[0]), listed[1:]
			}
			e.offers = append(e.offers, o)
		}
		e.offers = append(e.offers, listed...)
	}
	for i := range f.missing {
		for k := range f.missing[i].offers {
			p := &f.missing[i].offers[k].pick
			p.Private = p.Private || f.private[p.Content]
			if at := f.fedAt[p.offerKey()]; at != 0 {
				p.Listed = at
			}
		}
	}
}

func fedPick(rel core.Release, about Story) Pick {
	p := FoundPick(rel)
	p.Episode = about.id()
	return p
}

// FoundPick is a release that a search or a feed found, as a job that ranks it without its
// source keeps it: with all that this said of it. An NZB comes as Service.Later gives it.
func FoundPick(rel core.Release) Pick {
	posted, published := postedBeside(ms(rel.UsenetDate), ms(rel.PubDate))
	p := Pick{Version: 1, Source: rel.IndexerID, Release: rel.ID, Content: rel.TorrentInfoHash(), Name: rel.Name, Size: rel.Size, Private: rel.Private,
		Language: rel.SourceLanguage, Audio: statedAudio(rel), Posted: posted, Published: published}
	if rel.Protocol == core.ProtocolUsenet {
		p.Protocol, p.GUID, p.Link = UsenetProtocol, rel.GUID, rel.NZBURL
		if p.GUID == "" && p.Link == "" {
			p.Saved = rel.ContentID
		}
	}
	target := core.ReleaseTarget{}
	if rel.Target != nil {
		target = *rel.Target
	}
	// A film's target does not say whose release its source said it is, by which
	// the job judges it again (resolver.Service.OfferedForKeep).
	if target.ReportedIDs == (core.IDs{}) {
		target.ReportedIDs = rel.ReportedTitleIDs()
	}
	if rel.Target != nil || target.ReportedIDs != (core.IDs{}) {
		b, _ := json.Marshal(target)
		p.Target = string(b)
	}
	return p
}

// postedBeside is when a release was posted, as its source says, or else when it was listed,
// which is said as well only if both are and differ.
func postedBeside(posted, listed int64) (at, published int64) {
	if posted == 0 || posted == listed {
		return listed, 0
	}
	return posted, listed
}

// statedAudio are the languages of a release that its source says and its name does not
// (Pick.Audio).
func statedAudio(rel core.Release) string {
	named := releaseparse.Parse(rel.Name).Languages
	return strings.Join(slices.DeleteFunc(slices.Clone(rel.Info.Languages), func(l string) bool { return slices.Contains(named, l) }), ",")
}

// How much is written down of a search: the first torrents and the first NZBs. What is tried of
// them is another number (Job.TriesLeft).
const (
	askedTorrents = 10
	AskedNZBs     = 10
)

// FoundPicks are the releases that are written down of what a search found for a title,
// best first. later gives an NZB with its GUID and link as they are written down, false for
// one that could not be asked for later; nil: NZBs are not kept.
func FoundPicks(rows []core.Release, later func(core.Release) (core.Release, bool)) (found []Pick) {
	torrents, nzbs := 0, 0
	for _, r := range rows {
		if r.Target != nil { // what its source said; the rest is the title's
			r.Target = &core.ReleaseTarget{PackID: r.Target.PackID, FileName: r.Target.FileName, ReportedIDs: r.Target.ReportedIDs}
		}
		switch {
		case r.Protocol == core.ProtocolTorrent && TorrentHash(r.TorrentInfoHash()) && torrents < askedTorrents:
			torrents++
		case r.Protocol == core.ProtocolUsenet && nzbs < AskedNZBs && later != nil:
			var ok bool
			if r, ok = later(r); !ok {
				continue
			}
			nzbs++
		default:
			continue
		}
		found = append(found, FoundPick(r))
	}
	return found
}

// offeredOf are the releases that a search found for an episode as its season is offered them
// (seasonFacts.join), with their steps: of each kind as many as FoundPicks writes down.
func offeredOf(r core.KeepReview, later func(core.Release) (core.Release, bool)) (of core.KeepReview) {
	torrents, nzbs := 0, 0
	for i, rel := range r.Eligible[:min(len(r.Eligible), len(r.Steps))] {
		if rel.Protocol == core.ProtocolUsenet {
			ok := later != nil && nzbs < AskedNZBs
			if ok {
				rel, ok = later(rel)
			}
			if !ok {
				continue
			}
			nzbs++
		} else if torrents++; torrents > askedTorrents {
			continue
		}
		of.Eligible, of.Steps = append(of.Eligible, rel), append(of.Steps, r.Steps[i])
	}
	return of
}

// TorrentHash reports whether hash is one that a torrent can be added by.
func TorrentHash(hash string) bool {
	_, err := hex.DecodeString(hash)
	return len(hash) == 40 && err == nil
}

// hint has a season looked at out of its turn, from at on.
func (h *seasonHints) hint(season seasonKey, at time.Time) {
	if r := h.rounds[season.show]; r != nil && season.season == aTitle {
		r.again = earliest(r.again, at) // the rest of this one is due already
		return
	}
	if next := h.looked[season].Add(hintEvery); at.Before(next) {
		at = next
	}
	if had, ok := h.due[season]; ok && !at.Before(had) {
		return
	}
	if h.due == nil {
		h.due = map[seasonKey]time.Time{}
	}
	h.due[season] = at
}

// looks says that the feeds are asked for a season now: that is what a hint is
// for, whoever has it looked at.
func (h *seasonHints) looks(season seasonKey, now time.Time) {
	delete(h.due, season)
	maps.DeleteFunc(h.looked, func(_ seasonKey, at time.Time) bool { return now.Sub(at) >= hintEvery })
	if h.looked == nil {
		h.looked = map[seasonKey]time.Time{}
	}
	h.looked[season] = now
}

// loads has it asked once more for a season of which something is being loaded.
func (h *seasonHints) loads(season seasonKey, now time.Time) {
	maps.DeleteFunc(h.loading, func(_ seasonKey, at time.Time) bool { return now.Sub(at) >= loadingAgain })
	if at, again := h.loading[season]; again {
		if then := at.Add(loadedAfter); then.After(now) {
			h.hint(season, then) // this look was for something else
		}
		return
	}
	if h.loading == nil {
		h.loading = map[seasonKey]time.Time{}
	}
	h.loading[season] = now
	h.hint(season, now.Add(loadedAfter))
}

// hinted is the season, or the title, whose hint is due longest, or when the next one
// is. Those that people want come before those only lists want (ofLists), and then
// seasons before titles; titles says which of those have their turn. While titles leave
// their lists what only lists want is passed over, as a show is that an import brings in,
// and nobody waits for a time of it.
func (h *seasonHints) hinted(now time.Time, ofLists, importing map[core.RatingKey]bool, leaving bool, titles func(ofList bool) bool) (due *seasonKey, next time.Time) {
	var at time.Time
	before := func(a, b seasonKey, at, bt time.Time) bool {
		return cmp.Or(cmp.Compare(store.BoolInt(ofLists[a.show]), store.BoolInt(ofLists[b.show])), cmp.Compare(store.BoolInt(a.season == aTitle), store.BoolInt(b.season == aTitle)),
			at.Compare(bt), cmp.Compare(a.show, b.show), cmp.Compare(a.season, b.season)) < 0
	}
	for key, when := range h.due {
		switch {
		case key.season == aCopy || key.season == aTitle && !titles(ofLists[key.show]) || leaving && ofLists[key.show] || importing[key.show]:
		case when.After(now):
			next = earliest(next, when)
		case due == nil || before(key, *due, when, at):
			due, at = &key, when
		}
	}
	return due, next
}

// ranksAnew is how long the ranks of what is hinted at count while one turn follows the other.
// With thousands of hints each would else read them all again. A turn that finds nothing to do
// by such ranks reads them itself: nothing may come after it for long (choose).
const ranksAnew = time.Minute

// ofLists says of the shows and titles with a hint, and of the show of a season, if
// there is one, which only lists want. Of a hint that is so for ranksAnew after it was read.
func (t *Seasons) ofLists(ctx context.Context, season *seasonKey, now time.Time) (map[core.RatingKey]bool, error) {
	h := &t.hints
	if h.ranksOld = h.ranks != nil && now.Sub(h.ranksAt) < ranksAnew && !now.Before(h.ranksAt); !h.ranksOld {
		h.ranks, h.ranksAt = map[core.RatingKey]bool{}, now
	}
	shows, titles, out := map[core.RatingKey]bool{}, map[core.RatingKey]bool{}, t.hints.ranks
	for key := range t.hints.due {
		if _, known := out[key.show]; known {
			continue
		}
		switch key.season {
		case aCopy:
		case aTitle:
			titles[key.show] = true
		default:
			shows[key.show] = true
		}
	}
	if season != nil && len(t.hints.due) > 0 {
		shows[season.show] = true
	}
	for _, of := range []struct {
		keys  map[core.RatingKey]bool
		query string
	}{
		{shows, `SELECT DISTINCT show_key,` + seasonRankSQL + ` FROM keep_seasons WHERE show_key`},
		{titles, hintRankSQL},
	} {
		if len(of.keys) == 0 {
			continue
		}
		query, err := t.Store.ranked(ctx, of.query)
		if err != nil {
			return nil, err
		}
		if err := inChunks(slices.Sorted(maps.Keys(of.keys)), func(in string, args []any) error {
			return t.Store.each(ctx, query+in, func(rows *sql.Rows) error {
				var key core.RatingKey
				var rank int
				err := rows.Scan(&key, &rank)
				// The seasons of a show can differ, and its offers have one turn: that of its first.
				lists, read := out[key]
				out[key] = rank > 0 && (lists || !read)
				return err
			}, args...)
		}); err != nil {
			return nil, err
		}
		for key := range of.keys {
			if _, kept := out[key]; !kept {
				out[key] = false
			}
		}
	}
	return out, nil
}

// readHints reads one page of the rows that feeds listed for the first time since
// the last one, only their keys, and hints at the seasons they can be of. more
// says that there are others.
func (t *Seasons) readHints(ctx context.Context, now time.Time) (more bool, err error) {
	h, feeds := &t.hints, t.feeds()
	if feeds == nil || h.began && !h.fresh || now.Before(h.again) {
		return false, nil
	}
	h.again = now.Add(seasonRetry) // unless all of this works
	paging := h.paging
	h.paging = false
	after := h.after
	if !h.began {
		after = core.FeedMark{First: now.Add(-hintsFrom)}
	}
	rows, err := feeds.Since(ctx, after, feedPage)
	if errors.Is(err, core.ErrSourceUnavailable) {
		return false, nil // old rows are being made ready
	}
	if err != nil {
		return false, err
	}
	if !paging {
		// Once for all pages of a batch, and after its rows: a title that began to wait
		// before a row was there is among them.
		if h.titles, err = t.Store.mayWait(ctx, now); err != nil {
			return false, err
		}
		if err := t.readNames(ctx, feeds, h.titles, now); err != nil {
			return false, err
		}
	}
	shows := map[core.RatingKey]bool{}
	for _, row := range rows {
		if _, twice := h.heard[row.FeedPlace]; twice {
			continue
		}
		for _, key := range row.Keys {
			if t.Better != nil && len(h.fed) < 2*fedMost {
				if h.fed == nil {
					h.fed = map[string]bool{}
				}
				h.fed[key] = true
			}
			for _, show := range h.names[key] {
				shows[show] = true
			}
		}
	}
	var seasons []seasonKey
	var keeps []int64
	for keep, key := range h.titles {
		if shows[rootOf(key)] {
			keeps = append(keeps, keep)
		}
	}
	slices.Sort(keeps)
	titles, err := t.Store.theyWait(ctx, keeps, now)
	if err != nil {
		return false, err
	}
	for _, key := range titles {
		seasons = append(seasons, seasonKey{key, aTitle})
	}
	maps.DeleteFunc(shows, func(show core.RatingKey, _ bool) bool { return !h.filled[show] })
	if len(shows) > 0 {
		if err := inChunks(slices.Collect(maps.Keys(shows)), func(in string, args []any) error {
			// Not one that is about to be looked at, or that has a lead: it is
			// looked at when that is over. Nor one that misses nothing.
			return t.Store.each(ctx, `SELECT show_key,season FROM keep_seasons WHERE show_key`+in+` AND leads='' AND waits<>'`+SeasonWaitsLead+`' AND (look_at IS NULL AND waits<>'' OR look_at>?)`, func(rows *sql.Rows) error {
				var season seasonKey
				err := rows.Scan(&season.show, &season.season)
				seasons = append(seasons, season)
				return err
			}, append(args, ms(now))...)
		}); err != nil {
			return false, err
		}
	}
	for _, season := range seasons {
		h.hint(season, now)
	}
	if h.heard == nil {
		h.heard = map[core.FeedPlace]time.Time{}
	}
	for _, row := range rows {
		h.after, h.first, h.heard[row.FeedPlace] = row.FeedMark, row.First, row.First
	}
	maps.DeleteFunc(h.heard, func(_ core.FeedPlace, first time.Time) bool { return first.Before(h.first.Add(-hintsAgain)) })
	h.began, h.again, h.fresh = true, time.Time{}, len(rows) == feedPage
	if h.paging = h.fresh; !h.fresh {
		h.titles = nil
		h.after = core.FeedMark{First: now.Add(-hintsFrom)}
		if !h.first.IsZero() {
			h.after.First = h.first.Add(-hintsAgain)
		}
	}
	return h.fresh, nil
}

// rootOf is the film, or the show of an episode: whose names a release has.
func rootOf(key core.RatingKey) core.RatingKey {
	if key.Kind() == core.KindEpisode {
		return key.Parent().Parent()
	}
	return key
}

// feedShowsSQL has the shows with a season to look at. It begins with those: of all
// that is kept they are few.
const feedShowsSQL = `SELECT title_key,monitor FROM keep_titles k WHERE title_key IN (SELECT show_key FROM keep_seasons) AND scope='show' AND slot=? ORDER BY title_key`

// readNames sees to it that the names are known by which a row can be of a kept
// show that takes what feeds bring, or of titles that may wait. It reads those of shows
// that are new to it, or of which not all were known, and of all once a day. It loads
// nothing.
func (t *Seasons) readNames(ctx context.Context, feeds *Feeds, titles map[int64]core.RatingKey, now time.Time) error {
	h := &t.hints
	var kept []core.RatingKey
	h.filled = map[core.RatingKey]bool{}
	if err := t.Store.each(ctx, feedShowsSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		var monitor string
		var policy ShowPolicy
		err := rows.Scan(&key, &monitor)
		if json.Unmarshal([]byte(monitor), &policy) == nil && policy.Auto && policy.Feeds {
			kept, h.filled[key] = append(kept, key), true
		}
		return err
	}, AutoSlot); err != nil {
		return err
	}
	known := maps.Clone(h.filled)
	for _, key := range titles {
		if root := rootOf(key); root != 0 && !known[root] {
			kept, known[root] = append(kept, root), true
		}
	}
	return h.rootNames.read(ctx, feeds, kept, now)
}

// read sees to it that the names of the roots are known, and no others.
func (h *rootNames) read(ctx context.Context, feeds *Feeds, roots []core.RatingKey, now time.Time) error {
	shows, all := h.shows, h.shows == nil || now.Sub(h.namesAt) >= namesAnew
	if all {
		shows = nil
	}
	next := make(map[core.RatingKey]showNames, len(roots))
	var ask []core.RatingKey
	for _, key := range roots {
		if have := shows[key]; have.all {
			next[key] = have
		} else {
			ask = append(ask, key)
		}
	}
	if len(ask) == 0 && len(next) == len(shows) {
		return nil
	}
	if len(ask) > 0 {
		titles, err := feeds.Titles(ctx, ask)
		if err != nil {
			return err
		}
		for _, key := range ask {
			next[key] = showNames{all: true} // one that the catalogue leaves out has none
		}
		for _, title := range titles {
			names, known := feeds.names(&title)
			of := showNames{keys: releaseparse.TitleFeedKeys(title.IDs, names), all: known}
			if title.Type == core.TypeMovie {
				of.year = title.Year
			}
			next[title.Key] = of
		}
	}
	if h.shows = next; all {
		h.namesAt = now
	}
	h.names = map[string][]core.RatingKey{}
	for show, names := range next {
		for _, key := range names.keys {
			h.names[key] = append(h.names[key], show)
		}
	}
	return nil
}

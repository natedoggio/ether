package keep

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// nextStep is the one rule for what a season's turn does next, from what a look
// found (seasonFacts) alone, in this order:
//
//  1. A torrent that is held and can have episodes that miss: they are bound to it.
//  2. A release of the stored lists: a lead, a job for one episode that gets it.
//     The others are bound to it once it is there, by 1.
//  3. A search, once the first episode without a release is due.
//
// Else it waits for a time, or for a change. Whether a lead or a search may start
// now is the household's question, not the season's: the turn asks it.

const (
	// seasonRests is how long there is no lead after as many in a row that brought no copy as a
	// title has tries (seasonFacts.tries). A film without a release waits as long (maxNoRelease).
	seasonRests = 24 * time.Hour
	// missesRest is how long a lost title rests whose own job used up its adds (repair.go).
	missesRest = 7 * 24 * time.Hour
	// releaseLeads is how many leads may find that a release is nothing for
	// their episode before it is nothing for the season.
	releaseLeads = 3
	// listFor is how long the turn goes by a stored list. The job ranks the
	// release again by the rules of then. After that it goes only by what it has not tried
	// yet: that waited for its turn, and to search again would find the same.
	listFor = 7 * 24 * time.Hour
	// listForPerson is how long a person's list is left to the person.
	listForPerson = 10 * time.Minute
	// nothingFor is how long it counts that a torrent has nothing for an episode,
	// as its reading or its lead found, and lostFor how long a release gets no
	// lead after one of which nobody can tell whether it sent.
	nothingFor = 7 * 24 * time.Hour
	lostFor    = 7 * 24 * time.Hour
	// maxRefused is how many refused releases are remembered, the newest.
	maxRefused = 200
	// maxSaved is how many saved NZBs are remembered that the stored list does not name, the
	// newest: those that feeds brought.
	maxSaved = 200
)

// What a season waits for, or why it rests (keep_seasons.waits).
const (
	SeasonWaitsLead     = "lead"      // for its turn to get a release that it has found
	SeasonWaitsSearch   = "search"    // for its turn to be searched
	SeasonWaitsAdd      = "add"       // for a lead at work
	SeasonWaitsDue      = "due"       // for the time of the next search
	SeasonWaitsPerson   = "person"    // a person searched it just now, and may pick
	SeasonWaitsHeld     = "held"      // a torrent that is held could not be read
	SeasonWaitsAccount  = "account"   // no account takes what there is
	SeasonWaitsIndexer  = "indexer"   // an indexer gives out what there is only then
	SeasonWaitsNoSource = "source"    // no source can be asked
	SeasonWaitsAddsOff  = "adds-off"  // nothing may be added, and no NZB saved
	SeasonWaitsSends    = "sends"     // too many leads in a row brought no copy
	SeasonWaitsRelease  = "release"   // it was searched often enough and nothing was found
	SeasonWaitsPin      = "pin"       // a pin chooses what is missing
	SeasonWaitsNothing  = "no-search" // its releases go by date, or it cannot be searched by season
	SeasonWaitsRetry    = "retry"     // it could not be read or written just now
)

// missingEpisode is an episode that the show keeps and wants, that is out, and
// that may be bound (Vacancy).
type missingEpisode struct {
	Vacancy     // it misses its copy in this version
	number  int // in the season
	wait    SeasonWait
	pinned  bool
	// unserved: its version has no source, so no search is for it (servedBy).
	unserved bool
	// off is until when it gets no other lead: its last one ended for a reason of
	// its own.
	off    time.Time
	offers []seasonOffered // of the stored list, best first
	// lacking are the packs that are known not to have it.
	lacking map[string]bool
	// refused are the NZBs of its list that a person refuses it, by key.
	refused []string
	find    findable
}

func (e *missingEpisode) lack(content string) {
	if e.lacking == nil {
		e.lacking = map[string]bool{}
	}
	e.lacking[content] = true
}

// findable is whether a season search can be made for an episode. It is asked
// only when a search is next (Seasons.look).
type findable uint8

const (
	findsIt    findable = iota // it can, or nobody asked yet
	findsNot                   // it cannot
	findsLater                 // nobody can tell now
)

// seasonOffered is a release in the list of an episode.
type seasonOffered struct {
	pick      Pick
	step      int  // of its quality, higher is better
	pack      bool // it has more than the one episode
	onAccount bool // finished on an account when the list was made
	old       bool // the list is (listFor)
}

func (o seasonOffered) key() string { return o.pick.offerKey() }
func (o seasonOffered) nzb() bool   { return o.pick.Protocol == UsenetProtocol }

// seasonMeans is what the household can get for its seasons.
type seasonMeans struct {
	adds, nzbs bool     // some account takes an add; NZBs are saved
	takers     []string // Seasons.Takers
	nobody     bool     // none of those accounts can be read
	// pauses are those accounts that take no add for another reason than that they are full,
	// and until when (Seasons.Pauses). Store.noRoom goes by both.
	pauses map[string]time.Time
	// unread is until when an account that cannot be read keeps the seasons from NZBs,
	// zero for now (UnreadHolds).
	unread   time.Time
	indexers map[string]core.KeepIndexer // Seasons.Indexers
	heard    map[string]time.Time        // Seasons.heard
	// since is when somebody last edited what the indexers go by. What a job from before heard
	// of one counts no more.
	since time.Time
}

// kinds says something of torrents and of NZBs.
type kinds struct{ torrents, nzbs bool }

func (k kinds) of(nzb bool) bool { return nzb && k.nzbs || !nzb && k.torrents }
func (k kinds) any() bool        { return k.torrents || k.nzbs }

// seasonFacts is what a look at a season found.
type seasonFacts struct {
	season  int
	tries   int // how many leads in a row may bring no copy (Store.tries)
	now     time.Time
	adds    bool // some account takes an add
	nzbs    bool // NZBs are saved
	missing []missingEpisode
	held    []string // the show's torrents that can have several episodes, by their hash
	// holders are the versions whose episodes hold each of them; none for a torrent of
	// which every version is one.
	holders map[string][]string
	// What the last search said of a torrent, by its hash.
	private, onAccount map[string]bool
	refusals           Refusals // what persons refuse the missing episodes
	leads              []seasonLead
	sends              []seasonSend
	reads              []seasonRead
	counts             []leadCount
	// Until when there is no lead, because the season is left to a person who searched it.
	person time.Time
	// Until when there is none with a torrent, because no account that takes adds has room
	// (Store.noRoom), and with an NZB (seasonMeans.unread).
	paused, unread time.Time
	indexers       map[string]core.KeepIndexer // Seasons.Indexers, nil if it is not known
	heard          map[string]time.Time        // seasonMeans.heard, and what the leads that are over heard
	busy           kinds                       // those without a place for a lead now
	listed         map[string]bool             // what the stored list names, by key
	fedAt          map[string]int64            // when a feed listed an NZB first, by key (Pick.Listed)
	stored         map[string]bool             // the NZBs of the feeds that are stored, of an indexer that gives nothing now
	// free is until when its searches so far keep one in the background from
	// starting (seasonStarts.free).
	free time.Time
}

type stepKind uint8

const (
	stepWait   stepKind = iota // until at, zero for a change
	stepBind                   // keeps to the torrent content
	stepLead                   // pick for episode, chosen for keeps
	stepSearch                 // for all that miss
)

type seasonMove struct {
	do      stepKind
	content string
	version string // of the lead
	keeps   []int64
	episode Vacancy
	pick    Pick
	waits   string
	at      time.Time
	// line are the kinds that the season is in line for: nothing it can get now has a place.
	line kinds
	// open are the episodes that a lead could be for now, if there was a release.
	open []int64
}

// costless reports whether o costs neither an add nor a download: an account has it, or it is
// stored.
func (f seasonFacts) costless(o seasonOffered) bool {
	return o.onAccount || o.nzb() && (f.sent(o.key()).Saved || f.stored[o.key()])
}

// can reports whether the household gets anything of o's kind, and from its source.
func (f seasonFacts) can(o seasonOffered) bool {
	if !o.nzb() {
		return f.adds
	}
	_, ever := f.gives(o)
	return f.nzbs && ever
}

// gives is until when the indexer of the NZB o does not hand it out, zero for now, and
// whether it ever does. One that is saved needs no download, but its indexer has to be there:
// Ether finds it by that.
func (f seasonFacts) gives(o seasonOffered) (until time.Time, ever bool) {
	of, there := f.indexers[o.pick.Source]
	switch saved := f.sent(o.key()).Saved || f.stored[o.key()]; {
	case f.indexers != nil && !there:
		return time.Time{}, false
	case saved:
		return time.Time{}, true
	case of.Never:
		return time.Time{}, false
	}
	return later(of.Until, f.heard[o.pick.Source]), true
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// out reports whether o is none for e, now or later.
func (f seasonFacts) out(o seasonOffered, e missingEpisode) bool {
	t := f.sent(o.key())
	return !f.can(o) || f.bars(t, e) || f.lacks(e, o.key()) || o.old && t.tried()
}

// unproven reports whether o is an NZB whose file for e no check can prove whole.
func (f seasonFacts) unproven(o seasonOffered, e missingEpisode) bool {
	return slices.Contains(f.sent(o.key()).Unproven, e.TitleKey)
}

// holds is the one rule for what a release waits for, until when, and whether it can be had
// then, so that nothing else is searched for meanwhile; zero if it can be had now. Nothing of
// an old list holds up a search, and no NZB of which nobody can say anything: another search
// may find a better one. full is until when no account has room.
func (f seasonFacts) holds(o seasonOffered, full time.Time) (until time.Time, why string, waits bool) {
	wait := func(at time.Time, for_ string, had bool) {
		if at.After(f.now) && at.After(until) {
			until, why = at, for_
		}
		waits = waits || had && at.After(f.now)
	}
	t := f.sent(o.key())
	if wait(fromMS(t.Until), SeasonWaitsDue, t.Waits); t.Account {
		why = SeasonWaitsAccount
	}
	if o.nzb() {
		closed, _ := f.gives(o)
		wait(closed, SeasonWaitsIndexer, true)
		wait(f.unread, SeasonWaitsAccount, true)
	} else {
		wait(full, SeasonWaitsAccount, true)
	}
	return until, why, waits && !o.old && !t.silent()
}

// sent and read are what is known of a release; the zero value for nothing.
func (f seasonFacts) sent(content string) (none seasonSend) {
	for _, t := range f.sends {
		if t.Content == content {
			return t
		}
	}
	return none
}

func (f seasonFacts) read(content string) (none seasonRead) {
	for _, t := range f.reads {
		if t.Content == content {
			return t
		}
	}
	return none
}

// What is so of a torrent is so for every version of an episode: that it has no file for
// it. What came of it by the rules of one version is nothing to another: that has other
// rules, sources and tries.

// bars reports whether a lead with t for e is ruled out, but for Until. An episode that it
// has no file for counts once.
func (f seasonFacts) bars(t seasonSend, e missingEpisode) bool {
	if t.Refused || t.KeepsUntil <= ms(f.now) {
		return t.Refused
	}
	own := t.Unfit[e.Version]
	absent, more := f.absent(t.Keeps, t.Episodes)
	return len(absent)+more+len(own) >= releaseLeads || absent[e.TitleKey] || slices.Contains(own, e.KeepID)
}

// noteAbsent notes that a torrent has no file for the episode of keep.
func noteAbsent(keeps *[]int64, episodes *[]core.RatingKey, keep int64, episode core.RatingKey) {
	if !slices.Contains(*episodes, episode) {
		*keeps, *episodes = append(*keeps, keep), append(*episodes, episode)
	}
}

// absent are the episodes that a torrent has no file for, by what noteAbsent wrote. The
// first of keeps can be from before it named the episodes: these are told by who misses one
// now, and more are those of them that nobody can tell.
func (f seasonFacts) absent(keeps []int64, episodes []core.RatingKey) (of map[core.RatingKey]bool, more int) {
	of = map[core.RatingKey]bool{}
	for _, episode := range episodes {
		of[episode] = true
	}
	for _, id := range keeps[:max(0, len(keeps)-len(episodes))] {
		if i := slices.IndexFunc(f.missing, func(o missingEpisode) bool { return o.KeepID == id }); i >= 0 {
			of[f.missing[i].TitleKey] = true
		} else {
			more++
		}
	}
	return of, more
}

// lacks reports whether the torrent, which is held, is known to have nothing for e.
func (f seasonFacts) lacks(e missingEpisode, content string) bool {
	t := f.read(content)
	if t.Until <= ms(f.now) {
		return false
	}
	absent, _ := f.absent(t.Keeps, t.Episodes)
	return t.Useless || slices.Contains(t.Unfit, e.KeepID) || absent[e.TitleKey]
}

// refuses reports whether a person refuses e what content is the key of. Of an NZB only the
// list says what a block goes by.
func (f seasonFacts) refuses(e missingEpisode, content string) bool {
	return slices.Contains(e.refused, content) || !isNZB(content) && f.refusesRelease(e, core.Release{Protocol: core.ProtocolTorrent, InfoHash: content})
}

// refusesRelease is refuses for a release. A block of one episode of a pack goes by its
// number, which not every key says.
func (f seasonFacts) refusesRelease(e missingEpisode, rel core.Release) bool {
	if rel = e.About.of(rel); e.TitleKey.Allocated() {
		rel = Story{Season: f.season, Episode: e.number}.of(rel)
	}
	return f.refusals.Covers(e.KeepID, e.TitleKey, rel, time.Time{})
}

// waits reports whether e waits for what the lead l gets. It waits for nothing that a person
// refuses it.
func (f seasonFacts) waits(e missingEpisode, l seasonLead) bool {
	return l.isFor(e) && !f.refuses(e, l.Content)
}

// takes reports whether e is to be bound to a torrent that is held, if that has it. One
// of its own version is as good as had. What only other versions hold is an offer: it is
// taken once nothing that can be tried now is of a higher quality for e. A torrent that
// its list does not name comes after all that the list does, and after the first search for
// it was answered, with every source it can still be repeated for.
func (f seasonFacts) takes(e missingEpisode, content string) bool {
	if f.refuses(e, content) {
		return false
	}
	of := f.holders[content]
	if len(of) == 0 || slices.Contains(of, e.Version) || e.pinned || !f.adds && !f.nzbs {
		return true
	}
	if slices.ContainsFunc(f.leads, func(l seasonLead) bool { return l.Content != content && f.waits(e, l) }) {
		return false // a better one is on its way
	}
	step, listed := 0, false
	for _, o := range e.offers {
		if o.key() == content && (!listed || o.step > step) {
			step, listed = o.step, true
		}
	}
	at, more := e.wait.Next()
	if !listed && !e.unserved && e.find != findsNot && more && (e.wait.Searches == 0 || e.wait.Tries > 0 || !at.After(f.now)) {
		return false
	}
	return !slices.ContainsFunc(e.offers, func(o seasonOffered) bool {
		if listed && o.step <= step || f.out(o, e) || f.unproven(o, e) {
			return false
		}
		if o.nzb() {
			if closed, _ := f.gives(o); closed.After(f.now) {
				return false
			}
		}
		return f.sent(o.key()).Until <= ms(f.now)
	})
}

// isFor reports whether the lead is at work for e: it was chosen for it, or for others of
// its version and its list has the same.
func (l seasonLead) isFor(e missingEpisode) bool {
	return slices.Contains(l.Keeps, e.KeepID) || l.Version == e.Version && slices.ContainsFunc(e.offers, func(o seasonOffered) bool { return o.key() == l.Content })
}

// prefer puts what costs nothing before the others of its quality, and leaves out the NZBs to
// download that are no better than a torrent that can be had now: that costs no download from an
// indexer's daily share.
func (f seasonFacts) prefer(e *missingEpisode) {
	best, some := math.MinInt, false
	for _, o := range e.offers {
		if !o.nzb() {
			best, some = max(best, o.step), true
		}
	}
	if some {
		e.offers = slices.DeleteFunc(e.offers, func(o seasonOffered) bool { return o.nzb() && o.step <= best && !f.costless(o) })
	}
	for rest := e.offers; len(rest) > 0; {
		n := 1
		for n < len(rest) && rest[n].step == rest[0].step {
			n++
		}
		slices.SortStableFunc(rest[:n], func(a, b seasonOffered) int {
			return cmp.Compare(store.BoolInt(f.costless(b)), store.BoolInt(f.costless(a)))
		})
		rest = rest[n:]
	}
}

func nextStep(f seasonFacts) seasonMove {
	if len(f.missing) == 0 {
		return seasonMove{}
	}
	// What a person blocks, maybe since the list was made, is no offer to anything below.
	f.missing = slices.Clone(f.missing)
	for i, e := range f.missing {
		f.missing[i].offers = slices.DeleteFunc(slices.Clone(e.offers), func(o seasonOffered) bool {
			no := f.refusesRelease(e, o.pick.release())
			if no && o.nzb() {
				f.missing[i].refused = append(f.missing[i].refused, o.key())
			}
			return no
		})
	}
	wait := seasonMove{}
	until := func(at time.Time, why string) {
		if at.After(f.now) && (wait.at.IsZero() || at.Before(wait.at)) {
			wait.at, wait.waits = at, why
		}
	}

	// waitsFor are the held torrents that could not be read, for the episodes
	// that nobody can tell of whether they are in one.
	waitsFor := map[int64][]string{}
	for _, content := range f.held {
		t := f.read(content)
		if t.Until <= ms(f.now) {
			t = seasonRead{}
		}
		// Those that nobody asked for yet, then those nobody could tell of.
		var keeps, unsure []int64
		for _, e := range f.missing {
			if !f.lacks(e, content) && !slices.Contains(t.Unsure, e.KeepID) && f.takes(e, content) {
				keeps = append(keeps, e.KeepID)
			}
		}
		for _, id := range t.Unsure {
			if slices.ContainsFunc(f.missing, func(e missingEpisode) bool { return e.KeepID == id && f.takes(e, content) && !f.lacks(e, content) }) {
				unsure = append(unsure, id)
			}
		}
		if len(keeps) == 0 && t.Again <= ms(f.now) {
			keeps = unsure
		}
		switch {
		case len(keeps) > 0:
			return seasonMove{do: stepBind, content: content, keeps: keeps[:min(len(keeps), BindMost)]}
		case len(unsure) > 0 && t.Unclear <= len(unclearWaits):
			until(fromMS(t.Again), SeasonWaitsHeld)
			for _, id := range unsure {
				waitsFor[id] = append(waitsFor[id], content)
			}
		}
	}

	// The episodes nothing is at work for.
	var open []missingEpisode
	pins := 0
	for _, e := range f.missing {
		switch {
		case e.pinned:
			pins++
		case slices.ContainsFunc(f.leads, func(l seasonLead) bool { return f.waits(e, l) }):
		case e.off.After(f.now):
			until(e.off, SeasonWaitsDue)
		default:
			open = append(open, e)
		}
	}
	rest := func(why string) seasonMove {
		if len(f.leads) > 0 {
			wait.waits = SeasonWaitsAdd
		} else if wait.at.IsZero() {
			wait.waits = why
		}
		return wait
	}
	switch {
	case len(open) == 0 && pins == len(f.missing):
		return rest(SeasonWaitsPin)
	case len(open) == 0:
		return rest(SeasonWaitsDue)
	case !f.adds && !f.nzbs:
		if wait = rest(SeasonWaitsAddsOff); len(f.leads) == 0 {
			wait.waits = SeasonWaitsAddsOff
		}
		return wait
	}
	if f.person.After(f.now) {
		until(f.person, SeasonWaitsPerson)
		return rest(SeasonWaitsPerson)
	}
	// A version whose leads were too many rests alone.
	if open = slices.DeleteFunc(open, func(e missingEpisode) bool {
		rests := fromMS(countOf(f.counts, e.Version).RestsUntil)
		until(rests, SeasonWaitsSends)
		return rests.After(f.now)
	}); len(open) == 0 {
		return rest(SeasonWaitsSends)
	}

	// Torrents wait for room, and NZBs go on. Each no that a full account was not asked
	// after is an add of this season's too: with so many of them it waits until that one
	// may have room.
	full := f.paused
	if waits := roomWaits(f.sends, f.now); !full.After(f.now) && len(waits) > 0 && len(waits)+len(f.leads) >= f.tries {
		full = slices.MinFunc(waits, time.Time.Compare)
	}
	if full.After(f.now) && !f.nzbs {
		until(full, SeasonWaitsAccount)
		return rest(SeasonWaitsAccount)
	}

	var without []missingEpisode
	for i := range open {
		e := &open[i]
		waits := false // with something that is not searched for again meanwhile
		e.offers = slices.DeleteFunc(slices.Clone(e.offers), func(o seasonOffered) bool {
			if f.out(o, *e) {
				return true
			}
			if at, why, had := f.holds(o, full); !at.IsZero() {
				waits = waits || had
				until(at, why)
				return true
			}
			// What may be in a torrent that is held is not got from another.
			in := waitsFor[e.KeepID]
			return len(in) > 0 && !slices.Contains(in, o.key())
		})
		// One that nobody can prove is taken if there is nothing else, and nothing to wait for.
		unproven := func(o seasonOffered) bool { return f.unproven(o, *e) }
		if !waits && !slices.ContainsFunc(e.offers, func(o seasonOffered) bool { return !unproven(o) }) {
			for i := range e.offers {
				e.offers[i].pick.Unproven = true
			}
		} else {
			e.offers = slices.DeleteFunc(e.offers, unproven)
		}
		f.prefer(e)
		if len(e.offers) == 0 && !waits && len(waitsFor[e.KeepID]) == 0 {
			without = append(without, *e)
		}
	}
	// Those at work for a version can all bring nothing.
	enough := func(e missingEpisode) bool {
		n := countOf(f.counts, e.Version).Misses
		for _, l := range f.leads {
			n += store.BoolInt(l.Version == e.Version)
		}
		return n >= f.tries
	}
	if open = slices.DeleteFunc(open, enough); len(open) == 0 {
		return rest(SeasonWaitsAdd)
	}
	without = slices.DeleteFunc(without, enough)
	for _, e := range open {
		wait.open = append(wait.open, e.KeepID)
	}
	// An episode wants a torrent or an NZB, whichever its best is. The first that wants a kind
	// with a place gets it, and only without one the season is in line for the others.
	var line kinds
	ready := slices.DeleteFunc(slices.Clone(open), func(e missingEpisode) bool {
		if len(e.offers) == 0 {
			return true
		}
		nzb := slices.MaxFunc(e.offers, func(a, b seasonOffered) int { return cmp.Compare(a.step, b.step) }).nzb()
		line.nzbs, line.torrents = line.nzbs || nzb && f.busy.nzbs, line.torrents || !nzb && f.busy.torrents
		return f.busy.of(nzb)
	})
	if step, ok := chooseLead(ready); ok {
		step.open = wait.open
		return step
	}
	if step, ok := chooseLead(open); ok {
		step.open, step.line = wait.open, line
		if f.adds && f.nzbs {
			step.at = wait.at // what waits for a time may be of the kind that has a place
		}
		return step
	}
	if len(f.leads) > 0 {
		return rest(SeasonWaitsAdd) // no search beside it: it would replace the lists
	}

	search := seasonMove{do: stepSearch, waits: SeasonWaitsSearch, open: wait.open}
	why := ""
	for _, e := range without {
		at, ok := e.wait.Next()
		switch {
		case e.find == findsNot:
			why = cmp.Or(why, SeasonWaitsNothing)
		case e.unserved || e.wait.NoSource:
			why = SeasonWaitsNoSource
		case !ok:
			if why != SeasonWaitsNoSource {
				why = SeasonWaitsRelease
			}
		case at.After(f.now) && at.Equal(e.wait.Unasked):
			until(at, SeasonWaitsNoSource)
		case at.After(f.now):
			until(at, SeasonWaitsDue)
		case f.free.After(f.now):
			until(f.free, SeasonWaitsDue)
		case e.find == findsLater:
			until(f.now.Add(seasonRetry), SeasonWaitsRetry)
		default:
			search.keeps = append(search.keeps, e.KeepID)
		}
	}
	if len(search.keeps) > 0 {
		return search
	}
	return rest(cmp.Or(why, SeasonWaitsRelease))
}

// roomWaits are the releases that an account said no to while a full one was not
// asked, by the time when that may have room.
func roomWaits(sends []seasonSend, now time.Time) (out []time.Time) {
	for _, t := range sends {
		if at := fromMS(t.Full); at.After(now) {
			out = append(out, at)
		}
	}
	return out
}

// chooseLead chooses a release for the open episodes, each with those of its
// offers that may be taken now, and the episode whose job gets it. Once a pack is
// there every episode in it that still misses gets its file of it, also one that
// had something better listed. So there is one question for a pack: it goes first
// only if it is the best quality there is for at least two episodes and for at
// least half of those in it. Of several such packs one that is finished on an
// account comes first, for it costs no send, then the best quality, the most
// episodes it is best for, and the rank.
//
// Without one it is the best release for a single episode, of the first that has
// one; a pack that only one of them is in is no more than that. Last come the
// packs that are left: what is better than those is on its way.
//
// Of a show in several versions an episode is open once for each that misses it, with the
// list of that version. A lead is for one version, by whose list all of that is judged, so
// episodes are counted and not their versions. It is for the others too for which there is
// nothing better: of releases that are equal in all but their rank the one goes first that
// serves the most of those, whichever version comes first. The place of a quality is one in
// the order of a profile, and the rank one in a list, so both are compared within a version:
// each has its best pack, and of these the one goes first that is there, and then the one for the most episodes.
func chooseLead(open []missingEpisode) (seasonMove, bool) {
	type group struct {
		step, rank  int   // rank: the sum of its places in the lists it is best in
		all, best   []int // of open
		with        []int // those of other versions it is as good as any for
		pack, there bool
	}
	type lists struct{ content, version string }
	groups := map[lists]*group{}
	var order []lists
	// The offer of each release for each episode. Two sources can list it; the
	// higher step counts.
	offers := make([]map[string]seasonOffered, len(open))
	for i, e := range open {
		best := math.MinInt
		offers[i] = map[string]seasonOffered{}
		var listed []string
		for _, o := range e.offers {
			content := o.key()
			had, again := offers[i][content]
			if !again {
				listed = append(listed, content)
			}
			if !again || o.step > had.step {
				offers[i][content] = o
			}
			at := lists{content, e.Version}
			if groups[at] == nil {
				groups[at] = &group{step: math.MinInt}
				order = append(order, at)
			}
			g := groups[at]
			g.pack, g.there, g.step = g.pack || o.pack, g.there || o.onAccount, max(g.step, o.step)
			best = max(best, o.step)
		}
		for n, content := range listed {
			g := groups[lists{content, e.Version}]
			if g.all = append(g.all, i); offers[i][content].step == best {
				g.best, g.rank = append(g.best, i), g.rank+n
			}
		}
	}
	for at, g := range groups {
		g.pack = g.pack && len(g.all) > 1
		for _, o := range order {
			if o.content == at.content && o.version != at.version {
				g.with = append(g.with, groups[o].best...)
			}
		}
	}
	lead := func(at lists, own int) (seasonMove, bool) {
		step := seasonMove{do: stepLead, waits: SeasonWaitsLead, content: at.content, version: at.version, episode: open[own].Vacancy, pick: offers[own][at.content].pick}
		for _, i := range slices.Concat(groups[at].all, groups[at].with) {
			step.keeps = append(step.keeps, open[i].KeepID)
		}
		if isNZB(at.content) {
			step.pick.More = otherNZBs(open[own].offers, at.content)
		}
		return step, true
	}
	better := func(g, than *group, oneList bool) bool { // equal ones stay in the order of the lists
		step, rank := 0, 0
		if oneList {
			step, rank = cmp.Compare(g.step, than.step), cmp.Compare(than.rank, g.rank)
		}
		return cmp.Or(cmp.Compare(store.BoolInt(g.there), store.BoolInt(than.there)), step,
			cmp.Compare(len(g.best), len(than.best)), cmp.Compare(len(g.with), len(than.with)), rank) > 0
	}
	packs := map[string]lists{} // the best of each version
	var versions []string
	for _, at := range order {
		g := groups[at]
		if !g.pack || len(g.best) < 2 || 2*len(g.best) < len(g.all) {
			continue
		}
		had, ok := packs[at.version]
		if !ok {
			versions = append(versions, at.version)
		}
		if !ok || better(g, groups[had], true) {
			packs[at.version] = at
		}
	}
	if len(versions) > 0 {
		first := packs[versions[0]]
		for _, version := range versions[1:] {
			if at := packs[version]; better(groups[at], groups[first], false) {
				first = at
			}
		}
		return lead(first, groups[first].best[0])
	}
	for _, packs := range []bool{false, true} {
		for i, e := range open {
			var most *group
			var at lists
			for _, o := range e.offers {
				of := lists{o.key(), e.Version}
				if g := groups[of]; g.pack == packs && slices.Contains(g.best, i) && (most == nil || len(g.with) > len(most.with)) {
					most, at = g, of
				}
			}
			if most != nil {
				return lead(at, i)
			}
		}
	}
	return seasonMove{}, false // nobody has an offer
}

// otherNZBs are those of an episode's offers but for the one called key: its job tries them
// next.
func otherNZBs(offers []seasonOffered, key string) (more []Pick) {
	seen := map[string]bool{key: true}
	for _, o := range offers {
		if k := o.key(); o.nzb() && !seen[k] && len(more) < SeasonNZBs-1 {
			seen[k] = true
			more = append(more, o.pick)
		}
	}
	return more
}

// unclearWaits is how long a held torrent is not read again after a reading that
// could not tell what is in it, the first, the second and the third time in a
// row. After the next it is nothingFor, and the episodes do not wait for it.
var unclearWaits = []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour}

// send is the entry of a release, a new one if there is none. It is the last one
// then, as the newest.
func (st *seasonState) send(content string) *seasonSend {
	t := seasonSend{Content: content}
	if i := slices.IndexFunc(st.sends, func(t seasonSend) bool { return t.Content == content }); i >= 0 {
		t = st.sends[i]
		st.sends = slices.Delete(st.sends, i, i+1)
	}
	st.sends = append(st.sends, t)
	return &st.sends[len(st.sends)-1]
}

// countOf is the count of a version, a new one if there is none.
func countOf(counts []leadCount, version string) leadCount {
	if i := slices.IndexFunc(counts, func(c leadCount) bool { return c.Version == version }); i >= 0 {
		return counts[i]
	}
	return leadCount{Version: version}
}

// setCount has c be the count of its version.
func (st *seasonState) setCount(c leadCount) {
	st.counts = append(slices.DeleteFunc(slices.Clone(st.counts), func(o leadCount) bool { return o.Version == c.Version }), c)
}

// settle sees to the leads that are over, by their jobs; nil for one that is gone.
func (st *seasonState) settle(over map[int64]*Job, now time.Time) {
	st.leads = slices.DeleteFunc(st.leads, func(l seasonLead) bool {
		job, over := over[l.Job]
		if !over {
			return false
		}
		var j Job
		if job != nil {
			j = *job
		}
		st.over = true
		own := j.Kind == JobSeason // else it went with its keep, or is a person's now
		if isNZB(l.Content) {
			st.settleNZBs(l, j, now)
		}
		if own && j.Status == JobDone {
			c := countOf(st.counts, l.Version)
			c.Misses, c.RestsUntil = 0, 0
			st.setCount(c)
			return true
		}
		if j.needless() {
			return true
		}
		what, until := j.SeasonEnd()
		if isNZB(l.Content) {
			// One that only waited for its time is no try.
			c := countOf(st.counts, l.Version)
			c.Misses += store.BoolInt(what != EndAccount || NZBsTried(j.Attempts) > 0)
			st.setCount(c)
			if what == EndAccount && until.After(now) && len(j.holds(now)) == 0 {
				// It waited for all of them, as for a play to end. That is no round of any.
				for _, p := range j.NZBs() {
					if a, said := j.LastOf(p); !said || a.Outcome == attemptHeld {
						t := st.send(p.offerKey())
						t.Until, t.Waits = max(t.Until, ms(until)), true
					}
				}
			}
			return true
		}
		// A release that no account took in time is no try, unless one said no to it before.
		tried := what != EndNoRoom && !(j.waitedOut() && len(st.noes(l.Content, now)) == 0)
		if !st.noted(l.Content, j, what, until, now) && tried {
			c := countOf(st.counts, l.Version)
			c.Misses++
			st.setCount(c)
		}
		switch {
		case what == EndRelease:
			st.send(l.Content).Refused = true
		case what == EndAccount, what == EndNoRoom:
			t := st.send(l.Content)
			t.Until, t.Account, t.Waits = ms(until), true, what == EndNoRoom
		case what == EndEpisode:
			t := st.send(l.Content)
			if t.KeepsUntil <= ms(now) {
				t.Keeps, t.Episodes, t.Unfit = nil, nil, nil
			}
			t.KeepsUntil = ms(now.Add(nothingFor))
			if slices.ContainsFunc(j.Attempts, func(a Attempt) bool { return a.Outcome == AttemptNoFile && a.Content == l.Content }) {
				noteAbsent(&t.Keeps, &t.Episodes, j.KeepID, j.TitleKey)
				break
			}
			if t.Unfit == nil {
				t.Unfit = map[string][]int64{}
			}
			t.Unfit[l.Version] = append(t.Unfit[l.Version], j.KeepID)
		case job == nil || j.Sent():
			// Nobody can tell what became of a send. One that is there without
			// any sent nothing.
			t := st.send(l.Content)
			t.Until, t.Account, t.Waits = ms(now.Add(lostFor)), false, false
		}
		return true
	})
	refused := 0
	for _, t := range st.sends {
		refused += store.BoolInt(t.Refused)
	}
	st.sends = slices.DeleteFunc(st.sends, func(t seasonSend) bool {
		old := t.Refused && refused > maxRefused
		refused -= store.BoolInt(old)
		return old || !t.says(now) && !t.tried() && !t.Saved
	})
}

// forget removes what says nothing any more. Of a release that the stored list names, that it was
// tried still does (seasonOffered.old). That an NZB is saved, and that nobody can prove it, goes
// with the NZB, wherever the season has it from: of those that the list does not name the newest
// maxSaved are remembered.
func (st *seasonState) forget(listed map[string]bool, now time.Time) {
	saved := 0
	for i := len(st.sends) - 1; i >= 0; i-- {
		t := st.sends[i]
		if t.says(now) || listed[t.Content] && (t.tried() || t.Saved) {
			continue
		}
		if saved++; !t.Saved || saved > maxSaved {
			st.sends = slices.Delete(st.sends, i, i+1)
			saved--
		}
	}
}

// round notes that a round said nothing of the NZB, which may be tried again at until. Each
// lead begins its count of them anew, so the season has its own.
func (t *seasonSend) round(until, now time.Time) {
	wait := min(NZBAgain<<min(t.Rounds, 6), 24*time.Hour)
	if at := now.Add(wait); at.After(until) {
		until = at
	}
	t.Rounds, t.Until, t.Waits = t.Rounds+1, ms(until), true
}

// settleNZBs notes what the lead's job j says of each NZB that it had. That is of every one
// it came to, also when it found a good one after them. What an indexer said of itself is
// for all of its NZBs, and written down for none (heard). A round counts for those alone of
// which the providers were asked. That an NZB is saved is known by a copy of it, or from a job
// that waits to check it again (Attempt.Saved), until a job has to ask its indexer for it or
// cannot use it: then it is gone from the store.
func (st *seasonState) settleNZBs(l seasonLead, j Job, now time.Time) {
	what, _ := j.SeasonEnd()
	for _, p := range j.NZBs() {
		a, said := j.LastOf(p)
		if !said && what != EndEpisode { // it did not come to it
			continue
		}
		note := func() *seasonSend {
			t := st.send(p.offerKey())
			if t.KeepsUntil <= ms(now) {
				t.Keeps, t.Episodes, t.Unfit = nil, nil, nil
			}
			t.KeepsUntil = ms(now.Add(nothingFor))
			return t
		}
		if a.Indexer != "" || a.Outcome == "refused" || a.nzb() && a.Outcome != NZBWrongFile && a.Outcome != NZBIncomplete {
			for i := range st.sends {
				st.sends[i].Saved = st.sends[i].Saved && st.sends[i].Content != p.offerKey()
			}
		}
		switch {
		case !said, a.Outcome == AttemptUnfit: // the episode's rules leave it out
			t := note()
			if t.Unfit == nil {
				t.Unfit = map[string][]int64{}
			}
			t.Unfit[l.Version] = append(t.Unfit[l.Version], j.KeepID)
		case a.Outcome == NZBWrongFile, a.Outcome == NZBIncomplete: // of this episode's file
			t := note()
			noteAbsent(&t.Keeps, &t.Episodes, j.KeepID, j.TitleKey)
		case a.Outcome == "matched":
			t := st.send(p.offerKey())
			t.Saved, t.Rounds, t.Until, t.Waits = true, 0, 0, false
		case a.Outcome == NZBUnproven:
			t := st.send(p.offerKey())
			if t.Saved, t.Rounds, t.Until, t.Waits = true, 0, 0, false; !slices.Contains(t.Unproven, j.TitleKey) {
				t.Unproven = append(t.Unproven, j.TitleKey)
			}
		case a.nzb():
			st.send(p.offerKey()).Refused = true
		case a.Outcome == "refused": // the indexer's limits leave Keep nothing on any day
			t := st.send(p.offerKey())
			t.Until, t.Waits = ms(now.Add(nothingFor)), false
		case a.Outcome == attemptHeld && a.Account == UsenetProvider:
			st.send(p.offerKey()).round(fromMS(a.Until), now)
		case a.Holds(now) && a.Indexer != "":
			if j.CreatedAt.Before(st.since) {
				continue
			}
			if st.heard == nil {
				st.heard = map[string]time.Time{}
			}
			st.heard[p.Source] = fromMS(max(a.Until, ms(st.heard[p.Source])))
		case a.Holds(now):
			t := st.send(p.offerKey())
			t.Until, t.Waits, t.Saved = a.Until, true, t.Saved || a.Saved
		}
	}
}

// noes are the accounts that said no to an add of the release not long ago.
func (st *seasonState) noes(content string, now time.Time) []AccountNo {
	for _, t := range st.sends {
		if t.Content == content {
			return t.noes(now)
		}
	}
	return nil
}

// noted writes down which accounts said no to an add of the lead's job j that ended
// so, and reports whether that is no lead more that brought nothing: the next account
// has its turn now, or it is counted. However many accounts say no to a release, it is
// one, when it is left behind.
func (st *seasonState) noted(content string, j Job, what SeasonEnd, until, now time.Time) bool {
	var noes []AccountNo
	for _, a := range j.Attempts {
		if a.No == NoThere {
			noes = append(noes, AccountNo{Account: a.Account, No: a.No, Until: a.Until})
		} else if a.No != "" {
			noes = append(noes, AccountNo{Account: a.Account, No: a.No, Until: ms(now.Add(ExcludedFor))})
		}
	}
	known := st.noes(content, now)
	if len(noes) == 0 && known == nil {
		return false
	}
	t := st.send(content)
	if t.No = slices.Clone(known); known == nil {
		t.Missed, t.Full = false, 0
	}
	for _, no := range noes {
		t.No = append(slices.DeleteFunc(t.No, func(o AccountNo) bool { return o.Account == no.Account }), no)
		for i := range t.No {
			if o := &t.No[i]; no.No != NoThere && o.No != NoThere {
				o.Until = no.Until // all are asked again together, and that is one lead then
			}
		}
	}
	if what == EndNoRoom && (len(noes) > 0 || t.Full == 0) {
		t.Full = ms(until) // once for each no: it can be of the job before
	}
	if t.Missed || what == EndAccount && !until.After(j.UpdatedAt) {
		return true
	}
	t.Missed = what != EndNoRoom
	return false
}

// after is c by the titles that miss a copy in its version now and those that have one: once
// one that missed has a copy, or another misses, the leads before that count no
// more. Too many of them in a row end the leads for a time. all are the season's titles kept in
// the version. By their keys: a show that is kept again has other keeps.
func (c leadCount) after(missing, held, all []int64, tries int, now time.Time) leadCount {
	in := func(of []int64) func(int64) bool { return func(key int64) bool { return slices.Contains(of, key) } }
	known := in(c.Known)
	if slices.ContainsFunc(held, known) || slices.ContainsFunc(missing, func(key int64) bool { return !known(key) }) || c.RestsUntil != 0 && c.RestsUntil <= ms(now) {
		c.Misses, c.RestsUntil = 0, 0
	}
	switch enough := c.Misses >= tries; {
	case !enough:
		c.RestsUntil = 0 // also when the owner allows more by now
	case c.RestsUntil == 0:
		c.RestsUntil = ms(now.Add(seasonRests))
	}
	// One that is not missing for the moment, as while its job is at work, stays.
	c.Known = slices.DeleteFunc(slices.Clone(c.Known), func(key int64) bool { return in(held)(key) || !in(all)(key) || in(missing)(key) })
	c.Known = append(c.Known, missing...)
	slices.Sort(c.Known)
	return c
}

// noteRead notes what the reading of a held torrent for the episodes keeps said,
// or that it failed. missing are the episodes they are of, and gone those that may not be
// bound any more, of which it says nothing.
func (st *seasonState) noteRead(content string, keeps []int64, missing []missingEpisode, got map[int64]Filled, failed bool, gone []int64, now time.Time) {
	i := slices.IndexFunc(st.reads, func(t seasonRead) bool { return t.Content == content })
	if i < 0 {
		i = len(st.reads)
		st.reads = append(st.reads, seasonRead{Content: content})
	}
	t := &st.reads[i]
	if t.Until <= ms(now) {
		*t = seasonRead{Content: content, Until: ms(now.Add(nothingFor))}
	}
	t.Unsure = slices.DeleteFunc(t.Unsure, func(id int64) bool { return slices.Contains(keeps, id) })
	unclear := false
	for _, id := range keeps {
		switch f := got[id]; {
		case f == FilledUnclear || failed:
			t.Unsure, unclear = append(t.Unsure, id), true
		case f == FilledBound:
		case f == FilledUseless:
			t.Useless = true
		case slices.Contains(gone, id):
		case f == FilledAbsent:
			if i := slices.IndexFunc(missing, func(e missingEpisode) bool { return e.KeepID == id }); i >= 0 {
				noteAbsent(&t.Keeps, &t.Episodes, id, missing[i].TitleKey)
			}
		case !slices.Contains(t.Unfit, id):
			t.Unfit = append(t.Unfit, id)
		}
	}
	if !unclear {
		if len(t.Unsure) == 0 {
			t.Unclear, t.Again = 0, 0
		}
		return
	}
	wait := nothingFor
	if t.Unclear < len(unclearWaits) {
		wait = unclearWaits[t.Unclear]
	}
	t.Unclear, t.Again = t.Unclear+1, ms(now.Add(wait))
}

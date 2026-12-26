package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A season search asks the sources once for a whole season and makes a
// candidate list of the packs and single episodes for every kept episode of
// it, each by its own keep's profile. A person starts it from one of the
// episodes; seasonauto.go has the one nobody asked for.
//
// The season has one row with each release once. An episode's row only names
// the releases in its order, with the tokens to pick them by, so a pack is not
// stored again for each episode, and the title's own candidate list
// (candidates.go) stays as it is. The later work on whole seasons reads the
// same rows by show and season.
//
// started_at is committed before the first request leaves, and with it a row
// for every kept episode of the season, ranked or not, with its keep and
// binding as they are then. For seasonRest after it nobody searches the season
// again, on any node and whatever came of that search, but for an episode that
// was kept, bound, renumbered or given another profile since. A search in the
// background holds nobody back.

// ErrNoSeason refuses a season search for a title that has no season the
// sources can be asked for: a film, a special, or a show that goes by date.
var ErrNoSeason = errors.New("keep: the title has no season to search")

const (
	// seasonStep is the keep version that adds the two tables.
	seasonStep = 31
	// seasonRest is how long a season is not searched again.
	seasonRest = 10 * time.Minute
	// seasonDeadline covers a person's search (its own 30 s), the account reading,
	// the ranking for each episode and the save. After it a search that left
	// no result has ended without one.
	seasonDeadline = 55 * time.Second
	// seasonTitles is the part of it for reading the titles to rank.
	seasonTitles = 10 * time.Second
	// seasonPart is for how many episodes the answer of a search is ranked before their
	// lists are made and the next ones follow.
	seasonPart = 100
	// The releases that the lists of a part name and those of no part before it did.
	maxSeasonReleases = 400
	maxSeasonBytes    = 512 << 10
)

// seasonTime is how long a search of a season has, and the part of that for its titles.
func seasonTime(automatic bool) (all, titles time.Duration) {
	if automatic {
		return seasonAutoDeadline, seasonAutoTitles
	}
	return seasonDeadline, seasonTitles
}

// How the last search of a season stands.
const (
	SeasonSearching = "searching"
	SeasonDone      = "done"
	SeasonFailed    = "failed"
)

// What is known of a pack's episodes (Pack.Contents).
const (
	PackNamed   = "named"   // its name lists them
	PackKnown   = "known"   // a stored file list has them
	PackUnknown = "unknown" // nothing says which it has
)

// Place is an account that has a torrent.
type Place struct {
	Account  string `json:"account"` // the configured provider ID
	Finished bool   `json:"finished"`
	// Name and Service are the account's own name and its service. They are
	// not stored: a response takes them from the configuration of the moment.
	Name    string `json:"name,omitempty"`
	Service string `json:"service,omitempty"`
}

// Pack is what is known of a release of several episodes. KeptEpisodes are
// those it has of the kept episodes it is offered for, by their own numbers; a
// pack whose content is unknown names none, whatever its name promises.
type Pack struct {
	Seasons      []int   `json:"seasons"`
	Contents     string  `json:"contents"`
	KeptEpisodes []int   `json:"keptEpisodes"`
	Accounts     []Place `json:"accounts"`
}

// SeasonCandidates is an episode's list from its season's last search.
type SeasonCandidates struct {
	Candidates
	Season int `json:"season,omitempty"`
	// Search is how the season's last search stands; the list can be of the
	// one before. NextSearchAt is when another may go out, missing for an
	// episode that changed since the last began, and after one in the
	// background: it may at once.
	Search       string    `json:"search,omitempty"`
	NextSearchAt time.Time `json:"nextSearchAt,omitzero"`
	// Withheld: the search answered, but not enough is known of this episode
	// to rank what it found.
	Withheld bool `json:"withheld,omitempty"`
	// Unranked: the search answered, but made no list for this episode. Its time was
	// over before, or the episode was not out, not readable in the catalogue, or it
	// changed while the search ran.
	Unranked bool `json:"unranked,omitempty"`
}

// seasonRelease is a release of a season's search as it is stored, once.
type seasonRelease struct {
	storedCandidate        // Release is the release's own ID, before any episode's
	Indexer         string `json:"indexer,omitempty"`
	Private         bool   `json:"private,omitempty"`
	// Raw is the name as its source gave it, if Name is not that, and Language
	// what the source says of its releases' language. A season's job is ranked by
	// both; nobody is shown them.
	Raw      string `json:"raw,omitempty"`
	Language string `json:"language,omitempty"`
	// Listed is when it was, for one of a list that stayed (seasonRanked).
	Listed int64 `json:"listed,omitempty"`
	// GUID, Link and Audio are of an NZB that Keep can save later (Service.Later), as in a
	// Pick.
	GUID  string `json:"guid,omitempty"`
	Link  string `json:"link,omitempty"`
	Audio string `json:"audio,omitempty"`
	// Posted is when an NZB was posted, if its indexer says so beside when it listed it
	// (Candidate.PublishedAt).
	Posted int64 `json:"posted,omitempty"`
}

// seasonReleases is the releases column.
type seasonReleases struct {
	Coverage       string          `json:"coverage,omitempty"`
	HeldIncomplete bool            `json:"heldIncomplete,omitempty"`
	Releases       []seasonRelease `json:"releases"`
}

// seasonRow is one release in an episode's order. Release is its ID as that
// episode's, which a pack has for each.
type seasonRow struct {
	Row     int             `json:"row"`
	Release string          `json:"release,omitempty"`
	Reason  core.KeepReason `json:"reason,omitempty"`
	Step    int             `json:"step,omitempty"` // of its quality for the profile (core.KeepReview.Steps)
}

// seasonRanked is the ranked column. An empty column is no list. Its keep,
// binding and profile are those it was made under, which the row's own columns
// need not be: those say what the last search began with.
type seasonRanked struct {
	Keep        int64       `json:"keep"`
	Binding     int64       `json:"binding"`
	Profile     string      `json:"profile"`
	Episode     string      `json:"episode,omitempty"` // it was made for (Story.id)
	Partial     bool        `json:"partial,omitempty"`
	Withheld    bool        `json:"withheld,omitempty"`
	NonTorrents int         `json:"nonTorrents,omitempty"`
	Omitted     int         `json:"omitted,omitempty"`
	Found       int         `json:"found"` // eligible rows, dropped ones included
	Eligible    []seasonRow `json:"eligible"`
	RuledOut    []seasonRow `json:"ruledOut"`
	// Listed is when it was made, if that was by a search before the season's last one,
	// which asked nobody for its version (listsThatStay).
	Listed int64 `json:"listed,omitempty"`
}

// seasonChoice is one entry of the choices column: the token of an eligible
// row and the file target of the release for that episode.
type seasonChoice struct {
	Token  string `json:"token"`
	Row    int    `json:"row"`
	Target string `json:"target,omitempty"`
}

func (c seasonChoice) row() int { return c.Row }

// seasonKey names a season as its rows do.
type seasonKey struct {
	show   core.RatingKey
	season int
}

// seasonEpisode is a kept episode of a searched season, with the state its
// list is judged by.
type seasonEpisode struct {
	keep     Keep
	revision int64 // the binding's
	number   int   // in the season
	title    *core.Title
	// ranked and choices are its list as it is stored, empty without one.
	ranked, choices string
	// served: a search in the background can find something for it. Its profile was there,
	// and its version had a source when the search began (seasonServed).
	served  bool
	reached bool // the search was ranked for it, be it with nothing found
	silent  bool // no source answered that its version may use
	found   bool // something was found for it
	lacked  bool // nothing was found for it, and a source was missing
	nolist  bool // the search says nothing of what there is for it
}

// SeasonCandidates reads the episode's list from its season's last search. It
// searches nothing and asks no provider.
func (s Service) SeasonCandidates(ctx context.Context, p Principal, key core.RatingKey) (SeasonCandidates, error) {
	if !p.allows("sources.manage") {
		return SeasonCandidates{}, ErrForbidden
	}
	var out SeasonCandidates
	err := s.Store.snapshot(ctx, func(st *Store) error {
		if ok, err := st.applied(ctx, "keep", seasonStep); err != nil || !ok {
			return cmp.Or(err, ErrPending)
		}
		rows, err := st.pressedRows(ctx, key, s.version)
		if err != nil {
			return err
		}
		out, err = st.seasonCandidates(ctx, rows[0], key)
		return err
	})
	return out, err
}

// SearchSeason searches the season of the kept episode key, unless that was
// done within seasonRest, and returns the episode's list. One search serves
// the kept episodes of the season. It takes the place of one in the background
// that runs.
func (s Service) SearchSeason(ctx context.Context, p Principal, key core.RatingKey) (SeasonCandidates, error) {
	if !p.allows("sources.manage") {
		return SeasonCandidates{}, ErrForbidden
	}
	if s.ReviewSeason == nil || s.Season == nil || s.CatalogTitle == nil {
		return SeasonCandidates{}, ErrSearchFailed
	}
	var rows []Keep
	err := s.Store.snapshot(ctx, func(st *Store) error {
		if ok, err := st.applied(ctx, "keep", 22, seasonStep); err != nil || !ok {
			return cmp.Or(err, ErrPending)
		}
		var err error
		if rows, err = st.pressedRows(ctx, key, s.version); err != nil {
			return err
		}
		if !slices.ContainsFunc(rows, func(k Keep) bool { return s.profileGone(k) == nil }) {
			return ErrProfileGone
		}
		if err := st.eligible(ctx, rows[0].ID); err != nil {
			return err
		}
		pinned, err := st.strictPin(ctx, key)
		return errors.Join(err, pinnedErr(pinned))
	})
	if err != nil {
		return SeasonCandidates{}, err
	}
	t, err := s.catalogued(ctx, key)
	if err != nil {
		return SeasonCandidates{}, err
	}
	if _, _, err := s.Store.asks(ctx, rows[0].ID, StoryOf(t)); err != nil {
		return SeasonCandidates{}, s.refused(key, err)
	}
	number, ok := s.Season(t)
	if !ok {
		return SeasonCandidates{}, ErrNoSeason
	}
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return SeasonCandidates{}, err
	}
	if t.IsFutureRelease(now) {
		return SeasonCandidates{}, ErrNotReleased
	}
	season := seasonKey{t.EpisodeShowKey(), number}
	if err := s.Store.reviews.join(ctx, fmt.Sprintf("season:%d:%d", season.show, season.season), func() error {
		work, done, ok := s.enter(context.Background())
		if !ok {
			return ErrClosing
		}
		defer done()
		return s.searchSeason(work, season, t)
	}); err != nil {
		return SeasonCandidates{}, err
	}
	return s.SeasonCandidates(ctx, p, key)
}

// searchSeason reserves the season, searches it once and stores the lists.
// pressed is the episode it was asked for.
func (s Service) searchSeason(work context.Context, season seasonKey, pressed *core.Title) error {
	ctx, stop := context.WithTimeout(work, seasonDeadline)
	defer stop()
	if rests, err := s.Store.seasonRests(ctx, season, pressed.Key, s.version); err != nil || rests {
		return err
	}
	numbers, err := s.numbers(ctx, season.show)
	if err != nil {
		return err
	}
	id := rand.Text()
	members, reserved, err := s.Store.reserveSeason(ctx, season, id, pressed, numbers)
	if err != nil || !reserved {
		return err
	}
	end := seasonEnd{several: inVersions(members)}
	end.episodes, end.late = s.rankedEpisodes(ctx, season, pressed, members)
	_, failed, err := s.runSeason(ctx, season, id, end)
	return errors.Join(failed, err)
}

// runSeason sends search id, which has started, ranks it for the episodes of end, which
// say so then, and stores what comes of it. Those that it has no time for go to the late
// ones. failed is why it brought no list; err is that the end could not be stored.
func (s Service) runSeason(ctx context.Context, season seasonKey, id string, end seasonEnd) (_ seasonEnd, failed, err error) {
	auto, episodes := end.auto, end.episodes
	asks := make([]core.KeepSeasonEpisode, len(episodes))
	for i, e := range episodes {
		asks[i] = core.KeepSeasonEpisode{Title: e.title, KeepAsker: e.keep.Asker()}
	}
	sources, answers := core.WithSourceAnswers(ctx)
	if auto != nil {
		sources = core.WithFewRequests(sources)
	}
	lists := seasonLists{later: s.Later}
	var said []core.KeepSeasonReview // without their releases
	work, stop := context.WithCancel(sources)
	defer stop()
	held, coverage, failed := s.searchAndRead(work, func(ctx context.Context) error {
		ended := false
		defer func() {
			if !ended {
				stop() // nobody needs the accounts any more
			}
		}()
		var part []core.KeepSeasonReview
		add := func() error {
			err := lists.add(episodes[len(said)-len(part):len(said)], part)
			part = nil
			return err
		}
		err := s.ReviewSeason(ctx, asks, func(r core.KeepSeasonReview) error {
			if len(said) == len(episodes) {
				return errors.New("more episodes were ranked than there are")
			}
			if over := ctx.Err(); over != nil && !r.Ranked {
				if errors.Is(over, context.DeadlineExceeded) {
					return errSeasonTime
				}
				return over
			}
			e := &episodes[len(said)]
			e.reached, e.silent, e.found = r.Ranked, r.Silent, len(r.Eligible) > 0
			e.lacked = !e.found && errors.Is(r.Err, core.ErrSourceUnavailable)
			if end.each != nil {
				end.each(len(said), r)
			}
			part = append(part, r)
			r.Eligible, r.RuledOut, r.Steps = nil, nil, nil
			if said = append(said, r); len(part) == seasonPart {
				return add()
			}
			return nil
		})
		if errors.Is(err, errSeasonTime) && len(said) > 0 {
			err, end.late = nil, slices.Concat(end.late, episodes[len(said):]) // they are next time's
		} else if err == nil && len(said) != len(episodes) {
			err = errors.New("not every episode was ranked")
		}
		if err == nil && len(part) > 0 {
			err = add()
		}
		ended = err == nil
		return err
	})
	if failed != nil {
		failed = fmt.Errorf("%w: %v", ErrSearchFailed, failed)
		for i := range episodes {
			e := &episodes[i]
			e.reached, e.silent, e.found, e.lacked = false, false, false, false
		}
	}
	end.answers = answers
	if failed == nil {
		end.own = ownAnswers(asks, said, answers)
		if auto != nil {
			end.goneWithout()
		}
		if auto != nil && end.unasked() || end.list && !end.answered() {
			// It says nothing of what there is, so the last lists stay.
			failed = fmt.Errorf("%w: no source could be asked", ErrSearchFailed)
		} else {
			end.releases, failed = s.seasonReleases(ctx, &lists, held, coverage)
		}
	}
	if failed != nil {
		end.releases = "" // what the search before it found stays, with its tokens
	}
	return end, failed, s.Store.finishSeason(ctx, season, id, end)
}

// errSeasonTime ends the ranking of a search that has no time left for more episodes.
var errSeasonTime = errors.New("keep: no time is left to rank more episodes")

// rankedEpisodes are members with their titles, those nearest to pressed first, or
// without it as they come and none with a pin, without those that
// are not out, cannot be read in time, are kept for another episode than their number has
// now, or are not of the season after all.
// late are the others from where the time for reading was over.
func (s Service) rankedEpisodes(ctx context.Context, season seasonKey, pressed *core.Title, members []seasonEpisode) (out, late []seasonEpisode) {
	_, limit := seasonTime(pressed == nil)
	ctx, stop := context.WithTimeout(ctx, limit)
	defer stop()
	if pressed != nil {
		away := func(e seasonEpisode) int { return max(e.number-pressed.Episode, pressed.Episode-e.number) }
		slices.SortStableFunc(members, func(a, b seasonEpisode) int { return cmp.Compare(away(a), away(b)) })
	}
	now, clock := s.Store.DatabaseTime(ctx)
	read := map[core.RatingKey]*core.Title{} // nil for one that is not ranked, in no version
	for i, e := range members {
		if e.title = pressed; pressed == nil || e.keep.TitleKey != pressed.Key {
			t, known := read[e.keep.TitleKey]
			if !known {
				t = s.rankedTitle(ctx, season, e.keep.TitleKey, pressed == nil, now)
				read[e.keep.TitleKey] = t
			}
			if ctx.Err() != nil {
				late = members[i:]
				break
			}
			if t == nil || clock != nil {
				continue
			}
			if _, _, err := s.Store.asks(ctx, e.keep.ID, StoryOf(t)); s.refused(e.keep.TitleKey, err) != nil {
				continue
			}
			e.title = t
		}
		out = append(out, e)
	}
	return out, late
}

// rankedTitle is the title of an episode that a search of the season can be ranked for, as
// rankedEpisodes says, or nil. pins has a strict pin keep it out.
func (s Service) rankedTitle(ctx context.Context, season seasonKey, key core.RatingKey, pins bool, now time.Time) *core.Title {
	if pins {
		if pinned, err := s.Store.strictPin(ctx, key); err != nil || pinned {
			return nil
		}
	}
	t, err := s.catalogued(ctx, key)
	if err != nil || t.IsFutureRelease(now) {
		return nil
	}
	if n, ok := s.Season(t); !ok || n != season.season || t.EpisodeShowKey() != season.show {
		return nil
	}
	return t
}

// seasonOffer is a pack as it was ranked for one of the episodes.
type seasonOffer struct {
	target *core.ReleaseTarget
	title  *core.Title
}

// several reports whether a release is of several episodes.
func several(info core.ReleaseInfo) bool {
	return info.FullSeason || len(info.Episodes) > 1 || len(info.AbsoluteEpisodes) > 1
}

// packNumber is the number r's file for its episode has, as the ranking settled
// it. False while the file could have more than one: then only the pack's files
// can tell which episode is which.
func packNumber(r core.Release) (core.EpisodeNumber, bool) {
	t := r.Target
	if t == nil || t.CrosswalkPack != nil || len(t.Aliases) > 0 || t.Season <= 0 || t.Episode <= 0 {
		return core.EpisodeNumber{}, false
	}
	return core.EpisodeNumber{Season: t.Season, Episode: t.Episode}, true
}

// packOf describes a release of several episodes. It has a
// kept episode only when it is offered for it and its name lists the file that
// the ranking chose, or else a stored file list has that file. A name that
// says only the season proves none, and neither does a release that was ruled
// out: it can be of another show.
func (s Service) packOf(ctx context.Context, r core.Release, on []Place, offers []seasonOffer) *Pack {
	info, p := r.Info, unknownPack(r.Info)
	p.Accounts = append(p.Accounts, on...)
	lists := len(info.Episodes) > 1 && len(info.Seasons) == 1 && info.Cour == 0 && !info.CourRelative
	var rows []core.Release
	var titles []*core.Title
	for _, o := range offers {
		r.Target = o.target
		n, ok := packNumber(r)
		if !ok {
			continue
		}
		if lists && info.Seasons[0] == n.Season && slices.Contains(info.Episodes, n.Episode) {
			p.Contents, p.KeptEpisodes = PackNamed, append(p.KeptEpisodes, o.title.Episode)
		}
		rows, titles = append(rows, r), append(titles, o.title)
	}
	if p.Contents == PackUnknown && len(rows) > 0 && s.PackEpisodes != nil && ctx.Err() == nil {
		if has, known, err := s.PackEpisodes(ctx, rows, titles); err == nil && known {
			p.Contents = PackKnown
			for i, yes := range has {
				if yes {
					p.KeptEpisodes = append(p.KeptEpisodes, titles[i].Episode)
				}
			}
		}
	}
	slices.Sort(p.KeptEpisodes)
	p.KeptEpisodes = slices.Compact(p.KeptEpisodes)
	return p
}

func unknownPack(info core.ReleaseInfo) *Pack {
	return &Pack{Seasons: append([]int{}, info.Seasons...), Contents: PackUnknown, KeptEpisodes: []int{}, Accounts: []Place{}}
}

// packID is a release's own ID, before any episode's.
func packID(r core.Release) string {
	if r.Target != nil && r.Target.PackID != "" {
		return r.Target.PackID
	}
	return r.ID
}

// seasonLists makes the lists of a search, of one part of its episodes after the other
// (add), and the releases that they name, each once. Rows are taken by rank across
// the episodes of a part, so a season with more than fits loses the last rows of each,
// never one episode's whole list. Each part has the same room for its releases. One that
// is there already takes none of it.
type seasonLists struct {
	releases []seasonRelease
	index    map[string]int           // of releases, by their id
	private  map[string]bool          // by id, for whichever episode a source said so
	offers   map[string][]seasonOffer // of the releases of several episodes, by id
	packs    map[string]core.Release  // those of them and of the NZBs that are in releases, by id
	answered bool
	none     error                                   // why an episode has no list
	later    func(core.Release) (core.Release, bool) // Service.Later
}

// id is which release a row is, for whichever episode.
func (*seasonLists) id(r core.Release) string {
	return r.IndexerID + "\x00" + packID(r) + "\x00" + r.TorrentInfoHash()
}

func (l *seasonLists) add(episodes []seasonEpisode, found []core.KeepSeasonReview) error {
	if l.index == nil {
		l.index, l.private, l.offers, l.packs = map[string]int{}, map[string]bool{}, map[string][]seasonOffer{}, map[string]core.Release{}
	}
	lists, choices := make([]*seasonRanked, len(episodes)), make([][]seasonChoice, len(episodes))
	for i, e := range episodes {
		r := found[i]
		partial, err := reviewOutcome(r.KeepReview, r.Err)
		if errors.Is(err, ErrPinned) {
			l.none = cmp.Or(l.none, err)
			continue // the pin says so
		}
		if err != nil && r.Silent {
			l.none, episodes[i].nolist = err, true
			continue // none of its sources answered: it has no list, and lacks nothing itself
		}
		lists[i] = &seasonRanked{Keep: e.keep.Revision, Binding: e.revision, Profile: e.keep.Profile, Episode: StoryOf(e.title).id(), Withheld: err != nil, Eligible: []seasonRow{}, RuledOut: []seasonRow{}}
		if err != nil {
			l.none, episodes[i].nolist = err, true
			continue
		}
		l.answered = true
		// Another episode's single is no release Keep ruled out for this one.
		found[i].RuledOut = slices.DeleteFunc(slices.Clone(r.RuledOut), func(o core.KeepRuledOut) bool {
			return o.Reason == core.KeepEpisodeMismatch && !o.Release.Info.FullSeason
		})
		lists[i].Partial, lists[i].NonTorrents, lists[i].Omitted, lists[i].Found = partial, r.NonTorrents, r.Unlisted, len(r.Eligible)
	}

	for i, r := range found {
		for _, e := range r.Eligible {
			id := l.id(e)
			l.private[id] = l.private[id] || e.Private
			if several(e.Info) {
				l.offers[id] = append(l.offers[id], seasonOffer{e.Target, episodes[i].title})
			}
		}
		for _, o := range r.RuledOut {
			id := l.id(o.Release)
			l.private[id] = l.private[id] || o.Release.Private
		}
	}
	room, most := byteRoom(maxSeasonBytes), len(l.releases)+maxSeasonReleases
	room.fits(seasonReleases{Releases: []seasonRelease{}})
	store := func(r core.Release) (int, bool) {
		id := l.id(r)
		if n, ok := l.index[id]; ok {
			return n, true
		}
		if len(l.releases) >= most || room < 0 {
			return 0, false
		}
		r.ID = packID(r)
		c := seasonRelease{storedCandidate: describe(r, holdings{}), Indexer: r.IndexerID, Private: l.private[id], Language: r.SourceLanguage}
		if c.Name != r.Name {
			c.Raw = r.Name
		}
		if several(r.Info) {
			c.Pack = unknownPack(r.Info)
		}
		if r.Protocol == core.ProtocolUsenet && l.later != nil {
			if later, ok := l.later(r); ok {
				c.GUID, c.Link, c.Audio = later.GUID, later.NZBURL, statedAudio(r)
				c.Posted = ms(r.UsenetDate)
			}
		}
		if !room.fits(c) {
			return 0, false
		}
		if c.Pack != nil || r.Protocol == core.ProtocolUsenet {
			l.packs[id] = r
		}
		l.index[id] = len(l.releases)
		l.releases = append(l.releases, c)
		return l.index[id], true
	}
	rooms := slices.Repeat([]byteRoom{maxCandidateBytes}, len(episodes))
	each := func(most int, rows func(int) int, add func(i, n int) bool) {
		full := make([]bool, len(episodes))
		for n := range most {
			for i, l := range lists {
				if l != nil && !l.Withheld && !full[i] && n < rows(i) {
					full[i] = !add(i, n)
				}
			}
		}
	}
	each(maxEligible, func(i int) int { return len(found[i].Eligible) }, func(i, n int) bool {
		list, r := lists[i], found[i].Eligible[n]
		at, ok := store(r)
		row, choice := seasonRow{Row: at, Release: r.ID}, seasonChoice{Token: rand.Text(), Row: len(list.Eligible)}
		if steps := found[i].Steps; n < len(steps) {
			row.Step = steps[n]
		}
		if r.Target != nil {
			b, _ := json.Marshal(r.Target)
			choice.Target = string(b)
		}
		if !ok || !rooms[i].fits(row) || !rooms[i].fits(choice) {
			return false
		}
		list.Eligible = append(list.Eligible, row)
		// A release nobody could add has no token: no source, or no hash.
		if (Pick{Version: 1, Protocol: l.releases[at].Protocol, Source: r.IndexerID, Release: r.ID, Content: r.InfoHash, Target: choice.Target}).usable() {
			choices[i] = append(choices[i], choice)
		}
		return true
	})
	each(maxRuledOut, func(i int) int { return len(found[i].RuledOut) }, func(i, n int) bool {
		list, o := lists[i], found[i].RuledOut[n]
		at, ok := store(o.Release)
		row := seasonRow{Row: at, Release: o.Release.ID, Reason: o.Reason.Known()}
		if !ok || !rooms[i].fits(row) {
			return false
		}
		list.RuledOut = append(list.RuledOut, row)
		return true
	})
	for i, l := range lists {
		if l == nil {
			continue
		}
		if !l.Withheld {
			l.Omitted += len(found[i].Eligible) - len(l.Eligible) + len(found[i].RuledOut) - len(l.RuledOut)
		}
		ranked, chosen, err := fitList(l, &l.Eligible, &l.RuledOut, &l.Omitted, append([]seasonChoice{}, choices[i]...))
		if err != nil {
			return err
		}
		episodes[i].ranked, episodes[i].choices = string(ranked), string(chosen)
	}
	return nil
}

// seasonReleases is the releases of l as they are stored, with what is there of them and
// what the packs among them have. It fails when no episode has a result.
func (s Service) seasonReleases(ctx context.Context, l *seasonLists, held holdings, coverage string) (string, error) {
	if !l.answered {
		return "", l.none
	}
	end, _ := ctx.Deadline()
	reads, stop := context.WithDeadline(ctx, end.Add(-reviewSave/2))
	defer stop()
	// In their order, so that the best ones are asked about if there is no time for all.
	ids, nzbs := make([]string, len(l.index)), []core.Release{}
	for id, n := range l.index {
		ids[n] = id
	}
	for _, id := range ids {
		if r, ok := l.packs[id]; ok {
			nzbs = append(nzbs, r)
		}
	}
	held.saved = s.savedNZBs(reads, nzbs)
	for n, id := range ids {
		c := &l.releases[n]
		c.Private, c.Held = l.private[id], held.of(c.Protocol, c.Release, c.Content)
		if c.Pack != nil {
			c.Pack = s.packOf(reads, l.packs[id], held.on[c.Content], l.offers[id])
		}
	}
	raw, err := json.Marshal(seasonReleases{Coverage: coverage, HeldIncomplete: !held.complete, Releases: append([]seasonRelease{}, l.releases...)})
	return string(raw), err
}

// numbers are those of a show's episodes, read before a season is reserved.
func (s Service) numbers(ctx context.Context, show core.RatingKey) (map[core.RatingKey]core.EpisodeNumber, error) {
	var order map[core.RatingKey]core.EpisodeNumber
	if s.EpisodeNumbers != nil {
		var err error
		if order, err = s.EpisodeNumbers(ctx, show); err != nil {
			return nil, fmt.Errorf("%w: catalogue: %v", ErrSearchFailed, err)
		}
	}
	return s.Store.numbered(ctx, show, order)
}

// numbered is order, the numbers of a show's stored episodes, with those of the
// episodes the catalogue allocated a key for that order does not have, as one
// that is not in the catalogue any more: theirs are the ones the key was made for.
func (s *Store) numbered(ctx context.Context, show core.RatingKey, order map[core.RatingKey]core.EpisodeNumber) (map[core.RatingKey]core.EpisodeNumber, error) {
	out := map[core.RatingKey]core.EpisodeNumber{}
	err := s.each(ctx, `SELECT key,season,episode FROM catalog_allocated_child WHERE show_key=? AND kind=?`, func(rows *sql.Rows) error {
		var key core.RatingKey
		var n core.EpisodeNumber
		err := rows.Scan(&key, &n.Season, &n.Episode)
		out[key] = n
		return err
	}, show, core.KindEpisode)
	maps.Copy(out, order)
	return out, err
}

// seasonKeeps are the kept episodes of the season, in each version they are kept in,
// without those only a show
// keeps and does not want (wanted), pressed always among them if there is one,
// in the order of their rows (rowOrder) and with their number in the season. numbers are the
// show's (numbered); an episode that is not there has those in its key. Nothing
// is read of the catalogue here, in the transaction that reserves the season.
func (s *Store) seasonKeeps(ctx context.Context, season seasonKey, pressed *core.Title, numbers map[core.RatingKey]core.EpisodeNumber) ([]seasonEpisode, error) {
	asked := core.RatingKey(0)
	if pressed != nil {
		asked = pressed.Key
	}
	keys := []core.RatingKey{asked}
	for key, n := range numbers {
		if key.Allocated() && n.Season == season.season {
			keys = append(keys, key)
		}
	}
	var show []Keep
	read := func(where string, args ...any) error {
		return s.each(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE scope='title' AND has_version=1 AND title_key`+where, func(rows *sql.Rows) error {
			k, err := scanKeep(rows)
			show = append(show, k)
			return err
		}, args...)
	}
	if id := season.show.TMDB(); id > 0 {
		if err := read(` BETWEEN ? AND ?`, core.EpisodeKey(id, 0, 0), core.EpisodeKey(id+1, 0, 0)-1); err != nil {
			return nil, err
		}
	}
	if err := inChunks(keys, func(in string, args []any) error { return read(in, args...) }); err != nil {
		return nil, err
	}
	slices.SortFunc(show, inRowOrder)
	var out []seasonEpisode
	for _, k := range slices.CompactFunc(show, func(a, b Keep) bool { return a.ID == b.ID }) {
		n, ok := numbers[k.TitleKey]
		switch {
		case k.TitleKey == asked:
			n = core.EpisodeNumber{Season: season.season, Episode: pressed.Episode}
		case !ok:
			n = core.EpisodeNumber{Season: k.TitleKey.Season(), Episode: k.TitleKey.Episode()}
		}
		if n.Season != season.season {
			continue
		}
		out = append(out, seasonEpisode{keep: k, number: n.Episode})
	}
	var ids []int64
	for _, e := range out {
		if e.keep.TitleKey != asked { // that one was asked about before
			ids = append(ids, e.keep.ID)
		}
	}
	not, err := s.unwanted(ctx, ids)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(out, func(e seasonEpisode) bool { _, found := slices.BinarySearch(not, e.keep.ID); return found }), nil
}

// seasonRests is resting for the kept episode key in the versions pressed (pressedRows),
// asked before a search is prepared and without a lock.
func (s *Store) seasonRests(ctx context.Context, season seasonKey, key core.RatingKey, version string) (rests bool, err error) {
	err = s.snapshot(ctx, func(st *Store) error {
		rows, err := st.pressedRows(ctx, key, version)
		if err != nil {
			return err
		}
		for _, k := range rows {
			revision, err := st.bindingRevision(ctx, k.ID, key)
			if err != nil {
				return err
			}
			if rests, err = st.resting(ctx, season, k, revision); err != nil || !rests {
				return err
			}
		}
		return nil
	})
	return rests, err
}

// resting reports whether the season's last search began within seasonRest and
// the episode was part of it as it is kept now, unless that was one in the
// background. The clock is read after the
// season's row, which a caller that is about to search has locked.
func (s *Store) resting(ctx context.Context, season seasonKey, k Keep, revision int64) (bool, error) {
	last, err := s.seasonStarts(ctx, season)
	if err != nil {
		return false, err
	}
	if last.automatic {
		return false, nil
	}
	var started int64
	err = s.db.QueryRowContext(ctx, `SELECT q.started_at FROM keep_season_searches q JOIN keep_season_candidates c ON c.show_key=q.show_key AND c.season=q.season
 WHERE q.show_key=? AND q.season=? AND c.keep_id=? AND c.title_key=? AND c.keep_revision=? AND c.binding_revision=? AND c.profile=?`,
		season.show, season.season, k.ID, k.TitleKey, k.Revision, revision, k.Profile).Scan(&started)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	now, err := s.DatabaseTime(ctx)
	age := now.Sub(fromMS(started))
	return err == nil && started != 0 && age >= 0 && age < seasonRest, err
}

// reserveSeason commits that search id of the season starts now, before
// anything is sent, and that every kept episode of the season is part of it as
// it is kept at that moment. It returns them. reserved is false while the
// season rests for pressed.
func (s *Store) reserveSeason(ctx context.Context, season seasonKey, id string, pressed *core.Title, numbers map[core.RatingKey]core.EpisodeNumber) (kept []seasonEpisode, reserved bool, err error) {
	return s.startSeason(ctx, season, id, pressed, numbers, nil, nil)
}

// startSeason is reserveSeason, or with auto, and without pressed, the start of
// a search in the background. That one commits only while its server leads,
// which it asks last. With list it is the start of one for a list of titles, for the leader
// too, that a person's one keeps away.
func (s *Store) startSeason(ctx context.Context, season seasonKey, id string, pressed *core.Title, numbers map[core.RatingKey]core.EpisodeNumber, auto *automaticStart, list *listStart) (kept []seasonEpisode, reserved bool, err error) {
	begin := s.personTx
	if auto != nil || list != nil {
		begin = s.WithLeaderTx
	}
	err = begin(ctx, func(tx *sql.Tx) error {
		kept, reserved = nil, false
		st := s.WithTx(tx)
		// The start comes before the keeps are read, so an episode that is
		// missing here was kept after it.
		start, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		counts, err := st.applied(ctx, "keep", seasonAutoStep)
		if err != nil {
			return err
		}
		episodes, err := st.seasonKeeps(ctx, season, pressed, numbers)
		if err != nil {
			return err
		}
		var asked []seasonEpisode // the versions of the pressed episode
		for _, e := range episodes {
			e, err := st.lockEpisode(ctx, tx, e)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			has, known := s.seasonServed(e.keep.Asker())
			e.served = has && known
			if kept = append(kept, e); pressed != nil && e.keep.TitleKey == pressed.Key {
				asked = append(asked, e)
			}
		}
		if pressed != nil && len(asked) == 0 || len(kept) == 0 {
			return ErrNotFound
		}
		// The upsert locks the season's row, new or not.
		if _, err := tx.ExecContext(ctx, `INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) VALUES(?,?,'',0,?)
 ON CONFLICT(show_key,season) DO UPDATE SET season=excluded.season`, season.show, season.season, SeasonFailed); err != nil {
			return err
		}
		if auto != nil {
			last, err := st.seasonStarts(ctx, season)
			if err != nil {
				return err
			}
			// The clock as it is under the lock, or a person's search that began
			// meanwhile would seem to be of the future.
			if start, err = st.DatabaseTime(ctx); err != nil {
				return err
			}
			if auto.notBefore = last.free(start); !auto.notBefore.IsZero() {
				return nil
			}
			if due, err := st.chooseDue(ctx, season, auto, kept, start); err != nil || !due {
				return err
			}
		} else if list != nil {
			last, err := st.seasonStarts(ctx, season)
			if err != nil {
				return err
			}
			if start, err = st.DatabaseTime(ctx); err != nil {
				return err
			}
			if *list = last.forList(start); list.answered || !list.notBefore.IsZero() {
				return nil
			}
		} else {
			rests := true
			for _, e := range asked {
				if rests, err = st.resting(ctx, season, e.keep, e.revision); err != nil {
					return err
				}
				if !rests {
					break
				}
			}
			if rests {
				return nil
			}
		}
		set, args := `search_id=?,started_at=?,state=?`, []any{id, ms(start), SeasonSearching}
		if counts {
			// Nobody reads unasked_until of the season any more but an older server.
			set, args = set+`,automatic=?,unasked_until=0`, append(args, store.BoolInt(auto != nil || list != nil))
			if auto != nil {
				// Only an older server reads it, which has two minutes between two of them.
				set, args = set+`,auto_started_at=?`, append(args, ms(start))
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE keep_season_searches SET `+set+` WHERE show_key=? AND season=?`, append(args, season.show, season.season)...); err != nil {
			return err
		}
		// A list of this season stays until the search has another; one of
		// another season names releases that are not here.
		const same = `CASE WHEN keep_season_candidates.show_key=excluded.show_key AND keep_season_candidates.season=excluded.season THEN keep_season_candidates.`
		fresh := ``
		if counts {
			for _, c := range []string{"searches", "searched_at", "tries", "tried_at"} {
				fresh += `,` + c + `=` + same + c + ` ELSE 0 END`
			}
		}
		for _, e := range byKeep(kept) {
			fresh := fresh
			if counts && auto.asks(e.keep.Asker()) {
				fresh += `,unasked_until=0`
			} else if counts { // what its own sources said stays, unless it has others now
				fresh += `,unasked_until=CASE WHEN keep_season_candidates.show_key=excluded.show_key AND keep_season_candidates.season=excluded.season AND keep_season_candidates.profile=excluded.profile THEN keep_season_candidates.unasked_until ELSE 0 END`
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(keep_id,title_key) DO UPDATE SET show_key=excluded.show_key,season=excluded.season,keep_revision=excluded.keep_revision,binding_revision=excluded.binding_revision,profile=excluded.profile,
 ranked=`+same+`ranked ELSE '' END,choices=`+same+`choices ELSE '[]' END`+fresh,
				e.keep.ID, e.keep.TitleKey, season.show, season.season, e.keep.Revision, e.revision, e.keep.Profile); err != nil {
				return err
			}
		}
		reserved = true
		if auto == nil {
			// It is this person's season now: what a look decided before is over.
			_, err := st.askSeason(ctx, season, start)
			return err
		}
		if same, err := st.sameSeason(ctx, season, auto.seen); err != nil || !same {
			return cmp.Or(err, ErrStale)
		}
		return nil
	})
	return kept, reserved && err == nil, err
}

// pruneSeasons deletes the seasons nobody keeps a searched episode of any more:
// an episode's own row goes with its binding, the season's here. The row is
// read again once it is locked, so a search that starts meanwhile keeps it. The
// caller checks the leadership after it, in the same transaction.
func (s *Store) pruneSeasons(ctx context.Context, now time.Time) error {
	if ok, err := s.applied(ctx, "keep", seasonStep); err != nil || !ok {
		return err
	}
	before := ms(now.Add(-candidateWindow))
	if err := s.lockSearches(ctx, unusedSeasonsSQL, before); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_season_searches WHERE `+unusedSeasonsSQL, before)
	return err
}

const unusedSeasonsSQL = `started_at<? AND NOT EXISTS(
 SELECT 1 FROM keep_season_candidates c WHERE c.show_key=keep_season_searches.show_key AND c.season=keep_season_searches.season)`

// lockEpisode locks e's keep and reads it and its binding as they are now;
// ErrNotFound when the episode is not kept any more.
func (s *Store) lockEpisode(ctx context.Context, tx *sql.Tx, e seasonEpisode) (seasonEpisode, error) {
	k, err := lockKeep(ctx, tx, e.keep.ID)
	if err != nil {
		return e, err
	}
	e.keep = k
	e.revision, err = s.bindingRevision(ctx, k.ID, k.TitleKey)
	return e, err
}

// seasonEnd is what finishSeason stores of a search.
type seasonEnd struct {
	auto    *automaticStart     // of one in the background
	list    bool                // of one for a list of titles (walkseason.go)
	several bool                // some of the season's episodes are kept in several versions
	others  []int64             // of these, the rows that nobody is asked for: their lists stay
	answers *core.SourceAnswers // nil when it asked nobody for want of episodes
	// own are those of the sources that each version may use, of the versions that it was
	// ranked for (ownAnswers).
	own map[core.KeepAsker]*core.SourceAnswers
	// held are the keeps that it found nothing for while a source was held back, and until
	// when one is; without are those sources (goneWithout).
	held     map[int64]time.Time
	without  []string
	releases string          // empty when it brought no list for anyone
	episodes []seasonEpisode // those it was ranked for, with their lists
	late     []seasonEpisode // those it had no time for
	// each hears the review of one of the episodes while its releases are there: those of a
	// long season are too large to be kept. Optional.
	each func(i int, r core.KeepSeasonReview)
}

// all are the episodes it was for, those it could not be ranked for too, in the
// order their titles are locked in.
func (e seasonEnd) all() []seasonEpisode {
	all := slices.Clone(e.episodes)
	if e.auto != nil {
		for _, c := range e.auto.chosen {
			if !slices.ContainsFunc(e.episodes, func(r seasonEpisode) bool { return r.keep.ID == c.keep.ID }) {
				all = append(all, c)
			}
		}
	}
	slices.SortFunc(all, func(a, b seasonEpisode) int { return inRowOrder(a.keep, b.keep) })
	return all
}

func (e seasonEnd) answered() bool { return e.answers != nil && e.answers.Answered() }

// ownAnswers are the answers by version and profile of a search for asks that found found.
// If all were for one, they are all that there are.
func ownAnswers(asks []core.KeepSeasonEpisode, found []core.KeepSeasonReview, all *core.SourceAnswers) map[core.KeepAsker]*core.SourceAnswers {
	mixed := slices.ContainsFunc(asks, func(e core.KeepSeasonEpisode) bool { return e.KeepAsker != asks[0].KeepAsker })
	own := map[core.KeepAsker]*core.SourceAnswers{}
	for i, r := range found {
		switch as := asks[i].KeepAsker; {
		case !r.Ranked:
		case !mixed:
			own[as] = all
		case own[as] == nil || r.Answers != nil:
			own[as] = cmp.Or(r.Answers, all)
		}
	}
	return own
}

// unaskedFor reports whether the search was ranked for a version of whose sources none could
// be asked. That is nothing to one with other sources.
func (e seasonEnd) unaskedFor(as core.KeepAsker) bool {
	a := e.own[as]
	if a == nil {
		return false
	}
	unasked, _, _ := a.Unasked()
	return unasked
}

// unasked reports whether the search was ranked, but no source could be asked for anyone.
func (e seasonEnd) unasked() bool {
	for as := range e.own {
		if !e.unaskedFor(as) {
			return false
		}
	}
	return len(e.own) > 0
}

// finishSeason ends search id: in one transaction it stores its lists in place
// of the season's, if it has any, and counts it for the episodes. The list of a version
// that it asked nobody for, or that it says nothing of since none of its sources answered, stays. An episode that was kept, bound or pinned otherwise
// meanwhile gets no list, and a search that another one has replaced stores and counts
// nothing.
func (s *Store) finishSeason(ctx context.Context, season seasonKey, id string, end seasonEnd) error {
	asked := false
	begin := s.personTx
	if end.auto != nil || end.list {
		begin = s.WithLeaderTx
	}
	err := begin(ctx, func(tx *sql.Tx) error {
		asked = false
		st := s.WithTx(tx)
		all := end.all()
		same, err := st.unchanged(ctx, tx, all)
		if err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		counts, err := st.applied(ctx, "keep", seasonAutoStep)
		if err != nil {
			return err
		}
		var listed int64 // when the lists were made that go
		if end.releases != "" && end.auto == nil && len(end.late) > 0 && counts {
			if err := tx.QueryRowContext(ctx, `SELECT listed_at FROM keep_season_searches WHERE show_key=? AND season=?`, season.show, season.season).Scan(&listed); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		releases, stay := end.releases, map[int64]stayingList(nil)
		if releases != "" && end.several {
			unasked := slices.Clone(end.others)
			for _, e := range all {
				if e.nolist || end.unaskedFor(e.keep.Asker()) {
					unasked = append(unasked, e.keep.ID)
				}
			}
			if releases, stay, err = st.listsThatStay(ctx, season, id, unasked, releases, at); err != nil {
				return err
			}
		}
		set, args := `state=?`, []any{SeasonFailed}
		if releases != "" {
			byPerson := at
			if end.auto != nil || end.list { // nobody looks at it
				byPerson = time.Time{}
			}
			set, args = `state=?,listed_at=?,person_listed_at=?,releases=?`, []any{SeasonDone, ms(at), ms(byPerson), releases}
		}
		if n, err := changedRows(tx.ExecContext(ctx, `UPDATE keep_season_searches SET `+set+` WHERE show_key=? AND season=? AND search_id=?`,
			append(args, season.show, season.season, id)...)); err != nil || n == 0 {
			if end.auto != nil {
				end.auto.outcome, end.auto.notBefore = SeasonReplaced, time.Time{}
			}
			return err
		}
		if end.auto != nil || end.list && end.answered() {
			outcome := end.outcome()
			if end.auto != nil {
				end.auto.outcome = outcome
			}
			if err := st.recordNow(ctx, HistoryEvent{Title: season.show, Event: EventSeasonSearched, Result: outcome, Detail: HistoryDetail{Season: season.season}}); err != nil {
				return err
			}
		}
		locked := len(stay) > 0 // the season's rows of keep_season_candidates
		if end.auto != nil {
			if locked, err = st.noteUnasked(ctx, season, end, at, locked); err != nil {
				return err
			}
		}
		if end.releases != "" {
			// Every list names the releases just replaced, but for those that stay.
			if !locked {
				if err := st.lockSeasonEpisodes(ctx, `show_key=? AND season=?`, season.show, season.season); err != nil {
					return err
				}
			}
			if age := at.Sub(fromMS(listed)); listed > 0 && age >= 0 && age < listFor {
				gone := slices.DeleteFunc(slices.Clone(end.late), func(e seasonEpisode) bool { _, stays := stay[e.keep.ID]; return stays })
				if err := st.loseLists(ctx, season, gone); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE keep_season_candidates SET ranked='',choices='[]' WHERE show_key=? AND season=?`, season.show, season.season); err != nil {
				return err
			}
			for _, keep := range slices.Sorted(maps.Keys(stay)) {
				if _, err := tx.ExecContext(ctx, `UPDATE keep_season_candidates SET ranked=?,choices=? WHERE keep_id=? AND show_key=? AND season=?`, stay[keep].ranked, stay[keep].choices, keep, season.show, season.season); err != nil {
					return err
				}
			}
		}
		var counted map[int64]SeasonWait
		if counts {
			if counted, err = st.countSeason(ctx, season, end, same, at); err != nil {
				return err
			}
		}
		for _, e := range byKeep(all) {
			key := e.keep.TitleKey
			var set []string
			var args []any
			if _, stays := stay[e.keep.ID]; !stays && end.releases != "" && e.ranked != "" && slices.ContainsFunc(same, func(s seasonEpisode) bool { return s.keep.ID == e.keep.ID }) {
				set, args = append(set, `ranked=?,choices=?`), append(args, e.ranked, e.choices)
			}
			if w, ok := counted[e.keep.ID]; ok {
				set, args = append(set, `searches=?,searched_at=?,tries=?,tried_at=?`), append(args, w.Searches, ms(w.Searched), w.Tries, ms(w.Tried))
			}
			if len(set) == 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE keep_season_candidates SET `+strings.Join(set, `,`)+` WHERE keep_id=? AND title_key=? AND show_key=? AND season=?`,
				append(args, e.keep.ID, key, season.show, season.season)...); err != nil {
				return err
			}
		}
		if end.list && end.releases != "" {
			// A person asked for it: what adds before that brought no copy keeps none away.
			if _, err := st.setSeasons(ctx, ``, `misses=0,rests_until=0,version_counts=''`, `show_key=? AND season=?`, season.show, season.season); err != nil {
				return err
			}
		}
		// The season has a list to go by, or knows when to search again.
		if asked, err = st.askSeason(ctx, season, at); err != nil || !asked {
			return err
		}
		return s.notify(ctx, tx)
	})
	if asked && err == nil {
		s.wake(ctx)
	}
	return err
}

// loseLists has the last search not count for those of the episodes late that have a release
// in their list: it goes, and a person's search came too late to them, so that they have to
// be searched for again. In the background that would be for ever: such a search has
// the same episodes beside those that are due each time.
func (s *Store) loseLists(ctx context.Context, season seasonKey, late []seasonEpisode) error {
	ids, lost := []int64{}, []int64{}
	for _, e := range late {
		ids = append(ids, e.keep.ID)
	}
	if err := inChunks(ids, func(in string, args []any) error {
		return s.each(ctx, `SELECT keep_id,ranked FROM keep_season_candidates WHERE show_key=? AND season=? AND ranked<>'' AND searches>0 AND keep_id`+in, func(rows *sql.Rows) error {
			var id int64
			var ranked string
			var list seasonRanked
			err := rows.Scan(&id, &ranked)
			if json.Unmarshal([]byte(ranked), &list) == nil && len(list.Eligible) > 0 {
				lost = append(lost, id)
			}
			return err
		}, append([]any{season.show, season.season}, args...)...)
	}); err != nil {
		return err
	}
	return inChunks(lost, func(in string, args []any) error {
		_, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET searches=searches-1,searched_at=0 WHERE show_key=? AND season=? AND keep_id`+in, append([]any{season.show, season.season}, args...)...)
		return err
	})
}

// stayingList is a list as it is stored, beside the releases of a newer search.
type stayingList struct{ ranked, choices string }

// listsThatStay are the lists of unasked, of whom search id says nothing, with the releases
// that it found, releases, and behind them those that these lists name. They keep their
// tokens and the time they are of. All together have a room of their own, that of a part of a
// search (seasonLists), the latest list first, and each stays whole or not at all: nor does one
// that cannot be read, or that is too old at now to go by (offersStill).
func (s *Store) listsThatStay(ctx context.Context, season seasonKey, id string, unasked []int64, releases string, at time.Time) (string, map[int64]stayingList, error) {
	if len(unasked) == 0 {
		return releases, nil, nil
	}
	var raw string
	var listed int64
	err := s.db.QueryRowContext(ctx, `SELECT releases,listed_at FROM keep_season_searches WHERE show_key=? AND season=? AND search_id=?`+store.ForUpdate(store.DialectOf(s.pool)), season.show, season.season, id).Scan(&raw, &listed)
	if errors.Is(err, sql.ErrNoRows) || err == nil && raw == "" {
		return releases, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if err := s.lockSeasonEpisodes(ctx, `show_key=? AND season=?`, season.show, season.season); err != nil {
		return "", nil, err
	}
	var before, now seasonReleases
	if json.Unmarshal([]byte(raw), &before) != nil {
		return releases, nil, nil
	}
	if err := json.Unmarshal([]byte(releases), &now); err != nil {
		return "", nil, err
	}
	type list struct {
		seasonRanked
		keep    int64
		choices string
	}
	var lists []list
	if err := s.each(ctx, `SELECT keep_id,ranked,choices FROM keep_season_candidates WHERE show_key=? AND season=? AND ranked<>'' ORDER BY keep_id`, func(rows *sql.Rows) error {
		var l list
		var ranked string
		if err := rows.Scan(&l.keep, &ranked, &l.choices); err != nil {
			return err
		}
		lost := func(r seasonRow) bool { return r.Row < 0 || r.Row >= len(before.Releases) }
		if !slices.Contains(unasked, l.keep) || json.Unmarshal([]byte(ranked), &l.seasonRanked) != nil || slices.ContainsFunc(l.Eligible, lost) || slices.ContainsFunc(l.RuledOut, lost) {
			return nil
		}
		if l.Listed = cmp.Or(l.Listed, listed); offersStill(l.Listed, at) {
			lists = append(lists, l)
		}
		return nil
	}, season.show, season.season); err != nil {
		return "", nil, err
	}
	slices.SortStableFunc(lists, func(a, b list) int { return cmp.Compare(b.Listed, a.Listed) })
	stay, moved, found, room := map[int64]stayingList{}, map[int]int{}, len(now.Releases), byteRoom(maxSeasonBytes) // moved: where a release is now
	for _, l := range lists {
		to, left, more, fits := maps.Clone(moved), room, []seasonRelease{}, true
		for _, of := range [][]seasonRow{l.Eligible, l.RuledOut} {
			for i := range of {
				if _, ok := to[of[i].Row]; !ok {
					r := before.Releases[of[i].Row]
					r.Listed = cmp.Or(r.Listed, listed)
					fits = left.fits(r)
					to[of[i].Row], more = len(now.Releases)+len(more), append(more, r)
				}
				of[i].Row = to[of[i].Row]
			}
		}
		if !fits || len(more) > 0 && len(now.Releases)-found+len(more) > maxSeasonReleases {
			continue
		}
		ranked, err := json.Marshal(l.seasonRanked)
		if err != nil {
			return "", nil, err
		}
		moved, room, now.Releases = to, left, append(now.Releases, more...)
		stay[l.keep] = stayingList{string(ranked), l.choices}
	}
	if len(stay) == 0 {
		return releases, nil, nil
	}
	all, err := json.Marshal(now)
	return string(all), stay, err
}

// noteUnasked notes for all episodes in a version of whose sources end could ask none
// until when that is so, and for those that it went without a source for until when one can be
// asked (goneWithout). It locks the episodes of the season for that, unless they are locked,
// and reports whether they are now.
func (s *Store) noteUnasked(ctx context.Context, season seasonKey, end seasonEnd, at time.Time, locked bool) (bool, error) {
	note := func(until int64, where string, args ...any) error {
		if !locked {
			if err := s.lockSeasonEpisodes(ctx, `show_key=? AND season=?`, season.show, season.season); err != nil {
				return err
			}
			locked = true
		}
		_, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET unasked_until=? WHERE show_key=? AND season=? AND `+where, append([]any{until, season.show, season.season}, args...)...)
		return err
	}
	for _, keep := range slices.Sorted(maps.Keys(end.held)) {
		until := end.held[keep]
		if most := at.Add(unaskedFor); until.After(most) {
			until = most
		}
		if err := note(ms(until), `keep_id=?`, keep); err != nil {
			return locked, err
		}
	}
	order := func(a, b core.KeepAsker) int {
		return cmp.Or(cmp.Compare(a.Version, b.Version), cmp.Compare(a.Profile, b.Profile))
	}
	for _, as := range slices.SortedFunc(maps.Keys(end.own), order) {
		until := unaskedUntil(end.own[as], at)
		if until == 0 {
			continue
		}
		if next := fromMS(until); until > 0 && end.unasked() && (end.auto.notBefore.IsZero() || next.Before(end.auto.notBefore)) {
			end.auto.notBefore = next
		}
		where, args := `profile=?`, []any{as.Profile}
		if end.several {
			where, args = where+` AND (SELECT k.slot FROM keep_titles k WHERE k.id=keep_season_candidates.keep_id)=?`, append(args, cmp.Or(as.Version, AutoSlot))
		}
		if err := note(until, where, args...); err != nil {
			return locked, err
		}
	}
	return locked, nil
}

// byKeep are the episodes in the order in which their rows of keep_season_candidates are
// locked (lockSeasonEpisodes). Their titles come in another one, with several versions.
func byKeep(episodes []seasonEpisode) []seasonEpisode {
	return slices.SortedFunc(slices.Values(episodes), func(a, b seasonEpisode) int { return cmp.Compare(a.keep.ID, b.keep.ID) })
}

// unchanged locks the episodes and returns those that are kept, bound and
// pinned as they were when the search began.
func (s *Store) unchanged(ctx context.Context, tx *sql.Tx, episodes []seasonEpisode) (same []seasonEpisode, err error) {
	for _, e := range episodes {
		now, err := s.lockEpisode(ctx, tx, e)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pinned, err := s.strictPin(ctx, e.keep.TitleKey)
		if err != nil {
			return nil, err
		}
		if !pinned && now.keep.Revision == e.keep.Revision && now.keep.Profile == e.keep.Profile && now.revision == e.revision {
			same = append(same, e)
		}
	}
	return same, nil
}

// seasonRecord is an episode's row with its season's, as stored.
type seasonRecord struct {
	storedList
	season                    int
	automatic                 bool   // the last search was one in the background
	state                     string // of the last search
	started                   int64
	part                      candidateStamp // what the last search began with
	releases, ranked, choices string
}

// seasonRecord reads the episode's part of its season's last search;
// ErrNotFound when it was never part of one.
func (s *Store) seasonRecord(ctx context.Context, k Keep, key core.RatingKey) (seasonRecord, error) {
	r := seasonRecord{storedList: storedList{keep: k}}
	ok, err := s.applied(ctx, "keep", seasonAutoStep)
	if err != nil {
		return r, err
	}
	automatic := `0`
	if ok {
		automatic = `q.automatic`
	}
	err = s.db.QueryRowContext(ctx, `SELECT b.revision,b.release_id,COALESCE(h.content_key,''),`+automatic+`,c.season,c.keep_revision,c.binding_revision,c.profile,c.ranked,c.choices,q.state,q.started_at,q.listed_at,q.releases
 FROM keep_season_candidates c JOIN keep_bindings b ON b.keep_id=c.keep_id AND b.title_key=c.title_key LEFT JOIN keep_holds h ON h.id=b.hold_id
 JOIN keep_season_searches q ON q.show_key=c.show_key AND q.season=c.season WHERE c.keep_id=? AND c.title_key=?`, k.ID, key).Scan(
		&r.binding, &r.release, &r.content, &r.automatic, &r.season, &r.part.keepRevision, &r.part.bindingRevision, &r.part.profile, &r.ranked, &r.choices, &r.state, &r.started, &r.stamp.checked, &r.releases)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// list is the episode's stored list in the form of a title's own. withheld
// says why it has no rows; ok is false when there is none.
func (r *seasonRecord) list() (l storedList, withheld, ok bool, err error) {
	l = r.storedList
	if r.ranked == "" || r.releases == "" {
		l.stamp = candidateStamp{}
		return l, false, false, nil
	}
	var found seasonReleases
	var ranked seasonRanked
	var choices []seasonChoice
	if err := errors.Join(json.Unmarshal([]byte(r.releases), &found), json.Unmarshal([]byte(r.ranked), &ranked), json.Unmarshal([]byte(r.choices), &choices)); err != nil {
		return l, false, false, fmt.Errorf("%w: %v", errListUnreadable, err)
	}
	l.stamp.keepRevision = sql.NullInt64{Int64: ranked.Keep, Valid: true}
	l.stamp.bindingRevision = sql.NullInt64{Int64: ranked.Binding, Valid: true}
	l.stamp.profile = sql.NullString{String: ranked.Profile, Valid: true}
	l.stamp.checked.Int64 = cmp.Or(ranked.Listed, l.stamp.checked.Int64)
	l.rows = candidateRows{Episode: ranked.Episode, Coverage: found.Coverage, Partial: ranked.Partial, HeldIncomplete: found.HeldIncomplete, NonTorrents: ranked.NonTorrents, Omitted: ranked.Omitted}
	at := func(e seasonRow) (seasonRelease, bool) {
		if e.Row < 0 || e.Row >= len(found.Releases) {
			return seasonRelease{}, false
		}
		return found.Releases[e.Row], true
	}
	view := func(rows []seasonRow, first int) ([]storedCandidate, bool) {
		var out []storedCandidate
		for i, e := range rows {
			stored, ok := at(e)
			if !ok {
				return nil, false
			}
			c := stored.storedCandidate
			c.Release, c.Rank, c.Reason = e.Release, first+i, e.Reason
			out = append(out, c)
		}
		return out, true
	}
	eligible, okE := view(ranked.Eligible, 1)
	ruledOut, okR := view(ranked.RuledOut, ranked.Found+1)
	if !okE || !okR {
		return l, false, false, fmt.Errorf("%w: a row names no release", errListUnreadable)
	}
	l.rows.Eligible, l.rows.RuledOut = eligible, ruledOut
	for _, c := range choices {
		if c.Row < 0 || c.Row >= len(ranked.Eligible) {
			return l, false, false, fmt.Errorf("%w: a choice names no row", errListUnreadable)
		}
		e := ranked.Eligible[c.Row]
		stored, _ := at(e)
		l.choices = append(l.choices, candidateChoice{Token: c.Token, Row: c.Row,
			Choice: Choice{Version: 1, Protocol: stored.Protocol, Source: stored.Indexer, Release: e.Release, Content: stored.Content, Target: c.Target, Private: stored.Private, Season: true}})
	}
	return l, ranked.Withheld, true, nil
}

// seasonList is titleList for the episode's list from its season.
func (s *Store) seasonList(ctx context.Context, k Keep, key core.RatingKey) (storedList, error) {
	if ok, err := s.applied(ctx, "keep", seasonStep); err != nil || !ok {
		return storedList{}, err
	}
	r, err := s.seasonRecord(ctx, k, key)
	if errors.Is(err, ErrNotFound) {
		return storedList{}, nil
	}
	if err != nil {
		return storedList{}, err
	}
	l, _, _, err := r.list()
	return l, err
}

// seasonCandidates reads the list of one episode with the binding it is
// judged against.
func (s *Store) seasonCandidates(ctx context.Context, k Keep, key core.RatingKey) (SeasonCandidates, error) {
	out := SeasonCandidates{Candidates: storedList{}.view(time.Time{})}
	pinned, err := s.strictPin(ctx, key)
	if err != nil {
		return out, err
	}
	out.Pinned = pinned
	r, err := s.seasonRecord(ctx, k, key)
	if errors.Is(err, ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return out, err
	}
	l, withheld, listed, err := r.list()
	if err != nil {
		return out, err
	}
	out.Candidates = l.view(now)
	out.Pinned, out.Withheld = pinned, withheld
	if withheld {
		out.State, out.PickableUntil = CandidatesNone, time.Time{}
	}
	started := fromMS(r.started)
	out.Season, out.Search = r.season, r.state
	if !r.automatic && r.part.keepRevision.Int64 == k.Revision && r.part.bindingRevision.Int64 == r.binding && r.part.profile.String == k.Profile {
		out.NextSearchAt = started.Add(seasonRest)
	}
	if most, _ := seasonTime(r.automatic); r.state == SeasonSearching && (now.Before(started) || now.Sub(started) >= most) {
		out.Search = SeasonFailed // its node stopped before it could say so
	}
	out.Unranked = !listed && !pinned && out.Search == SeasonDone
	return out, nil
}

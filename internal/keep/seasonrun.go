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
	"github.com/braedonsaunders/ether/internal/store"
)

// Seasons gets kept shows the episodes they miss, one piece at a time (Next). It
// is of one term of the leader, and used by one goroutine.
type Seasons struct {
	Store *Store // the leader's (AsLeader)
	// Search is Service.SearchSeasonAuto with that store, Bind
	// match.Sources.BindEpisodes.
	Search func(ctx context.Context, show core.RatingKey, season int, seen int64, missing []MissingEpisode) (SeasonSearch, error)
	Bind   func(ctx context.Context, show int64, seen SeasonSeen, content string, keeps []int64) (map[int64]Filled, error)
	// Searchable reports whether the episode is one that a season search is made
	// for (resolver.KeepSeason).
	Searchable func(ctx context.Context, episode core.RatingKey) (bool, error)
	AddsOn     func() bool // some account takes an add
	// Takers are the credentials of the accounts that take adds and can be read,
	// nil: not known. While they are all full there is no lead (NoRoom).
	Takers func() []string
	// Unread reports whether an account that takes adds cannot be read just now, and is
	// still waited for (debrid.Service.KeepUnread).
	Unread func() bool
	// Pauses is which of Takers take no add for a reason of their own, and until when
	// (debrid.Service.KeepPauses). It asks nobody.
	Pauses func(context.Context) map[string]time.Time
	// Indexers are those that Keep can download NZBs from, and which of them give none now to
	// a job, by whether nobody waits for it (newznab.Manager.KeepIndexers). It asks nobody.
	Indexers func(ctx context.Context, unattended bool) map[string]core.KeepIndexer
	// NZBs names the Usenet providers that the household saves NZBs from, all in one, ""
	// without any. NZBsKnown reports whether every live server knows SeasonNZBStep: beside
	// one that does not no season gets any.
	NZBs      func() string
	NZBsKnown func(context.Context) (bool, error)
	// Stored reports of each of such NZBs whether it is stored here already, so that it costs its
	// indexer nothing. nil: nobody knows of one.
	Stored func(context.Context, []core.Release) ([]bool, error)
	// TitleNZBsKnown is that for TitleNZBStep: beside an older one the titles that are kept by
	// themselves are offered torrents alone.
	TitleNZBsKnown func(context.Context) (bool, error)
	// Sources reports whether some version has a source; nil: yes. While none
	// has, a term looks at no season for that. What a season may ask is up to its titles'
	// versions (Store.SetSeasonSources).
	Sources func() bool
	// Known reports whether every live server knows ShowStep. While one does not,
	// nothing is done.
	Known func(context.Context) (bool, error)
	// Feeds, when set, are the household's feeds now, nil if it has none
	// (seasonfed.go).
	Feeds func() *Feeds
	// Better, when set, compares a release with the copy a title has, by the title's
	// profile (resolver.CompareForKeep). UpgradesKnown reports whether every live
	// server knows UpgradeStep (copyfed.go).
	Better        func(t *core.Title, profile string, held, candidate core.KeepCopy) (core.KeepComparison, error)
	UpgradesKnown func(context.Context) (bool, error)
	// BindBetter, when set, is match.Sources.BetterEpisodes with that store
	// (copypack.go).
	BindBetter func(ctx context.Context, show int64, content string, keeps []int64) (map[int64]Filled, error)
	// BindBeside, when set, is match.Sources.BindBeside with that store (versionbeside.go).
	BindBeside func(ctx context.Context, title core.RatingKey, contents []string, keeps []int64, again func(Filled) bool) (map[int64]Filled, error)
	// OtherNumbers, when set, reports whether releases can number the episodes of a show
	// otherwise than their keys do. The numbers in a pack's name leave none out then.
	OtherNumbers func(ctx context.Context, show core.RatingKey) (bool, error)

	// One, when set, has the titles that miss their copy looked for at one source
	// (walkone.go).
	One *AtOne

	// Turns, when set, is when each source that a season can be searched at for a version
	// can be asked next, for torrents if adds is true and for NZBs if nzbs is
	// (resolver.KeepSeasonTurns); known is false if that cannot
	// be told, and then the search finds out (seasonwait.go).
	Turns func(ctx context.Context, as core.KeepAsker, adds, nzbs bool) (turns []core.SourceTurn, known bool)

	gained []core.KeepAsker // SourceAdded
	edited bool             // SearchesEdited
	hints  seasonHints

	// What only this term knows. Without it a lead or a search is tried once more
	// than needed.
	begun     bool
	adds      bool      // as the last turn found it
	nzbs      bool      // and that
	titleNZBs bool      // and that titles which are kept by themselves get
	room      time.Time // until when no account takes an add, zero if one does, as the last choice found it
	providers string    // NZBs, as the last turn with them found it
	unread    time.Time // since when an account cannot be read (Unread)
	// heard is seasonState.heard of all seasons, for the indexers that Indexers does not know
	// of. It is what jobs were told that nobody waits for, as any season's is: one that
	// somebody waits for has more of the day, and may not go by it.
	heard    map[string]time.Time
	since    time.Time           // the last edit (SearchesEdited), as a turn found it
	full     bool                // no account had room, as the last turn found it
	line     map[seasonKey]kinds // what those in line for a lead can use, as their last look left them
	places   kinds               // those with a place for a lead of the chosen season
	frozen   []string            // the accounts that were
	served   map[core.RatingKey]int
	turns    int
	upgrades upgradeTurn
	packs    packTurns
	besides  bool // the last turn was a title's whose versions looked at what they have
	asks     map[seasonKey]seasonAsk
	near     nearWait
	sources  map[core.KeepAsker]sourceTurns // as this turn of the loop found them
	leaving  bool                           // titles are to be let go that have left their lists, as choose saw it

	importing map[core.RatingKey]bool // as choose found them (Store.importing)
}

const (
	// seasonLeads is how many leads wait for an account to take their release at
	// once. Accounts take them one after the other at their own pace, so more would only
	// fill the table of jobs. One that downloads is not among them: how many of those
	// there can be is for the accounts to say (NoRoom).
	seasonLeads = 5
	// seasonListLeads is how many of them shows can have that only lists want, so that a
	// person's season has a place at once.
	seasonListLeads = 4
	// nzbLeads is how many leads with NZBs there are at once. The household checks one NZB
	// at a time, so one is at work and the next is ready. They wait for no account, and so
	// take no place of those that do.
	nzbLeads = 2
	// nzbListLeads is how many of them shows can have that only lists want, so that a
	// person's season is the next.
	nzbListLeads = 1
	// freshFor is how long a season with a new episode comes before the others.
	freshFor = 14 * 24 * time.Hour
	// seasonRetry is when a season is looked at again that could not be read or
	// written, seasonAgain when what was decided was out of date by then.
	seasonRetry = 10 * time.Minute
	seasonAgain = time.Minute
	// knownRetry is how soon it is asked again whether the older server is gone.
	knownRetry = 5 * time.Minute
)

// SourceAdded has the next turn search again for what no source could be asked for in these
// versions, which can use one now that they could not.
func (t *Seasons) SourceAdded(of []core.KeepAsker) {
	for _, as := range of {
		if !slices.Contains(t.gained, as) {
			t.gained = append(t.gained, as)
		}
	}
}

// SearchesEdited has the next turn forget what indexers said, for they can have other limits
// now (Store.SearchesEdited).
func (t *Seasons) SearchesEdited() { t.edited = true }

// Next does at most one piece of work: a look at a season and what follows from
// it. did says that this is written and that there may be more, also beside an
// error, which is told of and holds up no other season. Else wait is how long
// until the next one is due, zero for a change (OnChange).
func (t *Seasons) Next(ctx context.Context) (did bool, wait time.Duration, err error) {
	s := t.Store
	if ok, err := s.applied(ctx, "keep", seasonStep, seasonAutoStep, seasonJobStep, seasonTurnStep, roomStep, titleFedStep); err != nil || !ok {
		return false, 0, err
	}
	var some bool
	lists, err := t.One.any(ctx)
	if err != nil {
		return false, 0, err
	}
	q := `SELECT EXISTS(SELECT 1 FROM keep_seasons)`
	if t.BindBetter != nil {
		q += ` OR EXISTS(` + copyShowsSQL + `)`
	}
	if ok, err := s.besideKnown(ctx); err != nil {
		return false, 0, err
	} else if ok && t.BindBeside != nil {
		q += ` OR EXISTS(` + besideAnySQL + `)`
	}
	if err := s.db.QueryRowContext(ctx, q, copyShowsArgs[:3*store.BoolInt(t.BindBetter != nil)]...).Scan(&some); err != nil || !some && !lists && t.feeds() == nil {
		return false, 0, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, 0, err
	}
	var frozen []string
	if err := s.each(ctx, `SELECT account_fp FROM keep_account_freezes`, func(rows *sql.Rows) error {
		var fp string
		err := rows.Scan(&fp)
		frozen = append(frozen, fp)
		return err
	}); err != nil {
		return false, 0, err
	}
	if slices.ContainsFunc(t.frozen, func(fp string) bool { return !slices.Contains(frozen, fp) }) {
		if err := s.askAccounts(ctx); err != nil {
			return false, 0, err
		}
	}
	t.frozen = frozen
	if t.edited {
		t.edited, t.heard, t.since = false, nil, now
	}
	adds := t.AddsOn != nil && t.AddsOn()
	nzbs, older, err := t.savesNZBs(ctx)
	if err != nil {
		return false, 0, err
	}
	titles := nzbs
	if nzbs {
		if titles, err = s.applied(ctx, "keep", TitleNZBStep); err == nil && titles && t.TitleNZBsKnown != nil {
			titles, err = t.TitleNZBsKnown(ctx)
		}
		if err != nil {
			return false, 0, err
		}
		older = older || !titles
	}
	if t.begun && titles && !t.titleNZBs {
		t.hints.sweepAt, t.hints.swept = now, 0 // no hint so far was at an NZB
	}
	t.titleNZBs = titles
	if !t.begun && (t.Sources == nil || t.Sources()) {
		if err := s.askSources(ctx, now, nil, kinds{adds, nzbs}); err != nil {
			return false, 0, err
		}
	}
	if !t.begun || adds != t.adds || nzbs != t.nzbs {
		// What waited for this goes on, or what waits for its turn has none.
		where := `waits='` + SeasonWaitsAddsOff + `'`
		switch {
		case !adds && !nzbs:
			where = `waits IN ('` + SeasonWaitsLead + `','` + SeasonWaitsSearch + `')`
		case t.begun && (t.adds || t.nzbs):
			where = waitsFor(aKind)
		}
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			_, err := s.WithTx(tx).askWhere(ctx, now, where)
			return err
		}); err != nil {
			return false, 0, err
		}
		t.begun, t.adds, t.nzbs = true, adds, nzbs
		clear(t.line)
	}
	if t.nzbs {
		if set := t.NZBs(); set != t.providers {
			if t.providers != "" {
				if err := s.askProviders(ctx, now); err != nil {
					return false, 0, err
				}
			}
			t.providers = set
		}
	}
	if t.adds && t.Unread != nil && t.Unread() {
		if t.unread.IsZero() {
			t.unread = now
		}
	} else {
		t.unread = time.Time{}
	}
	if len(t.gained) > 0 {
		if err := s.askSources(ctx, now, t.gained, kinds{t.adds, t.nzbs}); err != nil {
			return false, 0, err
		}
		t.gained = nil
	}
	more, unheard := t.readHints(ctx, now)
	unheard = errors.Join(unheard, t.hintCopies(ctx, now), t.sweep(ctx, now))
	if ctx.Err() != nil {
		return false, 0, ctx.Err()
	}
	season, may, next, err := t.choose(ctx, now)
	if err != nil {
		return false, 0, errors.Join(err, unheard)
	}
	owed := false // a title that is due gave way to a season: they take turns
	if !t.leaving {
		title, at, err := t.besideDue(ctx, now)
		if err != nil {
			return false, 0, errors.Join(err, unheard)
		}
		if title != 0 && (season == nil || !t.besides) {
			t.besides = true
			did, err := t.takeBeside(ctx, title, now)
			return did, 0, errors.Join(err, unheard)
		}
		owed, next = title != 0, earliest(next, at)
	}
	t.besides = false
	if !t.leaving && (season == nil || season.season == aCopy) {
		did, at, err := t.betterByPacks(ctx, now)
		if did || err != nil {
			return did, 0, errors.Join(err, unheard)
		}
		next = earliest(next, at)
	}
	if lists && !t.leaving && (season == nil || season.season == aCopy) {
		did, at, err := t.atOne(ctx, now)
		if did || err != nil {
			return did, max(0, at.Sub(now)), errors.Join(err, unheard)
		}
		next = earliest(next, at)
	}
	if season == nil {
		if again := t.hints.again; again.After(now) {
			next = earliest(next, again)
		}
		if at := t.hints.copiesAgain; at.After(now) {
			next = earliest(next, at)
		}
		if at := t.hints.sweepAt; at.After(now) && (t.adds || t.titleNZBs) && t.feeds() != nil {
			next = earliest(next, at)
		}
		if older {
			next = earliest(next, now.Add(knownRetry))
		}
		if !next.IsZero() {
			wait = max(next.Sub(now), time.Millisecond)
		}
		return more, wait, unheard
	}
	if t.Known != nil {
		if known, err := t.Known(ctx); err != nil || !known {
			return owed, knownRetry, err
		}
	}
	if may == mayHint {
		t.hints.due[*season] = now.Add(seasonRetry) // unless it can be looked at
	}
	switch season.season {
	case aTitle:
		return true, 0, errors.Join(t.lookAtTitle(ctx, season.show, now), unheard)
	case aCopy:
		return true, 0, errors.Join(t.lookAtCopies(ctx, season.show, now), unheard)
	}
	did, err = t.look(ctx, *season, may)
	return did || owed, 0, errors.Join(err, unheard)
}

// savesNZBs reports whether seasons get NZBs now. older: they would, but a server is there
// that does not know them.
func (t *Seasons) savesNZBs(ctx context.Context) (saves, older bool, err error) {
	if t.NZBs == nil || t.NZBs() == "" {
		return false, false, nil
	}
	if saves, err = t.Store.applied(ctx, "keep", SeasonNZBStep); err == nil && saves && t.NZBsKnown != nil {
		saves, err = t.NZBsKnown(ctx)
	}
	return saves, !saves, err
}

// choose is the season whose turn it is, and what it may do: get a release, be
// searched, or neither. One with a lead that is over comes first, then those whose
// time has come, then those in line for a lead, then in turn one that a feed hinted
// at (mayHint), or a title that is kept by itself (aTitle), and one in line for a
// search, what people want before what only lists want. With nothing else to do it is a
// film or show whose copies a feed may have something better for (aCopy). Without one
// next is when to ask again.
//
// While titles are to be let go that have left their lists (Departures) the shows and
// titles that only lists want are passed over, for they can be among them. The turn of
// the jobs sees to those titles, and has the seasons asked again. So is a show that an
// import has just kept, until its copies are looked up (importing): nothing but its import
// does anything for it, and nothing else waits for it.
func (t *Seasons) choose(ctx context.Context, now time.Time) (season *seasonKey, may string, next time.Time, err error) {
	s := t.Store
	t.sources = nil
	leaving, err := s.Departures(ctx)
	if err != nil {
		return nil, "", next, err
	}
	t.leaving = leaving
	t.importing, err = s.importing(ctx)
	if err != nil {
		return nil, "", next, err
	}
	taken, ended, err := s.leading(ctx, now, leaving)
	if err != nil || ended != nil {
		return ended, "", next, err
	}
	var at sql.NullInt64
	var first seasonKey
	due := `SELECT look_at,show_key,season FROM keep_seasons WHERE look_at IS NOT NULL`
	if leaving {
		due += ` AND ` + seasonRankSQL + `=0`
	}
	var others string // than the shows of an import
	var not []any
	if len(t.importing) > 0 {
		not = anys(slices.Sorted(maps.Keys(t.importing)))
		others = ` AND show_key NOT IN (` + marks(len(not)) + `)`
		due += others
	}
	if due, err = s.ranked(ctx, due); err != nil {
		return nil, "", next, err
	}
	err = s.db.QueryRowContext(ctx, due+` ORDER BY look_at,show_key,season LIMIT 1`, not...).Scan(&at, &first.show, &first.season)
	switch next = fromMS(at.Int64); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, "", next, err
	case !next.After(now):
		return &first, "", next, nil
	}
	if !t.adds && !t.nzbs {
		return nil, "", next, nil
	}
	var room time.Time // when an account has some again, zero for now
	hints := (t.feeds() != nil || t.One.found()) && (len(t.hints.due) > 0 || len(t.hints.tries) > 0)
	if hints || t.adds && t.nzbs {
		if room, err = s.noRoom(ctx, seasonMeans{takers: t.takers(), pauses: t.pauses(ctx)}, now); err != nil {
			return nil, "", next, err
		}
	}
	t.room = room
	if full := !room.IsZero(); full != t.full {
		t.full = full
		clear(t.line) // those that wanted a torrent may want an NZB now, and the other way round
	}
	places := func(ofLists bool) kinds {
		return kinds{t.adds && taken.free(false, ofLists), t.nzbs && taken.free(true, ofLists)}
	}
	if places(false).any() {
		var lists bool // the chosen one is of a show that only they want
		season, err := t.inLine(ctx, leadLineSQL, now, leaving, func(season seasonKey, ofLists bool) bool {
			has, wants := places(ofLists), kinds{true, true}
			if w, known := t.line[season]; known {
				wants = w
			}
			return has.torrents && wants.torrents || has.nzbs && wants.nzbs
		}, &lists)
		if t.places = places(lists); err != nil || season != nil {
			return season, SeasonWaitsLead, next, err
		}
	}
	if season, err = t.inLine(ctx, searchLineSQL, now, leaving, func(season seasonKey, _ bool) bool {
		a, seen := t.asks[season]
		open, at := t.canAsk(ctx, a, now)
		if !seen || open {
			return true
		}
		next = earliest(next, at)
		return false
	}, nil); err != nil {
		return nil, "", next, err
	}
	var tries, people bool // something for a title that misses its copy is being tried, and that a person wants
	if hints {
		// A hint can only put a season in line for a lead, or have a job try an add.
		// While there is no room it stays, and is taken once there is, whatever
		// makes it. NZBs need none, so with them it has its turn.
		var again time.Time
		if tries, people, again, err = t.tries(ctx, t.adds && room.IsZero(), now); err != nil {
			return nil, "", next, err
		}
		titles := func(ofList bool) bool {
			return (t.adds && room.IsZero() || t.titleNZBs) && !people && !(ofList && tries)
		}
		ofLists, err := t.ofLists(ctx, season, now)
		if err != nil {
			return nil, "", next, err
		}
		t.hints.joined(ofLists, now)
		hinted, at := t.hints.hinted(now, ofLists, t.importing, leaving, titles)
		if hinted == nil && season == nil && t.hints.ranksOld {
			t.hints.ranks = nil
			if ofLists, err = t.ofLists(ctx, season, now); err != nil {
				return nil, "", next, err
			}
			t.hints.joined(ofLists, now)
			hinted, at = t.hints.hinted(now, ofLists, t.importing, leaving, titles)
		}
		if at = earliest(at, again); !room.IsZero() && t.nzbs {
			at = earliest(at, room)
		} else if !room.IsZero() {
			hinted, at = nil, room
		}
		if hinted != nil && (season == nil || ofLists[season.show] && !ofLists[hinted.show] || ofLists[season.show] == ofLists[hinted.show] && !t.hints.turn) {
			t.hints.turn = true
			return hinted, mayHint, next, nil
		}
		next = earliest(next, at)
	}
	if season == nil {
		// A title with its copy has its turn once none that misses one waits for its own:
		// an add of one is being tried, or a season is in line though all leads are taken.
		// One that wants a torrent is not in line while every account is full.
		if leaving || tries || !t.adds && !t.titleNZBs {
			return nil, "", next, nil
		}
		season, at, err := t.copyHint(ctx, room, now)
		if season != nil {
			var line bool
			query, err := s.ranked(ctx, `SELECT EXISTS(`+leadLineSQL+others+`)`)
			if err == nil {
				err = s.db.QueryRowContext(ctx, query, not...).Scan(&line)
			}
			if err != nil || line {
				return nil, "", next, err
			}
		}
		return season, mayHint, earliest(next, at), err
	}
	t.hints.turn = false
	return season, SeasonWaitsSearch, next, nil
}

// seasonRankSQL is the rank of a season's show (rankSQL): 1 if only lists want it.
// It is 0 for one that nobody wants, whose seasons have only to be told. Of a show that an
// import brought it is 0 for the season that misses an episode from after that: such a season is
// looked for as a whole, with one search. newest_at alone does not say so, for an episode without
// a date is there as of when the show brought it.
var seasonRankSQL = rankButSQL(`(SELECT s.id FROM keep_titles s WHERE s.scope='show' AND s.slot='`+AutoSlot+`' AND s.title_key=keep_seasons.show_key)`,
	`EXISTS(SELECT 1 FROM keep_members m WHERE m.show_id=w.keep_id AND m.season=keep_seasons.season AND m.airs_at<=keep_seasons.newest_at AND `+afterImportSQL("w")+`)`)

// The two lines, each of its own index.
var (
	leadLineSQL   = `SELECT newest_at,show_key,season,` + seasonRankSQL + ` FROM keep_seasons WHERE waits='` + SeasonWaitsLead + `'`
	searchLineSQL = `SELECT newest_at,show_key,season,` + seasonRankSQL + ` FROM keep_seasons WHERE waits='` + SeasonWaitsSearch + `'`
)

// inLine is the first of the seasons that wait for their turn to get a release,
// or to be searched: those of shows that people want come before those only lists
// want, then those with an episode that came out not long ago, then one season of
// each show in turn, the newest first. They have no time of their own. people leaves
// out the shows only lists want, and open those it is false for. lists, when set, is
// told whether the chosen one is of such a show.
func (t *Seasons) inLine(ctx context.Context, lineSQL string, now time.Time, people bool, open func(season seasonKey, ofLists bool) bool, lists *bool) (*seasonKey, error) {
	type turn struct {
		seasonKey
		newest time.Time
		rank   int
	}
	lineSQL, err := t.Store.ranked(ctx, lineSQL)
	if err != nil {
		return nil, err
	}
	var line []turn
	if err := t.Store.each(ctx, lineSQL, func(rows *sql.Rows) error {
		var w turn
		var newest int64
		err := rows.Scan(&newest, &w.show, &w.season, &w.rank)
		w.newest = fromMS(newest)
		if (w.rank == 0 || !people) && !t.importing[w.show] {
			line = append(line, w)
		}
		return err
	}); err != nil {
		return nil, err
	}
	// It can read too, so not while the rows are open.
	line = slices.DeleteFunc(line, func(w turn) bool { return !open(w.seasonKey, w.rank > 0) })
	if len(line) == 0 {
		return nil, nil
	}
	old := func(w turn) int { return store.BoolInt(now.Sub(w.newest) >= freshFor) }
	first := slices.MinFunc(line, func(a, b turn) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(old(a), old(b)), cmp.Compare(t.served[a.show], t.served[b.show]), b.newest.Compare(a.newest),
			cmp.Compare(b.season, a.season), cmp.Compare(a.show, b.show))
	})
	if lists != nil {
		*lists = first.rank > 0
	}
	return &first.seasonKey, nil
}

// leadPlaces is how many leads wait to be taken by an account (seasonLeads), how many are
// at work on NZBs (nzbLeads), and how many of either are of shows that only lists want.
type leadPlaces struct{ torrents, listTorrents, nzbs, listNZBs int }

// free reports whether there is a place for one more.
func (p leadPlaces) free(nzb, ofLists bool) bool {
	if nzb {
		return p.nzbs < nzbLeads && (!ofLists || p.listNZBs < nzbListLeads)
	}
	return p.torrents < seasonLeads && (!ofLists || p.listTorrents < seasonListLeads)
}

// leading is which places are taken, and a season that has a lead that is over.
// One that was put off is not, before its time. A lead that cannot be read counts
// as both: the look at its season says why, and puts it off. While leaving none is
// told of a show that only lists want.
func (s *Store) leading(ctx context.Context, now time.Time, leaving bool) (taken leadPlaces, ended *seasonKey, err error) {
	type season struct {
		seasonKey
		leads []seasonLead
		off   bool // it is not its time
		rank  int
	}
	query, err := s.ranked(ctx, `SELECT show_key,season,leads,COALESCE(look_at,0),waits,`+seasonRankSQL+` FROM keep_seasons WHERE leads<>'' ORDER BY show_key,season`)
	if err != nil {
		return taken, nil, err
	}
	var of []season
	if err := s.each(ctx, query, func(rows *sql.Rows) error {
		var st season
		var raw, waits string
		var look int64
		err := rows.Scan(&st.show, &st.season, &raw, &look, &waits, &st.rank)
		st.leads, st.off = listOf[seasonLead](raw), waits == SeasonWaitsRetry && look > ms(now) || leaving && st.rank > 0
		of = append(of, st)
		return err
	}); err != nil {
		return taken, nil, err
	}
	for _, st := range of {
		for _, l := range st.leads {
			on, waits, err := s.leadAtWork(ctx, l)
			if nzb := isNZB(l.Content); nzb && (on || err != nil) {
				taken.nzbs, taken.listNZBs = taken.nzbs+1, taken.listNZBs+st.rank
			} else if !nzb && (waits || err != nil) {
				taken.torrents, taken.listTorrents = taken.torrents+1, taken.listTorrents+st.rank
			}
			if (!on || err != nil) && !st.off && ended == nil {
				ended = &st.seasonKey
			}
		}
	}
	return taken, ended, nil
}

func (t *Seasons) takers() []string { return takersOf(t.Takers) }

func takersOf(takers func() []string) []string {
	if takers == nil {
		return nil
	}
	return takers()
}

func (t *Seasons) pauses(ctx context.Context) map[string]time.Time {
	if t.Pauses == nil || !t.adds {
		return nil
	}
	return t.Pauses(ctx)
}

func (t *Seasons) means(ctx context.Context) seasonMeans {
	can := seasonMeans{adds: t.adds, nzbs: t.nzbs, takers: t.takers(), pauses: t.pauses(ctx)}
	if can.nobody = t.Takers != nil && len(can.takers) == 0; !t.unread.IsZero() {
		can.unread = t.unread.Add(UnreadHolds)
	}
	if t.nzbs {
		if t.Indexers != nil {
			can.indexers = t.Indexers(ctx, true) // as any season's job is (Job.Unattended)
		}
		can.heard, can.since = t.heard, t.since
	}
	return can
}

// look looks at a season and does what comes next: a lead or a search only when
// it is the season's turn (may). For a hint it only puts the season in line for a
// lead, if there is a release now, and leaves it as it is otherwise. done says that
// it is written, or that the season is not as it was any more and is looked at
// again; a look that is cut off before leaves the season as it was.
func (t *Seasons) look(ctx context.Context, season seasonKey, may string) (done bool, err error) {
	s := t.Store
	can := t.means(ctx)
	st, f, show, err := s.lookAtSeason(ctx, season, can)
	for source, until := range st.heard {
		// Of one that Indexers knows of the word is not kept: it can have other limits soon.
		if !can.indexers[source].Until.After(f.now) {
			t.heard = laterOf(t.heard, map[string]time.Time{source: until})
		}
	}
	if f.busy = (kinds{true, true}); may == SeasonWaitsLead {
		f.busy = kinds{!t.places.torrents, !t.places.nzbs}
	}
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(err, ErrNotFound):
		delete(t.hints.due, season)
		delete(t.asks, season)
		delete(t.line, season)
		return true, nil // its row went meanwhile
	case err != nil && may == mayHint:
		return true, err // the hint stays (Next)
	case err != nil:
		later := t.putOff(ctx, season)
		return later == nil, errors.Join(err, later)
	}
	// failed is told of beside what is written, unless the season changed.
	write := func(at time.Time, waits string, failed error) (bool, error) {
		st.lookAt, st.waits = at, waits
		same := false
		err := s.WithLeaderTx(ctx, func(tx *sql.Tx) (err error) {
			same, err = s.WithTx(tx).writeSeason(ctx, st)
			return err
		})
		if err == nil && !same {
			failed = nil
		}
		return err == nil, errors.Join(failed, err)
	}
	step, asked, unread := t.withFed(ctx, st, show, &f, nextStep(f))
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	// Only one that waits is in line: a lead that cannot be started is tried again.
	if delete(t.line, season); step.do == stepLead && step.line.any() {
		if t.line == nil {
			t.line = map[seasonKey]kinds{}
		}
		t.line[season] = step.line
	}
	if may == mayHint {
		if !asked {
			// While there is no room (choose), or the season rests or is left to a
			// person, the hint stays. Else it is for nothing.
			switch delete(t.hints.due, season); {
			case f.paused.After(f.now) && !f.nzbs:
				t.hints.due[season] = f.now
			case len(st.leads) == 0 && step.do == stepWait && step.at.After(f.now):
				t.hints.due[season] = step.at
			}
		} else if unread != nil {
			t.hints.hint(season, f.now.Add(seasonRetry)) // the rows were not read
		} else if f.paused.After(f.now) {
			t.hints.hint(season, f.paused) // some of them may have to wait for the accounts
		} else if f.nzbs && f.unread.After(f.now) {
			t.hints.hint(season, f.unread)
		} else if step.do == stepWait && step.waits == SeasonWaitsIndexer {
			t.hints.hint(season, step.at)
		}
		if step.do == stepLead {
			return write(step.at, SeasonWaitsLead, unread)
		}
		return true, unread
	}
	if step.do == stepSearch {
		unread = errors.Join(unread, t.finds(ctx, &f))
		step = nextStep(f)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if step.do == stepSearch {
		ask := t.asksFor(season, f, step.keeps)
		if open, _ := t.canAsk(ctx, ask, f.now); !open && may == SeasonWaitsSearch {
			return true, unread // it stays in line, and the next turn knows until when
		}
	}
	if may != "" && step.waits == may {
		if t.served == nil {
			t.served = map[core.RatingKey]int{}
		}
		t.turns++
		t.served[season.show] = t.turns
	}
	switch step.do {
	case stepBind:
		if st.over {
			// First what the leads that are over said: the reading takes long, and
			// what comes of it counts only if nothing changed meanwhile.
			return write(f.now, "", nil)
		}
		got, failed := t.Bind(ctx, show.id, SeasonSeen{st.season, st.marks}, step.content, step.keeps)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		now, gone, err := s.stillMissing(ctx, f, step.keeps)
		if err != nil {
			return false, errors.Join(failed, err)
		}
		st.noteRead(step.content, step.keeps, f.missing, got, failed != nil, gone, now)
		return write(now, "", failed)
	case stepLead:
		if step.line.any() {
			return write(step.at, SeasonWaitsLead, nil)
		}
		switch err := s.startLead(ctx, show.id, st, step); {
		case errors.Is(err, ErrStale):
			return write(f.now.Add(seasonAgain), "", nil)
		case errors.Is(err, ErrInvalidJob):
			st.send(step.content).Refused = true // no job can be made of it
			return write(f.now, "", err)
		default:
			return err == nil, err
		}
	case stepSearch:
		if may != SeasonWaitsSearch {
			return write(time.Time{}, SeasonWaitsSearch, nil)
		}
		return t.search(ctx, st, f, step.keeps, write)
	}
	return write(step.at, step.waits, unread)
}

// finds asks for each episode that a search is due for whether one can be made.
// One that cannot be read now is passed over.
func (t *Seasons) finds(ctx context.Context, f *seasonFacts) (unread error) {
	for i := range f.missing {
		e := &f.missing[i]
		if at, ok := e.wait.Next(); e.pinned || e.unserved || !ok || at.After(f.now) {
			continue
		}
		if _, known := t.Store.seasonSources(e.KeepAsker); !known {
			e.find = findsLater // until it is moved, or a person chooses another one
			continue
		}
		switch ok, err := t.Searchable(ctx, e.TitleKey); {
		case err != nil:
			e.find, unread = findsLater, err
		case !ok:
			e.find = findsNot
		}
	}
	return unread
}

// search searches the season for keeps. A search that was made has the season
// looked at anew itself (finishSeason).
func (t *Seasons) search(ctx context.Context, st seasonState, f seasonFacts, keeps []int64, write func(time.Time, string, error) (bool, error)) (bool, error) {
	var missing []MissingEpisode
	for _, e := range f.missing {
		if slices.Contains(keeps, e.KeepID) {
			missing = append(missing, MissingEpisode{Keep: e.KeepID, Key: e.TitleKey, Out: e.wait.Out, Kept: e.wait.Kept})
		}
	}
	asked, _ := t.sourcesFor(ctx, t.asks[st.seasonKey].versions)
	found, failed := t.Search(ctx, st.show, st.season, st.marks, missing)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	now, err := t.Store.DatabaseTime(ctx)
	switch {
	case err != nil:
		return false, errors.Join(failed, err)
	case errors.Is(failed, ErrStale), errors.Is(failed, ErrNotFound): // changed since, or nobody is kept there
		return write(now.Add(seasonAgain), "", nil)
	case failed != nil:
		return write(now.Add(seasonRetry), SeasonWaitsRetry, failed)
	case found.Started:
		t.searched(st.seasonKey, found.HeldBack, sourceIDs(asked))
		return true, nil // one that could ask nobody waits by itself (unaskedUntil)
	}
	// It was not its time: somebody searched it meanwhile.
	at := now.Add(seasonAgain)
	if found.NotBefore.After(at) {
		at = found.NotBefore
	}
	return write(at, SeasonWaitsDue, nil)
}

// putOff has a season looked at later that could not be looked at.
func (t *Seasons) putOff(ctx context.Context, season seasonKey) error {
	return t.Store.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		s := t.Store.WithTx(tx)
		now, err := s.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		_, err = s.setSeasons(ctx, SeasonWaitsRetry, `look_at=?`, `show_key=? AND season=?`, ms(now.Add(seasonRetry)), season.show, season.season)
		return err
	})
}

// stillMissing are those of keeps that may not be bound any more as the look saw
// them, or were bound since, and the time now.
func (s *Store) stillMissing(ctx context.Context, f seasonFacts, keeps []int64) (now time.Time, gone []int64, err error) {
	if now, err = s.DatabaseTime(ctx); err != nil {
		return now, nil, err
	}
	vacant, err := s.Vacancies(ctx, keeps)
	for _, e := range f.missing {
		if slices.Contains(keeps, e.KeepID) && vacant[e.KeepID] != e.Vacancy {
			gone = append(gone, e.KeepID)
		}
	}
	return now, gone, err
}

// startLead makes the job of a lead and writes it down with its season, in one
// transaction. The season wants another look at once: others may miss episodes
// that this release is not for. ErrStale: the season, or the episode, is not as the
// look saw it, and nothing was done.
func (s *Store) startLead(ctx context.Context, show int64, st seasonState, step seasonMove) error {
	err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		in := s.WithTx(tx)
		at, err := in.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		step.pick.No = st.noes(step.content, at)
		j, err := in.startSeasonJob(ctx, tx, show, step.episode, step.pick)
		if err != nil {
			return err
		}
		st.leads = append(slices.Clone(st.leads), seasonLead{Job: j.ID, Content: step.content, Version: step.version, Keeps: step.keeps})
		st.lookAt, st.waits = at, ""
		if same, err := in.writeSeason(ctx, st); err != nil || !same {
			return cmp.Or(err, ErrStale)
		}
		return in.record(ctx, at, HistoryEvent{Title: st.show, Event: EventSeasonLead, Service: step.pick.Protocol, Name: step.pick.Name, Size: step.pick.Size, Detail: HistoryDetail{Season: st.season}})
	})
	if err == nil {
		s.wake(ctx)
	}
	return err
}

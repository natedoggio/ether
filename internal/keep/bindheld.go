package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// Vacancy is a kept film or episode a copy may be bound to that nobody added for
// it, as it was read.
type Vacancy struct {
	KeepID         int64
	TitleKey       core.RatingKey
	core.KeepAsker // the version
	About          Story
	KeepRevision   int64
	revision       int64 // the binding's
}

// vacantSQL is the one rule for that, on keep_bindings b: it misses a copy, no job is at work on it and none of its adds is open, no pick waits or has
// failed, and it was not renumbered, as far as was looked at.
const vacantSQL = missesSQL + steadySQL + ` AND NOT ` + openWorkSQL

// steadySQL and openWorkSQL are what of it counts for a title with a copy as well: the
// first is up to a person, the other passes by itself.
const (
	steadySQL = ` AND NOT ` + unsettledSQL + `
 AND NOT EXISTS(SELECT 1 FROM keep_jobs j WHERE j.keep_id=b.keep_id AND j.title_key=b.title_key
  AND j.status='failed' AND j.reason='` + ReasonPicked + `' AND j.binding_revision=b.revision AND j.id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=b.keep_id AND title_key=b.title_key))`
	openWorkSQL = `(EXISTS(SELECT 1 FROM keep_jobs j WHERE j.keep_id=b.keep_id AND j.title_key=b.title_key AND j.status IN ('queued','running','waiting'))
 OR EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.keep_id=b.keep_id))`
)

// Vacancies are those of the keeps that a copy may be bound to.
func (s *Store) Vacancies(ctx context.Context, keeps []int64) (map[int64]Vacancy, error) {
	out := map[int64]Vacancy{}
	if ok, err := s.applied(ctx, "keep", everHeldStep, renumberStep, lossStep); err != nil || !ok {
		return out, err
	}
	return out, inChunks(keeps, func(in string, args []any) error {
		return s.each(ctx, `SELECT k.id,k.title_key,k.slot,k.profile,b.story,k.revision,b.revision FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key
 WHERE k.scope='title' AND k.has_version=1 AND k.id`+in+` AND `+vacantSQL, func(rows *sql.Rows) error {
			var v Vacancy
			var slot, profile, story string
			err := rows.Scan(&v.KeepID, &v.TitleKey, &slot, &profile, &story, &v.KeepRevision, &v.revision)
			v.KeepAsker, v.About = core.KeepAskerFor(slot, profile), parseStory(story, "")
			out[v.KeepID] = v
			return err
		}, args...)
	})
}

// Fill is a file of a torrent Keep holds for a vacancy, proven as for any other
// binding: Binding has the file, its proof, the episode's release ID and what bound it, Route
// the item it was read from.
type Fill struct {
	Vacancy
	// Over is the copy that it takes the place of, nil for a title that misses one. It is
	// the better one by Binding.Better, and has all to pass that an upgrade has.
	Over    *HeldCopy
	Binding Binding
	Route   Route
	// Allowed says whether the title's own rules, its blocks and its pin, still
	// take the torrent, and whether it is still better than Over; nil for yes. It is
	// asked under the locks.
	Allowed func() bool
}

// Filled is what match.Sources.BindEpisodes says of an episode.
type Filled string

const (
	FilledBound   Filled = "bound"
	FilledAbsent  Filled = "absent"  // every item was read, and none has a file for it
	FilledUnclear Filled = "unclear" // nobody can tell now: an item, a record or a fact could not be read
	FilledSkipped Filled = "skipped" // it may not have the torrent, or nothing may be bound to it (now)
	FilledWaits   Filled = "waits"   // it may be better than the title's copy, which cannot be replaced now (RefusedNow)
	FilledByJob   Filled = "by-job"  // it may have the torrent, and its own job, which waits, is to take it (MissingCopy.Job)
	FilledUseless Filled = "useless" // the torrent is dead, has one episode only, or numbers the show as it was before: for nobody, and for good
)

// SeasonSeen is a season of a show as a look saw it: what was decided by it holds
// only while its marks (keep_seasons) are the same. The zero value asks nothing.
type SeasonSeen struct {
	Season int
	Marks  int64
}

// BindMost is how many titles are bound at once.
const BindMost = 64

// BindHeld binds titles of a show to files of the torrent content, which another
// title has bound already, and returns the keeps it bound: in one transaction, with one question to
// the show and one word to whoever listens. A title that is not as its vacancy
// says any more, that is not wanted or not allowed, or that the show does nothing
// for by itself (filledBy), is left out. ErrStale: the torrent is not held as it
// was read, or the season not as it was seen. check is asked before anything is written.
// A title with a copy (Fill.Over) is told of as an upgrade's is (noteReplaced).
func (s *Store) BindHeld(ctx context.Context, show int64, seen SeasonSeen, content string, fills []Fill, check func() error) (bound []int64, err error) {
	return s.bindAll(ctx, show, seen, []HeldFills{{content, fills}}, check)
}

// HeldFills are fills with files of the torrent Content.
type HeldFills struct {
	Content string
	Fills   []Fill
}

// BindVersions does it for versions of one title, each with a torrent that another one of them is
// bound to: all at once, so that two can have each other's.
func (s *Store) BindVersions(ctx context.Context, of []HeldFills, check func() error) (bound []int64, err error) {
	return s.bindAll(ctx, 0, SeasonSeen{}, of, check)
}

func (s *Store) bindAll(ctx context.Context, show int64, seen SeasonSeen, of []HeldFills, check func() error) (bound []int64, err error) {
	var torrents []*boundTo
	n := 0
	for _, f := range of {
		torrents = append(torrents, &boundTo{hold: Hold{Protocol: core.ProtocolTorrent, ContentKey: f.Content}, fills: f.Fills})
		n += len(f.Fills)
	}
	if n > BindMost {
		return nil, errTooMany
	}
	err = s.WithLeaderTx(ctx, func(tx *sql.Tx) (err error) {
		bound, err = s.WithTx(tx).bindPage(ctx, show, seen, torrents, check)
		return err
	})
	if err != nil {
		return nil, err
	}
	return bound, nil
}

var errTooMany = fmt.Errorf("keep: more than %d titles to bind at once", BindMost)

// boundTo is a torrent, or the file of an NZB, that titles are to be bound to. With routes it was
// found there, and Keep may not hold it yet: it does from then on, and nobody else can make its hold
// meanwhile.
type boundTo struct {
	hold   Hold
	routes []Route
	fills  []Fill
	called string // what blocks may name it by
}

// mayBind is whether a title may have the copy in h: by its own rules, and by what persons
// refuse it. Who gives a title something for a copy, before that is bound, asks this too
// (ImportBinding), so that what was decided and what is bound cannot differ.
func (s *Store) mayBind(ctx context.Context, h Hold, page []Fill) (func(Fill) bool, error) {
	var titles []core.RatingKey
	for _, f := range page {
		titles = append(titles, f.TitleKey)
	}
	refusals, err := s.Refusals(ctx, titles...)
	return func(f Fill) bool {
		b := f.Binding
		b.KeepID, b.TitleKey, b.HoldID = f.KeepID, f.TitleKey, h.ID
		return (f.Allowed == nil || f.Allowed()) && !refusals.Covers(f.KeepID, f.TitleKey, b.release(h), b.ChosenAt) && !refusals.stays(b)
	}, err
}

// bindPage locks the show, so that no edit and no stop of it comes in between,
// and then as Publish does. No title of the page has a job to lock: one that got
// one since is no vacancy, and none can come while the titles are locked. With
// routes it is errBindsNobody if there
// is nothing to bind, and the caller's transaction must not be committed. Without a show
// the page is a film that is kept by itself, or versions of one title (versionbeside.go). All is
// asked of every torrent before a title leaves the one that it has.
func (s *Store) bindPage(ctx context.Context, show int64, seen SeasonSeen, of []*boundTo, check func() error) ([]int64, error) {
	var ids []int64
	var contents []string
	found := false // on an account
	of = slices.DeleteFunc(slices.Clone(of), func(w *boundTo) bool { return len(w.fills) == 0 })
	slices.SortFunc(of, func(a, b *boundTo) int { return cmp.Compare(a.hold.ContentKey, b.hold.ContentKey) })
	for _, w := range of {
		w.fills = slices.Clone(w.fills)
		slices.SortFunc(w.fills, func(a, b Fill) int { return cmp.Compare(a.KeepID, b.KeepID) })
		for _, f := range w.fills {
			ids = append(ids, f.KeepID)
		}
		contents, found = append(contents, w.hold.ContentKey), found || len(w.routes) > 0
	}
	if slices.Sort(ids); len(ids) == 0 {
		return nil, nil
	}
	var sh showRow
	if show != 0 {
		var err error
		if sh, err = s.lockShow(ctx, `id=?`, show); errors.Is(err, ErrNotFound) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
	rowsOf := ids
	if show == 0 { // the first rows of versions have the reasons of all
		first, err := s.firstRows(ctx, ids)
		if err != nil {
			return nil, err
		}
		rowsOf = append(first, ids...)
	}
	if err := s.lockKeeps(ctx, rowsOf); err != nil {
		return nil, err
	}
	// What those had that lost their copy, or get a better one, with the rest of their
	// titles (lockChoices).
	rows, err := s.lockStories(ctx, ids...)
	if err != nil {
		return nil, err
	}
	former := choicesOf(rows)
	for _, w := range of {
		w.called = w.hold.Name
		if len(w.routes) == 0 {
			if w.hold, err = s.holdOf(ctx, w.hold); errors.Is(err, ErrNotFound) {
				return nil, ErrStale
			} else if err != nil {
				return nil, err
			}
		}
	}
	for _, w := range of {
		var files []Binding
		for _, f := range w.fills {
			if f.Binding.proof == nil {
				return nil, ErrStale
			}
			files = append(files, f.Binding)
		}
		if live, _, err := s.lockLive(ctx, w.hold, files...); err != nil || !live {
			return nil, cmp.Or(err, ErrStale)
		}
	}
	for _, w := range of {
		if len(w.routes) == 0 {
			continue
		}
		// The content after its descriptor, and before any hold, as Publish does.
		if err := s.tx(ctx, func(tx *sql.Tx) error {
			return s.lockContentKey(ctx, tx, w.hold.protocol(), w.hold.ContentKey)
		}); err != nil {
			return nil, err
		}
		if there, err := s.holdOf(ctx, w.hold); err == nil {
			if w.hold.ID = there.ID; there.Name != "" {
				w.called = there.Name
				w.hold.Name = "" // it keeps the one it has, by which it was chosen
			}
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	var left, holds []int64
	for _, id := range ids {
		if had := former[id].hold; had != 0 {
			left = append(left, had)
		}
	}
	slices.Sort(left)
	left = slices.Compact(left)
	holds = slices.Clone(left)
	for _, w := range of {
		holds = append(holds, w.hold.ID)
	}
	if err := s.lockHolds(ctx, holds...); err != nil {
		return nil, err
	}
	if err := s.lockHoldRoutes(ctx, holds...); err != nil {
		return nil, err
	}
	if err := s.lockLosses(ctx, contents, ids...); err != nil { // before the season's row (locks.go)
		return nil, err
	}
	if seen.Season != 0 {
		if same, err := s.sameSeason(ctx, seasonKey{sh.key, seen.Season}, seen.Marks); err != nil || !same {
			return nil, cmp.Or(err, ErrStale)
		}
	}
	// Whatever could be waited for is locked: what is asked now stays so.
	its := ids
	if show != 0 {
		if its, err = s.showFills(ctx, sh, ids, false); err != nil {
			return nil, err
		}
	}
	vacant, err := s.Vacancies(ctx, ids)
	if err != nil {
		return nil, err
	}
	not, err := s.unwanted(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, w := range of {
		over, err := s.replacedBy(ctx, w.hold.ContentKey, w.fills)
		if err != nil {
			return nil, err
		}
		is := w.hold
		if len(w.routes) > 0 {
			is.Name = w.called
		}
		may, err := s.mayBind(ctx, is, w.fills)
		if err != nil {
			return nil, err
		}
		w.fills = slices.DeleteFunc(w.fills, func(f Fill) bool {
			return f.Over == nil && vacant[f.KeepID] != f.Vacancy || f.Over != nil && !over[f.KeepID] || !slices.Contains(its, f.KeepID) || slices.Contains(not, f.KeepID) || !may(f)
		})
	}
	if of = slices.DeleteFunc(of, func(w *boundTo) bool { return len(w.fills) == 0 }); len(of) == 0 {
		return nil, nil
	}
	if err := check(); err != nil {
		return nil, err
	}
	for _, w := range of {
		if len(w.routes) > 0 {
			w.hold, err = s.found(ctx, w.hold, w.routes)
		} else {
			err = s.seenAgain(ctx, show, w.hold.ID, w.fills)
		}
		if err != nil {
			return nil, err
		}
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	ids = ids[:0]
	var events []HistoryEvent
	bound := map[int64][]int64{} // by the hold
	for _, w := range of {
		h := w.hold
		for _, f := range w.fills {
			b := f.Binding
			b.KeepID, b.TitleKey, b.HoldID, b.BoundBy, b.BoundAt = f.KeepID, f.TitleKey, h.ID, cmp.Or(f.Binding.BoundBy, BoundByMatch), s.now()
			b.KeepRevision, b.Revision = f.KeepRevision, f.revision
			if f.Over != nil {
				b.Beside = f.Over.revision
				if err := s.noteReplaced(ctx, b); err != nil {
					return nil, err
				}
			}
			if err := s.setChoice(ctx, b, former[f.KeepID]); errors.Is(err, ErrStale) && f.Over == nil {
				continue // the file was chosen for another episode
			} else if err != nil {
				return nil, err
			}
			s.touchKeep(f.KeepID)
			ids, bound[h.ID] = append(ids, f.KeepID), append(bound[h.ID], f.KeepID)
			tied := HistoryEvent{Title: f.TitleKey, Keep: f.KeepID, Event: EventTied, Detail: HistoryDetail{Reason: string(b.BoundBy)}, Name: h.Name, Size: h.Size, Account: f.Route.ProviderID}
			if f.Route.ProviderID == UsenetProvider {
				tied.Account, tied.Service = "", UsenetProtocol
			}
			events = append(events, tied)
		}
	}
	if len(ids) == 0 && found {
		return nil, errBindsNobody
	} else if len(ids) == 0 {
		return nil, nil
	}
	for _, w := range of {
		if len(w.routes) == 0 || w.hold.protocol() != core.ProtocolTorrent {
			continue
		}
		// Only now is there a title that the routes are followed for. The file of an NZB has
		// its date already, and nobody has seen it (NZBUnasked).
		if err := s.trackHold(ctx, w.hold.ID, at); err != nil {
			return nil, err
		}
		if len(left) == 0 {
			if err := s.sighted(ctx, Route{HoldID: w.hold.ID, Status: RoutePresent}); err != nil {
				return nil, err
			}
		}
	}
	told := []string{EvidenceShow(show)}
	if show == 0 {
		told = told[:0]
		for _, id := range ids {
			told = append(told, EvidenceKeep(id))
		}
	}
	if err := s.evidence(ctx, s.db, told...); err != nil {
		return nil, err
	}
	if len(left) > 0 { // as rebound
		now := slices.Sorted(maps.Keys(bound))
		for _, hold := range now {
			if err := s.allowAgain(ctx, hold, at, bound[hold]...); err != nil {
				return nil, err
			}
		}
		if err := s.changeLosses(ctx, lossChange{at: at, holds: now, where: `keep_id IN (` + marks(len(ids)) + `)`, args: anys(ids)}); err != nil {
			return nil, err
		}
		for _, id := range left {
			if bound[id] == nil {
				if err := s.removeUnused(ctx, id); err != nil {
					return nil, err
				}
			}
		}
	}
	// Their losses are one of the things that are warned of.
	if err := s.refreshNeeds(ctx, ` WHERE b.keep_id IN (`+marks(len(ids))+`)`, anys(ids)...); err != nil {
		return nil, err
	}
	return ids, s.record(ctx, at, events...)
}

// replacedBy are the titles of the page whose copy the torrent content may take the
// place of: it is as it was read, the title may have a better one, and did not let this
// one go before. The titles are locked.
func (s *Store) replacedBy(ctx context.Context, content string, page []Fill) (map[int64]bool, error) {
	was := map[int64]HeldCopy{}
	for _, f := range page {
		if f.Over != nil {
			was[f.KeepID] = *f.Over
		}
	}
	out := map[int64]bool{}
	if len(was) == 0 {
		return out, nil
	}
	is, err := s.HeldCopies(ctx, slices.Collect(maps.Keys(was)))
	if err != nil {
		return nil, err
	}
	for _, c := range is {
		if c != was[c.KeepID] || c.Content == content {
			continue
		}
		if no, err := s.refused(ctx, c); err != nil {
			return nil, err
		} else if no != "" {
			continue
		}
		left, err := s.Replaced(ctx, c.KeepID)
		if err != nil {
			return nil, err
		}
		out[c.KeepID] = !left[content]
	}
	return out, nil
}

// errBindsNobody is a copy that was found and that no title takes.
var errBindsNobody = errors.New("keep: no title takes what was found")

// holdOf is what Keep holds the content of w by, ErrNotFound if it does not yet.
func (s *Store) holdOf(ctx context.Context, w Hold) (Hold, error) {
	return scanHold(s.db.QueryRowContext(ctx, `SELECT `+holdColumns+` FROM keep_holds WHERE protocol=? AND content_key=?`, w.protocol(), w.ContentKey))
}

// found has Keep hold h: a torrent that is on these accounts and was added by somebody
// else, or an NZB with these files of it. Its descriptor, its content, and its hold with the
// routes, if there are any, are locked.
func (s *Store) found(ctx context.Context, h Hold, routes []Route) (Hold, error) {
	h, err := s.putHold(ctx, h, 0)
	if err != nil {
		return Hold{}, err
	}
	for _, r := range routes {
		r.HoldID, r.Origin, r.Status = h.ID, OriginMatched, RoutePresent
		if r.ProviderID == UsenetProvider {
			err = s.foundNZB(ctx, r)
		} else {
			err = s.putRoute(ctx, r, nil)
		}
		if err != nil {
			return Hold{}, err
		}
	}
	return h, nil
}

// seenAgain stores the readings the page goes by, each item once, on the route
// that names it: the provider it was read through can be another one of the same
// account. ErrStale if that is gone, or if no title is bound to the torrent any
// more: only that kept the item from being removed since it was read
// (ItemProtected). Of titles the show does not keep each is told of by itself,
// not all of the torrent's, which would have a Ready record read everything
// again.
func (s *Store) seenAgain(ctx context.Context, show, hold int64, page []Fill) error {
	type item struct{ account, id string }
	seen := map[item]bool{}
	told := []string{EvidenceShow(show)}
	by := showReason(show)
	others, err := s.readIDs(ctx, `SELECT keep_id FROM keep_bindings WHERE hold_id=? AND NOT EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=`+titleSQL("keep_bindings.keep_id")+` AND r.reason=? AND r.source=?)`, hold, by.Reason, by.Source)
	if err != nil {
		return err
	}
	for _, id := range others {
		told = append(told, EvidenceKeep(id))
	}
	for i, f := range page {
		r := f.Route
		on := item{r.AccountFP, r.ItemID}
		// Whose item it is stays as it was.
		err := s.db.QueryRowContext(ctx, `SELECT provider_id,origin FROM keep_routes WHERE hold_id=? AND account_fp=? AND item_id=? AND status<>?
 AND EXISTS(SELECT 1 FROM keep_bindings WHERE hold_id=?) ORDER BY CASE WHEN provider_id=? THEN 0 ELSE 1 END,provider_id LIMIT 1`, hold, r.AccountFP, r.ItemID, RouteGone, hold, r.ProviderID).Scan(&r.ProviderID, &r.Origin)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		page[i].Route.ProviderID = r.ProviderID
		if seen[on] {
			continue
		}
		seen[on] = true
		r.HoldID, r.Status = hold, RoutePresent
		if err := s.writeRoute(ctx, r, nil, told...); err != nil {
			return err
		}
	}
	return s.sighted(ctx, Route{HoldID: hold, Status: RoutePresent})
}

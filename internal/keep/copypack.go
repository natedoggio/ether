package keep

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// A torrent of several episodes that one title got can be better than what the others of
// its show have, too. Those that miss their copy have it from the season's look
// (stepBind). When there is nothing else to do the leader sees which torrents are new
// to Keep, and has the episodes with a copy compared with their own files of them
// (match.Sources.BetterEpisodes). That adds nothing to an account, so it goes by the
// show's Auto alone, and is not counted among the upgrades of a day.
//
// A torrent is new by the ID of its hold: that is told from those the term has seen,
// and nothing else is written down for it. A term begins with those of packsFrom, for
// what the last one did not come to. A torrent that Keep knew before, and that a title
// is bound to once more, is not new.

const (
	packsFrom = 72 * time.Hour
	// packPage is how many holds are read at once. The next ones are read when there is
	// nothing left to do for these, whatever came meanwhile.
	packPage = 200
	// packSettles is how old a hold is when it is read: one with a lower ID can be
	// committed after it.
	packSettles = time.Minute
	// packRetry is when a torrent is asked about again whose files could not be read,
	// until packGives after the first time. Then the next page of the show has its turn.
	// Episodes whose copy cannot be replaced yet (FilledWaits) hold up no other one: they
	// are asked about by themselves as often, for as long as a term looks back (packsFrom).
	packRetry = time.Hour
	packGives = 24 * time.Hour
	// packsWait is how many of all these there can be while others are read.
	packsWait = 1000
)

// packTurns are the torrents a term has seen: those with an ID up to high and from low
// on. low is 0 once the older ones do not count.
type packTurns struct {
	began     bool
	high, low int64
	due       []packTurn
}

// packTurn is one of them for one show, whose copies up to after were seen to. With
// only it is for these keeps, which wait from from on.
type packTurn struct {
	show          int64
	content, name string
	after         HeldCopy // in the order of inTitles
	since, next   time.Time
	only          []int64
	from          time.Time
}

// betterByPacks does one piece of that work: a page of holds, or of a show's episodes.
// next is when there is some again.
func (t *Seasons) betterByPacks(ctx context.Context, now time.Time) (did bool, next time.Time, err error) {
	if t.BindBetter == nil {
		return false, next, nil
	}
	if ok, err := t.Store.applied(ctx, "keep", upgradeStep); err != nil || !ok {
		return false, next, err
	}
	p := &t.packs
	importing, err := t.Store.showIDs(ctx, t.importing) // their turns come after that
	if err != nil {
		return false, next, err
	}
	at := slices.IndexFunc(p.due, func(d packTurn) bool { return !d.next.After(now) && !slices.Contains(importing, d.show) })
	if at < 0 && len(p.due) < packsWait {
		if did, next, err = p.read(ctx, t.Store, now); did || err != nil {
			return did, next, err
		}
	}
	if at < 0 {
		for _, d := range p.due {
			if !slices.Contains(importing, d.show) {
				next = earliest(next, d.next)
			}
		}
		return false, next, nil
	}
	if t.UpgradesKnown != nil {
		if known, err := t.UpgradesKnown(ctx); err != nil || !known {
			return false, now.Add(knownRetry), err
		}
	}
	d := &p.due[at]
	if d.since.IsZero() {
		d.since = now
	}
	d.next = now.Add(packRetry) // unless all is known
	keeps, last, err := t.Store.packCopies(ctx, *d, t.otherNumbers)
	unclear := err != nil
	var waits []int64
	var got map[int64]Filled
	if err == nil && len(keeps) > 0 {
		got, err = t.BindBetter(ctx, d.show, d.content, keeps)
		unclear = err != nil
		for _, id := range keeps {
			unclear = unclear || got[id] == FilledUnclear
			if got[id] == FilledWaits {
				waits = append(waits, id)
			}
		}
	}
	if ctx.Err() != nil {
		return false, next, ctx.Err()
	}
	var unjudged *UnjudgedError
	if errors.As(err, &unjudged) { // of a few, and the others were seen to
		unclear = slices.ContainsFunc(keeps, func(id int64) bool { return got[id] == FilledUnclear })
	}
	if errors.Is(err, ErrNotFound) { // the show is not kept any more
		p.due = slices.Delete(p.due, at, at+1)
		return true, next, nil
	}
	if unclear && now.Sub(d.since) < packGives {
		return true, next, err
	}
	was := *d
	if len(keeps) == BindMost && d.only == nil {
		d.after, d.since, d.next = last, time.Time{}, time.Time{}
	} else {
		p.due = slices.Delete(p.due, at, at+1)
	}
	if was.from.IsZero() {
		was.from = now
	}
	if len(waits) > 0 && now.Sub(was.from) < packsFrom {
		p.due = append(p.due, packTurn{show: was.show, content: was.content, name: was.name, only: waits, from: was.from, next: now.Add(packRetry)})
	}
	return true, next, err
}

// otherNumbers is OtherNumbers of a show; one that nobody can tell it of has them too.
func (t *Seasons) otherNumbers(ctx context.Context, show core.RatingKey) bool {
	if t.OtherNumbers == nil {
		return false
	}
	others, err := t.OtherNumbers(ctx, show)
	return others || err != nil
}

// packNewestSQL has the newest holds, and packHoldsSQL a page of the torrents after an
// ID, or before one.
const packNewestSQL = `SELECT id,created_at FROM keep_holds WHERE id>0 ORDER BY id DESC`

const packHoldsSQL = `SELECT id,content_key,name,created_at FROM keep_holds WHERE protocol='torrent' AND id`

// read reads one page of holds, the new ones first, and notes those that can have more
// than one episode for the shows that have them. It ends before the first of the new
// ones that is not old enough yet; next is when that is.
func (p *packTurns) read(ctx context.Context, s *Store, now time.Time) (did bool, next time.Time, err error) {
	settled := func(made int64) bool {
		age := now.Sub(fromMS(made))
		return age >= packSettles || age < -time.Hour // the clock went back
	}
	if !p.began {
		high, first := int64(0), true
		if err := s.each(ctx, packNewestSQL+limit(packPage), func(rows *sql.Rows) error {
			var id, made int64
			err := rows.Scan(&id, &made)
			if !settled(made) {
				high, first = id-1, false
			} else if first {
				high, first = id, false
			}
			return err
		}); err != nil {
			return false, next, err
		}
		*p = packTurns{began: true, high: high, low: high + 1}
	}
	type hold struct {
		id            int64
		content, name string
	}
	page := func(which string, from int64) (packs []hold, first, last int64, old bool, err error) {
		first, last = from, from
		n := 0
		young := false
		err = s.each(ctx, packHoldsSQL+which+limit(packPage), func(rows *sql.Rows) error {
			var h hold
			var made int64
			err := rows.Scan(&h.id, &h.content, &h.name, &made)
			if young = young || h.id > p.high && !settled(made); young {
				next = earliest(next, fromMS(made).Add(packSettles))
				return err
			}
			n++
			first, last = min(first, h.id), max(last, h.id)
			if old = now.Sub(fromMS(made)) >= packsFrom; !old && SeveralEpisodes(h.name) {
				packs = append(packs, h)
			}
			return err
		}, from)
		return packs, first, last, old || n < packPage, err
	}
	packs, _, high, _, err := page(`>? ORDER BY id`, p.high)
	if err != nil {
		return false, next, err
	}
	low := p.low
	if high == p.high {
		if low == 0 {
			return false, next, nil
		}
		var over bool
		if packs, low, _, over, err = page(`<? ORDER BY id DESC`, p.low); err != nil {
			return false, next, err
		}
		if over {
			low = 0
		}
	}
	ids, of := make([]int64, len(packs)), map[int64]hold{}
	for i, h := range packs {
		ids[i], of[h.id] = h.id, h
	}
	var due []packTurn
	if len(ids) > 0 {
		if err := s.each(ctx, packShowsSQL+` (`+marks(len(ids))+`) ORDER BY b.hold_id,r.source`, func(rows *sql.Rows) error {
			var id int64
			var source string
			err := rows.Scan(&id, &source)
			if show := ShowOf([]Reason{{ReasonMonitor, source}}); show != 0 {
				due = append(due, packTurn{show: show, content: of[id].content, name: of[id].name})
			}
			return err
		}, anys(ids)...); err != nil {
			return false, next, err
		}
	}
	p.high, p.low, p.due = high, low, append(p.due, due...)
	return true, next, nil
}

// packShowsSQL are the shows that keep a title with one of these holds. What a person
// picked for a title is for that alone (TorrentHold). CROSS JOIN has SQLite begin with
// the holds, which are few.
var packShowsSQL = `SELECT DISTINCT b.hold_id,r.source FROM keep_bindings b CROSS JOIN keep_reasons r WHERE r.keep_id=` + titleSQL("b.keep_id") + ` AND r.reason='monitor' AND b.bound_by<>'` + string(BoundByPick) + `' AND b.hold_id IN`

// packCopies are the next copies of the show's episodes, in all of their versions, that the
// torrent can have the episode of by the numbers in its name (mayHave), BindMost at most, in
// the order of inTitles, and the last of them.
func (s *Store) packCopies(ctx context.Context, d packTurn, others func(context.Context, core.RatingKey) bool) (keeps []int64, last HeldCopy, err error) {
	sh, err := s.readShow(ctx, d.show)
	if err != nil || !sh.policy.Auto || !sh.kept {
		return nil, last, err
	}
	all, err := s.heldCopies(ctx, showRowsSQL, showReason(d.show).Source)
	if err != nil {
		return nil, last, err
	}
	name, other := core.Release{Info: releaseparse.Parse(d.name)}, others(ctx, sh.key)
	all = slices.DeleteFunc(all, func(c HeldCopy) bool {
		return inTitles(c, d.after) <= 0 || d.only != nil && !slices.Contains(d.only, c.KeepID) || c.Content == d.content || !mayHave(name, c.TitleKey, other, true)
	})
	its, err := s.filledCopies(ctx, sh, all)
	if err != nil {
		return nil, last, err
	}
	all = slices.DeleteFunc(all, func(c HeldCopy) bool { return !its[c.KeepID] })
	slices.SortFunc(all, inTitles)
	for _, c := range all[:min(len(all), BindMost)] {
		keeps, last = append(keeps, c.KeepID), c
	}
	return keeps, last, nil
}

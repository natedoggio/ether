package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// lookAtSeason reads all that decides about a season, in one state of the
// database and without a request. The row comes as it is once the leads that are
// over are settled; writeSeason keeps that. A show that is not kept, that has left
// its lists, or that gets nothing by itself, misses nothing.
func (s *Store) lookAtSeason(ctx context.Context, season seasonKey, adds bool, takers []string) (st seasonState, f seasonFacts, show showRow, err error) {
	err = s.snapshot(ctx, func(in *Store) error {
		if st, err = in.readSeason(ctx, season); err != nil {
			return err
		}
		f = seasonFacts{adds: adds}
		if f.now, err = in.DatabaseTime(ctx); err != nil {
			return err
		}
		full, err := in.FullAccounts(ctx, takers, f.now)
		if err != nil {
			return err
		}
		f.paused = NoRoom(takers, full)
		if err := in.settleLeads(ctx, &st, f.now); err != nil {
			return err
		}
		f.leads, f.sends = st.leads, st.sends
		var id int64
		switch err := in.db.QueryRowContext(ctx, `SELECT id FROM keep_titles WHERE scope='show' AND slot=? AND title_key=?`, AutoSlot, season.show).Scan(&id); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if show, err = in.readShow(ctx, id); err != nil || !show.kept || show.left || show.anew || !show.policy.Auto {
			return err
		}
		if err := in.readMissing(ctx, &st, show, &f); err != nil {
			return err
		}
		f.rests, f.misses = st.rests, st.misses
		if len(f.missing) == 0 {
			return nil
		}
		st.newest = time.Time{}
		for _, e := range f.missing {
			if e.wait.Out.After(st.newest) {
				st.newest = e.wait.Out
			}
		}
		if err := in.readSearches(ctx, &st, &f); err != nil {
			return err
		}
		if f.held, f.holders, err = in.heldPacks(ctx, season, show); err != nil {
			return err
		}
		// What was read of one that is not held any more says nothing.
		st.reads = slices.DeleteFunc(st.reads, func(t seasonRead) bool { return !slices.Contains(f.held, t.Content) })
		if f.reads = st.reads; !adds {
			return nil
		}
		return in.readOffers(ctx, season, &f)
	})
	return st, f, show, err
}

// leadSQL is whether the season's job ? is still at work, or an add of it is
// open. A job that a person took over is the person's.
const leadSQL = `SELECT EXISTS(SELECT 1 FROM keep_jobs WHERE id=? AND kind='season' AND status IN ('queued','running','waiting')),EXISTS(SELECT 1 FROM keep_dispatches WHERE job_id=?)`

// leadAtWork reports whether a lead is not over yet.
func (s *Store) leadAtWork(ctx context.Context, l seasonLead) (bool, error) {
	var active, adding bool
	err := s.db.QueryRowContext(ctx, leadSQL, l.Job, l.Job).Scan(&active, &adding)
	return active || adding, err
}

// settleLeads is settle with the leads' jobs as they are now.
func (s *Store) settleLeads(ctx context.Context, st *seasonState, now time.Time) error {
	over := map[int64]*Job{}
	for _, l := range st.leads {
		if on, err := s.leadAtWork(ctx, l); err != nil {
			return err
		} else if on {
			continue
		}
		over[l.Job] = nil
		switch j, err := s.Job(ctx, l.Job); {
		case err == nil:
			over[l.Job] = &j
		case !errors.Is(err, ErrNotFound):
			return err
		}
	}
	st.settle(over, now)
	return nil
}

// readMissing reads the episodes of the season that the show misses and gets by
// itself: in its list and out, wanted, and free to be bound. It counts the leads
// by them (count).
func (s *Store) readMissing(ctx context.Context, st *seasonState, show showRow, f *seasonFacts) error {
	var held, all, missing []int64
	lacks := map[core.RatingKey]bool{} // some version of it has no copy
	defer func() {
		held = slices.DeleteFunc(held, func(key int64) bool { return lacks[core.RatingKey(key)] })
		st.count(slices.Compact(missing), slices.Compact(held), slices.Compact(all), f.now) // the versions of one follow each other
	}()
	by := showReason(show.id)
	var since int64 // the show is kept
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(created_at),0) FROM keep_reasons WHERE keep_id=?`, show.id).Scan(&since); err != nil {
		return err
	}
	kept := fromMS(since)
	type member struct {
		memberRow
		version string
		taken   int64 // when the show took it in
	}
	of := map[int64]member{}
	var ids []int64
	if err := s.each(ctx, `SELECT vu.id,vu.slot,r.created_at,CASE WHEN b.hold_id IS NULL OR `+anotherSQL+` THEN 0 ELSE 1 END,m.title_key,m.external_id,m.episode,m.airs_at,m.dated,m.out,CASE WHEN `+currentRenumbered+` THEN 1 ELSE 0 END`+ofRowsSQL+inRowsWhere+` AND m.season=? ORDER BY m.episode,m.title_key,vu.id`, func(rows *sql.Rows) error {
		var id int64
		var bound, dated, out, marked int
		m := member{memberRow: memberRow{season: st.season}}
		var slot string
		err := rows.Scan(&id, &slot, &m.taken, &bound, &m.key, &m.id, &m.episode, &m.airsAt, &dated, &out, &marked)
		m.dated, m.out, m.version = dated != 0, out != 0, keepVersion(slot)
		lacks[m.key] = lacks[m.key] || bound == 0 || marked != 0
		if all = append(all, int64(m.key)); bound != 0 {
			held = append(held, int64(m.key))
		} else if (Member{AirsAt: fromMS(m.airsAt), Out: m.out}).Aired(f.now) {
			of[id], ids = m, append(ids, id)
		}
		return err
	}, show.slot, by.Reason, by.Source, show.id, st.season); err != nil || len(ids) == 0 {
		return err
	}
	vacant, err := s.Vacancies(ctx, ids)
	if err != nil {
		return err
	}
	ids = slices.DeleteFunc(ids, func(id int64) bool {
		v, ok := vacant[id]
		return !ok || v.About.Other(of[id].about()) // that one is on its way to another key
	})
	if len(ids) == 0 {
		return nil
	}
	its, err := s.filledBy(ctx, show, ids)
	if err != nil {
		return err
	}
	not, err := s.unwanted(ctx, ids)
	if err != nil {
		return err
	}
	pins, err := s.strictPins(ctx, st.show)
	if err != nil {
		return err
	}
	off, err := s.putOff(ctx, ids, f.now)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !slices.Contains(its, id) || slices.Contains(not, id) {
			continue
		}
		m := of[id]
		// Without a date of its own it is out since a pass found it so, which kept
		// it then. One that the show began with was out before.
		out := fromMS(m.taken)
		if m.dated && !fromMS(m.airsAt).After(f.now) {
			out = fromMS(m.airsAt)
		} else if out.Before(kept.Add(showLookEvery)) {
			out = kept
		}
		has, known := s.seasonSources(vacant[id].Profile)
		f.missing = append(f.missing, missingEpisode{Vacancy: vacant[id], version: m.version, number: m.episode, wait: SeasonWait{Out: out, Kept: kept}, pinned: slices.Contains(pins, m.key), unserved: known && !has, off: off[id]})
		missing = append(missing, int64(m.key))
	}
	return nil
}

// putOff are those of keeps whose last season's job ended lately for a reason of
// their own (EndNothing), and until when they get no other.
func (s *Store) putOff(ctx context.Context, keeps []int64, now time.Time) (map[int64]time.Time, error) {
	off := map[int64]time.Time{}
	return off, inChunks(keeps, func(in string, args []any) error {
		return s.each(ctx, `SELECT keep_id,kind,status,reason,resume_release,updated_at FROM keep_jobs WHERE kind='season' AND updated_at>? AND keep_id`+in+` ORDER BY id`, func(rows *sql.Rows) error {
			var j Job
			var at int64
			err := rows.Scan(&j.KeepID, &j.Kind, &j.Status, &j.Reason, &j.ResumeRelease, &at)
			delete(off, j.KeepID)
			if what, _ := j.SeasonEnd(); what == EndNothing && (j.Status == JobFailed || j.Status == JobCancelled) && at <= ms(now) {
				off[j.KeepID] = fromMS(at).Add(HeldFor)
			}
			return err
		}, append([]any{ms(now.Add(-HeldFor))}, args...)...)
	})
}

// strictPins are the titles whose release a strict pin chooses.
func (s *Store) strictPins(ctx context.Context, show core.RatingKey) (keys []core.RatingKey, err error) {
	err = s.each(ctx, `SELECT p.rating_key FROM resolver_pins p JOIN keep_members m ON m.title_key=p.rating_key JOIN keep_titles k ON k.id=m.show_id AND k.title_key=? WHERE p.fallback=0`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		keys = append(keys, key)
		return err
	}, show)
	return keys, err
}

// readSearches adds what the searches of the season say of when its episodes are
// due, and until when it is a person's. An episode that lost its counts with its
// keep, because the show was stopped and kept again, was part of the season's
// last search all the same if it was out by then.
func (s *Store) readSearches(ctx context.Context, st *seasonState, f *seasonFacts) error {
	if ok, err := s.applied(ctx, "keep", seasonStep, seasonAutoStep); err != nil || !ok {
		return err
	}
	waits, err := s.SeasonWaits(ctx, st.show, st.season)
	if err != nil {
		return err
	}
	for i := range f.missing {
		e := &f.missing[i]
		w := waits[e.KeepID]
		w.Out, w.Kept = e.wait.Out, e.wait.Kept
		if w.Searches == 0 && !w.Out.After(st.searched) && w.Kept.After(st.searched) && !st.searched.IsZero() {
			w.Searches, w.Searched = 1, st.searched
		}
		if e.wait = w; w.Searched.After(st.searched) {
			st.searched = w.Searched
		}
	}
	q, err := s.seasonStarts(ctx, st.seasonKey)
	if err != nil {
		return err
	}
	f.free = q.free(f.now)
	if q.runs(f.now) && !q.automatic {
		f.person = fromMS(q.started).Add(seasonDeadline)
	} else if at := fromMS(q.forPerson); q.forPerson != 0 && !f.now.Before(at) {
		f.person = at.Add(listForPerson)
	}
	return nil
}

// maxHeld is how many of the show's torrents a season looks into.
const maxHeld = 30

// heldPacks are the torrents the show's episodes are bound to that can have
// others of the season, by their names, the newest maxHeld of them, the last one
// first, with the versions of those episodes. One that somebody picked for a title alone
// is not among them.
func (s *Store) heldPacks(ctx context.Context, season seasonKey, show showRow) (contents []string, holders map[string][]string, err error) {
	by := showReason(show.id)
	holders = map[string][]string{}
	err = s.each(ctx, heldPacksSQL, func(rows *sql.Rows) error {
		var content, name, slot string
		err := rows.Scan(&content, &name, &slot)
		if holders[content] == nil {
			if in := releaseparse.Parse(name).Seasons; len(contents) == maxHeld || !SeveralEpisodes(name) || len(in) > 0 && !slices.Contains(in, season.season) {
				return err
			}
			contents = append(contents, content)
		}
		holders[content] = append(holders[content], keepVersion(slot))
		return err
	}, by.Source, BoundByPick, core.ProtocolTorrent, RoutePresent)
	return contents, holders, err
}

var heldPacksSQL = `SELECT h.content_key,h.name,va.slot FROM (SELECT DISTINCT b.hold_id,vu.slot FROM keep_reasons r CROSS JOIN keep_titles vu CROSS JOIN keep_bindings b
 WHERE r.reason='monitor' AND r.source=? AND ` + rowsOn("r.keep_id") + ` AND b.keep_id=vu.id AND b.title_key=vu.title_key AND b.hold_id IS NOT NULL AND b.bound_by<>?) va CROSS JOIN keep_holds h
 WHERE h.id=va.hold_id AND h.protocol=? AND h.vault_key<>'' AND EXISTS(SELECT 1 FROM keep_routes WHERE hold_id=h.id AND status=?) ORDER BY h.id DESC,va.slot`

// lacks reports whether the pack's stored file list has files of the show's
// episodes, but none for episode n. One whose files nobody can tell by their
// names has none for anyone, which says nothing.
func (p *Pack) lacks(n int) bool {
	return p != nil && p.Contents == PackKnown && len(p.KeptEpisodes) > 0 && !slices.Contains(p.KeptEpisodes, n)
}

// readOffers gives each missing episode the releases of its list from the
// season's last search that can still be got (listFor). A list made for another
// state of its keep, or for another episode, is none.
func (s *Store) readOffers(ctx context.Context, season seasonKey, f *seasonFacts) error {
	if ok, err := s.applied(ctx, "keep", seasonStep); err != nil || !ok {
		return err
	}
	var raw string
	var listed int64
	switch err := s.db.QueryRowContext(ctx, `SELECT releases,listed_at FROM keep_season_searches WHERE show_key=? AND season=?`, season.show, season.season).Scan(&raw, &listed); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	age := f.now.Sub(fromMS(listed))
	fresh := age >= 0 && age < listFor
	if raw == "" {
		return nil
	}
	var found seasonReleases
	if json.Unmarshal([]byte(raw), &found) != nil {
		return nil // as good as none: the next search makes another
	}
	// What it says of a torrent counts for the same one of the feeds as well.
	f.private, f.onAccount = map[string]bool{}, map[string]bool{}
	for _, r := range found.Releases {
		if r.Protocol == UsenetProtocol {
			continue
		}
		f.private[r.Content] = f.private[r.Content] || r.Private
		f.onAccount[r.Content] = f.onAccount[r.Content] || fresh && r.Held == HeldYes
	}
	at, ids := map[int64]*missingEpisode{}, []int64{}
	for i := range f.missing {
		at[f.missing[i].KeepID], ids = &f.missing[i], append(ids, f.missing[i].KeepID)
	}
	offers := func(rows *sql.Rows) error {
		var id int64
		var ranked, choices string
		if err := rows.Scan(&id, &ranked, &choices); err != nil {
			return err
		}
		e := at[id]
		if e == nil {
			return nil
		}
		var list struct {
			seasonRanked
			RuledOut json.RawMessage `json:"ruledOut"` // nothing is got from it
		}
		var chosen []seasonChoice
		if json.Unmarshal([]byte(ranked), &list) != nil || json.Unmarshal([]byte(choices), &chosen) != nil || list.Keep != e.KeepRevision || list.Binding != e.revision || list.Profile != e.Profile || EpisodeOf(list.Episode).Other(e.About) {
			return nil
		}
		for _, c := range chosen {
			if c.Row < 0 || c.Row >= len(list.Eligible) || list.Eligible[c.Row].Row < 0 || list.Eligible[c.Row].Row >= len(found.Releases) {
				continue
			}
			row := list.Eligible[c.Row]
			r := found.Releases[row.Row]
			if r.Protocol == UsenetProtocol {
				continue // the season's turn adds torrents; an episode's own job takes NZBs
			}
			if r.Pack.lacks(e.number) {
				e.lack(r.Content)
				continue
			}
			if !fresh {
				continue
			}
			// No step is 0 any more: lists from before have it for what the profile does not order.
			o := seasonOffered{step: cmp.Or(row.Step, math.MinInt), pack: r.Pack != nil, onAccount: r.Held == HeldYes, pick: Pick{Version: 1, Source: r.Indexer, Release: row.Release,
				Content: r.Content, Target: c.Target, Name: r.Name, Size: r.Size, Private: r.Private, Episode: list.Episode, Language: r.Language}}
			if r.Raw != "" {
				o.pick.Name = r.Raw
			}
			e.offers = append(e.offers, o)
		}
		return nil
	}
	return inChunks(ids, func(in string, args []any) error {
		return s.each(ctx, `SELECT keep_id,ranked,choices FROM keep_season_candidates WHERE show_key=? AND season=? AND ranked<>'' AND keep_id`+in, offers, append([]any{season.show, season.season}, args...)...)
	})
}

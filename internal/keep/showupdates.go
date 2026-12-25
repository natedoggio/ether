package keep

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ShowUpdates has the catalogue learn what kept shows need it to know: their
// newest season once a day, and each season their policy wants that was never
// loaded. A pass (ReconcileShow) goes by what is stored and asks nobody, so
// without this a show that nobody opens would get no new episode.
//
// It is of one term of the leader, and used by one goroutine. When a show had its
// turn is known to that term alone: a new one goes round once more, which costs a
// request only where something is not fresh any more.
type ShowUpdates struct {
	Store *Store
	// Refresh makes a show and its newest season fresh, and says how long they are
	// (zero: no time makes them due). It is catalog.RefreshSchedule.
	Refresh func(ctx context.Context, show core.RatingKey) (next time.Time, err error)
	// Load loads those of the seasons that were never loaded, and says how many it
	// did, also beside an error. It is catalog.LoadSeasons.
	Load     func(ctx context.Context, show core.RatingKey, seasons []int) (loaded int, err error)
	Episodes ShowEpisodes
	// Compare has what is kept of a show compared at once. May be nil.
	Compare func(show core.RatingKey)

	begun bool
	rest  time.Time // before it no show has its turn
	shows map[int64]*showUpdate
}

const (
	// updateEvery is the least time between two refreshes of a show: it is looked
	// at once a day (showLookEvery), so it need not be fresher.
	updateEvery = 24 * time.Hour
	// updatePause is between two shows, so that a round, after a start above all,
	// is no burst of requests beside people who browse.
	updatePause = 5 * time.Second
	// updateMost is the longest a show may take. What was loaded by then stays.
	updateMost = time.Minute
	// A show whose provider fails waits updateRetry, then twice as long each time,
	// at most updateRetryMost. A change gives it a try at once, which ends no wait
	// but that one: the next is as long as if it had not been.
	updateRetry     = 10 * time.Minute
	updateRetryMost = 24 * time.Hour
)

// showUpdate is what a term knows of a kept show.
type showUpdate struct {
	id    int64
	key   core.RatingKey
	looks int64 // of the show when it had its turn: each change raises it
	at    time.Time
	fresh time.Time // before it no refresh is needed
	order core.EpisodeOrder
	fails int
}

// Next gives at most one show its turn. did says that one had it and that there
// may be more. Else wait is how long until the next one is due, zero for a change
// (OnChange). A provider that fails puts off its show and is no error.
func (u *ShowUpdates) Next(ctx context.Context) (did bool, wait time.Duration, err error) {
	s := u.Store
	if ok, err := s.applied(ctx, "keep", showReasonsStep, showPassStep); err != nil || !ok {
		return false, 0, err
	}
	kept, err := s.keptShows(ctx)
	if err != nil {
		return false, 0, err
	}
	if len(kept) == 0 {
		u.begun, u.shows = true, nil
		return false, 0, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, 0, err
	}
	before := u.shows
	u.shows = make(map[int64]*showUpdate, len(kept))
	for _, k := range kept {
		st := before[k.id]
		switch {
		case st == nil:
			one := k // not a pointer into kept, which would stay as long as this one
			st = &one
			if !u.begun {
				st.at = now // in the round, behind what changes from now on
			}
		case st.looks != k.looks:
			st.at = time.Time{} // also of one that is put off: this one try
		}
		st.looks = k.looks
		u.shows[k.id] = st
	}
	u.begun = true
	// The longest due comes first, of several that which was kept last.
	next := slices.MinFunc(kept, func(a, b showUpdate) int {
		return cmp.Or(u.shows[a.id].at.Compare(u.shows[b.id].at), cmp.Compare(b.id, a.id))
	})
	st := u.shows[next.id]
	at := st.at
	if u.rest.After(at) {
		at = u.rest
	}
	if at.After(now) {
		return false, max(at.Sub(now), time.Millisecond), nil
	}
	asked, failed, err := u.turn(ctx, st, now)
	if ctx.Err() != nil {
		return false, 0, ctx.Err()
	}
	if err != nil {
		return false, 0, err
	}
	if now, err = s.DatabaseTime(ctx); err != nil {
		return false, 0, err
	}
	if asked {
		u.rest = now.Add(updatePause)
	}
	if st.at = st.fresh; failed == nil {
		st.fails = 0
		return true, 0, nil
	}
	slog.Debug("keep: a kept show's episodes could not be asked for", "show", int64(st.key), "error", failed)
	st.at = now.Add(min(updateRetry<<min(st.fails, 10), updateRetryMost))
	st.fails++
	return true, 0, nil
}

// turn refreshes a show if it is time, or if its episodes are in another order
// than at its last turn, and loads what its policy wants of the seasons nobody
// ever opened: all of them while something is kept by another order's ids. If that can have changed anything the show is looked at. failed is
// what the catalogue could not do; asked reports whether it can have cost requests.
func (u *ShowUpdates) turn(ctx context.Context, st *showUpdate, now time.Time) (asked bool, failed, err error) {
	s := u.Store
	sh, err := s.readShow(ctx, st.id)
	if err != nil || sh.gone || !sh.kept {
		return false, nil, err
	}
	limited, cancel := context.WithTimeout(ctx, updateMost)
	defer cancel()
	read := func() (core.EpisodeList, error) {
		l, err := u.Episodes(limited, st.key)
		if errors.Is(err, core.ErrNotFound) {
			return core.EpisodeList{}, nil
		}
		return l, err
	}
	list, failed := read()
	if failed != nil {
		return false, failed, nil
	}
	fresh, changed := st.fresh, false
	if !now.Before(st.fresh) || list.Order != st.order {
		asked = true
		next, failed := u.Refresh(limited, st.key)
		if failed != nil {
			return true, failed, nil
		}
		changed, fresh = true, now.Add(updateEvery)
		if next.After(fresh) {
			fresh = next
		}
		if list, failed = read(); failed != nil {
			return true, failed, nil
		}
	}
	keeps, err := s.readShowKeeps(ctx, sh.id)
	if err != nil {
		return asked, nil, err
	}
	seasons := unloaded(sh.policy.Policy, list)
	by := list.Order.Normalized().Source
	if slices.ContainsFunc(keeps, func(k showKeep) bool { return k.foreign(by) }) {
		// Which episodes these are in the show's new order, all of it tells.
		seasons = nil
		for _, l := range list.Seasons {
			if !l.Whole && (l.Season > 0 || slices.ContainsFunc(keeps, func(k showKeep) bool { return k.foreign(by) && k.key.Season() == 0 })) {
				seasons = append(seasons, l.Season)
			}
		}
	}
	if len(seasons) > 0 {
		var loaded int
		loaded, failed = u.Load(limited, st.key, seasons)
		asked, changed = asked || loaded > 0 || failed != nil, changed || loaded > 0
	}
	if changed && ctx.Err() == nil {
		if err := s.LookAt(ctx, st.key); err != nil {
			return asked, nil, err
		}
		st.looks++ // as LookAt did: a change since then is one more
		// A mark goes with its reason, and only the comparison takes one off.
		if u.Compare != nil && slices.ContainsFunc(keeps, func(k showKeep) bool { return k.marked || k.foreign(by) }) {
			u.Compare(st.key)
		}
	}
	st.fresh, st.order = fresh, list.Order
	return asked, failed, nil
}

// unloaded are the seasons that are not known to be all there and that a policy
// can want one of the lacking episodes of. When one of those came out is not
// known: no later than the earliest known one after it (members).
func unloaded(p Policy, l core.EpisodeList) (seasons []int) {
	_, missing := members(l)
	for _, s := range l.Seasons {
		if wanted, _ := Monitored(p, missing[s.Season]); wanted && !s.Whole {
			seasons = append(seasons, s.Season)
		}
	}
	return seasons
}

// keptShows are the shows somebody keeps. Each has a time to be looked at.
func (s *Store) keptShows(ctx context.Context) (out []showUpdate, err error) {
	rows, err := s.db.QueryContext(ctx, keptShowsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k showUpdate
		if err := rows.Scan(&k.id, &k.key, &k.looks); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

const keptShowsSQL = `SELECT id,title_key,looks FROM keep_titles WHERE look_at IS NOT NULL AND EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=keep_titles.id)`

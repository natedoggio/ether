package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A download place for people. An account downloads a few torrents at a time. What nobody
// waits for, lists, upgrades nobody pressed for, the season loop and repairs, leaves one of
// them free, so that a title somebody presses for begins at once. On TorBox it leaves one of
// Keep's downloads of the hour as well (reserveKeepAdd), without which the place is no use.
//
// What cannot be known gives no place to what nobody waits for:
//
//	             how many there are          how many are taken         says what it has cached
//	Real-Debrid  its count (activeCount)    its count                  no
//	TorBox       an add's answer, the plan  its list, read to the end  yes (checkcached)
//	AllDebrid    Keep's share of 30         its list, in one answer    no
//	any other    nobody knows               nobody knows: no place     no
//
// A count is whole or none (keepCounted). A torrent in a state nobody here knows takes a
// place. How many places there are may be unknown on TorBox: then it is taken for
// keepPlacesLeast. A count serves for a minute, with what Keep has added since on top of it.
//
// What is cached needs no place, but only the service itself can say that (keepSaysCached).
// What a source or another part of Ether says of its cache is a hint, and can be wrong.

// keepCountLife is how long a count of downloads is believed. keepPlaceWait is how long one
// that left no place is, and keepPlaceMost how long at most: a download can end at any time,
// so it doubles as long as the places stay taken.
const (
	keepCountLife = time.Minute
	keepPlaceWait = time.Minute
	keepPlaceMost = 10 * time.Minute
)

// keepPlacesLeast is how many places an account is taken to have if nobody knows: while it
// downloads nothing one add leaves another place, or there is only one and none to leave.
const keepPlacesLeast = 2

// ErrKeepNoPlace: the account has no download place for what nobody waits for.
var ErrKeepNoPlace = fmt.Errorf("debrid: the last download place is for people: %w", errKeepPaced)

// keepPlaceFor reports whether an add that nobody waits for leaves the free place that it has
// to. places are the account's, active how many are taken. On an account with a single place
// there is none to leave.
func keepPlaceFor(places, active int) bool { return places <= 1 || active < places-1 }

// keepSaysCached reports that the service itself says that it holds rel cached: by what it
// answered before, as long as such an answer is believed, or, of a release that is hinted as
// cached, now. It is asked with Keep's own requests, and what it answers is remembered like
// every answer of its check.
func (s *Service) keepSaysCached(ctx context.Context, e *entry, k *keepKnown, rel core.Release, hinted bool) bool {
	cfg := e.config()
	if !keepPolicies[cfg.Kind].saysCached {
		return false
	}
	hash := strings.ToLower(rel.InfoHash)
	if cached, known, _, _ := s.knownForDetail(ctx, cfg.ID, hash); known {
		return cached
	}
	if !hinted && !slices.Contains(rel.DebridCached, cfg.Kind) {
		return false
	}
	var says map[string]bool
	if err := s.keepRead(ctx, e, k, func(ctx context.Context) (err error) {
		says, err = e.p.CheckCached(ctx, []string{hash})
		return err
	}); err != nil {
		return false
	}
	cached, answered := says[hash]
	if answered {
		s.persistTorrentVerdicts(ctx, []torrentVerdict{s.rememberVerdict(cfg.ID, hash, cached, !cached && zipOnlyCheckThreshold(e.p) > 0, -1)})
	}
	return cached
}

// keepRead runs read, an exact question about e's account, by whole answers only. Its answer
// is nobody's if another user was named behind the key meanwhile.
func (s *Service) keepRead(ctx context.Context, e *entry, k *keepKnown, read func(context.Context) error) error {
	current := func() bool { return s.entryByID(e.config().ID) == e && e.knows(k) }
	return s.readForKeep(ctx, e, current, func(ctx context.Context) error {
		ctx, whole := withKeepWhole(ctx)
		err := read(ctx)
		if err == nil && (!whole.complete() || !current()) {
			err = ErrListIncomplete
		}
		return err
	})
}

// keepCount is one count of an account's downloads. The one of a service that does not say
// how many places it has has none. ended are Keep's adds that were over when it began: it
// shows them, and every other comes on top of it.
type keepCount struct {
	places, active int
	ended          int
	began          time.Time
}

// keepCounted counts the downloads of e's account, whoever began them. It is one rule for
// every service: the answers are whole, the numbers can be, a list is a list and was read to
// its end, and each row of it could be read.
func (s *Service) keepCounted(ctx context.Context, e *entry, k *keepKnown) (keepCount, error) {
	k.mu.Lock()
	c := keepCount{ended: k.ended, began: s.now()}
	k.mu.Unlock()
	err := s.keepRead(ctx, e, k, func(ctx context.Context) error {
		var states []ObservedState
		switch p := e.p.(type) {
		case *realDebrid:
			var out struct{ Nb, Limit *int }
			if err := p.send(ctx, apiRequest{method: http.MethodGet, path: "/torrents/activeCount"}, &out); err != nil {
				return err
			}
			if out.Nb == nil || out.Limit == nil || *out.Nb < 0 || *out.Limit < 1 {
				return fmt.Errorf("debrid: the count of downloads has no number: %w", ErrTransport)
			}
			c.places, c.active = *out.Limit, *out.Nb
		case *torBox:
			rows, _, _, err := p.keepTorrents(ctx)
			if err != nil {
				return err
			}
			for _, r := range rows {
				states = append(states, r.State)
			}
		case *allDebrid:
			data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status", maxResponseBytes: 32 << 20, strict: true})
			if err != nil {
				return err
			}
			rows, one, err := keepADRows(data)
			if err != nil || one || !adMagnetArray(data) {
				return cmp.Or(err, ErrListIncomplete)
			}
			for _, r := range rows {
				states = append(states, r.State)
			}
			c.places = keepADActiveShare
		default:
			return ErrUnsupported
		}
		for _, state := range states {
			if state == ObservedTransfer || state == ObservedUnknown {
				c.active++
			}
		}
		return nil
	})
	return c, err
}

// KeepPlaceAt is until when a download that nobody waits for has no place on the account
// providerID, zero if it has one.
func (s *Service) KeepPlaceAt(ctx context.Context, providerID string) time.Time {
	e := s.entryByID(providerID)
	if e == nil {
		return time.Time{}
	}
	return s.keepWaitsForPlace(ctx, e, e.keepKnown())
}

// keepWaitsForPlace is until when an unattended add that may download waits for a place on
// e, zero if it need not. The account is counted, unless the last count is still believed.
func (s *Service) keepWaitsForPlace(ctx context.Context, e *entry, k *keepKnown) time.Time {
	now := s.now()
	if until, counted := k.placeAt(now); counted {
		return until
	}
	c, err := s.keepCounted(ctx, e, k)
	k.counted(c, err, now)
	until, _ := k.placeAt(now)
	return until
}

// counted takes a count that began at now, or why there is none.
func (k *keepKnown) counted(c keepCount, err error, now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case errors.Is(err, errListOpen) && !errors.Is(err, errKeepListChanged):
		// It has more pages than Ether reads, and would cost as many each time.
		k.placeWait = keepPlaceMost
		k.noPlace = now.Add(keepPlaceMost)
	case err != nil:
		k.noneFor(now)
	default:
		k.count = c
		if k.leaves() {
			k.placeWait = 0
		} else {
			k.noneFor(now)
		}
	}
}

// placeAt is until when there is no place, zero if there is one, by what was counted.
// counted is false if that is to be done anew.
func (k *keepKnown) placeAt(now time.Time) (until time.Time, counted bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	end := k.count.began.Add(keepCountLife)
	switch {
	case now.Before(k.noPlace):
		return k.noPlace, true
	case !now.Before(end):
		return time.Time{}, false
	case k.leaves():
		return time.Time{}, true
	}
	return end, true // Keep itself has taken the others since
}

// leaves reports that one more add leaves a place, by the last count and those adds of Keep
// that were not over when it began. The caller holds the lock.
func (k *keepKnown) leaves() bool {
	return keepPlaceFor(cmp.Or(k.count.places, k.places, k.planned, keepPlacesLeast), k.count.active+k.sent-k.count.ended)
}

// adds notes that an add of Keep that may download is about to leave. Its end is to be noted
// too (addEnds).
func (k *keepKnown) adds() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.sent++
}

// addEnds notes that such an add is over. One that did not leave never was.
func (k *keepKnown) addEnds(left bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if left {
		k.ended++
	} else {
		k.sent--
	}
}

// torBoxPlaces are how many downloads run at a time by the plan (/user/me), without those
// that were bought besides.
var torBoxPlaces = map[int]int{0: 1, 1: 3, 2: 10, 3: 5}

// noteKeepPlaces has a Keep add's answer say how many torrents the account may download at
// a time, and that this one was queued, for all places are taken.
func noteKeepPlaces(ctx context.Context, places *int, queued bool) {
	t := keepTicketOf(ctx)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if places != nil {
		t.places = *places
	}
	t.noPlace = t.noPlace || queued
}

// placesNamed are the places that the answer to an add named last, else those of the plan
// that the last reading of the account showed; 0 if nobody knows.
func (k *keepKnown) placesNamed() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return cmp.Or(k.places, k.planned)
}

// notePlan keeps the places of the account's plan.
func (k *keepKnown) notePlan(places int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.planned = places
}

// noneFor has no place looked for for a while, after a count at now that found none, or an
// add that the account had no place for. The caller holds the lock.
func (k *keepKnown) noneFor(now time.Time) {
	if k.placeWait = 2 * k.placeWait; k.placeWait == 0 || now.After(k.noPlace.Add(keepPlaceMost)) {
		k.placeWait = keepPlaceWait // nobody has asked for a while
	}
	k.placeWait = min(k.placeWait, keepPlaceMost)
	k.noPlace = now.Add(k.placeWait)
}

// notePlaces keeps what the add of t, that ended with err, was told of the account's places.
func (k *keepKnown) notePlaces(t *keepTicket, err error, now time.Time) {
	t.mu.Lock()
	places, none := t.places, t.noPlace
	t.mu.Unlock()
	k.mu.Lock()
	defer k.mu.Unlock()
	if places > 0 {
		k.places = places
	}
	if none || errors.Is(err, core.ErrDownloadLimit) {
		k.noneFor(now)
	}
}

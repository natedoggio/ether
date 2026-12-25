package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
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
//	             how many there are          how many are taken         a cached hint
//	Real-Debrid  its count (activeCount)    its count                  frees from nothing
//	TorBox       an add's answer, the plan  its list, read to the end  the cache alone is asked
//	AllDebrid    Keep's share of 30         its list, in one answer    frees from nothing
//	any other    nobody knows               nobody knows: no place     frees from nothing
//
// A count without a number or that fails, a list that ends before its end or with a row that
// cannot be read, is no count. A torrent in a state nobody here knows takes a place. How many
// places there are may be unknown on TorBox: then it is taken for keepPlacesLeast.
//
// A hint that a release is cached can be wrong. Without a place it goes only where the service
// can be told to take it from its cache or not at all (keepPolicy.cacheAlone), and is sent so.
// If it is not there, the release waits for a place as any other.

// keepPlaceWait is how long a count that left no place is believed, and keepPlaceMost how
// long at most: a download can end at any time, so it doubles as long as the places stay
// taken. Dead torrents can hold them for good, and thousands of titles may wait for one.
const (
	keepPlaceWait = time.Minute
	keepPlaceMost = 10 * time.Minute
)

// keepPlacesLeast is how many places an account is taken to have if nobody knows: while it
// downloads nothing one add leaves another place, or there is only one and none to leave.
const keepPlacesLeast = 2

// keepPlaceFor reports whether an add that nobody waits for leaves the free place that it has
// to. places are the account's, active how many are taken. On an account with a single place
// there is none to leave.
func keepPlaceFor(places, active int) bool { return places <= 1 || active < places-1 }

// keepCached reports whether rel is known or hinted as cached on e. What the account said for
// certain goes before a hint.
func (s *Service) keepCached(ctx context.Context, e *entry, rel core.Release, hinted bool) bool {
	cached, known, uncertain, _ := s.knownForDetail(ctx, e.serviceRef().ID, rel.InfoHash)
	return cached || (!known || uncertain) && (hinted || slices.Contains(rel.DebridCached, e.config().Kind))
}

// KeepPlaceAt is until when a download that nobody waits for has no place on the account
// providerID, zero if it has one. It counts, unless a count that found none is still
// believed (keepPlaceWait).
func (s *Service) KeepPlaceAt(ctx context.Context, providerID string) time.Time {
	e := s.entryByID(providerID)
	if e == nil {
		return time.Time{}
	}
	return s.keepWaitsForPlace(ctx, e, false)
}

// keepWaitsForPlace is until when an unattended add that may download waits for a place on
// e, zero if it need not. sending: the add follows, right before which AllDebrid is counted
// (allDebrid.upload). A service that has a count and does not give it has no place.
func (s *Service) keepWaitsForPlace(ctx context.Context, e *entry, sending bool) time.Time {
	k, now := e.keepKnown(), s.now()
	if until := k.noPlaceUntil(); now.Before(until) {
		return until
	}
	var places int
	var count func(context.Context) (active int, err error)
	switch p := e.p.(type) {
	case *realDebrid:
		count = func(ctx context.Context) (active int, err error) {
			places, active, err = p.activeCount(ctx)
			return active, err
		}
	case *torBox:
		places, count = cmp.Or(k.placesNamed(), keepPlacesLeast), p.downloading
	case *allDebrid:
		if sending {
			return time.Time{}
		}
		places, count = keepADActiveShare, p.downloading
	default:
		return k.noteNoPlace(now)
	}
	active, current := 0, func() bool { return s.entryByID(e.serviceRef().ID) == e }
	err := s.readForKeep(ctx, e, current, func(ctx context.Context) (err error) {
		active, err = count(ctx)
		return err
	})
	if err != nil || !keepPlaceFor(places, active) {
		return k.noteNoPlace(now)
	}
	k.notePlace()
	return time.Time{}
}

// activeCount is how many torrents the account may download at a time and how many it does.
// An answer without both numbers is an error.
func (p *realDebrid) activeCount(ctx context.Context) (places, active int, err error) {
	var out struct{ Nb, Limit *int }
	if err = p.send(ctx, apiRequest{method: http.MethodGet, path: "/torrents/activeCount"}, &out); err != nil {
		return 0, 0, err
	}
	if out.Nb == nil || out.Limit == nil {
		return 0, 0, fmt.Errorf("debrid: the count of downloads has no number: %w", ErrTransport)
	}
	return *out.Limit, *out.Nb, nil
}

// downloading is how many torrents the account downloads now, whoever began them, with those
// in a state that nobody here knows. It is an error if the list cannot be read whole.
func (p *torBox) downloading(ctx context.Context) (active int, err error) {
	rows, _, _, err := p.keepTorrents(ctx)
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		if r.State == ObservedTransfer || r.State == ObservedUnknown {
			active++
		}
	}
	return active, nil
}

func (p *allDebrid) downloading(ctx context.Context) (active int, err error) {
	held, err := p.readHeld(ctx, "", p.do)
	return held.active + held.unsure, err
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

// keepLeavesNoPlace reports that the admitted Keep add in ctx has to leave a place that the
// account has not, by a count made right before it.
func keepLeavesNoPlace(ctx context.Context, places, active int) bool {
	t := keepTicketOf(ctx)
	if t == nil || !t.leavesPlace {
		return false
	}
	free := keepPlaceFor(places, active)
	t.mu.Lock()
	t.place, t.noPlace = free, !free
	t.mu.Unlock()
	return !free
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

func (k *keepKnown) noPlaceUntil() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.noPlace
}

// noteNoPlace is until when no place is looked for, after a count at now that found none.
func (k *keepKnown) noteNoPlace(now time.Time) time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.placeWait = 2 * k.placeWait; k.placeWait == 0 || now.After(k.noPlace.Add(keepPlaceMost)) {
		k.placeWait = keepPlaceWait // nobody has asked for a while
	}
	k.placeWait = min(k.placeWait, keepPlaceMost)
	k.noPlace = now.Add(k.placeWait)
	return k.noPlace
}

// notePlace notes that there was a place.
func (k *keepKnown) notePlace() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.placeWait = 0
}

// notePlaces keeps what the add of t, that ended with err, was told of the account's places,
// and is until when none is looked for, zero if there was one or nobody said. An add that
// the account refused for want of a place counts as a count.
func (k *keepKnown) notePlaces(t *keepTicket, err error, now time.Time) (until time.Time) {
	t.mu.Lock()
	places, free, none := t.places, t.place, t.noPlace
	t.mu.Unlock()
	if places > 0 {
		k.mu.Lock()
		k.places = places
		k.mu.Unlock()
	}
	if none || errors.Is(err, core.ErrDownloadLimit) {
		until = k.noteNoPlace(now)
	} else if free {
		k.notePlace()
	}
	return until
}

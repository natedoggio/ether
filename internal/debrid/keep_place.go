package debrid

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A download place for people. An account downloads a few torrents at a time. What nobody
// waits for, lists, upgrades nobody pressed for, the season loop and repairs, leaves one of
// them free, so that a title somebody presses for begins at once. On TorBox it leaves one of
// Keep's downloads of the hour as well (reserveKeepAdd), without which the place is no use.

// keepPlaceWait is how long a count that left no place is believed, and keepPlaceMost how
// long at most: a download can end at any time, so it doubles as long as the places stay
// taken. Dead torrents can hold them for good, and thousands of titles may wait for one.
const (
	keepPlaceWait = time.Minute
	keepPlaceMost = 10 * time.Minute
)

// keepPlaceFor reports whether an add leaves the free place that it has to. places are the
// account's, 0 if nobody knows, active how many are taken. A person's add and one that takes
// no place always may, and on an account with a single place there is none to leave.
func keepPlaceFor(places, active int, unattended, cached bool) bool {
	return !unattended || cached || places <= 1 || active < places-1
}

// keepCached reports whether rel is known or hinted as cached on e: such an add takes no
// place. What the account said itself goes before a hint.
func (s *Service) keepCached(ctx context.Context, e *entry, rel core.Release, hinted bool) bool {
	cached, known, _ := s.knownFor(ctx, e.serviceRef().ID, rel.InfoHash)
	return cached || !known && (hinted || slices.Contains(rel.DebridCached, e.config().Kind))
}

// keepWaitsForPlace is until when an unattended add that may download waits for a place on
// e, zero if it need not. AllDebrid is counted right before its add (allDebrid.upload).
func (s *Service) keepWaitsForPlace(ctx context.Context, e *entry) time.Time {
	k, now := e.keepKnown(), s.now()
	if until := k.noPlaceUntil(); now.Before(until) {
		return until
	}
	places, active := 0, 0
	switch p := e.p.(type) {
	case *realDebrid:
		current := func() bool { return s.entryByID(e.serviceRef().ID) == e }
		_ = s.readForKeep(ctx, e, current, func(ctx context.Context) (err error) {
			places, active, err = p.activeCount(ctx)
			return err
		})
	case *torBox:
		places, active = k.downloads()
	}
	if keepPlaceFor(places, active, true, false) {
		if places > 0 { // else nobody has counted
			k.notePlace()
		}
		return time.Time{}
	}
	return k.noteNoPlace(now)
}

// activeCount is how many torrents the account may download at a time and how many it does.
// An answer without both numbers says nothing.
func (p *realDebrid) activeCount(ctx context.Context) (places, active int, err error) {
	var out struct{ Nb, Limit *int }
	if err = p.send(ctx, apiRequest{method: http.MethodGet, path: "/torrents/activeCount"}, &out); err != nil || out.Nb == nil || out.Limit == nil {
		return 0, 0, err
	}
	return *out.Limit, *out.Nb, nil
}

// noteKeepPlaces has a Keep add's answer say how many torrents the account may download at
// a time.
func noteKeepPlaces(ctx context.Context, places *int) {
	if t := keepTicketOf(ctx); t != nil && places != nil {
		t.mu.Lock()
		t.places = *places
		t.mu.Unlock()
	}
}

// keepLeavesNoPlace reports that the admitted Keep add in ctx has to leave a place that the
// account has not, by a count made right before it.
func keepLeavesNoPlace(ctx context.Context, places, active int) bool {
	t := keepTicketOf(ctx)
	if t == nil || !t.leavesPlace {
		return false
	}
	free := keepPlaceFor(places, active, true, false)
	t.mu.Lock()
	t.place, t.noPlace = free, !free
	t.mu.Unlock()
	return !free
}

// downloads are the places that an answer named last, 0 before one did, and how many are
// taken by what is known of the account.
func (k *keepKnown) downloads() (places, active int) {
	k.mu.Lock()
	places = k.places
	k.mu.Unlock()
	if places == 0 {
		return 0, 0
	}
	for _, i := range k.items("") {
		if i.Kind == ObservedTorrent && i.State == ObservedTransfer {
			active++
		}
	}
	return places, active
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

// notePlaces keeps what the add of t was told of the account's places, and is until when it
// waits for one, zero if it need not.
func (k *keepKnown) notePlaces(t *keepTicket, now time.Time) (until time.Time) {
	t.mu.Lock()
	places, free, none := t.places, t.place, t.noPlace
	t.mu.Unlock()
	if places > 0 {
		k.mu.Lock()
		k.places = places
		k.mu.Unlock()
	}
	if none {
		until = k.noteNoPlace(now)
	} else if free {
		k.notePlace()
	}
	return until
}

package debrid

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// KeepPlace is one account that has a torrent, finished or not.
type KeepPlace struct {
	ProviderID string
	Finished   bool
}

// KeepHeldOn says for a Keep candidate review what the last reading of every
// active account (keepReview) shows about each info hash: the accounts that
// have it, finished or not, in their order and each once. proven reports
// that a hash missing from on is on no account. That needs every active
// account to prove absence by its own provider's authority
// (Observation.CanProveAbsence: a complete, current, error-free walk of a
// listing that can prove it, with only whole answers), so one account without
// a listing, with a presence-only or rolling listing, or read only in part
// leaves every miss unproven; so does an enabled account that did not start
// and is not read at all. Presence is always shown.
func (s *Service) KeepHeldOn(ctx context.Context, clock func(context.Context) (time.Time, error)) (on map[string][]KeepPlace, proven bool) {
	idle := s.keepIdle() // first: one that starts meanwhile is not read either
	on, proven = keepHeld(s.eachKeepAccount(ctx, func(e *entry, cfg config.DebridProvider) Observation {
		return s.keepReview(ctx, e, cfg, clock)
	}))
	return on, proven && !idle
}

// keepReview is the last reading of e's account, with what Ether did there
// since. The account is read only when that is due for the matcher too: all
// reviews share the reading, and an account that cannot be read is not asked
// for each of them. A last reading whose time is over shows what may still be
// there and proves no miss.
func (s *Service) keepReview(ctx context.Context, e *entry, cfg config.DebridProvider, clock func(context.Context) (time.Time, error)) Observation {
	k, release, err := e.readingTurn(ctx)
	o := s.keepView(e, cfg, k)
	o.Coverage = CoverageFailed
	if err != nil {
		o.Err = err
		return o
	}
	defer release()
	if k.due(s.now()) {
		read, taken := s.readKeepAccount(ctx, e, cfg, k, clock)
		if err := noteKeepReading(ctx, e, read, taken); err != nil {
			o.Err = err
			return o
		}
		if now := read.known.Load(); taken != nil || now.lastReading() == nil {
			return read
		} else if now != k {
			k, o = now, s.keepView(e, cfg, now)
			o.Coverage = CoverageFailed
		}
	}
	last := k.lastReading()
	if last == nil {
		o.Err = ErrListIncomplete
		return o
	}
	o.take(last.Observation)
	o.Rows = k.items("")
	if !s.now().Before(last.began.Add(keepReadingLife)) {
		o.Coverage, o.Err = CoveragePartial, ErrListIncomplete // it proves no miss any more
	}
	return o
}

// keepIdle reports an enabled account that is not active: its provider did
// not start or may not be used, so nobody reads what it holds.
func (s *Service) keepIdle() bool {
	enabled := 0
	for _, p := range s.Config().Providers {
		if p.Enabled {
			enabled++
		}
	}
	for _, e := range s.active() {
		if !strings.HasPrefix(e.config().Kind, "plugin:") { // not in the settings' list
			enabled--
		}
	}
	return enabled > 0
}

func keepHeld(obs []Observation) (map[string][]KeepPlace, bool) {
	on := map[string][]KeepPlace{}
	proven := len(obs) > 0
	for _, o := range obs {
		proven = proven && o.CanProveAbsence()
		if !o.CanShowPresence() {
			continue
		}
		for _, r := range o.Rows {
			switch r.State {
			case ObservedFinished, ObservedTransfer, ObservedAwaitSelection:
				places := on[r.Hash]
				if n := len(places); n == 0 || places[n-1].ProviderID != o.ProviderID {
					places = append(places, KeepPlace{ProviderID: o.ProviderID})
				}
				last := &places[len(places)-1]
				last.Finished = last.Finished || r.State == ObservedFinished
				on[r.Hash] = places
			case ObservedUnknown:
				// A state Ether does not know says nothing about its
				// hash, here or elsewhere: no miss is proven.
				proven = false
			}
		}
	}
	return on, proven
}

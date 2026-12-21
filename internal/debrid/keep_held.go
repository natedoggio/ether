package debrid

import (
	"context"
	"time"
)

// KeepHeld reads every active account once for a Keep candidate review and
// says what the reading shows about each info hash: true when it is finished
// on an account, false when it is on one but not finished. proven reports
// that a hash missing from held is on no account. That needs every active
// account to prove absence by its own provider's authority
// (Observation.CanProveAbsence: a complete, current, error-free walk of a
// listing that can prove it, with no partial answer, graded as the
// scheduled reading grades them in observeWhole), so one
// account without a listing, with a presence-only or rolling listing, or
// read only in part leaves every miss unproven. Presence is always shown.
func (s *Service) KeepHeld(ctx context.Context, clock func(context.Context) (time.Time, error)) (held map[string]bool, proven bool) {
	return keepHeld(s.observeKeepAccounts(ctx, clock, true))
}

func keepHeld(obs []Observation) (map[string]bool, bool) {
	held := map[string]bool{}
	proven := len(obs) > 0
	for _, o := range obs {
		proven = proven && o.CanProveAbsence()
		if !o.CanShowPresence() {
			continue
		}
		for _, r := range o.Rows {
			switch r.State {
			case ObservedFinished:
				held[r.Hash] = true
			case ObservedTransfer, ObservedAwaitSelection:
				if _, ok := held[r.Hash]; !ok {
					held[r.Hash] = false
				}
			case ObservedUnknown:
				// A state Ether does not know says nothing about its
				// hash, here or elsewhere: no miss is proven.
				proven = false
			}
		}
	}
	return held, proven
}

package keep

import (
	"testing"
	"time"
)

// What a provider's absence flag changes for the scheduled reading of an
// account that also offers exact lookups (TorBox): the runner passes the
// flag as CanMiss. Without it the listing only nominates a missing item and
// the exact answer decides; with it the listing's omission counts as a miss
// and the exact lookup is never asked. Two readings that both omit a single
// tracked copy six hours apart then lose it, even though the exact answer
// says it is there.
func TestObservationAbsenceFlagReplacesExact(t *testing.T) {
	for _, canMiss := range []bool{false, true} {
		ctx := t.Context()
		s, db, clock := newTestStore(t)
		_, h := trackedCopy(t, s, 1, "p", "a", "1")
		asked := 0
		read := func() {
			l := observed(nil) // the walk omitted the item
			l.CanMiss = canMiss
			l.CheckMissing = func(id, hash string) RouteStatus {
				asked++
				return RoutePresent
			}
			check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
		}
		clock.db = clock.db.Add(time.Hour)
		read()
		clock.db = clock.db.Add(accountInterval)
		s = clock.store(db)
		read()
		r := must(s.AllRoutes(ctx, h.ID))[0]
		if canMiss && (asked != 0 || r.Status != RouteGone) || !canMiss && (asked != 2 || r.Status != RoutePresent || r.Misses != 0) {
			t.Errorf("CanMiss %t: %d exact lookups, status %s, misses %d", canMiss, asked, r.Status, r.Misses)
		}
	}
}

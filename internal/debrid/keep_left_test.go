package debrid

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Nobody waits any more for an account after the third reading in a row that
// failed, or read of its newest page. One good one brings it back. What is
// known of its items stays usable meanwhile. KeepTakers says the same as the
// matcher's view does.
func TestKeepAccountIsLeftOut(t *testing.T) {
	for _, kind := range obsListingKinds {
		for _, page := range []bool{false, true} { // which of the two fails
			if page && kind != config.DebridRealDebrid && kind != config.DebridOffcloud {
				continue // its adds need no page
			}
			name := "the whole list"
			if page {
				name = "the newest page"
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
				takes := func(inv KeepInventory) {
					t.Helper()
					var want []string
					if !inv.Left && !inv.NoAdds {
						want = []string{inv.CredentialFP}
					}
					if got := s.KeepTakers(); !slices.Equal(got, want) {
						t.Errorf("takers %v, left out %t, no adds %t", got, inv.Left, inv.NoAdds)
					}
					if got := s.KeepUnread(); got != (inv.Err != nil && len(want) > 0) {
						t.Errorf("unread %t, left out %t, no adds %t: %v", got, inv.Left, inv.NoAdds, inv.Err)
					}
				}
				takes(readInventories(s, t.Context())[0])
				after := keepReadingLife
				if page {
					after = keepPageLife
				}
				a.with(func() {
					a.broken = func(_ int, w http.ResponseWriter) bool { w.WriteHeader(http.StatusBadGateway); return true }
				})
				a.clock.add(after)
				for reading := 1; reading <= 4; reading++ {
					inv := readInventories(s, t.Context())[0]
					if inv.Err == nil || inv.Left != (reading >= 3) || len(inv.Items[testHash]) != 1 {
						t.Errorf("reading %d: left out %t, items %v: %v", reading, inv.Left, inv.Items, inv.Err)
					}
					takes(inv)
					a.clock.add(keepPauseMax)
				}
				a.with(func() { a.broken = nil })
				inv := readInventories(s, t.Context())[0]
				if inv.Err != nil || inv.Left {
					t.Errorf("a good one: left out %t: %v", inv.Left, inv.Err)
				}
				takes(inv)
				for _, on := range []bool{true, false} {
					if err := s.SetKeepAdds(on, kind); err != nil {
						continue // a kind without numbers for Keep stays off
					}
					takes(readInventories(s, t.Context())[0])
				}
			})
		}
	}
}

// An open add uses the reading made for it for six hours. Then, and as long as
// none got to the end of the list, it has the account read again.
func TestLastKeepReading(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
			observe := func() {
				a.clock.add(time.Second)
				s.ObserveKeepAccount(core.WithKeptBackground(t.Context()), "account", func(context.Context) (time.Time, error) { return s.now(), nil })
			}
			last := func(add string, want bool) {
				t.Helper()
				a.clock.add(time.Second)
				if o, ok := s.LastKeepReading("account", add); ok != want || ok && len(o.Rows) != 1 {
					t.Errorf("%s: %t, %+v", add, ok, o.Rows)
				}
			}
			observe()
			last("A", false) // it was not made for this add
			a.with(func() {
				a.broken = func(_ int, w http.ResponseWriter) bool { w.WriteHeader(http.StatusBadGateway); return true }
			})
			for range keepLeftAfter + 1 {
				observe()
				last("A", false)
			}
			a.with(func() { a.broken = nil })
			observe()
			last("A", true)
			last("B", false)
			a.clock.add(keepReadingLife)
			last("A", false)
		})
	}
}

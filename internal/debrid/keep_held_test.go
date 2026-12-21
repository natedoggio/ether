package debrid

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// A candidate review's account reading proves a miss only when every active
// account can prove absence by its own provider's authority. Decided by each
// reading's flags (the kind's policy, a complete walk, no partial HTTP
// success), never by provider name; presence is always shown.
func TestKeepHeldAuthority(t *testing.T) {
	// One account of each kind, empty: only kinds whose listing proves
	// absence prove a miss.
	for _, kind := range append(slices.Clone(config.DebridKinds), "plugin:fixture") {
		t.Run(kind, func(t *testing.T) {
			s, _ := obsService(t, []string{kind}, nil)
			held, proven := s.KeepHeld(keepReadContext(t.Context()), obsClock)
			policy := keepPolicies[kind]
			if want := policy.lists && policy.absence; proven != want || len(held) != 0 {
				t.Fatalf("proven %v, want %v; held %v", proven, want, held)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		kinds   []string
		listing func(string, *http.Request) (int, string)
		clock   bool
		proven  bool
		held    map[string]bool
	}{
		{name: "two accounts that prove absence", kinds: []string{config.DebridRealDebrid, config.DebridAllDebrid}, clock: true, proven: true, held: map[string]bool{}},
		{name: "one account without a listing", kinds: []string{config.DebridRealDebrid, config.DebridPremiumize}, clock: true, held: map[string]bool{}},
		{name: "one rolling history", kinds: []string{config.DebridRealDebrid, config.DebridOffcloud}, clock: true, held: map[string]bool{}},
		{name: "no account", clock: true, held: map[string]bool{}},
		{name: "no clock, no authority", kinds: []string{config.DebridRealDebrid}, held: map[string]bool{}},
		{name: "a partial HTTP success", kinds: []string{config.DebridAllDebrid}, clock: true, held: map[string]bool{},
			listing: func(_ string, r *http.Request) (int, string) { return http.StatusPartialContent, obsEmpty[r.URL.Path] }},
		{name: "a failed reading", kinds: []string{config.DebridRealDebrid}, clock: true, held: map[string]bool{},
			listing: func(string, *http.Request) (int, string) { return 0, "" }},
		{name: "presence on a presence-only account", kinds: []string{config.DebridTorBox}, clock: true, held: map[string]bool{testHash: true},
			listing: func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == "/queued/getqueued" {
					return 200, ""
				}
				return 200, `{"success":true,"data":[{"id":1,"hash":"` + testHash + `",` + obsHeld(config.DebridTorBox) + `}]}`
			}},
		{name: "a transfer and a finished copy", kinds: []string{config.DebridRealDebrid}, clock: true, proven: true,
			held: map[string]bool{testHash: false, heldHashB: true},
			listing: func(string, *http.Request) (int, string) {
				return 200, `[{"id":"1","hash":"` + testHash + `","status":"downloading"},{"id":"2","hash":"` + heldHashB + `","status":"downloaded"}]`
			}},
		{name: "an unknown state proves no miss", kinds: []string{config.DebridRealDebrid}, clock: true, held: map[string]bool{heldHashB: true},
			listing: func(string, *http.Request) (int, string) {
				return 200, `[{"id":"1","hash":"` + testHash + `","status":"other"},{"id":"2","hash":"` + heldHashB + `","status":"downloaded"}]`
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := obsService(t, tc.kinds, tc.listing)
			var clock func(context.Context) (time.Time, error)
			if tc.clock {
				clock = obsClock
			}
			held, proven := s.KeepHeld(keepReadContext(t.Context()), clock)
			if proven != tc.proven || !maps.Equal(held, tc.held) {
				t.Fatalf("proven %v, want %v; held %v, want %v", proven, tc.proven, held, tc.held)
			}
		})
	}
}

var heldHashB = strings.Repeat("cd", 20)

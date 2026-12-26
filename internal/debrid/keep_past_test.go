package debrid

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// A search is remembered while it goes on, by its job and by what each look went by, and no
// other user of the account has anything of it.
func TestPastOfASearch(t *testing.T) {
	now := time.UnixMilli(1_900_000_000_000)
	s := NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "account", Kind: config.DebridPremiumize, Enabled: true, APIKey: "test-key-123"}}}, Options{DB: store.OpenTest(t)})
	t.Cleanup(s.Close)
	e := s.active()[0]
	k := e.belongs(e.keepKnown(), "first")
	is := func(job int64, look string, want, wrong bool) {
		t.Helper()
		if past, got := k.past.Is(job, look, now); past != want || got != wrong {
			t.Errorf("job %d, %s: past %t, wrong %t", job, look, past, got)
		}
	}
	k.past.Add(1, "a", false, now)
	k.past.Add(1, "b", true, now)
	k.past.Add(2, "a", false, now)
	is(1, "a", true, false)
	is(1, "b", true, true)
	is(1, "c", false, false)
	is(2, "b", false, false)
	k.past.End(2)
	is(2, "a", false, false)
	for range 5 { // each step keeps it
		now = now.Add(keepPastLife - time.Second)
		is(1, "a", true, false)
	}
	now = now.Add(keepPastLife)
	is(1, "a", false, false)
	k.past.Add(3, "a", false, now)
	if n := len(k.past.jobs); n != 1 {
		t.Errorf("%d searches remembered", n)
	}
	for i := range 5 * keepPastMost {
		k.past.Add(3, fmt.Sprint(i), false, now)
	}
	if n := len(k.past.jobs[3].of); n > keepPastMost {
		t.Errorf("%d releases remembered", n)
	}
	k.past.Add(3, "a", false, now)
	k = e.belongs(k, "second")
	is(3, "a", false, false)
}

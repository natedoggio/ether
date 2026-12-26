package debrid

import (
	"fmt"
	"testing"
	"time"
)

// What is remembered of an account is bounded, also when one question is for many torrents. One
// with a yes, which can be a copy, stays longer than one that no search will ask for again.
func TestWhatIsSaidIsBounded(t *testing.T) {
	for _, many := range []int{1, 50, 5000} {
		k, now := &keepKnown{}, time.UnixMilli(1_900_000_000_000)
		hash := func(n int) string { return fmt.Sprintf("%040x", n) }
		k.hear([]string{hash(0)}, map[string]bool{hash(0): true}, now)
		last := 0
		for last < 2*keepSaidMax {
			now = now.Add(time.Second)
			var some []string
			said := map[string]bool{}
			for range many {
				last++
				some = append(some, hash(last))
				said[hash(last)] = false
			}
			k.hear(some, said, now)
			if len(k.said) > keepSaidMax {
				t.Fatalf("%d at a time: %d remembered", many, len(k.said))
			}
		}
		if !k.said[hash(0)].is || k.said[hash(1)].known || !k.said[hash(last)].known {
			t.Errorf("%d at a time: %d remembered, the yes among them: %t", many, len(k.said), k.said[hash(0)].is)
		}
	}
}

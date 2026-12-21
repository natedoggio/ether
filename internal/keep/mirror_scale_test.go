package keep

import (
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// TestMirrorScale measures the record on a large library: a full read, a
// keyed read of one keep, a vault mark of a held record, a lookup, and the
// memory the record holds. It asserts nothing about time. Run it with
// ETHER_KEEP_MIRROR_SCALE set to the number of kept titles (e.g. 5000).
func TestMirrorScale(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("ETHER_KEEP_MIRROR_SCALE"))
	if n <= 0 {
		t.Skip("set ETHER_KEEP_MIRROR_SCALE to the number of kept titles")
	}
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	start := time.Now()
	keeps := make([]Keep, n)
	for i := range n {
		keeps[i], _ = w.readyFilm(i+1, "p", "a")
	}
	t.Logf("setup: %d kept titles in %v", n, time.Since(start))
	m := w.mirror()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	m.MarkAll()
	reloadOnce(t, m, w.s)
	runtime.GC()
	runtime.ReadMemStats(&after)
	if m.Len() != n {
		t.Fatalf("record holds %d of %d", m.Len(), n)
	}
	t.Logf("memory held by the record: %.1f MiB (%d bytes per title)", float64(after.HeapAlloc-before.HeapAlloc)/(1<<20), int64(after.HeapAlloc-before.HeapAlloc)/int64(n))
	full := testing.Benchmark(func(b *testing.B) {
		for range b.N {
			m.needFull.Store(true)
			if _, err := m.reload(t.Context(), w.s); err != nil {
				b.Fatal(err)
			}
		}
	})
	keyed := testing.Benchmark(func(b *testing.B) {
		for i := range b.N {
			m.Mark(EvidenceKeep(keeps[i%n].ID))
			if _, err := m.reload(t.Context(), w.s); err != nil {
				b.Fatal(err)
			}
		}
	})
	held := "bt:" + hashOf(1)
	hint := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			m.MarkVault(held)
		}
	})
	m.MarkAll()
	reloadOnce(t, m, w.s)
	lookup := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := range b.N {
			if _, ok := m.Lookup(core.MovieKey(int64(i%n+1)), AutoSlot); !ok {
				b.Fatal("miss")
			}
		}
	})
	t.Logf("full read: %v per read (%d runs)", time.Duration(full.NsPerOp()), full.N)
	t.Logf("keyed read of one keep: %v per read (%d runs)", time.Duration(keyed.NsPerOp()), keyed.N)
	t.Logf("vault mark of a held record: %d ns, %d allocs per mark", hint.NsPerOp(), hint.AllocsPerOp())
	t.Logf("lookup: %d ns, %d allocs per lookup", lookup.NsPerOp(), lookup.AllocsPerOp())
}

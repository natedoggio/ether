package vault

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// Each health write a record stores is reported to HealthChanged on this
// node, as the health invalidation is; a write that stores nothing is not.
func TestHealthChangedReportsStoredChanges(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var got []Key
	s, err := Open(ctx, Options{Dir: t.TempDir(), DB: store.OpenTest(t), HealthChanged: func(k Key) {
		mu.Lock()
		got = append(got, k)
		mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	k, err := s.Put(ctx, PutRequest{Torrent: &Torrent{
		InfoHash: "0123456789abcdef0123456789abcdef01234567",
		Magnet:   "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []Health{HealthDead, HealthOK} {
		if err := s.MarkHealth(ctx, k, h); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MarkHealth(ctx, Key("bt:ffffffffffffffffffffffffffffffffffffffff"), HealthDead); err == nil {
		t.Fatal("a missing record took a health write")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, []Key{k, k}) {
		t.Fatalf("reported %v, want the two writes of %s", got, k)
	}
}

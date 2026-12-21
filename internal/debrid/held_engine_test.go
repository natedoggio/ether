package debrid

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// TestHeldEngineFileKinds: payloads of one release and file share one engine
// file whatever their kind, as every payload does. The shared file's
// identity, including how its link renews (Held, HeldAccount), is the
// newest link's: adopt moves it together with provider, item and link, so
// a held identity never pairs one account with another account's item.
func TestHeldEngineFileKinds(t *testing.T) {
	accountA := accountFingerprint(config.DebridRealDebrid, "key-a")
	accountB := accountFingerprint(config.DebridRealDebrid, "key-b")
	base := Payload{Kind: config.DebridRealDebrid, Provider: "rd", TorrentID: "1", InfoHash: testHash, Key: "k", Path: "a/film.mkv", Size: 1 << 30, URL: "https://cdn.invalid/a", Expires: time.Now().Add(time.Hour)}
	held := func(account string) func(*Payload) {
		return func(p *Payload) { p.Held, p.HeldAccount = true, account }
	}
	ordinary := func(p *Payload) { p.Held, p.HeldAccount = false, "" }
	rows := []struct {
		name          string
		first, second func(*Payload)
		wantHeld      bool
		wantAccount   string
	}{
		{"ordinary, then held", ordinary, held(accountA), true, accountA},
		{"held, then ordinary", held(accountA), ordinary, false, ""},
		{"held on one account, then held on another", held(accountA), held(accountB), true, accountB},
		{"ordinary, then ordinary", ordinary, ordinary, false, ""},
	}
	for i, row := range rows {
		svc := NewService(config.Debrid{}, Options{})
		eng := NewEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), BlockSize: testBlock, Logger: svc.log})
		id := "vault-bt:" + string(rune('a'+i))
		first, second := base, base
		row.first(&first)
		row.second(&second)
		// The second link is newer and names another item.
		second.TorrentID, second.Expires = "2", base.Expires.Add(time.Hour)
		f1, err := eng.acquireFile(context.Background(), id, first.Encode())
		if err != nil {
			t.Fatal(err)
		}
		f2, err := eng.acquireFile(context.Background(), id, second.Encode())
		if err != nil {
			t.Fatal(err)
		}
		if f1 != f2 {
			t.Errorf("%s: not shared", row.name)
		}
		p, _ := f2.payload()
		if p.TorrentID != "2" || p.Held != row.wantHeld || p.HeldAccount != row.wantAccount {
			t.Errorf("%s: identity item %s held=%t account %q, want item 2 held=%t account %q", row.name, p.TorrentID, p.Held, p.HeldAccount, row.wantHeld, row.wantAccount)
		}
		// Back on the first account, the second account's item is never
		// asked for: a held identity relinks on its own account only.
		if p.Held {
			onA := newEntry(config.DebridProvider{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "key-a"}, 4)
			onB := newEntry(config.DebridProvider{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "key-b"}, 4)
			wantA, wantB := row.wantAccount == accountA, row.wantAccount == accountB
			if heldRelinkAllowed(onA, p) != wantA || heldRelinkAllowed(onB, p) != wantB {
				t.Errorf("%s: relink on A=%t on B=%t", row.name, heldRelinkAllowed(onA, p), heldRelinkAllowed(onB, p))
			}
		}
		eng.releaseFile(f1)
		eng.releaseFile(f2)
		eng.Close()
		svc.Close()
	}
}

// TestHeldOrdinaryLease: a held and an ordinary stream of one file share
// the engine file, so neither displaces the other and the item keeps its
// streaming lease while either is open, in both orders.
func TestHeldOrdinaryLease(t *testing.T) {
	base := Payload{Kind: config.DebridRealDebrid, Provider: "rd", TorrentID: "1", InfoHash: testHash, Key: "k", Path: "a/film.mkv", Size: 1 << 30, URL: "https://cdn.invalid/a", Expires: time.Now().Add(time.Hour)}
	for _, heldFirst := range []bool{true, false} {
		svc := NewService(config.Debrid{}, Options{})
		eng := NewEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), BlockSize: testBlock, Logger: svc.log})
		first, second := base, base
		first.Held, second.Held = heldFirst, !heldFirst
		second.Expires = base.Expires.Add(time.Hour)
		f1, err := eng.acquireFile(context.Background(), "rel", first.Encode())
		if err != nil {
			t.Fatal(err)
		}
		f2, err := eng.acquireFile(context.Background(), "rel", second.Encode())
		if err != nil {
			t.Fatal(err)
		}
		key := leaseKey{"rd", "1"}
		if !eng.openTorrents()[key] {
			t.Errorf("held first=%t: no lease with both open", heldFirst)
		}
		eng.releaseFile(f2)
		if !eng.openTorrents()[key] {
			t.Errorf("held first=%t: the lease went while the first stream is open", heldFirst)
		}
		eng.releaseFile(f1)
		if eng.openTorrents()[key] {
			t.Errorf("held first=%t: a lease outlives both streams", heldFirst)
		}
		eng.Close()
		svc.Close()
	}
}

// TestHeldTakesUpNothing: opening a held payload neither takes up a
// pending removal of its item nor counts as a play trial.
func TestHeldTakesUpNothing(t *testing.T) {
	for _, held := range []bool{true, false} {
		svc := NewService(config.Debrid{}, Options{})
		key := removalKey{account: svc.accountOf("rd"), id: "1"}
		pending := &pendingRemoval{}
		svc.pendingRemovals = map[removalKey]*pendingRemoval{key: pending}
		svc.reusePlayTrial(context.Background(), Payload{Provider: "rd", TorrentID: "1", Held: held}, false)
		if taken := pending.taken.Load(); taken == held {
			t.Errorf("held=%t: taken up=%t", held, taken)
		}
		svc.Close()
	}
}

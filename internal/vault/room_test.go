package vault

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An NZB that is put only if there is room is refused at the vault's size, whole, and nothing goes for
// it. One that is there already, and one without the word, come as ever.
func TestPutIfThereIsRoom(t *testing.T) {
	s, err := Open(t.Context(), Options{DB: store.OpenTest(t), Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	stats := func() Stats {
		st, err := s.Stats(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	put := func(n int, room bool) (Key, error) {
		doc := fmt.Sprintf(`<nzb><file subject="Movie.%d.mkv" poster="A"><groups><group>test</group></groups><segments><segment bytes="600" number="1">%d@a</segment></segments></file></nzb>`, n, n)
		return s.Put(t.Context(), PutRequest{NZB: []byte(doc), Release: core.Release{Name: fmt.Sprintf("Movie.%d", n)}, Source: "import:altmount", Private: true, OnlyNew: room})
	}
	one, err := put(1, true)
	if err != nil {
		t.Fatal(err)
	}
	size := stats().Bytes
	s.(Capper).SetCapBytes(size + size/2)
	for range 2 {
		if _, err := put(2, true); !errors.Is(err, ErrNoRoom) || stats().Releases != 1 || stats().Bytes != size {
			t.Fatalf("%v, %+v", err, stats())
		}
	}
	if again, err := put(1, true); err != nil || again != one {
		t.Errorf("there already: %q, %v", again, err)
	}
	if rec, err := s.Get(t.Context(), one); err != nil || rec.Name != "Movie.1" {
		t.Errorf("the first: %v", err)
	}
	s.(Capper).SetCapBytes(size * 3)
	two, err := put(2, true)
	if err != nil {
		t.Fatal(err)
	}
	if rec, err := s.Get(t.Context(), two); err != nil || len(rec.NZB.Files) != 1 {
		t.Errorf("the second: %v", err)
	}
	s.(Capper).SetCapBytes(size)
	if _, err := put(3, false); err != nil {
		t.Errorf("without the word: %v", err)
	}
}

// One that is there stays as it is, for whoever puts it only if it is new, and is refused if it is dead.
func TestPutOnlyNewLeavesARecord(t *testing.T) {
	db := store.OpenTest(t)
	s, err := Open(t.Context(), Options{DB: db, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	doc := []byte(`<nzb><file subject="Movie.mkv" poster="A"><groups><group>test</group></groups><segments><segment bytes="600" number="1">1@a</segment></segments></file></nzb>`)
	key, err := s.Put(t.Context(), PutRequest{NZB: doc, Release: core.Release{Name: "Its own name"}, Source: "local", ProfileFP: "fp"})
	if err != nil {
		t.Fatal(err)
	}
	put := func() error {
		got, err := s.Put(t.Context(), PutRequest{NZB: doc, Release: core.Release{Name: "Another"}, Source: ArrPendingSource, Private: true, OnlyNew: true})
		if err == nil && got != key {
			t.Errorf("%s, want %s", got, key)
		}
		return err
	}
	if err := put(); err != nil {
		t.Fatal(err)
	}
	var name, source, profile string
	var private int
	if err := db.QueryRowContext(t.Context(), `SELECT name,source,profile_fp,private FROM vault_releases WHERE key=?`, key).Scan(&name, &source, &profile, &private); err != nil || name != "Its own name" || source != "local" || profile != "fp" || private != 0 {
		t.Errorf("%q %q %q %d, %v", name, source, profile, private, err)
	}
	if err := s.MarkHealth(t.Context(), key, HealthDead); err != nil {
		t.Fatal(err)
	}
	if err := put(); !errors.Is(err, ErrDead) {
		t.Errorf("dead: %v", err)
	}
}

// Whoever puts an NZB only if it is new gets one that any server can read as it is, and writes one that
// none can as if there had been nothing: it goes by itself if nobody has a use for it.
func TestPutOnlyNewAddsAlone(t *testing.T) {
	db, now := store.OpenTest(t), time.Unix(1_700_000_000, 0)
	open := func(node string) *library {
		s, err := Open(t.Context(), Options{DB: db, Dir: t.TempDir(), NodeID: node, Now: func() time.Time { return now }, NeededFiles: func(context.Context, *sql.Tx, Key) ([]string, error) { return nil, nil }})
		if err != nil {
			t.Fatal(err)
		}
		return s.(*library)
	}
	one, two := open("one"), open("two")
	doc := func(name string) []byte { return []byte(strings.Replace(fixture, "aa@a", name+"@a", 1)) }
	first := func(name string) Key {
		k, err := one.Put(t.Context(), PutRequest{NZB: doc(name), Source: "news", ProfileFP: "fp", Release: core.Release{Name: "Its own name", IndexerID: "news", ID: name}})
		if err != nil {
			t.Fatal(err)
		}
		if err := one.SetLayout(t.Context(), k, Layout{Members: []Member{{Name: "Movie.2020.mkv", Size: 1000}}}); err != nil {
			t.Fatal(err)
		}
		return k
	}
	gone := func(k Key) { // the server that had it cannot read it any more
		l, err := one.loc(t.Context(), db, k)
		if err == nil {
			err = os.Remove(filepath.Join(one.Dir, "packs", l.pack))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	mark := func(dead int) func(k Key) {
		return func(k Key) {
			if _, err := db.ExecContext(t.Context(), `UPDATE vault_releases SET dead=? WHERE key=?`, dead, k); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name  string
		at    *library
		event func(k Key)
		stays bool
	}{
		{"here", one, func(Key) {}, true},
		{"on another server", two, func(Key) {}, true},
		{"cleared for room", one, mark(quotaEvicted), false},
		{"cleared for room elsewhere", two, mark(quotaEvicted), false},
		{"removed", one, mark(1), false},
		{"on no server", one, gone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now = time.Unix(1_700_000_000, 0)
			k := first(tc.name)
			tc.event(k)
			now = now.Add(time.Hour)
			got, err := tc.at.Put(t.Context(), PutRequest{NZB: doc(tc.name), Source: ArrPendingSource, Private: true, OnlyNew: true, Release: core.Release{Name: "Another"}})
			if err != nil || got != k {
				t.Fatal(got, err)
			}
			var name, source, profile, holder string
			var private, added, copies, aliases, members int64
			if err := db.QueryRowContext(t.Context(), `SELECT name,source,profile_fp,holders,private,added,
 (SELECT COUNT(*) FROM vault_copies c WHERE c.key=r.key),(SELECT COUNT(*) FROM vault_aliases a WHERE a.key=r.key),(SELECT COUNT(*) FROM vault_members m WHERE m.key=r.key)
 FROM vault_releases r WHERE key=? AND dead=0`, k).Scan(&name, &source, &profile, &holder, &private, &added, &copies, &aliases, &members); err != nil {
				t.Fatal(err)
			}
			is := fmt.Sprint(name, source, profile, holder, private, added, copies, aliases, members)
			want := fmt.Sprint("Another", ArrPendingSource, "", tc.at.node(), 1, now.Unix(), 0, 0, 0)
			if tc.stays {
				want = fmt.Sprint("Its own name", "news", "fp", "one", 0, now.Unix()-3600, 0, 1, 1)
			}
			if is != want {
				t.Errorf("%s, want %s", is, want)
			}
			now = now.Add(2 * arrRetryLifetime)
			if err := tc.at.Compact(t.Context()); err != nil {
				t.Fatal(err)
			}
			_, err = one.loc(t.Context(), db, k)
			if tc.stays != (err == nil) {
				t.Errorf("two days later: %v", err)
			}
		})
	}
}

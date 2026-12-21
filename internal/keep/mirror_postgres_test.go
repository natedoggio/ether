package keep

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// pgCluster opens a fresh schema and returns a factory for started cluster
// nodes on it, each with its own pool, as separate processes would have.
func pgCluster(t *testing.T) func(name string) (*cluster.Postgres, *sql.DB) {
	t.Helper()
	raw := os.Getenv(store.TestPostgresEnv)
	if raw == "" {
		t.Skip("set " + store.TestPostgresEnv + " to run PostgreSQL cluster tests")
	}
	ctx := context.Background()
	base := must(store.OpenTestPostgres(ctx, raw))
	t.Cleanup(func() { base.Close() })
	var schema string
	check(t, base.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema))
	u := must(url.Parse(raw))
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return func(name string) (*cluster.Postgres, *sql.DB) {
		t.Helper()
		db := must(sql.Open(store.PostgresDriverName, u.String()))
		db.SetMaxOpenConns(4)
		p := must(cluster.NewPostgres(cluster.Options{
			DB:                db,
			Local:             cluster.Local{Identity: cluster.Identity{NodeID: name, Name: name}, Version: "test"},
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			HeartbeatInterval: 100 * time.Millisecond, LiveAfter: 700 * time.Millisecond,
			ElectionInterval: 100 * time.Millisecond, ProbeTimeout: 2 * time.Second,
			StepDownHold: 100 * time.Millisecond, IdleSessionTimeout: 3 * time.Second,
			ListenPing: 300 * time.Millisecond, MinBackoff: 50 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		}))
		check(t, p.Start(ctx))
		t.Cleanup(func() {
			p.Close()
			db.Close()
		})
		return p, db
	}
}

// lostBus is a node whose bus publications after a commit never leave it.
type lostBus struct{ clusterbus.Bus }

func (lostBus) Publish(context.Context, string, []byte) error {
	return errors.New("sender lost its connection")
}

// On a PostgreSQL cluster a change's keys travel inside its own
// transaction: the other node hears of a committed change even when the
// writer's bus cannot publish after the commit, hears nothing of a change
// rolled back, and hears a caller's transaction when it commits.
func TestMirrorPostgresPublishesInTransaction(t *testing.T) {
	node := pgCluster(t)
	a, dbA := node("a")
	b, dbB := node("b")
	ctx := t.Context()
	must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: dbA}))
	must(dbA.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	clock := &testClock{t: testEpoch, db: testEpoch}
	w := &readyWorld{t: t, db: dbA, s: clock.store(dbA), clock: clock, creds: map[string]string{}}
	sb := clock.store(dbB)
	w.account("p", "cred", "a")
	first, _ := w.readyFilm(1, "p", "a")
	second, _ := w.readyFilm(2, "p", "a")

	ma, mb := w.mirror(), w.mirror()
	t.Cleanup(ma.Attach(w.s, lostBus{clusterbus.FromCluster(a)}, a))
	t.Cleanup(mb.Attach(sb, clusterbus.FromCluster(b), b))
	t.Cleanup(ma.listen(lostBus{clusterbus.FromCluster(a)}, a.BusConnected))
	t.Cleanup(mb.listen(clusterbus.FromCluster(b), b.BusConnected))
	const markerTopic = "keep:test-marker"
	marker := make(chan struct{}, 1)
	defer b.Subscribe(markerTopic, func([]byte) { marker <- struct{}{} })()
	for _, m := range []*Mirror{ma, mb} {
		m.MarkAll()
	}
	settle(t, ma, w.s)
	settle(t, mb, sb)
	w.agrees("built (b)", mb)
	pending := func() int { return queued(mb) }
	heard := func(name string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for pending() == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%s: b never heard of a change committed on a", name)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, ok := mb.Lookup(first.TitleKey, "auto"); ok && name == "store write" {
			t.Fatalf("%s: b answered the title after hearing of its change", name)
		}
		settle(t, mb, sb)
		w.agrees(name+" (b)", mb)
	}

	must(w.s.RemoveReason(ctx, first.ID, owner))
	heard("store write")

	tx := must(dbA.BeginTx(ctx, nil))
	must(w.s.WithTx(tx).RemoveReason(ctx, second.ID, owner))
	check(t, tx.Rollback())
	// Notifications arrive in commit order: by the marker, b has heard
	// everything sent before it.
	check(t, a.Publish(ctx, markerTopic, nil))
	select {
	case <-marker:
	case <-time.After(10 * time.Second):
		t.Fatal("marker not delivered")
	}
	if n := pending(); n != 0 {
		t.Fatalf("b heard %d keys of a rolled back change", n)
	}

	tx = must(dbA.BeginTx(ctx, nil))
	view := w.s.WithTx(tx)
	must(view.RemoveReason(ctx, second.ID, owner))
	check(t, tx.Commit())
	view.Changed(ctx)
	heard("caller transaction")
}

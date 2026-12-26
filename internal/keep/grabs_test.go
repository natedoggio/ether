package keep

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func departGrab(t *testing.T, db *sql.DB, g *Grab, indexer string, ids ...string) error {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	check(t, err)
	if err := g.Depart(t.Context(), tx, indexer, ids); err != nil {
		check(t, tx.Rollback())
		return err
	}
	return tx.Commit()
}

// A download leaves only from the server that leads, like any add.
func TestGrabLeadership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leader string // the cluster_leader node at epoch 2, "" for none
		view   func(*Store) *Store
		want   error
	}{
		{"solo", "", nil, nil},
		{"another server leads", "b", nil, ErrNotLeader},
		{"the leader without its epoch", "a", nil, ErrNotLeader},
		{"the leader", "a", func(s *Store) *Store { return s.AsLeader("a", 2) }, nil},
		{"an old epoch", "a", func(s *Store) *Store { return s.AsLeader("a", 1) }, ErrNotLeader},
		{"another server's view", "a", func(s *Store) *Store { return s.AsLeader("b", 2) }, ErrNotLeader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, _ := newTestStore(t)
			if tc.leader != "" {
				must(db.ExecContext(t.Context(), `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,?,0)`, tc.leader))
			}
			if tc.view != nil {
				s = tc.view(s)
			}
			if err := departGrab(t, db, s.NewGrab(), "ix", "a"); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if _, err := s.LookupGrab(t.Context(), "ix", []string{"a"}); (err == nil) != (tc.want == nil) {
				t.Fatalf("receipt: %v", err)
			}
		})
	}
}

// One receipt covers all names of a release at one indexer, and one
// permission is one download.
func TestGrabReceipt(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	first := s.NewGrab()
	check(t, departGrab(t, db, first, "ix", "b", "", "a", "b"))
	for _, tc := range []struct {
		name string
		grab *Grab
		ix   string
		ids  []string
		want error
	}{
		{"the same permission for another release", first, "ix", []string{"c"}, errGrabUsed},
		{"one shared name", s.NewGrab(), "ix", []string{"c", "a"}, core.ErrKeepGrabbed},
		{"another release", s.NewGrab(), "ix", []string{"c"}, nil},
		{"another indexer", s.NewGrab(), "iy", []string{"a", "b"}, nil},
	} {
		if err := departGrab(t, db, tc.grab, tc.ix, tc.ids...); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
	if departGrab(t, db, s.NewGrab(), "ix") == nil || departGrab(t, db, s.NewGrab(), "", "z") == nil {
		t.Error("a download of nothing left")
	}

	for _, tc := range []struct {
		name    string
		id      string
		outcome GrabOutcome
		key     string
		want    error
	}{
		{"unknown", "none", GrabSaved, "k", ErrStale},
		{"first answer", first.ID, GrabSaved, "k", nil},
		{"the same again", first.ID, GrabSaved, "k", nil},
		{"another answer", first.ID, GrabRefused, "", ErrStale},
	} {
		if err := s.SettleGrab(ctx, tc.id, tc.outcome, tc.key); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("settle, %s: got %v, want %v", tc.name, err, tc.want)
		}
	}
	if s.SettleGrab(ctx, first.ID, GrabUnclear, "") == nil {
		t.Error("settled without an outcome")
	}
	for _, id := range []string{"a", "b"} {
		if r, err := s.LookupGrab(ctx, "ix", []string{"none", id}); err != nil || r.ID != first.ID || r.Outcome != GrabSaved || r.ContentKey != "k" || r.SentAt.IsZero() || r.SettledAt.IsZero() {
			t.Errorf("receipt by %s: %+v, %v", id, r, err)
		}
	}

	// Forgetting one name forgets the download, and only that one.
	check(t, s.ForgetGrabs(ctx, "ix", []string{"a"}))
	check(t, s.ForgetGrabs(ctx, "ix", nil))
	for _, tc := range []struct {
		ix, id string
		left   bool
	}{{"ix", "a", false}, {"ix", "b", false}, {"ix", "c", true}, {"iy", "a", true}, {"iy", "b", true}} {
		if _, err := s.LookupGrab(ctx, tc.ix, []string{tc.id}); (err == nil) != tc.left || err != nil && !errors.Is(err, ErrNotFound) {
			t.Errorf("%s at %s after Unblock: %v", tc.id, tc.ix, err)
		}
	}
	check(t, departGrab(t, db, s.NewGrab(), "ix", "a"))
}

// A permission is spent by its first departure, committed or not.
func TestGrabPermissionIsForOneDownload(t *testing.T) {
	s, db, _ := newTestStore(t)
	g := s.NewGrab()
	tx, err := db.BeginTx(t.Context(), nil)
	check(t, err)
	defer tx.Rollback()
	check(t, g.Depart(t.Context(), tx, "ix", []string{"a"}))
	if store.DialectOf(db) == store.Postgres { // SQLite has one writer
		if err := departGrab(t, db, g, "ix", "b"); !errors.Is(err, errGrabUsed) {
			t.Errorf("beside the first: %v", err)
		}
	}
	check(t, tx.Rollback())
	if err := departGrab(t, db, g, "ix", "b"); !errors.Is(err, errGrabUsed) {
		t.Errorf("after the first was taken back: %v", err)
	}
	check(t, departGrab(t, db, s.NewGrab(), "ix", "a", "b"))
}

// An identity may be an address with a key in it. The receipt is found and
// forgotten by it, and does not show it.
func TestGrabReceiptShowsNoIdentity(t *testing.T) {
	s, db, _ := newTestStore(t)
	const id = "https://index.invalid/get/1?apikey=secret&user=login"
	check(t, departGrab(t, db, s.NewGrab(), "ix", id, "a"))
	rows, err := db.QueryContext(t.Context(), `SELECT release_id FROM keep_grabs`)
	check(t, err)
	defer rows.Close()
	n := 0
	for ; rows.Next(); n++ {
		var stored string
		check(t, rows.Scan(&stored))
		if raw, err := hex.DecodeString(stored); err != nil || len(raw) != 32 {
			t.Errorf("stored %q", stored)
		}
	}
	check(t, rows.Err())
	if n != 2 {
		t.Errorf("%d rows", n)
	}
	if _, err := s.LookupGrab(t.Context(), "ix", []string{id}); err != nil {
		t.Error(err)
	}
	check(t, s.ForgetGrabs(t.Context(), "ix", []string{id}))
	if _, err := s.LookupGrab(t.Context(), "ix", []string{"a"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("after it was forgotten: %v", err)
	}
}

// A database of the version before gains the table.
func TestGrabUpgrade(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	for _, stmt := range []string{
		`DROP TABLE keep_grabs`,
		`DELETE FROM schema_migrations WHERE component='keep' AND version=29`,
	} {
		must(db.ExecContext(ctx, stmt))
	}
	for range 2 {
		check(t, store.Migrate(ctx, db))
	}
	check(t, departGrab(t, db, NewStore(db, nil).NewGrab(), "ix", "a"))
}

// Only its own download takes a receipt back, and only while it is unsettled.
func TestGrabForgetsItsOwn(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	receipt := func(name string) GrabReceipt {
		r, err := s.LookupGrab(ctx, "ix", []string{name})
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		return r
	}
	unsent, theirs := s.NewGrab(), s.NewGrab()
	check(t, departGrab(t, db, theirs, "ix", "a"))
	if err := departGrab(t, db, unsent, "ix", "a"); !errors.Is(err, core.ErrKeepGrabbed) {
		t.Fatal(err)
	}
	if must(unsent.Sent(ctx)) || !must(theirs.Sent(ctx)) {
		t.Fatal("whose download left?")
	}
	check(t, unsent.Forget(ctx))
	if receipt("a").ID != theirs.ID {
		t.Fatal("another download's receipt is gone")
	}
	check(t, s.SettleGrab(ctx, theirs.ID, GrabSaved, "nzb:x"))
	check(t, theirs.Forget(ctx))
	if receipt("a").ContentKey != "nzb:x" {
		t.Fatal("a settled receipt is gone")
	}
	mine := s.NewGrab()
	check(t, departGrab(t, db, mine, "ix", "b"))
	check(t, mine.Forget(ctx))
	if receipt("b").ID != "" {
		t.Fatal("its own receipt stays")
	}
}

// A download that was told to wait leaves once more, from then on, and an
// answer that only asks to wait does not give it another chance.
func TestGrabLeavesOnceMore(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	first := s.NewGrab()
	check(t, departGrab(t, db, first, "ix", "a", "b"))
	if !must(first.Wait(ctx, clock.db.Add(time.Hour))) {
		t.Fatal("no second time")
	}
	if err := departGrab(t, db, s.NewGrab(), "ix", "b"); !errors.Is(err, core.ErrKeepGrabbed) {
		t.Fatal("before its time:", err)
	}
	clock.db = clock.db.Add(time.Hour)
	for range 2 { // asked to wait, which counts for nothing
		g := s.NewGrab()
		check(t, departGrab(t, db, g, "ix", "b"))
		check(t, g.Forget(ctx))
		if r := must(s.LookupGrab(ctx, "ix", []string{"a"})); r.Outcome != GrabWaits {
			t.Fatalf("%+v", r)
		}
	}
	last := s.NewGrab()
	check(t, departGrab(t, db, last, "ix", "a"))
	if must(last.Wait(ctx, clock.db.Add(time.Hour))) {
		t.Fatal("a third time")
	}
	clock.db = clock.db.Add(48 * time.Hour)
	if err := departGrab(t, db, s.NewGrab(), "ix", "a"); !errors.Is(err, core.ErrKeepGrabbed) {
		t.Fatal(err)
	}
	if r := must(s.LookupGrab(ctx, "ix", []string{"b"})); r.Outcome != GrabRefused {
		t.Fatalf("%+v", r)
	}
}

// A download leaves only for the job as it was claimed.
func TestGrabIsForItsJob(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change string
		want   error
	}{
		{"as claimed", `SELECT 1`, nil},
		{"unkept", `DELETE FROM keep_titles`, ErrStale},
		{"other settings", `UPDATE keep_titles SET revision=revision+1`, ErrStale},
		{"another choice", `UPDATE keep_bindings SET revision=revision+1`, ErrStale},
		{"cancelled", `UPDATE keep_jobs SET status='cancelled'`, ErrStale},
		{"claimed by another", `UPDATE keep_jobs SET owner_node='b'`, ErrStale},
		{"lease over", `UPDATE keep_jobs SET lease_until=1`, ErrStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, Reason{Reason: "owner"}))
			j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
			j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", clock.db.Add(time.Minute)
			j = must(s.UpdateJob(ctx, j))
			if _, err := db.ExecContext(ctx, tc.change); err != nil {
				t.Fatal(err)
			}
			if err := departGrab(t, db, s.NewGrabFor(j, false), "ix", "a"); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
				t.Fatal(err)
			}
			if _, err := s.LookupGrab(ctx, "ix", []string{"a"}); (err == nil) != (tc.want == nil) {
				t.Fatal("receipt:", err)
			}
		})
	}
}

// Who pays for a download is who waits for the title when it leaves, whoever did when the job
// began: the last one can have left. Somebody who comes to it takes the job from its step, and
// the download does not leave for that: it does in his.
func TestGrabPaysByWhoWaitsNow(t *testing.T) {
	for _, joins := range []bool{true, false} {
		s, db, clock := newTestStore(t)
		ctx := t.Context()
		k := must(s.add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, byList, "b"))
		if !joins {
			must(s.Add(ctx, k, owner))
		}
		j := must(s.Jobs(ctx, k.ID))[0]
		j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", clock.db.Add(time.Minute)
		j = must(s.UpdateJob(ctx, j))
		g := s.NewGrabFor(j, joins)
		if joins {
			must(s.Add(ctx, k, owner))
		} else {
			must(s.RemoveReason(ctx, k.ID, owner))
		}
		if err := departGrab(t, db, g, "ix", "a"); joins {
			if !errors.Is(err, ErrStale) {
				t.Errorf("somebody joins: %v", err)
			}
		} else if check(t, err); !g.Unattended() {
			t.Error("the last one left: it pays as if somebody waited")
		}
	}
}

// A receipt found by one name learns the others, on every server, whatever
// became of the download. A name that another receipt has stays with it.
func TestGrabLearnsNames(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	first, other := s.NewGrab(), s.NewGrab()
	check(t, departGrab(t, db, first, "ix", "a", "x"))
	check(t, departGrab(t, db, other, "ix", "z"))
	check(t, s.SettleGrab(ctx, first.ID, GrabSaved, "content"))
	was := must(s.KnownGrab(ctx, "ix", []string{"a", "y"}))
	if was.ID != first.ID || was.Outcome != GrabSaved {
		t.Fatal(was)
	}
	if got := must(s.LookupGrab(ctx, "ix", []string{"b", "y"})); got != was {
		t.Fatalf("got %+v, want %+v", got, was)
	}
	if err := departGrab(t, db, s.NewGrab(), "ix", "b", "y"); !errors.Is(err, core.ErrKeepGrabbed) {
		t.Fatal(err)
	}
	must(s.KnownGrab(ctx, "ix", []string{"a", "z"}))
	if got := must(s.LookupGrab(ctx, "ix", []string{"z"})); got.ID != other.ID {
		t.Fatal("it took another's name")
	}
	if _, err := s.KnownGrab(ctx, "ix", []string{"new"}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

// Beside a server that does not know what the download is for, it does not leave, and no receipt
// says that it did.
func TestGrabBesideAnOlderServer(t *testing.T) {
	s, db, _ := newTestStore(t)
	g := s.NewGrab()
	g.Known = func(context.Context) (bool, error) { return false, nil }
	if err := departGrab(t, db, g, "ix", "a"); !errors.Is(err, ErrOlderServer) || must(g.Sent(t.Context())) {
		t.Errorf("%v", err)
	}
	g = s.NewGrab()
	g.Known = func(context.Context) (bool, error) { return true, nil }
	if err := departGrab(t, db, g, "ix", "a"); err != nil || !must(g.Sent(t.Context())) {
		t.Errorf("%v", err)
	}
}

package keep

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var openStarts atomic.Int64

// laterOpen is the start of an open that began after every earlier one.
func laterOpen() int64 { return openStarts.Add(1) }

// pickedFilm keeps film n as readyFilm does, bound by a hand pick.
func (w *readyWorld) pickedFilm(n int, provider, fp string) (Keep, Hold) {
	w.t.Helper()
	k, h := w.readyFilm(n, provider, fp)
	ctx := w.t.Context()
	b := must(w.s.Bindings(ctx, k.ID))[0]
	var crc int64
	check(w.t, w.db.QueryRowContext(ctx, `SELECT crc FROM vault_releases WHERE key=?`, h.VaultKey).Scan(&crc))
	b.KeepRevision, b.BoundBy, b.ChosenAt, b.proof = k.Revision, BoundByPick, w.clock.t, &frameProof{key: h.VaultKey, path: "movie", size: 1024, crc: crc}
	check(w.t, w.s.Bind(ctx, b))
	return must(w.s.Get(ctx, k.ID)), h
}

// row reads title's row as the Kept page does.
func (w *readyWorld) row(title core.RatingKey) TitleRow {
	w.t.Helper()
	page := must(w.s.Page(w.t.Context(), 0, 100, Evidence{Configured: w.configured()}))
	for _, k := range page.Keeps {
		for _, r := range k.Rows {
			if r.TitleKey == title {
				return r
			}
		}
	}
	w.t.Fatalf("title %d is not on the page", title)
	return TitleRow{}
}

func (w *readyWorld) need(title core.RatingKey) JobOutcome {
	w.t.Helper()
	var need JobOutcome
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT job_need FROM keep_bindings WHERE title_key=?`, title).Scan(&need))
	return need
}

// The note is on one binding revision: written only at the binding's own
// revision, replaced by another reason, unchanged by the same one, cleared
// only for its revision, and over once the binding changes. It changes no
// state.
func TestOpenFailedNoteRevision(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	k, h := w.readyFilm(1, "p", "a")
	rev := w.row(k.TitleKey).Revision
	for _, tc := range []struct {
		name   string
		write  func() (bool, error)
		did    bool
		reason string
	}{
		{"another revision writes nothing", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev-1, laterOpen(), "gone") }, false, ""},
		{"a title that is not bound", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, core.MovieKey(99), rev, laterOpen(), "gone") }, false, ""},
		{"a copy that opened, without a note", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, laterOpen(), "") }, false, ""},
		{"first note", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, laterOpen(), "gone") }, true, "gone"},
		{"the same note again", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, laterOpen(), "gone") }, false, "gone"},
		{"another reason replaces it", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, laterOpen(), "refused") }, true, "refused"},
		{"a clear for another revision", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev+1, laterOpen(), "") }, false, "refused"},
		{"a clear for its revision", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, laterOpen(), "") }, true, ""},
		{"nothing left to clear", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, laterOpen(), "") }, false, ""},
		{"noted again", func() (bool, error) { return w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, laterOpen(), "not-chosen") }, true, "not-chosen"},
	} {
		did, err := tc.write()
		if err != nil || did != tc.did {
			t.Fatalf("%s: changed %v err %v, want %v", tc.name, did, err, tc.did)
		}
		row := w.row(k.TitleKey)
		if row.OpenFailed != tc.reason || (tc.reason != "") == row.OpenFailedAt.IsZero() {
			t.Fatalf("%s: note %q at %v, want %q", tc.name, row.OpenFailed, row.OpenFailedAt, tc.reason)
		}
		if row.State.Kind != Ready || row.Revision != rev {
			t.Fatalf("%s: the note changed the binding: %+v", tc.name, row)
		}
	}
	// A rebind ends the note: the next revision carries none, and a note
	// for the old revision can no longer be written.
	w.bind(k, h, true)
	row := w.row(k.TitleKey)
	if row.Revision == rev || row.OpenFailed != "" {
		t.Fatalf("after a rebind: revision %d note %q", row.Revision, row.OpenFailed)
	}
	if did, err := w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, laterOpen(), "gone"); err != nil || did {
		t.Fatalf("a note for the old revision: %v %v", did, err)
	}
	// The old revision's note is left in place and counts for nothing; a
	// late clear for it changes nothing and marks nothing.
	if did, err := w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, laterOpen(), ""); err != nil || did {
		t.Fatalf("a clear for the old revision: %v %v", did, err)
	}
	// A restart reads the stored note back.
	check(t, func() error {
		_, err := w.s.RecordOpen(ctx, k.ID, k.TitleKey, row.Revision, laterOpen(), "link")
		return err
	}())
	again := &readyWorld{t: t, db: w.db, s: w.clock.store(w.db), clock: w.clock, creds: w.creds}
	if got := again.row(k.TitleKey).OpenFailed; got != "link" {
		t.Fatalf("after a restart: %q", got)
	}
}

// Only a hand-picked binding with a current note needs attention; a job's
// own warning comes first; a clear or a rebind takes it out again.
func TestOpenFailedNoteAttention(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	auto, _ := w.readyFilm(1, "p", "a")
	pick, pickHold := w.pickedFilm(2, "p", "a")
	warned, _ := w.pickedFilm(3, "p", "a")
	listed := func() map[core.RatingKey]bool {
		out := map[core.RatingKey]bool{}
		for _, r := range must(w.s.AttentionPage(ctx, 0, 0, 10, Evidence{Configured: w.configured()})) {
			out[r.TitleKey] = true
		}
		return out
	}
	note := func(k Keep, reason string) {
		t.Helper()
		if _, err := w.s.RecordOpen(ctx, k.ID, k.TitleKey, w.row(k.TitleKey).Revision, laterOpen(), reason); err != nil {
			t.Fatal(err)
		}
	}
	note(auto, "gone")
	if jobs, _, err := w.s.Attention(ctx); err != nil || jobs || len(listed()) != 0 || w.need(auto.TitleKey) != JobNone {
		t.Fatalf("an automatic binding's note needs attention: %v %v %v", jobs, err, listed())
	}
	note(pick, "not-chosen")
	if jobs, _, _ := w.s.Attention(ctx); !jobs || !listed()[pick.TitleKey] || w.need(pick.TitleKey) != needOpenFailed {
		t.Fatalf("a hand pick's note: listed %v need %q", listed(), w.need(pick.TitleKey))
	}
	if row := w.row(pick.TitleKey); row.State.Kind != Ready {
		t.Fatalf("the hand pick left Ready: %+v", row.State)
	}
	// A job that warns keeps its own warning; the title is listed once.
	j := must(w.s.AddJob(ctx, Job{KeepID: warned.ID, TitleKey: warned.TitleKey, Kind: JobAdd}))
	j.Status, j.Outcome = JobFailed, JobExhausted
	must(w.s.UpdateJob(ctx, j))
	note(warned, "gone")
	if w.need(warned.TitleKey) != JobExhausted || len(must(w.s.AttentionPage(ctx, 0, 0, 10, Evidence{Configured: w.configured()}))) != 2 {
		t.Fatalf("a warning job and a note: need %q", w.need(warned.TitleKey))
	}
	// The job's warning ends (a new job looks): the note's stays.
	must(w.s.AddJob(ctx, Job{KeepID: warned.ID, TitleKey: warned.TitleKey, Kind: JobAdd}))
	if w.need(warned.TitleKey) != needOpenFailed {
		t.Fatalf("after the job: need %q", w.need(warned.TitleKey))
	}
	// A successful kept open clears it.
	check(t, func() error {
		_, err := w.s.RecordOpen(ctx, warned.ID, warned.TitleKey, w.row(warned.TitleKey).Revision, laterOpen(), "")
		return err
	}())
	if w.need(warned.TitleKey) != JobNone || listed()[warned.TitleKey] {
		t.Fatalf("after a clear: need %q", w.need(warned.TitleKey))
	}
	// A rebind ends it too, through the writer's own warning refresh.
	w.bind(pick, pickHold, true)
	if w.need(pick.TitleKey) != JobNone || listed()[pick.TitleKey] {
		t.Fatalf("after a rebind: need %q", w.need(pick.TitleKey))
	}
	// A restore computes the warnings again, the note's included.
	note(warned, "refused")
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET job_need=''`))
	tx := must(w.db.BeginTx(ctx, nil))
	defer tx.Rollback()
	var err error
	for cursor, done := "", false; err == nil && !done; {
		cursor, done, err = seedNeeds(store.SQLite)(ctx, tx, cursor)
	}
	check(t, err)
	check(t, tx.Commit())
	if w.need(warned.TitleKey) != needOpenFailed {
		t.Fatalf("after the recompute: need %q", w.need(warned.TitleKey))
	}
}

// Before keep/23 and keep/24 are recorded nothing reads or writes a note.
func TestOpenFailedNoteBeforeMigration(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	// Unrecorded before anything asks (a recorded step is remembered).
	must(w.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='keep' AND version=23`))
	w.account("p", "cred", "a")
	k, _ := w.pickedFilm(1, "p", "a")
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET open_failed='gone',open_failed_revision=revision`))
	s := w.s
	if did, err := s.RecordOpen(ctx, k.ID, k.TitleKey, w.row(k.TitleKey).Revision, laterOpen(), "refused"); err != nil || did {
		t.Fatalf("a write before keep/23: %v %v", did, err)
	}
	page := must(s.Page(ctx, 0, 10, Evidence{Configured: w.configured()}))
	if got := page.Keeps[0].Rows[0].OpenFailed; got != "" {
		t.Fatalf("a read before keep/23: %q", got)
	}
	// Nor does the warning rule read it.
	check(t, s.refreshNeeds(ctx, oneBinding, k.ID, k.TitleKey))
	if got := w.need(k.TitleKey); got != JobNone {
		t.Fatalf("a warning before keep/23: %q", got)
	}
}

// A note reaches the Ready record on both nodes, and its clear on the
// other node does too.
func TestOpenFailedNoteOnTwoNodes(t *testing.T) {
	n := newTwoNodes(t)
	ctx := t.Context()
	n.account("p", "cred", "a")
	k, _ := n.pickedFilm(1, "p", "a")
	n.ma.MarkAll()
	n.mb.MarkAll()
	n.both("built")
	h, ok := n.mb.Lookup(k.TitleKey, AutoSlot)
	if !ok || h.OpenFailed != "" {
		t.Fatalf("before: %+v %v", h, ok)
	}
	if did, err := n.sa.RecordOpen(ctx, k.ID, k.TitleKey, h.BindingRevision, laterOpen(), "gone"); err != nil || !did {
		t.Fatal(did, err)
	}
	if _, ok := n.mb.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("node b still answers the title before reading the note")
	}
	n.both("noted on a")
	if got, _ := n.mb.Lookup(k.TitleKey, AutoSlot); got.OpenFailed != "gone" {
		t.Fatalf("node b reads %q", got.OpenFailed)
	}
	if did, err := n.sb.RecordOpen(ctx, k.ID, k.TitleKey, h.BindingRevision, laterOpen(), ""); err != nil || !did {
		t.Fatal(did, err)
	}
	n.both("cleared on b")
	if got, _ := n.ma.Lookup(k.TitleKey, AutoSlot); got.OpenFailed != "" {
		t.Fatalf("node a reads %q", got.OpenFailed)
	}
	// The same note twice is one write: nothing is marked the second time.
	check(t, func() error {
		_, err := n.sa.RecordOpen(ctx, k.ID, k.TitleKey, h.BindingRevision, laterOpen(), "link")
		return err
	}())
	n.both("noted again")
	if did, err := n.sb.RecordOpen(ctx, k.ID, k.TitleKey, h.BindingRevision, laterOpen(), "link"); err != nil || did {
		t.Fatal(did, err)
	}
	if _, ok := n.ma.Lookup(k.TitleKey, AutoSlot); !ok {
		t.Fatal("an unchanged note marked the title")
	}
}

// openStarted is the stored start of the last outcome.
func (w *readyWorld) openStarted(title core.RatingKey) int64 {
	w.t.Helper()
	var at sql.NullInt64
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT open_started FROM keep_bindings WHERE title_key=?`, title).Scan(&at))
	return at.Int64
}

// The outcome of the open that began last stands, in whatever order the
// outcomes arrive, whether or not they change the note. A stored start that
// the database's clock cannot have given yet gives way to any outcome.
func TestOpenOutcomeOrder(t *testing.T) {
	type outcome struct {
		started int64 // milliseconds from the database's time now
		reason  string
	}
	margin := playNoteMargin.Milliseconds()
	for _, tc := range []struct {
		name     string
		outcomes []outcome
		reason   string
		started  int64
	}{
		{"failed, then opened", []outcome{{-20, "gone"}, {-10, ""}}, "", -10},
		{"opened later, heard first", []outcome{{-10, ""}, {-20, "gone"}}, "", -10},
		{"failed later, heard first", []outcome{{-10, "gone"}, {-20, ""}}, "gone", -10},
		{"another reason later, heard first", []outcome{{-10, "gone"}, {-20, "refused"}}, "gone", -10},
		{"the same reason again keeps the newest start", []outcome{{-30, "gone"}, {-10, "gone"}, {-20, ""}}, "gone", -10},
		{"opened again keeps the newest start", []outcome{{-40, ""}, {-10, ""}, {-20, "gone"}}, "", -10},
		{"the same start again", []outcome{{-10, "gone"}, {-10, ""}}, "gone", -10},
		{"a start inside the margin stands", []outcome{{margin, "gone"}, {-10, ""}}, "gone", margin},
		{"a start past the margin gives way", []outcome{{margin + 1, "gone"}, {-10, ""}}, "", -10},
		{"a start past the margin gives way without a note", []outcome{{margin + 1, ""}, {-10, ""}}, "", -10},
		{"the clock went back a day", []outcome{{24 * 3600 * 1000, "gone"}, {-10, "refused"}, {-20, ""}}, "refused", -10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newReadyWorld(t)
			w.account("p", "cred", "a")
			k, _ := w.readyFilm(1, "p", "a")
			rev := w.row(k.TitleKey).Revision
			now := must(w.s.DatabaseTime(t.Context())).UnixMilli()
			for _, o := range tc.outcomes {
				must(w.s.RecordOpen(t.Context(), k.ID, k.TitleKey, rev, (now+o.started)*1000, o.reason))
			}
			if got := w.row(k.TitleKey).OpenFailed; got != tc.reason {
				t.Errorf("the note says %q, want %q", got, tc.reason)
			}
			if got := w.openStarted(k.TitleKey)/1000 - now; got != tc.started {
				t.Errorf("the stored open began at %d ms, want %d", got, tc.started)
			}
		})
	}
}

// PostgreSQL: the copy opened after an open that failed, and both outcomes
// are written at once. The success waits for the older failure's commit and
// clears its note; it never leaves that note under its own newer start.
func TestOpenOutcomeWaitsForAnOlderOne(t *testing.T) {
	w := newReadyWorld(t)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("SQLite writes one transaction after another")
	}
	ctx := t.Context()
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	rev := w.row(k.TitleKey).Revision
	older, newer := laterOpen(), laterOpen()
	tx := must(w.db.BeginTx(ctx, nil))
	defer tx.Rollback()
	if did, err := w.s.WithTx(tx).RecordOpen(ctx, k.ID, k.TitleKey, rev, older, "gone"); err != nil || !did {
		t.Fatalf("the failure: %v %v", did, err)
	}
	var pid int
	check(t, tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	type result struct {
		did bool
		err error
	}
	done := make(chan result, 1)
	go func() {
		did, err := w.s.RecordOpen(ctx, k.ID, k.TitleKey, rev, newer, "")
		done <- result{did, err}
	}()
	waitFor(t, "the success to wait for the row", func() bool {
		var waiting int
		check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting))
		return waiting > 0
	})
	check(t, tx.Commit())
	if r := <-done; r.err != nil || !r.did {
		t.Errorf("the success: %v %v", r.did, r.err)
	}
	if got := w.row(k.TitleKey).OpenFailed; got != "" {
		t.Errorf("the note says %q after a newer open of the copy", got)
	}
	if got := w.openStarted(k.TitleKey); got != newer {
		t.Errorf("the stored open began at %d, want %d", got, newer)
	}
}

// Without keep/24 no outcome is stored and the notes keep/23 holds are
// still read; an outcome after it orders itself against a row without one.
func TestOpenOutcomeBeforeItsColumn(t *testing.T) {
	db := must(openOlder(t.Context(), 23))
	t.Cleanup(func() { db.Close() })
	title := core.MovieKey(1)
	must(db.ExecContext(t.Context(), `INSERT INTO keep_titles(title_key,created_at,updated_at) VALUES(?,0,0)`, title))
	must(db.ExecContext(t.Context(), `INSERT INTO keep_bindings(keep_id,title_key,open_failed,open_failed_revision,open_failed_at) SELECT id,title_key,'gone',1,1 FROM keep_titles`))
	must(db.ExecContext(t.Context(), `UPDATE keep_bindings SET open_failed_revision=revision`))
	var id, rev int64
	check(t, db.QueryRowContext(t.Context(), `SELECT keep_id,revision FROM keep_bindings`).Scan(&id, &rev))
	noted := func(want string) {
		t.Helper()
		notes := must(fixedStore(db).openFailedNotes(t.Context(), ` WHERE b.keep_id=?`, id))
		if got := notes[[2]int64{id, int64(title)}].reason; got != want {
			t.Fatalf("the note says %q, want %q", got, want)
		}
	}
	if did, err := fixedStore(db).RecordOpen(t.Context(), id, title, rev, 1, ""); err != nil || did {
		t.Fatalf("before keep/24: %v %v", did, err)
	}
	noted("gone")
	check(t, migrateKeep(t, db, 24))
	if did, err := fixedStore(db).RecordOpen(t.Context(), id, title, rev, 1, ""); err != nil || !did {
		t.Fatalf("after keep/24: %v %v", did, err)
	}
	noted("")
}

// noteTime is a server's monotonic clock and the database's, moved by hand.
type noteTime struct {
	mu    sync.Mutex
	mono  time.Duration
	db    time.Time
	query time.Duration // how long a reading takes
	err   error
}

func (c *noteTime) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mono += d
	c.db = c.db.Add(d)
}

func (c *noteTime) set(f func(*noteTime)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

func (c *noteTime) since() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}

func (c *noteTime) store() *Store {
	s := &Store{}
	s.SetDatabaseClock(func(context.Context) (time.Time, error) {
		c.pass(c.query / 2)
		c.mu.Lock()
		at, err := c.db, c.err
		c.mu.Unlock()
		c.pass(c.query / 2)
		return at, err
	})
	return s
}

// The database's time comes from memory: right to half a reading's time, in
// order on one server, from a slow or failed reading never, and following a
// database clock that went back.
func TestNoteClock(t *testing.T) {
	begin := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	at := &noteTime{db: begin, query: 40 * time.Millisecond}
	s := at.store()
	c := &noteClock{since: at.since}
	now := func() int64 { at.mu.Lock(); defer at.mu.Unlock(); return at.db.UnixMicro() }
	if _, ok := c.start(); ok {
		t.Fatal("a start before the first reading")
	}
	at.set(func(c *noteTime) { c.query = noteReadMax + 2*time.Millisecond })
	c.renew(t.Context(), s)
	if _, ok := c.start(); ok {
		t.Fatal("a start from a slow reading")
	}
	at.set(func(c *noteTime) { c.query = noteReadMax })
	c.renew(t.Context(), s)
	first, ok := c.start()
	if !ok || first != now() {
		t.Fatalf("start %d %v, the database says %d", first, ok, now())
	}
	if next, _ := c.start(); next != first+1 {
		t.Fatalf("a second start in the same instant: %d after %d", next, first)
	}
	// Nothing new is read for a while: the monotonic clock carries it.
	at.pass(time.Hour)
	at.set(func(c *noteTime) { c.err = errors.New("away") })
	c.renew(t.Context(), s)
	if got, ok := c.start(); !ok || got != now() {
		t.Fatalf("after an hour: %d %v, the database says %d", got, ok, now())
	}
	at.pass(noteReadingAge)
	if _, ok := c.start(); ok {
		t.Fatal("a start from a reading that is too old")
	}
	at.set(func(c *noteTime) { c.err = nil })
	c.renew(t.Context(), s)
	last, _ := c.start()
	// A step back inside the margin keeps the order on this server; a longer
	// one is followed.
	at.set(func(c *noteTime) { c.db = c.db.Add(-time.Second) })
	c.renew(t.Context(), s)
	if got, _ := c.start(); got != last+1 {
		t.Fatalf("after a small step back: %d after %d", got, last)
	}
	at.set(func(c *noteTime) { c.db = c.db.Add(-time.Hour) })
	c.renew(t.Context(), s)
	if got, _ := c.start(); got != now() {
		t.Fatalf("after an hour back: %d, the database says %d", got, now())
	}
}

// Two servers whose own clocks share nothing agree on the order of their
// opens, and an outcome heard late does not replace a newer one.
func TestPlayNotesOnTwoServers(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	held := Held{KeepID: k.ID, TitleKey: k.TitleKey, BindingRevision: w.row(k.TitleKey).Revision}
	at := &noteTime{db: must(w.s.DatabaseTime(ctx)), query: 20 * time.Millisecond}
	a, b := NewPlayNotes(nil), NewPlayNotes(nil)
	a.clock.since = at.since
	b.clock.since = func() time.Duration { return at.since() + 77*time.Hour }
	a.Clocked(ctx, at.store())
	at.pass(time.Second)
	b.Clocked(ctx, at.store())
	write := func(n *PlayNotes) {
		t.Helper()
		check(t, n.write(ctx, w.s, <-n.ch))
	}
	slow := a.Open(held)
	at.pass(300 * time.Millisecond)
	b.Open(held)("")
	write(b)
	slow("gone")
	write(a)
	if got := w.row(k.TitleKey).OpenFailed; got != "" {
		t.Fatalf("an older failure heard late: %q", got)
	}
	at.pass(300 * time.Millisecond)
	a.Open(held)("gone")
	write(a)
	if got := w.row(k.TitleKey).OpenFailed; got != "gone" {
		t.Fatalf("the newest open failed: %q", got)
	}
}

// Play's hand-off never waits: without the database's time or past a full
// queue it drops; an open whose outcome is not reported leaves nothing.
func TestPlayNotesHandOff(t *testing.T) {
	held := Held{KeepID: 1, TitleKey: core.MovieKey(1), BindingRevision: 1}
	var nilNotes *PlayNotes
	nilNotes.Open(held)("gone") // a server without notes takes nothing
	n := NewPlayNotes(nil)
	n.Open(held)("gone")
	if st := n.Status(); st["unordered"] != 1 || st["queued"] != 0 {
		t.Fatalf("without the database's time: %v", st)
	}
	n.Clocked(t.Context(), (&noteTime{db: time.Now()}).store())
	n.Open(held)
	for range playNoteQueue + 3 {
		n.Open(held)("gone")
	}
	if st := n.Status(); st["queued"] != playNoteQueue || st["dropped"] != 3 {
		t.Fatalf("a full hand-off: %v", st)
	}
}

// The worker writes, of several outcomes waiting for one binding revision,
// the one whose open began last.
func TestPlayNotesRun(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	held := Held{KeepID: k.ID, TitleKey: k.TitleKey, BindingRevision: w.row(k.TitleKey).Revision}
	noted := func(want string) {
		t.Helper()
		if got := w.row(k.TitleKey).OpenFailed; got != want {
			t.Fatalf("the note says %q, want %q", got, want)
		}
	}
	n := NewPlayNotes(nil)
	n.Clocked(ctx, w.s)
	n.Open(held)("refused")
	late := n.Open(held)
	n.Open(held)("gone")
	late("")
	stop := runNotes(t, n, w.s)
	waitFor(t, "the newest written", func() bool { return n.Status()["written"] == 1 })
	noted("gone")
	n.Open(held)("")
	waitFor(t, "the note cleared", func() bool { return n.Status()["cleared"] == 1 })
	stop()
	noted("")
	if st := n.Status(); st["failed"] != 0 || st["dropped"] != 0 {
		t.Fatalf("after the run: %v", st)
	}
}

// runNotes runs n's worker; stop ends it and waits for its end.
func runNotes(t *testing.T, n *PlayNotes, s *Store) (stop func()) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { n.Run(ctx, s); close(done) }()
	return func() { cancel(); <-done }
}

// An outcome that cannot be written has its tries at its own times: another
// one handed over in between, or another one's try, does not use them up.
func TestPlayNotesRetry(t *testing.T) {
	at := &noteTime{db: testEpoch}
	n, waits, fire := NewPlayNotes(nil), make(chan time.Duration), make(chan time.Time)
	n.clock.since = at.since
	n.wait = func(d time.Duration) <-chan time.Time { waits <- d; return fire }
	n.Clocked(t.Context(), at.store())
	hand := func(id int64) { n.Open(Held{KeepID: id, TitleKey: core.MovieKey(1), BindingRevision: 1})("gone") }
	stop := runNotes(t, n, brokenStore(newReadyWorld(t)))
	tried := func(what string, failed uint64, want time.Duration) {
		t.Helper()
		if got := <-waits; got != want {
			t.Fatalf("%s: waits %v, want %v", what, got, want)
		}
		if got := n.Status()["failed"]; got != failed {
			t.Fatalf("%s: %d tries, want %d", what, got, failed)
		}
	}
	hand(1)
	tried("the first at 0 s", 1, 2*time.Second)
	at.pass(time.Second)
	hand(2)
	tried("the second at 1 s", 2, time.Second)
	for _, step := range []struct {
		what         string
		passed, next time.Duration
	}{
		{"the first at 2 s", 1, 1}, {"the second at 3 s", 1, 14}, {"the first at 17 s", 14, 1},
		{"the second at 18 s", 1, 59}, {"the first at 77 s, its last", 59, 1},
	} {
		at.pass(step.passed * time.Second)
		before := n.Status()["failed"]
		fire <- time.Time{}
		tried(step.what, before+1, step.next*time.Second)
	}
	at.pass(time.Second)
	fire <- time.Time{} // the second's last try: nothing is left to wait for
	hand(3)
	tried("a third one starts over", 9, 2*time.Second)
	stop()
}

// An open that finds no reading of the database's clock makes the worker
// take one, so that only its own outcome is lost.
func TestPlayNotesReadTheClockWhenMissing(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	held := Held{KeepID: k.ID, TitleKey: k.TitleKey, BindingRevision: w.row(k.TitleKey).Revision}
	n := NewPlayNotes(nil)
	defer runNotes(t, n, w.s)()
	n.Open(held)("refused")
	waitFor(t, "a reading of the clock", func() bool { return n.clock.read.Load() != nil })
	n.Open(held)("gone")
	waitFor(t, "the next outcome written", func() bool { return n.Status()["written"] == 1 })
	if got := w.row(k.TitleKey).OpenFailed; got != "gone" {
		t.Fatalf("the note says %q", got)
	}
	if st := n.Status(); st["unordered"] != 1 {
		t.Fatalf("status %v", st)
	}
}

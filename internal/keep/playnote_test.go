package keep

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// pickedFilm keeps film n as readyFilm does, bound by a hand pick.
func (w *readyWorld) pickedFilm(n int, provider, fp string) (Keep, Hold) {
	w.t.Helper()
	k, h := w.readyFilm(n, provider, fp)
	ctx := w.t.Context()
	b := must(w.s.Bindings(ctx, k.ID))[0]
	var crc int64
	check(w.t, w.db.QueryRowContext(ctx, `SELECT crc FROM vault_releases WHERE key=?`, h.VaultKey).Scan(&crc))
	b.KeepRevision, b.BoundBy, b.proof = k.Revision, BoundByPick, &torrentProof{h.VaultKey, "movie", 1024, crc}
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
		{"another revision writes nothing", func() (bool, error) { return w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, rev-1, "gone") }, false, ""},
		{"no reason writes nothing", func() (bool, error) { return w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, rev, "") }, false, ""},
		{"first note", func() (bool, error) { return w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, rev, "gone") }, true, "gone"},
		{"the same note again", func() (bool, error) { return w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, rev, "gone") }, false, "gone"},
		{"another reason replaces it", func() (bool, error) { return w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, rev, "refused") }, true, "refused"},
		{"a clear for another revision", func() (bool, error) { return w.s.ClearOpenFailed(ctx, k.ID, k.TitleKey, rev+1) }, false, "refused"},
		{"a clear for its revision", func() (bool, error) { return w.s.ClearOpenFailed(ctx, k.ID, k.TitleKey, rev) }, true, ""},
		{"nothing left to clear", func() (bool, error) { return w.s.ClearOpenFailed(ctx, k.ID, k.TitleKey, rev) }, false, ""},
		{"noted again", func() (bool, error) { return w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, rev, "not-chosen") }, true, "not-chosen"},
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
	if did, err := w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, rev, "gone"); err != nil || did {
		t.Fatalf("a note for the old revision: %v %v", did, err)
	}
	// The old revision's note is left in place and counts for nothing; a
	// late clear for it changes nothing and marks nothing.
	if did, err := w.s.ClearOpenFailed(ctx, k.ID, k.TitleKey, rev); err != nil || did {
		t.Fatalf("a clear for the old revision: %v %v", did, err)
	}
	// A restart reads the stored note back.
	check(t, func() error { _, err := w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, row.Revision, "link"); return err }())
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
		if _, err := w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, w.row(k.TitleKey).Revision, reason); err != nil {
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
		_, err := w.s.ClearOpenFailed(ctx, warned.ID, warned.TitleKey, w.row(warned.TitleKey).Revision)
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

// Before keep/23 is recorded nothing reads or writes a note.
func TestOpenFailedNoteBeforeMigration(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	// Unrecorded before anything asks (a recorded step is remembered).
	must(w.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='keep' AND version=23`))
	w.account("p", "cred", "a")
	k, _ := w.pickedFilm(1, "p", "a")
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET open_failed='gone',open_failed_revision=revision`))
	s := w.s
	if did, err := s.NoteOpenFailed(ctx, k.ID, k.TitleKey, w.row(k.TitleKey).Revision, "refused"); err != nil || did {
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
	if did, err := n.sa.NoteOpenFailed(ctx, k.ID, k.TitleKey, h.BindingRevision, "gone"); err != nil || !did {
		t.Fatal(did, err)
	}
	if _, ok := n.mb.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("node b still answers the title before reading the note")
	}
	n.both("noted on a")
	if got, _ := n.mb.Lookup(k.TitleKey, AutoSlot); got.OpenFailed != "gone" {
		t.Fatalf("node b reads %q", got.OpenFailed)
	}
	if did, err := n.sb.ClearOpenFailed(ctx, k.ID, k.TitleKey, h.BindingRevision); err != nil || !did {
		t.Fatal(did, err)
	}
	n.both("cleared on b")
	if got, _ := n.ma.Lookup(k.TitleKey, AutoSlot); got.OpenFailed != "" {
		t.Fatalf("node a reads %q", got.OpenFailed)
	}
	// The same note twice is one write: nothing is marked the second time.
	check(t, func() error {
		_, err := n.sa.NoteOpenFailed(ctx, k.ID, k.TitleKey, h.BindingRevision, "link")
		return err
	}())
	n.both("noted again")
	if did, err := n.sb.NoteOpenFailed(ctx, k.ID, k.TitleKey, h.BindingRevision, "link"); err != nil || did {
		t.Fatal(did, err)
	}
	if _, ok := n.ma.Lookup(k.TitleKey, AutoSlot); !ok {
		t.Fatal("an unchanged note marked the title")
	}
}

// Play's hand-off never waits: a full one drops; the worker keeps the last
// note of a binding revision; a failing store is counted.
func TestPlayNotes(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	k, _ := w.pickedFilm(1, "p", "a")
	held := Held{KeepID: k.ID, TitleKey: k.TitleKey, BindingRevision: w.row(k.TitleKey).Revision}

	var nilNotes *PlayNotes
	nilNotes.Note(held, "gone") // a server without notes takes nothing

	n := NewPlayNotes(nil)
	for range playNoteQueue + 3 {
		n.Note(held, "gone")
	}
	if st := n.Status(); st["queued"] != playNoteQueue || st["dropped"] != 3 {
		t.Fatalf("a full hand-off: %v", st)
	}
	// One revision's notes taken together leave the last: a clear.
	for range playNoteQueue - 1 {
		<-n.ch
	}
	n.Note(held, "")
	// A stored note makes the first batch's clear visible: that batch is
	// written before anything else is handed over.
	if did, err := w.s.NoteOpenFailed(ctx, k.ID, k.TitleKey, held.BindingRevision, "link"); err != nil || !did {
		t.Fatal(did, err)
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { n.Run(run, w.s); close(done) }()
	waitFor(t, "the first batch written", func() bool { return n.Status()["cleared"] == 1 })
	if st := n.Status(); st["written"] != 0 || w.row(k.TitleKey).OpenFailed != "" {
		t.Fatalf("the first batch: %v %q", st, w.row(k.TitleKey).OpenFailed)
	}
	n.Note(held, "refused")
	waitFor(t, "the note written", func() bool { return n.Status()["written"] == 1 })
	if st := n.Status(); st["cleared"] != 1 || st["failed"] != 0 || w.row(k.TitleKey).OpenFailed != "refused" {
		t.Fatalf("after the run: %v %q", st, w.row(k.TitleKey).OpenFailed)
	}
	n.Note(held, "")
	waitFor(t, "the note cleared", func() bool { return n.Status()["cleared"] == 2 })
	stop()
	<-done

	// A batch is at most playNoteQueue notes, however many are waiting: a
	// long run of one binding revision's notes is written in turns, so the
	// first turn's failure is written before the later clear.
	if _, err := w.s.ClearOpenFailed(ctx, k.ID, k.TitleKey, held.BindingRevision); err != nil {
		t.Fatal(err)
	}
	long := &PlayNotes{ch: make(chan playNote, 40*playNoteQueue)}
	for i := range cap(long.ch) {
		reason := ""
		if i < playNoteQueue {
			reason = "gone"
		}
		long.ch <- playNote{k.ID, k.TitleKey, held.BindingRevision, reason}
	}
	run, stop = context.WithCancel(ctx)
	done = make(chan struct{})
	go func() { long.Run(run, w.s); close(done) }()
	waitFor(t, "the long run taken", func() bool { return len(long.ch) == 0 })
	waitFor(t, "the first turn written, then the clear", func() bool {
		st := long.Status()
		return st["written"] == 1 && st["cleared"] == 1
	})
	stop()
	<-done

	// A store that cannot write is counted, nothing else.
	broken := NewPlayNotes(nil)
	broken.write(ctx, brokenStore(w), playNote{k.ID, k.TitleKey, held.BindingRevision, "gone"})
	if broken.Status()["failed"] != 1 {
		t.Fatalf("a failed write: %v", broken.Status())
	}
}

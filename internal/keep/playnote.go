package keep

import (
	"context"
	"database/sql"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A kept copy that Play could not open leaves a note on the binding
// revision it was about: the reason and when. It is information only:
// nothing Keep or Play decides reads it. It counts only while its revision
// is the binding's, so a rebind, an unbind or a hold move ends it with no
// writer of its own; a successful kept open of that revision clears it.
func init() {
	store.Register("keep", 23, `
ALTER TABLE keep_bindings ADD COLUMN open_failed TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN open_failed_revision BIGINT;
ALTER TABLE keep_bindings ADD COLUMN open_failed_at BIGINT;
`)
}

// needOpenFailed is job_need for a hand-picked binding whose kept copy did
// not open (fillNeeds): the owner picked it, so nothing else replaces it.
const needOpenFailed JobOutcome = "open-failed"

// currentOpenFailed selects, on keep_bindings b, a note about the binding's
// own revision.
const currentOpenFailed = `b.open_failed<>'' AND b.open_failed_revision=b.revision`

// pickOpenFailed is 1 for a hand-picked binding with a current note (b).
const pickOpenFailed = `CASE WHEN b.bound_by='pick' AND ` + currentOpenFailed + ` THEN 1 ELSE 0 END`

// openFailedSQL reads the notes of the bindings a where clause selects,
// followed by ` AND ` + currentOpenFailed.
const openFailedSQL = `SELECT b.keep_id,b.title_key,b.open_failed,COALESCE(b.open_failed_at,0) FROM keep_bindings b`

// openFailedNote is a binding's current note.
type openFailedNote struct {
	reason string
	at     time.Time
}

// openFailedNotes reads the current notes of the bindings where (on
// keep_bindings b, with args) selects; none before keep/23.
func (s *Store) openFailedNotes(ctx context.Context, where string, args ...any) (map[[2]int64]openFailedNote, error) {
	out := map[[2]int64]openFailedNote{}
	if ok, err := s.applied(ctx, "keep", 23); err != nil || !ok {
		return out, err
	}
	err := s.each(ctx, openFailedSQL+where+` AND `+currentOpenFailed, func(rows *sql.Rows) error {
		var id, key, at int64
		var reason string
		err := rows.Scan(&id, &key, &reason, &at)
		out[[2]int64{id, key}] = openFailedNote{reason, fromMS(at)}
		return err
	}, args...)
	return out, err
}

// NoteOpenFailed records that the kept copy of binding (keepID, title) at
// revision did not open, for reason. A binding at another revision, or the
// same note already there, changes nothing; another reason replaces the
// note. It reports whether the binding changed.
func (s *Store) NoteOpenFailed(ctx context.Context, keepID int64, title core.RatingKey, revision int64, reason string) (bool, error) {
	if reason == "" {
		return false, nil
	}
	return s.writeOpenFailed(ctx, keepID, title, func(tx *sql.Tx, now time.Time) (sql.Result, error) {
		return tx.ExecContext(ctx, `UPDATE keep_bindings SET open_failed=?,open_failed_revision=revision,open_failed_at=?
 WHERE keep_id=? AND title_key=? AND revision=? AND (open_failed<>? OR open_failed_revision IS NULL OR open_failed_revision<>revision)`,
			reason, ms(now), keepID, title, revision, reason)
	})
}

// ClearOpenFailed removes the note about revision from binding (keepID,
// title) while revision is still the binding's: its kept copy opened. A
// note left by an older revision counts for nothing and is not touched. It
// reports whether the binding changed.
func (s *Store) ClearOpenFailed(ctx context.Context, keepID int64, title core.RatingKey, revision int64) (bool, error) {
	return s.writeOpenFailed(ctx, keepID, title, func(tx *sql.Tx, _ time.Time) (sql.Result, error) {
		return tx.ExecContext(ctx, `UPDATE keep_bindings SET open_failed='',open_failed_revision=NULL,open_failed_at=NULL
 WHERE keep_id=? AND title_key=? AND revision=? AND open_failed_revision=revision AND open_failed<>''`, keepID, title, revision)
	})
}

// writeOpenFailed runs one note write. Only a changed binding has its
// warning computed again and names its keep to the Ready record. It locks
// that binding row alone.
func (s *Store) writeOpenFailed(ctx context.Context, keepID int64, title core.RatingKey, write func(*sql.Tx, time.Time) (sql.Result, error)) (changedRow bool, err error) {
	if ok, err := s.applied(ctx, "keep", 23); err != nil || !ok {
		return false, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		res, err := write(tx, now)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		changedRow = true
		if err := s.WithTx(tx).refreshNeeds(ctx, oneBinding, keepID, title); err != nil {
			return err
		}
		return s.evidence(ctx, tx, EvidenceKeep(keepID))
	})
	return changedRow && err == nil, err
}

// playNoteQueue bounds the notes Play has handed over and the worker has
// not taken yet; past it a note is dropped (the next kept play notes again).
const playNoteQueue = 32

// playNoteTimeout bounds one note write.
const playNoteTimeout = 10 * time.Second

type playNote struct {
	keepID   int64
	title    core.RatingKey
	revision int64
	reason   string // empty: the kept copy opened
}

// PlayNotes takes the kept-open notes from Play and writes them in the
// background, one node's worth: Play never waits on it and never fails
// because of it. A nil PlayNotes takes nothing.
type PlayNotes struct {
	Log *slog.Logger
	ch  chan playNote

	queued, dropped, written, cleared, failed atomic.Uint64
}

// NewPlayNotes returns an empty hand-off; Run writes what it takes.
func NewPlayNotes(log *slog.Logger) *PlayNotes {
	return &PlayNotes{Log: log, ch: make(chan playNote, playNoteQueue)}
}

// Note hands over, without waiting, that h's kept copy did not open for
// reason, or opened (reason empty). A full hand-off drops it.
func (n *PlayNotes) Note(h Held, reason string) {
	if n == nil || n.ch == nil {
		return
	}
	select {
	case n.ch <- playNote{h.KeepID, h.TitleKey, h.BindingRevision, reason}:
		n.queued.Add(1)
	default:
		n.dropped.Add(1)
	}
}

// Run writes the notes handed over until ctx ends. It takes at most
// playNoteQueue notes at a time; notes for one binding revision taken
// together leave only the last, written in the order first taken. What is
// still handed over when ctx ends is not written: the next kept play notes
// again.
func (n *PlayNotes) Run(ctx context.Context, s *Store) {
	if n == nil || n.ch == nil || s == nil {
		return
	}
	type key struct {
		keepID   int64
		title    core.RatingKey
		revision int64
	}
	for {
		var first playNote
		select {
		case <-ctx.Done():
			return
		case first = <-n.ch:
		}
		pending := map[key]playNote{}
		var order []key
		take := func(p playNote) {
			k := key{p.keepID, p.title, p.revision}
			if _, ok := pending[k]; !ok {
				order = append(order, k)
			}
			pending[k] = p
		}
		take(first)
	drain:
		for range playNoteQueue - 1 {
			select {
			case p := <-n.ch:
				take(p)
			default:
				break drain
			}
		}
		for _, k := range order {
			if ctx.Err() != nil {
				return
			}
			n.write(ctx, s, pending[k])
		}
	}
}

func (n *PlayNotes) write(ctx context.Context, s *Store, p playNote) {
	ctx, cancel := context.WithTimeout(ctx, playNoteTimeout)
	defer cancel()
	var did bool
	var err error
	if p.reason != "" {
		did, err = s.NoteOpenFailed(ctx, p.keepID, p.title, p.revision, p.reason)
	} else {
		did, err = s.ClearOpenFailed(ctx, p.keepID, p.title, p.revision)
	}
	switch {
	case err != nil:
		n.failed.Add(1)
		if n.Log != nil {
			n.Log.Warn("keep: kept-open note not written", "keep", p.keepID, "title", p.title, "err", err)
		}
	case did && p.reason != "":
		n.written.Add(1)
	case did:
		n.cleared.Add(1)
	}
}

// Status reports the notes on this node since start.
func (n *PlayNotes) Status() map[string]uint64 {
	if n == nil {
		return nil
	}
	return map[string]uint64{"queued": n.queued.Load(), "dropped": n.dropped.Load(), "written": n.written.Load(),
		"cleared": n.cleared.Load(), "failed": n.failed.Load()}
}

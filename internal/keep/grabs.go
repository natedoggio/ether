package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// GrabOutcome is how an NZB download ended.
type GrabOutcome string

const (
	// GrabUnclear: it left, and no answer was recorded. After a crash that
	// is all Ether can know, and it stays so.
	GrabUnclear GrabOutcome = ""
	// GrabSaved: the vault has the NZB.
	GrabSaved GrabOutcome = "saved"
	// GrabRefused: the indexer answered without an NZB.
	GrabRefused GrabOutcome = "refused"
	// GrabRejected: the NZB has nothing that can be played.
	GrabRejected GrabOutcome = "rejected"
	// GrabIncomplete: articles of it are known to be gone.
	GrabIncomplete GrabOutcome = "incomplete"
	// GrabWaits: the indexer would not hand it over now. It may leave once
	// more, from SettledAt on, and then never again.
	GrabWaits GrabOutcome = "waits"
)

// GrabReceipt is what Keep remembers of one NZB download, for as long as the
// owner does not unblock the release. Keep does not send that download again,
// but once after GrabWaits.
type GrabReceipt struct {
	ID         string
	IndexerID  string
	Outcome    GrabOutcome
	ContentKey string // the vault's key, once known
	SentAt     time.Time
	SettledAt  time.Time
}

// Grab is the permission for one NZB download, see core.KeepGrab. The
// indexer's client writes its receipt.
type Grab struct {
	ID    string
	store *Store
	job   Job         // the claimed job it is for; none in tests
	alone atomic.Bool // nobody waits for it (Unattended), as its departure finds
	used  atomic.Bool
	last  bool // it left after a GrabWaits: there is no other
	// Known, if it is there, reports whether every server that is up knows what the download
	// is for. It is asked at the departure, which returns ErrOlderServer without that.
	Known func(context.Context) (bool, error)

	// May is asked last before the download leaves, in the transaction it leaves with (in),
	// so after any wait for another download of the release. An error keeps it here.
	May func(ctx context.Context, in *Store) error
}

var errGrabUsed = errors.New("keep: a permission is for one download")

var _ core.KeepGrab = (*Grab)(nil)

// NewGrab makes the permission for one download. Nothing is stored until the
// download leaves.
func (s *Store) NewGrab() *Grab { return &Grab{ID: rand.Text(), store: s} }

// NewGrabFor is NewGrab for the job j as it was claimed. The download leaves
// only while j still runs under that claim, with the settings and the choice
// it had then, and is still permitted; else Depart returns ErrStale. unattended is what
// Store.Unattended said of j, and holds until Depart reads it again.
func (s *Store) NewGrabFor(j Job, unattended bool) *Grab {
	g := s.NewGrab()
	g.job = j
	g.alone.Store(unattended)
	return g
}

// Unattended implements core.KeepGrab.
func (g *Grab) Unattended() bool { return g.alone.Load() }

// Depart implements core.KeepGrab. Like any add it is fenced by its job and
// by the leadership, and it waits for another download of the same release
// that has not committed yet.
func (g *Grab) Depart(ctx context.Context, tx *sql.Tx, indexerID string, releaseIDs []string) error {
	if !g.used.CompareAndSwap(false, true) {
		return errGrabUsed
	}
	names := grabNames(releaseIDs)
	if indexerID == "" || len(names) == 0 {
		return errors.New("keep: a download needs a release")
	}
	if g.Known != nil {
		if knows, err := g.Known(ctx); err != nil || !knows {
			return cmp.Or(err, ErrOlderServer)
		}
	}
	st := g.store.WithTx(tx)
	// The title's rows first, as every writer of Keep locks them.
	if g.job.ID != 0 {
		if err := st.lockClaimed(ctx, tx, g.job); err != nil {
			return err
		}
	}
	at, err := st.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	// A download that had to wait leaves under this receipt.
	where, args, _ := grabWhere(indexerID, releaseIDs)
	res, err := tx.ExecContext(ctx, `UPDATE keep_grabs SET grab_id=?,outcome='',content_key='',sent_at=?,settled_at=0
 WHERE grab_id IN (SELECT grab_id FROM keep_grabs WHERE `+where+` AND outcome=? AND settled_at<=?)`, append(append([]any{g.ID, ms(at)}, args...), GrabWaits, ms(at))...)
	if err != nil {
		return err
	}
	took, err := res.RowsAffected()
	if err != nil {
		return err
	}
	g.last = took > 0
	for _, name := range names {
		res, err := tx.ExecContext(ctx, `INSERT INTO keep_grabs(indexer_id,release_id,grab_id,sent_at) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, indexerID, name, g.ID, ms(at))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			continue
		}
		var by string
		if err := tx.QueryRowContext(ctx, `SELECT grab_id FROM keep_grabs WHERE indexer_id=? AND release_id=?`, indexerID, name).Scan(&by); err != nil {
			return err
		} else if by != g.ID {
			return core.ErrKeepGrabbed
		}
	}
	if err := dispatchLeader(ctx, tx, g.store.pool, g.store.leader, g.store.epoch); err != nil || g.job.ID == 0 {
		return err
	}
	// Asked last, as for an add (BeginDispatch): a show can have been stopped or edited
	// meanwhile, and nothing here locks it. Who wants the title can be another by now too, and
	// that says on whose share of the day it leaves.
	stands, nobody, err := st.Stands(ctx, g.job)
	if err != nil || !stands {
		return cmp.Or(err, ErrStale)
	}
	g.alone.Store(nobody)
	if g.May != nil {
		return g.May(ctx, st)
	}
	return nil
}

// Return implements core.KeepGrab.
func (g *Grab) Return(ctx context.Context, tx *sql.Tx) error { return g.lift(ctx, tx) }

// lift undoes the departure, while nobody has settled it.
func (g *Grab) lift(ctx context.Context, q querier) error {
	if g.last {
		_, err := q.ExecContext(ctx, `UPDATE keep_grabs SET outcome=?,settled_at=sent_at WHERE grab_id=? AND outcome=''`, GrabWaits, g.ID)
		return err
	}
	_, err := q.ExecContext(ctx, `DELETE FROM keep_grabs WHERE grab_id=? AND outcome=''`, g.ID)
	return err
}

// Sent reports whether this download left.
func (g *Grab) Sent(ctx context.Context) (sent bool, err error) {
	err = g.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_grabs WHERE grab_id=?)`, g.ID).Scan(&sent)
	return sent, err
}

// Forget takes the receipt back after an answer that only asked to wait and
// counted nothing. Another download's receipt is not touched.
func (g *Grab) Forget(ctx context.Context) error { return g.lift(ctx, g.store.db) }

// Wait settles a download the indexer would not hand over now: it may leave
// once more, from until on. more is false when this was that once, and the
// release is refused.
func (g *Grab) Wait(ctx context.Context, until time.Time) (more bool, err error) {
	outcome := GrabWaits
	if g.last {
		outcome = GrabRefused
	}
	return !g.last, changed(g.store.db.ExecContext(ctx, `UPDATE keep_grabs SET outcome=?,settled_at=? WHERE grab_id=? AND outcome=''`, outcome, ms(until), g.ID))
}

// lockClaimed locks the rows of the claimed job j and returns ErrStale when
// the claim, the settings or the choice are not those it was claimed with.
func (s *Store) lockClaimed(ctx context.Context, tx *sql.Tx, j Job) error {
	lock := store.ForUpdate(store.DialectOf(s.pool))
	var settings, binding int64
	err := tx.QueryRowContext(ctx, `SELECT revision FROM keep_titles WHERE id=?`+lock, j.KeepID).Scan(&settings)
	var now Job
	if err == nil {
		now, err = s.scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`+lock, j.ID))
	}
	if err == nil {
		err = tx.QueryRowContext(ctx, `SELECT revision FROM keep_bindings WHERE keep_id=? AND title_key=?`+lock, j.KeepID, j.TitleKey).Scan(&binding)
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return ErrStale
	} else if err != nil {
		return err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	if now.KeepID != j.KeepID || now.TitleKey != j.TitleKey || now.Status != JobRunning || now.OwnerNode != j.OwnerNode || ms(now.LeaseUntil) <= ms(at) ||
		now.KeepRevision != j.KeepRevision || now.BindingRevision != j.BindingRevision || now.KeepRevision != settings || now.BindingRevision != binding {
		return ErrStale
	}
	return nil
}

// SettleGrab records how a download ended. A late answer may still come after
// an Unkeep. ErrStale: there is no such receipt, or it says something else.
func (s *Store) SettleGrab(ctx context.Context, grabID string, outcome GrabOutcome, contentKey string) error {
	if outcome == GrabUnclear {
		return errors.New("keep: a download is settled with an outcome")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE keep_grabs SET outcome=?,content_key=?,settled_at=? WHERE grab_id=? AND (outcome='' OR outcome=? AND content_key=?)`,
			outcome, contentKey, ms(at), grabID, outcome, contentKey)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrStale
		}
		return nil
	})
}

// LookupGrab is the receipt of a release at an indexer, found under any of
// its identities, or ErrNotFound.
func (s *Store) LookupGrab(ctx context.Context, indexerID string, releaseIDs []string) (GrabReceipt, error) {
	where, args, ok := grabWhere(indexerID, releaseIDs)
	if !ok {
		return GrabReceipt{}, ErrNotFound
	}
	r := GrabReceipt{IndexerID: indexerID}
	var sent, settled int64
	err := s.db.QueryRowContext(ctx, `SELECT grab_id,outcome,content_key,sent_at,settled_at FROM keep_grabs WHERE `+where+` ORDER BY sent_at DESC,grab_id LIMIT 1`, args...).
		Scan(&r.ID, &r.Outcome, &r.ContentKey, &sent, &settled)
	if errors.Is(err, sql.ErrNoRows) {
		return GrabReceipt{}, ErrNotFound
	}
	if err != nil {
		return GrabReceipt{}, err
	}
	r.SentAt, r.SettledAt = fromMS(sent), fromMS(settled)
	return r, nil
}

// KnownGrab is LookupGrab for a release that is about to be downloaded. The
// receipt learns the names it did not have: the indexer may list the upload
// under those alone later.
func (s *Store) KnownGrab(ctx context.Context, indexerID string, releaseIDs []string) (GrabReceipt, error) {
	r, err := s.LookupGrab(ctx, indexerID, releaseIDs)
	if err != nil {
		return r, err
	}
	names := grabNames(releaseIDs)
	where, args, _ := grabWhere(indexerID, releaseIDs)
	var known int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_grabs WHERE `+where, args...).Scan(&known); err != nil || known == len(names) {
		return r, err
	}
	for _, name := range names { // each by itself: a name another receipt has stays with it
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_grabs(indexer_id,release_id,grab_id,outcome,content_key,sent_at,settled_at)
 SELECT indexer_id,?,grab_id,outcome,content_key,sent_at,settled_at FROM keep_grabs WHERE grab_id=? ORDER BY release_id LIMIT 1
 ON CONFLICT DO NOTHING`, name, r.ID); err != nil {
			return r, err
		}
	}
	return r, nil
}

// ForgetGrabs deletes the receipts of releases at an indexer, each under all
// its identities, so Keep may download them again.
func (s *Store) ForgetGrabs(ctx context.Context, indexerID string, releaseIDs []string) error {
	where, args, ok := grabWhere(indexerID, releaseIDs)
	if !ok {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_grabs WHERE grab_id IN (SELECT grab_id FROM keep_grabs WHERE `+where+`)`, args...)
	return err
}

func grabWhere(indexerID string, releaseIDs []string) (string, []any, bool) {
	names := grabNames(releaseIDs)
	args := []any{indexerID}
	for _, name := range names {
		args = append(args, name)
	}
	return `indexer_id=? AND release_id IN (?` + strings.Repeat(",?", max(0, len(names)-1)) + `)`, args, len(names) > 0
}

// grabNames is what a receipt stores for a release's identities, in one order,
// so that two downloads lock them alike. Each is hashed: an identity that came
// with a request may be an address with a key in it.
func grabNames(ids []string) []string {
	var names []string
	for _, id := range ids {
		if id != "" {
			sum := sha256.Sum256([]byte(id))
			names = append(names, hex.EncodeToString(sum[:]))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

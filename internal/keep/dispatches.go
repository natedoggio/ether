package keep

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A dispatch is Keep's own record of one add it authorized: written before
// the request can leave, so a crash, a lost receipt or a new leader still
// knows that this account may hold this content because of Keep. While it
// is open no second add of the same content goes to the same account. It is
// removed when its outcome is settled; the table holds open rows only.
type Dispatch struct {
	ID string // random, assigned by BeginDispatch

	// Where: Keep's account fingerprint, and the account as the debrid
	// claims record names it.
	ProviderID, ProviderKind, AccountFP, CredentialFP string
	// What: the lower-case v1 info hash, and the canonical selection ("" for
	// the default one). One open row per account and content, whatever the
	// selection.
	ContentKey, Selection  string
	ReleaseID, ReleaseName string
	ReleaseSize            int64
	Private                bool
	Target                 string // the file target of an episode add
	Purpose                string // keep-new or restore
	CachedOnly, Backup     bool

	// Who: the job, as plain values (no cascade: the record outlives an
	// Unkeep), and the request's claim on this installation.
	JobID              int64
	KeepID             int64
	TitleKey           core.RatingKey
	ClaimID, InstallID string
	Node               string
	Epoch              int64

	State            string
	Charged          bool // the send was counted in the job's adds
	ItemKind, ItemID string
	QueueID          string
	Selected         []string // the exact file IDs of the last selection
	SelectCount      int

	AuthorizedAt time.Time // database time
	ReadAt       time.Time // when its next account reading is due
	UpdatedAt    time.Time
}

// Dispatch states. Every row is open: closing removes it.
const (
	DispatchAuthorized = "authorized" // the add may have left
	DispatchSelecting  = "selecting"  // the item is known; a file selection may have left
	DispatchPending    = "pending"    // our item is on the account, not yet usable
)

const (
	// DispatchReadAfter is how long after authorization an account reading
	// must start before it can show that nothing of the add arrived.
	DispatchReadAfter = 60 * time.Second
	// MaxSelections bounds the file selections one dispatch may send, across
	// restarts.
	MaxSelections = 2
)

var (
	// ErrDispatchOpen refuses an add while another is open for the same
	// account and content.
	ErrDispatchOpen = errors.New("keep: an add of this content to this account is open")
	// ErrSendsSpent refuses an add once the job's sends, counted and
	// reserved, reach MaxAdds.
	ErrSendsSpent = errors.New("keep: the job has no add left")
	// ErrSelectionsSpent refuses a selection past MaxSelections.
	ErrSelectionsSpent = errors.New("keep: the dispatch has no file selection left")
)

const dispatchColumns = `dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,selection,release_id,release_name,release_size,private,target,purpose,cached_only,backup,job_id,keep_id,title_key,claim_id,install_id,node,epoch,state,charged,item_kind,item_id,queue_id,selected,select_count,authorized_at,read_at,updated_at`

func scanDispatch(row interface{ Scan(...any) error }) (Dispatch, error) {
	var d Dispatch
	var private, cachedOnly, backup, charged bool
	var selected string
	var authorized, read, updated int64
	err := row.Scan(&d.ID, &d.ProviderID, &d.ProviderKind, &d.AccountFP, &d.CredentialFP, &d.ContentKey, &d.Selection, &d.ReleaseID, &d.ReleaseName, &d.ReleaseSize, &private, &d.Target, &d.Purpose, &cachedOnly, &backup,
		&d.JobID, &d.KeepID, &d.TitleKey, &d.ClaimID, &d.InstallID, &d.Node, &d.Epoch, &d.State, &charged, &d.ItemKind, &d.ItemID, &d.QueueID, &selected, &d.SelectCount, &authorized, &read, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Dispatch{}, ErrNotFound
	}
	if err != nil {
		return Dispatch{}, err
	}
	d.Private, d.CachedOnly, d.Backup, d.Charged = private, cachedOnly, backup, charged
	d.AuthorizedAt, d.ReadAt, d.UpdatedAt = fromMS(authorized), fromMS(read), fromMS(updated)
	return d, json.Unmarshal([]byte(selected), &d.Selected)
}

// BeginDispatch records d before its add may leave, in one short
// transaction with no provider call, and returns it with its ID. The job
// must be running on d.Node with a live lease, with the settings and choice
// revisions it started with, and must have a send left: MaxAdds counts its
// charged adds and its open uncharged dispatches. A second open add of the
// same content to the same account is refused (ErrDispatchOpen). The lease
// and the leadership are checked again after the insert, which may wait on
// another add of the content, and the row carries that later database
// time. Leadership: the epoch of an AsLeader view, else d.Epoch; epoch 0
// only while no node leads (a server without a cluster). It changes no
// job: neither its revision nor its adds.
func (s *Store) BeginDispatch(ctx context.Context, d Dispatch) (Dispatch, error) {
	d.ContentKey = strings.ToLower(d.ContentKey)
	if s.epoch != 0 {
		if s.leader != d.Node || d.Epoch != 0 && d.Epoch != s.epoch {
			return Dispatch{}, ErrNotLeader
		}
		d.Epoch = s.epoch
	}
	if d.Epoch < 0 || !validHash(d.ContentKey) || d.AccountFP == "" || d.CredentialFP == "" || d.ProviderID == "" || d.ProviderKind == "" || d.ClaimID == "" || d.InstallID == "" ||
		d.Node == "" || d.Purpose == "" || d.JobID == 0 || d.ReleaseSize < 0 {
		return Dispatch{}, fmt.Errorf("keep: invalid dispatch")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Dispatch{}, err
	}
	d.ID = hex.EncodeToString(id[:])
	d.State, d.Charged, d.ItemKind, d.ItemID, d.QueueID, d.Selected, d.SelectCount = DispatchAuthorized, false, "", "", "", nil, 0
	var out Dispatch
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		lock := store.ForUpdate(store.DialectOf(s.pool))
		var settings, binding int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM keep_titles WHERE id=?`+lock, d.KeepID).Scan(&settings); err != nil {
			return err
		}
		j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`+lock, d.JobID))
		if err != nil {
			return err
		}
		if j.KeepID != d.KeepID || j.TitleKey != d.TitleKey {
			return ErrStale
		}
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM keep_bindings WHERE keep_id=? AND title_key=?`+lock, j.KeepID, j.TitleKey).Scan(&binding); err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if j.Status != JobRunning || j.OwnerNode != d.Node || ms(j.LeaseUntil) <= ms(at) || j.KeepRevision != settings || j.BindingRevision != binding {
			return ErrStale
		}
		var reserved int
		if err := tx.QueryRowContext(ctx, reservedSQL, j.ID).Scan(&reserved); err != nil {
			return err
		}
		if j.Adds+reserved >= MaxAdds {
			return ErrSendsSpent
		}
		var rowID int64
		err = tx.QueryRowContext(ctx, `INSERT INTO keep_dispatches(`+dispatchColumns+`)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'[]',0,?,?,?) ON CONFLICT(content_key,account_fp) DO NOTHING RETURNING id`,
			d.ID, d.ProviderID, d.ProviderKind, d.AccountFP, d.CredentialFP, d.ContentKey, d.Selection, d.ReleaseID, d.ReleaseName, d.ReleaseSize, store.BoolInt(d.Private), d.Target, d.Purpose, store.BoolInt(d.CachedOnly), store.BoolInt(d.Backup),
			d.JobID, d.KeepID, d.TitleKey, d.ClaimID, d.InstallID, d.Node, d.Epoch, d.State, 0, "", "", "", ms(at), ms(at), ms(at)).Scan(&rowID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDispatchOpen
		}
		if err != nil {
			return err
		}
		// The insert may have waited on another add of the content, and the
		// leadership row on another writer. The time that decides the lease
		// and stamps the row is read after the last statement that can
		// wait: the stamp updates only this transaction's own new row and
		// no unique key, so it waits on nothing.
		if err := dispatchLeader(ctx, tx, s.pool, d.Node, d.Epoch); err != nil {
			return err
		}
		if at, err = st.DatabaseTime(ctx); err != nil {
			return err
		}
		if ms(j.LeaseUntil) <= ms(at) {
			return ErrStale
		}
		out, err = scanDispatch(tx.QueryRowContext(ctx, `UPDATE keep_dispatches SET authorized_at=?,read_at=?,updated_at=? WHERE id=? RETURNING `+dispatchColumns,
			ms(at), ms(at.Add(DispatchReadAfter)), ms(at), rowID))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return Dispatch{}, ErrStale
	}
	return out, err
}

// reservedSQL counts a job's open uncharged dispatches, by job ID alone (a
// title re-key changes the job's title key, not the dispatch's copy).
const reservedSQL = `SELECT COUNT(*) FROM keep_dispatches WHERE job_id=? AND charged=0`

// dispatchLeader fences an add: epoch 0 passes only while no node leads.
// On a PostgreSQL cluster each add or settlement briefly locks the
// leadership row, even when checking that epoch 0 may proceed.
func dispatchLeader(ctx context.Context, tx *sql.Tx, pool *sql.DB, node string, epoch int64) error {
	if epoch != 0 {
		return checkLeader(ctx, tx, pool, node, epoch)
	}
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM cluster_leader WHERE id=1`+store.ForUpdate(store.DialectOf(pool))).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil {
		return ErrNotLeader
	}
	return err
}

// BindSelection records, by dispatch ID, the item a file selection is about
// to go to and its exact file IDs. It does not depend on the title still
// being kept. The item cannot change once recorded, a queued dispatch
// has no item to select on, and at most MaxSelections selections are
// recorded across restarts. It is fenced as BeginDispatch is, by the
// leadership of this view (AsLeader), not the epoch the row was begun
// under: epoch 0 only while no node leads. The database time that stamps
// the row is read after the leadership lock. Whether the job's lease and
// settings still allow the selection is the caller's to check.
func (s *Store) BindSelection(ctx context.Context, dispatchID, itemID string, fileIDs []string) (Dispatch, error) {
	if itemID == "" || len(fileIDs) == 0 || slices.Contains(fileIDs, "") {
		return Dispatch{}, fmt.Errorf("keep: invalid selection")
	}
	files, err := json.Marshal(fileIDs)
	if err != nil {
		return Dispatch{}, err
	}
	var out Dispatch
	err = s.tx(ctx, func(tx *sql.Tx) error {
		d, err := scanDispatch(tx.QueryRowContext(ctx, `SELECT `+dispatchColumns+` FROM keep_dispatches WHERE dispatch_id=?`+store.ForUpdate(store.DialectOf(s.pool)), dispatchID))
		if err != nil {
			return err
		}
		if d.ItemID != "" && d.ItemID != itemID || d.QueueID != "" {
			return ErrStale
		}
		if d.SelectCount >= MaxSelections {
			return ErrSelectionsSpent
		}
		if err := dispatchLeader(ctx, tx, s.pool, s.leader, s.epoch); err != nil {
			return err
		}
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		out, err = scanDispatch(tx.QueryRowContext(ctx, `UPDATE keep_dispatches SET item_id=?,selected=?,select_count=select_count+1,state=?,updated_at=? WHERE dispatch_id=? RETURNING `+dispatchColumns,
			itemID, string(files), DispatchSelecting, ms(at), dispatchID))
		return err
	})
	return out, err
}

// ItemRef names a provider item as the removal gate knows it
// (debrid.KeepRemoval).
type ItemRef struct {
	// ClaimID is the claim of the add whose own item this is: that add's
	// dispatch does not protect it.
	ClaimID      string
	ProviderID   string
	CredentialFP string // the account as the claims record names it
	InfoHash     string // or empty
	ItemID       string // the provider's item ID, or empty
	QueueID      string // a queue entry ID, or empty: its own namespace
	// OnAccount are the configured providers on the same account;
	// Configured every configured provider, nil when not known. Keep
	// records under a provider that is not configured count for every
	// account.
	OnAccount, Configured []string
}

// ItemProtected reports whether Keep still needs the item: an open
// dispatch other than the caller's own, or a bound hold's route, names it,
// its queue entry or its content on the account. The account is matched
// by Keep's account fingerprint as read through any of its providers, so a
// removed or renamed alias still counts. One indexed read; the caller
// treats an error as protected.
func (s *Store) ItemProtected(ctx context.Context, ref ItemRef) (bool, error) {
	if ref.ProviderID == "" || slices.Contains(ref.OnAccount, "") || ref.ItemID == "" && ref.QueueID == "" && ref.InfoHash == "" {
		return false, fmt.Errorf("keep: invalid item")
	}
	q, args := itemProtectedSQL(ref)
	var protected bool
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&protected)
	return protected, err
}

// itemProtectedSQL is ItemProtected's statement: each test starts from one
// index (keep_dispatches_item, _queue, the dispatch key,
// keep_routes_by_item, the hold key).
func itemProtectedSQL(ref ItemRef) (string, []any) {
	on := append([]string{ref.ProviderID}, ref.OnAccount...)
	list := func(ids []string) (string, []any) {
		var args []any
		for _, id := range ids {
			args = append(args, id)
		}
		return `(?` + strings.Repeat(`,?`, len(ids)-1) + `)`, args
	}
	onIn, onArgs := list(on)
	var args []any
	// scope matches a row of table alias t on the account.
	scope := func(t string, credential bool) string {
		q := `(` + t + `.provider_id IN ` + onIn + ` OR ` + t + `.account_fp IN (SELECT a.account_fp FROM keep_account_reads a WHERE a.provider_id IN ` + onIn + `)`
		args = append(append(args, onArgs...), onArgs...)
		if credential {
			q += ` OR ` + t + `.credential_fp=?`
			args = append(args, ref.CredentialFP)
		}
		switch {
		case ref.Configured == nil:
			q += ` OR 1=1`
		case len(ref.Configured) > 0:
			in, a := list(ref.Configured)
			q += ` OR ` + t + `.provider_id NOT IN ` + in
			args = append(args, a...)
		default:
			q += ` OR 1=1`
		}
		return q + `)`
	}
	bound := ` AND EXISTS(SELECT 1 FROM keep_bindings b WHERE b.hold_id=r.hold_id)`
	var tests []string
	if ref.ItemID != "" {
		args = append(args, ref.ItemID, ref.ClaimID)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.item_id=? AND d.item_id<>'' AND d.claim_id<>? AND `+scope("d", true)+`)`)
		args = append(args, ref.ItemID)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_routes r WHERE r.item_id=? AND r.item_id<>'' AND `+scope("r", false)+bound+`)`)
	}
	if ref.QueueID != "" {
		args = append(args, ref.QueueID, ref.ClaimID)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.queue_id=? AND d.queue_id<>'' AND d.claim_id<>? AND `+scope("d", true)+`)`)
	}
	if ref.InfoHash != "" {
		key := strings.ToLower(ref.InfoHash)
		args = append(args, key, ref.ClaimID)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.content_key=? AND d.claim_id<>? AND `+scope("d", true)+`)`)
		args = append(args, key)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_holds h JOIN keep_routes r ON r.hold_id=h.id WHERE h.protocol='torrent' AND h.content_key=? AND `+scope("r", false)+bound+`)`)
	}
	return `SELECT ` + strings.Join(tests, "\n OR "), args
}

// DueCursor continues DueDispatches after the last row it returned.
type DueCursor struct {
	At time.Time
	ID int64
}

// The due read follows the index keep_dispatches_read in order,
// with the page size in the statement and no upper bound, as the job due
// walk does (dueFirstSQL in jobs.go).
const (
	dispatchDueFirst = `SELECT id,read_at,` + dispatchColumns + ` FROM keep_dispatches ORDER BY read_at,id`
	dispatchDueNext  = `SELECT id,read_at,` + dispatchColumns + ` FROM keep_dispatches WHERE (read_at,id)>(?,?) ORDER BY read_at,id`
	dispatchDueSame  = `SELECT id,read_at,` + dispatchColumns + ` FROM keep_dispatches INDEXED BY keep_dispatches_read WHERE read_at=? AND id>? ORDER BY id`
	dispatchDueLater = `SELECT id,read_at,` + dispatchColumns + ` FROM keep_dispatches WHERE read_at>? ORDER BY read_at,id`
)

// DueDispatches returns up to n open dispatches whose account reading is
// due at the database time, earliest first, after the cursor (zero: from
// the start), and the cursor to continue from.
func (s *Store) DueDispatches(ctx context.Context, after DueCursor, n int) ([]Dispatch, DueCursor, error) {
	if n <= 0 {
		return nil, after, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, after, err
	}
	var out []Dispatch
	read := func(query string, args ...any) error {
		rows, err := s.db.QueryContext(ctx, query+limit(n-len(out)), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c DueCursor
			var due int64
			d, err := scanDispatch(dueRow{rows, &c.ID, &due})
			if err != nil {
				return err
			}
			if due > ms(now) {
				return errDueAhead
			}
			c.At = fromMS(due)
			out, after = append(out, d), c
		}
		return rows.Err()
	}
	switch {
	case after.ID == 0:
		err = read(dispatchDueFirst)
	case store.DialectOf(s.pool) == store.Postgres:
		err = read(dispatchDueNext, ms(after.At), after.ID)
	default:
		err = read(dispatchDueSame, ms(after.At), after.ID)
		if err == nil && len(out) < n {
			err = read(dispatchDueLater, ms(after.At))
		}
	}
	if errors.Is(err, errDueAhead) {
		err = nil
	}
	return out, after, err
}

var errDueAhead = errors.New("keep: not due yet")

// dueRow scans the row ID and deadline in front of a dispatch's columns.
type dueRow struct {
	rows    *sql.Rows
	id, due *int64
}

func (r dueRow) Scan(dest ...any) error {
	return r.rows.Scan(append([]any{r.id, r.due}, dest...)...)
}

func validHash(h string) bool {
	if len(h) != 40 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil && h == strings.ToLower(h)
}

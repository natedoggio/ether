package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Configured selects stored torrent evidence, including account identity
// and strict pins. Other sources supply their own preloaded evidence
// (for Usenet, the descriptor and fresh member health).
type Evidence struct {
	Configured map[string]string // provider to current credential fingerprint
	Accounts   map[string]string
	Pins       map[core.RatingKey]Pin
	Payload    func(Hold, Binding) bool
	// Reviewed reads each title's last candidate review time (ReviewedAt),
	// never the list itself.
	Reviewed bool
}

type Page struct {
	Keeps   []Entry
	Counts  map[State]int
	Batches map[string]Progress
}

type Entry struct {
	Keep
	Reasons []Reason
	Rows    []TitleRow
}

type TitleRow struct {
	Binding
	Hold   Hold
	Routes []Route
	Active *Job
	State  State
	Pin    Pin  // the title's pin, read with Evidence.Configured
	PinMet bool // a strict pin names this binding's release
	// ReviewedAt is the title's last candidate review, read with
	// Evidence.Reviewed.
	ReviewedAt time.Time
	// Pick is the binding's latest picked job, active or failed, as a card
	// shows it (pickSummary); nil without one. Read from the job row the
	// row already reads, never from the candidate list.
	Pick *PickSummary
	// PayloadCRC is the bound file's last verified descriptor CRC, read
	// with Evidence.Configured; zero when none is recorded.
	PayloadCRC int64
	// OpenFailed is why Play last could not open this binding revision's
	// kept copy (a held-open reason), and OpenFailedAt when; empty without
	// a note.
	OpenFailed   string
	OpenFailedAt time.Time
}

// ErrPending is a read whose index or backfill an upgrade is still building.
var ErrPending = errors.New("keep: upgrade still building this view")

// List returns up to limit film and episode keeps after the given keep ID.
// Counts and batch progress are of this page's rows and the jobs they show.
func (s Service) List(ctx context.Context, p Principal, after int64, limit int, e Evidence) (Page, error) {
	if !p.allows("sources.view") {
		return Page{}, ErrForbidden
	}
	return s.Store.Page(ctx, after, limit, e)
}

// Page reads a single snapshot in a bounded number of statements even for
// large shows. A caller supplying a transaction controls its isolation.
// At read committed, retry ErrStale if a new ID appears between reads.
func (s *Store) Page(ctx context.Context, after int64, limit int, e Evidence) (page Page, err error) {
	if limit <= 0 {
		return Page{}, nil
	}
	if err = s.snapshot(ctx, func(s *Store) error { return s.readPage(ctx, &page, after, limit, e) }); err != nil {
		page = Page{}
	}
	return page, err
}

// snapshot runs read in one read-only snapshot, unless s already uses a
// caller's transaction.
func (s *Store) snapshot(ctx context.Context, read func(*Store) error) error {
	if s.db != querier(s.pool) {
		return read(s)
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if store.DialectOf(s.pool) == store.Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.pool.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(s.readView(tx))
}

var appliedSteps sync.Map // appliedStep -> struct{}

type appliedStep struct {
	db        weak.Pointer[sql.DB]
	component string
	version   int
}

// applied reports whether the component's versions are recorded, read in
// the store's own transaction. Yes is remembered.
func (s *Store) applied(ctx context.Context, component string, versions ...int) (bool, error) {
	for _, v := range versions {
		key := appliedStep{weak.Make(s.pool), component, v}
		if _, ok := appliedSteps.Load(key); ok {
			continue
		}
		var yes bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`, component, v).Scan(&yes)
		if err != nil || !yes {
			return false, err
		}
		appliedSteps.Store(key, struct{}{})
	}
	return true, nil
}

// jobOutcome is the one rule for what a binding's job (latestJobsSQL) says,
// on cards and in job_need: nothing without the binding's revision; looking
// for an active job without an outcome; a failed job's outcome.
func jobOutcome(j *Job, revision int64) (active *Job, out JobOutcome) {
	switch {
	case j == nil || j.BindingRevision != revision:
		return nil, JobNone
	case j.active():
		return j, cmp.Or(j.Outcome, JobLooking)
	case j.Status == JobFailed:
		return nil, j.Outcome
	}
	return nil, JobNone
}

// latestJobsSQL reads the active job, else the newest, of each binding where
// (on keep_bindings b) selects. PostgreSQL keeps the key lookup lateral: a
// generic plan can hash the whole history for IN.
func latestJobsSQL(d store.Dialect, where string) string {
	const current = `COALESCE(
 (SELECT id FROM keep_jobs WHERE keep_id=b.keep_id AND title_key=b.title_key AND status IN ('queued','running','waiting')),
 (SELECT id FROM keep_jobs WHERE keep_id=b.keep_id AND title_key=b.title_key ORDER BY id DESC LIMIT 1))`
	if d == store.Postgres {
		return `SELECT j.* FROM keep_bindings b CROSS JOIN LATERAL
 (SELECT ` + jobColumns + ` FROM keep_jobs WHERE id=` + current + ` LIMIT 1) j` + where
	}
	return `SELECT ` + jobColumns + ` FROM keep_jobs WHERE id IN (SELECT ` + current + ` FROM keep_bindings b` + where + `)`
}

const oneBinding = ` WHERE b.keep_id=? AND b.title_key=?`

// pageRange reads the page's id range by primary key and keeps only films
// and episodes, before their reasons and jobs are read.
const pageRange = ` BETWEEN ? AND ? AND keep_id IN (SELECT id FROM keep_titles WHERE id BETWEEN ? AND ? AND scope='title')`

func (s *Store) each(ctx context.Context, query string, scan func(*sql.Rows) error, args ...any) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) readPage(ctx context.Context, p *Page, after int64, n int, e Evidence) error {
	if ready, err := s.applied(ctx, "keep", 18); err != nil || !ready {
		return cmp.Or(err, ErrPending)
	}
	err := s.each(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE id>? AND scope='title' ORDER BY id LIMIT ?`, func(rows *sql.Rows) error {
		k, err := scanKeep(rows)
		if err == nil {
			p.Keeps = append(p.Keeps, Entry{Keep: k})
		}
		return err
	}, after, n)
	if err != nil || len(p.Keeps) == 0 {
		return err
	}
	first, last := p.Keeps[0].ID, p.Keeps[len(p.Keeps)-1].ID
	if err = s.readReasons(ctx, p, pageRange, first, last, first, last); err != nil {
		return err
	}
	rows, batches, err := s.readRows(ctx, e, ` WHERE b.keep_id`+strings.Replace(pageRange, "keep_id", "b.keep_id", 1), first, last, first, last)
	if err != nil {
		return err
	}
	p.Counts, p.Batches = map[State]int{}, batches
	for _, row := range rows {
		p.Counts[row.State]++
	}
	return p.attach(rows)
}

// index is each keep's position on the page.
func (p *Page) index() map[int64]int {
	at := map[int64]int{}
	for i, k := range p.Keeps {
		at[k.ID] = i
	}
	return at
}

// attach appends rows, in order, to their keeps on the page.
func (p *Page) attach(rows []TitleRow) error {
	at := p.index()
	for _, row := range rows {
		i, ok := at[row.KeepID]
		if !ok {
			return ErrStale
		}
		p.Keeps[i].Rows = append(p.Keeps[i].Rows, row)
	}
	return nil
}

// readReasons appends, in order, the reasons of the page's keeps where
// (on keep_reasons keep_id, with args) selects.
func (s *Store) readReasons(ctx context.Context, p *Page, where string, args ...any) error {
	at := p.index()
	return s.each(ctx, `SELECT keep_id,reason,source FROM keep_reasons WHERE keep_id`+where+` ORDER BY keep_id,reason,source`, func(rows *sql.Rows) error {
		var id int64
		var r Reason
		if err := rows.Scan(&id, &r.Reason, &r.Source); err != nil {
			return err
		}
		i, ok := at[id]
		if !ok {
			return ErrStale
		}
		p.Keeps[i].Reasons = append(p.Keeps[i].Reasons, r)
		return nil
	}, args...)
}

// readRows reads the title rows of the bindings where (on keep_bindings b,
// with args) selects, in key order, and the progress of the jobs they show.
func (s *Store) readRows(ctx context.Context, e Evidence, where string, args ...any) ([]TitleRow, map[string]Progress, error) {
	each := func(query string, scan func(*sql.Rows) error, extra ...any) error {
		return s.each(ctx, query, scan, append(extra, args...)...)
	}
	bindings, err := s.bindings(ctx, bindingQuery+where+` ORDER BY b.keep_id,b.title_key`, args...)
	if err != nil {
		return nil, nil, err
	}
	heldIDs := `(SELECT hold_id FROM keep_bindings b` + where + `)`
	holds := map[int64]Hold{}
	err = each(`SELECT `+holdColumns+` FROM keep_holds WHERE id IN `+heldIDs, func(rows *sql.Rows) error {
		h, err := scanHold(rows)
		holds[h.ID] = h
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if e.Configured != nil {
		accounts := make(map[string]string, len(e.Accounts))
		maps.Copy(accounts, e.Accounts)
		e.Accounts = accounts
		err = each(`SELECT provider_id,credential_fp,account_fp FROM keep_identities
 WHERE provider_id IN (SELECT provider_id FROM keep_routes WHERE hold_id IN `+heldIDs+`)`, func(rows *sql.Rows) error {
			var provider, credential, fp string
			if err := rows.Scan(&provider, &credential, &fp); err != nil {
				return err
			}
			if configured, ok := e.Configured[provider]; ok && configured != credential {
				delete(e.Accounts, provider)
			} else if credential != "" && configured == credential {
				e.Accounts[provider] = fp
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	routes := map[int64][]Route{}
	err = each(`SELECT hold_id,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at FROM keep_routes WHERE hold_id IN `+heldIDs+` ORDER BY hold_id,provider_id,item_id`, func(rows *sql.Rows) error {
		r, err := scanRoute(rows)
		if err == nil && r.AccountFP != "" && e.Accounts[r.ProviderID] == r.AccountFP {
			routes[r.HoldID] = append(routes[r.HoldID], r)
		}
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	jobs, err := s.jobs(ctx, latestJobsSQL(store.DialectOf(s.pool), where), args...)
	if err != nil {
		return nil, nil, err
	}
	type key struct {
		id    int64
		title core.RatingKey
	}
	// The hold can serve several episodes with different release IDs.
	// A strict pin and a verified frame belong to one binding.
	strict := map[core.RatingKey]string{}
	payload := map[key]bool{}
	crcs := map[key]int64{}
	if e.Configured != nil {
		e.Pins = make(map[core.RatingKey]Pin)
		err = each(`SELECT b.keep_id,b.title_key,p.release_id,p.last_status,v.key,b.payload_crc
 FROM keep_bindings b LEFT JOIN keep_holds h ON h.id=b.hold_id
 LEFT JOIN vault_releases v ON v.key=h.vault_key AND v.kind=h.protocol AND v.crc=b.payload_crc AND v.dead=0 AND v.health<>?
 LEFT JOIN resolver_pins p ON p.rating_key=b.title_key AND p.fallback=0`+where, func(rows *sql.Rows) error {
			var k key
			var pin, status, frame sql.NullString
			var crc sql.NullInt64
			if err := rows.Scan(&k.id, &k.title, &pin, &status, &frame, &crc); err != nil {
				return err
			}
			crcs[k] = crc.Int64
			if pin.Valid {
				e.Pins[k.title] = PinHeld
				switch status.String {
				case "unhealthy", "unavailable", "rejected":
					e.Pins[k.title] = PinUnavailable
				}
				strict[k.title] = pin.String
			}
			payload[k] = frame.Valid
			return nil
		}, vault.HealthDead)
		if err != nil {
			return nil, nil, err
		}
	}
	latest := map[key]*Job{}
	batches := map[string]Progress{}
	for i, j := range jobs {
		latest[key{j.KeepID, j.TitleKey}] = &jobs[i]
		if j.Batch != "" {
			p := batches[j.Batch]
			p.Total++
			p.Adds += j.Adds
			if j.Status == JobDone || j.Status == JobFailed || j.Status == JobCancelled {
				p.Finished++
			}
			batches[j.Batch] = p
		}
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, nil, err
	}
	var reviewed map[[2]int64]time.Time
	if e.Reviewed {
		if reviewed, err = s.reviewedAt(ctx, where, args...); err != nil {
			return nil, nil, err
		}
	}
	notes, err := s.openFailedNotes(ctx, where, args...)
	if err != nil {
		return nil, nil, err
	}
	var out []TitleRow
	for _, b := range bindings {
		row := TitleRow{Binding: b, Hold: holds[b.HoldID], Routes: routes[b.HoldID], ReviewedAt: reviewed[[2]int64{b.KeepID, int64(b.TitleKey)}], PayloadCRC: crcs[key{b.KeepID, b.TitleKey}]}
		note := notes[[2]int64{b.KeepID, int64(b.TitleKey)}]
		row.OpenFailed, row.OpenFailedAt = note.reason, note.at
		in := Input{Bound: b.HoldID != 0, Pin: e.Pins[b.TitleKey], Losses: LossesWithin(b.RecentLosses, now)}
		row.Hold.ReleaseID = b.ReleaseID
		pin, pinned := strict[b.TitleKey]
		row.Pin, row.PinMet = in.Pin, pinned && b.ReleaseID != "" && b.ReleaseID == pin
		switch {
		case pinned && (b.ReleaseID == "" || b.ReleaseID != pin):
			// A strict pin applies to every source.
		case e.Configured != nil && row.Hold.Protocol == core.ProtocolTorrent:
			in.Payload = payload[key{b.KeepID, b.TitleKey}] && row.Hold.VaultKey == string(vault.TorrentKey(row.Hold.ContentKey))
		default:
			in.Payload = row.Hold.VaultKey != "" && e.Payload != nil && e.Payload(row.Hold, b)
		}
		for _, r := range row.Routes {
			in.Routes = append(in.Routes, FileRoute{Status: r.Status, Covers: r.Selection.Covers(b.FilePath)})
		}
		row.Active, in.Job = jobOutcome(latest[key{b.KeepID, b.TitleKey}], b.Revision)
		row.Pick = pickSummary(latest[key{b.KeepID, b.TitleKey}], b.Revision)
		row.State = StateOf(in)
		out = append(out, row)
	}
	return out, batches, nil
}

// needSeed fills job_need for existing bindings after both indexes exist;
// writes keep it from keep/18 and keep/19 on (refreshNeeds).
const needSeed = "keep_job_need"

func init() {
	// The warning a title gives the owner (fillNeeds): its job's, as
	// jobOutcome says, or a hand pick's kept-open note.
	store.Register("keep", 19, `ALTER TABLE keep_bindings ADD COLUMN job_need TEXT NOT NULL DEFAULT '';`)
	store.Register("keep", 20, `CREATE INDEX keep_bindings_attention ON keep_bindings(keep_id,title_key) WHERE job_need<>'';`)
	store.RegisterAfterVersion(needSeed, 1, "keep", 20)
	store.Register(needSeed, 1, "")
	store.RegisterSQLiteChunks(needSeed, 1, seedNeeds(store.SQLite))
	store.RegisterPostgresChunks(needSeed, 1, seedNeeds(store.Postgres))
	// A dump's warnings can be older than the rule: compute each again.
	store.RegisterRestore(needSeed, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE keep_bindings SET job_need='' WHERE job_need<>''`)
			for cursor, done := "", false; err == nil && !done; {
				cursor, done, err = seedNeeds(store.RestoreDialect(ctx))(ctx, tx, cursor)
			}
			return err
		}, nil
	})
}

// seedNeeds fills the next 256 bindings in key order. The first chunk runs
// before the server listens and reads nothing.
func seedNeeds(d store.Dialect) func(context.Context, *sql.Tx, string) (string, bool, error) {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			return "0 0", false, nil
		}
		var from, to [2]int64
		if _, err := fmt.Sscan(cursor, &from[0], &from[1]); err != nil {
			return cursor, false, err
		}
		where, args := ` WHERE (b.keep_id,b.title_key)>(?,?)`, []any{from[0], from[1]}
		err := tx.QueryRowContext(ctx, `SELECT keep_id,title_key FROM keep_bindings WHERE (keep_id,title_key)>(?,?) ORDER BY keep_id,title_key LIMIT 1 OFFSET 255`, args...).Scan(&to[0], &to[1])
		done := errors.Is(err, sql.ErrNoRows)
		if err != nil && !done {
			return cursor, false, err
		} else if !done {
			where, args = where+` AND (b.keep_id,b.title_key)<=(?,?)`, append(args, to[0], to[1])
		}
		return fmt.Sprint(to[0], to[1]), done, fillNeeds(ctx, tx, d, nil, notesRecorded(ctx, tx), where, args...)
	}
}

// refreshNeeds writes job_need for the bindings where selects, in the
// transaction of the last write that can change it: after the jobs, before
// the leadership row.
func (s *Store) refreshNeeds(ctx context.Context, where string, args ...any) error {
	return fillNeeds(ctx, s.db, store.DialectOf(s.pool), func() (bool, error) { return s.applied(ctx, "keep", 18, 19) },
		func() (bool, error) { return s.applied(ctx, "keep", 23) }, where, args...)
}

// notesRecorded reads in q whether keep/23 (the kept-open note) is recorded,
// for the fills that have no store.
func notesRecorded(ctx context.Context, q querier) func() (bool, error) {
	return func() (bool, error) {
		var yes bool
		err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component='keep' AND version=23)`).Scan(&yes)
		return yes, err
	}
}

// refreshJobs is refreshNeeds for the bindings of jobs a bulk write changed,
// locked one at a time in key order across the whole set.
func (s *Store) refreshJobs(ctx context.Context, ids []int64) error {
	var keys [][2]int64
	for part := range slices.Chunk(ids, 256) {
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		err := s.each(ctx, `SELECT keep_id,title_key FROM keep_jobs WHERE id IN (?`+strings.Repeat(`,?`, len(part)-1)+`)`, func(rows *sql.Rows) error {
			var k [2]int64
			err := rows.Scan(&k[0], &k[1])
			keys = append(keys, k)
			return err
		}, args...)
		if err != nil {
			return err
		}
	}
	slices.SortFunc(keys, func(a, b [2]int64) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	for _, k := range slices.Compact(keys) {
		if err := s.refreshNeeds(ctx, oneBinding, k[0], k[1]); err != nil {
			return err
		}
	}
	return nil
}

// fillNeeds locks the bindings in key order and, once ready says the job
// index and the column exist, stores what each one warns, the one rule for
// job_need: its job's outcome if that warns, else, once notes says keep/23
// is recorded, a hand pick's current kept-open note (needOpenFailed).
// The seed (no ready) meets an empty column: it writes warnings only.
func fillNeeds(ctx context.Context, q querier, d store.Dialect, ready, notes func() (bool, error), where string, args ...any) error {
	if ready != nil {
		if ok, err := ready(); err != nil || !ok {
			return err
		}
	}
	noted := `0`
	if ok, err := notes(); err != nil {
		return err
	} else if ok {
		noted = pickOpenFailed
	}
	st := &Store{db: q}
	revisions := map[[2]int64]int64{}
	picked := map[[2]int64]bool{}
	err := st.each(ctx, `SELECT keep_id,title_key,revision,`+noted+` FROM keep_bindings b`+where+` ORDER BY keep_id,title_key`+store.ForUpdate(d), func(rows *sql.Rows) error {
		var k [2]int64
		var revision, note int64
		err := rows.Scan(&k[0], &k[1], &revision, &note)
		revisions[k], picked[k] = revision, note == 1
		return err
	}, args...)
	if err != nil || len(revisions) == 0 {
		return err
	}
	jobs, err := st.jobs(ctx, latestJobsSQL(d, where), args...)
	latest := map[[2]int64]*Job{}
	for i, j := range jobs {
		latest[[2]int64{j.KeepID, int64(j.TitleKey)}] = &jobs[i]
	}
	for k, revision := range revisions {
		_, need := jobOutcome(latest[k], revision)
		if need != JobWaitedTooLong && need != JobSelectionStopped && need != JobExhausted {
			need = JobNone
		}
		if need == JobNone && picked[k] {
			need = needOpenFailed
		}
		if err == nil && (need != JobNone || ready != nil) {
			_, err = q.ExecContext(ctx, `UPDATE keep_bindings SET job_need=? WHERE keep_id=? AND title_key=? AND job_need<>?`, need, k[0], k[1], need)
		}
	}
	return err
}

// attentionSQL reads the first entry of keep_bindings_attention, named on
// SQLite and ordered by its key on PostgreSQL, so stale statistics cannot
// turn it into a scan of every binding.
func attentionSQL(d store.Dialect) string {
	from := `keep_bindings`
	if d == store.SQLite {
		from += ` INDEXED BY keep_bindings_attention`
	}
	return `SELECT (SELECT keep_id FROM ` + from + ` WHERE job_need<>''` + titleScope + ` ORDER BY keep_id,title_key LIMIT 1) IS NOT NULL,EXISTS(SELECT 1 FROM keep_account_freezes)`
}

// titleScope keeps the film and episode keeps Page lists.
const titleScope = ` AND EXISTS(SELECT 1 FROM keep_titles t WHERE t.id=keep_bindings.keep_id AND t.scope='title')`

// attentionKeys seeks keep_bindings_attention in order after one binding.
func attentionKeys(n int) string {
	return `SELECT keep_id,title_key FROM keep_bindings WHERE job_need<>''` + titleScope + ` AND (keep_id,title_key)>(?,?) ORDER BY keep_id,title_key` + limit(n)
}

// attentionRange is one page of keep_bindings_attention, between the key
// before it and its last key: named on SQLite, a bounded range on PostgreSQL.
func attentionRange(d store.Dialect) string {
	if d == store.SQLite {
		return ` WHERE (b.keep_id,b.title_key) IN (SELECT keep_id,title_key FROM keep_bindings INDEXED BY keep_bindings_attention
 WHERE job_need<>'' AND (keep_id,title_key)>(?,?) AND (keep_id,title_key)<=(?,?) AND keep_id BETWEEN ? AND ?)`
	}
	return ` WHERE b.job_need<>'' AND (b.keep_id,b.title_key)>(?,?) AND (b.keep_id,b.title_key)<=(?,?) AND b.keep_id BETWEEN ? AND ?`
}

// attention runs read in one snapshot once the index and the seed exist.
func (s *Store) attention(ctx context.Context, read func(*Store) error) error {
	return s.snapshot(ctx, func(s *Store) error {
		ok, err := s.applied(ctx, "keep", 20)
		if ok {
			ok, err = s.applied(ctx, needSeed, 1)
		}
		if err != nil || !ok {
			return cmp.Or(err, ErrPending)
		}
		return read(s)
	})
}

// Attention reports whether any film or episode keep warns the owner (its
// job, or a hand pick that did not open) and whether any account is frozen. Pins, lost routes and repeated losses show on cards.
func (s *Store) Attention(ctx context.Context) (jobs, frozen bool, err error) {
	err = s.attention(ctx, func(s *Store) error {
		return s.db.QueryRowContext(ctx, attentionSQL(store.DialectOf(s.pool))).Scan(&jobs, &frozen)
	})
	return jobs, frozen, err
}

// AttentionPage returns, read as Page reads them (Ready or a strict pin can
// show instead), up to n titles that warn, after (after, title).
func (s *Store) AttentionPage(ctx context.Context, after int64, title core.RatingKey, n int, e Evidence) ([]TitleRow, error) {
	rows, _, err := s.attentionPage(ctx, after, title, n, e)
	return rows, err
}

// attentionPage is AttentionPage with the progress of the batches its rows show.
func (s *Store) attentionPage(ctx context.Context, after int64, title core.RatingKey, n int, e Evidence) (rows []TitleRow, batches map[string]Progress, err error) {
	if n > 0 {
		err = s.attention(ctx, func(s *Store) error {
			// The page's last key bounds one range of the partial index. A
			// caller's read-committed transaction can see flags change after
			// the keys were read: the page is the keys read, as they hydrate.
			var last [2]int64
			keys := map[[2]int64]bool{}
			err := s.each(ctx, attentionKeys(n), func(rows *sql.Rows) error {
				err := rows.Scan(&last[0], &last[1])
				keys[last] = true
				return err
			}, after, title)
			if err == nil && last[0] != 0 {
				rows, batches, err = s.readRows(ctx, e, attentionRange(store.DialectOf(s.pool)), after, title, last[0], last[1], after, last[0])
			}
			rows = slices.DeleteFunc(rows, func(r TitleRow) bool { return !keys[[2]int64{r.KeepID, int64(r.TitleKey)}] })
			maps.DeleteFunc(batches, func(id string, _ Progress) bool {
				return !slices.ContainsFunc(rows, func(r TitleRow) bool { return r.Active != nil && r.Active.Batch == id })
			})
			return err
		})
	}
	return rows, batches, err
}

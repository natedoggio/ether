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

// UsenetProvider stands for the Usenet providers together: the provider ID
// of a route to a kept NZB, whose account is the set of them
// (usenet.ProviderSet). No configured account can have this name: the settings
// refuse one that begins with a space.
const UsenetProvider = " usenet"

// UsenetProtocol is the protocol of an NZB in what Keep stores and answers.
const UsenetProtocol = "usenet"

// Evidence selects what a title's state is read from. Configured selects
// stored evidence, including account identity and strict pins. Without it
// the caller supplies its own.
type Evidence struct {
	// Configured is each provider's current credential fingerprint and, for
	// UsenetProvider, the present set.
	Configured map[string]string
	Accounts   map[string]string
	Pins       map[core.RatingKey]Pin
	Payload    func(Hold, Binding) bool
	// Reviewed reads each title's last candidate review time (ReviewedAt),
	// never the list itself.
	Reviewed bool
	// StateOnly leaves out of the rows what their State, Active and Story do not need:
	// open adds and failed opens. That a title rests is on its Entry alone (Left).
	StateOnly bool
}

type Page struct {
	Keeps   []Entry
	Counts  map[State]int
	Batches map[string]Progress
}

type Entry struct {
	Keep
	Reasons []Reason
	// Rows are those of a film or episode, one for each version it is kept in, the
	// first one first (versions.go). Lead is the one that speaks for the title.
	Rows []TitleRow
	// Warnings is set for a show: how many of the episodes it alone keeps warn.
	// On the attention list Rows then has the one of them kept first, on the
	// searched list it has none.
	Warnings int
	Sum      *ShowSum // of a show on the searched list
	seasons  map[int]SeasonProgress
	// InVersions is of a show how many of its episodes there are in each version, by its
	// id; nil for a show in one.
	InVersions map[string]SeasonProgress
	here       bool // of a show of which Sum has no episode: there is a copy of one all the same
	// Left: only lists keep it, or its show, that want it no more. What is held of
	// it stays, nothing more is done for it, and it warns of nothing.
	Left bool
}

// Lead is the row that speaks for the title: the first of those that are the furthest
// from Ready. So a title is Ready once it has a copy in every version. It has a row.
func (k Entry) Lead() TitleRow {
	return slices.MinFunc(k.Rows, func(a, b TitleRow) int { return cmp.Compare(a.Status(), b.Status()) })
}

// ReadyVersions is in how many of its versions the title is Ready.
func (k Entry) ReadyVersions() (n int) {
	for _, r := range k.Rows {
		n += store.BoolInt(r.State.Kind == Ready)
	}
	return n
}

type TitleRow struct {
	Binding
	// Version is the further version the row is of, by the household's name for it;
	// empty for the first one.
	Version  string
	Profile  string // the version's
	everHeld bool   // it has or had a copy
	Hold     Hold
	Routes   []Route
	Active   *Job
	// AddOpen: an add of the title is open, so nothing replaces its job
	// (Service.Act). AddSentAt is when Active's own was sent.
	AddOpen   bool
	AddSentAt time.Time
	// ForVersion: its job, also an upgrade, waits for the add of another version of the
	// title (Job.WaitsForVersion).
	ForVersion bool
	State      State
	Pin        Pin  // the title's pin, read with Evidence.Configured
	PinMet     bool // a strict pin names this binding's release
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
	// Warning is what the title gives the owner to see to, whatever its
	// state (a Ready title can have one), and WarningAt since when; empty
	// without one (warn).
	Warning   string
	WarningAt time.Time
	// EndedPick is, of one that was renumbered, the release that a person had picked for
	// it: that ended with it, for nobody can tell which episode it was for.
	EndedPick *PickSummary
	// Story is what the row is about, as far as it is known, and RenumberedAt
	// since when it waits for the owner because that was renumbered; zero if
	// it does not. BlockedBy is the title that is where it should go, if one
	// is.
	Story        Story
	RenumberedAt time.Time
	BlockedBy    core.RatingKey
	// NZB is the title's file in a kept NZB, as it was last looked at; nil for a
	// torrent, and without any Usenet provider.
	NZB *NZBCopy
	// Loss is the title's open loss, nil for none or while it is Ready.
	Loss *TitleLoss
}

// TitleLoss is a title's lost copy that nothing has replaced yet.
type TitleLoss struct {
	Cause string // gone, failed, of an NZB articles, or refused: a person blocked it
	At    time.Time
	Times int    // which loss of the title it was within LossWindow
	Waits string // why it is not put back now; empty while its own job does, or it is about to be
	Next  time.Time
	need  string // lossNeedSQL
}

// repair is what the loss means for the title's state: it waits only where
// something will be tried at a time that is known.
func (l *TitleLoss) repair() Repair {
	switch {
	case l == nil:
		return RepairNone
	case l.Waits == lossAnother:
		return RepairAnother
	case l.Waits == lossNoAccount:
		return RepairLost
	case l.Waits == lossAddsOff && (l.Cause == lossGone || l.Cause == lossRefused):
		return RepairAddsOff
	case l.Waits == "" && l.Cause != lossGone: // nothing is decided for it yet
		return RepairNone
	case slices.Contains([]string{"", lossDaily, lossWait, lossWithPack, lossSearch}, l.Waits):
		return RepairQueued
	}
	return RepairNone
}

// titleLosses reads the open losses of the bindings where (on keep_bindings b)
// selects, by keep.
func (s *Store) titleLosses(ctx context.Context, where string, now time.Time, args ...any) (map[int64]*TitleLoss, error) {
	out, working := map[int64]*TitleLoss{}, map[int64]LostTorrent{}
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return out, err
	}
	if err := s.each(ctx, `SELECT l.keep_id,l.cause,l.at,l.times,COALESCE(l.due,-1),l.why,l.account_fp,l.hold_id,COALESCE(b.hold_id,0),`+lossNeedSQL+` FROM keep_bindings b JOIN keep_losses l ON l.keep_id=b.keep_id AND l.ended IS NULL`+where, func(rows *sql.Rows) error {
		var keep, at, due, hold, bound int64
		var account string
		l := &TitleLoss{}
		err := rows.Scan(&keep, &l.Cause, &at, &l.Times, &due, &l.Waits, &account, &hold, &bound, &l.need)
		switch l.At = fromMS(at); l.Waits {
		case lossWaitLong:
			l.Waits = lossWait
		case lossItsTurn:
			l.Waits = ""
		}
		if l.Cause == lossRefused {
			if hold != bound {
				return err // it has another copy
			}
			if l.Waits == lossBack {
				l.Waits = "" // an older server's word
			}
		}
		switch {
		case due == -1:
			if working[keep] = (LostTorrent{hold, account}); l.Waits != lossAnother {
				l.Waits = ""
			}
		case due > ms(now):
			l.Next = fromMS(due)
		}
		out[keep] = l
		return err
	}, args...); err != nil {
		return out, err
	}
	return out, s.waitingLosses(ctx, out, working, now)
}

// lossJobsSQL selects the jobs at work for titles whose loss waits for one.
// repairs: it puts the torrent back.
const lossJobsSQL = `SELECT l.keep_id,l.hold_id,l.account_fp,j.kind='put-back' AND l.why<>'another' AS repairs,COALESCE(j.due_at,0) FROM keep_losses l JOIN keep_jobs j ON j.keep_id=l.keep_id AND j.status IN ` + activeStatus + ` WHERE l.ended IS NULL AND l.due IS NULL`

// waitingLosses says of the losses whose torrents are in working what job they
// wait for, and when that goes on, if it waits itself: the repair that another
// title of the torrent leads, or else what the title's own job does.
func (s *Store) waitingLosses(ctx context.Context, losses map[int64]*TitleLoss, working map[int64]LostTorrent, now time.Time) error {
	if len(working) == 0 {
		return nil
	}
	type job struct {
		keep int64
		at   time.Time
	}
	leads, own := map[LostTorrent]job{}, map[int64]job{}
	if err := s.each(ctx, lossJobsSQL, func(rows *sql.Rows) error {
		var keep, at int64
		var lost LostTorrent
		var repairs bool
		err := rows.Scan(&keep, &lost.Hold, &lost.Account, &repairs, &at)
		j := job{keep: keep}
		if at > ms(now) {
			j.at = fromMS(at)
		}
		if repairs {
			leads[lost] = j
		} else {
			own[keep] = j
		}
		return err
	}); err != nil {
		return err
	}
	for keep, lost := range working {
		if j, ok := leads[lost]; ok {
			if j.keep != keep {
				losses[keep].Waits, losses[keep].Next = lossWithPack, j.at
			}
		} else if j, ok := own[keep]; ok {
			if losses[keep].Next = j.at; losses[keep].Waits != lossAnother {
				losses[keep].Waits = lossSearch
			}
		}
	}
	return nil
}

// ErrPending is a read whose index or backfill an upgrade is still building.
var ErrPending = errors.New("keep: upgrade still building this view")

// List returns up to limit listed film and episode keeps after the given keep
// ID; an episode that only its show keeps is not listed. Counts and batch
// progress are of this page's rows and the jobs they show.
func (s Service) List(ctx context.Context, p Principal, after int64, limit int, e Evidence) (Page, error) {
	if !p.allows("sources.view") {
		return Page{}, ErrForbidden
	}
	var page Page
	if limit <= 0 {
		return page, nil
	}
	if err := s.Store.snapshot(ctx, func(st *Store) error { return st.readListed(ctx, &page, after, limit, e) }); err != nil {
		return Page{}, err
	}
	return page, nil
}

// Page returns every film and episode keep, listed or not. It reads a single
// snapshot in a bounded number of statements. A caller supplying a transaction
// controls its isolation.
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
// for an active job without an outcome; a failed job's outcome. A season's job
// gives nobody anything to see to, whatever it waits for and whoever closed it:
// the season goes on with another release. The end of one that puts a lost copy
// back says nothing either: its loss does. One that got it another release says that
// none could be added, until the next one begins. An upgrade says nothing at all: the
// title has its copy, whatever becomes of the search for a better one.
func jobOutcome(j *Job, revision int64) (active *Job, out JobOutcome) {
	switch {
	case j == nil || j.BindingRevision != revision:
		return nil, JobNone
	case j.Kind == JobUpgrade:
		return nil, JobNone
	case j.active() && j.Kind == JobSeason && j.Outcome != JobDownloading:
		return j, JobLooking
	case j.OfList() && j.Status != JobParked && j.Outcome == JobNoRelease:
		return j, JobLooking // it carries what its title waited for before
	case j.active():
		return j, cmp.Or(j.Outcome, JobLooking)
	case j.Status == JobFailed && j.Kind == JobSeason:
		return nil, JobNoRelease
	case j.Status == JobFailed && j.Kind == JobPutBack:
		if _, repairs := j.Repairs(); repairs || j.Outcome != JobExhausted {
			return nil, JobNone
		}
		return nil, JobExhausted
	case j.Status == JobFailed:
		return nil, j.Outcome
	}
	return nil, JobNone
}

// latestJobsSQL reads columns of the active job, else the newest, of each
// binding where (on keep_bindings b) selects. PostgreSQL keeps the key lookup lateral: a
// generic plan can hash the whole history for IN.
func latestJobsSQL(d store.Dialect, columns, where string) string {
	const current = `COALESCE(
 (SELECT id FROM keep_jobs WHERE keep_id=b.keep_id AND title_key=b.title_key AND status IN ('queued','running','waiting')),
 (SELECT id FROM keep_jobs WHERE keep_id=b.keep_id AND title_key=b.title_key ORDER BY id DESC LIMIT 1))`
	if d == store.Postgres {
		return `SELECT j.* FROM keep_bindings b CROSS JOIN LATERAL
 (SELECT ` + columns + ` FROM keep_jobs WHERE id=` + current + ` LIMIT 1) j` + where
	}
	return `SELECT ` + columns + ` FROM keep_jobs WHERE id IN (SELECT ` + current + ` FROM keep_bindings b` + where + `)`
}

// openAddsSQL reads the open adds of the keeps some bindings name, by title
// as titleDispatchesSQL reads one title's.
const openAddsSQL = `SELECT d.keep_id,j.title_key,d.job_id,d.authorized_at FROM keep_dispatches d
 JOIN keep_jobs j ON j.id=d.job_id AND j.keep_id=d.keep_id WHERE d.keep_id IN (SELECT keep_id FROM keep_bindings b`

const oneBinding = ` WHERE b.keep_id=? AND b.title_key=?`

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

// pageReady is nil once the steps the title rows are read with are there.
func (s *Store) pageReady(ctx context.Context) error {
	ready, err := s.applied(ctx, "keep", 18, jobColumnsStep, everHeldStep, versionStep)
	if err == nil && ready {
		ready, err = s.applied(ctx, "vault", 26) // vault_members.file_sum
	}
	if err == nil && !ready {
		err = ErrPending
	}
	return err
}

// describedSQL is whether the vault record v describes the file of the binding b in the hold
// h, so that Play can go by it. It takes vault.HealthDead.
const describedSQL = `v.key=h.vault_key AND v.kind=h.protocol AND v.dead=0 AND (h.protocol='usenet' OR v.health<>?)
  AND (h.protocol<>'usenet' AND v.crc=b.payload_crc OR h.protocol='usenet' AND EXISTS(SELECT 1 FROM vault_members m WHERE m.key=v.key AND m.file_sum=b.payload_crc))`

func (s *Store) readPage(ctx context.Context, p *Page, after int64, n int, e Evidence) error {
	if err := s.pageReady(ctx); err != nil {
		return err
	}
	ids, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE id>? AND scope='title' AND version_of IS NULL ORDER BY id LIMIT ?`, after, n)
	if err != nil {
		return err
	}
	return s.readKeeps(ctx, p, ids, e)
}

// readPageRows reads the rows of the page's titles, whose first rows are ids, and counts
// each title once, by the row that speaks for it.
func (s *Store) readPageRows(ctx context.Context, p *Page, e Evidence, ids []int64) error {
	p.Counts, p.Batches = map[State]int{}, map[string]Progress{}
	of := map[int64]int64{}
	in := ` IN (` + marks(len(ids)) + `)`
	if err := s.each(ctx, `SELECT id,COALESCE(version_of,id) FROM keep_titles WHERE title_key IN (SELECT title_key FROM keep_titles WHERE id`+in+`) AND COALESCE(version_of,id)`+in+` AND scope='title' AND has_version=1`, func(rows *sql.Rows) error {
		var id, title int64
		err := rows.Scan(&id, &title)
		of[id] = title
		return err
	}, append(anys(ids), anys(ids)...)...); err != nil || len(of) == 0 { // a show has none
		return err
	}
	rows, batches, err := s.readRows(ctx, e, ` WHERE b.keep_id IN (`+marks(len(of))+`)`, anys(slices.Sorted(maps.Keys(of)))...)
	if err != nil {
		return err
	}
	p.Batches = batches
	if err := p.attach(rows, of); err != nil {
		return err
	}
	for _, k := range p.Keeps {
		if len(k.Rows) > 0 {
			p.Counts[k.Lead().State]++
		}
	}
	return nil
}

// index is each keep's position on the page.
func (p *Page) index() map[int64]int {
	at := map[int64]int{}
	for i, k := range p.Keeps {
		at[k.ID] = i
	}
	return at
}

// attach appends rows, in order, to the titles they are of on the page: a first row has
// a lower id than the further ones of its title.
func (p *Page) attach(rows []TitleRow, of map[int64]int64) error {
	at := p.index()
	for _, row := range rows {
		i, ok := at[of[row.KeepID]]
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
	err := s.each(ctx, `SELECT keep_id,reason,source FROM keep_reasons WHERE keep_id`+where+` ORDER BY keep_id,reason,source`, func(rows *sql.Rows) error {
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
	if err != nil {
		return err
	}
	left, err := s.readIDs(ctx, `SELECT DISTINCT keep_id FROM keep_reasons WHERE keep_id`+where+` AND `+titleRestsSQL("keep_reasons.keep_id"), args...)
	for _, id := range left {
		p.Keeps[at[id]].Left = true
	}
	return err
}

// accountsNow is e.Accounts with the account each configured credential is
// known to belong to, of the identities where selects.
func (s *Store) accountsNow(ctx context.Context, e Evidence, where string, args ...any) (map[string]string, error) {
	accounts := make(map[string]string, len(e.Accounts))
	maps.Copy(accounts, e.Accounts)
	if set := e.Configured[UsenetProvider]; set != "" {
		accounts[UsenetProvider] = set // the set is its own identity
	}
	return accounts, s.each(ctx, `SELECT provider_id,credential_fp,account_fp FROM keep_identities`+where, func(rows *sql.Rows) error {
		var provider, credential, fp string
		if err := rows.Scan(&provider, &credential, &fp); err != nil {
			return err
		}
		if configured, ok := e.Configured[provider]; ok && configured != credential {
			delete(accounts, provider)
		} else if credential != "" && configured == credential {
			accounts[provider] = fp
		}
		return nil
	}, args...)
}

// onAccount is whether r is on an account in use now. A copy on any other,
// removed or replaced, is none.
func (r Route) onAccount(now map[string]string) bool {
	return r.AccountFP != "" && now[r.ProviderID] == r.AccountFP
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
		e.Accounts, err = s.accountsNow(ctx, e, ` WHERE provider_id IN (SELECT provider_id FROM keep_routes WHERE hold_id IN `+heldIDs+`)`, args...)
		if err != nil {
			return nil, nil, err
		}
	}
	routes := map[int64][]Route{}
	err = each(`SELECT hold_id,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at FROM keep_routes WHERE hold_id IN `+heldIDs+` ORDER BY hold_id,provider_id,item_id`, func(rows *sql.Rows) error {
		r, err := scanRoute(rows)
		if err == nil && r.onAccount(e.Accounts) {
			routes[r.HoldID] = append(routes[r.HoldID], r)
		}
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	var posts []int64
	for id, h := range holds {
		if h.Protocol == UsenetProtocol {
			posts = append(posts, id)
		}
	}
	nzbs, err := s.nzbCopies(ctx, posts, e.Accounts[UsenetProvider])
	if err != nil {
		return nil, nil, err
	}
	jobs, err := s.jobs(ctx, latestJobsSQL(store.DialectOf(s.pool), jobColumns, where), args...)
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
 LEFT JOIN vault_releases v ON `+describedSQL+`
 LEFT JOIN resolver_pins p ON p.rating_key=b.title_key AND p.fallback=0`+where, func(rows *sql.Rows) error {
			var k key
			var pin, status, frame sql.NullString
			var crc sql.NullInt64
			if err := rows.Scan(&k.id, &k.title, &pin, &status, &frame, &crc); err != nil {
				return err
			}
			crcs[k] = crc.Int64
			if pin.Valid && !s.pinBlocked(k.title) {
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
		if j.Batch != "" && j.Kind != JobUpgrade { // of which the title says nothing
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
	var notes map[[2]int64]openFailedNote
	if !e.StateOnly {
		if notes, err = s.openFailedNotes(ctx, where, args...); err != nil {
			return nil, nil, err
		}
	}
	sent := map[key]map[int64]time.Time{} // the open adds by job
	open := func(scan func(*sql.Rows) error) error {
		if e.StateOnly {
			return nil
		}
		return each(openAddsSQL+where+`)`, scan)
	}
	err = open(func(rows *sql.Rows) error {
		var k key
		var job int64
		var at any
		if err := rows.Scan(&k.id, &k.title, &job, &at); err != nil {
			return err
		}
		if sent[k] == nil {
			sent[k] = map[int64]time.Time{}
		}
		ms, _ := at.(int64) // a stored time that does not convert is none
		sent[k][job] = fromMS(ms)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	stories, err := s.storyNotes(ctx, where, args...)
	if err != nil {
		return nil, nil, err
	}
	losses, err := s.titleLosses(ctx, where, now, args...)
	if err != nil {
		return nil, nil, err
	}
	type of struct {
		version, profile string
		everHeld, rests  bool
	}
	titles := map[int64]of{}
	rests := titleRestsSQL("COALESCE(k.version_of,k.id)")
	if e.StateOnly {
		rests = `1=0`
	}
	if err := each(`SELECT b.keep_id,CASE WHEN k.version_of IS NULL THEN '' ELSE k.slot END,k.profile,`+everHeldSQL+`,`+rests+` FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id`+where, func(rows *sql.Rows) error {
		var id int64
		var t of
		err := rows.Scan(&id, &t.version, &t.profile, &t.everHeld, &t.rests)
		titles[id] = t
		return err
	}); err != nil {
		return nil, nil, err
	}
	var out []TitleRow
	for _, b := range bindings {
		t := titles[b.KeepID]
		row := TitleRow{Binding: b, Version: t.version, Profile: t.profile, everHeld: t.everHeld, Hold: holds[b.HoldID], Routes: routes[b.HoldID], ReviewedAt: reviewed[[2]int64{b.KeepID, int64(b.TitleKey)}], PayloadCRC: crcs[key{b.KeepID, b.TitleKey}]}
		note := notes[[2]int64{b.KeepID, int64(b.TitleKey)}]
		row.OpenFailed, row.OpenFailedAt = note.reason, note.at
		in := Input{Bound: b.HoldID != 0, Pin: e.Pins[b.TitleKey], Rests: t.rests}
		loss := losses[b.KeepID]
		in.Refused = loss != nil && loss.Cause == lossRefused
		if in.Rests {
			loss = nil // nothing comes of it
		}
		if in.Repair = loss.repair(); loss != nil {
			in.Losses = loss.Times
		}
		story := stories[[2]int64{b.KeepID, int64(b.TitleKey)}]
		row.Story, row.RenumberedAt, row.BlockedBy, in.Renumbered = story.story, story.renumberedAt, story.blockedBy, !story.renumberedAt.IsZero()
		row.Hold.ReleaseID = b.ReleaseID
		pin, pinned := strict[b.TitleKey]
		row.Pin, row.PinMet = in.Pin, pinned && b.ReleaseID != "" && b.ReleaseID == pin
		described := payload[key{b.KeepID, b.TitleKey}] && row.Hold.VaultKey == row.Hold.vaultKey()
		switch {
		case pinned && (b.ReleaseID == "" || b.ReleaseID != pin):
			// A strict pin applies to every source.
		case e.Configured != nil:
			in.Payload = described
		default:
			in.Payload = row.Hold.VaultKey != "" && e.Payload != nil && e.Payload(row.Hold, b)
		}
		if c, ok := nzbs[b.HoldID][NZBItem(b.FilePath)]; ok {
			// Its description in the vault counts as the article that is missing.
			c.Moved = c.Moved && in.Payload
			changed := !described && !c.gone
			if changed && !c.unconfirmed && c.Why != NZBWhyUnproven {
				c.Why = NZBWhyChanged
			}
			row.NZB, in.Unconfirmed = &c, c.unconfirmed || changed
		}
		for _, r := range row.Routes {
			if row.NZB != nil && row.NZB.missed && r.Status != RouteGone && r.ItemID == NZBItem(b.FilePath) {
				continue // it was found, and the last look says otherwise
			}
			in.Routes = append(in.Routes, FileRoute{Status: r.Status, Covers: r.Selection.Covers(b.FilePath)})
		}
		row.Active, in.Job = jobOutcome(latest[key{b.KeepID, b.TitleKey}], b.Revision)
		row.Loss = loss
		if !in.Rests {
			row.warn(latest[key{b.KeepID, b.TitleKey}], in.Job)
		}
		row.Pick = pickSummary(latest[key{b.KeepID, b.TitleKey}], b.Revision)
		if row.State = StateOf(in); row.State.Kind == Ready {
			row.Loss = nil
		}
		adds := sent[key{b.KeepID, b.TitleKey}]
		if row.AddOpen = len(adds) > 0; row.Active != nil {
			row.AddSentAt = adds[row.Active.ID]
		}
		if j := latest[key{b.KeepID, b.TitleKey}]; j != nil && !row.AddOpen {
			row.ForVersion = j.WaitsForVersion(now)
		}
		out = append(out, row)
	}
	return out, batches, nil
}

// warn sets what the title gives the owner to see to, by the rule of
// job_need (fillNeeds): its job's end, else that it was renumbered, else that it
// was lost again and again or cannot be put back, else a hand pick that did not
// open.
func (r *TitleRow) warn(j *Job, out JobOutcome) {
	if bonus(out, r.Version != "", r.everHeld) {
		return
	}
	switch out {
	case JobExhausted:
		r.Warning = needNames[NeedNothingAdded]
	case JobWaitedTooLong:
		r.Warning = needNames[NeedAccountFullPaused]
	case JobSelectionStopped:
		r.Warning = needNames[NeedSelectFiles]
	default:
		switch {
		case out == JobNone && !r.RenumberedAt.IsZero():
			r.Warning, r.WarningAt, r.EndedPick = needNames[NeedRenumbered], r.RenumberedAt, endedPick(j)
		case r.Loss != nil && r.Loss.need == string(JobWaitedTooLong):
			r.Warning, r.WarningAt = needNames[NeedAccountFullPaused], r.Loss.At
		case r.Loss != nil && r.Loss.need != "":
			r.Warning, r.WarningAt = r.Loss.need, r.Loss.At
		case r.OpenFailed != "" && r.BoundBy == BoundByPick:
			r.Warning, r.WarningAt = string(needOpenFailed), r.OpenFailedAt
		}
		return
	}
	r.WarningAt = j.UpdatedAt
}

// bonus reports whether the end of a job says nothing to see to: that of a further
// version there never was a copy of. The title has its first version, or nothing says
// that there is any of this one. Once it had a copy, it is like any other.
func bonus(out JobOutcome, further, everHeld bool) bool {
	return out == JobExhausted && further && !everHeld
}

// needSeed fills job_need for existing bindings after both indexes exist;
// writes keep it from keep/18 and keep/19 on (refreshNeeds). Both run while
// later steps of Keep's schema may still be missing, so they read
// needColumns only.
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
			var err error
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
		_, err = fillNeeds(ctx, tx, d, nil, recorded(ctx, tx, 23), recorded(ctx, tx, renumberStep), recorded(ctx, tx, lossStep), recorded(ctx, tx, everHeldStep, versionStep), where, args...)
		return fmt.Sprint(to[0], to[1]), done, err
	}
}

// CheckNeeds corrects the stored warnings of the next 256 bindings after
// cursor (empty at first), in a leader's transaction, and reports whether
// they were the last. A server from before keep/19 changes jobs without
// their warnings, on either side of the seed, so each new leader checks them
// all once. ErrPending until the columns are there.
func (s *Store) CheckNeeds(ctx context.Context, cursor string) (next string, done bool, err error) {
	if ok, err := s.applied(ctx, "keep", 18, 19); err != nil || !ok {
		return cursor, false, cmp.Or(err, ErrPending)
	}
	err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		next, done, err = seedNeeds(store.DialectOf(s.pool))(ctx, tx, cursor)
		return err
	})
	if err != nil {
		return cursor, false, err
	}
	return next, done, nil
}

// refreshNeeds writes job_need for the bindings where selects, in the
// transaction of the last write that can change it: after the jobs, before
// the leadership row.
func (s *Store) refreshNeeds(ctx context.Context, where string, args ...any) error {
	_, err := s.needsMoved(ctx, where, args...)
	return err
}

// needsMoved is refreshNeeds, and reports whether a warning changed.
func (s *Store) needsMoved(ctx context.Context, where string, args ...any) (bool, error) {
	if id, ok := args[0].(int64); ok && where == oneBinding {
		s.touchKeep(id)
	}
	moved, err := fillNeeds(ctx, s.db, store.DialectOf(s.pool), func() (bool, error) { return s.applied(ctx, "keep", 18, 19) },
		func() (bool, error) { return s.applied(ctx, "keep", 23) }, func() (bool, error) { return s.applied(ctx, "keep", renumberStep) }, func() (bool, error) { return s.lossesKnown(ctx) },
		func() (bool, error) { return s.applied(ctx, "keep", everHeldStep, versionStep) }, where, args...)
	if moved {
		s.tellList() // also of a title that has no row there
	}
	return moved, err
}

// recorded reads in q whether a step of Keep's is recorded (keep/23, the
// kept-open note; keep/30, the renumbered mark), for the fills that have no
// store.
func recorded(ctx context.Context, q querier, versions ...int) func() (bool, error) {
	return func() (bool, error) {
		var n int
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE component='keep' AND version IN (`+marks(len(versions))+`)`, anys(versions)...).Scan(&n)
		return n == len(versions), err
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

// needColumns is what jobOutcome reads of a job, all from keep/1. A column
// a later step adds must not come in here: it would stop the seed, and with
// it the upgrade, of a database that has not reached that step.
const needColumns = `keep_id,title_key,binding_revision,kind,status,outcome,resume_release`

// fillNeeds locks the bindings in key order and, once ready says the job
// index and the column exist, stores what each one warns, wherever that
// differs from what is stored: its job's outcome if that warns, else, once
// marked says keep/30 is recorded, that it was renumbered (needRenumbered), else
// once losses says keep/42 is, what its loss gives to see to (lossNeedSQL), also
// with a job at work, else, once notes says keep/23 is recorded, a hand pick's
// current kept-open note (needOpenFailed), else nothing. A title that nothing wants
// any more (restsSQL) warns of nothing, and once versions says that is recorded neither
// does a first row that stands for none, or a further version that has nothing to say
// (bonus). It is the one rule for job_need. moved: one of them changed.
func fillNeeds(ctx context.Context, q querier, d store.Dialect, ready, notes, marked, losses, versions func() (bool, error), where string, args ...any) (moved bool, err error) {
	if ready != nil {
		if ok, err := ready(); err != nil || !ok {
			return false, err
		}
	}
	noted := `0`
	if ok, err := notes(); err != nil {
		return false, err
	} else if ok {
		noted = pickOpenFailed
	}
	renumbered := `0`
	if ok, err := marked(); err != nil {
		return false, err
	} else if ok {
		renumbered = `CASE WHEN ` + currentRenumbered + ` THEN 1 ELSE 0 END`
	}
	lost := `''`
	if ok, err := losses(); err != nil {
		return false, err
	} else if ok {
		lost = lossNeedSQL
	}
	rests, further := titleRestsSQL("b.keep_id"), `0,1`
	if ok, err := versions(); err != nil {
		return false, err
	} else if ok {
		rests = `(SELECT vt.has_version FROM keep_titles vt WHERE vt.id=b.keep_id)=0 OR ` + restsSQL("b.keep_id")
		further = `CASE WHEN ` + titleSQL("b.keep_id") + `=b.keep_id THEN 0 ELSE 1 END,CASE WHEN ` + everHeldSQL + ` THEN 1 ELSE 0 END`
	}
	st := &Store{db: q}
	type binding struct {
		revision          int64
		need              JobOutcome
		noted             bool
		moved             bool
		lost              JobOutcome
		rests             bool
		further, everHeld bool
	}
	bindings := map[[2]int64]binding{}
	err = st.each(ctx, `SELECT keep_id,title_key,revision,job_need,`+noted+`,`+renumbered+`,`+lost+`,CASE WHEN `+rests+` THEN 1 ELSE 0 END,`+further+` FROM keep_bindings b`+where+` ORDER BY keep_id,title_key`+store.ForUpdate(d), func(rows *sql.Rows) error {
		var k [2]int64
		var b binding
		var note, moved, rests int64
		err := rows.Scan(&k[0], &k[1], &b.revision, &b.need, &note, &moved, &b.lost, &rests, &b.further, &b.everHeld)
		b.noted, b.moved, b.rests = note == 1, moved == 1, rests == 1
		bindings[k] = b
		return err
	}, args...)
	if err != nil || len(bindings) == 0 {
		return false, err
	}
	latest := map[[2]int64]*Job{}
	err = st.each(ctx, latestJobsSQL(d, needColumns, where), func(rows *sql.Rows) error {
		var j Job
		err := rows.Scan(&j.KeepID, &j.TitleKey, &j.BindingRevision, &j.Kind, &j.Status, &j.Outcome, &j.ResumeRelease)
		latest[[2]int64{j.KeepID, int64(j.TitleKey)}] = &j
		return err
	}, args...)
	for k, b := range bindings {
		_, need := jobOutcome(latest[k], b.revision)
		idle := need == JobNone
		if need != JobWaitedTooLong && need != JobSelectionStopped && need != JobExhausted || bonus(need, b.further, b.everHeld) {
			need = JobNone
		}
		if idle && b.moved {
			need = needRenumbered
		}
		if need == JobNone {
			need = b.lost
		}
		if need == JobNone && b.noted {
			need = needOpenFailed
		}
		if b.rests {
			need = JobNone
		}
		if err == nil && need != b.need {
			_, err = q.ExecContext(ctx, `UPDATE keep_bindings SET job_need=? WHERE keep_id=? AND title_key=?`, need, k[0], k[1])
			moved = true
		}
	}
	return moved, err
}

// attentionSQL reads the first entry of keep_bindings_attention, named on
// SQLite and ordered by its key on PostgreSQL, so stale statistics cannot
// turn it into a scan of every binding.
func attentionSQL(d store.Dialect) string {
	from := `keep_bindings`
	if d == store.SQLite {
		from += ` INDEXED BY keep_bindings_attention`
	}
	return `SELECT (SELECT keep_id FROM ` + from + ` WHERE job_need<>''` + titleScope + ` ORDER BY keep_id,title_key LIMIT 1) IS NOT NULL`
}

// titleScope keeps the film and episode keeps Page lists.
const titleScope = ` AND EXISTS(SELECT 1 FROM keep_titles t WHERE t.id=keep_bindings.keep_id AND t.scope='title')`

// attentionKeys seeks the listed titles of keep_bindings_attention whose first row warns,
// in order after one binding.
func attentionKeys(n int) string {
	return `SELECT keep_id,title_key FROM keep_bindings WHERE job_need<>'' AND EXISTS(SELECT 1 FROM keep_titles t WHERE t.id=keep_bindings.keep_id AND t.scope='title' AND t.version_of IS NULL) AND ` + titleListedSQL("keep_bindings.keep_id") + ` AND (keep_id,title_key)>(?,?) ORDER BY keep_id,title_key` + limit(n)
}

// anyVersionSQL is whether any title is kept in a further version.
const anyVersionSQL = `SELECT EXISTS(SELECT 1 FROM keep_titles WHERE version_of IS NOT NULL)`

// attentionVersions reads, by their titles after one, the first of the further versions
// of listed titles that warn, from all warnings as attentionShows does.
func attentionVersions(d store.Dialect, n int) string {
	title := titleSQL("b.keep_id")
	return `SELECT ` + title + `,b.title_key,MIN(b.keep_id) FROM ` + attentionFrom(d) + `
 WHERE b.job_need<>'' AND ` + title + `>? AND ` + title + `<>b.keep_id AND ` + listedSQL("b.keep_id") + ` GROUP BY 1,2 ORDER BY 1` + limit(n)
}

// attentionFrom is all bindings b that warn (job_need), from their index.
func attentionFrom(d store.Dialect) string {
	if d == store.SQLite {
		return `keep_bindings b INDEXED BY keep_bindings_attention`
	}
	return `keep_bindings b`
}

// attentionShows counts, by show, the unlisted episodes that warn, in whatever versions.
// It starts from keep_bindings_attention (SQLite keeps the order of a CROSS JOIN): a show
// without any costs nothing.
func attentionShows(d store.Dialect) string {
	return `SELECT r.source,MIN(b.keep_id),COUNT(DISTINCT r.keep_id) FROM ` + attentionFrom(d) + ` CROSS JOIN keep_reasons r
 WHERE b.job_need<>'' AND r.keep_id=` + titleSQL("b.keep_id") + ` AND ` + showOnlySQL + ` GROUP BY r.source`
}

// attentionRows selects the rows of an attention page of n keeps.
func attentionRows(n int) string {
	return ` WHERE b.keep_id IN (` + marks(n) + `) AND b.job_need<>''`
}

// AttentionRow is a place on the attention list: a listed title that warns, with the
// first of its versions that does, or a show some of whose unlisted episodes warn, with
// the row of one of them.
type AttentionRow struct {
	TitleRow
	Keep     int64 // the title's keep, or the show's: where the list goes on after
	Warnings int   // of a show, how many warn; the row is of the one kept first
}

// attentionPlaces are up to n places after (after, title), in the order of the
// keeps, with only the keep of the row they show. A title has the place of its first
// row, whichever version warns, and a show that of its own keep.
func (s *Store) attentionPlaces(ctx context.Context, after int64, title core.RatingKey, n int) (out []AttentionRow, err error) {
	if err := s.each(ctx, attentionKeys(n), func(rows *sql.Rows) error {
		var r AttentionRow
		err := rows.Scan(&r.Keep, &r.TitleKey)
		r.KeepID = r.Keep
		out = append(out, r)
		return err
	}, after, title); err != nil {
		return nil, err
	}
	if out, err = s.versionPlaces(ctx, out, after, n); err != nil {
		return nil, err
	}
	// Counting a show's episodes takes every warning there is: only a
	// household with a show pays for that. Before the index is built no show
	// can keep one, and telling that would take every reason there is.
	any, err := s.applied(ctx, "keep", showReasonsStep)
	if err == nil && any {
		err = s.db.QueryRowContext(ctx, anyShowEpisodeSQL).Scan(&any)
	}
	if err != nil || !any {
		return out[:min(n, len(out))], err
	}
	shows := map[int64]AttentionRow{}
	if err := s.each(ctx, attentionShows(store.DialectOf(s.pool)), func(rows *sql.Rows) error {
		var source string
		var r AttentionRow
		if err := rows.Scan(&source, &r.KeepID, &r.Warnings); err != nil {
			return err
		}
		if r.Keep = ShowOf([]Reason{{ReasonMonitor, source}}); r.Keep > after {
			shows[r.Keep] = r
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// A show that is gone, whose episodes are still to go, has no place.
	for part := range slices.Chunk(slices.Sorted(maps.Keys(shows)), 256) {
		if err := s.each(ctx, `SELECT id FROM keep_titles WHERE scope='show' AND id IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			out = append(out, shows[id])
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out, func(a, b AttentionRow) int { return cmp.Compare(a.Keep, b.Keep) })
	return out[:min(n, len(out))], nil
}

// versionPlaces adds the places of titles of which only a further version warns. Before
// the step is recorded there is none.
func (s *Store) versionPlaces(ctx context.Context, places []AttentionRow, after int64, n int) ([]AttentionRow, error) {
	any, err := s.applied(ctx, "keep", versionIndexStep)
	if err == nil && any {
		err = s.db.QueryRowContext(ctx, anyVersionSQL).Scan(&any)
	}
	if err != nil || !any {
		return places, err
	}
	there := map[int64]bool{}
	for _, p := range places {
		there[p.Keep] = true
	}
	err = s.each(ctx, attentionVersions(store.DialectOf(s.pool), n), func(rows *sql.Rows) error {
		var r AttentionRow
		err := rows.Scan(&r.Keep, &r.TitleKey, &r.KeepID)
		if !there[r.Keep] {
			places = append(places, r)
		}
		return err
	}, after)
	slices.SortFunc(places, func(a, b AttentionRow) int { return cmp.Compare(a.Keep, b.Keep) })
	return places, err
}

// attention runs read in one snapshot once the index, the seed and the
// columns its rows show exist.
func (s *Store) attention(ctx context.Context, read func(*Store) error) error {
	return s.snapshot(ctx, func(s *Store) error {
		ok, err := s.applied(ctx, "keep", 20, jobColumnsStep, versionStep)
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
	return s.AttentionFor(ctx, nil)
}

// AttentionFor is Attention with the credentials configured now, by which an
// account counts as in use (freezes).
func (s *Store) AttentionFor(ctx context.Context, configured map[string]string) (jobs, frozen bool, err error) {
	err = s.attention(ctx, func(s *Store) error {
		if err := s.db.QueryRowContext(ctx, attentionSQL(store.DialectOf(s.pool))).Scan(&jobs); err != nil {
			return err
		}
		list, err := s.freezes(ctx, configured)
		frozen = len(list) > 0
		return err
	})
	return jobs, frozen, err
}

// AttentionPage returns, read as Page reads them (Ready or a strict pin can
// show instead), up to n places of the attention list after (after, title).
func (s *Store) AttentionPage(ctx context.Context, after int64, title core.RatingKey, n int, e Evidence) ([]AttentionRow, error) {
	rows, _, err := s.attentionPage(ctx, after, title, n, e)
	return rows, err
}

// attentionPage is AttentionPage with the progress of the batches its rows show.
func (s *Store) attentionPage(ctx context.Context, after int64, title core.RatingKey, n int, e Evidence) (out []AttentionRow, batches map[string]Progress, err error) {
	if n <= 0 {
		return nil, nil, nil
	}
	err = s.attention(ctx, func(s *Store) error {
		places, err := s.attentionPlaces(ctx, after, title, n)
		if err != nil || len(places) == 0 {
			return err
		}
		ids := make([]any, len(places))
		for i, p := range places {
			ids[i] = p.KeepID
		}
		var read []TitleRow
		if read, batches, err = s.readRows(ctx, e, attentionRows(len(ids)), ids...); err != nil {
			return err
		}
		// A caller's read-committed transaction can see flags change after
		// the places were read: the page is those, as far as they hydrate.
		of := make(map[int64]TitleRow, len(read))
		for _, r := range read {
			of[r.KeepID] = r
		}
		for _, p := range places {
			if r, ok := of[p.KeepID]; ok {
				p.TitleRow = r
				out = append(out, p)
			}
		}
		maps.DeleteFunc(batches, func(id string, _ Progress) bool {
			return !slices.ContainsFunc(out, func(r AttentionRow) bool { return r.Active != nil && r.Active.Batch == id })
		})
		return nil
	})
	return out, batches, err
}

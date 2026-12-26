package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

// DebridAccounts serves the owner's care of debrid accounts: backups, and the
// one job, a restore or a clean-up, that may run on this server. All belong to
// this server: the files to its data directory, the job to its memory.
//
// It alone offers plans and takes them. While a job runs, it has its plan to
// itself and no other is offered; what a restore leaves is offered again, with
// a new token, when it ends.
//
// mu is held for what is in memory only. File work, the audit log and the
// provider come outside it, so that the state and the stop always answer.
type DebridAccounts struct {
	// Cleanup is what a clean-up has to ask the rest of the server. Without it
	// there is none.
	Cleanup CleanupHost

	backups  *AccountBackups
	accounts accountChecks
	cleaner  accountCleaner
	// start runs work that outlives a request, until the server stops.
	start func(func(context.Context)) bool
	audit accountAudit
	log   *slog.Logger
	// pause waits for d, or ends early with the context's error.
	pause func(ctx context.Context, d time.Duration) error

	// note is held to write or dismiss the note of a job, and never by who
	// holds mu.
	note sync.Mutex

	mu       sync.Mutex
	jobs     map[jobKind]*jobRun         // of each kind the one that runs, or ran last
	previews map[string]*cleanupSnapshot // of the clean-up, by account
}

// accountAudit is the audit log (auditlog.Store).
type accountAudit interface {
	Add(context.Context, auditlog.Entry) error
	Record(auditlog.Entry)
}

// accountChecks is what a page can be told before it asks for anything
// (debrid.Service).
type accountChecks interface {
	Accounts() []debrid.AccountRef
	CanList(providerID string) error
	RestoreReady(providerID string) error
	RestoreNeedsAgreement(providerID string) bool
}

// NewDebridAccounts returns the care of s's accounts. start must cancel the
// work's context when the server stops, and wait for the work.
func NewDebridAccounts(dataDir string, s *debrid.Service, start func(func(context.Context)) bool, audit *auditlog.Store, log *slog.Logger) *DebridAccounts {
	return &DebridAccounts{backups: NewAccountBackups(dataDir, s), accounts: s, cleaner: s, start: start, audit: audit, log: log, pause: pauseFor}
}

func pauseFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// accountName is the name of an account in use, "" of any other.
func (d *DebridAccounts) accountName(id string) string {
	for _, a := range d.accounts.Accounts() {
		if a.ID == id {
			return shortAccountName(a.Name)
		}
	}
	return ""
}

// shortAccountName keeps a name from filling an entry of the audit log.
func shortAccountName(name string) string {
	if len(name) > maxAccountName {
		name = strings.ToValidUTF8(name[:maxAccountName], "")
	}
	return name
}

type jobKind string

const (
	jobRestore jobKind = "restore"
	jobCleanup jobKind = "cleanup"
)

// running and crashed are a job's errors, by its kind.
func (k jobKind) running() error {
	if k == jobCleanup {
		return errCleanupRunning
	}
	return errRestoreRunning
}

func (k jobKind) crashed() error {
	if k == jobCleanup {
		return errCleanupCrashed
	}
	return errRestoreCrashed
}

type jobState string

const (
	jobNone     jobState = "none"     // since the server started
	jobRunning  jobState = "running"  // it works on the account, or is about to
	jobWaiting  jobState = "waiting"  // until goesOn, then it runs again
	jobStopping jobState = "stopping" // the owner stopped it; its last request ends
	jobFinished jobState = "finished" // every chosen row is decided
	jobStopped  jobState = "stopped"  // by the owner, with rows left; switching the clean-up off stops it too
	jobFailed   jobState = "failed"   // by err
	// jobInterrupted: the server ended while it ran. Nothing goes on.
	jobInterrupted jobState = "interrupted"
)

// jobStatus is what is known of a job.
type jobStatus struct {
	kind              jobKind
	state             jobState
	provider, account string // the account's id and its name
	started, ended    time.Time
	goesOn            time.Time
	chosen            int
	// counted: what follows is known. After a restart it is not.
	counted         bool
	sent, remaining int
	outcomes        map[string]int // of the chosen rows
	mayDownload     bool           // a restore's: the agreement in force
	token           string         // a restore's: to go on with, while it is good
	expires         time.Time
	err             error
	unrecorded      *jobRow // the row whose change could not be recorded
	backup          string  // a clean-up's: of its items
}

// jobRow is a row of the plan or the preview with its index.
type jobRow struct {
	index int
	AccountRestoreRow
	cleanup cleanupRowState // of a clean-up
}

// jobRun is one job, through all its waits. DebridAccounts.mu guards it.
type jobRun struct {
	jobStatus
	rows   map[int]AccountRestoreRow // the chosen ones, by their index in the plan or the preview
	chosen []int                     // those indexes, in order
	cancel context.CancelFunc
	logged map[int]string // what the audit log says of a row
	// cleanup is what a clean-up knows of its rows besides.
	cleanup map[int]cleanupRowState
}

func newJobRun(kind jobKind, provider, account string, now time.Time) *jobRun {
	return &jobRun{rows: map[int]AccountRestoreRow{}, logged: map[int]string{}, jobStatus: jobStatus{kind: kind, state: jobRunning, provider: provider, account: account, started: now,
		counted: true, outcomes: map[string]int{}}}
}

func (r *jobRun) active() bool {
	return r != nil && (r.state == jobRunning || r.state == jobWaiting || r.state == jobStopping)
}

func (r *jobRun) row(i int) jobRow { return jobRow{i, r.rows[i], r.cleanup[i]} }

const (
	// jobIdleRuns ends a job that ran this often in a row, about four hours,
	// without sending or deciding anything: a row can stay open for good.
	jobIdleRuns = 60
	// jobIdleWait is the longest wait added to the one a run asked for.
	jobIdleWait = 4 * time.Minute
)

var (
	errRestoreRunning = errors.New("a restore is running on this server")
	errJobIdle        = errors.New("nothing about the rows that are left has changed for hours")
	errServerStopping = errors.New("the server is stopping")
	errJobUnmarked    = errors.New("the work could not be noted in the data directory")
	// errJobUnrecorded stays without the write's error, which could read as
	// one that passes.
	errJobUnrecorded = errors.New("a change to the account could not be recorded")
)

// busy says which job runs, nil when none does. mu is held.
func (d *DebridAccounts) busy() error {
	for kind, r := range d.jobs {
		if r.active() {
			return kind.running()
		}
	}
	return nil
}

// idle is the job of the kind that ran last, and busy.
func (d *DebridAccounts) idle(kind jobKind) (*jobRun, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.jobs[kind], d.busy()
}

// take makes r the job that runs. back takes that back. mu is held for both.
func (d *DebridAccounts) take(r *jobRun) (back func()) {
	before := d.jobs[r.kind]
	if d.jobs == nil {
		d.jobs = map[jobKind]*jobRun{}
	}
	d.jobs[r.kind] = r
	return func() { d.jobs[r.kind] = before }
}

// jobWork is what the jobs do in their own way.
type jobWork struct {
	// pass works on the open rows once. A wait is not an error: goesOn says when
	// to go on.
	pass func(ctx context.Context) (goesOn time.Time, err error)
	// left counts what was sent and the rows still open.
	left func() (sent, open int)
	// offer gives a token to go on with, "" for none.
	offer func(ended time.Time, err error) string
}

// launch starts the job r, which was taken, and returns once it is noted.
// When it does not begin, undo is called.
func (d *DebridAccounts) launch(r *jobRun, access Access, undo func(), work jobWork) (status jobStatus, err error) {
	// The worker has its answer whatever happens here: the job, or nil.
	accepted := make(chan func(context.Context), 1)
	begun, left := false, false // left: the worker is gone; d.mu guards it
	defer func() {
		if !begun {
			undo()
			accepted <- nil
		}
	}()
	if !d.start(func(ctx context.Context) {
		select {
		case run := <-accepted:
			if run != nil {
				run(ctx)
			}
			return
		case <-ctx.Done():
		}
		// The server stops. It does not wait for the note.
		d.mu.Lock()
		left = true
		d.mu.Unlock()
		select {
		case run := <-accepted: // before left was set
			if run != nil {
				run(ctx)
			}
		default:
		}
	}) {
		return jobStatus{}, errServerStopping
	}
	if err := d.mark(r); err != nil {
		return jobStatus{}, err
	}
	d.mu.Lock()
	if begun = !left; begun {
		status = d.status(r)
		accepted <- func(ctx context.Context) { d.run(ctx, access, r, work) }
	}
	d.mu.Unlock()
	if !begun {
		d.unmark(r.kind) // nothing was sent
		return jobStatus{}, errServerStopping
	}
	return status, nil
}

// Stop ends the restore that runs, or the note of one the server's end
// interrupted. What was put back stays.
func (d *DebridAccounts) Stop() jobStatus { return d.stop(jobRestore) }

func (d *DebridAccounts) stop(kind jobKind) jobStatus {
	d.mu.Lock()
	r := d.jobs[kind]
	if r.active() {
		r.state = jobStopping
		if r.cancel != nil {
			r.cancel()
		}
	}
	d.mu.Unlock()
	if r == nil {
		d.dismiss(kind)
	}
	return d.jobStatus(kind)
}

// endWait stops a job that waits. One that works is left to end by itself.
func (d *DebridAccounts) endWait(kind jobKind) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r := d.jobs[kind]; r != nil && r.state == jobWaiting {
		r.state = jobStopping
		r.cancel()
	}
}

// dismiss removes the note an earlier start of the server left. While
// somebody else is at the note there is nothing to dismiss: a job begins.
func (d *DebridAccounts) dismiss(kind jobKind) {
	if !d.note.TryLock() {
		return
	}
	defer d.note.Unlock()
	if last, _ := d.idle(kind); last == nil {
		d.unmark(kind)
	}
}

// Status is what is known of the restore that runs or ran last.
func (d *DebridAccounts) Status() jobStatus { return d.jobStatus(jobRestore) }

func (d *DebridAccounts) jobStatus(kind jobKind) jobStatus {
	noted := jobStatus{kind: kind, state: jobNone}
	if last, _ := d.idle(kind); last == nil {
		noted = d.marked(kind)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.jobs[kind] == nil {
		return noted
	}
	return d.status(d.jobs[kind])
}

// status is what is known of a job, with d.mu held.
func (d *DebridAccounts) status(r *jobRun) jobStatus {
	out := r.jobStatus
	out.outcomes = maps.Clone(out.outcomes)
	if out.token != "" {
		var good bool
		if out.expires, good = d.backups.expires(out.token); !good {
			out.token = ""
		}
	}
	return out
}

// Rows are up to limit chosen rows of the restore after index after, and
// whether more follow.
func (d *DebridAccounts) Rows(after, limit int) (rows []jobRow, more bool) {
	return d.jobRows(jobRestore, after, limit)
}

func (d *DebridAccounts) jobRows(kind jobKind, after, limit int) (rows []jobRow, more bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := d.jobs[kind]
	if r == nil {
		return nil, false
	}
	from, found := slices.BinarySearch(r.chosen, after)
	if found {
		from++
	}
	left := r.chosen[from:]
	for _, i := range left[:min(limit, len(left))] {
		rows = append(rows, r.row(i))
	}
	return rows, len(left) > len(rows)
}

// run works through the job and all its waits.
func (d *DebridAccounts) run(ctx context.Context, access Access, r *jobRun, work jobWork) {
	server := ctx
	// The job is the owner's who asked for it; that request is over.
	ctx, cancel := context.WithCancel(context.WithValue(ctx, accessKey{}, access))
	defer cancel()
	err := r.kind.crashed() // unless passes returns
	defer func() { d.end(r, work, server.Err() != nil, err) }()
	d.mu.Lock()
	r.cancel = cancel
	if r.state == jobStopping {
		cancel()
	}
	d.mu.Unlock()
	err = d.passes(ctx, r, work)
}

// passes works on the rows, and again after each wait, until every row is
// decided or something lasting stops it.
func (d *DebridAccounts) passes(ctx context.Context, r *jobRun, work jobWork) error {
	for idle, sent, left := 0, -1, -1; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		goesOn, err := work.pass(ctx)
		nowSent, open := work.left()
		if err != nil || open == 0 {
			return err
		}
		if idle++; nowSent != sent || open != left {
			idle, sent, left = 0, nowSent, open
		}
		if idle >= jobIdleRuns {
			return errJobIdle
		}
		if idle > 0 {
			goesOn = goesOn.Add(min(debrid.RestoreRetry<<min(idle-1, 8), jobIdleWait))
		}
		d.wait(r, jobRunning, jobWaiting, goesOn)
		if err := d.pause(ctx, goesOn.Sub(d.backups.now())); err != nil {
			return err
		}
		d.wait(r, jobWaiting, jobRunning, time.Time{})
	}
}

// wait moves a run from one state to the other, unless it was stopped.
func (d *DebridAccounts) wait(r *jobRun, from, to jobState, goesOn time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.state == from {
		r.state, r.goesOn = to, goesOn
	}
}

// end settles a job and offers what it left. When the server ends it, its note
// stays: the next start of the server tells of it. Others read the log, and an error can
// say what the service said of a torrent: of a restore the log has its code alone, and the
// rows that are left have the reason.
func (d *DebridAccounts) end(r *jobRun, work jobWork, server bool, err error) {
	if !server {
		d.unmark(r.kind) // before another job can begin and write its own
	}
	if state, err, left := d.settle(r, work, server, err); state == jobFailed {
		p := problemOf(err)
		why := []any{"component", "admin", "work", string(r.kind), "provider", r.account, "left", left, "code", p.Code}
		if r.kind == jobCleanup && p.status == http.StatusInternalServerError {
			why = append(why, "err", err) // this server's own trouble, for which the answer names the log
		}
		d.log.Warn("Debrid account work ended early", why...)
	}
}

func (d *DebridAccounts) settle(r *jobRun, work jobWork, server bool, err error) (state jobState, why error, left int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	stopped := r.state == jobStopping || errors.Is(err, debrid.ErrCleanupOff)
	// The last request of a clean-up may have done nothing: that is not an end
	// like any other.
	unclear := r.kind == jobCleanup && err != nil && r.outcomes[string(debrid.CleanupUnclear)] > 0
	r.cancel, r.ended, r.goesOn = nil, d.backups.now(), time.Time{}
	switch {
	case server:
		// Also with every row decided: a request cut off here is unclear.
		r.state = jobInterrupted
		return r.state, nil, r.remaining
	case errors.Is(err, r.kind.crashed()) || errors.Is(err, errJobUnrecorded):
		r.state, r.err = jobFailed, err
	case r.remaining == 0 && !unclear:
		// Every row has its outcome, whatever else went wrong.
		r.state = jobFinished
	case stopped:
		r.state = jobStopped
	default:
		r.state, r.err = jobFailed, err
	}
	if work.offer != nil {
		r.token = work.offer(r.ended, err)
	}
	return r.state, r.err, r.remaining
}

// stepped takes in what became of a row. before is what the audit log says of
// it, known whether it says anything.
func (d *DebridAccounts) stepped(r *jobRun, i int, row AccountRestoreRow, sent, open bool) (before string, known bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if old := r.rows[i].Outcome; r.outcomes[old] > 1 {
		r.outcomes[old]--
	} else {
		delete(r.outcomes, old)
	}
	r.outcomes[row.Outcome]++
	r.rows[i] = row
	if sent {
		r.sent++
	}
	if !open {
		r.remaining--
	}
	before, known = r.logged[i]
	return before, known
}

// tell leaves an entry about row i in the audit log. It is written before the
// next request; without it the job ends.
func (d *DebridAccounts) tell(ctx context.Context, access Access, r *jobRun, i int, entry auditlog.Entry) error {
	entry.Category, entry.Actor, entry.ActorID = "provider", "owner", access.OwnerID
	// Also when the job is stopped right now.
	ctx, cancel := context.WithTimeout(store.WithBackgroundDB(context.WithoutCancel(ctx)), 5*time.Second)
	defer cancel()
	var err error
	if len(entry.Details) > auditlog.MaxDetailsBytes {
		err = errors.New("the entry is too large") // the log would leave the details out
	} else if err = d.audit.Add(ctx, entry); err != nil {
		d.audit.Record(entry) // the log's own writer may still manage
	}
	if err != nil {
		d.log.Warn("Debrid account work could not write to the audit log", "component", "admin", "work", string(r.kind), "provider", r.account, "err", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		r.logged[i] = r.rows[i].Outcome
		return nil
	}
	row := r.row(i)
	r.unrecorded = &row
	return errJobUnrecorded
}

// jobMark is the note of a job under way in the data directory. It goes when
// the job ends, so one that is left tells of a job that the server's end
// interrupted.
type jobMark struct {
	Provider string    `json:"provider"`
	Started  time.Time `json:"started"`
	Chosen   int       `json:"chosen"`
	Backup   string    `json:"backup,omitempty"` // a clean-up's
}

const maxJobMark = 4 << 10

// readJobMark is the one rule for a note, for who writes it and who reads it.
func readJobMark(data []byte) (m jobMark, ok bool) {
	return m, len(data) <= maxJobMark && json.Unmarshal(data, &m) == nil && m.Provider != "" && m.Chosen >= 1 && m.Chosen <= maxAccountRows && !m.Started.IsZero()
}

// markPath is "" when the server has no data directory.
func (d *DebridAccounts) markPath(kind jobKind) string {
	if d.backups.dir == "" {
		return ""
	}
	return filepath.Join(d.backups.dir, string(kind)+"-under-way")
}

// mark notes that r is under way. A note that could not be read later is an
// error too. An older note stays unless the new one is written.
func (d *DebridAccounts) mark(r *jobRun) error {
	d.note.Lock()
	defer d.note.Unlock()
	path := d.markPath(r.kind)
	data, err := json.Marshal(jobMark{r.provider, r.started, len(r.chosen), r.backup})
	if err == nil {
		if _, ok := readJobMark(data); path == "" || !ok {
			err = errors.New("there is no place for it, or it is too large")
		}
	}
	if err == nil {
		if err = os.MkdirAll(d.backups.dir, 0o700); err == nil {
			err = d.backups.write(path, data)
		}
	}
	if err != nil {
		d.log.Warn("Debrid account work could not be noted", "component", "admin", "work", string(r.kind), "err", err)
		return errJobUnmarked
	}
	return nil
}

func (d *DebridAccounts) unmark(kind jobKind) {
	path := d.markPath(kind)
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.log.Warn("The note of debrid account work could not be removed", "component", "admin", "work", string(kind), "err", err)
	}
}

// marked is what a server that has run no job of the kind yet can say. A note
// that cannot be read still tells that there was one.
func (d *DebridAccounts) marked(kind jobKind) jobStatus {
	out := jobStatus{kind: kind, state: jobNone}
	path := d.markPath(kind)
	if path == "" {
		return out
	}
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return out
	}
	out.state = jobInterrupted
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxJobMark {
		return out
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	m, ok := readJobMark(data)
	if !ok {
		return out
	}
	out.provider, out.account, out.started, out.chosen = m.Provider, cmp.Or(d.accountName(m.Provider), m.Provider), m.Started, m.Chosen
	out.backup = m.Backup
	return out
}

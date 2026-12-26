package keep

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var (
	// ErrNotFound is a keep, job or account read that does not exist.
	ErrNotFound = errors.New("keep: not found")
	// ErrStale is a write based on a revision another writer replaced.
	ErrStale = errors.New("keep: changed since it was read")
	// ErrAlreadyKept is an Add with settings that differ from the saved keep.
	ErrAlreadyKept = errors.New("keep: title is already kept with different settings")
	// ErrInvalidJob is a job no write may store. Met on a stored job, no
	// claim can ever succeed: for example a job a late publication took
	// over the add cap.
	ErrInvalidJob = errors.New("keep: invalid job")
	// ErrNotLeader is a runner write refused because another node has led
	// since this one took its leadership epoch.
	ErrNotLeader = fmt.Errorf("keep: no longer the cluster leader: %w", ErrStale)
)

// Scope is what a keep covers.
type Scope string

const (
	ScopeTitle Scope = "title" // one film or episode
	ScopeShow  Scope = "show"  // a whole show
)

// scopeOf is what a keep of key covers.
func scopeOf(key core.RatingKey) Scope {
	if key.Kind() == core.KindShow {
		return ScopeShow
	}
	return ScopeTitle
}

// AutoSlot is the slot of a title's first row, which a Keep press makes, and the name of
// the version it stands for (versions.go).
const AutoSlot = core.KeepFirstVersion

// Keep is one kept title in one slot, which it has for as long as it is kept.
type Keep struct {
	ID              int64
	TitleKey        core.RatingKey
	Scope           Scope
	Slot            string
	Profile         string
	Monitor         json.RawMessage
	TargetProviders []string
	Revision        int64
	CreatedAt       time.Time
	UpdatedAt       time.Time

	// Versions are those a title that nobody keeps yet is kept in from now on; nil for
	// the first one alone, with Profile. One that is kept stays in its own, whoever
	// keeps it as well. It is not read.
	Versions []Version
	chosen   bool  // a person chose them for it, and not the household for all
	unready  error // why it cannot be kept in them now
	// Several says that the title has rows of further versions. Get and Find read it.
	Several bool

	story Story // the episode a Keep press is for
}

const (
	ReasonOwner   = "owner"   // a person; the source is their ID
	ReasonList    = "list"    // a list; the source is its ID (keep_lists)
	ReasonLeft    = "left"    // a list that wants it no more, and keeps what is held of it
	ReasonRequest = "request" // somebody asked and it was approved; the source is who asked
)

// Reason is why a title is kept.
type Reason struct {
	Reason string // e.g. "owner"
	Source string // who or what asked, when it matters
}

// Hold is one release Ether chose, shared by every keep it fills.
type Hold struct {
	ID         int64
	ReleaseID  string
	Protocol   string
	ContentKey string
	Size       int64
	Selections []Selection
	VaultKey   string
	Name       string
	CreatedAt  time.Time
	VerifiedAt time.Time
}

// BoundBy is what made a hold a keep's current choice.
type BoundBy string

const (
	BoundByAdd      BoundBy = "add"      // a verified add at keep time
	BoundByPick     BoundBy = "pick"     // an interactive choice, distinct from a strict pin
	BoundByMatch    BoundBy = "match"    // an item already on an account
	BoundByDelivery BoundBy = "delivery" // it played
)

// Binding is a keep's current hold for its title. A show has none.
type Binding struct {
	ReleaseID       string      // the chosen release of this file, even when the content is shared
	proof           *frameProof // only supplied by a fresh file check
	Unproven        bool        // told once, not stored: articles are denied that may be there
	KeepID          int64
	TitleKey        core.RatingKey
	HoldID          int64 // zero while unbound
	KeepRevision    int64
	Revision        int64
	HistoryRevision int64
	RecentLosses    []time.Time
	PutBacks        int
	FilePath        string
	FileSize        int64
	BoundBy         BoundBy
	BoundAt         time.Time
	// Better comes with the choice of an upgrade: why the copy is better than the one
	// it replaces. Without it the two were not compared, and the title is only bound
	// if it has lost its own meanwhile.
	Better core.KeepWhy
	// Beside comes with Better: the revision of the binding with the copy it was compared
	// with. Beside another one it has to be compared again.
	Beside   int64
	upgrades bool // set by the store from the job
	// ChosenAt comes with a person's pick: when they made it, however long it took to get.
	// Reads leave it out.
	ChosenAt time.Time
	// Story comes with a choice: what its file was chosen for. It has to be
	// what the title is kept for. Reads leave it out (TitleRow.Story).
	Story Story
}

// Origin is how a route came to hold a release.
type Origin string

const (
	OriginAdded   Origin = "added"   // Ether added it
	OriginMatched Origin = "matched" // it was already on the account: never removed
	OriginServed  Origin = "served"  // a service without account items serves it
)

// Route is one provider account holding or serving a hold.
// Provider aliases with the same AccountFP count as one place holding a file.
type Route struct {
	HoldID         int64
	ProviderID     string
	AccountFP      string
	Selection      Selection
	ItemID         string
	Origin         Origin
	Status         RouteStatus
	Misses         int
	SeenGeneration int64
	SeenAt         time.Time
	UpdatedAt      time.Time
	// Of a file of an NZB that is being bound (PutRoute, Publish): when it was
	// checked, and when it is to be again (NextNZBLook).
	CheckedAt, CheckAgain time.Time
}

// AccountRead is the last complete reads of one account's list.
type AccountRead struct {
	ProviderID         string
	AccountFP          string
	Generation         int64
	CompleteAt         time.Time
	PreviousCompleteAt time.Time
	AttemptedAt        time.Time
	Items              int
	UpdatedAt          time.Time
}

// JobKind is what a job does.
type JobKind string

const (
	JobAdd     JobKind = "add"
	JobRetry   JobKind = "retry"
	JobPutBack JobKind = "put-back" // for a lost copy: its torrent (Job.Repairs), or else another release
	JobSeason  JobKind = "season"   // one release for a season of a kept show (seasonjob.go)
	JobUpgrade JobKind = "upgrade"  // a better copy in place of the title's own (upgrade.go)
)

// JobStatus is where a job is in its run.
type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobParked    JobStatus = "waiting" // until WaitUntil
	JobDone      JobStatus = "done"
	JobFailed    JobStatus = "failed"
	JobCancelled JobStatus = "cancelled"
)

// Job is the work for a keep, with its persisted progress.
type Job struct {
	ID              int64
	KeepID          int64
	TitleKey        core.RatingKey
	KeepRevision    int64
	BindingRevision int64
	Batch           string // presses made together, for the progress count
	Kind            JobKind
	Status          JobStatus
	Outcome         JobOutcome
	Reason          string
	Adds            int // releases an add was sent of, against the per-job cap
	Tried           int // releases tried
	Attempts        []Attempt
	RetryAt         time.Time
	OwnerNode       string
	LeaseUntil      time.Time
	ResumeRelease   string
	WaitUntil       time.Time
	WaitingSince    time.Time
	WaitProviderID  string
	WaitAccountFP   string    // the account blocking this add, independent of the pick
	WaitSkip        string    // the accounts that are not asked for that, comma-joined (Stand)
	WaitNeed        string    // what that has to take (NeedAdd), if the title waits for nothing else
	tries           int       // how many it may use (TriesLeft), 0 for FirstTries
	OthersUntil     time.Time // when it waits no more for the adds of other versions (OthersWait); zero before the first
	Found           bool      // settlement recorded an eligible release its add did not put on an account
	FlagAt          time.Time // deadline for showing the wait, never a dispatch time
	SelectionStop   string    // safe reason why the provider needs a file selection
	// Park says why a passive wait (WaitUntil == Passive) waits: ParkEvidence
	// or ParkPermanent. It is empty for every other job.
	Park string
	// Coverage names the Keep source refusals the last verdict was reached
	// under (core.ValidKeepCoverage); empty when the search missed none.
	Coverage  string
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Progress is a batch's persisted counts.
type Progress struct {
	Total, Finished, Adds int
}

// Store reads and writes the keep tables.
type Store struct {
	pool    *sql.DB
	db      querier
	now     func() time.Time
	changes *changeHook
	// quiet marks the runner's own view inside Advance: its claims,
	// renewals and results announce no change.
	quiet bool
	// ofImport marks the view in which an import writes (importTx): the reasons that it gives are
	// its own (importedStep).
	ofImport bool
	// clock, when set, replaces the database clock (SetDatabaseClock).
	clock func(context.Context) (time.Time, error)
	// stepAt is the clock Advance gave the runner's step. A deadline the
	// step set after it but that the write's own clock has reached (the
	// fencing and publication took that long) is stored just after the
	// write instead, so a cooldown is never stored already due.
	stepAt time.Time
	// leader and epoch fence the runner's recoveries and the dispatch
	// gates (AsLeader).
	leader string
	epoch  int64
	// reviews joins concurrent candidate reviews of a title.
	reviews *reviews
	// caller holds the evidence keys written in a caller's transaction
	// (WithTx) until the caller reports Changed after its commit. It lives
	// and dies with the transaction's views: a rollback leaves nothing.
	caller *txEvidence
	// commit, when set by a test, replaces tx.Commit in Store.tx.
	commit func(*sql.Tx) error
	// adds holds the add measures, shared by every view (addstats.go).
	adds *addStats
	// by is the person who ends what is not only theirs (Service.Stop).
	by int64
	// approves is who said yes to the requests that titles are kept for
	// (Service.AnswerRequest).
	approves int64
	// removals are the items that were asked about before the transaction, the only ones
	// that a former copy is taken back from (lookForRemovals).
	removals map[accountItem]removal
}

// changeHook is shared by a store and its transaction views.
type changeHook struct {
	repairs RepairEnv                              // SetRepairs
	profile func(string) bool                      // SetProfiles
	sources func(core.KeepAsker) (has, known bool) // SetSeasonSources
	usenet  func(core.KeepAsker) bool              // SetUsenetSources
	means   func() (adds, nzbs bool)               // SetSeasonMeans
	tries   triesSetting                           // SetTries
	walks   atomic.Int64                           // Walks.says
	mu      sync.Mutex
	local   []*func(context.Context)
	inTx    []*func(context.Context, *sql.Tx) error
	// The evidence hooks hear of committed changes to what the Kept page
	// reads for Ready, with the keys they touch (EvidenceKeep and its
	// kin; empty is everything). They are not gated by quiet.
	evLocal []*func(context.Context, []string)
	evTx    []*func(context.Context, *sql.Tx, []string) error
	// owned holds the evidence keys of each transaction Store.tx began,
	// published once before its commit and applied after it. Every such
	// transaction is registered, listeners or not, so one begun before a
	// listener was added is never taken for a caller's. Store.tx removes
	// it on every path.
	owned map[*sql.Tx]*txEvidence
	// accounts reads the configuration for keep_list (IndexList).
	accounts func() ListAccounts
	// The list hooks hear of commits that touched kept titles, and of those
	// that left their rows of keep_list to a full read.
	listLocal []*func()
	listLeft  []*func()
	listShows []*func([]int64)
	told      atomic.Uint64  // Store.Told
	replaced  replacedCopies // displaced, NextReplaced
	asked     nextAsked
}

type txEvidence struct {
	keys []string
	list listMarks
	// measures are the add measures the transaction made (addStats),
	// counted once it commits.
	measures measures
}

// NewStore is a Store on db. now may be nil (time.Now).
func NewStore(db *sql.DB, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{pool: db, db: db, now: now, changes: &changeHook{}, reviews: &reviews{}, adds: &addStats{}}
}

// A change is a committed write that creates, replaces, invalidates or
// reschedules work: a keep, Unkeep, settings, a job added, superseded or
// updated, a binding, a rekey or a publication outside the runner. The
// runner's own claims, renewals and results are not changes.

// OnChange adds fn to the functions called after a committed change, on the
// writer's goroutine; it must not block. The returned function removes it.
func (s *Store) OnChange(fn func(context.Context)) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.local, fn)
}

// OnChangeTx adds fn to the functions called inside the transaction of
// every change, before it commits. An error from fn fails the write, so
// whatever fn queues on the transaction commits with the change or not at
// all. The returned function removes it.
func (s *Store) OnChangeTx(fn func(context.Context, *sql.Tx) error) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.inTx, fn)
}

func subscribe[F any](mu *sync.Mutex, list *[]*F, fn F) func() {
	p := &fn
	mu.Lock()
	*list = append(slices.Clone(*list), p)
	mu.Unlock()
	return func() {
		mu.Lock()
		*list = slices.DeleteFunc(slices.Clone(*list), func(q *F) bool { return q == p })
		mu.Unlock()
	}
}

func (h *changeHook) snapshot() ([]*func(context.Context), []*func(context.Context, *sql.Tx) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.local, h.inTx
}

// Changed reports a committed change to the OnChange functions. Callers
// that wrote through WithTx call it after their own commit, on the store
// WithTx returned, which also applies that transaction's evidence; the
// store's methods call it themselves.
func (s *Store) Changed(ctx context.Context) {
	if s.caller != nil && len(s.caller.keys) > 0 {
		keys := s.caller.keys
		s.caller.keys = nil
		s.changes.applyEvidence(ctx, keys)
	}
	if s.caller != nil {
		s.measured(s.caller.measures)
		s.caller.measures = measures{}
	}
	local, _ := s.changes.snapshot()
	for _, fn := range local {
		(*fn)(ctx)
	}
}

// Evidence keys name what a change touched, for OnEvidence: a keep, a
// hold, a title (pins), a vault record, or a show for all the episodes it
// keeps or kept. Empty means everything; so does a show to a server that does
// not know the key.
func EvidenceKeep(id int64) string            { return "k:" + strconv.FormatInt(id, 10) }
func EvidenceHold(id int64) string            { return "h:" + strconv.FormatInt(id, 10) }
func EvidenceTitle(key core.RatingKey) string { return "t:" + strconv.FormatInt(int64(key), 10) }
func EvidenceVault(key string) string         { return "v:" + key }
func EvidenceShow(id int64) string            { return "s:" + strconv.FormatInt(id, 10) }

// OnEvidence adds fn to the functions called, on the writer's goroutine
// after the commit, with the keys of every committed change to what the
// Kept page reads for Ready: keeps, bindings, routes, account identity.
// The runner's own quiet writes are included. fn must not block.
func (s *Store) OnEvidence(fn func(ctx context.Context, keys []string)) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.evLocal, fn)
}

// OnEvidenceTx adds fn to the functions called inside the writing
// transaction with the same keys, once per transaction before its commit.
// An error from fn fails the write.
func (s *Store) OnEvidenceTx(fn func(ctx context.Context, tx *sql.Tx, keys []string) error) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.evTx, fn)
}

// evidence records that a write on q changed keys. In a transaction
// Store.tx began, the keys wait for its commit. In a caller's transaction
// (a WithTx view) they are published at once and applied when the caller
// reports Changed on that view after its commit. Outside a transaction
// the write has committed: they are applied now.
func (s *Store) evidence(ctx context.Context, q querier, keys ...string) error {
	h := s.changes
	tx, inTx := q.(*sql.Tx)
	h.mu.Lock()
	if p := h.owned[tx]; inTx && p != nil {
		p.keys = append(p.keys, keys...)
		h.mu.Unlock()
		return nil
	}
	listened := len(h.evLocal) > 0 || len(h.evTx) > 0
	h.mu.Unlock()
	if !listened {
		return nil
	}
	if !inTx {
		h.applyEvidence(ctx, keys)
		return nil
	}
	if err := h.publishEvidence(ctx, tx, keys); err != nil {
		return err
	}
	if s.caller != nil {
		s.caller.keys = append(s.caller.keys, keys...)
	} else {
		// Not reachable: every transaction is Store.tx's or a view's.
		h.applyEvidence(ctx, keys)
	}
	return nil
}

// begin starts collecting the evidence of a transaction Store.tx owns.
func (h *changeHook) begin(tx *sql.Tx, list listMarks) *txEvidence {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.owned == nil {
		h.owned = map[*sql.Tx]*txEvidence{}
	}
	p := &txEvidence{list: list}
	h.owned[tx] = p
	return p
}

// end stops collecting the transaction's evidence.
func (h *changeHook) end(tx *sql.Tx) {
	h.mu.Lock()
	delete(h.owned, tx)
	h.mu.Unlock()
}

// peek returns the transaction's keys so far, sorted and without repeats.
func (h *changeHook) peek(tx *sql.Tx) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.owned[tx]
	if p == nil || len(p.keys) == 0 {
		return nil
	}
	slices.Sort(p.keys)
	p.keys = slices.Compact(p.keys)
	return slices.Clone(p.keys)
}

func (h *changeHook) snapshotEvidence() ([]*func(context.Context, []string), []*func(context.Context, *sql.Tx, []string) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.evLocal, h.evTx
}

func (h *changeHook) publishEvidence(ctx context.Context, tx *sql.Tx, keys []string) error {
	h.mu.Lock()
	fns := h.evTx
	h.mu.Unlock()
	for _, fn := range fns {
		if err := (*fn)(ctx, tx, keys); err != nil {
			return err
		}
	}
	return nil
}

func (h *changeHook) applyEvidence(ctx context.Context, keys []string) {
	h.mu.Lock()
	fns := h.evLocal
	h.mu.Unlock()
	for _, fn := range fns {
		(*fn)(ctx, keys)
	}
}

// notify runs the OnChangeTx functions inside a change's transaction. In a
// caller's transaction (WithTx) it runs on that transaction, which then
// carries the notification to its commit.
func (s *Store) notify(ctx context.Context, tx *sql.Tx) error {
	if s.quiet {
		return nil
	}
	_, inTx := s.changes.snapshot()
	for _, fn := range inTx {
		if err := (*fn)(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

// wake calls Changed after a method's own commit. Inside a caller's
// transaction nothing is committed yet, so the caller reports it.
func (s *Store) wake(ctx context.Context) {
	if _, inTx := s.db.(*sql.Tx); !inTx && !s.quiet {
		s.Changed(ctx)
	}
}

// DatabaseTime is the shared clock for lease deadlines and inventory reads.
// Every comparison with the database clock goes through it.
func (s *Store) DatabaseTime(ctx context.Context) (time.Time, error) {
	if s.clock != nil {
		return s.clock(ctx)
	}
	n, err := store.ClockMillis(ctx, store.DialectOf(s.pool), s.db)
	return fromMS(n), err
}

// clockSQL is the database time for one statement: the database's own
// clock as an SQL expression, or the clock SetDatabaseClock set as an
// argument.
func (s *Store) clockSQL(ctx context.Context) (string, []any, error) {
	if s.clock == nil {
		return store.ClockMillisSQL(store.DialectOf(s.pool)), nil, nil
	}
	at, err := s.clock(ctx)
	if err != nil {
		return "", nil, err
	}
	return `CAST(? AS BIGINT)`, []any{ms(at)}, nil
}

// SetDatabaseClock replaces the database clock of s and of every view made
// from it later, for tests. Production reads the database.
func (s *Store) SetDatabaseClock(clock func(context.Context) (time.Time, error)) {
	s.clock = clock
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v)
}

type querier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const keepColumns = `id,title_key,scope,slot,profile,monitor,target_providers,revision,created_at,updated_at`

func scanKeep(row interface{ Scan(...any) error }) (Keep, error) {
	var k Keep
	var monitor, targets string
	var created, updated int64
	err := row.Scan(&k.ID, &k.TitleKey, &k.Scope, &k.Slot, &k.Profile, &monitor, &targets, &k.Revision, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Keep{}, ErrNotFound
	}
	if err != nil {
		return Keep{}, err
	}
	k.Monitor = json.RawMessage(monitor)
	if err := json.Unmarshal([]byte(targets), &k.TargetProviders); err != nil {
		return Keep{}, fmt.Errorf("keep %d: target providers: %w", k.ID, err)
	}
	k.CreatedAt, k.UpdatedAt = fromMS(created), fromMS(updated)
	return k, nil
}

func encodeKeep(k Keep) (monitor, targets string, err error) {
	monitor = "{}"
	if len(k.Monitor) > 0 {
		if !json.Valid(k.Monitor) {
			return "", "", fmt.Errorf("keep: monitor is not JSON")
		}
		monitor = string(k.Monitor)
	}
	t, err := json.Marshal(nonNil(k.TargetProviders))
	if err != nil {
		return "", "", err
	}
	return monitor, string(t), nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Add takes the parent lock even on conflict. A concurrent last removal
// either waits or finishes first, in which case this inserts a new keep.
// ErrAlreadyKept is returned before adding a reason if the settings differ. That
// of a list is written with what the list says of the title, by the leader (Lists).
func (s *Store) Add(ctx context.Context, k Keep, r Reason) (Keep, error) {
	if r.ofList() {
		return Keep{}, errListsOwn
	}
	return s.add(ctx, k, r, "")
}

// A nonempty batch is a Keep press. Its settings are defaults for creation,
// and it schedules work only when we create the title row.
func (s *Store) add(ctx context.Context, k Keep, r Reason, batch string) (Keep, error) {
	if k.TitleKey == 0 || !validReason(r.Reason) {
		return Keep{}, fmt.Errorf("keep: missing title or invalid reason")
	}
	if k.Scope == "" {
		k.Scope = ScopeTitle
	}
	switch kind := k.TitleKey.Kind(); k.Scope {
	case ScopeTitle:
		if kind != core.KindMovie && kind != core.KindEpisode {
			return Keep{}, fmt.Errorf("keep: expected a film or episode")
		}
	case ScopeShow:
		if kind != core.KindShow {
			return Keep{}, fmt.Errorf("keep: expected a show")
		}
		want := ShowPolicy{Policy: Policy{All: true, Future: true}, Feeds: true, Auto: true}
		if len(k.Monitor) > 0 {
			if err := json.Unmarshal(k.Monitor, &want); err != nil {
				return Keep{}, err
			}
		}
		return s.keepShow(ctx, k, want, r, nil)
	default:
		return Keep{}, fmt.Errorf("keep: invalid scope")
	}
	if k.Slot == "" {
		k.Slot = AutoSlot
	}
	monitor, targets, err := encodeKeep(k)
	if err != nil {
		return Keep{}, err
	}
	now := ms(s.now())
	var out Keep
	err = s.personTx(ctx, func(tx *sql.Tx) error {
		got, err := scanKeep(tx.QueryRowContext(ctx, `INSERT INTO keep_titles(title_key,scope,slot,profile,monitor,target_providers,revision,created_at,updated_at)
VALUES(?,?,?,?,?,?,1,?,?) ON CONFLICT(title_key,scope,slot) DO UPDATE SET slot=excluded.slot RETURNING `+keepColumns,
			int64(k.TitleKey), k.Scope, k.Slot, k.Profile, monitor, targets, now, now))
		if err != nil {
			return err
		}
		if batch == "" && (got.Profile != k.Profile || !sameMonitor(got.Monitor, monitor) || !slices.Equal(got.TargetProviders, k.TargetProviders)) {
			return ErrAlreadyKept
		}
		if k.Slot != AutoSlot { // the reasons are at the first row alone
			if first, err := s.WithTx(tx).firstRows(ctx, []int64{got.ID}); err != nil {
				return err
			} else if first[0] != got.ID {
				return ErrAlreadyKept
			}
		}
		if got.Scope == ScopeTitle {
			res, err := tx.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?) ON CONFLICT DO NOTHING`, got.ID, got.TitleKey)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				if err := s.WithTx(tx).keptAs(ctx, got, k.story); err != nil {
					return err
				}
			} else if k.story.Known() {
				ok, err := s.WithTx(tx).applied(ctx, "keep", renumberStep)
				if err == nil && ok {
					_, err = tx.ExecContext(ctx, `UPDATE keep_bindings SET story=? WHERE keep_id=? AND title_key=?`, k.story.id(), got.ID, got.TitleKey)
				}
				if err != nil {
					return err
				}
			}
			if n > 0 && len(k.Versions) > 0 {
				if k.unready != nil {
					return k.unready
				}
				st := s.WithTx(tx)
				if _, err := st.setVersions(ctx, []int64{got.ID}, k.Versions); err != nil {
					return err
				}
				if k.chosen {
					if err := st.versionsSet(ctx, true, got.ID); err != nil {
						return err
					}
				}
				if got, err = st.Get(ctx, got.ID); err != nil {
					return err
				}
			}
		}
		out = got
		if _, err := s.insertReason(ctx, tx, got, r, now, batch); err != nil {
			return err
		}
		if err := s.evidence(ctx, tx, EvidenceKeep(got.ID)); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err == nil {
		s.wake(ctx)
	}
	return out, err
}

func sameMonitor(saved json.RawMessage, requested string) bool {
	var savedJSON, requestedJSON bytes.Buffer
	if json.Compact(&savedJSON, saved) != nil || json.Compact(&requestedJSON, []byte(requested)) != nil {
		return false
	}
	return bytes.Equal(savedJSON.Bytes(), requestedJSON.Bytes())
}

// A second principal needs no profile lookup: the keep it returns has that of the first
// version that stands. Lock the same parent as RemoveReason, so a concurrent last
// removal cannot strand this reason.
func (s *Store) addExisting(ctx context.Context, k Keep, r Reason) (Keep, error) {
	var existing Keep
	taken := false
	err := s.personTx(ctx, func(tx *sql.Tx) error {
		taken = false
		var err error
		existing, err = scanKeep(tx.QueryRowContext(ctx, `UPDATE keep_titles SET revision=revision
 WHERE title_key=? AND scope=? AND slot=? RETURNING `+keepColumns, k.TitleKey, k.Scope, k.Slot))
		if err != nil {
			return err
		}
		if err := s.WithTx(tx).keptAs(ctx, existing, k.story); err != nil {
			return err
		}
		var behind, fed []int64
		if r.Reason != ReasonList {
			if behind, fed, err = s.WithTx(tx).openWithin(ctx, existing.ID); err != nil {
				return err
			}
			if r.Reason == ReasonMonitor {
				behind = nil // its show goes by its own reasons
			}
		}
		if taken, err = s.insertReason(ctx, tx, existing, r, ms(s.now()), rand.Text()); err != nil {
			return err
		}
		pressed, err := s.WithTx(tx).press(ctx, behind)
		if err != nil {
			return err
		}
		taken = taken || pressed
		rows, err := s.WithTx(tx).pressedRows(ctx, k.TitleKey, "")
		if err != nil {
			return err
		}
		if len(fed) > 0 {
			if err := s.WithTx(tx).hurryOffers(ctx, false, `id IN (`+marks(len(fed))+`)`, anys(fed)...); err != nil {
				return err
			}
		}
		if existing.Profile = rows[0].Profile; !taken {
			return nil
		}
		return s.notify(ctx, tx)
	})
	if taken && err == nil {
		s.wake(ctx)
	}
	return existing, err
}

// keptAs refuses a Keep press for the episode now on the title k that is kept for
// another one.
func (s *Store) keptAs(ctx context.Context, k Keep, now Story) error {
	was, _, err := s.aboutTitle(ctx, k.ID)
	if err == nil && was.Other(now) {
		err = ErrRenumbered
	}
	return err
}

// insertReason adds r, and has the work begin if nobody wished for the title
// itself before (takeUp, with batch); a show's begins with its pass. A list that
// left it has its reason back. taken: work began, or the title has a job that is a
// person's now, a change to notify of. A person who has the reason from an import waits for the
// title now (markImported). The keep is locked.
func (s *Store) insertReason(ctx context.Context, tx *sql.Tx, k Keep, r Reason, now int64, batch string) (taken bool, err error) {
	st := s.WithTx(tx)
	was, err := st.standing(ctx, k.ID)
	if err != nil {
		return false, err
	}
	var back int64
	if r.Reason == ReasonList {
		if back, err = changedRows(tx.ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=? AND reason=? AND source=?`, ReasonList, k.ID, ReasonLeft, r.Source)); err != nil {
			return false, err
		}
	}
	if back == 0 {
		insert, args := `keep_id,reason,source,created_at) VALUES(?,?,?,?`, []any{k.ID, r.Reason, r.Source, now}
		if s.ofImport && r.person() {
			insert, args = `keep_id,reason,source,created_at,imported) VALUES(?,?,?,?,?`, append(args, now)
		}
		n, err := changedRows(tx.ExecContext(ctx, `INSERT INTO keep_reasons(`+insert+`) ON CONFLICT DO NOTHING`, args...))
		marked := false
		if err == nil && r.person() && was.any && (n == 0 || s.ofImport) {
			marked, err = st.markImported(ctx, k, r, now)
		}
		if err != nil || n == 0 && !marked {
			return false, err
		} else if n == 0 {
			return st.rerankKeep(ctx, k.ID, k.Scope)
		}
	}
	st.tellList()
	if was.several && k.Scope == ScopeTitle {
		if _, err := st.lockTitles(ctx, []int64{k.ID}, titleLocks{}); err != nil {
			return false, err
		}
	}
	up, err := st.rerankKeep(ctx, k.ID, k.Scope)
	if err != nil {
		return false, err
	}
	var all []int64
	if r.Reason != ReasonMonitor {
		// Of what its show does not repair by itself a person has it repaired, and
		// so is a title that a list has again. A show's episodes: changeShow.
		if all, err = st.allRows(ctx, []int64{k.ID}); err != nil {
			return false, err
		}
		if err := st.lookAgain(ctx, all...); err != nil {
			return false, err
		}
	}
	if back > 0 {
		err = st.tellListed(ctx, r, EventListBack, k.TitleKey)
	} else {
		err = st.recordKept(ctx, k, r)
	}
	switch {
	case err != nil || r.Reason == ReasonMonitor:
		return false, err
	case k.Scope == ScopeShow:
		return up, nil
	case !was.own:
		return true, s.takeUp(ctx, tx, k, batch, was)
	case batch == "":
		return up, nil
	}
	// Somebody else keeps it already, so nothing more is started for this
	// person, but what the season does for it, for whichever version, is not the
	// season's any more.
	for _, id := range all {
		j, err := s.activeJob(ctx, tx, id, k.TitleKey)
		if err == nil && j.Kind == JobSeason {
			return true, s.takeUp(ctx, tx, k, batch, was)
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return false, err
		}
	}
	return up, nil
}

// markImported brings the marks of the reasons that k has (importedStep) up to date: that of r, a
// person's, goes once they press for the title. An import that comes to it brings what it adds
// now, whoever's import was there before.
func (s *Store) markImported(ctx context.Context, k Keep, r Reason, now int64) (changed bool, err error) {
	if ok, err := s.applied(ctx, "keep", importedStep); err != nil || !ok {
		return false, err
	}
	set, args := `imported=0 WHERE imported>0 AND keep_id=? AND reason=? AND source=?`, []any{k.ID, r.Reason, r.Source}
	if s.ofImport {
		set, args = `imported=? WHERE imported>0 AND keep_id=?`, []any{now, k.ID}
	}
	n, err := changedRows(s.db.ExecContext(ctx, `UPDATE keep_reasons SET `+set, args...))
	return n > 0, err
}

// covers reports whether the keep can have a copy of title and a job for it.
// A show has neither: each of its episodes is kept by itself (locks.go).
func (k Keep) covers(title core.RatingKey) bool {
	return k.Scope == ScopeTitle && title != 0 && title == k.TitleKey
}

func validReason(reason string) bool {
	return reason == ReasonOwner || reason == ReasonList || reason == ReasonLeft || reason == ReasonMonitor || reason == ReasonRequest
}

// ofList reports whether r is the reason of a list, in either form.
func (r Reason) ofList() bool { return r.Reason == ReasonList || r.Reason == ReasonLeft }

var errListsOwn = errors.New("keep: the reason of a list changes with the list alone")

// RemoveReason drops the keep with its last reason. Only its former
// holds are candidates for cleanup. Provider items are never touched. A show
// without a reason is not kept any more; it goes when a pass has let go of its
// episodes. A list's reason goes with what the list says of the title.
func (s *Store) RemoveReason(ctx context.Context, id int64, r Reason) (bool, error) {
	if r.ofList() {
		return false, errListsOwn
	}
	removed, _, err := s.removeReason(ctx, id, r)
	return removed, err
}

// removeReason also reports whether r was one of the keep's reasons.
func (s *Store) removeReason(ctx context.Context, id int64, r Reason) (removed, deleted bool, err error) {
	left := false // nothing wants it for itself any more, or a show is wanted as others want it
	if !validReason(r.Reason) {
		return false, false, fmt.Errorf("keep: unknown reason")
	}
	err = s.personTx(ctx, func(tx *sql.Tx) error {
		removed, deleted, left = false, false, false
		k, err := lockKeep(ctx, tx, id)
		if errors.Is(err, ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		was, err := s.WithTx(tx).standing(ctx, id)
		if err != nil {
			return err
		}
		var sh showRow // as it was
		if k.Scope == ScopeShow {
			st := s.WithTx(tx)
			err := st.showReady(ctx)
			if err == nil {
				sh, err = st.readShow(ctx, id)
			}
			if err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM keep_reasons WHERE keep_id=? AND reason=? AND source=?`, id, r.Reason, r.Source)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		deleted = true
		var reasons int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_reasons WHERE keep_id=?`, id).Scan(&reasons); err != nil {
			return err
		}
		if reasons > 0 {
			st := s.WithTx(tx)
			st.tellList()
			if _, err := st.rerankKeep(ctx, id, k.Scope); err != nil {
				return err
			}
			if err := st.recordStopped(ctx, []int64{id}, r, false); err != nil || r.Reason == ReasonMonitor {
				return err
			}
			is, err := st.standing(ctx, id)
			if err == nil && k.Scope == ScopeShow && is.own {
				left, err = st.wishesChanged(ctx, sh, r)
				return err
			}
			if err == nil && is.show && was.listed && !is.listed { // it goes by the show's versions from now on
				err = st.versionsSet(ctx, false, id)
			}
			if left = err == nil && was.own && !is.own; !left {
				return err
			}
			if is.show {
				var all []int64
				if err = s.leaveToShow(ctx, tx, id); err == nil && is.rests {
					if all, err = st.allRows(ctx, []int64{id}); err == nil {
						err = st.lookAgain(ctx, all...)
					}
				}
			} else {
				err = st.rest(ctx, k)
			}
			if err != nil {
				return err
			}
			return s.notify(ctx, tx)
		}
		if k.Scope == ScopeShow {
			st := s.WithTx(tx)
			removed = true
			st.touchKeep(id) // its row goes at once
			if err := st.recordStopped(ctx, []int64{id}, r, true); err != nil {
				return err
			}
			return st.showChanged(ctx, id)
		}
		if err := s.WithTx(tx).endKeeps(ctx, []int64{id}, r); err != nil {
			return err
		}
		removed = true
		if err := s.evidence(ctx, tx, EvidenceKeep(id)); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if (removed || left) && err == nil {
		s.wake(ctx)
	}
	return removed && err == nil, deleted && err == nil, err
}

// endKeeps ends titles whose last reason, r, has gone, in all their versions, with
// their bindings and jobs, in the caller's transaction, which has locked their first
// rows in ID order and publishes the change. All of them at once: ended one after the
// other, the second's jobs would be locked after the first's holds.
func (s *Store) endKeeps(ctx context.Context, ids []int64, r Reason) error {
	all, err := s.lockTitles(ctx, ids, titleLocks{})
	if err != nil {
		return err
	}
	if err := s.recordStopped(ctx, ids, r, true); err != nil {
		return err
	}
	return s.endRows(ctx, all)
}

// endRows deletes rows of titles with all there is of them, which is locked. Their
// copies stay on the accounts.
func (s *Store) endRows(ctx context.Context, ids []int64) error {
	in, args := ` IN (`+marks(len(ids))+`)`, anys(ids)
	holds, err := s.readIDs(ctx, `SELECT DISTINCT hold_id FROM keep_bindings WHERE keep_id`+in+` AND hold_id IS NOT NULL ORDER BY hold_id`, args...)
	if err != nil {
		return err
	}
	if err := s.endLosses(ctx, ids); err != nil {
		return err
	}
	if ok, err := s.applied(ctx, "keep", seasonStep); err != nil {
		return err
	} else if ok {
		if err := s.lockSeasonEpisodes(ctx, `keep_id`+in, args...); err != nil {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id`+in, args...); err != nil {
		return err
	}
	for _, h := range holds {
		if err := s.removeUnused(ctx, h); err != nil {
			return err
		}
	}
	return nil
}

// Get returns keep id.
func (s *Store) Get(ctx context.Context, id int64) (Keep, error) {
	return scanSeveral(s.db.QueryRowContext(ctx, `SELECT `+keepColumns+severalSQL+` FROM keep_titles WHERE id=?`, id))
}

const severalSQL = `,EXISTS(SELECT 1 FROM keep_titles vu WHERE vu.title_key=keep_titles.title_key AND vu.scope=keep_titles.scope AND vu.id<>keep_titles.id)`

// scanSeveral scans a keep with severalSQL.
func scanSeveral(row interface{ Scan(...any) error }) (Keep, error) {
	several := false
	k, err := scanKeep(andScan{row, []any{&several}})
	k.Several = several
	return k, err
}

// andScan is a row with more columns than those that its reader asks for.
type andScan struct {
	row  interface{ Scan(...any) error }
	more []any
}

func (r andScan) Scan(to ...any) error { return r.row.Scan(append(to, r.more...)...) }

// Find returns the keep for a title, scope and slot.
func (s *Store) Find(ctx context.Context, title core.RatingKey, scope Scope, slot string) (Keep, error) {
	return scanSeveral(s.db.QueryRowContext(ctx, `SELECT `+keepColumns+severalSQL+` FROM keep_titles WHERE title_key=? AND scope=? AND slot=?`,
		int64(title), string(scope), slot))
}

// List returns every keep, those of further versions too, oldest first.
func (s *Store) List(ctx context.Context) ([]Keep, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keepColumns+` FROM keep_titles ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Keep
	for rows.Next() {
		k, err := scanKeep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Reasons returns why the title of keep id is kept, whichever of its rows that is.
func (s *Store) Reasons(ctx context.Context, id int64) ([]Reason, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT reason,source FROM keep_reasons WHERE keep_id=`+titleSQL(`?`)+` ORDER BY reason,source`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Reason
	for rows.Next() {
		var r Reason
		if err := rows.Scan(&r.Reason, &r.Source); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Update writes the settings of a film or episode if k.Revision is
// still current, and returns k with its new revision. A writer holding an
// older revision gets ErrStale, and so does one with another slot: a row keeps its own.
// A show is changed by changeShow alone, and which versions there are by setVersions.
func (s *Store) Update(ctx context.Context, k Keep) (Keep, error) {
	if k.Slot == "" || k.Scope == ScopeShow {
		return Keep{}, fmt.Errorf("keep: empty slot, or a show")
	}
	monitor, targets, err := encodeKeep(k)
	if err != nil {
		return Keep{}, err
	}
	now := s.now()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		res, err := tx.ExecContext(ctx, `UPDATE keep_titles SET profile=?,monitor=?,target_providers=?,revision=revision+1,updated_at=?
WHERE id=? AND slot=? AND revision=?`, k.Profile, monitor, targets, ms(now), k.ID, k.Slot, k.Revision)
		if err != nil {
			return err
		}
		if err := st.revisionCheck(ctx, res, `SELECT 1 FROM keep_titles WHERE id=?`, k.ID); err != nil {
			return err
		}
		// Settings come first in the lock order; then the parks they free.
		ids, err := st.lockParked(ctx, releaseKeep, k.ID)
		if err != nil {
			return err
		}
		if _, err := st.byIDs(ctx, releaseSQL, ids); err != nil {
			return err
		}
		// What its lost copy had nothing for may do now.
		if err := st.lookAgain(ctx, k.ID); err != nil {
			return err
		}
		if err := s.evidence(ctx, tx, EvidenceKeep(k.ID)); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err != nil {
		return Keep{}, err
	}
	k.Revision++
	k.UpdatedAt = fromMS(ms(now))
	s.wake(ctx)
	return k, nil
}

// revisionCheck turns an update that matched no row into ErrStale (the row
// exists) or ErrNotFound.
func (s *Store) revisionCheck(ctx context.Context, res sql.Result, exists string, id int64) error {
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	var one int
	switch err := s.db.QueryRowContext(ctx, exists, id).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	}
	return ErrStale
}

// Routes returns only the current accounts' routes for deriving title state.
func (s *Store) Routes(ctx context.Context, holdID int64, accounts map[string]string) ([]Route, error) {
	all, err := s.AllRoutes(ctx, holdID)
	if err != nil {
		return nil, err
	}
	current := all[:0]
	for _, r := range all {
		if accounts[r.ProviderID] == r.AccountFP {
			current = append(current, r)
		}
	}
	return current, nil
}

// HeldTorrents returns the names and vault keys, and nothing else, of the
// torrents that any of titles is bound to and that a present account item
// holds, by ID. One somebody picked by hand for a
// title counts only if it is another one's ordinary choice too.
func (s *Store) HeldTorrents(ctx context.Context, titles []core.RatingKey) ([]Hold, error) {
	if len(titles) == 0 {
		return nil, nil
	}
	keys, arg := store.IntegerKeyRows(store.DialectOf(s.pool), titles)
	var out []Hold
	err := s.each(ctx, `SELECT name,vault_key FROM keep_holds WHERE id IN (SELECT hold_id FROM keep_bindings WHERE title_key IN (`+keys+`) AND bound_by<>'`+string(BoundByPick)+`')
 AND protocol='torrent' AND vault_key<>'' AND EXISTS(SELECT 1 FROM keep_routes WHERE hold_id=keep_holds.id AND status='present') ORDER BY id`, func(rows *sql.Rows) error {
		var h Hold
		err := rows.Scan(&h.Name, &h.VaultKey)
		out = append(out, h)
		return err
	}, arg)
	return out, err
}

// TorrentHold is the hold of the torrent content that a title is bound to,
// ErrNotFound without one. picked: only by a pick, which counts for its title
// alone (HeldTorrents).
func (s *Store) TorrentHold(ctx context.Context, content string) (h Hold, picked bool, err error) {
	if h, err = scanHold(s.db.QueryRowContext(ctx, `SELECT `+holdColumns+` FROM keep_holds WHERE protocol=? AND content_key=? AND EXISTS(SELECT 1 FROM keep_bindings WHERE hold_id=keep_holds.id)`, core.ProtocolTorrent, content)); err != nil {
		return Hold{}, false, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM keep_bindings WHERE hold_id=? AND bound_by<>?)`, h.ID, BoundByPick).Scan(&picked)
	return h, picked, err
}

// HasNoCopy reports whether the keep has the title and no copy for it, or has lost
// that.
func (s *Store) HasNoCopy(ctx context.Context, keepID int64, title core.RatingKey) (bool, error) {
	lost, err := s.lossesKnown(ctx)
	if err != nil {
		return false, err
	}
	q := `SELECT EXISTS(SELECT 1 FROM keep_bindings b WHERE b.keep_id=? AND b.title_key=? AND (b.hold_id IS NULL`
	if lost {
		q += ` OR EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.ended IS NULL AND l.why<>'back')`
	}
	var yes bool
	err = s.db.QueryRowContext(ctx, q+`))`, keepID, title).Scan(&yes)
	return yes, err
}

// HeldItems adds to each account's fingerprint the items Keep has bound there
// for the given torrents, by their hash, whatever the account's list shows now.
func (s *Store) HeldItems(ctx context.Context, hashes []string) (map[string]map[string][]string, error) {
	out := map[string]map[string][]string{}
	for part := range slices.Chunk(hashes, 500) {
		args := []any{core.ProtocolTorrent, RouteGone}
		for _, h := range part {
			args = append(args, h)
		}
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT r.account_fp,h.content_key,r.item_id FROM keep_holds h JOIN keep_routes r ON r.hold_id=h.id
 WHERE h.protocol=? AND r.item_id<>'' AND r.status<>? AND h.content_key IN (`+marks(len(part))+`) ORDER BY r.item_id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var fp, hash, id string
			if err := rows.Scan(&fp, &hash, &id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if out[fp] == nil {
				out[fp] = map[string][]string{}
			}
			out[fp][hash] = append(out[fp][hash], id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// AllRoutes includes former accounts for inventory and backup.
func (s *Store) AllRoutes(ctx context.Context, holdID int64) ([]Route, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT hold_id,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at FROM keep_routes WHERE hold_id=? ORDER BY provider_id,account_fp,item_id`, holdID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Route
	for rows.Next() {
		r, err := scanRoute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanRoute(row interface{ Scan(...any) error }) (Route, error) {
	var r Route
	var seen, updated int64
	var selection string
	err := row.Scan(&r.HoldID, &r.ProviderID, &r.AccountFP, &selection, &r.ItemID, &r.Origin, &r.Status, &r.Misses, &r.SeenGeneration, &seen, &updated)
	if err == nil {
		err = json.Unmarshal([]byte(selection), &r.Selection)
	}
	r.SeenAt, r.UpdatedAt = fromMS(seen), fromMS(updated)
	return r, err
}

// AccountRead returns an account's read bookkeeping.
func (s *Store) AccountRead(ctx context.Context, provider, fp string) (AccountRead, error) {
	var a AccountRead
	var complete, previous, attempted, updated int64
	err := s.db.QueryRowContext(ctx, `SELECT provider_id,account_fp,generation,complete_at,previous_complete_at,attempted_at,items,updated_at FROM keep_account_reads WHERE provider_id=? AND account_fp=?`, provider, fp).
		Scan(&a.ProviderID, &a.AccountFP, &a.Generation, &complete, &previous, &attempted, &a.Items, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountRead{}, ErrNotFound
	}
	a.CompleteAt, a.PreviousCompleteAt, a.AttemptedAt, a.UpdatedAt = fromMS(complete), fromMS(previous), fromMS(attempted), fromMS(updated)
	return a, err
}

// tx runs fn in a transaction, or in the caller's. A transaction it begins
// is the one flush point for evidence: the keys its writes touched are
// published once inside it, before the commit, and applied on this node
// after the commit.
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	if tx, ok := s.db.(*sql.Tx); ok {
		return fn(tx)
	}
	// Read before the transaction holds a lock of the database.
	list := listMarks{keeps: map[int64]bool{}, holds: map[int64]bool{}, shows: map[int64]bool{}, seasons: map[core.RatingKey]bool{}, tied: map[int64]bool{}}
	list.accounts, list.on = s.listAccounts()
	tx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owned := s.changes.begin(tx, list)
	defer s.changes.end(tx)
	if err := fn(tx); err != nil {
		return err
	}
	keys := s.changes.peek(tx)
	if err := s.WithTx(tx).listFlush(ctx, &owned.list, keys); err != nil {
		return err
	}
	if err := s.WithTx(tx).tellCopies(ctx, &owned.list); err != nil {
		return err
	}
	if len(keys) > 0 {
		if err := s.changes.publishEvidence(ctx, tx, keys); err != nil {
			return err
		}
	}
	commit := tx.Commit
	if s.commit != nil {
		commit = func() error { return s.commit(tx) }
	}
	measured := s.changes.committedMeasures(tx)
	err = commit()
	// A failed commit may still have committed (the reply was lost): the
	// keys mark this node as if it had. A mark only makes titles miss.
	if len(keys) > 0 {
		s.changes.applyEvidence(ctx, keys)
	}
	s.changes.applyList(&owned.list)
	if err == nil {
		s.measured(measured)
	}
	return err
}

// personTx is tx for what a person starts. Where PostgreSQL ends it because it and another
// one wait for each other, it runs once more: the order of the locks (locks.go) avoids
// nearly all of that, and this is for the rest. A turn of the leader needs none, for it comes
// again. So fn begins anew each time, and clears what it collects outside of itself.
func (s *Store) personTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.twice(ctx, s.tx, fn)
}

// twice is personTx with another way to begin.
func (s *Store) twice(ctx context.Context, begin func(context.Context, func(*sql.Tx) error) error, fn func(*sql.Tx) error) error {
	if _, ok := s.db.(*sql.Tx); ok {
		return begin(ctx, fn) // it is the caller's to run again
	}
	return store.RetryPostgresDeadlock(ctx, func(ctx context.Context) error { return begin(ctx, fn) })
}

// WithTx uses the caller's transaction for all reads and writes. The caller
// must roll back on error except for a spent add refused by Publish.
//
// A caller that owns the transaction makes ONE view, passes it through all
// its operations, and calls Changed on it once after its commit: the view
// holds the transaction's evidence until then. A second view of the same
// transaction holds its own evidence, heard only through its own Changed.
// The view is used serially, like the transaction: not from concurrent
// goroutines.
func (s *Store) WithTx(tx *sql.Tx) *Store {
	v := *s
	if s.db != tx {
		v.caller = &txEvidence{}
	}
	v.db = tx
	return &v
}

// readView reads in tx, a read-only transaction: it collects no evidence.
func (s *Store) readView(tx *sql.Tx) *Store {
	v := *s
	v.db, v.caller = tx, nil
	return &v
}

// lockTitle locks a title, a film, an episode or a show, by its first row and reads it then:
// so whether it is kept in several versions is as it stays until the end of the transaction.
func (s *Store) lockTitle(ctx context.Context, title core.RatingKey, scope Scope) (Keep, error) {
	n, err := changedRows(s.db.ExecContext(ctx, `UPDATE keep_titles SET revision=revision WHERE title_key=? AND scope=? AND slot=?`, int64(title), string(scope), AutoSlot))
	if err != nil {
		return Keep{}, err
	}
	if n == 0 {
		return Keep{}, ErrNotFound
	}
	return s.Find(ctx, title, scope, AutoSlot)
}

func lockKeep(ctx context.Context, tx *sql.Tx, id int64) (Keep, error) {
	return scanKeep(tx.QueryRowContext(ctx, `UPDATE keep_titles SET revision=revision WHERE id=? RETURNING `+keepColumns, id))
}

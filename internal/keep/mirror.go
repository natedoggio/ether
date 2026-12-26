package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
)

// Held is a kept film or episode the Kept page calls Ready, or would but for a change
// of the Usenet providers (NZBCopy.Moved), as Play will
// read it: the keep, the bound release and file, the CRC its descriptor
// was verified with, and the copies that cover the file on the accounts
// the page counted. It holds no credentials and no links.
type Held struct {
	KeepID          int64 // the row of its version
	KeepRevision    int64 // the title's, by its first row
	BindingRevision int64
	TitleKey        core.RatingKey
	Slot            string // its version: AutoSlot, or a further one's
	Profile         string // of that version
	// First is the title's first row: KeepID, but for a further version.
	First int64
	// Several: the title is kept in several versions, or in a further one alone.
	Several   bool
	HoldID    int64
	ReleaseID string // the binding's release
	// ReleaseName is the hold's release name, the one Keep last chose a
	// file of this torrent under. Play judges the bound file under it: the
	// vault record can carry another name of the same torrent.
	ReleaseName string
	VaultKey    string
	Protocol    string // core.ProtocolTorrent or UsenetProtocol
	InfoHash    string // of an NZB its content key
	FilePath    string
	FileSize    int64
	PayloadCRC  int64
	BoundBy     BoundBy
	Routes      []HeldRoute // read-only
	// OpenFailed is the binding revision's kept-open note when it was read
	// (TitleRow.OpenFailed); empty without one.
	OpenFailed string
	// Story is the episode the copy is bound for (TitleRow.Story).
	Story Story
	// Show is the keep of the show that keeps the title, alone or beside a
	// person; 0 if none does.
	Show int64
}

// HeldRoute is one present or cached copy covering the bound file, with
// the credential fingerprint its account was judged under.
type HeldRoute struct {
	ProviderID   string
	AccountFP    string
	CredentialFP string
	ItemID       string
	Status       RouteStatus
}

type heldKey struct {
	title core.RatingKey
	slot  string
}

// The record follows one rule: an entry is served only if it was read
// after the last change heard that names it. Every change heard takes the
// next number of one sequence (Mirror.seq) and raises the cell of each key
// it names, or the mark of everything. A read takes the sequence before
// it reads the database and stamps what it read with it. LookupAll answers an
// entry only when its stamp is at least every cell it uses and the mark of
// everything. Cells outlive the records that use them, so a change heard
// at any moment, during a read or after a new record was published, makes
// what it names miss until a read that began after it.

// markCell holds the number of the last change heard that names one key.
type markCell struct{ seq atomic.Uint64 }

func raise(v *atomic.Uint64, n uint64) {
	for {
		cur := v.Load()
		if cur >= n || v.CompareAndSwap(cur, n) {
			return
		}
	}
}

// mirrorEntry is one Ready title as one read saw it.
type mirrorEntry struct {
	held    Held
	readSeq uint64       // the sequence when the read that produced it began
	fresh   bool         // it uses a cell new in its record (see sealed)
	cells   [6]*markCell // keep, hold, title, vault (nil without a vault key), show (nil without one), the title's first row (nil for its own)
	content [1]string    // held.InfoHash, as Contents answers it for a title in one version
}

// heldVersions are the versions of a title that is kept in several, or in a further one
// alone, in the order of the page. A title in one version has none: its entry says all.
type heldVersions struct {
	ready    []*mirrorEntry
	contents []string // what they are bound to, Ready or not, each once
}

// mirrorSnap is an immutable record: entries and the cells of the keys
// they use. Only cells and sealed change after it is published.
type mirrorSnap struct {
	entries map[heldKey]*mirrorEntry
	// others are the titles that are not Ready, with the same cells. They
	// answer nothing: a pin or vault change that can make one Ready, or
	// move it on the kept list, has its keep read again.
	others     map[heldKey]*mirrorEntry
	several    map[core.RatingKey]heldVersions
	keepCells  map[int64]*markCell
	holdCells  map[int64]*markCell
	titleCells map[core.RatingKey]*markCell
	vaultCells map[string]*markCell
	showCells  map[int64]*markCell
	// newCells were made for this record. A change heard during its read
	// whose key no record had a cell for raised Mirror.unknown instead;
	// the new cells are raised to it after publication, and entries using
	// a new cell are not answered until then (sealed).
	newCells []*markCell
	added    []*mirrorEntry // the entries this record's read produced
	sealed   atomic.Bool
	fullSeq  uint64 // the stamp of the last full read it includes
	keeps    bool   // a keep existed when it was read
}

func (s *mirrorSnap) servable(e *mirrorEntry, all uint64) bool {
	if e.readSeq < all || e.fresh && !s.sealed.Load() {
		return false
	}
	for _, c := range e.cells {
		if c != nil && c.seq.Load() > e.readSeq {
			return false
		}
	}
	return true
}

// snapBuilder makes the next record, reusing the previous record's cells.
type snapBuilder struct {
	old   *mirrorSnap
	next  *mirrorSnap
	isNew map[*markCell]bool
}

func newBuilder(old *mirrorSnap, keyed bool) *snapBuilder {
	b := &snapBuilder{old: old, isNew: map[*markCell]bool{}, next: &mirrorSnap{entries: map[heldKey]*mirrorEntry{}, others: map[heldKey]*mirrorEntry{}, several: map[core.RatingKey]heldVersions{},
		keepCells: map[int64]*markCell{}, holdCells: map[int64]*markCell{}, titleCells: map[core.RatingKey]*markCell{}, vaultCells: map[string]*markCell{},
		showCells: map[int64]*markCell{}}}
	if keyed && old != nil {
		// A keyed read changes a few keeps: the rest, and every cell
		// (some may go unused until the next full read), carry over.
		b.next.entries = maps.Clone(old.entries)
		b.next.others = maps.Clone(old.others)
		b.next.several = maps.Clone(old.several)
		b.next.keepCells = maps.Clone(old.keepCells)
		b.next.holdCells = maps.Clone(old.holdCells)
		b.next.titleCells = maps.Clone(old.titleCells)
		b.next.vaultCells = maps.Clone(old.vaultCells)
		b.next.showCells = maps.Clone(old.showCells)
		b.next.fullSeq = old.fullSeq
	}
	return b
}

func cellOf[K comparable](b *snapBuilder, next map[K]*markCell, old func(*mirrorSnap) map[K]*markCell, k K) *markCell {
	if c := next[k]; c != nil {
		return c
	}
	if b.old != nil {
		if c := old(b.old)[k]; c != nil {
			next[k] = c
			return c
		}
	}
	c := &markCell{}
	next[k] = c
	b.next.newCells = append(b.next.newCells, c)
	b.isNew[c] = true
	return c
}

// Plays is the one rule for a copy that counts for Play and for what is here in a library:
// the page calls the row Ready, or would but for a change of the Usenet providers, on
// which the copy is still to be looked for (NZBCopy.Moved).
func (r TitleRow) Plays() bool {
	return r.State.Kind == Ready || r.NZB != nil && r.NZB.Moved && r.State == (State{Kind: NotHeld, Detail: Unconfirmed})
}

// add adds the title's rows, one for each version it stands in, those the page calls
// Ready to be answered, read at seq;
// configured is the credential map the page read them with.
func (b *snapBuilder) add(k Entry, configured map[string]string, seq uint64) {
	if k.Slot != AutoSlot {
		return
	}
	several := slices.ContainsFunc(k.Rows, func(r TitleRow) bool { return r.Version != "" })
	var versions heldVersions
	for _, row := range k.Rows {
		to := b.next.entries
		if !row.Plays() {
			to = b.next.others
		}
		h := Held{KeepID: k.ID, First: k.ID, Several: several, KeepRevision: k.Revision, BindingRevision: row.Revision, TitleKey: row.TitleKey, Slot: k.Slot, Profile: k.Profile,
			HoldID: row.HoldID, ReleaseID: row.ReleaseID, ReleaseName: row.Hold.Name, VaultKey: row.Hold.VaultKey, Protocol: row.Hold.Protocol, InfoHash: row.Hold.ContentKey,
			FilePath: row.FilePath, FileSize: row.FileSize, PayloadCRC: row.PayloadCRC, BoundBy: row.BoundBy, OpenFailed: row.OpenFailed, Story: row.Story, Show: ShowOf(k.Reasons)}
		if row.Version != "" {
			h.KeepID, h.Slot, h.Profile = row.KeepID, row.Version, row.Profile
		}
		for _, r := range row.Routes {
			if (r.Status == RoutePresent || r.Status == RouteCached) && r.Selection.Covers(row.FilePath) {
				h.Routes = append(h.Routes, HeldRoute{ProviderID: r.ProviderID, AccountFP: r.AccountFP, CredentialFP: configured[r.ProviderID],
					ItemID: r.ItemID, Status: r.Status})
			}
		}
		if row.NZB != nil && row.NZB.Moved { // the row counts no copy on other providers
			h.Routes = append(h.Routes, HeldRoute{ProviderID: UsenetProvider, CredentialFP: configured[UsenetProvider], ItemID: NZBItem(row.FilePath), Status: RoutePresent})
		}
		e := &mirrorEntry{held: h, readSeq: seq, content: [1]string{h.InfoHash}}
		e.cells[0] = cellOf(b, b.next.keepCells, func(s *mirrorSnap) map[int64]*markCell { return s.keepCells }, h.KeepID)
		e.cells[1] = cellOf(b, b.next.holdCells, func(s *mirrorSnap) map[int64]*markCell { return s.holdCells }, h.HoldID)
		e.cells[2] = cellOf(b, b.next.titleCells, func(s *mirrorSnap) map[core.RatingKey]*markCell { return s.titleCells }, h.TitleKey)
		if h.VaultKey != "" {
			e.cells[3] = cellOf(b, b.next.vaultCells, func(s *mirrorSnap) map[string]*markCell { return s.vaultCells }, h.VaultKey)
		}
		if h.Show != 0 {
			e.cells[4] = cellOf(b, b.next.showCells, func(s *mirrorSnap) map[int64]*markCell { return s.showCells }, h.Show)
		}
		if h.First != h.KeepID {
			e.cells[5] = cellOf(b, b.next.keepCells, func(s *mirrorSnap) map[int64]*markCell { return s.keepCells }, h.First)
		}
		for _, c := range e.cells {
			e.fresh = e.fresh || c != nil && b.isNew[c]
		}
		to[heldKey{row.TitleKey, h.Slot}] = e
		b.next.added = append(b.next.added, e)
		if !several {
			continue
		}
		if row.Plays() {
			versions.ready = append(versions.ready, e)
		}
		if h.InfoHash != "" && !slices.Contains(versions.contents, h.InfoHash) {
			versions.contents = append(versions.contents, h.InfoHash)
		}
	}
	if several {
		slices.Sort(versions.contents)
		b.next.several[k.TitleKey] = versions
	}
}

// maxMarks bounds the queue of keys to read again: past it, everything.
const maxMarks = 256

// mirrorKeyedLimit is the most keeps one keyed reload reads, besides those of
// the shows it was told of; past it the reload reads everything.
const mirrorKeyedLimit = 64

// mirrorPage is how many keeps one statement batch of a full reload reads.
const mirrorPage = 256

const (
	mirrorRetryMin = time.Second
	mirrorRetryMax = 5 * time.Minute
	// mirrorBackstop is the full reload while any keep exists: it bounds
	// what a lost notification or a change Keep does not hear of (a proof
	// restored outside Keep) can cost. It makes nothing miss.
	mirrorBackstop = time.Hour
	// mirrorListenPoll is how often a node that cannot hear changes checks
	// whether its listener is back, besides the resync it is sent.
	mirrorListenPoll = 5 * time.Second
)

// Mirror is the Ready kept titles in memory, so Play can ask whether a
// title is kept and Ready without touching the database. It is a hint:
// Play checks what it claims again against what it reads anyway.
//
// Changes are heard as keys (EvidenceKeep and its kin); what they name
// misses at once and is read again in the background by the page's own
// projection, by keep or everything. LookupAll and the pin and vault marks,
// which Play can reach, take no lock and allocate nothing.
type Mirror struct {
	// Configured is the live provider to credential map the page reads
	// with (Evidence.Configured). Nil reads with an empty map.
	Configured func() map[string]string
	// Paused, when set, reports that nothing asks the record now (Keep is
	// off): changes are still read, but no hourly read is made. MarkAll
	// starts it again.
	Paused func() bool
	// AfterRead, if set, runs on the worker after each successful read.
	AfterRead func(context.Context)
	// Settled is closed once the server's start has settled; nil: nothing
	// to wait for. The kept list's full read waits for it (listWorker), the
	// record never does.
	Settled <-chan struct{}
	Log     *slog.Logger
	now     func() time.Time

	snap         atomic.Pointer[mirrorSnap]
	seq          atomic.Uint64 // the number of the last change heard
	all          atomic.Uint64 // the last change of everything
	unknown      atomic.Uint64 // the last change, heard during a read, of a key no record had a cell for
	reading      atomic.Bool   // a read is between taking its work and sealing its record
	disconnected atomic.Bool   // the listener is down: nothing is answered until a read after the resync
	needFull     atomic.Bool   // the next read reads everything
	hinted       atomic.Bool   // a pin or vault change marked held entries: read their keeps again
	pendingSince atomic.Int64  // unix milliseconds of the oldest change not yet read again; 0 none
	// noKeeps is set once a read found no keep and nothing was heard
	// since: pin and vault changes are then ignored, so an install that
	// keeps nothing pays nothing.
	noKeeps atomic.Bool

	qmu   sync.Mutex // guards queue; never taken by LookupAll or the pin and vault marks
	queue []string   // keys to read again

	// busMu serializes every change of disconnected: the listener going
	// down, its resync, the check when listening starts and the worker's
	// own heal, which reads the bus state inside it. Never taken on Play.
	busMu sync.Mutex

	list   *listWorker // the kept list's index, told of every read
	kick   chan struct{}
	once   sync.Once
	origin string

	reloads, failures atomic.Uint64
	lastReload        atomic.Int64 // unix milliseconds of the last successful read
	nextFull          atomic.Int64 // unix milliseconds of the backstop read; 0 none
	failing           atomic.Int64 // consecutive failed reads
	seams             *mirrorSeams
}

// mirrorSeams lets tests drive the worker.
type mirrorSeams struct {
	idle         func()                       // the worker has nothing to do and waits
	before       func()                       // a read is about to take its work
	afterRead    func()                       // the database read is done, before publication
	afterPublish func()                       // the record is published, before it is sealed
	marking      func()                       // a change found its cell (or none), before it raises it
	lookup       func()                       // LookupAll loaded the record, before it reads the listener's state
	healing      func()                       // the heal found the bus connected, before it acts on that
	backoff      func(retry <-chan time.Time) // a failed read is about to wait for its backoff
	backoffEnded func(retry <-chan time.Time) // the backoff wait has ended
	listenCheck  func()                       // listening started and found the bus down, before it acts on that
	// timer replaces time.NewTimer for the backoff and the backstop.
	timer func(time.Duration) (<-chan time.Time, func() bool)
}

func (m *Mirror) init() {
	m.once.Do(func() {
		m.kick = make(chan struct{}, 1)
		m.list = newListWorker()
		if m.now == nil {
			m.now = time.Now
		}
		m.origin = clusterbus.NewOrigin()
	})
}

func (m *Mirror) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *Mirror) wake() {
	m.pendingSince.CompareAndSwap(0, m.clock().UnixMilli())
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// LookupAll appends to into the copies of a title that is Ready, one for each of its
// versions that has one, the first version first. A title not held, named
// by a change heard after it was read, a record not yet built, or a node
// that cannot hear changes has none. It takes no lock, allocates nothing while into
// has room and never touches the database. The returned routes must not be
// modified.
func (m *Mirror) LookupAll(title core.RatingKey, into []Held) []Held {
	// The record first, the listener's state after it, then the marks: a
	// record published while the listener was down is never served by a
	// reader that saw it up before that record existed.
	s := m.snap.Load()
	if m.seams != nil && m.seams.lookup != nil {
		m.seams.lookup()
	}
	if s == nil || m.disconnected.Load() {
		return into
	}
	all := m.all.Load()
	versions, several := s.several[title]
	if !several {
		if e := s.entries[heldKey{title, AutoSlot}]; e != nil && s.servable(e, all) {
			into = append(into, e.held)
		}
		return into
	}
	for _, e := range versions.ready {
		if s.servable(e, all) {
			into = append(into, e.held)
		}
	}
	return into
}

// Contents are the content keys of what a title is bound to in its versions, Ready or
// not, as the last read saw it, each once and in one order: also while a change of it is
// being read again, where LookupAll has nothing. That is enough for what was judged about
// a release when it was bound, and for nothing else. It costs what LookupAll does. They
// must not be modified.
func (m *Mirror) Contents(title core.RatingKey) []string {
	s := m.snap.Load()
	if s == nil {
		return nil
	}
	if versions, several := s.several[title]; several {
		return versions.contents
	}
	e := cmp.Or(s.entries[heldKey{title, AutoSlot}], s.others[heldKey{title, AutoSlot}])
	if e == nil || e.held.InfoHash == "" {
		return nil
	}
	return e.content[:]
}

// Len is how many titles the record holds.
func (m *Mirror) Len() int {
	s := m.snap.Load()
	if s == nil {
		return 0
	}
	n := len(s.entries)
	for _, versions := range s.several {
		n -= max(0, len(versions.ready)-1)
	}
	return n
}

// markCell records change n against the published record: the cell find
// returns, or, when the record has none and a read runs (it may make one),
// the unknown mark. It returns whether a held cell was raised. Once a
// record is published, a change that saw the one before is applied again.
func (m *Mirror) markCell(n uint64, find func(*mirrorSnap) *markCell) bool {
	for {
		// reading first: once it reads false, any read that ran has sealed
		// its record, and any read that starts begins after this change.
		reading := m.reading.Load()
		s := m.snap.Load()
		var c *markCell
		if s != nil {
			c = find(s)
		}
		if m.seams != nil && m.seams.marking != nil {
			m.seams.marking()
		}
		switch {
		case c != nil:
			raise(&c.seq, n)
		case reading:
			raise(&m.unknown, n)
		default:
			return false
		}
		if m.snap.Load() == s {
			return c != nil
		}
	}
}

// Mark records committed changes from Keep's writes and other nodes': what
// keys name misses until it is read again, and is queued to be read. An
// empty key is everything. It never blocks on a read.
func (m *Mirror) Mark(keys ...string) {
	if m == nil || len(keys) == 0 {
		return
	}
	var queue []string
	for _, k := range keys {
		find := finder(k)
		if find == nil {
			m.MarkAll()
			continue
		}
		m.markCell(m.seq.Add(1), find)
		queue = append(queue, k)
	}
	if len(queue) > 0 {
		m.qmu.Lock()
		m.queue = append(m.queue, queue...)
		if len(m.queue) > maxMarks {
			m.queue = nil
			m.needFull.Store(true)
		}
		// Store keys name keeps and holds: a keep may exist again.
		m.noKeeps.Store(false)
		m.qmu.Unlock()
	}
	m.wake()
}

// finder returns how to find a key's cell in a record; nil for the empty
// key or one it cannot read (everything).
func finder(key string) func(*mirrorSnap) *markCell {
	kind, arg, _ := strings.Cut(key, ":")
	if kind == "v" && arg != "" {
		return func(s *mirrorSnap) *markCell { return s.vaultCells[arg] }
	}
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		return nil
	}
	switch kind {
	case "k":
		return func(s *mirrorSnap) *markCell { return s.keepCells[id] }
	case "h":
		return func(s *mirrorSnap) *markCell { return s.holdCells[id] }
	case "t":
		return func(s *mirrorSnap) *markCell { return s.titleCells[core.RatingKey(id)] }
	case "s":
		return func(s *mirrorSnap) *markCell { return s.showCells[id] }
	}
	return nil
}

// MarkAll makes every title miss until everything is read again. It takes
// no lock.
func (m *Mirror) MarkAll() {
	if m == nil {
		return
	}
	raise(&m.all, m.seq.Add(1))
	m.needFull.Store(true)
	m.wake()
}

// MarkTitle records a pin change of one title (zero: every title). The
// Mark methods accept a nil record. Like MarkVault it may be called while
// serving Play: see hint.
func (m *Mirror) MarkTitle(key core.RatingKey) {
	if m == nil || m.idleEmpty() {
		return
	}
	if key == 0 {
		m.MarkAll()
		return
	}
	m.hint(func(s *mirrorSnap) *markCell { return s.titleCells[key] })
}

// MarkVault records a change to a vault record ("" every record).
func (m *Mirror) MarkVault(key string) {
	if m == nil || m.idleEmpty() {
		return
	}
	if key == "" {
		m.MarkAll()
		return
	}
	m.hint(func(s *mirrorSnap) *markCell { return s.vaultCells[key] })
}

// idleEmpty reports that the record keeps nothing and no read is under way,
// so a pin or vault change cannot concern it. A read that will find the
// first keep may be running while noKeeps is still set: it must hear them.
// reading is loaded first: a read that starts after it reads the change.
func (m *Mirror) idleEmpty() bool {
	return !m.reading.Load() && m.noKeeps.Load()
}

// hint marks a pin or vault key without a lock or an allocation. A key the
// record holds makes its entries miss, and the worker reads their keeps
// again; every kept title's keys are held, Ready or not. A key it does not
// hold matters only to a read under way (marked through unknown), or to a
// title that is not bound to what it names yet, whose binding is a change
// of its own.
func (m *Mirror) hint(find func(*mirrorSnap) *markCell) {
	if m.markCell(m.seq.Add(1), find) {
		m.hinted.Store(true)
		m.wake()
	}
}

// MirrorStatus is the record's state for the status page.
type MirrorStatus struct {
	Size            int     `json:"size"`
	Built           bool    `json:"built"`
	Listening       bool    `json:"listening"`
	LastReload      string  `json:"lastReload,omitempty"`
	NextFullReload  string  `json:"nextFullReload,omitempty"`
	DirtyAgeSeconds float64 `json:"dirtyAgeSeconds"`
	Pending         int     `json:"pending"`
	Reloads         uint64  `json:"reloads"`
	Failures        uint64  `json:"failures"`
	Failing         int64   `json:"failing"`
}

// Status reports the record's size, last reload, the age of the oldest
// change not yet read again, the work waiting, and its reload and failure
// counts.
func (m *Mirror) Status() MirrorStatus {
	st := MirrorStatus{Size: m.Len(), Reloads: m.reloads.Load(), Failures: m.failures.Load(), Failing: m.failing.Load(), Listening: !m.disconnected.Load()}
	s := m.snap.Load()
	st.Built = s != nil && s.fullSeq >= m.all.Load() && st.Listening
	stamp := func(ms int64) string {
		if ms == 0 {
			return ""
		}
		return time.UnixMilli(ms).UTC().Format(time.RFC3339)
	}
	st.LastReload, st.NextFullReload = stamp(m.lastReload.Load()), stamp(m.nextFull.Load())
	if at := m.pendingSince.Load(); at != 0 {
		st.DirtyAgeSeconds = float64(m.clock().UnixMilli()-at) / 1000
	}
	m.qmu.Lock()
	st.Pending = len(m.queue)
	m.qmu.Unlock()
	if m.needFull.Load() {
		st.Pending++
	}
	return st
}

func (m *Mirror) timer(d time.Duration) (<-chan time.Time, func() bool) {
	if m.seams != nil && m.seams.timer != nil {
		return m.seams.timer(d)
	}
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// Run listens to bus (nil on a single server) and builds the record in the
// background, keeping it current until ctx ends: everything at start (until
// Keep's schema is ready, each read is retried), then what each change
// names, a full read hourly while any keep exists and it is not Paused, and a failed read again
// after a backoff that new changes do not shorten. connected, when set,
// reports whether the bus listener is up. Attach must have been called.
func (m *Mirror) Run(ctx context.Context, s *Store, bus clusterbus.Bus, connected func() bool) {
	m.init()
	defer m.listen(bus, connected)()
	var list sync.WaitGroup
	defer list.Wait()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	m.list.settled = m.Settled
	list.Go(func() { m.list.run(ctx, s, m.Log) })
	m.needFull.Store(true)
	var retry <-chan time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		if retry != nil {
			// A failed read waits for its backoff alone.
			if m.seams != nil && m.seams.backoff != nil {
				m.seams.backoff(retry)
			}
			select {
			case <-ctx.Done():
				return
			case <-retry:
			}
			if m.seams != nil && m.seams.backoffEnded != nil {
				m.seams.backoffEnded(retry)
			}
			retry = nil
		}
		m.heal(connected)
		if m.disconnected.Load() {
			// A record read now could not be served: wait for the resync
			// or the heal, which mark everything.
			m.idle(ctx, connected)
			continue
		}
		if due := m.nextFull.Load(); due != 0 && m.clock().UnixMilli() >= due {
			m.needFull.Store(true)
		}
		if m.hinted.Swap(false) {
			m.repair(m.snap.Load())
		}
		if !m.hasWork() {
			m.pendingSince.Store(0)
			if !m.hasWork() {
				m.idle(ctx, connected)
				continue
			}
		}
		m.pendingSince.CompareAndSwap(0, m.clock().UnixMilli())
		select {
		case <-m.kick:
		default:
		}
		full, err := m.reload(ctx, s)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			n := m.failing.Add(1)
			if !errors.Is(err, ErrPending) { // else it waits for an upgrade
				m.failures.Add(1)
				if m.Log != nil {
					m.Log.Warn("keep: Ready record read failed", "err", err, "failures", n)
				}
			}
			retry, _ = m.timer(min(mirrorRetryMin<<min(n-1, 20), mirrorRetryMax))
			continue
		}
		m.failing.Store(0)
		switch {
		case m.noKeeps.Load() || m.Paused != nil && m.Paused():
			m.nextFull.Store(0)
		case full || m.nextFull.Load() == 0:
			// The backstop counts from the last full read, or starts with
			// the first keep heard of. A keyed read does not move it.
			m.nextFull.Store(m.clock().Add(mirrorBackstop).UnixMilli())
		}
	}
}

func (m *Mirror) hasWork() bool {
	if m.needFull.Load() {
		return true
	}
	m.qmu.Lock()
	defer m.qmu.Unlock()
	return len(m.queue) > 0
}

// idle waits for a change, the backstop, or (while the listener is down)
// the next check of it.
func (m *Mirror) idle(ctx context.Context, connected func() bool) {
	if m.seams != nil && m.seams.idle != nil {
		m.seams.idle()
	}
	var due, poll <-chan time.Time
	if at := m.nextFull.Load(); at != 0 && !m.disconnected.Load() {
		c, stop := m.timer(time.Duration(at-m.clock().UnixMilli()) * time.Millisecond)
		defer stop()
		due = c
	}
	if m.disconnected.Load() && connected != nil {
		c, stop := m.timer(mirrorListenPoll)
		defer stop()
		poll = c
	}
	select {
	case <-ctx.Done():
	case <-m.kick:
	case <-due:
	case <-poll:
	}
}

// listen subscribes to other nodes' changes, the vault's invalidations and
// the listener's state. A node whose listener is down answers nothing
// until a read that began after it is back.
func (m *Mirror) listen(bus clusterbus.Bus, connected func() bool) (stop func()) {
	if bus == nil {
		return func() {}
	}
	stops := []func(){
		bus.Subscribe(MirrorTopic, func(msg []byte) {
			from, payload := clusterbus.Untag(msg)
			if from == m.origin {
				return
			}
			if len(payload) == 0 {
				m.MarkAll()
				return
			}
			m.Mark(strings.Split(string(payload), ",")...)
		}),
		bus.Subscribe(cluster.TopicDisconnected, func([]byte) {
			m.busMu.Lock()
			defer m.busMu.Unlock()
			m.disconnected.Store(true)
			m.MarkAll()
		}),
		bus.Subscribe(cluster.TopicResync, func([]byte) { m.resync() }),
		bus.Subscribe(vaultTopic, func(msg []byte) {
			_, key := clusterbus.Untag(msg)
			m.MarkVault(string(key))
		}),
	}
	m.busMu.Lock()
	if connected != nil && !connected() {
		if m.seams != nil && m.seams.listenCheck != nil {
			m.seams.listenCheck()
		}
		m.disconnected.Store(true)
		m.MarkAll()
	}
	m.busMu.Unlock()
	return func() {
		for _, f := range stops {
			f()
		}
	}
}

// resync follows a listener that is up again: everything is marked before
// answering is allowed again, so only a read that began after it serves.
func (m *Mirror) resync() {
	m.busMu.Lock()
	defer m.busMu.Unlock()
	m.MarkAll()
	m.disconnected.Store(false)
}

// heal follows a listener found up again with no resync event: the bus
// state is read under busMu, so a disconnect cannot fall between the check
// and the clear; everything is marked before answering is allowed.
func (m *Mirror) heal(connected func() bool) {
	if connected == nil || !m.disconnected.Load() {
		return
	}
	m.busMu.Lock()
	defer m.busMu.Unlock()
	if !m.disconnected.Load() || !connected() {
		return
	}
	if m.seams != nil && m.seams.healing != nil {
		m.seams.healing()
	}
	m.MarkAll()
	m.disconnected.Store(false)
}

// repair queues the keeps of entries the record holds but may not answer,
// so a pin or vault change is read again; after a read, only the entries
// it produced are looked at (a change to the others during the read was
// queued by its writer, or is a pin or vault change, which repairs all).
func (m *Mirror) repair(s *mirrorSnap) {
	if s != nil {
		m.repairEntries(s, s.all())
	}
}

func (m *Mirror) repairEntries(s *mirrorSnap, entries iter.Seq[*mirrorEntry]) {
	if s == nil || m.disconnected.Load() || m.needFull.Load() {
		return
	}
	all := m.all.Load()
	var keys []string
	seen := map[string]bool{}
	for e := range entries {
		if s.servable(e, all) {
			continue
		}
		key := EvidenceKeep(e.held.First)
		if c := e.cells[4]; c != nil && c.seq.Load() > e.readSeq {
			key = EvidenceShow(e.held.Show) // for all of its episodes at once
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return
	}
	m.qmu.Lock()
	m.queue = append(m.queue, keys...)
	if len(m.queue) > maxMarks {
		m.queue = nil
		m.needFull.Store(true)
	}
	m.qmu.Unlock()
}

// reload reads again what is queued: everything when asked (or nothing is
// built), else the keeps the keys name. The sequence is taken before the
// database is read; the record is published, then its new cells take any
// change heard during the read for keys no record held, then it is sealed.
// A failed read puts its work back.
func (m *Mirror) reload(ctx context.Context, s *Store) (full bool, err error) {
	m.init()
	m.reading.Store(true)
	defer m.reading.Store(false)
	if m.seams != nil && m.seams.before != nil {
		m.seams.before()
	}
	m.qmu.Lock()
	keys := m.queue
	m.queue = nil
	m.qmu.Unlock()
	old := m.snap.Load()
	full = m.needFull.Swap(false) || old == nil || old.overgrown()
	seq := m.seq.Load()
	e := Evidence{Configured: map[string]string{}}
	if m.Configured != nil {
		for p, c := range m.Configured() {
			e.Configured[p] = c
		}
	}
	var next *mirrorSnap
	var read []int64 // the keeps a keyed read read again, or found gone, as far as the list has them
	if !full {
		next, read, full, err = m.readKeyed(ctx, s, old, keys, e, seq)
	}
	if full && err == nil {
		next, err = m.readAll(ctx, s, old, e, seq)
	}
	if err != nil {
		m.qmu.Lock()
		m.queue = append(keys, m.queue...)
		if len(m.queue) > maxMarks {
			m.queue = nil
			full = true
		}
		m.qmu.Unlock()
		if full {
			m.needFull.Store(true)
		}
		return full, err
	}
	if m.seams != nil && m.seams.afterRead != nil {
		m.seams.afterRead()
	}
	m.snap.Store(next)
	if m.seams != nil && m.seams.afterPublish != nil {
		m.seams.afterPublish()
	}
	u := m.unknown.Load()
	for _, c := range next.newCells {
		raise(&c.seq, u)
	}
	next.sealed.Store(true)
	m.reloads.Add(1)
	m.lastReload.Store(m.clock().UnixMilli())
	m.qmu.Lock()
	switch {
	case next.keeps:
		m.noKeeps.Store(false)
	case len(m.queue) == 0 && !m.needFull.Load():
		m.noKeeps.Store(true)
	}
	m.qmu.Unlock()
	m.repairEntries(next, slices.Values(next.added))
	// Play has its record. The list follows on its own.
	m.list.hear(full, read...)
	if m.AfterRead != nil {
		m.AfterRead(ctx)
	}
	return full, nil
}

// readAll reads every film and episode keep through the page.
func (m *Mirror) readAll(ctx context.Context, s *Store, old *mirrorSnap, e Evidence, seq uint64) (*mirrorSnap, error) {
	b := newBuilder(old, false)
	keeps := false
	for after := int64(0); ; {
		page, err := s.Page(ctx, after, mirrorPage, e)
		if err != nil {
			return nil, err
		}
		for _, k := range page.Keeps {
			keeps = true
			b.add(k, e.Configured, seq)
		}
		if len(page.Keeps) < mirrorPage {
			break
		}
		after = page.Keeps[len(page.Keeps)-1].ID
	}
	if !keeps {
		// Show keeps are not on the page but are keeps.
		var err error
		if keeps, err = anyKeep(ctx, s.db); err != nil {
			return nil, err
		}
	}
	b.next.keeps = keeps
	b.next.fullSeq = seq
	return b.next, nil
}

func anyKeep(ctx context.Context, q querier) (bool, error) {
	var any bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_titles)`).Scan(&any)
	return any, err
}

// readKeyed reads again, in one snapshot, the keeps the keys name: those
// of the entries they name now, and those the database binds to them. A show
// names the episodes the record has of it and those its reasons name now, so
// one that a person goes on keeping stays. A title is read whole, with all of its
// versions, and counts once, whichever of its rows is named. Too many read everything
// instead (full), a show's not counted.
func (m *Mirror) readKeyed(ctx context.Context, s *Store, old *mirrorSnap, keys []string, e Evidence, seq uint64) (next *mirrorSnap, read []int64, full bool, err error) {
	ids, ofShows := map[int64]bool{}, map[int64]bool{}
	shows := map[int64]bool{}
	named := map[string]bool{}
	holds, titles, vaults := map[int64]bool{}, map[core.RatingKey]bool{}, map[string]bool{}
	for _, k := range keys {
		named[k] = true
		kind, arg, _ := strings.Cut(k, ":")
		id, _ := strconv.ParseInt(arg, 10, 64)
		switch kind {
		case "k":
			// Below: it can be a further version's.
		case "h":
			holds[id] = true
		case "t":
			titles[core.RatingKey(id)] = true
		case "v":
			vaults[arg] = true
		case "s":
			shows[id] = true
		}
	}
	// The titles of the entries the keys name now, by their first rows, as all below.
	firsts := map[int64]int64{} // of the rows that the record has
	for en := range old.all() {
		h := en.held
		firsts[h.KeepID], firsts[h.First] = h.First, h.First
		if shows[h.Show] {
			ofShows[h.First] = true
		}
		if holds[h.HoldID] || titles[h.TitleKey] || h.VaultKey != "" && vaults[h.VaultKey] {
			ids[h.First] = true
		}
	}
	var found []Entry
	var keeps bool
	err = s.snapshot(ctx, func(st *Store) error {
		var unknown []int64 // rows that the record does not have
		for k := range named {
			kind, arg, _ := strings.Cut(k, ":")
			var q string
			var a any
			into := ids
			switch kind {
			case "s":
				q, a, into = showEpisodesSQL, arg, ofShows
			case "k":
				id, err := strconv.ParseInt(arg, 10, 64)
				if err != nil {
					return err
				}
				if first := firsts[id]; first != 0 {
					ids[first] = true
				} else {
					unknown = append(unknown, id)
				}
				continue
			case "t", "h":
				id, err := strconv.ParseInt(arg, 10, 64)
				if err != nil {
					return err
				}
				q, a = `SELECT `+titleSQL("b.keep_id")+` FROM keep_bindings b WHERE b.title_key=?`, id
				if kind == "h" {
					q = `SELECT ` + titleSQL("b.keep_id") + ` FROM keep_bindings b WHERE b.hold_id=?`
				}
			case "v":
				protocol, content := UsenetProtocol, arg
				if hash, ok := strings.CutPrefix(arg, "bt:"); ok {
					protocol, content = core.ProtocolTorrent, hash
				}
				q, a = `SELECT `+titleSQL("b.keep_id")+` FROM keep_holds h JOIN keep_bindings b ON b.hold_id=h.id WHERE h.protocol='`+protocol+`' AND h.content_key=?`, content
			default:
				return fmt.Errorf("keep: unknown Ready record key %q", k)
			}
			if err := st.each(ctx, q, func(rows *sql.Rows) error {
				var id int64
				err := rows.Scan(&id)
				into[id] = true
				return err
			}, a); err != nil {
				return err
			}
			if len(ids) > mirrorKeyedLimit {
				full = true
				return nil
			}
		}
		if len(unknown) > 0 {
			// One of a further version is its title's; one that nobody keeps is read as gone.
			titles, err := st.firstRows(ctx, unknown)
			if err != nil {
				return err
			}
			for _, id := range titles {
				ids[id] = true
			}
		}
		if len(ids) > mirrorKeyedLimit {
			full = true
			return nil
		}
		if err := st.pageReady(ctx); err != nil {
			return err
		}
		all := maps.Clone(ids)
		maps.Copy(all, ofShows)
		for part := range slices.Chunk(slices.Sorted(maps.Keys(all)), mirrorPage) {
			var page Page
			if err := st.readKeeps(ctx, &page, part, e); err != nil {
				return err
			}
			found = append(found, page.Keeps...)
		}
		read = slices.Collect(maps.Keys(ids))
		maps.Copy(ids, ofShows)
		for _, k := range found {
			if ofShows[k.ID] && Listed(k.Reasons) {
				read = append(read, k.ID)
			}
		}
		// A keep read, or a held one not read again, is a keep. Else
		// perhaps the last one went: ask, so the record idles.
		keeps = len(found) > 0
		for en := range old.all() {
			keeps = keeps || !ids[en.held.First]
		}
		if !keeps {
			var err error
			keeps, err = anyKeep(ctx, st.db)
			return err
		}
		return nil
	})
	if err != nil || full {
		return nil, nil, full, err
	}
	b := newBuilder(old, true)
	for _, held := range []map[heldKey]*mirrorEntry{b.next.entries, b.next.others} {
		maps.DeleteFunc(held, func(_ heldKey, en *mirrorEntry) bool {
			if ids[en.held.First] {
				delete(b.next.several, en.held.TitleKey)
			}
			return ids[en.held.First]
		})
	}
	for _, k := range found {
		b.add(k, e.Configured, seq)
	}
	b.next.keeps = keeps
	if len(b.next.entries)+len(b.next.others) == 0 {
		// Nothing kept: no cell can matter (a key held again later gets
		// a new cell, raised to unknown if it was marked during its read).
		next := newBuilder(nil, false).next
		next.fullSeq, next.keeps = b.next.fullSeq, keeps
		return next, read, false, nil
	}
	return b.next, read, false, nil
}

// cellCount is the number of cells the record keeps.
func (s *mirrorSnap) cellCount() int {
	return len(s.keepCells) + len(s.holdCells) + len(s.titleCells) + len(s.vaultCells) + len(s.showCells)
}

// all are the entries of every kept title, Ready or not.
func (s *mirrorSnap) all() iter.Seq[*mirrorEntry] {
	return func(yield func(*mirrorEntry) bool) {
		for _, m := range []map[heldKey]*mirrorEntry{s.entries, s.others} {
			for _, e := range m {
				if !yield(e) {
					return
				}
			}
		}
	}
}

// overgrown reports that keyed reads left more cells than the entries can
// use (four each, one for each show and one for the first row of a title in several
// versions) by more than one keyed read's worth: the next read is a full one, which
// keeps only the cells of what is held.
func (s *mirrorSnap) overgrown() bool {
	n := len(s.entries) + len(s.others)
	return s.cellCount()-len(s.showCells) > 4*n+len(s.several)+mirrorKeyedLimit || len(s.showCells) > n+mirrorKeyedLimit
}

// MirrorTopic carries Ready evidence keys between nodes.
const MirrorTopic = "keep:ready"

// vaultTopic is the vault's own invalidation topic (clusterbus).
const vaultTopic = "invalidate:vault"

// TxPublisher sends an event inside a database transaction
// (cluster.TxPublisher).
type TxPublisher interface {
	PublishTx(ctx context.Context, tx *sql.Tx, topic string, payload []byte) error
}

// Attach registers m on s; call it before any writer can commit, so no
// change goes unheard (the first read may come later). This node's changes
// mark m after their commit, and after a commit whose outcome is unknown.
// On a cluster whose bus sends inside a transaction (tp) each change's
// keys are published in its own transaction, so a peer hears of every
// committed change; a bus without (tests) publishes after the commit. bus
// and tp may be nil (a single server). The returned function detaches.
func (m *Mirror) Attach(s *Store, bus clusterbus.Bus, tp TxPublisher) (detach func()) {
	m.init()
	payload := func(keys []string) []byte {
		joined := strings.Join(keys, ",")
		if slices.Contains(keys, "") || len(joined) > cluster.MaxPayload-128 {
			joined = "" // everything
		}
		return clusterbus.Tag(m.origin, []byte(joined))
	}
	// A write of the kept list that a full read of it must follow.
	stops := []func(){s.onListLeft(func() { m.list.hear(true) }), s.onListShows(func(shows []int64) { m.list.hear(false, shows...) })}
	switch {
	case tp != nil:
		stops = append(stops, s.OnEvidenceTx(func(ctx context.Context, tx *sql.Tx, keys []string) error {
			return tp.PublishTx(ctx, tx, MirrorTopic, payload(keys))
		}))
		stops = append(stops, s.OnEvidence(func(_ context.Context, keys []string) { m.Mark(keys...) }))
	case bus != nil:
		stops = append(stops, s.OnEvidence(func(ctx context.Context, keys []string) {
			m.Mark(keys...)
			pub, cancel := context.WithTimeout(context.WithoutCancel(ctx), clusterbus.PublishTimeout)
			defer cancel()
			if err := bus.Publish(pub, MirrorTopic, payload(keys)); err != nil && m.Log != nil {
				m.Log.Warn("keep: Ready record change not sent", "err", err)
			}
		}))
	default:
		stops = append(stops, s.OnEvidence(func(_ context.Context, keys []string) { m.Mark(keys...) }))
	}
	return func() {
		for _, f := range stops {
			f()
		}
	}
}

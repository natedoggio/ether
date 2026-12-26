package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// keepPageLife is how long one read of an account's newest page serves the
// adds that follow it.
const keepPageLife = 5 * time.Minute

// keepReadingLife is how long a reading of the whole account serves the
// matcher. The scheduled reading comes round in the same time.
const keepReadingLife = 6 * time.Hour

// keepPauseMin and keepPauseMax bound the pause after a read that failed.
const keepPauseMin, keepPauseMax = time.Minute, 30 * time.Minute

// keepLeftAfter is the failed read of the newest page in a row at which nobody
// waits for the account any more.
const keepLeftAfter = 3

// keepChangesMax bounds what is remembered between two readings; the oldest
// goes first.
const keepChangesMax = 4096

// keepKnown is what Ether knows of an account's items without asking the
// provider: the last reading of its whole list, and what happened since, which
// is what Ether itself added, looked up or deleted and what the newest page
// showed. It is kept in memory only, one for each account. A row is a hint: an
// item is read by its id before anything follows from it, and a hash without a
// row says nothing.
//
// It is of one user. When the service names another behind the key, or one for the first time,
// a new one takes its place (entry.belongs). Whoever reads the account, looks something up or
// adds there takes it first and goes by that one to the end: once another has its place
// (entry.knows) what he has is nobody's, and what he writes is read by nobody. So nothing in
// it may be about the key: the requests, the adds of the hour and a refused login are counted
// elsewhere, and what is handed over is said in belongs.
type keepKnown struct {
	*keepTurns
	account string // its user, as Keep names it (Observation.AccountFP); "" before he was named

	mu      sync.Mutex
	last    *keepSnapshot             // the last reading of the whole list that ended
	changes map[keepRowKey]keepChange // newer than last
	page    keepPage
	whole   keepTry // reading the whole list

	// The torrents that are on the account and not in the last reading ask for
	// another one. If that does not show them either, the next such reading
	// waits (seek).
	want map[string]bool
	seek keepTry

	reads map[string]time.Time // an open add (LastKeepReading): asked for its own reading

	said map[string]keepSaid // by torrent, on an account without items (keep_said.go)
	past KeepPast            // of searches there

	hinted bool          // the last add of Keep went as one that is cached (keepHinted)
	turned [2]keepTurned // it takes no add, or no download (noteTurned)

	places    int           // how many torrents it downloads at a time, 0 before an answer to an add named that
	planned   int           // and by its plan (torBoxPlaces), 0 before the account was read
	noPlace   time.Time     // until when nothing unattended is added that may download (keepWaitsForPlace)
	placeWait time.Duration // the last wait for that (noneFor)
	count     keepCount     // the last count of its downloads
	sent      int           // Keep's adds that may download: those that left or are about to
	ended     int           // and those of them that are over (keepCount.ended)
}

// keepTurns admits one reader at a time for the whole list, one for the newest page and one
// for the count of its downloads, whoever is behind the key.
type keepTurns struct{ reading, paging, counting keepPermit }

func newKeepKnown() *keepKnown { return &keepKnown{keepTurns: &keepTurns{}} }

// keepSnapshot is a reading as it was. known are its rows and those beyond them
// (keepKnown.beyond), byHash when it ended: only its own were seen by it. noted,
// guarded by the reading permit, are the entries the leader has written it down
// for: two can name the same account.
type keepSnapshot struct {
	Observation
	began  time.Time
	known  []ObservedItem
	byHash map[string][]ObservedItem
	noted  map[*entry]bool
}

// keepPage is the last read of the newest page in its proper form, on Offcloud
// of the whole history, and what came of the reads since.
type keepPage struct {
	at    time.Time
	rows  []ObservedItem
	began time.Time // the last read that counts, good or bad
	keepTry
}

// keepTry is a read that failed so many times in a row. Its error is
// everybody's answer until the next try.
type keepTry struct {
	failed int
	err    error
	next   time.Time
}

func (t *keepTry) fails(err error, now time.Time, first, longest time.Duration) {
	t.next = now.Add(min(first<<min(t.failed, 10), longest))
	t.failed, t.err = t.failed+1, err
}

func (t *keepTry) rests(now time.Time) bool { return now.Before(t.next) }

type keepChange struct {
	ObservedItem // a failed one is also one that is gone
	at           time.Time
}

// keepPermit admits one reader at a time. Who waits for it may leave.
type keepPermit struct {
	once sync.Once
	c    chan struct{}
}

func (p *keepPermit) ready() { p.once.Do(func() { p.c = make(chan struct{}, 1) }) }

func (p *keepPermit) take(ctx context.Context) (release func(), err error) {
	p.ready()
	select {
	case p.c <- struct{}{}:
		return func() { <-p.c }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// try takes the permit if nobody has it.
func (p *keepPermit) try() (release func(), ok bool) {
	p.ready()
	select {
	case p.c <- struct{}{}:
		return func() { <-p.c }, true
	default:
		return nil, false
	}
}

// known is the item's identity. A row without a usable id is known by its hash.
func (it ObservedItem) known() keepRowKey { return keepRowKey{it.Kind, cmp.Or(it.ID, it.Hash)} }

// learn records what the provider said of one item at the given time.
func (k *keepKnown) learn(it ObservedItem, at time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if it.Hash == "" && it.State != ObservedFailed { // the answer left it out (KeepLookup.Names)
		rows := []ObservedItem{k.changes[it.known()].ObservedItem}
		if rows = append(rows, k.page.rows...); k.last != nil {
			rows = append(rows, k.last.known...)
		}
		i := slices.IndexFunc(rows, func(r ObservedItem) bool { return r.known() == it.known() && r.Hash != "" })
		if i < 0 {
			return
		}
		it.Hash = rows[i].Hash
	}
	k.note(it, at)
}

// note is learn with the lock held. A torrent without a usable id is known as
// long as its page (items).
func (k *keepKnown) note(it ObservedItem, at time.Time) {
	key := it.known()
	if it.ID == "" || k.last != nil && at.Before(k.last.began) || k.changes[key].at.After(at) {
		return
	}
	if k.changes == nil {
		k.changes = map[keepRowKey]keepChange{}
	}
	k.changes[key] = keepChange{it, at}
	if len(k.changes) > keepChangesMax {
		// A quarter at once, so that not every change has to look for the oldest.
		oldest := slices.SortedFunc(maps.Keys(k.changes), func(a, b keepRowKey) int { return k.changes[a].at.Compare(k.changes[b].at) })
		for _, key := range oldest[:keepChangesMax/4] {
			delete(k.changes, key)
		}
	}
}

// forget records that an item is gone.
func (k *keepKnown) forget(kind ItemKind, id string, at time.Time) {
	k.learn(ObservedItem{Kind: kind, ID: id, State: ObservedFailed}, at)
}

// gone forgets a torrent that turned out gone or failed: the account changed
// since the newest page was read, or began to be.
func (k *keepKnown) gone(id string, at time.Time) {
	k.forget(ObservedTorrent, id, at)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.page.at, k.page.began = time.Time{}, at
}

// took takes a reading of the whole list that began and is over at the given
// times. It counts whole or not at all: one that ended replaces the last, with
// every change from before it began, and is returned; any other is a failed try
// and leaves everything as it was. One that stopped at Ether's own limit
// replaces what it covers (beyond). A reading Ether itself held back is as if it
// had not been made, and one without a time (no clock, no authority) is nobody's
// but its caller's.
func (k *keepKnown) took(p Provider, o Observation, began, now time.Time) *keepSnapshot {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case o.held || o.At.IsZero() && !o.reach.ended:
		return nil
	case !o.reach.ended:
		k.whole.fails(cmp.Or(o.Err, ErrListIncomplete), now, keepPauseMin, keepPauseMax)
		return nil
	}
	read := map[keepRowKey]bool{}
	for _, r := range o.Rows {
		read[r.known()] = true
	}
	taken := &keepSnapshot{Observation: o, began: began, known: slices.Concat(o.Rows, k.beyond(o.reach.limit, read)), byHash: map[string][]ObservedItem{}, noted: map[*entry]bool{}}
	for _, r := range taken.known {
		taken.byHash[r.Hash] = append(taken.byHash[r.Hash], r)
	}
	taken.Display = nil // for the owner who asked for this reading; never held
	if o.At.IsZero() {
		return taken
	}
	k.last, k.whole = taken, keepTry{}
	if keepReadsPage(p) {
		k.showed(o.reach.page, nil, began, now)
	}
	maps.DeleteFunc(k.changes, func(key keepRowKey, c keepChange) bool {
		return c.at.Before(began) && (read[key] || !o.reach.limit[key.kind])
	})
	// What this reading does not show either, another at once would not.
	maps.DeleteFunc(k.want, func(hash string, _ bool) bool { return len(k.last.byHash[hash]) > 0 })
	if len(k.want) > 0 {
		k.seek.fails(nil, now, keepPageLife, keepReadingLife)
	} else {
		k.seek = keepTry{}
	}
	k.want = nil
	return k.last
}

// beyond is what the last reading knew after the end of a new one, of the kinds
// whose list goes on after Ether's own limit: as many rows as one reading may
// have, the newest of them. read is what the new one shows. The caller holds the
// lock.
func (k *keepKnown) beyond(limit map[ItemKind]bool, read map[keepRowKey]bool) (rows []ObservedItem) {
	if k.last == nil {
		return nil
	}
	end := map[ItemKind]int{}
	for i, r := range k.last.known {
		if read[r.known()] {
			end[r.Kind] = i + 1
		}
	}
	for i, r := range k.last.known {
		if limit[r.Kind] && i >= end[r.Kind] {
			if rows = append(rows, r); len(rows) == keepListMaxRows {
				break
			}
		}
	}
	return rows
}

// showed takes what came of a read of the newest page that began at the given
// time, unless one that began later is known: then it changes nothing. The
// caller holds the lock.
func (k *keepKnown) showed(rows []ObservedItem, err error, began, now time.Time) bool {
	if began.Before(k.page.began) {
		return false
	}
	if k.page.began = began; err != nil {
		k.page.fails(err, now, keepPauseMin, keepPauseMax)
		return true
	}
	k.page = keepPage{at: began, began: began, rows: rows}
	return true
}

// errKeepListChanged: the pages of a list did not belong together.
var errKeepListChanged = fmt.Errorf("debrid: the list changed while it was read: %w", errListOpen)

// missed asks for a reading, since the account has the torrent and the last
// one does not show it.
func (k *keepKnown) missed(hash string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.want == nil {
		k.want = map[string]bool{}
	}
	k.want[hash] = true
}

// serves reports that the last reading counts. The caller holds the lock.
func (k *keepKnown) serves(now time.Time) bool {
	return k.last != nil && now.Before(k.last.began.Add(keepReadingLife))
}

// due reports that the whole list is to be read: the last reading does not
// count, the last try failed, or a torrent is missing from it.
func (k *keepKnown) due(now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return !k.whole.rests(now) && (!k.serves(now) || k.whole.failed > 0 || len(k.want) > 0 && !k.seek.rests(now))
}

// unread is the read whose failure keeps the account from being used. Until its
// list was read whole once, and while it refuses the login, that is the whole
// reading: what is known may be a small part of the account. Later it is the
// newest page, where an add needs it, and elsewhere only when the last whole
// reading does not count either. The caller holds the lock.
func (k *keepKnown) unread(p Provider, now time.Time) *keepTry {
	switch {
	case k.last == nil || errors.Is(k.whole.err, ErrAuth) || !keepReadsPage(p) && !k.serves(now):
		return &k.whole
	case keepReadsPage(p):
		return &k.page.keepTry
	}
	return &keepTry{}
}

// left reports that err is why nobody waits for the account any more. One good
// read brings it back.
func (k *keepKnown) left(p Provider, err error, now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	t := k.unread(p, now)
	return errors.Is(err, ErrAuth) || t.failed >= keepLeftAfter && errors.Is(err, t.err)
}

// leftNow is left for what the last read said.
func (k *keepKnown) leftNow(p Provider, now time.Time) bool {
	failed, left := k.failing(p, now)
	return failed && left
}

// failing reports whether the last read failed that keeps the account from being used, and
// if so whether nobody waits for it any more.
func (k *keepKnown) failing(p Provider, now time.Time) (failed, left bool) {
	k.mu.Lock()
	err := k.unread(p, now).err
	k.mu.Unlock()
	return err != nil, err != nil && k.left(p, err, now)
}

// lastFor is the last reading, for an open add that may use one it did not ask
// for. It is nil once in keepReadingLife: the add then has the account read,
// again until a reading succeeds. Without an add it is the last one that counts.
func (k *keepKnown) lastFor(add string, now time.Time) *keepSnapshot {
	k.mu.Lock()
	defer k.mu.Unlock()
	if add == "" {
		if k.serves(now) {
			return k.last
		}
		return nil
	}
	at, ok := k.reads[add]
	if ok && k.last != nil && now.Before(at.Add(keepReadingLife)) && !k.last.began.Before(at) {
		return k.last
	}
	maps.DeleteFunc(k.reads, func(_ string, at time.Time) bool { return !now.Before(at.Add(keepReadingLife)) })
	if k.reads == nil {
		k.reads = map[string]time.Time{}
	}
	k.reads[add] = now
	return nil
}

// items are the known items of one torrent, or all with no hash and the ones
// another reading saw, in a fixed order.
func (k *keepKnown) items(hash string, seen ...ObservedItem) (out []ObservedItem) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.last != nil {
		rows := k.last.known
		if hash != "" {
			rows = k.last.byHash[hash]
		}
		seen = slices.Concat(rows, seen)
	}
	for _, r := range seen {
		if _, ok := k.changes[r.known()]; !ok {
			out = append(out, r)
		}
	}
	for _, c := range k.changes {
		if !c.State.Failed() && (hash == "" || c.Hash == hash) {
			out = append(out, c.ObservedItem)
		}
	}
	for _, r := range k.page.rows {
		if r.ID == "" && (hash == "" || r.Hash == hash) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b ObservedItem) int {
		return cmp.Or(cmp.Compare(a.Hash, b.Hash), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID), cmp.Compare(a.State, b.State))
	})
	return slices.CompactFunc(out, func(a, b ObservedItem) bool { return a.ID != "" && a.Hash == b.Hash && a.known() == b.known() })
}

// met reports that torrent id is or was on the account as far as Ether knows. An
// add that is answered with it did not make it.
func (k *keepKnown) met(id string) bool {
	key := keepRowKey{ObservedTorrent, id}
	is := func(r ObservedItem) bool { return r.known() == key }
	k.mu.Lock()
	defer k.mu.Unlock()
	_, changed := k.changes[key]
	return changed || k.last != nil && slices.ContainsFunc(k.last.known, is) || slices.ContainsFunc(k.page.rows, is)
}

// user is the account's, as far as Ether has met it.
func (k *keepKnown) user() string { return k.account }

// belongs is what is known of the account from here on, after the service has named its user
// to somebody who goes by k. For another user it begins anew. That the reads of this key
// failed, until when they rest, and which adds asked for a reading of their own is handed
// over.
func (e *entry) belongs(k *keepKnown, user string) *keepKnown {
	if user == "" || k.account == user || e.api == nil {
		return k
	}
	next := newKeepKnown()
	next.account, next.keepTurns = user, k.keepTurns
	k.mu.Lock()
	next.whole, next.page.keepTry, next.reads = k.whole, k.page.keepTry, maps.Clone(k.reads)
	k.mu.Unlock()
	if e.api.known.CompareAndSwap(k, next) {
		return next
	}
	if now := e.api.known.Load(); now != nil && now.account == user {
		return now // somebody else was told so meanwhile
	}
	return k
}

// knows reports that k is still what is known of the account: it is there, and no other user
// was named behind its key since.
func (e *entry) knows(k *keepKnown) bool { return e.api == nil || e.api.known.Load() == k }

// find is keepFind among the known torrents.
func (k *keepKnown) find(p Provider, hash, not string) (keepFound, error) {
	s := keepSearch{p: p, hash: hash, not: not}
	for _, it := range k.items(strings.ToLower(hash)) {
		if it.Kind == ObservedTorrent {
			s.row(it.ID, it.Hash, it.State)
		}
	}
	return s.result(nil)
}

// answered records what an add learned: the item it made or used, or that the
// account has the torrent under an item nobody here knows of.
func (k *keepKnown) answered(r KeepReceipt, now time.Time) {
	it := ObservedItem{Kind: ObservedTorrent, ID: r.ItemID, Hash: r.InfoHash}
	switch r.Outcome {
	case KeepReady, KeepReused:
		it.State = ObservedFinished
	case KeepPending:
		if it.State = ObservedTransfer; it.ID == "" {
			it.Kind, it.ID = ObservedQueue, r.QueueID
		}
	case KeepInterrupted:
		it.State = ObservedTransfer
		if r.SelectionStop != "" {
			it.State = ObservedAwaitSelection
		}
	case KeepFailed:
		it.State = ObservedFailed
	default:
		return
	}
	if it.ID == "" {
		return
	}
	k.learn(it, now)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.page.rows = append(slices.Clip(k.page.rows), it) // it is there since
}

// keepKnown is the knowledge of the account. Who asks the provider takes it
// first and writes the answer there: once the account is removed, that is
// nobody's any more.
func (p *accountPacer) keepKnown() *keepKnown {
	if k := p.known.Load(); k != nil {
		return k
	}
	p.known.CompareAndSwap(nil, newKeepKnown())
	if k := p.known.Load(); k != nil {
		return k
	}
	return newKeepKnown() // removed just now
}

func (e *entry) keepKnown() *keepKnown {
	if e.api == nil {
		return newKeepKnown()
	}
	return e.api.keepKnown()
}

// keepReady refuses a Keep add that the account would not take now, before
// anything is read for it: Ether pauses its adds there, or its pace is used
// up. It reserves nothing, and the add asks again when it leaves.
func (s *Service) keepReady(ctx context.Context, e *entry) error {
	if err := e.addsPaused(s.now()); err != nil {
		return err
	}
	if e.api == nil {
		return nil
	}
	return e.api.addReady(ctx)
}

// keepLook answers, for an add that is ready to leave, whether the account
// holds the hash, as far as Ether asks for it: one read of the newest page,
// shared by the adds of the next minutes. An older copy that nobody here knows
// of is added a second time, and the next whole reading shows both. An add
// that settles this by itself (keepPolicy.settles) reads nothing here. The
// caller holds the account's slot.
func (s *Service) keepLook(ctx context.Context, e *entry, k *keepKnown, hash, not string) (keepFound, error) {
	if keepListsAtAdd(e.p) {
		return keepFound{}, nil
	}
	perr := s.keepPage(ctx, e, k, nil)
	found, err := k.find(e.p, hash, not)
	if perr != nil && found.id == "" {
		return keepFound{}, perr
	}
	return found, err
}

// keepInventory is the matcher's view of one account: the last reading of its
// whole list, whoever asked for it, what happened since, and the newest page.
// With read, what of it is due is read first; without, the view says so (Due).
// One that cannot be used (keepKnown.unread) shows what is known of it and its
// error. The reading it shows is written down first, whoever made it, and no
// other takes its place before the view is made.
func (s *Service) keepInventory(ctx context.Context, e *entry, cfg config.DebridProvider, read bool) KeepInventory {
	due := false
	var own []ObservedItem // of a reading that nobody else has
	k, release, err := e.readingTurn(ctx)
	o := s.keepView(e, cfg, k)
	if err == nil {
		defer release()
		again := k.due(s.now())
		if due = again && !read; again && read {
			var taken *keepSnapshot
			o, taken = s.readKeepAccount(ctx, e, cfg, k, nil)
			k = o.known.Load()
			err = noteKeepReading(ctx, e, o, taken)
			if taken != nil && o.At.IsZero() {
				own = taken.known
			}
			if taken != nil || !o.held && !o.At.IsZero() {
				o.Err = nil // took has written down what it says of the account
			}
		}
		if last := k.lastReading(); err == nil && last != nil {
			seen := s.keepView(e, cfg, k)
			seen.take(last.Observation)
			err = noteKeepReading(ctx, e, seen, last)
		}
	}
	switch {
	case err != nil || o.Err != nil || due:
	case read:
		o.Err = s.keepPage(ctx, e, k, o.Current)
	default:
		due, o.Err = k.paged(e.p, s.now())
	}
	if err != nil { // what is not written down is not used
		o.Rows, o.Err = nil, err
	} else {
		o.Rows, o.AccountFP = k.items("", own...), cmp.Or(o.AccountFP, k.user())
	}
	inv := o.inventory()
	inv.Due = due
	inv.Left, inv.NoAdds = inv.Err != nil && k.left(e.p, inv.Err, s.now()), !s.keepsOn(cfg.Kind)
	if keepServerOf(e.p) != nil {
		s.serveInventory(e, cfg, k, &inv)
		return inv
	}
	inv.State = func(ctx context.Context, hash, id string) KeepLookup {
		return s.keepState(ctx, e, o.Current, hash, id)
	}
	inv.Files = func(ctx context.Context, hash, id string) ([]KeepFile, error) {
		out, err := o.Files(ctx, hash, id)
		if errors.Is(err, ErrGone) || errors.Is(err, ErrListIncomplete) && !errors.Is(err, ErrFilesIncomplete) {
			// The item may have ended since it was listed.
			switch l := s.keepState(ctx, e, o.Current, hash, id); {
			case l.Ended(hash):
				return nil, ErrGone
			case errors.Is(l.Err, ErrKeepRequestsSpent):
				return nil, ErrKeepRequestsSpent
			}
		}
		return out, keepGoneProved(err)
	}
	return inv
}

// take makes o the view of an earlier reading.
func (o *Observation) take(r Observation) {
	o.AccountFP, o.At, o.Coverage, o.Rows, o.Err, o.QueueRead, o.whole = r.AccountFP, r.At, r.Coverage, r.Rows, r.Err, r.QueueRead, r.whole
}

// readingTurn waits for the turn to read the account's whole list. What is known of the
// account can be another user's by then, so it is taken after that.
func (e *entry) readingTurn(ctx context.Context) (k *keepKnown, release func(), err error) {
	release, err = e.keepKnown().reading.take(ctx)
	return e.keepKnown(), release, err
}

func (k *keepKnown) lastReading() *keepSnapshot {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.last
}

// noteKeepReading lets the Keep leader write a reading down, once if it is one
// the matcher goes on using (taken). Its caller holds the reading permit.
func noteKeepReading(ctx context.Context, e *entry, o Observation, taken *keepSnapshot) error {
	hook, _ := ctx.Value(keepReadKey{}).(keepReadHook)
	if hook.record == nil || !o.Identified() || taken != nil && taken.noted[e] {
		return nil
	}
	err := hook.record(ctx, o)
	if err == nil && taken != nil {
		taken.noted[e] = true
	}
	return err
}

// keepState is KeepInventory.State on e.
func (s *Service) keepState(ctx context.Context, e *entry, current func() bool, hash, id string) KeepLookup {
	kind := ObservedTorrent
	id, queued := strings.CutPrefix(id, keepQueuedPrefix)
	if queued {
		kind = ObservedQueue
	}
	if !current() {
		return KeepLookup{Kind: kind, Err: errKeepLookupAccount}
	}
	k := e.keepKnown()
	l := s.lookupKeepItem(ctx, e, kind, id)
	if l.Answer == KeepPresent && l.Hash == "" && current() {
		k.learn(ObservedItem{kind, id, hash, l.State}, l.At)
	}
	if IsKeepNotQueued(l.Err) {
		// It became a torrent or is gone: only the list tells.
		k.missed(hash)
	}
	return l
}

package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// readyWorld is a database with the tables the page's evidence joins, and
// the credentials it reads with.
type readyWorld struct {
	t     *testing.T
	db    *sql.DB
	s     *Store
	clock *testClock
	creds map[string]string
}

// Lookup is the copy of a title in one of its versions.
func (m *Mirror) Lookup(title core.RatingKey, slot string) (Held, bool) {
	for _, h := range m.LookupAll(title, nil) {
		if h.Slot == slot {
			return h, true
		}
	}
	return Held{}, false
}

func newReadyWorld(t *testing.T) *readyWorld {
	t.Helper()
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
	must(db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	return &readyWorld{t: t, db: db, s: s, clock: clock, creds: map[string]string{}}
}

func (w *readyWorld) configured() map[string]string { return maps.Clone(w.creds) }

func (w *readyWorld) mirror() *Mirror {
	return &Mirror{Configured: w.configured, now: func() time.Time { return testEpoch }}
}

// account records provider's identity: credential cred, user fp.
func (w *readyWorld) account(provider, cred, fp string) {
	w.t.Helper()
	w.creds[provider] = cred
	check(w.t, w.s.RememberAccount(w.t.Context(), provider, cred, fp, func() bool { return true }))
}

func hashOf(n int) string { return fmt.Sprintf("%040x", n) }

// descriptor stores a live torrent descriptor for n with crc.
func (w *readyWorld) descriptor(n int, crc int64) string {
	w.t.Helper()
	key := "bt:" + hashOf(n)
	_ = must(w.db.ExecContext(w.t.Context(), `INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info)
 VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,?,'','',0,0,0,'','{}') ON CONFLICT(key) DO UPDATE SET crc=excluded.crc`, key, crc))
	return key
}

// readyFilm keeps film n, bound with proof to its own torrent with a
// present covering copy on provider/account fp.
func (w *readyWorld) readyFilm(n int, provider, fp string) (Keep, Hold) {
	return w.readyTitle(core.MovieKey(int64(n)), n, provider, fp)
}

// readyTitle keeps title (a film or an episode) as readyFilm does, with
// torrent n.
func (w *readyWorld) readyTitle(title core.RatingKey, n int, provider, fp string) (Keep, Hold) {
	w.t.Helper()
	ctx := w.t.Context()
	key := w.descriptor(n, int64(100+n))
	k := must(w.s.Add(ctx, Keep{TitleKey: title, Profile: "4K"}, owner))
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("rel", n), Protocol: core.ProtocolTorrent, ContentKey: hashOf(n), VaultKey: key}))
	check(w.t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: provider, AccountFP: fp, ItemID: fmt.Sprint("item", n), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	w.bind(k, h, true)
	return must(w.s.Get(ctx, k.ID)), h
}

// bind binds k's film to h, with the descriptor's proof when proven.
func (w *readyWorld) bind(k Keep, h Hold, proven bool) {
	w.t.Helper()
	ctx := w.t.Context()
	b := must(w.s.Bindings(ctx, k.ID))[0]
	k = must(w.s.Get(ctx, k.ID))
	next := Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: b.TitleKey, Revision: b.Revision, HoldID: h.ID, ReleaseID: h.ReleaseID, FilePath: "movie", FileSize: 1024, BoundBy: BoundByMatch}
	if proven {
		var crc int64
		check(w.t, w.db.QueryRowContext(ctx, `SELECT crc FROM vault_releases WHERE key=?`, h.VaultKey).Scan(&crc))
		next.proof = &frameProof{key: h.VaultKey, path: "movie", size: 1024, crc: crc}
	}
	check(w.t, w.s.Bind(ctx, next))
}

// pageReady is every Auto-slot title the page calls Ready.
func (w *readyWorld) pageReady() map[core.RatingKey]Entry {
	w.t.Helper()
	out := map[core.RatingKey]Entry{}
	for after := int64(0); ; {
		page := must(w.s.Page(w.t.Context(), after, 2, Evidence{Configured: w.configured()}))
		for _, k := range page.Keeps {
			for _, row := range k.Rows {
				if row.State.Kind == Ready && k.Slot == AutoSlot {
					out[row.TitleKey] = k
				}
			}
		}
		if len(page.Keeps) < 2 {
			return out
		}
		after = page.Keeps[len(page.Keeps)-1].ID
	}
}

// agrees fails unless m answers exactly the titles the page calls Ready.
func (w *readyWorld) agrees(name string, m *Mirror) {
	w.t.Helper()
	want := w.pageReady()
	titles := map[core.RatingKey]bool{}
	for k := range want {
		titles[k] = true
	}
	if s := m.snap.Load(); s != nil {
		for k := range s.entries {
			titles[k.title] = true
		}
	}
	for title := range titles {
		got, ok := m.Lookup(title, AutoSlot)
		k, ready := want[title]
		if ok != ready {
			w.t.Errorf("%s: title %d held=%v, page says Ready=%v", name, title, ok, ready)
		} else if ok && (got.KeepID != k.ID || got.Profile != k.Profile || got.KeepRevision != k.Revision || got.ReleaseName != k.Rows[0].Hold.Name) {
			w.t.Errorf("%s: title %d holds %+v, page keep %+v", name, title, got, k.Keep)
		}
	}
}

// reloadOnce runs one read as the worker would.
func reloadOnce(t *testing.T, m *Mirror, s *Store) {
	t.Helper()
	if _, err := m.reload(t.Context(), s); err != nil {
		t.Fatal(err)
	}
}

// settle reads until nothing is left to read, as the worker would.
func settle(t *testing.T, m *Mirror, s *Store) {
	t.Helper()
	for i := 0; ; i++ {
		if m.hinted.Swap(false) {
			m.repair(m.snap.Load())
		}
		if i > 0 && !m.hasWork() {
			return
		}
		if i > 5 {
			t.Fatalf("the record does not settle: %+v", m.Status())
		}
		reloadOnce(t, m, s)
	}
}

func queued(m *Mirror) int {
	m.qmu.Lock()
	defer m.qmu.Unlock()
	return len(m.queue)
}

// The record holds exactly the rows the page calls Ready, through the
// page's own projection: not an unproven, uncovered, unidentified, lost,
// pinned-away, Usenet, show-episode or other-slot binding.
func TestMirrorMatchesPageReady(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	w.account("q", "credq", "b")
	ready, h1 := w.readyFilm(1, "p", "a")
	// Two copies, one covering on another identified account: both held.
	check(t, w.s.PutRoute(ctx, Route{HoldID: h1.ID, ProviderID: "q", AccountFP: "b", ItemID: "x", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{Paths: []string{"movie"}}}))
	check(t, w.s.PutRoute(ctx, Route{HoldID: h1.ID, ProviderID: "q", AccountFP: "b", ItemID: "y", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{Paths: []string{"other"}}}))
	unproven, h2 := w.readyFilm(2, "p", "a")
	w.bind(unproven, h2, false)
	uncovered, h3 := w.readyFilm(3, "p", "a")
	check(t, w.s.PutRoute(ctx, Route{HoldID: h3.ID, ProviderID: "p", AccountFP: "a", ItemID: "item3", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{Paths: []string{"other"}}}))
	w.readyFilm(4, "r", "unknown") // no identity for r
	pinned, _ := w.readyFilm(5, "p", "a")
	must(w.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'another','{}',1)`, pinned.TitleKey))
	pinMet, _ := w.readyFilm(6, "p", "a")
	must(w.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'rel6','{}',1)`, pinMet.TitleKey))
	changed, _ := w.readyFilm(7, "p", "a")
	w.descriptor(7, 9999) // the descriptor changed since the proof
	slot := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(8), Slot: "hdr"}, owner))
	key8 := w.descriptor(8, 108)
	h8 := must(w.s.PutHold(ctx, Hold{ReleaseID: "rel8", Protocol: core.ProtocolTorrent, ContentKey: hashOf(8), VaultKey: key8}))
	check(t, w.s.PutRoute(ctx, Route{HoldID: h8.ID, ProviderID: "p", AccountFP: "a", ItemID: "item8", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}}))
	w.bind(slot, h8, true)
	show := must(w.s.Add(ctx, Keep{TitleKey: core.ShowKey(9), Scope: ScopeShow}, owner))
	usenet := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(10)}, owner))
	hu := must(w.s.PutHold(ctx, Hold{ReleaseID: "nzb", Protocol: "usenet", ContentKey: "nzb:abc", VaultKey: "nzbkey"}))
	check(t, w.s.PutRoute(ctx, Route{HoldID: hu.ID, ProviderID: "p", AccountFP: "a", ItemID: "u", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}}))
	w.bind(usenet, hu, false)

	m := w.mirror()
	m.MarkAll()
	settle(t, m, w.s)
	w.agrees("built", m)
	got, ok := m.Lookup(ready.TitleKey, AutoSlot)
	if !ok || got.HoldID != h1.ID || got.ReleaseID != "rel1" || got.VaultKey != h1.VaultKey || got.InfoHash != hashOf(1) || got.FilePath != "movie" ||
		got.FileSize != 1024 || got.PayloadCRC != 101 || got.Profile != "4K" || got.BoundBy != BoundByMatch || got.Slot != AutoSlot || len(got.Routes) != 2 ||
		got.Routes[0] != (HeldRoute{ProviderID: "p", AccountFP: "a", CredentialFP: "cred", ItemID: "item1", Status: RoutePresent}) ||
		got.Routes[1] != (HeldRoute{ProviderID: "q", AccountFP: "b", CredentialFP: "credq", ItemID: "x", Status: RoutePresent}) {
		t.Fatalf("ready film %+v %v", got, ok)
	}
	for _, k := range []core.RatingKey{unproven.TitleKey, uncovered.TitleKey, core.MovieKey(4), pinned.TitleKey, changed.TitleKey, core.MovieKey(8), show.TitleKey, usenet.TitleKey} {
		if _, ok := m.Lookup(k, AutoSlot); ok {
			t.Errorf("title %d is held", k)
		}
	}
	if _, ok := m.Lookup(pinMet.TitleKey, AutoSlot); !ok {
		t.Error("a strict pin naming the bound release keeps it Ready")
	}
	if _, ok := m.Lookup(core.MovieKey(8), "hdr"); ok {
		t.Error("another slot is held")
	}
}

// twoNodes is one database with a store and a record on each of two hub
// nodes, as two servers would have.
type twoNodes struct {
	*readyWorld
	sa, sb *Store
	ma, mb *Mirror
	hub    *clusterbus.Hub
	busB   *tapBus
}

// tapBus is a hub node whose listener state the test sets: it delivers
// TopicDisconnected to this node alone.
type tapBus struct {
	clusterbus.Bus
	mu   sync.Mutex
	down []func([]byte)
}

func (b *tapBus) Subscribe(topic string, fn func([]byte)) func() {
	if topic == clusterbus.TopicDisconnected {
		b.mu.Lock()
		b.down = append(b.down, fn)
		b.mu.Unlock()
		return func() {}
	}
	return b.Bus.Subscribe(topic, fn)
}

func (b *tapBus) disconnect() {
	b.mu.Lock()
	fns := slices.Clone(b.down)
	b.mu.Unlock()
	for _, fn := range fns {
		fn(nil)
	}
}

func newTwoNodes(t *testing.T) *twoNodes {
	w := newReadyWorld(t)
	n := &twoNodes{readyWorld: w, hub: clusterbus.NewHub()}
	n.sa, n.sb = w.s, w.clock.store(w.db)
	n.ma, n.mb = w.mirror(), w.mirror()
	a := n.hub.Node("a")
	n.busB = &tapBus{Bus: n.hub.Node("b")}
	t.Cleanup(n.ma.Attach(n.sa, a, nil))
	t.Cleanup(n.mb.Attach(n.sb, n.busB, nil))
	t.Cleanup(n.ma.listen(a, nil))
	t.Cleanup(n.mb.listen(n.busB, nil))
	return n
}

// both reads again on both nodes what each heard and checks them against
// the page.
func (n *twoNodes) both(name string) {
	n.t.Helper()
	settle(n.t, n.ma, n.sa)
	settle(n.t, n.mb, n.sb)
	n.agrees(name+" (a)", n.ma)
	n.agrees(name+" (b)", n.mb)
}

// Every writer of what the page reads for Ready, on either node, reaches
// both records: after each write both agree with the page, through the
// runner's quiet path too. Each case checks that it changed Ready.
func TestMirrorEveryWriterOnTwoNodes(t *testing.T) {
	n := newTwoNodes(t)
	ctx := t.Context()
	n.account("p", "cred", "a")
	n.account("q", "credq", "b")
	films := map[int]Keep{}
	holds := map[int]Hold{}
	for i := 1; i <= 9; i++ {
		films[i], holds[i] = n.readyFilm(i, "p", "a")
	}
	films[10], holds[10] = n.readyFilm(10, "q", "b")
	films[11], holds[11] = n.readyFilm(11, "p", "a")
	films[12], holds[12] = n.readyFilm(12, "p", "a")
	films[13], holds[13] = n.readyFilm(13, "p", "a")
	// Film 11 starts without a covering copy: a new route makes it Ready.
	check(t, n.sa.PutRoute(ctx, Route{HoldID: holds[11].ID, ProviderID: "p", AccountFP: "a", ItemID: "item11", Origin: OriginMatched, Status: RoutePending}))
	episode := core.EpisodeKey(40, 1, 2)
	n.ma.MarkAll()
	n.mb.MarkAll()
	n.both("built")
	isReady := func(i int) bool {
		_, ok := n.pageReady()[films[i].TitleKey]
		return ok
	}
	other := must(n.sa.PutHold(ctx, Hold{ReleaseID: "other", Protocol: core.ProtocolTorrent, ContentKey: hashOf(99), VaultKey: n.descriptor(99, 199)}))
	for _, tc := range []struct {
		name  string
		write func()
		film  int
		ready bool
	}{
		{"last Unkeep", func() { must(n.sa.RemoveReason(ctx, films[1].ID, owner)) }, 1, false},
		{"rebind unproven (node b)", func() {
			n.s = n.sb
			n.bind(films[2], other, false)
			n.s = n.sa
		}, 2, false},
		{"bind with proof", func() { n.bind(films[2], holds[2], true) }, 2, true},
		{"unbind", func() {
			b := must(n.sa.Bindings(ctx, films[3].ID))[0]
			check(t, n.sa.Unbind(ctx, Binding{KeepID: films[3].ID, KeepRevision: films[3].Revision, TitleKey: b.TitleKey, Revision: b.Revision}))
		}, 3, false},
		{"profile", func() {
			k := must(n.sb.Get(ctx, films[4].ID))
			k.Profile = "HD"
			films[4] = must(n.sb.Update(ctx, k))
		}, 4, true},
		{"route pending", func() {
			check(t, n.sa.PutRoute(ctx, Route{HoldID: holds[5].ID, ProviderID: "p", AccountFP: "a", ItemID: "item5", Origin: OriginMatched, Status: RoutePending, Selection: Selection{All: true}}))
		}, 5, false},
		{"route present again", func() {
			check(t, n.sa.PutRoute(ctx, Route{HoldID: holds[5].ID, ProviderID: "p", AccountFP: "a", ItemID: "item5", Origin: OriginMatched, Status: RoutePresent}))
		}, 5, true},
		{"selection no longer covers", func() {
			check(t, n.sb.PutRoute(ctx, Route{HoldID: holds[6].ID, ProviderID: "p", AccountFP: "a", ItemID: "item6", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{Paths: []string{"other"}}}))
		}, 6, false},
		{"hold's vault key replaced", func() {
			must(n.sa.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(7), VaultKey: "bt:elsewhere"}))
		}, 7, false},
		{"hold's release name replaced by another title's", func() {
			must(n.sa.PutHold(ctx, Hold{ReleaseID: "rel4", Protocol: core.ProtocolTorrent, ContentKey: hashOf(4), VaultKey: holds[4].VaultKey, Name: "another name"}))
		}, 4, true},
		{"rebind on the runner's quiet path", func() {
			// The earlier rebind back released the other hold.
			spare := must(n.sa.PutHold(ctx, Hold{ReleaseID: "spare", Protocol: core.ProtocolTorrent, ContentKey: hashOf(98)}))
			j := must(n.sa.AddJob(ctx, Job{KeepID: films[8].ID, TitleKey: films[8].TitleKey, Kind: JobAdd}))
			must(n.sa.Advance(ctx, j, "node", 0, func(st *Store, current Job, _ time.Time, _ bool) (Job, error) {
				b := must(st.Bindings(ctx, films[8].ID))[0]
				k := must(st.Get(ctx, films[8].ID))
				return current, st.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: b.TitleKey, Revision: b.Revision, HoldID: spare.ID, ReleaseID: "spare", FilePath: "x", FileSize: 1, BoundBy: BoundByMatch})
			}))
		}, 8, false},
		{"account swapped", func() { check(t, n.sb.RememberAccount(ctx, "p", "cred", "a2", func() bool { return true })) }, 9, false},
		{"account back", func() { check(t, n.sa.RememberAccount(ctx, "p", "cred", "a", func() bool { return true })) }, 9, true},
		{"copy lost (first miss, then gone)", func() {
			n.clock.db = n.clock.db.Add(time.Hour)
			l := observed(nil)
			l.Items["other"] = ListedCopy{Hash: hashB, Status: RoutePresent}
			check(t, n.sa.CompleteRead(ctx, must(n.sa.StartRead(ctx, "q", "b")), l))
			n.clock.db = n.clock.db.Add(accountInterval)
			check(t, n.sa.CompleteRead(ctx, must(n.sa.StartRead(ctx, "q", "b")), l))
		}, 10, false},
		{"copy seen again", func() {
			n.clock.db = n.clock.db.Add(time.Minute)
			l := observed(nil)
			l.Items["item10"] = ListedCopy{Hash: hashOf(10), Status: RoutePresent}
			check(t, n.sb.RecordSightings(ctx, "q", "b", n.clock.db, l))
		}, 10, true},
		{"new covering route", func() {
			check(t, n.sb.PutRoute(ctx, Route{HoldID: holds[11].ID, ProviderID: "p", AccountFP: "a", ItemID: "item11b", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}}))
		}, 11, true},
		{"direct publication of an add", func() {
			j := must(n.sa.AddJob(ctx, Job{KeepID: films[12].ID, TitleKey: films[12].TitleKey, Kind: JobAdd}))
			check(t, n.sa.Publish(ctx, j, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(112), ReleaseID: "added"},
				Route{ProviderID: "p", AccountFP: "a", ItemID: "added", Status: RoutePresent, Origin: OriginAdded}, Binding{BoundBy: BoundByAdd}))
		}, 12, false},
		{"settlement binds an add", func() {
			j := must(n.sb.AddJob(ctx, Job{KeepID: films[13].ID, TitleKey: films[13].TitleKey, Kind: JobAdd, Status: JobRunning, OwnerNode: "a", LeaseUntil: n.clock.db.Add(90 * time.Second)}))
			d := must(n.sb.BeginDispatch(ctx, dispatchFor(j, "acct-13", hashA)))
			n.clock.db = n.clock.db.Add(61 * time.Second) // past the reading delay, within the lease
			j = must(n.sb.Job(ctx, j.ID))
			out := must(n.sb.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"},
				Claim: strongClaim(d, "T1"), Reading: complete(n.clock.db, ItemUsable, "T1"), Publication: pubFor(d, "T1")}, park))
			if out.Decision.Action != DispatchBind {
				t.Fatalf("settlement %+v did not bind", out)
			}
		}, 13, false},
	} {
		tc.write()
		if got := isReady(tc.film); got != tc.ready {
			t.Fatalf("%s: film %d Ready=%v after the write, want %v", tc.name, tc.film, got, tc.ready)
		}
		n.both(tc.name)
	}
	// An episode kept on its own is Ready like a film, on both nodes.
	ek, _ := n.readyTitle(episode, 40, "p", "a")
	if _, ok := n.pageReady()[episode]; !ok {
		t.Fatal("setup: the episode keep is not Ready")
	}
	n.both("episode kept")
	if got, ok := n.mb.Lookup(episode, AutoSlot); !ok || got.KeepID != ek.ID {
		t.Fatalf("the episode keep on node b: %+v %v", got, ok)
	}
	if got, _ := n.mb.Lookup(films[4].TitleKey, AutoSlot); got.Profile != "HD" {
		t.Errorf("node a reads profile %q", got.Profile)
	}
}

// An owner-confirmed loss of a frozen account's copies reaches both nodes.
func TestMirrorOwnerConfirmedLoss(t *testing.T) {
	n := newTwoNodes(t)
	ctx := t.Context()
	n.account("p", "cred", "a")
	for i := 1; i <= 4; i++ {
		n.readyFilm(i, "p", "a")
	}
	n.ma.MarkAll()
	n.mb.MarkAll()
	n.both("built")
	l := observed(nil)
	l.Items["item4"] = ListedCopy{Hash: hashOf(4), Status: RoutePresent}
	for range 2 {
		n.clock.db = n.clock.db.Add(accountInterval)
		check(t, n.sa.CompleteRead(ctx, must(n.sa.StartRead(ctx, "p", "a")), l))
	}
	n.both("frozen")
	if len(n.pageReady()) != 4 {
		t.Fatal("three of four missing should freeze, not lose")
	}
	check(t, (Service{Store: n.sb}).ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", setOf(t, n.sb, "a")))
	if len(n.pageReady()) != 1 {
		t.Fatal("the confirmation lost nothing")
	}
	n.both("confirmed")
}

// A key with no hint is everything; a resync and a lost listener mark
// everything; a pin key marks its title.
func TestMirrorKeysAndResync(t *testing.T) {
	n := newTwoNodes(t)
	ctx := t.Context()
	n.account("p", "cred", "a")
	k, _ := n.readyFilm(1, "p", "a")
	n.readyFilm(2, "p", "a")
	n.ma.MarkAll()
	n.mb.MarkAll()
	n.both("built")
	// A change no hook hears of: a strict pin for another release.
	must(n.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'another','{}',1)`, k.TitleKey))
	if _, ok := n.mb.Lookup(k.TitleKey, AutoSlot); !ok {
		t.Fatal("setup: b answered before hearing anything")
	}
	n.mb.MarkTitle(k.TitleKey) // the resolver's pin seam
	if _, ok := n.mb.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("a marked title answered before it was read again")
	}
	if _, ok := n.mb.Lookup(core.MovieKey(2), AutoSlot); !ok {
		t.Fatal("a pin key marked another title")
	}
	settle(t, n.mb, n.sb)
	n.agrees("pin", n.mb)
	if _, ok := n.mb.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("a strict pin for another release left its title Ready")
	}
	must(n.db.ExecContext(ctx, `DELETE FROM resolver_pins`))
	// A peer's event with no key means everything.
	check(t, n.hub.Node("c").Publish(ctx, MirrorTopic, clusterbus.Tag("other", nil)))
	for _, m := range []*Mirror{n.ma, n.mb} {
		if _, ok := m.Lookup(core.MovieKey(2), AutoSlot); ok {
			t.Fatal("an event without keys left a title answering")
		}
	}
	n.both("empty event")
	n.hub.Resync("b")
	if n.mb.Len() > 0 {
		if _, ok := n.mb.Lookup(k.TitleKey, AutoSlot); ok {
			t.Fatal("a resync left a title answering")
		}
	}
	n.both("resync")
	// The vault marks the record dead and says so on its own topic.
	must(n.db.ExecContext(ctx, `UPDATE vault_releases SET dead=1 WHERE key=?`, "bt:"+hashOf(2)))
	check(t, n.hub.Node("c").Publish(ctx, "invalidate:vault", clusterbus.Tag("vault-origin", []byte("bt:"+hashOf(2)))))
	for _, m := range []*Mirror{n.ma, n.mb} {
		if _, ok := m.Lookup(core.MovieKey(2), AutoSlot); ok {
			t.Fatal("the vault's invalidation left its title answering")
		}
	}
	n.both("vault")
	if _, ok := n.mb.Lookup(core.MovieKey(2), AutoSlot); ok {
		t.Fatal("a dead vault record left its title Ready")
	}
}

// Pin and vault keys may come from Play: they take no lock (not even with
// the queue's lock held by someone else) and allocate nothing, whether the
// record holds what they name or not; MarkAll neither.
func TestMirrorHintsTakeNoLock(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	w.readyFilm(2, "p", "a")
	m := w.mirror()
	m.init()
	m.MarkAll()
	settle(t, m, w.s)
	held, other := "bt:"+hashOf(1), "bt:"+hashOf(9)
	allocs := testing.AllocsPerRun(100, func() {
		m.MarkVault(other)
		m.MarkTitle(core.MovieKey(9))
	})
	if allocs != 0 || m.hinted.Load() {
		t.Fatalf("keys the record does not hold: %v allocations, hinted %v", allocs, m.hinted.Load())
	}
	if allocs := testing.AllocsPerRun(100, func() { m.MarkVault(held) }); allocs != 0 {
		t.Fatalf("a held key: %v allocations", allocs)
	}
	settle(t, m, w.s)
	m.qmu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.MarkVault(held)
		m.MarkTitle(k.TitleKey)
		m.MarkVault(other)
		m.MarkVault("")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a pin or vault key waited for the queue's lock")
	}
	m.qmu.Unlock()
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("a held title answered after its vault and pin keys")
	}
	if !m.hinted.Load() || !m.needFull.Load() {
		t.Fatal("the worker was not told")
	}
	settle(t, m, w.s)
	w.agrees("after", m)
}

// readWhile runs one read with fn called after the database read and before
// the record is published.
func readWhile(t *testing.T, m *Mirror, s *Store, fn func()) {
	t.Helper()
	m.seams = &mirrorSeams{afterRead: func() {
		m.seams.afterRead = nil
		fn()
	}}
	reloadOnce(t, m, s)
	m.seams = nil
}

// A change heard after a read took the database and before it published
// its record makes what it names miss: the read did not see it.
func TestMirrorChangeBetweenReadAndPublish(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	w.readyFilm(2, "p", "a")
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, nil, nil))
	m.MarkAll()
	settle(t, m, w.s)
	m.Mark(EvidenceKeep(k.ID))
	readWhile(t, m, w.s, func() { must(w.s.RemoveReason(ctx, k.ID, owner)) })
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("an overtaken read made an unkept title answer")
	}
	if _, ok := m.Lookup(core.MovieKey(2), AutoSlot); !ok {
		t.Fatal("another title stopped answering")
	}
	settle(t, m, w.s)
	w.agrees("after", m)
}

// A change to a key no record holds yet, heard during the read that first
// reads it, makes the new entry miss: before the record is sealed, and
// after.
func TestMirrorUnknownKeyDuringFirstRead(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	w.readyFilm(1, "p", "a")
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, nil, nil))
	m.MarkAll()
	settle(t, m, w.s)
	k2, _ := w.readyFilm(2, "p", "a") // marks k:2, which the record does not hold
	key2 := "bt:" + hashOf(2)
	var unsealed bool
	m.seams = &mirrorSeams{
		afterRead: func() {
			// The vault marks film 2's descriptor dead after the read saw it.
			must(w.db.ExecContext(ctx, `UPDATE vault_releases SET dead=1 WHERE key=?`, key2))
			m.MarkVault(key2)
		},
		afterPublish: func() { _, unsealed = m.Lookup(k2.TitleKey, AutoSlot) },
	}
	reloadOnce(t, m, w.s)
	m.seams = nil
	if unsealed {
		t.Fatal("a new entry answered before its record was sealed")
	}
	if _, ok := m.Lookup(k2.TitleKey, AutoSlot); ok {
		t.Fatal("a change heard during the first read of a title was lost")
	}
	settle(t, m, w.s)
	w.agrees("after", m)
}

// A change that found the old record and reached its cell only after the
// new record was published and sealed is applied to the new record.
func TestMirrorChangeOnOldRecord(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	w.readyFilm(1, "p", "a")
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, nil, nil))
	m.MarkAll()
	settle(t, m, w.s)
	k2, _ := w.readyFilm(2, "p", "a")
	key2 := "bt:" + hashOf(2)
	inRead, release := make(chan struct{}), make(chan struct{})
	paused, resume := make(chan struct{}), make(chan struct{})
	m.seams = &mirrorSeams{afterRead: func() {
		close(inRead)
		<-release
	}}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = m.reload(ctx, w.s) }()
	<-inRead
	must(w.db.ExecContext(ctx, `UPDATE vault_releases SET dead=1 WHERE key=?`, key2))
	m.seams.marking = func() {
		m.seams.marking = nil
		close(paused)
		<-resume
	}
	hinted := make(chan struct{})
	go func() { defer close(hinted); m.MarkVault(key2) }()
	<-paused // the change saw the old record, which has no cell for film 2
	close(release)
	<-done // published and sealed without it
	close(resume)
	<-hinted
	m.seams = nil
	if _, ok := m.Lookup(k2.TitleKey, AutoSlot); ok {
		t.Fatal("a change that saw the old record was lost on the new one")
	}
	settle(t, m, w.s)
	w.agrees("after", m)
}

// What a title is bound to is known also while a change of it is read again.
func TestMirrorContent(t *testing.T) {
	w := newReadyWorld(t)
	w.account("one", "cred", "fp")
	k, h := w.readyFilm(1, "one", "fp")
	m := w.mirror()
	key := k.TitleKey
	content := func() string { return strings.Join(m.Contents(key), " ") }
	if got := content(); got != "" {
		t.Errorf("before the first read: %q", got)
	}
	w.rebuild(m)
	if _, ok := m.Lookup(key, AutoSlot); !ok || content() != h.ContentKey {
		t.Fatalf("read: %t, %q", ok, content())
	}
	m.MarkTitle(key)
	if _, ok := m.Lookup(key, AutoSlot); ok || content() != h.ContentKey {
		t.Errorf("while a change is read again: %t, %q", ok, content())
	}
	if got := m.Contents(core.MovieKey(9)); got != nil {
		t.Errorf("a title that nobody keeps: %q", got)
	}
	must(w.s.RemoveReason(t.Context(), k.ID, Reason{Reason: "owner"}))
	if w.rebuild(m); content() != "" {
		t.Error("still, once nobody keeps it")
	}
}

// A node whose listener is down answers nothing; changes it missed meanwhile
// are not answered from its old record after the resync either, until a
// read that began after the resync.
func TestMirrorDisconnectedNodeServesNothing(t *testing.T) {
	n := newTwoNodes(t)
	ctx := t.Context()
	n.account("p", "cred", "a")
	k, _ := n.readyFilm(1, "p", "a")
	n.readyFilm(2, "p", "a")
	n.ma.MarkAll()
	n.mb.MarkAll()
	n.both("built")
	n.busB.disconnect()
	n.hub.Kill("b") // b hears nothing from here
	if _, ok := n.mb.Lookup(core.MovieKey(2), AutoSlot); ok {
		t.Fatal("a disconnected node answered")
	}
	must(n.sa.RemoveReason(ctx, k.ID, owner))
	settle(t, n.mb, n.sb)
	if _, ok := n.mb.Lookup(core.MovieKey(2), AutoSlot); ok {
		t.Fatal("a disconnected node answered after a read")
	}
	n.hub.Node("b") // back
	n.hub.Resync("b")
	if _, ok := n.mb.Lookup(core.MovieKey(2), AutoSlot); ok {
		t.Fatal("answered after the resync before a read")
	}
	if _, ok := n.mb.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("a missed Unkeep answered after the resync")
	}
	settle(t, n.mb, n.sb)
	n.agrees("after the resync", n.mb)
	if !n.mb.Status().Listening {
		t.Fatal("status says not listening")
	}
}

// A commit whose outcome is unknown marks as if it had committed.
func TestMirrorUncertainCommitMarks(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, nil, nil))
	m.MarkAll()
	settle(t, m, w.s)
	w.s.commit = func(tx *sql.Tx) error {
		if err := tx.Commit(); err != nil {
			return err
		}
		return errors.New("connection lost before the reply")
	}
	if _, err := w.s.RemoveReason(ctx, k.ID, owner); err == nil {
		t.Fatal("setup: the commit did not fail")
	}
	w.s.commit = nil
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("an Unkeep whose commit reply was lost left its title answering")
	}
	settle(t, m, w.s)
	w.agrees("after", m)
}

// A write committed before the first read is heard (the record is attached
// before any writer); the first read then builds it.
func TestMirrorWriterBeforeFirstRead(t *testing.T) {
	w := newReadyWorld(t)
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, nil, nil))
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	if st := m.Status(); st.Pending == 0 || st.Built {
		t.Fatalf("writes before the first read: %+v", st)
	}
	m.MarkAll()
	settle(t, m, w.s)
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); !ok {
		t.Fatal("not built")
	}
}

// A failed read leaves what it was to read missing and puts its work back;
// a record never built answers nothing.
func TestMirrorFailedReloadMisses(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	k, h := w.readyFilm(1, "p", "a")
	m := w.mirror()
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("an unbuilt record answered")
	}
	m.MarkAll()
	settle(t, m, w.s)
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); !ok {
		t.Fatal("not built")
	}
	m.Mark(EvidenceHold(h.ID))
	if _, err := m.reload(t.Context(), brokenStore(w)); err == nil {
		t.Fatal("a read through a broken store succeeded")
	}
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("a failed read left its title answering")
	}
	if queued(m) != 1 {
		t.Fatal("a failed read lost its work")
	}
	settle(t, m, w.s)
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); !ok {
		t.Fatal("the retry did not restore the title")
	}
}

// brokenStore is a store whose database is closed: every read fails.
func brokenStore(w *readyWorld) *Store {
	s, db, _ := newTestStore(w.t)
	check(w.t, db.Close())
	return s
}

// With no keep, pin and vault changes cost nothing: no allocation and
// nothing queued.
func TestMirrorNoKeepsPaysNothing(t *testing.T) {
	w := newReadyWorld(t)
	m := w.mirror()
	m.MarkAll()
	settle(t, m, w.s)
	if !m.noKeeps.Load() {
		t.Fatal("an empty install is not known to keep nothing")
	}
	vaultKey := "bt:" + hashOf(1)
	allocs := testing.AllocsPerRun(100, func() {
		m.MarkTitle(core.MovieKey(1))
		m.MarkVault(vaultKey)
	})
	if allocs != 0 || queued(m) != 0 || m.hinted.Load() {
		t.Fatalf("%v allocations, %d queued", allocs, queued(m))
	}
	// A keep is heard: pin changes count again.
	t.Cleanup(m.Attach(w.s, nil, nil))
	must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(1)}, owner))
	if m.noKeeps.Load() {
		t.Fatal("a new keep left pin changes ignored")
	}
}

// On a single server (no bus) the record adds no way for a write to fail:
// no hook runs inside the transaction. A hook that does fail inside it
// fails the write, which then commits nothing.
func TestMirrorSingleServerWritesCannotFail(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, nil, nil))
	if _, inTx := w.s.changes.snapshotEvidence(); len(inTx) != 0 {
		t.Fatal("a single server publishes inside the transaction")
	}
	w.account("p", "cred", "a")
	w.readyFilm(1, "p", "a")
	if queued(m) == 0 {
		t.Fatal("the writes marked nothing")
	}
	stop := w.s.OnEvidenceTx(func(context.Context, *sql.Tx, []string) error { return errors.New("publication refused") })
	defer stop()
	if _, err := w.s.Add(ctx, Keep{TitleKey: core.MovieKey(2)}, owner); err == nil {
		t.Fatal("a refused publication let the write succeed")
	}
	if _, err := w.s.Find(ctx, core.MovieKey(2), ScopeTitle, AutoSlot); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the refused write committed: %v", err)
	}
}

// A caller's own transaction publishes as it writes and applies on Changed
// after its commit; rolled back, nothing is applied and nothing is kept.
// The store keeps nothing for a transaction once it ends.
func TestMirrorCallerTransaction(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	var published, applied [][]string
	defer w.s.OnEvidenceTx(func(_ context.Context, _ *sql.Tx, keys []string) error {
		published = append(published, slices.Clone(keys))
		return nil
	})()
	defer w.s.OnEvidence(func(_ context.Context, keys []string) { applied = append(applied, slices.Clone(keys)) })()
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	if len(published) != 1 || len(applied) != 1 || !slices.Equal(applied[0], []string{EvidenceKeep(k.ID)}) {
		t.Fatalf("own transaction: published %v applied %v", published, applied)
	}
	// A failed write of its own publishes and applies nothing.
	published, applied = nil, nil
	if err := w.s.tx(ctx, func(tx *sql.Tx) error {
		check(t, w.s.evidence(ctx, tx, EvidenceKeep(k.ID)))
		return errors.New("refused")
	}); err == nil || len(published) != 0 || len(applied) != 0 {
		t.Fatalf("failed write: %v, published %v applied %v", err, published, applied)
	}
	tx := must(w.db.BeginTx(ctx, nil))
	view := w.s.WithTx(tx)
	must(view.RemoveReason(ctx, k.ID, owner))
	if len(published) != 1 || len(applied) != 0 {
		t.Fatalf("caller's transaction before commit: published %v applied %v", published, applied)
	}
	check(t, tx.Rollback())
	tx = must(w.db.BeginTx(ctx, nil))
	view = w.s.WithTx(tx)
	must(view.RemoveReason(ctx, k.ID, owner))
	check(t, tx.Commit())
	view.Changed(ctx)
	if len(applied) != 1 || !slices.Equal(applied[0], []string{EvidenceKeep(k.ID)}) {
		t.Fatalf("caller's transaction after commit: applied %v", applied)
	}
	w.s.changes.mu.Lock()
	left := len(w.s.changes.owned)
	w.s.changes.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d transactions still held", left)
	}
}

// fakeTimers hands the worker timers the test fires.
type fakeTimers struct {
	mu    sync.Mutex
	asked []time.Duration
	chans []chan time.Time
}

func (f *fakeTimers) timer(d time.Duration) (<-chan time.Time, func() bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := make(chan time.Time, 1)
	f.asked = append(f.asked, d)
	f.chans = append(f.chans, c)
	return c, func() bool { return true }
}

// waitFor polls cond for up to 30 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// A failed read waits for its backoff alone: changes heard meanwhile do not
// end it. Each round, just before the wait, the worker hears changes (its
// kick is ready) and the backoff timer fires; a wait that also took the
// kick would end on it in half the rounds (select picks uniformly among
// ready cases), leaving the timer unread. No real time is involved.
func TestMirrorBackoffNotShortened(t *testing.T) {
	w := newReadyWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	timers := &fakeTimers{}
	const rounds = 32
	var woke, byKick atomic.Int32
	m := w.mirror()
	m.seams = &mirrorSeams{
		timer: timers.timer,
		backoff: func(<-chan time.Time) {
			for i := range 5 {
				m.Mark(EvidenceKeep(int64(i + 1)))
				m.MarkAll()
			}
			timers.mu.Lock()
			timers.chans[len(timers.chans)-1] <- time.Time{}
			timers.mu.Unlock()
		},
		backoffEnded: func(retry <-chan time.Time) {
			if len(retry) != 0 {
				byKick.Add(1)
			}
			if woke.Add(1) == rounds {
				cancel()
			}
		},
	}
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx, brokenStore(w), nil, nil) }()
	<-done
	if n := byKick.Load(); n != 0 {
		t.Fatalf("%d of %d backoff waits ended on a change, not their timer", n, rounds)
	}
	timers.mu.Lock()
	defer timers.mu.Unlock()
	if woke.Load() != rounds || timers.asked[0] != mirrorRetryMin || timers.asked[1] != 2*mirrorRetryMin {
		t.Fatalf("%d waits, backoffs %v", woke.Load(), timers.asked[:2])
	}
}

// Run builds the record in the background and keeps it current; the
// hourly read is set by full reads alone, and after the last Unkeep the
// record idles with no timer.
func TestMirrorRunBuildsAndFollows(t *testing.T) {
	w := newReadyWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	k2, _ := w.readyFilm(2, "p", "a")
	var idles atomic.Int32
	var tick atomic.Int64
	m := w.mirror()
	m.now = func() time.Time { return testEpoch.Add(time.Duration(tick.Add(1)) * time.Second) } // moves on every reading
	m.seams = &mirrorSeams{idle: func() { idles.Add(1) }, timer: (&fakeTimers{}).timer}
	t.Cleanup(m.Attach(w.s, nil, nil))
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx, w.s, nil, nil) }()
	defer func() { cancel(); <-done }()
	// settled waits until the worker idles with nothing left and held as
	// the first title's answer.
	settled := func(held bool) {
		t.Helper()
		waitFor(t, "the record to settle", func() bool {
			_, ok := m.Lookup(k.TitleKey, AutoSlot)
			return idles.Load() > 0 && ok == held && !m.hasWork() && m.Status().DirtyAgeSeconds == 0
		})
	}
	settled(true)
	backstop := m.nextFull.Load()
	if backstop < testEpoch.Add(mirrorBackstop).UnixMilli() {
		t.Fatalf("backstop %d after the first full read", backstop)
	}
	must(w.s.RemoveReason(ctx, k.ID, owner))
	settled(false)
	if m.nextFull.Load() != backstop {
		t.Fatal("a keyed read moved the hourly read")
	}
	must(w.s.RemoveReason(ctx, k2.ID, owner))
	waitFor(t, "the record to idle", func() bool { return m.noKeeps.Load() && m.nextFull.Load() == 0 && !m.hasWork() })
	if st := m.Status(); st.Size != 0 || !st.Built || st.Failures != 0 || st.NextFullReload != "" {
		t.Fatalf("status %+v", st)
	}
}

// A pin or vault change during the read that finds the first keep is heard,
// although the record still keeps nothing when it arrives.
func TestMirrorHintDuringFirstKeepRead(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	m := w.mirror()
	m.MarkAll()
	settle(t, m, w.s)
	if !m.noKeeps.Load() {
		t.Fatal("setup: an empty install is not known to keep nothing")
	}
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a") // not attached: the record hears of it only by MarkAll
	m.MarkAll()
	key := "bt:" + hashOf(1)
	readWhile(t, m, w.s, func() {
		must(w.db.ExecContext(ctx, `UPDATE vault_releases SET dead=1 WHERE key=?`, key))
		m.MarkVault(key)
	})
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("a vault change during the read of the first keep was dropped")
	}
	settle(t, m, w.s)
	w.agrees("after", m)
}

// A transaction begun before the record was attached publishes its keys
// once, at its own flush, and applies them after its commit.
func TestMirrorTransactionBegunBeforeAttach(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	var published, applied int
	var stops []func()
	defer func() {
		for _, f := range stops {
			f()
		}
	}()
	check(t, w.s.tx(ctx, func(tx *sql.Tx) error {
		stops = append(stops,
			w.s.OnEvidenceTx(func(context.Context, *sql.Tx, []string) error { published++; return nil }),
			w.s.OnEvidence(func(context.Context, []string) { applied++ }))
		if err := w.s.evidence(ctx, tx, EvidenceKeep(1)); err != nil {
			return err
		}
		if published != 0 || applied != 0 {
			t.Errorf("inside the transaction: published %d applied %d", published, applied)
		}
		return nil
	}))
	if published != 1 || applied != 1 {
		t.Fatalf("published %d applied %d", published, applied)
	}
}

// The worker heals a disconnected listener it finds connected again (no
// resync event came): it marks everything first, so nothing it missed is
// served; while the bus stays down it does not.
func TestMirrorSelfHealMarksAll(t *testing.T) {
	w := newReadyWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	k2, _ := w.readyFilm(2, "p", "a")
	bus := &tapBus{Bus: clusterbus.NewHub().Node("x")}
	var up atomic.Bool
	up.Store(true)
	timers := &fakeTimers{}
	m := w.mirror()
	m.seams = &mirrorSeams{timer: timers.timer}
	t.Cleanup(m.Attach(w.s, bus, nil))
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx, w.s, bus, up.Load) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the first build", func() bool { _, ok := m.Lookup(k.TitleKey, AutoSlot); return ok && !m.hasWork() })
	polls := func() []chan time.Time {
		timers.mu.Lock()
		defer timers.mu.Unlock()
		var out []chan time.Time
		for i, d := range timers.asked {
			if d == mirrorListenPoll {
				out = append(out, timers.chans[i])
			}
		}
		return out
	}
	up.Store(false)
	bus.disconnect()
	waitFor(t, "a check of the listener", func() bool { return len(polls()) == 1 })
	// Missed: written through a store the record is not attached to.
	must(w.clock.store(w.db).RemoveReason(t.Context(), k.ID, owner))
	polls()[0] <- time.Time{}
	waitFor(t, "a second check of the listener", func() bool { return len(polls()) == 2 })
	if _, ok := m.Lookup(k2.TitleKey, AutoSlot); ok || m.Status().Listening {
		t.Fatal("healed while the bus was down")
	}
	up.Store(true)
	polls()[1] <- time.Time{}
	waitFor(t, "the heal", func() bool { _, ok := m.Lookup(k2.TitleKey, AutoSlot); return ok })
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("an Unkeep missed while disconnected was served after the heal")
	}
}

// underBusMu runs competitor in a seam that must hold busMu: it asserts the
// lock is held, and then starts competitor, which parks on the lock and runs
// once the seam's caller lets go. If the lock is not held (the protection
// is gone) it says so and runs competitor at once, which is the sequence
// the lock prevents.
func underBusMu(t *testing.T, m *Mirror, competitor func()) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	if m.busMu.TryLock() {
		m.busMu.Unlock()
		t.Error("the seam does not hold busMu")
		competitor()
		close(done)
		return done
	}
	go func() {
		defer close(done)
		competitor()
	}()
	return done
}

// A heal that found the bus up and a disconnect that comes before it acts
// are serialized: the node ends disconnected and answers nothing.
func TestMirrorHealPausedAcrossDisconnect(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	bus := &tapBus{Bus: clusterbus.NewHub().Node("x")}
	var up atomic.Bool
	up.Store(true)
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, bus, nil))
	t.Cleanup(m.listen(bus, up.Load))
	m.MarkAll()
	settle(t, m, w.s)
	up.Store(false)
	bus.disconnect()
	up.Store(true) // the listener is back; no resync event came
	var down <-chan struct{}
	m.seams = &mirrorSeams{healing: func() {
		down = underBusMu(t, m, func() {
			up.Store(false)
			bus.disconnect()
		})
	}}
	m.heal(up.Load)
	<-down
	m.seams = nil
	if !m.disconnected.Load() || m.Status().Listening {
		t.Fatal("a heal cleared a disconnect that came after its check")
	}
	settle(t, m, w.s)
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); ok {
		t.Fatal("a deaf node answered")
	}
}

// Listening that starts with the bus down and a resync that comes before
// it acts on that are serialized: the resync wins, the node listens.
func TestMirrorListenStartRacesResync(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	hub := clusterbus.NewHub()
	bus := &tapBus{Bus: hub.Node("x")}
	var up atomic.Bool
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, bus, nil))
	var resynced <-chan struct{}
	m.seams = &mirrorSeams{listenCheck: func() {
		resynced = underBusMu(t, m, func() {
			hub.Resync("x")
			up.Store(true)
		})
	}}
	t.Cleanup(m.listen(bus, up.Load))
	<-resynced
	m.seams = nil
	if m.disconnected.Load() {
		t.Fatal("the start of listening overwrote a later resync: the node stays deaf with the bus up")
	}
	settle(t, m, w.s)
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); !ok {
		t.Fatal("not answering after the resync and a read")
	}
}

// A Lookup that loaded the record and then pauses while the listener goes
// down, a read publishes a newly Ready title and a peer unkeeps it unheard,
// does not serve that title.
func TestMirrorLookupAcrossDeafRead(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	w.readyFilm(1, "p", "a")
	bus := &tapBus{Bus: clusterbus.NewHub().Node("x")}
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, bus, nil))
	t.Cleanup(m.listen(bus, nil))
	m.MarkAll()
	settle(t, m, w.s)
	peer := w.clock.store(w.db) // a store the record is not attached to
	var k2 Keep
	m.seams = &mirrorSeams{lookup: func() {
		m.seams.lookup = nil
		bus.disconnect()
		k2, _ = w.readyFilm(2, "p", "a")
		settle(t, m, w.s) // a read while deaf publishes film 2
		if m.snap.Load().entries[heldKey{core.MovieKey(2), AutoSlot}] == nil {
			t.Error("setup: the read while deaf did not hold film 2")
		}
		must(peer.RemoveReason(ctx, k2.ID, owner)) // unheard
	}}
	_, ok := m.Lookup(core.MovieKey(2), AutoSlot)
	m.seams = nil
	if ok {
		t.Fatal("a record published while deaf was served to a reader that saw the listener up")
	}
}

// The caller's transaction contract: one view, passed through every
// operation, Changed once after the commit. A Service action on that view
// does not apply its evidence before the commit. A second view of the same
// transaction holds its own evidence (the documented limit).
func TestMirrorOneViewPerCallerTransaction(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	var applied []string
	defer w.s.OnEvidence(func(_ context.Context, keys []string) { applied = append(applied, keys...) })()
	k1 := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	k2 := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(2)}, owner))
	must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(3)}, owner))
	applied = nil
	tx := must(w.db.BeginTx(ctx, nil))
	view := w.s.WithTx(tx)
	must(view.RemoveReason(ctx, k1.ID, owner))
	must((Service{Store: view}).Act(ctx, Principal{Owner: true}, core.MovieKey(3), ActionSearch))
	if len(applied) != 0 {
		t.Fatalf("applied before the commit: %v", applied)
	}
	check(t, tx.Commit())
	view.Changed(ctx)
	if !slices.Contains(applied, EvidenceKeep(k1.ID)) {
		t.Fatalf("one view: the Unkeep was not heard after the commit: %v", applied)
	}
	// The limit: each view holds what it wrote.
	applied = nil
	tx = must(w.db.BeginTx(ctx, nil))
	v1, v2 := w.s.WithTx(tx), w.s.WithTx(tx)
	must(v1.RemoveReason(ctx, k2.ID, owner))
	check(t, tx.Commit())
	v2.Changed(ctx)
	if len(applied) != 0 {
		t.Fatalf("a second view applied another view's evidence: %v", applied)
	}
	v1.Changed(ctx)
	if !slices.Equal(applied, []string{EvidenceKeep(k2.ID)}) {
		t.Fatalf("the writing view: %v", applied)
	}
}

// Keeps that come and go inside the hour do not grow the record's cells:
// with nothing held the cells go, and with something held a full read
// prunes them past a bound. A pin change of a title no longer kept does
// not wake the worker.
func TestMirrorCellsBounded(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	m := w.mirror()
	t.Cleanup(m.Attach(w.s, nil, nil))
	m.MarkAll()
	settle(t, m, w.s)
	read := func() (full bool) {
		t.Helper()
		full, err := m.reload(ctx, w.s)
		if err != nil {
			t.Fatal(err)
		}
		return full
	}
	for i := 1; i <= 1000; i++ {
		k, _ := w.readyFilm(i, "p", "a")
		if read() {
			t.Fatalf("cycle %d: the add took a full read", i)
		}
		if m.Len() != 1 {
			t.Fatalf("cycle %d: holds %d", i, m.Len())
		}
		must(w.s.RemoveReason(ctx, k.ID, owner))
		if read() {
			t.Fatalf("cycle %d: the Unkeep took a full read", i)
		}
		if n := m.snap.Load().cellCount(); n != 0 || m.Len() != 0 {
			t.Fatalf("cycle %d: %d cells kept with %d entries", i, n, m.Len())
		}
	}
	m.MarkTitle(core.MovieKey(1000))
	if m.hinted.Load() || queued(m) != 0 {
		t.Fatal("a pin change of a title no longer kept woke the worker")
	}
	// With one keep held throughout, keyed reads leave stale cells until a
	// full read takes them away.
	w.readyFilm(5000, "p", "a")
	read()
	fulls, most := 0, 0
	for i := 1001; i <= 1200; i++ {
		k, _ := w.readyFilm(i, "p", "a")
		if read() {
			fulls++
		}
		must(w.s.RemoveReason(ctx, k.ID, owner))
		if read() {
			fulls++
		}
		s := m.snap.Load()
		most = max(most, s.cellCount())
		if s.cellCount() > 4*len(s.entries)+mirrorKeyedLimit+4 {
			t.Fatalf("cycle %d: %d cells for %d entries", i, s.cellCount(), len(s.entries))
		}
	}
	if fulls == 0 {
		t.Fatal("stale cells never took a full read")
	}
	t.Logf("one keep held: %d full reads in 200 cycles, at most %d cells", fulls, most)
	w.agrees("after", m)
}

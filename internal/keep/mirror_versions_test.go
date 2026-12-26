package keep

import (
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// versionsSay is what the page has of each title for Play: its versions that play, in
// order, and what all of them are bound to.
func (w *readyWorld) versionsSay() (ready map[core.RatingKey][]string, bound map[core.RatingKey][]string) {
	w.t.Helper()
	ready, bound = map[core.RatingKey][]string{}, map[core.RatingKey][]string{}
	for _, k := range must(w.s.Page(w.t.Context(), 0, 256, Evidence{Configured: w.configured()})).Keeps {
		for _, row := range k.Rows {
			if row.Plays() {
				version, several := row.Version, len(k.Rows) > 1 || row.Version != ""
				if version == "" {
					version = AutoSlot
				}
				ready[k.TitleKey] = append(ready[k.TitleKey], fmt.Sprint(version, " ", row.Profile, " row ", row.KeepID, " of ", k.ID, " ", several, " ", row.Hold.ContentKey, " ", row.Revision, " ", row.OpenFailed, " ", ShowOf(k.Reasons)))
			}
			if c := row.Hold.ContentKey; c != "" && !slices.Contains(bound[k.TitleKey], c) {
				bound[k.TitleKey] = append(bound[k.TitleKey], c)
			}
		}
		slices.Sort(bound[k.TitleKey])
	}
	return ready, bound
}

// agreesOnVersions fails unless m answers for every version of these titles as the page.
func (w *readyWorld) agreesOnVersions(name string, m *Mirror, titles ...core.RatingKey) {
	w.t.Helper()
	ready, bound := w.versionsSay()
	for _, title := range titles {
		var got []string
		for _, h := range m.LookupAll(title, nil) {
			got = append(got, fmt.Sprint(h.Slot, " ", h.Profile, " row ", h.KeepID, " of ", h.First, " ", h.Several, " ", h.InfoHash, " ", h.BindingRevision, " ", h.OpenFailed, " ", h.Show))
		}
		if !slices.Equal(got, ready[title]) {
			w.t.Errorf("%s: title %d holds\n%q, the page says\n%q", name, title, got, ready[title])
		}
		if got := m.Contents(title); !slices.Equal(got, bound[title]) {
			w.t.Errorf("%s: title %d is bound to %q, the page says %q", name, title, got, bound[title])
		}
	}
}

// torrent is torrent n with a present copy of its file on the account.
func (w *readyWorld) torrent(n int) Hold {
	w.t.Helper()
	ctx := w.t.Context()
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("rel", n), Protocol: core.ProtocolTorrent, ContentKey: hashOf(n), VaultKey: w.descriptor(n, int64(100+n))}))
	check(w.t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("item", n), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	return h
}

// Every version that has a copy is answered, the first one first, and each with its own
// row, profile and copy. One that is switched off is not there, and a title that only a
// further version stands for is there like any other. None of it allocates.
func TestMirrorVersions(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	one, _ := w.readyFilm(1, "p", "a")
	two, _ := w.readyFilm(2, "p", "a")
	keptIn(t, w.s, two.TitleKey, []Version{{AutoSlot, "4K"}, {"small", "SD"}, {"uhd", "Remux"}})
	w.bind(versionRow(t, w.s, two.TitleKey, "uhd"), w.torrent(20), true)
	w.bind(versionRow(t, w.s, two.TitleKey, "small"), w.torrent(21), false) // bound, and not Ready
	only, _ := w.readyFilm(3, "p", "a")
	keptIn(t, w.s, only.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "Remux"}})
	w.bind(versionRow(t, w.s, only.TitleKey, "uhd"), w.torrent(30), true)
	keptIn(t, w.s, only.TitleKey, []Version{{"uhd", "Remux"}})
	m := w.mirror()
	titles := []core.RatingKey{one.TitleKey, two.TitleKey, only.TitleKey, core.MovieKey(9)}
	if got := m.LookupAll(two.TitleKey, nil); got != nil || m.Contents(two.TitleKey) != nil {
		t.Errorf("before the first read: %+v", got)
	}
	w.rebuild(m)
	w.agreesOnVersions("read", m, titles...)
	var slots []string
	for _, title := range titles {
		for _, h := range m.LookupAll(title, nil) {
			slots = append(slots, fmt.Sprint(title-core.MovieKey(0), " ", h.Slot, " ", h.Profile, " ", h.Several))
		}
		slots = append(slots, fmt.Sprint(len(m.Contents(title)), " bound"))
	}
	if want := []string{"1 auto 4K false", "1 bound", "2 auto 4K true", "2 uhd Remux true", "3 bound", "3 uhd Remux true", "1 bound", "0 bound"}; !slices.Equal(slots, want) {
		t.Errorf("%q, want %q", slots, want)
	}
	if m.Len() != 3 {
		t.Errorf("%d titles", m.Len())
	}
	if _, ok := m.Lookup(only.TitleKey, AutoSlot); ok {
		t.Error("the version that is switched off is held")
	}
	if n := testing.AllocsPerRun(100, func() {
		var into [4]Held
		for _, title := range titles {
			if len(m.LookupAll(title, into[:0])) > 2 || len(m.Contents(title)) > 3 {
				t.Error("too many")
			}
		}
	}); n != 0 {
		t.Errorf("%v allocations", n)
	}
	// While it is read again Play has none of them, and still knows what they are bound to.
	m.MarkTitle(two.TitleKey)
	if got := m.LookupAll(two.TitleKey, nil); len(got) != 0 || len(m.Contents(two.TitleKey)) != 3 {
		t.Errorf("marked: %+v, bound to %q", got, m.Contents(two.TitleKey))
	}
}

// Every writer of what a version's row says, on either node, reaches both records,
// whether it names the row or the title. The other versions stay.
func TestMirrorVersionsEveryWriterOnTwoNodes(t *testing.T) {
	n := newTwoNodes(t)
	ctx := t.Context()
	n.account("p", "cred", "a")
	film, _ := n.readyFilm(1, "p", "a")
	beside, _ := n.readyFilm(2, "p", "a") // in one version
	key := film.TitleKey
	uhd := func() Keep { return versionRow(t, n.sa, key, "uhd") }
	all := []Version{{AutoSlot, "4K"}, {"uhd", "Remux"}}
	bound := func(k Keep) Binding { return must(n.sa.Bindings(ctx, k.ID))[0] }
	hold := n.torrent(20)
	service := Service{Store: n.sb}
	blocked := blocks{}
	n.ma.MarkAll()
	n.mb.MarkAll()
	n.both("built")
	for _, tc := range []struct {
		name  string
		write func()
		want  string // the versions that play
	}{
		{"a version comes", func() { check(t, service.SetVersions(ctx, keeper, key, all, nil)) }, "auto"},
		{"it gets a copy", func() { n.bind(uhd(), hold, true) }, "auto uhd"},
		{"its copy is another one, unproven", func() { n.bind(uhd(), n.torrent(21), false) }, "auto"},
		{"and the first again", func() { n.bind(uhd(), n.torrent(20), true) }, "auto uhd"},
		{"its profile", func() {
			check(t, n.sb.MoveProfiles(ctx, []ProfileMove{{From: "Remux", To: "Best"}}))
		}, "auto uhd"},
		{"its copy is blocked", func() {
			blocked[blockOf(key, hold.ContentKey)] = n.clock.db
			n.sb.SetRepairs(blocked.env())
			compared(t, n.sa, blocked.env())
		}, "auto"},
		{"and let in again", func() { clear(blocked); compared(t, n.sa, blocked.env()) }, "auto uhd"},
		{"its copy did not open", func() {
			b := bound(uhd())
			if changed, err := n.sb.RecordOpen(ctx, b.KeepID, key, b.Revision, n.clock.db.UnixMicro(), "gone"); err != nil || !changed {
				t.Fatal(changed, err)
			}
		}, "auto uhd"},
		{"its route waits", func() {
			check(t, n.sa.PutRoute(ctx, Route{HoldID: hold.ID, ProviderID: "p", AccountFP: "a", ItemID: "item20", Origin: OriginMatched, Status: RoutePending, Selection: Selection{All: true}}))
		}, "auto"},
		{"its route is there", func() {
			check(t, n.sb.PutRoute(ctx, Route{HoldID: hold.ID, ProviderID: "p", AccountFP: "a", ItemID: "item20", Origin: OriginMatched, Status: RoutePresent}))
		}, "auto uhd"},
		{"its descriptor is dead", func() {
			must(n.db.ExecContext(ctx, `UPDATE vault_releases SET dead=1 WHERE key=?`, hold.VaultKey))
			n.ma.MarkVault(hold.VaultKey)
			n.mb.MarkVault(hold.VaultKey)
		}, "auto"},
		{"and lives", func() {
			must(n.db.ExecContext(ctx, `UPDATE vault_releases SET dead=0 WHERE key=?`, hold.VaultKey))
			n.ma.MarkVault(hold.VaultKey)
			n.mb.MarkVault(hold.VaultKey)
		}, "auto uhd"},
		{"both have one torrent", func() { n.bind(uhd(), n.torrent(1), true) }, "auto uhd"},
		{"and it is lost for both", func() {
			check(t, n.sa.PutRoute(ctx, Route{HoldID: bound(uhd()).HoldID, ProviderID: "p", AccountFP: "a", ItemID: "item1", Origin: OriginMatched, Status: RoutePending, Selection: Selection{All: true}}))
		}, ""},
		{"and is back", func() {
			check(t, n.sb.PutRoute(ctx, Route{HoldID: bound(uhd()).HoldID, ProviderID: "p", AccountFP: "a", ItemID: "item1", Origin: OriginMatched, Status: RoutePresent}))
		}, "auto uhd"},
		{"the first loses its copy", func() {
			b := bound(film)
			check(t, n.sa.Unbind(ctx, Binding{KeepID: b.KeepID, KeepRevision: must(n.sa.Get(ctx, b.KeepID)).Revision, TitleKey: key, Revision: b.Revision}))
		}, "uhd"},
		{"and has one", func() { n.bind(film, n.torrent(22), true) }, "auto uhd"},
		{"the first is switched off", func() { check(t, service.SetVersions(ctx, keeper, key, []Version{{"uhd", "Best"}}, nil)) }, "uhd"},
		{"and on", func() {
			check(t, Service{Store: n.sa}.SetVersions(ctx, keeper, key, []Version{{AutoSlot, "4K"}, {"uhd", "Best"}}, nil))
		}, "auto uhd"},
		{"the further one goes", func() { check(t, service.SetVersions(ctx, keeper, key, []Version{{AutoSlot, "4K"}}, nil)) }, "auto"},
		{"and comes again", func() { check(t, service.SetVersions(ctx, keeper, key, all, nil)); n.bind(uhd(), n.torrent(20), true) }, "auto uhd"},
		{"nobody keeps it", func() { must(n.sa.RemoveReason(ctx, film.ID, owner)) }, ""},
	} {
		tc.write()
		settle(t, n.ma, n.sa)
		settle(t, n.mb, n.sb)
		var got []string
		for i, m := range []*Mirror{n.ma, n.mb} {
			n.agreesOnVersions(fmt.Sprint(tc.name, " on node ", i), m, key, beside.TitleKey)
			got = nil
			for _, h := range m.LookupAll(key, nil) {
				got = append(got, h.Slot)
			}
			if s := fmt.Sprint(got); s != "["+tc.want+"]" {
				t.Fatalf("%s: node %d has %s, want %q", tc.name, i, s, tc.want)
			}
		}
	}
}

// A change names a row, and a row of a further version is its title's: also when the
// record has not heard of it yet. Nothing else is dropped or read for it.
func TestMirrorKeyOfAFurtherRow(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	film, _ := w.readyFilm(1, "p", "a")
	m := w.mirror()
	w.rebuild(m)
	// Not attached: the record hears only what is said here.
	keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "Remux"}})
	row := versionRow(t, w.s, film.TitleKey, "uhd")
	w.bind(row, w.torrent(20), true)
	for _, name := range []string{"one that is new to the record", "one that it knows"} {
		m.Mark(EvidenceKeep(row.ID))
		if full, err := m.reload(t.Context(), w.s); full || err != nil {
			t.Fatal(full, err)
		}
		w.agreesOnVersions(name, m, film.TitleKey)
		if got := m.LookupAll(film.TitleKey, nil); len(got) != 2 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// Episodes in two versions from one pack are read again by themselves when it changes, as
// many as are allowed for one version, and not the whole record.
func TestMirrorPackOfTwoVersions(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	pack := w.torrent(1)
	for e := 1; e <= mirrorKeyedLimit; e++ {
		key := core.EpisodeKey(1, 1, e)
		k := must(w.s.Add(t.Context(), Keep{TitleKey: key, Profile: "4K"}, owner))
		keptIn(t, w.s, key, []Version{{AutoSlot, "4K"}, {"uhd", "Remux"}})
		w.bind(k, pack, true)
		w.bind(versionRow(t, w.s, key, "uhd"), pack, true)
	}
	m := w.mirror()
	w.rebuild(m)
	for _, key := range []string{EvidenceHold(pack.ID), EvidenceVault(pack.VaultKey)} {
		m.Mark(key)
		if n := len(m.LookupAll(core.EpisodeKey(1, 1, 7), nil)); n != 0 {
			t.Errorf("%s: %d versions answered before they were read again", key, n)
		}
		if full, err := m.reload(t.Context(), w.s); full || err != nil {
			t.Errorf("%s: a full read %v, %v", key, full, err)
		}
		if n := len(m.LookupAll(core.EpisodeKey(1, 1, 7), nil)); n != 2 {
			t.Errorf("%s: then %d versions", key, n)
		}
	}
	if s := m.snap.Load(); s.overgrown() {
		t.Errorf("%d cells for %d entries", s.cellCount(), len(s.entries))
	}
}

func BenchmarkMirrorLookupAll(b *testing.B) {
	m := &Mirror{}
	build := newBuilder(nil, false)
	for n := range 1000 {
		key := core.MovieKey(int64(n + 1))
		k := Entry{Keep: Keep{ID: int64(n + 1), TitleKey: key, Slot: AutoSlot, Profile: "4K"}}
		k.Rows = []TitleRow{{Binding: Binding{KeepID: k.ID, TitleKey: key}, State: State{Kind: Ready}, Hold: Hold{ContentKey: hashOf(n), VaultKey: string(vault.TorrentKey(hashOf(n)))}}}
		if n%2 == 1 {
			further := k.Rows[0]
			further.KeepID, further.Version, further.Profile = int64(5000+n), "uhd", "Remux"
			k.Rows = append(k.Rows, further)
		}
		build.add(k, nil, 1)
	}
	build.next.sealed.Store(true)
	m.snap.Store(build.next)
	for _, bc := range []struct {
		name string
		do   func(into []Held) int
	}{
		{"one version", func(into []Held) int { return len(m.LookupAll(core.MovieKey(1), into)) }},
		{"two versions", func(into []Held) int { return len(m.LookupAll(core.MovieKey(2), into)) }},
		{"Contents", func([]Held) int { return len(m.Contents(core.MovieKey(1))) }},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			var into [4]Held
			for range b.N {
				if bc.do(into[:0]) == 0 {
					b.Fatal("nothing held")
				}
			}
		})
	}
}

// A keyed read counts titles, and not the rows that a change named, also when the record
// does not know those rows yet.
func TestMirrorKeysOfManyFurtherRows(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	m := w.mirror()
	var keys []string
	var films []core.RatingKey
	for n := 1; n <= mirrorKeyedLimit/2+1; n++ {
		film := must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(int64(n)), Profile: "4K"}, owner))
		films = append(films, film.TitleKey)
	}
	w.rebuild(m)
	for _, film := range films {
		keptIn(t, w.s, film, []Version{{AutoSlot, "4K"}, {"uhd", "Remux"}, {"small", "SD"}})
		for _, slot := range []string{"uhd", "small"} {
			keys = append(keys, EvidenceKeep(versionRow(t, w.s, film, slot).ID))
		}
	}
	m.Mark(keys...)
	if full, err := m.reload(t.Context(), w.s); full || err != nil {
		t.Errorf("%d rows of %d titles: everything is read %t, %v", len(keys), len(films), full, err)
	}
	for _, film := range films {
		w.agreesOnVersions("new rows", m, film)
	}
}

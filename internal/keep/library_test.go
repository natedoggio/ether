package keep

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (w *readyWorld) library() map[core.MediaType]LibraryTitles {
	w.t.Helper()
	return must(w.s.LibraryTitles(w.t.Context()))
}

// What is in a library of kept titles, case by case: a film if it is kept, a show if
// it is or any single episode of it, and here with a copy, of one episode for a show.
func TestLibraryTitles(t *testing.T) {
	w, m := newListWorld(t)
	ctx := t.Context()
	exec := func(q string, args ...any) { must(w.db.ExecContext(ctx, q, args...)) }
	torrent, refused := 100, map[core.RatingKey]bool{}
	ready := func(key core.RatingKey) Keep {
		torrent++
		k, _ := w.readyTitle(key, torrent, "p", "a")
		return k
	}
	keep := func(key core.RatingKey) Keep { return must(w.s.Add(ctx, Keep{TitleKey: key, Profile: "4K"}, owner)) }
	left := func(k Keep) {
		exec(`UPDATE keep_reasons SET reason='left',source='1' WHERE keep_id=? AND reason='owner'`, k.ID)
	}
	status := func(k Keep, to RouteStatus) {
		exec(`UPDATE keep_routes SET status=? WHERE hold_id=(SELECT hold_id FROM keep_bindings WHERE keep_id=?)`, to, k.ID)
	}
	refuse := func(key core.RatingKey) {
		compared(t, w.s, RepairEnv{Refused: func(title core.RatingKey, _ core.Release, _ time.Time) bool { return title == key || refused[title] }})
		refused[key] = true
	}
	// second keeps a title in two versions and puts a copy of the second there.
	second := func(key core.RatingKey) {
		keptIn(t, w.s, key, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
		torrent++
		h := must(w.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("rel", torrent), Protocol: core.ProtocolTorrent, ContentKey: hashOf(torrent), VaultKey: w.descriptor(torrent, int64(100+torrent))}))
		check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("item", torrent), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
		w.bind(versionRow(t, w.s, key, "uhd"), h, true)
	}
	allocated, _ := core.AllocatedKey(core.KindEpisode, 7)
	const neither, kept, here, both = "", "kept", "here", "kept here"
	want := map[core.RatingKey]string{}
	for i, tc := range []struct {
		name, want string
		show       bool
		make       func(n int64)
	}{
		{"a film with its copy", both, false, func(n int64) { ready(core.MovieKey(n)) }},
		{"a film without one", kept, false, func(n int64) { keep(core.MovieKey(n)) }},
		{"a film on its way", kept, false, func(n int64) { status(ready(core.MovieKey(n)), RoutePending) }},
		{"a film whose copy went", kept, false, func(n int64) { status(ready(core.MovieKey(n)), RouteGone) }},
		{"a film whose copy is blocked", kept, false, func(n int64) { ready(core.MovieKey(n)); refuse(core.MovieKey(n)) }},
		{"an episode whose copy is blocked", kept, true, func(n int64) { ready(core.EpisodeKey(n, 1, 1)); refuse(core.EpisodeKey(n, 1, 1)) }},
		{"a film a service has without an item", both, false, func(n int64) { status(ready(core.MovieKey(n)), RouteCached) }},
		{"a film a list let go, with its copy", here, false, func(n int64) { left(ready(core.MovieKey(n))) }},
		{"a film a list let go, without one", neither, false, func(n int64) { left(keep(core.MovieKey(n))) }},
		{"a film a list let go and a person keeps", both, false, func(n int64) {
			k := ready(core.MovieKey(n))
			exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,'left','1',0)`, k.ID)
		}},
		{"a film with nobody left, whose keep is still to go", neither, false, func(n int64) {
			exec(`DELETE FROM keep_reasons WHERE keep_id=?`, ready(core.MovieKey(n)).ID)
		}},
		{"a film in two versions, with a copy of the first", both, false, func(n int64) {
			keptIn(t, w.s, ready(core.MovieKey(n)).TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
		}},
		{"a film in two versions, with a copy of the second", both, false, func(n int64) { second(keep(core.MovieKey(n)).TitleKey) }},
		{"a film in two versions, without any", kept, false, func(n int64) {
			keptIn(t, w.s, keep(core.MovieKey(n)).TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
		}},
		{"one episode in two versions, with a copy of one", both, true, func(n int64) { second(keep(core.EpisodeKey(n, 1, 1)).TitleKey) }},
		{"a show of which nothing is here", kept, true, func(n int64) { byShow(t, w.s, keptShow(t, w.s, n), 1) }},
		{"a show whose only copy is blocked", kept, true, func(n int64) {
			show := keptShow(t, w.s, n)
			byShow(t, w.s, show, 1)
			exec(`DELETE FROM keep_reasons WHERE reason='owner' AND keep_id=?`, ready(core.EpisodeKey(n, 1, 1)).ID)
			refuse(core.EpisodeKey(n, 1, 1))
		}},
		{"a show with one episode of three", both, true, func(n int64) {
			show := keptShow(t, w.s, n)
			for e := 1; e <= 3; e++ {
				byShow(t, w.s, show, e)
			}
			exec(`DELETE FROM keep_reasons WHERE reason='owner' AND keep_id=?`, ready(core.EpisodeKey(n, 1, 2)).ID)
		}},
		{"a show a list let go, with an episode", here, true, func(n int64) {
			show := keptShow(t, w.s, n)
			byShow(t, w.s, show, 1)
			exec(`DELETE FROM keep_reasons WHERE reason='owner' AND keep_id=?`, ready(core.EpisodeKey(n, 1, 1)).ID)
			left(show)
		}},
		{"one episode, without its show", both, true, func(n int64) { ready(core.EpisodeKey(n, 2, 5)) }},
		{"one episode that is not here", kept, true, func(n int64) { keep(core.EpisodeKey(n, 2, 5)) }},
		{"one episode a list let go, with its copy", here, true, func(n int64) { left(ready(core.EpisodeKey(n, 2, 5))) }},
		{"two episodes, of which one is here", both, true, func(n int64) { keep(core.EpisodeKey(n, 1, 1)); ready(core.EpisodeKey(n, 1, 2)) }},
		{"an episode without a number of its own", both, true, func(n int64) {
			exec(`INSERT INTO catalog_titles(key,type,show_key) VALUES(?,'episode',?)`, allocated, core.ShowKey(n))
			ready(allocated)
		}},
	} {
		n := int64(i + 1)
		tc.make(n)
		key := core.MovieKey(n)
		if tc.show {
			key = core.ShowKey(n)
		}
		want[key] = tc.want
		t.Logf("%d is %s", key, tc.name)
	}
	w.rebuild(m)
	got := w.library()
	for key, want := range want {
		of, said := got[core.TypeMovie], ""
		if key.Kind() == core.KindShow {
			of = got[core.TypeShow]
		}
		if slices.Contains(of.Kept, key) {
			said = kept
		}
		if slices.Contains(of.Here, key) {
			said = map[string]string{"": here, kept: both}[said]
		}
		if said != want {
			t.Errorf("%d is %q, want %q", key, said, want)
		}
	}
	for typ, of := range got {
		for _, keys := range [][]core.RatingKey{of.Kept, of.Here} {
			for _, key := range keys {
				if _, ok := want[key]; !ok {
					t.Errorf("%d is among the %ss", key, typ)
				}
			}
			if slices.Sort(keys); len(slices.Compact(slices.Clone(keys))) != len(keys) {
				t.Errorf("one of the %ss is in twice: %v", typ, keys)
			}
		}
	}
}

// A title is here with a copy of any of its versions, whatever the page says of it as a
// whole. A copy counts as it does for Play.
func TestLibraryHereIsWithACopy(t *testing.T) {
	states := []State{{Kind: Ready}}
	for d := range detailNames[1:] {
		states = append(states, State{Kind: NotHeld, Detail: Detail(d + 1)})
	}
	for n := range needNames[1:] {
		states = append(states, State{Kind: NeedsYou, Need: Need(n + 1)})
	}
	var rows []TitleRow
	counted := 0
	for _, state := range states {
		for _, nzb := range []*NZBCopy{nil, {}, {Moved: true}} {
			row := TitleRow{Binding: Binding{TitleKey: core.MovieKey(1)}, State: state, NZB: nzb}
			if rows = append(rows, row); row.Plays() && state.Kind != Ready {
				counted++
			}
		}
	}
	s, db, _ := newTestStore(t)
	nameTables(t, db)
	// Whoever asked and a library go by the same.
	here := func(k Keep, row listRow) bool {
		t.Helper()
		ctx := t.Context()
		must(db.ExecContext(ctx, `DELETE FROM keep_list`))
		must(db.ExecContext(ctx, `INSERT INTO keep_list(keep_id,status,state) VALUES(?,?,?)`, k.ID, int(row.status), row.state))
		var asked, library bool
		check(t, db.QueryRowContext(ctx, `SELECT `+hereSQL+` FROM (SELECT CAST(? AS BIGINT) AS title_key) r`, int64(k.TitleKey)).Scan(&asked))
		check(t, s.each(ctx, libraryRowsSQL, func(rows *sql.Rows) error {
			var key, show core.RatingKey
			var scope Scope
			var wanted, is int
			err := rows.Scan(&key, &scope, &wanted, &is, &show)
			library = library || key == k.TitleKey && is != 0
			return err
		}))
		if asked != library {
			t.Errorf("%q: asked for %t, in a library %t", row.state, asked, library)
		}
		return asked
	}
	film := must(s.Add(t.Context(), Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, owner))
	series := must(s.Add(t.Context(), Keep{TitleKey: core.ShowKey(1), Scope: ScopeShow, Profile: "HD"}, owner))
	if counted != 1 {
		t.Errorf("%d states besides Ready count as a copy", counted)
	}
	for _, first := range rows {
		k := Entry{Keep: Keep{ID: 1, TitleKey: core.MovieKey(1), Slot: AutoSlot}, Reasons: []Reason{owner}, Rows: []TitleRow{first}}
		record := newBuilder(nil, false)
		record.add(k, nil, 1)
		if plays := len(record.next.entries) == 1; plays != first.Plays() {
			t.Errorf("%s, %+v: plays %t", first.State, first.NZB, plays)
		}
		for _, second := range append([]TitleRow{{}}, rows...) {
			want := first.Plays()
			if k.Rows = []TitleRow{first}; second.TitleKey != 0 {
				second.Version = "4K here"
				k.Rows, want = append(k.Rows, second), want || second.Plays()
			}
			row := k.listRow(core.Title{}, nil)
			if got := here(film, row); got != want {
				t.Errorf("%q: here %t, want %t", row.state, got, want)
			}
		}
	}
	for _, tc := range []struct {
		held       int
		here, want bool
	}{{0, false, false}, {0, true, true}, {1, false, true}, {12, false, true}} {
		row := Entry{Sum: &ShowSum{Held: tc.held, Wanted: 12, Status: StatusProblem}, here: tc.here}.showRow(core.Title{})
		if got := here(series, row); got != tc.want {
			t.Errorf("a show that holds %d, and has a copy %t, is here %t", tc.held, tc.here, got)
		}
	}
}

// Other Usenet providers take nothing out of a library: a copy goes once it was looked
// for on them and is missing.
func TestLibraryThroughNewProviders(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	nameTables(t, p.db)
	set := "s"
	configured := func() map[string]string { return map[string]string{UsenetProvider: set} }
	p.s.IndexList(func() ListAccounts { return ListAccounts{Configured: configured()} })
	key, films := p.keep("s", "a.mkv", "b.mkv", "c.mkv")
	show := keptShow(t, p.s, 70)
	episode := byShow(t, p.s, show, 1)
	p.publish(episode, key, "c.mkv", "s")
	m, l := &Mirror{Configured: configured}, newListWorker()
	here := func(when string, page string, want ...core.RatingKey) {
		t.Helper()
		m.needFull.Store(true)
		reloadOnce(t, m, p.s)
		l.hear(true)
		check(t, l.read(ctx, p.s))
		titles := must(p.s.LibraryTitles(ctx))
		got := slices.Concat(titles[core.TypeMovie].Here, titles[core.TypeShow].Here)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v are here, want %v", when, got, want)
		}
		if got := p.row(films[1], set).State.String(); got != page {
			t.Errorf("%s: the page says %s of the second film, want %s", when, got, page)
		}
		if _, got := m.Lookup(episode.TitleKey, AutoSlot); got != slices.Contains(want, show.TitleKey) {
			t.Errorf("%s: the episode plays %t", when, got)
		}
	}
	a, b, c := films[0].TitleKey, films[1].TitleKey, films[2].TitleKey
	here("before", "ready", a, b, c, show.TitleKey)
	set = "o"
	here("on other providers", "not-held/unconfirmed", a, b, c, show.TitleKey)
	for range films {
		look, _, ok := p.next("o")
		if !ok {
			t.Fatal("nothing to look for")
		}
		answer := NZBResult{Answer: NZBGone, Whole: true, Article: &NZBArticle{Part: 1}}
		if look.File == "a.mkv" {
			answer = NZBResult{Answer: NZBThere}
		}
		check(t, p.s.WriteNZBCheck(ctx, look, "o", answer, 1))
	}
	here("looked for", "not-held/unconfirmed", a)
}

// An account that does not answer, or whose losses are held back, takes nothing out
// of a library. What the owner confirms as lost goes, as it does on the page.
func TestLibraryThroughOutage(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	var hashes []string
	for i := 1; i <= 12; i++ {
		_, h := w.readyFilm(i, "p", "a")
		hashes = append(hashes, h.ContentKey)
	}
	check1 := func(when string, want int) {
		t.Helper()
		page := w.query("", "ready", "", "", 1, 20)
		if here := w.library()[core.TypeMovie].Here; len(here) != want || page.Total != want {
			t.Errorf("%s: %d are here and the page calls %d ready, want %d", when, len(here), page.Total, want)
		}
	}
	check1("before", 12)
	for hour := w.clock.db.Add(time.Hour); w.clock.db.Before(hour); w.clock.db = w.clock.db.Add(5 * time.Minute) {
		must(w.s.StartRead(ctx, "p", "a")) // it never has an answer
	}
	check1("no answer for an hour", 12)
	w.outageReading("cut 12-", hashes)
	check1("an answer that breaks off", 12)
	for n := range 3 {
		w.outageReading("6- 6+", hashes)
		check1(fmt.Sprint("half is missing, reading ", n+1), 12)
	}
	if !frozenAccount(t, w.s) {
		t.Fatal("the account is not frozen")
	}
	check(t, (Service{Store: w.s}).ConfirmAccountLoss(ctx, Principal{ID: 1, Owner: true}, "a", setOf(t, w.s, "a")))
	check(t, newListWorker().read(ctx, w.s))
	check1("confirmed", 6)
}

// Until the list's index is whole there is no answer, which is not an empty one.
func TestLibraryTitlesPending(t *testing.T) {
	w := newReadyWorld(t)
	nameTables(t, w.db)
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.configured()} })
	w.account("p", "cred", "a")
	w.readyFilm(1, "p", "a")
	if _, err := w.s.LibraryTitles(t.Context()); !errors.Is(err, ErrPending) {
		t.Fatalf("before the first read: %v", err)
	}
	m := w.mirror()
	w.rebuild(m)
	if got := w.library()[core.TypeMovie]; len(got.Here) != 1 || len(got.Kept) != 1 {
		t.Fatalf("%+v", got)
	}
	must(w.db.ExecContext(t.Context(), `UPDATE keep_list_reads SET asked=asked+1,done=0`)) // as a restore does
	if _, err := w.s.LibraryTitles(t.Context()); !errors.Is(err, ErrPending) {
		t.Fatalf("after a restore: %v", err)
	}
}

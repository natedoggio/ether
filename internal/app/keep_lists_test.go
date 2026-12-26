package app

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

type linkedAccount struct {
	name   string
	titles []core.Title
	gaps   bool // not all of the list comes
}

func (l *linkedAccount) WatchlistSnapshot(context.Context, int64) (core.WatchlistSnapshot, error) {
	return core.WatchlistSnapshot{Titles: l.titles, Observed: len(l.titles), Complete: !l.gaps, Capped: l.gaps}, nil
}

func (l *linkedAccount) Watchlist(context.Context, int64, int) ([]core.Title, error) {
	return l.titles, nil
}

func (l *linkedAccount) WatchlistAccount(context.Context, int64) (string, bool, error) {
	return l.name, l.name != "", nil
}

// A watchlist of which not all comes lets no title go, also none that new ones push behind
// the first, and lets none in for it. Once all of it came the first ones count again.
func TestKeptWatchlistWithAGap(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	title := func(n int64) core.Title {
		return core.Title{Key: core.MovieKey(n), Type: core.TypeMovie, IDs: core.IDs{TMDB: n}, Title: "Film " + strconv.FormatInt(n, 10), Released: time.Now().AddDate(-1, 0, 0)}
	}
	viewer := core.User{ID: 7, Username: "viewer"}
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,active,created_at,updated_at) VALUES(7,70,'viewer',1,0,0)`); err != nil {
		t.Fatal(err)
	}
	linked := &linkedAccount{name: "one", titles: []core.Title{title(1), title(2)}}
	a := &App{db: db, users: users, log: quietLog()}
	a.keepRunner.Store = keep.NewStore(db, nil)
	now := time.Now()
	a.watchlist = watchlist.New(db, watchlist.Options{Trakt: linked, Now: func() time.Time { return now }, Users: func(context.Context) ([]core.User, error) { return []core.User{viewer}, nil }})
	if err := a.watchlist.SaveSettings(ctx, watchlist.Settings{Enabled: true, Trakt: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	service := keep.Service{Store: a.keepRunner.Store, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil },
		ListNeeds: func(context.Context) ([]keep.ListNeed, error) { return nil, nil }}
	source := keptListSource(keptWatchlist, viewer.ID)
	feeder := &keep.Lists{Store: service.Store, Read: a.readStoredList, Profile: service.ProfileFor, AddsOn: func() bool { return true }}
	// read is three days later, after another reading of the account.
	read := func(gaps bool) map[int64]keep.ListState {
		t.Helper()
		linked.gaps, now = gaps, now.Add(73*time.Hour)
		if err := a.watchlist.Sync(ctx, &viewer); err != nil {
			t.Fatal(err)
		}
		if got, err := a.readStoredList(ctx, source); err != nil || got.Gaps != gaps || !got.Settled {
			t.Errorf("a gap %t: %+v, %v", gaps, got, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE keep_list_titles SET missed_at=missed_at-? WHERE missed_at>0`, (73 * time.Hour).Milliseconds()); err != nil {
			t.Fatal(err)
		}
		if err := service.Store.LookAtList(ctx, source); err != nil {
			t.Fatal(err)
		}
		for did := true; did; {
			if did, _, err = feeder.Next(ctx); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := db.QueryContext(ctx, `SELECT title_key,state FROM keep_list_titles`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[int64]keep.ListState{}
		for rows.Next() {
			var key core.RatingKey
			var state keep.ListState
			if err := rows.Scan(&key, &state); err != nil {
				t.Fatal(err)
			}
			out[key.TMDB()] = state
		}
		return out
	}
	if err := a.watchlist.Sync(ctx, &viewer); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SwitchOnList(ctx, keep.Principal{Owner: true}, keep.ListChoice{Source: source, First: 2}); err != nil {
		t.Fatal(err)
	}
	read(false)
	linked.titles = []core.Title{title(3), title(1), title(2)}
	for n := range 4 {
		if got := read(true); got[1] != keep.ListKept || got[2] != keep.ListKept || got[3] != keep.ListBeyond {
			t.Fatalf("with a gap, reading %d: %v", n, got)
		}
	}
	var got map[int64]keep.ListState
	for range 4 {
		got = read(false)
	}
	if len(got) != 3 || got[2] == keep.ListKept || got[3] != keep.ListKept {
		t.Fatalf("all of it: %v", got)
	}
}

// What Keep is told of a list, and that every way a list changes has it read.
func TestKeptLists(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Defaults(t.TempDir()).Catalog, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	film, other := core.MovieKey(9101), core.MovieKey(9102)
	var titles []core.Title
	for _, k := range []core.RatingKey{film, other} {
		x := core.Title{Key: k, Type: core.TypeMovie, IDs: core.IDs{TMDB: k.TMDB()}, Title: "Film " + k.String(), Released: time.Now().AddDate(-1, 0, 0)}
		if err := cat.UpsertDetailedTitle(ctx, x); err != nil {
			t.Fatal(err)
		}
		titles = append(titles, x)
	}
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, catalog: cat, users: users, log: quietLog()}
	t.Cleanup(a.background.Close)
	a.keepRunner.Store = keep.NewStore(db, nil)
	if a.collections, err = collections.New(db, cat, quietLog(), collections.WithOnRebuilt(a.onCollectionRebuilt), collections.WithReader(a.keptListMayChange, func(_ context.Context, id int64) {
		a.lookAtKeptList(keptListSource(keptCollection, id))
	})); err != nil {
		t.Fatal(err)
	}
	viewer := core.User{ID: 7, Username: "viewer"}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,active,created_at,updated_at) VALUES(7,70,'viewer',1,0,0)`); err != nil {
		t.Fatal(err)
	}
	linked := &linkedAccount{titles: titles[:1]}
	a.watchlist = watchlist.New(db, watchlist.Options{Catalog: cat, Trakt: linked, OnSynced: a.onWatchlistSynced,
		OnChanged: func(id int64) { a.lookAtKeptList(keptListSource(keptWatchlist, id)) },
		Users:     func(context.Context) ([]core.User, error) { return []core.User{viewer}, nil }})
	if err := a.watchlist.SaveSettings(ctx, watchlist.Settings{Enabled: true, Trakt: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	made, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: "Picked", MediaType: "movie", Match: "all", Sort: "source", Refresh: "daily",
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{film.String(), other.String()}}}})
	if err != nil {
		t.Fatal(err)
	}
	id, err := strconv.ParseInt(made.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	picked, watched := keptListSource(keptCollection, id), keptListSource(keptWatchlist, viewer.ID)

	lookAt := func(source string) (at int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(look_at,0) FROM keep_lists WHERE source=?`, source).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	service := keep.Service{Store: a.keepRunner.Store, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil },
		ListNeeds: func(context.Context) ([]keep.ListNeed, error) { return nil, nil }}
	for _, source := range []string{picked, watched} {
		if _, err := service.SwitchOnList(ctx, keep.Principal{Owner: true}, keep.ListChoice{Source: source}); err != nil {
			t.Fatal(err)
		}
	}
	// looked does something that changes the list, and waits until it is due.
	looked := func(source string, change func() error) {
		t.Helper()
		later := time.Now().Add(time.Hour).UnixMilli()
		if _, err := db.ExecContext(ctx, `UPDATE keep_lists SET look_at=? WHERE source=?`, later, source); err != nil {
			t.Fatal(err)
		}
		if err := change(); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(10 * time.Second); lookAt(source) >= later; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("nobody looks at", source)
			}
		}
	}
	read := func(source string, settled bool, want ...core.RatingKey) keep.ListReading {
		t.Helper()
		got, err := a.readStoredList(ctx, source)
		if err != nil || got.Settled != settled || len(got.Stamp) != 1 || !slices.Equal(got.Titles, want) {
			t.Fatalf("%s: %+v, %v", source, got, err)
		}
		return got
	}

	looked(picked, func() error { _, err := a.collections.Rebuild(ctx, made.ID); return err })
	built := read(picked, true, film, other)
	for _, mark := range built.Stamp {
		if mark == "" {
			t.Fatalf("a collection that was built: %v", built.Stamp)
		}
	}
	// A list that could not be read to its end: what is there counts, and it is no news.
	partial := func(is int) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET partial_build=? WHERE id=?`, is, id); err != nil {
			t.Fatal(err)
		}
	}
	partial(1)
	for source, mark := range read(picked, false, film, other).Stamp {
		if _, same := built.Stamp[source]; !same || mark != "" {
			t.Fatalf("a part of it: %q at %q", source, mark)
		}
	}
	partial(0)
	// So is one from elsewhere: all of it is there once its build is whole.
	kind := func(from, to string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET spec_json=REPLACE(spec_json,?,?) WHERE id=?`, from, to, id); err != nil {
			t.Fatal(err)
		}
	}
	kind(`"titles"`, `"traktList"`)
	read(picked, true, film, other)
	partial(1)
	read(picked, false, film, other)
	partial(0)
	for lists, longer := range map[string]bool{`{"goesOn":true}`: true, `{}`: false} {
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET lists_read=? WHERE id=?`, lists, id); err != nil {
			t.Fatal(err)
		}
		if got := read(picked, true, film, other); got.Longer != longer || !got.InOrder {
			t.Errorf("%s: %+v", lists, got)
		}
	}
	for lists, gaps := range map[string]bool{`{"gaps":true}`: true, ``: true, `{"goesOn":true}`: false} {
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET lists_read=? WHERE id=?`, lists, id); err != nil {
			t.Fatal(err)
		}
		if got := read(picked, true, film, other); got.Gaps != gaps || !got.Longer || got.InOrder == gaps {
			t.Errorf("%q: %+v", lists, got)
		}
	}
	kind(`"traktList"`, `"titles"`)

	looked(watched, func() error {
		_, err := a.watchlist.Mutate(ctx, &viewer, other, true, watchlist.MembershipWrite)
		return err
	})
	if one, two := read(watched, true, other), read(watched, true, other); one.Stamp["ether"] == "" || one.Stamp["ether"] == two.Stamp["ether"] {
		t.Fatalf("a watchlist without an account: %v, then %v", one.Stamp, two.Stamp)
	}
	linked.name = "one"
	if got := read(watched, false, other); got.Stamp["trakt one"] != "" {
		t.Fatalf("before the first snapshot: %v", got.Stamp)
	}
	looked(watched, func() error { return a.watchlist.Sync(ctx, &viewer) })
	got, err := a.readStoredList(ctx, watched)
	if err != nil || len(got.Titles) != 2 || got.Stamp["trakt one"] == "" || !got.Settled {
		t.Fatalf("after it: %+v, %v", got, err)
	}

	for source, want := range map[string]error{"": keep.ErrListSource, "collection": keep.ErrListSource, "collection:x": keep.ErrListSource, "collection:0": keep.ErrListSource,
		"friends:1": keep.ErrListSource, "collection:0" + strconv.FormatInt(id, 10): keep.ErrListSource, "watchlist:+7": keep.ErrListSource, "watchlist:7 ": keep.ErrListSource,
		"collection:999999": keep.ErrListGone, "watchlist:99": keep.ErrListGone} {
		if got, err := a.readStoredList(ctx, source); !errors.Is(err, want) || !errors.Is(err, keep.ErrListUnread) {
			t.Errorf("%q: %+v, %v", source, got, err)
		}
	}
	for change, want := range map[string]keep.ListWhy{
		`SET build_hash=''`:   keep.ListNotBuilt,
		`SET owner_user_id=7`: keep.ListPrivate,
		`SET spec_json=REPLACE(spec_json,'"titles"','"tmdbList"')`:               keep.ListOtherSources,
		`SET spec_json=REPLACE(spec_json,'"sort":"source"','"sort":"personal"')`: keep.ListPerViewer,
		`SET spec_json=REPLACE(spec_json,'"sort":"source"','"sort":"random"')`:   keep.ListChanging,
	} {
		var spec, hash string
		var owner int64
		if err := db.QueryRowContext(ctx, `SELECT spec_json,build_hash,owner_user_id FROM collections_specs WHERE id=?`, id).Scan(&spec, &hash, &owner); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs `+change+` WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		var why *keep.UnreadError
		if _, err := a.readStoredList(ctx, picked); !errors.As(err, &why) || why.Why != want || errors.Is(err, keep.ErrListNotBuilt) != (want == keep.ListNotBuilt) {
			t.Errorf("%s: %v", want, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET spec_json=?,build_hash=?,owner_user_id=? WHERE id=?`, spec, hash, owner, id); err != nil {
			t.Fatal(err)
		}
	}

	// The last picked titles are taken off. Every build that finds none keeps its time,
	// and the list is gone through all the same.
	kept := a.keepRunner.Store
	feeder := &keep.Lists{Store: kept, Read: a.readStoredList, Profile: service.ProfileFor, AddsOn: func() bool { return true }}
	state := func() (state keep.ListState) {
		t.Helper()
		if err := kept.LookAtList(ctx, picked); err != nil {
			t.Fatal(err)
		}
		for did := true; did; {
			if did, _, err = feeder.Next(ctx); err != nil {
				t.Fatal(err)
			}
		}
		err := db.QueryRowContext(ctx, `SELECT t.state FROM keep_list_titles t JOIN keep_lists l ON l.id=t.list_id WHERE l.source=? AND t.title_key=?`, picked, int64(film)).Scan(&state)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return state
	}
	edit := func(add, remove []core.RatingKey) {
		t.Helper()
		if _, err := a.collections.EditMembers(ctx, made.ID, add, remove, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := a.collections.Rebuild(ctx, made.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := state(); got != keep.ListKept {
		t.Fatalf("on the list: %q", got)
	}
	edit(nil, []core.RatingKey{film, other})
	read(picked, true)
	for range 3 { // within a moment
		if got := state(); got != keep.ListKept {
			t.Fatalf("just taken off: %q", got)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE keep_list_titles SET missed_at=missed_at-?`, (73 * time.Hour).Milliseconds()); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "" {
		t.Fatalf("after three days: %q", got)
	}
	// One from elsewhere that was found empty has been read once, however often it is
	// looked at: a build that finds it empty again keeps its time.
	kind(`"titles"`, `"traktList"`)
	if one, two := read(picked, true), read(picked, true); !maps.Equal(one.Stamp, two.Stamp) {
		t.Fatalf("an empty list from elsewhere: %v, then %v", one.Stamp, two.Stamp)
	}
	kind(`"traktList"`, `"titles"`)
	edit([]core.RatingKey{film}, nil)
	if got := state(); got != keep.ListKept {
		t.Fatalf("back: %q", got)
	}

	for source, want := range map[string]string{picked: "Picked", watched: "viewer"} {
		if got, err := a.readStoredList(ctx, source); err != nil || got.Name != want {
			t.Fatalf("the name of %s: %q, %v", source, got.Name, err)
		}
	}

	// Whoever may change collections does not thereby say what is kept.
	role := func(permissions ...string) admin.Access {
		return admin.Access{Admins: true, AdministratorID: 3, AdminsRole: admins.Role{Permissions: permissions}}
	}
	for _, tc := range []struct {
		name   string
		id     int64
		access admin.Access
		want   error
	}{
		{"library", id, role("library.manage"), errKeptList{}},
		{"library, sources seen", id, role("library.manage", "sources.view"), errKeptList{}},
		{"library and sources", id, role("library.manage", "sources.manage"), nil},
		{"owner", id, admin.Access{Owner: true}, nil},
		{"a collection nobody keeps", id + 1, role("library.manage"), nil},
	} {
		if err := a.keptListAllows(ctx, tc.id, tc.access); err != tc.want {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if err := a.collections.DeleteSpec(ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	// The list of what is gone goes off, once Keep reads it; a viewer who is only paused,
	// or not shared with any more, can come back.
	goes := func(source string, on bool) {
		t.Helper()
		for did := true; did; {
			if did, _, err = feeder.Next(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if l, err := kept.ListAt(ctx, source); err != nil || l.On != on {
			t.Fatalf("%s: %+v, %v", source, l, err)
		}
	}
	due := func(source string, do func()) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE keep_lists SET look_at=? WHERE enabled=1`, time.Now().Add(time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		do()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			var due bool
			if err := db.QueryRowContext(ctx, `SELECT look_at<=? FROM keep_lists WHERE source=?`, time.Now().UnixMilli(), source).Scan(&due); err != nil {
				t.Fatal(err)
			}
			if due {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("%s is not read soon", source)
			}
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE keep_lists SET look_at=? WHERE source=?`, 1, picked); err != nil {
		t.Fatal(err)
	}
	goes(picked, false)
	// Nobody is asked about it any more, also before the list is off.
	a.notifications = notify.New(db, notify.Options{Logger: quietLog()})
	if _, _, err := a.announceKept(ctx, keep.Alert{Kind: keep.AlertList, Count: 30, List: picked}); !errors.Is(err, keep.ErrListGone) {
		t.Fatalf("a question about a collection that is gone: %v", err)
	}
	if l, err := kept.ListAt(ctx, picked); err != nil || l.Name != "Picked" || l.ReadAt.IsZero() {
		t.Fatalf("a collection that is gone: %+v, %v", l, err)
	}
	goes(watched, true)
	due(watched, func() {
		if _, err := db.ExecContext(ctx, `UPDATE auth_users SET active=0 WHERE id=7`); err != nil {
			t.Fatal(err)
		}
		a.onAuthViewerEvent(auth.ViewerEvent{Kind: "deactivated", ViewerID: 7})
	})
	goes(watched, true)
	due(watched, func() {
		if _, err := db.ExecContext(ctx, `DELETE FROM auth_users WHERE id=7`); err != nil {
			t.Fatal(err)
		}
		a.onAuthViewerEvent(auth.ViewerEvent{Kind: "merged", FromViewerID: 7, IntoViewerID: 8})
	})
	goes(watched, false)
	if err := a.keptListAllows(ctx, id, role("library.manage")); err != nil {
		t.Fatalf("a list that is off: %v", err)
	}
}

func TestListNeeds(t *testing.T) {
	node := func(live bool, step int) cluster.Node {
		return cluster.Node{Live: live, Migrations: map[string]int{"keep": step}}
	}
	ready := []cluster.Node{node(true, keep.ShowStep), node(false, 1)}
	for _, tc := range []struct {
		name    string
		nodes   []cluster.Node
		on      bool
		monitor bool
		feeds   int
		adds    bool
		want    []keep.ListNeed
	}{
		{"nothing", ready, true, true, 1, true, nil},
		{"an older server", append(slices.Clone(ready), node(true, keep.ShowStep-1)), true, true, 1, true, []keep.ListNeed{keep.ListNeedServers}},
		{"no server", nil, true, true, 1, true, []keep.ListNeed{keep.ListNeedServers}},
		{"feeds not watched", ready, true, false, 1, true, []keep.ListNeed{keep.ListNeedMonitor}},
		{"no feed", ready, true, true, 0, true, []keep.ListNeed{keep.ListNeedFeed}},
		{"no account", ready, true, true, 1, false, []keep.ListNeed{keep.ListNeedAccount}},
		{"Keep is off", ready, false, true, 1, true, []keep.ListNeed{keep.ListNeedKeep}},
		{"all", []cluster.Node{node(true, 1)}, false, false, 0, false, []keep.ListNeed{keep.ListNeedKeep, keep.ListNeedServers, keep.ListNeedMonitor, keep.ListNeedFeed, keep.ListNeedAccount}},
	} {
		if got := listNeeds(tc.nodes, tc.on, tc.monitor, tc.feeds, tc.adds); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

// However much changes, one goroutine tells of it, once of each source, and the next
// change after it is done begins another.
func TestKeptLooks(t *testing.T) {
	looks := keptLooks{sources: map[string]bool{"a": true}}
	first, ok := looks.next(false)
	if !ok || first != "a" || looks.sources == nil {
		t.Fatalf("%q, %v, %v", first, ok, looks.sources)
	}
	for range 5 { // while it is told of
		looks.sources["a"] = true
	}
	if again, ok := looks.next(false); !ok || again != "a" {
		t.Fatalf("a change during the telling: %q, %v", again, ok)
	}
	if source, ok := looks.next(false); ok || looks.sources != nil {
		t.Fatalf("nothing left: %q, %v", source, looks.sources)
	}
	looks.sources = map[string]bool{"b": true}
	if source, ok := looks.next(true); ok || looks.sources != nil {
		t.Fatalf("at the end of the server: %q, %v", source, looks.sources)
	}
}

// Whether Ether can read a member of the Plex home: without a PIN, with one, not known.
func TestDiscoveryAccountOfTheHome(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { users.Close() })
	yes, no := true, false
	if err := users.SyncFriends(ctx, []plextv.Friend{{PlexID: 51, Username: "open", Home: true, HomePINProtected: &no},
		{PlexID: 52, Username: "closed", Home: true, HomePINProtected: &yes}, {PlexID: 53, Username: "unsaid", Home: true}, {PlexID: 54, Username: "friend"}}); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, users: users}
	if a.cfg, err = config.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	all, err := users.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) bool {
		t.Helper()
		for _, u := range all {
			if u.Username == name {
				account, connected, err := a.discoveryAccount(ctx, u.ID)
				if err != nil || connected && account != strconv.FormatInt(u.PlexID, 10) {
					t.Fatalf("%s: %q, %v", name, account, err)
				}
				return connected
			}
		}
		t.Fatal("no viewer", name)
		return false
	}
	if read("open") {
		t.Error("read without the owner's Plex")
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.Plex.Token = "owner"; return nil }); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"open": true, "closed": false, "unsaid": true, "friend": false} {
		if got := read(name); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

type someNodes struct {
	cluster.Cluster
	nodes []cluster.Node
}

func (c someNodes) Nodes(context.Context) ([]cluster.Node, error) { return c.nodes, nil }

// A feed is one that is really read: a source that only answers searches is none, nor is
// one that the household did not choose.
func TestListNeedsAFeedThatIsRead(t *testing.T) {
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Defaults(t.TempDir()).Catalog, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	check := resolver.New(nil, nil, db, cfg.Read(), resolver.Options{})
	t.Cleanup(func() { _ = check.Close() })
	const usenet, addon = "usenet", "addon"
	for _, tc := range []struct {
		name    string
		sources []string
		chosen  []string
		feed    bool
	}{
		{"none", nil, nil, false},
		{"one that only answers searches", []string{addon}, nil, false},
		{"one with a feed", []string{usenet, addon}, nil, true},
		{"which is chosen", []string{usenet, addon}, []string{usenet}, true},
		{"which is not chosen", []string{usenet, addon}, []string{addon}, false},
	} {
		var sources []config.Indexer
		for _, id := range tc.sources {
			ix := config.Indexer{ID: id, Name: id, URL: "https://" + id + ".invalid", Enabled: true, APIKey: "test"}
			if id == addon {
				ix.Kind = config.IndexerKindStremio
			}
			sources = append(sources, ix)
		}
		if err := cfg.Update(func(c *config.Config) error {
			c.Availability.Monitor, c.Availability.IndexerIDs = true, tc.chosen
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		fleet := newznab.NewManager(nil, sources, newznab.Options{})
		watch, err := availability.New(availability.Deps{DB: db, Config: cfg.Read, Feeds: fleet, Catalog: cat, Validator: check, Logger: quietLog()})
		if err != nil {
			t.Fatal(err)
		}
		a := &App{db: db, cfg: cfg, log: quietLog(), indexers: fleet, availability: watch,
			cluster: someNodes{nodes: []cluster.Node{{Live: true, Migrations: map[string]int{"keep": keep.ShowStep}}}}}
		got, err := a.keptListNeeds(t.Context())
		if err != nil || slices.Contains(got, keep.ListNeedFeed) == tc.feed || slices.Contains(got, keep.ListNeedMonitor) || slices.Contains(got, keep.ListNeedServers) {
			t.Errorf("%s: %v, %v", tc.name, got, err)
		}
		fleet.Close()
	}
}

// A change that is refused because a list keeps the collection says so.
func TestKeptListRefusesPicks(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Defaults(t.TempDir()).Catalog, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	film := core.MovieKey(9101)
	if err := cat.UpsertDetailedTitle(ctx, core.Title{Key: film, Type: core.TypeMovie, IDs: core.IDs{TMDB: film.TMDB()}, Title: "Film", Released: time.Now().AddDate(-1, 0, 0)}); err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, quietLog(), collections.WithReader(func(context.Context, int64) error { return errKeptList{} }, nil))
	if err != nil {
		t.Fatal(err)
	}
	made, err := cols.CreateSpec(ctx, core.CollectionSpec{Name: "Picked", MediaType: "movie", Match: "all", Sort: "source", Refresh: "daily",
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{film.String()}}}})
	if err != nil {
		t.Fatal(err)
	}
	id, err := strconv.ParseInt(made.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, catalog: cat, collections: cols, log: quietLog()}
	lib := core.Library{Source: core.LibraryCollection, CollectionID: id, MediaType: core.TypeMovie}
	for what, err := range map[string]error{"add": a.addLibraryPicks(ctx, lib, []core.RatingKey{film}), "remove": a.removeLibraryPick(ctx, lib, film)} {
		if got := libErrStatus(err); got != http.StatusConflict || keptListText(err, "Could not") != (errKeptList{}).Error() {
			t.Errorf("%s: %d, %v", what, got, err)
		}
	}
	if got := keptListText(core.ErrNotFound, "Could not"); got != "Could not" {
		t.Error(got)
	}
}

// No address goes into a message.
func TestKeptWatchlistName(t *testing.T) {
	for want, users := range map[string][]core.User{
		"The watchlist of Somebody": {{Title: "Somebody", Username: "some"}, {Username: "Somebody"}},
		"A viewer's watchlist":      {{}, {Title: "somebody@mail.example"}, {Username: "somebody@mail.example"}},
	} {
		for _, u := range users {
			if got := keptWatchlistName(&u); got != want {
				t.Errorf("%+v: %q", u, got)
			}
		}
	}
}

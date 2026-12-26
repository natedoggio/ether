package watchlist

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type accountFake struct {
	fakeSource
	account string
	broken  error
}

type noAccount struct{ error }

func (noAccount) NotConnected() bool { return true }

func (f *accountFake) Watchlist(ctx context.Context, id int64, limit int) ([]core.Title, error) {
	if f.account == "" {
		return nil, noAccount{errors.New("not connected")}
	}
	return f.fakeSource.Watchlist(ctx, id, limit)
}

func (f *accountFake) WatchlistAccount(context.Context, int64) (string, bool, error) {
	return f.account, f.account != "", f.broken
}

func TestReadStoredList(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	title := func(k core.RatingKey, typ core.MediaType) core.Title {
		return core.Title{Key: k, Type: typ, Title: "Title", Released: now.AddDate(-1, 0, 0)}
	}
	film, show, soon, own, fed := title(core.MovieKey(1), core.TypeMovie), title(core.ShowKey(2), core.TypeShow),
		title(core.MovieKey(3), core.TypeMovie), title(core.MovieKey(4), core.TypeMovie), title(core.MovieKey(5), core.TypeMovie)
	soon.Released = now.AddDate(0, 1, 0)
	titles := map[core.RatingKey]core.Title{}
	for _, x := range []core.Title{film, show, soon, own, fed} {
		titles[x.Key] = x
	}
	viewer := core.User{ID: 1, PlexID: 77, Username: "viewer"}
	users := []core.User{viewer, {ID: 2, PlexID: 78, Username: "other"}}
	trakt := &accountFake{fakeSource: fakeSource{titles: []core.Title{film, show, soon}}, account: "one"}
	mdb := &accountFake{}
	plex, owner := "", "token"
	s := New(db, Options{Catalog: fakeCatalog{titles: titles}, Trakt: trakt, MDBList: mdb, Now: func() time.Time { return now },
		Users:       func(context.Context) ([]core.User, error) { return users, nil },
		OwnerToken:  func(context.Context) (string, error) { return owner, nil },
		PlexAccount: func(context.Context, int64) (string, bool, error) { return plex, plex != "", nil }})
	save := func(v Settings) {
		t.Helper()
		v.CheckHours = 6
		if err := s.SaveSettings(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	on := Settings{Enabled: true, Plex: true, Trakt: true}
	save(on)
	read := func() StoredList {
		t.Helper()
		got, err := s.ReadStoredList(ctx, viewer.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	sync := func() {
		t.Helper()
		now = now.Add(time.Minute)
		if err := s.Sync(ctx, &viewer); err != nil {
			t.Fatal(err)
		}
	}

	// Connected and never read: it has no mark yet.
	if got := read(); len(got.Titles) != 0 || !slices.Equal(got.Sources, []ListSource{{Name: "trakt", Account: "one"}}) {
		t.Fatalf("before the first snapshot: %+v", got)
	}
	sync()
	first := read()
	if len(first.Titles) != 3 || first.Sources[0].Mark == "" {
		t.Fatalf("after it: %+v", first)
	}

	// A click counts at once, and no source has moved for it. What a feed
	// brought is not of the list; a title of two sources is there once.
	now = now.Add(time.Minute)
	for _, x := range []core.Title{own, film} {
		if _, err := s.Mutate(ctx, &viewer, x.Key, true, MembershipWrite); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.upsert(ctx, viewer.ID, sourcePlexFriendsRSS, fed); err != nil {
		t.Fatal(err)
	}
	got := read()
	if !slices.Equal(got.Sources, first.Sources) {
		t.Fatalf("a click moved a source: %+v", got.Sources)
	}
	items, err := s.itemsForUser(ctx, viewer.ID, &viewer, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	var shown []core.RatingKey
	for _, it := range items {
		if it.Title.Key != fed.Key {
			shown = append(shown, it.Title.Key)
		}
	}
	if len(got.Titles) != 4 || !slices.Equal(got.Titles, shown) {
		t.Fatalf("titles %v, the page has %v", got.Titles, shown)
	}

	// A failed snapshot leaves the mark, the next good one moves it.
	trakt.err = errors.New("down")
	if err := s.Sync(ctx, &viewer); err == nil {
		t.Fatal("the source did not fail")
	}
	if got := read(); !slices.Equal(got.Sources, first.Sources) {
		t.Fatalf("a failed snapshot: %+v", got.Sources)
	}
	trakt.err = nil
	sync()
	second := read().Sources[0]
	if second.Mark == first.Sources[0].Mark || second.Account != "one" {
		t.Fatalf("the next snapshot: %+v", second)
	}

	// Another account is seen before its first snapshot, by the account alone.
	trakt.account = "two"
	if got := read().Sources[0]; got.Account != "two" || got.Mark != second.Mark {
		t.Fatalf("another account: %+v", got)
	}

	// Each way to Plex, and a source more.
	s.recordFriend(ctx, FriendFeedStatus{ID: "friends"})
	s.recordFriend(ctx, FriendFeedStatus{ID: "77", Username: "viewer", RSSFeedStatus: RSSFeedStatus{LastRead: 50}})
	s.recordFriend(ctx, FriendFeedStatus{ID: "78", Username: "other", RSSFeedStatus: RSSFeedStatus{LastRead: 60}})
	plex, mdb.account = "77", "key"
	want := []ListSource{{Name: "plex", Account: "77"}, {Name: "plex-community:77", Account: "77", Mark: "50"},
		{Name: "trakt", Account: "two", Mark: second.Mark}, {Name: "mdblist", Account: "key"}}
	if got := read(); !slices.Equal(got.Sources, want) {
		t.Fatalf("sources %+v", got.Sources)
	}

	// Another friend's status that cannot be read is of no matter to this viewer; the
	// viewer's own leaves a source that was never read.
	broken := func(id string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE watchlist_meta SET v='{' WHERE k=?`, "community:"+id); err != nil {
			t.Fatal(err)
		}
	}
	broken("78")
	if got := read(); !slices.Equal(got.Sources, want) {
		t.Fatalf("beside a broken status: %+v", got.Sources)
	}
	broken("77")
	want[1].Mark = ""
	if got := read(); !slices.Equal(got.Sources, want) {
		t.Fatalf("with a broken status: %+v", got.Sources)
	}
	// Without the owner's account nobody reads a friend's list, and a friend who is
	// gone is none.
	without := slices.Delete(slices.Clone(want), 1, 2)
	owner = ""
	if got := read(); !slices.Equal(got.Sources, without) {
		t.Fatalf("without the owner's account: %+v", got.Sources)
	}
	owner = "token"
	if err := s.clearFeedSource(ctx, "plex-community:77", "community:77"); err != nil {
		t.Fatal(err)
	}
	if got := read(); !slices.Equal(got.Sources, without) {
		t.Fatalf("no friend any more: %+v", got.Sources)
	}

	// Who cannot be asked is not taken for one that is not connected.
	for name, unasked := range map[string]Options{
		"plex":  {Trakt: trakt, Users: s.o.Users, OwnerToken: s.o.OwnerToken},
		"trakt": {Trakt: &trakt.fakeSource, Users: s.o.Users, OwnerToken: s.o.OwnerToken, PlexAccount: s.o.PlexAccount},
	} {
		if got, err := New(db, unasked).ReadStoredList(ctx, viewer.ID); !errors.Is(err, errNoAccount) {
			t.Fatalf("%s: %+v, %v", name, got, err)
		}
	}

	// What is switched off or not connected is no source, its titles stay.
	save(Settings{Enabled: true})
	mdb.account = ""
	if got := read(); len(got.Sources) != 0 || len(got.Titles) != 4 {
		t.Fatalf("switched off: %+v", got)
	}
	save(on)
	trakt.broken = errors.New("unreadable")
	if got, err := s.ReadStoredList(ctx, viewer.ID); !errors.Is(err, trakt.broken) {
		t.Fatalf("an account that cannot be read: %+v, %v", got, err)
	}
	save(Settings{Plex: true, Trakt: true})
	if got, err := s.ReadStoredList(ctx, viewer.ID); !errors.Is(err, ErrDisabled) {
		t.Fatalf("no watchlists: %+v, %v", got, err)
	}
}

// A snapshot stored while the list is read gives the old titles with the old mark or
// the new ones with the new mark (the one snapshot, on PostgreSQL).
func TestReadStoredListDuringSnapshots(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) == store.SQLite { // a file, for connections that work side by side
		var err error
		if db, err = store.Open(t.Context(), t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	}
	if _, err := db.Exec(`INSERT INTO watchlist_items(user_id,item_key,source,title,added) VALUES(1,?,'trakt','{}',1)`, int64(core.MovieKey(1))); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO watchlist_snapshot_order(user_id,source,epoch,started,applied) VALUES(1,'trakt','e',1,1)`); err != nil {
		t.Fatal(err)
	}
	s := New(db, Options{})
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		for n := int64(2); ctx.Err() == nil; n++ {
			tx, err := db.Begin()
			if err == nil {
				_, err = tx.Exec(`UPDATE watchlist_items SET item_key=? WHERE user_id=1`, int64(core.MovieKey(n)))
			}
			if err == nil {
				_, err = tx.Exec(`UPDATE watchlist_snapshot_order SET applied=? WHERE user_id=1`, n)
			}
			if err == nil {
				err = tx.Commit()
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	seen := map[string]bool{}
	for i := 0; i < 20000 && len(seen) < 50; i++ {
		got, marks, _, _, err := s.storedSnapshot(t.Context(), 1, false)
		if err != nil {
			t.Error(err)
			break
		}
		mark := marks["trakt"]
		if len(got.Titles) != 1 || mark != "e:"+strconv.FormatInt(got.Titles[0].TMDB(), 10) {
			t.Errorf("mark %s with the titles %v", mark, got.Titles)
			break
		}
		seen[mark] = true
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(seen) < 2 {
		t.Fatalf("no snapshot was stored between the readings: %v", seen)
	}
}

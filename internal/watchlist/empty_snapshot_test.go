package watchlist

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// A watchlist that answers with nothing keeps its titles and the mark of its last reading,
// unless the source counts none or a person asked for the sync.
func TestEmptyWatchlistAnswers(t *testing.T) {
	const listed = `{"MediaContainer":{"size":1,"totalSize":1,"Metadata":[{"type":"movie","guid":"plex://movie/5d7768265af944001f1f6976","Guid":[{"id":"tmdb://1"}]}]}}`
	const unknown = `{"MediaContainer":{"size":1,"totalSize":1,"Metadata":[{"type":"movie","title":"A Film","guid":"plex://movie/x","Guid":[{"id":"tmdb://9"}]}]}}`
	const friend = "plex-community:f"
	community := func(nodes string) string {
		return `{"data":{"userV2":{"watchlist":{"nodes":[` + nodes + `],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`
	}
	for _, tc := range []struct {
		name, source, first, then string
		press, empties            bool
	}{
		{"Plex counts none", "plex", listed, `{"MediaContainer":{"size":0,"totalSize":0,"Metadata":[]}}`, false, true},
		{"Plex without a count", "plex", listed, `{"MediaContainer":{"size":0,"Metadata":[]}}`, false, false},
		{"Plex without a count, by hand", "plex", listed, `{"MediaContainer":{"size":0,"Metadata":[]}}`, true, true},
		{"Plex with nothing that can be used", "plex", listed, unknown, false, false},
		{"Plex with nothing that can be used, by hand", "plex", listed, unknown, true, true},
		{"Plex without a film or show", "plex", listed, `{"MediaContainer":{"size":1,"totalSize":1,"Metadata":[{"type":"season","guid":"plex://season/x"}]}}`, false, true},
		{"a friend's with nothing that can be used", friend, community(`{"id":"tmdb://1","type":"MOVIE"}`), community(`{"id":"tmdb://9","type":"MOVIE"}`), false, false},
		{"a friend's with nothing that can be used, by hand", friend, community(`{"id":"tmdb://1","type":"MOVIE"}`), community(`{"id":"tmdb://9","type":"MOVIE"}`), true, true},
		{"a friend's", friend, community(`{"id":"tmdb://1","type":"MOVIE"}`), community(""), false, false},
		{"a friend's, by hand", friend, community(`{"id":"tmdb://1","type":"MOVIE"}`), community(""), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _, _, _ := setup(t)
			body := tc.first
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if asked, _ := io.ReadAll(r.Body); tc.source == friend && !strings.Contains(string(asked), "userV2") {
					fmt.Fprint(w, `{"data":{"allFriendsV2":[{"user":{"id":"f","username":"viewer"}}]}}`)
					return
				}
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			user := &core.User{ID: 1, PlexID: 77, Username: "viewer"}
			s.o.PlexBaseURL, s.o.Trakt = server.URL, nil
			s.o.Tokens = func(context.Context, int64) (string, error) { return "fixture", nil }
			s.o.Users = func(context.Context) ([]core.User, error) { return []core.User{*user}, nil }
			if err := s.SaveSettings(t.Context(), Settings{Enabled: true, Plex: true, CheckHours: 6}); err != nil {
				t.Fatal(err)
			}
			sync := func(ctx context.Context) error { return s.Sync(ctx, user) }
			if tc.source == friend {
				s.o.OwnerToken = func(context.Context) (string, error) { return "owner", nil }
				sync = func(ctx context.Context) error { return s.syncCommunityFriends(ctx, []core.User{*user}, nil) }
				s.o.Community = &plextv.CommunityClient{URL: server.URL, MinInterval: 1}
			}
			count := func() (n int) {
				t.Helper()
				if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM watchlist_items WHERE user_id=1 AND source=?`, tc.source).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			applied := func() (n int) {
				t.Helper()
				if err := s.db.QueryRowContext(t.Context(), `SELECT COALESCE(MAX(applied),0) FROM watchlist_snapshot_order WHERE user_id=1 AND source=?`, tc.source).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if err := sync(t.Context()); err != nil || count() != 1 {
				t.Fatalf("%d titles at first, %v", count(), err)
			}
			mark := applied()
			body = tc.then
			ctx := t.Context()
			if tc.press {
				ctx = withPress(ctx)
			}
			for range 2 {
				err := sync(ctx)
				if tc.empties && (err != nil || count() != 0) || !tc.empties && (!errors.Is(err, errEmptyUnsaid) || count() != 1 || applied() != mark) {
					t.Fatalf("%d titles, %v, mark %d after %d", count(), err, applied(), mark)
				}
			}
			body = tc.first
			if err := sync(t.Context()); err != nil || count() != 1 {
				t.Errorf("then %d titles, %v", count(), err)
			}
		})
	}
}

// What an entry is told to be, however it is written, and what that makes of a watchlist
// that has nothing else, for a viewer's own and for a friend's.
func TestWatchlistEntryKinds(t *testing.T) {
	s, _, _, _, _, _ := setup(t)
	body := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
	defer server.Close()
	s.o.PlexBaseURL, s.o.Community = server.URL, &plextv.CommunityClient{URL: server.URL, MinInterval: 1}
	for word, want := range map[string]struct {
		titles int
		unsaid bool
	}{"movie": {1, false}, "MOVIE": {1, false}, " movie ": {1, false}, "person": {0, false}, " Season ": {0, false}, "": {0, true}, " ": {0, true}} {
		for id, known := range map[int]bool{1: true, 9: false} {
			titles, unsaid := want.titles, want.unsaid
			if !known && titles > 0 {
				titles, unsaid = 0, true
			}
			body = fmt.Sprintf(`{"MediaContainer":{"size":1,"totalSize":1,"Metadata":[{"type":%q,"ratingKey":"x","Guid":[{"id":"tmdb://%d"}]}]}}`, word, id)
			if got, err := s.plex(t.Context(), "fixture"); err != nil || !got.Complete || got.Unsaid != unsaid || len(got.Titles) != titles {
				t.Errorf("Plex, %q, %d: %+v, %v", word, id, got, err)
			}
			body = fmt.Sprintf(`{"data":{"userV2":{"watchlist":{"nodes":[{"id":"tmdb://%d","type":%q}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`, id, word)
			if got, _, err := s.communitySnapshot(t.Context(), "fixture", "f"); err != nil || !got.Complete || got.Unsaid != unsaid || len(got.Titles) != titles {
				t.Errorf("a friend's, %q, %d: %+v, %v", word, id, got, err)
			}
		}
	}
}

// Friends of whom Plex says nothing at all keep their watchlists until somebody asks for
// the sync. One who is missing among others is gone.
func TestNoFriendsAtAll(t *testing.T) {
	const one, both, none = `{"user":{"id":"1","username":"one"}}`, `{"user":{"id":"1","username":"one"}},{"user":{"id":"2","username":"two"}}`, ""
	s, _, _, _, _, _ := setup(t)
	friends := both
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked, _ := io.ReadAll(r.Body); !strings.Contains(string(asked), "userV2") {
			fmt.Fprintf(w, `{"data":{"allFriendsV2":[%s]}}`, friends)
			return
		}
		fmt.Fprint(w, `{"data":{"userV2":{"watchlist":{"nodes":[{"id":"tmdb://1","type":"MOVIE"}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`)
	}))
	defer server.Close()
	s.o.Trakt = nil
	s.o.OwnerToken = func(context.Context) (string, error) { return "owner", nil }
	s.o.Users = func(context.Context) ([]core.User, error) { return nil, nil }
	s.o.Community = &plextv.CommunityClient{URL: server.URL, MinInterval: 1}
	if err := s.SaveSettings(t.Context(), Settings{Enabled: true, Plex: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	is := func(what string, want int, trouble bool) {
		t.Helper()
		var n int
		if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source) FROM watchlist_items WHERE source LIKE 'plex-community:%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		told := slices.ContainsFunc(s.friendStatuses(t.Context()), func(st FriendFeedStatus) bool { return st.ID == "friends" && st.Problem != "" })
		if n != want || told != trouble {
			t.Fatalf("%s: %d lists, trouble %t", what, n, told)
		}
	}
	if err := s.syncCommunityFriends(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	is("two friends", 2, false)
	friends = none
	for range 2 {
		if err := s.syncCommunityFriends(t.Context(), nil, nil); !errors.Is(err, errNoFriends) {
			t.Errorf("no friends: %v", err)
		}
		is("no friends", 2, true)
	}
	friends = one
	if err := s.syncCommunityFriends(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	is("one is left", 1, false)
	friends = none
	if !s.StartFriendsSync(t.Context()) {
		t.Fatal("not started")
	}
	for end := time.Now().Add(20 * time.Second); s.friendsSyncRunning.Load(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still running")
		}
	}
	is("no friends, and somebody asked", 0, false)
}

// A viewer who asks for a sync of a friend's watchlist believes it.
func TestViewerAsksForAnEmptyWatchlist(t *testing.T) {
	s, _, _, _, _, _ := setup(t)
	nodes := `{"id":"tmdb://1","type":"MOVIE"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked, _ := io.ReadAll(r.Body); !strings.Contains(string(asked), "userV2") {
			fmt.Fprint(w, `{"data":{"allFriendsV2":[{"user":{"id":"f","username":"viewer"}}]}}`)
			return
		}
		fmt.Fprintf(w, `{"data":{"userV2":{"watchlist":{"nodes":[%s],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`, nodes)
	}))
	defer server.Close()
	user := &core.User{ID: 1, PlexID: 77, Username: "viewer"}
	s.o.Trakt = nil
	s.o.OwnerToken = func(context.Context) (string, error) { return "owner", nil }
	s.o.User = func(context.Context, int64) (*core.User, error) { return user, nil }
	s.o.Tokens = func(context.Context, int64) (string, error) { return "", core.ErrUnauthorized } // the owner's account reads it
	s.o.Users = func(context.Context) ([]core.User, error) { return []core.User{*user}, nil }
	s.o.Community = &plextv.CommunityClient{URL: server.URL, MinInterval: 1}
	if err := s.SaveSettings(t.Context(), Settings{Enabled: true, Plex: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	count := func() (n int) {
		t.Helper()
		if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM watchlist_items WHERE user_id=1`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// In the background what had nothing can have nothing again, and is a reading.
	for _, c := range []struct {
		nodes string
		want  int
	}{{"", 0}, {"", 0}, {nodes, 1}} {
		nodes = c.nodes
		if err := s.syncCommunityFriends(t.Context(), []core.User{*user}, nil); err != nil || count() != c.want {
			t.Fatalf("%q: %d titles, %v", c.nodes, count(), err)
		}
	}
	nodes = ""
	if err := s.syncCommunityFriends(t.Context(), []core.User{*user}, nil); !errors.Is(err, errEmptyUnsaid) || count() != 1 {
		t.Fatalf("in the background: %d titles, %v", count(), err)
	}
	job, _, err := s.startCommunityJob(t.Context(), user)
	if err != nil {
		t.Fatal(err)
	}
	s.runCommunityJob(job.ID, user)
	if job, err = s.communityJobForUser(t.Context(), job.ID, 1); err != nil || job.State != CommunityJobCompleted || count() != 0 {
		t.Errorf("by hand: %+v, %d titles, %v", job, count(), err)
	}
}

// An item without an identity costs a watchlist nothing but that nothing is taken away
// meanwhile. An empty page at its end is its end, and one before that is a break.
func TestWatchlistWithAGap(t *testing.T) {
	plex := func(total string, items ...string) string {
		return fmt.Sprintf(`{"MediaContainer":{"size":%d%s,"Metadata":[%s]}}`, len(items), total, strings.Join(items, ","))
	}
	community := func(more, cursor string, items ...string) string {
		return fmt.Sprintf(`{"data":{"userV2":{"watchlist":{"nodes":[%s],"pageInfo":{"hasNextPage":%s,"endCursor":"%s"}}}}}`, strings.Join(items, ","), more, cursor)
	}
	const film, item = `{"type":"movie","guid":"plex://movie/5d7768265af944001f1f6976","Guid":[{"id":"tmdb://1"}]}`, `{"id":"tmdb://1","type":"MOVIE"}`
	for _, tc := range []struct {
		name, source     string
		pages            []string
		complete, capped bool
	}{
		{"one of nothing", "plex", []string{plex(`,"totalSize":2`, film, `{"type":"movie"}`)}, false, true},
		{"only that", "plex", []string{plex(`,"totalSize":1`, `{"type":"movie"}`)}, false, false},
		{"nothing before the last page", "plex", []string{plex(`,"totalSize":3`, film), plex(`,"totalSize":3`)}, false, false},
		{"one of nothing", "a friend's", []string{community("false", "", item, `{"id":"","type":"MOVIE"}`)}, false, true},
		{"only that", "a friend's", []string{community("false", "", `{"id":""}`)}, false, false},
		{"nothing on the last page", "a friend's", []string{community("true", "a", item), community("false", "")}, false, true},
		{"nothing before the last page", "a friend's", []string{community("true", "a", item), community("true", "b"), community("false", "", item)}, false, false},
	} {
		t.Run(tc.source+" "+tc.name, func(t *testing.T) {
			s, _, _, _, _, _ := setup(t)
			asked := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, tc.pages[min(asked, len(tc.pages)-1)])
				asked++
			}))
			defer server.Close()
			s.o.PlexBaseURL = server.URL
			s.o.Community = &plextv.CommunityClient{URL: server.URL, MinInterval: 1}
			var got core.WatchlistSnapshot
			var err error
			if tc.source == "plex" {
				got, err = s.plex(t.Context(), "fixture")
			} else {
				got, _, err = s.communitySnapshot(t.Context(), "owner", "f")
			}
			if got.Complete != tc.complete || got.Capped != tc.capped || (err == nil) != (tc.complete || tc.capped) || err == nil && len(got.Titles) != 1 {
				t.Errorf("%+v, %v", got, err)
			}
		})
	}
}

// Whether all of a watchlist came is stored with it, for each way to one, and a sync that
// fails changes nothing of that.
func TestStoredGaps(t *testing.T) {
	plex := func(total int, items ...string) string {
		return fmt.Sprintf(`{"MediaContainer":{"size":%d,"totalSize":%d,"Metadata":[%s]}}`, len(items), total, strings.Join(items, ","))
	}
	community := func(items ...string) string {
		return fmt.Sprintf(`{"data":{"userV2":{"watchlist":{"nodes":[%s],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`, strings.Join(items, ","))
	}
	const film, item = `{"type":"movie","guid":"plex://movie/5d7768265af944001f1f6976","Guid":[{"id":"tmdb://1"}]}`, `{"id":"tmdb://1","type":"MOVIE"}`
	for _, tc := range []struct{ source, whole, gap string }{
		{"plex", plex(1, film), plex(2, film, `{"type":"movie"}`)},
		{"plex-community:77", community(item), community(item, `{"id":"","type":"MOVIE"}`)},
	} {
		t.Run(tc.source, func(t *testing.T) {
			s, _, _, _, _, _ := setup(t)
			friend, body := tc.source != "plex", tc.whole
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if asked, _ := io.ReadAll(r.Body); friend && !strings.Contains(string(asked), "userV2") {
					fmt.Fprint(w, `{"data":{"allFriendsV2":[{"user":{"id":"77","username":"viewer"}}]}}`)
					return
				}
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			user := &core.User{ID: 1, PlexID: 77, Username: "viewer"}
			s.o.PlexBaseURL, s.o.Trakt, s.o.MDBList = server.URL, nil, nil
			s.o.Community = &plextv.CommunityClient{URL: server.URL, MinInterval: 1}
			s.o.Tokens = func(context.Context, int64) (string, error) { return "fixture", nil }
			s.o.Users = func(context.Context) ([]core.User, error) { return []core.User{*user}, nil }
			s.o.OwnerToken = func(context.Context) (string, error) { return "owner", nil }
			s.o.PlexAccount = func(context.Context, int64) (string, bool, error) { return "77", !friend, nil }
			if err := s.SaveSettings(t.Context(), Settings{Enabled: true, Plex: true, CheckHours: 6}); err != nil {
				t.Fatal(err)
			}
			for n, step := range []struct {
				body         string
				gaps, broken bool
			}{{tc.whole, false, false}, {tc.gap, true, false}, {`{`, true, true}, {tc.whole, false, false}} {
				body = step.body
				var err error
				if friend {
					err = s.syncCommunityFriends(t.Context(), []core.User{*user}, nil)
				} else {
					err = s.Sync(t.Context(), user)
				}
				if (err != nil) != step.broken {
					t.Fatalf("%d: %v", n, err)
				}
				got, err := s.ReadStoredList(t.Context(), 1)
				if err != nil || len(got.Sources) != 1 || got.Sources[0].Name != tc.source || got.Sources[0].Mark == "" || got.Sources[0].Gaps != step.gaps {
					t.Errorf("%d: %+v, %v", n, got, err)
				}
			}
		})
	}
}

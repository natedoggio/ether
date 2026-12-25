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

package watchlist

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

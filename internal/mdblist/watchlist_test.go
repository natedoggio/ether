package mdblist

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestWatchlistSourceDecodesMoviesAndShows(t *testing.T) {
	var gotPath, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.URL.Query().Get("apikey")
		_, _ = w.Write([]byte(`{
			"movies": [{"id": 917496, "title": "Beetlejuice Beetlejuice", "release_year": 2024, "imdb_id": "tt2049403"}],
			"shows":  [{"tmdb_id": 1396, "title": "Breaking Bad", "year": 2008, "imdb_id": "tt0903747"}]
		}`))
	}))
	defer srv.Close()

	src := &WatchlistSource{
		Client:   Client{BaseURL: srv.URL, HTTP: srv.Client()},
		OwnerKey: func(context.Context, int64) (string, error) { return "test-mdblist-key", nil },
	}
	got, err := src.Watchlist(context.Background(), 1, 100)
	if err != nil {
		t.Fatalf("Watchlist: %v", err)
	}
	if gotPath != "/watchlist/items" || gotKey != "test-mdblist-key" {
		t.Fatalf("request = (%q, %q), want (/watchlist/items, test-mdblist-key)", gotPath, gotKey)
	}
	if len(got) != 2 {
		t.Fatalf("got %d items, want 2: %+v", len(got), got)
	}
	if got[0].Key != core.MovieKey(917496) || got[0].Type != core.TypeMovie || got[0].IDs.IMDB != "tt2049403" {
		t.Fatalf("movie = %+v", got[0])
	}
	if got[1].Key != core.ShowKey(1396) || got[1].Type != core.TypeShow || got[1].IDs.IMDB != "tt0903747" {
		t.Fatalf("show = %+v", got[1])
	}
}

func TestWatchlistSourceDecodesItemsEnvelopeAndNotConnected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"items": [
				{"tmdb_id": 550, "type": "movie", "title": "Fight Club", "year": 1999, "imdb_id": "tt0137523"},
				{"tmdb_id": 550, "type": "movie", "title": "Duplicate", "year": 1999}
			]
		}`))
	}))
	defer srv.Close()

	unlinked := &WatchlistSource{Client: Client{BaseURL: srv.URL, HTTP: srv.Client()}}
	_, err := unlinked.Watchlist(context.Background(), 1, 50)
	var nc interface{ NotConnected() bool }
	if !errors.As(err, &nc) || !nc.NotConnected() {
		t.Fatalf("unlinked err = %v, want NotConnected()", err)
	}

	src := &WatchlistSource{
		Client:   Client{BaseURL: srv.URL, HTTP: srv.Client()},
		OwnerKey: func(context.Context, int64) (string, error) { return "k", nil },
	}
	got, err := src.Watchlist(context.Background(), 1, 50)
	if err != nil {
		t.Fatalf("Watchlist: %v", err)
	}
	if len(got) != 1 || got[0].Key != core.MovieKey(550) {
		t.Fatalf("got = %+v, want 1 deduplicated movie", got)
	}
}

func TestWatchlistAccount(t *testing.T) {
	key, unread := "", error(nil)
	src := &WatchlistSource{OwnerKey: func(context.Context, int64) (string, error) { return key, unread }}
	read := func() (string, bool) {
		t.Helper()
		account, connected, err := src.WatchlistAccount(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		return account, connected
	}
	if _, connected := read(); connected {
		t.Fatal("connected without a key")
	}
	key = "first-key"
	first, connected := read()
	if again, _ := read(); !connected || again != first || strings.Contains(first, key) {
		t.Fatalf("account %q, connected %v", first, connected)
	}
	key = "second-key"
	if second, _ := read(); second == first {
		t.Fatal("another key has the same account")
	}
	unread = errors.New("unreadable")
	if _, connected, err := src.WatchlistAccount(t.Context(), 1); !errors.Is(err, unread) || connected {
		t.Fatalf("a key that cannot be read: %v, %v", connected, err)
	}
	if _, err := src.WatchlistSnapshot(t.Context(), 1); !errors.Is(err, unread) {
		t.Fatalf("a snapshot without the key: %v", err)
	}
}

// An empty watchlist is one with a total of none.
func TestEmptyWatchlistIsSaid(t *testing.T) {
	for body, unsaid := range map[string]bool{`{"items":[],"total":0}`: false, `{"items":[]}`: true, `[]`: true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		src := &WatchlistSource{Client: Client{BaseURL: srv.URL, HTTP: srv.Client()}, OwnerKey: func(context.Context, int64) (string, error) { return "k", nil }}
		got, err := src.WatchlistSnapshot(context.Background(), 1)
		if err != nil || !got.Complete || got.Unsaid != unsaid {
			t.Errorf("%s: %+v, %v", body, got, err)
		}
		srv.Close()
	}
}

// A watchlist of items that name no title was not read. With some of them it takes no title
// away.
func TestWatchlistItemsOfNothing(t *testing.T) {
	for body, capped := range map[string]bool{`[{}]`: false, `[null]`: false, `{"items":[{"id":0}],"total":1}`: false, `[{},{"title":"A name alone"}]`: true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		src := &WatchlistSource{Client: Client{BaseURL: srv.URL, HTTP: srv.Client()}, OwnerKey: func(context.Context, int64) (string, error) { return "k", nil }}
		if got, err := src.WatchlistSnapshot(t.Context(), 1); (err == nil) != capped || got.Complete || got.Capped != capped || err != nil && !strings.Contains(err.Error(), "none of its entries") {
			t.Errorf("%s: %+v, %v", body, got, err)
		}
		srv.Close()
	}
}

// A watchlist of which not one item can be used is like an empty one that MDBList does not
// call empty. One among others is left out.
func TestWatchlistOfNothingUsable(t *testing.T) {
	const film, usable = `{"title":"A Film","mediatype":"movie","imdb_id":"tt1"}`, `{"title":"Another","mediatype":"movie","tmdb_id":5}`
	for body, unsaid := range map[string]bool{
		`{"items":[` + film + `],"total":1}`: true, `[` + film + `]`: true, `[{"title":"A Film","tmdb_id":5}]`: true, `[` + film + `,` + usable + `]`: false,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		src := &WatchlistSource{Client: Client{BaseURL: srv.URL, HTTP: srv.Client()}, OwnerKey: func(context.Context, int64) (string, error) { return "k", nil }}
		if got, err := src.WatchlistSnapshot(t.Context(), 1); err != nil || !got.Complete || got.Capped || got.Unsaid != unsaid || unsaid != (len(got.Titles) == 0) {
			t.Errorf("%s: %+v, %v", body, got, err)
		}
		srv.Close()
	}
}

// What an entry is told to be, however it is written, and what that makes of a watchlist
// that has nothing else.
func TestWatchlistEntryKinds(t *testing.T) {
	for word, want := range map[string]struct {
		titles int
		unsaid bool
	}{"movie": {1, false}, "MOVIE": {1, false}, " movie ": {1, false}, "tv": {1, false}, "person": {0, false}, " Season ": {0, false}, "": {0, true}, " ": {0, true}} {
		for id, known := range map[string]bool{`"tmdb_id":5`: true, `"imdb_id":"tt1"`: false} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, `[{"title":"A Film","mediatype":%q,%s}]`, word, id)
			}))
			titles, unsaid := want.titles, want.unsaid
			if !known && titles > 0 {
				titles, unsaid = 0, true
			}
			src := &WatchlistSource{Client: Client{BaseURL: srv.URL, HTTP: srv.Client()}, OwnerKey: func(context.Context, int64) (string, error) { return "k", nil }}
			if got, err := src.WatchlistSnapshot(t.Context(), 1); err != nil || !got.Complete || got.Unsaid != unsaid || len(got.Titles) != titles {
				t.Errorf("%q, %s: %+v, %v", word, id, got, err)
			}
			srv.Close()
		}
	}
}

// A page with nothing on it before all have come is a break.
func TestWatchlistPageOfNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "0" {
			_, _ = w.Write([]byte(`{"items":[{"title":"A name alone"}],"total":2}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[],"total":2}`))
	}))
	defer srv.Close()
	src := &WatchlistSource{Client: Client{BaseURL: srv.URL, HTTP: srv.Client()}, OwnerKey: func(context.Context, int64) (string, error) { return "k", nil }}
	if got, err := src.WatchlistSnapshot(t.Context(), 1); err == nil || got.Complete || got.Capped {
		t.Errorf("%+v, %v", got, err)
	}
}

package trakt

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// watchlistServer pages a watchlist the way Trakt does, 100 entries at a time,
// and counts the page reads. A failPage answers HTTP 502.
func watchlistServer(t *testing.T, items []watchlistItem, failPage int) (*Client, *int) {
	t.Helper()
	const perPage = 100
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sync/watchlist" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reads++
		page := 1
		if raw := r.URL.Query().Get("page"); raw != "" {
			page, _ = strconv.Atoi(raw)
		}
		if page == failPage {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		start := min((page-1)*perPage, len(items))
		w.Header().Set("X-Pagination-Page", strconv.Itoa(page))
		w.Header().Set("X-Pagination-Limit", strconv.Itoa(perPage))
		w.Header().Set("X-Pagination-Page-Count", strconv.Itoa((len(items)+perPage-1)/perPage))
		w.Header().Set("X-Pagination-Item-Count", strconv.Itoa(len(items)))
		_ = json.NewEncoder(w).Encode(items[start:min(start+perPage, len(items))])
	}))
	t.Cleanup(srv.Close)
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := New(Options{
		Config: config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
		DB:     db, BaseURL: srv.URL, HTTPClient: srv.Client(), MaxRetryAfter: time.Second, MinPostInterval: -1,
	})
	connect(t, c, 1)
	return c, &reads
}

func watchlistFilms(n int) []watchlistItem {
	items := make([]watchlistItem, n)
	for i := range items {
		id := int64(i + 1)
		items[i] = watchlistItem{Type: "movie", Movie: &traktTitle{Title: "Film", IDs: traktIDs{Trakt: id, TMDB: id}}}
	}
	return items
}

func TestWatchlistReadsAsManyPagesAsItsLimitNeeds(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		listed, limit, want, reads int
	}{
		{"limit within the first page", 250, 20, 20, 1},
		{"limit equal to a page", 250, 100, 100, 1},
		{"limit in the second page", 250, 150, 150, 2},
		{"list shorter than the limit", 114, 200, 114, 2},
		{"empty list", 0, 200, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, reads := watchlistServer(t, watchlistFilms(tc.listed), 0)
			got, err := c.Watchlist(context.Background(), 1, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want || *reads != tc.reads {
				t.Fatalf("%d titles in %d reads, want %d in %d", len(got), *reads, tc.want, tc.reads)
			}
			for i, title := range got {
				if title.IDs.TMDB != int64(i+1) {
					t.Fatalf("title %d is TMDB %d: Trakt's order was not kept", i, title.IDs.TMDB)
				}
			}
		})
	}
}

// Trakt also lists seasons and episodes, which Ether leaves out. They must not
// count towards the limit.
func TestWatchlistReadsPastEntriesItLeavesOut(t *testing.T) {
	items := watchlistFilms(150)
	for i := range 95 {
		items[i] = watchlistItem{Type: "season"}
	}
	c, reads := watchlistServer(t, items, 0)
	got, err := c.Watchlist(context.Background(), 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 20 || got[0].IDs.TMDB != 96 || got[19].IDs.TMDB != 115 || *reads != 2 {
		t.Fatalf("%d titles in %d reads: %+v", len(got), *reads, got)
	}
}

// A failed later page is an error, not a shorter watchlist.
func TestWatchlistFailsWhenALaterPageFails(t *testing.T) {
	c, _ := watchlistServer(t, watchlistFilms(114), 2)
	if got, err := c.Watchlist(context.Background(), 1, 200); err == nil {
		t.Fatalf("read %d titles without an error", len(got))
	}
}

// An empty watchlist is one that Trakt counts no items in.
func TestEmptyWatchlistIsSaid(t *testing.T) {
	for count, unsaid := range map[string]bool{"0": false, "": true} {
		c, _ := watchlistServer(t, watchlistFilms(0), 0)
		headers := c.http.Transport
		if headers == nil {
			headers = http.DefaultTransport
		}
		c.http.Transport = countedTransport{headers, count}
		got, err := c.WatchlistSnapshot(context.Background(), 1)
		if err != nil || !got.Complete || got.Unsaid != unsaid {
			t.Errorf("count %q: %+v, %v", count, got, err)
		}
	}
}

// A watchlist of entries that name no title was not read. With some of them it takes no
// title away.
func TestWatchlistEntriesOfNothing(t *testing.T) {
	c, _ := watchlistServer(t, []watchlistItem{{}}, 0)
	if got, err := c.WatchlistSnapshot(t.Context(), 1); err == nil || got.Complete || got.Capped || !strings.Contains(err.Error(), "none of its entries") {
		t.Errorf("one of nothing: %+v, %v", got, err)
	}
	c, _ = watchlistServer(t, append(watchlistFilms(0), watchlistItem{Type: "movie"}, watchlistItem{Type: "person"}), 0)
	if got, err := c.WatchlistSnapshot(t.Context(), 1); err != nil || got.Complete || !got.Capped {
		t.Errorf("one of nothing among others: %+v, %v", got, err)
	}
}

// A watchlist of films and shows of which not one can be used is like an empty one that
// Trakt does not call empty. One among others is left out, and what is no film or show was
// never on it.
func TestWatchlistOfNothingUsable(t *testing.T) {
	film := func(title string, ids traktIDs) watchlistItem {
		return watchlistItem{Type: "movie", Movie: &traktTitle{Title: title, IDs: ids}}
	}
	show := watchlistItem{Type: "show", Show: &traktTitle{Title: "A Show", IDs: traktIDs{Trakt: 8, TVDB: 9}}}
	person, season := watchlistItem{Type: "person"}, watchlistItem{Type: "season"}
	for name, tc := range map[string]struct {
		items  []watchlistItem
		titles int
		unsaid bool
	}{
		"without an id":           {[]watchlistItem{film("A Film", traktIDs{Trakt: 7}), show}, 0, true},
		"a name alone":            {[]watchlistItem{film("A Film", traktIDs{})}, 0, true},
		"and a person":            {[]watchlistItem{show, person}, 0, true},
		"one of them can be used": {append(watchlistFilms(1), film("A Film", traktIDs{Trakt: 7})), 1, false},
		"no film or show":         {[]watchlistItem{person, season}, 0, false},
	} {
		c, _ := watchlistServer(t, tc.items, 0)
		got, err := c.WatchlistSnapshot(t.Context(), 1)
		if err != nil || !got.Complete || got.Capped || got.Unsaid != tc.unsaid || len(got.Titles) != tc.titles {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// What an entry is told to be, however it is written, and what that makes of a watchlist
// that has nothing else.
func TestWatchlistEntryKinds(t *testing.T) {
	for word, want := range map[string]struct {
		titles int
		unsaid bool
	}{"movie": {1, false}, "MOVIE": {1, false}, " movie ": {1, false}, "movies": {1, false}, "person": {0, false}, " Season ": {0, false}, "": {0, true}, " ": {0, true}} {
		c, _ := watchlistServer(t, []watchlistItem{{Type: word, Movie: &traktTitle{Title: "A Film", IDs: traktIDs{TMDB: 5}}}}, 0)
		got, err := c.WatchlistSnapshot(t.Context(), 1)
		if err != nil || !got.Complete || got.Unsaid != want.unsaid || len(got.Titles) != want.titles {
			t.Errorf("%q: %+v, %v", word, got, err)
		}
		if !strings.Contains(strings.ToLower(word), "movie") {
			continue
		}
		c, _ = watchlistServer(t, []watchlistItem{{Type: word, Movie: &traktTitle{Title: "A Film", IDs: traktIDs{Trakt: 7}}}}, 0)
		if got, err := c.WatchlistSnapshot(t.Context(), 1); err != nil || !got.Unsaid || len(got.Titles) != 0 {
			t.Errorf("%q without an id: %+v, %v", word, got, err)
		}
	}
}

// countedTransport has the answers say this count.
type countedTransport struct {
	next  http.RoundTripper
	count string
}

func (c countedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(r)
	if err == nil {
		resp.Header.Del("X-Pagination-Item-Count")
		if c.count != "" {
			resp.Header.Set("X-Pagination-Item-Count", c.count)
		}
	}
	return resp, err
}

// hollowPage has one page come with nothing on it.
type hollowPage struct {
	next http.RoundTripper
	page string
}

func (h hollowPage) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := h.next.RoundTrip(r)
	if err == nil && r.URL.Query().Get("page") == h.page {
		_ = resp.Body.Close()
		resp.Body, resp.ContentLength = io.NopCloser(strings.NewReader("[]")), 2
	}
	return resp, err
}

// A page with nothing on it before the last one is a break.
func TestWatchlistPageOfNothing(t *testing.T) {
	c, _ := watchlistServer(t, watchlistFilms(250), 0)
	c.http.Transport = hollowPage{http.DefaultTransport, "2"}
	if got, err := c.WatchlistSnapshot(t.Context(), 1); err == nil || got.Complete || got.Capped {
		t.Errorf("%d entries, complete %t, %v", got.Observed, got.Complete, err)
	}
}

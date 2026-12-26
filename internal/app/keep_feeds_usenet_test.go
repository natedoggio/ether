package app

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// feedNews is an indexer for NZBs whose searches find nothing, and whose feed lists its posts
// once it is open.
type feedNews struct {
	*httptest.Server
	posts                      []feedPost
	open                       atomic.Bool
	found                      atomic.Int32 // how many of the first posts a search finds, and the feed lists the others
	searches, reads, downloads atomic.Int32
}

type feedPost struct {
	name     string
	category int
	nzb      []byte
}

func newFeedNews(t *testing.T, posts ...feedPost) *feedNews {
	n := &feedNews{posts: posts}
	n.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		named := q.Get("q") != ""
		for _, id := range []string{"imdbid", "tmdbid", "tvdbid", "tvmazeid", "rid"} {
			named = named || q.Get(id) != ""
		}
		switch {
		case q.Get("t") == "caps":
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,season,ep"/></searching><categories><category id="2000" name="Movies"/><category id="5000" name="TV"/></categories></caps>`)
		case r.URL.Path == "/nzb" || q.Get("t") == "get":
			n.downloads.Add(1)
			var i int
			_, _ = fmt.Sscanf(q.Get("id"), "g%d", &i)
			_, _ = w.Write(n.posts[i].nzb)
		default:
			fmt.Fprint(w, `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>`)
			if named {
				n.searches.Add(1)
			} else {
				n.reads.Add(1)
			}
			listed := n.open.Load() && (q.Get("offset") == "" || q.Get("offset") == "0")
			for i, p := range n.posts {
				if found := i < int(n.found.Load()); named != found || !named && !listed {
					continue
				}
				link := fmt.Sprintf("%s/nzb?id=g%d", n.URL, i)
				fmt.Fprintf(w, `<item><title>%s</title><guid>g%d</guid><link>%s</link><pubDate>%s</pubDate><enclosure url="%s" length="8000000000" type="application/x-nzb"/><newznab:attr name="category" value="%d"/></item>`,
					p.name, i, link, time.Now().Add(-time.Hour).Format(time.RFC1123Z), link, p.category)
			}
			fmt.Fprint(w, `</channel></rss>`)
		}
	}))
	t.Cleanup(n.Close)
	return n
}

// feedHome is a home with Usenet alone that keeps films and episodes by themselves, whose
// feed is about to list posts. No search has found anything of them, or what is told (found).
type feedHome struct {
	*App
	t        *testing.T
	news     *feedNews
	keeps    []keep.Keep
	searches int32 // until now
}

func newFeedHome(t *testing.T, srv *nntptest.Server, found int, titles []core.Title, posts ...feedPost) *feedHome {
	t.Helper()
	ctx := t.Context()
	h := &feedHome{App: usenetApp(t, srv.Provider("p", 4)), t: t, news: newFeedNews(t, posts...)}
	h.news.found.Store(int32(found))
	if err := h.cfg.Update(func(c *config.Config) error {
		c.Availability.Monitor = true
		c.Indexers = []config.Indexer{{ID: "news", Name: "News", URL: h.news.URL, APIKey: "test-key", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.applyConfig(*h.cfg.Get())
	for _, title := range titles {
		if title.Type == core.TypeEpisode {
			show := core.Title{Key: core.ShowKey(title.ShowIDs.TMDB), Type: core.TypeShow, Title: title.ShowTitle, Year: title.Released.Year(), IDs: title.ShowIDs, Released: title.Released}
			if err := h.catalog.UpsertTitle(ctx, show, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		k, err := h.keptService().Keep(ctx, keep.Principal{Owner: true, ID: 1}, title.Key)
		if err != nil {
			t.Fatal(err)
		}
		h.keeps = append(h.keeps, k)
	}
	run, stop := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() { defer close(ended); h.keepRunner.Run(run) }()
	t.Cleanup(func() { stop(); <-ended })
	if found > 0 {
		h.until("a search finds them", h.has)
		h.searches = h.news.searches.Load()
		return h
	}
	h.until("they are searched for and wait", func(k keep.Keep) bool {
		jobs, err := h.keepRunner.Store.Jobs(ctx, k.ID)
		return err == nil && len(jobs) == 1 && jobs[0].Status == keep.JobParked && jobs[0].Outcome == keep.JobNoRelease
	})
	if h.searches = h.news.searches.Load(); h.searches == 0 || h.news.downloads.Load() != 0 {
		t.Fatalf("%d searches, %d downloads", h.searches, h.news.downloads.Load())
	}
	return h
}

// until waits for that of every keep.
func (h *feedHome) until(what string, ok func(keep.Keep) bool) {
	h.t.Helper()
	for limit := time.Now().Add(40 * time.Second); slices.ContainsFunc(h.keeps, func(k keep.Keep) bool { return !ok(k) }); time.Sleep(50 * time.Millisecond) {
		if time.Now().Before(limit) {
			continue
		}
		for _, k := range h.keeps {
			jobs, _ := h.keepRunner.Store.Jobs(h.t.Context(), k.ID)
			h.t.Logf("%v: %+v", k.TitleKey, jobs)
		}
		h.t.Fatalf("%s: %d searches, %d reads of the feed, %d downloads", what, h.news.searches.Load(), h.news.reads.Load(), h.news.downloads.Load())
	}
}

// lists has the feed list its posts, and read.
func (h *feedHome) lists() {
	h.t.Helper()
	h.news.open.Store(true)
	if err := h.availability.Cycle(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *feedHome) has(k keep.Keep) bool {
	bs, err := h.keepRunner.Store.Bindings(h.t.Context(), k.ID)
	return err == nil && len(bs) == 1 && bs[0].HoldID != 0
}

var feedTitles = []core.Title{
	{Key: core.MovieKey(603), Type: core.TypeMovie, Title: "The Signal", Year: 1999, IDs: core.IDs{TMDB: 603}, Released: time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC)},
	{Key: core.EpisodeKey(1396, 1, 1), Type: core.TypeEpisode, ShowTitle: "Boundary Bay", Title: "Harbour", Season: 1, Episode: 1, ShowIDs: core.IDs{TMDB: 1396}, Released: time.Date(2009, 3, 8, 0, 0, 0, 0, time.UTC)},
}

func feedPosting(t *testing.T, srv *nntptest.Server, name string, size int, at time.Time) []byte {
	t.Helper()
	posting, err := srv.Post(map[string][]byte{name + ".mkv": append([]byte{0x1a, 0x45, 0xdf, 0xa3}, make([]byte, size)...)}, 5000, nntptest.PostOptions{Date: at})
	if err != nil {
		t.Fatal(err)
	}
	return posting.NZB
}

// The whole way on this server's own wiring, in a home with Usenet alone: a film and an episode
// that are kept by themselves, and that no search has found, are had once a feed lists their
// posts. Nobody searches for that, and each is downloaded once.
func TestFeedsGetKeptTitlesFromUsenet(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	posts := []feedPost{{name: "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", category: 2040}, {name: "Boundary.Bay.S01E01.1080p.WEB-DL.DDP5.1.H.264-GRP", category: 5040}}
	for i := range posts {
		posts[i].nzb = feedPosting(t, srv, posts[i].name, 200_000+i, time.Time{})
	}
	h := newFeedHome(t, srv, 0, feedTitles, posts...)
	h.lists()
	h.until("they are had", h.has)
	if h.news.searches.Load() != h.searches || h.news.downloads.Load() != 2 {
		t.Errorf("%d searches more, %d downloads", h.news.searches.Load()-h.searches, h.news.downloads.Load())
	}
}

// Titles that have their copy, which a search found, get the better one that a feed lists: nobody
// searches for it, and each NZB is downloaded once.
func TestFeedsGetBetterCopiesFromUsenet(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	var posts []feedPost
	for i, height := range []int{720, 1080} {
		for n, p := range []feedPost{{name: "The.Signal.1999.%dp.WEB-DL.DDP5.1.H.264-GRP", category: 2040}, {name: "Boundary.Bay.S01E01.%dp.WEB-DL.DDP5.1.H.264-GRP", category: 5040}} {
			p.name = fmt.Sprintf(p.name, height)
			p.nzb = feedPosting(t, srv, p.name, 200_000+10*i+n, time.Time{})
			posts = append(posts, p)
		}
	}
	h := newFeedHome(t, srv, 2, feedTitles, posts...)
	in := func(height string) func(keep.Keep) bool {
		return func(k keep.Keep) bool {
			c, err := h.keepRunner.Store.BoundCopy(t.Context(), k.ID, k.TitleKey)
			return err == nil && strings.Contains(c.Hold.Name, height)
		}
	}
	if slices.ContainsFunc(h.keeps, func(k keep.Keep) bool { return !in("720p")(k) }) {
		t.Fatal("not what the search found")
	}
	h.lists()
	h.until("they are better", in("1080p"))
	if h.news.searches.Load() != h.searches || h.news.downloads.Load() != 4 {
		t.Errorf("%d searches more, %d downloads", h.news.searches.Load()-h.searches, h.news.downloads.Load())
	}
}

// Of two posts of a film the better one is new and not whole, by the real reader. The other one
// is taken at once. What its NZB leaves out never comes; what only the provider lacks still can,
// and the release is held for that.
func TestNewPostIsNotWhole(t *testing.T) {
	better, lesser := feedPost{name: "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", category: 2040}, feedPost{name: "The.Signal.1999.720p.WEB-DL.DDP5.1.H.264-GRP", category: 2040}
	for name, omitted := range map[string]string{"the provider has nothing of it": "", "the NZB leaves out a part": "20", "and its first one": "1"} {
		t.Run(name, func(t *testing.T) {
			srv := nntptest.Start(t, nntptest.Options{})
			better, lesser := better, lesser
			better.nzb, lesser.nzb = feedPosting(t, srv, better.name, 300_000, time.Now()), feedPosting(t, srv, lesser.name, 200_000, time.Now())
			if omitted != "" {
				part := regexp.MustCompile(`<segment [^>]*number="` + omitted + `">[^<]*</segment>`)
				better.nzb = part.ReplaceAll(better.nzb, nil)
			} else {
				text := string(better.nzb)
				srv.SetFault(func(_, id string) nntptest.Fault {
					if id = strings.Trim(id, "<>"); id != "" && strings.Contains(text, html.EscapeString(id)) {
						return nntptest.Fault{Code: 430, Text: "no such article"}
					}
					return nntptest.Fault{}
				})
			}
			h := newFeedHome(t, srv, 0, feedTitles[:1], better, lesser)
			h.lists()
			var job keep.Job
			h.until("the better one was tried", func(k keep.Keep) bool {
				jobs, err := h.keepRunner.Store.Jobs(t.Context(), k.ID)
				if err != nil || len(jobs) != 1 {
					return false
				}
				job = jobs[0]
				return len(job.Attempts) != 0
			})
			want := keep.NZBIncomplete
			if omitted == "" {
				want = "held"
			}
			if h.until("the other one is had", h.has); job.Attempts[0].Outcome != want || h.news.downloads.Load() != 2 {
				t.Errorf("%d downloads, %+v", h.news.downloads.Load(), job)
			}
		})
	}
}

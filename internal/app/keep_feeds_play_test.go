package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// oneTorrent is a Real-Debrid account that takes one torrent of one file: it waits
// for its files to be selected, and is there then.
type oneTorrent struct {
	mu        sync.Mutex
	name      string
	hash      string
	selected  bool
	asked     []string // what changes the account
	surprises []string
}

func (a *oneTorrent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	_ = r.ParseForm()
	status, chosen, links := "waiting_files_selection", 0, ""
	if a.selected {
		status, chosen, links = "downloaded", 1, `"https://rd.example/file"`
	}
	switch path := r.URL.Path; {
	case path == "/user":
		fmt.Fprint(w, `{"username":"owner","type":"premium"}`)
	case path == "/torrents":
		rows := ""
		if a.hash != "" {
			rows = fmt.Sprintf(`{"id":"one","hash":"%s","status":"%s","bytes":6000000000,"progress":100}`, a.hash, status)
		}
		w.Header().Set("X-Total-Count", fmt.Sprint(min(1, len(rows))))
		fmt.Fprint(w, "["+rows+"]")
	case path == "/torrents/addMagnet":
		_, hash, _ := strings.Cut(r.Form.Get("magnet"), "btih:")
		a.hash, a.asked = strings.ToLower(hash[:40]), append(a.asked, "add")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"one"}`)
	case path == "/torrents/selectFiles/one":
		a.selected, a.asked = true, append(a.asked, "select")
		w.WriteHeader(http.StatusNoContent)
	case path == "/torrents/info/one" && a.hash != "":
		fmt.Fprintf(w, `{"id":"one","hash":"%s","status":"%s","bytes":6000000000,"progress":100,"files":[{"id":1,"path":"/%s.mkv","bytes":6000000000,"selected":%d}],"links":[%s]}`, a.hash, status, a.name, chosen, links)
	case path == "/unrestrict/link":
		fmt.Fprintf(w, `{"download":"http://%s/file","filesize":6000000000}`, r.Host)
	case path == "/file": // a header, and nothing after it
		const size = 6000000000
		var from, to int64
		if n, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); n < 2 {
			to = size - 1
		}
		body := make([]byte, max(0, min(to, size-1, from+1<<20-1)-from+1))
		if from == 0 {
			copy(body, []byte{0x1a, 0x45, 0xdf, 0xa3})
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, from+int64(len(body))-1, int64(size)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body)
	default:
		a.surprises = append(a.surprises, r.Method+" "+path)
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"unknown_ressource","error_code":7}`)
	}
}

// The whole way on this server's own wiring, ten days before a film's home release:
// a feed lists it, the account gets it and its files are selected, it is bound, and
// it plays, though it is below what the profile looks for and Play looks further. No
// indexer is asked for the film before that.
func TestFedFilmBeforeHomeReleasePlays(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	cinema := now.AddDate(0, 0, -60)
	account := &oneTorrent{name: fmt.Sprintf("Glass.Harbour.%d.1080p.WEB-DL.DDP5.1.H.264-GRP", cinema.Year())}
	provider := httptest.NewServer(account)
	t.Cleanup(provider.Close)
	var mu sync.Mutex
	var searches []string
	hash := "77aa" + strings.Repeat("0c", 18) // no other test's: what is private is known to the whole process
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch q := r.URL.Query(); {
		case q.Get("t") == "caps":
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q"/></searching><categories><category id="2000" name="Movies"/></categories></caps>`)
		case q.Get("q") != "" || q.Get("t") != "search":
			mu.Lock()
			searches = append(searches, r.URL.RawQuery)
			mu.Unlock()
			fmt.Fprint(w, `<rss xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel></channel></rss>`)
		default:
			fmt.Fprintf(w, `<rss xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel><item><title>%s</title><guid>g1</guid><link>magnet:?xt=urn:btih:%s</link>
<pubDate>%s</pubDate><size>6000000000</size><enclosure url="magnet:?xt=urn:btih:%s" length="6000000000" type="application/x-bittorrent"/>
<torznab:attr name="category" value="2040"/><torznab:attr name="infohash" value="%s"/><torznab:attr name="seeders" value="50"/></item></channel></rss>`, account.name, hash, now.Add(-time.Hour).Format(time.RFC1123Z), hash, hash)
		}
	}))
	t.Cleanup(indexer.Close)

	// A server that is started for the first time gives the feeds new generations
	// behind the start, and drops a page that is read meanwhile. This one has done so.
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(availability.MigrateFeedPolicy(ctx, db, config.Defaults(dir), nil), db.Close()); err != nil {
		t.Fatal(err)
	}
	a, err := New(ctx, Options{DataDir: dir, plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}, debridProviderOptions: debrid.ProviderOptions{BaseURL: provider.URL, HTTPClient: provider.Client(), PollInterval: time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Keep.Enabled, c.Debrid.CachedOnly = true, false
		c.Debrid.Providers = []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "test-key-123", Enabled: true}}
		c.Indexers = []config.Indexer{{ID: "feed", Name: "Feed", Protocol: "torrent", URL: indexer.URL, APIKey: "test-key", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.debrid.UpdateConfig(a.cfg.Get().Debrid)
	a.indexers.ApplyConfig(*a.cfg.Get())
	title := core.Title{Key: core.MovieKey(77), Type: core.TypeMovie, Title: "Glass Harbour", Year: cinema.Year(), IDs: core.IDs{TMDB: 77}, Released: cinema, Runtime: 110 * time.Minute}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	home := now.AddDate(0, 0, 10).Unix()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO catalog_home_release(key,checked,earliest_ts,theatrical) VALUES(?,1,?,1) ON CONFLICT(key) DO UPDATE SET checked=1,earliest_ts=excluded.earliest_ts,theatrical=1`, []any{int64(title.Key), home}},
		{`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',3,?)`, []any{int64(title.Key), cinema.Unix()}},
		{`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',4,?)`, []any{int64(title.Key), home}},
	} {
		if _, err := a.db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}

	kept, owner := a.keptService(), keep.Principal{Owner: true, ID: 1}
	if _, err := kept.Keep(ctx, owner, title.Key); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	var loops sync.WaitGroup
	loops.Go(func() { a.keepRunner.Run(run) })
	loops.Go(func() { a.keptRecord()(run) })
	defer func() { stop(); loops.Wait() }()
	until := func(what string, ok func(keep.TitleRow) bool) {
		t.Helper()
		var row keep.TitleRow
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			page, err := kept.List(ctx, owner, 0, 1, keep.Evidence{Configured: kept.Configured()})
			if err != nil || len(page.Keeps) != 1 {
				t.Fatal(page, err)
			}
			if row = page.Keeps[0].Rows[0]; ok(row) {
				return
			}
		}
		account.mu.Lock()
		defer account.mu.Unlock()
		t.Fatalf("%s: %+v, job %+v, asked %v, surprised by %v", what, row.State, row.Active, account.asked, account.surprises)
	}
	until("it waits for its home release", func(r keep.TitleRow) bool {
		return r.Active != nil && r.Active.Status == keep.JobParked && r.Active.Outcome == keep.JobUnreleased
	})
	if err := a.availability.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	until("Ready", func(r keep.TitleRow) bool { return r.State.Kind == keep.Ready })
	mu.Lock()
	if len(searches) != 0 {
		t.Errorf("the indexer was asked for %v", searches)
	}
	mu.Unlock()

	stored, err := a.catalog.Get(ctx, title.Key)
	if err != nil {
		t.Fatal(err)
	}
	var res *core.Resolution
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if len(a.keepMirror.LookupAll(title.Key, nil)) > 0 {
			break
		}
	}
	if res, err = a.resolver.Resolve(core.WithExplicitPlay(ctx), core.ResolveRequest{Title: stored, Client: core.ClientCaps{Product: "Plex Web", MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac", "eac3"}, Containers: []string{"mkv", "mp4"}}}); err != nil {
		var why []string
		for _, c := range a.resolver.Traces()[0].Candidates {
			why = append(why, c.ReleaseID+": "+c.Reason)
		}
		t.Fatalf("it does not play: %v, %q, kept stage %v", err, why, a.resolver.KeptPlayStatus())
	}
	payload, err := debrid.DecodePayload(res.NZB)
	if err != nil || payload.InfoHash != hash || payload.TorrentID != "one" {
		t.Errorf("it plays %+v, %v", payload, err)
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	if !slices.Equal(account.asked, []string{"add", "select"}) {
		t.Errorf("the account was asked for %v", account.asked)
	}
}

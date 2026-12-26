package app

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The whole way on this server's own wiring: what a Radarr has from Usenet comes over from what
// Ether has stored, by its own record of the download or by the server's of the grab, without
// an indexer hearing of it, and every article is asked for before it is Ready. What is not
// stored is left out. The GUID, which holds a key, is written down nowhere, nor is another address
// of the server's history.
func TestArrImportFromUsenet(t *testing.T) {
	ctx := t.Context()
	srv := nntptest.Start(t, nntptest.Options{})
	post := func(name string) (nntptest.Posting, int) {
		t.Helper()
		film := append([]byte{0x1a, 0x45, 0xdf, 0xa3}, make([]byte, 100_000)...)
		for i := 4; i < len(film); i++ {
			film[i] = byte(rand.Uint32())
		}
		posting, err := srv.Post(map[string][]byte{name + ".mkv": film}, 5000, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return *posting, len(film)
	}
	const sent, grabbed = "The.Signal.1999.1080p.WEB-DL.H.264-GRP", "The.Harbor.1999.1080p.WEB-DL.H.264-GRP"
	one, _ := post(sent)
	two, size := post(grabbed)

	var searches atomic.Int32
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") == "caps" {
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q"/></searching></caps>`)
			return
		}
		searches.Add(1)
		fmt.Fprint(w, `<rss><channel></channel></rss>`)
	}))
	t.Cleanup(indexer.Close)
	guid := indexer.URL + "/details/g1?apikey=topsecretkey"
	var job atomic.Pointer[arrdownload.Job]
	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		film := func(id, tmdb int, name, path string, size int) string {
			return fmt.Sprintf(`{"id":%d,"title":%q,"year":1999,"tmdbId":%d,"monitored":true,"qualityProfileId":4,"path":"/films/%d","hasFile":true,"movieFileId":%d,"movieFile":{"id":%d,"path":"/films/%d/%s","relativePath":%q,"size":%d}}`, id, name, tmdb, id, id, id, id, path, path, size)
		}
		event := func(id int, kind, download, data string) string {
			return fmt.Sprintf(`{"id":%d,"movieId":%d,"eventType":%q,"date":"2026-01-02T10:00:00Z","downloadId":%q,"sourceTitle":%q,"data":{%s}}`, id, id, kind, download, []string{sent, grabbed, "The.Orchard.1999.1080p.WEB-DL.H.264-GRP", "The.Meadow.1999.1080p.WEB-DL.H.264-GRP"}[id-1], data)
		}
		var rows []string
		switch q := r.URL.Query(); {
		case r.Method != http.MethodGet || job.Load() == nil:
			http.NotFound(w, r)
			return
		case r.URL.Path == "/api/v3/movie":
			fmt.Fprintf(w, `[%s,%s,%s,%s]`, film(4, 606, "The Meadow", "d.mkv", 9), film(1, 603, "The Signal", "a.strm", 90), film(2, 604, "The Harbor", "b.mkv", size), film(3, 605, "The Orchard", "c.mkv", 9))
			return
		case r.URL.Path == "/api/v3/qualityprofile":
			fmt.Fprint(w, `[{"id":4,"name":"HD"}]`)
			return
		case r.URL.Path == "/api/v3/history" && q.Get("eventType") == "3":
			at := job.Load()
			rows = []string{event(1, "downloadFolderImported", at.ID, fmt.Sprintf(`"fileId":"1","size":"90","droppedPath":"%s/%s.mkv.strm"`, at.Path, sent)),
				event(2, "downloadFolderImported", "SABnzbd_nzo_other", fmt.Sprintf(`"fileId":"2","size":"%d","droppedPath":"/sab/x/b.mkv"`, size)),
				event(3, "downloadFolderImported", "SABnzbd_nzo_third", `"fileId":"3","size":"9","droppedPath":"https://news.example/c.mkv?apikey=topsecretkey"`),
				event(4, "downloadFolderImported", "x:dbid_4", `"fileId":"4","size":"9","droppedPath":"/station/d.mkv","downloadClient":"Download Station"`)}
		case r.URL.Path == "/api/v3/history" && q.Get("eventType") == "1":
			rows = []string{event(2, "grabbed", "SABnzbd_nzo_other", fmt.Sprintf(`"guid":%q`, guid)), event(3, "grabbed", "SABnzbd_nzo_third", `"guid":"unknown"`), event(4, "grabbed", "x:dbid_4", `"guid":"unknown","protocol":"2"`)}
		default:
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"page":1,"pageSize":1000,"totalRecords":%d,"records":[%s]}`, len(rows), strings.Join(rows, ","))
	}))
	t.Cleanup(radarr.Close)

	a := setupTestAppOwnerWith(t, Options{})
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Keep.Enabled = true
		c.Usenet.Providers = []config.UsenetProvider{srv.Provider("p", 4)}
		c.Indexers = []config.Indexer{{ID: "news", Name: "News", URL: indexer.URL, APIKey: "test-key", Enabled: true}}
		c.ArrIntegrations = []config.ArrIntegration{{ID: "films", Kind: "radarr", URL: radarr.URL, APIKey: "key", Mode: "full",
			DownloadClient: config.ArrDownloadClient{EtherURL: "http://127.0.0.1:1", CompletedPath: filepath.Join(t.TempDir(), "completed")}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.applyConfig(*a.cfg.Get())
	for n, name := range []string{"The Signal", "The Harbor", "The Orchard", "The Meadow"} {
		if err := a.catalog.UpsertTitle(ctx, core.Title{Key: core.MovieKey(int64(603 + n)), Type: core.TypeMovie, Title: name, Year: 1999, IDs: core.IDs{TMDB: int64(603 + n)}, Released: time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC)}, true); err != nil {
			t.Fatal(err)
		}
	}

	// The first came by Ether's own download client, which the server has emptied since.
	if _, err := a.arrDownloads.Secret(ctx, "films"); err != nil {
		t.Fatal(err)
	}
	conn, ok := a.arrDownloads.Connection(ctx, "films")
	if !ok {
		t.Fatal("no download connection")
	}
	added, err := a.arrDownloads.Add(ctx, conn, arrdownload.Grab{Protocol: core.ProtocolUsenet, Name: sent + ".nzb", Data: one.NZB})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.arrDownloads.Delete(ctx, conn, core.ProtocolUsenet, []string{added.ID}, true); err != nil {
		t.Fatal(err)
	}
	job.Store(&added)
	// The second by another one, from an indexer that Ether has the NZB of too.
	id := sha1.Sum([]byte("news|" + guid))
	if _, err := a.vault.Put(ctx, vault.PutRequest{NZB: two.NZB, Release: core.Release{ID: hex.EncodeToString(id[:]), IndexerID: "news", Name: grabbed}}); err != nil {
		t.Fatal(err)
	}

	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); a.keepRunner.Run(run) }()
	defer func() { stop(); <-done }()
	ask := func(method, path, body string) (got arrImportDTO) {
		t.Helper()
		w := doAdminAPI(t, a, method, "/api/arr-integrations/films/keep"+path, body)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return got
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(time.Minute); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %+v", what, ask("GET", "", ""))
			}
		}
	}
	ask("POST", "", "")
	until("read", func() bool { return ask("GET", "", "").State == "ready" })
	for item := 1; item <= 4; item++ {
		var detail string
		if err := a.db.QueryRowContext(ctx, `SELECT detail FROM keep_imports WHERE item=?`, item).Scan(&detail); err != nil || strings.Contains(detail, "topsecretkey") || strings.Contains(detail, "://") {
			t.Fatalf("the row of %d says %s, %v", item, detail, err)
		}
		// The fourth is a torrent of a client that gives those ids of its own too.
		if other := strings.Contains(detail, `"other":true`); other != (item < 4) {
			t.Errorf("the row of %d says %s", item, detail)
		}
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE item=4`); err != nil { // it would be searched for
		t.Fatal(err)
	}
	ask("POST", "/confirm", `{}`)
	until("done", func() bool { return ask("GET", "", "").State == "none" })
	kept, owner := a.keptService(), keep.Principal{Owner: true, ID: 1}
	until("Ready", func() bool {
		page, err := kept.List(ctx, owner, 0, 10, keep.Evidence{Configured: kept.Configured()})
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]bool{}
		for _, k := range page.Keeps {
			for _, r := range k.Rows {
				if r.State.Kind == keep.Ready {
					files[r.FilePath] = true
				}
			}
		}
		if len(page.Keeps) != 2 {
			t.Fatalf("%d are kept", len(page.Keeps))
		}
		return files[sent+".mkv"] && files[grabbed+".mkv"]
	})
	if n := searches.Load(); n != 0 {
		t.Errorf("%d searches", n)
	}
	if stat, want := int(srv.Stats().Commands["STAT"]), len(one.Files[0].Segments)+len(two.Files[0].Segments); stat < want {
		t.Errorf("%d of %d articles asked for", stat, want)
	}
}

// Whether a file is from Usenet is what the server wrote down as it grabbed the release, also in
// a household without Usenet, and only where it did not say it the name of the client.
func TestArrImportGoesByTheProtocol(t *testing.T) {
	files := []struct {
		client, protocol string
		usenet           bool
	}{
		{"SABnzbd", `"protocol":"1"`, true},
		{"Torrent and News Station", `"protocol":"1"`, true},
		{"Download Station", `"protocol":"2"`, false},
		{"Torrent Station", `"protocol":"2"`, false},
		{"Download Station", `"indexer":"x"`, true},
		{"Torrent Station", `"indexer":"x"`, false},
	}
	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rows []string
		for n, f := range files {
			kind, data := "grabbed", f.protocol
			if r.URL.Query().Get("eventType") == "3" {
				kind, data = "downloadFolderImported", fmt.Sprintf(`"fileId":"%d","size":"9","droppedPath":"/x/%d.mkv","downloadClient":%q`, n+1, n+1, f.client)
			}
			rows = append(rows, fmt.Sprintf(`{"id":%d,"movieId":%d,"eventType":%q,"date":"2026-01-02T10:00:00Z","downloadId":"own_%d","sourceTitle":"x","data":{%s}}`, n+1, n+1, kind, n+1, data))
		}
		fmt.Fprintf(w, `{"page":1,"pageSize":1000,"totalRecords":%d,"records":[%s]}`, len(rows), strings.Join(rows, ","))
	}))
	t.Cleanup(radarr.Close)
	a := setupTestAppOwnerWith(t, Options{})
	if err := a.cfg.Update(func(c *config.Config) error {
		c.ArrIntegrations = []config.ArrIntegration{{ID: "films", Kind: "radarr", URL: radarr.URL, APIKey: "key"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := map[int]bool{}
	for n := range files {
		want[n+1] = true
	}
	got, whole, err := (&arrImporter{app: a}).came(t.Context(), "films", want)
	if err != nil || !whole {
		t.Fatal(whole, err)
	}
	for n, f := range files {
		if c, there := got[n+1]; !there || c.Other != f.usenet {
			t.Errorf("%s, %s: %+v", f.client, f.protocol, c)
		}
	}
}

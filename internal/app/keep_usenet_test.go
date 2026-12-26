package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The whole way on this server's own wiring, from the press to Ready: a film
// that only Usenet has. Without a provider the indexer hears nothing of it.
func TestKeepUsenet(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprint(on), func(t *testing.T) {
			ctx := t.Context()
			srv := nntptest.Start(t, nntptest.Options{})
			film := append([]byte{0x1a, 0x45, 0xdf, 0xa3}, make([]byte, 400_000)...)
			for i := 4; i < len(film); i++ {
				film[i] = byte(rand.Uint32())
			}
			const name = "The.Signal.1999.2160p.WEB-DL.DDP5.1.H.264-GRP"
			posting, err := srv.Post(map[string][]byte{name + ".mkv": film}, 5000, nntptest.PostOptions{})
			if err != nil {
				t.Fatal(err)
			}
			const next = "The.Signal.1999.2160p.WEBRip.DDP5.1.H.264-GRP"
			film2 := append(film[:200_000:200_000], film[300_000:]...)
			second, err := srv.Post(map[string][]byte{next + ".mkv": film2}, 5000, nntptest.PostOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var searches, downloads atomic.Int32
			var indexer *httptest.Server
			indexer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch q := r.URL.Query(); {
				case q.Get("t") == "caps":
					fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q"/></searching></caps>`)
				case r.URL.Path == "/nzb" || q.Get("t") == "get":
					downloads.Add(1)
					if doc := posting.NZB; q.Get("id") == "g1" {
						_, _ = w.Write(doc)
					} else {
						_, _ = w.Write(second.NZB)
					}
				default:
					searches.Add(1)
					fmt.Fprint(w, `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>`)
					for i, name := range []string{name, next} {
						link := fmt.Sprintf("%s/nzb?id=g%d", indexer.URL, i+1)
						fmt.Fprintf(w, `<item><title>%s</title><guid>g%d</guid><link>%s</link>
<pubDate>Mon, 01 Jan 2024 00:00:00 +0000</pubDate><enclosure url="%s" length="%d" type="application/x-nzb"/><newznab:attr name="category" value="2040"/></item>`, name, i+1, link, link, 8_000_000_000>>i)
					}
					fmt.Fprint(w, `</channel></rss>`)
				}
			}))
			t.Cleanup(indexer.Close)

			a, err := New(ctx, Options{DataDir: t.TempDir(), plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { a.Close() })
			if err := a.cfg.Update(func(c *config.Config) error {
				c.Keep.Enabled = true
				if on {
					c.Usenet.Providers = []config.UsenetProvider{srv.Provider("p", 4)}
				}
				c.Indexers = []config.Indexer{{ID: "news", Name: "News", URL: indexer.URL, APIKey: "test-key", Enabled: true}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			a.applyConfig(*a.cfg.Get())
			if _, got := a.keepConfigured()[keep.UsenetProvider]; got != on {
				t.Fatal("configured:", got)
			}
			title := core.Title{Key: core.MovieKey(603), Type: core.TypeMovie, Title: "The Signal", Year: 1999, IDs: core.IDs{TMDB: 603}, Released: time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC)}
			if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
				t.Fatal(err)
			}
			kept := a.keptService()
			owner := keep.Principal{Owner: true, ID: 1}
			k, err := kept.Keep(ctx, owner, title.Key)
			if err != nil {
				t.Fatal(err)
			}
			row := func() keep.TitleRow {
				t.Helper()
				page, err := kept.List(ctx, owner, 0, 1, keep.Evidence{Configured: kept.Configured()})
				if err != nil || len(page.Keeps) != 1 {
					t.Fatal(page, err)
				}
				return page.Keeps[0].Rows[0]
			}
			until := func(what string, ok func(keep.TitleRow) bool) {
				t.Helper()
				for end := time.Now().Add(time.Minute); !ok(row()); time.Sleep(50 * time.Millisecond) {
					if time.Now().After(end) {
						job, _ := kept.Store.TitleDispatches(ctx, k.ID, title.Key)
						t.Fatalf("%s: %+v, %+v, %d downloads, %v", what, row(), job, downloads.Load(), srv.Stats().Commands)
					}
				}
			}
			var later atomic.Int64
			a.keepRunner.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return time.Now().Add(time.Duration(later.Load())), nil })
			run, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); a.keepRunner.Run(run) }()
			defer func() { stop(); <-done }()

			if !on {
				until("the search", func(r keep.TitleRow) bool { return r.Active != nil && r.Active.Status == keep.JobParked })
				if got := srv.Stats().Commands; searches.Load()+downloads.Load() != 0 || len(got) != 0 {
					t.Fatalf("no provider: %d searches, %d downloads, %v", searches.Load(), downloads.Load(), got)
				}
				return
			}
			ready := func(r keep.TitleRow) bool { return r.State.Kind == keep.Ready }
			until("Ready", ready)
			got := row()
			if downloads.Load() != 1 || len(got.Routes) != 1 || got.Routes[0].ProviderID != keep.UsenetProvider || got.FileSize != int64(len(film)) || got.FilePath != name+".mkv" {
				t.Fatalf("%d downloads, %+v", downloads.Load(), got)
			}
			if stat := srv.Stats().Commands["STAT"]; int(stat) < len(posting.Files[0].Segments) {
				t.Fatalf("%d of %d articles asked for", stat, len(posting.Files[0].Segments))
			}
			// Playback writes the layout anew: the same file, still proven.
			key := vault.Key(got.Hold.VaultKey)
			rec, err := a.vault.Get(ctx, key)
			if err != nil || !vaultEntry(t, a.vault, key).Private {
				t.Fatal("not stored as private:", err)
			}
			layout := *rec.Layout
			layout.Members[0].PrefixHash, layout.Members[0].Season = "learned", 1
			if err := a.vault.SetLayout(ctx, key, layout); err != nil {
				t.Fatal(err)
			}
			until("Ready after a new layout", ready)
			// Other providers have not been asked.
			other := srv.Provider("q", 4)
			other.Backbone = "elsewhere"
			a.fetcher.Update([]config.UsenetProvider{other})
			if state := row().State; state.Kind == keep.Ready {
				t.Fatal("Ready on providers nobody asked")
			}
			// They are, and have it all.
			notes, end := context.WithCancel(ctx)
			var noted sync.WaitGroup
			noted.Go(func() { a.keptNZBNotes()(notes) })
			defer func() { end(); noted.Wait() }()
			a.keepRunner.Store.Changed(ctx)
			until("Ready on the new providers", ready)
			// One article is gone. A play that misses it has the file looked at, and
			// it is asked for once more in an hour before the copy counts as lost.
			gone := posting.Files[0].Segments[40].MessageID
			srv.SetFault(func(_, arg string) nntptest.Fault {
				if arg == gone {
					return nntptest.Fault{Code: 430, Text: "no such article"}
				}
				return nntptest.Fault{}
			})
			a.streamScopes.note(key, a.fetcher)
			a.vaultStreamOptions(*a.cfg.Get()).OnMissing(vaultStreamPrefix+string(key), gone)
			until("asked for again", func(r keep.TitleRow) bool { return r.State.Detail == keep.Unconfirmed })
			if n := row().NZB; n.Why != keep.NZBWhyMissing || n.Next.Sub(n.CheckedAt) != time.Hour {
				t.Fatalf("%+v", n)
			}
			if downloads.Load() != 1 {
				t.Fatal(downloads.Load(), "downloads")
			}
			// An hour later it still is: the title gets another release at once.
			later.Store(int64(time.Hour))
			a.keepRunner.Store.Changed(ctx)
			until("another release", func(r keep.TitleRow) bool { return ready(r) && r.FilePath == next+".mkv" })
			if downloads.Load() != 2 {
				t.Fatal(downloads.Load(), "downloads")
			}
			// Play takes it from what is stored, also on providers that nobody has asked
			// for it yet.
			var record sync.WaitGroup
			record.Go(func() { a.keptRecord()(notes) })
			defer record.Wait()
			defer end()
			asked := searches.Load()
			for i := range int64(2) {
				if i > 0 {
					a.fetcher.Update([]config.UsenetProvider{srv.Provider("r", 4)})
				}
				a.keepMirror.MarkAll()
				for limit := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
					if of := a.keptCopies(title.Key, nil); len(of) == 1 && of[0].FilePath == next+".mkv" && len(of[0].Routes) == 1 && of[0].Routes[0].CredentialFP == a.fetcher.ProviderSet() {
						break
					} else if time.Now().After(limit) {
						t.Fatalf("play %d: not in the record: %+v, %+v", i+1, of, row())
					}
				}
				res, err := a.resolver.Resolve(core.WithExplicitPlay(ctx), core.ResolveRequest{Title: &title, Client: core.ClientCaps{Product: "Plex Web", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac", "eac3", "ac3"}, Containers: []string{"mkv", "mp4"}, MaxHeight: 2160}})
				if status := a.resolver.KeptPlayStatus(); err != nil || status["served"] != i+1 {
					t.Fatalf("play %d: %v, %v", i+1, err, status)
				}
				src, err := a.openVaultResolution(ctx, res)
				if err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(io.NewSectionReader(src, 0, src.Size()))
				src.Close()
				if err != nil || !bytes.Equal(got, film2) {
					t.Fatalf("play %d: %d bytes, %v", i+1, len(got), err)
				}
			}
			if searches.Load() != asked || downloads.Load() != 2 {
				t.Fatalf("%d searches and %d downloads to play", searches.Load()-asked, downloads.Load())
			}
		})
	}
}

func vaultEntry(t *testing.T, v vault.Store, key vault.Key) vault.Entry {
	t.Helper()
	e, err := v.Entry(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// A post whose first articles are not on the servers has no layout for want of an article, and
// says so: a new one can have it soon.
func TestLayoutLacksAnArticle(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	const name = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP"
	posting, err := srv.Post(map[string][]byte{name + ".mkv": append([]byte{0x1a, 0x45, 0xdf, 0xa3}, make([]byte, 50_000)...)}, 5000, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetFault(func(string, string) nntptest.Fault { return nntptest.Fault{Code: 430, Text: "no such article"} })
	a := usenetApp(t, srv.Provider("p", 4))
	key, err := a.vault.Put(t.Context(), vault.PutRequest{NZB: posting.NZB, Release: core.Release{ID: "new", IndexerID: "news", Name: name}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := a.vault.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := a.keepLayout(t.Context(), rec, core.Release{Name: name}, "", a.usenetPlays); outcome != keep.NZBIncomplete || !errors.Is(err, core.ErrArticleAbsent) {
		t.Errorf("%q, %v", outcome, err)
	}
}

// What a posting that has no layout is to a title.
func TestLayoutSays(t *testing.T) {
	for _, tc := range []struct {
		err  error
		pack bool
		want string
	}{
		{core.ErrArticleMissing, false, keep.NZBIncomplete},
		{archive.ErrMissingVolume, false, keep.NZBIncomplete},
		{stream.ErrIncomplete, false, keep.NZBIncomplete},
		{stream.ErrEncrypted, false, keep.NZBNotMedia},
		{stream.ErrCompressed, false, keep.NZBNotMedia},
		{stream.ErrNoSavedLayout, false, keep.NZBNotMedia},
		{stream.ErrNoPlayableFile, false, keep.NZBNotMedia},
		{stream.ErrNoPlayableFile, true, keep.NZBWrongFile},
		{core.ErrNotAvailable, true, keep.NZBWrongFile},
		{core.ErrWrongContent, false, keep.NZBWrongFile},
		{errors.New("connection reset"), false, ""},
		{context.DeadlineExceeded, true, ""},
		{stream.ErrClosed, false, ""},
	} {
		if got := layoutSays(fmt.Errorf("x: %w", tc.err), tc.pack); got != tc.want {
			t.Errorf("%v, pack %v: %q, want %q", tc.err, tc.pack, got, tc.want)
		}
	}
}

// No debrid account can take the place of the Usenet providers in what Keep
// compares: the settings refuse the name.
func TestUsenetIsNoAccount(t *testing.T) {
	if config.SourceIDProblem(keep.UsenetProvider, false) == "" {
		t.Fatal("an account can have this name")
	}
	if config.SourceIDProblem(keep.UsenetProtocol, false) != "" {
		t.Fatal("this name was free for an account before")
	}
}

// After a restart a session has its release and no document. The file that the
// release names is opened, and not the one its number says.
func TestResumedCopyOpensItsFile(t *testing.T) {
	ctx := t.Context()
	srv := nntptest.Start(t, nntptest.Options{})
	files := map[string][]byte{}
	order := []string{"Show.S01E01.mkv", "Show.S01E02.mkv"}
	for i, name := range order {
		files[name] = append([]byte{0x1a, 0x45, 0xdf, 0xa3}, bytes.Repeat([]byte{byte(i + 1)}, 100_000+i)...)
	}
	posting, err := srv.Post(files, 5000, nntptest.PostOptions{Order: order})
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(ctx, Options{DataDir: t.TempDir(), plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	a.fetcher.Update([]config.UsenetProvider{srv.Provider("p", 4)})
	key, err := a.vault.Put(ctx, vault.PutRequest{NZB: posting.NZB, Release: core.Release{ID: "pack", IndexerID: "news", Name: "Show.S01.1080p.WEB-DL"}})
	if err != nil {
		t.Fatal(err)
	}
	layout := vault.Layout{Container: "raw"}
	for i, name := range order {
		layout.Members = append(layout.Members, vault.Member{Name: name, Size: int64(len(files[name])), Stored: true, Extents: []vault.Extent{{File: i, Size: int64(len(files[name]))}}})
	}
	if err := a.vault.SetLayout(ctx, key, layout); err != nil {
		t.Fatal(err)
	}
	// One after the other under one release ID: what is cached of one is not the other's.
	for _, tc := range [][2]string{{"", order[0]}, {order[1], order[1]}, {"Show.S01E09.mkv", order[0]}, {order[1], order[1]}} {
		named, want := tc[0], tc[1]
		rel := vault.ReleaseFor(vaultEntry(t, a.vault, key))
		rel.Info.FullSeason, rel.FileName = true, named
		rel.Target = &core.ReleaseTarget{Season: 1, Episode: 1, PackID: rel.ID}
		stored, err := json.Marshal(rel)
		if err != nil {
			t.Fatal(err)
		}
		var back core.Release
		if err := json.Unmarshal(stored, &back); err != nil {
			t.Fatal(err)
		}
		src, err := a.openVaultResolution(ctx, &core.Resolution{Release: back})
		if err != nil {
			t.Fatalf("%q: %v", named, err)
		}
		got, err := io.ReadAll(io.NewSectionReader(src, 0, src.Size()))
		src.Close()
		if err != nil || !bytes.Equal(got, files[want]) {
			t.Errorf("%q: %d bytes, %v", named, len(got), err)
		}
	}
}

// usenetApp is a server with these providers and nothing else.
func usenetApp(t *testing.T, providers ...config.UsenetProvider) *App {
	t.Helper()
	a, err := New(t.Context(), Options{DataDir: t.TempDir(), plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Keep.Enabled, c.Usenet.Providers = true, providers
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.applyConfig(*a.cfg.Get())
	return a
}

// The posts that tell a provider's trouble are asked for at every provider, as the
// file itself is: one that lacks them does not speak for another on its backbone.
func TestControlAsksEveryProvider(t *testing.T) {
	without, with := nntptest.Start(t, nntptest.Options{}), nntptest.Start(t, nntptest.Options{})
	posting, err := with.Post(map[string][]byte{"Film.mkv": append([]byte{0x1a, 0x45, 0xdf, 0xa3}, make([]byte, 12_000)...)}, 5000, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	one, two := without.Provider("p", 4), with.Provider("q", 4)
	one.Backbone, two.Backbone = "same", "same"
	a := usenetApp(t, one, two)
	key, err := a.vault.Put(t.Context(), vault.PutRequest{NZB: posting.NZB, Release: core.Release{ID: "film", IndexerID: "news", Name: "Film.2001.1080p"}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := a.vault.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	rec.Layout = &vault.Layout{Container: "raw", Members: []vault.Member{{Name: "Film.mkv", Size: 12_004, Stored: true, Extents: []vault.Extent{{Size: 12_004}}}}}
	for _, ask := range []match.NZBAsk{{Few: true}, {Whole: true}} {
		ask.Member, ask.Yield = rec.Layout.Members[0], a.usenetPlays
		if got, err := a.keepLook(t.Context(), rec, ask); err != nil || got.Verdict != core.CopyOK {
			t.Errorf("few %v: %+v, %v", ask.Few, got, err)
		}
	}
}

// signalFilms are two films of one name, which a post can have both under.
func signalFilms() []core.Title {
	film := core.Title{Type: core.TypeMovie, Title: "The Signal", Year: 1999, Released: time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC)}
	one, two := film, film
	one.Key, one.IDs = core.MovieKey(603), core.IDs{TMDB: 603}
	two.Key, two.IDs = core.MovieKey(604), core.IDs{TMDB: 604}
	return []core.Title{one, two}
}

const signalPost = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP"

// keepFromPost keeps each title with its file in the posting of that name. layout is what the posting
// has, nil to read it. It returns when Play knows of the copies.
func keepFromPost(t *testing.T, a *App, name string, doc []byte, films []core.Title, members []string, sizes []int64, layout *vault.Layout) vault.Key {
	t.Helper()
	ctx := t.Context()
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := a.vault.Put(ctx, vault.PutRequest{NZB: doc, Release: core.Release{ID: "films", IndexerID: "news", Name: name, Size: 8_000_000_000}})
	ok(err)
	if layout == nil {
		rec, err := a.vault.Get(ctx, key)
		ok(err)
		layout = &vault.Layout{}
		for _, member := range members {
			l, _, err := a.keepLayout(ctx, rec, core.Release{}, member, a.usenetPlays)
			ok(err)
			layout.Container, layout.Volumes, layout.Members = l.Container, append(layout.Volumes, l.Volumes...), append(layout.Members, l.Members...)
		}
	}
	ok(a.vault.SetLayout(ctx, key, *layout))
	s := a.keepRunner.Store
	for i, film := range films {
		ok(a.catalog.UpsertTitle(ctx, film, true))
		k, err := a.keptService().Keep(ctx, keep.Principal{Owner: true, ID: 1}, film.Key)
		ok(err)
		jobs, err := s.Jobs(ctx, k.ID)
		if ok(err); len(jobs) != 1 {
			t.Fatal(jobs)
		}
		now := time.Now()
		b := keep.Binding{FilePath: members[i], FileSize: sizes[i], BoundBy: keep.BoundByPick}
		if !b.Verify(ctx, a.vault, key) {
			t.Fatal("not covered")
		}
		ok(s.Publish(ctx, jobs[0], keep.Hold{ReleaseID: "films", Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key), Name: name},
			keep.Route{ProviderID: keep.UsenetProvider, AccountFP: a.keepSet(), ItemID: keep.NZBItem(members[i]), Origin: keep.OriginServed, Status: keep.RoutePresent,
				Selection: keep.Selection{Paths: members[i : i+1]}, SeenAt: now, CheckedAt: now, CheckAgain: now.Add(time.Hour)}, b))
	}
	run, stop := context.WithCancel(ctx)
	var record sync.WaitGroup
	record.Go(func() { a.keptRecord()(run) })
	t.Cleanup(func() { stop(); record.Wait() })
	a.keepMirror.MarkAll()
	for _, film := range films {
		waitKept(t, a, film.Key)
	}
	return key
}

// waitKept waits until Play knows of the title's copy and nothing is written of the post
// any more. Play does not know of it for a moment after each such write, and one that
// has ended can still write twice in the background.
func waitKept(t *testing.T, a *App, key core.RatingKey) {
	t.Helper()
	reloads, since := uint64(0), time.Now()
	for limit := since.Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		ok := len(a.keptCopies(key, nil)) > 0
		switch now := a.keepMirror.Status(); {
		case time.Now().After(limit):
			t.Fatal("not in the record")
		case !ok || now.Pending > 0 || now.Reloads != reloads:
			reloads, since = now.Reloads, time.Now()
		case time.Since(since) > 500*time.Millisecond:
			return
		}
	}
}

// Two kept films are in one post, each in an archive of its own and under a name that
// says nothing, and one of the archives is gone. The other film plays, whichever was
// asked for first.
func TestKeptFilmsOfOnePost(t *testing.T) {
	for _, goneFirst := range []bool{true, false} {
		ctx, srv := t.Context(), nntptest.Start(t, nntptest.Options{})
		films, members := signalFilms(), []string{"a8f3.mkv", "b7c2.mkv"}
		data, sizes, files, order := map[string][]byte{}, []int64(nil), map[string][]byte{}, []string(nil)
		for i, member := range members {
			data[member] = append([]byte{0x1a, 0x45, 0xdf, 0xa3}, bytes.Repeat([]byte{byte(i + 1)}, 200_000+i)...)
			sizes = append(sizes, int64(len(data[member])))
			volumes, err := archivetest.BuildRAR([]archivetest.RARFile{{Name: member, Data: data[member]}}, archivetest.RAROptions{Version: 5, VolumeSize: 50_000})
			if err != nil {
				t.Fatal(err)
			}
			for j, v := range volumes {
				name := fmt.Sprintf("set%d.part%02d.rar", i, j+1)
				files[name], order = v, append(order, name)
			}
		}
		posting, err := srv.Post(files, 5000, nntptest.PostOptions{Order: order})
		if err != nil {
			t.Fatal(err)
		}
		a := usenetApp(t, srv.Provider("p", 4))
		keepFromPost(t, a, signalPost, posting.NZB, films, members, sizes, nil)
		gone := map[string]bool{}
		for i, f := range posting.Files {
			for _, seg := range f.Segments {
				gone[seg.MessageID] = i >= len(order)/2
			}
		}
		srv.SetFault(func(_, arg string) nntptest.Fault {
			if gone[arg] {
				return nntptest.Fault{Code: 430, Text: "no such article"}
			}
			return nntptest.Fault{}
		})
		plays := []int{0, 1}
		if goneFirst {
			plays = []int{1, 0}
		}
		served := int64(0)
		for _, i := range plays {
			waitKept(t, a, films[i].Key)
			res, err := a.resolver.Resolve(core.WithExplicitPlay(ctx), core.ResolveRequest{Title: &films[i], Client: core.ClientCaps{Product: "Plex Web", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac", "eac3", "ac3"}, Containers: []string{"mkv", "mp4"}, MaxHeight: 2160}})
			if i == 0 {
				served++
			}
			if status := a.resolver.KeptPlayStatus(); status["served"] != served {
				t.Fatalf("gone first %v, film %d: %v, %v", goneFirst, i, err, status)
			}
			if i == 1 {
				continue
			}
			src, err := a.openVaultResolution(ctx, res)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(io.NewSectionReader(src, 0, src.Size()))
			src.Close()
			if err != nil || !bytes.Equal(got, data[members[i]]) {
				t.Errorf("gone first %v: %d bytes, %v", goneFirst, len(got), err)
			}
		}
	}
}

// A kept film breaks off in the middle of a play, behind what is asked for before one.
// That says nothing of the other film in its post, which plays from its copy, nor does
// it mark the post. The film itself is not started from its copy again at once, and
// Keep hears of it.
func TestKeptFilmBreaksOff(t *testing.T) {
	video, err := os.ReadFile("../transcode/testdata/nativeprobe/h264base_heaac.mkv")
	if err != nil {
		t.Fatal(err)
	}
	ctx, srv := t.Context(), nntptest.Start(t, nntptest.Options{})
	films, members := signalFilms(), []string{"one.mkv", "two.mkv"}
	data, sizes, layout := map[string][]byte{}, []int64(nil), &vault.Layout{Container: "raw"}
	for i, member := range members {
		data[member] = append(slices.Clone(video), bytes.Repeat([]byte{byte(i + 1)}, 600_000+i)...)
		sizes = append(sizes, int64(len(data[member])))
		layout.Members = append(layout.Members, vault.Member{Name: member, Size: sizes[i], Stored: true, Extents: []vault.Extent{{File: i, Size: sizes[i]}}})
	}
	posting, err := srv.Post(data, 5000, nntptest.PostOptions{Order: members})
	if err != nil {
		t.Fatal(err)
	}
	a := usenetApp(t, srv.Provider("p", 4))
	if err := a.cfg.Update(func(c *config.Config) error {
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinHeight = 0 // the picture is a tiny one
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.applyConfig(*a.cfg.Get())
	key := keepFromPost(t, a, signalPost, posting.NZB, films, members, sizes, layout)
	// A provider that claims it and does not have it: only a read finds out.
	gone := posting.Files[1].Segments[70].MessageID
	srv.SetFault(func(cmd, arg string) nntptest.Fault {
		if arg == gone && cmd != "STAT" {
			return nntptest.Fault{Code: 430, Text: "no such article"}
		}
		return nntptest.Fault{}
	})
	user := &core.User{ID: 1, Username: "owner"}
	caps := core.ClientCaps{ClientID: "c", Product: "Plex Web", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, Containers: []string{"mkv"}, MaxHeight: 2160}
	play := func(film int) (fromKeep bool, got []byte) {
		t.Helper()
		waitKept(t, a, films[film].Key)
		before := a.resolver.KeptPlayStatus()["served"].(int64)
		s, err := a.playback.Prepare(core.WithExplicitPlay(ctx), user, films[film].Key, caps)
		fromKeep = a.resolver.KeptPlayStatus()["served"].(int64) > before
		if err != nil {
			t.Logf("film %d: %v, %v", film, err, a.resolver.KeptPlayStatus())
			return fromKeep, nil
		}
		defer a.playback.Stop(s.ID)
		w := httptest.NewRecorder()
		a.playback.ServeRange(w, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), s.ID)
		return fromKeep, w.Body.Bytes()
	}
	if fromKeep, got := play(1); !fromKeep || len(got) == 0 || len(got) >= int(sizes[1]) {
		t.Fatalf("the first play: from Keep %v, %d bytes", fromKeep, len(got))
	}
	if noted, _, ok := a.keepNZBNotes.take(); !ok || noted != key {
		t.Error("Keep did not hear of it")
	}
	if blocked, err := a.resolver.ReleaseBlocked(ctx, "films"); blocked || err != nil {
		t.Error("the post is marked:", err)
	}
	if fromKeep, got := play(0); !fromKeep || !bytes.Equal(got, data[members[0]]) {
		t.Errorf("the other film: from Keep %v, %d bytes", fromKeep, len(got))
	}
	if fromKeep, _ := play(1); fromKeep {
		t.Error("started from Keep again at once")
	}
}

// Two kept episodes are in one post, and the first one played has another audio
// language and a smaller picture than its name says. What a probe finds is stored by
// the post and the episode, so that says nothing of the second one, which starts from
// its copy.
func TestKeptEpisodesOfOnePost(t *testing.T) {
	small, err := os.ReadFile("../transcode/testdata/nativeprobe/h264_aac_srt_chapters.mkv")
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.ReadFile("../transcode/testdata/nativeprobe/h264base_heaac.mkv")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-GRP", "Boundary.Bay.S01E01-E02.1080p.WEB-DL.DDP5.1.H.264-GRP"} {
		ctx, srv := t.Context(), nntptest.Start(t, nntptest.Options{})
		members, data, sizes, layout := []string{"Boundary.Bay.S01E01.mkv", "Boundary.Bay.S01E02.mkv"}, map[string][]byte{}, []int64(nil), &vault.Layout{Container: "raw"}
		var episodes []core.Title
		for i, member := range members {
			data[member] = append(slices.Clone([][]byte{small, other}[i]), bytes.Repeat([]byte{byte(i + 1)}, 300_000+i)...)
			sizes = append(sizes, int64(len(data[member])))
			layout.Members = append(layout.Members, vault.Member{Name: member, Size: sizes[i], Stored: true, Extents: []vault.Extent{{File: i, Size: sizes[i]}}})
			episodes = append(episodes, core.Title{Key: core.EpisodeKey(1396, 1, i+1), Type: core.TypeEpisode, ShowTitle: "Boundary Bay", Title: fmt.Sprint("Part ", i+1), Season: 1, Episode: i + 1,
				ShowIDs: core.IDs{TMDB: 1396}, Released: time.Date(2009, 3, 8+i, 0, 0, 0, 0, time.UTC)})
		}
		posting, err := srv.Post(data, 5000, nntptest.PostOptions{Order: members})
		if err != nil {
			t.Fatal(err)
		}
		a := usenetApp(t, srv.Provider("p", 4))
		if err := a.cfg.Update(func(c *config.Config) error {
			c.Cache.DisableSpeculation = true // the next episode is not opened ahead
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		a.applyConfig(*a.cfg.Get())
		keepFromPost(t, a, name, posting.NZB, episodes, members, sizes, layout)
		caps := core.ClientCaps{ClientID: "c", Product: "Plex Web", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, Containers: []string{"mkv"}, MaxHeight: 2160}
		var played []core.Release
		for i, episode := range episodes {
			if i == 1 {
				if info, ok := a.playback.CachedReleaseProbe(played[0]); !ok || info.Video() == nil || info.Video().Height != 72 {
					t.Fatalf("%s: nothing is known of the first one: %+v", name, info)
				}
			}
			waitKept(t, a, episode.Key)
			s, err := a.playback.Prepare(core.WithExplicitPlay(ctx), &core.User{ID: 1, Username: "owner"}, episode.Key, caps)
			if status := a.resolver.KeptPlayStatus(); err != nil || status["served"] != int64(i+1) {
				t.Fatalf("%s, episode %d: %v, %v", name, i+1, err, status)
			}
			played = append(played, s.Resolution.Release)
			w := httptest.NewRecorder()
			a.playback.ServeRange(w, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), s.ID)
			a.playback.Stop(s.ID)
			if !bytes.Equal(w.Body.Bytes(), data[members[i]]) {
				t.Errorf("%s, episode %d: %d bytes", name, i+1, w.Body.Len())
			}
		}
		if info, _ := a.playback.CachedReleaseProbe(played[1]); len(info.Streams) != 2 {
			t.Errorf("%s: the second one has %+v", name, info.Streams)
		}
	}
}

// Usenet alone is enough for lists and for an import, as it is for a press.
func TestUsenetAloneIsEnough(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	for _, on := range []bool{true, false} {
		var providers []config.UsenetProvider
		if on {
			providers = []config.UsenetProvider{srv.Provider("p", 1)}
		}
		a := usenetApp(t, providers...)
		needs, err := a.keptListNeeds(t.Context())
		if err != nil || slices.Contains(needs, keep.ListNeedAccount) == on {
			t.Errorf("Usenet %t: lists need %v, %v", on, needs, err)
		}
		store := a.keepRunner.Store
		if got := a.keepRunner.Lists(store).AddsOn(); got != on {
			t.Errorf("Usenet %t: lists go on %t", on, got)
		}
		if got := a.keptImports(func() match.Sources { return match.Sources{} }).Term(store).AddsOn(); got != on {
			t.Errorf("Usenet %t: an import goes on %t", on, got)
		}
		if _, err := a.db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,title_key,by_id,step,detail,created_at) VALUES('films',1,70,1,?,'{"name":"A"}',1)`, keep.ImportMissing); err != nil {
			t.Fatal(err)
		}
		if got, err := a.arrImportNow(t.Context(), a.keptService(), keep.Principal{ID: 1, Owner: true}, "films", keep.ImportConfirm{}); err != nil || got.NoAdds == on {
			t.Errorf("Usenet %t: %+v, %v", on, got, err)
		}
	}
}

// A play keeps Keep from the Usenet providers only if it reads from them.
func TestUsenetPlays(t *testing.T) {
	a := usenetApp(t)
	of := func(id, protocol string) *core.PlaySession {
		return &core.PlaySession{ID: id, Liveness: core.SessionLivenessPlaying, Resolution: &core.Resolution{Release: core.Release{Protocol: protocol}}}
	}
	with := func(s *core.PlaySession, change func(*core.PlaySession)) *core.PlaySession { change(s); return s }
	for _, tc := range []struct {
		name string
		on   []*core.PlaySession
		want bool
	}{
		{"nobody", nil, false},
		{"a debrid account", []*core.PlaySession{of("a", core.ProtocolTorrent)}, false},
		{"a local file", []*core.PlaySession{of("a", "local")}, false},
		{"live TV", []*core.PlaySession{{ID: "a", Liveness: core.SessionLivenessPlaying, LiveChannel: &core.LiveChannel{}}}, false},
		{"Usenet", []*core.PlaySession{of("a", core.ProtocolUsenet)}, true},
		{"Usenet, paused", []*core.PlaySession{with(of("a", core.ProtocolUsenet), func(s *core.PlaySession) { s.Liveness = core.SessionLivenessPaused })}, false},
		{"both", []*core.PlaySession{of("a", core.ProtocolTorrent), of("b", core.ProtocolUsenet)}, true},
		{"both, and neither has an id", []*core.PlaySession{of("", core.ProtocolUsenet), of("", core.ProtocolTorrent)}, true},
		{"nobody knows what", []*core.PlaySession{{ID: "a", Liveness: core.SessionLivenessPlaying}}, true},
	} {
		p := &activityPlayback{entries: map[string]*core.PlaySession{}}
		for i, s := range tc.on {
			p.entries[fmt.Sprint(i)] = s
		}
		if a.brokerPlayback = p; a.usenetPlays() != tc.want {
			t.Errorf("%s: %v", tc.name, !tc.want)
		}
	}
}

// A home with Usenet alone can keep things: its lists and imports are not held up for want
// of a debrid account, and its seasons get NZBs.
func TestCanKeepFromUsenetAlone(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	for _, usenet := range []bool{false, true} {
		for _, account := range []bool{false, true} {
			var providers []config.UsenetProvider
			if usenet {
				providers = append(providers, srv.Provider("p", 4))
			}
			a := usenetApp(t, providers...)
			if account {
				a.debrid.SetKeepAdds(true, config.DebridTorBox)
				a.debrid.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: config.DebridTorBox, APIKey: "test-key", Enabled: true}}})
			}
			seasons := a.keepRunner.Seasons.Term(a.keepRunner.Store)
			imports := a.keepRunner.Imports.Term(a.keepRunner.Store)
			lists := a.keepRunner.Lists(a.keepRunner.Store)
			needs, err := a.keptListNeeds(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			can := usenet || account
			if lists.AddsOn() != can || imports.AddsOn() != can || a.keepRunner.AddsOn() != can || slices.Contains(needs, keep.ListNeedAccount) == can || seasons.AddsOn() != account {
				t.Errorf("Usenet %v, an account %v: lists %v, imports %v, the runner %v, seasons %v, missing %v", usenet, account, lists.AddsOn(), imports.AddsOn(), a.keepRunner.AddsOn(), seasons.AddsOn(), needs)
			}
			if (seasons.NZBs() != "") != usenet || seasons.Unread() {
				t.Errorf("Usenet %v, an account %v: seasons get NZBs %v", usenet, account, !usenet)
			}
			if !slices.Contains(needs, keep.ListNeedFeed) {
				t.Errorf("a list without a feed: %v", needs)
			}
		}
	}
}

package playback

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The kept copy through the real playback entry: PrepareSurface with the
// real resolver (its kept stage), the real debrid service as acquisition
// and the real debrid engine reading the provider's CDN. The probe, the
// transcoder and the indexer stay fakes. Adds are counted at the
// Real-Debrid fake: the kept rows add nothing; after a kept source fails,
// Play is ordinary Play.

const (
	keptPlayHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	keptPlayName = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-TOP"
	keptPlayPath = keptPlayName + ".mkv"
	keptPlaySize = int64(4000) << 20
)

// keptPlayRD is a Real-Debrid account holding the kept item, and the CDN
// its links point at. Every request is counted; adds are the requests
// that would place an item.
type keptPlayRD struct {
	name     string // of the release; its one file is name.mkv
	mu       sync.Mutex
	requests map[string]int
	gone     bool // the item is no longer on the account
	dead     bool // the CDN refuses the links it gave
	cdn      string
}

func (r *keptPlayRD) set(f func(*keptPlayRD)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r)
}

func (r *keptPlayRD) adds() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for req, c := range r.requests {
		if strings.Contains(req, "/torrents/addMagnet") || strings.Contains(req, "/torrents/selectFiles") || strings.Contains(req, "/torrents/addTorrent") {
			n += c
		}
	}
	return n
}

func (r *keptPlayRD) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.requests {
		n += c
	}
	return n
}

func (r *keptPlayRD) api(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests[req.Method+" "+req.URL.Path]++
	gone, cdn := r.gone, r.cdn
	r.mu.Unlock()
	switch {
	case req.URL.Path == "/torrents":
		if gone {
			fmt.Fprint(w, "[]")
			return
		}
		fmt.Fprintf(w, `[{"id":"kept","hash":"%s","filename":"%s","status":"downloaded","bytes":%d,"progress":100}]`, keptPlayHash, r.name, keptPlaySize)
	case req.URL.Path == "/torrents/info/kept":
		if gone {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"unknown_ressource","error_code":7}`)
			return
		}
		fmt.Fprintf(w, `{"id":"kept","hash":"%s","filename":"%s","status":"downloaded","progress":100,"bytes":%d,"files":[{"id":1,"path":"/%s","bytes":%d,"selected":1}],"links":["https://rd.example/d/video"]}`,
			keptPlayHash, r.name, keptPlaySize, r.name+".mkv", keptPlaySize)
	case req.URL.Path == "/unrestrict/link":
		if gone { // the item's links went with it
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"unknown_ressource","error_code":7}`)
			return
		}
		fmt.Fprintf(w, `{"download":"%s/video","filesize":%d,"filename":"%s"}`, cdn, keptPlaySize, r.name+".mkv")
	case strings.HasPrefix(req.URL.Path, "/torrents/addMagnet"):
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"added","uri":"https://rd.example/t/added"}`)
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":"service_unavailable","error_code":25}`)
	}
}

// media serves the kept file: a header the fake probe reads ("ID=kept;"),
// then zeros. A dead CDN refuses every range.
func (r *keptPlayRD) media(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	dead := r.dead
	r.mu.Unlock()
	if dead {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var start, end int64
	if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
		start, end = 0, keptPlaySize-1
	}
	end = min(end, keptPlaySize-1, start+(1<<20)-1)
	body := make([]byte, end-start+1)
	header := []byte("ID=kept;")
	if start < int64(len(header)) {
		copy(body, header[start:])
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, keptPlaySize))
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(body)
}

type keptPlayIndexer struct{ releases []core.Release }

func (keptPlayIndexer) Name() string { return "fake" }
func (i keptPlayIndexer) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return i.releases, nil
}
func (keptPlayIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte("nzb-" + r.ID), nil
}

type keptPlayHealth struct{}

func (keptPlayHealth) Check(context.Context, []byte) (bool, error) { return true, nil }

// keptPlayEngine opens debrid payloads with the real engine and the
// Usenet alternative with the harness's engine.
type keptPlayEngine struct {
	real *debrid.Engine
	fake core.Engine
}

func (e keptPlayEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	if debrid.IsPayload(nzb) {
		return e.real.Open(ctx, id, nzb)
	}
	return e.fake.Open(ctx, id, nzb)
}

func (e keptPlayEngine) Prefetch(ctx context.Context, id string, nzb []byte, off, n int64) error {
	if debrid.IsPayload(nzb) {
		return e.real.Prefetch(ctx, id, nzb, off, n)
	}
	return e.fake.Prefetch(ctx, id, nzb, off, n)
}

type keptPlayWorld struct {
	h     *harness
	rd    *keptPlayRD
	svc   *debrid.Service
	res   *resolver.Service
	cfg   config.Config
	caps  core.ClientCaps
	twin  core.Release // the kept torrent under the indexer's own id
	vault string       // the kept release's id in the vault ("vault-bt:...")
}

// newKeptPlayWorld builds the Manager over the real resolver with a kept
// record for the film, the real debrid service and engine on the fakes.
// The indexer answers the kept torrent under its own id and another
// release on Usenet.
func newKeptPlayWorld(t *testing.T, more ...harnessOpt) *keptPlayWorld {
	t.Helper()
	return newKeptCopyWorld(t, keptPlayName, movieKey, keep.Story{}, more...)
}

// newKeptCopyWorld keeps the title at key with the release name.
func newKeptCopyWorld(t *testing.T, name string, title core.RatingKey, story keep.Story, more ...harnessOpt) *keptPlayWorld {
	t.Helper()
	core.ForgetPrivateHashes()
	t.Cleanup(core.ForgetPrivateHashes)
	ctx := t.Context()
	w := &keptPlayWorld{rd: &keptPlayRD{name: name, requests: map[string]int{}}, vault: "vault-bt:" + keptPlayHash}
	api := httptest.NewServer(http.HandlerFunc(w.rd.api))
	t.Cleanup(api.Close)
	cdn := httptest.NewServer(http.HandlerFunc(w.rd.media))
	t.Cleanup(cdn.Close)
	w.rd.cdn = cdn.URL

	db := store.OpenTest(t)
	lib, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	w.twin = core.Release{ID: "leader", GUID: "leader", IndexerID: "ix", Indexer: "fake", Name: name, InfoHash: keptPlayHash,
		Protocol: core.ProtocolTorrent, Size: keptPlaySize, PubDate: time.Now().Add(-30 * 24 * time.Hour), Grabs: 10, Seeders: 50}
	key, err := lib.Put(ctx, vault.TorrentRecord(w.twin, []vault.TorrentFile{{Path: name + ".mkv", Size: keptPlaySize}}, nil))
	if err != nil {
		t.Fatal(err)
	}
	_, crc, err := vault.ReadTorrentFrame(ctx, lib, key)
	if err != nil {
		t.Fatal(err)
	}
	other := core.Release{ID: "other", GUID: "other", Indexer: "fake", Name: "The.Signal.1999.1080p.BluRay.x264-OTHER", NZBURL: "x",
		Size: keptPlaySize, PubDate: time.Now().Add(-30 * 24 * time.Hour), Grabs: 10}

	w.cfg = config.Defaults(t.TempDir())
	w.cfg.Quality.Default, w.cfg.Quality.DefaultAway, w.cfg.Quality.Rules = "1080p", "1080p", nil
	w.cfg.Debrid = config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "fixture", Enabled: true}}}
	// The provider's clock never repeats a reading, so a later link always
	// expires later (adoption keeps the newer link).
	var clockMu sync.Mutex
	var last time.Time
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		last = later(time.Now(), last.Add(time.Microsecond))
		return last
	}
	w.svc = debrid.NewService(w.cfg.Debrid, debrid.Options{NewProvider: func(c config.DebridProvider, o debrid.ProviderOptions) (debrid.Provider, error) {
		o.BaseURL, o.PollInterval, o.Now = api.URL, time.Millisecond, now
		return debrid.NewProvider(c, o)
	}})
	t.Cleanup(w.svc.Close)
	engine := debrid.NewEngine(w.svc, debrid.EngineOptions{WrapMediaTransport: func(next http.RoundTripper) http.RoundTripper {
		return providerFixtureTransport{origin: cdn.URL, next: next}
	}})
	t.Cleanup(func() { _ = engine.Close() })

	held := keep.Held{KeepID: 1, KeepRevision: 1, BindingRevision: 1, TitleKey: title, Story: story, Slot: keep.AutoSlot, Profile: "1080p",
		HoldID: 1, ReleaseID: "leader", VaultKey: string(key), InfoHash: keptPlayHash, FilePath: name + ".mkv", FileSize: keptPlaySize,
		PayloadCRC: crc, BoundBy: keep.BoundByAdd,
		Routes: []keep.HeldRoute{{ProviderID: "rd", AccountFP: "acct", CredentialFP: w.svc.KeepCredentials()["rd"], ItemID: "kept", Status: keep.RoutePresent}}}
	idx := debrid.NewIndexer(keptPlayIndexer{releases: []core.Release{w.twin, other}}, w.svc)
	w.res = resolver.New(idx, keptPlayHealth{}, nil, w.cfg, resolver.Options{Vault: lib,
		KeptCopies: func(k core.RatingKey, into []keep.Held) []keep.Held {
			if k != held.TitleKey {
				return into
			}
			return append(into, held)
		},
		KeptCredentials: w.svc.KeepCredentials,
		FetchHeld:       debrid.NewIndexer(keptPlayIndexer{}, w.svc).FetchHeld,
	})
	t.Cleanup(func() { _ = w.res.Close() })

	kept, ordinary := mkv("kept", keptPlaySize, 136*time.Minute), mkv("other", keptPlaySize, 136*time.Minute)
	w.h = newHarness(t, []*fakeRelease{kept, ordinary}, nil, func(h *harness, o *Options) {
		h.testEngine = keptPlayEngine{real: engine, fake: h.engine}
		h.testResolver = w.res
		for _, f := range more {
			f(h, o)
		}
	})
	w.h.m.deps.FetchNZB = idx.FetchNZB
	// An English wish on an English film: playback installs the audio
	// search for it on every Auto play, as in production.
	w.h.catalog.titles[title].Language = "en"
	selectProfile := w.h.m.deps.SelectProfile
	w.h.m.deps.SelectProfile = func(caps core.ClientCaps, user *core.User, media string) core.QualityProfile {
		profile := selectProfile(caps, user, media)
		profile.Language, profile.AudioLanguageMode = "en", core.AudioLanguageModePreferred
		return profile
	}
	w.caps = defaultCaps("kept")
	return w
}

// open plays the film for viewer: Auto, or the release named exactly.
func (w *keptPlayWorld) open(t *testing.T, viewer *core.User, release string) (*session, *generation) {
	t.Helper()
	ps, err := w.h.m.PrepareSurface(t.Context(), viewer, movieKey, w.caps, release, release != "")
	if err != nil {
		t.Fatalf("PrepareSurface(%q): %v", release, err)
	}
	s := w.h.m.lookup(ps.ID)
	return s, s.current()
}

// readFar reads the source well past anything read so far, so the engine
// fetches from the provider's link.
func readFar(t *testing.T, g *generation) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	buf := make([]byte, 4096)
	if r, ok := g.src.(interface {
		ReadAtContext(context.Context, []byte, int64) (int, error)
	}); ok {
		_, _ = r.ReadAtContext(ctx, buf, keptPlaySize/2)
		return
	}
	_, _ = g.src.ReadAt(buf, keptPlaySize/2)
}

// A kept episode that has another number now plays the file it was chosen as,
// through to its bytes, and everything about the play is the title's: only
// the choice of the file, and where a file of two episodes starts, go by the
// number it had.
func TestKeptPlayOfARenumberedEpisode(t *testing.T) {
	ids := core.IDs{TMDB: 7}
	for _, tc := range []struct {
		name  string
		file  string
		story keep.Story
		start time.Duration
	}{
		{"its number then", "Boundary.Bay.S01E02.1080p.WEB-DL.DDP5.1.H.264-TOP", keep.Story{By: core.MetadataTMDB, ID: 7, Season: 1, Episode: 2}, 0},
		{"the second of a double episode", "Boundary.Bay.S01E02E03.1080p.WEB-DL.DDP5.1.H.264-TOP", keep.Story{By: core.MetadataTMDB, ID: 7, Season: 1, Episode: 3}, 68 * time.Minute},
		{"a double episode it was the first of", "Boundary.Bay.S01E02E03.1080p.WEB-DL.DDP5.1.H.264-TOP", keep.Story{By: core.MetadataTMDB, ID: 7, Season: 1, Episode: 2}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newKeptCopyWorld(t, tc.file, epKey, tc.story, func(h *harness, _ *Options) {
				title := h.catalog.titles[epKey] // S01E01 now
				title.IDs, title.Runtime = ids, 136*time.Minute
				if tc.start != 0 || strings.Contains(tc.file, "E02E03") {
					title.Runtime = 68 * time.Minute
				}
			})
			ps, err := w.h.m.PrepareSurface(t.Context(), owner, epKey, w.caps, "", false)
			if err != nil {
				t.Fatal(err)
			}
			s := w.h.m.lookup(ps.ID)
			g := s.current()
			if !heldSource(g.res) || g.res.Release.InfoHash != keptPlayHash {
				t.Fatalf("not the kept copy: %s (%q)", g.res.Release.ID, g.res.SelectionDetail)
			}
			head := make([]byte, 8)
			if _, err := g.src.ReadAt(head, 0); err != nil || string(head) != "ID=kept;" {
				t.Errorf("read %q, %v", head, err)
			}
			if ps.SegmentStart != tc.start {
				t.Errorf("starts at %s, want %s", ps.SegmentStart, tc.start)
			}
			if s.title.Key != epKey || s.title.Season != 1 || s.title.Episode != 1 {
				t.Errorf("the session is for %d, S%dE%d", s.title.Key, s.title.Season, s.title.Episode)
			}
			if reason := w.h.m.releaseIdentityRejection(t.Context(), g.res.Release, s.title); reason != "" {
				t.Errorf("playback's own check refuses it: %s", reason)
			}
			if n := w.rd.adds(); n != 0 {
				t.Errorf("%d adds", n)
			}
		})
	}
}

func TestKeptPlayThroughPlayback(t *testing.T) {
	t.Run("hit with a language wish", func(t *testing.T) {
		w := newKeptPlayWorld(t)
		_, g := w.open(t, owner, "")
		if !heldSource(g.res) || g.res.Release.ID != w.vault {
			t.Fatalf("not the kept copy: %s held=%t (%q)", g.res.Release.ID, heldSource(g.res), g.res.SelectionDetail)
		}
		if n := w.rd.adds(); n != 0 {
			t.Errorf("%d adds", n)
		}
	})
	t.Run("encoder busy: no copy race away from the kept copy", func(t *testing.T) {
		// The kept copy is HEVC, the device plays H.264 only and both video
		// encoder slots are taken: Plan would swap in the other release,
		// whose video copies, if the kept copy raced.
		var transcoder copySelectionTranscoder
		w := newKeptPlayWorld(t, func(h *harness, _ *Options) {
			h.engine.releases["kept"].Codec = "hevc"
			transcoder = copySelectionTranscoder{realDecideTranscoder: realDecideTranscoder{fakeTranscoder: h.tr}, occupiedVideoSlots: 2}
			h.testTranscode = transcoder
		})
		w.caps = core.ClientCaps{Protocol: "jellyfin", ClientID: "tv", Product: "Apple TV", Platform: "tvOS", Model: "AppleTV5,3",
			MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, Containers: []string{"mp4"}}
		// An earlier play of the other release leaves the search results
		// the race draws its alternates from.
		if _, earlier := w.open(t, friend, "other"); earlier.res.Release.ID != "other" {
			t.Fatalf("earlier play: %s", earlier.res.Release.ID)
		}
		var fetched atomic.Int64
		fetch := w.h.m.deps.FetchNZB
		w.h.m.deps.FetchNZB = func(ctx context.Context, rel core.Release) ([]byte, error) {
			fetched.Add(1)
			return fetch(ctx, rel)
		}
		ctx := t.Context()
		active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
		events := sessions.NewEventBus(nil, active)
		t.Cleanup(events.Close)
		broker, err := sessions.NewBroker(sessions.BrokerDeps{
			Playback: w.h.m, Transcoder: transcoder, Progress: copySelectionProgress{}, Events: events,
			ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
			BitrateLimit: func(*core.Viewer) int { return 0 },
			OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
			Lookup: func(ctx context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
				return w.h.catalog.Get(ctx, key)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { broker.Close(ctx) })
		plan, err := broker.Plan(ctx, frontend.PlanRequest{
			Viewer: owner, Device: core.Device{ID: "tv"}, Protocol: "jellyfin", Item: movieKey, Caps: w.caps,
			Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if plan.ReleaseID != w.vault {
			t.Fatalf("planned %q, want the kept copy (decision %+v)", plan.ReleaseID, plan.Decision)
		}
		if n := fetched.Load(); n != 0 {
			t.Errorf("%d alternates acquired", n)
		}
		if n := w.rd.adds(); n != 0 {
			t.Errorf("%d adds", n)
		}
	})
	t.Run("the link dies mid-stream: failover is ordinary Play", func(t *testing.T) {
		w := newKeptPlayWorld(t)
		s, g := w.open(t, owner, "")
		if !heldSource(g.res) {
			t.Fatalf("not the kept copy: %s", g.res.Release.ID)
		}
		w.rd.set(func(r *keptPlayRD) { r.gone, r.dead = true, true })
		next, err := w.h.m.failover(t.Context(), s, g, time.Minute, "the kept link died")
		if err != nil || next == nil || next.res == nil {
			t.Fatalf("failover: %v %+v", err, next)
		}
		// Playback leaves out the release that failed, by its id, as it does
		// for any release; the stage does not open the kept item again. Another
		// id of the same torrent is ordinary Play's to acquire.
		if heldSource(next.res) || next.res.Release.ID == w.vault {
			t.Fatalf("failover reopened the kept copy: %s", next.res.Release.ID)
		}
	})
	t.Run("ordinary play first, then the kept one: the newer kept link renews on its item", func(t *testing.T) {
		w := newKeptPlayWorld(t)
		_, ordinary := w.open(t, friend, w.vault)
		if heldSource(ordinary.res) {
			t.Fatal("the named release played as kept")
		}
		_, kept := w.open(t, owner, "")
		if !heldSource(kept.res) {
			t.Fatalf("not the kept copy: %s", kept.res.Release.ID)
		}
		w.rd.set(func(r *keptPlayRD) { r.gone, r.dead = true, true })
		readFar(t, kept)
		if n := w.rd.adds(); n != 0 {
			t.Errorf("%d adds from the kept stream's renewal", n)
		}
	})
	t.Run("kept play first, then an ordinary one: the newer ordinary link renews as ordinary", func(t *testing.T) {
		w := newKeptPlayWorld(t)
		_, kept := w.open(t, owner, "")
		if !heldSource(kept.res) {
			t.Fatalf("not the kept copy: %s", kept.res.Release.ID)
		}
		_, ordinary := w.open(t, friend, w.vault)
		w.rd.set(func(r *keptPlayRD) { r.gone, r.dead = true, true })
		readFar(t, ordinary)
		if n := w.rd.adds(); n == 0 {
			t.Error("the ordinary stream renewed as a kept one: it did not acquire the gone item again")
		}
	})
	t.Run("account replaced before the relink", func(t *testing.T) {
		w := newKeptPlayWorld(t)
		_, kept := w.open(t, owner, "")
		if !heldSource(kept.res) {
			t.Fatalf("not the kept copy: %s", kept.res.Release.ID)
		}
		cfg := w.cfg.Debrid
		cfg.Providers = []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "another-account", Enabled: true}}
		w.svc.UpdateConfig(cfg)
		w.rd.set(func(r *keptPlayRD) { r.dead = true })
		before := w.rd.total()
		readFar(t, kept)
		if n := w.rd.total() - before; n != 0 {
			t.Errorf("%d provider requests on the other account", n)
		}
		if n := w.rd.adds(); n != 0 {
			t.Errorf("%d adds", n)
		}
	})
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

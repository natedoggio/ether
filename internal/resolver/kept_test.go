package resolver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// failingIndexer fails the test on any search or fetch: a kept play must
// make none.
type failingIndexer struct{ t *testing.T }

func (f failingIndexer) Name() string { return "failing" }
func (f failingIndexer) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	f.t.Error("kept play searched an indexer")
	return nil, errors.New("no search expected")
}
func (f failingIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	f.t.Errorf("kept play fetched %s from an indexer", r.ID)
	return nil, errors.New("no fetch expected")
}

const (
	keptFilmName = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-TOP"
	keptFilmPath = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-TOP.mkv"
	keptFilmSize = int64(4000) << 20
)

// keptRD is a Real-Debrid account holding one finished item. It counts
// every request by method and path; adds are the requests that would
// place or change an item.
type keptRD struct {
	mu       sync.Mutex
	requests map[string]int
	// gone answers the item read as missing; dead fails every link renewal.
	gone, dead, auth bool
	status           string
	hash, path       string
	size             int64
	others           []vault.TorrentFile // the item's other files, listed after the bound one
}

func (r *keptRD) count(req string) {
	r.mu.Lock()
	r.requests[req]++
	r.mu.Unlock()
}

func (r *keptRD) adds() int {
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

func (r *keptRD) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.count(req.Method + " " + req.URL.Path)
		r.mu.Lock()
		gone, dead, auth, status, hash, path := r.gone, r.dead, r.auth, r.status, r.hash, r.path
		r.mu.Unlock()
		if status == "" {
			status = "downloaded"
		}
		if auth {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"bad_token","error_code":8}`)
			return
		}
		switch {
		case req.URL.Path == "/torrents":
			if gone {
				fmt.Fprint(w, "[]")
				return
			}
			fmt.Fprintf(w, `[{"id":"kept","hash":"%s","status":"%s","bytes":%d}]`, hash, status, r.size)
		case req.URL.Path == "/torrents/info/kept":
			if gone {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":"unknown_ressource","error_code":7}`)
				return
			}
			files := fmt.Sprintf(`{"id":1,"path":"/%s","bytes":%d,"selected":1}`, path, r.size)
			links := `"https://rd.example/d/video"`
			for i, f := range r.others {
				files += fmt.Sprintf(`,{"id":%d,"path":"/%s","bytes":%d,"selected":1}`, i+2, f.Path, f.Size)
				links += fmt.Sprintf(`,"https://rd.example/d/%d"`, i+2)
			}
			fmt.Fprintf(w, `{"id":"kept","hash":"%s","status":"%s","progress":100,"bytes":%d,"files":[%s],"links":[%s]}`,
				hash, status, r.size, files, links)
		case req.URL.Path == "/unrestrict/link":
			if dead {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"error":"hoster_unavailable","error_code":19}`)
				return
			}
			fmt.Fprintf(w, `{"download":"https://cdn.example/video","filesize":%d}`, r.size)
		case strings.HasPrefix(req.URL.Path, "/torrents/addMagnet"):
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"added"}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{}`)
		}
	})
}

// keptWorld is one node: a vault holding the kept torrent's record, a
// debrid account holding its item, and the Ready record for the title.
type keptWorld struct {
	t     *testing.T
	ctx   context.Context
	lib   vault.Store
	rd    *keptRD
	rd2   *keptRD // the second account, when there is one
	svc   *debrid.Service
	cfg   config.Config
	held  keep.Held
	title *core.Title
	opens atomic.Int32 // FetchHeld calls
	// notes are the kept-open notes Play handed over, "reason" or "" for
	// a clear, with the binding revision they name.
	notesMu sync.Mutex
	notes   []string
}

func (w *keptWorld) handed() []string {
	w.notesMu.Lock()
	defer w.notesMu.Unlock()
	return slices.Clone(w.notes)
}

type keptSetup struct {
	title    *core.Title
	name     string // the torrent's release name
	files    []vault.TorrentFile
	path     string // the bound file
	size     int64
	profile  string
	boundBy  keep.BoundBy
	cfg      func(*config.Config)
	noRecord bool // the vault holds no record of the torrent
	// second adds another account, first in provider order, whose
	// recorded item is gone: the record lists its route first.
	second  bool
	private bool // the vault entry is private
}

func filmSetup() keptSetup {
	return keptSetup{title: matrixTitle(), name: keptFilmName, files: []vault.TorrentFile{{Path: keptFilmPath, Size: keptFilmSize}},
		path: keptFilmPath, size: keptFilmSize, profile: "1080p", boundBy: keep.BoundByAdd}
}

func newKeptWorld(t *testing.T, setup keptSetup) *keptWorld {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	db := store.OpenTest(t)
	lib, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	w := &keptWorld{t: t, ctx: ctx, lib: lib, title: setup.title,
		rd: &keptRD{requests: map[string]int{}, hash: hashTop, path: setup.path, size: setup.size}}
	for _, f := range setup.files {
		if f.Path != setup.path {
			w.rd.others = append(w.rd.others, f)
		}
	}
	key := vault.TorrentKey(hashTop)
	var crc int64
	if !setup.noRecord {
		r := core.Release{ID: "leader", GUID: "leader", IndexerID: "ix", Indexer: "fake", Name: setup.name, InfoHash: hashTop,
			Protocol: core.ProtocolTorrent, Size: setup.size, PubDate: time.Now().Add(-30 * 24 * time.Hour), Grabs: 10, Private: setup.private}
		put := vault.TorrentRecord(r, setup.files, nil)
		put.Year, put.Season, put.Episode = setup.title.Year, setup.title.Season, setup.title.Episode
		if key, err = lib.Put(ctx, put); err != nil {
			t.Fatal(err)
		}
		if _, crc, err = vault.ReadTorrentFrame(ctx, lib, key); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(w.rd.handler(t))
	t.Cleanup(srv.Close)
	w.cfg = testCfg()
	w.cfg.Debrid = config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "fixture", Enabled: true}}}
	urls := map[string]string{"fixture": srv.URL}
	if setup.second {
		w.rd2 = &keptRD{requests: map[string]int{}, hash: hashTop, path: setup.path, size: setup.size, gone: true}
		srv2 := httptest.NewServer(w.rd2.handler(t))
		t.Cleanup(srv2.Close)
		urls["fixture-2"] = srv2.URL
		w.cfg.Debrid.Providers = append([]config.DebridProvider{{ID: "rd2", Kind: config.DebridRealDebrid, APIKey: "fixture-2", Enabled: true}}, w.cfg.Debrid.Providers...)
	}
	if setup.cfg != nil {
		setup.cfg(&w.cfg)
	}
	w.svc = debrid.NewService(w.cfg.Debrid, debrid.Options{NewProvider: func(c config.DebridProvider, o debrid.ProviderOptions) (debrid.Provider, error) {
		o.BaseURL, o.PollInterval = urls[c.APIKey], time.Millisecond
		return debrid.NewProvider(c, o)
	}})
	t.Cleanup(w.svc.Close)
	w.held = keep.Held{KeepID: 1, KeepRevision: 1, BindingRevision: 1, TitleKey: setup.title.Key, Slot: keep.AutoSlot, Profile: setup.profile,
		HoldID: 1, ReleaseID: "leader", VaultKey: string(key), InfoHash: hashTop, FilePath: setup.path, FileSize: setup.size,
		PayloadCRC: crc, BoundBy: setup.boundBy,
		Routes: []keep.HeldRoute{{ProviderID: "rd", AccountFP: "acct", CredentialFP: w.svc.KeepCredentials()["rd"], ItemID: "kept", Status: keep.RoutePresent}}}
	if setup.second {
		w.held.Routes = append([]keep.HeldRoute{{ProviderID: "rd2", AccountFP: "acct-2", CredentialFP: w.svc.KeepCredentials()["rd2"], ItemID: "kept", Status: keep.RoutePresent}}, w.held.Routes...)
	}
	return w
}

// resolver builds Play on this node. A nil record is a node without Keep;
// inner answers searches.
func (w *keptWorld) resolver(record *keep.Held, inner core.Indexer, more ...func(*Options)) *Service {
	opts := Options{Vault: w.lib}
	for _, f := range more {
		f(&opts)
	}
	if record != nil {
		held := *record
		opts.KeptCopy = func(k core.RatingKey) (keep.Held, bool) { return held, k == held.TitleKey }
		opts.KeptCredentials = w.svc.KeepCredentials
		opts.KeptNote = func(h keep.Held, reason string) {
			w.notesMu.Lock()
			w.notes = append(w.notes, fmt.Sprintf("%d/%d:%s", h.KeepID, h.BindingRevision, reason))
			w.notesMu.Unlock()
		}
		fetch := debrid.NewIndexer(failingIndexer{w.t}, w.svc).FetchHeld
		opts.FetchHeld = func(ctx context.Context, rel core.Release, item debrid.HeldItem) ([]byte, error) {
			w.opens.Add(1)
			return fetch(ctx, rel, item)
		}
	}
	s := New(debrid.NewIndexer(inner, w.svc), fakeHealth{}, nil, w.cfg, opts)
	w.t.Cleanup(func() { _ = s.Close() })
	return s
}

func (w *keptWorld) play(s *Service, ctx context.Context, caps core.ClientCaps, user *core.User) (*core.Resolution, error) {
	return s.Resolve(core.WithExplicitPlay(ctx), core.ResolveRequest{Title: w.title, Client: caps, User: user})
}

// keptOther is the usenet release ordinary Play finds when it searches.
func keptOther() core.Release {
	return rel("other", "The.Signal.1999.1080p.BluRay.x264-OTHER", 8000)
}

// keptSignature is what an ordinary Play is compared by: its answer and
// the trace it leaves. A candidate's attempt is compared where Play's
// decision fixes it: the winner and a candidate turned away. An unchosen
// candidate checked alongside the winner is marked attempted only when its
// check reported before the winner settled, which is scheduling, so for it
// only its id and reason count. The winner itself is still read from a
// wall clock: a lead stalled more than a second past a ready backup loses
// to it on either run.
func keptSignature(s *Service, res *core.Resolution, err error) string {
	var b strings.Builder
	if err != nil {
		fmt.Fprintf(&b, "err=%v ", err)
	}
	if res != nil {
		fmt.Fprintf(&b, "release=%s detail=%q alternates=%d ", res.Release.ID, res.SelectionDetail, len(res.Alternates))
	}
	if traces := s.Traces(); len(traces) > 0 {
		tr := traces[0]
		fmt.Fprintf(&b, "winner=%s discovery=%v candidates=[", tr.Winner, tr.Discovery)
		for _, c := range tr.Candidates {
			attempted := fmt.Sprint(c.Attempted)
			if c.ReleaseID != tr.Winner && !c.Rejected && c.Reason == "" {
				attempted = "-"
			}
			fmt.Fprintf(&b, "%s:%s:%s ", c.ReleaseID, c.Reason, attempted)
		}
		b.WriteString("]")
	}
	return b.String()
}

func phoneCaps() core.ClientCaps {
	return core.ClientCaps{Product: "Plex for iOS", Platform: "iOS", Device: "iPhone", MaxHeight: 1080,
		VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"}}
}

func packSetup() keptSetup {
	files := []vault.TorrentFile{}
	for e := 1; e <= 4; e++ {
		files = append(files, vault.TorrentFile{Path: fmt.Sprintf("Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-TOP/Boundary.Bay.S01E%02d.1080p.WEB-DL.DDP5.1.H.264-TOP.mkv", e), Size: 2000 << 20})
	}
	return keptSetup{title: episodeTitle(), name: "Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-TOP", files: files,
		path: files[2].Path, size: files[2].Size, profile: "1080p", boundBy: keep.BoundByAdd}
}

// audioWish is the AudioSearch playback installs for a viewer's language,
// with confirmed evidence wanted when preference is set.
func audioWish(knownWrong func(core.Release) bool, preference func(core.Release, core.MediaInfo) core.AudioEvidence) func(context.Context, *keptWorld) context.Context {
	return func(ctx context.Context, _ *keptWorld) context.Context {
		ctx, search := core.WithAudioSearch(ctx, knownWrong)
		if preference != nil {
			search.SetPreference(preference)
		}
		return ctx
	}
}

func preferStereo(c *config.Config) {
	for i := range c.Quality.Profiles {
		c.Quality.Profiles[i].ThreeDMode = core.ThreeDPrefer
	}
}

func belowCutoff(s *keptSetup) {
	s.name = "The.Signal.1999.720p.WEB-DL.DDP5.1.H.264-TOP"
	s.path = s.name + ".mkv"
	s.files = []vault.TorrentFile{{Path: s.path, Size: s.size}}
}

type keptRow struct {
	name   string
	setup  func(*keptSetup)
	record func(*keep.Held)
	// node changes this node's state before Play (both runs where it is
	// Play state; the test run alone where it is the provider or vault).
	node func(*keptWorld)
	// play changes each resolver before Play: the same for both runs.
	play func(*Service, *keptWorld)
	ctx  func(context.Context, *keptWorld) context.Context
	caps core.ClientCaps
	req  func(*core.ResolveRequest)
	// hit: the kept copy plays. Otherwise fell names the reason counted
	// ("" when the stage does not run), and opened that an open was made:
	// the control run then carries the same exclusion.
	hit    bool
	fell   string
	opened bool
	failed string // the open's counted reason (openFailed), when it opened
	// noted is the note handed over for the binding revision: a reason
	// that says something about the copy itself; empty: none.
	noted string
	// inner wraps the indexer ordinary Play searches.
	inner func(core.Indexer) core.Indexer
}

func keptRows() []keptRow {
	pin := func(r core.Release, fallback bool) func(*Service, *keptWorld) {
		return func(s *Service, w *keptWorld) {
			if _, err := s.PinWithFallback(w.ctx, w.title.Key, "The Signal", r, "", fallback); err != nil {
				w.t.Fatal(err)
			}
		}
	}
	pinOther := func(fallback bool) func(*Service, *keptWorld) { return pin(keptOther(), fallback) }

	rdState := func(f func(*keptRD)) func(*keptWorld) { return func(w *keptWorld) { f(w.rd) } }
	return []keptRow{
		{name: "ready film", hit: true},
		{name: "ready episode in a pack", setup: func(s *keptSetup) { *s = packSetup() }, hit: true},
		{name: "phone client, nothing cached", caps: phoneCaps(), hit: true},
		{name: "language wish the copy fits", ctx: audioWish(func(core.Release) bool { return false }, nil), hit: true},
		{name: "first account's item gone, second serves", setup: func(s *keptSetup) { s.second = true }, hit: true},
		{name: "hand pick below cutoff", setup: func(s *keptSetup) { belowCutoff(s); s.boundBy = keep.BoundByPick }, hit: true},

		{name: "automatic below cutoff", setup: belowCutoff, fell: "cutoff"},
		{name: "hand pick the device cannot play", setup: func(s *keptSetup) {
			s.name = "The.Signal.1999.1080p.WEB-DL.DDP5.1.x265-TOP"
			s.path = s.name + ".mkv"
			s.files = []vault.TorrentFile{{Path: s.path, Size: s.size}}
			s.boundBy = keep.BoundByPick
			s.cfg = func(c *config.Config) { c.Transcode.VideoTranscoding = "off" }
		}, fell: "rank"},
		{name: "nothing kept", record: func(h *keep.Held) { h.TitleKey = core.MovieKey(1) }, fell: "miss"},
		{name: "other profile", record: func(h *keep.Held) { h.Profile = "4K" }, fell: "profile"},
		// A pin answers before the stage; a preferred pin that cannot play
		// lets ranking run, and the stage still yields to it.
		{name: "strict pin", play: pinOther(false)},
		{name: "preferred pin", play: pinOther(true)},
		{name: "preferred pin that cannot play", play: func(s *Service, w *keptWorld) {
			pinOther(true)(s, w)
			s.con.mu.Lock() // the stored release turns out executable when fetched
			p := s.con.pins[w.title.Key]
			p.Release.ExecutablePayload = true
			s.con.pins[w.title.Key] = p
			s.con.mu.Unlock()
		}, fell: "pinned"},
		{name: "credential rotated, no event", record: func(h *keep.Held) { h.Routes[0].CredentialFP = "earlier" }, fell: "account"},
		{name: "no route", record: func(h *keep.Held) { h.Routes = nil }, fell: "account"},
		{name: "proof changed", record: func(h *keep.Held) { h.PayloadCRC++ }, fell: "proof"},
		{name: "entry dead", node: func(w *keptWorld) {
			if err := w.lib.MarkHealth(w.ctx, vault.TorrentKey(hashTop), vault.HealthDead); err != nil {
				w.t.Fatal(err)
			}
		}, fell: "proof"},
		{name: "no record in the vault", setup: func(s *keptSetup) { s.noRecord = true }, record: func(h *keep.Held) {
			h.VaultKey, h.PayloadCRC = string(vault.TorrentKey(hashTop)), 1
		}, fell: "proof"},
		// Keep's chooser on the item's complete list decides the file.
		{name: "recorded path another episode", setup: func(s *keptSetup) {
			*s = packSetup()
			s.path, s.size = s.files[1].Path, s.files[1].Size
		}, fell: "open", opened: true, failed: "not-chosen", noted: "not-chosen"},
		{name: "film bound to its extras", setup: func(s *keptSetup) {
			s.files = []vault.TorrentFile{{Path: "Extras/Behind.The.Scenes.mkv", Size: 3000 << 20}, {Path: s.path, Size: s.size}}
			s.path, s.size = s.files[0].Path, s.files[0].Size
		}, fell: "open", opened: true, failed: "not-chosen", noted: "not-chosen"},
		{name: "marked failed under the bound id", play: func(s *Service, w *keptWorld) {
			if err := s.MarkBad(w.ctx, "leader", "test"); err != nil {
				w.t.Fatal(err)
			}
		}, fell: "gate"},
		{name: "marked failed under the vault id", play: func(s *Service, w *keptWorld) {
			if err := s.MarkBad(w.ctx, "vault-bt:"+hashTop, "test"); err != nil {
				w.t.Fatal(err)
			}
		}, fell: "rank"}, // ranking already drops it
		{name: "a prepared copy is playing", ctx: func(ctx context.Context, w *keptWorld) context.Context {
			return context.WithValue(ctx, preparedAutoKey{}, &core.Resolution{Title: w.title.Key, Release: keptOther(), NZB: []byte("nzb:other")})
		}, fell: "playing"},
		{name: "version pick", req: func(r *core.ResolveRequest) { r.Prefer, r.PreferredOnly = "other", true }},
		{name: "failover retry", req: func(r *core.ResolveRequest) { r.ExcludeReleases = []core.Release{keptOther()} }},
		{name: "item gone", node: rdState(func(r *keptRD) { r.gone = true }), fell: "open", opened: true, failed: "gone", noted: "gone"},
		{name: "link refused", node: rdState(func(r *keptRD) { r.dead = true }), fell: "open", opened: true, failed: "unavailable"},
		{name: "item names another hash", node: rdState(func(r *keptRD) { r.hash = strings.Repeat("c", 40) }), fell: "open", opened: true, failed: "other-item", noted: "other-item"},
		{name: "item not finished", node: rdState(func(r *keptRD) { r.status = "downloading" }), fell: "open", opened: true, failed: "not-ready", noted: "not-ready"},
		{name: "file missing from the item", node: rdState(func(r *keptRD) { r.path = "other.mkv" }), fell: "open", opened: true, failed: "file-missing", noted: "file-missing"},
		{name: "account refuses the key", node: rdState(func(r *keptRD) { r.auth = true }), fell: "open", opened: true, failed: "auth"},
		// The request rule shared with the other known-copy exits.
		{name: "codec wish", req: func(r *core.ResolveRequest) { r.PreferVideoCodec = "hevc" }},
		// Under Prefer 3D a saved title choice is tried after discovery, so
		// the stage is reached with it; the kept copy here is 3D.
		{name: "saved title choice", setup: func(s *keptSetup) {
			s.name = "The.Signal.1999.1080p.3D.HSBS.BluRay.x264-TOP"
			s.path = s.name + ".mkv"
			s.files = []vault.TorrentFile{{Path: s.path, Size: s.size}}
			s.cfg = preferStereo
		}, play: func(s *Service, w *keptWorld) {
			if err := s.RecordViewerChoice(w.ctx, 7, w.title, keptOther().ID, keptOther(), nil); err != nil {
				w.t.Fatal(err)
			}
		}, req: func(r *core.ResolveRequest) { r.User = &core.User{ID: 7} }},
		{name: "title access denied", play: func(s *Service, w *keptWorld) {
			s.SetCachedCopyPlayback(nil, func(context.Context, *core.User, *core.Title) bool { return false }, nil, nil)
		}, fell: "access"},
		// The copy is judged: each row ends in the rule it names.
		{name: "retry after the copy's audio was found wrong", ctx: func(ctx context.Context, w *keptWorld) context.Context {
			ctx, search := core.WithAudioSearch(ctx, func(core.Release) bool { return true })
			search.Start()
			return ctx
		}, fell: "rank"},
		{name: "verified language wish, copy unconfirmed", ctx: audioWish(func(core.Release) bool { return false },
			func(core.Release, core.MediaInfo) core.AudioEvidence { return core.AudioUnknown }), fell: "gate"},
		{name: "conversion off, copy unprobed", setup: func(s *keptSetup) {
			s.cfg = func(c *config.Config) { c.Transcode.VideoTranscoding = "off" }
		}, fell: "gate"},
		{name: "Prefer 3D, a 2D copy", setup: func(s *keptSetup) { s.cfg = preferStereo }, fell: "gate"},
		{name: "a local file of the title", inner: func(inner core.Indexer) core.Indexer {
			return localFileIndexer{Indexer: inner, local: []core.Release{{ID: "local-file:1", GUID: "local-file:1", Name: "The.Signal.1999.1080p.BluRay.x264-HOME", Size: 8000 << 20}}}
		}, fell: "local"},
		// The viewer's series choice (another episode, 720p) does not take
		// the 1080p pack.
		{name: "series choice of another height", setup: func(s *keptSetup) {
			*s = packSetup()
			s.title.ShowKey = core.ShowKey(1396)
		}, play: func(s *Service, w *keptWorld) {
			other := *w.title
			other.Key, other.Episode = core.EpisodeKey(1396, 1, 1), 1
			if err := s.RecordViewerChoice(w.ctx, 7, &other, "ep1", rel("ep1", "Boundary.Bay.S01E01.720p.WEB-DL.H.264-ELSE", 900), nil); err != nil {
				w.t.Fatal(err)
			}
		}, req: func(r *core.ResolveRequest) { r.User = &core.User{ID: 7} }, fell: "show-choice"},
		{name: "identity refused", ctx: func(ctx context.Context, _ *keptWorld) context.Context {
			return core.WithPlaybackIdentityCheck(ctx, func(context.Context, *core.Title, core.Release, []byte) error { return errors.New("another title") })
		}, fell: "open", failed: "identity", noted: "identity"},
		// The scoped viewer the copy is judged for wants French subtitles,
		// which the kept copy does not carry.
		{name: "scoped viewer wants subtitles", setup: func(s *keptSetup) {
			s.cfg = func(c *config.Config) {
				for i := range c.Quality.Profiles {
					if c.Quality.Profiles[i].CustomFormatScores == nil {
						c.Quality.Profiles[i].CustomFormatScores = map[string]int{}
					}
					c.Quality.Profiles[i].CustomFormatScores[core.FormatViewerSubtitles] = 50
				}
			}
		}, play: func(s *Service, _ *keptWorld) {
			s.SetCachedCopyPlayback(nil, nil, nil, func(_ context.Context, req core.ResolveRequest) (*core.User, error) {
				return &core.User{ID: 7, SubtitleLanguages: []string{"fr"}}, nil
			})
		}, fell: "cutoff"},
	}
}

// TestKeptPlay: a Ready kept title plays its kept copy with no search and
// no add; every other case plays exactly as Play does without Keep.
func TestKeptPlay(t *testing.T) {
	for _, row := range keptRows() {
		t.Run(row.name, func(t *testing.T) {
			setup := filmSetup()
			if row.setup != nil {
				row.setup(&setup)
			}
			caps := row.caps
			if caps.Product == "" {
				caps = webCaps()
			}
			run := func(kept bool) (*keptWorld, *Service, string, *core.Resolution) {
				w := newKeptWorld(t, setup)
				record := w.held
				if row.record != nil {
					row.record(&record)
				}
				var inner core.Indexer = failingIndexer{t}
				if !row.hit {
					inner = &fakeIndexer{releases: []core.Release{keptOther()}}
				}
				if row.inner != nil {
					inner = row.inner(inner)
				}
				var s *Service
				if kept {
					s = w.resolver(&record, inner)
					if row.node != nil {
						row.node(w)
					}
				} else {
					s = w.resolver(nil, inner)
					if row.node != nil && row.fell != "open" {
						row.node(w)
					}
				}
				if row.play != nil {
					row.play(s, w)
				}
				ctx := w.ctx
				if row.ctx != nil {
					ctx = row.ctx(ctx, w)
				}
				// A failed open (with or without asking the provider)
				// keeps the release out of the rest of the pass.
				if !kept && row.fell == "open" {
					excluded, ok := s.keptRelease(ctx, s.searchRequest(ctx, w.title), w.held)
					if !ok {
						t.Fatal("control: the kept release does not build")
					}
					ctx = withKeptExcluded(ctx, excluded)
				}
				req := core.ResolveRequest{Title: w.title, Client: caps}
				if row.req != nil {
					row.req(&req)
				}
				res, err := s.Resolve(core.WithExplicitPlay(ctx), req)
				return w, s, keptSignature(s, res, err), res
			}
			w, s, got, res := run(true)
			status := s.KeptPlayStatus()
			// The note is handed over only for a reason about the copy, on
			// the record's binding revision; a hit with no note hands none.
			var want []string
			if row.noted != "" {
				want = []string{fmt.Sprintf("%d/%d:%s", w.held.KeepID, w.held.BindingRevision, row.noted)}
			}
			if handed := w.handed(); !slices.Equal(handed, want) {
				t.Errorf("notes handed %q, want %q", handed, want)
			}
			if row.hit {
				if res == nil {
					t.Fatalf("no kept play: %s", got)
				}
				p, err := debrid.DecodePayload(res.NZB)
				if err != nil || !p.Held || p.TorrentID != "kept" || !strings.EqualFold(p.InfoHash, hashTop) || p.Path != "/"+setup.path {
					t.Fatalf("payload %+v %v", p, err)
				}
				if tr := s.Traces()[0]; !slices.ContainsFunc(tr.Discovery, func(d DiscoveryTrace) bool { return d.Path == "kept" }) {
					t.Errorf("trace %v", tr.Discovery)
				}
				if status["served"] != int64(1) {
					t.Errorf("status %v", status)
				}
			} else {
				_, _, want, _ := run(false)
				if got != want {
					t.Errorf("not the ordinary Play:\n kept    %s\n without %s", got, want)
				}
				// Only an open asks the provider anything for the stage.
				if n := w.opens.Load(); row.opened != (n > 0) {
					t.Errorf("%d opens", n)
				}
				switch fell := status["fellThrough"].(map[string]int64); {
				case row.fell == "miss" && status["miss"] != int64(1),
					row.fell == "" && (status["hit"] != int64(0) || status["miss"] != int64(0)),
					row.fell != "" && row.fell != "miss" && fell[row.fell] != 1:
					t.Errorf("status %v, want %q", status, row.fell)
				}
				failed := status["openFailed"].(map[string]int64)
				for reason, n := range failed {
					if want := int64(0); reason == row.failed {
						want = 1
						if n != want {
							t.Errorf("openFailed %v, want one %q", failed, row.failed)
						}
					} else if n != want {
						t.Errorf("openFailed %v, want one %q", failed, row.failed)
					}
				}
			}
			if n := w.rd.adds(); n != 0 {
				t.Errorf("%d adds", n)
			}
			if w.rd2 != nil {
				if n := w.rd2.adds(); n != 0 {
					t.Errorf("%d adds on the second account", n)
				}
				if row.hit && (w.opens.Load() != 2 || w.rd2.requests["GET /torrents/info/kept"] != 1) {
					t.Errorf("opens %d, second account %v", w.opens.Load(), w.rd2.requests)
				}
			}
		})
	}
}

// TestKeptPlayViewers: the record is per title, so the keeper and another
// viewer allowed the title both play the kept copy.
func TestKeptPlayViewers(t *testing.T) {
	w := newKeptWorld(t, filmSetup())
	s := w.resolver(&w.held, failingIndexer{t})
	for _, u := range []*core.User{{ID: 1, IsOwner: true}, {ID: 2}} {
		res, err := w.play(s, w.ctx, webCaps(), u)
		if err != nil {
			t.Fatal(u.ID, err)
		}
		if p, err := debrid.DecodePayload(res.NZB); err != nil || !p.Held {
			t.Fatalf("%d: payload %+v %v", u.ID, p, err)
		}
	}
	if st := s.KeptPlayStatus(); st["served"] != int64(2) {
		t.Errorf("status %v", st)
	}
	if n := w.rd.adds(); n != 0 {
		t.Errorf("%d adds", n)
	}
}

// switchIndexer fails the test on any call until searches are allowed.
type switchIndexer struct {
	failingIndexer
	allow atomic.Bool
	inner fakeIndexer
}

func (x *switchIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	if !x.allow.Load() {
		return x.failingIndexer.Search(ctx, req)
	}
	return x.inner.Search(ctx, req)
}

func (x *switchIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if !x.allow.Load() {
		return x.failingIndexer.FetchNZB(ctx, r)
	}
	return x.inner.FetchNZB(ctx, r)
}

// TestKeptPlayLinkDies: the kept copy's link dies right after the open.
// Its renewal asks only its own item and fails as any dead link does; the
// failover then re-resolves with the content excluded, as ordinary Play.
// Nothing is added on the way.
func TestKeptPlayLinkDies(t *testing.T) {
	w := newKeptWorld(t, filmSetup())
	idx := &switchIndexer{failingIndexer: failingIndexer{t}, inner: fakeIndexer{releases: []core.Release{keptOther()}}}
	s := w.resolver(&w.held, idx)
	res, err := w.play(s, w.ctx, webCaps(), nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := debrid.DecodePayload(res.NZB)
	if err != nil || !p.Held {
		t.Fatalf("payload %+v %v", p, err)
	}
	w.rd.mu.Lock()
	w.rd.dead = true
	before := fmt.Sprint(w.rd.requests)
	w.rd.mu.Unlock()
	if _, err := w.svc.Refresh(w.ctx, p, true); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("renewal: %v", err)
	}
	w.rd.mu.Lock()
	after := w.rd.requests
	w.rd.mu.Unlock()
	if after["POST /unrestrict/link"] < 2 || after["GET /torrents"] != 0 || w.rd.adds() != 0 {
		t.Errorf("renewal asked beyond its item: before %s after %v", before, after)
	}
	idx.allow.Store(true)
	again, err := s.Resolve(core.WithExplicitPlay(w.ctx), core.ResolveRequest{Title: w.title, Client: webCaps(), ExcludeReleases: []core.Release{res.Release}})
	if err != nil || again.Release.ID != "other" {
		t.Fatalf("failover: %v %v", again, err)
	}
	if n := w.rd.adds(); n != 0 {
		t.Errorf("%d adds", n)
	}
}

// TestKeptPlayReprobe: an offline-root reprobe is a new resolve and starts
// clean: the failed kept open of the first resolve is not carried into it,
// so the stage opens the item once more; neither open adds anything.
func TestKeptPlayReprobe(t *testing.T) {
	w := newKeptWorld(t, filmSetup())
	w.rd.gone = true
	var reprobes atomic.Int32
	s := w.resolver(&w.held, &fakeIndexer{}, func(o *Options) {
		o.OfflineLocalFile = func(context.Context, core.SearchRequest, bool) (bool, bool) {
			return false, reprobes.Add(1) == 1
		}
	})
	_, _ = w.play(s, w.ctx, webCaps(), nil)
	if reprobes.Load() != 1 {
		t.Fatalf("%d reprobes: the request did not run again", reprobes.Load())
	}
	status := s.KeptPlayStatus()
	if n := w.opens.Load(); n != 2 || status["openFailed"].(map[string]int64)["gone"] != 2 {
		t.Errorf("%d opens, status %v: the reprobe carried the first resolve's kept failure", n, status)
	}
	if n := w.rd.adds(); n != 0 {
		t.Errorf("%d adds", n)
	}
}

// localFileIndexer lists native local files of the title next to inner.
type localFileIndexer struct {
	core.Indexer
	local []core.Release
}

func (x localFileIndexer) NativeLocalFileReleases(context.Context, core.SearchRequest) []core.Release {
	return x.local
}

// TestKeptExcluded: after a failed kept open the request keeps out the
// release itself, by id or by torrent; a release that only shares the name
// is another copy and stays eligible.
func TestKeptExcluded(t *testing.T) {
	hash := strings.Repeat("c", 40)
	failed := core.Release{ID: "vault-bt:" + hash, Name: keptFilmName, InfoHash: hash, Protocol: core.ProtocolTorrent}
	ctx := withKeptExcluded(context.Background(), failed)
	for _, row := range []struct {
		name string
		rel  core.Release
		want bool
	}{
		{"the release itself", failed, true},
		{"the release id, its hash not known", core.Release{ID: failed.ID, Name: "Other.Name", Protocol: core.ProtocolTorrent}, true},
		{"the torrent under the indexer's id", core.Release{ID: "leader", Name: "Other.Name", InfoHash: strings.ToUpper(hash), Protocol: core.ProtocolTorrent}, true},
		{"a Usenet post of the same name", core.Release{ID: "nzb", Name: keptFilmName, Protocol: core.ProtocolUsenet}, false},
		{"another torrent of the same name", core.Release{ID: "t2", Name: keptFilmName, InfoHash: strings.Repeat("d", 40), Protocol: core.ProtocolTorrent}, false},
	} {
		if got := keptExcluded(ctx, row.rel); got != row.want {
			t.Errorf("%s: excluded=%t", row.name, got)
		}
	}
	if keptExcluded(context.Background(), failed) {
		t.Error("excluded without a failed kept open")
	}
}

// TestKeptPlaySameNameStaysEligible: the kept item is gone; a Usenet post
// with the kept release's name is another copy, and the same request plays
// it.
func TestKeptPlaySameNameStaysEligible(t *testing.T) {
	w := newKeptWorld(t, filmSetup())
	w.rd.gone = true
	same := rel("samename", keptFilmName, keptFilmSize>>20)
	s := w.resolver(&w.held, &fakeIndexer{releases: []core.Release{same}})
	res, err := w.play(s, w.ctx, webCaps(), nil)
	if err != nil || res == nil || res.Release.ID != "samename" {
		t.Fatalf("the same-name post did not play: %v %+v", err, res)
	}
	if n := w.opens.Load(); n != 1 {
		t.Errorf("%d opens", n)
	}
	if n := w.rd.adds(); n != 0 {
		t.Errorf("%d adds", n)
	}
}

// TestKeptReleasePrivateIsTheLibrarys: the kept release is private exactly
// when the library's own release of the vault entry is, so a held payload
// and an ordinary payload of that release (both take the release's Private)
// agree.
func TestKeptReleasePrivateIsTheLibrarys(t *testing.T) {
	for _, private := range []bool{false, true} {
		setup := filmSetup()
		setup.private = private
		w := newKeptWorld(t, setup)
		s := w.resolver(&w.held, failingIndexer{t})
		sreq := s.searchRequest(w.ctx, w.title)
		kept, ok := s.keptRelease(w.ctx, sreq, w.held)
		if !ok {
			t.Fatal("the kept release does not build")
		}
		var tr Trace
		library, _, _, err := s.libraryCandidates(w.ctx, core.ResolveRequest{Title: w.title, Client: webCaps()}, sreq, core.QualityProfile{Name: "1080p", Language: "any"}, "fp", &tr, true)
		i := slices.IndexFunc(library, func(r core.Release) bool { return r.ID == kept.ID })
		if err != nil || i < 0 {
			t.Fatalf("library: %v %v", err, library)
		}
		if kept.Private != private || library[i].Private != private {
			t.Errorf("entry private=%t: kept %t, library %t", private, kept.Private, library[i].Private)
		}
	}
}

// TestKeptNoteReasons: every outcome of a kept open is classified, and only
// those about the recorded copy itself write a note. Time, an unsupported
// kind, the account's key and anything else unavailable (pauses, breakers,
// removals, provider errors) say nothing about the copy.
func TestKeptNoteReasons(t *testing.T) {
	want := map[string]bool{
		"gone": true, "file-missing": true, "other-item": true, "not-ready": true, "not-selected": true, "ambiguous": true,
		"not-chosen": true, "wrong-file": true, "refused": true, "link": true, keptIdentity: true,
		"time": false, "unsupported": false, "auth": false, "unavailable": false,
	}
	for _, r := range append(slices.Clone(debrid.HeldOpenReasons), keptIdentity) {
		w, ok := want[r]
		if !ok {
			t.Errorf("open reason %q has no class here: classify it", r)
		}
		if got, ok := keptNoted[r]; !ok || got != w {
			t.Errorf("%q: notes %v (classified %v), want %v", r, got, ok, w)
		}
	}
	if len(keptNoted) != len(debrid.HeldOpenReasons)+1 {
		t.Errorf("keptNoted classifies %d reasons, the open has %d", len(keptNoted), len(debrid.HeldOpenReasons)+1)
	}
}

// TestKeptNoteRoutes: over several routes the first reason about the copy
// is noted, and outcomes that say nothing about the copy are passed over;
// a note the record already carries is not handed again, another reason
// replaces it, and a kept play that opens clears it.
func TestKeptNoteRoutes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record string // the note the record already carries
		first  func(*keptRD)
		second func(*keptRD)
		want   string // "-": nothing handed
	}{
		{"first gone, second refuses the key", "", nil, func(r *keptRD) { r.auth = true }, "gone"},
		{"first refuses the key, second gone", "", func(r *keptRD) { r.gone, r.auth = false, true }, func(r *keptRD) { r.gone = true }, "gone"},
		{"both refuse the key", "", func(r *keptRD) { r.gone, r.auth = false, true }, func(r *keptRD) { r.auth = true }, "-"},
		{"first gone, second link renewal unavailable", "", nil, func(r *keptRD) { r.dead = true }, "gone"},
		{"first gone, second names another hash", "", nil, func(r *keptRD) { r.hash = strings.Repeat("c", 40) }, "gone"},
		{"first names another hash, second gone", "", func(r *keptRD) { r.gone, r.hash = false, strings.Repeat("c", 40) }, func(r *keptRD) { r.gone = true }, "other-item"},
		{"the record carries the same note", "gone", nil, func(r *keptRD) { r.gone = true }, "-"},
		{"the record carries another note", "refused", nil, func(r *keptRD) { r.gone = true }, "gone"},
		{"the record carries a note and the copy opens", "gone", nil, nil, ""},
		{"no note and the copy opens", "", nil, nil, "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := filmSetup()
			setup.second = true
			w := newKeptWorld(t, setup)
			if tc.first != nil {
				tc.first(w.rd2)
			}
			if tc.second != nil {
				tc.second(w.rd)
			}
			record := w.held
			record.OpenFailed = tc.record
			s := w.resolver(&record, &fakeIndexer{releases: []core.Release{keptOther()}})
			_, _ = w.play(s, w.ctx, webCaps(), nil)
			var want []string
			if tc.want != "-" {
				want = []string{fmt.Sprintf("%d/%d:%s", record.KeepID, record.BindingRevision, tc.want)}
			}
			if got := w.handed(); !slices.Equal(got, want) {
				t.Errorf("notes handed %q, want %q", got, want)
			}
		})
	}
}

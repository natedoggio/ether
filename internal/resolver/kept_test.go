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
	"github.com/braedonsaunders/ether/internal/releaseparse"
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
	// again: an add gets the torrent back at once, as item "added".
	gone, dead, auth, again bool
	status                  string // of the item "kept"; empty is finished
	hash, path              string
	size                    int64
	others                  []vault.TorrentFile // the item's other files, listed after the bound one

	another bool // the account holds a second finished item of it, "other"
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
		gone, dead, auth, again, another, status, hash, path := r.gone, r.dead, r.auth, r.again, r.another, r.status, r.hash, r.path
		r.mu.Unlock()
		state := func(id string) string {
			if id != "kept" || status == "" {
				return "downloaded"
			}
			return status
		}
		if auth {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"bad_token","error_code":8}`)
			return
		}
		switch {
		case req.URL.Path == "/torrents":
			var items []string
			for id, held := range map[string]bool{"kept": !gone, "other": another} {
				if held {
					items = append(items, fmt.Sprintf(`{"id":"%s","hash":"%s","status":"%s","bytes":%d}`, id, hash, state(id), r.size))
				}
			}
			fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
		case req.URL.Path == "/torrents/info/kept", again && req.URL.Path == "/torrents/info/added", another && req.URL.Path == "/torrents/info/other":
			id := strings.TrimPrefix(req.URL.Path, "/torrents/info/")
			if gone && id == "kept" {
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
			fmt.Fprintf(w, `{"id":"%s","hash":"%s","status":"%s","progress":100,"bytes":%d,"files":[%s],"links":[%s]}`,
				id, hash, state(id), r.size, files, links)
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
		case again && req.URL.Path == "/torrents/selectFiles/added":
			w.WriteHeader(http.StatusNoContent)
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
	late  bool         // a kept open has no time left
	opens atomic.Int32 // FetchHeld calls
	heard []int32      // for each open Play told of, the FetchHeld calls before it
	// notes are the outcomes Play handed over, the reason or "" for a copy
	// that opened, with the binding revision they name.
	notesMu sync.Mutex
	notes   []string
	// renumbered are the titles Play said are kept for another episode.
	renumbered []core.RatingKey
}

// pause pauses the first account: it refuses the key once, to a kept stream
// that renews its link.
func (w *keptWorld) pause() {
	w.t.Helper()
	data, err := w.svc.OpenHeld(w.ctx, core.Release{Name: w.held.FilePath, InfoHash: w.held.InfoHash, Protocol: core.ProtocolTorrent},
		debrid.HeldItem{ProviderID: "rd", CredentialFP: w.svc.KeepCredentials()["rd"], ItemID: "kept", InfoHash: w.held.InfoHash,
			Path: w.held.FilePath, Size: w.held.FileSize, Title: w.title})
	if err != nil {
		w.t.Fatal(err)
	}
	p, err := debrid.DecodePayload(data)
	if err != nil {
		w.t.Fatal(err)
	}
	w.setAuth(true)
	defer w.setAuth(false)
	if _, err := w.svc.Refresh(w.ctx, p, true); err == nil {
		w.t.Fatal("the key was not refused")
	}
}

func (w *keptWorld) setAuth(refused bool) {
	w.rd.mu.Lock()
	defer w.rd.mu.Unlock()
	w.rd.auth = refused
}

// added counts the adds on each account.
func (w *keptWorld) added() []int {
	n := []int{w.rd.adds()}
	if w.rd2 != nil {
		n = append(n, w.rd2.adds())
	}
	return n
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
	db := store.OpenTest(t) // the first one migrates, which is not the play's time
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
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
		HoldID: 1, ReleaseID: "leader", ReleaseName: setup.name, VaultKey: string(key), InfoHash: hashTop, FilePath: setup.path, FileSize: setup.size,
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
		opts.KeptCopies = func(k core.RatingKey, into []keep.Held) []keep.Held {
			if k != held.TitleKey {
				return into
			}
			return append(into, held)
		}
		opts.KeptContents = func(k core.RatingKey) []string {
			if k != held.TitleKey {
				return nil
			}
			return []string{held.InfoHash}
		}
		opts.KeptCredentials = w.svc.KeepCredentials
		opts.KeptOpen = func(h keep.Held) func(string) {
			w.heard = append(w.heard, w.opens.Load())
			return func(reason string) {
				w.notesMu.Lock()
				w.notes = append(w.notes, fmt.Sprintf("%d/%d:%s", h.KeepID, h.BindingRevision, reason))
				w.notesMu.Unlock()
			}
		}
		opts.KeptRenumbered = func(k core.RatingKey) { w.renumbered = append(w.renumbered, k) }
		fetch := debrid.NewIndexer(failingIndexer{w.t}, w.svc).FetchHeld
		opts.FetchHeld = func(ctx context.Context, rel core.Release, item debrid.HeldItem) ([]byte, error) {
			w.opens.Add(1)
			if w.late {
				over, cancel := context.WithDeadline(ctx, time.Unix(0, 0))
				defer cancel()
				ctx = over
			}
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

// upgradesTo is a film kept in 720p, with these settings for its upgrades and this
// quality order, "" for none.
func upgradesTo(u *core.ProfileUpgrade, order ...string) func(*keptSetup) {
	return func(s *keptSetup) {
		belowCutoff(s)
		s.cfg = func(c *config.Config) {
			for i := range c.Quality.Profiles {
				p := &c.Quality.Profiles[i]
				if p.Upgrade = u; order[0] == "" {
					continue
				}
				p.QualityOrder = nil
				for _, q := range order {
					p.QualityOrder = append(p.QualityOrder, core.QualityItem{Name: q, Qualities: []string{q}})
				}
			}
		}
	}
}

// keptDiscName names the kept film's torrent as a disc backup.
const keptDiscName = "The.Signal.1999.1080p.COMPLETE.BLURAY.AVC.DD5.1-TOP"

func discImage(s *keptSetup) {
	s.path = "The.Signal.1999.iso"
	s.files = []vault.TorrentFile{{Path: s.path, Size: s.size}}
}

func discFolder(s *keptSetup) {
	s.path = "BDMV/STREAM/00001.m2ts"
	s.files = []vault.TorrentFile{{Path: s.path, Size: s.size}}
}

type keptRow struct {
	name   string
	setup  func(*keptSetup)
	record func(*keep.Held)
	// node changes the provider or the vault before Play, in both runs.
	node func(*keptWorld)
	// play changes each resolver before Play: the same for both runs.
	play func(*Service, *keptWorld)
	ctx  func(context.Context, *keptWorld) context.Context
	caps core.ClientCaps
	req  func(*core.ResolveRequest)
	// hit: the kept copy plays. Otherwise fell names the reason counted
	// ("" when the stage does not run), and opened that an open was made.
	hit    bool
	fell   string
	opened bool
	failed string // the open's counted reason (openFailed), when it opened
	// noted is the note handed over for the binding revision: a reason
	// that says something about the copy itself; empty: none.
	noted string
	// late: the kept open's time is over before it asks for anything.
	late bool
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

	nothingFound := func(core.Indexer) core.Indexer { return &fakeIndexer{} }
	twoAccounts := func(s *keptSetup) { s.second = true }
	// The record knows the item on one of the two accounts.
	oneRoute := func(h *keep.Held) { h.Routes = h.Routes[1:] }
	rdState := func(f func(*keptRD)) func(*keptWorld) { return func(w *keptWorld) { f(w.rd) } }
	// The owner blocked the release after its copy was bound: just now, when
	// Play starts afresh in any case, or before a start of the server.
	blocked := func(id string, restarted bool) func(*Service, *keptWorld) {
		return func(s *Service, w *keptWorld) {
			if err := s.setTitleBlock(w.ctx, w.title, id, keptFilmName, true, nil); err != nil {
				w.t.Fatal(err)
			}
			if restarted {
				s.mu.Lock()
				clear(s.searchCache)
				s.mu.Unlock()
			}
		}
	}
	return []keptRow{
		{name: "ready film", hit: true},
		{name: "a film named by its festival's year", setup: func(s *keptSetup) { s.name = strings.Replace(s.name, "1999", "1997", 1) }, hit: true},
		{name: "a film before its home release", setup: func(s *keptSetup) {
			t := *s.title
			t.HomeVideoReleased = time.Now().Add(10 * 24 * time.Hour)
			s.title = &t
		}, hit: true},
		{name: "ready episode in a pack", setup: func(s *keptSetup) { *s = packSetup() }, hit: true},
		{name: "phone client, nothing cached", caps: phoneCaps(), hit: true},
		{name: "language wish the copy fits", ctx: audioWish(func(core.Release) bool { return false }, nil), hit: true},
		{name: "first account's item gone, second serves", setup: func(s *keptSetup) { s.second = true }, hit: true},
		{name: "hand pick below cutoff", setup: func(s *keptSetup) { belowCutoff(s); s.boundBy = keep.BoundByPick }, hit: true},

		{name: "automatic below cutoff", setup: belowCutoff, fell: "cutoff"},
		// The kept title's own profile says when a copy is good enough. Only this
		// play goes by that: without a kept copy each of these searches.
		{name: "automatic below cutoff, upgrades off", setup: upgradesTo(&core.ProfileUpgrade{Allowed: new(false)}, ""), hit: true},
		{name: "automatic, at the quality its upgrades stop at", setup: upgradesTo(&core.ProfileUpgrade{UntilQuality: "webdl-720"}, "webdl-1080", "webdl-720"), hit: true},
		{name: "automatic, below the quality its upgrades stop at", setup: upgradesTo(&core.ProfileUpgrade{UntilQuality: "webdl-1080"}, "webdl-1080", "webdl-720"), fell: "cutoff"},
		{name: "automatic, upgrades to the best of the order", setup: upgradesTo(nil, "webdl-1080", "webdl-720"), fell: "cutoff"},
		{name: "automatic, all that a rule lets this viewer have", setup: func(s *keptSetup) {
			belowCutoff(s)
			s.cfg = func(c *config.Config) { c.Quality.Rules = []config.QualityRule{{ID: "low", MaxHeight: 720}} }
		}, hit: true},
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
		{name: "another episode has the number now", setup: func(s *keptSetup) { *s = packSetup(); s.title.IDs.TMDB = 7 }, record: func(h *keep.Held) {
			h.Story = keep.Story{By: core.MetadataTMDB, ID: 8, Season: 1, Episode: 3}
		}, fell: "renumbered"},
		{name: "chosen when another provider numbered it", setup: func(s *keptSetup) { *s = packSetup(); s.title.IDs.TMDB = 7 }, record: func(h *keep.Held) {
			h.Story = keep.Story{By: core.MetadataTVDB, ID: 8, Season: 1, Episode: 3}
		}, fell: "renumbered"},
		{name: "another episode, under the former one's outside ids", setup: func(s *keptSetup) { *s = packSetup(); s.title.IDs = core.IDs{TMDB: 7, TVDB: 8} }, record: func(h *keep.Held) {
			h.Story = keep.Story{By: core.MetadataTMDB, ID: 6, Season: 1, Episode: 3}
		}, fell: "renumbered"},
		// The file keeps the number the episode had when it was chosen.
		{name: "the same episode under another number, in a pack", setup: func(s *keptSetup) { *s = packSetup(); s.title.IDs.TMDB, s.title.Episode = 7, 4 }, record: func(h *keep.Held) {
			h.Story = keep.Story{By: core.MetadataTMDB, ID: 7, Season: 1, Episode: 3}
		}, hit: true},
		{name: "the same episode under another number, not the file's", setup: func(s *keptSetup) { *s = packSetup(); s.title.IDs.TMDB = 7 }, record: func(h *keep.Held) {
			h.Story = keep.Story{By: core.MetadataTMDB, ID: 7, Season: 1, Episode: 4}
		}, fell: "open", opened: true, failed: "not-chosen", noted: "not-chosen"},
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
		// The file is judged under the name it was chosen under, not under
		// the name the vault record carries for the same torrent.
		{name: "disc image, record not named as a disc", setup: discImage, record: func(h *keep.Held) { h.ReleaseName = keptDiscName }, hit: true},
		{name: "file of a folder, record named as a disc", setup: func(s *keptSetup) { discFolder(s); s.name, s.boundBy = keptDiscName, keep.BoundByPick },
			record: func(h *keep.Held) { h.ReleaseName = keptFilmName }, hit: true},
		// Another title took a file of the same torrent under another name
		// since, one this title's file is not chosen under.
		{name: "chosen again under a disc's name", setup: discFolder, record: func(h *keep.Held) { h.ReleaseName = keptDiscName },
			fell: "open", opened: true, failed: "not-chosen", noted: "not-chosen"},
		{name: "image chosen again under a plain name", setup: discImage, fell: "open", opened: true, failed: "not-chosen", noted: "not-chosen"},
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
		{name: "blocked for the title under the bound id", play: blocked("leader", true), fell: "gate"},
		{name: "blocked for the title under the vault id", play: blocked("vault-bt:"+hashTop, true), fell: "rank"},
		{name: "blocked for the title just now", play: blocked("leader", false)},
		{name: "a prepared copy is playing", ctx: func(ctx context.Context, w *keptWorld) context.Context {
			return context.WithValue(ctx, preparedAutoKey{}, &core.Resolution{Title: w.title.Key, Release: keptOther(), NZB: []byte("nzb:other")})
		}, fell: "playing"},
		{name: "version pick", req: func(r *core.ResolveRequest) { r.Prefer, r.PreferredOnly = "other", true }},
		{name: "failover retry", req: func(r *core.ResolveRequest) { r.ExcludeReleases = []core.Release{keptOther()} }},
		// The copy does not open here, and Play without Keep still plays the
		// torrent: added again, or from another account that has it cached.
		{name: "the only release, gone from the account, can be added again", inner: nothingFound,
			node: rdState(func(r *keptRD) { r.gone, r.again = true, true }), fell: "open", opened: true, failed: "gone", noted: "gone"},
		{name: "gone here, cached on the other account", inner: nothingFound, setup: twoAccounts, record: oneRoute,
			node: func(w *keptWorld) { w.rd.gone, w.rd2.gone = true, false }, fell: "open", opened: true, failed: "gone", noted: "gone"},
		{name: "account paused, cached on the other account", inner: nothingFound, setup: twoAccounts, record: oneRoute,
			node: func(w *keptWorld) { w.rd2.gone = false; w.pause() }, fell: "open", opened: true, failed: "auth"},
		{name: "the open runs over its time", inner: nothingFound, late: true, fell: "open", opened: true, failed: "time"},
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
		}, fell: "open", failed: "identity"},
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
					w.late = row.late
					s = w.resolver(&record, inner)
					if row.node != nil {
						row.node(w)
					}
				} else {
					s = w.resolver(nil, inner)
					if row.node != nil {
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
				req := core.ResolveRequest{Title: w.title, Client: caps}
				if row.req != nil {
					row.req(&req)
				}
				res, err := s.Resolve(core.WithExplicitPlay(ctx), req)
				return w, s, keptSignature(s, res, err), res
			}
			w, s, got, res := run(true)
			status := s.KeptPlayStatus()
			// An outcome is handed over for a copy that opened or a reason
			// about the copy, on the record's binding revision.
			var want []string
			if row.noted != "" || row.hit {
				want = []string{fmt.Sprintf("%d/%d:%s", w.held.KeepID, w.held.BindingRevision, row.noted)}
			}
			if handed := w.handed(); !slices.Equal(handed, want) {
				t.Errorf("notes handed %q, want %q", handed, want)
			}
			if row.hit {
				if res == nil {
					t.Fatalf("no kept play: %s", got)
				}
				if !res.KeptCopy {
					t.Error("nothing says that it is the kept copy")
				}
				p, err := debrid.DecodePayload(res.NZB)
				if err != nil || !p.Held || p.TorrentID != "kept" || !strings.EqualFold(p.InfoHash, hashTop) || p.Path != "/"+setup.path {
					t.Fatalf("payload %+v %v", p, err)
				}
				if tr := s.Traces()[0]; tr.KeptVersion != "" || !slices.ContainsFunc(tr.Discovery, func(d DiscoveryTrace) bool { return d.Path == "kept" }) {
					t.Errorf("trace %v, the version %q", tr.Discovery, tr.KeptVersion)
				}
				if status["served"] != int64(1) {
					t.Errorf("status %v", status)
				}
			} else {
				without, _, want, _ := run(false)
				if got != want {
					t.Errorf("not the ordinary Play:\n kept    %s\n without %s", got, want)
				}
				if kept, plain := w.added(), without.added(); !slices.Equal(kept, plain) {
					t.Errorf("adds on each account %v, without Keep %v", kept, plain)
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
				if n := len(w.renumbered); n > 1 || (n == 1) != (row.fell == "renumbered") || n == 1 && w.renumbered[0] != setup.title.Key {
					t.Errorf("tells of %v", w.renumbered)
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
			if row.hit && slices.Max(w.added()) != 0 {
				t.Errorf("adds on each account %v", w.added())
			}
			if w.rd2 != nil {
				if row.hit && (w.opens.Load() != 2 || w.rd2.requests["GET /torrents/info/kept"] != 1) {
					t.Errorf("opens %d, second account %v", w.opens.Load(), w.rd2.requests)
				}
			}
		})
	}
}

// TestKeptPlayOtherItem: the recorded item is gone, or failed there, and its
// account holds another finished item of the torrent. Before Keep has recorded it, Play
// plays the torrent just as without Keep; once it is recorded, the kept Play
// opens it, with no add, whether or not the lost one is still recorded.
func TestKeptPlayOtherItem(t *testing.T) {
	for _, tc := range []struct {
		name   string
		items  []string // recorded, in order
		held   bool
		status string // of the lost one, still listed; empty when it is gone
	}{
		{"not recorded yet", []string{"kept"}, false, ""},
		{"recorded beside the lost one", []string{"kept", "other"}, true, ""},
		{"recorded, the lost one settled", []string{"other"}, true, ""},
		{"not recorded yet, the kept one failed", []string{"kept"}, false, "dead"},
		{"recorded beside the failed one", []string{"kept", "other"}, true, "dead"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(kept bool) (*keptWorld, *core.Resolution, string) {
				w := newKeptWorld(t, filmSetup())
				w.rd.gone, w.rd.another, w.rd.again = tc.status == "", true, true
				w.rd.status = tc.status
				var record *keep.Held
				if kept {
					held := w.held
					held.Routes = nil
					for _, id := range tc.items {
						route := w.held.Routes[0]
						route.ItemID = id
						held.Routes = append(held.Routes, route)
					}
					record = &held
				}
				s := w.resolver(record, &fakeIndexer{})
				res, err := w.play(s, w.ctx, webCaps(), nil)
				if err != nil {
					t.Fatal(err)
				}
				return w, res, keptSignature(s, res, err)
			}
			w, res, got := run(true)
			p, err := debrid.DecodePayload(res.NZB)
			if err != nil || p.Held != tc.held || !strings.EqualFold(p.InfoHash, hashTop) || p.TorrentID != "other" {
				t.Fatalf("payload %+v %v", p, err)
			}
			if n := w.rd.adds(); n != 0 {
				t.Errorf("%d adds", n)
			}
			if tc.held {
				return
			}
			without, _, want := run(false)
			if got != want || w.rd.adds() != without.rd.adds() {
				t.Errorf("not the ordinary Play:\n kept    %s, %d adds\n without %s, %d adds", got, w.rd.adds(), want, without.rd.adds())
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

// localFileIndexer lists native local files of the title next to inner.
type localFileIndexer struct {
	core.Indexer
	local []core.Release
}

func (x localFileIndexer) NativeLocalFileReleases(context.Context, core.SearchRequest) []core.Release {
	return x.local
}

// TestKeptPlaySameNameStaysEligible: the kept item is gone; a Usenet post
// with the kept release's name is another copy, and the same request plays
// it. Adds are not counted: a Play checks the library's torrent beside the
// post, with a kept copy or without, and adds it if the post takes a moment.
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
		"not-chosen": true, "wrong-file": true, "refused": true, "link": true, keptIdentity: true, keptUnusable: true,
		"time": false, "unsupported": false, "auth": false, "unavailable": false,
	}
	for _, r := range append(slices.Clone(debrid.HeldOpenReasons), keptIdentity, keptUnusable) {
		w, ok := want[r]
		if !ok {
			t.Errorf("open reason %q has no class here: classify it", r)
		}
		if got, ok := keptNoted[r]; !ok || got != w {
			t.Errorf("%q: notes %v (classified %v), want %v", r, got, ok, w)
		}
	}
	if len(keptNoted) != len(debrid.HeldOpenReasons)+2 {
		t.Errorf("keptNoted classifies %d reasons, the open has %d", len(keptNoted), len(debrid.HeldOpenReasons)+2)
	}
}

// TestKeptNoteRoutes: Play tells of the open once, before any request for
// the copy. Over several routes the first reason about the copy is handed
// over, and outcomes that say nothing about it are passed over; a copy that
// opens is handed over as such.
func TestKeptNoteRoutes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  func(*keptRD)
		second func(*keptRD)
		want   string // "-": nothing handed
	}{
		{"first gone, second refuses the key", nil, func(r *keptRD) { r.auth = true }, "gone"},
		{"first refuses the key, second gone", func(r *keptRD) { r.gone, r.auth = false, true }, func(r *keptRD) { r.gone = true }, "gone"},
		{"both refuse the key", func(r *keptRD) { r.gone, r.auth = false, true }, func(r *keptRD) { r.auth = true }, "-"},
		{"first gone, second link renewal unavailable", nil, func(r *keptRD) { r.dead = true }, "gone"},
		{"first gone, second names another hash", nil, func(r *keptRD) { r.hash = strings.Repeat("c", 40) }, "gone"},
		{"first names another hash, second gone", func(r *keptRD) { r.gone, r.hash = false, strings.Repeat("c", 40) }, func(r *keptRD) { r.gone = true }, "other-item"},
		{"first gone, second opens", nil, nil, ""},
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
			s := w.resolver(&w.held, &fakeIndexer{releases: []core.Release{keptOther()}})
			_, _ = w.play(s, w.ctx, webCaps(), nil)
			var want []string
			if tc.want != "-" {
				want = []string{fmt.Sprintf("%d/%d:%s", w.held.KeepID, w.held.BindingRevision, tc.want)}
			}
			if got := w.handed(); !slices.Equal(got, want) {
				t.Errorf("notes handed %q, want %q", got, want)
			}
			if !slices.Equal(w.heard, []int32{0}) {
				t.Errorf("told of opens after %v requests for the copy, want one after none", w.heard)
			}
		})
	}
}

// TestKeptPlayOrder: where the kept copy's turn comes. What outranks it
// plays without the kept item being opened: the owner's pin, a copy that is
// playing already, a local file and the viewer's saved version. It plays
// before the feeds and before any search. A kept copy that does not open has
// one attempt, and one ordinary search follows. The order is the same for
// every client protocol and for each way it asks for Auto.
func TestKeptPlayOrder(t *testing.T) {
	other := keptOther()
	local := core.Release{ID: "local-file:1", GUID: "local-file:1", Protocol: "direct", Name: "The.Signal.1999.1080p.BluRay.x264-HOME.mkv", Size: 8000 << 20}
	pin := func(fallback bool) func(*testing.T, *Service, *keptWorld) {
		return func(t *testing.T, s *Service, w *keptWorld) {
			if _, err := s.PinWithFallback(w.ctx, w.title.Key, "The Signal", other, "", fallback); err != nil {
				t.Fatal(err)
			}
		}
	}
	kept := "vault-bt:" + hashTop
	for _, tc := range []struct {
		name            string
		local, feed     []core.Release
		before          func(*testing.T, *Service, *keptWorld)
		want            string
		opens, searches int64
		behind          int64 // searches in the background for backups, at most
	}{
		{name: "strict pin", before: pin(false), want: other.ID},
		{name: "preferred pin", before: pin(true), want: other.ID},
		{name: "a copy that is playing", before: func(_ *testing.T, s *Service, w *keptWorld) {
			s.SetCachedCopyPlayback(func(core.RatingKey) []core.PlayingCopy {
				return []core.PlayingCopy{{Resolution: core.Resolution{Title: w.title.Key, Release: withParsed(other), NZB: []byte("nzb:other"), HealthVerified: true},
					Media: core.MediaInfo{Container: "mp4", Size: other.Size, Duration: 2 * time.Hour, BitrateKbps: 8000, Streams: []core.StreamInfo{
						{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8}, {Index: 1, Type: "audio", Codec: "aac", Channels: 2, Language: "en"}}},
					LastPlayed: time.Now()}}
			}, nil, nil, nil)
		}, want: other.ID},
		{name: "local file", local: []core.Release{local}, want: local.ID},
		{name: "the viewer's saved version", before: func(t *testing.T, s *Service, w *keptWorld) {
			if err := s.RecordViewerChoice(w.ctx, 7, w.title, other.ID, other, nil); err != nil {
				t.Fatal(err)
			}
		}, want: other.ID, behind: 1},
		{name: "nothing before it", want: kept, opens: 1},
		{name: "a feed's release", feed: []core.Release{other}, want: kept, opens: 1},
		{name: "a kept copy that is gone", before: func(_ *testing.T, _ *Service, w *keptWorld) { w.rd.gone = true }, want: other.ID, opens: 1, searches: 1},
	} {
		for _, protocol := range []core.Protocol{"plex", "vela", "jellyfin", "emby", "silo", "stremio"} {
			for _, prefer := range []string{"", versionSlot{Kind: "auto"}.id()} {
				t.Run(fmt.Sprintf("%s/%s/slot=%t", tc.name, protocol, prefer != ""), func(t *testing.T) {
					w := newKeptWorld(t, filmSetup())
					idx := &fakeIndexer{releases: []core.Release{other}}
					s := w.resolver(&w.held, localFileIndexer{Indexer: idx, local: tc.local}, func(o *Options) {
						o.Discovered = func(context.Context, *core.Title) []core.Release { return tc.feed }
					})
					if tc.before != nil {
						tc.before(t, s, w)
					}
					caps := webCaps()
					caps.Protocol = protocol
					res, err := s.Resolve(core.WithExplicitPlay(w.ctx), core.ResolveRequest{Title: w.title, Client: caps, User: &core.User{ID: 7}, Prefer: prefer})
					if err != nil {
						t.Fatal(err)
					}
					if res.Release.ID != tc.want {
						t.Errorf("played %s, want %s", res.Release.ID, tc.want)
					}
					if n := int64(w.opens.Load()); n != tc.opens {
						t.Errorf("%d kept opens, want %d", n, tc.opens)
					}
					s.bgWG.Wait()
					if n := idx.searches.Load(); n < tc.searches || n > tc.searches+tc.behind {
						t.Errorf("%d searches, want %d and at most %d in the background", n, tc.searches, tc.behind)
					}
				})
			}
		}
	}
}

// Asking for a kept file under the number it was chosen by teaches the
// resolver nothing of the season's release numbers, whatever comes of it.
func TestKeptNumberLeavesNoTrace(t *testing.T) {
	setup := packSetup()
	setup.title.ShowKey, setup.title.IDs.TMDB = core.ShowKey(1396), 7
	w := newKeptWorld(t, setup)
	s := w.resolver(&w.held, &fakeIndexer{})
	sreq := core.SearchRequest{Type: core.TypeEpisode, Title: "Boundary Bay", ArrTitleKey: setup.title.ShowKey, Season: 1, Episode: 3}
	single := core.Release{ID: "single", Name: "Boundary.Bay.S01E04.1080p.WEB-DL.DDP5.1.H.264-TOP"}
	_, asked, renumbered := s.keptNumber(core.ResolveRequest{Title: setup.title}, sreq, keep.Story{By: core.MetadataTMDB, ID: 7, Season: 1, Episode: 4})
	if !renumbered || asked.Episode != 4 || asked.Daily {
		t.Fatalf("asks for %+v", asked)
	}
	s.normalizeSearchResults(asked, []core.Release{single})
	if n := len(s.seasonReleaseNumbers); n != 0 {
		t.Errorf("%d seasons noted", n)
	}
	s.normalizeSearchResults(sreq, []core.Release{single})
	if n := len(s.seasonReleaseNumbers); n != 1 {
		t.Errorf("an ordinary search notes %d seasons", n)
	}
	// A show found to be named by date still is.
	s.now = time.Now
	sreq.Released = time.Now().AddDate(0, 0, -9)
	dated := core.Release{Name: "Boundary.Bay.2026.01.05.1080p.WEB-DL.H.264-TOP", Info: releaseparse.Parse("Boundary.Bay.2026.01.05.1080p.WEB-DL.H.264-TOP")}
	s.dailyShows.observe(sreq, []core.Release{dated}, s.now)
	if _, asked, _ := s.keptNumber(core.ResolveRequest{Title: setup.title}, sreq, keep.Story{Season: 1, Episode: 4}); !asked.Daily || asked.ArrTitleKey != 0 {
		t.Errorf("asks for %+v", asked)
	}
	// A title without a number is asked for as it is.
	bare := *setup.title
	bare.Season, bare.Episode = 0, 0
	if _, _, renumbered := s.keptNumber(core.ResolveRequest{Title: &bare}, sreq, keep.Story{Season: 1, Episode: 4}); renumbered {
		t.Error("a title without a number gets one")
	}
}

// Before its home release the torrent that Keep has bound plays outside the kept
// stage as well: below the cutoff, where Auto looks further, and as a chosen version.
// Another torrent does not, nor this one while nobody keeps it.
func TestKeptFilmBeforeHomeRelease(t *testing.T) {
	setup := filmSetup()
	belowCutoff(&setup)
	early := newFilm(time.Now().Add(10 * 24 * time.Hour))
	setup.title = &early
	for name, tc := range map[string]struct {
		setup  keptSetup
		prefer bool
		held   func(*keep.Held) // nil: nobody keeps it
		plays  bool
	}{
		"below the cutoff":      {setup, false, func(*keep.Held) {}, true},
		"chosen":                {setup, true, func(*keep.Held) {}, true},
		"not kept":              {setup, false, nil, false},
		"kept with another one": {setup, false, func(h *keep.Held) { h.InfoHash = strings.Repeat("c", 40) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newKeptWorld(t, tc.setup)
			var record *keep.Held
			if tc.held != nil {
				held := w.held
				tc.held(&held)
				record = &held
			}
			s := w.resolver(record, &fakeIndexer{})
			req := core.ResolveRequest{Title: w.title, Client: webCaps()}
			if tc.prefer {
				req.Prefer = w.held.VaultKey
			}
			res, err := s.Resolve(core.WithExplicitPlay(w.ctx), req)
			if plays := err == nil && res != nil && strings.EqualFold(res.Release.InfoHash, hashTop); plays != tc.plays {
				t.Errorf("plays %t: %v", plays, keptSignature(s, res, err))
			}
			if served := s.KeptPlayStatus()["served"]; served != int64(0) {
				t.Errorf("the kept stage played it: %v", served)
			}
		})
	}
}

// The ranking of a kept film's versions is reused as any other's, but not as long as
// its dates could refuse the copy.
func TestKeptFilmReusesItsRanking(t *testing.T) {
	day := 24 * time.Hour
	for name, tc := range map[string]struct {
		cinema, home time.Duration // from now; 0 for no date
		kept         bool
		want         int
	}{
		"not kept":                       {cinema: -300 * day, home: -20 * day, want: 1},
		"kept, out at home":              {cinema: -300 * day, home: -20 * day, kept: true, want: 1},
		"kept, no home date known":       {cinema: -300 * day, kept: true, want: 1},
		"kept, before its home release":  {cinema: -60 * day, home: 10 * day, kept: true},
		"kept, in its first weeks there": {cinema: -10 * day, kept: true},
	} {
		w := newKeptWorld(t, filmSetup())
		film := newFilm(time.Time{})
		film.Released = time.Now().Add(tc.cinema)
		if tc.home != 0 {
			film.HomeVideoReleased = time.Now().Add(tc.home)
		}
		var record *keep.Held
		if tc.kept {
			record = &w.held
		}
		s := w.resolver(record, &fakeIndexer{})
		caps := webCaps()
		caps.Protocol = "vela"
		req := core.ResolveRequest{Title: &film, Client: caps}
		profile, _ := core.FindProfile(s.qualityCfg().Profiles, "1080p")
		row := core.Release{ID: "row", IndexerID: "ix", Name: keptFilmName, InfoHash: hashTop, Protocol: core.ProtocolTorrent, Size: keptFilmSize}
		search, trace := searchRequestFor(&film), Trace{}
		ranked, _, err := s.rankCandidatesLocal(core.WithExplicitPlay(w.ctx), req, search, profile, s.normalizeSearchResults(search, []core.Release{row}), &trace, "", false)
		if err != nil || len(ranked) != 1 {
			t.Errorf("%s: %d ranked, %v, %+v", name, len(ranked), err, trace.Candidates)
		}
		if got := len(s.versionRankings); got != tc.want {
			t.Errorf("%s: %d rankings are stored, want %d", name, got, tc.want)
		}
	}
}

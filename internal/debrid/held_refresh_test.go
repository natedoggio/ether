package debrid

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestRefreshHeldStaysOnItem: a payload opened from a recorded item renews
// its link on that provider and item only. It never asks another account,
// never swaps in a stored payload, never adds and stores nothing; when the
// item cannot give a link the refresh fails as any dead link does.
func TestRefreshHeldStaysOnItem(t *testing.T) {
	rows := []struct {
		name string
		// fail makes every request after the open fail.
		fail bool
		run  func(s *Service, p Payload) (Payload, error)
		ok   bool
		// quiet: the provider is asked nothing after the open.
		quiet bool
	}{
		{name: "fresh link kept", ok: true, run: func(s *Service, p Payload) (Payload, error) { return s.Refresh(t.Context(), p, false) }},
		{name: "relinked on its own item", ok: true, run: func(s *Service, p Payload) (Payload, error) { return s.Refresh(t.Context(), p, true) }},
		{name: "own item fails", fail: true, run: func(s *Service, p Payload) (Payload, error) { return s.Refresh(t.Context(), p, true) }},
		// The provider id now names another account (or service): no
		// relink path asks it, the stream's renewal and a dead-host relink
		// alike.
		{name: "account replaced, renewal", quiet: true, run: func(s *Service, p Payload) (Payload, error) {
			replaceHeldAccount(s, p.Provider, func(c *config.DebridProvider) { c.APIKey += "-another" })
			return s.Refresh(t.Context(), p, true)
		}},
		{name: "account replaced, dead-host relink", quiet: true, run: func(s *Service, p Payload) (Payload, error) {
			replaceHeldAccount(s, p.Provider, func(c *config.DebridProvider) { c.APIKey += "-another" })
			return s.relinkWithValidation(t.Context(), s.entryByID(p.Provider), p, func(Payload) error { return nil })
		}},
		{name: "kind replaced under the id", quiet: true, run: func(s *Service, p Payload) (Payload, error) {
			replaceHeldAccount(s, p.Provider, func(c *config.DebridProvider) { c.Kind = config.DebridDebridge })
			return s.relinkWithValidation(t.Context(), s.entryByID(p.Provider), p, func(Payload) error { return nil })
		}},
		{name: "another provider refused", quiet: true, run: func(s *Service, p Payload) (Payload, error) { return s.alternateProvider(t.Context(), p) }},
		// Another account's fresh payload stored under the same key: an
		// ordinary payload would take it, a held one keeps its own item.
		{name: "stored payload not taken", ok: true, run: func(s *Service, p Payload) (Payload, error) {
			s.db = store.OpenTest(t)
			s.opts.PayloadTTL = time.Hour
			other := p
			other.Held, other.Provider, other.TorrentID, other.URL = false, "other-"+p.Kind, "99", "https://cdn.invalid/other"
			if _, err := s.db.ExecContext(t.Context(), `INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,?)`, p.Key, string(other.Encode()), s.now().Unix()); err != nil {
				t.Fatal(err)
			}
			if got, ok := s.storedPayload(t.Context(), p.Key); !ok || got.Provider != other.Provider {
				t.Fatalf("fixture: stored payload not readable (%t %q)", ok, got.Provider)
			}
			return s.Refresh(t.Context(), p, false)
		}},
	}
	for _, fx := range heldFixtures() {
		for _, row := range rows {
			t.Run(fx.kind+"/"+row.name, func(t *testing.T) {
				allowed := map[string]int{}
				for req, ok := range fx.allowed {
					if ok {
						allowed[req] = 2 // the open, then one renewal
					}
				}
				var failing atomic.Bool
				s, e, requests := heldTestService(t, fx.kind, allowed, fx.answers(heldScenario("ready"), "ready"), func(*http.Request) bool { return failing.Load() })
				rel, item := heldRelease()
				item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
				data, err := s.OpenHeld(t.Context(), rel, item)
				if err != nil {
					t.Fatalf("OpenHeld: %v", err)
				}
				p, err := DecodePayload(data)
				if err != nil || !p.Held {
					t.Fatalf("held payload not marked: %v", err)
				}
				failing.Store(row.fail)
				opened := requests.Load()
				meta := len(s.payloadMeta)
				out, err := row.run(s, p)
				if row.ok != (err == nil) {
					t.Fatalf("ok=%t, err=%v", row.ok, err)
				}
				if err == nil {
					if !out.Held || out.Provider != p.Provider || out.TorrentID != p.TorrentID || out.Path != p.Path {
						t.Errorf("renewed onto another item: held=%t %s/%s %s", out.Held, out.Provider, out.TorrentID, out.Path)
					}
				} else if !errors.Is(err, core.ErrSourceUnavailable) {
					t.Errorf("a failed renewal is not a dead source: %v", err)
				}
				if row.quiet && requests.Load() != opened {
					t.Errorf("%d requests to find another provider", requests.Load()-opened)
				}
				if len(s.payloadMeta) != meta {
					t.Errorf("the renewal stored a payload (%d -> %d)", meta, len(s.payloadMeta))
				}
			})
		}
	}
}

// replaceHeldAccount puts another entry under the provider id, built from
// the current one's configuration as change leaves it, with its provider.
func replaceHeldAccount(s *Service, id string, change func(*config.DebridProvider)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.entries {
		if e.config().ID == id {
			cfg := e.config()
			change(&cfg)
			next := newEntry(cfg, 4)
			next.p = e.p
			s.entries[i] = next
		}
	}
}

// TestHeldRelinkAllowed: the one rule every relink of a held payload
// passes, by its parts.
func TestHeldRelinkAllowed(t *testing.T) {
	cfg := config.DebridProvider{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "key", Enabled: true}
	e := newEntry(cfg, 4)
	held := Payload{Provider: "rd", Kind: cfg.Kind, Held: true, HeldAccount: e.accountFP()}
	rows := []struct {
		name string
		p    func(Payload) Payload
		want bool
	}{
		{"the account it was opened on", func(p Payload) Payload { return p }, true},
		{"an ordinary payload", func(p Payload) Payload { p.Held, p.HeldAccount = false, ""; return p }, true},
		{"another account", func(p Payload) Payload { p.HeldAccount = "another"; return p }, false},
		{"no account recorded", func(p Payload) Payload { p.HeldAccount = ""; return p }, false},
		{"another kind", func(p Payload) Payload { p.Kind = config.DebridTorBox; return p }, false},
	}
	for _, row := range rows {
		if got := heldRelinkAllowed(e, row.p(held)); got != row.want {
			t.Errorf("%s: %t, want %t", row.name, got, row.want)
		}
	}
}

// TestRefreshHeldMarkerTravels: the marker survives encoding, so a resumed
// or replaced stream keeps renewing on the item.
func TestRefreshHeldMarkerTravels(t *testing.T) {
	p := Payload{Provider: "rd", Kind: "realdebrid", InfoHash: testHash, Path: "a.mkv", Size: 1, URL: "https://cdn.invalid/a", Expires: obsTime.Add(time.Hour), Held: true, HeldAccount: "acct"}
	got, err := DecodePayload(p.Encode())
	if err != nil || !got.Held || got.HeldAccount != "acct" {
		t.Fatalf("held=%t err=%v", got.Held, err)
	}
}

// TestHeldOpenReason: each way an open fails has its own name, and every
// name reported is one the list announces.
func TestHeldOpenReason(t *testing.T) {
	rows := []struct {
		err  error
		want string
	}{
		{heldUnavailable("the time ran out", context.DeadlineExceeded), "time"},
		{heldUnavailable("the kind", ErrUnsupported), "unsupported"},
		{heldUnavailable("the item", errFileMissing), "file-missing"},
		{heldUnavailable("the item", ErrGone), "gone"},
		{heldUnavailable("the item", errHeldOtherItem), "other-item"},
		{heldUnavailable("the item", errHeldNotReady), "not-ready"},
		{heldUnavailable("the item", errHeldNotSelected), "not-selected"},
		{heldUnavailable("the item", errHeldAmbiguous), "ambiguous"},
		{heldUnavailable("the item", errHeldNotChosen), "not-chosen"},
		{heldUnavailable("the release", core.ErrWrongContent), "wrong-file"},
		{heldUnavailable("the account", ErrAuth), "auth"},
		{heldUnavailable("the account", ErrBlockedFile), "refused"},
		{heldUnavailable("the account", ErrBlockedHash), "refused"},
		{heldUnavailable("the link", errHeldLinkSize), "link"},
		{heldUnavailable("the link", errHeldLinkStale), "link"},
		{heldUnavailable("the account", nil), "unavailable"},
		{heldUnavailable("the provider", errors.New("500")), "unavailable"},
	}
	for _, row := range rows {
		got := HeldOpenReason(row.err)
		if got != row.want {
			t.Errorf("%v: %q, want %q", row.err, got, row.want)
		}
		if !slices.Contains(HeldOpenReasons, got) {
			t.Errorf("%q is not announced", got)
		}
	}
}

// TestHeldLinkNeverReadds is TestBaseGatedRefreshReaddsGoneItem for a held
// payload: through the stream's own link renewal, a gone item is asked for
// once and the renewal fails; nothing is added and no list is read.
func TestHeldLinkNeverReadds(t *testing.T) {
	f := &fakeTorBox{cached: true}
	var log requestLog
	srv := httptest.NewServer(log.wrap(tbGone(t, f.handler(t), "99", "/torrents/requestdl")))
	defer srv.Close()
	p := newTorBox(testKey, fastOpts(srv.URL))
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "tb", Kind: config.DebridTorBox, APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{DB: store.OpenTest(t), NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil }})
	defer svc.Close()
	eng := NewEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), BlockSize: testBlock, Logger: svc.log})
	defer eng.Close()
	file := &remoteFile{e: eng, expiredGen: -1, size: 1400000000, pl: Payload{Kind: config.DebridTorBox, Provider: "tb", TorrentID: "99", InfoHash: testHash,
		Magnet: bareMagnet(testHash), Key: "k", ReleaseID: "ep2", Release: "Show.S01", Target: &core.ReleaseTarget{Season: 1, Episode: 2},
		Path: "Show.S01/Show.S01E02.mkv", FileID: "1", Size: 1400000000, Held: true, HeldAccount: svc.entryByID("tb").accountFP()}}
	ask := core.WithIndexerPurpose(context.Background(), core.IndexerPurposeConsole)
	_, _, err := file.link(ask, true, 0)
	if lines, want := log.snapshot(), []string{"GET /torrents/requestdl"}; !slices.Equal(lines, want) {
		t.Fatalf("requests\n%q\nwant\n%q", lines, want)
	}
	if !errors.Is(err, core.ErrSourceUnavailable) || f.created != 0 {
		t.Fatalf("renewal: %v, created %d", err, f.created)
	}
	if got, _ := file.payload(); !got.Held || got.TorrentID != "99" {
		t.Fatalf("payload replaced: %+v", got)
	}
	if file.moveFromHost(ask, 0) {
		t.Fatal("moved to another provider")
	}
	if lines := log.snapshot(); len(lines) != 1 {
		t.Fatalf("requests after the move %q", lines)
	}
}

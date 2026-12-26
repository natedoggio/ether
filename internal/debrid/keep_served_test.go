package debrid

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// unasked is a service without items whose every question fails the test.
type unasked struct {
	Provider
	t *testing.T
}

func (u unasked) KeepCached(context.Context, []string) (map[string]bool, error) {
	u.t.Error("it is asked what it has cached")
	return nil, ErrUnsupported
}

func (u unasked) KeepLink(context.Context, string, File) (DirectLink, error) {
	u.t.Error("it is asked for a link")
	return DirectLink{}, ErrUnsupported
}

func (u unasked) KeepFiles(context.Context, string) ([]File, error) {
	u.t.Error("it is asked for files")
	return nil, ErrUnsupported
}

// servingAccount is an account of kind as one without items, beside an ordinary one, on servers that
// must not be asked. The service has not switched Keep on.
func servingAccount(t *testing.T, kind string) *Service {
	t.Helper()
	opts := fastOpts("https://provider.invalid")
	opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("a request: %s %s", r.Method, r.URL.Path)
		return nil, ErrTransport
	})}
	s := NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "served", Kind: kind, Enabled: true, APIKey: testKey, BaseURL: opts.BaseURL}, {ID: "other", Kind: config.DebridRealDebrid, Enabled: true, APIKey: testKey, Priority: 1}}},
		Options{DB: store.OpenTest(t), InstallID: claimTestInstall, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), ProviderOptions: opts, KeepServes: []string{kind},
			NewProvider: func(cfg config.DebridProvider, opts ProviderOptions) (Provider, error) {
				p, err := NewProvider(cfg, opts)
				if cfg.Kind == kind {
					p = unasked{p, t}
				}
				return p, err
			}})
	t.Cleanup(s.Close)
	return s
}

// Every kind that Keep can ask for enough in one question has a client for that, and no other
// kind has.
func TestServedKindsHaveAServer(t *testing.T) {
	for _, kind := range config.DebridKinds {
		s := newLifecycle(t, kind, "ready").service(nil, nil)
		if server := keepServerOf(s.active()[0].p); (server != nil) != (keepPolicies[kind].serves >= keepServesLeast) {
			t.Errorf("%s takes %d in a question, and its client is %T", kind, keepPolicies[kind].serves, s.active()[0].p)
		}
	}
}

// The item of a torrent at a service without items is none anywhere: whatever takes an item to
// a service, or offers it to a person, leaves it alone, on every kind. What has no list has no
// clean-up, no backup and no restore, and with it no count of what Keep does not have there.
func TestServedItemIsNoItem(t *testing.T) {
	id := core.ServedItem(strings.ToUpper(testHash))
	if id != core.ServedItem(testHash) || !core.IsServedItem(id) {
		t.Fatalf("%q", id)
	}
	for _, kind := range config.DebridKinds {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			s := f.service(nil, nil)
			e := s.active()[0]
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP, item.ItemID = "account", e.accountFP(), id
			if keepServerOf(e.p) != nil {
				// Play opens it there, as what it is (TestServedClientsOpen).
			} else if _, err := s.OpenHeld(t.Context(), rel, item); err == nil {
				t.Error("Play opens it as an item")
			}
			if l := s.LookupKeepItem(t.Context(), "account", e.accountFP(), ObservedTorrent, id); l.Err == nil {
				t.Errorf("it is looked up: %+v", l)
			}
			snap, err := removeProviderItem(t.Context(), nil, reasonReadyLoser, id, true, nil, func(context.Context, string) error {
				t.Error("it is removed")
				return nil
			})
			if err != nil || snap.key.Veto != vetoRule {
				t.Errorf("its removal: %+v, %v", snap.key, err)
			}
			if n := f.requests.Load(); n != 0 {
				t.Errorf("%d requests", n)
			}
		})
	}
	for _, kind := range config.DebridKinds {
		if keepPolicies[kind].lists {
			continue
		}
		t.Run(kind+" serves", func(t *testing.T) {
			s := servingAccount(t, kind)
			s.ActivateKeep(false)
			if !s.KeepServes("served") || s.KeepServes("other") || !s.KeepTakes("served") {
				t.Fatal("it does not serve")
			}
			if cleanupRemoves(kind) || !errors.Is(s.CanList("served"), ErrUnsupported) || s.CanRestore("served") == nil || s.RestoreReady("served") == nil {
				t.Error("a clean-up, a backup or a restore takes it")
			}
			if o := s.ObserveForBackup(t.Context(), "served", s.fixedClock); o.Err == nil || len(o.Rows) != 0 {
				t.Errorf("a backup has %d items, %v", len(o.Rows), o.Err)
			}
			if _, err := s.AcquireForKeep(t.Context(), "served", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepRelease()})); !errors.Is(err, ErrKeepAddsOff) {
				t.Errorf("an add: %v", err)
			}
		})
	}
}

func (s *Service) fixedClock(context.Context) (time.Time, error) { return s.now(), nil }

// What Premiumize answers is matched by its place alone, so an answer of another length is none.
func TestPremiumizeAnswersOutOfPlace(t *testing.T) {
	other := strings.Repeat("1", 40)
	for body, want := range map[string]map[string]bool{
		`{"status":"success","response":[true,false]}`:        {testHash: true, other: false},
		`{"status":"success","response":[null,false]}`:        {other: false},
		`{"status":"success","response":[false]}`:             nil,
		`{"status":"success","response":[false,false,true]}`:  nil,
		`{"status":"success"}`:                                nil,
		`{"status":"error","message":"content not in cache"}`: nil,
		`{"status":"success","response":["no","no"]}`:         nil,
	} {
		p := newPremiumize(testKey, ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{Request: r, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}})
		said, err := p.KeepCached(t.Context(), []string{testHash, other})
		if !maps.Equal(said, want) || (err == nil) != (want != nil) {
			t.Errorf("%s: %v, %v", body, said, err)
		}
	}
}

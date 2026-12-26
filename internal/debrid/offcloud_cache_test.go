package debrid

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// With downloads off an add asks first whether the torrent is cached. How that is
// answered is second-hand, so an answer that cannot be read is this account's
// alone, and the release goes to the next one.
func TestOffcloudCacheUnread(t *testing.T) {
	for name, tc := range map[string]struct {
		answer lookupAnswer
		want   KeepPreSend
	}{
		"no such route":      {lookupAnswer{404, `{"error":"not found"}`}, KeepPreSendUnread},
		"an object":          {lookupAnswer{200, `{"cached":true}`}, KeepPreSendUnread},
		"nothing in it":      {lookupAnswer{200, `[]`}, KeepPreSendUnread},
		"a row without it":   {lookupAnswer{200, `[{"hash":"x"}]`}, KeepPreSendUnread},
		"not cached":         {lookupAnswer{200, `[{"cached":false}]`}, KeepPreSendRefused},
		"the login refused":  {lookupAnswer{401, `{"error":"NOAUTH"}`}, KeepPreSendUnread},
		"asked to slow down": {lookupAnswer{429, `{}`}, KeepPreSendLater},
		"no answer":          {lookupAnswer{502, `down`}, KeepPreSendLater},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLifecycle(t, config.DebridOffcloud, "ready")
			f.magnets.Store("/cache/info", tc.answer)
			s := keepAll(f.service(store.OpenTest(t), nil))
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			if got := KeepPreSendOf(err); r.Sent || err == nil || got != tc.want {
				t.Errorf("sent %t, class %d, want %d: %v", r.Sent, got, tc.want, err)
			}
		})
	}
}

// A Play's request in flight counts as one on the accounts too where Keep reads in
// a window of its own: the add takes no place before it steps back.
func TestKeepAddSeesAPlayInFlight(t *testing.T) {
	for _, kind := range []string{config.DebridOffcloud, config.DebridTorBox} {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			f.cached.Store(true)
			s := keepAll(f.service(store.OpenTest(t), nil))
			e := s.active()[0]
			done, err := e.api.enterRead(t.Context(), "/x")
			if err != nil {
				t.Fatal(err)
			}
			add := func() (KeepReceipt, error) {
				return s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			}
			if r, err := add(); r.Sent || err == nil || f.requests.Load() != 0 {
				t.Errorf("sent %t after %d requests: %v", r.Sent, f.requests.Load(), err)
			}
			done()
			if r, err := add(); !r.Sent || errors.Is(err, ErrKeepDenied) {
				t.Errorf("then: %+v: %v", r, err)
			}
		})
	}
}

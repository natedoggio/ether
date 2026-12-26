package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// What the end of a download for Keep says of the release, by what the
// indexer answered, and whether a receipt is left.
func TestKeepFetchEnd(t *testing.T) {
	status := func(code int, header ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			for i := 0; i+1 < len(header); i += 2 {
				w.Header().Set(header[i], header[i+1])
			}
			w.WriteHeader(code)
		}
	}
	failing := func(doc string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusGatewayTimeout)
			fmt.Fprint(w, doc)
		}
	}
	body := func(s string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, s) }
	}
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
		setup  func(*config.Indexer)
		spent  int // downloads by others today
		want   core.KeepFetchEnd
		sent   bool
		until  bool // a time is known
	}{
		{name: "an NZB", answer: body(playableNZB), want: core.KeepFetchSaved, sent: true},
		{name: "not found", answer: status(http.StatusNotFound), want: core.KeepFetchRefused, sent: true},
		{name: "an error document", answer: body(`<error code="300" description="No such item"/>`), want: core.KeepFetchRefused, sent: true},
		{name: "a page", answer: body("<html>hello</html>"), want: core.KeepFetchRefused, sent: true},
		{name: "a program", answer: body(unplayableExecutableNZB), want: core.KeepFetchUnusable, sent: true},
		{name: "too few pieces", answer: body(unplayableSparseNZB), want: core.KeepFetchIncomplete, sent: true},
		{name: "too many requests", answer: status(http.StatusTooManyRequests, "Retry-After", "600"), want: core.KeepFetchLater, sent: true, until: true},
		{name: "server error", answer: status(http.StatusBadGateway), want: core.KeepFetchUnclear, sent: true},
		{name: "a download server that fails", answer: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/file" {
				http.Redirect(w, r, "/file", http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		}, want: core.KeepFetchUnclear, sent: true},
		{name: "server error that names a wait", answer: status(http.StatusServiceUnavailable, "Retry-After", "600"), want: core.KeepFetchUnclear, sent: true},
		{name: "server error that speaks of a limit", answer: failing(`<error code="504" description="Time limit exceeded"/>`), want: core.KeepFetchUnclear, sent: true},
		{name: "server error with a refusal", answer: failing(`<error code="910" description="NZB already grabbed within 24 hours"/>`), want: core.KeepFetchUnclear, sent: true},
		{name: "grabbed before", answer: body(`<error code="910" description="NZB already grabbed within 24 hours"/>`), want: core.KeepFetchOnceMore, sent: true, until: true},
		{name: "wrong key", answer: status(http.StatusUnauthorized), want: core.KeepFetchOnceMore, sent: true},
		{name: "forbidden", answer: status(http.StatusForbidden), want: core.KeepFetchOnceMore, sent: true},
		{name: "cut short", answer: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, want: core.KeepFetchUnclear, sent: true},
		{name: "half of the day used", setup: func(c *config.Indexer) { c.DailyGrabs = 2 }, spent: 1, want: core.KeepFetchDay, until: true},
		{name: "one download a day", setup: func(c *config.Indexer) { c.DailyGrabs = 1 }, want: core.KeepFetchNever},
		{name: "switched off", setup: func(c *config.Indexer) { c.Enabled = false }, want: core.KeepFetchNever},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGrabHouse(t, "sqlite")
			if tc.setup != nil {
				tc.setup(&h.cfg)
			}
			if tc.answer != nil {
				h.serve(tc.answer)
			}
			bus := events.NewBus(events.BusOptions{})
			t.Cleanup(bus.Close)
			told := bus.Subscribe(events.SubscriptionOptions{})
			lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: h.db, Events: bus})
			if err != nil {
				t.Fatal(err)
			}
			m := NewManager(h.db, []config.Indexer{h.cfg}, Options{Vault: lib, Now: h.now})
			t.Cleanup(m.Close)
			r := h.release("a")
			if tc.spent > 0 {
				if err := h.keepFetch(m.clients[0], h.release("other")); err != nil {
					t.Fatal(err)
				}
			}
			if key, err := m.StoredNZB(t.Context(), r); key != "" || err != nil {
				t.Fatal(key, err)
			}
			key, err := m.FetchForKeep(core.WithKeepGrab(keptContext(t.Context()), h.receipts.NewGrab()), r)
			sent := h.receipted(m.clients[0], r)
			end, until := m.KeepFetchEnd(err, sent)
			if end != tc.want || sent != tc.sent || until.After(h.now()) != tc.until {
				t.Fatalf("end %v, sent %v, until %v: %v", end, sent, until, err)
			}
			stored, lookup := m.StoredNZB(t.Context(), r)
			if lookup != nil || stored != key || (key != "") != (tc.want == core.KeepFetchSaved) {
				t.Fatalf("stored %q, fetched %q, %v", stored, key, lookup)
			}
			if may := m.KeepMayFetch(r); may != (tc.name != "switched off") {
				t.Fatal("may fetch:", may)
			}
			for len(told.C()) > 0 {
				if e := <-told.C(); e.Type == events.EventVaultRecordStored {
					t.Fatal("an NZB nobody asked for was told of outside")
				}
			}
			if tc.want == core.KeepFetchSaved {
				if indexer, names := m.KeepNames(r); indexer != "idx1" || len(names) == 0 {
					t.Fatal(indexer, names)
				}
				if entry, err := lib.Entry(t.Context(), key); err != nil || !entry.Private {
					t.Fatal("not private:", err)
				}
			}
		})
	}
}

// What an indexer is closed for is what a download would be refused for, until the same time,
// and nobody is asked for either: one that somebody waits for, who has all of Keep's half, and
// one that nobody does.
func TestKeepIndexers(t *testing.T) {
	limited := func(until string) func(*testing.T, *grabHouse, *Client) {
		return func(t *testing.T, _ *grabHouse, c *Client) {
			c.recordRateLimit(keptContext(t.Context()), until, apiError(429, "limited"))
		}
	}
	spent := func(all, keeps int) func(*testing.T, *grabHouse, *Client) {
		return func(_ *testing.T, h *grabHouse, c *Client) { h.seed(c, all, keeps) }
	}
	for _, tc := range []struct {
		name   string
		cfg    func(*config.Indexer)
		before func(*testing.T, *grabHouse, *Client)
		want   core.KeepFetchEnd // for one that nobody waits for
		person bool              // somebody's is saved all the same
		none   bool              // it is not among those asked about
	}{
		{name: "open", want: core.KeepFetchSaved},
		{name: "no limit is known", before: spent(400, 49), want: core.KeepFetchSaved},
		{name: "four fifths of half of a day that nobody states", before: spent(config.AssumedDailyLimit*2/5, config.AssumedDailyLimit*2/5), want: core.KeepFetchDay, person: true},
		{name: "its part of Keep's half", cfg: func(c *config.Indexer) { c.DailyGrabs = 20 }, before: spent(8, 8), want: core.KeepFetchDay, person: true},
		{name: "all of Keep's half", cfg: func(c *config.Indexer) { c.DailyGrabs = 20 }, before: spent(10, 10), want: core.KeepFetchDay},
		{name: "all but one of it", cfg: func(c *config.Indexer) { c.DailyGrabs = 20 }, before: spent(7, 7), want: core.KeepFetchSaved},
		{name: "people spent the day", cfg: func(c *config.Indexer) { c.DailyGrabs = 20 }, before: spent(20, 0), want: core.KeepFetchDay},
		{name: "a limit for all requests", cfg: func(c *config.Indexer) { c.DailyLimit = 20 }, before: spent(8, 8), want: core.KeepFetchDay, person: true},
		{name: "without a limit", cfg: func(c *config.Indexer) { c.UnlimitedDailyLimit = true }, before: spent(900, 900), want: core.KeepFetchSaved},
		{name: "without one, but the owner's for Keep", cfg: func(c *config.Indexer) { c.UnlimitedDailyLimit, c.KeepDailyGrabs = true, 5 }, before: spent(4, 4), want: core.KeepFetchDay, person: true},
		{name: "one for Keep, which is for people", cfg: func(c *config.Indexer) { c.DailyGrabs = 3 }, want: core.KeepFetchNever, person: true},
		{name: "two for Keep", cfg: func(c *config.Indexer) { c.DailyGrabs = 4 }, want: core.KeepFetchSaved},
		{name: "one download a day", cfg: func(c *config.Indexer) { c.DailyGrabs = 1 }, want: core.KeepFetchNever},
		{name: "it asked to wait", before: limited("7200"), want: core.KeepFetchLater},
		{name: "it turned the key away", before: func(_ *testing.T, _ *grabHouse, c *Client) { c.pauseKeep() }, want: core.KeepFetchDay},
		{name: "switched off", cfg: func(c *config.Indexer) { c.Enabled = false }, want: core.KeepFetchNever, none: true},
	} {
		for _, unattended := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, unattended %t", tc.name, unattended), func(t *testing.T) {
				want := tc.want
				if tc.person && !unattended {
					want = core.KeepFetchSaved
				}
				h := newGrabHouse(t, "sqlite")
				if tc.cfg != nil {
					tc.cfg(&h.cfg)
				}
				h.serve(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, playableNZB) })
				m := NewManager(h.db, []config.Indexer{h.cfg}, Options{Vault: h.vault(), Now: h.now})
				t.Cleanup(m.Close)
				if tc.before != nil {
					tc.before(t, h, m.clients[0])
				}
				of, there := m.KeepIndexers(t.Context(), unattended)["idx1"]
				_, err := m.FetchForKeep(core.WithKeepGrab(keptContext(t.Context()), h.receipts.NewGrabFor(keep.Job{}, unattended)), h.release("a"))
				end, at := m.KeepFetchEnd(err, h.receipted(m.clients[0], h.release("a")))
				if end != want || there == tc.none || of.Never != (end == core.KeepFetchNever && there) || !of.Until.Equal(at) {
					t.Errorf("there %t, %+v; a download ended with %v until %s: %v", there, of, end, at, err)
				}
				if saved := end == core.KeepFetchSaved; (h.requests.Load() == 1) != saved {
					t.Errorf("%d requests", h.requests.Load())
				}
			})
		}
	}
}

// A download that ends with its caller says nothing, sent or not.
func TestKeepFetchEndOfAStoppedJob(t *testing.T) {
	m := &Manager{}
	for _, err := range []error{context.Canceled, fmt.Errorf("x: %w", context.DeadlineExceeded)} {
		if end, _ := m.KeepFetchEnd(err, true); end != core.KeepFetchUnclear {
			t.Error(err, end)
		}
		if end, _ := m.KeepFetchEnd(err, false); end != core.KeepFetchLater {
			t.Error(err, end)
		}
	}
	if end, until := m.KeepFetchEnd(errors.Join(errKeepGrabHeld, &core.SourceCooldownError{Until: time.Unix(9, 0)}), false); end != core.KeepFetchLater || until.Unix() != 9 {
		t.Error(end, until)
	}
	if end, until := m.KeepFetchEnd(&GrabRefusal{RetryAt: time.Unix(9, 0)}, false); end != core.KeepFetchLater || until.Unix() != 9 {
		t.Error("a refusal known before the request:", end, until)
	}
	if end, _ := m.KeepFetchEnd(vault.ErrDead, true); end != core.KeepFetchIncomplete {
		t.Error("the posting is known to be gone:", end)
	}
}

// An indexer that turned the key away is asked for no other release for half
// an hour, unless it has a new key. Other callers are not held.
func TestKeepWaitsAfterAWrongKey(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		h := newGrabHouse(t, "sqlite")
		m := NewManager(h.db, []config.Indexer{h.cfg}, Options{Vault: h.vault(), Now: h.now})
		t.Cleanup(m.Close)
		fetch := func(name string) error {
			_, err := m.FetchForKeep(core.WithKeepGrab(keptContext(t.Context()), h.receipts.NewGrab()), h.release(name))
			return err
		}
		h.serve(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
		if err := fetch("a"); err == nil || h.requests.Load() != 1 {
			t.Fatal(err, h.requests.Load())
		}
		h.serve(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, playableNZB) })
		h.pass(keepAuthPause - time.Second)
		err := fetch("b")
		if end, until := m.KeepFetchEnd(err, false); end != core.KeepFetchDay || until.Sub(h.now()) != time.Second || h.requests.Load() != 1 || h.receipted(m.clients[0], h.release("b")) {
			t.Fatal(code, end, until, h.requests.Load())
		}
		if _, err := m.FetchNZB(playContext(t.Context()), h.release("c")); err != nil {
			t.Fatal("a play is held:", err)
		}
		h.pass(time.Second)
		if err := fetch("b"); err != nil {
			t.Fatal("after the pause:", err)
		}
		m.clients[0].pauseKeep()
		cfg := h.cfg
		cfg.APIKey = "another"
		if m.clients[0].UpdateConfig(cfg); !m.clients[0].keepPausedUntil().IsZero() {
			t.Fatal("a new key is held")
		}
	}
}

// What an earlier search found is downloaded later, and what is written down of it
// gives nobody access to the indexer.
func TestKeepLater(t *testing.T) {
	h := newGrabHouse(t, "sqlite")
	h.cfg.APIKey = "topsecretkey"
	keyed := func(raw string) string { return raw + "&apikey=" + h.cfg.APIKey }
	var asked []string
	h.serve(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("apikey"))
		fmt.Fprint(w, playableNZB)
	})
	lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: h.db})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(h.db, []config.Indexer{h.cfg}, Options{Vault: lib, Now: h.now})
	t.Cleanup(m.Close)
	r := h.release("a")
	r.GUID, r.NZBURL = keyed(h.cfg.URL+"/details?id=a"), keyed(r.NZBURL)
	later, ok := m.KeepLater(r)
	if !ok || later.ID != r.ID || later.GUID == "" || later.NZBURL == "" || strings.Contains(later.GUID+later.NZBURL, h.cfg.APIKey) {
		t.Fatalf("%v %q %q", ok, later.GUID, later.NZBURL)
	}
	// One name, whoever lists it, also as an old row without its indexer has it.
	unbound := r
	unbound.IndexerID, unbound.Indexer = "", h.cfg.Name
	for name, r := range map[string]core.Release{"as found": r, "as written down": later, "without an indexer": unbound} {
		if indexer, guid := m.OfferOf(r); indexer != later.IndexerID || guid != later.GUID {
			t.Errorf("%s: %q of %q", name, guid, indexer)
		}
	}
	// Without a GUID it is called by its address, and without that by its ID.
	called := func(change func(r *core.Release)) string {
		r := r
		change(&r)
		_, name := m.OfferOf(r)
		return name
	}
	link := h.cfg.URL + "/api?t=get&id=77"
	address := called(func(r *core.Release) { r.GUID, r.NZBURL = "", keyed(link) })
	for name, tc := range map[string]struct {
		change func(r *core.Release)
		same   bool
	}{
		"as written down":            {func(r *core.Release) { r.GUID, r.NZBURL = "", m.clients[0].StripLinkAuth(keyed(link)) }, true},
		"without a key, as asked":    {func(r *core.Release) { r.GUID, r.NZBURL = "", link }, true},
		"with a key, in another way": {func(r *core.Release) { r.GUID, r.NZBURL = "", h.cfg.URL+"/api?id=77&apikey="+h.cfg.APIKey+"&t=get" }, true},
		"at another path":            {func(r *core.Release) { r.GUID, r.NZBURL = "", h.cfg.URL+"/b/api?t=get&id=77" }, false},
		"another post":               {func(r *core.Release) { r.GUID, r.NZBURL = "", h.cfg.URL+"/api?t=get&id=78" }, false},
		"by its GUID":                {func(*core.Release) {}, false},
		"without an address":         {func(r *core.Release) { r.GUID, r.NZBURL = "", "" }, false},
	} {
		if got := called(tc.change); got == "" || (got == address) != tc.same || strings.Contains(got, h.cfg.APIKey) {
			t.Errorf("%s: %q, and by its address %q", name, got, address)
		}
	}
	of := func(episode int) core.Release {
		target := core.ReleaseTarget{Season: 1, Episode: episode, PackID: r.ID}
		return core.Release{Protocol: core.ProtocolUsenet, IndexerID: r.IndexerID, ID: core.TargetReleaseID(r.ID, target), Target: &target}
	}
	if _, one := m.OfferOf(of(1)); one != r.ID {
		t.Errorf("an episode of a pack is called %q", one)
	}
	back := core.Release{Protocol: core.ProtocolUsenet, IndexerID: r.IndexerID, ID: r.ID, GUID: later.GUID, NZBURL: later.NZBURL, Name: r.Name, Size: r.Size}
	key, err := m.FetchForKeep(core.WithKeepGrab(keptContext(t.Context()), h.receipts.NewGrab()), back)
	if err != nil || key == "" || len(asked) != 1 || asked[0] != h.cfg.APIKey {
		t.Fatalf("%q %v, asked %d times", key, err, len(asked))
	}
	if same, err := m.StoredNZB(t.Context(), r); err != nil || same != key {
		t.Errorf("the search's own row finds %q, %v", same, err)
	}
	elsewhere, nowhere, torrent := r, r, r
	elsewhere.NZBURL, nowhere.NZBURL, torrent.Protocol = "https://files.example/get?t=token", "", core.ProtocolTorrent
	for name, r := range map[string]core.Release{"elsewhere": elsewhere, "nowhere": nowhere, "torrent": torrent} {
		if got, ok := m.KeepLater(r); ok {
			t.Errorf("%s: %q", name, got.NZBURL)
		}
	}
	// The GUID can be an address too, and one of another host.
	for guid, want := range map[string]bool{
		"0af1": true, "a?b": true, "https://pages.example/details/a": true, "https://pages.example/details?id=a": false, "//pages.example/a?key=k": false,
		"https://someone:k@pages.example/a": false, "https://pages.example/%zz?key=k": false, h.cfg.URL + "/details?id=a": true,
	} {
		r := r
		r.GUID = guid
		if later, ok := m.KeepLater(r); ok != want || ok && later.GUID != guid {
			t.Errorf("GUID %q: %q, %v", guid, later.GUID, ok)
		}
	}
}

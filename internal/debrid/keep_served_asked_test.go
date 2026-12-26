package debrid_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/debrid/servedtest"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	heldPath = "Show/Show.S01E01.mkv"
	heldSize = 1000
	testHash = "0123456789abcdef0123456789abcdef01234567"
	testKey  = "test-key-123"
)

func servedHash(n int) string { return fmt.Sprintf("%040x", n) }

type servedClock struct{ ms atomic.Int64 }

func (c *servedClock) now() time.Time      { return time.UnixMilli(c.ms.Load()) }
func (c *servedClock) add(d time.Duration) { c.ms.Add(d.Milliseconds()) }

// db is the clock of the database, which is not the same.
func (c *servedClock) db(context.Context) (time.Time, error) { return c.now().Add(-time.Hour), nil }

// servedAccount is a service without items, beside an ordinary one that refuses requests.
func servedAccount(t *testing.T) (*debrid.Service, *servedtest.Service, *servedClock) {
	t.Helper()
	const kind = config.DebridPremiumize
	f, clock := servedtest.New(t, kind), &servedClock{}
	clock.add(1_900_000_000_000 * time.Millisecond)
	f.NowForLinks = clock.now
	f.Files[testHash] = []debrid.File{{Path: heldPath, Size: heldSize}, {Path: "Show/extra.mkv", Size: 5}}
	s := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "served", Kind: kind, Enabled: true, APIKey: testKey}, {ID: "other", Kind: config.DebridRealDebrid, Enabled: true, APIKey: testKey, Priority: 1}}},
		f.Options(debrid.Options{DB: store.OpenTest(t), Now: clock.now, InstallID: "0123456789abcdef0123456789abcdef", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), ProviderOptions: debrid.ProviderOptions{BaseURL: "http://127.0.0.1:1", ReadyPolls: 1}}))
	t.Cleanup(s.Close)
	s.ActivateKeep(false)
	return s, f, clock
}

// tracks has Keep keep torrents on the account of the service's first user.
func tracks(hashes ...string) debrid.KeepTracked {
	return func(context.Context, string) ([]string, error) { return slices.Clone(hashes), nil }
}

func heldRelease() (core.Release, debrid.HeldItem) {
	return core.Release{ID: "rel-1", Name: "Show.S01E01.1080p", Protocol: core.ProtocolTorrent, InfoHash: testHash, Target: &core.ReleaseTarget{Season: 1, Episode: 1, ExactFile: heldPath}},
		debrid.HeldItem{InfoHash: testHash, Path: heldPath, Size: heldSize}
}

// A reading is a list: a yes is a row, and with a whole one every other torrent got a no, but for
// the few that got no answer. If more than a quarter got none it is not whole, and nothing is
// said of any but those with a yes.
func TestAskKeepAccount(t *testing.T) {
	hashes := []string{servedHash(1), servedHash(2), servedHash(3), servedHash(4), servedHash(5)}
	says := func(yes, silent string) func(string) (bool, bool) {
		return func(hash string) (bool, bool) {
			n := hash[len(hash)-1:]
			return strings.Contains(yes, n), !strings.Contains(silent, n)
		}
	}
	for _, tc := range []struct {
		name        string
		says        func(string) (bool, bool)
		down        error
		yes, unsaid string // the last digits of them
		whole       bool
	}{
		{"all there", says("12345", ""), nil, "12345", "", true},
		{"some there", says("24", ""), nil, "24", "", true},
		{"none there", says("", ""), nil, "", "", true},
		{"one without an answer", says("1", "3"), nil, "1", "3", true},
		{"two without an answer", says("1", "35"), nil, "1", "2345", false},
		{"none with an answer", says("", "12345"), nil, "", "12345", false},
		{"down", says("12345", ""), debrid.ErrTransport, "", "12345", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, clock := servedAccount(t)
			o := s.AskKeepAccount(t.Context(), "served", tracks(), clock.db) // it is known whose it is
			f.Says = tc.says
			account := o.AccountFP
			if o = s.AskKeepAccount(t.Context(), "served", func(context.Context, string) ([]string, error) {
				f.Down = tc.down
				return slices.Clone(hashes), nil
			}, clock.db); o.AccountFP != account || o.CanProveAbsence() != tc.whole || o.Answered() != tc.whole || o.Whole() != tc.whole {
				t.Errorf("whole: %t, %+v", o.Whole(), o)
			}
			last := func(hashes []string) (out string) {
				for _, h := range hashes {
					out += h[len(h)-1:]
				}
				return out
			}
			var yes []string
			for _, row := range o.Rows {
				yes = append(yes, row.Hash)
				if row.ID != core.ServedItem(row.Hash) || row.State != debrid.ObservedFinished || row.Kind != debrid.ObservedTorrent {
					t.Errorf("%+v", row)
				}
			}
			if !o.Asked || last(yes) != tc.yes || last(o.Unanswered) != tc.unsaid || tc.yes != "" && !o.CanShowPresence() {
				t.Errorf("there %q, nothing said of %q; want %q and %q", last(yes), last(o.Unanswered), tc.yes, tc.unsaid)
			}
			// That says something of these torrents, and nothing of the account.
			if a := s.KeepInventories(t.Context())[0]; a.Err != nil || a.Fingerprint != account {
				t.Errorf("the matcher sees %v", a.Err)
			}
		})
	}
	s, _, clock := servedAccount(t)
	if o := s.AskKeepAccount(t.Context(), "other", tracks(hashes...), clock.db); !errors.Is(o.Err, debrid.ErrUnsupported) {
		t.Errorf("an account with items is asked: %v", o.Err)
	}
}

// Each reading asks for every torrent, whoever asked for it just before. If the service fails
// before that is done, a yes counts and nothing else.
func TestReadingAsksForAll(t *testing.T) {
	s, f, clock := servedAccount(t)
	var all []string
	for i := range 2*servedtest.Takes + 20 {
		all = append(all, servedHash(i+1))
	}
	for range 2 {
		f.Questions = nil
		o := s.AskKeepAccount(t.Context(), "served", tracks(all...), clock.db)
		if !o.Whole() || len(o.Rows) != len(all) || !slices.Equal(slices.Concat(f.Questions...), all) || len(f.Questions) != 3 {
			t.Errorf("%d there after %d questions, %v", len(o.Rows), len(f.Questions), o.Err)
		}
	}
	f.Questions = nil
	f.Says = func(hash string) (bool, bool) {
		f.Down = debrid.ErrTransport // from the next question on
		return hash != all[0], true
	}
	o := s.AskKeepAccount(t.Context(), "served", tracks(all...), clock.db)
	if o.CanProveAbsence() || o.Answered() || !o.CanShowPresence() || len(o.Rows) != servedtest.Takes-1 || len(o.Unanswered) != len(all)-len(o.Rows) || o.Unanswered[0] != all[0] {
		t.Errorf("%d there, nothing said of %d, %v", len(o.Rows), len(o.Unanswered), o.Err)
	}
}

// Play opens the recorded file of what the service has cached, after a start as well, and
// tells what is gone from what only gives no link. It never adds or removes anything.
func TestOpenHeldAtAServiceWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name   string
		set    func(f *servedtest.Service, item *debrid.HeldItem)
		reason string // "" opens
	}{
		{"there", func(*servedtest.Service, *debrid.HeldItem) {}, ""},
		{"not cached any more", func(f *servedtest.Service, _ *debrid.HeldItem) {
			f.Says = func(string) (bool, bool) { return false, true }
		}, "gone"},
		{"another file there", func(f *servedtest.Service, _ *debrid.HeldItem) {
			f.Files[testHash] = []debrid.File{{Path: "Show/other.mkv", Size: heldSize}}
		}, "file-missing"},
		{"no link", func(f *servedtest.Service, _ *debrid.HeldItem) { f.NoLink = core.ErrNotCached }, "link"},
		{"down", func(f *servedtest.Service, _ *debrid.HeldItem) { f.Down = debrid.ErrTransport }, "unavailable"},
		{"an item of another service", func(_ *servedtest.Service, item *debrid.HeldItem) { item.ItemID = "7" }, "unavailable"},
		{"another torrent", func(_ *servedtest.Service, item *debrid.HeldItem) { item.ItemID = core.ServedItem(servedHash(9)) }, "other-item"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, _ := servedAccount(t)
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP, item.ItemID = "served", s.KeepCredentials()["served"], core.ServedItem(testHash)
			tc.set(f, &item)
			data, err := s.OpenHeld(t.Context(), rel, item)
			if tc.reason != "" {
				if got := debrid.HeldOpenReason(err); err == nil || got != tc.reason {
					t.Fatalf("%q, want %q: %v", got, tc.reason, err)
				}
				return
			}
			p, derr := debrid.DecodePayload(data)
			if err != nil || derr != nil || !strings.HasSuffix(p.URL, testHash+"/"+heldPath) || p.TorrentID != item.ItemID {
				t.Fatalf("%+v, %v, %v", p, err, derr)
			}
			if f.Reads["files"] != 1 || f.Reads["link"] != 1 || f.Reads["cached"] != 0 {
				t.Errorf("a play asks %v", f.Reads)
			}
		})
	}
}

// The matcher's view has no items. Nobody is asked before it is known whose account it is.
func TestInventoryOfAServiceWithoutItems(t *testing.T) {
	s, f, _ := servedAccount(t)
	all := s.KeepInventories(t.Context())
	if len(all) != 2 || all[0].ProviderID != "served" || !all[0].Due || len(f.Reads) != 0 {
		t.Fatalf("%+v, asked %v", all, f.Reads)
	}
	if _, err := all[0].Cached(t.Context(), []string{testHash}); err == nil || f.Reads["cached"] != 0 {
		t.Errorf("asked %v before it is known whose it is: %v", f.Reads, err)
	}
	all[0] = all[0].Refresh(t.Context())
	if all[0].Err != nil || all[0].Fingerprint == "" || len(all[0].Items) != 0 || all[0].NoAdds || all[1].Cached != nil {
		t.Fatalf("%+v", all)
	}
	a := all[0]
	f.Says = func(hash string) (bool, bool) { return hash == testHash, hash != servedHash(2) }
	said, err := a.Cached(t.Context(), []string{testHash, servedHash(1), servedHash(2)})
	if err != nil || len(f.Questions) != 1 || len(said) != 2 || !said[testHash] {
		t.Errorf("%v in %d questions, %v", said, len(f.Questions), err)
	}
	for hash, want := range map[string]debrid.KeepAnswer{testHash: debrid.KeepPresent, servedHash(1): debrid.KeepGone, servedHash(2): debrid.KeepUnknown} {
		if l := a.State(t.Context(), hash, core.ServedItem(hash)); l.Answer != want {
			t.Errorf("%s: %+v, want %v", hash, l, want)
		}
	}
	files, err := a.Files(t.Context(), testHash, core.ServedItem(testHash))
	if err != nil || len(files) != 2 || files[0].Path != heldPath || !files[0].Selected {
		t.Errorf("%+v, %v", files, err)
	}
	if _, err := a.Files(t.Context(), servedHash(1), core.ServedItem(servedHash(1))); !errors.Is(err, debrid.ErrGone) {
		t.Errorf("files of what is not there: %v", err)
	}
	if wait := s.KeepAddIn(t.Context(), "served", debrid.KeepNeed{}); wait > time.Minute {
		t.Errorf("it is asked again in %s", wait)
	}
}

// What the service said of a torrent is known for ten minutes to whoever looks for it, that it
// said nothing as well. One question is for as many as it takes. Play's reads count, also if
// it gets no link then. Of another user nothing is known, by whatever view of the account.
func TestWhatAServiceSaidIsKnown(t *testing.T) {
	s, f, clock := servedAccount(t)
	a := s.KeepInventories(t.Context())[0].Refresh(t.Context())
	f.Says = func(hash string) (bool, bool) { return hash == testHash, hash != servedHash(1) }
	look := func(known int, asks []string, hashes ...string) {
		t.Helper()
		f.Questions = nil
		said, err := a.Cached(t.Context(), hashes)
		if asked := slices.Concat(f.Questions...); err != nil || len(said) != known || !slices.Equal(asked, asks) || len(f.Questions) > 1 {
			t.Errorf("%d known after asking for %v, %v; want %d and %v", len(said), asked, err, known, asks)
		}
	}
	look(2, []string{servedHash(1), servedHash(2), testHash}, servedHash(1), servedHash(2), testHash)
	look(2, nil, servedHash(1), servedHash(2), testHash)
	clock.add(9 * time.Minute)
	look(1, nil, testHash, servedHash(3))
	look(2, []string{servedHash(3)}, servedHash(3), testHash)
	clock.add(2 * time.Minute)
	look(2, []string{testHash}, testHash, servedHash(3))
	clock.add(11 * time.Minute)
	var many []string
	for i := range servedtest.Takes + 30 {
		many = append(many, servedHash(100+i))
	}
	look(servedtest.Takes, many[:servedtest.Takes], many...)
	look(len(many), many[servedtest.Takes:], slices.Concat(many[servedtest.Takes:], many[:servedtest.Takes])...)
	rel, item := heldRelease()
	item.ProviderID, item.CredentialFP, item.ItemID = "served", s.KeepCredentials()["served"], core.ServedItem(testHash)
	for _, noLink := range []error{nil, debrid.ErrTransport} {
		clock.add(11 * time.Minute)
		f.NoLink = noLink
		if _, err := s.OpenHeld(t.Context(), rel, item); (err == nil) != (noLink == nil) {
			t.Fatal(err)
		}
		look(1, nil, testHash)
	}
	f.User = "somebody else"
	if o := s.AskKeepAccount(t.Context(), "served", tracks(testHash), clock.db); o.Err != nil || o.AccountFP == a.Fingerprint {
		t.Fatalf("%+v", o)
	}
	f.Questions = nil
	if said, err := a.Cached(t.Context(), []string{testHash}); err == nil || len(f.Questions) != 0 {
		t.Errorf("the first user's search goes to the second: %v, %v", said, err)
	}
}

// A reading asks for what Keep has with the user that it finds, and for nothing of another. It
// says when somebody else had a yes for what it gets none for, by the clock of the reading.
func TestReadingKnowsWhoseAccountAndWhoAskedBefore(t *testing.T) {
	s, f, clock := servedAccount(t)
	first := s.AskKeepAccount(t.Context(), "served", tracks(testHash, servedHash(1)), clock.db)
	if first.Err != nil || len(first.Rows) != 2 || len(first.SaidYes) != 0 {
		t.Fatalf("%+v", first)
	}
	clock.add(3 * time.Hour)
	a := s.KeepInventories(t.Context())[0]
	if said, err := a.Cached(t.Context(), []string{testHash}); err != nil || !said[testHash] {
		t.Fatal(said, err)
	}
	yes, _ := clock.db(t.Context())
	clock.add(3 * time.Hour)
	f.Says = func(string) (bool, bool) { return false, true }
	o := s.AskKeepAccount(t.Context(), "served", tracks(testHash, servedHash(1)), clock.db)
	if o.Err != nil || len(o.Rows) != 0 || !o.SaidYes[testHash].Equal(yes) || !o.SaidYes[servedHash(1)].Equal(first.At) {
		t.Errorf("%v, a yes at %v, want %v and %v", o.Err, o.SaidYes, yes, first.At)
	}
	f.With(func() { f.User, f.Questions = "somebody else", nil })
	for _, down := range []error{nil, errors.New("the database is away")} {
		o = s.AskKeepAccount(t.Context(), "served", func(_ context.Context, account string) (kept []string, _ error) {
			if account == first.AccountFP {
				kept = []string{testHash}
			}
			return kept, down
		}, clock.db)
		if (o.Err == nil) != (down == nil) || o.AccountFP == first.AccountFP || len(f.Questions) != 0 {
			t.Errorf("the second user is asked for %v: %v", f.Questions, o.Err)
		}
	}
}

// Too many accounts of one sort leave out the last of that sort, and none of the other. Whoever
// asks which accounts count is told the same ones.
func TestAccountsOfEachSortHaveTheirOwnBound(t *testing.T) {
	f := servedtest.New(t, config.DebridPremiumize)
	var log strings.Builder
	cfg := config.Debrid{}
	for i := range 40 {
		kind := config.DebridPremiumize
		if i%2 == 0 {
			kind = config.DebridRealDebrid
		}
		cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: fmt.Sprint("a", i), Kind: kind, Enabled: true, Priority: i, APIKey: fmt.Sprint(testKey, i)})
	}
	s := debrid.NewService(cfg, f.Options(debrid.Options{Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn}))}))
	defer s.Close()
	s.ActivateKeep(false)
	for range 2 {
		served, listed := 0, 0
		var takers []string
		for _, a := range s.KeepInventories(t.Context()) {
			if takers = append(takers, a.CredentialFP); !s.KeepTakes(a.ProviderID) {
				t.Errorf("%s takes nothing", a.ProviderID)
			}
			if a.Cached != nil {
				served++
			} else if a.ProviderID != "" {
				listed++
			} else {
				t.Errorf("an account that nobody can read: %v", a.Err)
			}
		}
		if served != 16 || listed != 16 {
			t.Errorf("%d without items and %d with", served, listed)
		}
		if !slices.Equal(s.KeepTakers(), takers) || s.KeepTakes("a32") || s.KeepTakes("a39") {
			t.Errorf("takers %v, want %v", s.KeepTakers(), takers)
		}
	}
	if n := strings.Count(log.String(), "too many"); n != 8 {
		t.Errorf("told %d times of 8 accounts", n)
	}
}

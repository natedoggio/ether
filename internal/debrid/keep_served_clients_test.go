package debrid_test

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/debrid/servedtest"
	"github.com/braedonsaunders/ether/internal/store"
)

// servedClients are the services without items that Keep asks, and what one of their
// questions takes.
var servedClients = map[string]struct {
	batch  int
	look   int            // questions in a reading, by Ether's own share of a minute; 0: it has none
	match  map[string]int // what one release asks that is there, with its files
	play   map[string]int // what the opening of a kept file asks
	ended  error          // what a reading says when it may give nothing
	noLink string         // why it does not open one that is cached and has no link
}{
	config.DebridPremiumize: {batch: 50, ended: debrid.ErrAuth, match: map[string]int{"cached": 1, "files": 1}, play: map[string]int{"files": 1}, noLink: "link"},
	config.DebridDebridge:   {batch: 100, match: map[string]int{"cached": 2}, play: map[string]int{"cached": 1, "stream": 1}, noLink: "link"},
	config.DebridEasyDebrid: {batch: 100, look: 19, ended: debrid.ErrAuth, match: map[string]int{"cached": 1, "files": 1}, play: map[string]int{"files": 1, "link": 1}, noLink: "unavailable"},
}

// servedClient is the real client of a kind, on an account whose service follows a script.
func servedClient(t *testing.T, kind string) (*debrid.Service, *servedtest.Service, *servedClock) {
	t.Helper()
	f, clock := servedtest.New(t, kind), &servedClock{}
	clock.add(1_900_000_000_000 * time.Millisecond)
	f.NowForLinks = clock.now
	f.Files[testHash] = []debrid.File{{Path: heldPath, Size: heldSize}, {Path: "Show/extra.mkv", Size: 5}}
	s := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "served", Kind: kind, Enabled: true, APIKey: testKey, BaseURL: "https://provider.invalid"}}},
		f.Wire(debrid.Options{DB: store.OpenTest(t), Now: clock.now, InstallID: "0123456789abcdef0123456789abcdef", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", ReadyPolls: 1}}))
	t.Cleanup(s.Close)
	s.ActivateKeep(false)
	return s, f, clock
}

func eachServedClient(t *testing.T, run func(t *testing.T, kind string)) {
	for _, kind := range config.DebridKinds {
		t.Run(kind, func(t *testing.T) {
			s, _, _ := servedClient(t, kind)
			if _, ok := servedClients[kind]; ok != s.KeepServes("served") {
				t.Errorf("it serves: %t, and is tested: %t", !ok, ok)
			} else if ok {
				run(t, kind)
			}
		})
	}
}

// Each service is asked for what is kept there in as few questions as it takes. A yes, a no and
// no answer stay apart, and what cannot be an answer to the question is none.
func TestServedClientsAreAsked(t *testing.T) {
	eachServedClient(t, func(t *testing.T, kind string) {
		s, f, clock := servedClient(t, kind)
		var hashes []string
		for n := 1; n <= 2*servedClients[kind].batch+1; n++ {
			hashes = append(hashes, servedHash(n))
		}
		f.Says = func(hash string) (bool, bool) { return hash != servedHash(2), hash != servedHash(4) }
		o := s.AskKeepAccount(t.Context(), "served", tracks(hashes...), clock.db)
		if o.Err != nil || len(o.Rows) != len(hashes)-2 || !slices.Equal(o.Unanswered, []string{servedHash(4)}) || o.AccountFP == "" {
			t.Errorf("%d there, no answer for %v, %v", len(o.Rows), o.Unanswered, o.Err)
		}
		if want := map[string]int{"account": 1, "cached": 3}; !maps.Equal(f.Reads, want) || !slices.Equal(slices.Concat(f.Questions...), hashes) {
			t.Errorf("it was asked %v, want %v", f.Reads, want)
		}
	})
}

// An answer has the files too where one request says both. That for as many season packs as one
// question takes is read whole. One that is longer than what Ether reads says nothing of its
// torrents, and the others are asked for all the same.
func TestServedClientsWithLongAnswers(t *testing.T) {
	s, f, clock := servedClient(t, config.DebridDebridge)
	batch := servedClients[config.DebridDebridge].batch
	pack := func(files, name int) (out []debrid.File) {
		for i := range files {
			out = append(out, debrid.File{Path: fmt.Sprintf("Season/%0*d.mkv", name, i), Size: 1 << 30})
		}
		return out
	}
	var hashes []string
	for n := 1; n <= 6*batch; n++ {
		hashes = append(hashes, servedHash(n))
		f.Files[servedHash(n)] = pack(40, 160)
	}
	if o := s.AskKeepAccount(t.Context(), "served", tracks(hashes...), clock.db); !o.Whole() || len(o.Rows) != len(hashes) {
		t.Fatalf("%d there: %v", len(o.Rows), o.Err)
	}
	long := slices.Clone(hashes[batch : 2*batch])
	f.Files[long[0]] = pack(40000, 1000)
	clock.add(time.Hour)
	if o := s.AskKeepAccount(t.Context(), "served", tracks(hashes...), clock.db); !o.Whole() || len(o.Rows) != len(hashes)-batch || !slices.Equal(o.Unanswered, long) {
		t.Errorf("%d there, nothing said of %d: %v", len(o.Rows), len(o.Unanswered), o.Err)
	}
	// Alone it is more than a quarter without an answer: no list.
	clock.add(time.Hour)
	if o := s.AskKeepAccount(t.Context(), "served", tracks(long...), clock.db); o.CanProveAbsence() || o.Answered() || len(o.Rows) != 0 || !slices.Equal(o.Unanswered, long) {
		t.Errorf("%d there, nothing said of %d: %v", len(o.Rows), len(o.Unanswered), o.Err)
	}
}

// Where Ether may ask no more in the minute a reading ends and is not whole: a yes counts, and
// it is not begun again before its time. One that can ask for nothing is made again soon.
func TestServedClientsHaveNoMoreRoom(t *testing.T) {
	eachServedClient(t, func(t *testing.T, kind string) {
		s, f, clock := servedClient(t, kind)
		client := servedClients[kind]
		if client.look == 0 {
			return
		}
		var hashes []string
		for n := 1; n <= client.look*client.batch+1; n++ {
			hashes = append(hashes, servedHash(n))
		}
		f.Says = func(hash string) (bool, bool) { return hash != hashes[0], true }
		o := s.AskKeepAccount(t.Context(), "served", tracks(hashes...), clock.db)
		if o.CanProveAbsence() || o.Answered() || !o.CanShowPresence() || len(o.Rows) != len(hashes)-2 || !slices.Equal(o.Unanswered, []string{hashes[0], hashes[len(hashes)-1]}) || !core.SourceRetryAt(o.Err).IsZero() {
			t.Errorf("%d there, nothing said of %v: %v", len(o.Rows), o.Unanswered, o.Err)
		}
		f.Questions = nil
		if o = s.AskKeepAccount(t.Context(), "served", tracks(hashes...), clock.db); core.SourceRetryAt(o.Err).IsZero() || len(f.Questions) != 0 {
			t.Errorf("a reading in the same minute asks %d times: %v", len(f.Questions), o.Err)
		}
		if in := s.KeepAddIn(t.Context(), "served", debrid.KeepNeed{}); in <= 0 || in > time.Minute {
			t.Errorf("titles wait %s for it", in) // in line, without a search
		}
		clock.add(2 * time.Minute)
		if in := s.KeepAddIn(t.Context(), "served", debrid.KeepNeed{}); in != 0 {
			t.Errorf("titles still wait %s for it", in)
		}
		if o = s.AskKeepAccount(t.Context(), "served", tracks(hashes[1:]...), clock.db); !o.Whole() || len(o.Rows) != len(hashes)-1 {
			t.Errorf("%d there: %v", len(o.Rows), o.Err)
		}
	})
}

// A service that is down, whose account has ended, or who does not say whose it is says nothing
// of what is kept there. The account is asked first, so nothing else is asked then.
func TestServedClientsThatSayNothing(t *testing.T) {
	eachServedClient(t, func(t *testing.T, kind string) {
		for _, tc := range []struct {
			name string
			set  func(f *servedtest.Service)
			err  error
		}{
			{"down", func(f *servedtest.Service) { f.Down = debrid.ErrTransport }, nil},
			{"the subscription ended, or the bytes of the month", func(f *servedtest.Service) { f.Lapsed = true }, servedClients[kind].ended},
			{"nobody's account", func(f *servedtest.Service) { f.User = "" }, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, f, clock := servedClient(t, kind)
				f.Says = func(string) (bool, bool) { return false, true }
				tc.set(f)
				o := s.AskKeepAccount(t.Context(), "served", tracks(testHash, servedHash(1)), clock.db)
				if o.Err == nil || tc.err != nil && !errors.Is(o.Err, tc.err) || o.Coverage == debrid.CoverageComplete || len(o.Rows) != 0 || f.Reads["cached"] != 0 {
					t.Errorf("coverage %d, %d there, asked %v: %v", o.Coverage, len(o.Rows), f.Reads, o.Err)
				}
			})
		}
	})
}

// The matcher asks once whether a release is there and once for its files.
func TestServedClientsGiveFiles(t *testing.T) {
	eachServedClient(t, func(t *testing.T, kind string) {
		s, f, _ := servedClient(t, kind)
		a := s.KeepInventories(t.Context())[0].Refresh(t.Context())
		if a.Err != nil || a.Cached == nil {
			t.Fatalf("%+v", a)
		}
		f.Says = func(hash string) (bool, bool) { return hash == testHash, true }
		clear(f.Reads)
		said, err := a.Cached(t.Context(), []string{testHash, servedHash(1)})
		if err != nil || !said[testHash] || said[servedHash(1)] || len(said) != 2 {
			t.Errorf("%v, %v", said, err)
		}
		files, err := a.Files(t.Context(), testHash, core.ServedItem(testHash))
		if err != nil || len(files) != 2 || files[0].Path != heldPath || files[0].Size != heldSize || !files[0].Selected {
			t.Errorf("%+v, %v", files, err)
		}
		if want := servedClients[kind].match; !maps.Equal(f.Reads, want) {
			t.Errorf("a match asks %v, want %v", f.Reads, want)
		}
		if _, err := a.Files(t.Context(), servedHash(1), core.ServedItem(servedHash(1))); !errors.Is(err, debrid.ErrGone) {
			t.Errorf("files of what is not there: %v", err)
		}
	})
}

// Play opens the kept file with as few requests as the service allows, and gets a new link the
// same way when the first one has run out.
func TestServedClientsOpen(t *testing.T) {
	eachServedClient(t, func(t *testing.T, kind string) {
		for _, tc := range []struct {
			name   string
			set    func(f *servedtest.Service)
			reason string // "" opens
		}{
			{"there", func(*servedtest.Service) {}, ""},
			{"not cached any more", func(f *servedtest.Service) { f.Says = func(string) (bool, bool) { return false, true } }, "gone"},
			{"no link", func(f *servedtest.Service) { f.NoLink = core.ErrNotCached }, servedClients[kind].noLink},
			{"down", func(f *servedtest.Service) { f.Down = debrid.ErrTransport }, "unavailable"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, f, clock := servedClient(t, kind)
				rel, item := heldRelease()
				item.ProviderID, item.CredentialFP, item.ItemID = "served", s.KeepCredentials()["served"], core.ServedItem(testHash)
				tc.set(f)
				data, err := s.OpenHeld(core.WithExplicitPlay(t.Context()), rel, item)
				if tc.reason != "" {
					if got := debrid.HeldOpenReason(err); err == nil || got != tc.reason {
						t.Fatalf("%q, want %q: %v", got, tc.reason, err)
					}
					return
				}
				p, derr := debrid.DecodePayload(data)
				want := "https://media.example/" + testHash + "/" + heldPath
				if err != nil || derr != nil || p.URL != want || p.Path != heldPath || p.TorrentID != item.ItemID || !p.Expires.After(clock.now()) {
					t.Fatalf("%+v, %v, %v", p, err, derr)
				}
				if want := servedClients[kind].play; !maps.Equal(f.Reads, want) {
					t.Errorf("a play asks %v, want %v", f.Reads, want)
				}
				clock.add(24 * time.Hour)
				clear(f.Reads)
				if again, err := s.Refresh(core.WithExplicitPlay(t.Context()), p, true); err != nil || again.URL != want || !again.Expires.After(p.Expires) {
					t.Errorf("a new link: %+v, %v", again, err)
				}
				if want := servedClients[kind].play; !maps.Equal(f.Reads, want) {
					t.Errorf("a new link asks %v, want %v", f.Reads, want)
				}
			})
		}
	})
}

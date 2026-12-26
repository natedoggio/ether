package runner_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/debrid/servedtest"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// servedWorld keeps films with a service that has no items, and beside it, if the test wants
// one, an ordinary account, in the order of kinds. All between the runner and what the
// services say is as it is.
type servedWorld struct {
	*testing.T
	db       *sql.DB
	st       *keep.Store
	service  *servedtest.Service
	other    *countedAccount // the time is its
	stranger *countedAccount // behind every other key than the usual one
	svc      *debrid.Service
	vault    vault.Store
	turn     func(context.Context) error
	start    func()
	searches int
	finds    func(film int) []core.Release // of a search
}

const servedKind = config.DebridPremiumize

func servedHash(film, release int) string { return fmt.Sprintf("%040x", film<<8+release) }

func servedRow(film, release int) core.Release {
	return core.Release{ID: fmt.Sprintf("r%d-%d", film, release), IndexerID: "idx", Name: fmt.Sprintf("Film.1999.1080p.WEB-DL.DDP5.1.H.264-G%d", release), Size: 4000 << 20, Protocol: core.ProtocolTorrent, InfoHash: servedHash(film, release)}
}

// newServedWorld has an account of each kind, in this order. servedKind is the service.
func newServedWorld(t *testing.T, kinds ...string) *servedWorld {
	t.Helper()
	return servedWorldOf(t, servedKind, false, kinds...)
}

// servedWorldOf has service as the one without items, with its real client or a scripted one.
func servedWorldOf(t *testing.T, service string, client bool, kinds ...string) *servedWorld {
	t.Helper()
	ctx := t.Context()
	w := &servedWorld{T: t, db: store.OpenTest(t), other: &countedAccount{seen: map[string]int{}, sent: map[string]int{}, at: time.UnixMilli(1_900_000_000_000)}}
	if store.DialectOf(w.db) != store.SQLite {
		t.Skip("what is asked does not depend on the database")
	}
	w.finds = func(film int) []core.Release { return []core.Release{servedRow(film, 1), servedRow(film, 2)} }
	w.service = servedtest.New(t, service)
	w.service.NowForLinks = w.other.now
	for film := 1; film <= 30; film++ {
		for release := 1; release <= 2; release++ {
			row := servedRow(film, release)
			w.service.Files[row.InfoHash] = []debrid.File{{Path: row.Name + "/" + row.Name + ".mkv", Size: row.Size}}
		}
	}
	_, err := w.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL, pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`)
	check(t, err)
	w.st = keep.NewStore(w.db, w.other.now)
	w.st.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.other.now(), nil })
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: w.db})
	check(t, err)
	w.vault = v
	cfg := config.Debrid{}
	for i, kind := range kinds {
		cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: kind, Kind: kind, Enabled: true, Priority: i, APIKey: "test-key-123", BaseURL: "https://provider.invalid"})
		if kind != service {
			w.other.kind = kind
		}
	}
	const install = "0123456789abcdef0123456789abcdef"
	yes := func() bool { return true }
	options := w.service.Options
	if client {
		options = w.service.Wire
	}
	w.start = func() {
		svc := debrid.NewService(cfg, options(debrid.Options{DB: w.db, InstallID: install, Now: w.other.now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: w}, ReadyPolls: 1, PollInterval: time.Millisecond}}))
		t.Cleanup(svc.Close)
		svc.ActivateKeep(false)
		w.svc = svc
		w.st.SetRepairs(keep.RepairEnv{Takes: svc.KeepTakes, Takers: svc.KeepTakers, Proves: svc.KeepProvesAbsence})
		w.st.IndexList(func() keep.ListAccounts { return keep.ListAccounts{Configured: svc.KeepCredentials()} })
		w.turn = runner.Term(runner.Runner{Store: w.st, Enabled: yes, AddsOn: svc.KeepAvailable,
			Repairs: &runner.Repairs{Known: func(context.Context) (bool, error) { return true, nil }, RefusedKnown: func(context.Context) (bool, error) { return true, nil }},
			NewPass: match.Sources{Store: w.st, Vault: v, InstallID: install, Download: yes,
				Title: func(_ context.Context, k core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: k, Type: core.TypeMovie, IDs: core.IDs{TMDB: k.TMDB()}, Title: "Film", Year: 1999}, nil
				},
				Search: func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
					w.searches++
					return w.finds(int(title.Key.TMDB())), nil
				},
				Inventories: svc.KeepInventories, Add: svc.AcquireForKeep, AddIn: svc.KeepAddIn, ResumeSelection: svc.ResumeKeepSelection,
				Claim: svc.ReadKeepClaim, RemovalStarted: svc.KeepAdoptionRemovalStarted,
			}.LeaderPass,
			Reconcile: &runner.Reconcile{Credentials: svc.KeepCredentials, Observe: svc.ObserveKeepAccount, Serves: svc.KeepServes, Ask: svc.AskKeepAccount, RemovalStarted: svc.KeepAdoptionRemovalStarted,
				Evidence: match.ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Last: svc.LastKeepReading, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: w.st.DatabaseTime, Download: yes, Content: match.Content(v, nil)}.Pass}}, "node")
	}
	w.start()
	return w
}

// RoundTrip is the service with items.
func (w *servedWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	if w.stranger != nil && !strings.Contains(r.Header.Get("Authorization"), "test-key-123") {
		w.stranger.at = w.other.now()
		return w.stranger.RoundTrip(r)
	}
	return w.other.RoundTrip(r)
}

// want has people keep a film.
func (w *servedWorld) want(film int) {
	w.Helper()
	k, err := w.st.Add(w.Context(), keep.Keep{TitleKey: core.MovieKey(int64(film)), Profile: "1080p"}, keep.Reason{Reason: "owner", Source: "1"})
	check(w.T, err)
	_, err = w.st.AddJob(w.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd})
	check(w.T, err)
}

// keep has people keep films first to last, and gives them a time to get their copies.
func (w *servedWorld) keep(first, last int) {
	w.Helper()
	for film := first; film <= last; film++ {
		w.want(film)
	}
	w.turns(time.Hour)
}

func (w *servedWorld) turns(d time.Duration) {
	w.Helper()
	for end := w.other.now().Add(d); w.other.now().Before(end); w.other.advance(5 * time.Minute) {
		if err := w.turn(w.Context()); err != nil && !errors.Is(err, w.service.Down) {
			w.Fatal(err)
		}
	}
}

func (w *servedWorld) count(q string, args ...any) (n int) {
	w.Helper()
	check(w.T, w.db.QueryRowContext(w.Context(), q, args...).Scan(&n))
	return n
}

// says has the service say no to some films and nothing of others from now on.
func (w *servedWorld) says(no, silent func(film, release int) bool) {
	w.service.With(func() {
		w.service.Says = func(hash string) (is, known bool) {
			var n int
			_, _ = fmt.Sscanf(hash, "%x", &n)
			return no == nil || !no(n>>8, n&0xff), silent == nil || !silent(n>>8, n&0xff)
		}
	})
}

func everyFilm(int, int) bool { return true }

// has is the release that a film is bound to and where, "" without a copy that is there.
func (w *servedWorld) has(film int) string {
	w.Helper()
	var hash, provider, origin string
	err := w.db.QueryRowContext(w.Context(), `SELECT h.content_key,r.provider_id,r.origin FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id JOIN keep_routes r ON r.hold_id=h.id
 WHERE b.title_key=? AND r.status='present' ORDER BY r.provider_id LIMIT 1`, core.MovieKey(int64(film))).Scan(&hash, &provider, &origin)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	check(w.T, err)
	var n int
	_, _ = fmt.Sscanf(hash, "%x", &n)
	return fmt.Sprintf("%d at %s, %s", n&0xff, provider, origin)
}

func (w *servedWorld) jobs() (out string) {
	w.Helper()
	check(w.T, w.db.QueryRowContext(w.Context(), `SELECT COALESCE((SELECT group_concat(kind||' '||status||' '||outcome||' '||reason) FROM keep_jobs),'')||'; '||COALESCE((SELECT group_concat(cause||' '||why) FROM keep_losses),'')`).Scan(&out))
	return out
}

const (
	losses  = `SELECT COUNT(*) FROM keep_losses`
	present = `SELECT COUNT(*) FROM keep_routes WHERE status='present'`
	freezes = `SELECT COUNT(*) FROM keep_account_freezes`
)

// A household whose only service has no items keeps films there: the best release that it has
// cached, with one search and nothing sent. A restart changes nothing, and a film of which it
// has no release waits as one that nobody has found yet, until it has one.
func TestServiceWithoutItemsKeeps(t *testing.T) {
	w := newServedWorld(t, servedKind)
	w.says(func(film, release int) bool { return film == 2 && release == 1 || film == 3 }, nil)
	w.keep(1, 3)
	for film, want := range map[int]string{1: "1 at premiumize, served", 2: "2 at premiumize, served", 3: ""} {
		if got := w.has(film); got != want {
			t.Errorf("film %d has %q, want %q; %s", film, got, want, w.jobs())
		}
	}
	if w.searches != 3 || w.count(`SELECT COUNT(*) FROM keep_dispatches`) != 0 {
		t.Errorf("%d searches, %d adds", w.searches, w.count(`SELECT COUNT(*) FROM keep_dispatches`))
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE status='waiting' AND outcome='no-release'`); n != 1 {
		t.Errorf("%d films wait as without a release: %s", n, w.jobs())
	}
	w.start()
	w.says(nil, nil)
	w.turns(25 * time.Hour) // keep.NoReleaseWait
	if got := w.has(3); got != "1 at premiumize, served" || w.searches != 4 {
		t.Errorf("once it is cached the film has %q after %d searches: %s", got, w.searches, w.jobs())
	}
}

// What the service says of what is kept counts for as much as the control beside it. There is
// no loss, no search and no add in any of these, whoever is wrong.
func TestServiceWithoutItemsIsWrong(t *testing.T) {
	const films = 24
	for _, tc := range []struct {
		name   string
		films  int
		lie    func(w *servedWorld)
		frozen bool
		misses int // first evidence that stands at the end of it
	}{
		{"a no for all", films, func(w *servedWorld) { w.says(everyFilm, nil) }, true, films},
		{"a no for half", films, func(w *servedWorld) { w.says(func(film, _ int) bool { return film%2 == 0 }, nil) }, true, films / 2},
		{"a no for two of two", 2, func(w *servedWorld) { w.says(everyFilm, nil) }, true, 2},
		{"no answer for all", films, func(w *servedWorld) { w.says(everyFilm, everyFilm) }, false, 0},
		{"a few answers, all no", films, func(w *servedWorld) { w.says(everyFilm, func(film, _ int) bool { return film > 3 }) }, false, 0},
		{"no answer for a quarter, and a no for the others", films, func(w *servedWorld) { w.says(everyFilm, func(film, _ int) bool { return film%4 == 0 }) }, true, films * 3 / 4},
		{"nothing at all", films, func(w *servedWorld) { w.service.With(func() { w.service.Down = debrid.ErrTransport }) }, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newServedWorld(t, servedKind)
			w.keep(1, tc.films)
			if n := w.count(present); n != tc.films {
				t.Fatalf("%d of %d films have a copy: %s", n, tc.films, w.jobs())
			}
			w.searches = 0
			tc.lie(w)
			w.turns(30 * time.Hour)
			w.start()
			w.turns(30 * time.Hour)
			if w.count(losses) != 0 || w.count(present) != tc.films || w.searches != 0 {
				t.Fatalf("%d losses, %d copies, %d searches", w.count(losses), w.count(present), w.searches)
			}
			if got := w.count(freezes) == 1; got != tc.frozen {
				t.Errorf("a person is asked: %t, want %t", got, tc.frozen)
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_routes WHERE first_miss_at IS NOT NULL`); n != tc.misses {
				t.Errorf("%d misses, want %d", n, tc.misses)
			}
			// It is right again: nothing is left of it.
			w.service.With(func() { w.service.Down = nil })
			w.says(nil, nil)
			w.turns(7 * time.Hour)
			if w.count(freezes) != 0 || w.count(`SELECT COUNT(*) FROM keep_routes WHERE first_miss_at IS NOT NULL OR misses<>0`) != 0 || w.searches != 0 {
				t.Errorf("%d freezes, %d searches, and misses that stand", w.count(freezes), w.searches)
			}
		})
	}
}

// Two noes six hours apart lose a film while the service still has the others. It gets another
// release at once, and nobody tries to put the first one back.
func TestServiceWithoutItemsLosesOne(t *testing.T) {
	w := newServedWorld(t, servedKind)
	w.keep(1, 5)
	w.searches = 0
	w.says(func(film, release int) bool { return film == 4 && release == 1 }, nil)
	w.turns(6 * time.Hour)
	if w.count(losses) != 0 || w.has(4) == "" {
		t.Fatalf("one no lost it: %s", w.jobs())
	}
	w.turns(9 * time.Hour)
	if got := w.has(4); got != "2 at premiumize, served" || w.searches != 1 || w.count(losses+` WHERE ended IS NOT NULL`) != 1 {
		t.Fatalf("the film has %q after %d searches: %s", got, w.searches, w.jobs())
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_history WHERE event='repair-another' AND result='not-cached'`); n != 1 {
		t.Errorf("%d entries say why", n)
	}
}

// A single film has nothing beside it that shows whether its service is right. It takes a third
// no a day after the second. A yes in between begins it anew, and a second film ends it.
func TestServiceWithoutItemsAndOneFilm(t *testing.T) {
	first := func(film, release int) bool { return film == 1 && release == 1 }
	for _, tc := range []struct {
		name  string
		after func(w *servedWorld)
		lost  bool
		hours int // after that
	}{
		{"a no for a day", nil, false, 24},
		{"a no for a day and a half", nil, true, 40},
		{"a yes in between", func(w *servedWorld) { w.says(nil, nil); w.turns(7 * time.Hour); w.says(first, nil) }, false, 24},
		{"no answer for a week", func(w *servedWorld) { w.says(first, everyFilm) }, false, 7 * 24},
		{"another film beside it", func(w *servedWorld) { w.keep(2, 2) }, true, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newServedWorld(t, servedKind)
			w.keep(1, 1)
			w.searches = 0
			w.says(first, nil)
			if w.turns(13 * time.Hour); w.count(losses) != 0 || w.count(freezes) != 0 {
				t.Fatalf("two noes: %d freezes; %s", w.count(freezes), w.jobs())
			}
			if tc.after != nil {
				tc.after(w)
			}
			w.start()
			w.turns(time.Duration(tc.hours-13) * time.Hour)
			if tc.name == "another film beside it" {
				w.turns(13 * time.Hour)
			}
			if got := w.count(losses) == 1; got != tc.lost || w.count(freezes) != 0 {
				t.Fatalf("lost %t, want %t, %d freezes; %s", got, tc.lost, w.count(freezes), w.jobs())
			}
			want := "1 at premiumize, served"
			if tc.lost {
				want = "2 at premiumize, served"
			}
			if got := w.has(1); got != want {
				t.Errorf("the film has %q, want %q: %s", got, want, w.jobs())
			}
		})
	}
}

// The owner ends a freeze that is right after all: the films that he was shown are lost, and get
// what else the service has.
func TestOwnerBelievesAServiceWithoutItems(t *testing.T) {
	w := newServedWorld(t, servedKind)
	w.keep(1, 4)
	w.says(func(_, release int) bool { return release == 1 }, nil)
	w.turns(20 * time.Hour)
	_, err := w.db.ExecContext(w.Context(), `UPDATE keep_list_reads SET done=1`) // nobody indexes the list here
	check(t, err)
	service, owner := keep.Service{Store: w.st, Configured: w.svc.KeepCredentials}, keep.Principal{ID: 1, Owner: true}
	list, err := service.Query(w.Context(), owner, keep.ListQuery{}, 1, 20, keep.Evidence{Configured: w.svc.KeepCredentials()})
	check(t, err)
	if len(list.Frozen) != 1 || list.Frozen[0].ProviderID != servedKind || list.Frozen[0].Missing != 4 {
		t.Fatalf("a person sees %+v", list.Frozen)
	}
	check(t, service.ConfirmLoss(w.Context(), owner, servedKind, list.Frozen[0].Set))
	w.turns(3 * time.Hour)
	for film := 1; film <= 4; film++ {
		if got := w.has(film); got != "2 at premiumize, served" {
			t.Errorf("film %d has %q: %s", film, got, w.jobs())
		}
	}
}

// Beside an account that takes adds each release goes to the accounts in the owner's order. A
// lesser one that the service has cached is never taken while an account gets the best, and
// what the service has cached costs no add if it is asked first.
func TestServiceWithoutItemsBesideAnAccount(t *testing.T) {
	const rd = config.DebridRealDebrid
	for _, tc := range []struct {
		name  string
		kinds []string
		no    func(film, release int) bool
		dead  bool // the account refuses the best release
		want  string
		adds  int
	}{
		{"asked first, and it has the best", []string{servedKind, rd}, nil, false, "1 at premiumize, served", 0},
		{"asked first, and it has only a lesser one", []string{servedKind, rd}, func(_, release int) bool { return release == 1 }, false, "1 at realdebrid, added", 1},
		{"asked second, and it has a lesser one", []string{rd, servedKind}, func(_, release int) bool { return release == 1 }, false, "1 at realdebrid, added", 1},
		{"asked second for what the account refuses", []string{rd, servedKind}, nil, true, "1 at premiumize, served", 1},
		{"neither has the best", []string{rd, servedKind}, func(_, release int) bool { return release == 1 }, true, "2 at realdebrid, added", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newServedWorld(t, tc.kinds...)
			if tc.dead {
				w.other.dead = map[string]bool{servedHash(1, 1): true}
			}
			w.says(tc.no, nil)
			w.keep(1, 1)
			w.turns(2 * time.Hour)
			if got := w.has(1); got != tc.want || w.other.seen["add"] != tc.adds {
				t.Errorf("the film has %q after %d adds, want %q after %d: %s", got, w.other.seen["add"], tc.want, tc.adds, w.jobs())
			}
		})
	}
}

// A copy that the service has no more goes on to the account beside it, the lost release first.
func TestLostAtAServiceGoesToTheAccount(t *testing.T) {
	w := newServedWorld(t, servedKind, config.DebridRealDebrid)
	w.keep(1, 5)
	w.says(func(film, _ int) bool { return film == 2 }, nil)
	w.turns(16 * time.Hour)
	if got := w.has(2); got != "1 at realdebrid, added" || w.other.seen["add"] != 1 {
		t.Errorf("the film has %q after %d adds: %s", got, w.other.seen["add"], w.jobs())
	}
}

// Each reading asks for all films at once.
func TestServiceWithoutItemsIsAskedForAll(t *testing.T) {
	w := newServedWorld(t, servedKind)
	w.keep(1, 12)
	for range 2 {
		w.service.With(func() { w.service.Questions = nil })
		w.turns(6 * time.Hour)
		if len(w.service.Questions) != 1 || len(w.service.Questions[0]) != 12 {
			t.Errorf("asked %v", w.service.Questions)
		}
	}
}

type noSearch struct{ *testing.T }

func (noSearch) Name() string { return "idx" }
func (n noSearch) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	n.Error("Play searches")
	return nil, errors.New("no search")
}
func (noSearch) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, errors.New("no NZB")
}

// Play opens a kept film at the service after a start of everything, without a search, and
// leaves nothing there.
func TestPlayAtAServiceWithoutItems(t *testing.T) {
	w := newServedWorld(t, servedKind)
	w.keep(1, 1)
	w.start()
	w.play(1)
	if w.service.Reads["link"] != 1 || w.searches != 1 {
		t.Errorf("a play asks %v, and there were %d searches", w.service.Reads, w.searches)
	}
}

// play has somebody play a kept film, whose best release is the one that is kept.
func (w *servedWorld) play(n int) {
	t := w.T
	t.Helper()
	mirror := &keep.Mirror{Configured: w.svc.KeepCredentials}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); mirror.Run(ctx, w.st, nil, nil) }()
	defer func() { stop(); <-done }()
	film := core.MovieKey(int64(n))
	for end := time.Now().Add(20 * time.Second); len(mirror.LookupAll(film, nil)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the film is not ready to play")
		}
	}
	cfg := config.Defaults(t.TempDir())
	cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "1080p", "1080p", nil
	play := resolver.New(debrid.NewIndexer(noSearch{t}, w.svc), nil, w.db, cfg, resolver.Options{Vault: w.vault, KeptCopies: mirror.LookupAll, KeptContents: mirror.Contents, KeptCredentials: w.svc.KeepCredentials,
		KeptOpen: func(keep.Held) func(string) { return func(string) {} }, FetchHeld: debrid.NewIndexer(noSearch{t}, w.svc).FetchHeld})
	defer play.Close()
	res, err := play.Resolve(core.WithExplicitPlay(ctx), core.ResolveRequest{Title: &core.Title{Key: film, Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(n)}, Title: "Film", Year: 1999, Runtime: 136 * time.Minute, Released: time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC)},
		Client: core.ClientCaps{Product: "Plex Web", MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac", "ac3"}}})
	if err != nil || res.Release.InfoHash != servedHash(n, 1) {
		t.Fatalf("%+v, %v; %+v", res, err, play.KeptPlayStatus()["fellThrough"])
	}
}

// Each service, with its real client: films are kept by one question for each and one for its
// files, stay after a start, play, are lost by two noes, and are lost by no silence. The wire
// fails the test on every other request, so nothing is ever left there.
func TestEachServiceWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		match map[string]int // what a film with its best release there asks, beside the account
	}{
		{config.DebridPremiumize, map[string]int{"cached": 1, "files": 1}},
		{config.DebridEasyDebrid, map[string]int{"cached": 1, "files": 1}},
		{config.DebridDebridge, map[string]int{"cached": 2}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			w := servedWorldOf(t, tc.kind, true, tc.kind)
			at := func(release int) string { return fmt.Sprintf("%d at %s, served", release, tc.kind) }
			w.keep(1, 1)
			asked := maps.Clone(w.service.Reads)
			if delete(asked, "account"); !maps.Equal(asked, tc.match) || w.has(1) != at(1) {
				t.Errorf("a film with %q asks %v; %s", w.has(1), asked, w.jobs())
			}
			w.says(func(film, release int) bool { return film == 2 && release == 1 }, nil)
			w.keep(2, 6)
			w.start()
			if got := w.has(2); got != at(2) || w.count(present) != 6 {
				t.Fatalf("%q, and %d of 6 films have a copy: %s", got, w.count(present), w.jobs())
			}
			w.play(1)
			w.service.With(func() { w.service.Down = debrid.ErrTransport })
			w.turns(20 * time.Hour)
			w.service.With(func() { w.service.Down, w.service.Lapsed = nil, true })
			w.says(everyFilm, nil)
			w.turns(20 * time.Hour)
			if w.count(losses) != 0 || w.count(freezes) != 0 {
				t.Fatalf("%d losses, %d freezes: %s", w.count(losses), w.count(freezes), w.jobs())
			}
			w.service.With(func() { w.service.Lapsed = false })
			w.says(func(film, release int) bool { return film == 2 && release == 1 || film == 4 && release == 1 }, nil)
			w.turns(16 * time.Hour)
			if got := w.has(4); got != at(2) || w.count(losses) != 1 || w.count(present) != 6 {
				t.Errorf("film 4 has %q, %d losses, %d copies: %s", got, w.count(losses), w.count(present), w.jobs())
			}
		})
	}
}

// While the service says nothing, or fails, the films that wait for it cost little: it is asked
// now and then, as any account that cannot be read, and they get their copies once it answers.
func TestFilmsWaitForAServiceWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name  string
		quiet func(w *servedWorld)
		asked int // at most, of its account and for films
	}{
		{"it says nothing", func(w *servedWorld) { w.says(nil, everyFilm) }, 70},
		{"it fails", func(w *servedWorld) { w.service.With(func() { w.service.Down = debrid.ErrTransport }) }, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newServedWorld(t, servedKind)
			tc.quiet(w)
			w.keep(1, 10)
			w.turns(5 * time.Hour)
			if n := w.service.Reads["account"] + w.service.Reads["cached"]; n > tc.asked || w.count(present) != 0 {
				t.Errorf("asked %v: %s", w.service.Reads, w.jobs())
			}
			w.service.With(func() { w.service.Down = nil })
			w.says(nil, nil)
			w.turns(2 * time.Hour)
			if n := w.count(present); n != 10 {
				t.Errorf("%d of 10 films have a copy: %s", n, w.jobs())
			}
		})
	}
}

// firstRelease is of one film alone.
func firstRelease(n int) func(film, release int) bool {
	return func(film, release int) bool { return film == n && release == 1 }
}

// A Play that gets no link after all has read the files, which is a yes.
func TestYesOfAPlayWithoutALink(t *testing.T) {
	w := newServedWorld(t, servedKind)
	w.keep(1, 3)
	w.says(firstRelease(1), nil)
	w.turns(6 * time.Hour)
	w.says(nil, nil)
	w.service.With(func() { w.service.NoLink = debrid.ErrTransport })
	row := servedRow(1, 1)
	file := w.service.Files[row.InfoHash][0]
	if _, err := w.svc.OpenHeld(w.Context(), row, debrid.HeldItem{InfoHash: row.InfoHash, Path: file.Path, Size: file.Size, ProviderID: servedKind, CredentialFP: w.svc.KeepCredentials()[servedKind], ItemID: core.ServedItem(row.InfoHash)}); err == nil || w.service.Reads["link"] != 1 {
		t.Fatalf("%v, %v", err, w.service.Reads)
	}
	w.says(firstRelease(1), nil)
	if w.turns(6 * time.Hour); w.count(losses) != 0 {
		t.Fatalf("lost in spite of a yes: %s", w.jobs())
	}
	if w.turns(7 * time.Hour); w.count(losses) != 1 {
		t.Errorf("a second no after it does not count: %s", w.jobs())
	}
}

// A yes that a search for another film gets ends the run of noes as well as one of a reading:
// the no after it is the first again.
func TestYesOfASearchCountsForAReading(t *testing.T) {
	w := newServedWorld(t, servedKind)
	w.keep(1, 2)
	w.says(firstRelease(1), nil)
	w.turns(6 * time.Hour)
	const missed = `SELECT COUNT(*) FROM keep_routes WHERE first_miss_at IS NOT NULL`
	if w.count(missed) != 1 {
		t.Fatal("no first no")
	}
	w.says(nil, nil)
	w.service.With(func() { w.service.Files[servedHash(1, 1)] = nil }) // so film 3 gets the other one
	w.finds = func(film int) []core.Release {
		if film == 3 {
			return []core.Release{servedRow(3, 1), servedRow(1, 1)}
		}
		return []core.Release{servedRow(film, 1), servedRow(film, 2)}
	}
	w.keep(3, 3)
	w.says(firstRelease(1), nil)
	w.turns(6 * time.Hour)
	if w.count(losses) != 0 || w.count(missed) != 1 {
		t.Fatalf("lost in spite of a yes: %s", w.jobs())
	}
	w.turns(7 * time.Hour)
	if w.count(losses) != 1 {
		t.Errorf("a second no after it does not count: %s", w.jobs())
	}
}

// Behind another key there can be another person. The service is not asked there for what is
// kept with the first one, whose copies stay as they are.
func TestAnotherUserIsNotAskedForTheFirst(t *testing.T) {
	w := newServedWorld(t, servedKind)
	w.keep(1, 3)
	w.service.With(func() { w.service.User, w.service.Questions = "somebody else", nil })
	w.svc.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: servedKind, Kind: servedKind, Enabled: true, APIKey: "another-key-456"}}})
	w.turns(13 * time.Hour)
	for _, q := range w.service.Questions {
		for film := 1; film <= 3; film++ {
			if slices.Contains(q, servedHash(film, 1)) {
				t.Errorf("asked for %v", q)
			}
		}
	}
	if w.count(losses) != 0 {
		t.Errorf("%d losses: %s", w.count(losses), w.jobs())
	}
}

// A search comes to the last of its releases, whatever the service says of those before: that
// they are not cached, that they are with no file for the film or with no list of files, or
// nothing. What cost a read of its files costs it once, and a step that may ask no more goes on
// where it stopped. Only a new start begins with the first release again.
func TestSearchComesToTheLastRelease(t *testing.T) {
	const cached, uncached, silent, unlisted = 'c', 'u', 's', 'l'
	for _, tc := range []struct {
		name         string
		before       string // what is said of the releases before the last one
		start        bool   // anew after the first step
		files, asked int    // that are read, and questions at most
	}{
		{"twelve that are not cached", strings.Repeat("u", 12), false, 1, 1},
		{"ten without the film's file", strings.Repeat("c", 10), false, 11, 2},
		{"thirty without it", strings.Repeat("c", 30), false, 31, 5},
		{"thirty, and a new start", strings.Repeat("c", 30), true, 40, 6},
		{"ten without a list of files", strings.Repeat("l", 10), false, 11, 2},
		{"more than a question takes", strings.Repeat("u", 119), false, 1, 3},
		{"nothing is said of fifty", strings.Repeat("s", 50), false, 1, 2},
		{"nothing of ten, and ten without the file", strings.Repeat("sc", 10), false, 11, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newServedWorld(t, servedKind)
			last := servedRow(1, len(tc.before)+1)
			w.finds = func(film int) (out []core.Release) {
				for release := range len(tc.before) + 1 {
					out = append(out, servedRow(film, release+1))
				}
				return out
			}
			for i, is := range tc.before {
				w.service.Files[servedHash(1, i+1)] = nil
				if is == cached {
					w.service.Files[servedHash(1, i+1)] = []debrid.File{{Path: "readme.txt", Size: 100}}
				}
			}
			w.service.Files[last.InfoHash] = []debrid.File{{Path: last.Name + ".mkv", Size: last.Size}}
			is := func(kind byte) func(_, release int) bool {
				return func(_, release int) bool { return release <= len(tc.before) && tc.before[release-1] == kind }
			}
			w.says(is(uncached), is(silent))
			w.want(1)
			w.turns(time.Minute)
			if tc.start {
				w.start()
			}
			w.turns(time.Hour)
			if got := w.has(1); got != fmt.Sprintf("%d at premiumize, served", len(tc.before)+1) {
				t.Fatalf("%q after %d searches, asked %v: %s", got, w.searches, w.service.Reads, w.jobs())
			}
			if n := w.service.Reads["files"]; n != tc.files || len(w.service.Questions) > tc.asked {
				t.Errorf("%d files read, want %d, in %d questions, want at most %d", n, tc.files, len(w.service.Questions), tc.asked)
			}
		})
	}
}

// Searches that found much take nothing from a later one, and what that has been past is not
// written into the job's history.
func TestSearchAfterMuchThatIsNotCached(t *testing.T) {
	w := newServedWorld(t, servedKind)
	w.finds = func(film int) (out []core.Release) {
		of, most := film, 11
		if w.searches <= 2 {
			of, most = 1+w.searches, 128
		}
		for release := 1; release <= most; release++ {
			out = append(out, servedRow(of, release))
		}
		return out
	}
	for release := 1; release <= 10; release++ {
		w.service.Files[servedHash(1, release)] = []debrid.File{{Path: "readme.txt", Size: 100}}
	}
	last := servedRow(1, 11)
	w.service.Files[last.InfoHash] = []debrid.File{{Path: last.Name + ".mkv", Size: last.Size}}
	w.says(func(film, _ int) bool { return film != 1 }, nil)
	w.want(1)
	for range 12 {
		w.other.advance(6 * time.Hour)
		w.turns(20 * time.Minute)
	}
	if got := w.has(1); got != "11 at premiumize, served" || w.service.Reads["files"] != 11 {
		t.Errorf("%q after %d searches, asked %v: %s", got, w.searches, w.service.Reads, w.jobs())
	}
}

// Sixteen accounts with a list are one thing and those without items another: one more of these
// takes nothing from the first.
func TestServiceWithoutItemsBesideManyAccounts(t *testing.T) {
	w := newServedWorld(t, config.DebridRealDebrid)
	cfg := config.Debrid{}
	for i := range 16 {
		cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: fmt.Sprint("rd", i), Kind: config.DebridRealDebrid, Enabled: true, Priority: i, APIKey: fmt.Sprint("test-key-", 100+i)})
	}
	cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: servedKind, Kind: servedKind, Enabled: true, Priority: 16, APIKey: "test-key-123"})
	w.svc.UpdateConfig(cfg)
	w.says(everyFilm, nil)
	w.keep(1, 1)
	w.turns(2 * time.Hour)
	if got := w.has(1); !strings.HasSuffix(got, ", added") {
		t.Errorf("the film has %q: %s", got, w.jobs())
	}
}

// A copy on an account that is over the bound stays: its title is ready, and nothing looks for
// another one. The account is read as before.
func TestCopyAtAnAccountOverTheBound(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, servedKind} {
		t.Run(kind, func(t *testing.T) {
			w := newServedWorld(t, kind)
			w.keep(1, 2)
			had := w.has(1)
			if had == "" || w.count(present) != 2 {
				t.Fatal(w.jobs())
			}
			w.stranger = &countedAccount{kind: kind, user: "stranger", seen: map[string]int{}, sent: map[string]int{}}
			w.service.Users = map[string]string{}
			var cfg config.Debrid
			for i := range 16 {
				key := fmt.Sprint("stranger-key-", 100+i)
				w.service.Users[key] = "stranger"
				cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: fmt.Sprint("before", i), Kind: kind, Enabled: true, Priority: i, APIKey: key})
			}
			cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: kind, Kind: kind, Enabled: true, Priority: 16, APIKey: "test-key-123"})
			w.svc.UpdateConfig(cfg)
			if all := w.svc.KeepInventories(t.Context()); len(all) != 16 || slices.ContainsFunc(all, func(a debrid.KeepInventory) bool { return a.ProviderID == kind }) {
				t.Fatalf("%d accounts", len(all))
			}
			searches, jobs := w.searches, w.count(`SELECT COUNT(*) FROM keep_jobs`)
			w.turns(26 * time.Hour)
			page, err := (keep.Service{Store: w.st}).List(t.Context(), keep.Principal{ID: 1, Owner: true}, 0, 20, keep.Evidence{Configured: w.svc.KeepCredentials()})
			check(t, err)
			if page.Counts[keep.State{Kind: keep.Ready}] != 2 || w.has(1) != had || w.searches != searches || w.count(`SELECT COUNT(*) FROM keep_jobs`) != jobs || w.count(losses)+w.count(freezes) != 0 {
				t.Errorf("%v, %q, %d searches more: %s", page.Counts, w.has(1), w.searches-searches, w.jobs())
			}
		})
	}
}

// Ether asks EasyDebrid twenty times a minute at most in the background. Many films at once get
// their copies one after the other, and each is searched for once or little more.
func TestManyFilmsAtAServiceWithAPace(t *testing.T) {
	w := servedWorldOf(t, config.DebridEasyDebrid, true, config.DebridEasyDebrid)
	w.keep(1, 30)
	w.turns(time.Hour)
	if n := w.count(present); n != 30 || w.searches > 45 {
		t.Errorf("%d of 30 films have a copy after %d searches, asked %v: %s", n, w.searches, w.service.Reads, w.jobs())
	}
}

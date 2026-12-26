package keep

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// reviewFixture is a kept film with a scripted Keep search and account
// reading that count their calls.
type reviewFixture struct {
	s       *Store
	db      *sql.DB
	clock   *testClock
	svc     Service
	film    Keep
	review  func(context.Context) (core.KeepReview, error)
	held    map[string]bool
	full    bool
	title   core.Title
	reviews atomic.Int32
	reads   atomic.Int32
}

func newReviewFixture(t *testing.T) *reviewFixture {
	t.Helper()
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	// The pins table as the resolver creates it.
	must(db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	f := &reviewFixture{s: s, db: db, clock: clock, full: true, held: map[string]bool{}}
	f.svc = wishes(s)
	f.film = must(f.svc.Keep(ctx, Principal{Owner: true, ID: 1}, core.MovieKey(1)))
	f.title = core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Film", Released: testEpoch.AddDate(-1, 0, 0)}
	f.review = func(context.Context) (core.KeepReview, error) { return core.KeepReview{}, nil }
	f.svc.CatalogTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		t := f.title
		t.Key = key
		return &t, nil
	}
	f.svc.Review = func(ctx context.Context, _ *core.Title, as core.KeepAsker) (core.KeepReview, error) {
		f.reviews.Add(1)
		if as.Profile != f.film.Profile {
			return core.KeepReview{}, fmt.Errorf("profile %q", as)
		}
		return f.review(ctx)
	}
	f.svc.HeldOn = func(context.Context) (map[string][]Place, bool) {
		f.reads.Add(1)
		on := map[string][]Place{}
		for hash, finished := range f.held {
			on[hash] = []Place{{Account: "one", Finished: finished}}
		}
		return on, f.full
	}
	return f
}

func (f *reviewFixture) calls() int32 { return f.reviews.Load() + f.reads.Load() }

func hash(i int) string { return fmt.Sprintf("%040x", i) }

func torrentRow(i int, name string) core.Release {
	return core.Release{ID: fmt.Sprintf("rel-%d", i), IndexerID: "idx", Indexer: "Indexer", Name: name, Size: int64(i) << 20,
		PubDate: testEpoch.Add(-time.Duration(i) * time.Hour), Protocol: core.ProtocolTorrent, InfoHash: hash(i),
		Info: core.ReleaseInfo{Height: 1080, Source: "web", VideoCodec: "h264", Languages: []string{"en"}}}
}

// A review lists Keep's eligible rows in its order with tokens, then what it
// ruled out with a known code, held as one account reading says, names
// through SafeName, and keeps every identity server-side.
func TestCandidateReview(t *testing.T) {
	f := newReviewFixture(t)
	ctx := t.Context()
	manager, viewer := actor(2, "sources.manage"), actor(3, "sources.view")
	if got := must(f.svc.Candidates(ctx, manager, f.film.TitleKey)); got.State != CandidatesNone || len(got.Eligible) != 0 || f.calls() != 0 {
		t.Fatalf("before any review %+v, %d calls", got, f.calls())
	}
	pack := torrentRow(2, "Film.2029.1080p.WEB.H264-GRP")
	pack.Target = &core.ReleaseTarget{PackID: "pack-2"}
	pack.Origin = &core.ReleaseOrigin{ID: "o", Label: "Origin magnet:?xt=urn:btih:" + hash(9)}
	sourceless := torrentRow(3, "Film.2029.720p.WEB.H264-GRP")
	sourceless.IndexerID = ""
	hostile := torrentRow(4, "Film.2029.1080p.https://tracker.example/announce?passkey=secret")
	hostile.Indexer = "user:secret@tracker.example.org"
	f.review = func(context.Context) (core.KeepReview, error) {
		return core.KeepReview{
			Eligible: []core.Release{torrentRow(1, "Film.2029.2160p.WEB.H265-GRP"), pack, sourceless, hostile},
			RuledOut: []core.KeepRuledOut{
				{Release: torrentRow(5, "Film.2029.CAM-X"), Reason: core.KeepCamScreener},
				{Release: torrentRow(6, "Film.2029.1080p."+hash(6)), Reason: "title mismatch (parsed \"Other\")"},
			},
			NonTorrents: 2, Unlisted: 1,
		}, nil
	}
	f.held[hash(1)], f.held[hash(2)] = true, false
	for _, p := range []Principal{viewer, {}} {
		if _, err := f.svc.SearchCandidates(ctx, p, f.film.TitleKey); !errors.Is(err, ErrForbidden) {
			t.Fatal("search allowed", err)
		}
		if _, err := f.svc.Candidates(ctx, p, f.film.TitleKey); !errors.Is(err, ErrForbidden) {
			t.Fatal("read allowed", err)
		}
	}
	if f.calls() != 0 {
		t.Fatal("refused presses searched")
	}
	got := must(f.svc.SearchCandidates(ctx, manager, f.film.TitleKey))
	if f.reviews.Load() != 1 || f.reads.Load() != 1 {
		t.Fatalf("one press cost %d searches, %d readings", f.reviews.Load(), f.reads.Load())
	}
	if got.State != CandidatesReady || !got.SearchedAt.Equal(testEpoch) || !got.PickableUntil.Equal(testEpoch.Add(6*time.Hour)) ||
		got.Profile != f.film.Profile || got.Partial || got.HeldIncomplete || got.NonTorrents != 2 || got.Omitted != 1 || got.Pinned {
		t.Fatalf("review %+v", got)
	}
	type row struct {
		rank   int
		name   string
		token  bool
		held   string
		reason core.KeepReason
	}
	var rows []row
	for _, c := range append(got.Eligible, got.RuledOut...) {
		rows = append(rows, row{c.Rank, c.Name, c.Token != "", c.Held, c.Reason})
	}
	want := []row{
		{1, "Film.2029.2160p.WEB.H265-GRP", true, HeldYes, ""},
		{2, "Film.2029.1080p.WEB.H264-GRP", true, HeldPending, ""},
		{3, "Film.2029.720p.WEB.H264-GRP", false, HeldNone, ""}, // no source: never pickable
		{4, HiddenName, true, HeldNone, ""},
		{5, "Film.2029.CAM-X", false, HeldNone, core.KeepCamScreener},
		{6, HiddenName, false, HeldNone, core.KeepNotEligible},
	}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("rows\n%v\nwant\n%v", rows, want)
	}
	if got.Eligible[1].Origin != HiddenName || got.Eligible[3].Source != HiddenName || got.Eligible[0].Quality.Height != 1080 {
		t.Fatalf("labels %+v", got.Eligible)
	}
	raw := string(must(json.Marshal(got)))
	for _, secret := range []string{"rel-", "idx", hash(1), hash(9), "pack-2", "passkey", "tracker.example", "magnet"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("response carries %q: %s", secret, raw)
		}
	}
	// The choices stay server-side, each the exact release of its row.
	var choices []candidateChoice
	check(t, json.Unmarshal([]byte(must(f.storedColumn(ctx, "choices"))), &choices))
	if len(choices) != 3 || choices[1].Token != got.Eligible[1].Token || choices[1].Row != 1 ||
		choices[1].Choice != (Choice{Version: 1, Source: "idx", Release: "rel-2", Content: hash(2), Target: string(must(json.Marshal(pack.Target)))}) {
		t.Fatalf("choices %+v", choices)
	}
	// A read searches nothing and returns the same list.
	again := must(f.svc.Candidates(ctx, manager, f.film.TitleKey))
	if f.calls() != 2 || fmt.Sprint(again) != fmt.Sprint(got) {
		t.Fatalf("read %+v, %d calls", again, f.calls())
	}
	// The bound release reads as current.
	h := must(f.s.PutHold(ctx, Hold{ReleaseID: "rel-2", Protocol: "torrent", ContentKey: hash(2)}))
	b := must(f.s.Bindings(ctx, f.film.ID))[0]
	b.HoldID, b.ReleaseID, b.BoundBy, b.FilePath = h.ID, "rel-2", BoundByMatch, "f.mkv"
	check(t, f.s.Bind(ctx, b))
	got = must(f.svc.SearchCandidates(ctx, manager, f.film.TitleKey))
	if !got.Eligible[1].Current || got.Eligible[0].Current || got.State != CandidatesReady {
		t.Fatalf("current %+v", got.Eligible)
	}
}

// storedColumn reads one column of the film's stored review.
func (f *reviewFixture) storedColumn(ctx context.Context, column string) (string, error) {
	var v string
	err := f.db.QueryRowContext(ctx, `SELECT `+column+` FROM keep_candidates WHERE keep_id=? AND title_key=?`, f.film.ID, f.film.TitleKey).Scan(&v)
	return v, err
}

// A list stays readable but offers no choice once it is six hours old by
// the database clock, or its keep, profile or binding changed.
func TestCandidateExpiry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*reviewFixture)
		want   string
	}{
		{"fresh", func(*reviewFixture) {}, CandidatesReady},
		{"just under six hours", func(f *reviewFixture) { f.clock.db = testEpoch.Add(6*time.Hour - time.Millisecond) }, CandidatesReady},
		{"six hours", func(f *reviewFixture) { f.clock.db = testEpoch.Add(6 * time.Hour) }, CandidatesExpired},
		{"database clock behind", func(f *reviewFixture) { f.clock.db = testEpoch.Add(-time.Second) }, CandidatesExpired},
		{"profile", func(f *reviewFixture) {
			must(f.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='other' WHERE id=?`, f.film.ID))
		}, CandidatesStale},
		{"keep revision", func(f *reviewFixture) {
			must(f.db.ExecContext(t.Context(), `UPDATE keep_titles SET revision=revision+1 WHERE id=?`, f.film.ID))
		}, CandidatesStale},
		{"binding revision", func(f *reviewFixture) {
			must(f.db.ExecContext(t.Context(), `UPDATE keep_bindings SET revision=revision+1 WHERE keep_id=?`, f.film.ID))
		}, CandidatesStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReviewFixture(t)
			ctx := t.Context()
			manager := actor(2, "sources.manage")
			f.review = func(context.Context) (core.KeepReview, error) {
				return core.KeepReview{Eligible: []core.Release{torrentRow(1, "Film.2029.1080p.WEB.H264-GRP")}}, nil
			}
			must(f.svc.SearchCandidates(ctx, manager, f.film.TitleKey))
			tc.change(f)
			c := must(f.svc.Candidates(ctx, manager, f.film.TitleKey))
			if c.State != tc.want || len(c.Eligible) != 1 || (c.Eligible[0].Token != "") != (tc.want == CandidatesReady) {
				t.Fatalf("%+v", c)
			}
			if !c.PickableUntil.Equal(testEpoch.Add(6 * time.Hour)) {
				t.Fatalf("pickable until %v", c.PickableUntil)
			}
		})
	}
}

// Each outcome of a press: what is stored, what is refused, and that a
// refused or failed press leaves the stored list as it was.
func TestCandidateOutcomes(t *testing.T) {
	one := core.KeepReview{Eligible: []core.Release{torrentRow(1, "Film.2029.1080p.WEB.H264-GRP"), torrentRow(2, "Film.2029.720p.WEB.H264-GRP")}}
	for _, tc := range []struct {
		name     string
		setup    func(*reviewFixture)
		review   func(*reviewFixture) (core.KeepReview, error)
		err      error
		searches int32
		check    func(*testing.T, Candidates)
	}{
		{name: "empty result replaces the list", review: func(*reviewFixture) (core.KeepReview, error) { return core.KeepReview{}, nil },
			searches: 1, check: func(t *testing.T, c Candidates) {
				if c.State != CandidatesReady || len(c.Eligible)+len(c.RuledOut) != 0 || c.Partial {
					t.Fatalf("%+v", c)
				}
			}},
		{name: "partial coverage is stored and said", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{IndexerRows: 1, Eligible: one.Eligible[:1]}, &core.KeepGapError{Err: core.ErrSourceUnavailable}
		}, searches: 1, check: func(t *testing.T, c Candidates) {
			if !c.Partial || len(c.Eligible) != 1 || c.State != CandidatesReady {
				t.Fatalf("%+v", c)
			}
		}},
		{name: "incomplete reading proves no absence", setup: func(f *reviewFixture) { f.full, f.held[hash(1)] = false, true },
			review: func(*reviewFixture) (core.KeepReview, error) { return one, nil }, searches: 1,
			check: func(t *testing.T, c Candidates) {
				if !c.HeldIncomplete || c.Eligible[0].Held != HeldYes || c.Eligible[1].Held != HeldUnknown {
					t.Fatalf("%+v", c)
				}
			}},
		{name: "search error stores nothing", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{}, context.DeadlineExceeded
		}, err: ErrSearchFailed, searches: 1},
		// The search's own completeness and the indexer rows decide
		// (reviewOutcome): a complete search replaces the list, even with
		// nothing; an incomplete one with no indexer row keeps the earlier
		// list and its tokens; one with indexer rows is stored as partial.
		{name: "incomplete with no indexer row", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{}, core.ErrSourceUnavailable
		}, err: ErrSearchFailed, searches: 1},
		{name: "only library rows, search incomplete", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{Eligible: one.Eligible}, core.ErrSourceUnavailable
		}, err: ErrSearchFailed, searches: 1},
		{name: "a gap with no indexer row", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{}, &core.KeepGapError{Err: core.ErrSourceUnavailable}
		}, err: ErrSearchFailed, searches: 1},
		{name: "indexer rows and a failure", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{IndexerRows: 2, Eligible: one.Eligible}, core.ErrSourceUnavailable
		}, searches: 1, check: func(t *testing.T, c Candidates) {
			if !c.Partial || len(c.Eligible) != 2 {
				t.Fatalf("%+v", c)
			}
		}},
		{name: "complete and empty", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{}, nil
		}, searches: 1, check: func(t *testing.T, c Candidates) {
			if c.State != CandidatesReady || c.Partial || len(c.Eligible)+len(c.RuledOut) != 0 {
				t.Fatalf("%+v", c)
			}
		}},
		{name: "a refused strict pin", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{Strict: true}, core.ErrSourceUnavailable
		}, err: ErrPinned, searches: 1},
		{name: "a search's not-found is not a missing keep", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{}, core.ErrNotFound
		}, err: ErrSearchFailed, searches: 1},
		{name: "a catalogue miss is not a missing keep", setup: func(f *reviewFixture) {
			f.svc.CatalogTitle = func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrNotFound }
		}, err: ErrSearchFailed},
		{name: "strict pin refuses before searching", setup: func(f *reviewFixture) {
			must(f.db.ExecContext(t.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, f.film.TitleKey))
		}, err: ErrPinned, check: func(t *testing.T, c Candidates) {
			if !c.Pinned {
				t.Fatal("pin not shown")
			}
		}},
		{name: "a fallback pin still searches", setup: func(f *reviewFixture) {
			must(f.db.ExecContext(t.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at,fallback) VALUES(?,'p','{}',1,1)`, f.film.TitleKey))
		}, review: func(*reviewFixture) (core.KeepReview, error) { return one, nil }, searches: 1,
			check: func(t *testing.T, c Candidates) {
				if c.Pinned || len(c.Eligible) != 2 {
					t.Fatalf("%+v", c)
				}
			}},
		{name: "strict pin found by the search", review: func(*reviewFixture) (core.KeepReview, error) {
			return core.KeepReview{Eligible: one.Eligible[:1], Strict: true}, nil
		}, err: ErrPinned, searches: 1},
		{name: "not out yet", setup: func(f *reviewFixture) { f.title.Released = testEpoch.AddDate(1, 0, 0) }, err: ErrNotReleased},
		{name: "keep changed during the search", review: func(f *reviewFixture) (core.KeepReview, error) {
			must(f.db.ExecContext(t.Context(), `UPDATE keep_titles SET revision=revision+1 WHERE id=?`, f.film.ID))
			return one, nil
		}, err: ErrChanged, searches: 1},
		{name: "binding changed during the search", review: func(f *reviewFixture) (core.KeepReview, error) {
			must(f.db.ExecContext(t.Context(), `UPDATE keep_bindings SET revision=revision+1 WHERE keep_id=?`, f.film.ID))
			return one, nil
		}, err: ErrChanged, searches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReviewFixture(t)
			ctx := t.Context()
			manager := actor(2, "sources.manage")
			// A list from an earlier press.
			f.review = func(context.Context) (core.KeepReview, error) {
				return core.KeepReview{Eligible: []core.Release{torrentRow(9, "Film.2029.Older.1080p-GRP")}}, nil
			}
			must(f.svc.SearchCandidates(ctx, manager, f.film.TitleKey))
			before, choices := must(f.storedColumn(ctx, "candidates")), must(f.storedColumn(ctx, "choices"))
			f.reviews.Store(0)
			f.clock.db = testEpoch.Add(time.Minute)
			if tc.setup != nil {
				tc.setup(f)
			}
			if tc.review != nil {
				f.review = func(context.Context) (core.KeepReview, error) { return tc.review(f) }
			}
			got, err := f.svc.SearchCandidates(ctx, manager, f.film.TitleKey)
			if !errors.Is(err, tc.err) || (err == nil) != (tc.err == nil) || f.reviews.Load() != tc.searches {
				t.Fatalf("err %v, %d searches", err, f.reviews.Load())
			}
			if errors.Is(err, ErrSearchFailed) && (errors.Is(err, ErrNotFound) || errors.Is(err, core.ErrNotFound)) {
				t.Fatalf("a failed search reads as a missing keep: %v", err)
			}
			if tc.err != nil {
				if after := must(f.storedColumn(ctx, "candidates")); after != before {
					t.Fatal("refused press replaced the list")
				}
				if after := must(f.storedColumn(ctx, "choices")); after != choices {
					t.Fatal("refused press revoked the tokens")
				}
				got = must(f.svc.Candidates(ctx, manager, f.film.TitleKey))
			} else if !got.SearchedAt.Equal(testEpoch.Add(time.Minute)) {
				t.Fatalf("searched at %v", got.SearchedAt)
			}
			if tc.check != nil {
				tc.check(t, got)
			}
		})
	}
}

// At most 128 eligible and 64 ruled-out rows within the byte ceiling are
// kept, dropped from the end and counted; ranks count every row.
func TestCandidateBounds(t *testing.T) {
	f := newReviewFixture(t)
	ctx := t.Context()
	manager := actor(2, "sources.manage")
	many := core.KeepReview{}
	for i := range 200 {
		many.Eligible = append(many.Eligible, torrentRow(i+1, fmt.Sprintf("Film.2029.%d.1080p-GRP", i)))
	}
	for i := range 100 {
		many.RuledOut = append(many.RuledOut, core.KeepRuledOut{Release: torrentRow(1000+i, "Film.2029.CAM-X"), Reason: core.KeepCamScreener})
	}
	f.review = func(context.Context) (core.KeepReview, error) { return many, nil }
	got := must(f.svc.SearchCandidates(ctx, manager, f.film.TitleKey))
	if len(got.Eligible) != 128 || len(got.RuledOut) != 64 || got.Omitted != 72+36 || got.Eligible[127].Rank != 128 || got.RuledOut[0].Rank != 201 {
		t.Fatalf("%d eligible, %d ruled out, %d omitted", len(got.Eligible), len(got.RuledOut), got.Omitted)
	}
	// Long names and file targets reach the byte ceiling first.
	long := strings.Repeat("n", 500)
	big := core.KeepReview{}
	for i := range 128 {
		r := torrentRow(i+1, long)
		r.Target = &core.ReleaseTarget{MovieTitles: []string{strings.Repeat("t", 3000)}}
		big.Eligible = append(big.Eligible, r)
	}
	big.RuledOut = many.RuledOut
	f.review = func(context.Context) (core.KeepReview, error) { return big, nil }
	got = must(f.svc.SearchCandidates(ctx, manager, f.film.TitleKey))
	rows, choices := must(f.storedColumn(ctx, "candidates")), must(f.storedColumn(ctx, "choices"))
	if len(rows)+len(choices) > maxCandidateBytes || len(got.Eligible) == 0 || len(got.Eligible) == 128 || len(got.RuledOut) != 0 ||
		got.Omitted != 128-len(got.Eligible)+100 {
		t.Fatalf("%d bytes, %d eligible, %d ruled out, %d omitted", len(rows)+len(choices), len(got.Eligible), len(got.RuledOut), got.Omitted)
	}
	// The whole stored row counts, its envelope included: a list that fits
	// row by row loses rows from the end until all of it fits.
	list, picks := candidateList(big, holdings{})
	list.Coverage = strings.Repeat("c", 16<<10)
	kept, omitted := len(list.Eligible), list.Omitted
	rawRows, rawChoices := must2(fitCandidates(&list, picks))
	var stored []candidateChoice
	check(t, json.Unmarshal(rawChoices, &stored))
	if len(rawRows)+len(rawChoices) > maxCandidateBytes || len(list.Eligible) >= kept || list.Omitted != omitted+kept-len(list.Eligible) ||
		len(stored) != len(list.Eligible) || stored[len(stored)-1].Row != len(list.Eligible)-1 {
		t.Fatalf("%d bytes, %d of %d eligible, %d choices, %d omitted", len(rawRows)+len(rawChoices), len(list.Eligible), kept, len(stored), list.Omitted)
	}
}

func must2[A, B any](a A, b B, err error) (A, B) {
	if err != nil {
		panic(err)
	}
	return a, b
}

// Concurrent presses for a title share one search; a press whose request
// ends leaves the others' search running.
func TestCandidateConcurrentPresses(t *testing.T) {
	f := newReviewFixture(t)
	ctx := t.Context()
	manager := actor(2, "sources.manage")
	started, release := make(chan struct{}), make(chan struct{})
	f.review = func(ctx context.Context) (core.KeepReview, error) {
		close(started)
		<-release
		return core.KeepReview{Eligible: []core.Release{torrentRow(1, "Film.2029.1080p.WEB.H264-GRP")}}, ctx.Err()
	}
	joined := make(chan struct{}, 3)
	f.s.reviews.joinHook = func() { joined <- struct{}{} }
	gone, leave := context.WithCancel(ctx)
	var wg sync.WaitGroup
	results := make([]Candidates, 2)
	errs := make([]error, 3)
	wg.Go(func() { _, errs[2] = f.svc.SearchCandidates(gone, manager, f.film.TitleKey) })
	<-started
	for i := range 2 {
		wg.Go(func() { results[i], errs[i] = f.svc.SearchCandidates(ctx, manager, f.film.TitleKey) })
	}
	leave()
	// Both later presses have joined the running search before it ends.
	for range 3 {
		<-joined
	}
	close(release)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || !errors.Is(errs[2], context.Canceled) || f.reviews.Load() != 1 {
		t.Fatalf("errors %v, %d searches", errs, f.reviews.Load())
	}
	if len(results[0].Eligible) != 1 || results[0].Eligible[0].Token == "" || results[0].Eligible[0].Token != results[1].Eligible[0].Token {
		t.Fatalf("results %+v", results)
	}
}

// List, card and attention reads, details included, never load a list or
// call a search or an account: they still work with the list unreadable.
// Details read only when the title was last reviewed. Unkeep removes it.
func TestCandidateReadsCostNothing(t *testing.T) {
	f := newReviewFixture(t)
	ctx := t.Context()
	manager := actor(2, "sources.manage")
	f.review = func(context.Context) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{torrentRow(1, "Film.2029.1080p.WEB.H264-GRP")}}, nil
	}
	must(f.svc.SearchCandidates(ctx, manager, f.film.TitleKey))
	calls := f.calls()
	must(f.db.ExecContext(ctx, `UPDATE keep_candidates SET candidates='not json',choices='not json'`))
	for _, reviewed := range []bool{false, true} {
		e := Evidence{Reviewed: reviewed}
		list := must(f.svc.List(ctx, manager, 0, 10, e))
		title := must(f.svc.Title(ctx, manager, f.film.TitleKey, e))
		must(f.svc.Attention(ctx, manager, 0, 0, 10, e))
		at := list.Keeps[0].Rows[0].ReviewedAt
		if at.Equal(testEpoch) != reviewed || !title.Keeps[0].Rows[0].ReviewedAt.Equal(at) {
			t.Fatalf("reviewed %v: %v", reviewed, at)
		}
	}
	if f.calls() != calls {
		t.Fatal("a read searched or read an account")
	}
	if _, err := f.svc.Candidates(ctx, manager, f.film.TitleKey); err == nil {
		t.Fatal("the unreadable list was not read")
	}
	if _, err := f.svc.UnkeepTitle(ctx, Principal{Owner: true, ID: 1}, f.film.TitleKey); err != nil {
		t.Fatal(err)
	}
	if _, err := f.storedColumn(ctx, "checked_at"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("the list outlived its keep", err)
	}
}

// keep/22 adds the table to an existing store: an old keep reads as never
// reviewed, a review stores, details read it, and a logical dump carries it.
func TestCandidateUpgrade(t *testing.T) {
	ctx := t.Context()
	db := must(openOlder(ctx, 21))
	defer db.Close()
	clock := &testClock{t: testEpoch, db: testEpoch}
	s := clock.store(db)
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "home"}, owner))
	must(db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?) ON CONFLICT(keep_id,title_key) DO NOTHING`, k.ID, k.TitleKey))
	// Before the step a page waits for what it says of a title's copies.
	if _, err := s.Page(ctx, 0, 10, Evidence{Reviewed: true}); !errors.Is(err, ErrPending) {
		t.Fatalf("a page before keep/22: %v", err)
	}
	var searched atomic.Int32
	svc := Service{Store: s, CatalogTitle: func(context.Context, core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Released: testEpoch.AddDate(-1, 0, 0)}, nil
	}, Review: func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
		searched.Add(1)
		return core.KeepReview{Eligible: []core.Release{torrentRow(1, "Film.2029.1080p.WEB.H264-GRP")}}, nil
	}}
	// Before the step both routes answer that Keep is upgrading, and a press
	// searches nothing.
	if _, err := svc.Candidates(ctx, Principal{Owner: true}, k.TitleKey); !errors.Is(err, ErrPending) {
		t.Fatalf("read before keep/22: %v", err)
	}
	if _, err := svc.SearchCandidates(ctx, Principal{Owner: true}, k.TitleKey); !errors.Is(err, ErrPending) || searched.Load() != 0 {
		t.Fatalf("press before keep/22: %v, %d searches", err, searched.Load())
	}
	if store.DialectOf(db) == store.Postgres {
		db.SetMaxIdleConns(0)
		db.SetMaxIdleConns(2)
	}
	check(t, store.Migrate(ctx, db))
	must(db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	manager := Principal{Owner: true}
	if c := must(svc.Candidates(ctx, manager, k.TitleKey)); c.State != CandidatesNone {
		t.Fatalf("old keep %+v", c)
	}
	stored := must(svc.SearchCandidates(ctx, manager, k.TitleKey))
	if stored.State != CandidatesReady || len(stored.Eligible) != 1 || !stored.HeldIncomplete || stored.Eligible[0].Held != HeldUnknown {
		t.Fatalf("review %+v", stored)
	}
	if rows := must(s.Page(ctx, 0, 10, Evidence{Reviewed: true})).Keeps[0].Rows; !rows[0].ReviewedAt.Equal(testEpoch) {
		t.Fatalf("details %+v", rows[0].ReviewedAt)
	}
	var dump bytes.Buffer
	check(t, store.ExportLogical(ctx, db, &dump))
	dst := store.OpenTest(t)
	must(dst.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	check(t, store.ImportLogical(ctx, dst, &dump))
	restored := svc
	restored.Store = clock.store(dst)
	if c := must(restored.Candidates(ctx, manager, k.TitleKey)); fmt.Sprint(c) != fmt.Sprint(stored) {
		t.Fatalf("restored %+v\nwant %+v", c, stored)
	}
}

// The review runs outside the request: a panic in the search fails the press
// and leaves the stored list, and one in the account reading only makes
// every held answer unknown.
func TestCandidatePanics(t *testing.T) {
	f := newReviewFixture(t)
	ctx := t.Context()
	manager := actor(2, "sources.manage")
	f.review = func(context.Context) (core.KeepReview, error) { panic("search") }
	if _, err := f.svc.SearchCandidates(ctx, manager, f.film.TitleKey); !errors.Is(err, ErrSearchFailed) {
		t.Fatalf("search panic: %v", err)
	}
	if c := must(f.svc.Candidates(ctx, manager, f.film.TitleKey)); c.State != CandidatesNone {
		t.Fatalf("a panicked search stored %+v", c)
	}
	f.review = func(context.Context) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{torrentRow(1, "Film.2029.1080p.WEB.H264-GRP")}}, nil
	}
	f.held[hash(1)] = true
	f.svc.HeldOn = func(context.Context) (map[string][]Place, bool) { panic("listing") }
	c := must(f.svc.SearchCandidates(ctx, manager, f.film.TitleKey))
	if c.State != CandidatesReady || !c.HeldIncomplete || c.Eligible[0].Held != HeldUnknown {
		t.Fatalf("listing panic %+v", c)
	}
}

// A hidden name hides every free-form field parsed from it too (the group
// and edition), on write and on read; the parser's fixed vocabulary and
// numbers stay.
func TestCandidateHiddenNameFields(t *testing.T) {
	for _, tc := range []struct {
		name           string
		hidden         bool
		group, edition string
	}{
		{"Film.2021.Extended.1080p.WEB.H264-GRP", false, "GRP", "Extended"},
		{"Film.2021.Directors.Cut.1080p.WEB.H264-GRP https://tracker.example/passkey-Secret123", true, "", ""},
		{"Film.2021.Extended.1080p.WEB\x07.H264-GRP", true, "", ""},
	} {
		r := torrentRow(1, tc.name)
		r.Info = releaseparse.Parse(tc.name)
		if tc.hidden && r.Info.Group == "" {
			t.Fatalf("%q: the fixture needs a parsed group", tc.name)
		}
		c := describe(r, holdings{}).Candidate
		q := c.Quality
		if (c.Name == HiddenName) != tc.hidden || q.Group != tc.group || q.Edition != tc.edition || q.Height != 1080 || q.VideoCodec != "h264" {
			t.Fatalf("%q: %+v", tc.name, c)
		}
		// A row stored before the rule is cleaned when read.
		stored := Candidate{Name: HiddenName, Quality: Quality{Group: "Secret123", Edition: "Cut", Height: 1080}}
		if got := safeCandidate(stored).Quality; got.Group != "" || got.Edition != "" || got.Height != 1080 {
			t.Fatalf("read: %+v", got)
		}
	}
}

// Accounts that never answer cost the review its reading, not its search: the
// reading ends in time to store the list, marked incomplete.
func TestCandidateSlowAccounts(t *testing.T) {
	f := newReviewFixture(t)
	manager := actor(2, "sources.manage")
	f.review = func(context.Context) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{torrentRow(1, "Film.2029.1080p.WEB.H264-GRP")}}, nil
	}
	f.svc.HeldOn = func(ctx context.Context) (map[string][]Place, bool) {
		<-ctx.Done()
		return nil, false
	}
	synctest.Test(t, func(t *testing.T) {
		got, err := f.svc.SearchCandidates(context.Background(), manager, f.film.TitleKey)
		if err != nil || got.State != CandidatesReady || len(got.Eligible) != 1 || got.Eligible[0].Held != HeldUnknown || !got.HeldIncomplete || got.Partial {
			t.Errorf("%+v, %v", got, err)
		}
	})
}

// A search that runs until its context ends gives what it found by then, and
// that too is stored: the search ends in time for the save.
func TestCandidateSlowSearch(t *testing.T) {
	f := newReviewFixture(t)
	manager := actor(2, "sources.manage")
	f.review = func(ctx context.Context) (core.KeepReview, error) {
		<-ctx.Done()
		return core.KeepReview{Eligible: []core.Release{torrentRow(1, "Film.2029.1080p.WEB.H264-GRP")}, IndexerRows: 1}, core.ErrSourceUnavailable
	}
	synctest.Test(t, func(t *testing.T) {
		got, err := f.svc.SearchCandidates(context.Background(), manager, f.film.TitleKey)
		if err != nil || got.State != CandidatesReady || len(got.Eligible) != 1 || !got.Partial {
			t.Errorf("%+v, %v", got, err)
		}
	})
}

// A review is server-lifetime work: shutdown cancels a running one and waits
// for its search, reading and save to return, and admits none after it.
func TestCandidateShutdown(t *testing.T) {
	f := newReviewFixture(t)
	manager := actor(2, "sources.manage")
	var work lifecycle.Group
	f.svc.Work = work.Enter
	var closed atomic.Bool
	started := make(chan struct{})
	f.review = func(ctx context.Context) (core.KeepReview, error) {
		close(started)
		<-ctx.Done()
		if closed.Load() {
			t.Error("the search returned after shutdown finished")
		}
		return core.KeepReview{}, ctx.Err()
	}
	f.svc.HeldOn = func(ctx context.Context) (map[string][]Place, bool) {
		<-ctx.Done()
		if closed.Load() {
			t.Error("the account reading returned after shutdown finished")
		}
		return nil, false
	}
	press := make(chan error, 1)
	go func() {
		_, err := f.svc.SearchCandidates(context.Background(), manager, f.film.TitleKey)
		press <- err
	}()
	<-started
	if idle := work.Stop(); idle != nil {
		select {
		case <-idle:
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown waited on the review")
		}
	}
	closed.Store(true)
	select {
	case err := <-press:
		if !errors.Is(err, ErrSearchFailed) {
			t.Fatalf("press during shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the press did not return")
	}
	if _, err := f.storedColumn(t.Context(), "checked_at"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("a cancelled review stored a list", err)
	}
	f.reviews.Store(0)
	if _, err := f.svc.SearchCandidates(t.Context(), manager, f.film.TitleKey); !errors.Is(err, ErrClosing) || f.reviews.Load() != 0 {
		t.Fatalf("press after shutdown: %v, %d searches", err, f.reviews.Load())
	}
}

// A panicking search still waits for the account reading: the review never
// returns, or leaves the server's work, while the reading runs.
func TestCandidateSearchPanicJoinsReading(t *testing.T) {
	f := newReviewFixture(t)
	manager := actor(2, "sources.manage")
	var reading, release chan struct{}
	var read atomic.Bool
	f.svc.HeldOn = func(context.Context) (map[string][]Place, bool) {
		close(reading)
		<-release
		read.Store(true)
		return nil, false
	}
	f.review = func(context.Context) (core.KeepReview, error) {
		<-reading
		panic("search")
	}
	synctest.Test(t, func(t *testing.T) {
		reading, release = make(chan struct{}), make(chan struct{})
		press := make(chan error, 1)
		go func() {
			_, err := f.svc.SearchCandidates(context.Background(), manager, f.film.TitleKey)
			press <- err
		}()
		// The search has panicked, and everything left waits on the reading.
		synctest.Wait()
		select {
		case err := <-press:
			t.Errorf("the press returned while the reading ran: %v", err)
			close(release)
			return
		default:
		}
		close(release)
		if err := <-press; !errors.Is(err, ErrSearchFailed) || !read.Load() {
			t.Errorf("press %v, reading finished %v", err, read.Load())
		}
	})
}

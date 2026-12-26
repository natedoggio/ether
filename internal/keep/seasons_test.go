package keep

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const pinsTable = `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`

// seasonFixture is the show 5 with episodes 1 to 4 of season 1 and episode 1 of
// season 2, of which episodes 1 to 3 of season 1 are kept, and a scripted
// search.
type seasonFixture struct {
	*testing.T
	s        *Store
	db       *sql.DB
	clock    *testClock
	svc      Service
	manager  Principal
	kept     map[int]Keep
	titles   map[core.RatingKey]*core.Title
	searched atomic.Int32
	asked    [][]int // the episodes each search was ranked for
	// review answers a search; before runs inside it, ahead of the answer.
	review func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error)
	before func()
	// catalogue runs when a press reads the show's order.
	catalogue func()
	held      map[string][]Place
	// order numbers the titles, if it is not TMDB, and same are its episodes that are
	// proven to be some of another order (follow).
	order  core.MetadataSourceID
	same   []core.SameEpisode
	notAll bool // not all of it is there
}

func seasonEp(n int) core.RatingKey { return core.EpisodeKey(5, 1, n) }

func newSeasonFixture(t *testing.T) *seasonFixture {
	t.Helper()
	s, db, clock := newTestStore(t)
	must(db.ExecContext(t.Context(), pinsTable))
	f := &seasonFixture{T: t, s: s, db: db, clock: clock, manager: actor(2, "sources.manage"), kept: map[int]Keep{}, titles: map[core.RatingKey]*core.Title{}}
	f.service(s)
	for n := 1; n <= 4; n++ {
		f.titles[seasonEp(n)] = &core.Title{Key: seasonEp(n), Type: core.TypeEpisode, ShowTitle: "Harbour", Season: 1, Episode: n, Released: testEpoch.AddDate(-1, 0, 0)}
	}
	next := core.EpisodeKey(5, 2, 1)
	f.titles[next] = &core.Title{Key: next, Type: core.TypeEpisode, ShowTitle: "Harbour", Season: 2, Episode: 1, Released: testEpoch.AddDate(-1, 0, 0)}
	for n := 1; n <= 3; n++ {
		f.keep(n)
	}
	f.review = f.packAndSingles
	return f
}

func (f *seasonFixture) service(s *Store) {
	f.svc = wishes(s)
	f.svc.CatalogTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		if t := f.titles[key]; t != nil {
			return t, nil
		}
		return nil, core.ErrNotFound
	}
	f.svc.Season = func(t *core.Title) (int, bool) { return t.Season, t.Type == core.TypeEpisode && t.Season > 0 }
	f.svc.EpisodeNumbers = func(context.Context, core.RatingKey) (map[core.RatingKey]core.EpisodeNumber, error) {
		if f.catalogue != nil {
			f.catalogue()
		}
		numbers := map[core.RatingKey]core.EpisodeNumber{}
		for key, t := range f.titles {
			numbers[key] = core.EpisodeNumber{Season: t.Season, Episode: t.Episode}
		}
		return numbers, nil
	}
	f.svc.HeldOn = func(context.Context) (map[string][]Place, bool) { return f.held, true }
	f.svc.ReviewSeason = handedOn(func(_ context.Context, episodes []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		f.searched.Add(1)
		var numbers []int
		for _, e := range episodes {
			numbers = append(numbers, e.Title.Episode)
		}
		f.asked = append(f.asked, numbers)
		if f.before != nil {
			f.before()
		}
		return f.review(episodes)
	})
}

type seasonReviews = func(context.Context, []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error)

// handedOn is a ReviewSeason that hands on what review gives.
func handedOn(review seasonReviews) func(context.Context, []core.KeepSeasonEpisode, func(core.KeepSeasonReview) error) error {
	return func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		found, err := review(ctx, of)
		for _, r := range found {
			if err == nil {
				err = use(r)
			}
		}
		return err
	}
}

// handed is what a ReviewSeason hands on.
func handed(review func(context.Context, []core.KeepSeasonEpisode, func(core.KeepSeasonReview) error) error) seasonReviews {
	return func(ctx context.Context, of []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		err := review(ctx, of, func(r core.KeepSeasonReview) error {
			out = append(out, r)
			return nil
		})
		return out, err
	}
}

// node is another server on the same database, with its own count of searches.
func (f *seasonFixture) node() *seasonFixture {
	n := &seasonFixture{T: f.T, s: f.clock.store(f.db), db: f.db, clock: f.clock, manager: f.manager, kept: f.kept, titles: f.titles}
	n.service(n.s)
	n.review = n.packAndSingles
	return n
}

func (f *seasonFixture) keep(n int) {
	f.Helper()
	f.kept[n] = must(f.svc.Keep(f.Context(), Principal{Owner: true, ID: 1}, seasonEp(n)))
}

// waits leaves episode n's job waiting for a release, as a pick finds it.
func (f *seasonFixture) waits(n int) {
	f.Helper()
	jobs := must(f.s.Jobs(f.Context(), f.kept[n].ID))
	j := jobs[len(jobs)-1]
	j.Status, j.Outcome = JobParked, JobWaiting
	must(f.s.UpdateJob(f.Context(), j))
}

// packRow is a pack of season 1 as the ranking for episode n gives it.
func packRow(i, n int, name string, episodes ...int) core.Release {
	r := torrentRow(i, name)
	r.Info.Seasons, r.Info.Episodes, r.Info.FullSeason = []int{1}, episodes, len(episodes) == 0
	parent := r.ID
	r.Target = &core.ReleaseTarget{Season: 1, Episode: n, PackID: parent}
	r.ID = core.TargetReleaseID(parent, *r.Target)
	return r
}

func singleRow(i, n int) core.Release {
	r := torrentRow(i, fmt.Sprintf("Harbour.S01E%02d.1080p.WEB.H264-GRP", n))
	r.Info.Seasons, r.Info.Episodes = []int{1}, []int{n}
	return r
}

// packAndSingles answers with a season pack, a pack of episodes 2 and 3 and a
// single of each episode.
func (f *seasonFixture) packAndSingles(episodes []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, err error) {
	for _, e := range episodes {
		n := e.Title.Episode
		var r core.KeepSeasonReview
		r.Eligible = []core.Release{packRow(1, n, "Harbour.S01.1080p.WEB.H264-GRP")}
		if n == 2 || n == 3 {
			r.Eligible = append(r.Eligible, packRow(2, n, "Harbour.S01E02E03.1080p.WEB.H264-GRP", 2, 3))
		}
		for m := 1; m <= 4; m++ {
			if m == n {
				r.Eligible = append(r.Eligible, singleRow(10+m, m))
			} else {
				r.RuledOut = append(r.RuledOut, core.KeepRuledOut{Release: singleRow(10+m, m), Reason: core.KeepEpisodeMismatch})
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func (f *seasonFixture) press(n int) SeasonCandidates {
	f.Helper()
	return must(f.svc.SearchSeason(f.Context(), f.manager, seasonEp(n)))
}

func (f *seasonFixture) read(n int) SeasonCandidates {
	f.Helper()
	return must(f.svc.SeasonCandidates(f.Context(), f.manager, seasonEp(n)))
}

func names(rows []Candidate) (out []string) {
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}

// One search lists the packs and the singles for every kept episode of the
// season, each release stored once, and says of a pack what is known of it.
func TestSeasonSearch(t *testing.T) {
	f := newSeasonFixture(t)
	f.held = map[string][]Place{hash(1): {{Account: "one", Finished: true}, {Account: "two"}}}
	if got := f.read(1); got.State != CandidatesNone || got.Search != "" || f.searched.Load() != 0 {
		t.Fatalf("before a search %+v", got)
	}
	got := f.press(1)
	if f.searched.Load() != 1 || !slices.Equal(f.asked[0], []int{1, 2, 3}) {
		t.Fatalf("%d searches for %v", f.searched.Load(), f.asked)
	}
	if got.State != CandidatesReady || got.Search != SeasonDone || got.Season != 1 || !got.NextSearchAt.Equal(testEpoch.Add(seasonRest)) || len(got.RuledOut) != 0 {
		t.Fatalf("pressed %+v", got)
	}
	pack, both, single := "Harbour.S01.1080p.WEB.H264-GRP", "Harbour.S01E02E03.1080p.WEB.H264-GRP", "Harbour.S01E%02d.1080p.WEB.H264-GRP"
	for n, want := range map[int][]string{1: {pack, fmt.Sprintf(single, 1)}, 2: {pack, both, fmt.Sprintf(single, 2)}, 3: {pack, both, fmt.Sprintf(single, 3)}} {
		got := f.read(n)
		if !slices.Equal(names(got.Eligible), want) {
			t.Errorf("episode %d: %v", n, names(got.Eligible))
		}
		for i, c := range got.Eligible {
			if c.Rank != i+1 || c.Token == "" {
				t.Errorf("episode %d row %+v", n, c)
			}
		}
	}
	rows := f.read(2).Eligible
	if want := (&Pack{Seasons: []int{1}, Contents: PackUnknown, KeptEpisodes: []int{}, Accounts: f.held[hash(1)]}); !reflect.DeepEqual(rows[0].Pack, want) || rows[0].Held != HeldYes {
		t.Errorf("season pack %+v held %s", rows[0].Pack, rows[0].Held)
	}
	if want := (&Pack{Seasons: []int{1}, Contents: PackNamed, KeptEpisodes: []int{2, 3}, Accounts: []Place{}}); !reflect.DeepEqual(rows[1].Pack, want) {
		t.Errorf("part pack %+v", rows[1].Pack)
	}
	if rows[2].Pack != nil {
		t.Errorf("a single has a pack %+v", rows[2].Pack)
	}
	var stored string
	var byPerson bool
	check(t, f.db.QueryRowContext(t.Context(), `SELECT releases,listed_at>0 AND person_listed_at=listed_at FROM keep_season_searches`).Scan(&stored, &byPerson))
	if n := strings.Count(stored, `"`+pack+`"`); n != 1 || !byPerson {
		t.Errorf("the pack is stored %d times, by a person's search %t", n, byPerson)
	}
	// The title's own list is another one.
	if got := must(f.svc.Candidates(t.Context(), f.manager, seasonEp(1))); got.State != CandidatesNone {
		t.Errorf("own list %+v", got)
	}
}

// Each episode is ranked by its own profile, and its list says so.
func TestSeasonProfiles(t *testing.T) {
	f := newSeasonFixture(t)
	must(f.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='small' WHERE title_key=?`, seasonEp(2)))
	f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		if e[0].Profile != "tv" || e[1].Profile != "small" || e[2].Profile != "tv" {
			t.Errorf("profiles %s, %s, %s", e[0].Profile, e[1].Profile, e[2].Profile)
		}
		return f.packAndSingles(e)
	}
	f.press(1)
	if a, b := f.read(1).Profile, f.read(2).Profile; a != "tv" || b != "small" {
		t.Errorf("stored %s, %s", a, b)
	}
}

// What the reviews say decides each episode's list, and one that lacks
// evidence takes nothing from the others.
func TestSeasonVerdicts(t *testing.T) {
	f := newSeasonFixture(t)
	f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		out := must(f.packAndSingles(e))
		out[0].Err = errors.New("no title evidence")
		out[1].Err, out[1].IndexerRows = core.ErrSourceUnavailable, len(out[1].Eligible)
		return out, nil
	}
	if got := f.press(1); !got.Withheld || got.State != CandidatesNone || got.Search != SeasonDone || len(got.Eligible) != 0 {
		t.Errorf("withheld %+v", got)
	}
	if got := f.read(2); !got.Partial || got.State != CandidatesReady || len(got.Eligible) != 3 {
		t.Errorf("partial %+v", got)
	}
	if got := f.read(3); got.Partial || got.State != CandidatesReady {
		t.Errorf("complete %+v", got)
	}
}

// A row nobody could add has no token, and is stored and ranked like any other.
func TestSeasonTokens(t *testing.T) {
	f := newSeasonFixture(t)
	f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		out := make([]core.KeepSeasonReview, len(e))
		noHash, noSource := singleRow(1, 1), singleRow(2, 1)
		noHash.InfoHash = ""
		noSource.IndexerID = ""
		out[0].Eligible = []core.Release{noHash, noSource, singleRow(3, 1)}
		return out, nil
	}
	rows := f.press(1).Eligible
	if len(rows) != 3 || rows[0].Token != "" || rows[1].Token != "" || rows[2].Token == "" || rows[0].Rank != 1 || rows[2].Rank != 3 {
		t.Errorf("%+v", rows)
	}
}

// A pack has a kept episode only when it was ranked for it, with one number,
// and its name lists that number or a stored file list has it. A name that says
// only the season proves nothing, and neither does a pack that was ruled out.
func TestSeasonPackContents(t *testing.T) {
	const whole, part = "Harbour.S01.1080p.WEB.H264-GRP", "Harbour.S01E02E03.1080p.WEB.H264-GRP"
	numbered := func(season, episode int, other ...core.EpisodeNumber) *core.ReleaseTarget {
		return &core.ReleaseTarget{Season: season, Episode: episode, PackID: torrentRow(1, "").ID, Aliases: other}
	}
	own := map[int]*core.ReleaseTarget{1: numbered(1, 1), 2: numbered(1, 2), 3: numbered(1, 3)}
	later := map[int]*core.ReleaseTarget{1: numbered(1, 11), 2: numbered(1, 12), 3: numbered(1, 13)}
	open := map[int]*core.ReleaseTarget{1: numbered(1, 1, core.EpisodeNumber{Season: 1, Episode: 2}), 2: numbered(1, 2, core.EpisodeNumber{Season: 1, Episode: 3}), 3: numbered(1, 3, core.EpisodeNumber{Season: 1, Episode: 4})}
	files := func(has ...bool) func([]core.EpisodeNumber) ([]bool, bool, error) {
		return func([]core.EpisodeNumber) ([]bool, bool, error) { return has, true, nil }
	}
	for _, tc := range []struct {
		name     string
		pack     string
		lists    []int                       // by the name
		targets  map[int]*core.ReleaseTarget // of the episodes it is offered for
		files    func([]core.EpisodeNumber) ([]bool, bool, error)
		contents string
		has      []int
		read     []core.EpisodeNumber // what the file list was asked for
	}{
		{name: "files", pack: whole, targets: own, files: files(true, false, true), contents: PackKnown, has: []int{1, 3}, read: []core.EpisodeNumber{{Season: 1, Episode: 1}, {Season: 1, Episode: 2}, {Season: 1, Episode: 3}}},
		{name: "files of none", pack: whole, targets: own, files: files(false, false, false), contents: PackKnown, read: []core.EpisodeNumber{{Season: 1, Episode: 1}, {Season: 1, Episode: 2}, {Season: 1, Episode: 3}}},
		{name: "files, other numbers", pack: whole, targets: later, files: files(true, true, false), contents: PackKnown, has: []int{1, 2}, read: []core.EpisodeNumber{{Season: 1, Episode: 11}, {Season: 1, Episode: 12}, {Season: 1, Episode: 13}}},
		{name: "no file list", pack: whole, targets: own, contents: PackUnknown},
		{name: "unreadable", pack: whole, targets: own, files: func([]core.EpisodeNumber) ([]bool, bool, error) { return nil, false, errors.New("read") }, contents: PackUnknown, read: []core.EpisodeNumber{{Season: 1, Episode: 1}, {Season: 1, Episode: 2}, {Season: 1, Episode: 3}}},
		{name: "undecided numbers", pack: whole, targets: open, files: files(true, true, true), contents: PackUnknown},
		{name: "ruled out", pack: whole, files: files(true, true, true), contents: PackUnknown},
		{name: "offered for one", pack: whole, targets: map[int]*core.ReleaseTarget{2: own[2]}, files: files(true), contents: PackKnown, has: []int{2}, read: []core.EpisodeNumber{{Season: 1, Episode: 2}}},
		{name: "named", pack: part, lists: []int{2, 3}, targets: own, files: files(false, false, false), contents: PackNamed, has: []int{2, 3}},
		{name: "named, ruled out", pack: part, lists: []int{2, 3}, contents: PackUnknown},
		{name: "named, ruled out for one", pack: part, lists: []int{2, 3}, targets: map[int]*core.ReleaseTarget{3: own[3]}, contents: PackNamed, has: []int{3}},
		{name: "named, other numbers", pack: part, lists: []int{2, 3}, targets: later, contents: PackUnknown},
		{name: "named by those numbers", pack: "Harbour.S01E11E12.1080p.WEB.H264-GRP", lists: []int{11, 12}, targets: later, contents: PackNamed, has: []int{1, 2}},
		{name: "named, undecided numbers", pack: part, lists: []int{2, 3}, targets: open, contents: PackUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeasonFixture(t)
			f.review = func(e []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
				for _, x := range e {
					n := x.Title.Episode
					r := packRow(1, n, tc.pack, tc.lists...)
					var review core.KeepSeasonReview
					if r.Target = tc.targets[n]; r.Target != nil {
						review.Eligible = []core.Release{r}
					} else {
						r.ID = torrentRow(1, "").ID
						review.RuledOut = []core.KeepRuledOut{{Release: r, Reason: core.KeepTitleMismatch}}
					}
					out = append(out, review)
				}
				return out, nil
			}
			var read []core.EpisodeNumber
			f.svc.PackEpisodes = func(_ context.Context, rows []core.Release, titles []*core.Title) ([]bool, bool, error) {
				if len(rows) != len(titles) || rows[0].InfoHash != hash(1) {
					t.Errorf("read %+v for %d", rows, len(titles))
				}
				for _, r := range rows {
					read = append(read, core.EpisodeNumber{Season: r.Target.Season, Episode: r.Target.Episode})
				}
				if tc.files == nil {
					read = nil
					return nil, false, nil
				}
				return tc.files(read)
			}
			got := f.press(1)
			rows := append(got.Eligible, got.RuledOut...)
			if p := rows[0].Pack; p == nil || p.Contents != tc.contents || !slices.Equal(p.KeptEpisodes, tc.has) || !slices.Equal(read, tc.read) {
				t.Errorf("%+v, read %v", p, read)
			}
		})
	}
}

// Within seasonRest of a start nobody searches the season again: from any of
// its episodes, on another node, and after a search that failed, or whose node
// stopped in the middle. Every kept episode was part of it, also one it could
// not rank. Only one that was kept, bound or given another profile since may.
func TestSeasonSecondPress(t *testing.T) {
	failed := func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		return nil, errors.New("indexers down")
	}
	for _, tc := range []struct {
		name   string
		first  func(*seasonFixture)
		then   func(*seasonFixture)
		press  int
		after  time.Duration
		search int32 // the second press's
		state  string
		// unranked: the search answered without a list for the episode.
		unranked bool
	}{
		{name: "same episode", press: 1, state: SeasonDone},
		{name: "another episode", press: 2, state: SeasonDone},
		{name: "at the end", press: 1, after: seasonRest - time.Millisecond, state: SeasonDone},
		{name: "after it", press: 1, after: seasonRest, search: 1, state: SeasonDone},
		{name: "after a failure", first: func(f *seasonFixture) { f.review = failed }, press: 1, state: SeasonFailed},
		{name: "after nothing found", first: func(f *seasonFixture) {
			f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
				return make([]core.KeepSeasonReview, len(e)), nil
			}
		}, press: 1, state: SeasonDone},
		{name: "another node", then: func(f *seasonFixture) { f.service(f.clock.store(f.db)) }, press: 1, state: SeasonDone},
		{name: "kept since", then: func(f *seasonFixture) { f.keep(4) }, press: 4, search: 1, state: SeasonDone},
		{name: "another kept since", then: func(f *seasonFixture) { f.keep(4) }, press: 1, state: SeasonDone},
		{name: "another profile since", then: func(f *seasonFixture) { f.profile(1, "small") }, press: 1, search: 1, state: SeasonDone},
		{name: "another's profile since", then: func(f *seasonFixture) { f.profile(2, "small") }, press: 1, state: SeasonDone},
		{name: "not in the catalogue then", first: func(f *seasonFixture) {
			t := f.titles[seasonEp(2)]
			delete(f.titles, seasonEp(2))
			f.press(1)
			f.titles[seasonEp(2)] = t
		}, press: 2, state: SeasonDone, unranked: true},
		{name: "not out then", first: func(f *seasonFixture) {
			f.titles[seasonEp(2)].Released = testEpoch.Add(time.Minute)
			f.press(1)
		}, press: 2, after: 2 * time.Minute, state: SeasonDone, unranked: true},
		{name: "kept just before the start", first: func(f *seasonFixture) {
			f.catalogue = func() { f.catalogue = nil; f.keep(4) }
			f.press(1)
		}, press: 4, state: SeasonDone},
		{name: "changed during the search", first: func(f *seasonFixture) {
			f.before = func() { f.profile(2, "small") }
			f.press(1)
			f.before = nil
		}, press: 2, search: 1, state: SeasonDone},
		{name: "bound since", then: func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `UPDATE keep_bindings SET revision=revision+1 WHERE title_key=?`, seasonEp(1)))
		}, press: 1, search: 1, state: SeasonDone},
		{name: "a stopped node", first: func(f *seasonFixture) { f.crash() }, press: 1, state: SeasonSearching},
		{name: "a stopped node, later", first: func(f *seasonFixture) { f.crash() }, press: 1, after: seasonDeadline, state: SeasonFailed},
		{name: "a stopped node, after the rest", first: func(f *seasonFixture) { f.crash() }, press: 1, after: seasonRest, search: 1, state: SeasonDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeasonFixture(t)
			if tc.first != nil {
				tc.first(f)
			}
			if f.searched.Load() == 0 {
				_, _ = f.svc.SearchSeason(t.Context(), f.manager, seasonEp(1))
			}
			if tc.then != nil {
				tc.then(f)
			}
			f.clock.db = f.clock.db.Add(tc.after)
			f.review = f.packAndSingles
			before, orders := f.searched.Load(), 0
			f.catalogue = func() { orders++ }
			if got := f.read(tc.press); got.NextSearchAt.IsZero() != (tc.search > 0 && tc.after == 0) {
				t.Errorf("before the press the next search is at %s", got.NextSearchAt)
			}
			got := f.press(tc.press)
			if orders != int(tc.search) {
				t.Errorf("the show's order was read %d times", orders)
			}
			if got.Unranked != tc.unranked || got.NextSearchAt.IsZero() {
				t.Errorf("unranked %v, next at %s", got.Unranked, got.NextSearchAt)
			}
			if n := f.searched.Load() - before; n != tc.search || got.Search != tc.state {
				t.Errorf("%d searches, state %s; want %d, %s", n, got.Search, tc.search, tc.state)
			}
		})
	}
}

func (f *seasonFixture) profile(n int, name string) {
	f.Helper()
	must(f.db.ExecContext(f.Context(), `UPDATE keep_titles SET profile=?,revision=revision+1 WHERE title_key=?`, name, seasonEp(n)))
}

// crash leaves the season as a node does that stops in its search.
func (f *seasonFixture) crash() {
	f.Helper()
	f.searched.Add(1)
	if _, reserved, err := f.s.reserveSeason(f.Context(), seasonKey{core.ShowKey(5), 1}, "gone", f.titles[seasonEp(1)], nil); err != nil || !reserved {
		f.Fatal(reserved, err)
	}
}

// The start is on record, for every node to read, before the search goes out.
func TestSeasonStampedFirst(t *testing.T) {
	f := newSeasonFixture(t)
	other := f.node()
	ran := false
	f.before = func() {
		ran = true
		got := must(other.svc.SearchSeason(t.Context(), f.manager, seasonEp(2)))
		if got.Search != SeasonSearching || got.State != CandidatesNone {
			t.Errorf("read during the search %+v", got)
		}
	}
	f.press(1)
	if !ran || other.searched.Load() != 0 || f.searched.Load() != 1 {
		t.Errorf("ran %v, %d and %d searches", ran, f.searched.Load(), other.searched.Load())
	}
}

// A search that brings nothing new leaves the list and its tokens of the one
// before, and an answer that comes after another search began is not stored.
func TestSeasonKeepsLastList(t *testing.T) {
	f := newSeasonFixture(t)
	first := f.press(2)
	other := f.read(3)
	f.waits(3)
	f.clock.db = f.clock.db.Add(seasonRest)
	silent := core.KeepSeasonReview{Err: core.ErrSourceUnavailable}
	for name, review := range map[string]func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error){
		"failed": func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) { return nil, errors.New("down") },
		"panic":  func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) { panic("search") },
		"no answer": func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
			return slices.Repeat([]core.KeepSeasonReview{silent}, len(e)), nil
		},
		"all pinned meanwhile": func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
			return slices.Repeat([]core.KeepSeasonReview{{KeepReview: core.KeepReview{Strict: true}}}, len(e)), nil
		},
	} {
		f.review = review
		want := ErrSearchFailed
		if strings.HasPrefix(name, "all pinned") {
			want = ErrPinned
		}
		if _, err := f.svc.SearchSeason(t.Context(), f.manager, seasonEp(2)); !errors.Is(err, want) {
			t.Errorf("%s: %v", name, err)
		}
		got := f.read(2)
		if got.Search != SeasonFailed || got.State != CandidatesReady || !reflect.DeepEqual(got.Eligible, first.Eligible) {
			t.Errorf("%s: %+v", name, got)
		}
		f.clock.db = f.clock.db.Add(seasonRest)
	}
	// The search takes part with what the episode is by then; its list stays one
	// of what it was before.
	f.profile(3, "small")
	f.review = func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) { return nil, errors.New("down") }
	_, _ = f.svc.SearchSeason(t.Context(), f.manager, seasonEp(3))
	if got := f.read(3); got.State != CandidatesStale || got.Profile != "tv" || got.Eligible[0].Token != "" {
		t.Errorf("a list of the earlier profile %+v", got)
	}
	if _, err := f.svc.Pick(t.Context(), f.manager, seasonEp(3), other.Eligible[0].Token); !errors.Is(err, ErrChoiceStale) {
		t.Errorf("its token: %v", err)
	}
	f.clock.db = f.clock.db.Add(seasonRest)
	f.review = f.packAndSingles
	f.before = func() {
		must(f.db.ExecContext(t.Context(), `UPDATE keep_season_searches SET search_id='another'`))
	}
	f.press(2)
	if got := f.read(2); !reflect.DeepEqual(got.Eligible, first.Eligible) {
		t.Errorf("a replaced search stored %+v", got)
	}
}

// An episode kept, bound or pinned otherwise while the search ran has no list
// from it; the others have theirs.
func TestSeasonChangedMeanwhile(t *testing.T) {
	for name, change := range map[string]func(f *seasonFixture){
		"bound": func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `UPDATE keep_bindings SET revision=revision+1 WHERE title_key=?`, seasonEp(2)))
		},
		"profile": func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `UPDATE keep_titles SET profile='other',revision=revision+1 WHERE title_key=?`, seasonEp(2)))
		},
		"pinned": func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, seasonEp(2)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSeasonFixture(t)
			f.before = func() { change(f) }
			if got := f.press(1); got.State != CandidatesReady {
				t.Errorf("episode 1 %+v", got)
			}
			if got := f.read(2); got.State != CandidatesNone || len(got.Eligible) != 0 {
				t.Errorf("episode 2 %+v", got)
			}
			if got := f.read(3); got.State != CandidatesReady {
				t.Errorf("episode 3 %+v", got)
			}
		})
	}
	t.Run("unkept", func(t *testing.T) {
		f := newSeasonFixture(t)
		f.before = func() { must(f.db.ExecContext(f.Context(), `DELETE FROM keep_titles WHERE id=?`, f.kept[2].ID)) }
		if got := f.press(1); got.State != CandidatesReady {
			t.Errorf("episode 1 %+v", got)
		}
		if _, err := f.svc.SeasonCandidates(t.Context(), f.manager, seasonEp(2)); !errors.Is(err, ErrNotFound) {
			t.Error(err)
		}
	})
}

// What is refused costs no search and leaves no trace of one.
func TestSeasonRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *seasonFixture)
		who   Principal
		key   core.RatingKey
		want  error
	}{
		{"viewer", nil, actor(3, "sources.view"), seasonEp(1), ErrForbidden},
		{"not kept", nil, actor(2, "sources.manage"), seasonEp(4), ErrNotFound},
		{"no season", func(f *seasonFixture) { f.titles[seasonEp(1)].Season = 0 }, actor(2, "sources.manage"), seasonEp(1), ErrNoSeason},
		{"not catalogued", func(f *seasonFixture) { delete(f.titles, seasonEp(1)) }, actor(2, "sources.manage"), seasonEp(1), ErrSearchFailed},
		{"not out", func(f *seasonFixture) { f.titles[seasonEp(1)].Released = testEpoch.AddDate(1, 0, 0) }, actor(2, "sources.manage"), seasonEp(1), ErrNotReleased},
		{"pinned", func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, seasonEp(1)))
		}, actor(2, "sources.manage"), seasonEp(1), ErrPinned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeasonFixture(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			_, err := f.svc.SearchSeason(t.Context(), tc.who, tc.key)
			var rows int
			check(t, f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_season_searches`).Scan(&rows))
			if !errors.Is(err, tc.want) || f.searched.Load() != 0 || rows != 0 {
				t.Errorf("%v, %d searches, %d rows", err, f.searched.Load(), rows)
			}
		})
	}
	f := newSeasonFixture(t)
	if _, err := f.svc.SeasonCandidates(t.Context(), actor(3, "sources.view"), seasonEp(1)); !errors.Is(err, ErrForbidden) {
		t.Error(err)
	}
}

// Which kept episodes a search is ranked for, and which take part in it.
func TestSeasonEpisodes(t *testing.T) {
	f := newSeasonFixture(t)
	next := core.EpisodeKey(5, 2, 1)
	must(f.svc.Keep(t.Context(), Principal{Owner: true, ID: 1}, next))
	f.keep(4)
	f.titles[seasonEp(1)].Released = time.Time{}
	f.titles[seasonEp(2)].Released = testEpoch.AddDate(0, 0, 1)
	delete(f.titles, seasonEp(3))
	// Two the catalogue allocated a key for, one of them it cannot read, and
	// two that the show's order puts in another season than their key says.
	allocated, lost := core.RatingKey(core.AllocatedEpisodeBase+7), core.RatingKey(core.AllocatedEpisodeBase+8)
	out, in := seasonEp(5), core.EpisodeKey(5, 2, 2)
	for key, at := range map[core.RatingKey][2]int{allocated: {1, 9}, lost: {1, 10}, out: {3, 1}, in: {1, 12}} {
		f.titles[key] = &core.Title{Key: key, ShowKey: core.ShowKey(5), Type: core.TypeEpisode, Season: at[0], Episode: at[1]}
		must(f.svc.Keep(t.Context(), Principal{Owner: true, ID: 1}, key))
		if key.Allocated() {
			must(f.db.ExecContext(t.Context(), `INSERT INTO catalog_allocated_child(key,show_key,parent_key,kind,season,episode) VALUES(?,?,?,?,?,?)`, key, core.ShowKey(5), core.SeasonKey(5, 1), core.KindEpisode, at[0], at[1]))
		}
	}
	delete(f.titles, lost)
	f.press(1)
	f.press2(next)
	for _, asked := range f.asked {
		slices.Sort(asked)
	}
	if !reflect.DeepEqual(f.asked, [][]int{{1, 4, 9, 12}, {1}}) {
		t.Errorf("ranked for %v", f.asked)
	}
	for key, want := range map[core.RatingKey]struct {
		season   int
		unranked bool
	}{seasonEp(1): {1, false}, seasonEp(2): {1, true}, seasonEp(3): {1, true}, seasonEp(4): {1, false}, allocated: {1, false}, lost: {1, true}, out: {0, false}, in: {1, false}, next: {2, false}} {
		if got := must(f.svc.SeasonCandidates(t.Context(), f.manager, key)); got.Season != want.season || got.Unranked != want.unranked {
			t.Errorf("%d: season %d, unranked %v", key, got.Season, got.Unranked)
		}
	}
}

// The transaction that reserves a season goes by the numbers read before it: what
// the catalogue says of an episode with an allocated key is not read there.
func TestSeasonReservedByTheNumbersReadBefore(t *testing.T) {
	f := newSeasonFixture(t)
	ctx := t.Context()
	allocated, other := core.RatingKey(core.AllocatedEpisodeBase+7), core.RatingKey(core.AllocatedEpisodeBase+8)
	for key, season := range map[core.RatingKey]int{allocated: 1, other: 2} {
		must(f.svc.Keep(ctx, Principal{Owner: true, ID: 1}, key))
		must(f.db.ExecContext(ctx, `INSERT INTO catalog_allocated_child(key,show_key,parent_key,kind,season,episode) VALUES(?,?,?,?,?,9)`, key, core.ShowKey(5), core.SeasonKey(5, season), core.KindEpisode, season))
	}
	order := map[core.RatingKey]core.EpisodeNumber{other: {Season: 1, Episode: 10}}
	numbers := must(f.s.numbered(ctx, core.ShowKey(5), order))
	if want := map[core.RatingKey]core.EpisodeNumber{allocated: {Season: 1, Episode: 9}, other: {Season: 1, Episode: 10}}; !reflect.DeepEqual(numbers, want) || len(order) != 1 {
		t.Errorf("numbers %v", numbers)
	}
	must(f.db.ExecContext(ctx, `DELETE FROM catalog_allocated_child`))
	kept, _, err := f.s.reserveSeason(ctx, seasonKey{core.ShowKey(5), 1}, "s", f.titles[seasonEp(1)], numbers)
	got := map[int]core.RatingKey{}
	for _, e := range kept {
		got[e.number] = e.keep.TitleKey
	}
	if err != nil || got[9] != allocated || got[10] != other {
		t.Errorf("reserved for %v, %v", got, err)
	}
}

// long has the season have episodes 1 to last, all kept.
func (f *seasonFixture) long(last int) (all []int) {
	f.Helper()
	for n := 1; n <= last; n++ {
		if f.titles[seasonEp(n)] == nil {
			f.titles[seasonEp(n)] = &core.Title{Key: seasonEp(n), Type: core.TypeEpisode, Season: 1, Episode: n, Released: testEpoch.AddDate(-1, 0, 0)}
		}
		if f.kept[n].ID == 0 {
			f.keep(n)
		}
		all = append(all, n)
	}
	return all
}

// One press is for all episodes of a season, also of a long one: one question, and a
// list for each. Those nearest to the one asked for come first.
func TestSeasonNearestEpisodes(t *testing.T) {
	f := newSeasonFixture(t)
	const last = seasonPart + 20
	f.long(last)
	f.review = func(e []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		for _, x := range e {
			out = append(out, core.KeepSeasonReview{KeepReview: core.KeepReview{Eligible: []core.Release{packRow(1, x.Title.Episode, "Harbour.S01.1080p.WEB.H264-GRP")}}})
		}
		return out, nil
	}
	// The titles are read only once the start is on record.
	catalogue := f.svc.CatalogTitle
	f.svc.CatalogTitle = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		if key != seasonEp(last) {
			var state string
			if err := f.db.QueryRowContext(ctx, `SELECT state FROM keep_season_searches`).Scan(&state); err != nil || state != SeasonSearching {
				t.Errorf("episode %d read before the start: %q, %v", key.Episode(), state, err)
			}
			if at, ok := ctx.Deadline(); !ok || time.Until(at) > seasonTitles {
				t.Errorf("no limit on reading the titles: %s", at)
			}
		}
		return catalogue(ctx, key)
	}
	f.press(last)
	f.svc.CatalogTitle = catalogue
	if got := f.asked[0]; len(got) != last || slices.Min(got[:seasonPart]) != last-seasonPart+1 {
		t.Errorf("ranked %d, first %v", len(got), got[:min(len(got), seasonPart)])
	}
	for _, n := range []int{1, 20, 21, last} {
		if got := f.press(n); f.searched.Load() != 1 || got.Unranked || len(got.Eligible) != 1 {
			t.Errorf("%d searches, episode %d %+v", f.searched.Load(), n, got)
		}
	}
}

// A season of many hundred episodes is one answer, and each episode has in its list what one
// of a short season has: the pressed one too, wherever it is in its part.
func TestSeasonOfAThousand(t *testing.T) {
	for _, last := range []int{4*seasonPart + 50, 10 * seasonPart} {
		f := newSeasonFixture(t)
		f.long(last)
		f.svc.ReviewSeason = func(_ context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
			f.searched.Add(1)
			for _, e := range of {
				n := e.Title.Episode
				var r core.KeepSeasonReview
				for i := range 3 {
					r.Eligible = append(r.Eligible, singleRow(10*n+i, n))
				}
				r.Eligible = append(r.Eligible, packRow(1, n, "Harbour.S01.1080p.WEB.H264-GRP"))
				for i := range 50 {
					r.RuledOut = append(r.RuledOut, core.KeepRuledOut{Release: singleRow(20_000+i, n), Reason: core.KeepCamScreener})
				}
				if err := use(r); err != nil {
					return err
				}
			}
			return nil
		}
		if got := f.press(last / 2); len(got.Eligible) != 4 || got.Eligible[0].Rank != 1 {
			t.Errorf("season of %d: the pressed episode has %+v", last, got)
		}
		for n := 1; n <= last; n += 9 {
			got := f.read(n)
			if got.Unranked || len(got.Eligible) != 4 || got.Eligible[3].Pack == nil || len(got.RuledOut) != 50 || got.Omitted != 0 {
				t.Fatalf("season of %d, episode %d: %d and %d rows, %d omitted", last, n, len(got.Eligible), len(got.RuledOut), got.Omitted)
			}
		}
		if f.searched.Load() != 1 {
			t.Errorf("season of %d: %d searches", last, f.searched.Load())
		}
	}
}

// One source says that a release is private, for one episode of a long season: it is for all.
func TestSeasonPrivateOverParts(t *testing.T) {
	for _, one := range []int{1, seasonPart + 5} {
		f := newSeasonFixture(t)
		f.long(seasonPart + 20)
		f.review = func(e []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
			for _, x := range e {
				row := packRow(1, x.Title.Episode, "Harbour.S01.1080p.WEB.H264-GRP")
				row.Private = x.Title.Episode == one
				out = append(out, core.KeepSeasonReview{KeepReview: core.KeepReview{Eligible: []core.Release{row}}})
			}
			return out, nil
		}
		f.press(1)
		var found seasonReleases
		var raw string
		check(t, f.db.QueryRowContext(t.Context(), `SELECT releases FROM keep_season_searches`).Scan(&raw))
		check(t, json.Unmarshal([]byte(raw), &found))
		if len(found.Releases) != 1 || !found.Releases[0].Private {
			t.Errorf("private for episode %d: %+v", one, found.Releases)
		}
	}
}

// What a pack has is found out once, for all episodes of all parts that it is offered to.
func TestSeasonPackOverParts(t *testing.T) {
	const whole = "Harbour.S01.1080p.WEB.H264-GRP"
	const last = seasonPart + 20
	named := []int{2, seasonPart + 5}
	for _, tc := range []struct {
		name     string
		lists    []int                   // by the name
		offered  func(n int) bool        // nil: for all
		known    func(titles []int) bool // the file list is read; nil: there is none
		full     bool                    // the first part has no room for it
		contents string
		has      func(n int) bool
	}{
		{name: "files", known: func([]int) bool { return true }, contents: PackKnown, has: func(n int) bool { return n%2 == 0 }},
		{name: "files, offered later", offered: func(n int) bool { return n > seasonPart }, known: func([]int) bool { return true }, contents: PackKnown, has: func(n int) bool { return n > seasonPart && n%2 == 0 }},
		{name: "files that say nothing", known: func([]int) bool { return false }, contents: PackUnknown},
		{name: "no files", contents: PackUnknown},
		{name: "no room at first", offered: func(n int) bool { return n == 1 || n > seasonPart }, known: func(of []int) bool { return of[0] == 1 }, full: true, contents: PackKnown, has: func(n int) bool { return n > seasonPart && n%2 == 0 }},
		{name: "by its name, no room at first", offered: func(n int) bool { return n < 5 || n > seasonPart }, lists: named, full: true, contents: PackNamed, has: func(n int) bool { return slices.Contains(named, n) }},
		{name: "by its name", lists: named, known: func([]int) bool { return true }, contents: PackNamed, has: func(n int) bool { return slices.Contains(named, n) }},
		{name: "by its name, one part", lists: []int{seasonPart + 4, seasonPart + 5}, known: func([]int) bool { return true }, contents: PackNamed, has: func(n int) bool { return n == seasonPart+4 || n == seasonPart+5 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeasonFixture(t)
			f.long(last)
			asked := 0
			f.svc.PackEpisodes = func(_ context.Context, rows []core.Release, titles []*core.Title) (has []bool, _ bool, _ error) {
				asked++
				var of []int
				for i, x := range titles {
					if rows[i].Name != whole || rows[i].TorrentInfoHash() != hash(1) || rows[i].Target.Episode != x.Episode {
						t.Errorf("episode %d is asked for with %+v", x.Episode, rows[i])
					}
					of, has = append(of, x.Episode), append(has, x.Episode%2 == 0)
				}
				return has, tc.known != nil && tc.known(of), nil
			}
			f.review = func(e []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
				for _, x := range e {
					var r core.KeepSeasonReview
					n := x.Title.Episode
					for i := range 5 {
						if tc.full && n <= seasonPart {
							r.Eligible = append(r.Eligible, singleRow(10*n+i, n))
						}
					}
					if tc.offered == nil || tc.offered(n) {
						r.Eligible = append(r.Eligible, packRow(1, n, whole, tc.lists...))
					} else {
						r.RuledOut = []core.KeepRuledOut{{Release: packRow(1, n, whole, tc.lists...), Reason: core.KeepTitleMismatch}}
					}
					out = append(out, r)
				}
				return out, nil
			}
			f.press(1)
			got := f.read(last)
			rows := got.Eligible
			if len(rows) != 1 || rows[0].Pack == nil {
				t.Fatalf("%+v", got)
			}
			var want []int
			for n := 1; n <= last && tc.has != nil; n++ {
				if tc.has(n) {
					want = append(want, n)
				}
			}
			if p := rows[0].Pack; p.Contents != tc.contents || !slices.Equal(p.KeptEpisodes, want) {
				t.Errorf("%+v, want %s of %v", p, tc.contents, want)
			}
			if asked > 1 {
				t.Errorf("its files were read %d times", asked)
			}
		})
	}
}

// notInABubble skips a test whose clock is a bubble's where the database is elsewhere.
func notInABubble(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("PostgreSQL answers from outside the bubble")
	}
}

// Accounts that never answer hold a search no longer than a person's, also one in the
// background, and not at all when it has failed.
func TestSeasonSlowAccounts(t *testing.T) {
	notInABubble(t)
	const person = seasonDeadline - reviewSave
	broken := errors.New("broken")
	for _, tc := range []struct {
		name  string
		ranks time.Duration // for all of them
		ends  func() error
		auto  bool
		most  time.Duration
	}{
		{name: "a press", most: person},
		{name: "in the background", auto: true, most: person},
		{name: "in the background, a long one", auto: true, ranks: 2 * time.Minute, most: 2 * time.Minute},
		{name: "a failure", auto: true, ends: func() error { return broken }},
		{name: "a panic", auto: true, ends: func() error { panic("broken") }},
	} {
		f := newAutoFixture(t)
		all := f.long(seasonPart + 20)
		f.svc.HeldOn = func(ctx context.Context) (map[string][]Place, bool) {
			<-ctx.Done()
			return nil, false
		}
		f.svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
			core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
			for i, e := range of {
				if time.Sleep(tc.ranks / time.Duration(len(of))); i == len(of)-1 && tc.ends != nil {
					return tc.ends()
				}
				if err := use(core.KeepSeasonReview{KeepReview: core.KeepReview{Ranked: true, Eligible: []core.Release{singleRow(e.Title.Episode, e.Title.Episode)}}}); err != nil {
					return err
				}
			}
			return nil
		}
		synctest.Test(t, func(t *testing.T) {
			began := time.Now()
			if tc.auto {
				must(searchAuto(context.Background(), f.svc, 1, missingEps(all...)))
			} else if _, err := f.svc.SearchSeason(context.Background(), f.manager, seasonEp(1)); err != nil {
				t.Error(err)
			}
			if took := time.Since(began).Round(time.Second); took != tc.most {
				t.Errorf("%s: took %s, want %s", tc.name, took, tc.most)
			}
		})
		for _, n := range []int{1, seasonPart + 20} {
			got := f.read(n)
			if had := tc.ends == nil; had != (len(got.Eligible) == 1) || had && (got.Eligible[0].Held != HeldUnknown || !got.HeldIncomplete) {
				t.Errorf("%s: episode %d: %+v", tc.name, n, got)
			}
		}
	}
}

// A search whose time ends while it is ranked stores what it has, and the others are
// not ranked: nothing says that there is nothing for them.
func TestSeasonOutOfTime(t *testing.T) {
	notInABubble(t)
	for name, reached := range map[string]int{"in the first part": 7, "in the second": seasonPart + 7, "at once": 0} {
		f := newAutoFixture(t)
		all := f.long(seasonPart + 20)
		f.svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
			core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
			for i, e := range of {
				if i == reached {
					<-ctx.Done()
				}
				r := core.KeepSeasonReview{KeepReview: core.KeepReview{Ranked: true, Eligible: []core.Release{packRow(1, e.Title.Episode, "Harbour.S01.1080p.WEB.H264-GRP")}}}
				if i >= reached {
					r = core.KeepSeasonReview{Err: ctx.Err()}
				}
				if err := use(r); err != nil {
					return err
				}
			}
			return nil
		}
		// What the time that is left is for goes on: the file lists and the NZBs that are there.
		f.svc.PackEpisodes = func(ctx context.Context, _ []core.Release, titles []*core.Title) (has []bool, _ bool, _ error) {
			for _, x := range titles {
				has = append(has, x.Episode%2 == 1)
			}
			return has, true, ctx.Err()
		}
		var got SeasonSearch
		synctest.Test(t, func(t *testing.T) {
			got = must(searchAuto(context.Background(), f.svc, 1, missingEps(all...)))
		})
		if len(got.Ranked) != reached || len(got.NotRanked) != len(all)-reached {
			t.Errorf("%s: %d ranked, %d not", name, len(got.Ranked), len(got.NotRanked))
		}
		for _, n := range []int{1, 7, 8, seasonPart + 7, seasonPart + 8} {
			w, l := f.wait(n), f.read(n)
			if had := n <= reached; w.Searches != map[bool]int{true: 1}[had] || w.Tries != map[bool]int{false: 1}[had] || had != (len(l.Eligible) == 1) {
				t.Errorf("%s: episode %d counted %+v, list %+v", name, n, w, l)
			} else if had && (l.Eligible[0].Pack.Contents != PackKnown || len(l.Eligible[0].Pack.KeptEpisodes) != (reached+1)/2) {
				t.Errorf("%s: the pack has %+v", name, l.Eligible[0].Pack)
			}
		}
	}
}

// A search that is stopped, as by a server that goes or another leader, stores nothing.
func TestSeasonStopped(t *testing.T) {
	f := newAutoFixture(t)
	f.long(3)
	f.auto(1, 2, 3)
	stored := func() (ranked string) {
		check(t, f.db.QueryRowContext(t.Context(), `SELECT ranked||choices FROM keep_season_candidates WHERE title_key=?`, seasonEp(1)).Scan(&ranked))
		return ranked
	}
	before := stored()
	f.clock.db = f.clock.db.Add(72 * time.Hour)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	f.svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		if err := use(core.KeepSeasonReview{KeepReview: core.KeepReview{Ranked: true}}); err != nil {
			return err
		}
		stop()
		err := use(core.KeepSeasonReview{Err: ctx.Err()})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the ranking goes on with %v", err)
		}
		return err
	}
	if _, err := searchAuto(ctx, f.svc, 1, missingEps(1, 2, 3)); err == nil {
		t.Error("it ended as one that was not stopped")
	}
	if stored() != before || f.wait(1).Searches != 1 {
		t.Errorf("list %s, counted %+v", stored(), f.wait(1))
	}
}

// If the time is over before a search came to its second profile, what the sources of the
// first did is still told apart: that none of them could be asked is no try.
func TestSeasonOutOfTimeInTwoProfiles(t *testing.T) {
	notInABubble(t)
	f := newAutoFixture(t)
	f.long(4)
	f.profile(4, "4K")
	f.svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{}) // one of the second's
		first, answers := core.WithSourceAnswers(ctx)
		core.NoteSourceAnswer(first, core.SourceUnused, time.Time{})
		for _, e := range of {
			r := core.KeepSeasonReview{KeepReview: core.KeepReview{Ranked: true, Silent: true, Answers: answers}}
			if e.Profile == "4K" {
				<-ctx.Done()
				r = core.KeepSeasonReview{Err: ctx.Err()}
			}
			if err := use(r); err != nil {
				return err
			}
		}
		return nil
	}
	synctest.Test(t, func(t *testing.T) { must(searchAuto(context.Background(), f.svc, 1, missingEps(1, 2, 3, 4))) })
	if one, four := f.wait(1), f.wait(4); one.Tries+one.Searches+four.Searches != 0 || !one.NoSource || four.NoSource {
		t.Errorf("counted %+v and %+v", one, four)
	}
}

// timed has the sources find a release for each episode of a search, and the time be over
// before the one after the first in. It is a bubble's clock that ends it.
func (f *autoFixture) timed(in *int) {
	f.svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		for i, e := range of {
			r := core.KeepSeasonReview{KeepReview: core.KeepReview{Ranked: true, Eligible: []core.Release{singleRow(e.Title.Episode, e.Title.Episode)}}}
			if i >= *in {
				<-ctx.Done()
				r = core.KeepSeasonReview{Err: ctx.Err()}
			}
			if err := use(r); err != nil {
				return err
			}
		}
		return nil
	}
}

// due reports whether a search in the background is due for the episode now.
func (f *autoFixture) due(n int) bool {
	f.Helper()
	w := f.wait(n)
	w.Out, w.Kept = testEpoch.AddDate(-1, 0, 0), testEpoch
	at, more := w.Next()
	return more && !at.After(f.clock.db)
}

// A press takes the place of all lists of its season. An episode that it had no time for is
// due again if it had a release to get: nothing is left that it could be got from. One
// that had none, or none any more, waits as it did.
func TestSeasonPressOutOfTime(t *testing.T) {
	notInABubble(t)
	const last, reached = seasonPart + 20, 40
	for _, tc := range []struct {
		name   string
		empty  bool          // its search had found nothing
		after  time.Duration // the press
		titles bool          // the time for the titles is over after so many
		again  bool
	}{
		{name: "a list", after: time.Hour, again: true},
		{name: "a list, and no time for the titles", after: time.Hour, titles: true, again: true},
		{name: "an empty list", empty: true, after: time.Hour},
		{name: "an old list", after: listFor},
	} {
		f := newAutoFixture(t)
		all := f.long(last)
		in := last
		f.timed(&in)
		search := f.svc.ReviewSeason
		if tc.empty {
			f.svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
				return search(ctx, of, func(r core.KeepSeasonReview) error { r.Eligible = nil; return use(r) })
			}
		}
		must(searchAuto(t.Context(), f.svc, 1, missingEps(all...)))
		// Its three searches are over, so that nothing but a lost list has it searched for.
		must(f.db.ExecContext(t.Context(), `UPDATE keep_season_candidates SET searches=3`))
		f.svc.ReviewSeason, f.clock.db = search, f.clock.db.Add(tc.after)
		if in = reached; tc.titles {
			in = last
			catalogue, read := f.svc.CatalogTitle, 0
			f.svc.CatalogTitle = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
				if read++; read > reached {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return catalogue(ctx, key)
			}
		}
		synctest.Test(t, func(t *testing.T) { must(f.svc.SearchSeason(context.Background(), f.manager, seasonEp(1))) })
		for _, n := range []int{1, reached - 2, reached + 1, last} {
			if had := n <= reached; f.due(n) != (tc.again && !had) || (len(f.read(n).Eligible) == 1) != had {
				t.Errorf("%s: episode %d: counted %+v, list %+v", tc.name, n, f.wait(n), f.read(n))
			}
		}
	}
}

// A search in the background that runs out of time makes no episode due before its time,
// also not those that it had beside the ones that were: they would take turns for ever.
func TestSeasonOutOfTimeAgain(t *testing.T) {
	notInABubble(t)
	f := newAutoFixture(t)
	const last, reached = seasonPart + 20, 60
	all := f.long(last)
	in := reached
	f.timed(&in)
	search := func() (got SeasonSearch) {
		synctest.Test(t, func(t *testing.T) { got = must(searchAuto(context.Background(), f.svc, 1, missingEps(all...))) })
		return got
	}
	if got := search(); len(got.Ranked) != reached {
		t.Fatalf("%d ranked", len(got.Ranked))
	}
	// An hour later the others are tried again. Those of before are beside them, and too late.
	f.clock.db = f.clock.db.Add(time.Hour)
	if got := search(); !got.Started || len(got.Ranked) != reached || got.Ranked[len(got.Ranked)-1] != seasonEp(last) {
		t.Fatalf("%d ranked: %v", len(got.Ranked), got.Ranked)
	}
	for _, n := range all {
		if w := f.wait(n); f.due(n) || w.Searches != 1 {
			t.Errorf("episode %d: %+v", n, w)
		}
	}
	f.clock.db = f.clock.db.Add(2 * time.Hour)
	if got := search(); got.Started {
		t.Errorf("a third search: %+v", got)
	}
}

func (f *seasonFixture) press2(key core.RatingKey) {
	f.Helper()
	must(f.svc.SearchSeason(f.Context(), f.manager, key))
}

// The lists stay within their bounds, take what does not fit from the end of
// every episode's list alike, and say how much that was.
func TestSeasonBounds(t *testing.T) {
	f := newSeasonFixture(t)
	const each = maxEligible + 30
	f.review = func(e []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		for _, x := range e {
			var r core.KeepSeasonReview
			for i := range each {
				r.Eligible = append(r.Eligible, singleRow(1000*x.Title.Episode+i, x.Title.Episode))
			}
			for i := range each {
				r.RuledOut = append(r.RuledOut, core.KeepRuledOut{Release: singleRow(10_000*x.Title.Episode+i, x.Title.Episode), Reason: core.KeepCamScreener})
			}
			out = append(out, r)
		}
		return out, nil
	}
	f.press(1)
	var stored string
	check(t, f.db.QueryRowContext(t.Context(), `SELECT releases FROM keep_season_searches`).Scan(&stored))
	if len(stored) > maxSeasonBytes+1024 {
		t.Errorf("stored %d bytes", len(stored))
	}
	total, least, most := 0, each, 0
	for n := 1; n <= 3; n++ {
		got := f.read(n)
		if len(got.Eligible) > maxEligible || len(got.RuledOut) > maxRuledOut || got.Omitted != 2*each-len(got.Eligible)-len(got.RuledOut) {
			t.Errorf("episode %d: %d eligible, %d ruled out, %d omitted", n, len(got.Eligible), len(got.RuledOut), got.Omitted)
		}
		if len(got.RuledOut) > 0 && got.RuledOut[0].Rank != each+1 {
			t.Errorf("episode %d: first ruled out has rank %d", n, got.RuledOut[0].Rank)
		}
		total += len(got.Eligible) + len(got.RuledOut)
		least, most = min(least, len(got.Eligible)), max(most, len(got.Eligible))
	}
	if total > maxSeasonReleases || total == 0 || most-least > 1 {
		t.Errorf("%d rows, eligible from %d to %d", total, least, most)
	}
}

// Each stored row stays within its size as it is encoded, names that grow in
// the encoding included, and the tokens that are left still name their release.
func TestSeasonBytes(t *testing.T) {
	for name, long := range map[string]struct{ name, target int }{"names": {300, 0}, "targets": {0, 1300}} {
		f := newSeasonFixture(t)
		f.review = func(e []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
			for _, x := range e {
				var r core.KeepSeasonReview
				for i := range maxEligible {
					row := packRow(1000*x.Title.Episode+i, x.Title.Episode, fmt.Sprintf("Harbour.S01.%d.%s", i, strings.Repeat("&", long.name)))
					row.Target.FileName = strings.Repeat("<", long.target)
					r.Eligible = append(r.Eligible, row)
				}
				out = append(out, r)
			}
			return out, nil
		}
		f.press(1)
		var releases, episode int
		check(t, f.db.QueryRowContext(t.Context(), `SELECT LENGTH(releases) FROM keep_season_searches`).Scan(&releases))
		check(t, f.db.QueryRowContext(t.Context(), `SELECT MAX(LENGTH(ranked)+LENGTH(choices)) FROM keep_season_candidates`).Scan(&episode))
		if releases > maxSeasonBytes || episode > maxCandidateBytes || max(releases, 2*episode) < maxSeasonBytes*3/4 {
			t.Errorf("%s: stored %d and %d bytes", name, releases, episode)
		}
		for n := 1; n <= 3; n++ {
			got := f.read(n)
			if len(got.Eligible) == 0 || got.Omitted != maxEligible-len(got.Eligible) {
				t.Fatalf("%s: episode %d has %d rows, %d omitted", name, n, len(got.Eligible), got.Omitted)
			}
			f.waits(n)
			at := len(got.Eligible) - 1
			must(f.svc.Pick(t.Context(), f.manager, seasonEp(n), got.Eligible[at].Token))
			jobs := must(f.s.Jobs(t.Context(), f.kept[n].ID))
			if p, _ := ParsePick(jobs[len(jobs)-1].ResumeRelease); p.Content != hash(1000*n+at) {
				t.Errorf("%s: episode %d row %d picked %q", name, n, at, p.Release)
			}
		}
	}
}

// A stored list that cannot be read offers nothing: it is an error to look at
// it, and its tokens name no choice.
func TestSeasonUnreadableList(t *testing.T) {
	for _, set := range []string{
		`keep_season_searches SET releases='{'`,
		`keep_season_searches SET releases='{}'`,
		`keep_season_candidates SET ranked='{'`,
		`keep_season_candidates SET choices='{'`,
		`keep_season_candidates SET choices='[{"token":"x","row":99}]'`,
	} {
		f := newSeasonFixture(t)
		f.svc.Review = func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
			return core.KeepReview{Eligible: []core.Release{singleRow(11, 1)}}, nil
		}
		f.waits(1)
		token := f.press(1).Eligible[0].Token
		own := must(f.svc.SearchCandidates(t.Context(), f.manager, seasonEp(1))).Eligible[0].Token
		must(f.db.ExecContext(t.Context(), `UPDATE `+set))
		if _, err := f.svc.SeasonCandidates(t.Context(), f.manager, seasonEp(1)); !errors.Is(err, errListUnreadable) {
			t.Errorf("%s: read %v", set, err)
		}
		if _, err := f.svc.Pick(t.Context(), f.manager, seasonEp(1), token); !errors.Is(err, ErrChoiceStale) {
			t.Errorf("%s: pick %v", set, err)
		}
		must(f.svc.Pick(t.Context(), f.manager, seasonEp(1), own))
	}
}

// A pick from a season's list says so, ends the tokens of both lists of its
// title and of no other, and can be made again from neither.
func TestSeasonPick(t *testing.T) {
	f := newSeasonFixture(t)
	f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		out := must(f.packAndSingles(e))
		for i := range out {
			out[i].Eligible[0].Private = true
		}
		return out, nil
	}
	f.svc.Review = func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{singleRow(12, 2)}}, nil
	}
	f.waits(2)
	f.waits(3)
	own := must(f.svc.SearchCandidates(t.Context(), f.manager, seasonEp(2))).Eligible[0].Token
	list := f.press(2)
	want := packRow(1, 2, "Harbour.S01.1080p.WEB.H264-GRP")
	must(f.svc.Pick(t.Context(), f.manager, seasonEp(2), list.Eligible[0].Token))
	jobs := must(f.s.Jobs(t.Context(), f.kept[2].ID))
	p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease)
	if !ok || !p.Season || !p.Private || p.Release != want.ID || p.Source != "idx" || p.Content != hash(1) || p.Name != want.Name {
		t.Fatalf("pick %+v", p)
	}
	if key, _ := TargetKey(p.Target); key != TargetKeyOf(want.Target) {
		t.Errorf("target %s", p.Target)
	}
	// Retry starts a new job for the same pick.
	f.waits(2)
	must(f.svc.Act(t.Context(), f.manager, seasonEp(2), ActionRetry))
	after := must(f.s.Jobs(t.Context(), f.kept[2].ID))
	if q, _ := ParsePick(after[len(after)-1].ResumeRelease); len(after) != len(jobs)+1 || !reflect.DeepEqual(q, p) {
		t.Fatalf("retried pick %+v, want %+v", q, p)
	}
	f.waits(2)
	for _, token := range []string{own, list.Eligible[0].Token, list.Eligible[1].Token} {
		if _, err := f.svc.Pick(t.Context(), f.manager, seasonEp(2), token); !errors.Is(err, ErrChoiceStale) {
			t.Errorf("a revoked token: %v", err)
		}
	}
	if got := f.read(2); len(got.Eligible) != 3 || got.Eligible[0].Token != "" {
		t.Errorf("revoked list %+v", got)
	}
	live := f.read(3).Eligible[0].Token
	if live == "" {
		t.Error("another episode lost its tokens")
	}
	f.waits(1)
	if _, err := f.svc.Pick(t.Context(), f.manager, seasonEp(1), live); !errors.Is(err, ErrChoiceStale) {
		t.Errorf("another episode's token: %v", err)
	}
	// From the title's own list the mark is not set.
	f.svc.Review = func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{singleRow(13, 3)}}, nil
	}
	must(f.svc.Pick(t.Context(), f.manager, seasonEp(3), must(f.svc.SearchCandidates(t.Context(), f.manager, seasonEp(3))).Eligible[0].Token))
	jobs = must(f.s.Jobs(t.Context(), f.kept[3].ID))
	if p, _ := ParsePick(jobs[len(jobs)-1].ResumeRelease); p.Season {
		t.Errorf("own pick %+v", p)
	}
}

// A waiting season pick keeps its mark when the content its title is bound to
// gets its final name, onto a new hold or a known one.
func TestSeasonPickRekey(t *testing.T) {
	for _, known := range []bool{false, true} {
		f := newSeasonFixture(t)
		ctx := t.Context()
		f.waits(1)
		b := must(f.s.Bindings(ctx, f.kept[1].ID))[0]
		if known {
			must(f.s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "nzb:final"}))
		}
		b.HoldID, b.BoundBy = must(f.s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:first"})).ID, BoundByMatch
		check(t, f.s.Bind(ctx, b))
		must(f.svc.Pick(ctx, f.manager, seasonEp(1), f.press(1).Eligible[0].Token))
		must(f.s.RekeyUsenet(ctx, b.HoldID, "nzb:final"))
		jobs := must(f.s.Jobs(ctx, f.kept[1].ID))
		if p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease); !ok || !p.Season || jobs[len(jobs)-1].Reason != ReasonPicked {
			t.Errorf("known %v: %+v", known, jobs[len(jobs)-1])
		}
	}
}

// Tokens end with the window, and with a change of the keep or the binding.
func TestSeasonExpiry(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*seasonFixture)
		want   string
	}{
		"within the window": {func(f *seasonFixture) { f.clock.db = f.clock.db.Add(candidateWindow - time.Millisecond) }, CandidatesReady},
		"after it":          {func(f *seasonFixture) { f.clock.db = f.clock.db.Add(candidateWindow) }, CandidatesExpired},
		"bound": {func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `UPDATE keep_bindings SET revision=revision+1 WHERE title_key=?`, seasonEp(1)))
		}, CandidatesStale},
		"another profile": {func(f *seasonFixture) { f.profile(1, "small") }, CandidatesStale},
	} {
		f := newSeasonFixture(t)
		token := f.press(1).Eligible[0].Token
		f.waits(1)
		tc.change(f)
		got := f.read(1)
		if got.State != tc.want || (got.Eligible[0].Token != "") != (tc.want == CandidatesReady) {
			t.Errorf("%s: %+v", name, got)
		}
		if _, err := f.svc.Pick(t.Context(), f.manager, seasonEp(1), token); (err == nil) != (tc.want == CandidatesReady) {
			t.Errorf("%s: pick %v", name, err)
		}
	}
}

// Two nodes that search at once send one search.
func TestSeasonConcurrentPresses(t *testing.T) {
	f := newSeasonFixture(t)
	other := f.node()
	done := make(chan error, 6)
	for i := range cap(done) {
		svc := f.svc
		if i%2 == 1 {
			svc = other.svc
		}
		go func() {
			_, err := svc.SearchSeason(t.Context(), f.manager, seasonEp(1+i%3))
			done <- err
		}()
	}
	for range cap(done) {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if n := f.searched.Load() + other.searched.Load(); n != 1 {
		t.Errorf("%d searches", n)
	}
}

// The season's row goes once nobody keeps an episode of it, an episode's with
// its keep.
func TestSeasonPrune(t *testing.T) {
	f := newSeasonFixture(t)
	f.press(1)
	rows := func() (seasons, episodes int) {
		check(t, f.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM keep_season_searches),(SELECT COUNT(*) FROM keep_season_candidates)`).Scan(&seasons, &episodes))
		return seasons, episodes
	}
	f.clock.db = f.clock.db.Add(candidateWindow + time.Second)
	pruneAll(t, f.s)
	if a, b := rows(); a != 1 || b != 3 {
		t.Fatalf("a kept season: %d, %d", a, b)
	}
	must(f.db.ExecContext(t.Context(), `DELETE FROM keep_titles`))
	if a, b := rows(); a != 1 || b != 0 {
		t.Fatalf("after the keeps: %d, %d", a, b)
	}
	pruneAll(t, f.s)
	if a, b := rows(); a != 0 || b != 0 {
		t.Errorf("pruned: %d, %d", a, b)
	}
}

// Before the step both calls say that Keep is upgrading and search nothing,
// and a pick from a title's own list works. A restored backup has the lists,
// and a season pick with its mark.
func TestSeasonUpgradeAndRestore(t *testing.T) {
	ctx := t.Context()
	db := must(openOlder(ctx, seasonStep-1))
	defer db.Close()
	must(db.ExecContext(ctx, pinsTable))
	f := &seasonFixture{T: t, db: db, clock: &testClock{t: testEpoch, db: testEpoch}, manager: actor(2, "sources.manage"), kept: map[int]Keep{}, titles: map[core.RatingKey]*core.Title{}}
	f.s = f.clock.store(db)
	f.service(f.s)
	f.review = f.packAndSingles
	for n := 1; n <= 2; n++ {
		f.titles[seasonEp(n)] = &core.Title{Key: seasonEp(n), Type: core.TypeEpisode, Season: 1, Episode: n, Released: testEpoch.AddDate(-1, 0, 0)}
		f.keep(n)
	}
	f.svc.Review = func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{singleRow(12, 2)}}, nil
	}
	if _, err := f.svc.SeasonCandidates(ctx, f.manager, seasonEp(1)); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	if _, err := f.svc.SearchSeason(ctx, f.manager, seasonEp(1)); !errors.Is(err, ErrPending) || f.searched.Load() != 0 {
		t.Fatal(err)
	}
	f.waits(1)
	f.waits(2)
	must(f.svc.Pick(ctx, f.manager, seasonEp(2), must(f.svc.SearchCandidates(ctx, f.manager, seasonEp(2))).Eligible[0].Token))
	if store.DialectOf(db) == store.Postgres {
		db.SetMaxIdleConns(0)
		db.SetMaxIdleConns(2)
	}
	check(t, store.Migrate(ctx, db))
	stored := f.press(1)
	if stored.State != CandidatesReady {
		t.Fatalf("after the step %+v", stored)
	}
	var dump bytes.Buffer
	check(t, store.ExportLogical(ctx, db, &dump))
	dst := store.OpenTest(t)
	must(dst.ExecContext(ctx, pinsTable))
	check(t, store.ImportLogical(ctx, dst, &dump))
	f.s = f.clock.store(dst)
	f.service(f.s)
	if got := f.press(1); !reflect.DeepEqual(got, stored) || f.searched.Load() != 1 {
		t.Fatalf("restored %+v\nwant %+v, %d searches", got, stored, f.searched.Load())
	}
	must(f.svc.Pick(ctx, f.manager, seasonEp(1), stored.Eligible[0].Token))
	dump.Reset()
	check(t, store.ExportLogical(ctx, dst, &dump))
	again := store.OpenTest(t)
	must(again.ExecContext(ctx, pinsTable))
	check(t, store.ImportLogical(ctx, again, &dump))
	jobs := must(f.clock.store(again).Jobs(ctx, f.kept[1].ID))
	if p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease); !ok || !p.Season {
		t.Errorf("restored pick %+v", p)
	}
}

// NZBs stand in a season's list beside its torrents: with whether they are stored,
// and with a token. The season's own turn passes them by.
func TestSeasonNZBs(t *testing.T) {
	nzb := func(r core.Release) core.Release {
		r.Protocol, r.InfoHash, r.IndexerID = core.ProtocolUsenet, "", "news"
		return r
	}
	f := newSeasonFixture(t)
	f.review = func(e []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		for _, e := range e {
			n := e.Title.Episode
			out = append(out, core.KeepSeasonReview{KeepReview: core.KeepReview{Eligible: []core.Release{
				nzb(packRow(20, n, "Harbour.S01.1080p.WEB.H264-NZB")), singleRow(10+n, n), nzb(singleRow(30+n, n))}}})
		}
		return out, nil
	}
	pack := packRow(20, 1, "").Target.PackID
	asked := 0
	f.svc.SavedNZBs = func(_ context.Context, rows []core.Release) ([]bool, error) {
		out := make([]bool, len(rows))
		for i, r := range rows {
			asked++
			if r.Protocol != core.ProtocolUsenet {
				t.Errorf("asked for %s", r.ID)
			}
			out[i] = r.ID == pack
		}
		return out, nil
	}
	known := false
	f.svc.NZBsKnown = func(context.Context) (bool, error) { return known, nil }
	f.waits(2)
	list := f.press(2)
	if len(list.Eligible) != 3 || asked != 4 { // the pack once, and a single for each episode
		t.Fatalf("%+v, asked for %d", list.Eligible, asked)
	}
	for i, want := range []Candidate{{Protocol: UsenetProtocol, Held: HeldYes}, {Held: HeldNone}, {Protocol: UsenetProtocol, Held: HeldNone}} {
		if c := list.Eligible[i]; c.Protocol != want.Protocol || c.Held != want.Held || c.Token == "" || c.Current {
			t.Errorf("row %d: %+v", i, c)
		}
	}
	if _, err := f.svc.Pick(t.Context(), f.manager, seasonEp(2), list.Eligible[0].Token); !errors.Is(err, ErrOlderServer) {
		t.Errorf("beside an older server: %v", err)
	}
	known = true
	must(f.svc.Pick(t.Context(), f.manager, seasonEp(2), list.Eligible[0].Token))
	jobs := must(f.s.Jobs(t.Context(), f.kept[2].ID))
	want := nzb(packRow(20, 2, "Harbour.S01.1080p.WEB.H264-NZB"))
	p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease)
	if key, _ := TargetKey(p.Target); !ok || !p.Season || p.Protocol != UsenetProtocol || p.Content != "" || p.Release != want.ID || p.Source != "news" || key != TargetKeyOf(want.Target) {
		t.Errorf("pick %+v", p)
	}
}

// What a season's search finds of NZBs is stored as Keep can ask for it later, without what
// gives access to the indexer. One that it could not ask for later has nothing of that.
func TestSeasonNZBsForLater(t *testing.T) {
	f := newSeasonFixture(t)
	f.review = func(e []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		for _, e := range e {
			rows := []core.Release{packRow(20, e.Title.Episode, "Harbour.S01.1080p.WEB.H264-NZB"), packRow(21, e.Title.Episode, "Harbour.S01.720p.WEB.H264-NZB"), singleRow(10, e.Title.Episode)}
			for i := range rows[:2] {
				r := &rows[i]
				r.Protocol, r.InfoHash, r.IndexerID, r.GUID, r.NZBURL = core.ProtocolUsenet, "", "news", fmt.Sprint("guid", i), "https://news.invalid/get?apikey=secret"
				r.Info.Languages = []string{"ja"}
			}
			out = append(out, core.KeepSeasonReview{KeepReview: core.KeepReview{Eligible: rows}})
		}
		return out, nil
	}
	f.svc.Later = func(r core.Release) (core.Release, bool) {
		r.NZBURL = strings.TrimSuffix(r.NZBURL, "?apikey=secret")
		return r, r.GUID == "guid0"
	}
	f.waits(2)
	f.press(1)
	var raw string
	check(t, f.db.QueryRowContext(t.Context(), `SELECT releases FROM keep_season_searches`).Scan(&raw))
	var found seasonReleases
	check(t, json.Unmarshal([]byte(raw), &found))
	if len(found.Releases) != 3 || strings.Contains(raw, "secret") {
		t.Fatalf("stored %s", raw)
	}
	for i, want := range []seasonRelease{{GUID: "guid0", Link: "https://news.invalid/get", Audio: "ja"}, {}, {}} {
		if r := found.Releases[i]; r.GUID != want.GUID || r.Link != want.Link || r.Audio != want.Audio {
			t.Errorf("row %d: %+v", i, r)
		}
	}
}

func TestSeasonTurnPassesNZBsBy(t *testing.T) {
	w := newTurnWorld(t, 4)
	nzb := packRow(20, 1, "Harbour.S01.1080p.WEB.H264-NZB")
	w.offers = func(_, n int) core.KeepReview {
		first, last := packRow(20, n, nzb.Name), singleRow(30+n, n)
		for _, r := range []*core.Release{&first, &last} {
			r.Protocol, r.InfoHash, r.IndexerID, r.Private = core.ProtocolUsenet, "", "news", true
		}
		return core.KeepReview{Eligible: []core.Release{first, singleRow(10+n, n), last}, Steps: []int{2, 2, 2}}
	}
	w.svc.SavedNZBs = func(_ context.Context, rows []core.Release) ([]bool, error) {
		return slices.Repeat([]bool{true}, len(rows)), nil
	}
	w.search(1)
	_, f := w.look(1)
	if len(f.missing) != 4 {
		t.Fatalf("%d missing", len(f.missing))
	}
	for _, e := range f.missing {
		if len(e.offers) != 1 || e.offers[0].pick.Content != hash(10+e.number) || e.offers[0].pick.Protocol != "" || e.offers[0].onAccount || e.offers[0].pick.Private {
			t.Errorf("episode %d: %+v", e.number, e.offers)
		}
	}
}

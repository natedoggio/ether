package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What a person presses on an episode is for the versions that it is kept in, whichever
// those are. The first row has a profile and a list of its own also while it stands for no
// version, and neither says anything then.
func TestPressesOnVersions(t *testing.T) {
	const n = 1
	for _, arranged := range []struct {
		name     string
		versions []Version
		rows     []string // that stand, the first one first
		profiles []string
	}{
		{"the first only", nil, []string{AutoSlot}, []string{"tv"}},
		{"both", []Version{{AutoSlot, "tv"}, {"uhd", "4K"}}, []string{AutoSlot, "uhd"}, []string{"tv", "4K"}},
		{"a further one only", []Version{{"uhd", "4K"}}, []string{"uhd"}, []string{"4K"}},
	} {
		world := func(t *testing.T) (f *seasonFixture, ranked, reviewed *[]string) {
			f = newSeasonFixture(t)
			if arranged.versions != nil {
				keptIn(t, f.s, seasonEp(n), arranged.versions)
			}
			must(f.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',outcome='no-release' WHERE status<>'cancelled'`))
			ranked, reviewed = &[]string{}, &[]string{}
			answer := f.review
			f.review = func(episodes []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
				*ranked = nil
				for _, e := range episodes {
					if e.Title.Key == seasonEp(n) {
						*ranked = append(*ranked, e.Profile)
					}
				}
				return answer(episodes)
			}
			f.svc.Review = func(_ context.Context, _ *core.Title, as core.KeepAsker) (core.KeepReview, error) {
				*reviewed = append(*reviewed, as.Profile)
				return core.KeepReview{Eligible: []core.Release{singleRow(1, n)}}, nil
			}
			// The profile that a first row without a version still names is gone.
			f.svc.KnownProfile = func(p string) bool { return slices.Contains(arranged.profiles, p) }
			return f, ranked, reviewed
		}
		// jobs says whose jobs are at work since a press, and which are picks.
		jobs := func(f *seasonFixture, after int64) string {
			var out []string
			for _, slot := range []string{AutoSlot, "uhd"} {
				k, err := f.s.Find(f.Context(), seasonEp(n), ScopeTitle, slot)
				if errors.Is(err, ErrNotFound) {
					continue
				}
				check(f.T, err)
				for _, j := range must(f.s.Jobs(f.Context(), k.ID)) {
					if j.ID > after && j.Status == JobQueued {
						out = append(out, strings.TrimSpace(slot+" "+j.Reason))
					}
				}
			}
			return strings.Join(out, ", ")
		}
		last := func(f *seasonFixture) (id int64) {
			check(f.T, f.db.QueryRowContext(f.Context(), `SELECT MAX(id) FROM keep_jobs`).Scan(&id))
			return id
		}
		lead := arranged.rows[0]
		for _, press := range []struct {
			name string
			do   func(t *testing.T, f *seasonFixture, ranked, reviewed *[]string)
		}{
			{"Keep", func(t *testing.T, f *seasonFixture, _, _ *[]string) {
				k := must(f.svc.Keep(t.Context(), Principal{Owner: true, ID: 7}, seasonEp(n)))
				if k.ID != f.kept[n].ID || k.Profile != arranged.profiles[0] {
					t.Errorf("keep %d with %s", k.ID, k.Profile)
				}
			}},
			{"Search", func(t *testing.T, f *seasonFixture, _, _ *[]string) {
				before := last(f)
				must(f.svc.Act(t.Context(), f.manager, seasonEp(n), ActionSearch))
				if got := jobs(f, before); got != strings.Join(arranged.rows, ", ") {
					t.Errorf("jobs of %s", got)
				}
			}},
			{"the season's list before a search", func(t *testing.T, f *seasonFixture, _, _ *[]string) {
				if got := f.read(n); got.State != CandidatesNone || len(got.Eligible) != 0 {
					t.Errorf("%+v", got)
				}
			}},
			{"season search", func(t *testing.T, f *seasonFixture, ranked, _ *[]string) {
				got := f.press(n)
				if !slices.Equal(*ranked, arranged.profiles) || got.State != CandidatesReady || got.Profile != arranged.profiles[0] || len(got.Eligible) == 0 {
					t.Errorf("ranked for %v: %+v", *ranked, got)
				}
				if again := f.read(n); again.Profile != got.Profile || len(again.Eligible) != len(got.Eligible) {
					t.Errorf("read again: %+v", again)
				}
				if f.press(n); f.searched.Load() != 1 {
					t.Error("a second press searched again")
				}
				// A version that was not part of it has not been searched for.
				keptIn(t, f.s, seasonEp(n), append([]Version{{AutoSlot, "tv"}, {"uhd", "4K"}}, Version{"small", arranged.profiles[0]}))
				if f.press(n); f.searched.Load() != 2 || len(*ranked) != 3 {
					t.Errorf("%d searches with another version, the last for %v", f.searched.Load(), *ranked)
				}
			}},
			{"pick of the season's list", func(t *testing.T, f *seasonFixture, _, _ *[]string) {
				token := f.press(n).Eligible[0].Token
				before := last(f)
				must(f.svc.Pick(t.Context(), f.manager, seasonEp(n), token))
				if got := jobs(f, before); got != lead+" "+ReasonPicked {
					t.Errorf("jobs of %s", got)
				}
			}},
			{"candidates, pick, clear pick", func(t *testing.T, f *seasonFixture, _, reviewed *[]string) {
				ctx := t.Context()
				found := must(f.svc.SearchCandidates(ctx, f.manager, seasonEp(n)))
				read := must(f.svc.Candidates(ctx, f.manager, seasonEp(n)))
				if !slices.Equal(*reviewed, arranged.profiles[:1]) || found.Profile != arranged.profiles[0] || read.State != CandidatesReady || len(read.Eligible) != 1 {
					t.Fatalf("reviewed for %v: %+v", *reviewed, read)
				}
				before := last(f)
				must(f.svc.Pick(ctx, f.manager, seasonEp(n), read.Eligible[0].Token))
				if got := jobs(f, before); got != lead+" "+ReasonPicked {
					t.Fatalf("jobs of %s", got)
				}
				must(f.db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting' WHERE status='queued'`))
				if arranged.name == "a further one only" { // it keeps its pick beside a first one
					keptIn(t, f.s, seasonEp(n), []Version{{AutoSlot, "tv"}, {"uhd", "4K"}})
					must(f.db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting' WHERE status='queued'`))
				}
				before = last(f)
				check(t, f.svc.ClearPick(ctx, f.manager, seasonEp(n)))
				if got := jobs(f, before); got != lead {
					t.Errorf("after it, jobs of %s", got)
				}
				if err := f.svc.ClearPick(ctx, f.manager, seasonEp(n)); !errors.Is(err, ErrNoPick) && !errors.Is(err, ErrBusy) {
					t.Errorf("cleared twice: %v", err)
				}
			}},
			// The key is another episode's than the one the versions were kept for. The first
			// row says nothing of that while it stands for none.
			{"renumbered", func(t *testing.T, f *seasonFixture, _, _ *[]string) {
				ctx := t.Context()
				f.titles[seasonEp(n)].IDs.TMDB, f.svc.StoredTitle = 99, f.svc.CatalogTitle
				must(f.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:10' WHERE title_key=? AND keep_id IN (SELECT id FROM keep_titles WHERE has_version=1)`, int64(seasonEp(n))))
				before := last(f)
				for name, press := range map[string]func() error{
					"Keep":          func() error { _, err := f.svc.Keep(ctx, Principal{Owner: true, ID: 7}, seasonEp(n)); return err },
					"Search":        func() error { _, err := f.svc.Act(ctx, f.manager, seasonEp(n), ActionSearch); return err },
					"season search": func() error { _, err := f.svc.SearchSeason(ctx, f.manager, seasonEp(n)); return err },
					"candidates":    func() error { _, err := f.svc.SearchCandidates(ctx, f.manager, seasonEp(n)); return err },
				} {
					if err := press(); !errors.Is(err, ErrRenumbered) {
						t.Errorf("%s: %v", name, err)
					}
				}
				if got := jobs(f, before); got != "" {
					t.Errorf("jobs of %s", got)
				}
				// An hour after that was seen a search gives them all up to the episode there now.
				must(f.db.ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=? WHERE story='tmdb:10'`, -ms(testEpoch.Add(-SecondLook))))
				must(f.svc.Act(ctx, f.manager, seasonEp(n), ActionSearch))
				if got := jobs(f, before); got != strings.Join(arranged.rows, ", ") {
					t.Errorf("after the hour, jobs of %s", got)
				}
				if was, told := f.count(`SELECT COUNT(*) FROM keep_bindings WHERE story='tmdb:10'`), f.count(`SELECT COUNT(*) FROM keep_history WHERE event='`+EventRenumbered+`'`); was != 0 || told != 1 {
					t.Errorf("%d versions are for the episode before, told %d times", was, told)
				}
				must(f.svc.Keep(ctx, Principal{Owner: true, ID: 7}, seasonEp(n)))
			}},
			{"no profile is there any more", func(t *testing.T, f *seasonFixture, _, _ *[]string) {
				f.svc.KnownProfile = func(string) bool { return false }
				if _, err := f.svc.SearchSeason(t.Context(), f.manager, seasonEp(n)); !errors.Is(err, ErrProfileGone) {
					t.Errorf("season search: %v", err)
				}
				if _, err := f.svc.SearchCandidates(t.Context(), f.manager, seasonEp(n)); !errors.Is(err, ErrProfileGone) {
					t.Errorf("candidates: %v", err)
				}
			}},
		} {
			t.Run(fmt.Sprint(arranged.name, "/", press.name), func(t *testing.T) {
				f, ranked, reviewed := world(t)
				press.do(t, f, ranked, reviewed)
			})
		}
	}
}

// A press that names a version is for that one alone, beside whatever was pressed for another.
// A title that is not kept in it refuses all of them, and one that has a single version takes
// its name as well as none.
func TestPressesOnOneVersion(t *testing.T) {
	key := seasonEp(1)
	f := newSeasonFixture(t)
	ctx := t.Context()
	keptIn(t, f.s, key, []Version{{AutoSlot, "tv"}, {"uhd", "4K"}})
	var reviewed []string
	f.svc.Review = func(_ context.Context, _ *core.Title, as core.KeepAsker) (core.KeepReview, error) {
		reviewed = append(reviewed, as.Profile)
		return core.KeepReview{Eligible: []core.Release{singleRow(1, 1)}}, nil
	}
	rest := func() {
		must(f.db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting',outcome='no-release' WHERE status='queued'`))
	}
	picks := func() string {
		var out []string
		for _, slot := range []string{AutoSlot, "uhd"} {
			_, picked, err := f.s.latestPick(ctx, versionRow(t, f.s, key, slot).ID, key)
			if check(t, err); picked {
				out = append(out, slot)
			}
		}
		return strings.Join(out, " ")
	}
	rest()
	first, second := f.svc.OfVersion(AutoSlot), f.svc.OfVersion("uhd")
	if got := must(second.SearchCandidates(ctx, f.manager, key)); got.Profile != "4K" || len(got.Eligible) != 1 || !slices.Equal(reviewed, []string{"4K"}) {
		t.Fatalf("candidates of the second: %+v, asked for %v", got, reviewed)
	}
	for _, svc := range []Service{first, f.svc} {
		if got := must(svc.Candidates(ctx, f.manager, key)); got.State != CandidatesNone {
			t.Errorf("candidates of the first: %+v", got)
		}
	}
	token := must(second.Candidates(ctx, f.manager, key)).Eligible[0].Token
	if _, err := first.Pick(ctx, f.manager, key, token); !errors.Is(err, ErrChoiceStale) {
		t.Errorf("the second's choice for the first: %v", err)
	}
	must(second.Pick(ctx, f.manager, key, token))
	rest()
	got := must(second.SearchSeason(ctx, f.manager, key))
	if own := must(first.SeasonCandidates(ctx, f.manager, key)); got.Profile != "4K" || own.Profile != "tv" || f.searched.Load() != 1 {
		t.Errorf("the season's lists are of %q and %q, after %d searches", got.Profile, own.Profile, f.searched.Load())
	}
	must(first.Pick(ctx, f.manager, key, must(first.SeasonCandidates(ctx, f.manager, key)).Eligible[0].Token))
	rest()
	if got := picks(); got != "auto uhd" {
		t.Errorf("picked for %q", got)
	}
	if _, err := second.Act(ctx, f.manager, key, ActionSearch); !errors.Is(err, ErrPicked) {
		t.Errorf("a search beside its pick: %v", err)
	}
	check(t, second.ClearPick(ctx, f.manager, key))
	rest()
	if got := picks(); got != "auto" {
		t.Errorf("then picked for %q", got)
	}
	if err := second.ClearPick(ctx, f.manager, key); !errors.Is(err, ErrNoPick) {
		t.Errorf("it has none any more: %v", err)
	}
	last := must(f.s.readIDs(ctx, `SELECT MAX(id) FROM keep_jobs`))[0]
	must(second.Act(ctx, f.manager, key, ActionRetry))
	if got := began(t, f.s, key, last); got != "uhd retry" {
		t.Errorf("a retry began %q", got)
	}

	all := map[string]func(Service, core.RatingKey) error{
		"search": func(s Service, key core.RatingKey) error {
			_, err := s.Act(ctx, f.manager, key, ActionSearch)
			return err
		},
		"retry": func(s Service, key core.RatingKey) error {
			_, err := s.Act(ctx, f.manager, key, ActionRetry)
			return err
		},
		"candidates": func(s Service, key core.RatingKey) error { _, err := s.Candidates(ctx, f.manager, key); return err },
		"search candidates": func(s Service, key core.RatingKey) error {
			_, err := s.SearchCandidates(ctx, f.manager, key)
			return err
		},
		"season candidates": func(s Service, key core.RatingKey) error {
			_, err := s.SeasonCandidates(ctx, f.manager, key)
			return err
		},
		"season search": func(s Service, key core.RatingKey) error { _, err := s.SearchSeason(ctx, f.manager, key); return err },
		"pick":          func(s Service, key core.RatingKey) error { _, err := s.Pick(ctx, f.manager, key, "t"); return err },
		"clear pick":    func(s Service, key core.RatingKey) error { return s.ClearPick(ctx, f.manager, key) },
	}
	searched, asked := f.searched.Load(), len(reviewed)
	for name, press := range all {
		if err := press(f.svc.OfVersion("small"), key); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s for a version it is not kept in: %v", name, err)
		}
		if err := press(f.svc.OfVersion("uhd"), seasonEp(2)); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s for the second version of a title with one: %v", name, err)
		}
	}
	if f.searched.Load() != searched || len(reviewed) != asked {
		t.Error("something was searched for")
	}
	for name, press := range all {
		if one, other := press(f.svc, seasonEp(2)), press(f.svc.OfVersion(AutoSlot), seasonEp(3)); !errors.Is(other, one) {
			t.Errorf("%s for the title: %v, for its version: %v", name, one, other)
		}
	}
}

// storyTitle is an episode that is kept in versions and said to be for story.
func storyTitle(t *testing.T, story Story, versions []Version) *tellWorld {
	w := newTellWorld(t)
	must(w.s.add(t.Context(), Keep{TitleKey: ep(1), Profile: "HD", Versions: versions, story: story}, owner, "press"))
	return w
}

// storyOnly has one row alone know it, as an older server can leave it.
func storyOnly(t *testing.T, version string, versions []Version) *tellWorld {
	w := storyTitle(t, Story{}, versions)
	w.exec(`UPDATE keep_bindings SET story='tmdb:10' WHERE keep_id=?`, versionRow(t, w.s, ep(1), version).ID)
	return w
}

// storyTie gives a version a copy of story, in torrent n.
func storyTie(t *testing.T, w *tellWorld, version string, n int, story Story) {
	t.Helper()
	ctx, k := t.Context(), versionRow(t, w.s, ep(1), version)
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("rel", n), Protocol: core.ProtocolTorrent, ContentKey: hashOf(n)}))
	check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: ep(1), Revision: must(w.s.Bindings(ctx, k.ID))[0].Revision, HoldID: h.ID, FilePath: "e", BoundBy: BoundByMatch, Story: story}))
}

// storiesOf are the stories that the rows say.
func storiesOf(t *testing.T, w *tellWorld) string {
	var out []string
	check(t, w.s.each(t.Context(), `SELECT k.slot,b.story FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id WHERE b.title_key=?`+rowOrder, func(r *sql.Rows) error {
		var slot, story string
		err := r.Scan(&slot, &story)
		out = append(out, slot+" "+story)
		return err
	}, int64(ep(1))))
	return strings.Join(out, ", ")
}

// All rows of a title say whom it is for, whoever wrote it and by which of them, so the
// first one can be asked. But a copy says what its row is of.
func TestRowsHaveOneStory(t *testing.T) {
	first, uhd, both := []Version{{AutoSlot, "HD"}}, []Version{{"uhd", "4K"}}, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}
	ten := tale(10, 2, 1)
	kept, only, tie, say := storyTitle, storyOnly, storyTie, storiesOf
	const all = "auto tmdb:10, uhd tmdb:10"
	for _, tc := range []struct {
		name string
		do   func(*testing.T) *tellWorld
		want string
	}{
		{"kept in several versions", func(t *testing.T) *tellWorld { return kept(t, ten, both) }, all},
		{"kept in a further one only", func(t *testing.T) *tellWorld { return kept(t, ten, uhd) }, all},
		{"a copy for the first", func(t *testing.T) *tellWorld { w := kept(t, Story{}, both); tie(t, w, AutoSlot, 1, ten); return w }, all},
		{"a copy for a further one", func(t *testing.T) *tellWorld { w := kept(t, Story{}, both); tie(t, w, "uhd", 1, ten); return w }, all},
		{"a copy for a further one only", func(t *testing.T) *tellWorld { w := kept(t, Story{}, uhd); tie(t, w, "uhd", 1, ten); return w }, all},
		{"the one that knows is taken away", func(t *testing.T) *tellWorld { w := only(t, "uhd", both); keptIn(t, w.s, ep(1), first); return w }, "auto tmdb:10"},
		{"another in its place", func(t *testing.T) *tellWorld {
			w := only(t, "uhd", both)
			keptIn(t, w.s, ep(1), []Version{{AutoSlot, "HD"}, {"small", "SD"}})
			return w
		}, "auto tmdb:10, small tmdb:10"},
		{"one more", func(t *testing.T) *tellWorld { w := only(t, "uhd", both); keptIn(t, w.s, ep(1), threeOf); return w }, "auto tmdb:10, uhd tmdb:10, small tmdb:10"},
		{"the first comes back", func(t *testing.T) *tellWorld { w := only(t, "uhd", uhd); keptIn(t, w.s, ep(1), both); return w }, all},
		{"the comparison, by another", func(t *testing.T) *tellWorld { w := only(t, "uhd", both); w.season(1, 2, 10); w.check(); return w }, all},
		{"the comparison, by the key", func(t *testing.T) *tellWorld { w := kept(t, Story{}, both); w.season(1, 2, 10); w.check(); return w }, all},
		{"a search anew", func(t *testing.T) *tellWorld {
			w := kept(t, ten, both)
			w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release'`)
			w.half = true
			w.season(1, 2, 99)
			w.twice()
			service, _ := w.service()
			must(service.Act(t.Context(), keeper, ep(1), ActionSearch))
			return w
		}, "auto tmdb:99, uhd tmdb:99"},
		{"a search anew, and one gets a copy while the other has that of the one before", func(t *testing.T) *tellWorld {
			w := kept(t, ten, both)
			tie(t, w, AutoSlot, 1, ten)
			tie(t, w, "uhd", 2, ten)
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			w.half = true
			w.season(1, 2, 99)
			w.twice()
			service, _ := w.service()
			must(service.Act(t.Context(), keeper, ep(1), ActionSearch))
			if got := say(t, w); got != all {
				t.Errorf("before: %s", got)
			}
			tie(t, w, "uhd", 3, tale(99, 2, 1))
			for version, want := range map[string]bool{AutoSlot: true, "uhd": false} {
				if _, marked, err := w.s.About(t.Context(), versionRow(t, w.s, ep(1), version).ID, ep(1)); err != nil || marked != want {
					t.Errorf("%s is marked %v, %v", version, marked, err)
				}
			}
			return w
		}, "auto tmdb:10, uhd tmdb:99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tc.do(t)
			if got := say(t, w); got != tc.want {
				t.Errorf("%s, want %s", got, tc.want)
			}
		})
	}
	// Each round neither knows it, so that whoever is first writes the row of the other.
	for _, settles := range []bool{false, true} {
		t.Run(fmt.Sprintf("a copy for each in the same moment, one by a settlement %t", settles), func(t *testing.T) {
			ctx := t.Context()
			for n := range 8 {
				w := kept(t, Story{}, both)
				var binds []func() error
				for i, version := range []string{AutoSlot, "uhd"} {
					k := versionRow(t, w.s, ep(1), version)
					h := Hold{ReleaseID: "rel", Protocol: core.ProtocolTorrent, ContentKey: hashOf(i + 1)}
					if b := (Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: ep(1), Revision: must(w.s.Bindings(ctx, k.ID))[0].Revision, FilePath: "e", BoundBy: BoundByAdd, Story: ten}); !settles || i == 0 {
						b.HoldID = must(w.s.PutHold(ctx, h)).ID
						binds = append(binds, func() error { return w.s.Bind(ctx, b) })
						continue
					}
					w.exec(`UPDATE keep_jobs SET status='running',owner_node='a',lease_until=? WHERE keep_id=?`, ms(w.clock.db.Add(90*time.Second)), k.ID)
					j := activeJobs(t, w.s, k)[0]
					d := must(w.s.BeginDispatch(ctx, dispatchFor(j, "acct", h.ContentKey)))
					j = must(w.s.Job(ctx, j.ID))
					in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}
					in.Publication.Binding.Story, in.Publication.Binding.FilePath = ten, "e"
					binds = append(binds, func() error {
						out, err := w.s.SettleDispatch(ctx, inline(j), in, park)
						if err == nil && !out.Bound {
							err = fmt.Errorf("settled as %+v", out)
						}
						return err
					})
				}
				start, ended := make(chan struct{}), make(chan error)
				for _, bind := range binds {
					go func() { <-start; ended <- bind() }()
				}
				close(start)
				if err := errors.Join(<-ended, <-ended); err != nil {
					t.Fatalf("round %d: %v", n, err)
				}
				if got := say(t, w); got != all {
					t.Fatalf("round %d: %s, want %s", n, got, all)
				}
			}
		})
	}
	t.Run("several copies at once", func(t *testing.T) {
		w, fills := heldShow(t, 2)
		must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, 2), Profile: "HD"}, owner))
		keptIn(t, w.s, sxe(1, 2), both)
		must(w.db.ExecContext(t.Context(), `UPDATE keep_bindings SET story=''`))
		fills[0].About, fills[0].Binding.Story = Story{}, tale(20, 1, 2)
		if bound := must(w.s.BindHeld(t.Context(), w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)); len(bound) != 1 {
			t.Fatalf("bound %v", bound)
		}
		for _, version := range []string{AutoSlot, "uhd"} {
			if story, _, err := w.s.About(t.Context(), versionRow(t, w.s, sxe(1, 2), version).ID, sxe(1, 2)); err != nil || story.id() != "tmdb:20" {
				t.Errorf("%s is for %q, %v", version, story.id(), err)
			}
		}
	})
}

// A file that was chosen by a number is of the episode that has it, also if one of them
// was counted from the start of the show and the other was not: whoever tells it.
func TestStoryByAnAbsoluteNumber(t *testing.T) {
	both := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}
	ten := tale(10, 2, 1)
	ten.Absolute = 5
	for _, chosen := range []string{"s2e1", "s2e1 abs:5"} {
		at := ten
		if chosen != "s2e1" {
			at.Absolute = 0
		}
		// The copy of auto does not say its episode.
		world := func(t *testing.T, versions []Version) *tellWorld {
			w := storyTitle(t, Story{}, versions)
			storyTie(t, w, AutoSlot, 1, Story{By: core.MetadataTMDB, Season: 2, Episode: 1})
			w.exec(`UPDATE keep_bindings SET story_number=? WHERE hold_id IS NOT NULL`, chosen)
			w.shows[core.ShowKey(1)] = map[core.RatingKey]Story{ep(1): at}
			return w
		}
		for _, tc := range []struct {
			name     string
			versions []Version
			do       func(*testing.T, *tellWorld)
			want     string
		}{
			{"the comparison, one version", nil, func(_ *testing.T, w *tellWorld) { w.check() }, "auto tmdb:10"},
			{"the comparison", both, func(_ *testing.T, w *tellWorld) { w.check() }, "auto tmdb:10, uhd tmdb:10"},
			{"a copy for the other one", both, func(t *testing.T, w *tellWorld) { storyTie(t, w, "uhd", 2, at) }, "auto tmdb:10, uhd tmdb:10"},
			{"another set of versions", both, func(t *testing.T, w *tellWorld) {
				w.exec(`UPDATE keep_bindings SET story=?,story_number=?,hold_id=(SELECT MIN(id) FROM keep_holds) WHERE hold_id IS NULL`, at.id(), at.number())
				keptIn(t, w.s, ep(1), threeOf)
			}, "auto tmdb:10, uhd tmdb:10, small tmdb:10"},
		} {
			t.Run(chosen+"/"+tc.name, func(t *testing.T) {
				w := world(t, tc.versions)
				tc.do(t, w)
				if got := storiesOf(t, w); got != tc.want {
					t.Errorf("%s, want %s", got, tc.want)
				}
				// Nothing is left for the next one, which would say so to all nodes each time.
				var heard []string
				defer w.s.OnEvidence(func(_ context.Context, keys []string) { heard = append(heard, keys...) })()
				if w.check(); len(heard) > 0 {
					t.Errorf("the next comparison writes %v", heard)
				}
			})
		}
	}
}

// A copy that does not say its episode was there before its title was given up to another
// one, so it is not that one's, though it was chosen by the number which that one has now.
func TestStoryOfACopyFromBefore(t *testing.T) {
	both := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}
	for _, before := range []string{"", "s1e5"} { // the number of the first row
		for _, press := range []string{"Search", "Pick"} {
			t.Run(press+" "+before, func(t *testing.T) {
				w := storyTitle(t, tale(10, 2, 1), both)
				ctx := t.Context()
				if before != "" {
					storyTie(t, w, AutoSlot, 1, tale(10, 1, 5))
				}
				storyTie(t, w, "uhd", 2, tale(10, 2, 1))
				w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release'`)
				w.half = true
				w.season(1, 2, 99)
				w.twice()
				uhd := versionRow(t, w.s, ep(1), "uhd").ID
				w.exec(`UPDATE keep_bindings SET story='' WHERE keep_id=?`, uhd)
				service, _ := w.service()
				if press == "Search" {
					must(service.Act(ctx, keeper, ep(1), ActionSearch))
				} else {
					check(t, storyPick(t, w, service))
				}
				said := func(name string) {
					t.Helper()
					if story, _, err := w.s.About(ctx, uhd, ep(1)); err != nil || story.id() != "tmdb:10" || story.number() != "s2e1" {
						t.Errorf("%s: the copy from before is for %+v, %v", name, story, err)
					}
				}
				said("the press")
				w.check()
				said("a comparison")
				w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
				storyTie(t, w, AutoSlot, 3, tale(99, 2, 1))
				said("a copy of the new one")
				keptIn(t, w.s, ep(1), threeOf)
				said("one more version")
				w.twice()
				said("the last comparison")
				if got := storiesOf(t, w); got != "auto tmdb:99, uhd tmdb:10, small tmdb:99" {
					t.Error(got)
				}
			})
		}
	}
}

// storyPick picks for the first version from a list that was made for the episode 99.
func storyPick(t *testing.T, w *tellWorld, service Service) error {
	k := versionRow(t, w.s, ep(1), AutoSlot)
	w.exec(`INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates,choices) SELECT ?,?,?,revision,?,?,?,? FROM keep_bindings WHERE keep_id=?`,
		k.ID, int64(ep(1)), k.Revision, k.Profile, ms(w.clock.db), `{"episode":"tmdb:99","eligible":[{"name":"Signal"}],"ruledOut":[]}`,
		`[{"token":"t","row":0,"choice":{"v":1,"source":"s","release":"r","content":"`+hashA+`"}}]`, k.ID)
	_, err := service.Pick(t.Context(), keeper, ep(1), "t")
	return err
}

// A press asks the title and not its first row, whose copy may not say its episode while
// another version knows it.
func TestPressAsksTheTitle(t *testing.T) {
	both := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}
	world := func(t *testing.T, number string) (*tellWorld, Service) {
		w := storyTitle(t, tale(10, 2, 1), both)
		storyTie(t, w, AutoSlot, 1, tale(10, 2, 1))
		w.exec(`UPDATE keep_bindings SET story='',story_number=? WHERE hold_id IS NOT NULL`, number)
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release'`)
		w.half = true
		w.season(1, 2, 99)
		service, _ := w.service()
		return w, service
	}
	presses := map[string]func(*testing.T, *tellWorld, Service) error{
		"Keep": func(t *testing.T, _ *tellWorld, s Service) error {
			_, err := s.Keep(t.Context(), Principal{Owner: true, ID: 7}, ep(1))
			return err
		},
		"Search": func(t *testing.T, _ *tellWorld, s Service) error {
			_, err := s.Act(t.Context(), keeper, ep(1), ActionSearch)
			return err
		},
		"Pick": storyPick,
	}
	for _, number := range []string{"s1e5", "s2e1"} {
		for name, press := range presses {
			t.Run(name+" "+number, func(t *testing.T) {
				w, service := world(t, number)
				if err := press(t, w, service); !errors.Is(err, ErrRenumbered) {
					t.Errorf("at once: %v", err)
				}
				w.exec(`DELETE FROM keep_candidates`)
				w.twice()
				if name == "Keep" {
					if err := press(t, w, service); !errors.Is(err, ErrRenumbered) {
						t.Errorf("marked: %v", err)
					}
					return
				}
				check(t, press(t, w, service))
				if got := storiesOf(t, w); got != "auto tmdb:10, uhd tmdb:99" {
					t.Error(got)
				}
				var said, was int
				check(t, w.db.QueryRow(`SELECT (SELECT COUNT(*) FROM keep_history WHERE event='`+EventRenumbered+`' AND result='searched-anew'),(SELECT COUNT(*) FROM keep_bindings WHERE story_number='`+number+`')`).Scan(&said, &was))
				if said != 1 || was != 1 {
					t.Errorf("told %d times, %d copies with their number", said, was)
				}
				if _, marked, err := w.s.About(t.Context(), versionRow(t, w.s, ep(1), AutoSlot).ID, ep(1)); err != nil || !marked {
					t.Errorf("the copy of the episode before is not marked, %v", err)
				}
				keptIn(t, w.s, ep(1), threeOf)
				if got := storiesOf(t, w); got != "auto tmdb:10, uhd tmdb:99, small tmdb:99" {
					t.Errorf("one more version: %s", got)
				}
			})
		}
	}
	// The second version has its copy of the new one: a Search is for a better one of it.
	w, service := world(t, "s2e1")
	w.twice()
	check(t, presses["Search"](t, w, service))
	w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
	second := versionRow(t, w.s, ep(1), "uhd")
	h := must(w.s.PutHold(t.Context(), Hold{ReleaseID: "rel2", Protocol: core.ProtocolTorrent, ContentKey: hashOf(2), VaultKey: w.descriptor(2, 102)}))
	check(t, w.s.PutRoute(t.Context(), Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "item2", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	w.bind(second, h, true)
	if got := storiesOf(t, w); got != "auto tmdb:10, uhd tmdb:99" {
		t.Error(got)
	}
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.configured()} })
	check(t, presses["Search"](t, w, service))
	var ofFirst, ofSecond int
	check(t, w.db.QueryRow(`SELECT COUNT(CASE WHEN keep_id<>? AND kind='retry' THEN 1 END),COUNT(CASE WHEN keep_id=? AND kind='upgrade' THEN 1 END) FROM keep_jobs WHERE status='queued'`, second.ID, second.ID).Scan(&ofFirst, &ofSecond))
	if ofFirst != 1 || ofSecond != 1 {
		t.Errorf("%d searches for the first version, %d for the second", ofFirst, ofSecond)
	}
}

// The first version has the copy of the episode before and is marked, the second has that
// of the one now. The title is for this one, whatever becomes of the first.
func TestStoryBesideAMarkedVersion(t *testing.T) {
	both := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}
	for _, tc := range []struct {
		name string
		do   func(*testing.T, *tellWorld)
		want string
	}{
		{"the first is switched off", func(t *testing.T, w *tellWorld) { keptIn(t, w.s, ep(1), []Version{{"uhd", "4K"}}) }, "auto tmdb:99, uhd tmdb:99"},
		{"one more", func(t *testing.T, w *tellWorld) { keptIn(t, w.s, ep(1), threeOf) }, "auto tmdb:10, uhd tmdb:99, small tmdb:99"},
		{"one more in its place", func(t *testing.T, w *tellWorld) {
			keptIn(t, w.s, ep(1), []Version{{"uhd", "4K"}, {"small", "SD"}})
		}, "auto tmdb:99, uhd tmdb:99, small tmdb:99"},
		{"one more, by a show", func(t *testing.T, w *tellWorld) {
			first := versionRow(t, w.s, ep(1), AutoSlot).ID
			check(t, w.s.tx(t.Context(), func(tx *sql.Tx) error {
				_, err := w.s.WithTx(tx).setVersions(t.Context(), []int64{first}, threeOf)
				return err
			}))
		}, "auto tmdb:10, uhd tmdb:99, small tmdb:99"},
		{"its copy is let go", func(t *testing.T, w *tellWorld) {
			k := versionRow(t, w.s, ep(1), AutoSlot)
			check(t, w.s.Unbind(t.Context(), Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: ep(1), Revision: must(w.s.Bindings(t.Context(), k.ID))[0].Revision}))
		}, "auto tmdb:99, uhd tmdb:99"},
		{"it does not know any more, and the comparison looks", func(t *testing.T, w *tellWorld) {
			keptIn(t, w.s, ep(1), threeOf)
			w.exec(`UPDATE keep_bindings SET story='' WHERE hold_id IS NULL`)
			w.shows[core.ShowKey(1)] = nil
			w.check()
		}, "auto tmdb:10, uhd tmdb:99, small tmdb:99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := storyTitle(t, tale(10, 2, 1), both)
			storyTie(t, w, AutoSlot, 1, tale(10, 2, 1))
			storyTie(t, w, "uhd", 2, tale(10, 2, 1))
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			w.half = true
			w.season(1, 2, 99)
			w.twice()
			service, _ := w.service()
			must(service.Act(t.Context(), keeper, ep(1), ActionSearch))
			storyTie(t, w, "uhd", 3, tale(99, 2, 1))
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			tc.do(t, w)
			if got := storiesOf(t, w); got != tc.want {
				t.Errorf("%s, want %s", got, tc.want)
			}
		})
	}
}

// A version that is switched off remembers its copy, and has it back when it is switched on
// again, but not one of the episode before.
func TestRememberedCopyOfTheEpisodeBefore(t *testing.T) {
	both, second := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}, []Version{{"uhd", "4K"}}
	off := func(t *testing.T, w *tellWorld) { keptIn(t, w.s, ep(1), second) }
	marked := func(t *testing.T, w *tellWorld) {
		w.season(1, 2, 99)
		w.twice()
	}
	search := func(t *testing.T, w *tellWorld) {
		service, _ := w.service()
		must(service.Act(t.Context(), keeper, ep(1), ActionSearch))
	}
	another := func(t *testing.T, w *tellWorld) { storyTie(t, w, "uhd", 3, tale(99, 2, 1)) }
	unsaid := func(number string) func(*testing.T, *tellWorld) {
		return func(t *testing.T, w *tellWorld) {
			w.exec(`UPDATE keep_bindings SET story='',story_number=? WHERE keep_id=(SELECT MIN(id) FROM keep_titles)`, number)
		}
	}
	compare := func(_ *testing.T, w *tellWorld) { w.check() }
	for _, tc := range []struct {
		name  string
		do    []func(*testing.T, *tellWorld)
		story string
		back  bool
	}{
		{"of the same one", []func(*testing.T, *tellWorld){off}, "tmdb:10", true},
		{"of the same one, after a comparison", []func(*testing.T, *tellWorld){off, compare}, "tmdb:10", true},
		{"marked, and the title is of the episode before", []func(*testing.T, *tellWorld){marked, off}, "tmdb:10", true},
		{"given up, the other one has its copy, and off", []func(*testing.T, *tellWorld){marked, search, another, off}, "tmdb:99", false},
		{"off, and then given up", []func(*testing.T, *tellWorld){off, marked, search}, "tmdb:99", false},
		{"off, and the other one gets a copy", []func(*testing.T, *tellWorld){marked, off, another}, "tmdb:99", false},
		{"it did not say its episode, and is off as it is given up", []func(*testing.T, *tellWorld){off, marked, unsaid("s2e1"), search}, "tmdb:99", false},
		{"it was chosen by another number, and a comparison looks", []func(*testing.T, *tellWorld){off, unsaid("s1e5"), compare}, "tmdb:10", false},
		{"it was chosen by this number, and a comparison looks", []func(*testing.T, *tellWorld){off, unsaid("s2e1"), compare}, "tmdb:10", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := storyTitle(t, tale(10, 2, 1), both)
			w.season(1, 2, 10)
			storyTie(t, w, AutoSlot, 1, tale(10, 2, 1))
			storyTie(t, w, "uhd", 2, tale(10, 2, 1))
			for n := 1; n <= 2; n++ {
				held := must(w.s.torrentHold(t.Context(), hashOf(n)))
				hold := held.ID
				w.exec(`UPDATE keep_holds SET vault_key=? WHERE id=?`, held.vaultKey(), hold)
				w.exec(`UPDATE keep_bindings SET payload_crc=7 WHERE hold_id=?`, hold)
				w.exec(`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,7,'','',0,0,0,'','{}')`, held.vaultKey())
				check(t, w.s.PutRoute(t.Context(), Route{HoldID: hold, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("item", n), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
			}
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			for _, do := range tc.do {
				do(t, w)
				w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			}
			keptIn(t, w.s, ep(1), both)
			var story string
			var hold, marks, jobs int
			check(t, w.db.QueryRow(`SELECT b.story,COALESCE(b.hold_id,0),CASE WHEN `+currentRenumbered+` THEN 1 ELSE 0 END,(SELECT COUNT(*) FROM keep_jobs j WHERE j.keep_id=b.keep_id AND j.status='queued') FROM keep_bindings b WHERE b.keep_id=(SELECT MIN(id) FROM keep_titles)`).Scan(&story, &hold, &marks, &jobs))
			if story != tc.story || (hold != 0) != tc.back || (jobs == 0) != tc.back || !tc.back && marks != 0 {
				t.Errorf("it is for %q, wants %q; copy %d, marked %d, searches %d", story, tc.story, hold, marks, jobs)
			}
		})
	}
}

// A version that stands without a copy, and marked, is searched for as soon as another one
// says what the title is for now: the comparison takes its mark off, which starts that.
func TestMarkedVersionIsSearchedFor(t *testing.T) {
	w := storyTitle(t, tale(10, 2, 1), []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	w.season(1, 2, 99)
	w.twice()
	storyTie(t, w, "uhd", 1, tale(99, 2, 1))
	w.check()
	var marks, jobs int
	check(t, w.db.QueryRow(`SELECT COUNT(CASE WHEN `+currentRenumbered+` THEN 1 END),(SELECT COUNT(*) FROM keep_jobs j WHERE j.keep_id=MIN(b.keep_id) AND j.status='queued') FROM keep_bindings b`).Scan(&marks, &jobs))
	if got := storiesOf(t, w); marks != 0 || jobs != 1 || got != "auto tmdb:99, uhd tmdb:99" {
		t.Errorf("%s, %d marks, %d searches", got, marks, jobs)
	}
}

// What a row learns from a comparison that does not know its episode: in one version what
// the catalogue has at the key, in several what the title is for, also when another
// provider numbers the show by now.
func TestLearnsBesideAnotherVersion(t *testing.T) {
	tvdb := tale(99, 2, 1)
	tvdb.By = core.MetadataTVDB
	for _, at := range []struct {
		name  string
		story Story
		alone string // what a title in one version learns
		both  string
	}{
		{"the same", tale(10, 2, 1), "tmdb:10", "tmdb:10"},
		{"another", tale(99, 2, 1), "tmdb:99", "tmdb:10"},
		{"another provider's", tvdb, "tvdb:99", "tmdb:10"},
	} {
		for _, held := range []bool{false, true} {
			for _, several := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, held %t, several %t", at.name, held, several), func(t *testing.T) {
					var versions []Version
					want := "auto " + at.alone
					if several {
						versions, want = []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}, "auto "+at.both+", uhd tmdb:10"
					}
					w := storyTitle(t, Story{}, versions)
					if held {
						storyTie(t, w, AutoSlot, 1, Story{})
					}
					if several {
						w.exec(`UPDATE keep_bindings SET story='tmdb:10' WHERE keep_id=?`, versionRow(t, w.s, ep(1), "uhd").ID)
					}
					w.shows[core.ShowKey(1)] = map[core.RatingKey]Story{ep(1): at.story}
					w.check()
					if got := storiesOf(t, w); got != want {
						t.Errorf("%s, want %s", got, want)
					}
				})
			}
		}
	}
}

// The same, but the second version is still searched for.
func TestStoryBesideAMarkedVersionAndASearch(t *testing.T) {
	w := storyTitle(t, tale(10, 2, 1), []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	storyTie(t, w, AutoSlot, 1, tale(10, 2, 1))
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release'`)
	w.half = true
	w.season(1, 2, 99)
	w.twice()
	service, _ := w.service()
	must(service.Act(t.Context(), keeper, ep(1), ActionSearch))
	keptIn(t, w.s, ep(1), threeOf)
	if got, want := storiesOf(t, w), "auto tmdb:10, uhd tmdb:99, small tmdb:99"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	keptIn(t, w.s, ep(1), []Version{{"small", "SD"}})
	if got, want := storiesOf(t, w), "auto tmdb:99, small tmdb:99"; got != want {
		t.Errorf("without the first two %s, want %s", got, want)
	}
}

// New versions for many titles beside a comparison that has something to tell the same
// ones: each locks them in one order, whatever the order of their keys. Only PostgreSQL has
// two writers at once.
func TestVersionsBesideAComparison(t *testing.T) {
	const titles = 40
	for n := range 4 {
		w := newTellWorld(t)
		ctx := t.Context()
		var firsts []int64
		episodes := map[core.RatingKey]Story{}
		for i := range titles { // the later one has the lower key
			key := ep(titles - i)
			firsts = append(firsts, must(w.s.add(ctx, Keep{TitleKey: key, Profile: "HD", Versions: []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}}, owner, "press")).ID)
			episodes[key] = tale(int64(100+i), 2, titles-i)
		}
		w.shows[core.ShowKey(1)] = episodes
		w.exec(`UPDATE keep_bindings SET story='tmdb:'||CAST(100+` + fmt.Sprint(int64(ep(titles))) + `-title_key AS TEXT) WHERE keep_id IN (SELECT id FROM keep_titles WHERE slot='uhd')`)
		start, ended := make(chan struct{}), make(chan error)
		for _, do := range []func() error{
			func() error {
				return w.s.tx(ctx, func(tx *sql.Tx) error {
					_, err := w.s.WithTx(tx).setVersions(ctx, firsts, threeOf)
					return err
				})
			},
			func() error {
				_, _, _, err := w.follower().Check(ctx, 0)
				if errors.Is(err, ErrStale) {
					err = nil // the other one was first, and the next comparison sees that
				}
				return err
			},
		} {
			go func() { <-start; ended <- do() }()
		}
		close(start)
		if err := errors.Join(<-ended, <-ended); err != nil {
			t.Fatalf("round %d: %v", n, err)
		}
		if left := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story=''`); left != 0 {
			t.Fatalf("round %d: %d rows do not know their episode", n, left)
		}
	}
}

// Whoever writes whom a title is for has the bindings of all its rows by then, in the order
// of locks.go. This is each function that does, or that hands it on; a new one has to be
// written down here with its lock.
func TestStoriesAreWrittenUnderLock(t *testing.T) {
	writers := map[string]string{ // the lock that it takes, or why it takes none
		"Bind":           "lockChoices",
		"Publish":        "lockChoices",
		"SettleDispatch": "lockChoices",
		"Unbind":         "lockChoices",
		"bindPage":       "lockStories",
		"changeVersions": "lockStories",
		"actIn":          "lockVersionRows", // of a title in several
		"Pick":           "pickTx",
		"pickTx":         "lockVersionRows",
		"apply":          "lockSteps", // the steps are all rows of a title
		"bindLocked":     "",          // of those above
		"replaceChoice":  "",
		"setChoice":      "",
		"searchAnew":     "",
		"boundSQL":       "",
		"storySQL":       "",
		"tellStories":    "",
		"add":            "", // the title is new, with its one row
		"keepForShow":    "",
	}
	handsOn := []string{"tellStories", "storySQL", "boundSQL", "setChoice", "replaceChoice", "bindLocked", "searchAnew"}
	writes := regexp.MustCompile("(^|[ ,`])story=(\\?|v\\.)|INTO keep_bindings\\([^)]*\\bstory\\b")
	met := map[string]bool{}
	for _, name := range must(filepath.Glob("*.go")) {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		for _, d := range must(parser.ParseFile(token.NewFileSet(), name, nil, 0)).Decls {
			f, ok := d.(*ast.FuncDecl)
			if !ok || f.Body == nil {
				continue
			}
			first := map[string]token.Pos{}
			does := func(what string, at token.Pos) {
				if first[what] == 0 {
					first[what] = at
				}
			}
			ast.Inspect(f.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if to, ok := n.Fun.(*ast.SelectorExpr); ok {
						does(to.Sel.Name, to.Sel.Pos())
					} else if to, ok := n.Fun.(*ast.Ident); ok {
						does(to.Name, to.Pos())
					}
				case *ast.BasicLit:
					if n.Kind == token.STRING && writes.MatchString(n.Value) {
						does("a statement", n.Pos())
					}
				}
				return true
			})
			lock, listed := writers[f.Name.Name]
			for _, to := range append(handsOn, "a statement") {
				if first[to] == 0 {
					continue
				}
				met[f.Name.Name] = true
				if !listed {
					t.Errorf("%s in %s writes by %s and is not written down here", f.Name.Name, name, to)
				} else if lock != "" && (first[lock] == 0 || first[lock] > first[to]) {
					t.Errorf("%s in %s writes by %s without %s before", f.Name.Name, name, to, lock)
				}
			}
			if f.Name.Name == "pickTx" {
				met["pickTx"] = first[lock] != 0
			}
		}
	}
	for name := range writers {
		if !met[name] {
			t.Errorf("%s writes none any more", name)
		}
	}
}

// On PostgreSQL each of those who bind a copy has the binding of the title's other version
// before it waits for the hold, as the order of locks.go wants.
func TestBindLocksTheOtherVersion(t *testing.T) {
	both := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}
	type world struct {
		s     *Store
		db    *sql.DB
		key   core.RatingKey
		hold  int64
		write func(context.Context, *Store) error
	}
	film := func(t *testing.T) (w *tellWorld, k Keep, b Binding, h Hold) {
		w = newTellWorld(t)
		must(w.s.add(t.Context(), Keep{TitleKey: ep(1), Profile: "HD", Versions: both}, owner, "press"))
		k = versionRow(t, w.s, ep(1), "uhd")
		h = must(w.s.PutHold(t.Context(), Hold{ReleaseID: "rel", Protocol: core.ProtocolTorrent, ContentKey: hashA}))
		return w, k, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: ep(1), Revision: must(w.s.Bindings(t.Context(), k.ID))[0].Revision, HoldID: h.ID, FilePath: "e", BoundBy: BoundByAdd, Story: tale(10, 2, 1)}, h
	}
	running := func(t *testing.T, w *tellWorld, k Keep) Job {
		w.exec(`UPDATE keep_jobs SET status='running',owner_node='a',lease_until=? WHERE keep_id=?`, ms(w.clock.db.Add(90*time.Second)), k.ID)
		return activeJobs(t, w.s, k)[0]
	}
	for name, begin := range map[string]func(*testing.T) world{
		"Bind": func(t *testing.T) world {
			w, _, b, h := film(t)
			return world{w.s, w.db, ep(1), h.ID, func(ctx context.Context, s *Store) error { return s.Bind(ctx, b) }}
		},
		"Publish": func(t *testing.T) world {
			w, k, b, h := film(t)
			j := running(t, w, k)
			return world{w.s, w.db, ep(1), h.ID, func(ctx context.Context, s *Store) error {
				return s.Publish(ctx, j, h, Route{ProviderID: "p", AccountFP: "a", ItemID: "T1", Origin: OriginMatched, Status: RoutePresent}, b)
			}}
		},
		"SettleDispatch": func(t *testing.T) world {
			w, k, _, h := film(t)
			j := running(t, w, k)
			d := must(w.s.BeginDispatch(t.Context(), dispatchFor(j, "acct", hashA)))
			j = must(w.s.Job(t.Context(), j.ID))
			return world{w.s, w.db, ep(1), h.ID, func(ctx context.Context, s *Store) error {
				_, err := s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}, park)
				return err
			}}
		},
		"bindPage": func(t *testing.T) world {
			w, fills := heldShow(t, 2)
			must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, 2), Profile: "HD"}, owner))
			keptIn(t, w.s, sxe(1, 2), both)
			return world{w.s, w.db, sxe(1, 2), must(w.s.torrentHold(t.Context(), hashOf(1))).ID, func(ctx context.Context, s *Store) error {
				_, err := s.BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)
				return err
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := begin(t)
			if store.DialectOf(w.db) != store.Postgres {
				t.Skip("row lock probe")
			}
			ctx := t.Context()
			blocker, done := blockedWriter(t, w.db, "SELECT id FROM keep_holds WHERE id=? FOR UPDATE", w.hold, func(ctx context.Context, tx *sql.Tx) error { return w.write(ctx, w.s.WithTx(tx)) })
			for _, version := range []string{AutoSlot, "uhd"} {
				var got int64
				if err := blocker.QueryRowContext(ctx, `SELECT keep_id FROM keep_bindings WHERE keep_id=? FOR UPDATE SKIP LOCKED`, versionRow(t, w.s, w.key, version).ID).Scan(&got); !errors.Is(err, sql.ErrNoRows) {
					t.Errorf("the binding of %s is free: %v", version, err)
				}
			}
			check(t, blocker.Rollback())
			check(t, <-done)
		})
	}
}

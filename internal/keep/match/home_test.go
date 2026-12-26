package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

const day = 24 * time.Hour

// filmIn is a film that is known to have been in cinemas if it has a cinema date.
func filmIn(cinema, home time.Time) core.Title {
	return core.Title{TheatricalReleaseKnown: !cinema.IsZero(), Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Paper Harbour", Year: 2025, Released: cinema, HomeReleaseChecked: true, HomeReleased: home, HomeVideoReleased: home}
}

func TestSearchFrom(t *testing.T) {
	now := executionTime
	at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
	never := time.Time{}
	manual, local, unchecked, show := filmIn(at(-10), at(30)), filmIn(at(-10), at(30)), filmIn(at(-10), at(-1)), episode
	manual.ManualType, local.Key, unchecked.HomeReleaseChecked = "movie", core.LocalKey(1), false
	show.Released = at(-1)
	soon := show
	soon.Released = at(1)
	onTV := filmIn(at(-45), at(30))
	onTV.HomeVideoReleased = never
	for _, tc := range []struct {
		name       string
		title      core.Title
		rules      HomeRules
		search     bool
		from, date time.Time
		cam        bool // a search may give one
	}{
		{"home date passed", filmIn(at(-60), at(-1)), HomeRules{}, true, never, never, true},
		{"home date today", filmIn(at(-60), now), HomeRules{}, true, never, never, true},
		{"home date tomorrow", filmIn(at(-60), at(1)), HomeRules{}, false, at(1), at(1), false},
		{"14 days before it", filmIn(at(-60), at(14)), HomeRules{}, false, at(14), at(14), false},
		{"15 days before it", filmIn(at(-60), at(15)), HomeRules{}, false, at(15), at(15), false},
		{"home date after the window", filmIn(at(-150), at(21)), HomeRules{}, false, at(21), at(21), false},
		{"later by the owner's offset", filmIn(at(-60), at(-1)), HomeRules{OffsetDays: 7}, false, at(6), at(-1), true},
		{"earlier by it", filmIn(at(-60), at(5)), HomeRules{OffsetDays: -7}, true, never, never, false},
		{"no home date", filmIn(at(-10), never), HomeRules{}, false, at(110), never, false},
		{"no home date, never asked for", unchecked, HomeRules{}, false, at(110), never, false},
		{"no home date, the window over", filmIn(at(-150), never), HomeRules{}, true, never, never, true},
		{"1985, a new edition next March", filmIn(time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), at(90)), HomeRules{}, true, never, never, false},
		{"13 months ago, a home date ahead", filmIn(now.AddDate(0, -13, 0), at(30)), HomeRules{}, true, never, never, false},
		{"40 years ago, no home date", filmIn(now.AddDate(-40, 0, 0), never), HomeRules{}, true, never, never, true},
		{"no date at all", filmIn(never, never), HomeRules{Mode: config.ModeImmediate}, false, never, never, false},
		{"no date at all, seen", filmIn(never, never), HomeRules{Seen: true}, true, never, never, false},
		{"only a home date, ahead", filmIn(never, at(10)), HomeRules{}, false, at(10), at(10), false},
		{"only a home date, passed", filmIn(never, at(-10)), HomeRules{}, true, never, never, true},
		{"not in cinemas yet", filmIn(at(3), at(90)), HomeRules{Mode: config.ModeImmediate, Seen: true, Pinned: true}, false, at(3), never, false},
		{"mode immediate", filmIn(at(-10), at(30)), HomeRules{Mode: config.ModeImmediate}, true, at(30), at(30), false},
		{"mode playable", filmIn(at(-10), at(30)), HomeRules{Mode: config.ModePlayable}, false, at(30), at(30), false},
		{"seen, no home date", filmIn(at(-45), never), HomeRules{Seen: true}, true, at(75), never, false},
		{"seen, no home date, its first weeks in cinemas", filmIn(at(-20), never), HomeRules{Seen: true}, false, at(100), never, false},
		{"seen long before the home date", filmIn(at(-45), at(30)), HomeRules{Seen: true}, false, at(30), at(30), false},
		{"seen shortly before it", filmIn(at(-45), at(10)), HomeRules{Seen: true}, false, at(10), at(10), false},
		{"seen the day before it", filmIn(at(-45), at(1)), HomeRules{Seen: true}, true, at(1), at(1), false},
		{"seen after it, later by the owner's offset", filmIn(at(-45), at(-1)), HomeRules{Seen: true, OffsetDays: 7}, true, at(6), at(-1), true},
		{"seen, only a date on television", onTV, HomeRules{Seen: true}, true, at(30), at(30), false},
		{"pinned", filmIn(at(-10), never), HomeRules{Pinned: true}, true, at(110), never, false},
		{"the owner's own title", manual, HomeRules{}, true, never, never, true},
		{"a local film", local, HomeRules{}, true, never, never, true},
		{"an episode", show, HomeRules{}, true, never, never, true},
		{"an episode tomorrow", soon, HomeRules{}, false, at(1), never, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.title.Year = 0 // the dates alone count
			f := SearchFrom(&tc.title, tc.rules, now)
			if f.Search != tc.search || !f.From.Equal(tc.from) || !f.Date.Equal(tc.date) {
				t.Errorf("got %+v", f)
			}
			for name, late := range map[string]bool{"HDCAM.x264-GRP": tc.cam, "1080p.TELESYNC.x264-GRP": tc.cam, "WORKPRINT.x264-GRP": tc.cam, "DVDSCR.x264-GRP": tc.cam,
				"1080p.TC.WEB-DL.H264-GRP": tc.cam, "1080p.HQCAM.WEB-DL.H264-GRP": tc.cam,
				"1080p.WEB-DL.H264-GRP": true, "1080p.BluRay.x264-GRP": true, "1080p.x264-GRP": true} {
				if f.tooEarly(&tc.title, core.Release{Name: "Paper.Harbour.2025." + name}) == late {
					t.Errorf("%s: %t", name, late)
				}
			}
			// The source says what the name does not.
			if f.tooEarly(&tc.title, core.Release{Name: "Paper.Harbour.2025.1080p.WEB-DL", Info: core.ReleaseInfo{Source: core.SourceCam}}) == tc.cam {
				t.Error("said to be a cam")
			}
		})
	}
}

// Where a digital or disc date is known, that is the home date, however early the
// film is on television. A date on television counts where there is no other.
func TestHomeDate(t *testing.T) {
	now := executionTime
	at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
	never := time.Time{}
	for _, tc := range []struct {
		name       string
		tv, disc   time.Time
		offset     int
		home       bool // no recording is too early any more
		search     bool
		from, date time.Time
	}{
		{"only television, passed", at(-5), never, 0, true, true, never, never},
		{"only television, ahead", at(5), never, 0, false, false, at(5), at(5)},
		{"only television, later by the offset", at(-5), never, 7, true, false, at(2), at(-5)},
		{"television before digital", at(-5), at(30), 0, false, false, at(30), at(30)},
		{"television before digital, later by the offset", at(-5), at(30), 7, false, false, at(37), at(30)},
		{"television before digital, earlier by the offset", at(-5), at(5), -7, false, true, never, never},
		{"digital before television", at(5), at(-5), 0, true, true, never, never},
		{"digital before television, later by the offset", at(5), at(-5), 7, true, false, at(2), at(-5)},
		{"neither", never, never, 0, false, false, at(75), never},
		{"neither, with an offset", never, never, 7, false, false, at(75), never},
	} {
		film := filmIn(at(-45), tc.tv)
		if film.HomeVideoReleased = tc.disc; tc.tv.IsZero() || !tc.disc.IsZero() && tc.disc.Before(tc.tv) {
			film.HomeReleased = tc.disc // the earliest of all
		}
		f := SearchFrom(&film, HomeRules{OffsetDays: tc.offset}, now)
		if f.Home != tc.home || f.Search != tc.search || !f.From.Equal(tc.from) || !f.Date.Equal(tc.date) {
			t.Errorf("%s: %+v", tc.name, f)
		}
	}
}

// Before the home release a cinema recording or a screener is told by its name or
// by what its source says; after it none is too early.
func TestTooEarly(t *testing.T) {
	film := core.Title{Type: core.TypeMovie, Title: "Paper Harbour", Year: 2030}
	for _, r := range []struct {
		name   string
		source core.Source
		early  bool
	}{
		{"Paper.Harbour.2030.1080p.HDCAM.x264-GRP", "", true},
		{"Paper.Harbour.2030.1080p.TELESYNC.x264-GRP", "", true},
		{"Paper.Harbour.2030.WORKPRINT.x264-GRP", "", true},
		{"Paper.Harbour.2030.DVDSCR.x264-GRP", "", true},
		{"Paper.Harbour.2030.1080p.WEB-DL", core.SourceCam, true},
		{"Paper.Harbour.2030.1080p.WEB-DL.H264-GRP", "", false},
		{"Paper.Harbour.2030.1080p.x264-GRP", "", false},
	} {
		rel := core.Release{Name: r.name, Info: core.ReleaseInfo{Source: r.source}}
		if (Film{Out: true}).tooEarly(&film, rel) != r.early || (Film{Out: true, Home: true}).tooEarly(&film, rel) {
			t.Errorf("%s, %q", r.name, r.source)
		}
	}
}

// cinemaFilm is a kept film in cinemas that is out at home in 30 days, and its
// job of this kind; searches counts the searches.
func cinemaFilm(t *testing.T, kind keep.JobKind) (s Sources, j keep.Job, searches *int) {
	ctx := t.Context()
	s, _ = execution(t)
	film := filmIn(executionTime.Add(-10*day), executionTime.Add(30*day))
	k := must(s.Store.Add(ctx, keep.Keep{TitleKey: film.Key, Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"}))
	j = leaseJob(t, s, must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: kind})))
	searches = new(int)
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
	s.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{}, nil }
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		*searches++
		return filmRows(), nil
	}
	return s, j, searches
}

func filmRows() []core.Release {
	rows := rankedRows(2)
	for i, name := range []string{"Paper.Harbour.2025.1080p.HDCAM.x264-GRP", "Paper.Harbour.2025.1080p.WEB-DL.H264-GRP"} {
		rows[i].Name, rows[i].Target = name, nil
	}
	return rows
}

func TestFilmWaitsForItsHomeRelease(t *testing.T) {
	ctx := t.Context()
	waits := func(t *testing.T, r runner.Result) {
		t.Helper()
		if r.Verdict != runner.Unreleased || !r.ReleaseDate.Equal(executionTime.Add(30*day)) || r.Err != nil || r.Search != nil || len(r.Attempts) != 0 || r.ResumeRelease != "" {
			t.Fatalf("got %+v", r)
		}
	}
	t.Run("kept", func(t *testing.T) {
		s, j, searches := cinemaFilm(t, keep.JobAdd)
		waits(t, s.NewPass().Run(ctx, j))
		s.Stored = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return filmRows()[1:], nil }
		waits(t, s.NewPass().Run(ctx, j)) // known, and on no account
		if *searches != 0 {
			t.Fatal("searched")
		}
	})
	t.Run("on an account", func(t *testing.T) {
		for state, want := range map[debrid.ObservedState]runner.Verdict{debrid.ObservedFinished: runner.Matched, debrid.ObservedTransfer: runner.Downloading} {
			s, j, searches := cinemaFilm(t, keep.JobAdd)
			s.Stored = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return filmRows()[1:], nil }
			a := s.Inventories(ctx)[0]
			a.Items = map[string][]debrid.KeepItem{rankedHash(1): {{ID: "item", State: state}}}
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file("Paper.Harbour.mkv")}, nil
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			r := s.NewPass().Run(ctx, j)
			if r.Release != nil {
				defer r.Release()
			}
			if r.Verdict != want || (r.Publish != nil || r.Settle != nil) != (want == runner.Matched) || r.Search != nil || *searches != 0 {
				t.Errorf("%v: %+v, %d searches", state, r, *searches)
			}
		}
	})
	// A copy whose files the account has not listed yet is named until a look says otherwise.
	t.Run("on an account, not to be read yet", func(t *testing.T) {
		s, j, _ := cinemaFilm(t, keep.JobAdd)
		s.Stored = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return filmRows()[1:], nil }
		a := s.Inventories(ctx)[0]
		a.Items = map[string][]debrid.KeepItem{rankedHash(1): {{ID: "item", State: debrid.ObservedFinished}}}
		a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return nil, debrid.ErrFilesIncomplete
		}
		s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
		look := func(want string) {
			t.Helper()
			r := s.NewPass().Run(ctx, j)
			if r.Verdict != runner.Unreleased || waitsOf(r.ResumeRelease) != want {
				t.Fatalf("%q, want %q: %+v", r.ResumeRelease, want, r)
			}
			j.ResumeRelease = r.ResumeRelease
			j = must(s.Store.UpdateJob(ctx, j))
		}
		look(rankedHash(1))
		look(rankedHash(1))
		out := s.Title
		s.Title = func(context.Context, core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: j.TitleKey, Released: time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
		}
		look(rankedHash(1)) // nobody looked
		s.Title, a.Items = out, nil
		look("")
	})
	t.Run("rules unknown", func(t *testing.T) {
		s, j, searches := cinemaFilm(t, keep.JobAdd)
		s.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{}, core.ErrSourceUnavailable }
		if r := s.NewPass().Run(ctx, j); r.Verdict != runner.Retry || r.Err == nil || *searches != 0 {
			t.Fatal(r)
		}
		j.Kind = keep.JobRetry // a person does not wait for them
		if r := s.NewPass().Run(ctx, j); r.Verdict != runner.AwaitingAdd || *searches != 1 {
			t.Fatal(r, *searches)
		}
	})
}

// Before the home release Keep adds no cinema recording by itself, also where
// the profile and the mode let it search; a person's Search adds what ranks best.
func TestNoCinemaRecordingByItself(t *testing.T) {
	for kind, want := range map[keep.JobKind]string{keep.JobAdd: "r001", keep.JobRetry: "r000"} {
		s, j, searches := cinemaFilm(t, kind)
		s.Home = func(context.Context, *core.Title) (HomeRules, error) {
			return HomeRules{Mode: config.ModeImmediate}, nil
		}
		added := ""
		s.Add = func(_ context.Context, _ string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			added = q.Release.ID
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrWaitingForSlot
		}
		s.NewPass().Run(t.Context(), j)
		if added != want || *searches != 1 {
			t.Errorf("%s: added %q, want %q, %d searches", kind, added, want, *searches)
		}
	}
}

// A cinema recording that an account has is bound only for a person who asked.
func TestHeldCinemaRecording(t *testing.T) {
	for kind, want := range map[keep.JobKind]runner.Verdict{keep.JobAdd: runner.Unreleased, keep.JobRetry: runner.Matched} {
		s, j, _ := cinemaFilm(t, kind)
		s.Stored = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return filmRows()[:1], nil }
		a := s.Inventories(t.Context())[0]
		a.Items = map[string][]debrid.KeepItem{rankedHash(0): {{ID: "item", State: debrid.ObservedFinished}}}
		a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{file("Paper.Harbour.mkv")}, nil
		}
		s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
		r := s.NewPass().Run(t.Context(), j)
		if r.Release != nil {
			r.Release()
		}
		if r.Verdict != want {
			t.Errorf("%s: %+v", kind, r)
		}
	}
}

// filmRun is a cinemaFilm whose job the real runner takes and writes, with a
// clock of its own. Every look is a runner of its own, as after a restart.
type filmRun struct {
	Sources
	*testing.T
	now      time.Time
	key      core.RatingKey
	searches *int
	sent     []string
	answer   func(debrid.KeepAdd) (debrid.KeepReceipt, error)
}

func newFilmRun(t *testing.T) *filmRun {
	s, j, searches := cinemaFilm(t, keep.JobAdd)
	w := &filmRun{Sources: s, T: t, now: executionTime, key: j.TitleKey, searches: searches}
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
	j.Status, j.LeaseUntil = keep.JobQueued, time.Time{}
	must(w.Store.UpdateJob(t.Context(), j))
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE title_key=?`, int64(episode.Key)))
	w.Offered = func(_ context.Context, _ *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
		return []core.Release{r}, nil
	}
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		r, err := w.answer(q)
		if r.Outcome != debrid.KeepUnsent {
			check(t, authorize(ctx, id, q))
		}
		w.sent = append(w.sent, q.Release.ID)
		return r, err
	}
	w.Sources = remembers(w.Sources)
	return w
}

// ranStep notes that a step has run.
type ranStep struct {
	runner.Step
	ran *atomic.Bool
}

func (s ranStep) Run(ctx context.Context, j keep.Job) runner.Result {
	defer s.ran.Store(true)
	return s.Step.Run(ctx, j)
}

func (s ranStep) Line(ctx context.Context, rank int, had map[int64]bool) (keep.Job, bool, time.Duration, error) {
	return s.Step.(runner.Liner).Line(ctx, rank, had)
}

func (w *filmRun) job() keep.Job {
	w.Helper()
	k := must(w.Store.Find(w.Context(), w.key, keep.ScopeTitle, keep.AutoSlot))
	jobs := must(w.Store.Jobs(w.Context(), k.ID))
	return jobs[len(jobs)-1]
}

func (w *filmRun) search() {
	w.Helper()
	must(keep.Service{Store: w.Store}.Act(w.Context(), keep.Principal{ID: 1, Owner: true}, w.key, keep.ActionSearch))
}

// look lets the time pass and the runner take the job until it waits. That it says meanwhile that
// a title waits for too long is no step of the job.
func (w *filmRun) look(after time.Duration) keep.Job {
	w.Helper()
	w.now = w.now.Add(after)
	before := w.job()
	ctx, stop := context.WithTimeout(w.Context(), time.Minute)
	done := make(chan struct{})
	var ran atomic.Bool
	go func() {
		defer close(done)
		c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
		runner.Runner{Store: w.Store, Enabled: func() bool { return true }, Cluster: c, NewPass: func(s *keep.Store) runner.Step {
			return ranStep{w.LeaderPass(s), &ran}
		}}.Run(ctx)
	}()
	defer func() { stop(); <-done }()
	for ; ctx.Err() == nil; time.Sleep(5 * time.Millisecond) {
		if j := w.job(); ran.Load() && j.Revision > before.Revision && (j.Status == keep.JobParked && j.WaitUntil.After(w.now) || j.Status == keep.JobDone || j.Status == keep.JobFailed) {
			doneHasACopy(w.T, w.Sources, j)
			return j
		}
	}
	w.Fatalf("the job did not come to wait: %+v", w.job())
	return keep.Job{}
}

// A film in cinemas that a list brings waits as any other: no indexer is asked for
// it, nor when a person presses it too, until it is out at home.
func TestFilmOfAListWaitsForItsHomeRelease(t *testing.T) {
	ctx, w := t.Context(), newFilmRun(t)
	svc := keep.Service{Store: w.Store, ListNeeds: func(context.Context) ([]keep.ListNeed, error) { return nil, nil }, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }}
	must(svc.Unkeep(ctx, keep.Principal{ID: 1, Owner: true}, must(w.Store.Find(ctx, w.key, keep.ScopeTitle, keep.AutoSlot)).ID))
	must(svc.SwitchOnList(ctx, keep.Principal{ID: 1, Owner: true}, keep.ListChoice{Source: "a:1"}))
	lists := &keep.Lists{Store: w.Store, Profile: svc.ProfileFor, Read: func(context.Context, string) (keep.ListReading, error) {
		return keep.ListReading{Titles: []core.RatingKey{w.key}, Stamp: keep.ListStamp{"a": "1"}}, nil
	}}
	for did := true; did; {
		var err error
		did, _, err = lists.Next(ctx)
		check(t, err)
	}
	waits := func(what string, j keep.Job) {
		t.Helper()
		if j.Outcome != keep.JobUnreleased || j.Status != keep.JobParked || !j.WaitUntil.After(w.now.Add(day)) || *w.searches != 0 {
			t.Errorf("%s: %+v, %d searches", what, j, *w.searches)
		}
	}
	k := must(w.Store.Find(ctx, w.key, keep.ScopeTitle, keep.AutoSlot))
	if only := must(w.Store.ListOnly(ctx, k.ID)); !only {
		t.Fatal("somebody else wants it")
	}
	waits("from the list", w.look(0))
	must(svc.Keep(ctx, keep.Principal{ID: 2, Owner: true}, w.key))
	waits("pressed too", w.job())
	w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrWaitingForSlot
	}
	if j := w.look(31 * day); *w.searches != 1 {
		t.Errorf("out at home: %+v, %d searches", j, *w.searches)
	}
}

// A person's Search is one search. A full account, a restart and a refusal go on
// with what it found; then the film waits, until it is out at home.
func TestSearchOfFilmIsOneSearch(t *testing.T) {
	w := newFilmRun(t)
	if j := w.look(0); j.Outcome != keep.JobUnreleased || *w.searches != 0 {
		t.Fatalf("kept: %+v", j)
	}
	w.search()
	w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
	}
	full := func(j keep.Job, adds int) {
		t.Helper()
		found, ok := j.Answer()
		if j.Status != keep.JobParked || j.Adds != adds || *w.searches != 1 || !ok || len(found) != 2 || found[0].Release != "r000" || found[1].Release != "r001" {
			t.Fatalf("%+v, %d searches, sent %v", j, *w.searches, w.sent)
		}
	}
	full(w.look(time.Minute), 0)
	full(w.look(7*time.Hour), 0)
	w.sent = nil
	w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrBlockedHash
	}
	j := w.look(7 * time.Hour)
	if _, ok := j.Answer(); !ok || j.Outcome != keep.JobUnreleased || !slices.Equal(w.sent, []string{"r000", "r001"}) || *w.searches != 1 {
		t.Fatalf("refused: %+v, sent %v, %d searches", j, w.sent, *w.searches)
	}
	if j = w.look(8 * day); j.Outcome != keep.JobUnreleased || *w.searches != 1 {
		t.Fatalf("a week later: %+v, %d searches", j, *w.searches)
	}
	if w.look(30 * day); *w.searches != 2 {
		t.Fatalf("out at home: %d searches", *w.searches)
	}
}

// A search that no source answered leaves the person's request as it is.
func TestUnansweredSearchOfFilm(t *testing.T) {
	w := newFilmRun(t)
	w.look(0)
	w.search()
	w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		*w.searches++
		return nil, core.ErrSourceUnavailable
	}
	for i, after := range []time.Duration{time.Minute, day} {
		j := w.look(after)
		if _, ok := j.Answer(); ok || j.Outcome != keep.JobNoRelease || *w.searches != i+1 {
			t.Fatalf("%+v, %d searches", j, *w.searches)
		}
	}
	w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		*w.searches++
		return nil, nil
	}
	if j := w.look(day); j.Outcome != keep.JobNoRelease {
		t.Fatalf("nothing found: %+v", j)
	}
	if j := w.look(day + time.Hour); j.Outcome != keep.JobUnreleased || *w.searches != 3 {
		t.Fatalf("after it: %+v, %d searches", j, *w.searches)
	}
}

// An add begun while films were searched at once is followed without a search
// when they are not any more.
func TestOpenAddOfFilmGoesOn(t *testing.T) {
	w := newFilmRun(t)
	mode := config.ModeImmediate
	w.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{Mode: mode}, nil }
	w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	if j := w.look(0); j.Outcome != keep.JobDownloading || !slices.Equal(w.sent, []string{"r001"}) || *w.searches != 1 {
		t.Fatalf("%+v, sent %v", j, w.sent)
	}
	mode = config.ModeDigital
	a := w.Inventories(t.Context())[0]
	a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return nil, debrid.ErrFilesIncomplete
	}
	w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
	r := w.NewPass().Run(t.Context(), leaseJob(t, w.Sources, w.job()))
	if r.Verdict != runner.Downloading || r.Err != nil || *w.searches != 1 || len(w.sent) != 1 {
		t.Fatalf("%+v, %d searches", r, *w.searches)
	}
}

// A film without any date is looked at every week, and searched for nobody.
func TestFilmWithoutDates(t *testing.T) {
	w := newFilmRun(t)
	film := filmIn(time.Time{}, time.Time{})
	w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
	for _, after := range []time.Duration{0, 8 * day} {
		if j := w.look(after); j.Outcome != keep.JobUnreleased || j.Park != "" || !j.WaitUntil.Equal(w.now.Add(7*day)) || *w.searches != 0 {
			t.Fatalf("%+v", j)
		}
	}
}

// offers has the job try these rows of the feeds now, as the leader does.
func (w *filmRun) offers(rows ...core.Release) {
	w.Helper()
	j := w.job()
	must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_jobs SET resume_release=?,wait_until=0,retry_at=0,due_at=0,revision=revision+1 WHERE id=?`, fedRecord(j, rows...), j.ID))
}

// fedRecord is the record of a job that is offered rows, and waited as j does.
func fedRecord(j keep.Job, rows ...core.Release) string {
	picks := []keep.Pick{}
	for _, r := range rows {
		p := keep.Pick{Version: 1, Source: r.IndexerID, Release: r.ID, Content: r.TorrentInfoHash(), Name: r.Name, Size: r.Size}
		if !r.PubDate.IsZero() {
			p.Posted = r.PubDate.UnixMilli()
		}
		if r.Target != nil {
			p.Target = string(must(json.Marshal(r.Target)))
		}
		if r.Protocol == core.ProtocolUsenet || r.InfoHash == "" {
			if p.Protocol, p.GUID, p.Link = keep.UsenetProtocol, r.GUID, r.NZBURL; p.Link == "" {
				p.GUID, p.Link = r.ID, "https://news.example/"+r.ID
			}
		}
		picks = append(picks, p)
	}
	return string(must(json.Marshal(map[string]any{"fed": map[string]any{"picks": picks, "was": j.ResumeRelease, "wait": j.WaitUntil.UnixMilli(), "outcome": j.Outcome}})))
}

// A film that is out and waits for its next search gets what the feeds brought, and
// no source is asked for that. When it comes to nothing the next search is made when
// it would have been.
func TestFilmFromTheFeeds(t *testing.T) {
	rows := filmRows()
	rows[0].Name = "Paper.Harbour.2025.1080p.WEB.H264-GRP"
	begin := func(t *testing.T) (*filmRun, keep.Job) {
		w := newFilmRun(t)
		w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			*w.searches++
			return nil, nil
		}
		j := w.look(40 * day)
		if j.Outcome != keep.JobNoRelease || *w.searches != 1 {
			t.Fatalf("%+v, %d searches", j, *w.searches)
		}
		j.ResumeRelease = `{"v":1,"source":"s","release":"r","share_waits":3}`
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET resume_release=? WHERE id=?`, j.ResumeRelease, j.ID))
		w.offers(rows...)
		return w, j
	}
	asBefore := func(t *testing.T, w *filmRun, j, before keep.Job, sent ...string) {
		t.Helper()
		if j.ResumeRelease != before.ResumeRelease || j.Outcome != before.Outcome || !j.WaitUntil.Equal(before.WaitUntil) || *w.searches != 1 || !slices.Equal(w.sent, sent) {
			t.Fatalf("%+v, sent %v, %d searches", j, w.sent, *w.searches)
		}
		if w.look(25 * time.Hour); *w.searches != 2 {
			t.Errorf("%d searches at the next time", *w.searches)
		}
	}
	pending := debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}
	t.Run("an add", func(t *testing.T) {
		w, _ := begin(t)
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) { return pending, nil }
		if j := w.look(time.Minute); j.Outcome != keep.JobDownloading || !slices.Equal(w.sent, []string{"r000"}) || *w.searches != 1 {
			t.Fatalf("%+v, sent %v, %d searches", j, w.sent, *w.searches)
		}
	})
	t.Run("refused", func(t *testing.T) {
		w, before := begin(t)
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrBlockedHash
		}
		j := w.look(time.Minute)
		if !keep.Spent(j.Attempts, "r000", rows[0].InfoHash) || !keep.Spent(j.Attempts, "r001", rows[1].InfoHash) {
			t.Errorf("it would be tried again: %+v", j.Attempts)
		}
		asBefore(t, w, j, before, "r000", "r001")
	})
	t.Run("the second after one that was sent", func(t *testing.T) {
		w, _ := begin(t)
		w.answer = func(q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			if q.Release.ID == "r000" {
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, errors.New("no")
			}
			return pending, nil
		}
		if j := w.look(time.Minute); j.Outcome != keep.JobDownloading || !slices.Equal(w.sent, []string{"r000", "r001"}) || *w.searches != 1 {
			t.Fatalf("%+v, sent %v, %d searches", j, w.sent, *w.searches)
		}
	})
	t.Run("a full account", func(t *testing.T) {
		w, before := begin(t)
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
		}
		j := w.look(time.Minute)
		if j.Adds != 0 || j.WaitAccountFP != "" {
			t.Errorf("%+v", j)
		}
		asBefore(t, w, j, before, "r000")
	})
	unfit := func(j keep.Job) (n int) {
		for _, a := range j.Attempts {
			if a.Outcome == keep.AttemptUnfit {
				n++
			}
		}
		return n
	}
	t.Run("nobody would take it any more", func(t *testing.T) {
		w, before := begin(t)
		w.Offered = func(context.Context, *core.Title, core.KeepAsker, core.Release) ([]core.Release, error) {
			return nil, nil
		}
		j := w.look(time.Minute)
		if unfit(j) != len(rows) {
			t.Errorf("it is offered them again: %+v", j.Attempts)
		}
		asBefore(t, w, j, before)
	})
	for name, err := range map[string]error{"somebody plays": core.ErrWaitingForSlot, "its pace is used up": until(executionTime.Add(41*day), core.ErrWaitingForSlot), "it takes too long": context.DeadlineExceeded} {
		t.Run(name, func(t *testing.T) {
			w, before := begin(t)
			answer := func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
			}
			w.answer = answer
			if j := w.look(time.Minute); unfit(j) != 0 || j.ResumeRelease != before.ResumeRelease || !j.WaitUntil.Equal(before.WaitUntil) {
				t.Fatalf("%+v", j)
			}
			w.answer, w.sent = func(debrid.KeepAdd) (debrid.KeepReceipt, error) { return pending, nil }, nil
			w.offers(rows...)
			if j := w.look(12 * time.Minute); j.Outcome != keep.JobDownloading || !slices.Equal(w.sent, []string{"r000"}) || *w.searches != 1 {
				t.Errorf("then %+v, sent %v, %d searches", j, w.sent, *w.searches)
			}
		})
	}
	t.Run("its home release is later now", func(t *testing.T) {
		w, before := begin(t)
		film := filmIn(executionTime.Add(-10*day), w.now.Add(30*day))
		title := w.Title
		w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
		j := w.look(time.Minute)
		if w.Title = title; unfit(j) != 0 {
			t.Errorf("that says nothing of them: %+v", j.Attempts)
		}
		asBefore(t, w, j, before)
	})
	t.Run("its account cannot be read", func(t *testing.T) {
		w, before := begin(t)
		read := w.Inventories
		w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
			a := read(ctx)[0]
			a.Err = errors.New("not now")
			return []debrid.KeepInventory{a}
		}
		j := w.look(time.Minute)
		w.Inventories = read
		asBefore(t, w, j, before)
	})
}

// What Keep takes from the feeds: all a search would find once there is one, if it
// says whose it is, and before that a dated home release from 14 days before the
// digital or disc date. Before the home release no word may say cinema.
func TestFilmFed(t *testing.T) {
	now := executionTime
	at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
	never := time.Time{}
	show, soon := episode, episode
	show.Released, soon.Released = at(-1), at(1)
	const good = "1080p.WEB-DL.H264-GRP"
	rows := map[string]core.Release{
		"web":      {Name: "Paper.Harbour.2025." + good, PubDate: now},
		"undated":  {Name: "Paper.Harbour.2025." + good},
		"stale":    {Name: "Paper.Harbour.2025." + good, PubDate: at(-30)},
		"cam":      {Name: "Paper.Harbour.2025.HDCAM.x264-GRP", PubDate: now},
		"both":     {Name: "Paper.Harbour.2025.1080p.TC.WEB-DL.H264-GRP", PubDate: now},
		"said":     {Name: "Paper.Harbour.2025." + good, PubDate: now, Info: core.ReleaseInfo{Source: core.SourceScreener}},
		"odd":      {Name: "Paper.Harbour.2025.1080p.x264-GRP", PubDate: now},
		"nameless": {Name: "Paper.Harbour." + good, PubDate: now},
		"original": {Name: "Paper.Harbour.1987." + good, PubDate: now},
		"by id":    {Name: "Paper.Harbour." + good, PubDate: now, TitleIDs: core.IDs{IMDB: "tt0000007"}},
		"job's":    {Name: "Paper.Harbour." + good, PubDate: now, Target: &core.ReleaseTarget{ReportedIDs: core.IDs{IMDB: "tt0000007"}}},
	}
	all := slices.Sorted(maps.Keys(rows))
	of := func(names ...string) []string { return slices.Sorted(slices.Values(names)) }
	early := of("web", "by id", "job's")
	out := of("web", "by id", "job's", "undated", "stale", "odd", "cam", "both", "said")
	looked := of("web", "by id", "job's", "undated", "stale", "odd") // a search before the home release
	tv := filmIn(at(-10), at(10))
	tv.HomeVideoReleased = never
	sooner := filmIn(at(-60), at(3))
	sooner.HomeVideoReleased = at(20)
	for _, tc := range []struct {
		name  string
		title core.Title
		rules HomeRules
		since time.Time
		takes []string
	}{
		{"15 days before", filmIn(at(-60), at(15)), HomeRules{}, never, nil},
		{"14 days before", filmIn(at(-60), at(14)), HomeRules{}, now, early},
		{"the day before", filmIn(at(-60), at(1)), HomeRules{}, at(-13), early},
		{"out at home", filmIn(at(-60), at(-1)), HomeRules{}, at(-15), out},
		{"searched for already", filmIn(at(-60), at(20)), HomeRules{Mode: config.ModeImmediate}, never, looked},
		{"no home date", filmIn(at(-45), never), HomeRules{}, never, of(append(early, "stale")...)}, // the ranking judges since when
		{"a date on television alone", tv, HomeRules{}, never, of(append(early, "stale")...)},
		{"on television sooner than on disc", sooner, HomeRules{}, never, nil},
		{"no home date, seen", filmIn(at(-45), never), HomeRules{Seen: true}, never, looked},
		{"no date at all, seen", filmIn(never, never), HomeRules{Seen: true}, never, looked},
		{"no date at all", filmIn(never, never), HomeRules{}, never, nil},
		{"not in cinemas yet", filmIn(at(3), at(10)), HomeRules{}, never, nil},
		{"1985, a new edition in 10 days", filmIn(time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), at(10)), HomeRules{}, at(-4), looked},
		{"1985, a new edition next March", filmIn(time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), at(90)), HomeRules{}, never, looked},
		{"at a festival 13 months ago", filmIn(now.AddDate(0, -13, 0), at(10)), HomeRules{}, at(-4), looked},
		{"an episode that aired", show, HomeRules{}, never, all},
		{"an episode tomorrow", soon, HomeRules{}, never, nil},
	} {
		tc.title.IDs.IMDB = "tt0000007"
		since, takes := SearchFrom(&tc.title, tc.rules, now).Fed(&tc.title)
		var got []string
		for _, name := range all {
			if takes != nil && takes(rows[name]) {
				got = append(got, name)
			}
		}
		if !since.Equal(tc.since) || !slices.Equal(got, tc.takes) {
			t.Errorf("%s: %q since %v, want %q", tc.name, got, since, tc.takes)
		}
	}
}

// A film that waits for its home release gets what a feed brought shortly before it,
// and waits on for the date if it comes to nothing. Nobody searches before that. When
// the date moves away the offer is void, but an add that was sent is followed.
func TestFilmFromTheFeedsEarly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kept  bool // the account takes it
		moved int  // when the date moves by a month: before the job runs, or after its add
		sent  int
	}{{"shortly before", true, 0, 1}, {"refused", false, 0, 1}, {"moved before the add", true, 1, 0}, {"moved after it", true, 2, 1}} {
		w := newFilmRun(t)
		film := filmIn(executionTime.Add(-60*day), executionTime.Add(10*day))
		moves := func() { film.HomeReleased = executionTime.Add(40 * day); film.HomeVideoReleased = film.HomeReleased }
		w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { now := film; return &now, nil }
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
			if tc.kept {
				return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrBlockedHash
		}
		w.Offered = func(ctx context.Context, _ *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
			if want := film.HomeReleased.AddDate(0, 0, -14); !core.HomeSince(ctx).Equal(want) || !r.PubDate.Equal(executionTime) {
				t.Errorf("%s: %+v judged with %v", tc.name, r, core.HomeSince(ctx))
			}
			return []core.Release{r}, nil
		}
		before := w.look(0)
		if before.Outcome != keep.JobUnreleased {
			t.Fatalf("%s: %+v", tc.name, before)
		}
		row := filmRows()[1]
		row.PubDate = executionTime
		if w.offers(row); tc.moved == 1 {
			moves()
		}
		j := w.look(time.Minute)
		if tc.moved == 2 {
			moves()
			film.Released = executionTime.Add(20 * day) // it is not even in cinemas now
			if j.Outcome != keep.JobDownloading {
				t.Fatalf("%s: %+v", tc.name, j)
			}
			a := w.Inventories(t.Context())[0]
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return nil, debrid.ErrFilesIncomplete // it is still on its way
			}
			w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			r := w.NewPass().Run(t.Context(), leaseJob(t, w.Sources, w.job()))
			if r.Verdict != runner.Downloading || r.Err != nil {
				t.Errorf("%s: then %+v", tc.name, r)
			}
		}
		if len(w.sent) != tc.sent || *w.searches != 0 {
			t.Fatalf("%s: sent %v, %d searches", tc.name, w.sent, *w.searches)
		}
		if _, fed := j.Fed(); fed != (tc.kept && tc.sent == 1) || fed != (j.Outcome == keep.JobDownloading) || !fed && (j.Outcome != keep.JobUnreleased || !j.WaitUntil.Equal(before.WaitUntil)) {
			t.Errorf("%s: %+v", tc.name, j)
		}
	}
}

// The job judges an offer by what the feed said of it, all the time that it carries it.
func TestOfferCarriesWhatTheFeedSaid(t *testing.T) {
	p := keep.Pick{Version: 1, Source: "s", Release: "r", Content: fixtureHash, Name: "Paper.Harbour.2025.FRENCH.1080p.WEB.H264-GRP", Size: 5, Private: true, Target: `{"reportedIds":{"tmdb":7}}`,
		Language: "fr", Audio: "german,english", Posted: executionTime.UnixMilli()}
	r := offered(p)
	if r.pick() != r {
		t.Errorf("%+v", r.pick())
	}
	if rel := r.release(); !slices.Equal(rel.Info.Languages, []string{"french", "german", "english"}) || !rel.PubDate.Equal(executionTime) || rel.SourceLanguage != "fr" ||
		!rel.Private || rel.Target.ReportedIDs.TMDB != 7 || rel.Info.Height != 1080 || rel.InfoHash != fixtureHash || rel.ID != "r" || rel.IndexerID != "s" || rel.Size != 5 {
		t.Errorf("%+v", rel)
	}
	p.Audio, p.Posted = "", 0
	if rel := offered(p).release(); !rel.PubDate.IsZero() {
		t.Errorf("%+v", rel)
	}
}

// A person's search before the home release finds an NZB while somebody plays. It is
// downloaded at once and checked later. No indexer is searched again: what was written down
// is what the job goes on with, and the best one here could not be.
func TestSearchOfFilmKeepsItsNZBs(t *testing.T) {
	w := newFilmRun(t)
	if j := w.look(0); j.Outcome != keep.JobUnreleased {
		t.Fatalf("kept: %+v", j)
	}
	n := usenet(t, &w.Sources, map[string]upload{"r001": {files: "Paper.Harbour.2025.mkv"}})
	n.playing = true
	posted := executionTime.Add(-day).Truncate(time.Millisecond)
	w.Usenet.Later = func(r core.Release) (core.Release, bool) {
		r.NZBURL = strings.TrimSuffix(r.NZBURL, "&key")
		return r, r.ID != "elsewhere"
	}
	var many []core.Release
	for i, name := range []string{"elsewhere", "r001"} {
		many = append(many, core.Release{ID: name, IndexerID: "news", GUID: "guid-" + name, NZBURL: "https://news.example/" + name + "&key",
			Name: fmt.Sprintf("Paper.Harbour.2025.1080p.WEB-DL.H264-G%d", i), PubDate: posted, Private: true})
	}
	for i := range 2 * keep.AskedNZBs {
		r := many[1]
		r.ID, r.GUID = fmt.Sprintf("more%d", i), fmt.Sprintf("guid-%d", i)
		many = append(many, r)
	}
	w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		*w.searches++
		return many, nil
	}
	var offered []core.Release
	w.Offered = func(_ context.Context, _ *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
		offered = append(offered, r)
		return []core.Release{r}, nil
	}
	w.search()
	j := w.look(time.Minute)
	found, ok := j.Answer()
	if !ok || len(found) != keep.AskedNZBs || found[0].Release != "r001" || found[0].GUID != "guid-r001" || found[0].Link != "https://news.example/r001" || !found[0].Private || !slices.Equal(n.fetched, []string{"elsewhere"}) || n.checked != 0 {
		t.Fatalf("%+v, %d found, downloaded %v", j, len(found), n.fetched)
	}
	n.playing = false
	if j = w.look(time.Hour); j.Status != keep.JobDone || *w.searches != 1 || !slices.Equal(n.fetched, []string{"elsewhere", "r001"}) {
		t.Fatalf("%+v, %d searches, downloaded %v", j, *w.searches, n.fetched)
	}
	if r := offered[0]; r.Protocol != core.ProtocolUsenet || r.NZBURL != "https://news.example/r001" || !r.PubDate.Equal(posted) {
		t.Errorf("offered %+v", r)
	}
}

// The calendar goes by a home date that Keep waits for, and by none that comes more
// than a year after the cinema: then SearchFrom searched long before.
func TestHomeDay(t *testing.T) {
	cinema := time.Date(2030, 3, 1, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		cinema, home time.Time
		counts       bool
	}{
		"months later":  {cinema, cinema.AddDate(0, 4, 0), true},
		"a year later":  {cinema, cinema.AddDate(1, 0, 0), true},
		"a new edition": {cinema, cinema.AddDate(1, 0, 1), false},
		"no cinema":     {time.Time{}, cinema, true},
		"none":          {cinema, time.Time{}, false},
	} {
		film := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Released: tc.cinema, HomeReleased: tc.home, HomeVideoReleased: tc.home, HomeReleaseChecked: true}
		if got := HomeDay(film); got.IsZero() == tc.counts || tc.counts && !got.Equal(tc.home) {
			t.Errorf("%s: %v", name, got)
		}
	}
	film := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Released: cinema, HomeReleased: cinema.AddDate(2, 0, 0), HomeReleaseChecked: true}
	if f := SearchFrom(film, HomeRules{Mode: config.ModeDigital}, cinema.AddDate(1, 0, 1)); !f.Search {
		t.Errorf("before a new edition: %+v", f)
	}
}

// What a person's search found is ranked later without its source, with all that this had
// said of it: when it was posted, its languages and whose release it is.
func TestSearchOfFilmKeepsWhatItsSourceSaid(t *testing.T) {
	w := newFilmRun(t)
	search, posted := w.Search, time.UnixMilli(1893000000000)
	w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
		rows, err := search(ctx, title, as)
		for i := range rows {
			rows[i].PubDate, rows[i].TitleIDs = posted, core.IDs{TMDB: 7}
			rows[i].Info.Languages = append(slices.Clone(rows[i].Info.Languages), "portuguese")
		}
		return rows, err
	}
	var offered []core.Release
	inner := w.Offered
	w.Offered = func(ctx context.Context, title *core.Title, as core.KeepAsker, r core.Release) ([]core.Release, error) {
		offered = append(offered, r)
		return inner(ctx, title, as, r)
	}
	w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
	}
	w.look(0)
	w.search()
	w.look(time.Minute)
	w.look(7 * time.Hour)
	if len(offered) == 0 || *w.searches != 1 {
		t.Fatalf("offered %d, %d searches", len(offered), *w.searches)
	}
	for _, r := range offered {
		if !r.PubDate.Equal(posted) || !slices.Contains(r.Info.Languages, "portuguese") || r.Target == nil || r.Target.ReportedIDs != (core.IDs{TMDB: 7}) {
			t.Errorf("%s: posted %v, languages %v, target %+v", r.ID, r.PubDate, r.Info.Languages, r.Target)
		}
	}
}

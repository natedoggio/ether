package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// gapKinds are the ways a source can be missing, with how long it is known to be.
var gapKinds = []struct {
	name   string
	until  time.Duration // 0 if nobody knows
	err    func(now time.Time) error
	spaced bool
	nobody bool // no source answered
}{
	{"share", 20 * time.Hour, func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(20 * time.Hour), Err: core.ErrSourceUnavailable}
	}, false, false},
	{"pause", time.Hour, func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(time.Hour), Err: core.ErrSourceUnavailable}
	}, false, false},
	{"short pause", 40 * time.Second, func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(40 * time.Second), Err: core.ErrSourceUnavailable}
	}, false, false},
	{"spacing", 30 * time.Second, func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(30 * time.Second), Near: true, Err: core.ErrSourceUnavailable}
	}, true, false},
	{"error", 0, func(time.Time) error { return fmt.Errorf("one failed: %w", core.ErrSourceUnavailable) }, false, false},
	{"pause, and another is dead", time.Hour, func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(time.Hour), Err: errors.Join(errors.New("dead"), core.ErrSourceUnavailable)}
	}, false, false},
	{"nobody answers", 30 * time.Minute, func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(30 * time.Minute), Nobody: true, Err: core.ErrSourceUnavailable}
	}, false, true},
}

// Only a search that lacked a source says when to ask again: not one that failed, nor one
// that could not be ranked. The one look of a round is past when its time is.
func TestLooksMore(t *testing.T) {
	now := executionTime
	for _, g := range gapKinds {
		err := g.err(now)
		if gap := gapOf(err); !missed(err) || gap.Until.IsZero() != (g.until == 0) || g.until != 0 && !gap.Until.Equal(now.Add(g.until)) || gap.Nobody != g.nobody {
			t.Errorf("%s: %+v", g.name, gap)
		}
		for name, j := range map[string]keep.Job{
			"new":                {},
			"the look is ahead":  {ResumeRelease: keep.WithAgainAt("", now.Add(time.Second))},
			"it is the look":     {ResumeRelease: keep.WithAgainAt("", now)},
			"nothing for a day":  {Outcome: keep.JobNoRelease, WaitingSince: now.Add(-24 * time.Hour)},
			"an upgrade":         {Kind: keep.JobUpgrade, CreatedAt: now},
			"an upgrade's end":   {Kind: keep.JobUpgrade, CreatedAt: now.Add(-keep.SeasonJobWait)},
			"found, for a while": {Outcome: keep.JobWaiting, WaitingSince: now.Add(-24 * time.Hour)},
		} {
			own := map[string]time.Duration{"it is the look": 0, "nothing for a day": 24 * time.Hour, "an upgrade": 24 * time.Hour, "an upgrade's end": 0}
			within, ok := own[name]
			if !ok {
				within = 24 * time.Hour
			}
			more := g.until != 0 && g.until <= within
			if looksMore(j, err, now) != more || holdsOff(j, err, now) != (more && g.spaced) {
				t.Errorf("%s, %s: a look more %v, holds off %v", g.name, name, looksMore(j, err, now), holdsOff(j, err, now))
			}
		}
	}
	for _, err := range []error{nil, errors.New("store"), runner.Permanent(core.ErrSourceUnavailable), core.ErrKeepUnranked,
		&core.KeepGapError{Until: now.Add(time.Hour), Near: true, Err: core.ErrKeepUnranked}} {
		if missed(err) || looksMore(keep.Job{}, err, now) || holdsOff(keep.Job{}, err, now) {
			t.Errorf("%v counts as a source that is missing", err)
		}
	}
}

// gapJob is a job of one kind, whose search has rows and went without a source.
type gapJob struct {
	name string
	news bool // for an NZB
	set  func(s *Sources, j *keep.Job, rows []core.Release)
}

func gapJobs() []gapJob {
	pick := func(season bool) func(*Sources, *keep.Job, []core.Release) {
		return func(s *Sources, j *keep.Job, rows []core.Release) {
			p := pickOf(rows[0])
			p.Season = season
			j.Kind, j.Reason, j.ResumeRelease = keep.JobRetry, keep.ReasonPicked, p.encode()
			if season {
				search := s.Search
				s.SearchSeason = func(ctx context.Context, t *core.Title, as core.KeepAsker, source string) ([]core.Release, error) {
					if source != rows[0].IndexerID {
						return nil, errors.New("another source was asked")
					}
					return search(ctx, t, as)
				}
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					return nil, errors.New("every source was asked")
				}
			}
		}
	}
	film := func(kind keep.JobKind, out time.Time) func(*Sources, *keep.Job, []core.Release) {
		return func(s *Sources, j *keep.Job, _ []core.Release) {
			j.Kind = kind
			f := core.Title{Key: j.TitleKey, Type: core.TypeMovie, Title: "Signal", Year: 2001, Released: out}
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &f, nil }
			s.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{}, nil }
			s.Review = func(ctx context.Context, t *core.Title, as core.KeepAsker) (core.KeepReview, error) {
				rows, err := s.Search(ctx, t, as)
				return core.KeepReview{Eligible: rows}, err
			}
		}
	}
	var out []gapJob
	for _, k := range []gapJob{
		{name: "episode", set: func(*Sources, *keep.Job, []core.Release) {}},
		{name: "episode, searched by a person", set: func(_ *Sources, j *keep.Job, _ []core.Release) { j.Kind = keep.JobRetry }},
		{name: "film", set: film(keep.JobAdd, executionTime.AddDate(-3, 0, 0))},
		{name: "film, searched by a person", set: film(keep.JobRetry, executionTime.AddDate(-3, 0, 0))},
		{name: "pick from the title's list", set: pick(false)},
		{name: "pick from a season's list", set: pick(true)},
	} {
		out = append(out, gapJob{k.name + ", torrent", false, k.set}, gapJob{k.name + ", NZB", true, k.set})
	}
	return out
}

// What the sources that answered have is used by every kind of job, whatever source is
// missing. With nothing to go on with there is one look more, when that source can be
// asked if that is before the title's own time. Then it is lost for this round.
func TestAMissingSource(t *testing.T) {
	for _, kind := range gapJobs() {
		if strings.HasPrefix(kind.name, "pick") {
			continue // TestPicksAndAMissingSource
		}
		for _, g := range gapKinds {
			for _, found := range []string{"usable", "spent", "nothing"} {
				t.Run(kind.name+"/"+g.name+"/"+found, func(t *testing.T) {
					w := newGapWorld(t, kind, found, g.err)
					if found == "usable" {
						want := 1
						if g.spaced { // not asked yet: that is waited for, once
							w.turn()
							if d := w.j.WaitUntil.Sub(w.now); w.j.Status != keep.JobParked || w.j.Outcome != keep.JobWaiting || d < g.until || d > g.until+2*time.Second {
								t.Fatalf("%s %s for %v", w.j.Status, w.j.Outcome, d)
							}
							w.now, want = w.j.WaitUntil, 2
						}
						w.j = follow(t, w.Sources, w.j)
						if w.j.Status != keep.JobDone || bound(t, w.Sources, w.j) != w.rows[0].ID || w.searches != want {
							t.Fatalf("%s %s, %d searches", w.j.Status, w.j.Outcome, w.searches)
						}
						return
					}
					outcome, looked := keep.JobNoRelease, false
					if found == "spent" {
						outcome = keep.JobExhausted
					}
					var since time.Time
					waited := 0
					for pass := 1; pass <= 9; pass++ {
						w.turn()
						d := w.j.WaitUntil.Sub(w.now)
						if found == "spent" && g.spaced && !looked { // that is waited for before anything is said
							if waited++; w.j.Status != keep.JobParked || w.j.Outcome != keep.JobWaiting || keep.AgainAt(w.j.ResumeRelease).IsZero() || d > g.until+2*time.Second {
								t.Fatalf("pass %d: %s %s for %v", pass, w.j.Status, w.j.Outcome, d)
							}
							w.now, looked = w.j.WaitUntil, true
							continue
						}
						if since.IsZero() {
							since = w.now
						}
						own := keep.NoReleaseWait(false, since, w.now)
						if found == "spent" {
							own = 24 * time.Hour
						}
						least, most, again := own, own, !looked && g.until != 0 && g.until < own
						if again {
							least, most = g.until, g.until+g.until/32+time.Second
						}
						if w.j.Status != keep.JobParked || w.j.Outcome != outcome || w.searches != pass || w.j.LooksAgain() != again || d < least || d > most {
							t.Fatalf("pass %d: %s %s for %v, want %v to %v, %d searches, %s", pass, w.j.Status, w.j.Outcome, d, least, most, w.searches, w.j.ResumeRelease)
						}
						w.now, looked = w.j.WaitUntil, again
					}
					told := waited
					for _, e := range w.history() {
						if e.Event == keep.EventSearched {
							if told += e.Times; e.Result != string(outcome) || !e.Detail.Missing || e.Detail.Found != len(w.has) || e.Name != "" || e.Detail.Why != "" {
								t.Errorf("the history says %+v", e)
							}
						}
					}
					if told != 9 {
						t.Errorf("%d searches told", told)
					}
				})
			}
		}
	}
}

// A picked release that was found goes on at once.
func TestPicksAndAMissingSource(t *testing.T) {
	for _, kind := range gapJobs() {
		if !strings.HasPrefix(kind.name, "pick") {
			continue
		}
		for _, g := range gapKinds {
			t.Run(kind.name+"/"+g.name, func(t *testing.T) {
				w := newGapWorld(t, kind, "usable", g.err)
				if w.j = follow(t, w.Sources, w.j); w.j.Status != keep.JobDone || bound(t, w.Sources, w.j) != w.rows[0].ID || w.searches != 1 {
					t.Fatalf("%s %s, %d searches", w.j.Status, w.j.Outcome, w.searches)
				}
			})
		}
	}
}

// gapWorld is a title whose sources have rows, while one is missing.
type gapWorld struct {
	*testing.T
	Sources
	j         keep.Job
	now       time.Time
	rows, has []core.Release
	searches  int
}

func newGapWorld(t *testing.T, kind gapJob, found string, gap func(time.Time) error) *gapWorld {
	s, j := execution(t)
	w := &gapWorld{T: t, now: executionTime}
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
	w.rows = []core.Release{torrentRow(0, 1080)}
	if kind.news {
		w.rows[0] = nzbRow("post", 1080)
	}
	video := "Signal.S01E02.2001.mkv"
	if strings.HasPrefix(kind.name, "film") {
		video, w.rows[0].Name, w.rows[0].Target = "Signal.2001.mkv", strings.Replace(w.rows[0].Name, "S01E02", "2001", 1), nil
	}
	if found != "nothing" {
		w.has = w.rows
	}
	usenet(t, &s, map[string]upload{"post": {files: video}})
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		a := debrid.KeepInventory{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred", Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{file(video)}, nil
		}}
		a.Refresh = func(context.Context) debrid.KeepInventory { return a }
		return []debrid.KeepInventory{a}
	}
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		w.searches++
		return w.has, gap(w.now)
	}
	kind.set(&s, &j, w.rows)
	if found == "spent" {
		j.Attempts = []keep.Attempt{{ReleaseID: w.rows[0].ID, Outcome: "refused", Content: w.rows[0].TorrentInfoHash()}}
	}
	must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET kind=? WHERE id=?`, j.Kind, j.ID))
	w.Sources, w.j = s, must(s.Store.UpdateJob(t.Context(), j))
	return w
}

func (w *gapWorld) turn() {
	w.Helper()
	w.j, _ = turn(w.T, w.Sources, w.j)
}

func (w *gapWorld) history() []keep.HistoryEvent {
	return must(keep.Service{Store: w.Store}.TitleHistory(w.Context(), keep.Principal{ID: 1, Owner: true}, w.j.TitleKey))
}

// What an older server has left in a job's record about waits for a source changes nothing.
func TestRecordOfAnOlderServer(t *testing.T) {
	for _, kind := range gapJobs() {
		for _, found := range []string{"usable", "nothing"} {
			t.Run(kind.name+"/"+found, func(t *testing.T) {
				var ends []string
				for _, old := range []bool{false, true} {
					w := newGapWorld(t, kind, found, gapKinds[1].err)
					if old {
						m := map[string]any{"v": 1}
						if w.j.ResumeRelease != "" {
							check(t, json.Unmarshal([]byte(w.j.ResumeRelease), &m))
						}
						m["share_waits"], m["none"], m["waited"] = 3, 1, true
						w.j.ResumeRelease = string(must(json.Marshal(m)))
						w.j = must(w.Store.UpdateJob(t.Context(), w.j))
					}
					w.turn()
					ends = append(ends, fmt.Sprint(w.j.Status, " ", w.j.Outcome, " ", w.j.Reason, " ", w.searches, " ", !keep.AgainAt(w.j.ResumeRelease).IsZero(), " ", w.j.WaitUntil.Sub(w.now).Round(5*time.Minute)))
				}
				if ends[0] != ends[1] {
					t.Errorf("%s, with the old record %s", ends[0], ends[1])
				}
			})
		}
	}
}

// What a person's Search finds for a film that is not out at home is written down once
// the round is over: a source that was missing is asked before that, if there is a look
// more for it. One that nobody had anything for while a source was missing stays asked,
// and is searched for again at the title's own time.
func TestSearchBeforeTheHomeRelease(t *testing.T) {
	kinds := slices.Clone(gapKinds)
	later := kinds[1]
	later.name, later.until, later.err = "long pause", 10*time.Hour, func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(10 * time.Hour), Err: core.ErrSourceUnavailable}
	}
	for _, g := range append(kinds, later) {
		for _, rows := range []int{0, 5} { // of the sources that answered, none fit
			t.Run(fmt.Sprintf("%s, %d rows", g.name, rows), func(t *testing.T) {
				w := newGapWorld(t, gapJobs()[0], "nothing", g.err)
				w.j.Kind = keep.JobRetry
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET kind=? WHERE id=?`, w.j.Kind, w.j.ID))
				const own = 24 * time.Hour
				w.j = must(w.Store.UpdateJob(t.Context(), w.j))
				f := core.Title{Key: w.j.TitleKey, Type: core.TypeMovie, Title: "Signal", Year: 2001, Released: executionTime.AddDate(0, 0, -20)}
				w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &f, nil }
				w.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{}, nil }
				search := w.Search
				w.Review = func(ctx context.Context, t *core.Title, as core.KeepAsker) (core.KeepReview, error) {
					found, err := search(ctx, t, as)
					return core.KeepReview{Eligible: found, IndexerRows: rows}, err
				}
				want := 1
				if w.turn(); g.until != 0 && g.until < own {
					if _, answered := w.j.Answer(); answered || w.j.WaitUntil.Sub(w.now) > g.until+g.until/32+time.Second {
						t.Fatalf("answered %v, waits %v", answered, w.j.WaitUntil.Sub(w.now))
					}
					w.now, want = w.j.WaitUntil, 2
					w.turn()
				}
				_, answered := w.j.Answer()
				if answered != (rows != 0) || w.j.Outcome != keep.JobNoRelease || w.searches != want {
					t.Fatalf("answered %v after %d searches, %+v", answered, w.searches, w.j)
				}
				w.now = w.j.WaitUntil
				if w.turn(); rows == 0 {
					if w.j.Outcome != keep.JobNoRelease || w.searches != want+1 {
						t.Errorf("then %s, %d searches", w.j.Outcome, w.searches)
					}
					return
				}
				if w.j.Outcome != keep.JobUnreleased || w.searches != want {
					t.Errorf("then %s, %d searches", w.j.Outcome, w.searches)
				}
			})
		}
	}
}

// Two versions of a title are searched for by themselves. Each has rounds of its own, with
// one look for a source that is missing, and its own searches in the history.
func TestVersionsHaveTheirOwnRounds(t *testing.T) {
	w := newGapWorld(t, gapJobs()[0], "nothing", gapKinds[1].err) // an hour
	check(t, keep.Service{Store: w.Store}.SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, w.j.TitleKey, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "second", Profile: "4K"}}, nil))
	second := must(w.Store.Find(t.Context(), w.j.TitleKey, keep.ScopeTitle, "second"))
	jobs := []keep.Job{must(w.Store.AddJob(t.Context(), keep.Job{KeepID: w.j.KeepID, Kind: keep.JobAdd})), must(w.Store.AddJob(t.Context(), keep.Job{KeepID: second.ID, Kind: keep.JobAdd}))}
	start, began := w.now, []time.Duration{0, 30 * time.Minute}
	looks := func(i int, at time.Duration, again bool) {
		t.Helper()
		w.now = start.Add(at)
		w.j = jobs[i]
		w.turn()
		jobs[i] = w.j
		if d := w.j.WaitUntil.Sub(w.now); w.j.LooksAgain() != again || again && d > 65*time.Minute || !again && d < 6*time.Hour {
			t.Fatalf("version %d at %v: looks again %v, waits %v", i, at, w.j.LooksAgain(), d)
		}
	}
	for i := range jobs {
		looks(i, began[i], true)
	}
	looks(0, jobs[0].WaitUntil.Sub(start), false)
	if !jobs[1].LooksAgain() {
		t.Error("the look of one ended that of the other")
	}
	looks(1, jobs[1].WaitUntil.Sub(start), false)
	times := map[string]int{}
	for _, e := range searched(t, w.Sources, w.j.TitleKey) {
		if times[e.Version] += e.Times; !e.Detail.Missing {
			t.Errorf("the history says %+v", e)
		}
	}
	if times[""] != 2 || times["second"] != 2 {
		t.Errorf("searches told by version: %v", times)
	}
}

// A release that cannot be tried for now is nothing to go on with: the title does not wait
// for that alone while a source is missing. It keeps what it says of its wait.
func TestFoundButNotNowAndASourceMissing(t *testing.T) {
	pause := func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(2 * time.Minute), Err: core.ErrSourceUnavailable}
	}
	for _, tc := range []struct {
		name string
		set  func(w *gapWorld)
	}{
		{"held on its account", func(w *gapWorld) {
			w.j.Attempts = []keep.Attempt{keep.HeldNote(w.rows[0].ID, w.rows[0].TorrentInfoHash(), w.now.Add(5*time.Hour))}
			w.j = must(w.Store.UpdateJob(w.Context(), w.j))
		}},
		{"left out on its account", func(w *gapWorld) {
			must(dbOf(w.Store).ExecContext(w.Context(), `INSERT INTO keep_exclusions(account_fp,content_key,reason,until) VALUES('account',?,'failed',?)`, w.rows[0].TorrentInfoHash(), w.now.Add(100*time.Hour).UnixMilli()))
		}},
		{"no room", func(w *gapWorld) {
			must(dbOf(w.Store).ExecContext(w.Context(), `INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, w.now.Add(5*time.Hour).UnixMilli()))
		}},
		{"adds are off", func(w *gapWorld) {
			w.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepAddsOff
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			whole := newGapWorld(t, gapJobs()[0], "usable", func(time.Time) error { return nil })
			w := newGapWorld(t, gapJobs()[0], "usable", pause)
			tc.set(whole)
			tc.set(w)
			whole.turn()
			w.turn()
			says := func(j keep.Job) string {
				return fmt.Sprint(j.Status, " ", j.Outcome, " ", j.Reason, " ", j.SelectionStop, " ", j.WaitAccountFP, " ", j.Found)
			}
			long := whole.j.WaitUntil.Sub(whole.now)
			if d := w.j.WaitUntil.Sub(w.now); long < time.Hour || d < 2*time.Minute || d > 3*time.Minute || says(w.j) != says(whole.j) {
				t.Fatalf("waits %v as %s, after a whole search %v as %s", d, says(w.j), long, says(whole.j))
			}
			w.now = w.j.WaitUntil
			if w.turn(); w.j.WaitUntil.Sub(w.now) < long-10*time.Minute || says(w.j) != says(whole.j) || w.searches != 2 {
				t.Errorf("then %v as %s, %d searches", w.j.WaitUntil.Sub(w.now), says(w.j), w.searches)
			}
		})
	}
}

// What cannot be ranked yet is no source's doing. A title and a season's job try again
// soon, as often as it takes.
func TestUnrankedBacksOff(t *testing.T) {
	for _, season := range []bool{false, true} {
		s, j := execution(t)
		if season {
			w := newSeasonShow(t, 2, 2)
			w.answers("", debrid.ErrKeepAddsOff)
			s, j = w.Sources, w.give(1, rankedHash(1))
			s.Offered = func(context.Context, *core.Title, core.KeepAsker, core.Release) ([]core.Release, error) {
				return nil, core.ErrKeepUnranked
			}
		} else {
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return nil, core.ErrKeepUnranked
			}
		}
		now := executionTime
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
		for pass := 1; pass <= 6; pass++ {
			j = leaseJob(t, s, j)
			j = finish(t, s, j, s.NewPass().Run(t.Context(), j))
			if d := j.WaitUntil.Sub(now); j.Status != keep.JobParked || j.Outcome != keep.JobWaiting || d <= 0 || d > 30*time.Minute || !keep.AgainAt(j.ResumeRelease).IsZero() {
				t.Fatalf("season %v, pass %d: %s %s for %v", season, pass, j.Status, j.Outcome, d)
			}
			now = j.WaitUntil
		}
	}
}

// Whether a source is missing always, now and then or never, a title without a release is
// searched for at most once more for each time that it is anyway.
func TestSearchesInThirtyDays(t *testing.T) {
	count := func(lists bool, missing func(n int, now time.Time) error) (searches int) {
		s, j := execution(t)
		now := executionTime
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			searches++
			return nil, missing(searches, now)
		}
		s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
			t.Error("an add")
			return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
		}
		for now.Before(executionTime.Add(30 * day)) {
			j = leaseJob(t, s, j)
			r := s.NewPass().Run(t.Context(), j)
			next := must(runner.Continuation(r)(j, keep.Settled{Current: true, ListOnly: lists, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now))
			next.OwnerNode = j.OwnerNode
			j = must(s.Store.UpdateJob(t.Context(), next))
			if !j.WaitUntil.After(now) || j.Outcome != keep.JobNoRelease {
				t.Fatalf("%s until %v", j.Outcome, j.WaitUntil)
			}
			now = j.WaitUntil
		}
		return searches
	}
	never := map[bool]int{}
	for lists, most := range map[bool]int{false: 32, true: 13} {
		if never[lists] = count(lists, func(int, time.Time) error { return nil }); never[lists] > most {
			t.Errorf("never missing, lists only %v: %d searches", lists, never[lists])
		}
	}
	t.Logf("never missing: %v", never)
	for _, g := range gapKinds {
		if g.nobody {
			continue // nobody is asked more often for it
		}
		for name, missing := range map[string]func(int, time.Time) error{
			"always": func(_ int, now time.Time) error { return g.err(now) },
			"every other time": func(n int, now time.Time) error {
				if n%2 == 0 {
					return nil
				}
				return g.err(now)
			},
		} {
			person, list := count(false, missing), count(true, missing)
			t.Logf("%s, %s: %d, a list's %d", g.name, name, person, list)
			if person > 2*never[false] || list > 2*never[true] {
				t.Errorf("%s, %s: %d searches, a list's %d", g.name, name, person, list)
			}
		}
	}
}

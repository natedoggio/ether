package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// manyVersions is a title in several versions, whose sources have a list for each of
// their profiles, and one account.
type manyVersions struct {
	*testing.T
	Sources
	now      time.Time
	names    []string // in the order of their rows
	lists    map[string][]ranked
	missing  map[string]func(time.Time) error // by profile
	searches int
	at       time.Time // of the last search
	asked    []string  // the profiles that it was for
	apart    bool      // no version may ask what another may
	rounds   map[string]int
	tried    int      // the adds that were tried, with those that were refused
	added    []string // the releases, in the order of their adds
	add      func(core.Release) error
	state    debrid.ObservedState // of what is added
	items    map[string][]debrid.KeepItem
}

// ranked is a release in a profile's list, with its quality step.
type ranked struct{ n, step int }

func newVersions(t *testing.T, names ...string) *manyVersions {
	s, _ := execution(t)
	w := &manyVersions{T: t, Sources: s, now: executionTime, names: names, lists: map[string][]ranked{}, missing: map[string]func(time.Time) error{}, rounds: map[string]int{}, state: debrid.ObservedFinished, items: map[string][]debrid.KeepItem{}}
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
	w.Inventories = func(context.Context) []debrid.KeepInventory {
		a := debrid.KeepInventory{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred", Items: w.items, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{file(member)}, nil
		}}
		a.Refresh = func(context.Context) debrid.KeepInventory { return a }
		return []debrid.KeepInventory{a}
	}
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		w.tried++
		if w.add != nil {
			if err := w.add(q.Release); err != nil {
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
			}
		}
		claim := fmt.Sprint("claim ", len(w.added))
		check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: "cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: claim, CachedOnly: !q.Download}))
		w.added = append(w.added, q.Release.ID)
		w.items[q.Release.InfoHash] = []debrid.KeepItem{{ID: "item " + q.Release.ID, State: w.state}}
		outcome := debrid.KeepReady
		if w.state != debrid.ObservedFinished {
			outcome = debrid.KeepPending
		}
		return debrid.KeepReceipt{Sent: true, Outcome: outcome, ItemID: "item " + q.Release.ID, ClaimID: claim, Origin: "created", Proof: "strong"}, nil
	}
	w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		return nil, errors.New("a search for one version")
	}
	w.Version = w.version
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='cancelled',owner_node='',lease_until=0,due_at=NULL`))
	want := make([]keep.Version, len(names))
	for i, name := range names {
		want[i] = keep.Version{ID: name, Profile: profileOf(name)}
	}
	check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, want))
	w.search()
	return w
}

// version is what the resolver does for a version (ReviewVersionForKeep).
func (w *manyVersions) version(_ context.Context, _ *core.Title, q core.KeepRound) (r core.KeepReview, asked []string, err error) {
	misses := func() (gap *core.KeepGapError) {
		if missing := w.missing[q.Profile]; missing != nil {
			err = missing(w.at)
			errors.As(err, &gap)
		}
		return gap
	}
	gap := misses()
	if q.Since.After(w.at) || !q.Now.Before(w.at.Add(time.Hour)) || !slices.Contains(w.asked, q.Profile) || gap != nil && !q.Now.Before(gap.Until) {
		if asked = q.Due; !w.apart {
			asked = slices.Concat(q.Due, q.Beside)
		}
		w.searches++
		w.at, w.asked = q.Now, append([]string{q.Profile}, asked...)
		for _, p := range w.asked {
			w.rounds[p]++
		}
		err = nil
		misses()
	}
	for _, l := range w.lists[q.Profile] {
		r.Eligible, r.Steps = append(r.Eligible, w.release(l.n)), append(r.Steps, l.step)
	}
	return r, asked, err
}

func profileOf(name string) string { return "profile " + name }

func (w *manyVersions) service() keep.Service { return keep.Service{Store: w.Store} }

func (w *manyVersions) release(n int) core.Release {
	r := rankedRows(n + 1)[n]
	r.Name = fmt.Sprintf("Signal.S01E02.%d", n)
	return r
}

// search is what a person presses.
func (w *manyVersions) search() {
	w.Helper()
	if _, err := w.service().Act(w.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, keep.ActionSearch); err != nil && !errors.Is(err, keep.ErrBusy) {
		w.Fatal(err)
	}
}

func (w *manyVersions) row(name string) keep.Keep {
	w.Helper()
	return must(w.Store.Find(w.Context(), episode.Key, keep.ScopeTitle, name))
}

func (w *manyVersions) job(name string) keep.Job {
	w.Helper()
	jobs := must(w.Store.Jobs(w.Context(), w.row(name).ID))
	return jobs[len(jobs)-1]
}

// work has the jobs that are due take their turns, each step in a process of its own,
// until none is.
func (w *manyVersions) work() {
	w.Helper()
	// Settings that changed since are those of the next step, as when a job is claimed.
	must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_jobs SET keep_revision=(SELECT k.revision FROM keep_titles k WHERE k.id=keep_id)`))
	for range 60 {
		did := false
		for _, name := range w.names {
			if j := w.job(name); j.Status == keep.JobQueued || j.Status == keep.JobParked && j.Park == "" && !j.WaitUntil.After(w.now) && !j.RetryAt.After(w.now) {
				w.runs(j)
				did = true
				break
			}
		}
		if !did {
			return
		}
	}
	w.Fatal("no end")
}

// runs has j take its turn, and then those that its search was for as well.
func (w *manyVersions) runs(j keep.Job) {
	w.Helper()
	_, r := turn(w.T, w.Sources, j)
	for _, o := range r.Versions {
		turn(w.T, w.Sources, must(w.Store.Job(w.Context(), o.ID)))
	}
}

// next goes on to when the first of the jobs is due.
func (w *manyVersions) next() {
	w.Helper()
	var at time.Time
	for _, name := range w.names {
		if j := w.job(name); j.Status == keep.JobParked && (at.IsZero() || j.WaitUntil.Before(at)) {
			at = j.WaitUntil
		}
	}
	if at.IsZero() {
		w.Fatal("nothing waits")
	}
	w.now = at
}

// has says what each version has: the number of its release, or how its job stands.
func (w *manyVersions) has() string {
	w.Helper()
	var out []string
	for _, name := range w.names {
		b := must(w.Store.Bindings(w.Context(), w.row(name).ID))[0]
		says := fmt.Sprint(w.job(name).Status, " ", w.job(name).Outcome)
		if b.HoldID != 0 {
			says = strings.TrimLeft(strings.TrimPrefix(b.ReleaseID, "r"), "0")
		}
		out = append(out, says)
	}
	return strings.Join(out, ", ")
}

func (w *manyVersions) is(has string, searches, adds int) {
	w.Helper()
	if got := w.has(); got != has || w.searches != searches || len(w.added) != adds {
		w.Errorf("they have %s after %d searches and the adds of %v; want %s, %d and %d", got, w.searches, w.added, has, searches, adds)
	}
}

// Three versions are searched for once, whichever begins, and each has the best of its own
// list. No version asks again, also when each step is in a process of its own.
func TestOneSearchForAllVersions(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "small", "uhd")
	w.lists = map[string][]ranked{
		profileOf(keep.AutoSlot): {{1, 3}, {2, 2}, {3, 1}},
		profileOf("small"):       {{2, 3}, {3, 2}},
		profileOf("uhd"):         {{4, 3}, {1, 2}},
	}
	w.work()
	w.is("1, 2, 4", 1, 3)
	slices.Sort(w.asked)
	if want := []string{profileOf(keep.AutoSlot), profileOf("small"), profileOf("uhd")}; !slices.Equal(w.asked, want) {
		t.Errorf("searched for %q", w.asked)
	}
}

// A title with one version is searched for as ever: what is there for several is not asked.
func TestOneVersionSearchesAsEver(t *testing.T) {
	w := newVersions(t, keep.AutoSlot)
	w.Version = func(context.Context, *core.Title, core.KeepRound) (core.KeepReview, []string, error) {
		t.Error("a search for several")
		return core.KeepReview{}, nil, nil
	}
	w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		w.searches++
		return []core.Release{w.release(1)}, nil
	}
	w.work()
	w.is("1", 1, 1)
}

// While nobody has anything the versions stay together: each round is one search. That is
// so too when the sources have something for one of them, and when one comes later.
func TestVersionsStayTogether(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "small", "uhd")
	for round := 1; round <= 5; round++ {
		w.work()
		w.is("waiting no-release, waiting no-release, waiting no-release", round, 0)
		w.next()
	}
	w.lists[profileOf("small")] = []ranked{{2, 1}}
	w.work()
	w.is("waiting no-release, 2, waiting no-release", 6, 1)
	w.now = w.now.Add(20 * time.Minute)
	check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, []keep.Version{
		{ID: keep.AutoSlot, Profile: profileOf(keep.AutoSlot)}, {ID: "small", Profile: profileOf("small")}, {ID: "uhd", Profile: profileOf("uhd")}, {ID: "xl", Profile: profileOf("xl")}}))
	w.names = append(w.names, "xl")
	for round := 7; round <= 10; round++ {
		w.work()
		w.is("waiting no-release, 2, waiting no-release, waiting no-release", round, 1)
		w.next()
	}
}

// What a search found serves the versions of its title for an hour. Then the next one is
// for all that wait.
func TestSearchServesAnHour(t *testing.T) {
	for _, tc := range []struct {
		after    time.Duration
		searches int
	}{{50 * time.Minute, 1}, {70 * time.Minute, 2}} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}, profileOf("uhd"): {{2, 1}}}
		began := w.now
		w.add = func(core.Release) error {
			if w.now.Before(began.Add(tc.after)) {
				return debrid.ErrKeepAddsOff
			}
			return nil
		}
		w.work()
		w.is("waiting adds-off, waiting adds-off", 1, 0)
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0 WHERE status='waiting'`))
		w.now = began.Add(tc.after)
		w.work()
		w.is("1, 2", tc.searches, 2)
	}
}

// Nothing is written down for another version: what its profile is, and what a person
// presses, by the time of its own turn counts.
func TestVersionGoesByItsOwnTurn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		do       func(w *manyVersions)
		has      string
		searches int
	}{
		{"nothing", func(*manyVersions) {}, "1, 2", 1},
		{"blocked", func(w *manyVersions) { w.lists[profileOf("uhd")] = []ranked{{3, 1}} }, "1, 3", 1},
		{"another profile", func(w *manyVersions) {
			w.lists["other"] = []ranked{{5, 1}}
			check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, []keep.Version{{ID: keep.AutoSlot, Profile: profileOf(keep.AutoSlot)}, {ID: "uhd", Profile: "other"}}))
		}, "1, 5", 2},
		{"searched again", func(w *manyVersions) {
			w.now = w.now.Add(time.Minute)
			w.search()
		}, "1, 2", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}, profileOf("uhd"): {{2, 2}, {3, 1}}}
			before := w.job("uhd")
			if turn(t, w.Sources, w.job(keep.AutoSlot)); w.job("uhd").ResumeRelease != before.ResumeRelease {
				t.Fatal("something was written down for it")
			}
			tc.do(w)
			w.work()
			w.is(tc.has, tc.searches, 2)
		})
	}
}

// Each version has its own look for a source that it misses, also when another one's came
// first and found nothing for it.
func TestVersionKeepsItsOwnLook(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd")
	began := w.now
	for name, after := range map[string]time.Duration{keep.AutoSlot: 30 * time.Minute, "uhd": 3 * time.Hour} {
		w.missing[profileOf(name)] = func(now time.Time) error {
			if at := began.Add(after); now.Before(at) {
				return &core.KeepGapError{Until: at, Err: core.ErrSourceUnavailable}
			}
			return nil
		}
	}
	w.work()
	w.next()
	w.work()
	if !w.now.Equal(began.Add(30*time.Minute)) || w.searches != 2 || w.job(keep.AutoSlot).LooksAgain() || !w.job("uhd").LooksAgain() || !w.job("uhd").WaitUntil.Equal(began.Add(3*time.Hour)) {
		t.Fatalf("after %v and %d searches the other looks again %v at %v", w.now.Sub(began), w.searches, w.job("uhd").LooksAgain(), w.job("uhd").WaitUntil.Sub(began))
	}
	w.next()
	if w.work(); w.searches != 3 || w.job("uhd").LooksAgain() {
		t.Errorf("%d searches", w.searches)
	}
}

// A source is missing for the versions whose profile may use it, and these alone look for
// it once more. Each search is one for all that wait.
func TestVersionsHaveOneRound(t *testing.T) {
	hour := func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(time.Hour), Err: core.ErrSourceUnavailable}
	}
	near := func(now time.Time) error {
		return &core.KeepGapError{Until: now.Add(30 * time.Second), Near: true, Err: core.ErrSourceUnavailable}
	}
	for _, who := range [][]string{{keep.AutoSlot, "uhd"}, {"uhd"}, {keep.AutoSlot}} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		for _, name := range who {
			w.missing[profileOf(name)] = hour
		}
		for round := 0; round < 3; round++ {
			w.work()
			for _, name := range w.names {
				if again := w.job(name).LooksAgain(); again != slices.Contains(who, name) {
					t.Fatalf("missing for %q, round %d: %q looks again %v", who, round, name, again)
				}
			}
			w.next()
			w.work()
			w.is("waiting no-release, waiting no-release", 2*round+2, 0)
			for _, name := range w.names {
				if j := w.job(name); j.LooksAgain() || j.WaitUntil.Sub(w.now) < 6*time.Hour {
					t.Fatalf("missing for %q, round %d: %q looks again %v, waits %v", who, round, name, j.LooksAgain(), j.WaitUntil.Sub(w.now))
				}
			}
			w.next()
		}
	}
	// A source that has its turn in a moment is waited for by those that may use it.
	for _, tc := range []struct {
		who  []string
		then string
	}{{[]string{keep.AutoSlot, "uhd"}, "waiting , waiting "}, {[]string{"uhd"}, "1, waiting "}} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}, profileOf("uhd"): {{2, 1}}}
		for _, name := range tc.who {
			w.missing[profileOf(name)] = near
		}
		w.work()
		if got := strings.ReplaceAll(w.has(), "waiting waiting", "waiting "); got != tc.then || w.searches != 1 {
			t.Errorf("near for %q: %s after %d searches", tc.who, got, w.searches)
		}
		w.next()
		w.work()
		w.is("1, 2", 2, 2)
	}
}

// A version whose only source gives no answer is searched for once a day, with one look
// more for that one. Another one has its answer from its own, and those are not asked more often
// than if it were alone.
func TestVersionsWithSourcesOfTheirOwn(t *testing.T) {
	const days = 20
	run := func(names ...string) (*manyVersions, int) {
		w := newVersions(t, names...)
		w.apart = true
		w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
			w.rounds[profileOf(keep.AutoSlot)]++
			return nil, nil
		}
		w.missing[profileOf("uhd")] = func(now time.Time) error {
			return &core.KeepGapError{Until: now.Add(30 * time.Minute), Nobody: true, Err: core.ErrSourceUnavailable}
		}
		for end := w.now.Add(days * 24 * time.Hour); w.now.Before(end); w.next() {
			w.work()
		}
		return w, w.rounds[profileOf(keep.AutoSlot)]
	}
	_, alone := run(keep.AutoSlot)
	w, beside := run(keep.AutoSlot, "uhd")
	if other := w.rounds[profileOf("uhd")]; beside != alone || other < days || other > 2*(days+1) {
		t.Errorf("%d searches in %d days, %d if it were alone; %d of the other", beside, days, alone, w.rounds[profileOf("uhd")])
	}
}

// Two versions that take the same torrent wait for one download: the second adds nothing,
// asks nobody as long as that lasts, and is bound to it once it is there. So it is wherever
// the second meets that add: in its list, beside another of that quality, or not on the
// account yet.
func TestVersionsWaitForOneDownload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second []ranked
		unseen bool
	}{
		{"the best of both", []ranked{{1, 2}, {3, 1}}, false},
		{"one of the best", []ranked{{3, 1}, {1, 1}}, false},
		{"not on the account yet", []ranked{{1, 2}, {3, 1}}, true},
		{"one of the best, and not there yet", []ranked{{3, 1}, {1, 1}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}, {2, 1}}, profileOf("uhd"): tc.second}
			w.state = debrid.ObservedTransfer
			turn(t, w.Sources, w.job(keep.AutoSlot))
			there := maps.Clone(w.items)
			if tc.unseen {
				clear(w.items)
			}
			turn(t, w.Sources, w.job("uhd"))
			w.is("waiting downloading, waiting downloading", 1, 1)
			for range 5 {
				w.now = w.now.Add(time.Hour)
				if turn(t, w.Sources, w.job("uhd")); w.searches != 1 || w.job("uhd").Outcome != keep.JobDownloading {
					t.Fatalf("%d searches while it lasts, %s", w.searches, w.has())
				}
			}
			maps.Copy(w.items, there)
			for _, items := range w.items {
				items[0].State = debrid.ObservedFinished
			}
			w.now = w.now.Add(time.Hour)
			turn(t, w.Sources, w.job(keep.AutoSlot))
			turn(t, w.Sources, w.job("uhd"))
			if got := w.has(); got != "1, 1" || w.searches > 2 || len(w.added) != 1 {
				t.Errorf("once it is there they have %s after %d searches and the adds of %v", got, w.searches, w.added)
			}
		})
	}
}

// What another version has is an offer: each table row is what the first and the second
// version list, by quality step, and what they end with.
func TestCopyOfAnotherVersion(t *testing.T) {
	const remux, web, other = 1, 2, 3
	for _, tc := range []struct {
		name          string
		first, second []ranked
		remux         error // what an add of it says
		has           string
		adds          int
	}{
		{"only the WebDL is there", []ranked{{web, 1}}, []ranked{{web, 1}}, nil, "2, 2", 1},
		{"both are there", []ranked{{web, 1}}, []ranked{{remux, 2}, {web, 1}}, nil, "2, 1", 2},
		{"the remux is refused", []ranked{{web, 1}}, []ranked{{remux, 2}, {web, 1}}, debrid.ErrBlockedHash, "2, 2", 1},
		{"adds are off", []ranked{{web, 1}}, []ranked{{remux, 2}, {web, 1}}, debrid.ErrKeepAddsOff, "2, 2", 1},
		{"the account is paused", []ranked{{web, 1}}, []ranked{{remux, 2}, {web, 1}}, core.ErrDownloadPaused, "2, 2", 1},
		{"another one of the same quality", []ranked{{web, 1}}, []ranked{{other, 1}, {web, 1}}, nil, "2, 2", 1},
		{"its own is worse", []ranked{{web, 1}}, []ranked{{web, 2}, {other, 1}}, nil, "2, 2", 1},
		{"not in its list, whose one is refused", []ranked{{web, 1}}, []ranked{{remux, 2}}, debrid.ErrBlockedHash, "2, waiting exhausted", 1},
	} {
		for _, order := range [][]string{{keep.AutoSlot, "b"}, {"b", keep.AutoSlot}} {
			t.Run(tc.name+"/"+order[0], func(t *testing.T) {
				w := newVersions(t, keep.AutoSlot, "b")
				w.lists = map[string][]ranked{profileOf(order[0]): tc.first, profileOf(order[1]): tc.second}
				w.add = func(r core.Release) error {
					if w.release(remux).ID == r.ID {
						return tc.remux
					}
					return nil
				}
				w.names = order // the first has its copy before the second begins
				w.work()
				w.is(tc.has, 1, tc.adds)
				if tried := w.tried - tc.adds; tried > 1 || (tried == 1) != (tc.remux != nil) {
					t.Errorf("%d adds were tried", w.tried)
				}
			})
		}
	}
}

// A better release of its own that has to wait for something keeps nobody from the copy
// that is there: it can come by an upgrade.
func TestVersionTakesTheCopyThatIsThere(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{2, 1}}, profileOf("uhd"): {{1, 2}, {2, 1}}}
	best := w.release(1)
	held := string(must(json.Marshal([]keep.Attempt{keep.HeldNote(best.ID, best.TorrentInfoHash(), w.now.Add(6*time.Hour))})))
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET attempts=? WHERE id=?`, held, w.job("uhd").ID))
	w.work()
	w.is("2, 2", 1, 1)
}

// The best of two versions is one torrent, and the first one's add of it is open on an
// account that cannot be read any more. The second goes on to its next release at once.
func TestVersionGoesOnPastAnUnreadAccount(t *testing.T) {
	for _, waited := range []bool{false, true} {
		goesOnPastAnUnreadAccount(t, waited)
	}
}

func goesOnPastAnUnreadAccount(t *testing.T, waited bool) {
	t.Helper()
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}, profileOf("uhd"): {{1, 2}, {3, 1}}}
	w.state = debrid.ObservedTransfer
	turn(t, w.Sources, w.job(keep.AutoSlot))
	if waited {
		turn(t, w.Sources, w.job("uhd"))
	}
	one := w.Inventories(t.Context())[0]
	w.state, w.items = debrid.ObservedFinished, map[string][]debrid.KeepItem{}
	w.Inventories = func(context.Context) []debrid.KeepInventory {
		left := debrid.KeepInventory{ProviderID: "one", Kind: one.Kind, Fingerprint: one.Fingerprint, CredentialFP: one.CredentialFP, Err: errors.New("down"), Left: true}
		left.Refresh = func(context.Context) debrid.KeepInventory { return left }
		two := one
		two.ProviderID, two.Fingerprint, two.CredentialFP, two.Items = "two", "account two", "cred", w.items
		two.Refresh = func(context.Context) debrid.KeepInventory { return two }
		return []debrid.KeepInventory{left, two}
	}
	turn(t, w.Sources, w.job("uhd"))
	if got := w.has(); !strings.HasSuffix(got, ", 3") {
		t.Errorf("waited %v: they have %s after the adds of %v", waited, got, w.added)
	}
}

// A pack that another version of an episode has, and that nothing lists for this one, is the
// last resort: not before its own search was answered, nor with a look for a source to come.
func TestPackOfAnotherVersionComesLast(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gap   *core.KeepGapError
		takes bool
	}{
		{"nothing is found", nil, true},
		{"nobody answered", &core.KeepGapError{Until: executionTime.Add(30 * time.Minute), Nobody: true, Err: core.ErrSourceUnavailable}, false},
		{"one can be asked again soon", &core.KeepGapError{Until: executionTime.Add(2 * time.Hour), Err: core.ErrSourceUnavailable}, false},
		{"one is gone for long", &core.KeepGapError{Until: executionTime.Add(20 * 24 * time.Hour), Err: core.ErrSourceUnavailable}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPackShow(t, 2, 2)
			w.held()
			w.InstallID, w.Claim = "local", func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
				return debrid.KeepClaim{}, false, nil
			}
			w.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				t.Error("an add")
				return debrid.KeepReceipt{}, errors.New("no")
			}
			key := core.EpisodeKey(2, 1, w.lead)
			w.Version = func(context.Context, *core.Title, core.KeepRound) (core.KeepReview, []string, error) {
				if tc.gap != nil {
					return core.KeepReview{}, nil, tc.gap
				}
				return core.KeepReview{}, nil, nil
			}
			check(t, keep.Service{Store: w.Store}.SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, key, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}))
			row := must(w.Store.Find(t.Context(), key, keep.ScopeTitle, "uhd"))
			j, r := turn(t, w.Sources, must(w.Store.Jobs(t.Context(), row.ID))[0])
			if tc.takes && r.Err != nil {
				t.Error(r.Err)
			}
			if has := w.binding(j).HoldID != 0; has != tc.takes {
				t.Errorf("it has a copy: %v; its job is %s %s", has, j.Status, j.Outcome)
			}
		})
	}
}

// Whoever is searched for beside a version looks for its own copy: a pick, an upgrade and
// what the feeds brought have something else to try, one that follows a download or waits
// for an account has a release, and a version with its copy wants nothing.
func TestWhoIsSearchedForBesides(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "small", "uhd")
	j := w.job(keep.AutoSlot)
	besides := func() (out []string) {
		for _, o := range must(w.Store.Searching(t.Context(), j)) {
			if name := must(w.Store.Get(t.Context(), o.KeepID)).Slot; o.Profile != profileOf(name) {
				t.Errorf("%s has the profile %s", name, o.Profile)
			} else {
				out = append(out, name)
			}
		}
		return out
	}
	later := w.now.Add(5 * time.Hour).UnixMilli()
	for _, c := range []struct {
		set  string
		is   bool
		wake bool // ends its wait
	}{
		{"status='queued'", true, true},
		{"status='waiting',outcome='no-release',wait_until=?,due_at=?", true, true},
		{"status='waiting',outcome='waiting',retry_at=?,due_at=?", true, true},
		{"status='waiting',outcome='unreleased',wait_until=?,due_at=?", false, false},
		{"status='waiting',outcome='adds-off',retry_at=?,due_at=?", false, false},
		{"status='waiting',outcome='adds-off',due_at=0", true, true},
		{"status='waiting',outcome='downloading',due_at=0", false, false},
		{"status='waiting',outcome='account-unreadable',wait_account_fp='a',wait_until=?,due_at=?", false, false},
		{"status='waiting',outcome='selection-stopped',selection_stop='trial',due_at=0", false, false},
		{"status='waiting',outcome='no-release',adds=10,wait_until=?,due_at=?", true, false},
		{"reason='picked'", false, false}, {"kind='upgrade'", false, false}, {"kind='season'", false, false},
		{"status='running'", false, false}, {"status='done'", false, false},
	} {
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='queued',outcome='',kind='retry',reason='',adds=0,wait_account_fp='',selection_stop='',wait_until=0,retry_at=0,due_at=0 WHERE id=?`, w.job("uhd").ID))
		args := slices.Repeat([]any{later}, strings.Count(c.set, "?"))
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET `+c.set+` WHERE id=?`, append(args, w.job("uhd").ID)...))
		want := []string{"small"}
		if c.is {
			want = append(want, "uhd")
		}
		if got := besides(); !slices.Equal(got, want) {
			t.Errorf("%s: %v", c.set, got)
			continue
		}
		if !c.is {
			continue
		}
		woken := must(w.Store.WakeVersions(t.Context(), must(w.Store.Searching(t.Context(), j))[1:]))
		if now := w.job("uhd"); c.wake != (len(woken) == 1 && now.Due(w.now) && woken[0].Revision == now.Revision) {
			t.Errorf("%s: woken %+v, it is %+v", c.set, woken, now)
		}
	}
}

// A person's Search for a film that is not out at home is one search for all versions too,
// also when no source answers: each keeps its request, and they ask together the next time.
func TestSearchOfFilmInVersions(t *testing.T) {
	w := newFilmRun(t)
	ctx, person := t.Context(), keep.Principal{ID: 1, Owner: true}
	check(t, keep.Service{Store: w.Store}.SetVersions(ctx, person, w.key, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}))
	var missing error
	rows := []core.Release{}
	at := time.Time{}
	w.Version = func(_ context.Context, _ *core.Title, q core.KeepRound) (r core.KeepReview, asked []string, _ error) {
		if q.Since.After(at) || !q.Now.Before(at.Add(time.Hour)) {
			*w.searches++
			at, asked = q.Now, slices.Concat(q.Due, q.Beside)
		}
		return core.KeepReview{Eligible: rows, IndexerRows: len(rows)}, asked, missing
	}
	// all lets the time pass until each job waits for longer.
	all := func(after time.Duration) string {
		t.Helper()
		w.now = w.now.Add(after)
		var out []string
		for range 20 {
			out = out[:0]
			for _, version := range []string{keep.AutoSlot, "uhd"} {
				jobs := must(w.Store.Jobs(ctx, must(w.Store.Find(ctx, w.key, keep.ScopeTitle, version)).ID))
				j := jobs[len(jobs)-1]
				if j.Due(w.now) {
					turn(t, w.Sources, j)
					out = nil
					break
				}
				out = append(out, string(j.Outcome))
			}
			if out != nil {
				return strings.Join(out, ", ")
			}
		}
		t.Fatal("no end")
		return ""
	}
	if got := all(0); got != "unreleased, unreleased" || *w.searches != 0 {
		t.Fatalf("kept: %s after %d searches", got, *w.searches)
	}
	w.search()
	for i, tc := range []struct {
		name    string
		after   time.Duration
		missing error
		want    string
	}{
		{"nobody answers", time.Minute, core.ErrSourceUnavailable, "no-release, no-release"},
		{"nor a day later", day, core.ErrSourceUnavailable, "no-release, no-release"},
		{"nothing is there", 2 * day, nil, "no-release, no-release"},
	} {
		missing = tc.missing
		if got := all(tc.after); got != tc.want || *w.searches != i+1 {
			t.Errorf("%s: %s after %d searches, want %s and %d", tc.name, got, *w.searches, tc.want, i+1)
		}
	}
	if got := all(7 * day); *w.searches != 3 {
		t.Errorf("a week later: %s after %d searches", got, *w.searches)
	}
	if all(30 * day); *w.searches != 4 {
		t.Errorf("out at home: %d searches", *w.searches)
	}
}

// A film that waits for its release at home goes on with what a person's search found. What
// its other version has by then is bound for it as well.
func TestWaitingFilmTakesTheCopyThatIsThere(t *testing.T) {
	w := newFilmRun(t)
	items := map[string][]debrid.KeepItem{}
	a := w.Inventories(t.Context())[0]
	a.Items, a.Files = items, func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return []debrid.KeepFile{file("Paper.Harbour.mkv")}, nil
	}
	a.Refresh = func(context.Context) debrid.KeepInventory { return a }
	w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
	service := keep.Service{Store: w.Store}
	check(t, service.SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, w.key, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}))
	job := func(version string) keep.Job {
		k := must(w.Store.Find(t.Context(), w.key, keep.ScopeTitle, version))
		jobs := must(w.Store.Jobs(t.Context(), k.ID))
		return jobs[len(jobs)-1]
	}
	for _, version := range []string{keep.AutoSlot, "uhd"} {
		follow(t, w.Sources, job(version))
	}
	w.search()
	w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrDownloadPaused
	}
	if j := follow(t, w.Sources, job("uhd")); j.Status != keep.JobParked {
		t.Fatalf("it did not come to wait: %+v", j)
	}
	w.answer = func(q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if q.Release.ID == "r000" {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrBlockedHash
		}
		items[q.Release.InfoHash] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	if j := follow(t, w.Sources, job(keep.AutoSlot)); j.Status != keep.JobDone {
		t.Fatalf("the first has none: %+v", j)
	}
	w.now = w.now.Add(7 * time.Hour)
	if j := follow(t, w.Sources, job("uhd")); j.Status != keep.JobDone || bound(t, w.Sources, j) != "r001" || len(w.sent) != 4 {
		t.Errorf("%+v is bound to %q, sent %v", j, bound(t, w.Sources, j), w.sent)
	}
}

package match

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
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
	at       time.Time        // of the last search
	asked    []core.KeepAsker // the versions that it was for
	film     bool             // its releases are of a film
	apart    bool             // no version may ask what another may
	rounds   map[string]int
	tried    int        // the adds that were tried, with those that were refused
	added    []string   // the releases, in the order of their adds
	adding   sync.Mutex // guards added while the loop runs (hasAdded)
	add      func(core.Release) error
	state    debrid.ObservedState // of what is added
	items    map[string][]debrid.KeepItem
	extra    []core.Release    // after every list
	vain     *runner.Vain      // if not nil, what bounds the searches
	between  func()            // between two turns of a round
	may      map[string]string // the sources of each profile, a letter for one; empty: all have the same
	open     string            // those that were asked last
	creds    map[string]string // of the accounts that have another one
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
		check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: w.credOf(id), InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: claim, CachedOnly: !q.Download}))
		w.adding.Lock()
		w.added = append(w.added, q.Release.ID)
		w.adding.Unlock()
		w.items[q.Release.InfoHash] = []debrid.KeepItem{{ID: "item " + q.Release.ID, State: w.state}}
		outcome := debrid.KeepReady
		if w.state != debrid.ObservedFinished {
			outcome = debrid.KeepPending
		}
		return debrid.KeepReceipt{Sent: true, Outcome: outcome, ItemID: "item " + q.Release.ID, ClaimID: claim, Origin: "created", Proof: "strong"}, nil
	}
	w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return nil, errors.New("a search for one version")
	}
	w.Version = w.version
	w.RankHeld = func(_ context.Context, _ *core.Title, as core.KeepAsker, held []core.Release) ([]core.Release, error) {
		return slices.DeleteFunc(slices.Clone(held), func(r core.Release) bool {
			return !slices.ContainsFunc(w.lists[as.Profile], func(l ranked) bool { return rankedHash(l.n) == r.TorrentInfoHash() })
		}), nil
	}
	w.Usenet = &Usenet{Set: func() string { return "" }, SameQuality: func(profile string, a, b core.Release) bool {
		step := func(r core.Release) int {
			i := slices.IndexFunc(w.lists[profile], func(l ranked) bool { return w.release(l.n).ID == r.ID })
			if i < 0 {
				return 0
			}
			return w.lists[profile][i].step
		}
		return step(a) == step(b)
	}}
	w.Offered = func(_ context.Context, _ *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
		return []core.Release{r}, nil
	}
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='cancelled',owner_node='',lease_until=0,due_at=NULL`))
	want := make([]keep.Version, len(names))
	for i, name := range names {
		want[i] = keep.Version{ID: name, Profile: profileOf(name)}
	}
	check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, want, nil))
	w.search()
	return w
}

// credOf is the credential of an account.
func (w *manyVersions) credOf(id string) string { return cmp.Or(w.creds[id], "cred") }

// version is what the resolver does for a version (ReviewVersionForKeep).
func (w *manyVersions) version(ctx context.Context, title *core.Title, q core.KeepRound) (out core.KeepAnswer, err error) {
	_, err = w.read(ctx, title, q.KeepAsker)
	var gap *core.KeepGapError
	if errors.As(err, &gap); q.Since.After(w.at) || !q.Now.Before(w.at.Add(time.Hour)) || !slices.Contains(w.asked, q.KeepAsker) || gap != nil && !q.Now.Before(gap.Until) {
		if q.Held {
			return out, core.ErrKeepRoundOver
		}
		for _, v := range q.Due {
			out.Serves = append(out.Serves, v.KeepAsker)
		}
		for _, v := range q.Beside {
			if !w.apart {
				out.Serves = append(out.Serves, v.KeepAsker)
			}
		}
		if w.may != nil {
			w.open = w.may[q.Profile]
			for _, v := range q.Due {
				w.open += w.may[v.Profile]
			}
			out.Serves = slices.DeleteFunc(out.Serves, func(as core.KeepAsker) bool { return strings.Trim(w.may[as.Profile], w.open) != "" })
		}
		w.searches++
		w.at, w.asked = q.Now, append([]core.KeepAsker{q.KeepAsker}, out.Serves...)
		for _, as := range w.asked {
			w.rounds[as.Profile]++
		}
		out.Asked, out.Read = true, w.read
	}
	out.KeepReview, err = w.read(ctx, title, q.KeepAsker)
	return out, err
}

// read is the answer that is there, for one version.
func (w *manyVersions) read(_ context.Context, _ *core.Title, as core.KeepAsker) (r core.KeepReview, err error) {
	if !slices.Contains(w.asked, as) {
		return r, core.ErrKeepRoundOver
	}
	if missing := w.missing[as.Profile]; missing != nil {
		err = missing(w.at)
	}
	for _, l := range w.lists[as.Profile] {
		r.Eligible, r.Steps = append(r.Eligible, w.release(l.n)), append(r.Steps, l.step)
	}
	for _, e := range w.extra {
		r.Eligible, r.Steps = append(r.Eligible, e), append(r.Steps, 0)
	}
	return r, err
}

// askedFor are the profiles that the last search was for, in order.
func (w *manyVersions) askedFor() (of []string) {
	for _, as := range w.asked {
		of = append(of, as.Profile)
	}
	slices.Sort(of)
	return of
}

func profileOf(name string) string { return "profile " + name }

func (w *manyVersions) service() keep.Service {
	return keep.Service{Store: w.Store, StoredTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) { return &core.Title{Key: key}, nil },
		Target: func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
			return core.KeepTarget{State: core.KeepTargetBelow}, nil
		}}
}

func (w *manyVersions) release(n int) core.Release {
	r := rankedRows(n + 1)[n]
	r.Name = fmt.Sprintf("Signal.S01E02.%d", n)
	if w.film {
		r.Name, r.Target = fmt.Sprintf("The.Signal.1999.1080p.WEB-%d", n), nil
	}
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
		var next *keep.Job // those in line go by that, after the others
		for _, name := range w.names {
			j := w.job(name)
			if j.Status == keep.JobQueued || j.Status == keep.JobParked && j.Park == "" && !goesAt(w.T, w.Sources, j).After(w.now) {
				if next == nil || next.InLine() && (!j.InLine() || j.Before(*next)) {
					next = &j
				}
			}
		}
		if next == nil {
			return
		}
		w.runs(*next)
	}
	for _, name := range w.names {
		w.Logf("%s: %+v", name, w.job(name))
	}
	w.Fatal("no end")
}

// runs has j take its turn, and then those that its search was for as well.
func (w *manyVersions) runs(j keep.Job) {
	w.Helper()
	_, r := turnIn(w.Context(), w.T, w.Sources, j, w.vain, nil)
	defer w.vain.Over(r.Round)
	if r.Round == nil {
		return
	}
	for _, o := range r.Round.Versions {
		if w.between != nil {
			w.between()
		}
		turnIn(w.Context(), w.T, w.Sources, must(w.Store.Job(w.Context(), o.ID)), nil, r.Round)
	}
}

// next goes on to when the first of the jobs is due.
func (w *manyVersions) next() {
	w.Helper()
	var at time.Time
	for _, name := range w.names {
		if j := w.job(name); j.Status == keep.JobParked {
			at = sooner(at, goesAt(w.T, w.Sources, j))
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
			if hash, ok := strings.CutPrefix(b.ReleaseID, "vault-bt:"); ok { // taken over from another
				says = fmt.Sprint(must(strconv.ParseInt(hash, 16, 64)) - 1)
			}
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
	if want := []string{profileOf(keep.AutoSlot), profileOf("small"), profileOf("uhd")}; !slices.Equal(w.askedFor(), want) {
		t.Errorf("searched for %q", w.asked)
	}
}

// A title with one version is searched for as ever: what is there for several is not asked.
func TestOneVersionSearchesAsEver(t *testing.T) {
	w := newVersions(t, keep.AutoSlot)
	w.Version = func(context.Context, *core.Title, core.KeepRound) (core.KeepAnswer, error) {
		t.Error("a search for several")
		return core.KeepAnswer{}, nil
	}
	w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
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
		{ID: keep.AutoSlot, Profile: profileOf(keep.AutoSlot)}, {ID: "small", Profile: profileOf("small")}, {ID: "uhd", Profile: profileOf("uhd")}, {ID: "xl", Profile: profileOf("xl")}}, nil))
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
			check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, []keep.Version{{ID: keep.AutoSlot, Profile: profileOf(keep.AutoSlot)}, {ID: "uhd", Profile: "other"}}, nil))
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
		w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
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

// Two versions with one profile can have other sources: each is searched for as the version that
// it is, and what comes of the one is no answer for the other, also in the same turn of the loop.
func TestVersionsWithOneProfile(t *testing.T) {
	for _, tc := range []struct {
		first, uhd []ranked
		added      string
	}{{nil, []ranked{{2, 1}}, "[] [2]"}, {[]ranked{{1, 1}}, nil, "[1] [1]"}, {[]ranked{{1, 1}}, []ranked{{2, 1}}, "[1] [1 2]"}} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		same := profileOf(keep.AutoSlot)
		check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, []keep.Version{{ID: keep.AutoSlot, Profile: same}, {ID: "uhd", Profile: same}}, nil))
		w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
			if want := core.KeepAskerFor(map[string]string{"": keep.AutoSlot}[q.Version]+q.Version, same); q.KeepAsker != want {
				t.Errorf("searched for %+v, want %+v", q.KeepAsker, want)
			}
			var r core.KeepAnswer
			for _, l := range map[string][]ranked{"": tc.first, "uhd": tc.uhd}[q.Version] {
				r.Eligible, r.Steps = append(r.Eligible, w.release(l.n)), append(r.Steps, l.step)
			}
			return r, nil
		}
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET keep_revision=(SELECT k.revision FROM keep_titles k WHERE k.id=keep_id)`))
		pass := remembers(w.Sources).NewPass()
		var got []string
		for _, name := range w.names {
			if r := pass.Run(t.Context(), leaseJob(t, w.Sources, w.job(name))); r.Release != nil {
				r.Release()
			}
			var added []string
			for _, id := range w.added {
				added = append(added, strings.TrimLeft(strings.TrimPrefix(id, "r"), "0"))
			}
			got = append(got, fmt.Sprint(added))
		}
		if strings.Join(got, " ") != tc.added {
			t.Errorf("the first has %v, the other %v: added %v, want %s", tc.first, tc.uhd, got, tc.added)
		}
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

// A version waits for no download of another one that a person blocks meanwhile. The other,
// whose add that is, follows it to its end.
func TestVersionWaitsForNothingBlocked(t *testing.T) {
	target := core.ReleaseTarget{Season: 1, Episode: 2}
	one := core.TargetReleaseID("pack", target)
	for _, tc := range []struct {
		name  string
		block func(*resolver.Service, string) error // of the torrent
		stays bool
	}{
		{"nothing", func(*resolver.Service, string) error { return nil }, true},
		{"the torrent", blockAll("vault-bt:%s"), false},
		{"its episode", blockAll(""), false},
		{"another episode", blockAll("vault-bt:%s", core.ReleaseTarget{Season: 1, Episode: 3}), true},
		{"the pack, by its ID", blockAll("pack"), false},
		{"the episode, by its ID", blockAll(one), false},
	} {
		for _, no := range []bool{false, true} { // what it noted last of the torrent is an account's no
			t.Run(fmt.Sprintf("%s/no %t", tc.name, no), func(t *testing.T) {
				w := newVersions(t, keep.AutoSlot, "uhd")
				w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}, profileOf("uhd"): {{1, 2}, {3, 1}}}
				version := w.Version
				w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
					r, err := version(ctx, title, q)
					for i := range r.Eligible {
						if r.Eligible[i].InfoHash == w.release(1).InfoHash {
							r.Eligible[i].ID, r.Eligible[i].Target = one, &core.ReleaseTarget{PackID: "pack", Season: 1, Episode: 2}
						}
					}
					return r, err
				}
				w.state = debrid.ObservedTransfer
				turn(t, w.Sources, w.job(keep.AutoSlot))
				turn(t, w.Sources, w.job("uhd"))
				w.is("waiting downloading, waiting downloading", 1, 1)
				s := resolver.New(nil, nil, store.OpenTest(t), config.Defaults(t.TempDir()), resolver.Options{})
				defer s.Close()
				check(t, tc.block(s, w.release(1).InfoHash))
				w.Store.SetRepairs(keep.RepairEnv{Refused: func(key core.RatingKey, r core.Release, chosen time.Time) bool {
					// The key of an episode need not say its number.
					if r.Target == nil || r.Target.Season != 1 || r.Target.Episode != 2 {
						t.Errorf("asked about %q without its episode", r.ID)
					}
					return s.KeptRefused(key, r, chosen)
				}})
				if no {
					noted := []keep.Attempt{{ReleaseID: one, Outcome: "failed", Content: w.release(1).InfoHash, Account: "another user", No: keep.NoUncached, Counted: true}}
					must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET adds=1,attempts=? WHERE id=?`, string(must(json.Marshal(noted))), w.job("uhd").ID))
				}
				w.now = w.now.Add(time.Hour)
				turn(t, w.Sources, w.job("uhd"))
				if j := w.job("uhd"); len(w.added) == 1 && !goesAt(t, w.Sources, j).After(w.now) {
					turn(t, w.Sources, j) // at once
				}
				if stays := len(w.added) == 1; stays != tc.stays || !stays && w.added[1] != w.release(3).ID {
					t.Errorf("the adds of %v, %s", w.added, w.has())
				}
			})
		}
	}
}

// blockAll blocks a release for all titles by an ID with the torrent's hash in it, "" for the
// library's own of the episode; of is another episode.
func blockAll(id string, of ...core.ReleaseTarget) func(*resolver.Service, string) error {
	return func(s *resolver.Service, hash string) error {
		id := strings.Replace(id, "%s", hash, 1)
		if id == "" {
			id = core.TargetReleaseID("vault-bt:"+hash, core.ReleaseTarget{Season: 1, Episode: 2})
		}
		for _, t := range of {
			id = core.TargetReleaseID(id, t)
		}
		_, err := s.Block(context.Background(), resolver.BlockRequest{ReleaseID: id}, "no")
		return err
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

// What another version has and a person blocks since is no offer: the next of its own list
// is got.
func TestBlockedCopyOfAnotherVersion(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{2, 1}}, profileOf("uhd"): {{2, 2}, {1, 1}}}
		turn(t, w.Sources, w.job(keep.AutoSlot))
		w.Store.SetRepairs(keep.RepairEnv{Refused: func(title core.RatingKey, r core.Release, _ time.Time) bool {
			return blocked && title == episode.Key && r.TorrentInfoHash() == w.release(2).TorrentInfoHash()
		}})
		w.work()
		if blocked {
			w.is("2, 1", 1, 2)
		} else {
			w.is("2, 2", 1, 1)
		}
	}
}

// A block is about the release, and a loss about the version that had it: two versions with
// one copy lose it both, are searched for once, and get another with one add. One that has a
// copy of its own keeps that.
func TestBlockedCopyOfTwoVersions(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd", "sd")
	w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{2, 1}, {1, 1}}, profileOf("uhd"): {{2, 2}, {1, 1}}, profileOf("sd"): {{3, 1}}}
	w.work()
	w.is("2, 2, 3", 1, 2)
	w.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
		return r.TorrentInfoHash() == w.release(2).TorrentInfoHash()
	}})
	if _, more, err := w.Store.CompareRefused(t.Context(), 0); err != nil || more {
		t.Fatal(more, err)
	}
	for _, name := range w.names {
		row := w.row(name)
		if none := must(w.Store.HasNoCopy(t.Context(), row.ID, row.TitleKey)); none != (name != "sd") {
			t.Errorf("%q has no copy: %v", name, none)
		}
	}
	w.now = w.now.Add(2 * time.Hour) // what was found is asked for anew
	w.search()
	w.work()
	w.is("1, 1, 3", 2, 3)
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
// account that cannot be read any more. The second does not begin to wait for that and goes on
// to its next release at once. If it waits already it goes on with that, for nobody knows that
// the add is over.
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
	if got := w.has(); waited != (len(w.added) == 1) || !waited && !strings.HasSuffix(got, ", 3") {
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
		{"nothing is found, and it is blocked", nil, false},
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
			w.Store.SetRepairs(keep.RepairEnv{Refused: func(core.RatingKey, core.Release, time.Time) bool { return strings.HasSuffix(tc.name, "blocked") }})
			w.Version = func(context.Context, *core.Title, core.KeepRound) (core.KeepAnswer, error) {
				if tc.gap != nil {
					return core.KeepAnswer{Asked: true}, tc.gap
				}
				return core.KeepAnswer{Asked: true}, nil
			}
			check(t, keep.Service{Store: w.Store}.SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, key, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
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

// Whoever is searched for beside a version looks for its own copy, or for a better one because
// a person asked: a pick and what the feeds brought have something else to try, one that
// follows a download has a release, and a version with its copy wants nothing. One that waits for
// an account is there.
func TestWhoIsSearchedForBesides(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "small", "uhd")
	w.lists[profileOf("uhd")] = []ranked{{1, 1}} // one that has a copy, for a better one is looked for then
	w.better()
	j := w.job(keep.AutoSlot)
	besides := func() (out []string) {
		for _, o := range must(w.Store.Searching(t.Context(), j)) {
			if name := must(w.Store.Get(t.Context(), o.KeepID)).Slot; o.As != core.KeepAskerFor(name, profileOf(name)) {
				t.Errorf("%s is searched for as %+v", name, o.As)
			} else {
				out = append(out, name)
			}
		}
		return out
	}
	later := w.now.Add(5 * time.Hour).UnixMilli()
	for _, c := range []struct {
		set string
		is  bool
	}{
		{"status='queued'", true},
		{"status='waiting',outcome='no-release',wait_until=?,due_at=?", true},
		{"status='waiting',outcome='waiting',retry_at=?,due_at=?", true},
		{"status='waiting',outcome='unreleased',wait_until=?,due_at=?", false},
		{"status='waiting',outcome='adds-off',retry_at=?,due_at=?", false},
		{"status='waiting',outcome='adds-off',due_at=0", true},
		{"status='waiting',outcome='downloading',due_at=0", false},
		{"status='waiting',outcome='waiting',wait_account_fp='a',wait_need='add',wait_until=?,due_at=?", true},
		{"status='waiting',outcome='waited-too-long',wait_account_fp='a',wait_until=?,due_at=?", true},
		{"status='waiting',outcome='waiting',reason='account-unreadable',wait_account_fp='a',wait_until=?,due_at=?", false},
		{"status='waiting',outcome='account-unreadable',wait_account_fp='a',wait_until=?,due_at=?", false},
		{"status='waiting',outcome='selection-stopped',selection_stop='trial',due_at=0", false},
		{"status='waiting',outcome='no-release',adds=10,wait_until=?,due_at=?", false},
		{"reason='picked'", false}, {"kind='season'", false},
		{"kind='upgrade',batch=''", false},                                                            // of the feeds: it has its release
		{"kind='upgrade',batch='press'", true},                                                        // a person's looks for one
		{"kind='upgrade',batch='press',resume_release='{\"answer\":[]}'", false},                      // and has looked
		{"kind='upgrade',batch='press',status='waiting',outcome='downloading',due_at=0", false},       // or follows its add
		{"kind='upgrade',batch='press',status='waiting',outcome='waiting',retry_at=?,due_at=?", true}, // no source answered
		{"kind='upgrade',batch='press',status='waiting',outcome='waiting',reason='waiting for a free slot',wait_account_fp='a',wait_until=?,due_at=?", true},
		{"kind='upgrade',batch='press',adds=3", false},
		{"status='running'", false}, {"status='done'", false},
	} {
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='queued',outcome='',kind='retry',batch='b',resume_release='',reason='',adds=0,wait_account_fp='',wait_need='',selection_stop='',wait_until=0,retry_at=0,due_at=0,binding_revision=(SELECT b.revision FROM keep_bindings b WHERE b.keep_id=keep_jobs.keep_id) WHERE id=?`, w.job("uhd").ID))
		args := slices.Repeat([]any{later}, strings.Count(c.set, "?"))
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET `+c.set+` WHERE id=?`, append(args, w.job("uhd").ID)...))
		want := []string{"small"}
		if c.is {
			want = append(want, "uhd")
		}
		if got := besides(); !slices.Equal(got, want) {
			t.Errorf("%s: %v", c.set, got)
		}
	}
}

// A person's Search for a film that is not out at home is one search for all versions too,
// also when no source answers: each keeps its request, and they ask together the next time.
func TestSearchOfFilmInVersions(t *testing.T) {
	w := newFilmRun(t)
	ctx, person := t.Context(), keep.Principal{ID: 1, Owner: true}
	check(t, keep.Service{Store: w.Store}.SetVersions(ctx, person, w.key, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
	var missing error
	rows := []core.Release{}
	at := time.Time{}
	w.Version = func(_ context.Context, _ *core.Title, q core.KeepRound) (r core.KeepAnswer, _ error) {
		if q.Since.After(at) || !q.Now.Before(at.Add(time.Hour)) {
			*w.searches++
			at, r.Asked = q.Now, true
		}
		r.KeepReview = core.KeepReview{Eligible: rows, IndexerRows: len(rows)}
		return r, missing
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
	check(t, service.SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, w.key, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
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
	// The first one has waited longer, so it is its turn when the account takes adds again.
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET waiting_since=? WHERE id=?`, w.now.Add(-time.Hour).UnixMilli(), job(keep.AutoSlot).ID))
	w.now = w.now.Add(time.Minute)
	if j := follow(t, w.Sources, job(keep.AutoSlot)); j.Status != keep.JobDone {
		t.Fatalf("the first has none: %+v", j)
	}
	w.now = w.now.Add(7 * time.Hour)
	if j := follow(t, w.Sources, job("uhd")); j.Status != keep.JobDone || bound(t, w.Sources, j) != "r001" || len(w.sent) != 4 {
		t.Errorf("%+v is bound to %q, sent %v", j, bound(t, w.Sources, j), w.sent)
	}
}

// With two accounts, whatever they say to a version's better release: what another version
// has is taken over once none of them can take that now. It asks no account, and it is
// there also for a search that has used its ten adds.
func TestTakesOverBesideTwoAccounts(t *testing.T) {
	no, free := says(true, core.ErrNotCached), says(true, nil)
	for _, tc := range []struct {
		name     string
		one, two func() (bool, error)
		full     map[string]time.Duration // known to have no room for so long
		spent    bool
		sent     string
		has      string // else 1 for each
	}{
		{name: "both say no", one: no, two: no, sent: "one two"},
		{name: "one says no, the other is paused", one: no, two: says(false, until(executionTime.Add(48*time.Hour), core.ErrDownloadPaused)), sent: "one"},
		{name: "one says no, the other has used its allowance", one: no, two: says(false, until(executionTime.Add(48*time.Hour), core.ErrWaitingForSlot)), sent: "one"},
		{name: "one says no, the other cannot be read", one: no, two: says(false, core.ErrDebridAuth), sent: "one"},
		{name: "one says no, the other is full", one: no, two: free, full: map[string]time.Duration{"two": 48 * time.Hour}, sent: "one"},
		{name: "both are paused", one: says(false, until(executionTime.Add(48*time.Hour), core.ErrDownloadPaused)), two: says(false, until(executionTime.Add(40*time.Hour), core.ErrDownloadPaused))},
		{name: "both give no answer", one: says(false, debrid.ErrTransport), two: says(false, debrid.ErrTransport)},
		{name: "only the first is paused", one: says(false, until(executionTime.Add(48*time.Hour), core.ErrDownloadPaused)), two: free, sent: "two", has: "1, waiting downloading"},
		{name: "only the first gives no answer", one: says(false, debrid.ErrTransport), two: free, sent: "two", has: "1, waiting downloading"},
		{name: "both refuse it before an add", one: says(false, core.ErrNotCached), two: says(false, core.ErrNotCached)},
		{name: "the first has room soon", one: free, two: free, full: map[string]time.Duration{"one": 10 * time.Minute}},
		{name: "both are full", one: free, two: free, full: map[string]time.Duration{"one": 48 * time.Hour, "two": 48 * time.Hour}},
		{name: "ten adds are used", one: free, two: free, spent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists[profileOf(keep.AutoSlot)] = []ranked{{1, 1}}
			w.work()
			w.is("1, waiting no-release", 1, 1)
			h := newHousehold(t, &w.Sources, "one", "two")
			h.items = map[string]map[string][]debrid.KeepItem{"one": w.items}
			w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
			h.answer["one"], h.answer["two"] = tc.one, tc.two
			w.lists[profileOf("uhd")] = []ranked{{3, 2}, {1, 1}}
			w.next()
			for id, d := range tc.full {
				h.known(id, w.now.Add(d))
			}
			if tc.spent {
				usedTen(w, "uhd", "one user")
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_routes SET account_fp='one user'`)) // it was that account all along
			}
			w.work()
			if got := w.has(); got != cmp.Or(tc.has, "1, 1") || strings.Join(h.sent, " ") != tc.sent {
				t.Errorf("they have %s, sent to %v: %+v", got, h.sent, w.job("uhd"))
			}
		})
	}
}

// usedTen has the version's search have used its ten adds, all of them stalled at account.
func usedTen(w *manyVersions, name, account string) {
	w.Helper()
	var tried []keep.Attempt
	for i := range keep.FirstTries {
		tried = append(tried, keep.Attempt{ReleaseID: fmt.Sprintf("r%03d", 20+i), Outcome: "stalled", Content: rankedHash(20 + i), Account: account, Counted: true, Until: w.now.Add(time.Hour).UnixMilli()})
	}
	must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_jobs SET adds=?,attempts=? WHERE id=?`, keep.FirstTries, string(must(json.Marshal(tried))), w.job(name).ID))
}

// What an account said to a release is about the release: the other version of the title
// does not ask it again while that counts. It asks the account that was not asked, and only
// one of the two versions adds the torrent there. The other takes that over.
func TestANoIsForEveryVersion(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd")
	h := newHousehold(t, &w.Sources, "one", "two")
	h.items = map[string]map[string][]debrid.KeepItem{"one": {}, "two": {}}
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
	h.answer["one"] = says(true, core.ErrNotCached)
	h.known("two", w.now.Add(2*time.Hour))
	w.lists[profileOf(keep.AutoSlot)], w.lists[profileOf("uhd")] = []ranked{{1, 1}}, []ranked{{1, 1}}
	start := w.now
	for w.now.Sub(start) < 4*time.Hour {
		w.work()
		if len(h.sent) == 2 {
			break
		}
		w.next()
	}
	if at := w.now.Sub(start); !slices.Equal(h.sent, []string{"one", "two"}) || at < 2*time.Hour || at > 2*time.Hour+time.Minute {
		t.Fatalf("after %s sent to %v", w.now.Sub(start), h.sent)
	}
	for _, name := range w.names {
		if j := w.job(name); j.Outcome != keep.JobDownloading || j.Adds > 1 {
			t.Errorf("%s: %+v", name, j)
		}
	}
}

// Another version's add of the torrent runs on an account that cannot be read. A search
// that has used its ten tries does not wait for that.
func TestTenUsedBesideAnotherVersionsAdd(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists[profileOf(keep.AutoSlot)] = []ranked{{1, 1}}
	w.state = debrid.ObservedTransfer
	w.work()
	h := newHousehold(t, &w.Sources, "one", "two")
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_dispatches SET account_fp='one user',credential_fp='one cred'`))
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
	h.stands("one", lapsedOne)
	w.lists[profileOf("uhd")] = []ranked{{1, 1}}
	var tried []keep.Attempt
	for i := range keep.FirstTries {
		tried = append(tried, keep.Attempt{ReleaseID: fmt.Sprintf("r%03d", 20+i), Outcome: "stalled", Content: rankedHash(20 + i), Account: "two user", Counted: true, Until: w.now.Add(keep.HeldFor).UnixMilli()})
	}
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET adds=?,attempts=?,wait_until=0,retry_at=0,due_at=0 WHERE id=?`, keep.FirstTries, string(must(json.Marshal(tried))), w.job("uhd").ID))
	w.runs(w.job("uhd"))
	if j := w.job("uhd"); j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || len(h.sent) != 0 {
		t.Errorf("sent to %v: %+v", h.sent, j)
	}
}

// No word of an account ends the walk of a version while another one has a finished copy
// that it may take: it has that at once, whoever says what, whether it was known before or
// is learned in this step. Without such a copy it waits as ever. An NZB is not asked for
// while an account that cannot be read may have the title.
func TestNoWordKeepsAVersionFromACopy(t *testing.T) {
	var stays error
	for _, err := range debrid.KeepPreSendErrors() {
		if debrid.KeepTrialStays(err) {
			stays = err
		}
	}
	later := func(why error) error { return until(executionTime.Add(48*time.Hour), why) }
	for _, tc := range []struct {
		name string
		says func() (bool, error)
		is   func(h *household, w *manyVersions, id string) // is known before
		read bool                                           // it cannot be
		nzb  bool                                           // that has its turn
	}{
		{name: "no", says: says(true, core.ErrNotCached), nzb: true},
		{name: "full", says: says(true, core.ErrDownloadLimit), is: func(h *household, w *manyVersions, id string) { h.known(id, w.now.Add(48*time.Hour)) }, nzb: true},
		{name: "room soon", is: func(h *household, w *manyVersions, id string) { h.known(id, w.now.Add(10*time.Minute)) }, nzb: true},
		{name: "paused", says: says(false, later(core.ErrDownloadPaused)), nzb: true},
		{name: "allowance used", says: says(false, later(core.ErrWaitingForSlot)), nzb: true},
		{name: "no answer", says: says(false, debrid.ErrTransport), nzb: true},
		{name: "unread", says: says(false, core.ErrDebridAuth), is: func(h *household, _ *manyVersions, id string) { h.stands(id, lapsedOne) }, read: true},
		{name: "takes none", says: says(false, debrid.ErrKeepAddsOff), is: func(h *household, _ *manyVersions, id string) { h.noAdds[id] = true }, nzb: true},
		{name: "a trial would stay", says: says(false, stays)},
		{name: "refused before an add", says: says(false, core.ErrNotCached), nzb: true},
		{name: "the ten are used", says: says(false, keep.ErrSendsSpent), is: func(_ *household, w *manyVersions, _ string) { usedTen(w, "uhd", "one user") }},
	} {
		for _, accounts := range [][]string{{"one"}, {"one", "two"}} {
			for _, before := range []bool{false, true} {
				for _, copied := range []bool{false, true} {
					for _, other := range []bool{false, true} {
						if before && tc.is == nil || !before && tc.says == nil { // it can only be the other
							continue
						}
						t.Run(fmt.Sprintf("%s/%d accounts/before %t/copy %t/nzb %t", tc.name, len(accounts), before, copied, other), func(t *testing.T) {
							w := newVersions(t, keep.AutoSlot, "uhd")
							w.lists[profileOf(keep.AutoSlot)] = []ranked{{1, 1}}
							w.work()
							w.is("1, waiting no-release", 1, 1)
							h := newHousehold(t, &w.Sources, accounts...)
							h.items = map[string]map[string][]debrid.KeepItem{"one": w.items}
							must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_routes SET account_fp='one user'`)) // it was that account all along
							w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
							add := w.Add
							var n *news
							if other {
								n = usenet(t, &w.Sources, map[string]upload{"a": {verdict: core.CopyMissing}})
								w.Add = add
								w.extra = []core.Release{nzbRow("a", 720)}
							}
							w.lists[profileOf("uhd")] = []ranked{{3, 2}, {4, 2}}
							if copied {
								w.lists[profileOf("uhd")] = append(w.lists[profileOf("uhd")], ranked{1, 1})
							}
							w.next()
							for _, id := range accounts {
								if h.answer[id] = tc.says; before {
									tc.is(h, w, id)
								}
							}
							at := w.now
							w.work()
							if copied {
								if got := w.has(); got != "1, 1" || !w.now.Equal(at) {
									t.Errorf("they have %s, sent to %v: %+v", got, h.sent, w.job("uhd"))
								}
							} else if got := w.job("uhd"); got.Status == keep.JobDone || got.Status == keep.JobParked && !got.WaitUntil.After(w.now) && !got.RetryAt.After(w.now) {
								t.Errorf("without a copy: %+v", got)
							}
							if other && tc.read && len(n.fetched) != 0 {
								t.Errorf("%v was asked for beside an account that cannot be read", n.fetched)
							}
							if other && tc.nzb && !copied && len(n.fetched) == 0 {
								t.Errorf("the NZB had no turn: %+v", w.job("uhd"))
							}
						})
					}
				}
			}
		}
	}
}

// While another version downloads a torrent, one that has had to do with it asks its
// sources nothing, whatever it noted of that torrent last. It takes the copy once that is
// there.
func TestFollowsWhateverItNoted(t *testing.T) {
	for _, tc := range []struct {
		name string
		had  *keep.Attempt
	}{
		{"nothing before", nil},
		{"an account said no", &keep.Attempt{Outcome: "failed", Account: "one user", No: keep.NoUncached, Counted: true}},
		{"it stalled on an account", &keep.Attempt{Outcome: "stalled", Account: "one user", Counted: true}},
		{"refused", &keep.Attempt{Outcome: "refused"}},
		{"held", &keep.Attempt{Outcome: "held", Until: executionTime.Add(48 * time.Hour).UnixMilli()}},
	} {
		for _, listed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/listed %t", tc.name, listed), func(t *testing.T) {
				w := newVersions(t, keep.AutoSlot, "uhd")
				h := newHousehold(t, &w.Sources, "one", "two")
				h.items = map[string]map[string][]debrid.KeepItem{"two": {}}
				w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
				h.answer["one"] = says(false, core.ErrNotCached)
				w.lists[profileOf(keep.AutoSlot)], w.lists[profileOf("uhd")] = []ranked{{1, 1}, {5, 1}}, []ranked{{1, 1}}
				hash := w.release(1).TorrentInfoHash()
				if tc.had != nil {
					a := *tc.had
					a.ReleaseID, a.Content = w.release(1).ID, hash
					adds := 0
					if a.Counted {
						adds = 1
					}
					must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET adds=?,attempts=? WHERE id=?`, adds, string(must(json.Marshal([]keep.Attempt{a}))), w.job(keep.AutoSlot).ID))
				}
				turn(t, w.Sources, w.job("uhd"))
				h.took(w.job("uhd"), "two")
				if listed {
					h.items["two"][hash] = []debrid.KeepItem{{ID: "item claim 2", State: debrid.ObservedTransfer}}
				}
				turn(t, w.Sources, w.job(keep.AutoSlot))
				searches := w.searches
				for hour := range 8 {
					w.now = w.now.Add(time.Hour)
					if j, _ := turn(t, w.Sources, w.job(keep.AutoSlot)); w.searches != searches || j.Outcome != keep.JobDownloading {
						t.Fatalf("after %d hours %d searches more: %+v", hour+1, w.searches-searches, j)
					}
				}
				if len(h.sent) != 1 {
					t.Errorf("sent to %v", h.sent)
				}
			})
		}
	}
}

// An account that cannot be read keeps a version from being added, and not from following
// what another version gets on one that can. That is no better copy though if the files of a
// higher one could not be read. With nothing to take or to follow it waits for the account.
// After its ten tries it does neither: it takes a copy that is there, or ends.
func TestFollowsBesideAnUnreadAccount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		is    func(h *household, w *manyVersions)
		waits bool // for the account
		ends  keep.JobStatus
	}{
		{"it is on its way", func(*household, *manyVersions) {}, false, ""},
		{"and on the list", func(h *household, w *manyVersions) {
			h.items["two"][w.release(1).TorrentInfoHash()] = []debrid.KeepItem{{ID: "item claim 1", State: debrid.ObservedTransfer}}
		}, false, ""},
		{"the ten are used", func(_ *household, w *manyVersions) { usedTen(w, keep.AutoSlot, "two user") }, false, keep.JobFailed},
		{"a higher one has no files to read", func(h *household, w *manyVersions) {
			h.items["two"][w.release(5).TorrentInfoHash()] = []debrid.KeepItem{{ID: "no files", State: debrid.ObservedFinished}}
		}, true, ""},
		{"it is gone", func(h *household, w *manyVersions) { w.lists[profileOf("uhd")] = nil }, true, ""},
		{"it is gone, and the ten are used", func(h *household, w *manyVersions) {
			w.lists[profileOf("uhd")] = nil
			usedTen(w, keep.AutoSlot, "two user")
		}, true, keep.JobDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			h := newHousehold(t, &w.Sources, "one", "two")
			h.items = map[string]map[string][]debrid.KeepItem{"two": {}}
			w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
			w.lists[profileOf(keep.AutoSlot)], w.lists[profileOf("uhd")] = []ranked{{5, 2}, {1, 1}}, []ranked{{1, 1}}
			h.answer["one"] = says(false, core.ErrNotCached)
			turn(t, w.Sources, w.job("uhd"))
			h.took(w.job("uhd"), "two")
			tc.is(h, w)
			if w.lists[profileOf("uhd")] == nil { // the other has the torrent, and it is on no account now
				h.items["two"] = w.items
				w.items[w.release(1).TorrentInfoHash()] = []debrid.KeepItem{{ID: "item claim 1", State: debrid.ObservedFinished}}
				w.now = w.now.Add(time.Hour)
				turn(t, w.Sources, w.job("uhd"))
				if got := w.job("uhd"); got.Status != keep.JobDone {
					t.Fatalf("the other version: %+v", got)
				}
				h.items["two"] = nil
			}
			accounts := w.Inventories
			w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				out := accounts(ctx)
				out[0].Err = debrid.ErrListIncomplete
				for i := range out {
					a := out[i]
					files := a.Files
					a.Files = func(ctx context.Context, hash, id string) ([]debrid.KeepFile, error) {
						if id == "no files" {
							return nil, debrid.ErrTransport
						}
						return files(ctx, hash, id)
					}
					a.Refresh = func(context.Context) debrid.KeepInventory { return a }
					out[i] = a
				}
				return out
			}
			sent := len(h.sent)
			j, _ := turn(t, w.Sources, w.job(keep.AutoSlot))
			if tc.ends != "" {
				if j.Status != tc.ends || len(h.sent) != sent {
					t.Errorf("with no try left: sent to %v, %+v", h.sent, j)
				}
				return
			}
			if waits := j.Reason == keep.ReasonAccountUnreadable && j.Outcome == keep.JobWaiting; j.Status != keep.JobParked || waits != tc.waits || !waits && j.Outcome != keep.JobDownloading || len(h.sent) != sent {
				t.Fatalf("sent to %v: %+v", h.sent, j)
			}
			if searches := w.searches; !tc.waits {
				w.now = w.now.Add(time.Hour)
				if j, _ = turn(t, w.Sources, j); w.searches != searches || j.Outcome != keep.JobDownloading {
					t.Errorf("an hour later %d searches more: %+v", w.searches-searches, j)
				}
			}
		})
	}
}

// A step that has no time left for an add asked no account. So nobody has said anything
// about the better torrent, and the copy of another version is not taken in its place.
func TestNoTimeLeftIsNoWord(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists[profileOf(keep.AutoSlot)] = []ranked{{1, 1}}
	w.work()
	w.is("1, waiting no-release", 1, 1)
	h := newHousehold(t, &w.Sources, "one")
	h.items = map[string]map[string][]debrid.KeepItem{"one": w.items}
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
	w.lists[profileOf("uhd")] = []ranked{{3, 2}, {1, 1}}
	w.next()
	ctx, stop := context.WithTimeout(t.Context(), core.DebridProviderTimeout-5*time.Second)
	defer stop()
	r := w.NewPass().Run(ctx, leaseJob(t, w.Sources, w.job("uhd")))
	if r.Verdict != runner.Retry || !errors.Is(r.Err, context.DeadlineExceeded) || r.Publish != nil || r.Found != w.release(3).ID || len(h.asked) != 0 {
		t.Errorf("asked %v: %+v", h.asked, r)
	}
}

// While no account takes an add, new films in two versions stand in line without a search, as
// those in one version do. Then each has one for both.
func TestNewFilmsInTwoVersionsWaitWithoutASearch(t *testing.T) {
	const films = 300
	w := newWaiters(t, 0, "one")
	ctx, end := t.Context(), executionTime.Add(5*time.Hour)
	w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration { return max(end.Sub(w.now), 0) }
	w.Version = func(ctx context.Context, title *core.Title, q core.KeepRound) (out core.KeepAnswer, err error) {
		out.Asked = true
		out.Eligible, err = w.Search(ctx, title, q.KeepAsker)
		return out, err
	}
	service, person := keep.Service{Store: w.Store}, keep.Principal{ID: 1, Owner: true}
	for i := range films {
		k := must(w.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(int64(100 + i)), Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"}))
		must(w.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "b"}))
		check(t, service.SetVersions(ctx, person, k.TitleKey, []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "uhd", Profile: "4K"}}, nil))
	}
	rows := must(dbOf(w.Store).QueryContext(ctx, `SELECT id FROM keep_jobs WHERE status IN ('queued','waiting') ORDER BY id`))
	for rows.Next() {
		var id int64
		check(t, rows.Scan(&id))
		w.jobs = append(w.jobs, id)
	}
	if check(t, errors.Join(rows.Err(), rows.Close())); len(w.jobs) != 2*films {
		t.Fatalf("%d jobs", len(w.jobs))
	}
	w.turns()
	w.now = executionTime.Add(90 * time.Minute)
	if w.turns(); len(w.searches) != 0 || len(w.sent) != 0 {
		t.Fatalf("%d films were searched for, and %d adds sent", len(w.searches), len(w.sent))
	}
	w.now = end
	w.turns()
	for key, n := range w.searches {
		if n > 2 {
			t.Errorf("%s: %d searches", key, n)
		}
	}
	if len(w.searches) != films {
		t.Errorf("%d films were searched for once the account takes adds", len(w.searches))
	}
}

// A new version of a title that would have to stand in line takes what another has, if it would
// by its own ranking: of a film as of an episode, whatever its file is called. Nothing is searched
// for, and with a ranking that fails it stands in line. So it does with a pick, that has its release.
func TestNewVersionTakesTheCopyOfAnother(t *testing.T) {
	for _, tc := range []struct {
		name   string
		copied bool
		fits   bool
		err    error
		film   bool
		picked bool
		has    string
	}{
		{"a copy that fits", true, true, nil, false, false, "1, 1"},
		{"a copy that does not", true, false, nil, false, false, "1, waiting waiting"},
		{"nobody can tell", true, true, errors.New("no answer"), false, false, "1, waiting waiting"},
		{"none", false, true, nil, false, false, "waiting waiting, waiting waiting"},
		{"a film that fits", true, true, nil, true, false, "1, 1"},
		{"a film that does not", true, false, nil, true, false, "1, waiting waiting"},
		{"beside a pick", true, true, nil, false, true, "1, waiting waiting"},
		{"of a film, beside a pick", true, true, nil, true, true, "1, waiting waiting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot)
			w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{w.release(1)}, nil
			}
			if w.film = tc.film; w.film {
				title := w.Title
				w.Title = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
					of, err := title(ctx, key)
					film := *of
					film.Type, film.ShowIDs, film.Season, film.Episode, film.Title, film.Year = core.TypeMovie, core.IDs{}, 0, 0, "The Signal", 1999
					return &film, err
				}
				inventories := w.Inventories
				w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
					all := inventories(ctx)
					for i := range all {
						all[i].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
							return []debrid.KeepFile{file("The.Signal.1999.1080p.mkv")}, nil
						}
						a := all[i]
						all[i].Refresh = func(context.Context) debrid.KeepInventory { return a }
					}
					return all
				}
			}
			paused := func() {
				w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration { return 5 * time.Hour }
			}
			if !tc.copied {
				paused()
			}
			turn(t, w.Sources, w.job(keep.AutoSlot))
			paused()
			w.RankHeld = func(_ context.Context, _ *core.Title, as core.KeepAsker, held []core.Release) ([]core.Release, error) {
				if as.Profile != profileOf("uhd") || !tc.fits {
					return nil, nil
				}
				return held, tc.err
			}
			w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}, profileOf("uhd"): {{1, 1}}}
			w.names = append(w.names, "uhd")
			check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, []keep.Version{{ID: keep.AutoSlot, Profile: profileOf(keep.AutoSlot)}, {ID: "uhd", Profile: profileOf("uhd")}}, nil))
			if tc.picked {
				r := w.release(2)
				pick := keep.Pick{Version: 1, Source: r.IndexerID, Release: r.ID, Content: r.InfoHash, Name: r.Name, Size: r.Size}
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET kind='retry',reason='picked',resume_release=? WHERE id=?`, pick.Encode(), w.job("uhd").ID))
			}
			w.searches = 0
			w.work()
			if got := w.has(); got != tc.has || w.searches != 0 {
				t.Errorf("they have %s after %d searches", got, w.searches)
			}
		})
	}
}

// However the versions of a title share their sources, and whatever becomes of the release of
// each, it has two rounds in an hour at most, and a version that can send something has sent it
// in the first. An account that takes adds again in a while has them begin another round, and one
// that does not for days none.
func TestRoundsOfATitle(t *testing.T) {
	says := map[string]error{
		"free":   nil,
		"paused": core.ErrDownloadPaused,
		"full":   core.ErrWaitingForSlot,
	}
	for sources, may := range map[string][2]string{"the same": {"a", "a"}, "some": {"ab", "bc"}, "none": {"a", "b"}} {
		for first := range says {
			for second := range says {
				for _, pause := range []time.Duration{48 * time.Hour, 10 * time.Minute} {
					t.Run(fmt.Sprintf("%s in common, %s, %s, for %s", sources, first, second, pause), func(t *testing.T) {
						w := newVersions(t, keep.AutoSlot, "uhd")
						w.may = map[string]string{profileOf(keep.AutoSlot): may[0], profileOf("uhd"): may[1]}
						w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}, profileOf("uhd"): {{2, 1}}}
						w.vain = &runner.Vain{}
						w.add = func(r core.Release) error {
							if err := says[map[string]string{w.release(1).ID: first, w.release(2).ID: second}[r.ID]]; err != nil {
								return until(w.now.Add(pause), err)
							}
							return nil
						}
						want := ""
						for i, state := range []string{first, second} {
							if state == "free" {
								want += fmt.Sprint(" ", i+1)
							}
						}
						var at []time.Time // of the rounds
						for turn := range 80 {
							before := w.searches
							w.work()
							for range w.searches - before {
								at = append(at, w.now)
							}
							if got := ""; turn == 0 {
								for _, id := range w.added {
									got += " " + strings.TrimLeft(strings.TrimPrefix(id, "r"), "0")
								}
								if got != want {
									t.Errorf("the first round sent%s, want%s", got, want)
								}
							}
							w.now = w.now.Add(3 * time.Minute)
						}
						for i := range at[:max(0, len(at)-2)] {
							if at[i+2].Sub(at[i]) < time.Hour {
								t.Errorf("three rounds from %v to %v", at[i], at[i+2])
							}
						}
						if again := pause < time.Hour && first+second != "freefree"; again != (len(at) > 1) {
							t.Errorf("%d rounds", len(at))
						}
					})
				}
			}
		}
	}
}

// Within a round no source is asked again, also when one that was paused can be by the time that
// the second version has its turn. That asks it in the next round.
func TestPauseEndsWithinARound(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.vain = &runner.Vain{}
	w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}}
	w.missing[profileOf("uhd")] = func(asked time.Time) error {
		if asked.After(executionTime) {
			return nil
		}
		return &core.KeepGapError{Until: executionTime.Add(30 * time.Second), Err: core.ErrSourceUnavailable}
	}
	w.between = func() { w.now = w.now.Add(time.Minute) }
	w.runs(w.job(keep.AutoSlot))
	if w.is("1, waiting no-release", 1, 1); w.rounds[profileOf("uhd")] != 1 {
		t.Errorf("%v", w.rounds)
	}
	w.lists[profileOf("uhd")] = []ranked{{2, 1}}
	w.now = w.now.Add(time.Hour)
	w.work()
	w.is("1, 2", 2, 2)
}

// The answer of a round can be gone before the turns within it are over. Such a turn asks
// nobody, and leaves its job waiting for what it waited for.
func TestRoundWithoutItsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, set string
		in        time.Duration
		outcome   keep.JobOutcome
		inLine    bool
	}{
		{"new", "status='queued',due_at=0", time.Minute, keep.JobWaiting, false},
		{"it waits for its next search", "status='waiting',outcome='no-release',wait_until=?,due_at=?", 5 * time.Hour, keep.JobNoRelease, false},
		{"it stands in line", "status='waiting',outcome='waiting',wait_provider_id='one',wait_account_fp='account',wait_need='add',wait_until=?,due_at=?,waiting_since=?", 0, keep.JobWaiting, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}, profileOf("uhd"): {{2, 1}}}
			w.between = func() { w.asked = nil }
			later := w.now.Add(5 * time.Hour).UnixMilli()
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, append(slices.Repeat([]any{later}, strings.Count(tc.set, "?")), w.job("uhd").ID)...))
			w.runs(w.job(keep.AutoSlot))
			if j := w.job("uhd"); j.Outcome != tc.outcome || j.InLine() != tc.inLine || w.searches != 1 || len(w.added) != 1 || !tc.inLine && !j.WaitUntil.Equal(w.now.Add(tc.in)) {
				t.Errorf("%d searches, %v added: %+v", w.searches, w.added, j)
			}
		})
	}
}

// One version sends in every round, and all that it sends comes to nothing, while the other
// waits for its account. The rounds end with what the first can still send.
func TestRoundsEndWithTheAdds(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.vain = &runner.Vain{}
	for n := range 2 * keep.FirstTries {
		w.lists[profileOf(keep.AutoSlot)] = append(w.lists[profileOf(keep.AutoSlot)], ranked{n + 10, 1})
	}
	w.lists[profileOf("uhd")] = []ranked{{1, 1}}
	sent := 0
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if q.Release.ID == w.release(1).ID {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(w.now.Add(30*time.Minute), core.ErrDownloadPaused)
		}
		sent++
		check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: "cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: fmt.Sprint("claim ", sent), CachedOnly: !q.Download}))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrNotCached
	}
	for range 24 * 20 {
		w.work()
		w.now = w.now.Add(3 * time.Minute)
	}
	if t.Logf("%d adds, %d searches in a day", sent, w.searches); sent == 0 || sent > 2*keep.FirstTries || w.searches > 48+sent {
		t.Errorf("%d adds, %d searches in a day", sent, w.searches)
	}
}

// When an account is another one between two jobs, the pass begins anew, and what is the job's
// is still said of the job.
func TestAnotherAccountKeepsWhatIsTheJobs(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd")
	stale := false
	inventories := w.Inventories
	w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		out := inventories(ctx)
		out[0].Current = func() bool { return !stale }
		return out
	}
	p := w.newPass()
	check(t, p.load(t.Context(), w.now))
	j := w.job("uhd")
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET batch='list-b' WHERE id=?`, j.ID))
	stale = true
	k, err := p.begin(t.Context(), w.job("uhd"))
	if err != nil || !p.nobody || !p.list || !p.several || p.slot != "uhd" || p.as != k.Asker() || p.loaded {
		t.Errorf("%v: nobody %v, list %v, several %v, %q %+v, loaded %v", err, p.nobody, p.list, p.several, p.slot, p.as, p.loaded)
	}
}

// better has every version kept with the release that is listed for it now, and compares by
// the number: the lower one is better. What is listed from then on is what a search finds.
func (w *manyVersions) better() {
	w.Helper()
	w.work()
	w.Better = func(_ *core.Title, _ string, held, c core.KeepCopy) (core.KeepComparison, error) {
		var had, has int
		must(fmt.Sscanf(held.Name, "Signal.S01E02.%d", &had))
		must(fmt.Sscanf(c.Name, "Signal.S01E02.%d", &has))
		return core.KeepComparison{Better: has < had, Why: core.KeepWhyQuality}, nil
	}
	w.Store.IndexList(func() keep.ListAccounts {
		return keep.ListAccounts{Configured: map[string]string{"one": "cred"}}
	})
	check(w.T, w.Store.RememberAccount(w.Context(), "one", "cred", "account", func() bool { return true }))
	w.now = w.now.Add(day)
	w.searches, w.tried, w.added, w.asked = 0, 0, nil, nil
}

// One Search looks for a better copy for every version with one round of questions, and each
// goes by its own copy and its own list. A torrent that is right for two of them is added once,
// and a version that misses its copy is in the same round.
func TestOneSearchBettersAllVersions(t *testing.T) {
	first, small, uhd := profileOf(keep.AutoSlot), profileOf("small"), profileOf("uhd")
	for _, tc := range []struct {
		name   string
		had    map[string][]ranked
		finds  map[string][]ranked
		state  debrid.ObservedState // of what is added
		want   string
		adds   []string
		rounds int
	}{
		{"each its own", map[string][]ranked{first: {{7, 1}}, small: {{8, 1}}, uhd: {{9, 1}}},
			map[string][]ranked{first: {{1, 3}}, small: {{2, 3}}, uhd: {{3, 3}}}, debrid.ObservedFinished, "1, 2, 3", []string{"r001", "r002", "r003"}, 1},
		{"one torrent for two", map[string][]ranked{first: {{7, 1}}, small: {{8, 1}}, uhd: {{9, 1}}},
			map[string][]ranked{first: {{1, 3}}, small: {{1, 3}}, uhd: {{3, 3}}}, debrid.ObservedFinished, "1, 1, 3", []string{"r001", "r003"}, 1},
		{"nothing better for one", map[string][]ranked{first: {{2, 1}}, small: {{8, 1}}, uhd: {{9, 1}}},
			map[string][]ranked{first: {{4, 3}}, small: {{4, 3}}, uhd: {{3, 3}}}, debrid.ObservedFinished, "2, 4, 3", []string{"r004", "r003"}, 1},
		{"one misses its copy", map[string][]ranked{first: {{7, 1}}, small: {{8, 1}}},
			map[string][]ranked{first: {{1, 3}}, small: {{2, 3}}, uhd: {{3, 3}}}, debrid.ObservedFinished, "1, 2, 3", []string{"r003", "r001", "r002"}, 1},
		// What the first one got is better than what the other has too, but not the best of
		// what it is offered.
		{"what another got is no reason to stop", map[string][]ranked{first: {{7, 1}}, small: {{8, 1}}, uhd: {{9, 1}}},
			map[string][]ranked{first: {{5, 3}}, small: {{6, 3}}, uhd: {{3, 3}, {5, 2}}}, debrid.ObservedFinished, "5, 6, 3", []string{"r005", "r006", "r003"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "small", "uhd")
			w.lists = tc.had
			w.better()
			w.lists = tc.finds
			had := strings.Split(w.has(), ", ")
			w.search()
			for _, name := range w.names {
				want := keep.JobUpgrade
				if tc.had[profileOf(name)] == nil {
					want = keep.JobRetry
				}
				if j := w.job(name); j.Kind != want || j.Status != keep.JobQueued {
					t.Fatalf("%s: %+v", name, j)
				}
			}
			if w.work(); w.has() != tc.want || w.searches != tc.rounds {
				t.Errorf("they have %s after %d searches; want %s and %d", w.has(), w.searches, tc.want, tc.rounds)
			}
			slices.Sort(w.added)
			if slices.Sort(tc.adds); !slices.Equal(w.added, tc.adds) {
				t.Errorf("added %v, want %v", w.added, tc.adds)
			}
			if !slices.Equal(w.askedFor(), []string{first, small, uhd}) {
				t.Errorf("searched for %q", w.asked)
			}
			// The page of the title tells by the version what became of each.
			var replaced, told []string
			for i, now := range strings.Split(w.has(), ", ") {
				if name := w.names[i]; tc.had[profileOf(name)] != nil && now != had[i] {
					replaced = append(replaced, strings.TrimPrefix(name, keep.AutoSlot))
				}
			}
			rows := must(dbOf(w.Store).QueryContext(t.Context(), `SELECT version FROM keep_history WHERE event='replaced' ORDER BY version`))
			defer rows.Close()
			for rows.Next() {
				var version string
				check(t, rows.Scan(&version))
				told = append(told, version)
			}
			if check(t, rows.Err()); !slices.Equal(told, replaced) || len(told) == 0 {
				t.Errorf("the history tells of %q, and %q have a better copy", told, replaced)
			}
		})
	}
}

// A search that finds nothing better for any of them is told of at each version, one of which
// stands alone where the first is switched off.
func TestOneSearchBettersNone(t *testing.T) {
	for _, names := range [][]string{{keep.AutoSlot, "uhd"}, {"uhd"}, {"small", "uhd"}} {
		t.Run(strings.Join(names, " "), func(t *testing.T) {
			w := newVersions(t, names...)
			for _, name := range names {
				w.lists[profileOf(name)] = []ranked{{2, 1}}
			}
			w.better()
			w.lists = map[string][]ranked{profileOf(names[0]): {{4, 1}}}
			w.search()
			for _, name := range names {
				if j := w.job(name); j.Kind != keep.JobUpgrade {
					t.Fatalf("%s: %+v", name, j)
				}
			}
			w.work()
			for _, name := range names {
				version := name
				if name == keep.AutoSlot {
					version = ""
				}
				var n int
				check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_history WHERE event='searched' AND result='none-better' AND version=?`, version).Scan(&n))
				if n != 1 {
					t.Errorf("%s: told of %d times", name, n)
				}
			}
			if w.searches != 1 || len(w.added) != 0 {
				t.Errorf("%d searches, the adds %v", w.searches, w.added)
			}
		})
	}
}

// waits reports whether a version waits for the add of another one.
func (w *manyVersions) waits(name string) bool {
	w.Helper()
	j := w.job(name)
	return j.Status == keep.JobParked && j.OthersUntil.After(w.now)
}

// Two versions whose better copy is one torrent that has to download wait for the one add of
// it. So does one that nobody pressed for, and one whose first choice comes to nothing.
func TestBetterVersionsWaitForOneDownload(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, tc := range []struct {
		name  string
		finds []ranked
		no    bool // the best of these is refused
		feeds bool // the feeds brought them, and nobody pressed
		tried int
	}{
		{"the same is the best", []ranked{{1, 3}}, false, false, 1},
		{"its own best is refused", []ranked{{2, 4}, {1, 3}}, true, false, 2},
		{"from the feeds", []ranked{{1, 3}}, false, true, 1},
		{"from the feeds, its own best is refused", []ranked{{2, 4}, {1, 3}}, true, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{first: {{7, 1}}, uhd: {{8, 1}}}
			w.better()
			w.lists = map[string][]ranked{first: {{1, 3}}, uhd: tc.finds}
			w.state = debrid.ObservedTransfer
			w.add = func(r core.Release) error {
				if tc.no && r.ID == "r002" {
					return core.ErrNotCached
				}
				return nil
			}
			w.search()
			if tc.feeds {
				for range 2 {
					turn(t, w.Sources, w.job(keep.AutoSlot))
				}
				var picks []core.Release
				for _, l := range tc.finds {
					picks = append(picks, w.release(l.n))
				}
				record := string(must(json.Marshal(map[string]any{"answer": keep.FoundPicks(picks, nil)})))
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET batch='',resume_release=? WHERE id=?`, record, w.job("uhd").ID))
			}
			w.work()
			if w.has() != "7, 8" || !slices.Equal(w.added, []string{"r001"}) || w.tried != tc.tried || w.searches != 1 || !w.waits("uhd") {
				t.Fatalf("while it downloads they have %s, with the adds %v and %d searches: %+v", w.has(), w.added, w.searches, w.job("uhd"))
			}
			// Another server can have written its record without that.
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET resume_release='{"answer":'||?||'}' WHERE id=?`, string(must(json.Marshal(keep.FoundPicks([]core.Release{w.release(1)}, nil)))), w.job("uhd").ID))
			w.now = goesAt(t, w.Sources, w.job("uhd"))
			if w.work(); !w.waits("uhd") || len(w.added) != 1 || w.searches != 1 {
				t.Errorf("then the adds %v: %+v", w.added, w.job("uhd"))
			}
		})
	}
}

// With another profile a version waits no longer for what was the best by the one before, and
// goes by nothing that was found then, though the other profile takes the same releases: it is
// searched for anew. One with a copy keeps that, and the search for a better one is over.
func TestVersionWithAnotherProfileWaitsForNothing(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, had := range []bool{false, true} {
		t.Run(fmt.Sprint("with a copy ", had), func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{first: {{7, 1}}}
			if had {
				w.lists[uhd] = []ranked{{8, 1}}
			}
			w.better()
			w.lists = map[string][]ranked{first: {{1, 3}}, uhd: {{1, 3}, {2, 2}}, "another": {{2, 3}, {1, 2}}}
			w.state = debrid.ObservedTransfer
			w.search()
			w.work()
			if !w.waits("uhd") || len(w.added) != 1 {
				t.Fatalf("the adds %v: %+v", w.added, w.job("uhd"))
			}
			check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, []keep.Version{{ID: keep.AutoSlot, Profile: first}, {ID: "uhd", Profile: "another"}}, nil))
			w.Sources = remembers(w.Sources)
			if !had {
				w.loop("the best of the other profile", func() bool { return w.hasAdded("r001", "r002") })
				return
			}
			w.now = w.now.Add(6 * time.Hour)
			w.loop("the upgrade is over", func() bool { return w.job("uhd").Status == keep.JobCancelled })
			if w.has() != "7, 8" || len(w.added) != 1 {
				t.Errorf("they have %s, with the adds %v", w.has(), w.added)
			}
		})
	}
}

// A version without a copy takes what another one has, though a better one is waited for.
func TestMissingVersionTakesWhatIsThere(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists = map[string][]ranked{first: {{5, 1}}, uhd: nil}
	w.better()
	w.add = func(core.Release) error { return until(w.now.Add(3*time.Hour), core.ErrDownloadPaused) }
	w.lists = map[string][]ranked{first: nil, uhd: {{3, 5}, {5, 3}}}
	w.search()
	if w.work(); w.has() != "5, 5" {
		t.Errorf("they have %s: %+v", w.has(), w.job("uhd"))
	}
}

// The accounts can change between two jobs of one pass. The version of the job counts then too.
func TestVersionsAfterAChangedAccount(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "uhd")
	w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 3}}, profileOf("uhd"): {{2, 3}}}
	inventories, changed := w.Inventories, false
	was := func() bool { return !changed }
	w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		out := inventories(ctx)
		out[0].Current = was
		return out
	}
	p := w.NewPass()
	for _, name := range w.names {
		j := leaseJob(t, w.Sources, w.job(name))
		if r := p.Run(t.Context(), j); r.Err != nil {
			t.Fatalf("%s: %v", name, r.Err)
		}
		changed = true
		was = func() bool { return true }
	}
	if w.searches != 1 {
		t.Errorf("%d searches", w.searches)
	}
}

// hasAdded says whether just these releases were added, also while the loop runs.
func (w *manyVersions) hasAdded(ids ...string) bool {
	w.adding.Lock()
	defer w.adding.Unlock()
	return slices.Equal(w.added, ids)
}

// loop has the leader's loop take the jobs that are due until ok says so.
func (w *manyVersions) loop(what string, ok func() bool) {
	w.Helper()
	ctx, stop := context.WithTimeout(w.Context(), time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
		runner.Runner{Store: w.Store, Enabled: func() bool { return true }, Cluster: c, NewPass: w.LeaderPass}.Run(ctx)
	}()
	defer func() { stop(); <-done }()
	for ; ctx.Err() == nil; time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	w.Fatalf("%s: they have %s: %+v", what, w.has(), w.job("uhd"))
}

// Also when that takes longer than the day an upgrade has. Once the add is over, however it
// ended, the other version has one look at its release by its own profile, whatever the first
// one made of it and though no account takes an add. After its day that is all it has.
func TestBetterVersionsWaitForALongDownload(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, tc := range []struct {
		name  string
		after time.Duration // that the add takes
		is    keep.ItemState
		no    string // the profile for which it is not better any more
		full  bool   // the accounts take no add
		blind int    // the looks at the account that fail
		off   bool   // the first version is switched off meanwhile
		moved bool   // the profile of the other gets another name
		want  string
		adds  []string
	}{
		{name: "it comes", after: 30 * time.Hour, is: keep.ItemUsable, want: "1, 1"},
		{name: "it comes, and no account takes an add", after: 30 * time.Hour, is: keep.ItemUsable, full: true, want: "1, 1"},
		{name: "it comes, and the account cannot be read at first", after: 30 * time.Hour, is: keep.ItemUsable, blind: 2, want: "1, 1"},
		{name: "it comes, and the account cannot be read for long", after: 30 * time.Hour, is: keep.ItemUsable, blind: 99, want: "1, 8"},
		{name: "it comes, and the profile has another name by then", after: 30 * time.Hour, is: keep.ItemUsable, moved: true, want: "1, 1"},
		{name: "it fails", after: 30 * time.Hour, is: keep.ItemFailed, want: "7, 2", adds: []string{"r002"}},
		{name: "it is no use to the other", after: 30 * time.Hour, is: keep.ItemUsable, no: uhd, want: "1, 2", adds: []string{"r002"}},
		{name: "it is no use to the first", after: 30 * time.Hour, is: keep.ItemUsable, no: first, want: "7, 1"},
		{name: "nobody wants the first version any more", after: 30 * time.Hour, is: keep.ItemTransfer, off: true, want: "8"},
		{name: "it comes within the day", after: 3 * time.Hour, is: keep.ItemUsable, want: "1, 1"},
		{name: "it is no use to the first, within the day", after: 3 * time.Hour, is: keep.ItemUsable, no: first, want: "7, 1"},
		{name: "it is no use to the other, within the day", after: 3 * time.Hour, is: keep.ItemUsable, no: uhd, want: "1, 2", adds: []string{"r002"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersions(t, keep.AutoSlot, "uhd")
			w.lists = map[string][]ranked{first: {{7, 1}}, uhd: {{8, 1}}}
			w.better()
			w.lists = map[string][]ranked{first: {{1, 3}}, uhd: {{1, 3}, {2, 2}}}
			w.state = debrid.ObservedTransfer
			w.search()
			w.work()
			w.Sources = remembers(w.Sources)
			w.now = w.now.Add(tc.after)
			before := w.job("uhd")
			w.loop("while it downloads", func() bool {
				j := w.job("uhd")
				return j.Revision > before.Revision && j.Status == keep.JobParked && goesAt(w.T, w.Sources, j).After(w.now)
			})
			if !w.waits("uhd") {
				t.Fatalf("it is %+v", w.job("uhd"))
			}
			// A step that cannot read the title says nothing of that.
			title := w.Title
			w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrSourceUnavailable }
			w.now = w.now.Add(10 * time.Minute)
			if j, _ := turn(t, w.Sources, w.job("uhd")); !w.waits("uhd") {
				t.Fatalf("after a step that failed: %+v", j)
			}
			w.Title = title
			better := w.Better
			w.Better = func(t *core.Title, profile string, held, c core.KeepCopy) (core.KeepComparison, error) {
				if tc.no == profile && c.File != "" && c.Name == w.release(1).Name {
					return core.KeepComparison{Why: core.KeepWhySame}, nil
				}
				return better(t, profile, held, c)
			}
			row := w.row(keep.AutoSlot)
			open := must(w.Store.TitleDispatches(t.Context(), row.ID, episode.Key))
			if len(open) != 1 {
				t.Fatalf("open %+v", open)
			}
			if tc.is == keep.ItemUsable {
				for hash := range w.items {
					w.items[hash][0].State = debrid.ObservedFinished
				}
			}
			w.state = debrid.ObservedFinished
			w.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
				return debrid.KeepClaim{ClaimID: open[0].ClaimID, InstallID: "local", State: "acked", Origin: "created", Proof: "strong", Lane: "keep-add", ItemID: "item r001"}, true, nil
			}
			if tc.off {
				check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, []keep.Version{{ID: "uhd", Profile: uhd}}, nil))
			}
			if tc.moved {
				check(t, w.Store.MoveProfiles(t.Context(), []keep.ProfileMove{{From: uhd, To: "renamed", Renamed: true}}))
				w.lists["renamed"] = w.lists[uhd]
			}
			settle := func() {
				must(w.Store.SettleDispatch(t.Context(), keep.Settler{Node: "node"}, keep.Settlement{DispatchID: open[0].ID, CanResume: true,
					Claim:   keep.Claim{State: keep.ClaimAcked, Origin: keep.ClaimOriginCreated, Proof: keep.ClaimProofStrong, KeepLane: true, ClaimID: open[0].ClaimID, InstallID: "local", ItemID: "item r001"},
					Reading: keep.Reading{State: keep.ReadComplete, At: w.now, Item: tc.is, ItemID: "item r001"}}, runner.Continuation(runner.Result{})))
			}
			settle()
			if tc.no == first { // it looks at its file itself, and ends the add
				w.now = w.now.Add(10 * time.Minute)
				w.loop("the first ends its add", func() bool {
					return len(must(w.Store.TitleDispatches(t.Context(), row.ID, episode.Key))) == 0
				})
			} else if tc.is == keep.ItemUsable {
				w.now = w.now.Add(10 * time.Minute)
				turn(t, w.Sources, w.job(keep.AutoSlot))
			}
			if tc.full {
				w.add = func(core.Release) error { return until(w.now.Add(48*time.Hour), core.ErrDownloadPaused) }
				must(dbOf(w.Store).ExecContext(t.Context(), `INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, w.now.Add(48*time.Hour).UnixMilli()))
			}
			blind, inventories := tc.blind, w.Inventories
			w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				out := inventories(ctx)
				if files := out[0].Files; blind > 0 {
					blind--
					out[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, debrid.ErrTransport }
					_ = files
				}
				return out
			}
			over := func() bool {
				b := w.job("uhd").Status
				return b == keep.JobDone || b == keep.JobFailed
			}
			wait := 10 * time.Minute
			if tc.off || tc.blind == 99 {
				wait = 2 * time.Hour // it is three days until that is given up (keep.OthersWait)
			}
			for n := 0; !over() && n < 40; n++ {
				before := w.job("uhd")
				if w.now = w.now.Add(wait); goesAt(w.T, w.Sources, before).After(w.now) {
					w.now = goesAt(w.T, w.Sources, before)
				}
				w.loop("it goes on", func() bool {
					j := w.job("uhd")
					return over() || j.Revision > before.Revision && j.Status == keep.JobParked && goesAt(w.T, w.Sources, j).After(w.now)
				})
			}
			has := w.has()
			if tc.off {
				has = has[strings.LastIndex(has, " ")+1:]
			}
			if !over() || has != tc.want || !slices.Equal(w.added, append([]string{"r001"}, tc.adds...)) || w.searches != 1 {
				t.Errorf("they have %s, want %s; the adds %v, %d searches: %+v", has, tc.want, w.added, w.searches, w.job("uhd"))
			}
		})
	}
}

// accounts changes what is read of each account from now on.
func (w *manyVersions) accounts(as func(*debrid.KeepInventory)) {
	inventories := w.Inventories
	w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		out := inventories(ctx)
		for i := range out {
			as(&out[i])
			a := out[i]
			out[i].Refresh = func(context.Context) debrid.KeepInventory { return a }
		}
		return out
	}
}

// The very file that another version of an episode is bound to is this one's too, whatever show
// its folder names: whose it is was judged when the other one got it. That goes for a binding that
// is the episode's by the order that the show has now, whatever way the version takes and whatever
// the account has room for. Any other file goes by its folder and its name.
func TestVersionTakesTheFileOfAnother(t *testing.T) {
	const theirs, size = "Harbour Lights/S01E02.mkv", int64(1 << 30)
	in := func(d time.Duration) func(*manyVersions) {
		return func(w *manyVersions) {
			w.AddIn = func(context.Context, string, debrid.KeepNeed) time.Duration { return d }
		}
	}
	accounts := map[string]func(*manyVersions){"free": in(0), "paused": in(5 * time.Hour), "full": func(w *manyVersions) {
		in(0)(w)
		must(dbOf(w.Store).ExecContext(w.Context(), `INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, w.now.Add(48*time.Hour).UnixMilli()))
	}}
	for _, tc := range []struct {
		name, path string
		size       int64
		set        string // of the other version's binding
		has        bool
	}{
		{"the same file", theirs, size, "", true},
		{"another file", "Signal/S01E02.mkv", size, "", false},
		{"one of another size", theirs, size + 1, "", false},
		{"marked as another episode's", theirs, size, "story='tvdb:22',renumbered_revision=revision,renumbered_at=1", false},
		{"it waits for its second look", theirs, size, "renumbered_revision=revision,renumbered_at=-1", false},
		{"bound for another episode", theirs, size, "story='tmdb:22'", false},
		{"bound for this one", theirs, size, "story='tmdb:99'", true},
		{"marked before it was bound anew", theirs, size, "renumbered_revision=revision-1,renumbered_at=1", true},
	} {
		for account, has := range accounts {
			for _, way := range []string{"its search", "a press", "a look"} {
				w := newVersions(t, keep.AutoSlot)
				w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{1, 1}}, profileOf("uhd"): {{1, 1}}}
				w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					return []core.Release{w.release(1)}, nil
				}
				turn(t, w.Sources, w.job(keep.AutoSlot))
				db := dbOf(w.Store)
				must(db.ExecContext(t.Context(), `UPDATE keep_bindings SET bound_by='pick',file_path=?,file_size=?`, tc.path, tc.size))
				w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
					ep := epTitle(key)
					ep.IDs.TMDB, ep.ShowTitle = 99, "Signal"
					return ep, nil
				}
				w.itemsHave(file("Signal/S01E04.mkv"), file(theirs))
				has(w)
				w.names = append(w.names, "uhd")
				check(t, w.service().SetVersions(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, []keep.Version{{ID: keep.AutoSlot, Profile: profileOf(keep.AutoSlot)}, {ID: "uhd", Profile: profileOf("uhd")}}, nil))
				if tc.set != "" {
					must(db.ExecContext(t.Context(), `UPDATE keep_bindings SET `+tc.set+` WHERE hold_id IS NOT NULL`))
				}
				switch way {
				case "its search":
					w.work()
				case "a press":
					must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE status='queued'`))
					service := w.service().OfVersion("uhd")
					service.StoredTitle = w.Title
					if _, err := service.Act(t.Context(), keep.Principal{ID: 1, Owner: true}, episode.Key, keep.ActionSearch); tc.has {
						check(t, err)
					}
					w.work()
				case "a look":
					must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='failed',outcome='exhausted',due_at=NULL WHERE id=?`, w.job("uhd").ID))
					must(db.ExecContext(t.Context(), `UPDATE keep_bindings SET beside_at=1 WHERE keep_id=?`, w.row("uhd").ID))
					w.looks()
				}
				if b := must(w.Store.Bindings(t.Context(), w.row("uhd").ID))[0]; (b.HoldID != 0) != tc.has || tc.has && b.FilePath != theirs {
					t.Errorf("%s, by %s, the account is %s: it has %q, they have %s", tc.name, way, account, b.FilePath, w.has())
				}
			}
		}
	}
}

// itemsHave has the items of every account list these files.
func (w *manyVersions) itemsHave(files ...debrid.KeepFile) {
	inventories := w.Inventories
	w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		all := inventories(ctx)
		for i := range all {
			all[i].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return files, nil }
			a := all[i]
			all[i].Refresh = func(context.Context) debrid.KeepInventory { return a }
		}
		return all
	}
}

// A torrent that another version is bound to for an episode of the old order is no offer for the
// one that has the number now, also when the file is named by that number.
func TestNoLookAtTheOldNumber(t *testing.T) {
	const named = "Signal/S01E02.mkv"
	for set, want := range map[string]string{
		"revision=revision": "1, 1",
		"story='tvdb:22',renumbered_revision=revision,renumbered_at=1": "1, failed exhausted",
		"story='tmdb:22'": "1, failed exhausted",
	} {
		w := newVersions(t, keep.AutoSlot, "uhd")
		first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
		w.lists = map[string][]ranked{first: {{1, 3}}}
		w.runs(w.job(keep.AutoSlot))
		w.lists[uhd] = []ranked{{1, 3}}
		w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			ep := epTitle(key)
			ep.IDs.TMDB, ep.ShowTitle = 99, "Signal"
			return ep, nil
		}
		w.itemsHave(file("Signal/S01E04.mkv"), file(named))
		db := dbOf(w.Store)
		must(db.ExecContext(t.Context(), `UPDATE keep_bindings SET file_path=?,`+set+` WHERE hold_id IS NOT NULL`, named))
		must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='failed',outcome='exhausted',adds=10,due_at=NULL WHERE id=?`, w.job("uhd").ID))
		must(db.ExecContext(t.Context(), `UPDATE keep_bindings SET beside_at=1 WHERE keep_id=?`, w.row("uhd").ID))
		if w.looks(); w.has() != want {
			t.Errorf("%s: they have %s", set, w.has())
		}
	}
}

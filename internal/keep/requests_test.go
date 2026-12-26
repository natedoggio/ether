package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// asksWorld is a household in which people ask for titles.
type asksWorld struct {
	*testing.T
	s       *Store
	db      *sql.DB
	clock   *testClock
	svc     Service
	hidden  map[int64]core.RatingKey // what a viewer may not see
	profile map[int64]string
}

const (
	child  = int64(11)
	parent = int64(12)
	third  = int64(13)
)

var film, series = core.MovieKey(501), core.ShowKey(showNumber)

func newAsksWorld(t *testing.T) *asksWorld {
	t.Helper()
	s, db, clock := newTestStore(t)
	return newAsksWorldOn(t, s, db, clock)
}

func newAsksWorldOn(t *testing.T, s *Store, db *sql.DB, clock *testClock) *asksWorld {
	t.Helper()
	w := &asksWorld{T: t, s: s, db: db, clock: clock, hidden: map[int64]core.RatingKey{}, profile: map[int64]string{0: "home", child: "small", parent: "large"}}
	w.svc = Service{Store: s, KnownProfile: func(p string) bool { return p != "none" },
		ProfileFor: func(_ context.Context, id int64, _ core.RatingKey) (string, error) { return w.profile[id], nil },
		MaySee:     func(_ context.Context, id int64, key core.RatingKey) (bool, error) { return w.hidden[id] != key, nil },
		Person:     func(_ context.Context, id int64) (string, error) { return fmt.Sprint("viewer ", id), nil }}
	return w
}

// ask has people ask one after another, a minute apart.
func (w *asksWorld) ask(key core.RatingKey, viewers ...int64) {
	w.Helper()
	for _, v := range viewers {
		check(w.T, w.svc.Ask(w.Context(), v, key, Asked{Via: "watchlist"}))
		w.clock.db = w.clock.db.Add(time.Minute)
	}
}

func (w *asksWorld) open() []Request {
	w.Helper()
	return must(w.svc.Requests(w.Context(), keeper, true, RequestsAt{}, 100, Evidence{}))
}

func (w *asksWorld) answered() []Request {
	w.Helper()
	return must(w.svc.Requests(w.Context(), keeper, false, RequestsAt{}, 50, Evidence{}))
}

// answer answers the one open request for a title.
func (w *asksWorld) answer(key core.RatingKey, a RequestAnswer) error {
	w.Helper()
	for _, q := range w.open() {
		if q.Title == key {
			a.Revision = q.Revision
			return w.svc.AnswerRequest(w.Context(), keeper, q.ID, a)
		}
	}
	w.Fatal("nobody asks for", key)
	return nil
}

func (w *asksWorld) count(query string, args ...any) (n int) {
	w.Helper()
	check(w.T, w.db.QueryRowContext(w.Context(), query, args...).Scan(&n))
	return n
}

// reasons are why a title is kept, "" if it is not.
func (w *asksWorld) reasons(key core.RatingKey) string {
	w.Helper()
	var out []string
	check(w.T, w.s.each(w.Context(), `SELECT r.reason,r.source FROM keep_reasons r JOIN keep_titles k ON k.id=r.keep_id WHERE k.title_key=? ORDER BY r.reason,r.source`, func(rows *sql.Rows) error {
		var r Reason
		err := rows.Scan(&r.Reason, &r.Source)
		out = append(out, strings.TrimSuffix(r.Reason+" "+r.Source, " "))
		return err
	}, key))
	return strings.Join(out, ",")
}

func people(q Request) (out []string) {
	for _, a := range q.People {
		out = append(out, fmt.Sprint(a.Viewer, " ", a.State))
	}
	return out
}

func wantPeople(t *testing.T, q Request, want ...string) {
	t.Helper()
	if got := people(q); !slices.Equal(got, want) {
		t.Errorf("people %q, want %q", got, want)
	}
}

// Before a yes there is a question and nothing else: no kept title, no job. However many
// ask, and however often, it is one question, open since the first of them asked.
func TestAskIsOnlyAQuestion(t *testing.T) {
	w := newAsksWorld(t)
	w.ask(film, child, parent, child)
	open := w.open()
	if len(open) != 1 || !open[0].OpenedAt.Equal(testEpoch) || !open[0].New || open[0].Kept != 0 || open[0].Profile != "small" {
		t.Fatalf("open %+v", open)
	}
	wantPeople(t, open[0], "11 open", "12 open")
	if a := open[0].People[0]; a.Name != "viewer 11" || a.Via != "watchlist" {
		t.Errorf("asker %+v", a)
	}
	if n := w.count(`SELECT (SELECT COUNT(*) FROM keep_titles)+(SELECT COUNT(*) FROM keep_jobs)+(SELECT COUNT(*) FROM keep_reasons)`); n != 0 {
		t.Errorf("%d rows of kept titles before a yes", n)
	}
	if n := must(w.svc.OpenRequests(t.Context(), keeper)); n != 1 {
		t.Errorf("%d open", n)
	}
}

// What can be asked for.
func TestAskIsRefused(t *testing.T) {
	w := newAsksWorld(t)
	w.hidden[child] = film
	for _, tc := range []struct {
		name   string
		viewer int64
		key    core.RatingKey
		via    string
		want   error
	}{
		{"one the child may not see", child, film, "watchlist", ErrNotFound},
		{"an episode", parent, sxe(1, 1), "watchlist", errAsk},
		{"by nobody", 0, film, "watchlist", errAsk},
		{"by no way", parent, film, "", errAsk},
		{"the same film, by one who may", parent, film, "watchlist", nil},
	} {
		if err := w.svc.Ask(t.Context(), tc.viewer, tc.key, Asked{Via: tc.via}); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	if open := w.open(); len(open) != 1 {
		t.Fatalf("open %+v", open)
	}
	w.svc.MaySee = nil
	if err := w.svc.Ask(t.Context(), child, series, Asked{Via: "watchlist"}); err == nil {
		t.Error("asked although nobody knows what the viewer may see")
	}
}

// A yes keeps the film for each who asks, as if the first of them had kept it, and closes
// the request. Whoever answers has no part in it; the history tells of both.
func TestYesKeepsForEach(t *testing.T) {
	w := newAsksWorld(t)
	w.ask(film, child, parent)
	check(t, w.answer(film, RequestAnswer{Yes: true}))
	if got := w.reasons(film); got != "request 11,request 12" {
		t.Errorf("kept for %q", got)
	}
	k := must(w.s.Find(t.Context(), film, ScopeTitle, AutoSlot))
	if jobs := activeJobs(t, w.s, k); k.Profile != "small" || len(jobs) != 1 || jobs[0].Kind != JobAdd {
		t.Errorf("profile %q, jobs %+v", k.Profile, jobs)
	}
	if open := w.open(); len(open) != 0 {
		t.Errorf("still open %+v", open)
	}
	done := w.answered()
	if len(done) != 1 || done[0].Kept == 0 || done[0].People[0].By != keeper.ID {
		t.Fatalf("answered %+v", done)
	}
	wantPeople(t, done[0], "11 approved", "12 approved")
	asked := map[int64]bool{}
	for _, e := range must(w.svc.TitleHistory(t.Context(), keeper, film)) {
		if e.AskedBy != 0 {
			asked[e.AskedBy] = e.ApprovedBy == keeper.ID
		}
	}
	if len(asked) == 0 || !asked[child] {
		t.Errorf("the history has %v", asked)
	}
	// A stop later on was approved by nobody.
	must(w.s.RemoveReason(t.Context(), k.ID, Reason{Reason: ReasonRequest, Source: "11"}))
	must(w.s.RemoveReason(t.Context(), k.ID, Reason{Reason: ReasonRequest, Source: "12"}))
	for _, e := range must(w.svc.TitleHistory(t.Context(), keeper, film)) {
		if e.Event == EventStopped && e.ApprovedBy != 0 {
			t.Errorf("a stop that somebody approved: %+v", e)
		}
	}
}

// What an answer may say, and whose.
func TestAnswerIsRefused(t *testing.T) {
	w := newAsksWorld(t)
	w.ask(film, child)
	q := w.open()[0]
	yes := RequestAnswer{Revision: q.Revision, Yes: true}
	for _, tc := range []struct {
		name string
		by   Principal
		id   int64
		edit func(*RequestAnswer)
		want error
	}{
		{"by one who only looks", actor(3, "sources.view"), q.ID, func(*RequestAnswer) {}, ErrForbidden},
		{"another request", keeper, q.ID + 1, func(*RequestAnswer) {}, ErrNotFound},
		{"one that changed", keeper, q.ID, func(a *RequestAnswer) { a.Revision-- }, ErrStale},
		{"an unknown profile", keeper, q.ID, func(a *RequestAnswer) { a.Profile = "none" }, ErrNoProfile},
		{"a yes with a word", keeper, q.ID, func(a *RequestAnswer) { a.Word = "why" }, ErrAnswer},
		{"a no with a profile", keeper, q.ID, func(a *RequestAnswer) { a.Yes, a.Profile = false, "large" }, ErrAnswer},
		{"a word that is too long", keeper, q.ID, func(a *RequestAnswer) { a.Yes, a.Word = false, strings.Repeat("a", MaxRequestWord+1) }, ErrAnswer},
	} {
		a := yes
		tc.edit(&a)
		if err := w.svc.AnswerRequest(t.Context(), tc.by, tc.id, a); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	w.svc.RequestsKnown = func(context.Context) (bool, error) { return false, nil }
	if err := w.svc.AnswerRequest(t.Context(), keeper, q.ID, yes); !errors.Is(err, ErrOlderServer) {
		t.Errorf("beside an older server: %v", err)
	}
	if got := w.reasons(film); got != "" || len(w.open()) != 1 {
		t.Fatalf("kept for %q after refusals", got)
	}
	w.svc.RequestsKnown = nil
	check(t, w.svc.AnswerRequest(t.Context(), actor(2, "sources.manage"), q.ID, yes))
	if err := w.svc.AnswerRequest(t.Context(), keeper, q.ID, yes); !errors.Is(err, ErrStale) {
		t.Errorf("the second yes: %v", err)
	}
	if got := w.reasons(film); got != "request 11" {
		t.Errorf("kept for %q", got)
	}
}

// A yes that fails on the way leaves the request open and nothing kept.
func TestYesIsWholeOrNothing(t *testing.T) {
	w := newAsksWorld(t)
	w.ask(film, child, parent)
	// The title is kept for both by then, and the second answer cannot be written.
	must(w.db.ExecContext(t.Context(), `CREATE UNIQUE INDEX one_approved ON keep_request_people(request_id) WHERE state='approved'`))
	if err := w.answer(film, RequestAnswer{Yes: true}); err == nil {
		t.Fatal("no error")
	}
	if n := w.count(`SELECT (SELECT COUNT(*) FROM keep_titles)+(SELECT COUNT(*) FROM keep_jobs)`); n != 0 || len(w.open()) != 1 {
		t.Errorf("%d rows are left, open %+v", n, w.open())
	}
}

// The profile is that of the first who asked, the home's if they have none, or the one
// that is chosen. Without any there is no yes.
func TestYesTakesAProfile(t *testing.T) {
	for _, tc := range []struct {
		name, chosen string
		asks         []int64
		none         bool
		want         string
	}{
		{"of the first", "", []int64{parent, child}, false, "large"},
		{"of the home", "", []int64{third, child}, false, "home"},
		{"chosen", "best", []int64{parent}, false, "best"},
		{"none", "", []int64{third}, true, ""},
		{"chosen where there is none", "best", []int64{third}, true, "best"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAsksWorld(t)
			if tc.none {
				clear(w.profile)
			}
			w.ask(film, tc.asks...)
			err := w.answer(film, RequestAnswer{Yes: true, Profile: tc.chosen})
			if tc.want == "" {
				if !errors.Is(err, errNoHomeProfile) || len(w.open()) != 1 {
					t.Fatalf("%v, open %+v", err, w.open())
				}
				return
			}
			check(t, err)
			if k := must(w.s.Find(t.Context(), film, ScopeTitle, AutoSlot)); k.Profile != tc.want {
				t.Errorf("profile %q, want %q", k.Profile, tc.want)
			}
		})
	}
}

// Of a show each gets what they asked for, or what is chosen for all. What is new counts
// from when it was asked for. A title that is kept already is widened and keeps its
// profile.
func TestYesKeepsAShowAsAsked(t *testing.T) {
	one, two := &Policy{Seasons: []int{1}}, &Policy{Seasons: []int{2}, Future: true}
	for _, tc := range []struct {
		name         string
		kept, chosen *Policy
		want         Policy
		profile      string
	}{
		{"as asked", nil, nil, Policy{Seasons: []int{1, 2}, Future: true, Since: testEpoch.Add(time.Minute)}, "small"},
		{"as chosen", nil, &Policy{Seasons: []int{3}}, Policy{Seasons: []int{3}}, "small"},
		{"as chosen, with what is new", nil, &Policy{Seasons: []int{3}, Future: true}, Policy{Seasons: []int{3}, Future: true, Since: testEpoch}, "small"},
		{"kept already", &Policy{Seasons: []int{5}}, nil, Policy{Seasons: []int{1, 2, 5}, Future: true, Since: testEpoch.Add(time.Minute)}, "HD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAsksWorld(t)
			if tc.kept != nil {
				must(w.s.keepShow(t.Context(), Keep{TitleKey: series, Scope: ScopeShow, Slot: AutoSlot, Profile: "HD"}, ShowPolicy{Policy: *tc.kept, Feeds: true, Auto: true}, keeper.reason(), nil))
			}
			check(t, w.svc.Ask(t.Context(), child, series, Asked{Via: "watchlist", Shows: one}))
			w.clock.db = w.clock.db.Add(time.Minute)
			check(t, w.svc.Ask(t.Context(), parent, series, Asked{Via: "watchlist", Shows: two}))
			w.clock.db = w.clock.db.Add(30 * 24 * time.Hour)
			check(t, w.answer(series, RequestAnswer{Yes: true, Shows: tc.chosen}))
			k := must(w.s.Find(t.Context(), series, ScopeShow, AutoSlot))
			sh := must(w.s.readShow(t.Context(), k.ID))
			if got := sh.policy.Policy; got.narrows(tc.want) || tc.want.narrows(got) || k.Profile != tc.profile {
				t.Errorf("kept %+v with %q, want %+v with %q", got, k.Profile, tc.want, tc.profile)
			}
			if got := w.reasons(series); !strings.Contains(got, "request 11,request 12") {
				t.Errorf("kept for %q", got)
			}
		})
	}
}

// What is kept already, as far as it is asked for, is no question.
func TestKeptIsNotAskedFor(t *testing.T) {
	w := newAsksWorld(t)
	must(w.s.Add(t.Context(), Keep{TitleKey: film, Profile: "HD"}, owner))
	must(w.s.keepShow(t.Context(), Keep{TitleKey: series, Scope: ScopeShow, Slot: AutoSlot, Profile: "HD"}, ShowPolicy{Policy: Policy{Seasons: []int{1, 2}}, Feeds: true, Auto: true}, owner, nil))
	for _, tc := range []struct {
		name string
		key  core.RatingKey
		wish *Policy
		want error
	}{
		{"a film", film, nil, ErrKeptAlready},
		{"a season of it", series, &Policy{Seasons: []int{2}}, ErrKeptAlready},
		{"one more season", series, &Policy{Seasons: []int{2, 3}}, nil},
	} {
		if err := w.svc.Ask(t.Context(), child, tc.key, Asked{Via: "watchlist", Shows: tc.wish}); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	// Kept after it was asked for, a yes is one more who wants it.
	k := must(w.s.Find(t.Context(), film, ScopeTitle, AutoSlot))
	must(w.s.RemoveReason(t.Context(), k.ID, owner))
	w.ask(film, child)
	must(w.s.Add(t.Context(), Keep{TitleKey: film, Profile: "HD"}, owner))
	check(t, w.answer(film, RequestAnswer{Yes: true}))
	if k := must(w.s.Find(t.Context(), film, ScopeTitle, AutoSlot)); k.Profile != "HD" || w.reasons(film) != "owner,request 11" {
		t.Errorf("kept with %q for %q", k.Profile, w.reasons(film))
	}
}

// A no keeps nothing and stands until somebody allows the title again. It is no answer to
// others.
func TestNoStandsUntilAllowed(t *testing.T) {
	w := newAsksWorld(t)
	w.ask(film, child)
	check(t, w.answer(film, RequestAnswer{Word: "  too long  "}))
	if q := w.answered()[0]; q.People[0].Word != "too long" || w.reasons(film) != "" {
		t.Errorf("answered %+v, kept for %q", q, w.reasons(film))
	}
	again := func() error { return w.svc.Ask(t.Context(), child, film, Asked{Via: "watchlist"}) }
	w.clock.db = w.clock.db.Add(2 * historyAfter)
	must2(w.s.PruneHistory(t.Context(), 0))
	if err := again(); !errors.Is(err, ErrAnsweredNo) {
		t.Errorf("asked again: %v", err)
	}
	w.ask(film, parent)
	q := w.open()[0]
	wantPeople(t, q, "11 declined", "12 open")
	if err := w.svc.AllowRequest(t.Context(), actor(3, "sources.view"), q.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("allowed by one who only looks: %v", err)
	}
	check(t, w.svc.AllowRequest(t.Context(), keeper, q.ID))
	if err := w.svc.AllowRequest(t.Context(), keeper, q.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("allowed twice: %v", err)
	}
	check(t, again())
	wantPeople(t, w.open()[0], "12 open", "11 open")
}

// A person has AsksOpen open requests at most, whatever others have.
func TestTenOpenRequests(t *testing.T) {
	w := newAsksWorld(t)
	for n := range int64(AsksOpen) {
		w.ask(core.MovieKey(600+n), child)
	}
	more := func() error { return w.svc.Ask(t.Context(), child, film, Asked{Via: "watchlist"}) }
	if err := more(); !errors.Is(err, ErrAsksFull) {
		t.Errorf("the eleventh: %v", err)
	}
	w.ask(film, parent)
	check(t, w.answer(core.MovieKey(600), RequestAnswer{}))
	check(t, more())
	if err := w.svc.Ask(t.Context(), child, series, Asked{Via: "watchlist"}); !errors.Is(err, ErrAsksFull) {
		t.Errorf("the next one: %v", err)
	}
}

// After a yes a request shows how its title stands now, by the rule of the kept list, and
// not what was so when it was answered.
func TestAnsweredShowsTheTitle(t *testing.T) {
	copies, _ := newListWorld(t)
	w := newAsksWorldOn(t, copies.s, copies.db, copies.clock)
	ctx := t.Context()
	w.ask(film, child)
	check(t, w.answer(film, RequestAnswer{Yes: true, Profile: "4K"}))
	k := must(w.s.Find(ctx, film, ScopeTitle, AutoSlot))
	for _, step := range []struct {
		name string
		do   func()
		want ListStatus
	}{
		{"just answered", func() {}, StatusLooking},
		{"nothing found", func() {
			j := activeJobs(t, w.s, k)[0]
			j.Status, j.Outcome, j.WaitUntil = JobParked, JobExhausted, w.clock.db.Add(48*time.Hour)
			must(w.s.UpdateJob(ctx, j))
		}, StatusProblem},
		{"there", func() {
			copies.exec(`DELETE FROM keep_jobs`)
			copies.readyFilm(501, "p", "a")
		}, StatusReady},
		{"its copy lost", func() { copies.exec(`UPDATE keep_routes SET status='gone'`) }, StatusProblem},
		{"looked for again", func() { must(w.s.AddJob(ctx, Job{KeepID: k.ID, TitleKey: film, Kind: JobRetry})) }, StatusLooking},
		{"not kept any more", func() {
			must(w.s.RemoveReason(ctx, k.ID, owner))
			must(w.s.RemoveReason(ctx, k.ID, Reason{Reason: ReasonRequest, Source: "11"}))
		}, 0},
	} {
		step.do()
		q := must(w.svc.Requests(ctx, keeper, false, RequestsAt{}, 10, Evidence{Configured: copies.configured()}))
		if len(q) != 1 || q[0].Kept != step.want {
			t.Errorf("%s: %+v, want %v", step.name, q, step.want)
		}
	}
}

// Who asks is told only to whoever may see that viewer, and who answered to the owner.
func TestWhoAsksIsPrivate(t *testing.T) {
	w := newAsksWorld(t)
	w.svc.MayTarget = func(_ context.Context, id int64, _ bool) bool { return id == child }
	w.ask(film, child, parent)
	check(t, w.answer(film, RequestAnswer{}))
	for _, tc := range []struct {
		name string
		p    Principal
		want string
	}{
		{"the owner", keeper, "11 viewer 11 1,12 viewer 12 1"},
		{"sees watchlists", actor(3, "sources.view", "viewers.view", "library.view"), "11 viewer 11 0,0  0"},
		{"sees viewers", actor(3, "sources.view", "viewers.view"), "0  0,0  0"},
		{"sees sources only", actor(3, "sources.view"), "0  0,0  0"},
		{"one of them", actor(parent, "sources.view"), "0  0,12 viewer 12 0"},
	} {
		var got []string
		for _, a := range must(w.svc.Requests(t.Context(), tc.p, false, RequestsAt{}, 10, Evidence{}))[0].People {
			got = append(got, fmt.Sprint(a.Viewer, " ", a.Name, " ", a.By))
		}
		if s := strings.Join(got, ","); s != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, s, tc.want)
		}
	}
	if _, err := w.svc.Requests(t.Context(), actor(3, "viewers.view"), true, RequestsAt{}, 10, Evidence{}); !errors.Is(err, ErrForbidden) {
		t.Errorf("without the right to see sources: %v", err)
	}
}

// Open requests come oldest first, answered ones latest first, page by page.
func TestRequestPages(t *testing.T) {
	w := newAsksWorld(t)
	for n := range int64(5) {
		w.ask(core.MovieKey(700+n), child)
	}
	walk := func(open bool) (out []core.RatingKey) {
		t.Helper()
		var at RequestsAt
		for range 9 {
			page := must(w.svc.Requests(t.Context(), keeper, open, at, 2, Evidence{}))
			if len(page) == 0 {
				return out
			}
			for _, q := range page {
				if out = append(out, q.Title); open {
					at = RequestsAt{q.OpenedAt, q.ID}
				} else {
					at = RequestsAt{q.AnsweredAt, q.ID}
				}
			}
		}
		t.Fatal("the pages do not end")
		return nil
	}
	var want []core.RatingKey
	for n := range int64(5) {
		want = append(want, core.MovieKey(700+n))
	}
	if got := walk(true); !slices.Equal(got, want) {
		t.Errorf("open %v", got)
	}
	for _, key := range want { // all at one time
		check(t, w.answer(key, RequestAnswer{}))
	}
	slices.Reverse(want)
	if got := walk(false); !slices.Equal(got, want) {
		t.Errorf("answered %v", got)
	}
}

// What is new at a time is one notification. Each request is told of once, and not at all
// if somebody saw it before; none depends on what became of another.
func TestRequestsAreOneNotification(t *testing.T) {
	o := newOwner(t)
	svc := Service{Store: o.s, MaySee: func(context.Context, int64, core.RatingKey) (bool, error) { return true, nil }}
	ask := func(n, viewer int64) {
		t.Helper()
		check(t, svc.Ask(t.Context(), viewer, core.MovieKey(n), Asked{Via: "watchlist"}))
	}
	see := func() {
		t.Helper()
		var ids []int64
		for _, q := range must(svc.Requests(t.Context(), keeper, true, RequestsAt{}, 50, Evidence{})) {
			ids = append(ids, q.ID)
		}
		check(t, svc.SeeRequests(t.Context(), keeper, ids))
	}
	o.hears("nothing", 0)
	ask(1, child)
	ask(2, child)
	ask(1, parent)
	o.hears("just now", 0)
	o.hears("two titles", 2*alertEvery, "requests 2 "+core.MovieKey(1).String()+":+0 "+core.MovieKey(2).String()+":+0")
	ask(3, child)
	o.hears("just now", 0)
	o.hears("one more, and only that one", 2*alertEvery, "requests 1 "+core.MovieKey(3).String()+":+0")
	o.hears("told already", time.Hour)
	see()
	o.hears("seen", alertEvery)
	ask(3, parent)
	o.hears("just now", 0)
	o.hears("one more person for one that was seen", 2*alertEvery)
	ask(4, child)
	o.hears("just now", 0)
	o.hears("one after that", 2*alertEvery, "requests 1 "+core.MovieKey(4).String()+":+0")
	if err := svc.SeeRequests(t.Context(), actor(3, "sources.view"), []int64{1}); !errors.Is(err, ErrForbidden) {
		t.Errorf("seen by one who cannot answer: %v", err)
	}
	see()
	o.hears("seen again", alertEvery)
	ask(5, child)
	o.hears("just now", 0)
	for _, q := range must(svc.Requests(t.Context(), keeper, true, RequestsAt{}, 50, Evidence{})) {
		if q.Title == core.MovieKey(5) {
			check(t, svc.AnswerRequest(t.Context(), keeper, q.ID, RequestAnswer{Revision: q.Revision}))
		}
	}
	o.hears("answered before it was told", 2*alertEvery)
}

// Somebody saw some of what was told, and more than one page can show is open: what is
// asked after that is told of all the same.
func TestLaterRequestsAreToldToo(t *testing.T) {
	o := newOwner(t)
	svc := Service{Store: o.s, MaySee: func(context.Context, int64, core.RatingKey) (bool, error) { return true, nil }}
	ask := func(n int64) {
		t.Helper()
		check(t, svc.Ask(t.Context(), 100+n/AsksOpen, core.MovieKey(n), Asked{Via: "watchlist"}))
		o.clock.db = o.clock.db.Add(time.Second)
	}
	told := func(what string, want int) {
		t.Helper()
		o.clock.db = o.clock.db.Add(2 * alertEvery)
		n := 0
		for _, a := range o.due() {
			check(t, o.s.TellAlert(t.Context(), a, func(context.Context, *sql.Tx) error { return nil }))
			if n += a.Count; a.Kind != AlertRequests || len(a.First) != min(a.Count, alertNames) {
				t.Errorf("%s: told %+v", what, a)
			}
		}
		if n != want {
			t.Errorf("%s: told of %d, want %d", what, n, want)
		}
	}
	for n := range int64(51) {
		ask(n + 1)
	}
	o.hears("just now", 0)
	told("all of them in one", 51)
	page := must(svc.Requests(t.Context(), keeper, true, RequestsAt{}, 50, Evidence{}))
	var ids []int64
	for _, q := range page {
		ids = append(ids, q.ID)
	}
	ask(52)
	o.hears("just now", 0)
	check(t, svc.SeeRequests(t.Context(), keeper, ids))
	told("one was asked before the first page was seen", 1)
	for n := range int64(3) {
		ask(53 + n)
		o.hears("just now", 0)
		told("each later one", 1)
	}
	// One that got a no opens again for somebody else: that is news too.
	again := must(svc.Requests(t.Context(), keeper, true, RequestsAt{}, 100, Evidence{}))[54]
	check(t, svc.AnswerRequest(t.Context(), keeper, again.ID, RequestAnswer{Revision: again.Revision}))
	check(t, svc.Ask(t.Context(), 200, again.Title, Asked{Via: "watchlist"}))
	o.hears("just now", 0)
	told("asked again after a no", 1)
	if open := must(svc.Requests(t.Context(), keeper, true, RequestsAt{}, 100, Evidence{})); len(open) != 55 || open[49].New || !open[50].New || !open[54].New {
		t.Errorf("%d are open, new are not those that nobody saw", len(open))
	}
}

// Two titles that become one are one question. Of a person's two rows the one that waits
// stays.
func TestRekeyRequests(t *testing.T) {
	other := core.MovieKey(502)
	rekey := func(w *asksWorld, from, to core.RatingKey) {
		w.Helper()
		tx := must(w.db.BeginTx(w.Context(), nil))
		defer tx.Rollback()
		check(w.T, RekeyRequests(w.Context(), tx, from, to))
		check(w.T, tx.Commit())
	}
	t.Run("alone", func(t *testing.T) {
		w := newAsksWorld(t)
		w.ask(film, child)
		before := w.open()[0].Revision
		rekey(w, film, other)
		if q := w.open(); len(q) != 1 || q[0].Title != other || q[0].Revision == before {
			t.Errorf("open %+v", q)
		}
	})
	t.Run("both", func(t *testing.T) {
		w := newAsksWorld(t)
		w.ask(film, child, parent)
		w.ask(other, child)
		check(t, w.answer(other, RequestAnswer{}))
		w.ask(other, third)
		rekey(w, film, other)
		q := w.open()
		if len(q) != 1 || q[0].Title != other || !q[0].OpenedAt.Equal(testEpoch) {
			t.Fatalf("open %+v", q)
		}
		wantPeople(t, q[0], "11 open", "12 open", "13 open")
	})
	t.Run("answered here, answered there", func(t *testing.T) {
		w := newAsksWorld(t)
		w.ask(film, child)
		check(t, w.answer(film, RequestAnswer{Word: "there"}))
		w.ask(other, child)
		check(t, w.answer(other, RequestAnswer{Word: "here"}))
		rekey(w, film, other)
		q := w.answered()
		if len(q) != 1 || len(q[0].People) != 1 || q[0].People[0].Word != "here" {
			t.Errorf("answered %+v", q)
		}
	})
}

// Old approvals are forgotten, and what was kept by them stays kept.
func TestPruneRequests(t *testing.T) {
	w := newAsksWorld(t)
	w.ask(film, child)
	check(t, w.answer(film, RequestAnswer{Yes: true}))
	w.ask(series, child)
	w.clock.db = w.clock.db.Add(historyAfter + time.Hour)
	must2(w.s.PruneHistory(t.Context(), 0))
	if done := w.answered(); len(done) != 1 {
		t.Errorf("one that can still come, and nobody was told: %+v", done)
	}
	must(w.db.ExecContext(t.Context(), `UPDATE keep_request_people SET told=1 WHERE state='approved'`))
	must2(w.s.PruneHistory(t.Context(), 0))
	if done := w.answered(); len(done) != 0 || len(w.open()) != 1 || w.reasons(film) != "request 11" {
		t.Errorf("answered %+v, open %+v, kept for %q", done, w.open(), w.reasons(film))
	}
	check(t, w.answer(series, RequestAnswer{Yes: true}))
	must(w.svc.Stop(t.Context(), keeper, series))
	w.clock.db = w.clock.db.Add(historyAfter + time.Hour)
	must2(w.s.PruneHistory(t.Context(), 0))
	if done := w.answered(); len(done) != 0 {
		t.Errorf("one that is not kept any more cannot come: %+v", done)
	}
}

// Whoever asks, answers and stops at the same time: one title is one question with all
// who ask, it is answered once, and nobody waits for nobody.
func TestRequestsAtOnce(t *testing.T) {
	w := newAsksWorld(t)
	ctx := t.Context()
	all := func(n int, do func(int) error) (errs []error) {
		errs = make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() { errs[i] = do(i) })
		}
		wg.Wait()
		return errs
	}
	for _, err := range all(8, func(i int) error { return w.svc.Ask(ctx, 20+int64(i), film, Asked{Via: "watchlist"}) }) {
		check(t, err)
	}
	open := w.open()
	if len(open) != 1 || len(open[0].People) != 8 {
		t.Fatalf("open %+v", open)
	}
	yes := 0
	for _, err := range all(4, func(int) error {
		return w.svc.AnswerRequest(ctx, keeper, open[0].ID, RequestAnswer{Revision: open[0].Revision, Yes: true})
	}) {
		if err == nil {
			yes++
		} else if !errors.Is(err, ErrStale) {
			t.Error(err)
		}
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_reasons`); yes != 1 || n != 8 {
		t.Errorf("%d answers, kept for %d", yes, n)
	}
	must(w.svc.Stop(ctx, keeper, film))
	for round := range int64(5) {
		w.ask(film, 40+round)
		q := w.open()[0]
		for _, err := range all(3, func(i int) error {
			switch i {
			case 0:
				return w.svc.AnswerRequest(ctx, keeper, q.ID, RequestAnswer{Revision: q.Revision, Yes: true})
			case 1:
				return w.svc.Ask(ctx, 60+round, film, Asked{Via: "watchlist"})
			}
			_, err := w.svc.Stop(ctx, keeper, film)
			return err
		}) {
			if err != nil && !errors.Is(err, ErrStale) && !errors.Is(err, ErrKeptAlready) && !errors.Is(err, ErrNotFound) {
				t.Error(err)
			}
		}
		for _, q := range w.open() {
			check(t, w.svc.AnswerRequest(ctx, keeper, q.ID, RequestAnswer{Revision: q.Revision}))
		}
		if _, err := w.svc.Stop(ctx, keeper, film); err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
}

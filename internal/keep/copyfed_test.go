package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// copyHousehold is a household with feeds whose titles have copies.
type copyHousehold struct {
	*fedHousehold
	ready    *readyWorld
	copies   int
	off      bool  // the profiles replace nothing
	fails    error // of a comparison
	older    bool  // a server does not know upgrades
	compared int
	most     map[string]int // the height that a profile wants no more than
	binds    func(ctx context.Context, show int64, content string, keeps []int64) (map[int64]Filled, error)
}

func newCopyHousehold(t *testing.T) *copyHousehold {
	t.Helper()
	w := &copyHousehold{fedHousehold: newFedHousehold(t)}
	must(vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: w.db}))
	nameTables(t, w.db)
	w.ready = &readyWorld{t: t, db: w.db, s: w.s, clock: w.clock, creds: map[string]string{}}
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.ready.configured()} })
	w.ready.account("rd", "cred", "a")
	w.term()
	return w
}

// term begins a new term of the leader, as household.term does.
func (w *copyHousehold) term() {
	w.fedHousehold.term()
	// Better by the height that the names say, or as a repair of the same group.
	w.seasons.Better = func(_ *core.Title, profile string, held, c core.KeepCopy) (core.KeepComparison, error) {
		w.compared++
		h, r := releaseparse.Parse(held.Name), releaseparse.Parse(c.Name)
		was, _ := releaseparse.ReleaseCut(held.Name, "", nil)
		cut, said := releaseparse.ReleaseCut(c.Name, "", nil)
		switch {
		case w.fails != nil:
			return core.KeepComparison{}, w.fails
		case w.off:
			return core.KeepComparison{Why: core.KeepWhyOff}, nil
		case cut != was && (said || r.Height > 0):
			return core.KeepComparison{Why: core.KeepWhyOtherCut}, nil
		case r.Height == 0:
			return core.KeepComparison{Why: core.KeepWhyUnknownCandidate}, nil
		case r.Height > h.Height && (w.most[profile] == 0 || r.Height <= w.most[profile]):
			return core.KeepComparison{Better: true, Why: core.KeepWhyQuality}, nil
		case r.Height == h.Height && r.Proper && !h.Proper && r.Group == h.Group:
			return core.KeepComparison{Better: true, Why: core.KeepWhyRevision}, nil
		}
		return core.KeepComparison{Why: core.KeepWhySame}, nil
	}
	w.seasons.BindBetter = w.binds
	w.seasons.UpgradesKnown = func(context.Context) (bool, error) { return !w.older, nil }
}

func (w *copyHousehold) exec(q string, args ...any) {
	w.t.Helper()
	must(w.db.ExecContext(w.t.Context(), q, args...))
}

// has gives the title at key, which a person keeps unless somebody does already, a
// copy that is there.
func (w *copyHousehold) has(key core.RatingKey, name string) Keep {
	w.t.Helper()
	ctx := w.t.Context()
	k, err := w.s.Find(ctx, key, ScopeTitle, AutoSlot)
	if err != nil {
		if key.Kind() == core.KindEpisode {
			w.airs(key.TMDB(), key.Season(), key.Episode(), day(1))
		}
		k = must(w.s.Add(ctx, Keep{TitleKey: key, Profile: "HD"}, owner))
	}
	return w.holds(k, name)
}

// holds gives the row k of a title such a copy.
func (w *copyHousehold) holds(k Keep, name string) Keep {
	w.t.Helper()
	ctx := w.t.Context()
	w.copies++
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("rel", w.copies), Protocol: core.ProtocolTorrent, ContentKey: hashOf(w.copies), VaultKey: w.ready.descriptor(w.copies, int64(w.copies)), Name: name, Size: 9}))
	check(w.t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "rd", AccountFP: "a", ItemID: fmt.Sprint("item", w.copies), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: w.clock.db}))
	w.ready.bind(k, h, true)
	return must(w.s.Get(ctx, k.ID))
}

// upgrades are the jobs that nobody pressed for, with what each was offered.
func (w *copyHousehold) upgrades() (jobs []Job, offers []string) {
	w.t.Helper()
	for _, id := range must(w.s.readIDs(w.t.Context(), `SELECT id FROM keep_jobs WHERE kind='upgrade' AND batch='' ORDER BY id`)) {
		j := must(w.s.Job(w.t.Context(), id))
		picks, _ := j.Answer()
		var names []string
		for _, p := range picks {
			names = append(names, cmp.Or(w.names[p.Content], p.Release))
		}
		jobs, offers = append(jobs, j), append(offers, strings.Join(names, " "))
	}
	return jobs, offers
}

// ends ends the last upgrade, if that is at work, as set says, or as one that found nothing.
func (w *copyHousehold) ends(set func(*Job)) {
	w.t.Helper()
	jobs, _ := w.upgrades()
	if len(jobs) == 0 || !jobs[len(jobs)-1].active() {
		return
	}
	j := jobs[len(jobs)-1]
	if set != nil {
		set(&j)
	} else {
		picks, _ := j.Answer()
		for _, p := range picks {
			j = NoteAttempts(j, []Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: AttemptUnfit}}, w.clock.db)
		}
	}
	if j.active() {
		j.EndUpgrade()
	}
	must(w.s.UpdateJob(w.t.Context(), j))
}

func (w *copyHousehold) wants(what string, want ...string) {
	w.t.Helper()
	if _, got := w.upgrades(); !slices.Equal(got, want) {
		w.t.Errorf("%s: offered %q, want %q", what, got, want)
	}
}

func filmIn(height int) string { return fmt.Sprintf("Film.Number1.2020.%dp.WEB.H264-GRP", height) }

// What a feed brings is offered to a title that has its copy if it is better by its
// name, and only to one that may have another by itself. What is not better writes
// nothing, and nobody is asked for anything.
func TestCopyTakesTheBetterOfTheFeeds(t *testing.T) {
	film := core.MovieKey(1)
	sql := func(q string, args ...any) func(*copyHousehold) {
		return func(w *copyHousehold) { w.exec(q, args...) }
	}
	brings := func(what, source, name string) func(*copyHousehold) {
		return func(w *copyHousehold) { w.brings(what, source, name, 1) }
	}
	better := brings("x", "one", filmIn(2160))
	for _, tc := range []struct {
		name string
		do   []func(*copyHousehold)
		want string // the job's offer, "" for no job
	}{
		{"better", []func(*copyHousehold){better}, "x"},
		{"as good", []func(*copyHousehold){brings("x", "one", filmIn(1080))}, ""},
		{"worse", []func(*copyHousehold){brings("x", "one", filmIn(720))}, ""},
		{"a repair by its group", []func(*copyHousehold){brings("x", "one", "Film.Number1.2020.PROPER.1080p.WEB.H264-GRP")}, "x"},
		{"a repair by another group", []func(*copyHousehold){brings("x", "one", "Film.Number1.2020.PROPER.1080p.WEB.H264-ELSE")}, ""},
		{"nobody can tell", []func(*copyHousehold){brings("x", "one", "Film.Number1.2020.WEB.H264-GRP")}, ""},
		{"of another film", []func(*copyHousehold){brings("x", "one", "Film.Number2.2020.2160p.WEB.H264-GRP")}, ""},
		{"the ranking does not take it", []func(*copyHousehold){func(w *copyHousehold) { w.brings("x", "one", filmIn(2160), 0) }}, ""},
		{"two that are better", []func(*copyHousehold){better, brings("y", "one", "Film.Number1.2020.2160p.WEB.H264-TWO")}, "x y"},
		{"one in two feeds", []func(*copyHousehold){better, brings("x", "two", filmIn(2160))}, "x"},
		{"one with a name that says less", []func(*copyHousehold){better, brings("x", "two", "Film.Number1.2020.WEB.H264-GRP")}, "x"},
		{"one with a name that says otherwise", []func(*copyHousehold){better, brings("x", "two", filmIn(1080))}, ""},
		{"what it has, by another name", []func(*copyHousehold){better, func(w *copyHousehold) { w.exec(`UPDATE keep_holds SET content_key=?`, fedHash("x")) }}, ""},
		{"what it let go before", []func(*copyHousehold){better, func(w *copyHousehold) {
			w.exec(`INSERT INTO keep_replaced(keep_id,protocol,content_key,name,why,at) VALUES(1,'torrent',?,'before','quality',0)`, fedHash("x"))
		}}, ""},
		{"upgrades off", []func(*copyHousehold){better, func(w *copyHousehold) { w.off = true }}, ""},
		{"an older server", []func(*copyHousehold){better, func(w *copyHousehold) { w.older = true }}, ""},
		{"no adds", []func(*copyHousehold){better, func(w *copyHousehold) { w.adds = false }}, ""},
		{"every account full", []func(*copyHousehold){better, func(w *copyHousehold) {
			w.exec(`INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, ms(w.clock.db.Add(time.Hour)))
		}}, ""},
		{"a list wants it", []func(*copyHousehold){better, sql(`UPDATE keep_reasons SET reason='list',source='1'`)}, "x"},
		{"its list wants it no more", []func(*copyHousehold){better, sql(`UPDATE keep_reasons SET reason='left',source='1'`)}, ""},
		{"nobody keeps it", []func(*copyHousehold){better, func(w *copyHousehold) { must(w.s.RemoveReason(w.t.Context(), 1, owner)) }}, ""},
		{"chosen by a person", []func(*copyHousehold){better, sql(`UPDATE keep_bindings SET bound_by='pick'`)}, ""},
		{"pinned", []func(*copyHousehold){better, sql(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, film)}, ""},
		{"lost", []func(*copyHousehold){better, func(w *copyHousehold) { w.ready.lose(1) }}, ""},
		{"gone, and nobody wrote it down yet", []func(*copyHousehold){better, sql(`UPDATE keep_routes SET status='gone'`)}, ""},
		{"its account is not believed", []func(*copyHousehold){better, sql(`INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`)}, ""},
		{"kept for another episode", []func(*copyHousehold){better, sql(`UPDATE keep_bindings SET renumbered_at=1,renumbered_revision=revision`)}, ""},
		{"a person looks for a better one", []func(*copyHousehold){better, func(w *copyHousehold) { w.ready.upgrade(1) }}, ""},
		{"an add is open", []func(*copyHousehold){better, func(w *copyHousehold) {
			j := w.ready.at(w.ready.upgrade(1))
			must(w.s.BeginDispatch(w.t.Context(), dispatchFor(j, "d", hashA)))
			w.exec(`UPDATE keep_jobs SET status='cancelled',lease_until=0,owner_node=''`)
		}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.has(film, filmIn(1080))
			w.work()
			for _, do := range tc.do {
				do(w)
			}
			bound := func() string { return fmt.Sprintf("%+v", must(w.s.Bindings(t.Context(), 1))) }
			before := bound()
			w.told()
			var want []string
			if tc.want != "" {
				want = []string{tc.want}
			}
			w.wants(tc.name, want...)
			if b := bound(); b != before || len(w.searches) != 0 || len(w.sent) != 0 {
				t.Errorf("bound to %s, searched %v, sent %v", b, w.searches, w.sent)
			}
		})
	}
}

const (
	seriesIn = "Series.Number1.S01E%02d.%dp.WEB.H264-GRP"
	fourK    = "Series.Number1.S01.2160p.WEB.H264-GRP"
)

// An episode that only a show keeps gets a better copy from the feeds while the show
// gets its episodes by itself and from the feeds. One that a person keeps too gets it
// whatever the show says.
func TestCopyOfAShow(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name string
		edit ShowEdit
		own  bool
		want string
	}{
		{"by itself, and from the feeds", ShowEdit{}, false, "x"},
		{"by itself, not from the feeds", ShowEdit{Feeds: &no}, false, ""},
		{"not by itself", ShowEdit{Auto: &no}, false, ""},
		{"not by itself, but a person keeps the episode", ShowEdit{Auto: &no, Feeds: &no}, true, "x"},
		{"on again", ShowEdit{Auto: &yes, Feeds: &yes}, false, "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			show := w.keep(1, 2)
			for e := 1; e <= 2; e++ {
				w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
			}
			w.settles()
			if tc.edit != (ShowEdit{}) {
				w.edit(show, tc.edit)
			}
			if tc.own {
				k := must(w.s.Find(t.Context(), core.EpisodeKey(1, 1, 2), ScopeTitle, AutoSlot))
				must(w.s.Add(t.Context(), Keep{TitleKey: k.TitleKey, Profile: k.Profile}, owner))
			}
			w.brings("x", "one", fmt.Sprintf(seriesIn, 2, 2160), 1)
			w.told()
			jobs, offers := w.upgrades()
			if tc.want == "" && len(jobs) != 0 || tc.want != "" && (len(jobs) != 1 || offers[0] != tc.want || jobs[0].TitleKey != core.EpisodeKey(1, 1, 2)) {
				t.Fatalf("offered %q to %+v, want %q", offers, jobs, tc.want)
			}
			if tc.want == "" {
				return
			}
			// Asked again when it is claimed, sent and bound.
			for _, change := range []struct {
				name string
				edit ShowEdit
				may  bool
			}{{"off", ShowEdit{Auto: &no}, tc.own}, {"no feeds", ShowEdit{Auto: &yes, Feeds: &no}, tc.own}, {"on", ShowEdit{Feeds: &yes}, true}} {
				w.edit(show, change.edit)
				if ok := must(w.s.permitted(t.Context(), jobs[0])); ok != change.may {
					t.Errorf("%s: permitted %v", change.name, ok)
				}
				if ok := must(w.s.permittedAdd(t.Context(), Dispatch{JobID: jobs[0].ID, KeepID: jobs[0].KeepID, TitleKey: jobs[0].TitleKey}, "")); ok != change.may {
					t.Errorf("%s: its add permitted %v", change.name, ok)
				}
			}
		})
	}
}

// Of a pack the last episode it betters is asked for first, and the others in their
// turn; those that nobody calls better or that the pack does not have are not.
func TestCopyOfAPack(t *testing.T) {
	w := newCopyHousehold(t)
	w.gaps = func(what string, e *core.Title) bool { return what == "p" && e.Episode == 4 }
	w.keep(1, 5)
	for e := 1; e <= 5; e++ {
		height := 1080
		if e == 5 {
			height = 2160
		}
		w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, height))
	}
	w.settles()
	w.brings("p", "one", "Series.Number1.S01.2160p.WEB.H264-GRP", 1)
	w.told()
	for range 5 {
		w.ends(nil)
		w.later(seasonRetry)
		w.work()
	}
	jobs, offers := w.upgrades()
	var got []int
	for _, j := range jobs {
		got = append(got, j.TitleKey.Episode())
	}
	if !slices.Equal(got, []int{3, 2, 1}) || !slices.Equal(offers, []string{"p", "p", "p"}) {
		t.Errorf("offered %q to %v", offers, got)
	}
}

// Upgrades follow each other without a pause and without a number for a day. The next one
// waits only while the one before runs or is about to, and for nothing that this waits for.
// That is the same when another server leads.
func TestCopiesFollowEachOther(t *testing.T) {
	const films = 30
	for _, tc := range []struct {
		name, set string
		next      bool
	}{
		{"not begun", `status='queued'`, false},
		{"at work", `status='running'`, false},
		{"waits for something", `status='waiting',outcome='waiting'`, true},
		{"waits for an account", `status='waiting',outcome='waiting',wait_account_fp='a'`, true},
		{"downloads", `status='waiting',outcome='downloading'`, true},
		{"over", `status='failed',outcome='exhausted',due_at=NULL`, true},
	} {
		for _, anew := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a new leader each time %v", tc.name, anew), func(t *testing.T) {
				w := newCopyHousehold(t)
				for n := int64(1); n <= films; n++ {
					w.has(core.MovieKey(n), filmName(n))
					w.brings(fmt.Sprint("x", n), "one", fmt.Sprintf("Film.Number%d.2020.2160p.WEB.H264-GRP", n), 1)
				}
				begun, want := 0, 0
				for range films + 2 {
					if anew {
						w.term()
					}
					if w.told(); want == 0 || tc.next {
						want = min(want+1, films)
					}
					jobs, _ := w.upgrades()
					if begun = len(jobs); begun != want {
						t.Fatalf("%d were begun, want %d", begun, want)
					}
					w.exec(`UPDATE keep_jobs SET ` + tc.set + ` WHERE kind='upgrade'`)
				}
				// None begins while the accounts are full.
				w.has(core.MovieKey(films+1), filmName(films+1))
				w.brings("last", "one", fmt.Sprintf("Film.Number%d.2020.2160p.WEB.H264-GRP", films+1), 1)
				w.exec(`INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, ms(w.clock.db.Add(time.Hour)))
				if w.told(); tc.next {
					if jobs, _ := w.upgrades(); len(jobs) != want {
						t.Errorf("%d begun without room", len(jobs)-want)
					}
				}
			})
		}
	}
}

// The episodes of one show follow each other too, and a missing film comes before them all.
func TestCopiesOfOneShowFollowEachOther(t *testing.T) {
	const episodes = 30
	w := newCopyHousehold(t)
	w.keep(1, episodes)
	for e := 1; e <= episodes; e++ {
		w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
	}
	w.settles()
	began := w.clock.db
	for e := 1; e <= episodes; e++ {
		w.brings(fmt.Sprint("x", e), "one", fmt.Sprintf(seriesIn, e, 2160), 1)
	}
	for n := 1; n <= episodes; n++ {
		w.told()
		jobs, _ := w.upgrades()
		if len(jobs) != n || jobs[n-1].TitleKey.Episode() != episodes+1-n {
			t.Fatalf("%d were begun after %d ends", len(jobs), n-1)
		}
		if n == episodes/2 {
			missing := must(w.s.AddJob(t.Context(), Job{KeepID: must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(9), Profile: "HD"}, owner)).ID, TitleKey: core.MovieKey(9), Kind: JobAdd}))
			if due := must(w.s.DueJobs(t.Context(), 1)); len(due) != 1 || due[0].ID != missing.ID {
				t.Errorf("first due %+v", due)
			}
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE id=?`, missing.ID)
		}
		w.ends(nil)
	}
	if !w.clock.db.Equal(began) {
		t.Errorf("it took %s", w.clock.db.Sub(began))
	}
}

// One release on its way is one job, however many titles it is better for: the others have
// it once it is there. Another title's upgrade goes on beside it, and so does an episode's for
// which something else is better, but not one's that could only have less than what comes.
func TestCopiesOfAPackOnItsWay(t *testing.T) {
	const episodes = 20
	for _, tc := range []struct{ name, set string }{
		{"downloads", `status='waiting',outcome='downloading',owner_node='',lease_until=0`},
		{"waits for its account", `status='waiting',outcome='waiting',wait_account_fp='a',owner_node='',lease_until=0`},
	} {
		for _, anew := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a new leader each time %v", tc.name, anew), func(t *testing.T) {
				w := newCopyHousehold(t)
				w.keep(1, episodes)
				for e := 1; e <= episodes; e++ {
					w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
				}
				w.has(core.MovieKey(1), filmName(1))
				feeds := w.feeds()
				rank := feeds.Rank
				feeds.Rank = func(ctx context.Context, titles []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) []core.KeepSeasonReview {
					rows = slices.Clone(rows)
					slices.SortStableFunc(rows, func(a, b core.Release) int { return strings.Compare(w.names[a.InfoHash], w.names[b.InfoHash]) })
					return rank(ctx, titles, rows, giveWay)
				}
				asked := w.packs(nil)
				w.settles()
				w.brings("e", "one", fmt.Sprintf(seriesIn, 7, 2160), 1) // ranked before the pack
				w.brings("p", "one", fourK, 1)
				w.brings("q", "one", fmt.Sprintf(seriesIn, 8, 2160), 1) // and after it
				w.told()
				jobs, offers := w.upgrades()
				if len(jobs) != 1 || offers[0] != "p" || jobs[0].TitleKey != core.EpisodeKey(1, 1, episodes) {
					t.Fatalf("offered %q to %+v", offers, jobs)
				}
				pack := jobs[0]
				if j := w.ready.at(pack); strings.HasPrefix(tc.name, "downloads") {
					must(w.s.BeginDispatch(t.Context(), dispatchFor(j, "a", fedHash("p"))))
				}
				w.exec(`UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, pack.ID)
				w.brings("x", "one", "Film.Number1.2020.2160p.WEB.H264-GRP", 1)
				w.compared = 0
				for range 5 {
					if anew {
						w.term()
					}
					w.told()
					w.exec(`UPDATE keep_jobs SET `+tc.set+` WHERE kind='upgrade' AND id<>?`, pack.ID)
					w.later(refusedAgain)
				}
				if _, offers = w.upgrades(); len(offers) != 3 || !slices.Contains(offers, "x") || !slices.Contains(offers, "e") {
					t.Fatalf("offered %q", offers)
				}
				if w.compared > 5*4*3 { // the film and the one episode, and none for each of the season
					t.Errorf("compared %d times", w.compared)
				}
				w.exec(`DELETE FROM keep_dispatches`)
				w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE kind='upgrade'`)
				w.ties(core.EpisodeKey(1, 1, episodes), "p", fourK)
				w.told()
				if len(*asked) != 1 || !strings.HasPrefix((*asked)[0], "p: ") || len(strings.Fields((*asked)[0])) != 1+episodes-1 {
					t.Errorf("then the files were compared of %q", *asked)
				}
			})
		}
	}
}

// What the feeds bring for an old episode of a long anime is not lost behind the last ones,
// by either of its numbers. A row that is numbered in a third way is asked about for the last
// ones alone, so that not every row is compared with every episode.
func TestCopyOfAnOldEpisode(t *testing.T) {
	const last = 2*fedPart + 10
	for _, tc := range []struct {
		name string
		info core.ReleaseInfo
		want bool // of episode 2, the 502nd of the show
	}{
		{"its number", core.ReleaseInfo{Episodes: []int{2}}, true},
		{"its number in the whole show", core.ReleaseInfo{AbsoluteEpisodes: []int{502}}, true},
		{"one of several", core.ReleaseInfo{Seasons: []int{1}, Episodes: []int{1, 2, 3}}, true},
		{"a pack without a number", core.ReleaseInfo{Seasons: []int{1}}, true},
		{"another number", core.ReleaseInfo{Episodes: []int{7}}, false},
		{"by its date", core.ReleaseInfo{AirDate: "2020-01-01"}, false},
	} {
		if got := hasNumber(tc.info, &core.Title{Episode: 2, AbsoluteEpisode: 502}); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
	w := newCopyHousehold(t)
	w.anime = true
	w.keep(1, last)
	for e := 1; e <= last; e++ {
		w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
	}
	w.settles()
	w.brings("x", "one", fmt.Sprintf(seriesIn, 1, 2160), 1)
	w.told()
	if jobs, _ := w.upgrades(); len(jobs) != 1 || jobs[0].TitleKey != core.EpisodeKey(1, 1, 1) {
		t.Errorf("begun %+v", jobs)
	}
	if w.compared > fedPart+1 {
		t.Errorf("compared with %d episodes", w.compared)
	}
}

// A server that led before, and does not know yet that another one does, begins no
// upgrade. Its page of a pack is refused as any other (TestSeasonTwoLeaders).
func TestCopiesOfADeposedLeader(t *testing.T) {
	w := newCopyHousehold(t)
	w.has(core.MovieKey(1), filmIn(1080))
	w.brings("x", "one", filmIn(2160), 1)
	old, new := w.s.AsLeader("a", 1), w.s.AsLeader("b", 2)
	w.exec(`INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'b',0)`)
	c := must(w.s.HeldCopies(t.Context(), []int64{1}))[0]
	picks := []Pick{{Version: 1, Release: "x", Content: fedHash("x")}}
	if made, _, err := old.upgradeTo(t.Context(), c, picks); made.ID != 0 || !errors.Is(err, ErrNotLeader) {
		t.Errorf("the old one made %v, %v", made, err)
	}
	w.wants("by the old leader")
	if made, _, err := new.upgradeTo(t.Context(), c, picks); made.ID == 0 || err != nil {
		t.Errorf("the new one made %v, %v", made, err)
	}
	w.wants("by the new one", "x")
}

// obstacle is something that keeps a title from a better copy, until it ends.
type obstacle struct {
	name       string
	begin, end func(w *copyHousehold, k Keep, copy int)
	all        bool // for every title of its account
	ever       bool // it does not pass by itself
}

func obstacles() []obstacle {
	do := func(q string, args ...any) func(*copyHousehold, Keep, int) {
		return func(w *copyHousehold, _ Keep, _ int) { w.exec(q, args...) }
	}
	of := func(q string) func(*copyHousehold, Keep, int) {
		return func(w *copyHousehold, k Keep, _ int) { w.exec(q, k.ID) }
	}
	route := func(status string) func(*copyHousehold, Keep, int) {
		return func(w *copyHousehold, _ Keep, copy int) {
			w.exec(`UPDATE keep_routes SET status=?,gone_at=0 WHERE item_id=?`, status, fmt.Sprint("item", copy))
		}
	}
	over := of(`UPDATE keep_jobs SET status='done',due_at=NULL,lease_until=0 WHERE keep_id=?`)
	return []obstacle{
		{name: "its account is not believed", begin: do(`INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`), end: do(`DELETE FROM keep_account_freezes`), all: true},
		{name: "gone, and nobody wrote it down yet", begin: route("gone"), end: route("present")},
		{name: "lost", begin: func(w *copyHousehold, _ Keep, copy int) { w.ready.lose(copy) }, end: func(w *copyHousehold, k Keep, copy int) {
			route("present")(w, k, copy)
			w.exec(`UPDATE keep_losses SET ended=?,due=NULL WHERE keep_id=?`, ms(w.clock.db), k.ID)
		}},
		{name: "a job is at work", begin: func(w *copyHousehold, k Keep, _ int) {
			must(w.s.AddJob(w.t.Context(), Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobAdd}))
		}, end: over},
		{name: "an add is open", begin: func(w *copyHousehold, k Keep, _ int) {
			j := must(w.s.AddJob(w.t.Context(), Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobAdd}))
			must(w.s.BeginDispatch(w.t.Context(), dispatchFor(w.ready.at(j), "d", hashA)))
			over(w, k, 0)
		}, end: of(`DELETE FROM keep_dispatches WHERE keep_id=?`)},
		{name: "Keep is off", begin: func(w *copyHousehold, _ Keep, _ int) { w.fails = ErrOff }, end: func(w *copyHousehold, _ Keep, _ int) { w.fails = nil }, all: true},
		{name: "chosen by a person", begin: of(`UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=?`), end: of(`UPDATE keep_bindings SET bound_by='match' WHERE keep_id=?`), ever: true},
		{name: "kept for another episode", begin: of(`UPDATE keep_bindings SET renumbered_at=1,renumbered_revision=revision WHERE keep_id=?`), end: of(`UPDATE keep_bindings SET renumbered_at=0 WHERE keep_id=?`), ever: true},
		{name: "pinned", begin: func(w *copyHousehold, k Keep, _ int) {
			w.exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, int64(k.TitleKey))
		}, end: do(`DELETE FROM resolver_pins`), ever: true},
		// What an import found in a stored NZB is a copy already, and waits for its check.
		{name: "from Usenet, and not checked yet", begin: func(w *copyHousehold, _ Keep, copy int) {
			w.ready.creds[UsenetProvider] = "set"
			w.exec(`UPDATE vault_releases SET kind='usenet' WHERE key=?`, "bt:"+hashOf(copy))
			w.exec(`INSERT INTO vault_members(key,member,season,episode,size,file_sum) SELECT key,0,0,0,1024,crc FROM vault_releases WHERE key=?`, "bt:"+hashOf(copy))
			w.exec(`UPDATE keep_holds SET protocol='usenet',content_key=vault_key WHERE id=(SELECT hold_id FROM keep_routes WHERE item_id=?)`, fmt.Sprint("item", copy))
			w.exec(`UPDATE keep_routes SET provider_id=?,account_fp=?,origin='served',check_state='{"whole":true}',selection='{"paths":["movie"]}',item_id=? WHERE item_id=?`, UsenetProvider, NZBUnasked, NZBItem("movie"), fmt.Sprint("item", copy))
		}, end: do(`UPDATE keep_routes SET account_fp='set',checked_set='set',checked_at=1 WHERE provider_id=?`, UsenetProvider)},
	}
}

// While something that passes keeps a title from a better copy none is made, and the
// feeds' row is kept for it: once that is over it gets its upgrade, in the same term.
// Till then it is asked about once an hour, and holds up no other title.
func TestCopyWaitsForWhatPasses(t *testing.T) {
	for _, o := range obstacles() {
		t.Run(o.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			k := w.has(core.MovieKey(1), filmIn(1080))
			w.has(core.MovieKey(2), filmName(2))
			o.begin(w, k, 1)
			w.brings("x", "one", filmIn(2160), 1)
			w.brings("y", "one", "Film.Number2.2020.2160p.WEB.H264-GRP", 1)
			others := []string{"y"}
			if o.all {
				others = nil
			}
			w.told()
			w.wants("at first", others...)
			if !o.all {
				w.ends(nil)
			}
			if wait := w.told(); !o.ever && (wait <= 0 || wait > refusedAgain) {
				t.Errorf("asked again after %s", wait)
			}
			w.later(refusedAgain / 4) // the other's next look is over by then
			w.work()
			looks := w.compared
			w.later(refusedAgain / 4)
			if w.work(); w.compared != looks {
				t.Errorf("compared %d times more within the hour", w.compared-looks)
			}
			w.later(refusedAgain / 2)
			w.work()
			w.wants("an hour later", others...)
			o.end(w, k, 1)
			for range 3 { // all that wait have their turn
				w.later(refusedAgain)
				if w.work(); len(must(w.s.readIDs(t.Context(), atWorkSQL))) > 0 {
					w.ends(nil)
				}
			}
			want := map[bool][]string{false: append(others, "x"), true: others}[o.ever]
			if o.all {
				want = []string{"x", "y"}
			}
			w.wants("after it", want...)
		})
	}
}

// An upgrade tries three releases. The next one of its title, a day later, is offered
// what the last did not come to, without a new row of a feed.
func TestCopyGoesOnWithTheRest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refused int
	}{{"three of ten", 3}, {"none, its day went by in the queue", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.has(core.MovieKey(1), filmIn(1080))
			for n := range offeredMost {
				w.brings(fmt.Sprint("x", n), "one", fmt.Sprintf("Film.Number1.2020.2160p.WEB.H264-G%d", n), 1)
			}
			w.told()
			_, offers := w.upgrades()
			if len(offers) != 1 || len(strings.Fields(offers[0])) != offeredMost {
				t.Fatalf("offered %q", offers)
			}
			w.ends(func(j *Job) {
				picks, _ := j.Answer()
				for _, p := range picks[:tc.refused] {
					*j = NoteAttempts(*j, []Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: "refused"}}, w.clock.db)
				}
			})
			w.later(time.Hour)
			w.work()
			w.wants("within its day", offers[0])
			w.later(upgradeDay)
			w.work()
			w.wants("a day later", offers[0], strings.Join(strings.Fields(offers[0])[tc.refused:], " "))
		})
	}
}

// What an upgrade was offered in vain is not offered to its title again: never what it
// said no to, a day later what nothing was said of. That is for the next one that
// nobody presses for alone.
func TestCopyIsNotOfferedTheSameAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*Job)
		want []int // how many there were at once, and after a day
	}{
		{"it is not better by its file", nil, []int{1, 1}},
		{"nothing was said of it", func(*Job) {}, []int{1, 2}},
		{"refused by an account", func(j *Job) {
			j.Attempts = append(j.Attempts, Attempt{ReleaseID: "x@one", Content: fedHash("x"), Outcome: "refused"})
		}, []int{1, 1}},
		{"held by an account", func(j *Job) {
			j.Attempts = append(j.Attempts, Attempt{ReleaseID: "x@one", Content: fedHash("x"), Outcome: attemptHeld, Until: ms(testEpoch.Add(30 * time.Hour))})
		}, []int{1, 1}},
		{"cancelled", func(j *Job) { j.Status = JobCancelled }, []int{1, 2}},
	} {
		for _, anew := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a new leader %v", tc.name, anew), func(t *testing.T) {
				w := newCopyHousehold(t)
				w.has(core.MovieKey(1), filmIn(1080))
				w.brings("x", "one", filmIn(2160), 1)
				w.told()
				w.wants("first", "x")
				w.ends(tc.end)
				for i, after := range []time.Duration{time.Hour, upgradeDay} {
					w.later(after)
					w.brings("x", fmt.Sprint("feed", i), filmIn(2160), 1) // listed again
					if anew {
						w.term()
					}
					w.told()
					if jobs, _ := w.upgrades(); len(jobs) != tc.want[i] {
						t.Errorf("%d after %s, want %d", len(jobs), after, tc.want[i])
					}
				}
				// Something else is offered at once, and a person's Search has a job that
				// nothing was said to.
				w.later(hintEvery)
				w.brings("y", "one", "Film.Number1.2020.2160p.WEB.H264-ELSE", 1)
				if jobs, _ := w.upgrades(); !jobs[len(jobs)-1].active() {
					w.told()
				}
				if _, offers := w.upgrades(); len(offers) == 1 || len(tc.want) > 1 && tc.want[1] == 1 && offers[1] != "y" {
					t.Errorf("then offered %q", offers)
				}
				if j := w.ready.upgrade(1); len(j.Attempts) != 0 || j.ResumeRelease != "" {
					t.Errorf("a person's: %+v", j)
				}
			})
		}
	}
}

// Whatever is missing comes first, and the loop has nothing to do at once while hints
// for copies are held back.
func TestMissingBeforeCopies(t *testing.T) {
	w := newCopyHousehold(t)
	w.keep(2, 1)
	w.settles()
	waits := w.waiting(core.MovieKey(3), nil)
	w.has(core.MovieKey(1), filmIn(1080))
	w.brings("x", "one", filmIn(2160), 1)
	w.brings("e2", "one", "Series.Number2.S01E01.1080p.WEB.H264-GRP", 1)
	w.brings("f", "one", filmName(3), 1)
	w.seasons.FeedsRead()
	var order []string
	for range 200 {
		did, _, err := w.seasons.Next(t.Context())
		check(t, err)
		if _, ok := must(w.s.Job(t.Context(), waits.ID)).Fed(); ok && !slices.Contains(order, "film") {
			order = append(order, "film")
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE id=?`, waits.ID) // until then no copy has a turn
		}
		if w.waits(2, 1) == SeasonWaitsLead && !slices.Contains(order, "episode") {
			order = append(order, "episode")
		}
		if jobs, _ := w.upgrades(); len(jobs) > 0 && !slices.Contains(order, "copy") {
			order = append(order, "copy")
		}
		if w.later(time.Second); !did && len(order) == 3 {
			break
		}
	}
	if !slices.Equal(order, []string{"episode", "film", "copy"}) {
		t.Errorf("begun in the order %v", order)
	}
	// It holds nothing back: a full account, or one at work.
	w.brings("z", "one", filmIn(4320), 1)
	if wait := w.told(); wait < time.Second {
		t.Errorf("asked again after %s with one at work", wait)
	}
	w.ends(nil)
	w.exec(`INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, ms(w.clock.db.Add(time.Hour)))
	if wait := w.told(); wait < time.Second {
		t.Errorf("asked again after %s with a full account", wait)
	}
	w.wants("no room", "x")
}

// While anything that misses its copy waits for its turn no copy is bettered, whether
// that has a hint, an add under way or a place in the line for a lead. Then it is, in
// the same term.
func TestCopyAfterAllThatMisses(t *testing.T) {
	for _, tc := range []struct {
		name       string
		begin, end func(w *copyHousehold)
	}{
		{"nothing waits", func(*copyHousehold) {}, func(*copyHousehold) {}},
		{"the add of a film is being tried", func(w *copyHousehold) {
			w.waiting(core.MovieKey(3), nil)
			w.brings("f", "one", filmName(3), 1)
		}, func(w *copyHousehold) {
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE title_key=?`, int64(core.MovieKey(3)))
		}},
		{"a season is in line, and all leads are taken", func(w *copyHousehold) {
			w.exec(`UPDATE keep_seasons SET look_at=NULL,waits=? WHERE show_key=?`, SeasonWaitsLead, int64(core.ShowKey(2)))
			lead := w.waiting(core.EpisodeKey(3, 1, 1), nil)
			w.exec(`UPDATE keep_jobs SET kind='season',due_at=NULL WHERE id=?`, lead.ID)
			for n := range seasonLeads {
				w.exec(`INSERT INTO keep_seasons(show_key,season,leads,look_at) VALUES(?,1,?,?)`, int64(core.ShowKey(int64(100+n))), fmt.Sprintf(`[{"job":%d}]`, lead.ID), ms(w.clock.db.Add(300*time.Hour)))
			}
		}, func(w *copyHousehold) {
			w.exec(`UPDATE keep_seasons SET waits='' WHERE show_key=?`, int64(core.ShowKey(2)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.keep(2, 1)
			w.settles()
			w.has(core.MovieKey(1), filmIn(1080))
			tc.begin(w)
			w.brings("x", "one", filmIn(2160), 1)
			w.seasons.FeedsRead()
			next := func() {
				t.Helper()
				for range 50 {
					did, _, err := w.seasons.Next(t.Context())
					check(t, err)
					if !did {
						return
					}
				}
				t.Fatal("no end")
			}
			if next(); tc.name == "nothing waits" {
				w.wants("at once", "x")
				return
			}
			w.wants("meanwhile")
			tc.end(w)
			w.later(time.Minute)
			next()
			w.wants("then", "x")
		})
	}
}

// Whether a torrent is better is judged by all that the feeds call it, also by a name
// that cannot be offered to the title: of another episode, or one the title's own rule
// for feeds leaves out.
func TestCopyIsJudgedByAllNames(t *testing.T) {
	for _, tc := range []struct{ name, other, want string }{
		{"as good by the name of another episode", "Series.Number1.S01E01.1080p.WEB.H264-GRP", ""},
		{"better by that as well", "Series.Number1.S01E01.2160p.WEB.H264-GRP", "x"},
		{"it says less", "Series.Number1.S01E01.WEB.H264-GRP", "x"},
		{"as good by a name that the rule leaves out", "Series.Number1.HDCAM.1080p.H264-GRP", ""},
		{"another cut by a name that says no more", "Series.Number1.S01E01.EXTENDED", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.has(core.EpisodeKey(1, 1, 2), fmt.Sprintf(seriesIn, 2, 1080))
			w.feeds().When = func(context.Context, *core.Title) (time.Time, func(core.Release) bool, error) {
				return time.Time{}, func(r core.Release) bool { return !strings.Contains(r.Name, "HDCAM") }, nil
			}
			w.brings("x", "one", fourK, 1)
			w.brings("x", "two", tc.other, 1)
			w.told()
			if tc.want == "" {
				w.wants("offered")
			} else {
				w.wants("offered", tc.want)
			}
		})
	}
}

// A name that says nothing at all of the torrent does not keep a better Extended from an
// Extended copy, and one that says another cut does.
func TestExtendedCopyIsJudgedByAllNames(t *testing.T) {
	for other, want := range map[string][]string{"Series.Number1.S01E01": {"x"}, "Series.Number1.S01E01.THEATRICAL": nil} {
		w := newCopyHousehold(t)
		w.has(core.EpisodeKey(1, 1, 2), "Series.Number1.S01E02.EXTENDED.1080p.WEB.H264-GRP")
		w.brings("x", "one", "Series.Number1.S01E02.EXTENDED.2160p.WEB.H264-GRP", 1)
		w.brings("x", "two", other, 1)
		w.told()
		w.wants("with "+other, want...)
	}
}

// What is kept with its copy is read for new rows alone. If that fails it is tried
// again by itself, and the hint of a film without a copy is not held up by it.
func TestCopiesAreReadForNewRows(t *testing.T) {
	w := newCopyHousehold(t)
	w.has(core.MovieKey(1), filmIn(1080))
	waits := w.waiting(core.MovieKey(3), nil)
	w.told()
	reads := func() int64 {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		w.seasons.FeedsRead()
		_, _, err := w.seasons.Next(ctx)
		check(t, err)
		return int64(stats.Queries())
	}
	quiet := reads()
	if names := w.reads.titles; reads() != quiet || w.reads.titles != names {
		t.Error("read again without a row")
	}
	titles := w.feeds().Titles
	broken := errors.New("broken")
	w.feeds().Titles = func(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
		if slices.Contains(keys, core.MovieKey(1)) {
			return nil, broken
		}
		return titles(ctx, keys)
	}
	w.brings("f", "one", filmName(3), 1)
	w.brings("x", "one", filmIn(2160), 1)
	w.seasons.FeedsRead()
	told, wait := 0, time.Duration(0)
	for did := true; did; {
		var err error
		if did, wait, err = w.seasons.Next(t.Context()); errors.Is(err, broken) {
			told++
		} else {
			check(t, err)
		}
	}
	if _, fed := must(w.s.Job(t.Context(), waits.ID)).Fed(); !fed || told != 1 || wait <= 0 || wait > seasonRetry {
		t.Errorf("the film without a copy was offered something: %v; told %d times, again after %s", fed, told, wait)
	}
	w.wants("meanwhile")
	w.feeds().Titles = titles
	w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE id=?`, waits.ID)
	w.later(seasonRetry)
	w.work()
	w.wants("then", "x")
}

// A title that cannot be judged is passed over alone. While Keep is off nobody can be,
// and that passes.
func TestCopiesJudgedApart(t *testing.T) {
	for _, tc := range []struct {
		err  error
		told int
	}{
		{errors.New("no such profile"), 1},
		{ErrOff, 0},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			w := newCopyHousehold(t)
			w.has(core.EpisodeKey(1, 1, 1), fmt.Sprintf(seriesIn, 1, 1080))
			w.has(core.EpisodeKey(1, 1, 2), fmt.Sprintf(seriesIn, 2, 1080))
			better, fails := w.seasons.Better, true
			w.seasons.Better = func(of *core.Title, profile string, held, c core.KeepCopy) (core.KeepComparison, error) {
				if fails && of.Episode == 2 {
					return core.KeepComparison{}, tc.err
				}
				return better(of, profile, held, c)
			}
			w.brings("p", "one", fourK, 1)
			w.seasons.FeedsRead()
			told := 0
			work := func() {
				t.Helper()
				for range 50 {
					did, _, err := w.seasons.Next(t.Context())
					if err != nil && !errors.Is(err, tc.err) {
						t.Fatal(err)
					}
					if err != nil {
						told++
					}
					if !did {
						return
					}
				}
				t.Fatal("no end")
			}
			if work(); told != tc.told {
				t.Errorf("told %d times, want %d", told, tc.told)
			}
			w.wants("the other", "p")
			w.ends(nil)
			fails = false
			w.later(refusedAgain)
			work()
			w.wants("afterwards", "p", "p")
		})
	}
}

// Settings that nothing can be judged by are told of once for new rows, and hold up
// nobody.
func TestCopiesThatCannotBeCompared(t *testing.T) {
	w := newCopyHousehold(t)
	w.has(core.MovieKey(1), filmIn(1080))
	w.brings("x", "one", filmIn(2160), 1)
	w.fails = fmt.Errorf("no such profile")
	w.seasons.FeedsRead()
	told := 0
	for range 20 {
		did, _, err := w.seasons.Next(t.Context())
		if err != nil {
			told++
		}
		if !did {
			break
		}
	}
	if told != 1 {
		t.Errorf("told %d times", told)
	}
	w.fails = nil
	w.later(hintEvery)
	w.brings("y", "one", "Film.Number1.2020.2160p.WEB.H264-TWO", 1)
	w.told()
	w.wants("afterwards", "x y")
}

// many keeps the films from first on, n of them, each with a copy, a job of before and
// one row of another title's.
func (w *copyHousehold) many(first, n int) {
	w.t.Helper()
	exec := func(q string) {
		w.exec(`WITH RECURSIVE n(n) AS (SELECT ` + fmt.Sprint(first) + ` UNION ALL SELECT n+1 FROM n WHERE n<` + fmt.Sprint(first+n-1) + `) ` + q)
	}
	key := fmt.Sprint(int64(core.MovieKey(0))) + `+n`
	exec(`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) SELECT n,` + key + `,'HD',0,0 FROM n`)
	exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT n,'owner','',0 FROM n`)
	exec(`INSERT INTO keep_holds(id,protocol,content_key,name,created_at) SELECT n,'torrent','c'||n,'Film.Number'||n||'.2020.1080p.WEB.H264-GRP',0 FROM n`)
	exec(`INSERT INTO keep_bindings(keep_id,title_key,hold_id,bound_by,file_path,ever_held) SELECT n,` + key + `,n,'match','f',1 FROM n`)
	exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at) SELECT n,` + key + `,1,1,'add','done',` + fmt.Sprint(ms(testEpoch)-1000*3600*24*30) + `,0 FROM n`)
	for _, table := range []string{"keep_titles", "keep_reasons", "keep_holds", "keep_bindings", "keep_jobs"} {
		w.exec(`ANALYZE ` + table)
	}
}

// With thousands of kept titles a page of a hundred rows costs what its own titles do.
// All titles are read once for a batch of rows, and never for a row.
func TestCopiesOfALargeHousehold(t *testing.T) {
	cost := func(titles, height int) (queries, compared int) {
		w := newCopyHousehold(t)
		w.many(1, titles)
		for n := range int64(100) {
			w.brings(fmt.Sprint("x", n), "one", fmt.Sprintf("Film.Number%d.2020.%dp.WEB.H264-GRP", 10*n+1, height), 1)
		}
		w.seasons.FeedsRead()
		ctx, stats := store.WithQueryStats(t.Context())
		for did := true; did; {
			var err error
			did, _, err = w.seasons.Next(ctx)
			check(t, err)
		}
		if len(w.searches) != 0 {
			t.Errorf("searched %v", w.searches)
		}
		start := time.Now()
		roots := must(w.s.copyRoots(store.WithBackgroundDB(t.Context())))
		t.Logf("%d films and shows of %d titles are read in %s", len(roots), titles, time.Since(start))
		// The next batch of rows reads nothing again that is known.
		names := w.reads.titles
		w.later(time.Minute)
		w.brings("other", "one", "Film.Number999999.2020.2160p.WEB.H264-GRP", 1)
		again, more := store.WithQueryStats(t.Context())
		w.seasons.FeedsRead()
		_, _, err := w.seasons.Next(again)
		check(t, err)
		if w.reads.titles != names || more.Queries() > 40 {
			t.Errorf("a row of no title that is kept: %d names, %d statements", w.reads.titles-names, more.Queries())
		}
		return int(stats.Queries()), w.compared
	}
	for _, height := range []int{720, 1080} { // of nothing that is better: all rows are looked at
		few, less := cost(5000, height)
		many, more := cost(10000, height)
		t.Logf("%dp: %d and %d statements, %d and %d comparisons", height, few, many, less, more)
		if few != many || less != 100 || more != 100 || many > 40*100 {
			t.Errorf("%dp: %d statements for 5,000 titles, %d for 10,000; %d and %d comparisons", height, few, many, less, more)
		}
	}
}

// Every read is by an index, with 10,000 titles, but for the one of all for their names.
func TestCopyPlans(t *testing.T) {
	w := newCopyHousehold(t)
	const films = 10000
	w.many(1, films)
	w.exec(`WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<` + fmt.Sprint(films) + `) INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,rank,outcome,wait_until,due_at,created_at,updated_at)
 SELECT n,` + fmt.Sprint(int64(core.MovieKey(0))) + `+n,1,1,'add','waiting',1,'no-release',` + fmt.Sprint(ms(testEpoch)) + `+n*1000,` + fmt.Sprint(ms(testEpoch)) + `+n*1000,0,0 FROM n WHERE n%2=0`)
	// A show each has the next twenty of the first half.
	w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT id,'monitor',CAST(`+fmt.Sprint(films)+`+id/20 AS TEXT),0 FROM keep_titles WHERE id<=?`, films/2)
	for _, table := range []string{"jobs", "holds", "bindings", "titles", "reasons"} {
		w.exec(`ANALYZE keep_` + table)
	}
	var twenty []any
	for n := range 20 {
		twenty = append(twenty, 7*20+n)
	}
	last := core.EpisodeKey(8, 0, 0)
	goByIndexes(t, w.db, []planRow{
		{"the keeps of a film", "keep_titles_title_key|sqlite_autoindex_keep_titles", ofFilmSQL, []any{int64(core.MovieKey(77))}},
		{"the keeps of a show", "keep_reasons_show", ofShowIn, []any{fmt.Sprint(films + 7), int64(core.EpisodeKey(7, 0, 0)), int64(last)}},
		{"the copies of a show, in all versions", "keep_reasons_show", showRowsSQL, []any{fmt.Sprint(films + 7)}},
		{"the copy of one", "keep_titles_pkey|INTEGER PRIMARY KEY", heldCopySQL + `(?)`, []any{77}},
		{"the copies of twenty", "keep_titles_pkey|INTEGER PRIMARY KEY", heldCopySQL + `(` + marks(len(twenty)) + `)`, twenty},
		{"the kept shows", "keep_titles_title_key|sqlite_autoindex_keep_titles", copyShowsSQL, copyShowsArgs},
		{"the jobs of a title", "keep_jobs_latest", `SELECT ` + jobColumns + ` FROM keep_jobs WHERE keep_id=? AND title_key=? ORDER BY id DESC` + limit(jobsBack), []any{77, int64(core.MovieKey(77))}},
		{"whether one is looked for", "keep_jobs_active", looksForBetterSQL, []any{77, int64(core.MovieKey(77)), string(JobUpgrade)}},
		{"those at work", "keep_jobs_active", atWorkSQL, nil},
		{"those due", "keep_jobs_rank", dueUpgradesSQL, []any{ms(testEpoch) + 5000}},
		{"the newest holds", "keep_holds_pkey|INTEGER PRIMARY KEY", packNewestSQL + limit(packPage), nil},
		{"the newest torrents", "keep_holds_pkey|INTEGER PRIMARY KEY", packHoldsSQL + `>? ORDER BY id` + limit(packPage), []any{films - 5}},
		{"those before", "keep_holds_pkey|INTEGER PRIMARY KEY", packHoldsSQL + `<? ORDER BY id DESC` + limit(packPage), []any{films - 5}},
		{"the shows of a page", "keep_bindings_hold", packShowsSQL + ` (?,?)`, []any{5, 7}},
		{"whose the torrents are", "keep_bindings_hold", othersHaveSQL(2), []any{hashA, hashB, hashA, hashB}},
	})
}

// goByIndexes has every statement go by its index and read no table as a whole.
func goByIndexes(t *testing.T, db *sql.DB, rows []planRow) {
	t.Helper()
	pg, whole := store.DialectOf(db) == store.Postgres, regexp.MustCompile(`(?m)^SCAN (v?[kbjhrtuf]|keep_\w+)\b.*|^.*Seq Scan on keep_(titles|bindings|jobs|holds|reasons)\b.*`)
	for _, q := range rows {
		plans := []string{explain(t, db, q.query, q.args)}
		if pg && q.args != nil {
			plans = append(plans, genericPlan(t, db, q.query))
		}
		for _, plan := range plans {
			bad := whole.FindString(plan)
			if bad == "" && !slices.ContainsFunc(strings.Split(q.index, "|"), func(index string) bool { return strings.Contains(plan, index) }) {
				bad = "without " + q.index
			}
			if bad != "" {
				t.Errorf("%s: %s, in\n%s", q.name, bad, plan)
			}
		}
	}
}

// A copy whose file is of a lower resolution than its release goes with that to whoever says where
// it is with its target.
func TestTargetIsAskedWithTheFile(t *testing.T) {
	w := newCopyHousehold(t)
	k := w.has(core.MovieKey(1), filmIn(1080))
	var asked []core.KeepCopy
	svc := Service{Store: w.s, StoredTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) { return &core.Title{Key: key}, nil },
		Target: func(_ *core.Title, _ string, held core.KeepCopy) (core.KeepTarget, error) {
			asked = append(asked, held)
			return core.KeepTarget{State: core.KeepTargetReached}, nil
		}}
	held := must(w.s.BoundCopy(t.Context(), k.ID, k.TitleKey)).Copy()
	row := must(w.s.Page(t.Context(), 0, 10, Evidence{})).Keeps[0].Rows[0]
	if _, ok := svc.UpgradeTarget(t.Context(), k, row); !ok || held.File == "" {
		t.Fatalf("nobody can say it of %+v", held)
	}
	if why := svc.passesCopy(t.Context(), HeldCopy{Vacancy: Vacancy{KeepID: k.ID, TitleKey: k.TitleKey}, Copy: held}); why != PassedTarget {
		t.Errorf("it passes it over for %q", why)
	}
	if !slices.Equal(asked, []core.KeepCopy{held, held}) {
		t.Errorf("asked about %+v, want %+v", asked, held)
	}
}

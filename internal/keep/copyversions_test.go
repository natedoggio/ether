package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The heights that the profiles of the tests want no more than.
var heights = map[string]int{"SD": 720, "HD": 1080, "4K": 2160}

// inVersions gives a title that is kept these versions, and those of them copies whose
// heights has names, by the version. No search of its own is at work then.
func (w *copyHousehold) inVersions(key core.RatingKey, versions []Version, has map[string]string) {
	w.t.Helper()
	keptIn(w.t, w.s, key, versions)
	for _, version := range []string{AutoSlot, "small", "uhd"} {
		if name := has[version]; name != "" {
			w.holds(versionRow(w.t, w.s, key, version), name)
		}
	}
	w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
}

// offeredTo is what the upgrades that nobody pressed for were offered, as "2/uhd: x y", with
// the number of the episode (1 of a film), in the order in which they were begun.
func (w *copyHousehold) offeredTo() (out []string) {
	w.t.Helper()
	jobs, offers := w.upgrades()
	for i, j := range jobs {
		out = append(out, w.copyOf(j.KeepID)+": "+offers[i])
	}
	return out
}

func (w *copyHousehold) copyOf(keep int64) string {
	k := must(w.s.Get(w.t.Context(), keep))
	return fmt.Sprintf("%d/%s", max(k.TitleKey.Episode(), 1), k.Slot)
}

// What a feed brings is offered to the versions of a title for which it is better, each by its
// own copy and profile, whether the first version is one of them or not.
func TestCopiesOfVersionsFromTheFeeds(t *testing.T) {
	film, all := core.MovieKey(1), map[string]string{AutoSlot: filmIn(720), "uhd": filmIn(1080), "small": filmIn(480)}
	row := func(version string) string {
		return `(SELECT id FROM keep_titles WHERE slot='` + version + `')`
	}
	for _, tc := range []struct {
		name     string
		versions []Version
		has      map[string]string
		brings   int
		sql      string
		want     string // to whom, one after the other
	}{
		{"for one of them", threeOf, all, 2160, ``, "uhd"},
		{"for the first and another", threeOf, all, 1080, ``, "auto"}, // uhd has that
		{"for two", threeOf, map[string]string{AutoSlot: filmIn(720), "uhd": filmIn(720)}, 1080, ``, "auto uhd"},
		{"for none", threeOf, all, 480, ``, ""},
		{"the first misses its copy", threeOf, map[string]string{"uhd": filmIn(1080)}, 2160, ``, "uhd"},
		{"kept in a further one alone", notFirst, map[string]string{"uhd": filmIn(1080)}, 2160, ``, "uhd"},
		{"in a further one alone, for its first", notFirst, map[string]string{"uhd": filmIn(2160)}, 1080, ``, ""},
		{"a list wants it", notFirst, map[string]string{"uhd": filmIn(1080)}, 2160, `UPDATE keep_reasons SET reason='list',source='1'`, "uhd"},
		{"its list wants it no more", notFirst, map[string]string{"uhd": filmIn(1080)}, 2160, `UPDATE keep_reasons SET reason='left',source='1'`, ""},
		{"a person chose the copy of one", threeOf, map[string]string{AutoSlot: filmIn(720), "uhd": filmIn(720)}, 1080, `UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=` + row(AutoSlot), "uhd"},
		{"one let it go before", threeOf, map[string]string{AutoSlot: filmIn(720), "uhd": filmIn(720)}, 1080,
			`INSERT INTO keep_replaced(keep_id,protocol,content_key,name,why,at) SELECT id,'torrent','` + fedHash("x") + `','before','quality',0 FROM keep_titles WHERE slot='auto'`, "uhd"},
		{"it is another version's copy", threeOf, all, 2160, `UPDATE keep_holds SET content_key='` + fedHash("x") + `' WHERE id=(SELECT hold_id FROM keep_bindings WHERE keep_id=` + row("small") + `)`, "uhd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.most = heights
			must(w.s.Add(t.Context(), Keep{TitleKey: film, Profile: "HD"}, owner))
			w.inVersions(film, tc.versions, tc.has)
			if tc.sql != "" {
				w.exec(tc.sql)
			}
			w.work()
			w.brings("x", "one", filmIn(tc.brings), 1)
			for range 4 { // one after the other
				w.told()
				w.ends(nil)
				w.later(refusedAgain)
			}
			var want []string
			for _, version := range strings.Fields(tc.want) {
				want = append(want, "1/"+version+": x")
			}
			if got := w.offeredTo(); !slices.Equal(got, want) || len(w.searches) != 0 || len(w.sent) != 0 {
				t.Errorf("offered %q, want %q; searched %v, sent %v", got, want, w.searches, w.sent)
			}
			for _, j := range must(w.s.readIDs(t.Context(), `SELECT id FROM keep_jobs WHERE kind='upgrade'`)) {
				if ok := must(w.s.permitted(t.Context(), must(w.s.Job(t.Context(), j)))); !ok {
					t.Errorf("job %d is not permitted", j)
				}
			}
		})
	}
}

// versionsOfShow keeps a show in two versions, whose episodes have the copies that has names.
func (w *copyHousehold) versionsOfShow(episodes int, has func(e int, version string) string) Keep {
	w.t.Helper()
	show := w.keep(1, episodes)
	keptIn(w.t, w.s, show.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	w.pass(show)
	for e := 1; e <= episodes; e++ {
		for _, version := range []string{AutoSlot, "uhd"} {
			if name := has(e, version); name != "" {
				w.holds(versionRow(w.t, w.s, core.EpisodeKey(1, 1, e), version), name)
			}
		}
	}
	w.settles()
	return show
}

// The versions of a show's episodes take what is better while the show gets its episodes by
// itself and from the feeds, and those of one that a person keeps too take it whatever it says.
func TestCopiesOfAShowInVersions(t *testing.T) {
	no := false
	for _, tc := range []struct {
		name string
		edit ShowEdit
		own  bool
		want string
	}{
		{"by itself, and from the feeds", ShowEdit{}, false, "2/uhd: x"},
		{"by itself, not from the feeds", ShowEdit{Feeds: &no}, false, ""},
		{"not by itself", ShowEdit{Auto: &no}, false, ""},
		{"not by itself, but a person keeps the episode", ShowEdit{Auto: &no}, true, "2/uhd: x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.most = heights
			show := w.versionsOfShow(2, func(e int, _ string) string { return fmt.Sprintf(seriesIn, e, 1080) })
			if tc.edit != (ShowEdit{}) {
				w.edit(show, tc.edit)
			}
			if tc.own {
				must(w.s.Add(t.Context(), Keep{TitleKey: core.EpisodeKey(1, 1, 2), Profile: "HD"}, owner))
			}
			w.brings("x", "one", fmt.Sprintf(seriesIn, 2, 2160), 1)
			w.told()
			if got := strings.Join(w.offeredTo(), ", "); got != tc.want {
				t.Errorf("offered %q, want %q", got, tc.want)
			}
		})
	}
}

// A page of what the feeds are asked about is of so many titles, each with all its versions.
// The catalogue is asked for each of these once, and so is the file list of a pack.
func TestVersionsInPartsOfTitles(t *testing.T) {
	const episodes = fedPart + 1
	w := newCopyHousehold(t)
	w.versionsOfShow(episodes, func(e int, _ string) string { return fmt.Sprintf(seriesIn, e, 720) })
	titles, listed := map[core.RatingKey]int{}, map[core.RatingKey]int{}
	feeds := w.feeds()
	title, files := feeds.Title, feeds.PackEpisodes
	feeds.Title = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		titles[key]++
		return title(ctx, key)
	}
	w.gaps = func(string, *core.Title) bool { return true } // nobody gets it, so all are asked about
	feeds.PackEpisodes = func(ctx context.Context, rows []core.Release, of []*core.Title) ([]bool, bool, error) {
		for _, t := range of {
			listed[t.Key]++
		}
		return files(ctx, rows, of)
	}
	w.parts = nil
	w.brings("p", "one", "Series.Number1.S01.1080p.WEB.H264-GRP", 1)
	w.told()
	if !slices.Equal(w.parts, []int{2 * fedPart, 2}) {
		t.Errorf("judged in parts of %v", w.parts)
	}
	for _, asked := range []map[core.RatingKey]int{titles, listed} {
		for key, n := range asked {
			if n != 1 {
				t.Errorf("episode %d was asked about %d times", key.Episode(), n)
			}
		}
		if len(asked) != episodes {
			t.Errorf("%d episodes were asked about", len(asked))
		}
	}
	if got := w.offeredTo(); len(got) != 0 {
		t.Errorf("offered %q", got)
	}
}

// A pack that one version of an episode was bound to is compared with the copies of the others
// in all versions, those of the same episode too. A page of them can end between two versions
// of one episode, and none is left out or asked about twice.
func TestPacksForAllVersions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		episodes int
		without  string // a copy that is not there
		to       string // the version that gets the pack, for the second episode
		pages    int
	}{
		{"by the first", 3, "", AutoSlot, 1},
		{"by a further one", 3, "", "uhd", 1},
		{"one misses its copy", 3, "3/uhd", AutoSlot, 1},
		{"over the end of a page", BindMost/2 + 2, "", "uhd", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			var want []string
			w.versionsOfShow(tc.episodes, func(e int, version string) string {
				if which := fmt.Sprintf("%d/%s", e, version); which == tc.without {
					return ""
				} else if e != 2 || version != tc.to {
					want = append(want, which)
				}
				return fmt.Sprintf(seriesIn, e, 1080)
			})
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			var pages [][]string
			w.binds = func(_ context.Context, _ int64, _ string, keeps []int64) (map[int64]Filled, error) {
				var page []string
				for _, id := range keeps {
					page = append(page, w.copyOf(id))
				}
				pages = append(pages, page)
				return map[int64]Filled{}, nil
			}
			w.term()
			w.work()
			w.later(packsFrom)
			w.holds(versionRow(t, w.s, core.EpisodeKey(1, 1, 2), tc.to), fourK)
			w.later(packSettles)
			w.term()
			w.work()
			if got := slices.Concat(pages...); !slices.Equal(got, want) || len(pages) != tc.pages {
				t.Errorf("asked for %q, want %q in %d pages", pages, want, tc.pages)
			}
			if tc.pages > 1 && len(pages) > 1 && strings.Split(pages[0][BindMost-1], "/")[0] != strings.Split(pages[1][0], "/")[0] {
				t.Errorf("the page ends between episodes: %q", pages)
			}
		})
	}
}

// Whoever begins the upgrade of one version locks the title before it, as all do who change
// several of its rows, and nothing of the others.
func TestUpgradeOfAVersionLocksInOrder(t *testing.T) {
	w := newCopyHousehold(t)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("row lock probe")
	}
	film := core.MovieKey(1)
	must(w.s.Add(t.Context(), Keep{TitleKey: film, Profile: "HD"}, owner))
	w.inVersions(film, threeOf, map[string]string{AutoSlot: filmIn(720), "uhd": filmIn(1080), "small": filmIn(480)})
	picks := []Pick{{Version: 1, Source: "one", Release: "x", Content: hashA}}
	for version, titles := range map[string]int{AutoSlot: 1, "uhd": 2} {
		held := must(w.s.HeldCopies(t.Context(), []int64{versionRow(t, w.s, film, version).ID}))[0]
		tables := locksInOrder(t, w.db, func(ctx context.Context, tx *sql.Tx) error {
			_, no, err := w.s.WithTx(tx).upgradeTo(ctx, held, picks)
			if err == nil && no != "" {
				err = errors.New("refused: " + string(no))
			}
			return err
		})
		if tables["keep_titles"] != titles || tables["keep_bindings"] != 1 {
			t.Errorf("%s: it takes %v", version, tables)
		}
	}
}

// What a version was offered is not begun any more once the version, its copy, its profile or
// whoever keeps the title is another.
func TestUpgradeOfAChangedVersion(t *testing.T) {
	film := core.MovieKey(1)
	for _, tc := range []struct {
		name string
		do   func(w *copyHousehold)
		want Refusal
	}{
		{"as it was", func(*copyHousehold) {}, ""},
		{"it is gone", func(w *copyHousehold) { keptIn(w.t, w.s, film, onlyFirst) }, RefusedEver},
		{"another one is gone", func(w *copyHousehold) { keptIn(w.t, w.s, film, []Version{{"uhd", "4K"}, {"small", "SD"}}) }, ""},
		{"another profile", func(w *copyHousehold) {
			keptIn(w.t, w.s, film, []Version{{AutoSlot, "HD"}, {"uhd", "SD"}, {"small", "SD"}})
		}, RefusedNow},
		{"another copy", func(w *copyHousehold) { w.holds(versionRow(w.t, w.s, film, "uhd"), filmIn(2160)) }, RefusedNow},
		{"nobody keeps the title", func(w *copyHousehold) {
			must(w.s.RemoveReason(w.t.Context(), versionRow(w.t, w.s, film, AutoSlot).ID, owner))
		}, RefusedEver},
		{"a list wants the title no more", func(w *copyHousehold) { w.exec(`UPDATE keep_reasons SET reason='left',source='1'`) }, RefusedNow},
		{"a person looks for a better one", func(w *copyHousehold) {
			must(w.ready.upgrades().OfVersion("uhd").Act(w.t.Context(), keeper, film, ActionSearch))
		}, RefusedNow},
		{"a person does for another version", func(w *copyHousehold) {
			must(w.ready.upgrades().OfVersion("small").Act(w.t.Context(), keeper, film, ActionSearch))
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			must(w.s.Add(t.Context(), Keep{TitleKey: film, Profile: "HD"}, owner))
			w.inVersions(film, threeOf, map[string]string{AutoSlot: filmIn(720), "uhd": filmIn(1080), "small": filmIn(480)})
			held := must(w.s.HeldCopies(t.Context(), []int64{versionRow(t, w.s, film, "uhd").ID}))[0]
			tc.do(w)
			j, no, err := w.s.upgradeTo(t.Context(), held, []Pick{{Version: 1, Source: "one", Release: "x", Content: hashA}})
			if err != nil || no != tc.want || (j.ID != 0) != (no == "") || j.ID != 0 && j.KeepID != held.KeepID {
				t.Errorf("made %+v, refused %q, %v; want %q", j, no, err, tc.want)
			}
		})
	}
}

// opens has job j make an add of the release, and closes ends that without a word.
func (w *fedHousehold) opens(j Job, what string) {
	w.t.Helper()
	j = must(w.s.Job(w.t.Context(), j.ID))
	j.Outcome, j.Status, j.WaitUntil = JobDownloading, JobParked, w.clock.db.Add(100*time.Hour)
	j = must(w.s.UpdateJob(w.t.Context(), j))
	must(w.db.ExecContext(w.t.Context(), `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 VALUES(?,'p','k','a','c',?,'keep',?,?,?,'','','','sent',0,0,0)`, fmt.Sprint("d", j.ID), fedHash(what), j.ID, j.KeepID, int64(j.TitleKey)))
}

func (w *fedHousehold) closes(j Job) {
	w.t.Helper()
	must(w.db.ExecContext(w.t.Context(), `DELETE FROM keep_dispatches WHERE job_id=?`, j.ID))
}

// only has the profile of the further version take no release but these.
func only(names ...string) func(string, string) bool {
	return func(profile, what string) bool { return profile == "4K" && !slices.Contains(names, what) }
}

// follows has job j wait for the add that another version has.
func (w *fedHousehold) follows(j Job) {
	w.t.Helper()
	j = must(w.s.Job(w.t.Context(), j.ID))
	j.Outcome, j.Status, j.WaitUntil, j.OthersUntil = JobDownloading, JobParked, w.clock.db.Add(100*time.Hour), w.clock.db.Add(OthersWait)
	if j = must(w.s.UpdateJob(w.t.Context(), j)); !j.WaitsForVersion(w.clock.db) {
		w.t.Fatalf("it does not wait: %+v", j)
	}
}

// Two versions that miss their copy have their turns one after the other, whatever became of
// the first, and one that follows an add holds up no other title.
func TestVersionsThatMissTakeTurns(t *testing.T) {
	film := core.MovieKey(1)
	for _, tc := range []struct {
		name   string
		leaves func(string, string) bool
		first  func(*fedHousehold, Job)
		term   bool     // another leader comes meanwhile
		then   []string // offered to the other version
	}{
		{name: "the same release", then: []string{"x", "y"}},
		{name: "the same one, under another leader", term: true, then: []string{"x", "y"}},
		{name: "another release", leaves: only("y"), then: []string{"y"}},
		{name: "none for the other", leaves: only()},
		{name: "the first takes nothing", first: (*fedHousehold).comesToNothing, then: []string{"x", "y"}},
		{name: "the first has no answer", first: (*fedHousehold).cannotNow, then: []string{"x", "y"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newFedHousehold(t)
			w.leaves = tc.leaves
			jobs := w.missesIn(film)
			w.work()
			w.brings("x", "one", filmIn(2160), 2)
			w.brings("y", "one", filmIn(1080), 1)
			if w.told(); !slices.Equal(w.offered(jobs[0]), []string{"x", "y"}) || w.offeredNow(jobs[1]) {
				t.Fatalf("the first is offered %v, and the other something: %v", w.offered(jobs[0]), w.offeredNow(jobs[1]))
			}
			if tc.first == nil {
				w.opens(jobs[0], "x")
			} else {
				tc.first(w, must(w.s.Job(t.Context(), jobs[0].ID)))
			}
			if tc.term {
				w.term()
				w.told()
			}
			if w.work(); !slices.Equal(w.offered(jobs[1]), tc.then) {
				t.Fatalf("then the other is offered %v, want %v", w.offered(jobs[1]), tc.then)
			}
			if tc.then != nil {
				w.follows(jobs[1])
			}
			second := w.waiting(core.MovieKey(2), nil)
			w.brings("two", "one", filmName(2), 2)
			if w.told(); !slices.Equal(w.offered(second), []string{"two"}) {
				t.Errorf("another title waits with it: %v", w.offered(second))
			}
		})
	}
}

// missesIn keeps the film in two versions, of which each waits for its next search.
func (w *fedHousehold) missesIn(film core.RatingKey) (jobs []Job) {
	w.t.Helper()
	must(w.s.add(w.t.Context(), Keep{TitleKey: film, Profile: "HD", Versions: twoOf}, owner, "press"))
	must(w.db.ExecContext(w.t.Context(), `UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=?,due_at=?`, ms(w.clock.db.Add(50*time.Hour)), ms(w.clock.db.Add(50*time.Hour))))
	for _, v := range twoOf {
		jobs = append(jobs, activeJobs(w.t, w.s, versionRow(w.t, w.s, film, v.ID))[0])
	}
	return jobs
}

// A version whose account cannot be read comes to nothing without a word each time. It stands
// behind the other one then, and both have to wait for their next turn. What the feeds bring
// meanwhile is for that.
func TestVersionsShareTheirTurns(t *testing.T) {
	w := newFedHousehold(t)
	jobs := w.missesIn(core.MovieKey(1))
	w.work()
	w.brings("x", "one", filmIn(2160), 2)
	w.told()
	var order []int
	for minutes := range 20 {
		for range 3 { // whatever is due now
			w.work()
			for i, j := range jobs {
				if w.offeredNow(j) {
					order = append(order, i)
					w.cannotNow(must(w.s.Job(t.Context(), j.ID)))
				}
			}
		}
		if minutes == 1 && !slices.Equal(order, []int{0, 1}) {
			t.Fatalf("at once they have the turns %v", order)
		}
		w.later(time.Minute)
	}
	if !slices.Equal(order, []int{0, 1, 0, 1}) {
		t.Errorf("in twenty minutes they have the turns %v", order)
	}
	if len(w.seasons.hints.rounds) != 0 {
		t.Errorf("a round goes on: %+v", w.seasons.hints.rounds)
	}
}

// So do two versions for which a feed brings something better. One is offered what another has
// an open add of, and follows that: the next title has its turn then.
func TestBetterVersionsTakeTurns(t *testing.T) {
	film := core.MovieKey(1)
	for _, tc := range []struct {
		name   string
		leaves func(string, string) bool
		sql    string // once the add is open
		term   bool
		then   string // offered to the other version
		hour   string // and in an hour, once the add is over
	}{
		{name: "the same release", then: "x y"},
		{name: "the same one, under another leader", term: true, then: "x y"},
		{name: "one that is a next choice of the first", leaves: only("y"), then: "y"},
		{name: "none for the other", leaves: only()},
		// The add is another title's: nobody follows that, and an hour goes by.
		{name: "another title's", sql: `UPDATE keep_dispatches SET title_key=1`, hour: "x y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.leaves = tc.leaves
			for n := range int64(2) {
				must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(n + 1), Profile: "HD"}, owner))
			}
			w.holds(must(w.s.Find(t.Context(), core.MovieKey(2), ScopeTitle, AutoSlot)), "Film.Number2.2020.720p.WEB.H264-GRP")
			w.inVersions(film, twoOf, map[string]string{AutoSlot: filmIn(720), "uhd": filmIn(720)})
			w.work()
			w.brings("x", "one", filmIn(2160), 2)
			w.brings("y", "one", filmIn(1080), 1)
			w.told()
			is := func(when string, more ...string) {
				t.Helper()
				if got, want := w.offeredTo(), append([]string{"1/auto: x y"}, more...); !slices.Equal(got, want) {
					t.Fatalf("%s: offered %q, want %q", when, got, want)
				}
			}
			is("at first")
			jobs, _ := w.upgrades()
			w.opens(jobs[0], "x")
			if tc.sql != "" {
				w.exec(tc.sql)
			}
			if tc.term {
				w.term()
				w.told()
			}
			w.later(hintEvery) // it can have been looked at a moment ago
			w.work()
			if tc.then == "" {
				is("beside the add")
				w.closes(jobs[0])
				w.exec(`UPDATE keep_jobs SET status='failed',due_at=NULL WHERE id=?`, jobs[0].ID)
				w.later(refusedAgain)
				if w.work(); tc.hour != "" {
					is("in an hour", "1/uhd: "+tc.hour)
				} else {
					is("in an hour")
				}
				return
			}
			is("beside the add", "1/uhd: "+tc.then)
			w.brings("two", "one", "Film.Number2.2020.1080p.WEB.H264-GRP", 1)
			w.told()
			is("while it is at work", "1/uhd: "+tc.then)
			jobs, _ = w.upgrades()
			w.follows(jobs[1])
			w.work()
			if got := w.offeredTo(); len(got) != 3 || !strings.HasSuffix(got[2], ": two") {
				t.Errorf("the next title waits with it: %q", got)
			}
		})
	}
}

// With thousands of titles in two versions what is read for a page of rows, and for a search
// of one title, goes by the indexes.
func TestPlansInTwoVersions(t *testing.T) {
	w := newCopyHousehold(t)
	const films = 3000
	w.many(1, films)
	key := fmt.Sprint(int64(core.MovieKey(0)))
	for _, q := range []string{
		`INSERT INTO keep_titles(id,title_key,profile,slot,version_of,created_at,updated_at) SELECT id+` + fmt.Sprint(films) + `,title_key,'4K','uhd',id,0,0 FROM keep_titles`,
		`INSERT INTO keep_bindings(keep_id,title_key,hold_id,bound_by,file_path,ever_held) SELECT keep_id+` + fmt.Sprint(films) + `,title_key,hold_id,'match','f',1 FROM keep_bindings`,
		`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,wait_until,due_at,created_at,updated_at) SELECT id,title_key,1,1,'add','waiting','no-release',title_key-` + key + `,title_key-` + key + `,0,0 FROM keep_titles`,
		// Shows have most of the reasons of a large household.
		`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT id,'monitor','9',0 FROM keep_titles`,
	} {
		w.exec(q)
	}
	for _, table := range []string{"jobs", "holds", "bindings", "titles", "reasons"} {
		w.exec(`ANALYZE keep_` + table)
	}
	goByIndexes(t, w.db, []planRow{
		{"who else searches", "keep_jobs_active|keep_jobs_latest", searchesSQL, []any{int64(core.MovieKey(77)), 77}},
		{"whose the torrents are", "keep_bindings_hold", othersHaveSQL(2), []any{hashA, hashB, hashA, hashB}},
	})
	// All copies are read, but from their reasons.
	plan := explain(t, w.db, ownCopiesSQL, nil)
	if store.DialectOf(w.db) != store.Postgres && (!strings.Contains(plan, "keep_reasons_listed") || !strings.Contains(plan, "keep_titles_version") || strings.Contains(plan, "SCAN k\n")) {
		t.Errorf("the copies are read by\n%s", plan)
	}
	// PostgreSQL may read the rows as a whole, for it is about all of them: once for the first
	// rows and once for the further ones, and nothing else.
	whole := map[string]int{}
	for _, scan := range regexp.MustCompile(`Seq Scan on (\w+)`).FindAllStringSubmatch(plan, -1) {
		whole[scan[1]]++
	}
	for table, n := range whole {
		if n > 2 || !slices.Contains([]string{"keep_titles", "keep_bindings", "keep_reasons"}, table) {
			t.Errorf("%s is read as a whole %d times in\n%s", table, n, plan)
		}
	}
	if roots := must(w.s.copyRoots(t.Context())); len(roots) != films {
		t.Errorf("%d roots", len(roots))
	}
	t.Logf("own copies:\n%s", plan)
}

// The same listing of two sources is with the versions from both: one that takes nothing from
// the first is offered it from the second. It is one release to each of them.
func TestVersionsHearOfBothSources(t *testing.T) {
	film := core.MovieKey(1)
	w := newCopyHousehold(t)
	must(w.s.Add(t.Context(), Keep{TitleKey: film, Profile: "HD"}, owner))
	w.inVersions(film, twoOf, map[string]string{AutoSlot: filmIn(720), "uhd": filmIn(720)})
	rank := w.feeds().Rank
	w.feeds().Rank = func(ctx context.Context, titles []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) []core.KeepSeasonReview {
		out := rank(ctx, titles, rows, giveWay)
		for i, of := range titles {
			if of.Profile == "4K" {
				out[i].Eligible = slices.DeleteFunc(out[i].Eligible, func(r core.Release) bool { return r.IndexerID == "one" })
			}
		}
		return out
	}
	w.work()
	w.brings("x", "one", filmIn(1080), 1)
	w.brings("x", "two", filmIn(1080), 1)
	w.told()
	w.ends(nil)
	w.later(hintEvery)
	w.work()
	if got := w.offeredTo(); !slices.Equal(got, []string{"1/auto: x", "1/uhd: x"}) {
		t.Fatalf("offered %q", got)
	}
	jobs, _ := w.upgrades()
	for i, source := range []string{"one", "two"} {
		if picks, _ := jobs[i].Answer(); picks[0].Source != source {
			t.Errorf("the offer %d is from %s", i, picks[0].Source)
		}
	}
}

// Two versions with the same profile and sources of their own are each offered what theirs have,
// also if each source has something better for both.
func TestFeedsOfVersionsWithSourcesOfTheirOwn(t *testing.T) {
	film := core.MovieKey(1)
	w := newCopyHousehold(t)
	must(w.s.Add(t.Context(), Keep{TitleKey: film, Profile: "HD"}, owner))
	w.inVersions(film, []Version{{AutoSlot, "HD"}, {"uhd", "HD"}}, map[string]string{AutoSlot: filmIn(720), "uhd": filmIn(720)})
	rank := w.feeds().Rank
	asked := map[core.KeepAsker]bool{}
	w.feeds().Rank = func(ctx context.Context, titles []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) []core.KeepSeasonReview {
		out := rank(ctx, titles, rows, giveWay)
		for i, of := range titles {
			asked[of.KeepAsker] = true
			its := map[string]string{"": "one", "uhd": "two"}[of.Version]
			out[i].Eligible = slices.DeleteFunc(out[i].Eligible, func(r core.Release) bool { return r.IndexerID != its })
		}
		return out
	}
	w.work()
	w.brings("x", "one", filmIn(1080), 1)
	w.brings("y", "two", filmIn(1080), 2)
	w.told()
	w.ends(nil)
	w.later(hintEvery)
	w.work()
	if got := w.offeredTo(); !slices.Equal(got, []string{"1/auto: x", "1/uhd: y"}) {
		t.Errorf("offered %q", got)
	}
	if want := map[core.KeepAsker]bool{{Profile: "HD"}: true, {Version: "uhd", Profile: "HD"}: true}; !maps.Equal(asked, want) {
		t.Errorf("asked for %v, want %v", asked, want)
	}
}

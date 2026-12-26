package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (w *showWorld) story(e core.ListedEpisode) Story {
	return StoryOf(&core.Title{Type: core.TypeEpisode, IDs: e.IDs, Season: e.Season, Episode: e.Episode, EpisodeOrder: w.list.Order})
}

// follow brings what is kept to where its episodes are now, as the daily walk does.
func (w *showWorld) follow() {
	w.t.Helper()
	_, _, _, err := w.follower().Check(w.t.Context(), 0)
	check(w.t, err)
}

func (w *showWorld) follower() Follower {
	return Follower{Store: w.s, Catalogue: Catalogue{
		Stories: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]CatalogueStory, error) {
			out := map[core.RatingKey]CatalogueStory{}
			for _, e := range w.list.Episodes {
				if slices.Contains(keys, e.Key) {
					out[e.Key] = CatalogueStory{Show: w.list.Show, Story: w.story(e)}
				}
			}
			return out, nil
		},
		Show: func(context.Context, core.RatingKey) (Layout, error) {
			w.compared++
			l := Layout{By: w.list.Order.Normalized().Source, Episodes: map[core.RatingKey]Story{}, Whole: map[int]bool{}, Keyed: w.list.Order.Normalized().Source == core.MetadataTMDB, Same: w.same()}
			for _, e := range w.list.Episodes {
				l.Episodes[e.Key] = w.story(e)
			}
			for _, s := range w.list.Seasons {
				l.Whole[s.Season] = s.Whole
			}
			l.All = core.AllThere(w.list.Listed, w.list.Seasons)
			if w.layout != nil {
				w.layout(&l)
			}
			return l, nil
		},
	}}
}

// number puts episodes, by their TMDB ids, at the numbers of a season.
func (w *showWorld) number(season int, ids ...int64) {
	w.t.Helper()
	w.list.Episodes = slices.DeleteFunc(w.list.Episodes, func(e core.ListedEpisode) bool { return e.Season == season })
	for i, id := range ids {
		w.list.Episodes = append(w.list.Episodes, core.ListedEpisode{Key: sxe(season, i+1), Season: season, Episode: i + 1, IDs: core.IDs{TMDB: id}, AirDate: day(1)})
	}
	slices.SortFunc(w.list.Episodes, func(a, b core.ListedEpisode) int { return int(a.Key - b.Key) })
	for i, s := range w.list.Seasons {
		if s.Season == season {
			w.list.Seasons[i].Count = len(ids)
		}
	}
	check(w.t, w.s.LookAt(w.t.Context(), w.show.TitleKey))
}

// tvdb puts the show in the other provider's order. An episode has its key there
// for good, and only its number changes; ids are by those keys. Who an episode is at
// the first provider is proven (same).
func (w *showWorld) tvdb(numbers map[core.RatingKey]int, whole bool) {
	w.t.Helper()
	w.list.Order.Source = core.MetadataTVDB
	w.list.Episodes = nil
	for key, n := range numbers {
		w.list.Episodes = append(w.list.Episodes, core.ListedEpisode{Key: key, Season: 1, Episode: n, IDs: core.IDs{TVDB: 9000 + int64(key.Episode())}, AirDate: day(1)})
	}
	slices.SortFunc(w.list.Episodes, func(a, b core.ListedEpisode) int { return a.Episode - b.Episode })
	w.list.Seasons = []core.ListedSeason{{Season: 1, Count: len(numbers), Whole: whole}}
	check(w.t, w.s.LookAt(w.t.Context(), w.show.TitleKey))
}

// tmdb puts it back in the first one's.
func (w *showWorld) tmdb(first, second []int64) {
	w.t.Helper()
	w.list.Order.Source = core.MetadataTMDB
	w.list.Episodes = nil
	w.list.Seasons = []core.ListedSeason{{Season: 1, Whole: true}, {Season: 2, Whole: true}}
	w.number(1, first...)
	w.number(2, second...)
}

// showTale is an episode of the show and what the household has and said of it.
type showTale struct {
	kept []int64 // the keeps of it
	copy string
	said string
}

// said are the choices as they are written down.
func (w *showWorld) said() map[string]string {
	w.t.Helper()
	said, out := map[string]saying{}, map[string]string{}
	check(w.t, w.s.readChoices(w.t.Context(), said, w.show.ID, ``))
	for who, one := range said {
		out[who] = one.choice
	}
	return out
}

// tales reads them by who the episodes are: the TMDB id, 1000 for season 1 and
// 2000 for season 2 as the show began, and the same for the TVDB id 8000 on.
func (w *showWorld) tales() map[int64]*showTale {
	w.t.Helper()
	out := map[int64]*showTale{}
	of := func(s Story) *showTale {
		id := s.ID
		if s.By == core.MetadataTVDB {
			id -= 8000
		}
		if out[id] == nil {
			out[id] = &showTale{}
		}
		return out[id]
	}
	for who, choice := range w.said() {
		of(parseStory(who, "")).said += choice
	}
	check(w.t, w.s.each(w.t.Context(), `SELECT b.keep_id,b.story,COALESCE(h.content_key,'') FROM keep_bindings b LEFT JOIN keep_holds h ON h.id=b.hold_id ORDER BY b.keep_id`, func(rows *sql.Rows) error {
		var id int64
		var story, content string
		err := rows.Scan(&id, &story, &content)
		t := of(parseStory(story, ""))
		t.kept = append(t.kept, id)
		t.copy += content
		return err
	}))
	return out
}

// However the numbers of a kept show change, and in whatever order the pass and
// the comparison with the catalogue come after each change: no copy goes, no
// choice comes to another episode, and none is kept twice. In the end what the
// household wants is kept again.
func TestShowIsRenumbered(t *testing.T) {
	type change = func(*showWorld)
	seasons := func(first, second []int64) change {
		return func(w *showWorld) { w.number(1, first...); w.number(2, second...) }
	}
	first := func(ids ...int64) change { return func(w *showWorld) { w.number(1, ids...) } }
	second := func(ids ...int64) change { return func(w *showWorld) { w.number(2, ids...) } }
	two := []int64{2001, 2002}
	other := func(numbers ...int) change { return func(w *showWorld) { w.tvdb(numbered(numbers...), true) } }
	back := func(ids ...int64) change { return func(w *showWorld) { w.tmdb(ids, two) } }
	// A switch has the show looked at. Numbers that change before that pass
	// cannot be told from the ones it was kept under.
	seen := func(c change) change { return func(w *showWorld) { c(w); w.pass(20) } }
	for _, tc := range []struct {
		name    string
		tvdb    bool // it was kept in the other provider's order
		changes []change
		want    []int64 // kept in the end
	}{
		// 1001 and 1003 have a copy, 1002 is off, 2001 is on and has a copy.
		{"two kept ones swap", false, []change{first(1003, 1002, 1001, 1004)}, []int64{1001, 1003, 1004, 2001}},
		{"a kept one and the one that is off swap", false, []change{first(1002, 1001, 1003, 1004)}, []int64{1001, 1003, 1004, 2001}},
		{"two seasons swap the one that is off and the one that is on", false, []change{seasons([]int64{1001, 2001, 1003, 1004}, []int64{1002, 2002})}, []int64{1001, 1003, 1004, 2001}},
		{"a new one in front", false, []change{first(7777, 1001, 1002, 1003, 1004)}, []int64{1001, 1003, 1004, 2001, 7777}},
		{"a new one in front, the last dropped", false, []change{first(7777, 1001, 1002, 1003)}, []int64{1001, 1003, 2001, 7777}},
		{"all of them turn", false, []change{first(1002, 1003, 1004, 1001)}, []int64{1001, 1003, 1004, 2001}},

		{"two seasons swap, one after the other", false, []change{first(1001, 2001, 1003, 1004), second(1002, 2002)}, []int64{1001, 1003, 1004, 2001}},
		{"the one that is off goes to season 2, which is loaded later", false, []change{first(1001, 1003, 1004), second(1002, 2001, 2002)}, []int64{1001, 1003, 1004, 2001}},
		{"the one that is on goes to season 1, which is loaded later", false, []change{second(2002), first(1001, 1002, 1003, 1004, 2001)}, []int64{1001, 1003, 1004, 2001}},
		{"the one that is off is away for a while, its number taken", false, []change{first(1001, 1003, 1004), first(1001, 1002, 1003, 1004)}, []int64{1001, 1003, 1004, 2001}},
		{"one with a copy is away for a while, its number taken", false, []change{first(1002, 1003, 1004), first(1001, 1002, 1003, 1004)}, []int64{1001, 1003, 1004, 2001}},
		{"a new one in front, one with a copy dropped", false, []change{first(7777, 1001, 1002, 1004)}, []int64{1001, 1003, 1004, 2001, 7777}},
		{"one is there twice, then a season is one shorter", false, []change{first(1001, 1003, 1004, 1004), first(1001, 1003, 1004)}, []int64{1001, 1003, 1004, 2001}},

		{"the other order, a change there, and back", false, []change{other(1, 2, 3, 4), other(2, 1, 3, 4), back(1001, 1002, 1003, 1004)}, []int64{1001, 1003, 1004, 2001}},
		{"the other order, and a swap after the way back", false, []change{other(1, 2, 3, 4), seen(back(1001, 1002, 1003, 1004)), back(1002, 1001, 1003, 1004)}, []int64{1001, 1003, 1004, 2001}},
		{"the other order, loaded bit by bit", false, []change{func(w *showWorld) { w.tvdb(numbered(1), false) }, other(1, 2, 3, 4), other(2, 1, 3, 4)}, []int64{1001, 1003, 1004, 2001}},
		{"kept in the other order, this one, and a swap", true, []change{seen(back(1001, 1002, 1003, 1004)), back(1002, 1001, 1003, 1004)}, []int64{1001, 1003, 1004}},
		{"kept in the other order, which is loaded again late", true, []change{func(w *showWorld) { w.tvdb(numbered(1), false) }, other(1, 2, 3, 4)}, []int64{1001, 1003, 1004}},
	} {
		for _, after := range []string{"p", "f", "pf", "fp", "pfp"} {
			t.Run(tc.name+", "+after, func(t *testing.T) {
				w := newShowWorld(t, Policy{Seasons: []int{1}}, 4, 2)
				if tc.tvdb {
					w.tvdb(numbered(1, 2, 3, 4), true)
				}
				w.pass(20)
				w.hold(sxe(1, 1), sxe(1, 3))
				w.choose(sxe(1, 2), choiceOff)
				if !tc.tvdb {
					w.choose(sxe(2, 1), choiceOn)
				}
				w.pass(20)
				if !tc.tvdb {
					w.hold(sxe(2, 1))
				}
				before := w.tales()
				step := func(what rune) {
					t.Helper()
					if what == 'p' {
						w.pass(20)
					} else {
						w.follow()
					}
					now := w.tales()
					for id, was := range before {
						is := now[id]
						if is == nil {
							is = &showTale{}
						}
						if was.copy != "" && (is.copy != was.copy || !slices.Equal(is.kept, was.kept)) || is.said != was.said || was.said == choiceOff && len(is.kept) != 0 {
							t.Fatalf("%d is %+v and was %+v", id, *is, *was)
						}
					}
					for id, is := range now {
						if len(is.kept) > 1 || is.said != "" && (before[id] == nil || before[id].said != is.said) {
							t.Fatalf("%d is %+v", id, *is)
						}
					}
				}
				for _, change := range tc.changes {
					change(w)
					for _, what := range after {
						step(what)
					}
				}
				for _, what := range "pfpfp" {
					step(what)
				}
				var kept []int64
				for id, is := range w.tales() {
					if len(is.kept) > 0 {
						kept = append(kept, id)
					}
				}
				if slices.Sort(kept); !slices.Equal(kept, tc.want) {
					t.Errorf("kept %v, want %v", kept, tc.want)
				}
				// All of them have work, but for those that cannot be reached; and while
				// nobody can tell who one of the other order is, its work goes on.
				for _, k := range must(w.s.readShowKeeps(t.Context(), w.show.ID)) {
					listed := slices.ContainsFunc(w.list.Episodes, func(e core.ListedEpisode) bool { return w.story(e).id() == k.about.id() })
					open := !k.marked && k.about.By != w.list.Order.Normalized().Source
					if got := must(w.s.wanted(t.Context(), k.id)); got != (listed || open) {
						t.Errorf("%s at %v is wanted: %t", k.about.id(), k.key, got)
					}
				}
				all := w.all()
				if w.pass(20); w.all() != all {
					t.Error("one more pass changed something")
				}
			})
		}
	}
}

// A number that is another episode's now, and nowhere the former one's: without
// a copy the former goes and the new one is kept in the same pass. A copy, and
// what a person keeps, stay, and the show does not take them for the new one.
func TestShowEpisodeReplaced(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3)
	ctx := t.Context()
	w.pass(20)
	w.hold(sxe(1, 2))
	must(w.s.addExisting(ctx, Keep{TitleKey: sxe(1, 3), Scope: ScopeTitle, Slot: AutoSlot}, owner))
	w.number(1, 71, 72, 73)
	w.pass(20)
	stories := func() string {
		return strings.Join(slices.Collect(func(yield func(string) bool) {
			for n := 1; n <= 3; n++ {
				story, _, err := w.s.About(ctx, w.find(sxe(1, n)).ID, sxe(1, n))
				check(t, err)
				yield(story.id())
			}
		}), " ")
	}
	if got := stories(); got != "tmdb:71 tmdb:1002 tmdb:1003" {
		t.Errorf("kept for %s", got)
	}
	w.wants("replaced", "s1e1 s1e2")
	all := w.all()
	if w.pass(20); w.all() != all {
		t.Error("one more pass changed something")
	}

	// The copy is marked, and its title has work again: for the new episode.
	k := w.find(sxe(1, 2))
	if must(w.s.wanted(ctx, k.ID)) {
		t.Error("work for an episode that is not there")
	}
	w.follow()
	w.clock.db = w.clock.db.Add(SecondLook + time.Minute)
	w.follow()
	if _, marked, err := w.s.About(ctx, k.ID, k.TitleKey); err != nil || !marked || !must(w.s.wanted(ctx, k.ID)) {
		t.Fatalf("marked %t, %v", marked, err)
	}
	j := must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry, Status: JobParked, Outcome: JobNoRelease, WaitUntil: w.clock.db.Add(6 * time.Hour)}))
	w.pass(20)
	if got := must(w.s.Job(ctx, j.ID)); got.Status != JobParked {
		t.Errorf("the person's search %+v", got)
	}
	w.choose(sxe(1, 2), choiceOff)
	w.pass(20)
	w.wants("the new one switched off", "s1e1 s1e2")
	if got := must(w.s.Job(ctx, j.ID)); got.Status != JobCancelled || must(w.s.wanted(ctx, k.ID)) {
		t.Errorf("the search of one that is off %+v", got)
	}
	w.stop()
	w.pass(20)
	w.wants("stopped", "")
}

// What a person keeps of a show whose numbers changed is not kept a second
// time for the show: it moves first, and the show joins it.
func TestShowMeetsRenumberedKeep(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	ctx := t.Context()
	k := must(w.s.add(ctx, Keep{TitleKey: sxe(1, 1), Profile: "SD", story: Story{By: core.MetadataTMDB, ID: 1001}}, owner, ""))
	w.number(1, 71, 1001, 1002)
	w.pass(20)
	w.wants("moved", "s1e1 s1e2 s1e3")
	all := w.all()
	w.follow()
	if w.pass(20); w.all() != all {
		t.Error("one more pass changed something")
	}
	if got := w.find(sxe(1, 2)); got.ID != k.ID || len(must(w.s.Reasons(ctx, k.ID))) != 2 {
		t.Errorf("%+v", got)
	}
}

// A season search leaves out the episodes only a show keeps and does not want,
// and refuses to start from one.
func TestSeasonSearchOfShow(t *testing.T) {
	f := newSeasonFixture(t)
	must(f.db.ExecContext(t.Context(), `UPDATE keep_reasons SET reason='monitor',source='77' WHERE keep_id=?`, f.kept[2].ID))
	if _, err := f.svc.SearchSeason(t.Context(), f.manager, seasonEp(2)); !errors.Is(err, ErrNotEligible) || f.searched.Load() != 0 {
		t.Fatalf("%d searches, %v", f.searched.Load(), err)
	}
	f.press(1)
	if got := fmt.Sprint(f.asked); got != "[[1 3]]" {
		t.Errorf("searched for %s", got)
	}
	if got := f.read(2); len(got.Eligible) != 0 || got.Search != "" {
		t.Errorf("%+v", got)
	}
}

// A held title that is gone keeps its place, and the one that wants the place
// is kept under its former number: then there is nothing to search for at that
// place. The gone one goes by its own off, said of it by who it is.
func TestShowEpisodeInTheWay(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3)
	ctx := t.Context()
	svc, p := Service{Store: w.s}, actor(2, "sources.manage")
	w.pass(20)
	w.hold(sxe(1, 1), sxe(1, 2), sxe(1, 3))
	gone := w.find(sxe(1, 3))
	w.number(1, 71, 1001, 1002) // one in front, the last one dropped
	w.pass(20)
	if len(must(w.s.DueShows(ctx, 1))) != 0 {
		t.Fatal("still due after its pass")
	}
	w.follow()
	if len(must(w.s.DueShows(ctx, 1))) != 1 {
		t.Error("nobody looks at what is in the way")
	}
	w.pass(20)
	w.clock.db = w.clock.db.Add(SecondLook + time.Minute)
	w.follow()
	if _, marked, err := w.s.About(ctx, gone.ID, gone.TitleKey); err != nil || !marked {
		t.Fatalf("marked %t, %v", marked, err)
	}
	if _, err := svc.Act(ctx, p, gone.TitleKey, ActionSearch); !errors.Is(err, ErrNotEligible) {
		t.Errorf("a search for one that is kept already: %v", err)
	}
	if _, err := svc.ChooseEpisode(ctx, p, w.show.TitleKey, gone.TitleKey, "tmdb:5555", false); !errors.Is(err, ErrNotFound) {
		t.Errorf("one the show does not know: %v", err)
	}
	must(svc.ChooseEpisode(ctx, p, w.show.TitleKey, gone.TitleKey, "tmdb:1003", false))
	w.pass(20)
	w.follow()
	w.pass(20)
	w.wants("out of the way", "s1e1 s1e2 s1e3")
	if k := w.find(sxe(1, 3)); k.ID == gone.ID || must(w.s.Bindings(ctx, k.ID))[0].HoldID == 0 {
		t.Errorf("%+v", k)
	}
}

// An episode without a copy that the provider dropped goes by the rule of its show
// before a second look marks it: the show lets go of it, and keeps the one that has
// its number now. One that a person keeps too stays with them, and is marked. When
// its episode is back it is looked for again; for one that only the show keeps no
// job is made.
func TestDroppedEpisodeWithoutACopy(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 4)
	ctx := t.Context()
	mine := must(w.s.add(ctx, Keep{TitleKey: sxe(1, 2), Profile: "SD", story: Story{By: core.MetadataTMDB, ID: 1002}}, owner, ""))
	w.pass(20)
	shows := w.find(sxe(1, 3))
	w.number(1, 1001, 72, 73, 1004)
	w.exec(`UPDATE keep_titles SET look_at=NULL WHERE id=?`, w.show.ID) // not due by itself
	w.follow()
	if len(must(w.s.DueShows(ctx, 1))) != 1 {
		t.Fatal("the show is not looked at")
	}
	w.pass(20)
	w.clock.db = w.clock.db.Add(SecondLook)
	w.follow()
	if k := w.find(sxe(1, 3)); k.ID == shows.ID {
		t.Error("the show keeps the one that is gone")
	} else if about, marked, err := w.s.About(ctx, k.ID, k.TitleKey); about.ID != 73 || marked || err != nil {
		t.Errorf("about %+v, marked %t, %v", about, marked, err)
	}
	if _, marked, err := w.s.About(ctx, mine.ID, mine.TitleKey); !marked || err != nil {
		t.Errorf("the person's: marked %t, %v", marked, err)
	}

	// Marked with its show, as when a pass could not be made in time.
	k := w.find(sxe(1, 4))
	w.exec(`UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=1 WHERE keep_id=?`, k.ID)
	w.number(1, 1001, 1002, 73, 1004)
	w.follow()
	for _, tc := range []struct {
		of   Keep
		jobs int
	}{{mine, 1}, {k, 0}} {
		_, marked, err := w.s.About(ctx, tc.of.ID, tc.of.TitleKey)
		if jobs := activeJobs(t, w.s, tc.of); len(jobs) != tc.jobs || marked || err != nil {
			t.Errorf("%d back: %d jobs, marked %t, %v", tc.of.TitleKey.Episode(), len(jobs), marked, err)
		}
	}
}

// What was begun for a show that was stopped ends, also when it is kept again
// before its end was seen to: nothing runs meanwhile, and the pass clears up.
func TestPressEndsOldWork(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1)
	ctx := t.Context()
	w.pass(20)
	j := must(w.s.AddJob(ctx, Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobAdd, Status: JobParked, Outcome: JobNoRelease, WaitUntil: w.clock.db.Add(6 * time.Hour)}))
	svc := wishes(w.s)
	must(svc.UnkeepShow(ctx, keeper, w.show.TitleKey))
	must(svc.KeepShow(ctx, keeper, w.show.TitleKey, nil))
	if must(w.s.wanted(ctx, j.KeepID)) {
		t.Error("work before the end was seen to")
	}
	w.pass(20)
	if got := must(w.s.Job(ctx, j.ID)); got.Status != JobCancelled || !must(w.s.wanted(ctx, j.KeepID)) {
		t.Errorf("%+v", got)
	}
}

// Pages of episodes that cannot be kept yet are no progress and use up nothing;
// what another show or slot keeps is no reason to wait.
func TestSkippedPagesAreNoProgress(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 0)
	ctx := t.Context()
	var before, after []int64
	for n := range int64(3 * showPage) {
		before = append(before, 5000+n)
		must(w.s.add(ctx, Keep{TitleKey: sxe(1, int(n)+1), Profile: "SD", story: Story{By: core.MetadataTMDB, ID: 5000 + n}}, owner, ""))
	}
	must(w.s.add(ctx, Keep{TitleKey: core.EpisodeKey(77, 1, 1), Profile: "SD", story: Story{By: core.MetadataTMDB, ID: 6000}}, owner, ""))
	after = append(append(after, before[1:]...), before[0], 6000) // each is under a number of another
	w.number(1, after...)
	used, done, err := w.s.ReconcileShow(ctx, w.show.ID, w.episodes, 3) // nothing was compared
	if err != nil || !done || used != 2 {
		t.Fatalf("%d pages, done %t, %v", used, done, err)
	}
	w.wants("the one nobody has", fmt.Sprintf("s1e%d", len(after)))
}

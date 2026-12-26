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
	"github.com/braedonsaunders/ether/internal/store"
)

func tale(id int64, season, episode int) Story {
	return Story{By: core.MetadataTMDB, ID: id, Season: season, Episode: episode}
}

func ep(n int) core.RatingKey { return core.EpisodeKey(1, 2, n) }

func TestStoryText(t *testing.T) {
	for _, tc := range []struct {
		id, number string
		want       Story
	}{
		{"", "", Story{}},
		{"", "s2e5", Story{Season: 2, Episode: 5}},
		{"tmdb:7", "s0e1", tale(7, 0, 1)},
		{"tvdb:4", "", Story{By: core.MetadataTVDB, ID: 4}},
		{"tvdb:4", "s2e1 abs:14", Story{By: core.MetadataTVDB, ID: 4, Season: 2, Episode: 1, Absolute: 14}},
	} {
		if got := parseStory(tc.id, tc.number); got != tc.want || got.id() != tc.id || got.number() != tc.number {
			t.Errorf("%q, %q reads %+v and writes %q, %q", tc.id, tc.number, got, got.id(), got.number())
		}
	}
	for _, text := range []string{"later form", "tmdb:", "tmdb:x", "tmdb:-3", ":7", "s3:foo"} {
		if got := parseStory(text, text); got != (Story{}) {
			t.Errorf("%q reads %+v", text, got)
		}
	}
}

// The provider that numbers the show decides which id says what an episode is,
// also for a title that does not say who does.
func TestStoryOf(t *testing.T) {
	ids := core.IDs{TMDB: 7, TVDB: 8, IMDB: "tt9"}
	order := func(by core.MetadataSourceID) core.EpisodeOrder {
		return core.EpisodeOrder{Source: by, Kind: core.OrderAired}
	}
	for _, tc := range []struct {
		title core.Title
		want  string
	}{
		{core.Title{Type: core.TypeEpisode, IDs: ids}, "tmdb:7"},
		{core.Title{Type: core.TypeEpisode, IDs: ids, EpisodeOrder: order(core.MetadataTMDB)}, "tmdb:7"},
		{core.Title{Type: core.TypeEpisode, IDs: ids, EpisodeOrder: order(core.MetadataTVDB)}, "tvdb:8"},
		{core.Title{Type: core.TypeEpisode, IDs: core.IDs{TMDB: 7}, EpisodeOrder: order(core.MetadataTVDB)}, ""},
		{core.Title{Type: core.TypeEpisode, IDs: ids, EpisodeOrder: order("another")}, ""},
		{core.Title{Type: core.TypeMovie, IDs: ids}, ""},
	} {
		if got := StoryOf(&tc.title); got.id() != tc.want {
			t.Errorf("%+v is %q, want %q", tc.title.EpisodeOrder, got.id(), tc.want)
		}
	}
}

// Two episodes are told apart by one provider's ids only, and a file is bound
// for the episode a row is kept for.
func TestSameStory(t *testing.T) {
	tvdb := func(id int64, season, episode int) Story {
		return Story{By: core.MetadataTVDB, ID: id, Season: season, Episode: episode}
	}
	here, there, bare := tale(1, 2, 5), tale(2, 2, 6), Story{By: core.MetadataTMDB, Season: 2, Episode: 6}
	for _, tc := range []struct {
		name              string
		a, b              Story
		same, told, other bool
	}{
		{"one id", here, tale(1, 3, 1), true, true, false},
		{"two ids", here, there, false, true, true},
		{"two providers, equal numbers", here, tvdb(1, 2, 5), false, false, true},
		{"no id", here, bare, false, false, false},
		{"nothing known", Story{}, Story{}, false, false, false},
		{"nobody numbers it", here, Story{}, false, false, false},
	} {
		for _, p := range [][2]Story{{tc.a, tc.b}, {tc.b, tc.a}} {
			if same, told := p[0].Same(p[1]); same != tc.same || told != tc.told || p[0].Other(p[1]) != tc.other {
				t.Errorf("%s: same %v, told %v, another %v", tc.name, same, told, p[0].Other(p[1]))
			}
		}
	}
	for _, tc := range []struct {
		name       string
		row, at    Story
		marked, ok bool
		now        Story
	}{
		{"the same", here, tale(1, 3, 1), false, true, tale(1, 3, 1)},
		{"another", here, there, false, false, here},
		{"another, for a marked row", here, there, true, true, there},
		{"without an id, for a marked row", here, bare, true, true, bare},
		{"its id is missing", here, bare, false, true, tale(1, 2, 6)},
		{"another provider numbers it now", here, tvdb(1, 2, 6), false, false, here},
		{"another provider numbers it now, for a marked row", here, tvdb(1, 2, 6), true, true, tvdb(1, 2, 6)},
		{"a provider without ids numbers it now", here, Story{By: "plugin", Season: 2, Episode: 5}, false, false, here},
		{"the row does not know", Story{}, there, false, true, there},
	} {
		if now, ok := tc.row.bound(tc.at, tc.marked); ok != tc.ok || now != tc.now {
			t.Errorf("%s: %+v, %v", tc.name, now, ok)
		}
	}
}

// The one rule for a kept row, over what the catalogue can say of it.
func TestJudge(t *testing.T) {
	const now, hour = int64(1_900_000_000_000), int64(3_600_000)
	a, b := ep(5), ep(6)
	old, new := tale(11, 2, 5), tale(12, 2, 5)
	number := Story{By: core.MetadataTMDB, Season: 2, Episode: 5}
	tvdb := Story{By: core.MetadataTVDB, ID: 11, Season: 2, Episode: 5}
	type show = map[core.RatingKey]Story
	const (
		stays  = 0
		first  = -now
		marked = now
	)
	for _, tc := range []struct {
		name  string
		story Story
		held  bool
		seen  int64
		half  bool
		show  show
		goes  core.RatingKey
		at    int64
	}{
		{"nothing changed", old, true, 0, false, show{a: old}, a, stays},
		{"without an id", number, true, 0, false, show{a: old}, a, stays},
		{"shown under another number", old, true, 0, false, show{a: tale(11, 3, 1)}, a, stays},
		{"another provider numbered it", tvdb, true, 0, false, show{a: new, b: tale(11, 2, 6)}, a, first},
		{"another provider numbered it, an hour later", tvdb, true, -(now - hour), false, show{a: new, b: tale(11, 2, 6)}, a, marked},
		{"another provider numbered it, the season half written", tvdb, true, -(now - hour), true, show{a: new, b: tale(11, 2, 6)}, a, -(now - hour)},

		{"shifted", old, true, 0, false, show{a: new, b: tale(11, 2, 6)}, b, stays},
		{"shifted, the season half written", old, true, 0, true, show{a: new, b: tale(11, 2, 6)}, b, stays},
		{"shifted, no copy yet", old, false, 0, false, show{a: new, b: tale(11, 2, 6)}, b, stays},
		{"right, and left over elsewhere", old, true, 0, false, show{a: old, b: tale(11, 2, 6)}, a, stays},
		{"there twice", old, true, 0, false, show{a: new, b: tale(11, 2, 6), b + 1: tale(11, 2, 7)}, a, first},
		{"there twice, an hour later", old, true, -(now - hour), false, show{a: new, b: tale(11, 2, 6), b + 1: tale(11, 2, 7)}, a, marked},
		{"there twice, an hour later, no copy", old, false, -(now - hour), false, show{a: new, b: tale(11, 2, 6), b + 1: tale(11, 2, 7)}, a, marked},

		{"nowhere", old, true, 0, false, show{a: new}, a, first},
		{"nowhere, too soon", old, true, -(now - hour + 1), false, show{a: new}, a, -(now - hour + 1)},
		{"nowhere, an hour later", old, true, -(now - hour), false, show{a: new}, a, marked},
		{"nowhere, an hour later, no copy", old, false, -(now - hour), false, show{a: new}, a, marked},
		{"nowhere, marked before", old, true, now - 3*hour, false, show{a: new}, a, now - 3*hour},
		// This is never marked; the time says when Search may take the key.
		{"nowhere, an hour later, the season half written", old, true, -(now - hour), true, show{a: new}, a, -(now - hour)},
		{"missing", old, true, 0, false, show{b: tale(12, 2, 6)}, a, first},
		{"missing, the season half written", old, true, -(now - hour), true, show{b: tale(12, 2, 6)}, a, stays},
		{"no id now", old, true, -(now - hour), false, show{a: number}, a, stays},
		{"no id now, marked", old, true, now - hour, false, show{a: number}, a, now - hour},
		{"right again", old, true, now - 3*hour, false, show{a: old}, a, stays},
		{"right again elsewhere", old, true, now - 3*hour, false, show{a: new, b: tale(11, 2, 6)}, b, stays},
	} {
		r := keptRow{key: a, story: tc.story, seen: tc.seen}
		if tc.held {
			r.hold = 1
		}
		l := Layout{By: core.MetadataTMDB, Episodes: tc.show, Whole: map[int]bool{2: !tc.half}, All: !tc.half, Keyed: true}
		if m := r.judge(l, l.places(), now); m.to != tc.goes || m.now != tc.story || m.at != tc.at {
			t.Errorf("%s: to %d as %+v, at %d; want %d, %d", tc.name, m.to-a, m.now, m.at, tc.goes-a, tc.at)
		}
	}

	// A key that another provider's order gives says nothing of its season.
	l := Layout{By: core.MetadataTMDB, Episodes: show{a: tale(1, 4, 1)}, Whole: map[int]bool{1: true, 4: false}}
	for key, want := range map[core.RatingKey]bool{a: false, core.EpisodeKey(1, 1, 9): false} {
		if got := l.whole(keptRow{key: key}); got != want {
			t.Errorf("%d: whole %v", key, got)
		}
	}
	l.Whole[4], l.All = true, true
	if !l.whole(keptRow{key: a}) || !l.whole(keptRow{key: b}) || (Layout{}).whole(keptRow{key: a}) {
		t.Error("a whole show is not, or nothing is")
	}
}

// Who goes when several want to: what a chain that cannot end names, a ring,
// and a row whose job runs, which holds only those behind it.
func TestArrange(t *testing.T) {
	const now = int64(1_900_000_000_000)
	row := func(at, to int) step {
		k := keptRow{keep: int64(at), title: int64(at), key: ep(at), hold: 1, seen: 1 - now}
		return step{keptRow: k, to: ep(to), at: 1 - now, marks: true}
	}
	runs := func(m step) step { m.running = true; return m }
	half := func(m step) step { m.marks = false; return m }
	for name, tc := range map[string]struct {
		steps []step
		want  string // where each is then, and the first in its way
	}{
		"a chain":                      {[]step{row(1, 2), row(2, 3), row(3, 4)}, "2 3 4"},
		"a ring":                       {[]step{row(1, 2), row(2, 3), row(3, 1)}, "2 3 1"},
		"two change places, one alone": {[]step{row(1, 2), row(2, 1), row(5, 6)}, "2 1 6"},
		"the end does not go":          {[]step{row(1, 2), row(2, 3), row(3, 4), row(4, 4), row(5, 6)}, "1<4 2<4 3<4 4 6"},
		"the end is in half a season":  {[]step{row(1, 2), row(2, 3), half(row(3, 3))}, "1<3 2<3 3"},
		"one of half a season waits":   {[]step{row(1, 2), half(row(2, 3)), row(3, 3)}, "1<3 2<3 3"},
		"two for one place":            {[]step{row(1, 3), row(2, 3)}, "3 2<3"},
		"two for a place in a ring":    {[]step{row(1, 2), row(2, 3), row(3, 2)}, "1<2 3 2"},
		"a job runs":                   {[]step{row(1, 2), runs(row(2, 3)), row(3, 4)}, "1? 2? 4"},
		"a job runs in a ring":         {[]step{row(1, 2), row(2, 3), runs(row(3, 1))}, "1? 2? 3?"},
	} {
		arrange(tc.steps, now)
		var got []string
		places := map[core.RatingKey]bool{}
		for _, m := range tc.steps {
			text := fmt.Sprint(m.to - ep(0))
			if m.by != 0 {
				text += fmt.Sprint("<", m.by-ep(0))
			}
			if m.waits {
				text += "?"
			}
			if m.by != 0 && m.at == 0 || m.waits && m.at != m.seen || places[m.to] {
				t.Errorf("%s: %s is at %d, or another is there", name, text, m.at)
			}
			got, places[m.to] = append(got, text), true
		}
		if text := strings.Join(got, " "); text != tc.want {
			t.Errorf("%s: %q, want %q", name, text, tc.want)
		}
	}
}

// What a row takes when its title is said to be for an episode.
func TestStoryTold(t *testing.T) {
	number := func(season, episode, absolute int) Story {
		return Story{Season: season, Episode: episode, Absolute: absolute}
	}
	with := func(s Story, absolute int) Story { s.Absolute = absolute; return s }
	ten, two := tale(10, 2, 1), tale(99, 2, 1)
	bare := func(s Story) Story { return Story{By: s.By, ID: s.ID} }
	for _, tc := range []struct {
		name          string
		row           Story
		held          bool
		of, was, want Story
	}{
		{"no copy, and nothing said", Story{}, false, ten, Story{}, bare(ten)},
		{"no copy, and another one said", bare(two), false, ten, Story{}, bare(ten)},
		{"no copy, and nobody knows", bare(two), false, Story{}, Story{}, bare(two)},
		{"no copy, given up", bare(ten), false, two, ten, bare(two)},
		{"a copy of it", ten, true, ten, Story{}, ten},
		{"a copy of another", ten, true, two, Story{}, ten},
		{"a copy of another, given up", ten, true, two, ten, ten},
		{"a copy that says nothing", Story{}, true, ten, Story{}, ten},
		{"chosen by its number", number(2, 1, 0), true, ten, Story{}, ten},
		{"by its number, of which one has the absolute one", number(2, 1, 0), true, with(ten, 5), Story{}, with(ten, 5)},
		{"by its number, of which the row has the absolute one", number(2, 1, 5), true, ten, Story{}, ten},
		{"by another absolute one", number(2, 1, 6), true, with(ten, 5), Story{}, number(2, 1, 6)},
		{"by another number", number(1, 5, 0), true, ten, Story{}, number(1, 5, 0)},
		{"by a number, and the title has none", number(2, 1, 0), true, bare(ten), Story{}, number(2, 1, 0)},
		{"a copy that says nothing, given up", Story{}, true, two, ten, bare(ten)},
		{"by the number that the new one has, given up", number(2, 1, 0), true, two, ten, ten},
		{"by the number that the one before has no more, given up", number(1, 5, 0), true, two, ten, tale(10, 1, 5)},
	} {
		got := tc.row.told(tc.held, tc.of, tc.was)
		if got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
		// A row that had the copy and remembers it goes by the same rule.
		if same, _ := tc.row.told(true, tc.of, tc.was).Same(tc.of); tc.row.loses(tc.of, tc.was) != (tc.of.Known() && !same) {
			t.Errorf("%s: loses its copy %t", tc.name, same)
		}
		if again := got.told(tc.held, tc.of, tc.was); again != got {
			t.Errorf("%s: told twice %+v, once %+v", tc.name, again, got)
		}
	}
}

// Whose a title is by its rows.
func TestTitleStory(t *testing.T) {
	row := func(keep int64, id int64, marked bool) storyRow {
		r := storyRow{keep: keep, title: 5, seen: int64(store.BoolInt(marked))}
		if id != 0 {
			r.story = tale(id, 2, 1)
		}
		return r
	}
	for name, tc := range map[string]struct {
		rows []storyRow
		want int64
	}{
		"nobody knows":                        {[]storyRow{row(5, 0, false), row(6, 0, false)}, 0},
		"the first one":                       {[]storyRow{row(6, 9, false), row(5, 7, false)}, 7},
		"the first one, with a higher id":     {[]storyRow{row(4, 9, false), row(5, 7, false)}, 7},
		"the first one does not know":         {[]storyRow{row(5, 0, false), row(6, 9, false)}, 9},
		"the first one is marked":             {[]storyRow{row(5, 7, true), row(6, 9, false)}, 9},
		"it is marked, and the other unknown": {[]storyRow{row(5, 7, true), row(6, 0, false)}, 7},
		"all are marked":                      {[]storyRow{row(6, 9, true), row(5, 7, true)}, 7},
		"the first of the further ones":       {[]storyRow{row(5, 7, true), row(8, 3, false), row(6, 9, false)}, 9},
	} {
		if got := titleStory(tc.rows).ID; got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

// tellWorld is a list world with a catalogue the tests write.
type tellWorld struct {
	*readyWorld
	m       *Mirror
	shows   map[core.RatingKey]map[core.RatingKey]Story
	half    bool   // the seasons are half written
	stories int    // calls
	reads   int    // of whole shows
	during  func() // runs once, while the catalogue is asked
}

func newTellWorld(t *testing.T) *tellWorld {
	w, m := newListWorld(t)
	return &tellWorld{readyWorld: w, m: m, shows: map[core.RatingKey]map[core.RatingKey]Story{}}
}

func (w *tellWorld) follower() Follower {
	return Follower{Store: w.s, Catalogue: Catalogue{
		Stories: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]CatalogueStory, error) {
			w.stories++
			if during := w.during; during != nil {
				w.during = nil
				during()
			}
			out := map[core.RatingKey]CatalogueStory{}
			for show, episodes := range w.shows {
				for _, key := range keys {
					if s, ok := episodes[key]; ok {
						out[key] = CatalogueStory{show, s}
					}
				}
			}
			return out, nil
		},
		Show: func(_ context.Context, show core.RatingKey) (Layout, error) {
			w.reads++
			return Layout{By: core.MetadataTMDB, Episodes: w.shows[show], Whole: map[int]bool{2: !w.half && len(w.shows[show]) > 0}, All: !w.half && len(w.shows[show]) > 0, Keyed: true}, nil
		},
	}}
}

// season sets the whole of a show: ids in episode order, 0 for one missing.
func (w *tellWorld) season(show int64, season int, ids ...int64) {
	episodes := map[core.RatingKey]Story{}
	for i, id := range ids {
		if id != 0 {
			episodes[core.EpisodeKey(show, season, i+1)] = tale(id, season, i+1)
		}
	}
	w.shows[core.ShowKey(show)] = episodes
}

// ready keeps an episode Ready with torrent n, for the story it now has.
func (w *tellWorld) ready(key core.RatingKey, n int, story Story) Keep {
	w.t.Helper()
	k, _ := w.readyTitle(key, n, "p", "a")
	must(w.db.ExecContext(w.t.Context(), `UPDATE keep_bindings SET story=?,story_number=? WHERE keep_id=?`, story.id(), story.number(), k.ID))
	return k
}

// check walks over everything kept, and says when to look again.
func (w *tellWorld) check() (wait time.Duration) {
	w.t.Helper()
	for after, more := core.RatingKey(0), true; more; {
		var again time.Duration
		var err error
		after, more, again, err = w.follower().Check(w.t.Context(), after)
		check(w.t, err)
		wait = sooner(wait, again)
	}
	return wait
}

func (w *tellWorld) later(d time.Duration) {
	w.clock.db, w.clock.t = w.clock.db.Add(d), w.clock.t.Add(d)
}

// twice checks at once and at the second look.
func (w *tellWorld) twice() {
	w.t.Helper()
	w.check()
	w.later(SecondLook)
	w.check()
}

// want compares every keep with its key, as an episode of the first show's
// second season where it is one, the torrent it holds and its state.
func (w *tellWorld) want(name string, want ...string) {
	w.t.Helper()
	page := must(w.s.Page(w.t.Context(), 0, 1000, w.evidence()))
	slices.SortFunc(page.Keeps, func(a, b Entry) int { return int(a.TitleKey - b.TitleKey) })
	var got []string
	for _, k := range page.Keeps {
		r := k.Rows[0]
		if r.TitleKey != k.TitleKey {
			w.t.Errorf("%s: keep %d of %d has a row of %d", name, k.ID, k.TitleKey, r.TitleKey)
		}
		text := fmt.Sprint(k.TitleKey - ep(0))
		if n := k.TitleKey.TMDB(); n != 1 {
			text = fmt.Sprint(n, "/", k.TitleKey.Episode())
		}
		if r.HoldID != 0 {
			text += "=" + strings.TrimLeft(must(w.s.Hold(w.t.Context(), r.HoldID)).ContentKey, "0")
		}
		text += " " + r.State.String()
		if r.BlockedBy != 0 {
			text += fmt.Sprint(" by ", r.BlockedBy-ep(0))
		}
		if r.Warning != "" && r.Warning != needNames[r.State.Need] {
			text += " warns " + r.Warning
		}
		got = append(got, text)
	}
	if !slices.Equal(got, want) {
		w.t.Errorf("%s:\n got %q\nwant %q", name, got, want)
	}
	w.exact(name)
}

func (w *tellWorld) count(q string, args ...any) (n int) {
	w.t.Helper()
	check(w.t, w.db.QueryRowContext(w.t.Context(), q, args...).Scan(&n))
	return n
}

func (w *tellWorld) renumberings(key core.RatingKey) (out []string) {
	for _, e := range must(w.s.readTitleEvents(w.t.Context(), key, true)) {
		if e.Event == EventRenumbered {
			out = append(out, e.Result)
		}
	}
	return out
}

// A provider puts a new episode in front of the kept ones: every key now is
// another episode, and each file name still fits the key it was on. Each copy
// goes with its episode and stays Ready; Play no longer finds it under the
// old key and finds it under the new one, with the number it was chosen by.
func TestEpisodesShift(t *testing.T) {
	w := newTellWorld(t)
	w.season(1, 2, 1, 2, 3, 4, 50, 60)
	w.ready(ep(5), 5, tale(50, 2, 5))
	w.ready(ep(6), 6, tale(60, 2, 6))
	w.check()
	w.want("before", "5=5 ready", "6=6 ready")
	w.rebuild(w.m)
	defer w.s.OnEvidence(func(_ context.Context, keys []string) { w.m.Mark(keys...) })()

	w.season(1, 2, 1, 2, 3, 4, 99, 50, 60)
	w.check()
	w.want("after", "6=5 ready", "7=6 ready")
	if held, ok := w.m.Lookup(ep(6), AutoSlot); ok {
		t.Errorf("before the record is read again: %+v", held)
	}
	w.follow(w.m)
	if _, ok := w.m.Lookup(ep(5), AutoSlot); ok {
		t.Error("the old key still answers")
	}
	if held, ok := w.m.Lookup(ep(6), AutoSlot); !ok || held.Story != tale(50, 2, 5) {
		t.Errorf("the new key: %+v, %v", held, ok)
	}
	if got, old := w.renumberings(ep(6)), w.renumberings(ep(5)); !slices.Equal(got, []string{"followed"}) || len(old) != 0 {
		t.Errorf("the history says %q, and %q under the key it left", got, old)
	}
	w.check()
	if got := w.renumberings(ep(6)); len(got) != 1 {
		t.Errorf("a second check says %q", got)
	}
}

// What is not proven is marked at the second look, with its copy and the
// account's items as they were; a later look that finds it right takes the mark away.
func TestMarkComesAndGoes(t *testing.T) {
	w := newTellWorld(t)
	w.season(1, 2, 0, 0, 0, 0, 50)
	k := w.ready(ep(5), 5, tale(50, 2, 5))
	w.rebuild(w.m)
	defer w.s.OnEvidence(func(_ context.Context, keys []string) { w.m.Mark(keys...) })()
	w.season(1, 2, 0, 0, 0, 0, 99)
	if wait := w.check(); wait != SecondLook {
		t.Errorf("the first look asks for another in %s", wait)
	}
	w.want("first look", "5=5 ready")
	w.later(SecondLook - time.Millisecond)
	if wait := w.check(); wait != time.Millisecond {
		t.Errorf("a look too soon asks for another in %s", wait)
	}
	w.want("too soon", "5=5 ready")
	w.later(time.Millisecond)
	if wait := w.check(); wait != 0 {
		t.Errorf("the second look asks for another in %s", wait)
	}
	w.want("second look", "5=5 needs-you/renumbered")
	w.follow(w.m)
	if _, ok := w.m.Lookup(ep(5), AutoSlot); ok {
		t.Error("Play finds a marked copy")
	}
	if holds, routes := w.count(`SELECT COUNT(*) FROM keep_holds`), w.count(`SELECT COUNT(*) FROM keep_routes WHERE status='present'`); holds != 1 || routes != 1 {
		t.Errorf("%d holds and %d present routes are left", holds, routes)
	}
	if jobs, _, err := w.s.Attention(t.Context()); err != nil || !jobs {
		t.Errorf("attention %v, %v", jobs, err)
	}
	revision := w.count(`SELECT revision FROM keep_bindings`)
	w.later(24 * time.Hour)
	w.check()
	w.want("a day later", "5=5 needs-you/renumbered")
	if now := w.count(`SELECT revision FROM keep_bindings`); now != revision {
		t.Error("a marked row is written again")
	}

	w.season(1, 2, 0, 0, 0, 0, 50)
	w.check()
	w.want("the id is back", "5=5 ready")
	w.follow(w.m)
	if _, ok := w.m.Lookup(ep(5), AutoSlot); !ok {
		t.Error("Play does not find the copy again")
	}
	if got := w.renumberings(ep(5)); !slices.Equal(slices.Sorted(slices.Values(got)), []string{"followed", "needs-you"}) {
		t.Errorf("the history says %q", got)
	}

	// Another file that the owner's Search binds for what the key is now ends
	// the mark too, and the title is about that from then on.
	w.season(1, 2, 0, 0, 0, 0, 99)
	w.twice()
	b := must(w.s.Bindings(t.Context(), k.ID))[0]
	b.BoundBy, b.Story, b.BoundAt, b.FilePath = BoundByMatch, tale(99, 2, 5), time.Time{}, "another.mkv"
	b.KeepRevision = must(w.s.Get(t.Context(), k.ID)).Revision
	check(t, w.s.Bind(t.Context(), b))
	if about, anew, err := w.s.About(t.Context(), k.ID, ep(5)); err != nil || anew || about != tale(99, 2, 5) {
		t.Errorf("bound anew: %+v, %v, %v", about, anew, err)
	}
	b = must(w.s.Bindings(t.Context(), k.ID))[0]
	b.KeepRevision, b.Story = must(w.s.Get(t.Context(), k.ID)).Revision, tale(50, 2, 5)
	if err := w.s.Bind(t.Context(), b); !errors.Is(err, ErrStale) {
		t.Errorf("a file of another episode is bound: %v", err)
	}
}

// A title that has no copy yet is marked as well when its episode is gone: its
// job, which could only wait, ends and the owner is told. It is searched for again
// when its episode is back, where it was or elsewhere, and the owner's Search takes
// the key for what it is now.
func TestMarkWithoutACopy(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		ids  []int64 // of the season in the end; none: the owner searches
		at   int
		want string
		says []string
	}{
		{"its episode is back", []int64{10, 20, 30}, 2, "2 not-held/looking", []string{"followed", "needs-you"}},
		{"it is elsewhere", []int64{10, 99, 20}, 3, "3 not-held/looking", []string{"followed", "needs-you"}},
		{"Search", nil, 2, "2 not-held/looking", []string{"needs-you", "searched-anew"}},
	} {
		w := newTellWorld(t)
		service, _ := w.service()
		w.season(1, 2, 10, 20, 30)
		k := must(w.s.Add(ctx, Keep{TitleKey: ep(2), Profile: "4K"}, owner))
		must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:20'`))
		must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobParked, Outcome: JobWaiting, WaitUntil: testEpoch.Add(6 * time.Hour)}))
		w.season(1, 2, 10, 99, 30)
		w.check()
		w.want(tc.name+", first look", "2 not-held/waiting")
		w.later(SecondLook)
		w.check()
		w.want(tc.name+", second look", "2 needs-you/renumbered")
		if jobs, _, err := w.s.Attention(ctx); err != nil || !jobs {
			t.Errorf("%s: attention %v, %v", tc.name, jobs, err)
		}
		if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE status IN ('queued','running','waiting')`); n != 0 {
			t.Errorf("%s: %d jobs go on", tc.name, n)
		}
		if tc.ids != nil {
			w.season(1, 2, tc.ids...)
			w.check()
		} else {
			must(service.Act(ctx, Principal{ID: 1, Owner: true}, ep(2), ActionSearch))
		}
		w.want(tc.name, tc.want)
		w.later(24 * time.Hour)
		w.check()
		w.want(tc.name+", a day later", tc.want)
		if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE status='queued' AND title_key=?`, int64(ep(tc.at))); n != 1 {
			t.Errorf("%s: %d searches wait", tc.name, n)
		}
		if got := slices.Sorted(slices.Values(w.renumberings(ep(tc.at)))); !slices.Equal(got, tc.says) {
			t.Errorf("%s: the history says %q", tc.name, got)
		}
	}
}

// One that only a list keeps that wants it no more is right again without a search.
func TestMarkClearsAtRest(t *testing.T) {
	ctx := t.Context()
	w := newTellWorld(t)
	w.season(1, 2, 10, 99, 30)
	k := must(w.s.Add(ctx, Keep{TitleKey: ep(2), Profile: "4K"}, owner))
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:20',renumbered_revision=revision,renumbered_at=1`))
	must(w.db.ExecContext(ctx, `UPDATE keep_reasons SET reason=?,source='7'`, ReasonLeft))
	w.season(1, 2, 10, 20, 30)
	w.check()
	if _, marked, err := w.s.About(ctx, k.ID, ep(2)); marked || err != nil || w.count(`SELECT COUNT(*) FROM keep_jobs`) != 0 {
		t.Errorf("marked %t, %d jobs, %v", marked, w.count(`SELECT COUNT(*) FROM keep_jobs`), err)
	}
}

// A marked title that loses its copy by being unbound stays marked.
func TestMarkedTitleUnbound(t *testing.T) {
	w := newTellWorld(t)
	k := w.ready(ep(5), 5, tale(50, 2, 5))
	w.season(1, 2, 0, 0, 0, 0, 99)
	w.twice()
	b := must(w.s.Bindings(t.Context(), k.ID))[0]
	check(t, w.s.Unbind(t.Context(), b))
	w.want("unbound", "5 needs-you/renumbered")
	w.check()
	w.want("the next look", "5 needs-you/renumbered")
}

// A marked row does not take the file back that it was marked with, however it
// is bound: only for its own episode again. Another file of the same copy, and
// a file of the same name in another copy, are welcome.
func TestMarkedRowAndItsFile(t *testing.T) {
	for _, by := range []BoundBy{BoundByMatch, BoundByAdd, BoundByPick, BoundByDelivery} {
		for _, tc := range []struct {
			name   string
			file   string // empty: the one it has
			copied bool   // in another copy
			story  Story
			want   error
		}{
			{"its file", "", false, tale(99, 2, 5), ErrStale},
			{"its file, for an episode without an id", "", false, Story{By: core.MetadataTMDB, Season: 2, Episode: 5}, ErrStale},
			{"its file, for nobody knows what", "", false, Story{}, ErrStale},
			{"its file in a folder", "Signal.S02/%s", false, tale(99, 2, 5), ErrStale},
			{"its file in another case", "%S", false, tale(99, 2, 5), ErrStale},
			{"no file named", "-", false, tale(99, 2, 5), ErrStale},
			{"its file, for its own episode", "", false, tale(50, 2, 5), nil},
			{"another file of its copy", "another.mkv", false, tale(99, 2, 5), nil},
			{"the same name in another copy", "", true, tale(99, 2, 5), nil},
		} {
			w := newTellWorld(t)
			ctx := t.Context()
			w.season(1, 2, 0, 0, 0, 0, 99)
			k := w.ready(ep(5), 5, tale(50, 2, 5))
			w.twice()
			other := must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(7), VaultKey: "bt:" + hashOf(7)}))
			b := must(w.s.Bindings(ctx, k.ID))[0]
			was := b
			b.KeepRevision, b.BoundBy, b.Story = must(w.s.Get(ctx, k.ID)).Revision, by, tc.story
			if tc.file != "" {
				b.FilePath = strings.NewReplacer("%s", was.FilePath, "%S", strings.ToUpper(was.FilePath), "-", "").Replace(tc.file)
			}
			if tc.copied {
				b.HoldID = other.ID
			}
			if err := w.s.Bind(ctx, b); !errors.Is(err, tc.want) {
				t.Errorf("%s, by %s: %v", tc.name, by, err)
			}
			if _, marked, err := w.s.About(ctx, k.ID, ep(5)); err != nil || marked != (tc.want != nil) {
				t.Errorf("%s, by %s: marked %v, %v", tc.name, by, marked, err)
			}
			if now := must(w.s.Bindings(ctx, k.ID))[0]; tc.want != nil && now.Revision != was.Revision {
				t.Errorf("%s, by %s: the row is written", tc.name, by)
			}
		}
	}
}

// Upkeep of a marked row: a copy that goes missing shows the mark, not the
// loss, and nothing is added for it until the owner presses Search.
func TestMarkedCopyLost(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	k := w.ready(ep(5), 5, tale(50, 2, 5))
	w.season(1, 2, 0, 0, 0, 0, 99)
	w.twice()
	must(w.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone'`))
	check(t, w.s.tx(ctx, func(tx *sql.Tx) error { return w.s.evidence(ctx, tx, EvidenceKeep(k.ID)) }))
	w.want("lost", "5=5 needs-you/renumbered")
	if n := w.count(`SELECT COUNT(*) FROM keep_jobs`); n != 0 {
		t.Errorf("%d jobs", n)
	}
	service, who := Service{Store: w.s}, Principal{ID: 1, Owner: true}
	if _, err := service.Act(ctx, who, ep(5), ActionRetry); !errors.Is(err, ErrNotEligible) {
		t.Errorf("retry: %v", err)
	}
	must(service.Act(ctx, who, ep(5), ActionSearch))
	if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE status='queued'`); n != 1 {
		t.Errorf("%d searches wait", n)
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE hold_id IS NOT NULL`); n != 1 {
		t.Error("Search let go of the copy before it found another")
	}
}

// What the catalogue does not say marks nothing, however long it lasts. In a
// season written in parts whoever is proven goes, and nobody's clock starts.
func TestIncompleteCatalogue(t *testing.T) {
	w := newTellWorld(t)
	for n := 1; n <= 4; n++ {
		w.ready(ep(n), n, tale(int64(10*n), 2, n))
	}
	whole := func() { w.half = false; w.season(1, 2, 10, 20, 30, 40) }
	all := []string{"1=1 ready", "2=2 ready", "3=3 ready", "4=4 ready"}
	for _, answer := range []struct {
		name string
		set  func()
	}{
		{"no show", func() { delete(w.shows, core.ShowKey(1)) }},
		{"half a season", func() { w.season(1, 2, 10, 20); w.half = true }},
		{"ids missing", func() {
			show := w.shows[core.ShowKey(1)]
			for key, s := range show {
				show[key] = Story{By: s.By, Season: s.Season, Episode: s.Episode}
			}
		}},
	} {
		whole()
		w.check()
		revisions := w.count(`SELECT SUM(revision) FROM keep_bindings`)
		answer.set()
		w.twice()
		w.want(answer.name, all...)
		whole()
		w.check()
		w.want(answer.name+", and back", all...)
		if now := w.count(`SELECT SUM(revision) FROM keep_bindings`); now != revisions {
			t.Errorf("%s: the bindings changed", answer.name)
		}
	}

	w.season(1, 2, 99, 10, 30, 40)
	w.half = true
	w.twice()
	w.want("half written", all...)
	if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE renumbered_at>0`); n != 0 {
		t.Errorf("%d rows are marked", n)
	}
	w.season(1, 2, 99, 10, 20, 30, 40)
	w.half = false
	w.check()
	w.want("whole", "2=1 ready", "3=2 ready", "4=3 ready", "5=4 ready")

	// A provider took the first episode out, and its former last key is left
	// over with an id that is at its new place too.
	w.season(1, 2, 10, 20, 30, 40, 40)
	w.check()
	w.want("a leftover", "1=1 ready", "2=2 ready", "3=3 ready", "5=4 ready")
	w.season(1, 2, 10, 20, 30, 40)
	w.check()
	w.want("the leftover is gone", all...)
}

// A row whose place is taken by one that stays keeps its own, with its copy,
// and says who is in the way: in a chain all name the first. It goes when the
// place is free. Nothing is ever put together.
func TestPlaceTaken(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	for n := 1; n <= 4; n++ {
		w.ready(ep(n), n, tale(int64(10*n), 2, n))
	}
	w.ready(ep(8), 8, tale(80, 2, 8))
	// One more in front. The fourth is nowhere, so it stays where the third
	// should go; the eighth goes to the ninth place.
	w.season(1, 2, 99, 10, 20, 30, 44, 55, 66, 77, 80)
	if wait := w.check(); wait != SecondLook {
		t.Errorf("the first look asks for another in %s", wait)
	}
	w.want("first look", "1=1 ready", "2=2 ready", "3=3 ready", "4=4 ready", "9=8 ready")
	w.later(SecondLook)
	w.check()
	const needs = " needs-you/renumbered"
	w.want("second look", "1=1"+needs+" by 4", "2=2"+needs+" by 4", "3=3"+needs+" by 4", "4=4"+needs, "9=8 ready")
	if got := w.count(`SELECT COUNT(*) FROM keep_holds`); got != 5 {
		t.Errorf("%d copies", got)
	}

	w.season(1, 2, 10, 20, 30, 40)
	w.check()
	w.want("undone", "1=1 ready", "2=2 ready", "3=3 ready", "4=4 ready", "9=8 ready")

	w.season(1, 2, 99, 10, 20, 30, 44)
	w.twice()
	must(w.s.RemoveReason(ctx, must(w.s.Find(ctx, ep(4), ScopeTitle, AutoSlot)).ID, owner))
	w.check()
	w.want("the place is free", "2=1 ready", "3=2 ready", "4=3 ready", "9=8"+needs)

	// One that does not know its episode is never moved and never marked, and
	// nothing takes its place.
	w = newTellWorld(t)
	w.ready(ep(1), 1, tale(10, 2, 1))
	w.ready(ep(2), 2, Story{Season: 2, Episode: 2})
	w.season(1, 2, 99, 10)
	w.twice()
	w.want("without an id", "1=1"+needs+" by 2", "2=2 ready")
}

// Two episodes change places, and in a show of more episodes than a page or
// a statement holds all change places or shift by one: nobody meets a row
// that is to go as well, and no copy is lost.
func TestManyEpisodesMove(t *testing.T) {
	const n = 2*StoryPage + 50
	w := newTellWorld(t)
	ctx := t.Context()
	key := func(e int) core.RatingKey { return core.EpisodeKey(1, 2, e) }
	check(t, w.s.tx(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= n; i++ {
			if _, err := tx.ExecContext(ctx, `INSERT INTO keep_titles(id,title_key,created_at,updated_at) VALUES(?,?,1,1)`, i, int64(key(i))); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO keep_holds(id,protocol,content_key,created_at) VALUES(?,'torrent',?,1)`, i, hashOf(i)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key,hold_id,story) VALUES(?,?,?,?)`, i, int64(key(i)), i, tale(int64(i), 2, i).id()); err != nil {
				return err
			}
		}
		return nil
	}))
	for _, tc := range []struct {
		name string
		to   func(int) int
	}{
		{"in reverse", func(i int) int { return n + 1 - i }},
		{"back", func(i int) int { return i }},
		{"one later", func(i int) int { return i + 1 }},
		{"in a ring", func(i int) int { return i%n + 1 + 1 }},
		{"two change places", func(i int) int {
			switch i {
			case 1:
				return n
			case n:
				return 1
			}
			return i
		}},
	} {
		episodes := map[core.RatingKey]Story{}
		for i := 1; i <= n; i++ {
			episodes[key(tc.to(i))] = tale(int64(i), 2, tc.to(i))
		}
		w.shows[core.ShowKey(1)] = episodes
		if wait := w.check(); wait != 0 {
			t.Errorf("%s: not settled", tc.name)
		}
		found := 0
		check(t, w.s.each(ctx, `SELECT b.keep_id,b.title_key,COALESCE(b.hold_id,0),k.title_key FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id`, func(rows *sql.Rows) error {
			var id, at, hold, title int64
			err := rows.Scan(&id, &at, &hold, &title)
			if at != int64(key(tc.to(int(id)))) || title != at || hold != id {
				t.Errorf("%s: keep %d is at %d with copy %d", tc.name, id, core.RatingKey(at)-ep(0), hold)
			}
			found++
			return err
		}))
		if found != n {
			t.Fatalf("%s: %d rows are left", tc.name, found)
		}
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_history WHERE title_key<0`); n != 0 {
		t.Errorf("%d events lost their title", n)
	}
}

// An open add goes with its title: it is told under the title's key from its
// start to its end, and the job that sent it goes on, with what it has used.
func TestOpenAddMoves(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	k := must(w.s.Add(ctx, Keep{TitleKey: ep(1), Profile: "4K"}, owner))
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:10'`))
	j := must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobRunning, OwnerNode: "a", LeaseUntil: w.clock.db.Add(90 * time.Second)}))
	d := dispatchFor(j, "acct", hashA)
	d.Search = &HistorySearch{Found: 1, Name: d.ReleaseName, Why: ChoseBest}
	d = must(w.s.BeginDispatch(ctx, d))
	must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting',owner_node='',lease_until=0`))
	w.season(1, 2, 99, 10)
	w.check()
	if row, open := openRow(t, w.db, d.ID); !open || row.TitleKey != ep(2) {
		t.Errorf("the add is of %d, %v", row.TitleKey, open)
	}
	if jobs := must(w.s.Jobs(ctx, k.ID)); len(jobs) != 1 || jobs[0].TitleKey != ep(2) || !jobs[0].active() {
		t.Errorf("jobs %+v", jobs)
	}
	w.later(DispatchSendBound + DispatchSendWindow + DispatchReadAfter)
	out, err := w.s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Claim: strongClaim(d, "i1"), Reading: complete(w.clock.db, ItemUsable, "i1")}, park)
	if err != nil || out.Bound || !out.Charged {
		t.Errorf("%+v, %v", out, err)
	}
	attempts := HistoryAttempts(must(w.s.readTitleEvents(ctx, ep(2), true)))
	if len(attempts) != 1 || attempts[0].Attempt != d.ID {
		t.Errorf("told as %+v", attempts)
	}
	if old := must(w.s.readTitleEvents(ctx, ep(1), true)); len(old) != 0 {
		t.Errorf("left under the old key: %+v", old)
	}
}

// Work goes on under the new number as it is: a search with the adds it has
// used, a pick with its exact release. A job that waited because its key was
// another episode's, or nobody's, is due. The candidates that were offered are
// for files of the old number: they go.
func TestWorkGoesAlong(t *testing.T) {
	pick := `{"v":1,"source":"s","release":"r","target":"{\"season\":2,\"episode\":1}"}`
	parked := func(j Job, park string, until time.Time) Job {
		j.Kind, j.Status, j.Outcome, j.Park, j.WaitUntil = JobAdd, JobParked, JobWaiting, park, until
		return j
	}
	soon := testEpoch.Add(SecondLook)
	for _, tc := range []struct {
		name string
		job  Job
		due  bool
	}{
		{"looking", Job{Kind: JobAdd, Adds: 3}, true},
		{"picked", Job{Kind: JobRetry, Reason: ReasonPicked, ResumeRelease: pick}, true},
		{"picked, and waits for its episode", parked(Job{Reason: ReasonPicked, ResumeRelease: pick}, "", soon), true},
		{"waits for its episode", parked(Job{}, "", soon), true},
		{"found no such title", parked(Job{}, ParkPermanent, Passive), true},
		{"tries again after a failure", parked(Job{WaitingSince: testEpoch}, "", soon), false},
		{"picked, and tries again after a failure", parked(Job{Reason: ReasonPicked, ResumeRelease: pick, WaitingSince: testEpoch}, "", soon), false},
		{"waits for a slot", parked(Job{Reason: ReasonWaitingForSlot}, "", soon), false},
	} {
		w := newTellWorld(t)
		ctx := t.Context()
		k := must(w.s.Add(ctx, Keep{TitleKey: ep(1), Profile: "4K"}, owner))
		must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:10'`))
		tc.job.KeepID = k.ID
		was := must(w.s.AddJob(ctx, tc.job))
		must(w.db.ExecContext(ctx, `INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates) VALUES(?,?,1,1,'4K',1,'[]')`, k.ID, int64(ep(1))))
		must(w.db.ExecContext(ctx, `UPDATE keep_titles SET revision=revision+1`)) // its settings change
		w.season(1, 2, 99, 10)
		w.check()
		now := must(w.s.Job(ctx, was.ID))
		if kept := now.KeepRevision == was.KeepRevision; !tc.due && !kept {
			t.Errorf("%s: it goes on with settings it was not made for", tc.name)
		}
		if now.TitleKey != ep(2) || !now.active() || now.Adds != was.Adds || now.ResumeRelease != was.ResumeRelease || w.count(`SELECT COUNT(*) FROM keep_jobs`) != 1 {
			t.Errorf("%s: %+v", tc.name, now)
		}
		if due := w.count(`SELECT COUNT(*) FROM keep_jobs j JOIN keep_bindings b ON b.keep_id=j.keep_id AND b.title_key=j.title_key AND b.revision=j.binding_revision WHERE j.due_at<=?`, ms(w.clock.db)); (due == 1) != tc.due {
			t.Errorf("%s: %d due", tc.name, due)
		}
		if n := w.count(`SELECT COUNT(*) FROM keep_candidates`); n != 0 {
			t.Errorf("%s: the candidates are still offered", tc.name)
		}
	}
}

// service is a service over the shows of w; compared are the titles it asked
// to have compared.
func (w *tellWorld) service() (s Service, compared *[]core.RatingKey) {
	compared = new([]core.RatingKey)
	return Service{Store: w.s, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "4K", nil },
		Target: func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
			return core.KeepTarget{State: core.KeepTargetReached}, nil
		},
		Compare: func(key core.RatingKey) { *compared = append(*compared, key) },
		StoredTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			for _, show := range w.shows {
				if at, ok := show[key]; ok {
					t := &core.Title{Key: key, Type: core.TypeEpisode, Season: at.Season, Episode: at.Episode, EpisodeOrder: core.EpisodeOrder{Source: at.By}}
					if t.IDs.TMDB = at.ID; at.By == core.MetadataTVDB {
						t.IDs = core.IDs{TVDB: at.ID}
					}
					return t, nil
				}
			}
			return nil, core.ErrNotFound
		}}, compared
}

// Keep is never pressed for one episode and answered for another: neither on a
// key whose title is on its way to another number, nor on the number it is on
// its way to. The refused press leaves nothing behind, and has that show
// compared; then both can be kept.
func TestKeepWhileTheNumbersChange(t *testing.T) {
	for _, held := range []bool{true, false} {
		w := newTellWorld(t)
		ctx := t.Context()
		service, compared := w.service()
		one, two := Principal{ID: 1, Owner: true}, Principal{ID: 2, Owner: true}
		w.season(1, 2, 10)
		if held {
			w.ready(ep(1), 1, tale(10, 2, 1))
		} else {
			must(service.Keep(ctx, one, ep(1)))
		}
		if _, err := service.Keep(ctx, two, ep(1)); err != nil {
			t.Fatalf("a second person keeps it: %v", err)
		}
		w.season(1, 2, 99, 10) // A is the second now, B the first
		reasons, bindings := w.count(`SELECT COUNT(*) FROM keep_reasons`), w.count(`SELECT COUNT(*) FROM keep_bindings`)
		for _, who := range []Principal{one, two, {ID: 3, Owner: true}} {
			for key, asks := range map[core.RatingKey]core.RatingKey{ep(1): ep(1), ep(2): ep(1)} {
				*compared = nil
				if k, err := service.Keep(ctx, who, key); !errors.Is(err, ErrRenumbered) || k.ID != 0 {
					t.Errorf("%d keeps %d: %+v, %v", who.ID, key-ep(0), k, err)
				}
				if !slices.Equal(*compared, []core.RatingKey{asks}) {
					t.Errorf("asks to compare %v", *compared)
				}
			}
		}
		// Another press that won while this one asked for its profile.
		if _, err := w.s.add(ctx, Keep{TitleKey: ep(1), Profile: "4K", story: tale(99, 2, 1)}, Reason{Reason: "owner", Source: "3"}, "b"); !errors.Is(err, ErrRenumbered) {
			t.Errorf("the later press: %v", err)
		}
		if n, m := w.count(`SELECT COUNT(*) FROM keep_reasons`), w.count(`SELECT COUNT(*) FROM keep_bindings`); n != reasons || m != bindings {
			t.Errorf("%d reasons and %d titles, had %d and %d", n, m, reasons, bindings)
		}
		if _, err := w.follower().Look(ctx, []core.RatingKey{ep(1)}); err != nil {
			t.Fatal(err)
		}
		for _, key := range []core.RatingKey{ep(1), ep(2)} {
			if k, err := service.Keep(ctx, one, key); err != nil || k.TitleKey != key {
				t.Errorf("then %d is kept as %+v, %v", key-ep(0), k, err)
			}
		}
		for key, want := range map[core.RatingKey]string{ep(1): "tmdb:99", ep(2): "tmdb:10"} {
			if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE title_key=? AND story=?`, int64(key), want); n != 1 {
				t.Errorf("%d is not kept for %s", key-ep(0), want)
			}
		}
	}
}

// A catalogue that cannot be read is not one that does not know: the press
// says so, and nothing is kept, searched for or refused by a guess.
func TestRequestsWhileTheCatalogueFails(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	service, compared := w.service()
	who := Principal{ID: 2, Owner: true}
	w.season(1, 2, 99, 10)
	w.ready(ep(1), 1, tale(10, 2, 1))
	broken := errors.New("disk")
	read, bad := service.StoredTitle, ep(1)
	service.StoredTitle = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		if key == bad {
			return nil, broken
		}
		return read(ctx, key)
	}
	had := w.count(`SELECT COUNT(*) FROM keep_reasons`)
	if k, err := service.Keep(ctx, who, ep(1)); !errors.Is(err, broken) || k.ID != 0 {
		t.Errorf("kept as %+v, %v", k, err)
	}
	// Here the read of the title that is kept for this episode fails.
	if k, err := service.Keep(ctx, who, ep(2)); !errors.Is(err, broken) || k.ID != 0 {
		t.Errorf("the new number is kept as %+v, %v", k, err)
	}
	if _, err := service.Act(ctx, who, ep(1), ActionSearch); !errors.Is(err, broken) {
		t.Errorf("search: %v", err)
	}
	if _, err := service.Pick(ctx, who, ep(1), "t"); !errors.Is(err, broken) {
		t.Errorf("pick: %v", err)
	}
	if n, jobs := w.count(`SELECT COUNT(*) FROM keep_reasons`), w.count(`SELECT COUNT(*) FROM keep_jobs`); n != had || jobs != 0 || len(*compared) != 0 {
		t.Errorf("%d reasons, had %d; %d jobs; asks to compare %v", n, had, jobs, *compared)
	}
}

// An episode that is still under its key is kept there, whatever else has its
// id. One that another provider numbers now is another until the comparison knows it.
func TestKeepOfAnUnknownEpisode(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	service, _ := w.service()
	who := Principal{ID: 1, Owner: true}
	w.season(1, 2, 10, 10)
	must(service.Keep(ctx, who, ep(1)))
	if _, err := service.Keep(ctx, who, ep(2)); err != nil {
		t.Errorf("beside a double: %v", err)
	}
	w.shows[core.ShowKey(1)][ep(1)] = Story{By: core.MetadataTVDB, ID: 11, Season: 2, Episode: 1}
	if _, err := service.Keep(ctx, who, ep(1)); !errors.Is(err, ErrRenumbered) {
		t.Errorf("under another provider: %v", err)
	}
	if _, err := service.Keep(ctx, who, ep(3)); err != nil {
		t.Errorf("not in the catalogue: %v", err)
	}
	if got := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story=''`); got != 1 {
		t.Errorf("%d do not know their episode", got)
	}
}

// Fix match leads an old key to another title. What is kept there is asked
// nothing new: it is kept, searched for and refused as before, and does not
// stand in the way of the same episode elsewhere, nor does another show's.
func TestKeptTitleOfAMatchedShow(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	service, compared := w.service()
	who := Principal{ID: 1, Owner: true}
	w.season(1, 2, 10, 20)
	w.season(3, 2, 77, 10, 20)
	w.ready(ep(1), 1, tale(10, 2, 1))
	w.ready(ep(2), 2, tale(20, 2, 2))
	catalog, linked := service.StoredTitle, core.EpisodeKey(3, 2, 1)
	service.StoredTitle = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		if key == ep(1) {
			key = linked
		}
		return catalog(ctx, key)
	}
	must(service.Keep(ctx, who, ep(1)))
	must(service.Act(ctx, who, ep(1), ActionSearch))
	must(service.Keep(ctx, who, core.EpisodeKey(3, 2, 2)))
	must(service.Keep(ctx, who, core.EpisodeKey(3, 2, 3)))
	if about, marked, err := w.s.About(ctx, must(w.s.Find(ctx, ep(1), ScopeTitle, AutoSlot)).ID, ep(1)); about != tale(10, 2, 1) || marked || err != nil || len(*compared) != 0 {
		t.Errorf("about %+v, marked %v, %v, asks to compare %v", about, marked, err, *compared)
	}
}

// A review of a title that is kept for another episode reads nothing and
// stores nothing. Once the title may be given up, it is for the episode there
// is, and says so.
func TestReviewWhileTheNumbersChange(t *testing.T) {
	f := newReviewFixture(t)
	ctx := t.Context()
	who := Principal{ID: 1, Owner: true}
	k := must(f.s.Add(ctx, Keep{TitleKey: ep(1), Profile: f.film.Profile}, owner))
	must(f.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:10' WHERE keep_id=?`, k.ID))
	f.title.Type, f.title.IDs.TMDB, f.title.Season, f.title.Episode = core.TypeEpisode, 99, 2, 1
	var compared []core.RatingKey
	f.svc.Compare = func(key core.RatingKey) { compared = append(compared, key) }
	if _, err := f.svc.SearchCandidates(ctx, who, ep(1)); !errors.Is(err, ErrRenumbered) || f.calls() != 0 || !slices.Equal(compared, []core.RatingKey{ep(1)}) {
		t.Errorf("%v after %d reads, asks to compare %v", err, f.calls(), compared)
	}
	must(f.db.ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=? WHERE keep_id=?`, -ms(testEpoch.Add(-SecondLook)), k.ID))
	must(f.svc.SearchCandidates(ctx, who, ep(1)))
	var rows string
	check(t, f.db.QueryRowContext(ctx, `SELECT candidates FROM keep_candidates WHERE keep_id=?`, k.ID).Scan(&rows))
	if !strings.Contains(rows, `"episode":"tmdb:99"`) {
		t.Errorf("stored %s", rows)
	}
}

// Search takes the key for what it is now only for a title that was seen to
// be another an hour ago. Before that it is refused, and nothing is changed.
// History says what became of the wish, with both episodes.
func TestSearchWhileTheNumbersChange(t *testing.T) {
	for _, held := range []bool{true, false} {
		w := newTellWorld(t)
		ctx := t.Context()
		service, compared := w.service()
		who := Principal{ID: 1, Owner: true}
		w.season(1, 2, 10)
		if held {
			w.ready(ep(1), 1, tale(10, 2, 1))
		} else {
			k := must(w.s.Add(ctx, Keep{TitleKey: ep(1), Profile: "4K"}, owner))
			must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:10' WHERE keep_id=?`, k.ID))
		}
		w.half = true // never marked
		w.season(1, 2, 99)
		refused := func(when string) {
			t.Helper()
			*compared = nil
			if _, err := service.Act(ctx, who, ep(1), ActionSearch); !errors.Is(err, ErrRenumbered) || len(*compared) != 1 {
				t.Errorf("%s: %v, asks to compare %v", when, err, *compared)
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_jobs`); n != 0 {
				t.Errorf("%s: %d jobs", when, n)
			}
		}
		refused("not seen yet")
		if wait := w.check(); wait != SecondLook {
			t.Errorf("looks again in %s", wait)
		}
		w.later(SecondLook - time.Millisecond)
		refused("too soon")
		w.later(time.Millisecond)
		if wait := w.check(); wait != 0 {
			t.Errorf("a title that cannot be marked wants another look in %s", wait)
		}
		must(service.Act(ctx, who, ep(1), ActionSearch))
		k := must(w.s.Find(ctx, ep(1), ScopeTitle, AutoSlot))
		about, marked, err := w.s.About(ctx, k.ID, ep(1))
		if want := (Story{By: core.MetadataTMDB, ID: 99}); err != nil || marked != held || !held && about != want || held && about != tale(10, 2, 1) {
			t.Errorf("held %v: about %+v, marked %v, %v", held, about, marked, err)
		}
		events := must(w.s.readTitleEvents(ctx, ep(1), true))
		if e := events[0]; e.Event != EventRenumbered || e.Result != "searched-anew" || e.Actor != 1 || e.Detail.Was != "tmdb:10" || e.Detail.Now != "tmdb:99" {
			t.Errorf("the history says %+v", e)
		}
	}
}

// A release that was offered for one episode is not picked for another one,
// and one whose title is kept for another is not picked at all.
func TestPickWhileTheNumbersChange(t *testing.T) {
	for _, tc := range []struct {
		name, kept, offered string
		now                 int64
		want                error
	}{
		{"for its episode", "tmdb:10", "tmdb:10", 10, nil},
		{"offered before it said for what", "tmdb:10", "", 10, nil},
		{"offered for the former episode", "tmdb:10", "tmdb:10", 99, ErrChoiceStale},
		{"the title does not know", "", "tmdb:10", 99, ErrChoiceStale},
		{"offered for the new episode", "tmdb:10", "tmdb:99", 99, ErrRenumbered},
	} {
		w := newTellWorld(t)
		ctx := t.Context()
		service, _ := w.service()
		k := must(w.s.Add(ctx, Keep{TitleKey: ep(1), Profile: "4K"}, owner))
		must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story=?`, tc.kept))
		w.season(1, 2, tc.now)
		choice := `[{"token":"t","row":0,"choice":{"v":1,"source":"s","release":"r","content":"` + hashA + `"}}]`
		must(w.db.ExecContext(ctx, `INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates,choices) VALUES(?,?,?,1,'4K',?,?,?)`,
			k.ID, int64(ep(1)), k.Revision, ms(w.clock.db), `{"episode":"`+tc.offered+`","eligible":[{"name":"Signal"}],"ruledOut":[]}`, choice))
		_, err := service.Pick(ctx, Principal{ID: 1, Owner: true}, ep(1), "t")
		if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		jobs := must(w.s.Jobs(ctx, k.ID))
		if about, _, _ := w.s.About(ctx, k.ID, ep(1)); about.id() != tc.kept || (len(jobs) == 1) != (tc.want == nil) {
			t.Errorf("%s: about %+v with %d jobs", tc.name, about, len(jobs))
		} else if len(jobs) == 1 {
			if p, ok := ParsePick(jobs[0].ResumeRelease); !ok || p.Episode != tc.offered {
				t.Errorf("%s: %+v", tc.name, p)
			}
		}
	}
}

// A running job has the old key at hand: its row stays, and those behind it.
// The rest goes, and the next look asks again.
func TestMoveWaitsForAJob(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	for n := 1; n <= 3; n++ {
		w.ready(ep(n), n, tale(int64(10*n), 2, n))
	}
	k := must(w.s.Find(ctx, ep(2), ScopeTitle, AutoSlot))
	must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry}))
	must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='running',owner_node='n',lease_until=1`))
	w.season(1, 2, 99, 10, 20, 30)
	if wait := w.check(); wait != RetrySoon {
		t.Errorf("asks again in %s", wait)
	}
	w.want("while it runs", "1=1 ready", "2=2 ready", "4=3 ready")
	must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',owner_node='',lease_until=0`))
	w.check()
	w.want("after", "2=1 ready", "3=2 ready", "4=3 ready")
}

// The owner has another episode looked for under a marked title, and then the
// title's own turns up elsewhere: the title does not take that work with it.
// It goes when the work has ended, and at once if there is none. At its own
// number it is right again either way.
func TestMarkedTitleWithWorkStays(t *testing.T) {
	ctx := t.Context()
	soon := testEpoch.Add(24 * time.Hour)
	for name, job := range map[string]Job{
		"queued":  {Kind: JobRetry},
		"waiting": {Kind: JobRetry, Status: JobParked, Outcome: JobNoRelease, WaitUntil: soon},
		"picked":  {Kind: JobRetry, Reason: ReasonPicked, Status: JobParked, Outcome: JobWaiting, WaitUntil: soon, ResumeRelease: `{"v":1,"source":"s","release":"r","episode":"tmdb:99"}`},
	} {
		w := newTellWorld(t)
		at := func(when string, want core.RatingKey, marked bool) {
			t.Helper()
			k := must(w.s.List(ctx))[0]
			_, is, err := w.s.About(ctx, k.ID, k.TitleKey)
			if err != nil || k.TitleKey != want || is != marked {
				t.Errorf("%s, %s: at %d, marked %v, %v", name, when, k.TitleKey-ep(0), is, err)
			}
		}
		k := w.ready(ep(1), 1, tale(10, 2, 1))
		w.season(1, 2, 99)
		w.twice()
		job.KeepID = k.ID
		j := must(w.s.AddJob(ctx, job))
		w.season(1, 2, 99, 10)
		if wait := w.check(); wait != 0 {
			t.Errorf("%s: asks again in %s", name, wait)
		}
		at("while the work goes on", ep(1), true)
		if got := must(w.s.Job(ctx, j.ID)); got.TitleKey != ep(1) || got.Revision != j.Revision {
			t.Errorf("%s: %+v", name, got)
		}
		// The work begins only after the row was read.
		must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL`))
		l := must(w.follower().Catalogue.Show(ctx, core.ShowKey(1)))
		m := must(w.s.rowsOf(ctx, core.ShowKey(1), l))[0].judge(l, l.places(), ms(w.clock.db))
		must(w.s.AddJob(ctx, job))
		if err := w.s.apply(ctx, []step{m}, w.clock.db); !errors.Is(err, ErrStale) {
			t.Errorf("%s: moved with work that just began: %v", name, err)
		}
		at("with work that just began", ep(1), true)
		must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL`))
		w.check()
		at("after", ep(2), false)
	}

	w := newTellWorld(t)
	k := w.ready(ep(1), 1, tale(10, 2, 1))
	w.season(1, 2, 99)
	w.twice()
	must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry}))
	w.season(1, 2, 10)
	w.check()
	if _, marked, err := w.s.About(ctx, k.ID, ep(1)); marked || err != nil {
		t.Errorf("its episode is back at its number: marked %v, %v", marked, err)
	}

	// One that wants the place meanwhile is told of the title in its way, as
	// with any title that stays: the work can go on for long.
	w = newTellWorld(t)
	k = w.ready(ep(1), 1, tale(10, 2, 1))
	w.season(1, 2, 99)
	w.twice()
	w.ready(ep(3), 3, tale(99, 2, 3))
	must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry, Status: JobParked, Outcome: JobNoRelease, WaitUntil: soon}))
	w.season(1, 2, 99, 10)
	w.twice()
	w.want("behind it", "1=1 not-held/no-release", "3=3 needs-you/renumbered by 1")
	must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL`))
	w.check()
	w.want("then", "1=3 ready", "2=1 ready")
}

// A season that got shorter: a kept title whose old number is gone goes too,
// from wherever the show is looked at.
func TestShorterSeason(t *testing.T) {
	w := newTellWorld(t)
	for n := 2; n <= 4; n++ {
		w.ready(ep(n), n, tale(int64(10*n), 2, n))
	}
	w.season(1, 2, 20, 30, 40)
	if _, err := w.follower().Look(t.Context(), []core.RatingKey{ep(2)}); err != nil {
		t.Fatal(err)
	}
	w.want("shorter", "1=2 ready", "2=3 ready", "3=4 ready")
}

// A row that is not as it was read when it is locked, the one that goes or
// the one in its place: nothing happens to any, and the next look goes on
// from what there is then.
func TestMoveOfAChangedRow(t *testing.T) {
	for name, write := range map[string]string{
		"a copy is bound for the one that goes": `UPDATE keep_bindings SET revision=revision+1,hold_id=(SELECT id FROM keep_holds WHERE content_key LIKE '%7') WHERE title_key=?1`,
		"a copy is bound for the one there":     `UPDATE keep_bindings SET revision=revision+1,hold_id=(SELECT id FROM keep_holds WHERE content_key LIKE '%7') WHERE title_key=?1+1`,
		"a job starts":                          `UPDATE keep_jobs SET status='running',owner_node='n',lease_until=1 WHERE title_key=?1`,
		"the one there is gone":                 `DELETE FROM keep_titles WHERE title_key=?1+1`,
		"searched anew":                         `UPDATE keep_bindings SET story='tmdb:21' WHERE title_key=?1+1`,
	} {
		w := newTellWorld(t)
		ctx := t.Context()
		k := w.ready(ep(1), 1, tale(10, 2, 1))
		w.ready(ep(2), 2, tale(20, 2, 2))
		must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(7), VaultKey: "bt:" + hashOf(7)}))
		must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry}))
		w.season(1, 2, 20, 10)
		l := must(w.follower().Catalogue.Show(ctx, core.ShowKey(1)))
		var steps []step
		for _, r := range must(w.s.rowsOf(ctx, core.ShowKey(1), l)) {
			steps = append(steps, r.judge(l, l.places(), ms(w.clock.db)))
		}
		arrange(steps, ms(w.clock.db))
		must(w.db.ExecContext(ctx, strings.ReplaceAll(write, "?1", fmt.Sprint(int64(ep(1))))))
		if err := w.s.apply(ctx, steps, w.clock.db); !errors.Is(err, ErrStale) {
			t.Errorf("%s: %v", name, err)
		}
		if got := must(w.s.Get(ctx, k.ID)); got.TitleKey != ep(1) || w.count(`SELECT COUNT(*) FROM keep_titles WHERE title_key<0`) != 0 {
			t.Errorf("%s: moved", name)
		}
		must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',owner_node='',lease_until=0`))
		w.season(1, 2, 21, 10)
		if name != "searched anew" {
			w.season(1, 2, 20, 10)
		}
		w.check()
		if got := must(w.s.Get(ctx, k.ID)); got.TitleKey != ep(2) {
			t.Errorf("%s: the next look did not move it", name)
		}
	}
}

// Rows from before keep/30 get their episodes from the catalogue, a page at a
// time, and a walk that finds nothing changed reads and writes no more for it.
func TestCheckOfManyEpisodes(t *testing.T) {
	const n = 5000
	w := newTellWorld(t)
	for show := range int64(n / 100) {
		var ids []int64
		for e := range int64(100) {
			ids = append(ids, 1+show*100+e)
		}
		w.season(1+show, 2, ids...)
	}
	w.many(n, 100)
	pages, first := w.walk()
	if left := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story=''`); left != 0 {
		t.Errorf("%d rows have no episode", left)
	}
	_, second := w.walk()
	t.Logf("%d pages, %d statements to fill in, %d without a change", pages, first, second)
	// Two of a page's statements are about lost copies, and one asks whether a list
	// wants its titles no more; two ask which titles its rows are of. PostgreSQL locks its
	// rows first, which SQLite does not need: two more. A few are asked once: which upgrade
	// steps the database has.
	most, once := 28, 6
	if store.DialectOf(w.db) == store.Postgres {
		most = 30
	}
	if pages != 20 || first > most*pages+once || second > 3*pages || w.reads != 0 || w.stories != 2*pages {
		t.Errorf("%d pages, %d and %d statements, %d shows read, %d catalogue reads", pages, first, second, w.reads, w.stories)
	}
}

// What it takes to shift a whole kept show by one does not grow with every
// row, and the ring that a swap at its ends makes is no other case.
func TestStatementsOfALongShow(t *testing.T) {
	const n = 4000
	w := newTellWorld(t)
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	w.many(n, n)
	w.season(1, 2, ids...)
	w.walk()
	must(w.db.ExecContext(t.Context(), `INSERT INTO keep_history(title_key,event,at,first_at) SELECT title_key,'lost',1,1 FROM keep_bindings`))
	for _, shift := range []struct {
		name string
		ids  []int64
	}{{"by one", append([]int64{9999}, ids...)}, {"back", ids}, {"a ring", append(slices.Clone(ids[1:]), 1)}} {
		w.season(1, 2, shift.ids...)
		_, statements := w.walk()
		t.Logf("%s: %d statements for %d titles", shift.name, statements, n)
		if statements > n/4 {
			t.Errorf("%s: %d statements", shift.name, statements)
		}
		wrong := 0
		check(t, w.s.each(t.Context(), `SELECT b.title_key,k.title_key,b.story FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id`, func(rows *sql.Rows) error {
			var at, title core.RatingKey
			var story string
			err := rows.Scan(&at, &title, &story)
			if at != title || w.shows[core.ShowKey(1)][at].id() != story {
				wrong++
			}
			return err
		}))
		if wrong != 0 || w.count(`SELECT COUNT(*) FROM keep_history h JOIN keep_bindings b ON b.title_key=h.title_key WHERE h.event='lost'`) != n {
			t.Errorf("%s: %d titles are at another episode, or their events are", shift.name, wrong)
		}
	}
}

// walk is one whole comparison, in pages and statements.
func (w *tellWorld) walk() (pages, statements int) {
	w.t.Helper()
	ctx, stats := store.WithQueryStats(w.t.Context())
	for after, more := core.RatingKey(0), true; more; pages++ {
		var err error
		after, more, _, err = w.follower().Check(ctx, after)
		check(w.t, err)
	}
	return pages, int(stats.Queries())
}

// many keeps n episodes, so many of each show, as before keep/30.
func (w *tellWorld) many(n, each int) {
	w.t.Helper()
	ctx := w.t.Context()
	check(w.t, w.s.tx(ctx, func(tx *sql.Tx) error {
		for i := range n {
			key := int64(core.EpisodeKey(int64(1+i/each), 2, 1+i%each))
			if _, err := tx.ExecContext(ctx, `INSERT INTO keep_titles(id,title_key,created_at,updated_at) VALUES(?,?,1,1)`, i+1, key); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?)`, i+1, key); err != nil {
				return err
			}
		}
		return nil
	}))
}

// Every read and write by key finds its rows by the index on it.
func TestFollowerPlans(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	w.many(4000, 100)
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:'||CAST(keep_id AS TEXT)`))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at) SELECT keep_id,title_key,1,1,'add','done',1,1 FROM keep_bindings`))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
SELECT 'd'||CAST(id AS TEXT),'p','torbox','a','c','h'||CAST(id AS TEXT),'add',id,keep_id,title_key,'c'||CAST(id AS TEXT),'i','n','done',1,1,1 FROM keep_jobs`))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_history(title_key,event,at,first_at) SELECT title_key,'lost',1,1 FROM keep_bindings`))
	must(w.db.ExecContext(ctx, `ANALYZE`))
	a, b := core.EpisodeKey(7, 2, 1), core.EpisodeKey(9, 2, 56)
	const order = ` ORDER BY b.title_key,b.keep_id`
	lock := store.ForUpdate(store.DialectOf(w.db))
	two := []step{{keptRow: keptRow{keep: 11, key: a}, to: b}, {keptRow: keptRow{keep: 12, key: b}, to: a}}
	bulk := func(name, index string, sql func([]step) (string, []any)) planRow {
		query, args := sql(two)
		return planRow{name, index, query, args}
	}
	checkPlans(t, w.s, []planRow{
		{"end of a page", "keep_bindings_title", storyEndSQL, []any{a, StoryPage - 1}},
		{"page", "keep_bindings_title", keptRowsSQL + `b.title_key>? AND b.title_key<=?` + order, []any{a, b}},
		{"rows by key", "keep_bindings_title", keptRowsSQL + `b.title_key IN (?,?)` + order, []any{a, b}},
		{"rows of a show", "keep_bindings_title", keptRowsSQL + `b.title_key BETWEEN ? AND ?` + order, []any{a, a + 99}},
		{"rows of an episode", "keep_bindings_story", keptForSQL, []any{"tmdb:7", a}},
		{"running jobs", "keep_jobs_lease|keep_jobs_owner", busySQL, nil},
		{"lock kept titles", "INTEGER PRIMARY KEY|keep_titles_pkey", `SELECT id,title_key FROM keep_titles WHERE id IN (?,?) ORDER BY id` + lock, []any{11, 12}},
		{"jobs of kept titles", "keep_jobs_keep|keep_jobs_latest|keep_jobs_active", `SELECT id FROM keep_jobs WHERE keep_id IN (?,?)`, []any{11, 12}},
		{"lock jobs", "INTEGER PRIMARY KEY|keep_jobs_pkey", `SELECT keep_id,status FROM keep_jobs WHERE id IN (?,?) ORDER BY id` + lock, []any{11, 12}},
		{"lock bindings", "keep_bindings_pkey|sqlite_autoindex_keep_bindings_1", `SELECT ` + keptColumns + ` FROM keep_bindings b WHERE b.keep_id IN (?,?) ORDER BY b.keep_id,b.title_key` + lock, []any{11, 12}},
		{"lock open adds", "keep_dispatches_keep", `SELECT id FROM keep_dispatches WHERE keep_id IN (?,?) ORDER BY id` + lock, []any{11, 12}},
		{"set aside", "INTEGER PRIMARY KEY|keep_titles_pkey", asideSQL + ` IN (?,?)`, []any{11, 12}},
		{"set history aside", "keep_history_title", asideHistorySQL + ` IN (?,?)`, []any{a, b}},
		bulk("titles move", "INTEGER PRIMARY KEY|keep_titles_pkey", movedSQL),
		bulk("bindings move", "keep_bindings_pkey|sqlite_autoindex_keep_bindings_1", boundSQL),
		bulk("rows are told whom they are for", "keep_bindings_pkey|sqlite_autoindex_keep_bindings_1", func([]step) (string, []any) {
			return storySQL([]storyRow{{keep: 11, story: tale(7, 2, 1)}, {keep: 12, story: tale(8, 2, 56)}})
		}),
		{"bindings of titles", "keep_bindings_pkey|sqlite_autoindex_keep_bindings_1", rowsOfSQL(2) + lock, []any{11, 12}},
		bulk("open adds move", "keep_dispatches_keep", addsSQL),
		bulk("history moves", "keep_history_title", historySQL),
		{"jobs that waited", "keep_jobs_active|keep_jobs_keep|keep_jobs_latest|keep_jobs_parked", waitingSQL + ` IN (?,?)`, []any{11, 12}},
		{"titles with work", "keep_jobs_active|keep_jobs_keep|keep_jobs_latest", workingSQL + ` IN (?,?)`, []any{11, 12}},
		{"jobs that end", "keep_jobs_active|keep_jobs_keep|keep_jobs_latest", activeSQL + ` IN (?,?)`, []any{11, 12}},
	})
}

// In another provider's order a key does not say its season, so one that is gone from
// it is gone only from a show that is all there. The specials, of which nobody counts
// those of two providers together, keep nothing back but themselves.
func TestGoneFromAnotherOrder(t *testing.T) {
	const now, hour = int64(1_900_000_000_000), int64(3_600_000)
	given := core.RatingKey(core.AllocatedEpisodeBase + 7)
	at := func(id int64, season, episode int) Story {
		return Story{By: core.MetadataTVDB, ID: id, Season: season, Episode: episode}
	}
	for _, tc := range []struct {
		name   string
		key    core.RatingKey
		story  Story
		whole  map[int]bool
		part   bool // some regular season is not all there
		marked bool
	}{
		{"the specials are not counted", ep(5), at(9, 1, 5), map[int]bool{0: false, 1: true, 2: true}, false, true},
		{"by a key that was given out", given, at(9, 1, 5), map[int]bool{0: false, 1: true, 2: true}, false, true},
		{"without a number", ep(5), at(9, 0, 0), map[int]bool{0: false, 1: true}, false, true},
		{"no specials at all", ep(5), at(9, 1, 5), map[int]bool{1: true}, false, true},
		{"another season is not all there", ep(5), at(9, 1, 5), map[int]bool{0: false, 1: true, 2: false}, true, false},
		{"only specials are there", ep(5), at(9, 1, 5), map[int]bool{0: true}, true, false},
		{"a special", ep(5), at(9, 0, 5), map[int]bool{0: false, 1: true, 2: true}, false, false},
		{"a special by its key", core.EpisodeKey(1, 0, 5), at(9, 0, 0), map[int]bool{0: false, 1: true}, false, false},
		{"a special of a season that is counted", ep(5), at(9, 0, 5), map[int]bool{0: true, 1: true}, false, true},
		{"TMDB's special", ep(5), Story{By: core.MetadataTMDB, ID: 9, Episode: 5}, map[int]bool{0: false, 1: true}, false, false},
		{"a special of a third provider", ep(5), Story{By: "anidb", ID: 9, Episode: 5}, map[int]bool{0: false, 1: true}, false, false},
		{"TMDB's episode", ep(5), Story{By: core.MetadataTMDB, ID: 9, Season: 1, Episode: 5}, map[int]bool{0: false, 1: true}, false, true},
	} {
		l := Layout{By: core.MetadataTVDB, Episodes: map[core.RatingKey]Story{ep(1): at(1, 1, 1)}, Whole: tc.whole, All: !tc.part}
		m := keptRow{key: tc.key, story: tc.story, hold: 1, seen: -(now - hour)}.judge(l, l.places(), now)
		if m.to != tc.key || (m.at == now) != tc.marked {
			t.Errorf("%s: at %d, want it marked: %t", tc.name, m.at, tc.marked)
		}
	}
}

// A key that was given out says nothing of its show, and once its episode is gone the
// catalogue does not either: who got it does. What is kept there is marked, or goes to
// where its episode is, as with any other.
func TestGoneFromAGivenKey(t *testing.T) {
	own, _ := core.AllocatedKey(core.KindShow, 3)
	for _, show := range []core.RatingKey{core.ShowKey(1), own} {
		w := newTellWorld(t)
		ctx := t.Context()
		given := core.RatingKey(core.AllocatedEpisodeBase + 7)
		must(w.db.ExecContext(ctx, `INSERT INTO catalog_allocated_child(key,show_key,parent_key,kind,season,episode) VALUES(?,?,0,?,2,3)`, given, show, core.KindEpisode))
		k := w.ready(given, 1, tale(30, 2, 3))
		at := func() (key core.RatingKey, marked bool) {
			key = must(w.s.Get(ctx, k.ID)).TitleKey
			_, marked, err := w.s.About(ctx, k.ID, key)
			check(t, err)
			return key, marked
		}
		episodes := map[core.RatingKey]Story{ep(1): tale(10, 2, 1)}
		w.shows[show] = episodes
		if is := must(w.follower().Store.Keeps(ctx, show)); !is {
			t.Error("the show has nothing that is kept")
		}
		w.twice()
		if key, marked := at(); key != given || !marked {
			t.Errorf("show %d: gone it is at %d, marked %t", show, key, marked)
		}
		service, _ := w.service()
		if is, _, err := service.episodeAt(ctx, given); err != nil || is.Show != show {
			t.Errorf("a press finds show %d, %v", is.Show, err)
		}
		episodes[ep(2)] = tale(30, 2, 2)
		w.check()
		if key, marked := at(); key != ep(2) || marked {
			t.Errorf("show %d: back it is at %d, marked %t", show, key, marked)
		}
	}
}

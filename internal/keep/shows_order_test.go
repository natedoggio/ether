package keep

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// numbered are the keys of season 1 in the other provider's order, each with
// its number there.
func numbered(numbers ...int) map[core.RatingKey]int {
	out := map[core.RatingKey]int{}
	for i, n := range numbers {
		out[sxe(1, i+1)] = n
	}
	return out
}

// has reports whether a keep is there and has a copy.
func (w *showWorld) has(id int64) bool {
	w.t.Helper()
	b := must(w.s.Bindings(w.t.Context(), id))
	return len(b) == 1 && b[0].HoldID != 0
}

// keptFor counts the keeps of an episode, by any of its ids.
func (w *showWorld) keptFor(ids ...string) (n int) {
	w.t.Helper()
	for _, id := range ids {
		var one int
		check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT COUNT(*) FROM keep_bindings WHERE story=?`, id).Scan(&one))
		n += one
	}
	return n
}

// late is the comparison with its second look: what is not right is marked.
func (w *showWorld) late() {
	w.t.Helper()
	w.follow()
	w.clock.db = w.clock.db.Add(SecondLook + time.Minute)
	w.follow()
}

// firstOff lets a first pass keep everything and switches one episode off.
func (w *showWorld) firstOff(off core.RatingKey) {
	w.t.Helper()
	w.pass(20)
	w.choose(off, choiceOff)
	w.pass(20)
}

// between is a store in which something happens before the first query that
// names what.
type between struct {
	querier
	what string
	do   func()
}

func (b *between) before(query string) {
	if do := b.do; do != nil && strings.Contains(query, b.what) {
		b.do = nil
		do()
	}
}

func (b *between) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	b.before(query)
	return b.querier.QueryContext(ctx, query, args...)
}

func (b *between) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	b.before(query)
	return b.querier.QueryRowContext(ctx, query, args...)
}

// reads is the show's store with do between two of its reads.
func (w *showWorld) reads(what string, do func()) *Store {
	st := *w.s
	st.db = &between{querier: w.s.db, what: what, do: do}
	return &st
}

// Another order is chosen while the numbers are on the move: the copy goes to its own
// episode there, and what is off is the other one, whatever key either had.
func TestSwitchWhileNumbersMove(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	w.firstOff(sxe(1, 2))
	w.hold(sxe(1, 1))
	held := w.find(sxe(1, 1)).ID
	w.number(1, 1002, 1001)
	w.pass(20) // before the keep has followed
	w.tvdb(numbered(1, 2), true)
	w.pass(20)
	if !w.has(held) {
		t.Fatal("the copy went with another episode's off")
	}
	w.follow()
	w.pass(20)
	if !w.has(held) || w.byTheShow() != "s1e1" || w.keptFor("tvdb:9001") != 1 || w.said()["tvdb:9002"] != choiceOff {
		t.Errorf("in the end %s, said %v", w.byTheShow(), w.said())
	}
}

// An episode that is in two seasons for a while is judged by the first, and its
// copy goes with neither.
func TestNarrowingWhileListedTwice(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2, 2)
	w.pass(20)
	w.hold(sxe(2, 1))
	held := w.find(sxe(2, 1)).ID
	w.number(1, 1001, 1002, 2001)
	w.edit(Policy{Seasons: []int{1}}, `{"seasons":"all","future":false}`)
	w.pass(20)
	if !w.has(held) {
		t.Fatal("the copy went while its episode was in both seasons")
	}
	w.number(2, 2002)
	w.pass(20)
	w.follow()
	w.pass(20)
	if !w.has(held) || w.keptFor("tmdb:2001") != 1 {
		t.Errorf("in the end %s", w.byTheShow())
	}
}

// A copy that nobody knows the episode of is not taken for the one at its key
// now, when that one is off.
func TestOffDoesNotMeetUnknownCopy(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	w.firstOff(sxe(1, 2))
	w.hold(sxe(1, 1))
	held := w.find(sxe(1, 1)).ID
	w.exec(`UPDATE keep_bindings SET story='',story_number='' WHERE keep_id=?`, held)
	w.number(1, 1002, 1001)
	w.pass(20)
	w.follow() // takes it for the one at its key
	w.pass(20)
	if !w.has(held) {
		t.Fatal("the copy went with another episode's off")
	}
	if must(w.s.wanted(t.Context(), held)) {
		t.Error("work for one that is off")
	}
	w.choose(sxe(1, 1), choiceOff) // once more, now that it is there to see
	if w.has(held) {
		t.Error("its own off did nothing")
	}
}

// In an order without ids an off is for the episode at a key, and a copy that
// was behind when the order was chosen stays beside it.
func TestOffBeforeOrderWithoutIDs(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	w.firstOff(sxe(1, 2))
	w.hold(sxe(1, 1))
	held := w.find(sxe(1, 1)).ID
	w.number(1, 1002, 1001)
	w.pass(20) // before the keep has followed
	w.list.Order.Source = "plugin"
	w.pass(20)
	w.follow()
	w.pass(20)
	if !w.has(held) {
		t.Error("the copy went with another episode's off")
	}
}

// Where nobody has an id the key tells what there is work for, but not what a
// narrowing takes away. The copy goes by its own off, also when it is gone from
// the list.
func TestNarrowingWithoutIDs(t *testing.T) {
	for _, gone := range []bool{false, true} {
		w := newShowWorld(t, Policy{All: true}, 1, 1)
		w.number(1, 0)
		w.pass(20)
		w.hold(sxe(1, 1))
		held := w.find(sxe(1, 1)).ID
		if !must(w.s.wanted(t.Context(), held)) {
			t.Fatal("no work for it")
		}
		w.edit(Policy{Seasons: []int{2}}, `{"seasons":"all","future":false}`)
		w.pass(20)
		if !w.has(held) {
			t.Fatal("the copy went by its key")
		}
		if gone {
			w.number(1)
			w.pass(20)
		}
		w.choose(sxe(1, 1), choiceOff)
		if w.has(held) {
			t.Errorf("gone %t: its own off did nothing", gone)
		}
	}
}

// Another show may have an episode with the same id: what is kept of that one
// keeps it when this show gets another order.
func TestSwitchLeavesOtherShows(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1)
	ctx := t.Context()
	w.pass(20)
	other := must(w.s.add(ctx, Keep{TitleKey: core.EpisodeKey(77, 1, 1), Profile: "SD", story: Story{By: core.MetadataTMDB, ID: 1001}}, owner, ""))
	w.tvdb(numbered(1), true)
	w.pass(20)
	if about, _, err := w.s.About(ctx, other.ID, other.TitleKey); err != nil || about.id() != "tmdb:1001" {
		t.Errorf("the other show's is %q, %v", about.id(), err)
	}
	if w.keptFor("tvdb:9001") != 1 {
		t.Error("its own was not renamed")
	}
}

// A place that is not the episode's first is no reason for work, in a pass as
// for whoever asks.
func TestMarkedWorkAtSecondPlace(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{2}}, 1, 1)
	w.pass(20)
	w.hold(sxe(2, 1))
	k := w.find(sxe(2, 1))
	w.number(1, 1001, 5555)
	w.number(2, 5555)
	w.late()
	w.pass(20)
	if _, marked, err := w.s.About(t.Context(), k.ID, k.TitleKey); err != nil || !marked {
		t.Fatalf("marked %t, %v", marked, err)
	}
	if must(w.s.wanted(t.Context(), k.ID)) {
		t.Error("work for an episode that is in a season nobody wants")
	}
}

// What the show keeps is the show's, also under a key the list has no more and
// that says nothing of a show.
func TestMarkedWorkBesideAllocatedKey(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1)
	other := core.RatingKey(core.AllocatedEpisodeBase + 7)
	w.list.Episodes = append(w.list.Episodes, core.ListedEpisode{Key: other, Season: 1, Episode: 2, IDs: core.IDs{TMDB: 1002}, AirDate: day(1)})
	w.pass(20)
	w.hold(sxe(1, 1), other)
	k := w.find(sxe(1, 1))
	w.number(1, 1002)
	w.pass(20)
	w.late()
	if _, marked, err := w.s.About(t.Context(), k.ID, k.TitleKey); err != nil || !marked {
		t.Fatalf("marked %t, %v", marked, err)
	}
	if must(w.s.wanted(t.Context(), k.ID)) {
		t.Error("a search for an episode that is kept already")
	}
	if w.find(other); w.keptFor("tmdb:1002") != 1 {
		t.Error("kept twice")
	}
}

// An episode that is gone is switched off by its id, also after the order was
// changed, and then its copy goes.
func TestGoneEpisodeOffAfterSwitch(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	w.unproven = map[int64]bool{1001: true}
	w.pass(20)
	w.hold(sxe(1, 1))
	gone := w.find(sxe(1, 1)).ID
	w.number(1, 5555, 1002)
	w.late()
	w.pass(20)
	w.tvdb(numbered(1, 2), true)
	w.pass(20)
	if !w.has(gone) {
		t.Fatal("the copy went by itself")
	}
	must(Service{Store: w.s}.ChooseEpisode(t.Context(), actor(2, "sources.manage"), w.show.TitleKey, sxe(1, 1), "tmdb:1001", false))
	w.pass(20)
	if w.has(gone) {
		t.Error("its own off did nothing")
	}
}

// What a person keeps as well stays one keep when the show lets go of it and
// takes it up again under another order.
func TestOneKeepAfterSwitch(t *testing.T) {
	for _, offFirst := range []bool{false, true} {
		w := newShowWorld(t, Policy{All: true}, 1)
		w.tvdb(numbered(1), true)
		w.pass(20)
		must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, 1), Profile: "HD"}, owner))
		if offFirst {
			w.choose(sxe(1, 1), choiceOff)
			w.pass(20)
		}
		w.tmdb([]int64{1001}, nil)
		w.pass(20)
		w.number(1, 7777, 1001)
		w.pass(20)
		for _, choice := range []string{choiceOff, choiceOn} {
			w.choose(sxe(1, 2), choice)
			w.pass(20)
		}
		w.follow()
		w.pass(20)
		if n := w.keptFor("tmdb:1001", "tvdb:9001"); n != 1 {
			t.Errorf("off before the switch %t: kept %d times", offFirst, n)
		}
	}
}

// The pass and whoever asks for work agree on what is kept already, also when it
// was kept under another order.
func TestMarkedWorkAfterSwitch(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	ctx := t.Context()
	w.tvdb(numbered(1, 2), true)
	w.pass(20)
	w.tmdb([]int64{1001, 1002}, nil)
	w.pass(20)
	w.hold(sxe(1, 1), sxe(1, 2))
	gone := w.find(sxe(1, 1))
	w.exec(`UPDATE keep_bindings SET story='tmdb:1001' WHERE keep_id=?`, gone.ID) // bound under this order
	w.number(1, 1002)
	w.pass(20)
	w.late()
	if _, marked, err := w.s.About(ctx, gone.ID, gone.TitleKey); err != nil || !marked {
		t.Fatalf("marked %t, %v", marked, err)
	}
	if _, err := (Service{Store: w.s}).Act(ctx, actor(2, "sources.manage"), gone.TitleKey, ActionSearch); !errors.Is(err, ErrNotEligible) {
		t.Errorf("a search for an episode that is kept already: %v", err)
	}
}

// Wherever a pass over a switched order stops, what is wanted stays wanted.
func TestSwitchCutAnywhere(t *testing.T) {
	const n = 300
	w := newShowWorld(t, Policy{All: true}, n)
	ctx := t.Context()
	numbers, ids := make([]int, n), make([]int64, n)
	for i := range n {
		numbers[i], ids[i] = i+1, 1001+int64(i)
	}
	w.tvdb(numbered(numbers...), true)
	w.pass(50)
	first, last := w.find(sxe(1, 1)).ID, w.find(sxe(1, n)).ID
	w.tmdb(ids, nil)
	for done := false; !done; {
		var err error
		if _, done, err = w.follower().ReconcileShow(ctx, w.show.ID, w.episodes, 1); err != nil {
			t.Fatal(err)
		}
		for range 20 {
			if !must(w.s.wanted(ctx, first)) || !must(w.s.wanted(ctx, last)) {
				t.Fatal("not wanted in the middle of the pass")
			}
		}
	}
}

// A show that is stopped and kept again between two reads allows nothing that
// neither of its states does.
func TestWantedReadsOneState(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1)
	ctx := t.Context()
	w.pass(20)
	k := w.find(sxe(1, 1))
	w.exec(`INSERT INTO keep_show_choices(show_id,episode,choice) VALUES(?,'tmdb:1001','off')`, w.show.ID)
	pressed := false
	st := w.reads("keep_show_", func() {
		pressed = true
		svc := wishes(w.s)
		must(svc.UnkeepShow(ctx, keeper, w.show.TitleKey))
		must(svc.KeepShow(ctx, keeper, w.show.TitleKey, nil))
	})
	if got, err := st.wanted(ctx, k.ID); got || err != nil || !pressed {
		t.Errorf("wanted %t, pressed again %t, %v", got, pressed, err)
	}
}

// A job that read the catalogue before the order changed, or after it and before
// the show's pass, binds nothing: its file is for an episode of the other order, and
// which one that is in this one the job does not know. It reads again.
func TestBindBesideSwitch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		chosen  string // the episode as the job read it
		passed  bool   // the show's pass came first
		alone   bool   // only a person keeps it
		at, end string
	}{
		{"read before, the pass first", "tmdb:1001", true, false, "tvdb:9001", "tvdb:9001"},
		{"read after, the pass later", "tvdb:9001", false, false, "tmdb:1001", "tvdb:9001"},
		{"read after, a person's alone", "tvdb:9001", false, true, "tmdb:1001", "tvdb:9001"},
	} {
		w := newShowWorld(t, Policy{All: true}, 1)
		ctx := t.Context()
		w.pass(20)
		k := w.find(sxe(1, 1))
		if tc.alone {
			w.exec(`UPDATE keep_reasons SET reason=?,source=? WHERE keep_id=?`, owner.Reason, owner.Source, k.ID)
		}
		w.tvdb(numbered(1), true)
		if tc.passed {
			w.pass(20)
		}
		h := must(w.s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashB}))
		if err := w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f", Story: parseStory(tc.chosen, "s1e1")}); !errors.Is(err, ErrStale) {
			t.Errorf("%s: %v", tc.name, err)
		}
		story := func() string {
			about, _, err := w.s.About(ctx, k.ID, k.TitleKey)
			check(t, err)
			return about.id() + " " + about.number()
		}
		if got := story(); got != tc.at+" " {
			t.Errorf("%s: kept for %s", tc.name, got)
		}
		var told []string
		stop := w.s.OnEvidence(func(_ context.Context, keys []string) { told = append(told, keys...) })
		w.pass(20)
		stop()
		if got := story(); got != tc.end+" " || !tc.alone && slices.Contains(told, EvidenceKeep(k.ID)) != (tc.at != tc.end) {
			t.Errorf("%s: in the end %s, told of %v", tc.name, got, told)
		}
	}
}

// A list written between two reads is seen too, and a show that changes every
// time it is read is neither wanted nor unwanted.
func TestWantedReadsOneList(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	ctx := t.Context()
	w.pass(20)
	k := w.find(sxe(1, 1))
	w.tvdb(numbered(1, 2), true)
	for _, between := range []string{"FROM keep_titles WHERE scope='show'", "FROM keep_members", "FROM keep_show_choices"} {
		if got, err := w.reads(between, func() { w.pass(20) }).wanted(ctx, k.ID); !got || err != nil {
			t.Errorf("before %s: wanted %t, %v", between, got, err)
		}
		if w.list.Order.Source == core.MetadataTVDB {
			w.tmdb([]int64{1001, 1002}, nil)
		} else {
			w.tvdb(numbered(1, 2), true)
		}
	}
	w.pass(20)
	st := *w.s
	reads := 0
	var always func()
	in := &between{querier: w.s.db, what: "FROM keep_members"}
	always = func() {
		reads++
		check(t, w.s.LookAt(ctx, w.show.TitleKey))
		in.do = always
	}
	in.do, st.db = always, in
	if got, err := st.wanted(ctx, k.ID); got || !errors.Is(err, errShowChanges) || errors.Is(err, ErrStale) || reads != 3 {
		t.Errorf("wanted %t after %d reads, %v", got, reads, err)
	}
}

// The key of a kept episode is another one's in the new order, and nobody can tell
// which episode it is there. Its copy stays and is marked, and nothing is bound to it
// or moved to it. Without a copy it goes, and the new order's is kept. Once a proof is
// there, or the first order is back, the mark goes.
func TestSwitchWithoutAProof(t *testing.T) {
	for _, proven := range []bool{false, true} {
		w := newShowWorld(t, Policy{All: true}, 3)
		w.unproven = map[int64]bool{1001: true, 1002: true}
		ctx := t.Context()
		w.pass(20)
		w.choose(sxe(1, 3), choiceOff)
		w.hold(sxe(1, 1))
		held, empty := w.find(sxe(1, 1)), w.find(sxe(1, 2))
		w.tvdb(numbered(1, 2, 3), true)
		all := w.all()
		w.pass(20)
		// Until it is marked the pass does nothing: no job ends, and nothing is let go.
		if !must(w.s.wanted(ctx, held.ID)) || !must(w.s.wanted(ctx, empty.ID)) || w.keptFor("tmdb:1001", "tmdb:1002") != 2 || w.keptFor("tvdb:9001", "tvdb:9002", "tvdb:9003") != 0 {
			t.Errorf("before the second look %s, and was %s", w.all(), all)
		}
		h := must(w.s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashB}))
		if err := w.s.Bind(ctx, Binding{KeepID: held.ID, KeepRevision: held.Revision, TitleKey: held.TitleKey, Revision: must(w.s.Bindings(ctx, held.ID))[0].Revision, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f", Story: parseStory("tvdb:9001", "s1e1")}); !errors.Is(err, ErrStale) {
			t.Errorf("the new order's file was bound: %v", err)
		}
		w.late()
		w.pass(20)
		about, marked, err := w.s.About(ctx, held.ID, held.TitleKey)
		if err != nil || !marked || about.id() != "tmdb:1001" || !w.has(held.ID) {
			t.Errorf("kept for %s, marked %t, %v", about.id(), marked, err)
		}
		if _, err := w.s.Get(ctx, empty.ID); !errors.Is(err, ErrNotFound) || w.keptFor("tvdb:9002") != 1 || w.keptFor("tvdb:9001", "tvdb:9003") != 0 {
			t.Errorf("the one without a copy: %v, kept %s", err, w.byTheShow())
		}
		if said := w.said(); said["tvdb:9003"] != choiceOff {
			t.Errorf("said %v", said)
		}
		want := "tvdb:9001"
		if proven {
			w.unproven = nil
			w.pass(20) // which has all of that compared
			var need string
			if err := w.db.QueryRowContext(ctx, `SELECT job_need FROM keep_bindings WHERE keep_id=?`, held.ID).Scan(&need); err != nil || need != "" {
				t.Errorf("proven, it still says %q, %v", need, err)
			}
		} else {
			want = "tmdb:1001"
			w.tmdb([]int64{1001, 1002, 1003}, nil)
			w.pass(20)
			w.follow()
		}
		w.pass(20)
		if about, marked, err := w.s.About(ctx, held.ID, held.TitleKey); err != nil || marked || about.id() != want || !w.has(held.ID) {
			t.Errorf("proven %t: in the end kept for %s, marked %t, %v", proven, about.id(), marked, err)
		}
		if !must(w.s.wanted(ctx, held.ID)) {
			t.Errorf("proven %t: nobody wants it in the end", proven)
		}
	}
}

// A person may take the very copy that is marked, if nobody could tell whether it is the
// right one: that says it is. Nothing else may, and not the copy of an episode that is
// known to be another.
func TestPickOfAnUnprovenCopy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		by    BoundBy
		same  bool // the show is in the first order still, with another episode at the key
		bound bool
	}{
		{"a pick", BoundByPick, false, true},
		{"a search", BoundByMatch, false, false},
		{"a pick for a known other episode", BoundByPick, true, false},
	} {
		w := newShowWorld(t, Policy{All: true}, 2)
		w.unproven = map[int64]bool{1001: true}
		ctx := t.Context()
		w.pass(20)
		w.hold(sxe(1, 1))
		k := w.find(sxe(1, 1))
		now := "tvdb:9001"
		if tc.same {
			now = "tmdb:1999"
			w.number(1, 1999, 1002)
		} else {
			w.tvdb(numbered(1, 2), true)
			w.pass(20)
		}
		w.late()
		if _, marked, err := w.s.About(ctx, k.ID, k.TitleKey); err != nil || !marked {
			t.Fatalf("%s: marked %t, %v", tc.name, marked, err)
		}
		b := must(w.s.Bindings(ctx, k.ID))[0]
		err := w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: must(w.s.Get(ctx, k.ID)).Revision, TitleKey: k.TitleKey, Revision: b.Revision, HoldID: b.HoldID, FilePath: b.FilePath, BoundBy: tc.by, Story: parseStory(now, "s1e1")})
		if about, marked, e := w.s.About(ctx, k.ID, k.TitleKey); e != nil || (err == nil) != tc.bound || marked == tc.bound || (about.id() == now) != tc.bound {
			t.Errorf("%s: %v; kept for %s, marked %t, %v", tc.name, err, about.id(), marked, e)
		}
	}
}

// Its episode is proven to be at another key, and only cannot go there: that is no copy
// for the one at its key, whoever says so.
func TestPickOfACopyFromElsewhere(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	w.unproven = map[int64]bool{1002: true}
	ctx := t.Context()
	w.pass(20)
	w.hold(sxe(1, 1), sxe(1, 2))
	k := w.find(sxe(1, 1))
	w.tvdb(numbered(1, 2), true)
	w.at(sxe(1, 1)).IDs.TVDB, w.at(sxe(1, 2)).IDs.TVDB = 9002, 9001
	w.pass(20)
	w.late()
	b := must(w.s.Bindings(ctx, k.ID))[0]
	if about, marked, err := w.s.About(ctx, k.ID, sxe(1, 1)); err != nil || !marked || about.id() != "tmdb:1001" {
		t.Fatalf("kept for %s, marked %t, %v", about.id(), marked, err)
	}
	if err := w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: must(w.s.Get(ctx, k.ID)).Revision, TitleKey: sxe(1, 1), Revision: b.Revision, HoldID: b.HoldID, FilePath: b.FilePath, BoundBy: BoundByPick, Story: parseStory("tvdb:9002", "s1e1")}); !errors.Is(err, ErrStale) {
		t.Errorf("the copy of the one next to it was taken: %v", err)
	}
}

// A release that waits to be got for an episode goes along when that gets the new
// order's id, and has its turn; also one that has failed, for it can be tried again. One
// that is for another episode does not. While nobody can tell who the episode is, it stays
// as it is, and ends with the mark.
func TestWaitingPickGoesAlong(t *testing.T) {
	for _, tc := range []struct {
		name, picked, status string
		unproven             bool
		want, after, marked  string
		first                bool // the daily walk comes before the pass
	}{
		{"for it", "tmdb:1001", "waiting", false, "tvdb:9001", "queued", "queued", false},
		{"for it, the walk first", "tmdb:1001", "waiting", false, "tvdb:9001", "queued", "queued", true},
		{"for it, failed", "tmdb:1001", "failed", false, "tvdb:9001", "failed", "failed", false},
		{"for another", "tmdb:1999", "waiting", false, "tmdb:1999", "queued", "queued", false},
		{"no proof", "tmdb:1001", "waiting", true, "tmdb:1001", "waiting", "cancelled", false},
	} {
		w := newShowWorld(t, Policy{All: true}, 2)
		w.unproven = map[int64]bool{1001: tc.unproven}
		ctx := t.Context()
		w.pass(20)
		k := w.find(sxe(1, 1))
		w.hold(sxe(1, 1))
		pick := Pick{Version: 1, Source: "idx", Release: "r", Content: hashB, Target: "t", Episode: tc.picked}
		j := must(w.s.AddJob(ctx, Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobAdd, Reason: ReasonPicked, ResumeRelease: pick.Encode()}))
		w.exec(`UPDATE keep_jobs SET status=?,outcome=?,due_at=? WHERE id=?`, tc.status, tc.status, ms(w.clock.db.Add(6*time.Hour)), j.ID)
		expect := func(name, status string) {
			t.Helper()
			var record, got string
			var due sql.NullInt64
			check(t, w.db.QueryRowContext(ctx, `SELECT resume_release,CASE WHEN status='waiting' AND COALESCE(due_at,0)<=? THEN 'queued' ELSE status END,due_at FROM keep_jobs WHERE id=?`, ms(w.clock.db), j.ID).Scan(&record, &got, &due))
			if p, _ := ParsePick(record); p.Episode != tc.want || p.Release != "r" || got != status {
				t.Errorf("%s, %s: the pick is for %q and %s, due %v", tc.name, name, p.Episode, got, due)
			}
		}
		w.tvdb(numbered(1, 2), true)
		if tc.first {
			w.follow() // it has its new id before the show has the new list
			if !must(w.s.wanted(ctx, k.ID)) {
				t.Errorf("%s: nobody wants it before the pass", tc.name)
			}
		}
		w.pass(20)
		expect("after the pass", tc.after)
		if at, _ := w.lookAt(); tc.unproven != (at <= ms(w.clock.db.Add(SecondLook))) {
			t.Errorf("%s: looked at again in %s", tc.name, time.Duration(at-ms(w.clock.db))*time.Millisecond)
		}
		w.clock.db = w.clock.db.Add(SecondLook + time.Minute)
		w.pass(20)
		expect("an hour later", tc.marked)
	}
}

// A copy that nobody can tell the episode of counts until it is marked, and then not.
func TestProgressOfAnotherOrder(t *testing.T) {
	accounts := map[string]string{"p": "a"}
	for _, proven := range []bool{true, false} {
		w := newShowWorld(t, Policy{All: true}, 2)
		w.unproven = map[int64]bool{1001: !proven}
		ctx := t.Context()
		w.pass(20)
		w.hold(sxe(1, 1))
		k := w.find(sxe(1, 1))
		check(t, w.s.PutRoute(ctx, Route{HoldID: must(w.s.Bindings(ctx, k.ID))[0].HoldID, ProviderID: "p", AccountFP: "a", ItemID: "i", Origin: OriginMatched, Status: RoutePresent, SeenAt: day(1)}))
		expect := func(name string, held int, here bool) {
			t.Helper()
			p := must(w.s.showProgress(ctx, w.show.ID, accounts))
			if got := p.sum(); got.Held != held || got.Wanted != 2 || p.here != here || p.lost {
				t.Errorf("proven %t, %s: %+v, here %t, lost %t", proven, name, got, p.here, p.lost)
			}
		}
		expect("before", 1, true)
		w.tvdb(numbered(1, 2), true)
		w.pass(20)
		expect("after the switch", 1, true)
		w.late()
		expect("an hour later", map[bool]int{true: 1}[proven], proven)
	}
}

// Nobody has to know for more than a day who an episode is in another order: what then has
// no proof is marked, also while the order is not loaded, and the pass goes on. A proof
// that comes later takes the mark off.
func TestOpenForADay(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	w.unproven = map[int64]bool{1001: true}
	ctx := t.Context()
	w.pass(20)
	w.hold(sxe(1, 1), sxe(1, 2))
	k := w.find(sxe(1, 1))
	if held := len(must(w.s.HeldCopies(ctx, []int64{k.ID}))); held != 1 {
		t.Fatalf("%d copies", held)
	}
	w.tvdb(numbered(1, 2, 3), false)
	expect := func(name string, marked bool, kept int, next time.Duration) {
		t.Helper()
		w.pass(20)
		about, is, err := w.s.About(ctx, k.ID, k.TitleKey)
		if err != nil || is != marked || about.id() != "tmdb:1001" || w.keptFor("tvdb:9003") != kept || w.keptFor("tvdb:9002") != 1 {
			t.Errorf("%s: kept for %s, marked %t, %v; %s", name, about.id(), is, err, w.byTheShow())
		}
		if at, _ := w.lookAt(); at != ms(w.clock.db.Add(next)) {
			t.Errorf("%s: looked at again in %s", name, time.Duration(at-ms(w.clock.db))*time.Millisecond)
		}
		if held := len(must(w.s.HeldCopies(ctx, []int64{k.ID}))); held != 0 {
			t.Errorf("%s: something better is looked for", name)
		}
	}
	expect("at first", false, 0, SecondLook)
	w.clock.db = w.clock.db.Add(SecondLook)
	expect("an hour later", false, 0, openMost-SecondLook)
	w.clock.db = w.clock.db.Add(openMost - SecondLook)
	expect("a day later", true, 1, showLookEvery)
	w.unproven = nil
	w.pass(20)
	if about, marked, err := w.s.About(ctx, k.ID, k.TitleKey); err != nil || marked || about.id() != "tvdb:9001" {
		t.Errorf("proven: kept for %s, marked %t, %v", about.id(), marked, err)
	}
}

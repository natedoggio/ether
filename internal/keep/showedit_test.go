package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (w *showWorld) read() showRow {
	w.t.Helper()
	return must(w.s.readShow(w.t.Context(), w.show.ID))
}

// changes counts the wakes of what do does, and by how much it raises the
// show's revision and its looks.
func (w *showWorld) changes(do func()) (woken int, revision, looks int64) {
	w.t.Helper()
	before := w.read()
	defer w.s.OnChange(func(context.Context) { woken++ })()
	do()
	after := w.read()
	return woken, after.revision - before.revision, after.looks - before.looks
}

// A press adds to what somebody wants of a show and never takes anything away; one
// that adds nothing changes nothing. After a stop the show starts anew, also while
// its episodes are still being let go.
func TestPressOnShow(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	first, second := actor(1, "sources.manage"), actor(2, "sources.manage")
	key := core.ShowKey(showNumber)
	k := must(svc.KeepShow(ctx, first, key, &Policy{Seasons: []int{2}}))
	w := &showWorld{t: t, s: s, clock: clock, show: k}
	if sh := w.read(); k.Profile != "tv" || !sh.kept || !reflect.DeepEqual(sh.policy, ShowPolicy{Policy: Policy{Seasons: []int{2}}, Feeds: true, Auto: true}) || len(must(s.DueShows(ctx, 2))) != 1 {
		t.Fatalf("%+v, kept as %+v", k, sh)
	}
	press := func(p Principal, want *Policy, changes bool) {
		t.Helper()
		n := map[bool]int{true: 1}[changes]
		if woken, revision, looks := w.changes(func() { must(svc.KeepShow(ctx, p, key, want)) }); woken != n || revision != int64(n) || looks != int64(n) {
			t.Fatalf("%d wakes, revision +%d, looks +%d, want %d of each", woken, revision, looks, n)
		}
		if w.read().narrowed != nil {
			t.Fatal("a press took something away")
		}
	}
	press(first, &Policy{Seasons: []int{2}}, false)
	press(second, &Policy{Seasons: []int{2}}, true) // one more who wants it
	press(second, &Policy{Seasons: []int{2}}, false)
	press(second, &Policy{Seasons: []int{3}, Specials: true}, true)
	press(first, &Policy{Future: true}, true)
	since := clock.db
	clock.db = clock.db.Add(48 * time.Hour)
	press(second, &Policy{Future: true}, true) // new to them since now, to the show since before
	press(second, &Policy{Future: true}, false)
	if sh := w.read(); !reflect.DeepEqual(sh.policy.Policy, Policy{Seasons: []int{2, 3}, Future: true, Since: since, Specials: true}) {
		t.Fatalf("%+v", sh.policy)
	}
	press(first, nil, true)
	if sh := w.read(); !sh.policy.All || !sh.policy.Specials || !sh.policy.Since.Equal(since) {
		t.Fatalf("%+v", sh.policy)
	}
	must(svc.UnkeepShow(ctx, first, key))
	if sh := w.read(); !reflect.DeepEqual(sh.policy.Policy, Policy{Seasons: []int{2, 3}, Future: true, Since: clock.db, Specials: true}) || sh.narrowed == nil {
		t.Fatalf("what the other one wants: %+v", sh)
	}
	must(svc.UnkeepShow(ctx, second, key))
	again := must(svc.KeepShow(ctx, second, key, &Policy{Seasons: []int{4}}))
	if sh := w.read(); again.ID != k.ID || !sh.kept || !reflect.DeepEqual(sh.policy.Policy, Policy{Seasons: []int{4}}) || !sh.anew {
		t.Fatalf("kept anew %+v", sh)
	}
	wantSaid(t, s, key, "kept owner", "kept owner", "show-changed changed", "show-changed changed", "show-changed changed", "stopped still-kept", "show-changed narrowed", "stopped", "kept owner")
	if _, err := svc.KeepShow(ctx, actor(3, "sources.view"), key, nil); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
}

// What a press after a stop leaves is the same whether the show's end had been
// seen to by then or not, but for the copies it wants, which stay: no choice, no
// profile and no episode of the show as it was. An edit of that show, however
// long it was open, does not meet the new one.
func TestPressAfterStop(t *testing.T) {
	for _, seenTo := range []bool{false, true} {
		w := newShowWorld(t, Policy{Seasons: []int{1}}, 3, 2, 1)
		ctx := t.Context()
		w.pass(20)
		w.choose(sxe(1, 2), choiceOff)
		w.choose(sxe(2, 1), choiceOn)
		w.pass(20)
		w.wants("at first", "s1e1 s1e3 s2e1")
		w.hold(sxe(1, 1), sxe(2, 1))
		svc, p, old := wishes(w.s), actor(1, "sources.manage"), w.read()
		must(svc.UnkeepShow(ctx, keeper, w.show.TitleKey))
		if seenTo {
			w.pass(20)
		}
		again := must(svc.KeepShow(ctx, p, w.show.TitleKey, &Policy{Seasons: []int{1}}))
		// The revisions the old show had, and those it would have had.
		last, want := again.Revision-1, ErrStale
		if seenTo {
			last, want = again.Revision+3, ErrNotFound
		}
		for revision := int64(1); revision <= last; revision++ {
			if _, err := svc.EditShow(ctx, p, old.id, revision, ShowEdit{Policy: &Policy{}}); !errors.Is(err, want) {
				t.Errorf("seen to %t: an old edit at revision %d: %v", seenTo, revision, err)
			}
		}
		w.show = again
		w.pass(20)
		w.wants(fmt.Sprintf("seen to %t", seenTo), "s1e1 s1e2 s1e3")
		if sh := w.read(); sh.profile != "tv" || sh.anew || w.find(sxe(1, 1)).Profile != "tv" {
			t.Errorf("seen to %t: %+v", seenTo, sh)
		}
		if held := must(w.s.Bindings(ctx, w.find(sxe(1, 1)).ID))[0].HoldID != 0; held == seenTo {
			t.Errorf("seen to %t: the wanted copy is there: %t", seenTo, held)
		}
		if said := w.said(); len(said) != 0 {
			t.Errorf("seen to %t: %+v", seenTo, said)
		}
	}
}

// Whether a press needs a profile is known only when it is made: one more
// person on a kept show does not, a show that starts anew does.
func TestPressWithoutProfile(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1)
	ctx := t.Context()
	none := errors.New("no profile")
	svc := Service{Store: w.s, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "", none }}
	p := actor(2, "sources.manage")
	if k, err := svc.KeepShow(ctx, p, w.show.TitleKey, nil); err != nil || k.Profile != "HD" {
		t.Fatalf("%+v, %v", k, err)
	}
	for _, who := range []Principal{keeper, p} {
		must(svc.UnkeepShow(ctx, who, w.show.TitleKey))
	}
	before := w.all()
	if _, err := svc.KeepShow(ctx, p, w.show.TitleKey, nil); !errors.Is(err, none) || w.all() != before {
		t.Fatalf("after the end: %v", err)
	}
	if _, err := svc.KeepShow(ctx, p, core.ShowKey(77), nil); !errors.Is(err, none) {
		t.Fatalf("a new show: %v", err)
	}
}

// An edit is of the show as it was shown, and of what its editor wants. The policy
// before the first one that takes something away is kept until a pass; an edit
// that takes nothing away keeps none.
func TestEditShow(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1, 2}}, 1, 1, 1)
	ctx := t.Context()
	svc, other := Service{Store: w.s}, actor(2, "sources.manage")
	yes, no, sd, none := true, false, "SD", ""
	edit := func(name string, e ShowEdit, changes bool, narrowed *Policy) showRow {
		t.Helper()
		before := w.read()
		k, err := svc.EditShow(ctx, keeper, w.show.ID, before.revision, e)
		sh := w.read()
		if err != nil || k.Revision != sh.revision || (sh.revision != before.revision) != changes || !reflect.DeepEqual(sh.narrowed, narrowed) {
			t.Fatalf("%s: %+v, revision %d after %d, narrowed %+v, %v", name, k, sh.revision, before.revision, sh.narrowed, err)
		}
		return sh
	}
	edit("nothing", ShowEdit{}, false, nil)
	edit("the same", ShowEdit{Policy: &Policy{Seasons: []int{2, 1, 1}}, Feeds: &yes}, false, nil)
	if sh := edit("how it is got", ShowEdit{Feeds: &no, Auto: &no, Profile: &sd}, true, nil); sh.policy.Feeds || sh.policy.Auto || sh.profile != "SD" {
		t.Fatalf("%+v", sh)
	}
	w.clock.db = w.clock.db.Add(time.Hour)
	since := w.clock.db
	edit("what is to come as well", ShowEdit{Policy: &Policy{Seasons: []int{1, 2}, Future: true}}, true, nil)
	w.clock.db = w.clock.db.Add(time.Hour)
	if sh := edit("a season more", ShowEdit{Policy: &Policy{Seasons: []int{1, 2, 3}, Future: true}}, true, nil); !sh.policy.Since.Equal(since) {
		t.Fatalf("new since %v, not %v", sh.policy.Since, since)
	}
	before := &Policy{Seasons: []int{1, 2, 3}, Future: true, Since: since}
	edit("two seasons out", ShowEdit{Policy: &Policy{Seasons: []int{1}, Future: true}}, true, before)
	edit("one in again", ShowEdit{Policy: &Policy{Seasons: []int{1, 3}, Future: true}}, true, before)
	edit("nothing to come", ShowEdit{Policy: &Policy{Seasons: []int{1, 3}}}, true, before)
	w.pass(20)
	edit("after a pass", ShowEdit{Policy: &Policy{Seasons: []int{3}}}, true, &Policy{Seasons: []int{1, 3}})

	revision := w.read().revision
	for _, tc := range []struct {
		name     string
		who      Principal
		id       int64
		revision int64
		e        ShowEdit
		want     error
	}{
		{"as it was before", other, w.show.ID, revision - 1, ShowEdit{Feeds: &yes}, ErrStale},
		{"another show", other, w.show.ID + 77, revision, ShowEdit{Feeds: &yes}, ErrNotFound},
		{"no right", actor(3, "sources.view"), w.show.ID, revision, ShowEdit{Feeds: &yes}, ErrForbidden},
	} {
		if _, err := svc.EditShow(ctx, tc.who, tc.id, tc.revision, tc.e); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if _, err := svc.EditShow(ctx, other, w.show.ID, revision, ShowEdit{Profile: &none}); err == nil {
		t.Error("a show without a profile")
	}
	if _, err := w.s.Update(ctx, must(w.s.Get(ctx, w.show.ID))); err == nil {
		t.Error("a show is changed by another door")
	}
	if w.read().revision != revision {
		t.Error("a refused edit changed it")
	}
}

// Only the last person's stop ends a show; the pass then lets go of it.
func TestStopShow(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	ctx := t.Context()
	svc, other := Service{Store: w.s}, actor(2, "sources.manage")
	must(w.s.keepShow(ctx, w.show, ShowPolicy{}, other.reason(), nil))
	w.pass(20)
	stop := func(p Principal, still bool, n int) {
		t.Helper()
		var kept bool
		if woken, revision, _ := w.changes(func() { kept = must(svc.UnkeepShow(ctx, p, w.show.TitleKey)) }); kept != still || woken != n || revision != int64(n) {
			t.Fatalf("still kept %t, %d wakes, revision +%d", kept, woken, revision)
		}
	}
	stop(keeper, true, 1)
	if _, err := svc.UnkeepShow(ctx, actor(3, "sources.manage"), w.show.TitleKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("someone without a part in it: %v", err)
	}
	stop(other, false, 1)
	if _, err := svc.EditShow(ctx, other, w.show.ID, w.read().revision, ShowEdit{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an edit after the stop: %v", err)
	}
	w.pass(20)
	if left := must(w.s.List(ctx)); len(left) != 0 {
		t.Fatalf("left %+v", left)
	}
}

// An episode's own on or off is for one the show knows. The same word again changes the
// show as well, for it is the last one (say), and is told once.
func TestChooseEpisode(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1}}, 2, 1)
	ctx := t.Context()
	svc, p := Service{Store: w.s}, actor(2, "sources.manage")
	if _, err := svc.ChooseEpisode(ctx, p, w.show.TitleKey, sxe(1, 1), "", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before the first pass: %v", err)
	}
	w.pass(20)
	choose := func(key core.RatingKey, on bool, n int) {
		t.Helper()
		if woken, revision, _ := w.changes(func() { must(svc.ChooseEpisode(ctx, p, w.show.TitleKey, key, "", on)) }); woken != n || revision != int64(n) {
			t.Fatalf("%d wakes, revision +%d, want %d", woken, revision, n)
		}
	}
	w.hold(sxe(1, 1))
	choose(sxe(1, 1), false, 1)
	choose(sxe(1, 1), false, 1)
	var told int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_history WHERE title_key=? AND event=?`, int64(sxe(1, 1)), EventSwitchedOff).Scan(&told))
	if told != 1 {
		t.Errorf("told %d times", told)
	}
	choose(sxe(2, 1), true, 1)
	if w.read().narrowed != nil {
		t.Error("an episode's own choice narrows the show")
	}
	w.pass(20)
	w.wants("chosen", "s1e2 s2e1")
	wantSaid(t, w.s, sxe(1, 1), "kept monitor", "switched-off", "stopped")
	wantSaid(t, w.s, sxe(2, 1), "switched-on", "kept monitor")
	if _, err := svc.ChooseEpisode(ctx, actor(3, "sources.view"), w.show.TitleKey, sxe(1, 1), "", true); !errors.Is(err, ErrForbidden) {
		t.Error(err)
	}
}

// Whatever a preview lists can be switched, by the id and the key it is listed
// with, before a pass has seen it: the preview says so at once, and the pass does it.
func TestChooseEpisodeOfPreview(t *testing.T) {
	learned := func(w *showWorld) {
		w.pass(20)
		w.hold(sxe(1, 1))
		w.list.Episodes = append(w.list.Episodes, core.ListedEpisode{Key: sxe(3, 1), Season: 3, Episode: 1, IDs: core.IDs{TMDB: 3001}, AirDate: day(1)})
		w.list.Seasons = append(w.list.Seasons, core.ListedSeason{Season: 3, Count: 1, Whole: true})
	}
	for _, tc := range []struct {
		name   string
		before func(*showWorld)
	}{
		{"just kept", func(*showWorld) {}},
		{"without ids", func(w *showWorld) {
			for i := range w.list.Episodes {
				w.list.Episodes[i].IDs = core.IDs{}
			}
		}},
		{"a season learned since", learned},
		{"another order since, with something said before", func(w *showWorld) {
			w.pass(20)
			w.hold(sxe(1, 1))
			w.choose(sxe(1, 2), choiceOff)
			w.pass(20)
			w.tvdb(numbered(2, 1, 3), true)
		}},
		{"ids since", func(w *showWorld) {
			ids := make([]core.IDs, len(w.list.Episodes))
			for i := range w.list.Episodes {
				ids[i], w.list.Episodes[i].IDs = w.list.Episodes[i].IDs, core.IDs{}
			}
			w.pass(20)
			w.hold(sxe(1, 1))
			for i := range w.list.Episodes {
				w.list.Episodes[i].IDs = ids[i]
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{Seasons: []int{1}}, 2, 1)
			svc, ctx, key := w.pressed(), t.Context(), w.show.TitleKey
			tc.before(w)
			w.pressed() // the catalogue has what is new
			preview := func() []PreviewEpisode {
				return must(svc.Preview(ctx, keeper, key, &Policy{Seasons: []int{1}}, nil, 1, 100)).Episodes
			}
			listed := preview()
			var want []string
			for _, e := range listed {
				on := e.State == PreviewLeftOut
				if by, err := svc.ChooseEpisode(ctx, keeper, key, e.Key, e.ID, on); err != nil || by {
					t.Fatalf("%d as %q: kept by itself %t, %v", e.Key, e.ID, by, err)
				}
				if on {
					want = append(want, fmt.Sprintf("s%de%d", e.Key.Season(), e.Key.Episode()))
				}
			}
			if held := w.copies(); len(held) != 0 {
				t.Errorf("%v has its copy yet", held)
			}
			agree := func(when string) {
				t.Helper()
				for i, e := range preview() {
					if e.By != ByChoice || (e.State == PreviewLeftOut) == (listed[i].State == PreviewLeftOut) {
						t.Errorf("%s: %d is %s by %s", when, e.Key, e.State, e.By)
					}
				}
			}
			agree("at once")
			w.pass(20)
			agree("after a pass")
			slices.Sort(want)
			w.wants("after a pass", strings.Join(want, " "))
		})
	}
}

// Which episode is meant is told by its id, as of one the show knows; without one
// by its key. One in neither the show's list nor the catalogue's is not found.
func TestChooseEpisodeBeforeAPass(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1}}, 3)
	svc, ctx, key := w.pressed(), t.Context(), w.show.TitleKey
	refused := func(name string, at core.RatingKey, id string) {
		t.Helper()
		before := w.all()
		if _, err := svc.ChooseEpisode(ctx, keeper, key, at, id, false); !errors.Is(err, ErrNotFound) || w.all() != before {
			t.Errorf("%s: %v", name, err)
		}
	}
	refused("no such key", sxe(4, 1), "")
	refused("an id nobody has", sxe(1, 1), "tmdb:5555")
	refused("another provider's id", sxe(1, 1), "tvdb:1001")
	list := w.list
	w.list = core.EpisodeList{Show: key}
	refused("nothing stored", sxe(1, 1), "tmdb:1001")
	w.list = list
	// Somebody keeps the third by itself: it stays, off or not.
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 3), Profile: "HD"}, owner))
	if by, err := svc.ChooseEpisode(ctx, keeper, key, sxe(1, 3), "tmdb:1003", false); err != nil || !by {
		t.Errorf("somebody keeps it by itself: %t, %v", by, err)
	}
	// The first two get each other's number after they were shown.
	w.number(1, 1002, 1001, 1003)
	if by, err := svc.ChooseEpisode(ctx, keeper, key, sxe(1, 1), "tmdb:1001", false); err != nil || by {
		t.Errorf("nobody keeps it by itself: %t, %v", by, err)
	}
	w.pass(20)
	w.wants("the one that was meant is off", "s1e1")
}

// In a show that only lists keep an episode switched on before a pass has seen it is
// that person's own, and switched off it is theirs no more, by whatever id it is kept.
func TestChooseEpisodeOfAListsShowBeforeAPass(t *testing.T) {
	two, three := actor(2, "sources.manage"), actor(3, "sources.manage")
	start := func(t *testing.T) (*showWorld, func(Principal, core.RatingKey, string, bool) bool) {
		w := newShowWorld(t, Policy{Seasons: []int{1}}, 2, 1)
		svc := w.pressed()
		must(w.s.keepShow(t.Context(), w.show, ShowPolicy{Policy: Policy{Seasons: []int{1}}}, Reason{ReasonList, "7"}, nil))
		must(svc.UnkeepShow(t.Context(), keeper, w.show.TitleKey))
		return w, func(p Principal, key core.RatingKey, id string, on bool) bool {
			t.Helper()
			by, err := svc.ChooseEpisode(t.Context(), p, w.show.TitleKey, key, id, on)
			check(t, err)
			return by
		}
	}
	t.Run("just kept", func(t *testing.T) {
		w, choose := start(t)
		choose(two, sxe(2, 1), "tmdb:2001", true)
		choose(three, sxe(2, 1), "tmdb:2001", true)
		choose(two, sxe(1, 1), "tmdb:1001", false)
		if own := must(w.s.Reasons(t.Context(), w.find(sxe(2, 1)).ID)); !slices.Contains(own, two.reason()) || w.keptFor("tmdb:2001") != 1 {
			t.Errorf("kept by %v", own)
		}
		if !choose(two, sxe(2, 1), "tmdb:2001", false) {
			t.Error("another one keeps it by itself")
		}
		if choose(three, sxe(2, 1), "tmdb:2001", false) || w.keptFor("tmdb:2001") != 0 {
			t.Error("nobody keeps it by itself any more")
		}
		w.pass(20)
		w.wants("after a pass", "s1e2")
	})
	t.Run("another order since", func(t *testing.T) {
		w, choose := start(t)
		w.pass(20)
		w.tvdb(numbered(1, 2, 3), true)
		must(w.s.add(t.Context(), Keep{TitleKey: sxe(1, 3), Scope: ScopeTitle, Profile: "HD", story: Story{By: core.MetadataTVDB, ID: 9003}}, two.reason(), "b"))
		choose(two, sxe(1, 3), "tvdb:9003", false)
		if n := w.keptFor("tvdb:9003"); n != 0 {
			t.Errorf("%d kept for it", n)
		}
		w.hold(sxe(1, 1))
		must(w.s.Add(t.Context(), w.find(sxe(1, 1)), three.reason()))
		w.exec(`UPDATE keep_bindings SET story='tvdb:9001' WHERE title_key=?`, sxe(1, 1))
		if !choose(two, sxe(1, 1), "tvdb:9001", false) {
			t.Error("another one keeps it by itself")
		}
		w.pass(20)
		w.wants("after a pass", "s1e2")
	})
}

// Nothing is done for an episode only a show keeps from the moment the show
// does not want it, before any pass: no job is begun or goes on, no add, no
// file selection, no copy bound, whoever brings it, and no search, retry, list
// of candidates or pick. A person who keeps it has all of that.
func TestShowEpisodeWanted(t *testing.T) {
	manager := actor(2, "sources.manage")
	for _, cause := range []struct {
		name   string
		change func(*showWorld)
		wanted bool
	}{
		{"wanted", func(*showWorld) {}, true},
		{"stopped", func(w *showWorld) {
			must(Service{Store: w.s}.UnkeepShow(w.t.Context(), keeper, w.show.TitleKey))
		}, false},
		{"its season taken out", func(w *showWorld) {
			must(Service{Store: w.s}.EditShow(w.t.Context(), keeper, w.show.ID, w.read().revision, ShowEdit{Policy: &Policy{Seasons: []int{2}}}))
		}, false},
		{"off since before it was kept", func(w *showWorld) {
			w.exec(`INSERT INTO keep_show_choices(show_id,episode,choice) VALUES(?,'tmdb:1001','off')`, w.show.ID)
		}, false},
		{"its own off", func(w *showWorld) { // its keep is gone at once
			must(Service{Store: w.s}.ChooseEpisode(w.t.Context(), manager, w.show.TitleKey, sxe(1, 1), "", false))
		}, false},
		{"left the catalogue", func(w *showWorld) { w.exec(`DELETE FROM keep_members WHERE title_key=?`, sxe(1, 1)) }, false},
		{"the show gone", func(w *showWorld) { w.exec(`DELETE FROM keep_titles WHERE id=?`, w.show.ID) }, false},
		{"stopped, and a person's", func(w *showWorld) {
			w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,0)`, w.find(sxe(1, 1)).ID, owner.Reason, owner.Source)
			must(Service{Store: w.s}.UnkeepShow(w.t.Context(), keeper, w.show.TitleKey))
		}, true},
	} {
		for _, door := range []struct {
			name    string
			refused error
			before  func(*showWorld) func() error // set up while it was wanted; what is tried after
		}{
			{"add", ErrStale, func(w *showWorld) func() error {
				j := w.running()
				return func() error { _, err := w.s.BeginDispatch(w.t.Context(), dispatchFor(j, "acct", hashA)); return err }
			}},
			{"file selection", ErrStale, func(w *showWorld) func() error {
				d := must(w.s.BeginDispatch(w.t.Context(), dispatchFor(w.running(), "acct", hashA)))
				return func() error { _, err := w.s.BindSelection(w.t.Context(), d.ID, "T1", []string{"1"}); return err }
			}},
			{"claim of a job", ErrStale, func(w *showWorld) func() error {
				j := must(w.s.AddJob(w.t.Context(), Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobAdd}))
				return func() error {
					out, err := w.s.Advance(w.t.Context(), j, "a", 0, func(_ *Store, j Job, now time.Time, valid bool) (Job, error) {
						if j.Status = JobCancelled; valid {
							j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", now.Add(time.Minute)
						}
						return j, nil
					})
					if err == nil && out.Status == JobCancelled {
						err = ErrStale
					}
					return err
				}
			}},
			{"job at work", ErrStale, func(w *showWorld) func() error {
				j := w.running()
				return func() error { return w.s.CheckLease(w.t.Context(), j) }
			}},
			{"copy of its own add", ErrStale, func(w *showWorld) func() error {
				j := w.running()
				d := must(w.s.BeginDispatch(w.t.Context(), dispatchFor(j, "acct", hashA)))
				return func() error {
					out, err := w.s.SettleDispatch(w.t.Context(), inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}, func(j Job, _ Settled, _ time.Time) (Job, error) {
						j.Status, j.OwnerNode, j.LeaseUntil = JobDone, "", time.Time{}
						return j, nil
					})
					if err == nil && !out.Bound {
						err = ErrStale // settled without the copy (TestSettlementOfUnwanted)
					}
					return err
				}
			}},
			{"bind", ErrStale, func(w *showWorld) func() error {
				k := w.find(sxe(1, 1))
				h := must(w.s.PutHold(w.t.Context(), Hold{Protocol: "torrent", ContentKey: hashB}))
				return func() error {
					return w.s.Bind(w.t.Context(), Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f"})
				}
			}},
			{"search", ErrNotEligible, func(w *showWorld) func() error {
				return func() error {
					_, err := Service{Store: w.s}.Act(w.t.Context(), manager, sxe(1, 1), ActionSearch)
					return err
				}
			}},
			{"retry", ErrNotEligible, func(w *showWorld) func() error {
				must(w.s.AddJob(w.t.Context(), Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobAdd, Status: JobParked, Outcome: JobNoRelease, WaitUntil: w.clock.db.Add(6 * time.Hour)}))
				return func() error {
					_, err := Service{Store: w.s}.Act(w.t.Context(), manager, sxe(1, 1), ActionRetry)
					return err
				}
			}},
			{"list of candidates", ErrNotEligible, func(w *showWorld) func() error {
				return func() error {
					searched := false
					_, err := Service{Store: w.s,
						CatalogTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
							return &core.Title{Key: key, Title: "Episode", Released: testEpoch.AddDate(-1, 0, 0)}, nil
						},
						HeldOn: func(context.Context) (map[string][]Place, bool) { return nil, true },
						Review: func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
							searched = true
							return core.KeepReview{}, nil
						}}.SearchCandidates(w.t.Context(), manager, sxe(1, 1))
					if searched && err != nil {
						w.t.Error("refused after the search")
					}
					return err
				}
			}},
			{"pick", ErrNotEligible, func(w *showWorld) func() error {
				return func() error {
					// Without a list no token is current: that is all a wanted one lacks.
					_, err := Service{Store: w.s}.Pick(w.t.Context(), manager, sxe(1, 1), "token")
					if errors.Is(err, ErrChoiceStale) {
						err = nil
					}
					return err
				}
			}},
		} {
			t.Run(cause.name+", "+door.name, func(t *testing.T) {
				w := newShowWorld(t, Policy{All: true}, 1, 1)
				must(w.db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
				w.pass(20)
				try := door.before(w)
				cause.change(w)
				want := door.refused
				if cause.wanted {
					want = nil
				}
				if _, err := w.s.Find(t.Context(), sxe(1, 1), ScopeTitle, AutoSlot); errors.Is(err, ErrNotFound) {
					// A selection is asked for by a job, which is gone too (CheckLease).
					if err := try(); err == nil && door.name != "file selection" {
						t.Fatal("not refused")
					}
					return
				}
				if err := try(); !errors.Is(err, want) || want == nil && err != nil {
					t.Fatalf("%v, want %v", err, want)
				}
			})
		}
	}
}

// running is a job at work on the first episode.
func (w *showWorld) running() Job {
	w.t.Helper()
	return must(w.s.AddJob(w.t.Context(), Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobAdd, Status: JobRunning, OwnerNode: "a", LeaseUntil: w.clock.db.Add(90 * time.Second)}))
}

// The answer of an add that was sent is recorded also when the show does not
// want the episode any more, by its owner and by the leader. Nothing is bound or
// handed on, what is on its way is not followed, and the job ends. Only an add
// nobody has an answer for yet stays open.
func TestSettlementOfUnwanted(t *testing.T) {
	at := testEpoch.Add(DispatchSendBound + DispatchReadAfter + time.Second)
	receipt := func(outcome ReceiptOutcome, item string) func(Dispatch) Settlement {
		return func(Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: outcome, ItemID: item}} }
	}
	reading := func(item ItemState) func(Dispatch) Settlement {
		return func(d Dispatch) Settlement {
			return Settlement{Claim: strongClaim(d, "T1"), Reading: complete(at, item, "T1"), CanResume: true}
		}
	}
	for _, tc := range []struct {
		name  string
		owner bool // settled by the job itself
		in    func(Dispatch) Settlement
		adds  int
		open  bool
	}{
		{"refused", true, receipt(ReceiptRejected, ""), 1, false},
		{"never sent", true, receipt(ReceiptUnsent, ""), 0, false},
		{"there", true, func(d Dispatch) Settlement {
			return Settlement{Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}
		}, 1, false},
		{"on its way", true, receipt(ReceiptPending, "T1"), 1, false},
		{"no answer", true, receipt(ReceiptUncertain, ""), 0, true},
		{"read as there", false, reading(ItemUsable), 1, false},
		{"read as on its way", false, reading(ItemTransfer), 1, false},
		{"read as waiting for its files", false, reading(ItemSelect), 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{All: true}, 1, 1)
			ctx := t.Context()
			w.pass(20)
			j := w.running()
			d := must(w.s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
			by := inline(j)
			w.edit(Policy{Seasons: []int{2}}, "")
			if !tc.owner {
				by = leader
				w.exec(`UPDATE keep_jobs SET status='waiting',owner_node='',lease_until=0,wait_until=? WHERE id=?`, ms(at.Add(time.Hour)), j.ID)
				w.clock.db = at
			}
			in := tc.in(d)
			in.DispatchID = d.ID
			out, err := w.s.SettleDispatch(ctx, by, in, park)
			if err != nil || out.Bound || out.Adopt {
				t.Fatalf("%+v, %v", out, err)
			}
			if got := must(w.s.Job(ctx, j.ID)); got.Status != JobCancelled || got.Adds != tc.adds {
				t.Errorf("job %+v", got)
			}
			if row, open := openRow(t, w.db, d.ID); open != tc.open {
				t.Errorf("open %t: %+v", open, row)
			}
			if b := must(w.s.Bindings(ctx, w.find(sxe(1, 1)).ID)); b[0].HoldID != 0 {
				t.Errorf("bound %+v", b)
			}
		})
	}
}

// A new show wakes the runner of every server, and a rolled-back press none.
func TestPressOnShowIsTold(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	told := 0
	defer s.OnChangeTx(func(context.Context, *sql.Tx) error { told++; return nil })()
	k := must(s.keepShow(ctx, Keep{TitleKey: core.ShowKey(1), Profile: "HD"}, ShowPolicy{Policy: Policy{All: true}}, owner, nil))
	if told != 1 || k.Revision == 0 {
		t.Fatalf("told %d times of %+v", told, k)
	}
	must(s.keepShow(ctx, Keep{TitleKey: core.ShowKey(1), Profile: "HD"}, ShowPolicy{Policy: Policy{All: true}}, owner, nil))
	if told != 1 {
		t.Fatalf("told %d times", told)
	}
}

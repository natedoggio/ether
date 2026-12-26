package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// reading has the world's source answer with these titles, read anew at mark, and the
// list go by it.
func (w *listsWorld) reading(stamp ListStamp, titles ...core.RatingKey) {
	w.t.Helper()
	w.stamp = stamp
	w.read(titles...)
}

// Only what is added from now on: what the list has until it is settled is left alone,
// and so is what another account brings.
func TestListFromNowOn(t *testing.T) {
	a, late, added, theirs, last := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4), core.MovieKey(5)
	mark := func(source, at string) ListStamp { return ListStamp{source: at} }
	w := newListsWorld(t, ListChoice{Now: true})
	w.reading(mark("x", "1"), a)
	w.is("then", map[core.RatingKey]ListState{a: ListBefore})
	// Matched late: it is there at the reading that settles the list.
	w.reading(mark("x", "2"), a, late)
	w.is("then", map[core.RatingKey]ListState{a: ListBefore, late: ListBefore})
	w.reading(mark("x", "2"), added, a, late)
	w.is("then", map[core.RatingKey]ListState{a: ListBefore, late: ListBefore, added: ListKept})

	// Gone for good, and added again.
	for i, at := range []string{"3", "4", "5"} {
		if i > 0 {
			w.clock.db = w.clock.db.Add(37 * time.Hour)
		}
		w.reading(mark("x", at), added, late)
	}
	w.is("then", map[core.RatingKey]ListState{late: ListBefore, added: ListKept})
	w.reading(mark("x", "5"), a, added, late)
	w.is("then", map[core.RatingKey]ListState{a: ListKept, late: ListBefore, added: ListKept})

	// Another account: what it has was not added, until that is read anew.
	w.reading(mark("y", "1"), a, added, late, theirs)
	w.is("then", map[core.RatingKey]ListState{a: ListKept, late: ListBefore, added: ListKept, theirs: ListBefore})
	w.reading(mark("y", "2"), a, added, late, theirs)
	w.reading(mark("y", "2"), a, added, late, theirs, last)
	w.is("then", map[core.RatingKey]ListState{a: ListKept, late: ListBefore, added: ListKept, theirs: ListBefore, last: ListKept})

	// Everything after all: no question, that is what was chosen.
	must(w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "a:1"}))
	w.feed()
	w.is("then", map[core.RatingKey]ListState{a: ListKept, late: ListKept, added: ListKept, theirs: ListKept, last: ListKept})
}

// From everything to what is added: what is kept stays, what waits was there before.
func TestListFromNowOnLater(t *testing.T) {
	kept, waits, added := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	w := newListsWorld(t, ListChoice{First: 1}, kept, waits)
	w.svc.ReadSource = w.feeder.Read
	w.feed()
	w.is("the first one", map[core.RatingKey]ListState{kept: ListKept, waits: ListBeyond})
	must(w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "a:1", Now: true}))
	w.is("at once", map[core.RatingKey]ListState{kept: ListKept, waits: ListBefore})
	w.read(kept, waits, added)
	w.is("then", map[core.RatingKey]ListState{kept: ListKept, waits: ListBefore, added: ListKept})
}

// Off and on again "from now on": what is held of it is wanted again only once it was
// gone and is added again, by three readings over 72 hours. It makes no difference
// whether the leader had seen to what left before the list was on again.
func TestLeftFromNowOn(t *testing.T) {
	ctx := t.Context()
	held, never := core.MovieKey(1), core.MovieKey(2)
	for _, seen := range []bool{true, false} {
		w := newListsWorld(t, ListChoice{}, held, never)
		w.svc.ReadSource = w.feeder.Read
		w.stamp = ListStamp{"x": "0"}
		w.feed()
		w.hold(held)
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
		if seen {
			w.feed()
		}
		l := must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
		w.feed()
		before := map[core.RatingKey]ListState{held: ListLeft, never: ListBefore}
		w.is(fmt.Sprint("on again, seen to: ", seen), before)
		if l.Titles[ListKept] != 0 {
			t.Errorf("the answer says %v", l.Titles)
		}
		mark := 0
		reading := func(after time.Duration, titles ...core.RatingKey) {
			t.Helper()
			mark++
			w.clock.db = w.clock.db.Add(after)
			w.reading(ListStamp{"x": fmt.Sprint(mark)}, titles...)
		}
		reading(time.Hour, held, never)
		reading(time.Hour) // empty once
		reading(time.Hour, held, never)
		w.is("missing once", before)
		for range 3 {
			reading(30*time.Hour, other)
		}
		w.is("missing for 60 hours", before)
		reading(20*time.Hour, other)
		w.is("gone", map[core.RatingKey]ListState{held: ListLeft})
		reading(time.Hour, held, never, other)
		w.is("added again", map[core.RatingKey]ListState{held: ListKept, never: ListKept})
	}
}

// A held title that waits to be kept again when the list changes to "from now on" stays
// one that left, so that it can be let go of.
func TestWaitingLeftFromNowOn(t *testing.T) {
	ctx := t.Context()
	held := core.MovieKey(1)
	w := newListsWorld(t, ListChoice{}, held)
	w.svc.ReadSource = w.feeder.Read
	w.feed()
	w.hold(held)
	check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	w.feed()
	w.addsOn = false
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
	w.is("on again, no room", map[core.RatingKey]ListState{held: ListWaiting})
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
	w.is("from now on", map[core.RatingKey]ListState{held: ListLeft})
	if n := must(w.svc.LetGoOfLeft(ctx, keeper, w.list.ID, 1)); n != 1 {
		t.Errorf("let go of %d", n)
	}
	w.addsOn = true
	w.read(held)
	w.is("let go of", map[core.RatingKey]ListState{held: ListBefore})
	if _, err := w.svc.LetGoOfLeft(ctx, keeper, 99, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("a list that does not exist: %v", err)
	}
}

// What is let go of is what was seen: with more it is nothing, and what leaves the list
// while it goes on stays.
func TestLetGoOfWhatWasSeen(t *testing.T) {
	first, second, third := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	for _, c := range []struct {
		name   string
		seen   int
		breaks bool // after the first title, and another title leaves then
		n      int
		want   error
		stay   []core.RatingKey
	}{
		{"as many", 2, false, 2, nil, nil},
		{"fewer than were seen", 5, false, 2, nil, nil},
		{"more than were seen", 1, false, 0, ErrListChanged, []core.RatingKey{first, second}},
		{"none were seen", 0, false, 0, ErrListChanged, []core.RatingKey{first, second}},
		{"a failure half way", 2, true, 1, context.Canceled, []core.RatingKey{second, third}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{}, first, second, third)
			w.feed()
			for _, key := range []core.RatingKey{first, second, third} {
				w.hold(key)
			}
			check(t, w.svc.SwitchOffList(t.Context(), keeper, w.list.ID))
			w.feed()
			is := func(what string, left ...core.RatingKey) {
				t.Helper()
				want := map[core.RatingKey]ListState{}
				for _, key := range left {
					want[key] = ListLeft
				}
				got := w.states()
				maps.DeleteFunc(got, func(_ core.RatingKey, s ListState) bool { return s == ListLeaving })
				if !maps.Equal(got, want) {
					t.Errorf("%s: %v, want %v", what, got, want)
				}
			}
			is("off", first, second, third)
			w.exec(`UPDATE keep_list_titles SET state=? WHERE title_key=?`, ListLeaving, third)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.breaks {
				once := sync.OnceFunc(func() {
					w.exec(`UPDATE keep_list_titles SET state=? WHERE title_key=?`, ListLeft, third)
					cancel()
				})
				w.s.OnChange(func(context.Context) { once() })
			}
			n, err := w.svc.LetGoOfLeft(ctx, keeper, w.list.ID, c.seen)
			if n != c.n || !errors.Is(err, c.want) {
				t.Errorf("let go of %d, %v", n, err)
			}
			is("then", c.stay...)
			if !c.breaks {
				return
			}
			// Two are left again, one of them another one: as many as were seen.
			if n := must(w.svc.LetGoOfLeft(t.Context(), keeper, w.list.ID, c.seen)); n != 2 {
				t.Errorf("the second time %d", n)
			}
			is("the second time")
		})
	}
}

// What a person says yes to with a choice is what it was checked with. A film added a
// moment later was added, and so many that they ask do ask.
func TestChoiceTakesItsReading(t *testing.T) {
	ctx := t.Context()
	was, added := core.MovieKey(1), core.MovieKey(2)
	w := newListsWorld(t, ListChoice{})
	w.has = []core.RatingKey{was}
	w.svc.ReadSource = func(ctx context.Context, source string) (ListReading, error) {
		defer func() { w.has = append(w.has, added) }() // a click before the leader reads it
		return own(w.has...), nil
	}
	check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
	w.feed()
	w.is("from now on", map[core.RatingKey]ListState{was: ListBefore, added: ListKept})

	// To everything, of a list with a question: who saw all of it is not asked again.
	w = newListsWorld(t, ListChoice{Now: true}, films(1, 5)...)
	w.svc.ReadSource = w.feeder.Read
	w.feed()
	w.read(films(1, 35)...)
	if n := w.now().Titles; n[ListAsking] != 30 || n[ListBefore] != 5 {
		t.Fatalf("added at once: %v", n)
	}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true, Shows: &Policy{Future: true}}))
	if n := w.now().Titles; n[ListAsking] != 30 {
		t.Errorf("the same choice with less of a show: %v", n)
	}
	seen := 35
	l := must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Seen: &seen}))
	if l.Titles[ListWaiting] != 35 || l.Titles[ListAsking] != 0 || l.Had != 35 {
		t.Errorf("everything: %+v", l)
	}
	w.feed()
	w.read(films(1, 36)...)
	if n := w.now().Titles; n[ListAsking] != 0 {
		t.Errorf("then one more: %v", n)
	}
}

// A yes is not forgotten when the list begins again with another account before the
// titles had their turn, nor is the question.
func TestYesSurvivesAnotherAccount(t *testing.T) {
	was, added := films(1, 5), films(100, 30)
	w := newListsWorld(t, ListChoice{Now: true})
	mark := func(source, at string) ListStamp { return ListStamp{source: at} }
	w.reading(mark("x", "1"), was...)
	w.reading(mark("x", "2"), was...)
	w.addsOn = false
	w.reading(mark("x", "3"), append(was, added...)...)
	w.reading(mark("y", "1"), append(was, added...)...)
	if n := w.now().Titles; n[ListAsking] != 30 || n[ListBefore] != 5 {
		t.Fatalf("asks: %v", n)
	}
	check(t, w.svc.AnswerList(t.Context(), keeper, w.list.ID, w.now().Revision, true))
	w.reading(mark("x", "4"), append(was, added...)...)
	if n := w.now().Titles; n[ListWaiting] != 30 || n[ListBefore] != 5 {
		t.Errorf("after a yes and another account: %v", n)
	}
}

// A list whose source is gone goes off as if a person switched it off. One whose source
// cannot be read stays on.
func TestListOfNothingGoesOff(t *testing.T) {
	ctx := t.Context()
	held, never := core.MovieKey(1), core.MovieKey(2)
	w := newListsWorld(t, ListChoice{}, held, never)
	w.svc.ReadSource = w.feeder.Read
	w.feed()
	w.hold(held)
	look := func(err error) {
		t.Helper()
		w.failed = err
		check(t, w.s.LookAtList(ctx, "a:1"))
		for did := true; did; {
			did, _, _ = w.feeder.Next(ctx)
		}
	}
	look(fmt.Errorf("%w: not built", ErrListUnread))
	if l := w.now(); !l.On || l.Trouble != ListUnread {
		t.Errorf("a source that cannot be read: %+v", l)
	}
	// Meanwhile less of it can be chosen, but not what is added from now on.
	w.svc.ListNeeds = nil
	if l := must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", First: 1})); l.First != 1 {
		t.Errorf("%+v", l)
	}
	if _, err := w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}); !errors.Is(err, ErrListUnread) {
		t.Errorf("from now on: %v", err)
	}
	look(ErrListGone)
	if l := w.now(); l.On || l.Trouble != ListFine {
		t.Errorf("a source that is gone: %+v", l)
	}
	w.is("gone", map[core.RatingKey]ListState{held: ListLeft})
	w.svc.ListNeeds = nothingMissing
	if _, err := w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}); !errors.Is(err, ErrListGone) || w.now().On {
		t.Errorf("switched on again: %v", err)
	}
}

// "From now on" with an account that was read before: what a person confirms is the
// beginning, and what its next snapshot brings was added. What another account brings
// that is linked later was not, until that is read anew.
func TestConfirmedIsTheBeginning(t *testing.T) {
	ctx := t.Context()
	was, added, theirs, last := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)
	mark := func(source, at string) ListStamp { return ListStamp{source: at} }
	w := newListsWorld(t, ListChoice{})
	settled := true
	read := w.feeder.Read
	w.feeder.Read = func(ctx context.Context, source string) (ListReading, error) {
		in, err := read(ctx, source)
		in.Settled = settled
		return in, err
	}
	w.svc.ReadSource = w.feeder.Read
	begin := func() {
		t.Helper()
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
		w.feed()
		w.exec(`DELETE FROM keep_list_titles`)
		w.has, w.stamp = []core.RatingKey{was}, mark("x", "1")
		must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
	}
	begin()
	if w.now().SettledAt.IsZero() {
		t.Error("still at its beginning")
	}
	w.reading(mark("x", "2"), was, added)
	w.is("the first snapshot after it", map[core.RatingKey]ListState{was: ListBefore, added: ListKept})
	w.reading(mark("y", "1"), was, added)
	w.reading(mark("y", "2"), was, added, theirs)
	w.is("another account", map[core.RatingKey]ListState{was: ListBefore, added: ListKept, theirs: ListBefore})
	w.reading(mark("y", "3"), was, added, theirs, last)
	w.is("and what is added to it", map[core.RatingKey]ListState{was: ListBefore, added: ListKept, theirs: ListBefore, last: ListKept})

	// Where something is gathered still, the next new reading ends the beginning.
	settled = false
	begin()
	w.reading(mark("x", "2"), was, theirs)
	w.is("matched late", map[core.RatingKey]ListState{was: ListBefore, theirs: ListBefore})
	w.reading(mark("x", "3"), was, theirs, last)
	w.is("then added", map[core.RatingKey]ListState{was: ListBefore, theirs: ListBefore, last: ListKept})
}

// Two people with the same page: the second one's choice does not undo the first's.
func TestListChoiceRevision(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, core.MovieKey(1))
	none, seen := int64(0), w.now().Revision
	choose := func(source string, revision int64) error {
		_, err := w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: source, First: 2, Revision: &revision})
		return err
	}
	check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	for _, old := range []int64{none, seen} {
		if err := choose("a:1", old); !errors.Is(err, ErrStale) || w.now().On {
			t.Errorf("revision %d: %v", old, err)
		}
	}
	check(t, choose("a:1", w.now().Revision))
	check(t, choose("b:1", none))
}

// Another viewer's watchlist is for who may manage viewers.
func TestOtherViewersList(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, core.MovieKey(1))
	w.svc.ReadSource = w.feeder.Read
	w.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) { return w.showWorld.list, nil }
	w.svc.ViewerOf = func(source string) int64 { return map[string]int64{"a:1": 5}[source] }
	w.svc.MayTarget = func(context.Context, int64, bool) bool { return true }
	for _, c := range []struct {
		who    Principal
		source string
		want   error // of what is done by the source
		byID   error // and to the list by its ID: one that nobody may see is not there
	}{
		{actor(5, "sources.manage"), "a:1", nil, nil},
		{actor(6, "sources.manage"), "a:1", ErrOtherViewer, ErrNotFound},
		{actor(6, "sources.manage", "viewers.view"), "a:1", ErrOtherViewer, ErrNotFound},
		{actor(6, "sources.manage", "viewers.manage"), "a:1", ErrOtherViewer, ErrNotFound},
		{actor(6, "sources.manage", "viewers.view", "library.view"), "a:1", ErrOtherViewer, ErrOtherViewer},
		{actor(6, "sources.manage", "viewers.manage", "library.view"), "a:1", nil, nil},
		{actor(6, "sources.manage"), "b:1", nil, nil},
		{Principal{ID: 1, Owner: true}, "a:1", nil, nil},
		{actor(5, "viewers.manage"), "a:1", ErrForbidden, ErrForbidden},
	} {
		if _, err := w.svc.PreviewList(t.Context(), c.who, ListChoice{Source: c.source}); !errors.Is(err, c.want) {
			t.Errorf("%+v previews %s: %v", c.who, c.source, err)
		}
		if _, err := w.svc.SwitchOnList(t.Context(), c.who, ListChoice{Source: c.source}); !errors.Is(err, c.want) {
			t.Errorf("%+v switches %s on: %v", c.who, c.source, err)
		}
		l, err := w.s.ListAt(t.Context(), c.source)
		if err != nil {
			continue // never switched on
		}
		for what, do := range map[string]func() error{
			"answers":    func() error { return w.svc.AnswerList(t.Context(), c.who, l.ID, l.Revision, true) },
			"lets go of": func() error { _, err := w.svc.LetGoOfLeft(t.Context(), c.who, l.ID, 1); return err },
			"allows again": func() error {
				check(t, w.s.writeListed(t.Context(), l.ID, []titleOnList{{key: other, state: ListStopped}}, nil))
				return w.svc.AllowAgain(t.Context(), c.who, l.ID, other)
			},
		} {
			if err := do(); !errors.Is(err, c.byID) {
				t.Errorf("%+v %s %s: %v", c.who, what, c.source, err)
			}
		}
		if err := w.svc.SwitchOffList(t.Context(), c.who, l.ID); !errors.Is(err, c.byID) {
			t.Errorf("%+v switches %s off: %v", c.who, c.source, err)
		}
	}
}

// An account that was never read: what is added to it, and which are the first titles,
// cannot be told, and the list says so.
func TestListNeverRead(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{})
	w.svc.ReadSource, w.svc.Episodes = w.feeder.Read, func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	trouble := func() ListTrouble { return must(w.svc.Lists(ctx, keeper))[0].Trouble }
	w.reading(ListStamp{"x": "1", "y": ""}, core.MovieKey(1))
	if got := trouble(); got != ListNeverRead {
		t.Errorf("trouble %q", got)
	}
	for _, c := range []ListChoice{{Source: "a:1", Now: true}, {Source: "a:1", First: 1}} {
		if _, err := w.svc.SwitchOnList(ctx, keeper, c); !errors.Is(err, ErrListNeverRead) {
			t.Errorf("%+v: %v", c, err)
		}
		if _, err := w.svc.PreviewList(ctx, keeper, c); !errors.Is(err, ErrListNeverRead) {
			t.Errorf("the preview of %+v: %v", c, err)
		}
	}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
	w.reading(ListStamp{"x": "1", "y": "1"}, core.MovieKey(1))
	if got := trouble(); got != ListFine {
		t.Errorf("once it was read: %q", got)
	}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", First: 1}))
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
	if _, err := w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true, First: 3}); err == nil {
		t.Error("the first ones from now on")
	}
}

// Somebody's own list, "from now on": the film added a minute later was added.
func TestOwnListFromNowOn(t *testing.T) {
	was, added := core.MovieKey(1), core.MovieKey(2)
	w := newListsWorld(t, ListChoice{Now: true}, was)
	w.feed()
	w.is("at first", map[core.RatingKey]ListState{was: ListBefore})
	w.read(was, added)
	w.is("a minute later", map[core.RatingKey]ListState{was: ListBefore, added: ListKept})
}

// What a confirmed beginning does not have is added when it comes, whatever the leader
// has seen to by then.
func TestNotThereAtTheBeginning(t *testing.T) {
	ctx := t.Context()
	held, never := core.MovieKey(1), core.MovieKey(2)
	for _, seen := range []bool{true, false} {
		w := newListsWorld(t, ListChoice{}, held, never)
		w.svc.ReadSource = w.feeder.Read
		w.feed()
		w.hold(held)
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
		if seen {
			w.feed()
		}
		w.has = []core.RatingKey{other}
		must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
		w.feed()
		w.is(fmt.Sprint("without them, seen to: ", seen), map[core.RatingKey]ListState{held: ListLeft})
		w.has = []core.RatingKey{other, held, never}
		check(t, w.s.LookAtList(ctx, "a:1"))
		w.feed()
		w.is(fmt.Sprint("added, seen to: ", seen), map[core.RatingKey]ListState{held: ListKept, never: ListKept})
	}
}

// What a confirmed beginning does not have can be behind what was read of a longer list:
// then it was on it before, and is no addition when it moves up.
func TestNotReadAtTheBeginning(t *testing.T) {
	ctx, held := t.Context(), core.MovieKey(1)
	for longer, want := range map[bool]ListState{true: ListLeft, false: ListKept} {
		w := newListsWorld(t, ListChoice{}, held)
		read := w.feeder.Read
		w.feeder.Read = func(ctx context.Context, source string) (ListReading, error) {
			in, err := read(ctx, source)
			in.Longer = longer
			return in, err
		}
		w.svc.ReadSource = w.feeder.Read
		w.feed()
		w.hold(held)
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
		w.feed()
		w.has = []core.RatingKey{other}
		must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
		w.feed()
		w.has = []core.RatingKey{other, held}
		check(t, w.s.LookAtList(ctx, "a:1"))
		w.feed()
		if got := w.states()[held]; got != want {
			t.Errorf("it goes on %t: %q, want %q", longer, got, want)
		}
	}
}

// Letting go while a title is only missing does not make it an addition.
func TestLetGoOfWhatIsMissing(t *testing.T) {
	ctx := t.Context()
	held := core.MovieKey(1)
	w := newListsWorld(t, ListChoice{}, held)
	w.svc.ReadSource = w.feeder.Read
	w.stamp = ListStamp{"x": "0"}
	w.feed()
	w.hold(held)
	check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	w.feed()
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
	w.reading(ListStamp{"x": "1"}, held)
	w.reading(ListStamp{"x": "2"})
	if n := must(w.svc.LetGoOfLeft(ctx, keeper, w.list.ID, 1)); n != 1 {
		t.Errorf("let go of %d", n)
	}
	w.is("missing, and let go of", map[core.RatingKey]ListState{held: ListBefore})
	w.reading(ListStamp{"x": "3"}, held)
	w.is("back", map[core.RatingKey]ListState{held: ListBefore})
}

// From everything to "from now on": a build that nobody saw yet is no end of the
// beginning. What the next one brings was there before.
func TestLaterForgetsTheStamp(t *testing.T) {
	was, late, added := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	w := newListsWorld(t, ListChoice{})
	w.svc.ReadSource = w.feeder.Read
	w.reading(ListStamp{"x": "1"}, was)
	w.stamp = ListStamp{"x": "2"}
	if l := must(w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "a:1", Now: true})); !l.SettledAt.IsZero() {
		t.Error("the beginning is over at once")
	}
	w.reading(ListStamp{"x": "3"}, was, late)
	w.reading(ListStamp{"x": "4"}, was, late, added)
	w.is("then", map[core.RatingKey]ListState{was: ListKept, late: ListBefore, added: ListKept})
}

// A source that gives nothing new for two weeks is told as the list's trouble, but not
// what is only here. It is over with the next new reading.
func TestListOld(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, core.MovieKey(1))
	read, here := w.feeder.Read, false
	w.feeder.Read = func(ctx context.Context, source string) (ListReading, error) {
		in, err := read(ctx, source)
		in.Here = here
		return in, err
	}
	for _, c := range []struct {
		name  string
		after time.Duration
		at    ListStamp
		here  bool
		want  ListTrouble
	}{
		{"first", 0, ListStamp{"x": "1", "y": "1"}, false, ListFine},
		{"13 days", 13 * 24 * time.Hour, ListStamp{"x": "1", "y": "1"}, false, ListFine},
		{"14 days, of one of them", 24 * time.Hour, ListStamp{"x": "2", "y": "1"}, false, ListOld},
		{"only here", 0, ListStamp{"x": "2", "y": "1"}, true, ListFine},
		{"still", time.Hour, ListStamp{"x": "2", "y": "1"}, false, ListOld},
		{"never read", 0, ListStamp{"x": "2", "y": ""}, false, ListNeverRead},
		{"both", time.Hour, ListStamp{"x": "3", "y": "2"}, false, ListFine},
	} {
		here = c.here
		w.clock.db = w.clock.db.Add(c.after)
		w.reading(c.at, core.MovieKey(1))
		if got := w.now().Trouble; got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Nobody reads of another viewer's list who may not see it.
func TestSeesOtherViewersList(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 5)...)
	w.svc.ReadSource = w.feeder.Read
	w.feed()
	w.read(films(1, 40)...)
	w.svc.ViewerOf = func(source string) int64 { return map[string]int64{"a:1": 5}[source] }
	w.svc.MayTarget = func(context.Context, int64, bool) bool { return true }
	for _, c := range []struct {
		who  Principal
		sees bool
	}{
		{actor(5, "sources.view"), true},
		{actor(6, "sources.view"), false},
		{actor(6, "sources.manage", "viewers.view"), false},
		{actor(6, "sources.manage", "library.manage"), false},
		{actor(6, "sources.view", "viewers.view", "library.view"), true},
		{Principal{ID: 1, Owner: true}, true},
	} {
		n, want, byID := 0, ErrOtherViewer, ErrNotFound
		if c.sees {
			n, want, byID = 1, nil, nil
		}
		if lists := must(w.svc.Lists(ctx, c.who)); len(lists) != n {
			t.Errorf("%+v sees %v", c.who, lists)
		}
		if asks := must(w.svc.ListsAsk(ctx, c.who)); asks != n {
			t.Errorf("%+v: %d ask", c.who, asks)
		}
		if _, err := w.svc.SourceNow(ctx, c.who, "a:1"); !errors.Is(err, want) {
			t.Errorf("%+v reads the source: %v", c.who, err)
		}
		if titles, err := w.svc.ListTitles(ctx, c.who, w.list.ID, ListAsking, 0, 10); !errors.Is(err, byID) || len(titles) != 10*n {
			t.Errorf("%+v reads the titles: %v, %v", c.who, titles, err)
		}
	}
	if _, err := w.svc.SourceNow(ctx, actor(5), "b:1"); !errors.Is(err, ErrForbidden) {
		t.Errorf("without the right for sources: %v", err)
	}
}

// Who switched a list on is told to the owner, and to nobody else.
func TestWhoSwitchedAListOn(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 5)...)
	w.svc.ReadSource = w.feeder.Read
	w.feed()
	for _, c := range []struct {
		who  Principal
		told int64
	}{{Principal{ID: 7, Owner: true}, keeper.ID}, {actor(6, "sources.view"), 0}, {actor(6, "sources.manage"), 0}, {actor(keeper.ID, "sources.manage"), 0}} {
		lists, now := must(w.svc.Lists(ctx, c.who)), must(w.svc.SourceNow(ctx, c.who, "a:1"))
		if len(lists) != 1 || lists[0].By != c.told || now.List == nil || now.List.By != c.told {
			t.Errorf("%+v is told %+v and %+v", c.who, lists, now.List)
		}
	}
	if l := must(w.svc.SwitchOnList(ctx, actor(6, "sources.manage"), ListChoice{Source: "a:1"})); l.By != 0 || must(w.s.ListAt(ctx, "a:1")).By != keeper.ID {
		t.Errorf("whoever changes it is told %+v", l)
	}
}

// Allowed again, a title is one that somebody asked for: for this list, on "from now
// on" too, and only if the list is on and has it.
func TestAllowAgain(t *testing.T) {
	ctx := t.Context()
	film, there := core.MovieKey(1), core.MovieKey(2)
	for _, now := range []bool{false, true} {
		w := newListsWorld(t, ListChoice{Now: now}, there)
		w.svc.ReadSource = w.feeder.Read
		w.second = []core.RatingKey{film}
		must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "b:1"}))
		w.feed()
		w.read(there, film)
		must(w.svc.Stop(ctx, keeper, film))
		if err := w.svc.AllowAgain(ctx, keeper, w.list.ID, there); !errors.Is(err, ErrNotFound) {
			t.Errorf("one that is not stopped: %v", err)
		}
		if _, kept := w.keep(film); kept {
			t.Fatal("kept though it was stopped")
		}
		before := w.now().Revision
		check(t, w.svc.AllowAgain(ctx, keeper, w.list.ID, film))
		w.feed()
		if state := w.states()[film]; state != ListKept || w.now().Revision != before {
			t.Errorf("now %v: %q", now, state)
		}
		var other ListState
		check(t, w.db.QueryRowContext(ctx, `SELECT state FROM keep_list_titles WHERE list_id<>? AND title_key=?`, w.list.ID, film).Scan(&other))
		if other != ListStopped {
			t.Errorf("for the other list: %q", other)
		}

		must(w.svc.Stop(ctx, keeper, film))
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
		check(t, w.svc.AllowAgain(ctx, keeper, w.list.ID, film))
		w.feed()
		if state, there := w.states()[film]; there || w.now().On {
			t.Errorf("of a list that is off: %q", state)
		}
		if err := w.svc.AllowAgain(ctx, actor(3, "sources.view"), w.list.ID, film); !errors.Is(err, ErrForbidden) {
			t.Errorf("for a reader: %v", err)
		}
	}
}

// What is new in a collection of films goes by the day it comes out, and not by when somebody
// read it first. has: the server of an import has the film, which is asked once, for the films of
// the first reading.
func TestListByRelease(t *testing.T) {
	on := time.Date(2026, 3, 10, 15, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return time.Date(2026, 3, 10+n, 0, 0, 0, 0, time.UTC) }
	all := films(1, 1)
	film := all[0]
	type at struct {
		out  time.Time
		want ListState // "" for no row
	}
	gone := time.Unix(1, 0) // it is not on the list
	for _, tc := range []struct {
		name string
		has  bool
		read []at
	}{
		{"out long ago", false, []at{{day(-700), ListBefore}, {day(-700), ListBefore}}},
		{"out on that day", false, []at{{day(0), ListBefore}}},
		{"out the day after", false, []at{{day(1), ListKept}}},
		{"out long ago, read late", false, []at{{gone, ""}, {gone, ""}, {day(-700), ListBefore}}},
		{"to come, read late", false, []at{{gone, ""}, {day(30), ListKept}}},
		{"without a date, then to come", false, []at{{time.Time{}, ListBeyond}, {time.Time{}, ListBeyond}, {day(30), ListKept}}},
		{"without a date, then an old one", false, []at{{time.Time{}, ListBeyond}, {day(-9000), ListBefore}, {day(30), ListBefore}}},
		{"new, then found to be out before", false, []at{{day(30), ListKept}, {day(-5), ListKept}, {time.Time{}, ListKept}}},
		{"there before, then put off", false, []at{{day(-1), ListBefore}, {day(90), ListBefore}}},
		{"the server has it, to come", true, []at{{day(30), ListBefore}, {day(60), ListBefore}}},
		{"the server has it, without a date", true, []at{{time.Time{}, ListBefore}, {day(30), ListBefore}}},
		{"the server has it, and the collection only later", true, []at{{gone, ""}, {gone, ""}, {day(30), ListKept}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{Now: true})
			ctx := t.Context()
			w.clock.db = on
			must(w.s.db.ExecContext(ctx, `DELETE FROM keep_lists`))
			other := core.MovieKey(2) // so that no reading is empty
			for n, r := range tc.read {
				in := ListReading{Titles: []core.RatingKey{other}, Out: map[core.RatingKey]time.Time{other: day(-900)}, Stamp: ListStamp{"a": fmt.Sprint(n)}, Settled: true}
				if !r.out.Equal(gone) {
					in.Titles = append(in.Titles, film)
					if !r.out.IsZero() {
						in.Out[film] = r.out
					}
				}
				w.feeder.Read = func(context.Context, string) (ListReading, error) { return in, nil }
				if n == 0 {
					check(t, w.svc.changeLists(ctx, keeper, func(st *Store) error {
						return st.follow(ctx, keeper.ID, "a:1", in, func(key core.RatingKey) bool { return tc.has && key == film })
					}))
				} else {
					w.clock.db = w.clock.db.Add(30 * time.Hour)
					must(w.s.ReadList(ctx, must(w.s.ListAt(ctx, "a:1")), in))
				}
				w.feed()
				var got ListState
				if err := w.s.db.QueryRowContext(ctx, `SELECT state FROM keep_list_titles WHERE title_key=?`, film).Scan(&got); !errors.Is(err, sql.ErrNoRows) {
					check(t, err)
				}
				if got != r.want {
					t.Errorf("reading %d: %q, want %q", n+1, got, r.want)
				}
			}
		})
	}
}

// Forty new films at once ask nobody, and a person's choice for the list leaves its rule.
func TestListByReleaseAsksNobody(t *testing.T) {
	w := newListsWorld(t, ListChoice{Now: true})
	ctx := t.Context()
	must(w.s.db.ExecContext(ctx, `DELETE FROM keep_lists`))
	all := films(1, 40)
	read := func(stamp string, titles []core.RatingKey, out time.Time) {
		t.Helper()
		in := ListReading{Titles: titles, Stamp: ListStamp{"a": stamp}, Settled: true, Out: map[core.RatingKey]time.Time{}}
		for _, key := range titles {
			in.Out[key] = out
		}
		check(t, w.svc.changeLists(ctx, keeper, func(st *Store) error {
			return st.follow(ctx, keeper.ID, "a:1", in, func(core.RatingKey) bool { return false })
		}))
		w.svc.ReadSource = func(context.Context, string) (ListReading, error) { return in, nil }
	}
	read("1", all, w.clock.db.AddDate(1, 0, 0))
	if l := must(w.svc.Lists(ctx, keeper))[0]; l.Titles[ListAsking] != 0 || l.Titles[ListWaiting] != 40 {
		t.Errorf("%v", l.Titles)
	}
	since := must(w.s.ListAt(ctx, "a:1")).Releases
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Now: true}))
	if l := must(w.s.ListAt(ctx, "a:1")); !l.Releases.Equal(since) {
		t.Errorf("%v, was %v", l.Releases, since)
	}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
	if l := must(w.s.ListAt(ctx, "a:1")); !l.Releases.IsZero() || l.Now {
		t.Errorf("all of it is chosen: %+v", l)
	}
}

// A title that the list does not show yet is not missing on it, however long that lasts.
func TestTitlesThatAListShowsLater(t *testing.T) {
	all := films(1, 2)
	w := newListsWorld(t, ListChoice{Now: true}, all[0])
	w.read(all[0])
	w.read(all...)
	w.later = []core.RatingKey{all[1]} // its day was put off
	for range 2 * listGoneReadings {
		w.read(all[0])
	}
	if got, want := w.states(), map[core.RatingKey]ListState{all[0]: ListBefore, all[1]: ListKept}; !maps.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}

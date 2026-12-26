package keep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// watchWorld is a household with watchlists that can ask. That of viewer 11 is
// "watchlist:11", newest title first, as a stored one is.
type watchWorld struct {
	*asksWorld
	leader *Lists
	has    map[string][]core.RatingKey
	failed error
	reads  atomic.Int64
	// marks says how new a reading is; without one each is new.
	marks string
	// linked: the readings have a second account.
	linked bool
	// exact: the watchlist is only here, and unshown is what it does not show.
	exact   bool
	unshown []core.RatingKey
	longer  bool // ListReading.Longer
}

func newWatchWorld(t *testing.T) *watchWorld {
	t.Helper()
	w := &watchWorld{asksWorld: newAsksWorld(t), has: map[string][]core.RatingKey{}}
	read := func(_ context.Context, source string) (ListReading, error) {
		if w.failed != nil {
			return ListReading{}, w.failed
		}
		read := w.reads.Add(1)
		mark := w.marks
		if mark == "" {
			mark = fmt.Sprint(read)
		}
		stamp := ListStamp{"account": mark}
		if w.linked {
			stamp["another account"] = mark
		}
		return ListReading{Titles: w.has[source], Stamp: stamp, Settled: true, Longer: w.longer, Exact: w.exact, Hidden: w.unshown}, nil
	}
	w.svc.ViewerOf = func(source string) (id int64) {
		fmt.Sscanf(source, "watchlist:%d", &id)
		return id
	}
	w.svc.ReadSource, w.svc.ListNeeds = read, nothingMissing
	w.leader = &Lists{Store: w.s, Read: read, Profile: w.svc.ProfileFor, MaySee: w.svc.MaySee, ViewerOf: w.svc.ViewerOf, AddsOn: func() bool { return true }}
	return w
}

func watchlistOf(viewer int64) string { return fmt.Sprint("watchlist:", viewer) }

func (w *watchWorld) asks(viewer int64, asks bool) {
	w.Helper()
	check(w.T, w.svc.AskFromWatchlist(w.Context(), keeper, watchlistOf(viewer), asks))
}

// turn does all there is to do for lists now.
func (w *watchWorld) turn() {
	w.Helper()
	for range 1000 {
		did, _, err := w.leader.Next(w.Context())
		check(w.T, err)
		if !did {
			return
		}
	}
	w.Fatal("there is no end to it")
}

// add puts titles on a viewer's watchlist, one after another, and has it read.
func (w *watchWorld) add(viewer int64, titles ...core.RatingKey) {
	w.Helper()
	for _, key := range titles {
		w.has[watchlistOf(viewer)] = append([]core.RatingKey{key}, w.has[watchlistOf(viewer)]...)
	}
	w.look(viewer)
}

func (w *watchWorld) remove(viewer int64, key core.RatingKey) {
	w.Helper()
	source := watchlistOf(viewer)
	w.has[source] = slices.DeleteFunc(slices.Clone(w.has[source]), func(k core.RatingKey) bool { return k == key })
	w.look(viewer)
}

func (w *watchWorld) look(viewer int64) {
	w.Helper()
	w.clock.db = w.clock.db.Add(time.Minute)
	check(w.T, w.s.LookAtList(w.Context(), watchlistOf(viewer)))
	w.turn()
}

// asked are the titles that a viewer waits for an answer to, by number.
func (w *watchWorld) asked(viewer int64) (out []int64) {
	w.Helper()
	for _, q := range w.open() {
		for _, a := range q.waiting() {
			if a.Viewer == viewer {
				out = append(out, q.Title.TMDB())
			}
		}
	}
	slices.Sort(out)
	return out
}

func (w *watchWorld) wantAsked(what string, viewer int64, want ...int64) {
	w.Helper()
	if got := w.asked(viewer); !slices.Equal(got, want) {
		w.Errorf("%s: asked for %v, want %v", what, got, want)
	}
}

// What is on a watchlist when it begins to ask is no question; what is added later is, and
// for nobody else.
func TestWatchlistAsksForWhatIsAdded(t *testing.T) {
	w := newWatchWorld(t)
	old := films(1, 200)
	w.has[watchlistOf(child)] = old
	w.asks(child, true)
	w.turn()
	w.wantAsked("200 old titles", child)
	w.look(child)
	w.wantAsked("read again", child)
	w.add(child, film, series)
	w.wantAsked("two more", child, showNumber, 501)
	if a := w.open()[0].People[0]; a.Via != "watchlist" {
		t.Errorf("asked by %q", a.Via)
	}
	// Nor is what another account of theirs brings along.
	w.linked = true
	w.add(child, films(301, 200)...)
	w.wantAsked("another account", child, showNumber, 501)
	w.look(child)
	w.add(child, core.MovieKey(778))
	w.wantAsked("added after that", child, showNumber, 501, 778)
	w.add(parent, core.MovieKey(777))
	if open := w.open(); len(open) != 3 {
		t.Errorf("a watchlist that nobody chose asks: %+v", open)
	}
	if n := w.count(`SELECT (SELECT COUNT(*) FROM keep_titles)+(SELECT COUNT(*) FROM keep_jobs)+(SELECT COUNT(*) FROM keep_lists)`); n != 0 {
		t.Errorf("%d rows of kept titles before a yes", n)
	}
}

// A person has AsksOpen open requests, the rest waits, what was added first comes first, and
// nothing is lost.
func TestWatchlistWaitsForRoom(t *testing.T) {
	w := newWatchWorld(t)
	w.asks(child, true)
	w.turn()
	w.add(child, films(601, AsksOpen+3)...)
	numbers := func(n int64) (out []int64) {
		for i := range n {
			out = append(out, 601+i)
		}
		return out
	}
	w.wantAsked("three more than there is room for", child, numbers(AsksOpen)...)
	if l := must(w.svc.Asking(t.Context(), keeper, "")); len(l) != 1 || l[0].Waiting != 3 || l[0].Viewer != child || l[0].Name != "viewer 11" {
		t.Errorf("asking %+v", l)
	}
	check(t, w.answer(core.MovieKey(604), RequestAnswer{}))
	w.turn()
	w.wantAsked("after an answer", child, slices.DeleteFunc(numbers(AsksOpen+1), func(n int64) bool { return n == 604 })...)
	w.asks(parent, true)
	w.turn()
	w.add(parent, core.MovieKey(653))
	w.wantAsked("of another person", parent, 653)
}

// A title that leaves a watchlist that is only here is asked for no more at the next reading.
// One that went with an account is missed as on any other list (TestWatchlistTakesBack), and
// so is one that is only hidden.
func TestWatchlistTakesBackAtOnce(t *testing.T) {
	w := newWatchWorld(t)
	w.exact = true
	w.asks(child, true)
	w.turn()
	one, two, three := core.MovieKey(601), core.MovieKey(602), core.MovieKey(603)
	w.add(child, one, two, three)
	w.remove(child, one)
	w.wantAsked("taken off", child, 602, 603)
	w.unshown = []core.RatingKey{two}
	w.remove(child, two)
	w.wantAsked("only hidden", child, 602, 603)
	w.linked = true
	w.remove(child, three)
	w.linked = false
	w.look(child)
	w.wantAsked("gone with an account", child, 602, 603)
}

// A title that leaves the watchlist is asked for no more, by the rule of lists: not after
// one reading without it. What was answered stays.
func TestWatchlistTakesBack(t *testing.T) {
	w := newWatchWorld(t)
	w.asks(child, true)
	w.turn()
	yes, no, open := core.MovieKey(601), core.MovieKey(602), core.MovieKey(603)
	w.add(child, yes, no, open)
	w.ask(open, parent)
	check(t, w.answer(yes, RequestAnswer{Yes: true}))
	check(t, w.answer(no, RequestAnswer{}))
	w.has[watchlistOf(child)] = nil
	w.look(child)
	w.wantAsked("one empty reading", child, 603)
	w.has[watchlistOf(child)] = []core.RatingKey{open}
	w.look(child)
	for range listGoneReadings - 1 {
		w.clock.db = w.clock.db.Add(listGoneAfter)
		w.remove(child, open)
	}
	w.wantAsked("two readings without it, long apart", child, 603)
	w.clock.db = w.clock.db.Add(listGoneAfter)
	w.look(child)
	w.wantAsked("gone", child)
	w.wantAsked("another person's", parent, 603)
	if got := w.reasons(yes); got != "request 11" {
		t.Errorf("what was approved is kept for %q", got)
	}
	// Put on it again: a no still stands, and what nobody answered is asked for again.
	w.add(child, no, open)
	w.wantAsked("added again", child, 603)
}

// A title that is not in what was read of a watchlist that goes on is still asked for.
func TestWatchlistLongerThanItsReading(t *testing.T) {
	for _, longer := range []bool{false, true} {
		w := newWatchWorld(t)
		w.asks(child, true)
		w.turn()
		film := core.MovieKey(601)
		w.add(child, film)
		w.longer = longer
		for range listGoneReadings + 1 {
			w.clock.db = w.clock.db.Add(listGoneAfter)
			w.remove(child, film)
		}
		if got := len(w.asked(child)) == 1; got != longer {
			t.Errorf("goes on: %t, asked for: %t", longer, got)
		}
	}
}

// A no stands until somebody allows the title. Then the watchlist asks for it again by
// itself, if it is still there.
func TestWatchlistAsksAgainOnceAllowed(t *testing.T) {
	w := newWatchWorld(t)
	w.asks(child, true)
	w.turn()
	w.add(child, film)
	check(t, w.answer(film, RequestAnswer{Word: "too long"}))
	w.look(child)
	w.clock.db = w.clock.db.Add(30 * 24 * time.Hour)
	w.look(child)
	w.wantAsked("after a no", child)
	check(t, w.svc.AllowRequest(t.Context(), keeper, w.answered()[0].ID))
	w.turn()
	w.wantAsked("allowed", child, 501)
}

// What a viewer may not see, what is kept and what the catalogue does not have is not
// asked for, holds up nothing, and is tried again.
func TestWatchlistSkipsWhatCannotBeAsked(t *testing.T) {
	w := newWatchWorld(t)
	w.asks(child, true)
	w.turn()
	hidden, kept, unknown := core.MovieKey(601), core.MovieKey(602), core.MovieKey(603)
	w.hidden[child] = hidden
	see, failing := w.svc.MaySee, true
	w.leader.MaySee = func(ctx context.Context, viewer int64, key core.RatingKey) (bool, error) {
		if key == unknown && failing {
			return false, core.ErrNotFound
		}
		return see(ctx, viewer, key)
	}
	k := must(w.s.Add(t.Context(), Keep{TitleKey: kept, Profile: "HD"}, owner))
	w.add(child, hidden, kept, unknown, film)
	w.wantAsked("the one there is", child, 501)
	// None of it is tried without an end.
	if did, wait, err := w.leader.Next(t.Context()); did || err != nil || wait <= 0 || wait > askRetry {
		t.Errorf("did %v, wait %v, %v", did, wait, err)
	}
	delete(w.hidden, child)
	failing = false
	must(w.s.RemoveReason(t.Context(), k.ID, owner))
	w.clock.db = w.clock.db.Add(askRetry)
	w.look(child)
	w.wantAsked("a day later", child, 501, 601, 602, 603)
}

// A watchlist does one of three things: it keeps, asks, or does neither. Whichever is
// chosen, the one before it ends.
func TestWatchlistDoesOneThing(t *testing.T) {
	w := newWatchWorld(t)
	ctx, source := t.Context(), watchlistOf(child)
	is := func(what string, asks, keeps bool, open ...int64) {
		t.Helper()
		w.turn()
		l, err := w.s.ListAt(ctx, source)
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		if got := len(must(w.svc.Asking(ctx, keeper, source))) == 1; got != asks || l.On != keeps {
			t.Errorf("%s: asks %v, keeps %v", what, got, l.On)
		}
		w.wantAsked(what, child, open...)
	}
	approved := core.MovieKey(602)
	w.asks(child, true)
	is("asks", true, false)
	w.add(child, film, approved)
	check(t, w.answer(approved, RequestAnswer{Yes: true}))
	is("asks for one", true, false, 501)
	w.asks(child, false)
	is("nothing, and what was asked stays to be answered", false, false, 501)
	if got := w.reasons(approved); got != "request 11" {
		t.Errorf("what was approved is kept for %q", got)
	}
	w.asks(child, true)
	is("asks again, what is on it was there before", true, false, 501)
	w.add(child, core.MovieKey(603))
	is("asks for a new one", true, false, 501, 603)
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: source, Now: true}))
	is("keeps what is added from now on", false, true, 501, 603)
	w.add(child, core.MovieKey(604))
	is("keeps by itself", false, true, 501, 603)
	if got := w.reasons(core.MovieKey(604)); got != "list 1" {
		t.Errorf("kept for %q", got)
	}
	w.asks(child, true)
	is("asks, and keeps no more", true, false, 501, 603)
	w.asks(child, true)
	is("chosen twice", true, false, 501, 603)
	check(t, w.answer(film, RequestAnswer{Yes: true}))
	if got := w.reasons(film); got != "request 11" {
		t.Errorf("a yes to what was asked before the change: kept for %q", got)
	}
}

// Whoever has a watchlist keep everything on it says yes to what it asked for: each title
// is approved once the list begins to keep it, for that person alone. What waited for room
// was not asked for, and is kept by the list like the rest.
func TestKeepingAWatchlistIsAYes(t *testing.T) {
	w := newWatchWorld(t)
	ctx, source := t.Context(), watchlistOf(child)
	w.asks(child, true)
	w.turn()
	w.add(child, films(601, 11)...)
	w.ask(core.MovieKey(601), parent)
	refused := core.MovieKey(602)
	check(t, w.answer(refused, RequestAnswer{Word: "too long"}))
	w.turn()
	w.wantAsked("the eleventh has room", child, 601, 603, 604, 605, 606, 607, 608, 609, 610, 611)
	owner := Principal{ID: 44, Owner: true}
	must(w.svc.SwitchOnList(ctx, owner, ListChoice{Source: source}))
	w.wantAsked("before the list keeps anything", child, 601, 603, 604, 605, 606, 607, 608, 609, 610, 611)
	w.turn()
	w.wantAsked("kept by the list", child)
	w.wantAsked("another person's", parent, 601)
	if got := w.reasons(core.MovieKey(601)); got != "list 1" {
		t.Errorf("kept for %q", got)
	}
	var yes, no int
	for _, q := range must(w.svc.Requests(ctx, owner, false, RequestsAt{}, 50, Evidence{})) {
		for _, a := range q.People {
			switch {
			case a.State == RequestApproved && a.By == owner.ID && !a.AnsweredAt.IsZero():
				yes++
			case a.State == RequestDeclined && q.Title == refused && a.Word == "too long":
				no++
			}
		}
	}
	if yes != 9 || no != 1 {
		t.Errorf("%d approved by whoever chose it and %d refused, want 9 and 1", yes, no)
	}
}

// Who may choose is who may choose what the watchlist keeps.
func TestAskFromWatchlistIsRefused(t *testing.T) {
	w := newWatchWorld(t)
	ctx := t.Context()
	w.svc.MayTarget = func(_ context.Context, id int64, _ bool) bool { return id == child }
	all := []string{"sources.manage", "viewers.manage", "viewers.view", "library.view"}
	for _, tc := range []struct {
		name   string
		by     Principal
		source string
		want   error
	}{
		{"a collection", keeper, "collection:1", ErrListSource},
		{"by one who only looks", actor(3, "sources.view", "viewers.manage", "library.view"), watchlistOf(child), ErrForbidden},
		{"by one who may not change viewers", actor(3, "sources.manage", "viewers.view", "library.view"), watchlistOf(child), ErrOtherViewer},
		{"of one who is not theirs to change", actor(3, all...), watchlistOf(parent), ErrOtherViewer},
		{"by one who may", actor(3, all...), watchlistOf(child), nil},
		{"their own", actor(3, "sources.manage"), watchlistOf(3), nil},
	} {
		if err := w.svc.AskFromWatchlist(ctx, tc.by, tc.source, true); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	if l := must(w.svc.Asking(ctx, actor(5, "sources.view"), "")); len(l) != 0 {
		t.Errorf("one who sees no watchlists sees %+v", l)
	}
	w.failed = &UnreadError{Why: ListWatchlistsOff, Err: errors.New("off")}
	if err := w.svc.AskFromWatchlist(ctx, keeper, watchlistOf(parent), true); !errors.Is(err, ErrListUnread) {
		t.Errorf("one that cannot be read: %v", err)
	}
	w.failed = nil
	w.svc.RequestsKnown = func(context.Context) (bool, error) { return false, nil }
	if err := w.svc.AskFromWatchlist(ctx, keeper, watchlistOf(parent), true); !errors.Is(err, ErrOlderServer) {
		t.Errorf("beside an older server: %v", err)
	}
	check(t, w.svc.AskFromWatchlist(ctx, keeper, watchlistOf(child), false))
}

// A watchlist that cannot be read asks for what it asked for, says so and is read again.
// One whose viewer is gone is over.
func TestWatchlistThatCannotBeRead(t *testing.T) {
	w := newWatchWorld(t)
	w.asks(child, true)
	w.turn()
	w.add(child, film)
	w.failed = errors.New("no answer")
	check(t, w.s.LookAtList(t.Context(), watchlistOf(child)))
	if did, _, err := w.leader.Next(t.Context()); !did || err == nil {
		t.Errorf("did %v, %v", did, err)
	}
	w.turn()
	l := must(w.svc.Asking(t.Context(), keeper, watchlistOf(child)))
	if len(l) != 1 || l[0].Trouble != ListUnread {
		t.Errorf("asking %+v", l)
	}
	w.wantAsked("not read", child, 501)
	w.failed = nil
	w.clock.db = w.clock.db.Add(listErrorRetry)
	w.turn()
	if l := must(w.svc.Asking(t.Context(), keeper, "")); l[0].Trouble != ListFine {
		t.Errorf("read again: %+v", l)
	}
	w.failed = &UnreadError{Err: ErrListGone}
	w.clock.db = w.clock.db.Add(listLookEvery)
	w.turn()
	w.wantAsked("nobody's any more", child)
	if l := must(w.svc.Asking(t.Context(), keeper, "")); len(l) != 0 {
		t.Errorf("asking %+v", l)
	}
}

// A server that knows no requests does nothing for a watchlist that asks, for it looks at
// lists alone; and what it switches on wins: one watchlist never asks and keeps.
func TestOlderServerKeepsNothingUnasked(t *testing.T) {
	w := newWatchWorld(t)
	ctx, source := t.Context(), watchlistOf(child)
	w.asks(child, true)
	w.turn()
	w.has[source] = []core.RatingKey{film}
	check(t, w.s.LookAtList(ctx, source))
	// All that such a server does for lists is chosen by these (nextListPiece).
	if piece, _, err := w.s.nextListPiece(ctx, w.clock.db.Add(time.Hour), func(context.Context, time.Time) (bool, time.Time, error) { return true, time.Time{}, nil }, nil, true); err != nil || piece != nil {
		t.Errorf("an older server has %+v to do, %v", piece, err)
	}
	if n := w.count(`SELECT (SELECT COUNT(*) FROM keep_lists)+(SELECT COUNT(*) FROM keep_list_titles)`); n != 0 {
		t.Errorf("%d rows of lists that keep", n)
	}
	// It switches the watchlist on, which ends nothing that it does not know.
	raw := `{"seasons":"all","future":true}`
	must(w.db.ExecContext(ctx, `INSERT INTO keep_lists(source,by_id,policy,most,now_on,look_at,created_at) VALUES(?,1,?,0,1,?,1)`, source, raw, ms(w.clock.db)))
	w.add(child, core.MovieKey(602))
	w.wantAsked("while the source keeps", child)
	w.add(child, core.MovieKey(603))
	if got := w.reasons(core.MovieKey(603)); !strings.HasPrefix(got, "list ") {
		t.Errorf("kept for %q", got)
	}
	w.wantAsked("still", child)
	if l := must(w.svc.Asking(ctx, keeper, source)); len(l) != 0 {
		t.Errorf("it is said to ask: %+v", l)
	}
	check(t, w.svc.SwitchOffList(ctx, keeper, must(w.s.ListAt(ctx, source)).ID))
	w.add(child, core.MovieKey(604))
	w.wantAsked("switched off, and nothing was chosen instead", child)
}

// A viewer is removed, or becomes another one, while their watchlist is read and asks:
// each waits for the other, and nothing of the viewer is left.
func TestViewerGoesWhileTheirWatchlistAsks(t *testing.T) {
	w := newWatchWorld(t)
	ctx := t.Context()
	for round := range int64(10) {
		viewer, into := 100+2*round, 101+2*round
		w.asks(viewer, true)
		w.turn()
		for _, key := range films(int(601+10*round), 5) {
			w.has[watchlistOf(viewer)] = append(w.has[watchlistOf(viewer)], key)
		}
		check(t, w.s.LookAtList(ctx, watchlistOf(viewer)))
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 6 {
				if _, _, err := w.leader.Next(ctx); err != nil {
					t.Error(err)
				}
			}
		})
		wg.Go(func() {
			tx, err := w.db.BeginTx(ctx, nil)
			if err == nil {
				defer tx.Rollback()
				if round%2 == 0 {
					err = store.PurgeViewer(ctx, tx, viewer)
				} else {
					err = store.MergeViewer(ctx, tx, viewer, into)
				}
			}
			if err == nil {
				err = tx.Commit()
			}
			if err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		w.turn()
		if n := w.count(`SELECT (SELECT COUNT(*) FROM keep_ask_lists WHERE viewer_id=?)+(SELECT COUNT(*) FROM keep_request_people WHERE viewer_id=?)`, viewer, viewer); n != 0 {
			t.Errorf("round %d: %d rows of a viewer who is gone", round, n)
		}
	}
}

// Waiting counts what waits for an answer and nothing else, and only while the person has
// as many open requests as they may have.
func TestWaitingIsForAnAnswer(t *testing.T) {
	w := newWatchWorld(t)
	w.asks(child, true)
	w.turn()
	waiting := func(what string, want int) {
		t.Helper()
		if l := must(w.svc.Asking(t.Context(), keeper, watchlistOf(child))); len(l) != 1 || l[0].Waiting != want {
			t.Errorf("%s: %+v, want %d waiting", what, l, want)
		}
	}
	w.hidden[child] = core.MovieKey(601)
	w.add(child, films(601, 4)...)
	w.wantAsked("one that they may not see", child, 602, 603, 604)
	waiting("put off, and there is room", 0)
	w.add(child, films(605, AsksOpen-1)...)
	var asked []int64
	for i := range AsksOpen {
		asked = append(asked, int64(602+i))
	}
	w.wantAsked("as many as may be open", child, asked...)
	waiting("so many are open", 2)
	check(t, w.answer(core.MovieKey(602), RequestAnswer{}))
	waiting("there is room again", 0)
	w.turn()
	waiting("and one took it", 1)
	// The last one is missing from one reading: it is not gone, and waits on.
	last := w.has[watchlistOf(child)][0]
	w.remove(child, last)
	waiting("missing once", 1)
	w.add(child, last)
	waiting("there again", 1)
}

// The watchlist of a viewer who is switched off is not read and asks for nothing. Once they
// are back it goes on: what they added meanwhile is asked for, and what was there before
// asks for nothing.
func TestWatchlistRestsWithItsViewer(t *testing.T) {
	w := newWatchWorld(t)
	on := true
	w.leader.Active = func(context.Context, int64) (bool, error) { return on, nil }
	w.has[watchlistOf(child)] = films(1, 200)
	w.asks(child, true)
	w.turn()
	w.add(child, films(601, AsksOpen+1)...)
	var all []int64
	for i := range int64(AsksOpen) {
		all = append(all, 601+i)
	}
	next := int64(601 + AsksOpen)
	w.wantAsked("before", child, all...)
	on = false
	check(t, w.answer(core.MovieKey(601), RequestAnswer{}))
	reads := w.reads.Load()
	w.has[watchlistOf(child)] = append([]core.RatingKey{film}, w.has[watchlistOf(child)]...)
	for range 3 * 24 {
		w.clock.db = w.clock.db.Add(listLookEvery)
		w.turn()
	}
	w.wantAsked("switched off, with room for one", child, all[1:]...)
	l := must(w.svc.Asking(t.Context(), keeper, ""))
	if w.reads.Load() != reads || len(l) != 1 || l[0].Trouble != ListRests {
		t.Errorf("read %d times, %+v", w.reads.Load()-reads, l)
	}
	if did, wait, err := w.leader.Next(t.Context()); did || err != nil || wait <= 0 || wait > listLookEvery {
		t.Errorf("did %v, looks again in %v, %v", did, wait, err)
	}
	on = true
	w.clock.db = w.clock.db.Add(listLookEvery)
	w.turn()
	w.wantAsked("back", child, append(all[1:], next)...)
	check(t, w.answer(core.MovieKey(602), RequestAnswer{}))
	w.turn()
	w.wantAsked("what was added meanwhile", child, append([]int64{501}, append(all[2:], next)...)...)
	if l := must(w.svc.Asking(t.Context(), keeper, "")); l[0].Trouble != ListFine {
		t.Errorf("%+v", l)
	}
}

// What the leader asks each time goes by an index, however long a watchlist is.
func TestAskingReadsIndexes(t *testing.T) {
	w := newWatchWorld(t)
	w.asks(child, true)
	for part := range slices.Chunk(films(1, 5000), 500) {
		var rows []any
		for _, key := range part {
			after := int64(0)
			if key.TMDB()%5 == 0 {
				after = ms(testEpoch.Add(time.Duration(key.TMDB()) * time.Minute))
			}
			rows = append(rows, 1, key, key.TMDB(), ListWaiting, after)
		}
		must(w.db.ExecContext(t.Context(), `INSERT INTO keep_ask_titles(list_id,title_key,place,state,after_at) VALUES `+values(len(part), 5), rows...))
	}
	must(w.db.ExecContext(t.Context(), `ANALYZE keep_ask_titles`))
	now := ms(testEpoch)
	for _, q := range []planRow{
		{"the next time", "keep_ask_titles_after", askAgainSQL, []any{now, now}},
		{"titles that wait", "keep_ask_titles_waiting", askTitlesSQL, []any{1, now, asksAtOnce}},
	} {
		plan := explain(t, w.db, q.query, q.args)
		if !strings.Contains(plan, q.index) || strings.Contains(plan, "SCAN keep_ask_titles\n") || strings.Contains(plan, "Seq Scan on keep_ask_titles") {
			t.Errorf("%s does not read %s:\n%s", q.name, q.index, plan)
		}
	}
}

// A long row of titles that cannot be asked for is a few pieces of work, and what other
// lists keep does not wait for its end.
func TestAskingTakesTurns(t *testing.T) {
	w := newWatchWorld(t)
	ctx := t.Context()
	w.asks(child, true)
	w.turn()
	w.has[watchlistOf(parent)] = []core.RatingKey{film}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: watchlistOf(parent)}))
	w.has[watchlistOf(child)] = films(601, 150)
	w.leader.MaySee = func(context.Context, int64, core.RatingKey) (bool, error) { return false, nil }
	check(t, w.s.LookAtList(ctx, watchlistOf(child)))
	pieces, kept := 0, 0
	for ; pieces < 1000; pieces++ {
		did, _, err := w.leader.Next(ctx)
		check(t, err)
		if !did {
			break
		}
		if kept == 0 && w.reasons(film) != "" {
			kept = pieces + 1
		}
	}
	if pieces > 7 || kept == 0 || kept > 4 {
		t.Errorf("%d pieces, and the other list kept its title in the %dth", pieces, kept)
	}
	w.wantAsked("nothing that they may not see", child)
}

// Two people choose differently for one watchlist at once: it never does both. Where it
// does, as an older server can bring about, ending the list ends the asking.
func TestWatchlistNeverDoesBoth(t *testing.T) {
	w := newWatchWorld(t)
	ctx, source := t.Context(), watchlistOf(child)
	both := func() int {
		return w.count(`SELECT COUNT(*) FROM keep_lists l JOIN keep_ask_lists a ON a.source=l.source WHERE l.enabled=1`)
	}
	for round := range 10 {
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: source, Now: true}); err != nil && !errors.Is(err, ErrStale) {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := w.svc.AskFromWatchlist(ctx, keeper, source, true); err != nil && !errors.Is(err, ErrStale) {
				t.Error(err)
			}
		})
		wg.Wait()
		if both() != 0 {
			t.Fatalf("round %d: it keeps and asks", round)
		}
		if l, err := w.s.ListAt(ctx, source); err == nil {
			check(t, w.svc.SwitchOffList(ctx, keeper, l.ID))
		}
		w.asks(child, false)
	}
	w.asks(child, true)
	must(w.db.ExecContext(ctx, `UPDATE keep_lists SET enabled=1 WHERE source=?`, source))
	check(t, w.svc.SwitchOffList(ctx, keeper, must(w.s.ListAt(ctx, source)).ID))
	if l := must(w.svc.Asking(ctx, keeper, source)); len(l) != 0 {
		t.Errorf("neither was chosen, and it asks: %+v", l)
	}
}

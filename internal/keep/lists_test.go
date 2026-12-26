package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var listStates = []ListState{"", ListBeyond, ListWaiting, ListAsking, ListKept, ListLeaving, ListLeft, ListStopped, ListBefore}

// Every state of a title with every fact.
func TestNextListed(t *testing.T) {
	for _, c := range []struct {
		name string
		f    listFacts
		want map[ListState]ListState // of the states that change
	}{
		{"on it", listFacts{on: true, counts: true}, map[ListState]ListState{"": ListWaiting, ListBeyond: ListWaiting, ListLeaving: ListKept, ListLeft: ListWaiting}},
		{"on it, which grew suddenly", listFacts{on: true, counts: true, asks: true}, map[ListState]ListState{"": ListAsking, ListBeyond: ListWaiting, ListLeaving: ListKept, ListLeft: ListWaiting}},
		{"on it, all of which was confirmed", listFacts{on: true, counts: true, asks: true, imports: true}, map[ListState]ListState{"": ListWaiting, ListBeyond: ListWaiting, ListAsking: ListWaiting, ListLeaving: ListKept, ListLeft: ListWaiting}},
		{"not among the first ones", listFacts{on: true}, map[ListState]ListState{"": ListBeyond, ListWaiting: ListBeyond}},
		{"not among them for good", listFacts{on: true, gone: true}, map[ListState]ListState{"": ListBeyond, ListWaiting: ListBeyond, ListKept: ListLeaving}},
		{"not among the first ones of one that grew suddenly", listFacts{on: true, asks: true}, map[ListState]ListState{"": ListAsking, ListWaiting: ListBeyond}},
		{"not among the first ones, and had left before", listFacts{on: true, left: true}, map[ListState]ListState{"": ListLeft, ListBeyond: ListLeft, ListWaiting: ListLeft}},
		{"missing", listFacts{}, map[ListState]ListState{ListWaiting: ListBeyond}},
		{"missing, and had left before", listFacts{left: true}, map[ListState]ListState{ListBeyond: ListLeft, ListWaiting: ListLeft}},
		{"gone", listFacts{gone: true}, map[ListState]ListState{ListBeyond: "", ListWaiting: "", ListAsking: "", ListKept: ListLeaving}},
		{"on it before", listFacts{on: true, counts: true, now: true, imports: true, asks: true}, map[ListState]ListState{"": ListBefore, ListBeyond: ListWaiting}},
		{"on it since", listFacts{on: true, counts: true, now: true}, map[ListState]ListState{"": ListWaiting, ListBeyond: ListWaiting, ListLeaving: ListLeaving, ListLeft: ListLeft}},
		{"gone, and added again", listFacts{on: true, counts: true, now: true, back: true}, map[ListState]ListState{"": ListWaiting, ListBeyond: ListWaiting, ListLeaving: ListKept, ListLeft: ListWaiting}},
		{"missing from what is added", listFacts{now: true}, map[ListState]ListState{ListWaiting: ListBeyond}},
		{"gone from what is added", listFacts{now: true, gone: true}, map[ListState]ListState{ListBeyond: "", ListWaiting: "", ListAsking: "", ListBefore: "", ListKept: ListLeaving}},
		{"gone, and had left before", listFacts{gone: true, left: true}, map[ListState]ListState{ListBeyond: ListLeft, ListWaiting: ListLeft, ListAsking: ListLeft, ListKept: ListLeaving}},
	} {
		for _, state := range listStates {
			want, changes := c.want[state]
			if state == ListBefore && !c.f.now { // of no matter now that all counts
				if want, changes = c.want[ListBeyond]; !changes {
					want, changes = ListBeyond, true
				}
			}
			if !changes {
				want = state
			}
			f := c.f
			f.state = state
			if state == "" && !f.on {
				continue // no title at all
			}
			if next, move := nextListed(f); next != want || move != listNothing {
				t.Errorf("%s, %q: %q, %d; want %q", c.name, state, next, move, want)
			}
		}
	}
	for _, c := range []struct {
		on, others, stays bool
		next              ListState
		move              listMove
	}{
		{false, false, false, "", listRelease},
		{true, false, false, ListBeyond, listRelease},
		{false, false, true, ListLeft, listRest},
		{true, false, true, ListLeft, listRest},
		{false, true, true, "", listRelease},
		{true, true, true, ListBeyond, listRelease},
	} {
		if next, move := nextListed(listFacts{state: ListLeaving, locked: true, on: c.on, others: c.others, stays: c.stays}); next != c.next || move != c.move {
			t.Errorf("%+v: %q, %d", c, next, move)
		}
	}
	// On a list that keeps what is added, one that only left because the list was
	// switched off was there before.
	for _, f := range []listFacts{{}, {on: true}, {on: true, others: true, stays: true}} {
		f.state, f.locked, f.now = ListLeaving, true, true
		if next, move := nextListed(f); next != ListBefore || move != listRelease {
			t.Errorf("%+v: %q, %d", f, next, move)
		}
		if f.back = true; f.on {
			if next, move := nextListed(f); next != ListBeyond || move != listRelease {
				t.Errorf("%+v: %q, %d", f, next, move)
			}
		}
	}
	for _, state := range listStates {
		for n := range 1 << 11 {
			bit := func(i int) bool { return n>>i&1 == 1 }
			f := listFacts{state: state, on: bit(0), counts: bit(1), gone: bit(2), imports: bit(3), asks: bit(4), left: bit(5), locked: bit(6), others: bit(7), stays: bit(8), now: bit(9), back: bit(10)}
			next, move := nextListed(f)
			name := fmt.Sprintf("%+v: %q, %d", f, next, move)
			switch {
			case state == ListStopped && (next != ListStopped || move != listNothing):
				t.Error("what a person stopped moved:", name)
			case state != "" && state != ListStopped && !f.locked && !f.gone && (next == "" || next == ListLeaving && state != ListLeaving):
				t.Error("what is not gone went:", name)
			case !f.locked && !(f.on && f.counts) && next == ListWaiting:
				t.Error("one that is missing is begun:", name)
			case !f.locked && f.now && (f.imports && state == "" || state == ListBefore || state == ListLeft && !f.back) && next == ListWaiting:
				t.Error("what was there before is begun:", name)
			case !f.now && state != ListStopped && next == ListBefore:
				t.Error("left out though all counts:", name)
			case !f.locked && move != listNothing:
				t.Error("a keep was changed without looking:", name)
			case move == listRelease && f.stays && !f.others:
				t.Error("something held went:", name)
			case !f.locked && (state == ListKept || state == ListLeaving) && next != ListKept && next != ListLeaving:
				t.Error("a keep was forgotten:", name)
			case !f.locked && f.gone && !f.on && f.left && state != ListKept && state != ListLeaving && state != ListStopped && next != ListLeft:
				t.Error("what is held of it was forgotten:", name)
			}
		}
	}
}

func TestGrewSuddenly(t *testing.T) {
	for _, c := range []struct {
		had, anew int
		want      bool
	}{{0, 20, false}, {0, 21, true}, {100, 25, false}, {100, 26, true}, {1000, 250, false}, {1000, 251, true}, {8, 9, false}} {
		if got := grewSuddenly(c.had, c.anew); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// listsWorld is a store with one list, what its source has, and the leader's part.
type listsWorld struct {
	*showWorld
	svc    Service
	feeder *Lists
	list   List
	has    []core.RatingKey
	// stamp is that of its readings. Without one it is a list of nobody else's (own),
	// and what a reading misses has been missing for long (overdue).
	stamp  ListStamp
	failed error
	addsOn bool
	usenet bool
	takes  time.Time // until when no account takes an add
	noName map[core.RatingKey]bool
	second []core.RatingKey // what the source of a second list has, "b:1"
}

var ownReadings atomic.Int64

// own is a reading of a list with no source outside: every one of them is new.
func own(titles ...core.RatingKey) ListReading {
	return ListReading{Titles: titles, Stamp: ListStamp{"ether": fmt.Sprint(ownReadings.Add(1))}, Settled: true}
}

// overdue has the next new reading be the last that it takes for what it misses.
func (w *listsWorld) overdue() {
	w.t.Helper()
	w.exec(`UPDATE keep_list_titles SET missed=?,missed_at=? WHERE state NOT IN ('leaving','left','stopped')`, listGoneReadings-1, ms(w.clock.db.Add(-listGoneAfter)))
}

func newListsWorld(t *testing.T, c ListChoice, has ...core.RatingKey) *listsWorld {
	t.Helper()
	s, db, clock := newTestStore(t)
	w := &listsWorld{showWorld: &showWorld{t: t, s: s, db: db, clock: clock}, has: has, addsOn: true, noName: map[core.RatingKey]bool{}}
	w.showWorld.list = core.EpisodeList{Show: core.ShowKey(showNumber), Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: 3, Whole: true}}}
	for e := 1; e <= 3; e++ {
		w.showWorld.list.Episodes = append(w.showWorld.list.Episodes, core.ListedEpisode{Key: sxe(1, e), Season: 1, Episode: e, IDs: core.IDs{TMDB: int64(1000 + e)}, AirDate: day(e)})
	}
	w.svc = Service{Store: s, ListNeeds: nothingMissing, ProfileFor: func(_ context.Context, _ int64, key core.RatingKey) (string, error) {
		if w.noName[key] {
			return "", core.ErrNotFound
		}
		return "HD", nil
	}}
	w.feeder = &Lists{Store: s, Profile: w.svc.ProfileFor, AddsOn: func() bool { return w.addsOn }, Takes: func(context.Context, time.Time) (time.Time, bool, error) { return w.takes, w.usenet, nil },
		Read: func(_ context.Context, source string) (ListReading, error) {
			if source == "b:1" {
				return own(w.second...), nil
			}
			if w.stamp == nil {
				return own(w.has...), w.failed
			}
			return ListReading{Titles: w.has, Stamp: w.stamp}, w.failed
		}}
	c.Source = "a:1"
	w.list = must(w.svc.SwitchOnList(t.Context(), keeper, c))
	return w
}

// feed does all there is for lists now, and returns how many pieces that were.
func (w *listsWorld) feed() (n int) {
	w.t.Helper()
	for {
		did, _, err := w.feeder.Next(w.t.Context())
		check(w.t, err)
		if !did {
			return n
		}
		n++
	}
}

// other is the one title of a list that has none of a test's.
var other = core.MovieKey(99999)

// read has the list read again, and all that follows done.
func (w *listsWorld) read(has ...core.RatingKey) {
	w.t.Helper()
	if w.has = has; len(has) == 0 {
		w.has = []core.RatingKey{other}
	}
	if w.stamp == nil {
		w.overdue()
	}
	check(w.t, w.s.LookAtList(w.t.Context(), "a:1"))
	w.feed()
}

// finish has every job for a list find nothing and every show looked at.
func (w *listsWorld) finish() {
	w.t.Helper()
	later := ms(w.clock.db.Add(48 * time.Hour))
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=?,due_at=? WHERE rank=1 AND status='queued'`, later, later)
	w.exec(`UPDATE keep_titles SET look_at=? WHERE look_at IS NOT NULL`, later)
}

// states is what the list says became of its titles.
func (w *listsWorld) states() map[core.RatingKey]ListState {
	w.t.Helper()
	out := map[core.RatingKey]ListState{}
	check(w.t, w.s.each(w.t.Context(), `SELECT title_key,state FROM keep_list_titles WHERE list_id=1`, func(r *sql.Rows) error {
		var key core.RatingKey
		var state ListState
		err := r.Scan(&key, &state)
		if key != other {
			out[key] = state
		}
		return err
	}))
	return out
}

func (w *listsWorld) is(what string, want map[core.RatingKey]ListState) {
	w.t.Helper()
	if got := w.states(); !maps.Equal(got, want) {
		w.t.Errorf("%s: %v, want %v", what, got, want)
	}
}

// keep is the keep of a title, if there is one.
func (w *listsWorld) keep(key core.RatingKey) (Keep, bool) {
	w.t.Helper()
	k, err := w.s.Find(w.t.Context(), key, scopeOf(key), AutoSlot)
	if err != nil && !errors.Is(err, ErrNotFound) {
		w.t.Fatal(err)
	}
	return k, err == nil
}

// hold gives a title a copy.
func (w *listsWorld) hold(key core.RatingKey) {
	w.t.Helper()
	ctx := w.t.Context()
	k, ok := w.keep(key)
	if !ok {
		w.t.Fatal("not kept", key)
	}
	h := must(w.s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashOf(int(key.TMDB()%200) + 20)}))
	w.exec(`UPDATE keep_bindings SET hold_id=?,bound_by='match',ever_held=1,revision=revision+1 WHERE keep_id=?`, h.ID, k.ID)
}

func films(from, n int) (out []core.RatingKey) {
	for i := range n {
		out = append(out, core.MovieKey(int64(from+i)))
	}
	return out
}

// A list of 250 shows and 1,000 films: its rows are there at once, its keeps are
// made a few at a time in its order, and at the end each title is kept once.
func TestListImport(t *testing.T) {
	var has []core.RatingKey
	for i := range 250 {
		has = append(has, films(1000+4*i, 4)...)
		has = append(has, core.ShowKey(int64(5000+i)))
	}
	w := newListsWorld(t, ListChoice{}, has...)
	if did, _, err := w.feeder.Next(t.Context()); !did || err != nil {
		t.Fatal(did, err)
	}
	if n := len(w.states()); n != len(has) {
		t.Fatalf("%d rows after the reading, want %d", n, len(has))
	}
	most, rounds := 0, 0
	for ; len(w.keptInOrder()) < len(has) && rounds < 1000; rounds++ {
		before := len(w.keptInOrder())
		w.feed()
		most = max(most, len(w.keptInOrder())-before)
		if rounds == 3 { // nothing more while that is under way
			w.feed()
			if again := len(w.keptInOrder()); again-before > listAhead {
				t.Errorf("%d more were kept while those before were not done", again-before)
			}
		}
		w.finish()
	}
	if got := w.keptInOrder(); !slices.Equal(got, has) {
		t.Errorf("%d titles kept, not each once and in the list's order", len(got))
	}
	if most > listAhead {
		t.Errorf("%d keeps at a time", most)
	}
	for key, state := range w.states() {
		if state != ListKept {
			t.Fatal(key, state)
		}
	}
	l := must(w.svc.Lists(t.Context(), keeper))[0]
	if l.Titles[ListKept] != len(has) || l.Had != len(has) || l.SettledAt.IsZero() {
		t.Errorf("%+v", l)
	}
}

// keptInOrder are the titles kept, as they were made.
func (w *listsWorld) keptInOrder() (out []core.RatingKey) {
	w.t.Helper()
	check(w.t, w.s.each(w.t.Context(), `SELECT title_key FROM keep_titles ORDER BY id`, func(r *sql.Rows) error {
		var key core.RatingKey
		err := r.Scan(&key)
		if key != other {
			out = append(out, key)
		}
		return err
	}))
	return out
}

// An import goes on wherever it was cut: one transaction in three is lost here, one
// in five is stored without the leader hearing of it, and after each another server
// leads. The one before writes nothing more.
func TestListImportCut(t *testing.T) {
	ctx := t.Context()
	has := append(films(1, 30), core.ShowKey(1), core.ShowKey(2))
	w := newListsWorld(t, ListChoice{}, has...)
	cut := errors.New("cut")
	n, epoch := 0, int64(1)
	lead := func() *Lists {
		must(w.db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,?,'n',0) ON CONFLICT(id) DO UPDATE SET epoch=excluded.epoch`, epoch))
		l := *w.feeder
		l.Store = w.s.AsLeader("n", epoch)
		return &l
	}
	w.s.commit = func(tx *sql.Tx) error {
		switch n++; {
		case n%3 == 1:
			return errors.Join(tx.Rollback(), cut)
		case n%5 == 0:
			return errors.Join(tx.Commit(), cut)
		}
		return tx.Commit()
	}
	now := lead()
	lost := 0
	for range 400 {
		_, wait, err := now.Next(ctx)
		if errors.Is(err, cut) {
			before := now
			epoch++
			now = lead()
			if did, _, err := before.Next(ctx); did || err != nil && !errors.Is(err, ErrNotLeader) && !errors.Is(err, cut) {
				t.Fatal("the leader before went on:", did, err)
			}
			lost++
		}
		if wait > 0 {
			w.clock.db = w.clock.db.Add(wait)
		}
		w.finish()
	}
	if lost == 0 {
		t.Fatal("nothing was cut")
	}
	if got := w.keptInOrder(); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(has))) {
		t.Errorf("kept %v", got)
	}
	var reasons, jobs, told int
	check(t, w.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM keep_reasons),(SELECT COUNT(*) FROM keep_jobs),(SELECT COUNT(*) FROM keep_history WHERE event='kept')`).Scan(&reasons, &jobs, &told))
	if reasons != 32 || jobs != 30 || told != 32 {
		t.Errorf("%d reasons, %d jobs, %d events", reasons, jobs, told)
	}
}

// seasons gives a show that is kept for the reason so many seasons that wait like this.
func (w *listsWorld) seasons(show core.RatingKey, r Reason, n int, waits string, lookAt any) {
	w.t.Helper()
	check(w.t, w.s.tx(w.t.Context(), func(tx *sql.Tx) error {
		_, err := w.s.WithTx(tx).keepShow(w.t.Context(), Keep{TitleKey: show, Scope: ScopeShow, Slot: AutoSlot, Profile: "HD"}, ShowPolicy{Policy: Policy{All: true}, Auto: true}, r, nil)
		return err
	}))
	w.exec(`UPDATE keep_titles SET look_at=NULL WHERE title_key=?`, show)
	for i := range n {
		w.exec(`INSERT INTO keep_seasons(show_key,season,waits,look_at) VALUES(?,?,?,?)`, show, i+1, waits, lookAt)
	}
}

// shows gives n more shows a season each that waits for something, and themselves a time to
// be looked at.
func (w *listsWorld) shows(r Reason, n int, waits string, lookAt, showAt any) {
	w.t.Helper()
	for i := range int64(n) {
		show := core.ShowKey(7000 + i)
		w.seasons(show, r, 1, waits, lookAt)
		w.exec(`UPDATE keep_titles SET look_at=? WHERE title_key=?`, showAt, show)
	}
}

// What holds back the next titles, and what does not.
func TestListRoom(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(w *listsWorld)
		want int // more are kept
	}{
		{"searched, no release", func(w *listsWorld) {}, listAhead},
		{"adds are off", func(w *listsWorld) { w.addsOn = false }, 0},
		{"no account takes an add", func(w *listsWorld) { w.takes = w.clock.db.Add(time.Hour) }, 0},
		{"no account does, and Usenet may have them", func(w *listsWorld) {
			w.takes, w.usenet = w.clock.db.Add(time.Hour), true
		}, listAhead},
		{"that, and many wait for the account", func(w *listsWorld) {
			w.takes, w.usenet = w.clock.db.Add(time.Hour), true
			w.exec(`UPDATE keep_jobs SET outcome='waiting',wait_provider_id='p',wait_account_fp='a',due_at=? WHERE rank=1`, ms(w.clock.db.Add(2*time.Hour)))
		}, 0},
		{"many are due that waited for the account", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='waiting',wait_provider_id='p',wait_account_fp='a',due_at=? WHERE rank=1`, ms(w.clock.db))
		}, 0},
		{"many wait for an account, and another takes adds", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='waiting',wait_provider_id='p',wait_account_fp='a',due_at=? WHERE rank=1`, ms(w.clock.db.Add(20*time.Minute)))
		}, listAhead},
		{"upgrades that wait for a full account", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET kind='upgrade',batch='',outcome='waiting',wait_provider_id='p',wait_account_fp='a',due_at=? WHERE rank=1`, ms(w.clock.db.Add(24*time.Hour)))
		}, listAhead},
		{"a source answers tomorrow", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='waiting',found=0,retry_at=?,due_at=? WHERE rank=1`, ms(w.clock.db.Add(24*time.Hour)), ms(w.clock.db.Add(24*time.Hour)))
		}, listAhead},
		{"tried again soon", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='waiting',due_at=? WHERE rank=1`, ms(w.clock.db.Add(20*time.Minute)))
		}, 0},
		{"waited too long for the account", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='waited-too-long',wait_provider_id='p',wait_account_fp='a',due_at=? WHERE rank=1`, ms(w.clock.db.Add(30*time.Minute)))
		}, listAhead},
		{"downloading", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='downloading',due_at=? WHERE rank=1`, ms(w.clock.db.Add(20*time.Minute)))
		}, listAhead},
		{"in cinemas", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='unreleased',due_at=? WHERE rank=1`, ms(w.clock.db.Add(20*time.Minute)))
		}, listAhead},
		{"many shows to be searched", func(w *listsWorld) { w.shows(w.list.reason(), 30, SeasonWaitsSearch, nil, nil) }, 0},
		{"many with a release to be got", func(w *listsWorld) { w.shows(w.list.reason(), 30, SeasonWaitsLead, nil, nil) }, 0},
		{"many to be looked at, as a pass leaves them", func(w *listsWorld) { w.shows(w.list.reason(), 30, "", ms(w.clock.db), nil) }, 0},
		{"many that no pass has seen yet", func(w *listsWorld) { w.shows(w.list.reason(), 30, SeasonWaitsRelease, nil, ms(w.clock.db)) }, 0},
		{"a few shows in line", func(w *listsWorld) {
			w.shows(w.list.reason(), listMostlyDone-1, SeasonWaitsSearch, nil, nil)
		}, listAhead - listMostlyDone + 1},
		{"one show with many seasons in line, that is to be looked at too", func(w *listsWorld) {
			w.seasons(core.ShowKey(7000), w.list.reason(), 30, SeasonWaitsSearch, nil)
			w.exec(`UPDATE keep_seasons SET waits='',look_at=? WHERE season>20`, ms(w.clock.db))
			w.exec(`UPDATE keep_seasons SET waits='lead' WHERE season<10`)
			w.exec(`UPDATE keep_titles SET look_at=? WHERE title_key=?`, ms(w.clock.db), core.ShowKey(7000))
		}, listAhead - 1},
		{"many that wait for a time", func(w *listsWorld) {
			w.shows(w.list.reason(), 30, SeasonWaitsDue, ms(w.clock.db.Add(time.Hour)), nil)
		}, listAhead},
		{"many that could not be looked at", func(w *listsWorld) {
			w.shows(w.list.reason(), 30, SeasonWaitsRetry, ms(w.clock.db.Add(seasonRetry)), nil)
		}, listAhead},
		{"many that rest", func(w *listsWorld) { w.shows(w.list.reason(), 30, SeasonWaitsRelease, nil, nil) }, listAhead},
		{"many of a person's shows", func(w *listsWorld) { w.shows(owner, 30, SeasonWaitsSearch, nil, nil) }, listAhead},
		{"a person's shows that no pass has seen yet", func(w *listsWorld) { w.shows(owner, 30, SeasonWaitsRelease, nil, ms(w.clock.db)) }, listAhead},
		{"half is still to be done", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET status='queued',due_at=0 WHERE id<=10`)
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{}, films(1, 100)...)
			w.feed()
			if n := len(w.keptInOrder()); n != listAhead {
				t.Fatalf("%d at first", n)
			}
			w.finish()
			c.set(w)
			before := len(w.keptInOrder())
			w.feed()
			if n := len(w.keptInOrder()) - before; n != c.want {
				t.Errorf("%d more, want %d", n, c.want)
			}
		})
	}
}

// A title that cannot be kept now is put off and holds up nothing.
func TestListTitlePutOff(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	w.noName[core.MovieKey(1)] = true
	var told int
	for range 10 {
		if _, _, err := w.feeder.Next(t.Context()); err != nil {
			told++
		}
	}
	w.is("one without a name", map[core.RatingKey]ListState{core.MovieKey(1): ListWaiting, core.MovieKey(2): ListKept, core.MovieKey(3): ListKept})
	if told != 1 {
		t.Errorf("told %d times", told)
	}
	if _, wait, err := w.feeder.Next(t.Context()); err != nil || wait != listLookEvery {
		t.Errorf("waits %v, %v", wait, err)
	}
	w.noName = nil
	w.clock.db = w.clock.db.Add(listTitleRetry + time.Second)
	w.feed()
	if w.states()[core.MovieKey(1)] != ListKept {
		t.Error("it is not tried again")
	}
	// A source that cannot be read changes nothing and is asked again.
	w.failed = errors.New("away")
	check(t, w.s.LookAtList(t.Context(), "a:1"))
	if did, _, err := w.feeder.Next(t.Context()); !did || err == nil {
		t.Error(did, err)
	}
	if did, wait, err := w.feeder.Next(t.Context()); did || err != nil || wait != listErrorRetry {
		t.Error(did, wait, err)
	}
}

// Without a profile the list waits, and says so once.
func TestListWithoutProfile(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 10)...)
	profile := ""
	w.feeder.Profile = func(context.Context, int64, core.RatingKey) (string, error) { return profile, nil }
	told := 0
	for range 20 {
		if _, _, err := w.feeder.Next(ctx); err != nil {
			told++
		}
	}
	if l := must(w.svc.Lists(ctx, keeper))[0]; told != 1 || l.Trouble != ListNoProfile || l.Titles[ListWaiting] != 10 {
		t.Errorf("told %d times, %+v", told, l)
	}
	if _, wait, err := w.feeder.Next(ctx); err != nil || wait != listProfileRetry {
		t.Error(wait, err)
	}
	// With nothing that waits for one there is nothing the matter.
	w.exec(`UPDATE keep_list_titles SET state='stopped'`)
	w.read(films(1, 10)...)
	if l := must(w.svc.Lists(ctx, keeper))[0]; l.Trouble != ListFine {
		t.Errorf("nothing waits: %+v", l)
	}
	w.exec(`UPDATE keep_list_titles SET state='waiting'`)
	w.exec(`UPDATE keep_lists SET trouble=?`, ListNoProfile)
	w.read(films(1, 10)...)
	if l := must(w.svc.Lists(ctx, keeper))[0]; l.Trouble != ListNoProfile {
		t.Errorf("ten wait: %+v", l)
	}
	profile = "HD"
	w.clock.db = w.clock.db.Add(listProfileRetry + time.Second)
	w.feed()
	if l := must(w.svc.Lists(ctx, keeper))[0]; l.Trouble != ListFine || l.Titles[ListKept] != 10 {
		t.Errorf("%+v", l)
	}
}

// What a reading does with the titles that are kept, by what it says and by what
// there is of each.
func TestListLeaves(t *testing.T) {
	ctx := t.Context()
	never, held, both, show, empty := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.ShowKey(showNumber), core.ShowKey(77)
	w := newListsWorld(t, ListChoice{}, never, held, both, show, empty)
	w.feed()
	w.finish()
	w.feed()
	w.show, _ = w.keep(show)
	w.exec(`UPDATE keep_titles SET look_at=0 WHERE id=?`, w.show.ID)
	w.pass(20)
	w.hold(held)
	w.hold(both)
	w.hold(sxe(1, 1))
	must(w.svc.Keep(ctx, actor(2, "sources.manage"), both))
	all := map[core.RatingKey]ListState{never: ListKept, held: ListKept, both: ListKept, show: ListKept, empty: ListKept}
	w.is("at first", all)

	w.stamp = ListStamp{"a": "1"}
	w.read()
	w.is("missing for the first time", all)
	w.stamp = nil
	w.read()
	w.is("from other sources, for the first time", all)
	w.failed = errors.New("away")
	check(t, w.s.LookAtList(ctx, "a:1"))
	_, _, _ = w.feeder.Next(ctx)
	w.failed = nil
	w.is("a reading that failed", all)

	w.read()
	w.is("gone", map[core.RatingKey]ListState{held: ListLeft, show: ListLeft})
	if _, ok := w.keep(never); ok {
		t.Error("a film without a copy stays")
	}
	k, _ := w.keep(both)
	if r := must(w.s.Reasons(ctx, k.ID)); !slices.Equal(r, []Reason{{ReasonOwner, "2"}}) {
		t.Error("a person's film:", r)
	}
	// The film that is held: protected as any other, and nothing is done for it.
	f, ok := w.keep(held)
	if !ok || len(activeJobs(t, w.s, f)) != 0 || must(w.s.wanted(ctx, f.ID)) {
		t.Error("the held film", ok, activeJobs(t, w.s, f))
	}
	page := must(w.svc.Title(ctx, keeper, held, Evidence{}))
	if !page.Keeps[0].Left || page.Keeps[0].Rows[0].HoldID == 0 {
		t.Errorf("on the page: %+v", page.Keeps[0])
	}
	if _, err := w.svc.Act(ctx, keeper, held, ActionSearch); !errors.Is(err, ErrNotEligible) {
		t.Error("a search for it:", err)
	}
	// The show keeps what it has, and nothing else of it is kept.
	kept := func() (out []core.RatingKey) {
		check(t, w.s.each(ctx, showKeepsSQL, func(r *sql.Rows) error {
			var x showKeep
			var story string
			err := r.Scan(&x.id, &x.key, &x.profile, &x.none, &x.listed, &x.held, &story, &x.marked, &x.working)
			out = append(out, x.key)
			return err
		}, showReason(w.show.ID).Source))
		return out
	}
	w.pass(20)
	if got := kept(); !slices.Equal(got, []core.RatingKey{sxe(1, 1)}) {
		t.Error("of the show stay", got)
	}
	w.list2(t)
	w.pass(20)
	if got := kept(); len(got) != 1 {
		t.Error("an episode that came out later:", got)
	}
	e, _ := w.keep(sxe(1, 1))
	if must(w.s.wanted(ctx, e.ID)) {
		t.Error("something may be done for an episode of it")
	}
	if must(w.s.permitted(ctx, Job{KeepID: e.ID, Kind: JobSeason})) {
		t.Error("a season's job may be made")
	}
	// Back on the list it goes on.
	w.read(held, show)
	w.is("back", map[core.RatingKey]ListState{held: ListKept, show: ListKept})
	w.pass(20)
	if got := kept(); len(got) != 4 || !must(w.s.wanted(ctx, e.ID)) {
		t.Error("the show goes on with", got)
	}
	var told string
	check(t, w.s.each(ctx, `SELECT event,list_id,approved_by,actor FROM keep_history WHERE title_key=? ORDER BY id`, func(r *sql.Rows) error {
		var event string
		var list, by, who int64
		err := r.Scan(&event, &list, &by, &who)
		told += fmt.Sprintln(event, list == w.list.ID, by, who)
		return err
	}, held))
	if told != "kept true 1 0\nlist-left true 1 0\nlist-back true 1 0\n" {
		t.Error(told)
	}
}

// list2 adds an episode to the show of the catalogue.
func (w *listsWorld) list2(t *testing.T) {
	t.Helper()
	l := &w.showWorld.list
	l.Episodes = append(l.Episodes, core.ListedEpisode{Key: sxe(1, 4), Season: 1, Episode: 4, IDs: core.IDs{TMDB: 1004}, AirDate: day(4)})
	l.Seasons[0].Count = 4
	w.exec(`UPDATE keep_titles SET look_at=0 WHERE id=?`, w.show.ID)
}

// A person who keeps a show too, before it left its list or after, has it go on as
// any other show.
func TestLeftShowOfAPerson(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(strconv.FormatBool(before), func(t *testing.T) {
			ctx := t.Context()
			show := core.ShowKey(showNumber)
			w := newListsWorld(t, ListChoice{Shows: &Policy{Seasons: []int{1}}}, show)
			w.feed()
			w.show, _ = w.keep(show)
			w.pass(20)
			w.hold(sxe(1, 1))
			press := func() { must(w.svc.KeepShow(ctx, actor(2, "sources.manage"), show, &Policy{All: true})) }
			if before {
				press()
				w.read()
				w.is("a person keeps it too", map[core.RatingKey]ListState{})
			} else {
				w.read()
				w.pass(20)
				var looks, now int64
				check(t, w.db.QueryRowContext(ctx, `SELECT looks FROM keep_titles WHERE id=?`, w.show.ID).Scan(&looks))
				press()
				check(t, w.db.QueryRowContext(ctx, `SELECT looks FROM keep_titles WHERE id=?`, w.show.ID).Scan(&now))
				if now == looks {
					t.Error("nobody looks at the show after the press")
				}
				w.is("left", map[core.RatingKey]ListState{show: ListLeft})
			}
			w.pass(20)
			for e := 1; e <= 3; e++ {
				if k, ok := w.keep(sxe(1, e)); !ok || !must(w.s.wanted(ctx, k.ID)) {
					t.Errorf("episode %d is kept: %v", e, ok)
				}
			}
		})
	}
}

// A list never changes what somebody keeps already.
func TestListWidensNothing(t *testing.T) {
	ctx := t.Context()
	film, show, other := core.MovieKey(1), core.ShowKey(1), core.ShowKey(2)
	w := newListsWorld(t, ListChoice{Shows: &Policy{Future: true}}, film, show, other)
	two := actor(2, "sources.manage")
	person := w.svc
	person.ProfileFor = func(context.Context, int64, core.RatingKey) (string, error) { return "4K", nil }
	f := must(person.Keep(ctx, two, film))
	s := must(person.KeepShow(ctx, two, show, &Policy{Seasons: []int{2}}))
	w.feed()
	w.finish()
	w.feed()
	for _, was := range []Keep{f, s} {
		now := must(w.s.Get(ctx, was.ID))
		if now.Profile != "4K" || string(now.Monitor) != string(was.Monitor) || now.Revision != was.Revision {
			t.Errorf("was %+v\nis  %+v", was, now)
		}
		if r := must(w.s.Reasons(ctx, was.ID)); len(r) != 2 {
			t.Error(r)
		}
	}
	if n := len(must(w.s.Jobs(ctx, f.ID))); n != 1 {
		t.Errorf("%d jobs", n)
	}
	o, _ := w.keep(other)
	sh := must(w.s.readShow(ctx, o.ID))
	if sh.policy.All || !sh.policy.Future || !sh.policy.Since.Equal(testEpoch) {
		t.Errorf("a new show gets %+v", sh.policy)
	}
	// A request that was approved does: it is the wish of a person.
	must(w.s.Add(ctx, Keep{TitleKey: show, Scope: ScopeShow, Profile: "x"}, Reason{ReasonRequest, "8"}))
	if sh := must(w.s.readShow(ctx, s.ID)); !sh.policy.All || sh.profile != "4K" {
		t.Errorf("after a request: %+v", sh.policy)
	}
}

// What a person stops stays stopped, whatever the list says later.
func TestStopListTitle(t *testing.T) {
	ctx := t.Context()
	two := actor(2, "sources.manage")
	kept, waiting, shared, show := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.ShowKey(showNumber)
	w := newListsWorld(t, ListChoice{}, kept, waiting, shared, show)
	w.noName[waiting] = true
	for range 10 {
		_, _, _ = w.feeder.Next(ctx)
	}
	w.show, _ = w.keep(show)
	w.pass(20)
	w.hold(kept)
	w.hold(sxe(1, 1))
	must(w.svc.Keep(ctx, two, shared))
	if _, err := w.svc.UnkeepTitle(ctx, keeper, kept); !errors.Is(err, ErrNotFound) {
		t.Error("an Unkeep ends only what is the person's:", err)
	}
	if _, err := w.svc.Stop(ctx, actor(4, "sources.view"), kept); !errors.Is(err, ErrForbidden) {
		t.Error(err)
	}
	for _, key := range []core.RatingKey{kept, waiting, shared, show} {
		still, err := w.svc.Stop(ctx, keeper, key)
		if err != nil || still != (key == shared) {
			t.Error(key, still, err)
		}
		if _, err := w.svc.Stop(ctx, keeper, key); !errors.Is(err, ErrNotFound) {
			t.Error("again:", key, err)
		}
	}
	w.pass(20)
	w.noName = nil
	stopped := map[core.RatingKey]ListState{kept: ListStopped, waiting: ListStopped, shared: ListStopped, show: ListStopped}
	w.clock.db = w.clock.db.Add(listTitleRetry * 2)
	for _, has := range [][]core.RatingKey{w.has, nil, w.has} {
		w.read(has...)
		w.is("a later reading", stopped)
	}
	check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
	w.feed()
	w.is("the list off and on again", stopped)
	for _, key := range []core.RatingKey{kept, waiting, show, sxe(1, 1)} {
		if _, ok := w.keep(key); ok {
			t.Error("still kept:", key)
		}
	}
	var actors int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_history WHERE title_key=? AND event='stopped' AND actor=1 AND list_id=?`, kept, w.list.ID).Scan(&actors))
	if actors != 1 {
		t.Error("who stopped it is not told")
	}
	// Only a person brings it back, and the list has no part in it.
	k := must(w.svc.Keep(ctx, two, kept))
	w.read(kept)
	if r := must(w.s.Reasons(ctx, k.ID)); !slices.Equal(r, []Reason{{ReasonOwner, "2"}}) {
		t.Error(r)
	}
}

// now is the list as it is stored.
func (w *listsWorld) now() List {
	w.t.Helper()
	return must(w.svc.Lists(w.t.Context(), keeper))[0]
}

// All that turns up before the sources were read anew was there from the beginning, and
// nobody is asked about it; what is new later waits for a yes if there is much of it.
func TestListGrowth(t *testing.T) {
	ctx := t.Context()
	first := films(1, 40)
	w := newListsWorld(t, ListChoice{}, first[:10]...)
	w.stamp = ListStamp{"a": "1"}
	w.feed()
	w.read(first...) // the others were not matched yet
	w.stamp = ListStamp{"a": "2", "b": "1"}
	w.read(append(films(50, 30), first...)...) // nor was another source there
	if l := w.now(); l.Titles[ListKept]+l.Titles[ListWaiting] != 70 || !l.SettledAt.IsZero() {
		t.Fatalf("the beginning: %+v", l)
	}
	w.stamp = ListStamp{"a": "3", "b": "2"}
	first = append(films(50, 30), first...)
	w.read(first...)
	if w.now().SettledAt.IsZero() {
		t.Fatal("not settled")
	}
	w.read(append(films(100, 20), first...)...)
	if n := w.now().Titles; n[ListAsking] != 0 || n[ListKept]+n[ListWaiting] != 90 {
		t.Fatal("20 more, by the same stamp:", n)
	}
	has := append(append(films(200, 30), films(100, 20)...), first...)
	w.read(has...)
	if n := w.now().Titles; n[ListAsking] != 30 {
		t.Fatal("30 more:", n)
	}
	before := w.now()
	w.read(append(films(300, 40), has...)...)
	if err := w.svc.AnswerList(ctx, keeper, w.list.ID, before.Revision, true); !errors.Is(err, ErrStale) {
		t.Error("an answer to another question:", err)
	}
	has = append(films(300, 40), has...)
	asked := w.now()
	w.read(has...) // ordinary readings go on
	if got := w.now(); got.Revision != asked.Revision || got.Titles[ListAsking] != 70 {
		t.Error(got)
	}
	check(t, w.svc.AnswerList(ctx, keeper, w.list.ID, asked.Revision, true))
	w.read(has...)
	if n := w.now().Titles; n[ListAsking] != 0 || n[ListStopped] != 0 {
		t.Error("after a yes:", n)
	}
	has = append(films(400, 60), has...)
	w.read(has...)
	check(t, w.svc.AnswerList(ctx, keeper, w.list.ID, w.now().Revision, false))
	w.read(has...)
	if n := w.now().Titles; n[ListStopped] != 60 || n[ListAsking] != 0 {
		t.Error("after a no:", n)
	}
}

// The first build of a list can be stored while most of its titles are still being
// matched. The next one, which has them, belongs to the beginning; what the third one
// adds does not.
func TestListBeginning(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 100)...)
	for i, step := range []struct{ titles, asking int }{{100, 0}, {500, 0}, {700, 200}} {
		w.stamp = ListStamp{"a": fmt.Sprint(i)}
		w.read(films(1, step.titles)...)
		if n := w.now().Titles; n[ListAsking] != step.asking || n[ListKept]+n[ListWaiting] != step.titles-step.asking {
			t.Errorf("%d titles: %v", step.titles, n)
		}
	}
}

// Beside the last new reading's stamp another one is new, says nothing more of what is
// missing, or is a beginning.
func TestListStamp(t *testing.T) {
	for _, c := range []struct {
		last, now ListStamp
		want      listNews
	}{
		{nil, ListStamp{"a": "1"}, listOthers},
		{nil, nil, listOthers},
		{ListStamp{"a": "1"}, nil, listOthers},
		{ListStamp{"a": "1"}, ListStamp{"a": "1"}, listSame},
		{ListStamp{"a": "1"}, ListStamp{"a": "2"}, listAnew},
		{ListStamp{"a": "1"}, ListStamp{"b": "2"}, listOthers},
		{ListStamp{"a": "1", "b": "1"}, ListStamp{"a": "2", "b": "1"}, listSame},
		{ListStamp{"a": "1", "b": "1"}, ListStamp{"a": "2", "b": "2"}, listAnew},
		{ListStamp{"a": "1", "b": "1"}, ListStamp{"a": "1"}, listOthers},
		{ListStamp{"a": "1"}, ListStamp{"a": "1", "b": "1"}, listOthers},
		{ListStamp{"a": ""}, ListStamp{"a": ""}, listSame},
		{ListStamp{"a": "1"}, ListStamp{"a": ""}, listSame},
		{ListStamp{"a": ""}, ListStamp{"a": "1"}, listAnew},
		{ListStamp{"a": "1", "b": ""}, ListStamp{"a": "2", "b": ""}, listSame},
	} {
		if got := c.now.beside(c.last); got != c.want {
			t.Errorf("%v beside %v: %d, want %d", c.now, c.last, got, c.want)
		}
	}
}

// When a title is gone: after three new readings in a row without it, over 72 hours.
// Every reading is by another leader. Then the list has it again.
func TestListTitleGone(t *testing.T) {
	const missing, there = false, true
	type reading struct {
		hour  int
		stamp ListStamp
		has   bool
	}
	one := func(mark string) ListStamp { return ListStamp{"a": mark} }
	two := func(a, b string) ListStamp { return ListStamp{"a": a, "b": b} }
	var week, still []reading
	for i := range 10 {
		week = append(week, reading{1 + 16*i, one("1"), missing})
		still = append(still, reading{1 + 16*i, one("0"), missing})
	}
	film := core.MovieKey(1)
	for _, c := range []struct {
		name string
		all  []reading
		gone bool
	}{
		{"never read anew", still, false},
		{"one stamp ten times in a week", week, false},
		{"three in two hours", []reading{{1, one("1"), missing}, {2, one("2"), missing}, {3, one("3"), missing}}, false},
		{"three in two hours, and the last one again", []reading{{1, one("1"), missing}, {2, one("2"), missing}, {3, one("3"), missing}, {200, one("3"), missing}}, false},
		{"three in two hours, and one more", []reading{{1, one("1"), missing}, {2, one("2"), missing}, {3, one("3"), missing}, {73, one("4"), missing}}, true},
		{"two over four days", []reading{{1, one("1"), missing}, {97, one("2"), missing}}, false},
		{"three over 72 hours", []reading{{1, one("1"), missing}, {30, one("2"), missing}, {73, one("3"), missing}}, true},
		{"three over 71 hours", []reading{{1, one("1"), missing}, {30, one("2"), missing}, {72, one("3"), missing}}, false},
		{"back in between", []reading{{1, one("1"), missing}, {30, one("2"), missing}, {72, one("2"), there}, {73, one("3"), missing}, {80, one("4"), missing}, {90, one("5"), missing}}, false},
		{"one source does not answer", []reading{{1, one("1"), missing}, {2, two("1", "1"), missing}, {30, two("2", "1"), missing}, {80, two("3", "1"), missing}, {200, two("4", "1"), missing}}, false},
		{"a source that was never read", []reading{{1, two("1", ""), missing}, {30, two("2", ""), missing}, {80, two("3", ""), missing}, {200, two("4", ""), missing}}, false},
		{"another account", []reading{{1, one("1"), missing}, {30, one("2"), missing}, {80, ListStamp{"other": "9"}, missing}, {90, ListStamp{"other": "10"}, missing}, {100, ListStamp{"other": "11"}, missing}}, false},
	} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, held %t", c.name, held), func(t *testing.T) {
				w := newListsWorld(t, ListChoice{}, film, other)
				w.stamp = one("0")
				w.feed()
				if held {
					w.hold(film)
				}
				began := w.clock.db
				read := func(r reading) {
					w.clock.db, w.stamp = began.Add(time.Duration(r.hour)*time.Hour), r.stamp
					f := *w.feeder
					w.feeder = &f
					w.feeder.filling = false
					if w.read(other); r.has {
						w.read(film, other)
					}
				}
				for i, r := range c.all {
					read(r)
					if state := w.states()[film]; i < len(c.all)-1 && state != ListKept {
						t.Fatalf("%q after %d readings", state, i+1)
					}
				}
				want := map[bool]ListState{false: ListKept, true: map[bool]ListState{false: "", true: ListLeft}[held]}[c.gone]
				if state := w.states()[film]; state != want {
					t.Errorf("%q, want %q", state, want)
				}
				if _, kept := w.keep(film); kept != (held || !c.gone) {
					t.Errorf("is kept: %t", kept)
				}
				read(reading{c.all[len(c.all)-1].hour, c.all[len(c.all)-1].stamp, there})
				if state := w.states()[film]; state != ListKept {
					t.Errorf("on the list again: %q", state)
				}
			})
		}
	}
}

// What is not among the titles that were read of a longer list is not missing from it: it
// can be behind them. It only is not among the first ones, if those were all read.
func TestListLongerThanItsReading(t *testing.T) {
	film := core.MovieKey(1)
	third := []core.RatingKey{core.MovieKey(2), core.MovieKey(3), film}
	for _, c := range []struct {
		name    string
		choice  ListChoice
		longer  bool
		inOrder bool
		gaps    bool
		has     []core.RatingKey // then
		want    ListState
	}{
		{"all of it was read", ListChoice{}, false, true, false, films(2, 4), ""},
		{"it goes on", ListChoice{}, true, true, false, films(2, 4), ListKept},
		{"the first three, all of it read", ListChoice{First: 3}, false, true, false, films(2, 4), ""},
		{"the first three, and it goes on", ListChoice{First: 3}, true, true, false, films(2, 4), ""},
		{"the first three by another order, and it goes on", ListChoice{First: 3}, true, false, false, films(2, 4), ListKept},
		{"the first four, and it goes on after them", ListChoice{First: 4}, true, true, false, films(2, 4), ""},
		{"the first five, and it goes on after four", ListChoice{First: 5}, true, true, false, films(2, 4), ListKept},
		{"it has a gap", ListChoice{}, true, false, true, films(2, 4), ListKept},
		{"the first two, and it is the third now", ListChoice{First: 2}, false, true, false, third, ListBeyond},
		{"the first two, it is the third, and the list goes on", ListChoice{First: 2}, true, true, false, third, ListBeyond},
		{"the first two by another order, it is the third, and the list goes on", ListChoice{First: 2}, true, false, false, third, ListBeyond},
		{"the first two, it is the third, and the list has a gap", ListChoice{First: 2}, true, false, true, third, ListKept},
		{"the first two, it is away, and the list has a gap", ListChoice{First: 2}, true, false, true, films(2, 4), ListKept},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newListsWorld(t, c.choice, films(1, 3)...)
			w.feed()
			if state := w.states()[film]; state != ListKept {
				t.Fatalf("%q at first", state)
			}
			read := w.feeder.Read
			w.feeder.Read = func(ctx context.Context, source string) (ListReading, error) {
				in, err := read(ctx, source)
				in.Longer, in.InOrder, in.Gaps = c.longer, c.inOrder, c.gaps
				return in, err
			}
			for n := range listGoneReadings + 1 {
				w.clock.db, w.stamp = w.clock.db.Add(listGoneAfter), ListStamp{"ether": fmt.Sprint("later ", n)}
				w.read(c.has...)
			}
			if state := w.states()[film]; state != c.want {
				t.Errorf("%q, want %q", state, c.want)
			}
			if _, kept := w.keep(film); kept != (c.want == ListKept) {
				t.Errorf("is kept: %t", kept)
			}
		})
	}
}

// While a list has a gap "the first N" stays N: nothing goes, and no new one comes beyond
// N that are kept. Without a number new ones come as always.
func TestFirstOnesOfAListWithAGap(t *testing.T) {
	for _, first := range []int{0, 2} {
		w := newListsWorld(t, ListChoice{First: first}, films(1, 2)...)
		w.feed()
		gaps, read := true, w.feeder.Read
		w.feeder.Read = func(ctx context.Context, source string) (ListReading, error) {
			in, err := read(ctx, source)
			in.Longer, in.Gaps = gaps, gaps
			return in, err
		}
		has := films(1, 2)
		next := func(new core.RatingKey) {
			has = append([]core.RatingKey{new}, has...)
			w.clock.db, w.stamp = w.clock.db.Add(listGoneAfter), ListStamp{"ether": new.String()}
			w.read(has...)
		}
		for n := range 12 {
			next(core.MovieKey(int64(10 + n)))
			want := 2
			if first == 0 {
				want = 3 + n
			}
			if got := w.now().Titles; got[ListKept] != want || got[ListWaiting] != 0 {
				t.Fatalf("first %d, reading %d: %v", first, n, got)
			}
			if states := w.states(); states[core.MovieKey(1)] != ListKept || states[core.MovieKey(2)] != ListKept {
				t.Fatalf("first %d, reading %d: %v", first, n, states)
			}
		}
		if first == 0 {
			continue
		}
		// A place that is free again goes to the first of them.
		must(w.svc.Stop(t.Context(), keeper, core.MovieKey(2)))
		next(core.MovieKey(50))
		if states := w.states(); states[core.MovieKey(50)] != ListKept || states[core.MovieKey(21)] != ListBeyond || w.now().Titles[ListKept] != 2 {
			t.Errorf("one was stopped: %v", states)
		}
		// All of it came again: the first ones are those at the top.
		gaps = false
		for n := range listGoneReadings + 1 {
			next(core.MovieKey(int64(60 + n)))
		}
		if states := w.states(); states[core.MovieKey(63)] != ListKept || states[core.MovieKey(1)] == ListKept {
			t.Errorf("without a gap: %v", states)
		}
	}
}

// Nothing is begun for a title that waits and is missing, by whatever reading, and it
// goes on when it is back.
func TestListWaitingTitleMissing(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	w.addsOn, w.stamp = false, ListStamp{"a": "1"}
	w.feed()
	w.read(films(2, 2)...) // the same stamp
	w.is("missing", map[core.RatingKey]ListState{core.MovieKey(1): ListBeyond, core.MovieKey(2): ListWaiting, core.MovieKey(3): ListWaiting})
	w.stamp = ListStamp{"a": "2"}
	w.addsOn = true
	w.read(films(2, 2)...)
	if got := w.keptInOrder(); !slices.Equal(got, films(2, 2)) {
		t.Error("kept", got)
	}
	w.read(films(1, 3)...)
	if n := w.now().Titles; n[ListKept] != 3 {
		t.Error("back:", n)
	}
	// One that waits for a yes goes on waiting for it, and begins only when it is there.
	w.read(append(films(1, 3), films(100, 70)...)...)
	w.read(append(films(1, 3), films(100, 60)...)...)
	if n := w.now().Titles; n[ListAsking] != 70 {
		t.Fatal("asks for", n)
	}
	check(t, w.svc.AnswerList(t.Context(), keeper, w.list.ID, w.now().Revision, true))
	w.feed()
	if n := w.now().Titles; n[ListAsking] != 0 || n[ListBeyond] != 10 {
		t.Error("after a yes:", n)
	}
}

// Two titles that change places at the end of the first ones every day stay both.
func TestListFirstInTurn(t *testing.T) {
	w := newListsWorld(t, ListChoice{First: 3}, films(1, 4)...)
	w.stamp = ListStamp{"a": "start"}
	w.feed()
	for day := range 10 {
		w.clock.db = w.clock.db.Add(24 * time.Hour)
		w.stamp = ListStamp{"a": fmt.Sprint(day)}
		last := []core.RatingKey{core.MovieKey(4), core.MovieKey(3)}
		if day%2 == 1 {
			slices.Reverse(last)
		}
		w.finish()
		w.read(append(films(1, 2), last...)...)
		if n := w.now().Titles; n[ListKept] != 4 {
			t.Fatalf("day %d: %v", day, n)
		}
	}
	var told int
	check(t, w.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_history`).Scan(&told))
	if told != 4 {
		t.Errorf("%d events", told)
	}
	for day := range 4 { // it stays where it is
		w.clock.db = w.clock.db.Add(24 * time.Hour)
		w.stamp = ListStamp{"a": fmt.Sprint("then", day)}
		w.read(films(1, 4)...)
	}
	w.is("then", map[core.RatingKey]ListState{core.MovieKey(1): ListKept, core.MovieKey(2): ListKept, core.MovieKey(3): ListKept, core.MovieKey(4): ListBeyond})
}

// The first ones follow the list. Titles that move among them are no growth, and
// neither are those that somebody asked for by raising their number.
func TestListFirst(t *testing.T) {
	ctx := t.Context()
	all := films(1, 100)
	w := newListsWorld(t, ListChoice{First: 30}, append([]core.RatingKey{core.EpisodeKey(1, 1, 1), all[0]}, all...)...)
	w.feed()
	if n := w.now().Titles; n[ListKept]+n[ListWaiting] != 30 || n[ListBeyond] != 70 {
		t.Fatal(n)
	}
	for range 3 {
		w.finish()
		w.feed()
	}
	w.hold(all[0])
	turned := slices.Clone(all)
	slices.Reverse(turned)
	w.read(turned...)
	n := w.now().Titles
	if n[ListAsking] != 0 || n[ListLeft] != 1 || n[ListLeaving] != 0 || n[ListKept]+n[ListWaiting] != 30 || n[ListBeyond] != 69 {
		t.Error("the other end is first now:", n)
	}
	if _, ok := w.keep(all[1]); ok {
		t.Error("one that nothing is held of, and that fell out, is still kept")
	}
	// New ones, some of them among the first: the question is about all.
	w.read(append(append(films(200, 10), turned...), films(210, 20)...)...)
	if n := w.now().Titles; n[ListAsking] != 30 {
		t.Error("30 new ones:", n)
	}
	check(t, w.svc.AnswerList(ctx, keeper, w.list.ID, w.now().Revision, true))
	w.feed()
	if n := w.now().Titles; n[ListAsking] != 0 || n[ListKept]+n[ListWaiting] != 30 || w.states()[core.MovieKey(210)] != ListBeyond {
		t.Error("after a yes:", n)
	}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
	w.feed()
	if n := w.now().Titles; n[ListAsking]+n[ListBeyond]+n[ListLeft] != 0 || n[ListKept]+n[ListWaiting] != 130 {
		t.Error("the whole list was asked for:", n)
	}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", First: 200})) // fewer than all is no more
	w.read(append(films(300, 50), w.has...)...)
	if n := w.now().Titles; n[ListAsking] != 50 {
		t.Error("growth after a choice that asks for no more:", n)
	}
}

// The first ones of a list that turns over every day are followed for ten days: never
// a question, never more than so many wanted, and what is held is not lost.
func TestListFirstOfAnotherOrder(t *testing.T) {
	all := films(1, 200)
	w := newListsWorld(t, ListChoice{First: 20}, all...)
	held := map[core.RatingKey]bool{}
	for day := range 10 {
		turned := append(slices.Clone(all[day*17:]), all[:day*17]...)
		w.read(turned...)
		for range 4 {
			w.finish()
			w.feed()
		}
		n := w.now().Titles
		if n[ListAsking]+n[ListLeaving]+n[ListWaiting] != 0 || n[ListKept] != 20 || n[ListKept]+n[ListLeft]+n[ListBeyond] != 200 {
			t.Fatalf("day %d: %v", day, n)
		}
		states := w.states()
		for i, key := range turned[:20] {
			if states[key] != ListKept {
				t.Errorf("day %d: %v is %s", day, key, states[key])
			}
			if i%5 == 0 && !held[key] {
				w.hold(key)
				held[key] = true
			}
		}
		for key := range held {
			if _, ok := w.keep(key); !ok {
				t.Errorf("day %d: %v was held and is gone", day, key)
			}
		}
	}
}

// Another order of what is kept is not written; that of what waits counts.
func TestListOrder(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	w.feed()
	turned := films(1, 3)
	slices.Reverse(turned)
	if must(w.s.ReadList(t.Context(), w.now(), own(turned...))) {
		t.Error("another order of what is kept was written")
	}
	w.addsOn = false
	w.read(append(films(1, 3), films(20, 3)...)...)
	next := films(20, 3)
	slices.Reverse(next)
	w.read(append(films(1, 3), next...)...)
	w.addsOn = true
	w.finish()
	w.feed()
	if got := w.keptInOrder(); !slices.Equal(got[len(got)-3:], next) {
		t.Error(got)
	}
}

// An empty reading is one as any other: nothing more is begun, and the rest goes by the
// same rule. What the list shows is that it has none now.
func TestListWithoutTitles(t *testing.T) {
	ctx := t.Context()
	held, kept, waits := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	for name, source := range map[string]string{"what a friend had, who is none any more": "own", "a source that says so for days": "a"} {
		t.Run(name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{}, held, kept)
			w.stamp = ListStamp{"a": "0"}
			w.feed()
			w.hold(held)
			w.addsOn = false
			w.read(held, kept, waits)
			before := map[core.RatingKey]ListState{held: ListKept, kept: ListKept, waits: ListBeyond}
			began := w.clock.db
			empty := func(hour int, want map[core.RatingKey]ListState) {
				t.Helper()
				w.clock.db, w.has = began.Add(time.Duration(hour)*time.Hour), nil
				w.stamp = ListStamp{source: fmt.Sprint(hour)}
				check(t, w.s.LookAtList(ctx, "a:1"))
				w.addsOn = true // room comes, and what was taken off is not begun
				w.feed()
				w.is(fmt.Sprint("after ", hour, " hours"), want)
				if l := w.now(); l.Trouble != ListFine || l.Had != 0 {
					t.Errorf("after %d hours: %+v", hour, l)
				}
			}
			for _, hour := range []int{1, 20, 40, 71} {
				empty(hour, before)
			}
			empty(96, map[core.RatingKey]ListState{held: ListLeft})
			w.stamp = ListStamp{source: "back"}
			w.read(held, kept, waits)
			w.is("back", map[core.RatingKey]ListState{held: ListKept, kept: ListKept, waits: ListKept})
		})
	}
	none := newListsWorld(t, ListChoice{})
	none.feed()
	if l := none.now(); l.Trouble != ListFine || l.SettledAt.IsZero() {
		t.Errorf("a list that never had one: %+v", l)
	}
}

// Every build and every sync tells of a change. Where no list is on for its source,
// nothing is written.
func TestLookAtNoList(t *testing.T) {
	w := newListsWorld(t, ListChoice{})
	look := func(source string) int {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		check(t, w.s.LookAtList(ctx, source))
		return int(stats.WriteTransactions())
	}
	if n := look("b:1"); n != 0 {
		t.Errorf("%d transactions for a source without a list", n)
	}
	if look("a:1") == 0 {
		t.Error("nothing written for a list that is on")
	}
	check(t, w.svc.SwitchOffList(t.Context(), keeper, w.list.ID))
	if n := look("a:1"); n != 0 {
		t.Errorf("%d transactions for a list that is off", n)
	}
}

// Of a list for which nothing is gathered the first reading is the whole beginning, and
// what is added a minute later was added. For what is missing it is a list as any other.
func TestOwnList(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 10)...)
	read := func(titles ...core.RatingKey) {
		t.Helper()
		w.has = titles
		check(t, w.s.LookAtList(t.Context(), "a:1"))
		w.feed()
	}
	w.feed()
	if w.now().SettledAt.IsZero() {
		t.Error("not settled")
	}
	read(films(1, 40)...)
	if n := w.now().Titles; n[ListAsking] != 30 || n[ListKept] != 10 {
		t.Errorf("30 more: %v", n)
	}
	for hour := range 71 {
		w.clock.db = w.clock.db.Add(time.Hour)
		if read(films(2, 39)...); w.states()[core.MovieKey(1)] != ListKept {
			t.Fatalf("gone after %d hours", hour)
		}
	}
	w.clock.db = w.clock.db.Add(2 * time.Hour)
	read(films(2, 39)...)
	if state, has := w.states()[core.MovieKey(1)]; has {
		t.Errorf("after three days: %q", state)
	}
}

// A reading, a title to be kept and a failure are written only for the list as it
// was when they began.
func TestListVersion(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	during := func() {}
	read := w.feeder.Read
	w.feeder.Read = func(ctx context.Context, source string) (ListReading, error) {
		in, err := read(ctx, source)
		during()
		return in, err
	}
	once := func(do func()) { during = func() { during = func() {}; do() } }
	once(func() {
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
		must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", First: 1}))
	})
	if did, _, err := w.feeder.Next(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	w.is("a reading of before", map[core.RatingKey]ListState{})
	w.feed()
	w.is("read again", map[core.RatingKey]ListState{core.MovieKey(1): ListKept, core.MovieKey(2): ListBeyond, core.MovieKey(3): ListBeyond})

	w.failed = errors.New("away")
	check(t, w.s.LookAtList(ctx, "a:1"))
	once(func() { must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"})) })
	if did, _, err := w.feeder.Next(ctx); !did || err == nil {
		t.Fatal(did, err)
	}
	w.failed = nil
	w.feed()
	if n := w.now().Titles; n[ListKept] != 3 {
		t.Error("a failure of before put the new choice off:", n)
	}

	// Somebody tells of a change while the list is read.
	check(t, w.s.LookAtList(ctx, "a:1"))
	once(func() {
		check(t, w.s.LookAtList(ctx, "a:1"))
		w.has = films(1, 4)
	})
	w.feed()
	if n := len(w.states()); n != 4 {
		t.Errorf("the change was lost: %d titles", n)
	}

	profile := w.feeder.Profile
	w.has = films(1, 5)
	check(t, w.s.LookAtList(ctx, "a:1"))
	w.feeder.Profile = func(ctx context.Context, id int64, key core.RatingKey) (string, error) {
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
		return profile(ctx, id, key)
	}
	w.feed()
	if got := w.keptInOrder(); len(got) != 0 {
		t.Error("kept for a list that is off:", got)
	}
}

// A list that is switched off and on again before anything was seen to lets go of
// nothing until it was read.
func TestListOffAndOnBeforeReading(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	w.feed()
	check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
	w.failed = errors.New("away")
	if _, _, err := w.feeder.Next(ctx); err == nil {
		t.Fatal("not read")
	}
	w.feed()
	if n := len(w.keptInOrder()); n != 3 {
		t.Errorf("%d are kept", n)
	}
	w.failed = nil
	w.clock.db = w.clock.db.Add(listErrorRetry + time.Second)
	w.feed()
	if n := w.now().Titles; n[ListKept] != 3 {
		t.Error(n)
	}
}

// A list that is switched off leaves what is held, until that is let go of.
func TestListOff(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 30)...)
	w.feed()
	w.hold(core.MovieKey(1))
	w.hold(core.MovieKey(2))
	if err := w.svc.SwitchOffList(ctx, actor(4, "sources.view"), w.list.ID); !errors.Is(err, ErrForbidden) {
		t.Error(err)
	}
	for range 2 {
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	}
	w.read(films(1, 40)...) // of a list that is off nobody asks
	w.is("off", map[core.RatingKey]ListState{core.MovieKey(1): ListLeft, core.MovieKey(2): ListLeft})
	if got := w.keptInOrder(); len(got) != 2 {
		t.Error(got)
	}
	must(w.svc.Keep(ctx, actor(2, "sources.manage"), core.MovieKey(2)))
	if n := must(w.svc.LetGoOfLeft(ctx, keeper, w.list.ID, 2)); n != 2 {
		t.Errorf("let go of %d", n)
	}
	w.is("let go of", map[core.RatingKey]ListState{})
	if got := w.keptInOrder(); !slices.Equal(got, films(2, 1)) {
		t.Error(got)
	}
	l := must(w.svc.SwitchOnList(ctx, actor(2, "sources.manage"), ListChoice{Source: "a:1"}))
	if l.ID != w.list.ID || must(w.s.ListAt(ctx, "a:1")).By != 2 || !l.On || !l.SettledAt.IsZero() {
		t.Errorf("%+v", l)
	}
	w.feed()
	if n := len(w.states()); n != 40 {
		t.Errorf("%d titles after it is on again", n)
	}
}

// While an older server is there nothing is done; without a list nothing is asked.
func TestListsGate(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	asked, known := 0, false
	w.feeder.Known = func(context.Context) (bool, error) { asked++; return known, nil }
	if did, wait, err := w.feeder.Next(t.Context()); did || wait != listErrorRetry || err != nil {
		t.Error(did, wait, err)
	}
	known = true
	if w.feed() != 4 || asked == 0 {
		t.Error("not done after it left")
	}
	s, _, _ := newTestStore(t)
	none := &Lists{Store: s}
	if did, wait, err := none.Next(t.Context()); did || wait != 0 || err != nil {
		t.Error(did, wait, err)
	}
}

// What the feeder asks reads its indexes, with many jobs and titles there.
func TestListsPlans(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 1)...)
	ctx := t.Context()
	w.feed()
	for part := range slices.Chunk(films(1000, 10000), 500) {
		var titles, bindings, jobs, rows []any
		for _, key := range part {
			id := int64(key.TMDB()) + 100
			titles = append(titles, id, key, 1, 1)
			bindings = append(bindings, id, key)
			jobs = append(jobs, id, key, 1, 1, "add", "waiting", "no-release", ms(testEpoch.Add(time.Duration(id)*time.Minute)), id%2, 1, 1)
			rows = append(rows, w.list.ID, key, id, []ListState{ListWaiting, ListKept}[id%2], []int64{0, 0, 0, ms(testEpoch) + id}[id%4])
		}
		w.exec(`INSERT INTO keep_titles(id,title_key,created_at,updated_at) VALUES `+values(len(part), 4), titles...)
		w.exec(`INSERT INTO keep_bindings(keep_id,title_key) VALUES `+values(len(part), 2), bindings...)
		w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,due_at,rank,created_at,updated_at) VALUES `+values(len(part), 11), jobs...)
		w.exec(`INSERT INTO keep_list_titles(list_id,title_key,place,state,after_at) VALUES `+values(len(part), 5), rows...)
	}
	for part := range slices.Chunk(films(1, 5000), 500) {
		var rows []any
		for _, key := range part {
			n := key.TMDB()
			waits, look := []string{SeasonWaitsRelease, SeasonWaitsDue}[n%2], []any{nil, ms(testEpoch.Add(time.Duration(n) * time.Minute))}[n%2]
			if n%1000 < 2 {
				waits, look = []string{SeasonWaitsLead, SeasonWaitsSearch}[n%2], nil
			}
			rows = append(rows, core.ShowKey(n), 1, waits, look)
		}
		w.exec(`INSERT INTO keep_seasons(show_key,season,waits,look_at) VALUES `+values(len(part), 4), rows...)
	}
	for _, table := range []string{"keep_jobs", "keep_list_titles", "keep_titles", "keep_seasons"} {
		w.exec(`ANALYZE ` + table)
	}
	now := ms(testEpoch)
	counted := func(jobs string) string {
		return `SELECT title_key FROM ` + jobs + ` LIMIT ` + strconv.Itoa(listRows)
	}
	for _, q := range []planRow{
		{"jobs due", "keep_jobs_rank", counted(listJobsDueSQL + aheadSQL), []any{now + 3600_000, now, now}},
		{"jobs that wait for an account", "keep_jobs_wait_account", counted(listJobsWaitSQL(store.DialectOf(w.db))), []any{now}},
		{"shows due", "keep_titles_look", listShowsDueSQL, []any{now, 20}},
		{"leaving", "keep_list_titles_leaving", leavingTitleSQL, []any{now}},
		{"departures", "keep_list_titles_leaving", `SELECT EXISTS(` + leavingTitleSQL + `)`, []any{now}},
		{"waiting", "keep_list_titles_waiting", waitingTitleSQL, []any{now, now}},
		{"next", "keep_list_titles_after", nextAfterSQL, []any{now}},
		{"shows with seasons to be looked at", "keep_seasons_look", listShowsSQL[0], []any{now, 20}},
		{"shows with seasons with a release", "keep_seasons_lead_line", listShowsSQL[1], []any{20}},
		{"shows with seasons to be searched", "keep_seasons_search_line", listShowsSQL[2], []any{20}},
	} {
		plan := explain(t, w.db, q.query, q.args)
		if !strings.Contains(plan, q.index) || strings.Contains(plan, "SCAN keep_jobs\n") || strings.Contains(plan, "SCAN keep_list_titles\n") || strings.Contains(plan, "TEMP B-TREE") && !strings.Contains(q.query, "DISTINCT") || // twenty shows are told apart in memory
			strings.Contains(plan, "Seq Scan on keep_jobs") || strings.Contains(plan, "Seq Scan on keep_list_titles") {
			t.Errorf("%s does not read %s:\n%s", q.name, q.index, plan)
		}
	}
	if n := must(w.s.listWork(ctx, true, testEpoch)); n != 1 {
		t.Errorf("%d jobs at work", n)
	}
}

// The leader, the readings and people work on the same titles at once: nobody
// waits for the other in a circle, and nothing that was stopped is kept by the
// list afterwards.
func TestListsAndPeopleAtOnce(t *testing.T) {
	ctx := t.Context()
	has := append(films(1, 12), core.ShowKey(1), core.ShowKey(2))
	w := newListsWorld(t, ListChoice{}, has...)
	two := actor(2, "sources.manage")
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed []error
	run := func(do func(round int, key core.RatingKey) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := range 40 {
				if err := do(round, has[round*5%len(has)]); err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrStale) {
					mu.Lock()
					failed = append(failed, err)
					mu.Unlock()
				}
			}
		}()
	}
	run(func(int, core.RatingKey) error { _, _, err := w.feeder.Next(ctx); return err })
	run(func(round int, _ core.RatingKey) error {
		in := own(has...)
		if round%2 == 0 {
			in.Titles = has[:len(has)/2]
			if _, err := w.db.ExecContext(ctx, `UPDATE keep_list_titles SET missed=?,missed_at=1 WHERE state='kept'`, listGoneReadings-1); err != nil {
				return err
			}
		}
		_, err := w.s.ReadList(ctx, w.now(), in)
		return err
	})
	run(func(_ int, key core.RatingKey) error { _, err := w.svc.Keep(ctx, two, key); return err })
	run(func(round int, key core.RatingKey) error {
		var err error
		if round%4 == 3 {
			_, err = w.svc.Stop(ctx, keeper, key)
		} else {
			_, err = w.svc.unkeep(ctx, two, key, scopeOf(key))
		}
		return err
	})
	wg.Wait()
	if len(failed) > 0 {
		t.Fatal(errors.Join(failed...))
	}
	w.read(has...)
	if said := w.agree(); said != len(has) {
		t.Errorf("the list says something of %d titles", said)
	}
}

// agree checks that what a list says of each title and the reasons of its keep are
// the same, and returns of how many titles something is said.
func (w *listsWorld) agree() (said int) {
	w.t.Helper()
	type at struct {
		list int64
		key  core.RatingKey
	}
	says, reasons := map[at]ListState{}, map[at]string{}
	check(w.t, w.s.each(w.t.Context(), `SELECT list_id,title_key,state FROM keep_list_titles`, func(r *sql.Rows) error {
		var a at
		var state ListState
		err := r.Scan(&a.list, &a.key, &state)
		says[a] = state
		return err
	}))
	check(w.t, w.s.each(w.t.Context(), `SELECT CAST(r.source AS BIGINT),k.title_key,r.reason FROM keep_reasons r JOIN keep_titles k ON k.id=r.keep_id WHERE r.reason IN ('list','left')`, func(r *sql.Rows) error {
		var a at
		var reason string
		err := r.Scan(&a.list, &a.key, &reason)
		if reasons[a] != "" {
			w.t.Errorf("%v has two reasons of one list", a)
		}
		reasons[a] = reason
		return err
	}))
	for a, state := range says {
		want := map[ListState]string{ListKept: ReasonList, ListLeaving: ReasonList, ListLeft: ReasonLeft}[state]
		if got := reasons[a]; got != want && !(got == ReasonLeft && (state == ListWaiting || state == ListBeyond)) {
			w.t.Errorf("%v is %s, its reason %q", a, state, got)
		}
		delete(reasons, a)
	}
	for a, reason := range reasons {
		w.t.Errorf("%v has the reason %q, and the list does not say so", a, reason)
	}
	return len(says)
}

// A stop finds the title on a list that came to have it while it waited for another.
func TestStopSeesNewList(t *testing.T) {
	film := core.MovieKey(1)
	l := newListsWorld(t, ListChoice{}, film)
	l.feed()
	w := newRaceWorld(t, l.showWorld)
	must(l.svc.SwitchOnList(w.ctx, keeper, ListChoice{Source: "b:1"}))
	l.second = []core.RatingKey{film}
	hold := w.begin(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `SELECT id FROM keep_lists WHERE id=? FOR UPDATE`, l.list.ID)
		return err
	})
	done := w.start(func(ctx context.Context) error { _, err := l.svc.Stop(ctx, keeper, film); return err })
	l.feed()
	check(t, hold.Commit())
	check(t, <-done)
	l.feed()
	var stopped int
	check(t, w.db.QueryRowContext(w.ctx, `SELECT COUNT(*) FROM keep_list_titles WHERE state='stopped'`).Scan(&stopped))
	if _, kept := l.keep(film); kept || stopped != 2 {
		t.Errorf("kept %v, stopped on %d lists", kept, stopped)
	}
	l.agree()
}

// A stop waits for a list before it holds the title, as the leader takes them.
func TestStopLocksListFirst(t *testing.T) {
	film := core.MovieKey(1)
	w := newListsWorld(t, ListChoice{}, film)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("row lock probe")
	}
	w.feed()
	k, _ := w.keep(film)
	blocker, done := blockedWriter(t, w.db, `SELECT id FROM keep_lists WHERE id=? FOR UPDATE`, w.list.ID, func(ctx context.Context, tx *sql.Tx) error {
		svc := w.svc
		svc.Store = w.s.WithTx(tx)
		_, err := svc.Stop(ctx, keeper, film)
		return err
	})
	var got int64
	if err := blocker.QueryRowContext(t.Context(), `SELECT id FROM keep_titles WHERE id=? FOR UPDATE SKIP LOCKED`, k.ID).Scan(&got); err != nil {
		t.Error("the title was locked before the list:", err)
	}
	check(t, blocker.Rollback())
	check(t, <-done)
	w.is("stopped", map[core.RatingKey]ListState{film: ListStopped})
}

// A title that left its list and is held warns of nothing any more, and nothing is
// at work for it: a film, and the episodes of a show.
func TestLeftWarnsOfNothing(t *testing.T) {
	ctx := t.Context()
	film, show := core.MovieKey(1), core.ShowKey(showNumber)
	w := newListsWorld(t, ListChoice{}, film, show)
	w.feed()
	w.show, _ = w.keep(show)
	w.pass(20)
	w.hold(film)
	for _, key := range []core.RatingKey{sxe(1, 1), sxe(1, 2)} {
		w.hold(key)
		k, _ := w.keep(key)
		must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	}
	// The film's job and the first episode's have failed, the second's is waiting.
	e, _ := w.keep(sxe(1, 2))
	w.exec(`UPDATE keep_jobs SET binding_revision=(SELECT b.revision FROM keep_bindings b WHERE b.keep_id=keep_jobs.keep_id)`)
	w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',due_at=NULL WHERE keep_id<>?`, e.ID)
	var cursor string
	for done := false; !done; {
		var err error
		cursor, done, err = w.s.CheckNeeds(ctx, cursor)
		check(t, err)
	}
	warned := func() (n int) {
		check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_bindings WHERE job_need<>''`).Scan(&n))
		return n
	}
	if n := warned(); n != 2 {
		t.Fatalf("%d titles warn at first", n)
	}
	w.read()
	w.is("left", map[core.RatingKey]ListState{film: ListLeft, show: ListLeft})
	w.pass(20)
	var active int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE status IN ('queued','running','waiting') AND title_key<>?`, other).Scan(&active))
	if n := warned(); n != 0 || active != 0 {
		t.Errorf("%d titles warn, %d jobs are at work", n, active)
	}
	if len(w.keptInOrder()) != 4 {
		t.Error("kept:", w.keptInOrder())
	}
}

// An episode that a person switches on in a show only lists keep is theirs, as after a
// press on it: with one list or two, whatever is held of the show, and when the lists
// have left and let go. Switched off it is gone, whatever the lists want.
func TestOwnEpisodeOfListShow(t *testing.T) {
	ctx := t.Context()
	show, two := core.ShowKey(showNumber), actor(2, "sources.manage")
	for _, held := range []bool{true, false} {
		for _, lists := range []int{1, 2} {
			t.Run(fmt.Sprint(held, lists), func(t *testing.T) {
				w := newListsWorld(t, ListChoice{Shows: &Policy{Seasons: []int{1}}}, show)
				l := &w.showWorld.list
				l.Episodes = append(l.Episodes, core.ListedEpisode{Key: sxe(2, 1), Season: 2, Episode: 1, IDs: core.IDs{TMDB: 2001}, AirDate: day(9)})
				l.Seasons = append(l.Seasons, core.ListedSeason{Season: 2, Count: 1, Whole: true})
				if lists == 2 {
					w.second = []core.RatingKey{show}
					must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "b:1"}))
				}
				w.feed()
				w.show, _ = w.keep(show)
				w.pass(20)
				if held {
					w.hold(sxe(1, 1))
				}
				mine := []core.RatingKey{sxe(1, 2), sxe(2, 1)} // one the show keeps, and one it does not want
				own := func(when string) {
					t.Helper()
					for _, key := range mine {
						k, ok := w.keep(key)
						if !ok || !slices.Contains(must(w.s.Reasons(ctx, k.ID)), two.reason()) || !must(w.s.wanted(ctx, k.ID)) {
							t.Fatalf("%s: %v is kept: %v", when, key, ok)
						}
						jobs := activeJobs(t, w.s, k)
						if len(jobs) != 1 {
							t.Fatalf("%s: %v has %d jobs", when, key, len(jobs))
						}
						if rank, _ := w.s.rankNow(t, jobs[0]); rank != 0 {
							t.Errorf("%s: %v has the rank of a list", when, key)
						}
					}
				}
				for range 2 {
					for _, key := range mine {
						must(w.svc.ChooseEpisode(ctx, two, show, key, "", true))
					}
					own("switched on")
				}
				w.pass(20)
				own("after a pass")
				w.read()
				w.pass(20)
				own("after the first list left")
				w.second = []core.RatingKey{other}
				check(t, w.s.LookAtList(ctx, "b:1"))
				w.feed()
				w.pass(20)
				own("after all lists left")
				must(w.svc.LetGoOfLeft(ctx, keeper, w.list.ID, 1))
				if lists == 2 {
					must(w.svc.LetGoOfLeft(ctx, keeper, w.list.ID+1, 1))
				}
				w.pass(20)
				own("after what they left was let go")
				if _, ok := w.keep(show); ok {
					t.Error("the show stays")
				}

				w.read(show)
				w.show, _ = w.keep(show)
				w.pass(20)
				for _, key := range mine {
					must(w.svc.ChooseEpisode(ctx, two, show, key, "", false))
				}
				w.pass(20)
				for _, key := range mine {
					if _, ok := w.keep(key); ok {
						t.Error("switched off, and still kept:", key)
					}
				}
				must(w.svc.ChooseEpisode(ctx, two, show, sxe(1, 2), "", true))
				w.pass(20)
				k, _ := w.keep(sxe(1, 2))
				if r := must(w.s.Reasons(ctx, k.ID)); len(r) != 2 {
					t.Error("on again it is the person's and the show's:", r)
				}
			})
		}
	}
}

// Off takes a person's own reason away whoever keeps the show by then, and also from
// an episode that nobody had an id for when it was switched on.
func TestOwnEpisodeOff(t *testing.T) {
	ctx := t.Context()
	show, two := core.ShowKey(showNumber), actor(2, "sources.manage")
	mine := sxe(1, 2)
	for name, between := range map[string]func(w *listsWorld){
		"a list's show":         func(*listsWorld) {},
		"the person keeps it":   func(w *listsWorld) { must(w.svc.KeepShow(ctx, two, show, nil)) },
		"another person does":   func(w *listsWorld) { must(w.svc.KeepShow(ctx, actor(3, "sources.manage"), show, nil)) },
		"it has left its lists": func(w *listsWorld) { w.hold(sxe(1, 1)); w.read() },
	} {
		for _, known := range []bool{true, false} {
			for _, wanted := range []int{1, 2} { // the season the list wants
				t.Run(fmt.Sprintf("%s, id known %v, season %d", name, known, wanted), func(t *testing.T) {
					w := newListsWorld(t, ListChoice{Shows: &Policy{Seasons: []int{1}}}, show)
					e := &w.showWorld.list.Episodes[1]
					id := e.IDs
					if !known {
						e.IDs = core.IDs{}
					}
					w.feed()
					w.show, _ = w.keep(show)
					w.pass(20)
					if wanted == 2 {
						w.exec(`UPDATE keep_titles SET monitor=? WHERE id=?`, `{"seasons":[2],"future":false}`, w.show.ID)
						w.exec(`UPDATE keep_titles SET look_at=0 WHERE id=?`, w.show.ID)
						w.pass(20)
						if _, ok := w.keep(sxe(1, 3)); ok {
							t.Fatal("the season is wanted still")
						}
						if name == "it has left its lists" {
							must(w.svc.ChooseEpisode(ctx, two, show, sxe(1, 1), "", true))
						}
					}
					must(w.svc.ChooseEpisode(ctx, two, show, mine, "", true))
					between(w)
					e.IDs = id
					w.exec(`UPDATE keep_titles SET look_at=0 WHERE id=?`, w.show.ID)
					w.pass(20)
					if _, ok := w.keep(show); !ok { // nothing of it is held but what is the person's
						return
					}
					must(w.svc.ChooseEpisode(ctx, two, show, mine, "", false))
					w.pass(20)
					if k, ok := w.keep(mine); ok {
						t.Error("it is still kept:", must(w.s.Reasons(ctx, k.ID)))
					}
				})
			}
		}
	}
}

// What a person switched off stays off when the show leaves its list and comes back,
// although nothing of it is held.
func TestOffStaysWhenShowComesBack(t *testing.T) {
	ctx := t.Context()
	show, two := core.ShowKey(showNumber), actor(2, "sources.manage")
	w := newListsWorld(t, ListChoice{}, show)
	w.feed()
	w.show, _ = w.keep(show)
	w.pass(20)
	must(w.svc.ChooseEpisode(ctx, two, show, sxe(1, 2), "", false))
	w.read()
	w.pass(20)
	w.is("left", map[core.RatingKey]ListState{show: ListLeft})
	if got := w.keptInOrder(); !slices.Equal(got, []core.RatingKey{show}) {
		t.Error("kept while it has left:", got)
	}
	w.read(show)
	w.pass(20)
	if got := w.keptInOrder(); !slices.Equal(got, []core.RatingKey{show, sxe(1, 1), sxe(1, 3)}) {
		t.Error("kept when it is back:", got)
	}
	w.agree()
}

// A show that comes back takes the rows of its season searches as a search does.
func TestShowComesBackLockOrder(t *testing.T) {
	ctx := t.Context()
	show := core.ShowKey(showNumber)
	w := newListsWorld(t, ListChoice{}, show)
	w.feed()
	w.show, _ = w.keep(show)
	w.pass(20)
	w.hold(sxe(1, 1))
	w.read()
	first, second := must(w.s.add(ctx, Keep{TitleKey: sxe(2, 1), Profile: "HD"}, owner, "")), must(w.s.add(ctx, Keep{TitleKey: sxe(1, 9), Profile: "HD"}, owner, ""))
	for _, k := range []Keep{second, first} { // the other way round in the table and in its index
		w.exec(`INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile,searches) VALUES(?,?,?,?,1,1,'HD',3)`, k.ID, k.TitleKey, show, k.TitleKey.Season())
	}
	press := func(ctx context.Context, s *Store) error {
		_, err := (Service{Store: s, ProfileFor: w.svc.ProfileFor}).KeepShow(ctx, actor(2, "sources.manage"), show, nil)
		return err
	}
	if store.DialectOf(w.db) == store.Postgres {
		blocker, done := blockedWriter(t, w.db, `SELECT keep_id FROM keep_season_candidates WHERE keep_id=? FOR UPDATE`, first.ID, func(ctx context.Context, tx *sql.Tx) error { return press(ctx, w.s.WithTx(tx)) })
		var got int64
		if err := blocker.QueryRowContext(ctx, `SELECT keep_id FROM keep_season_candidates WHERE keep_id=? FOR UPDATE SKIP LOCKED`, second.ID).Scan(&got); err != nil {
			t.Error("the second was locked before the first:", err)
		}
		check(t, blocker.Rollback())
		check(t, <-done)
	} else {
		check(t, press(ctx, w.s))
	}
	var searches int
	check(t, w.db.QueryRowContext(ctx, `SELECT SUM(searches) FROM keep_season_candidates`).Scan(&searches))
	if searches != 0 {
		t.Errorf("%d searches count still", searches)
	}
}

// What is chosen in a left show is a person's too, and a person who keeps the show
// chooses for the show, as before.
func TestChooseInLeftShow(t *testing.T) {
	ctx := t.Context()
	show, two := core.ShowKey(showNumber), actor(2, "sources.manage")
	w := newListsWorld(t, ListChoice{}, show)
	w.feed()
	w.show, _ = w.keep(show)
	w.pass(20)
	w.hold(sxe(1, 1))
	w.read()
	w.pass(20)
	must(w.svc.ChooseEpisode(ctx, two, show, sxe(1, 2), "", true))
	w.pass(20)
	k, ok := w.keep(sxe(1, 2))
	if !ok || !slices.Equal(must(w.s.Reasons(ctx, k.ID)), []Reason{two.reason()}) {
		t.Error("kept:", ok)
	}
	must(w.svc.KeepShow(ctx, two, show, &Policy{Seasons: []int{2}}))
	must(w.svc.ChooseEpisode(ctx, two, show, sxe(1, 3), "", true))
	w.pass(20)
	k, _ = w.keep(sxe(1, 3))
	if r := must(w.s.Reasons(ctx, k.ID)); !slices.Equal(r, []Reason{showReason(w.show.ID)}) {
		t.Error("chosen in a person's show:", r)
	}
	// The person goes, the list's share stays left, and with it no choice.
	must(w.svc.UnkeepShow(ctx, two, show))
	w.pass(20)
	if _, ok := w.keep(sxe(1, 3)); ok {
		t.Error("what a person chose for a show they do not keep any more stays")
	}
	if _, ok := w.keep(sxe(1, 1)); !ok {
		t.Error("what is held went")
	}
}

// The policy of a show that rests is over: whoever wants it next brings theirs, and
// nothing that is held ends by that. Who edits a show that only lists keep keeps it
// from then on, as their edit says.
func TestLeftShowPolicy(t *testing.T) {
	ctx := t.Context()
	show := core.ShowKey(showNumber)
	one, two := Policy{Seasons: []int{1}}, Policy{Seasons: []int{2}}
	for _, c := range []struct {
		name string
		do   func(w *listsWorld, leave func())
		want Policy // stored at the end
		goes bool   // the held one of season 2 does
	}{
		{"edited, then left", func(w *listsWorld, leave func()) {
			k, _ := w.keep(show)
			must(w.svc.EditShow(ctx, keeper, k.ID, k.Revision, ShowEdit{Policy: &one}))
			leave()
		}, one, true},
		{"left, then edited", func(w *listsWorld, leave func()) {
			leave()
			k, _ := w.keep(show)
			must(w.svc.EditShow(ctx, keeper, k.ID, k.Revision, ShowEdit{Policy: &one}))
		}, one, false},
		{"left, then a person", func(w *listsWorld, leave func()) {
			leave()
			must(w.svc.KeepShow(ctx, actor(2, "sources.manage"), show, &two))
		}, two, false},
		{"edited, left, then a person", func(w *listsWorld, leave func()) {
			k, _ := w.keep(show)
			must(w.svc.EditShow(ctx, keeper, k.ID, k.Revision, ShowEdit{Policy: &one}))
			leave()
			must(w.svc.KeepShow(ctx, actor(2, "sources.manage"), show, &two))
		}, Policy{Seasons: []int{1, 2}}, false},
		{"left, then the same list with another choice", func(w *listsWorld, leave func()) {
			leave()
			must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Shows: &two}))
			w.read(show)
		}, two, false},
		{"a person beside the list, which leaves", func(w *listsWorld, leave func()) {
			must(w.svc.KeepShow(ctx, actor(2, "sources.manage"), show, &one))
			leave()
		}, Policy{All: true}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{Shows: &Policy{All: true}}, show)
			l := &w.showWorld.list
			for e := 1; e <= 2; e++ {
				l.Episodes = append(l.Episodes, core.ListedEpisode{Key: sxe(2, e), Season: 2, Episode: e, IDs: core.IDs{TMDB: int64(2000 + e)}, AirDate: day(10 + e)})
			}
			l.Seasons = append(l.Seasons, core.ListedSeason{Season: 2, Count: 2, Whole: true})
			w.feed()
			w.show, _ = w.keep(show)
			w.pass(20)
			w.hold(sxe(1, 1))
			w.hold(sxe(2, 1))
			c.do(w, func() { w.read() })
			w.pass(20)
			for _, key := range []core.RatingKey{sxe(1, 1), sxe(2, 1)} {
				if _, ok := w.keep(key); ok == (c.goes && key.Season() == 2) {
					t.Errorf("the held one of season %d is kept: %t", key.Season(), ok)
				}
			}
			sh := must(w.s.readShow(ctx, w.show.ID))
			if sh.left || sh.narrowed != nil || !reflect.DeepEqual(sh.policy.Policy, c.want.clean()) {
				t.Errorf("left %v, narrowed %v, wants %+v", sh.left, sh.narrowed, sh.policy.Policy)
			}
			for _, at := range [][2]int{{1, 2}, {2, 2}} {
				_, kept := w.keep(sxe(at[0], at[1]))
				if want := c.want.chooses(at[0]); kept != want {
					t.Errorf("the missing one of season %d is kept: %v", at[0], kept)
				}
			}
		})
	}
}

// work is every kind of work that can be under way for the film k.
var workOfFilm = map[string]func(w *listsWorld, k Keep){
	"no work": func(w *listsWorld, k Keep) { w.exec(`DELETE FROM keep_jobs WHERE keep_id=?`, k.ID) },
	"queued":  func(*listsWorld, Keep) {},
	"running": func(w *listsWorld, k Keep) {
		w.exec(`UPDATE keep_jobs SET status='running',owner_node='n',lease_until=?,due_at=NULL,adds=3,tried=4 WHERE id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=?)`, ms(testEpoch.Add(time.Hour)), k.ID)
	},
	"waiting for days": func(w *listsWorld, k Keep) {
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',adds=3,tried=4,wait_until=?,due_at=?,waiting_since=1 WHERE id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=?)`, ms(testEpoch.Add(72*time.Hour)), ms(testEpoch.Add(72*time.Hour)), k.ID)
	},
	"trying what the feeds brought": func(w *listsWorld, k Keep) {
		record := must(fedOffer{Picks: []Pick{{Version: 1, Source: "s", Release: "r", Content: hashA}}, Wait: ms(testEpoch.Add(72 * time.Hour)), Since: 1, Outcome: JobNoRelease}.encode())
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',adds=3,tried=4,wait_until=0,due_at=0,waiting_since=1,resume_release=? WHERE id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=?)`, record, k.ID)
	},
	"failed": func(w *listsWorld, k Keep) {
		w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',adds=10,due_at=NULL WHERE id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=?)`, k.ID)
		check(w.t, w.s.refreshNeeds(w.t.Context(), oneBinding, k.ID, int64(k.TitleKey)))
	},
	"a pick that failed": func(w *listsWorld, k Keep) {
		w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',reason='picked',due_at=NULL WHERE id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=?)`, k.ID)
		check(w.t, w.s.refreshNeeds(w.t.Context(), oneBinding, k.ID, int64(k.TitleKey)))
	},
	"an add is open": func(w *listsWorld, k Keep) {
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome='downloading',wait_until=?,due_at=? WHERE id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=?)`, ms(testEpoch.Add(time.Hour)), ms(testEpoch.Add(time.Hour)), k.ID)
		w.exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 SELECT 'd','p','torbox','a','c',?,'keep-new',id,keep_id,title_key,'','','a','authorized',?,?,? FROM keep_jobs WHERE id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=?)`, hashA, ms(testEpoch), ms(testEpoch), ms(testEpoch), k.ID)
	},
}

// filmAt is a film a list keeps, with a copy ("held"), one that was lost, or none.
func (w *listsWorld) filmAt(film core.RatingKey, copies string) Keep {
	w.t.Helper()
	k, _ := w.keep(film)
	if copies != "never" {
		w.hold(film)
		w.exec(`UPDATE keep_jobs SET binding_revision=2 WHERE keep_id=?`, k.ID)
	}
	if copies == "lost" {
		w.exec(`UPDATE keep_bindings SET hold_id=NULL WHERE keep_id=?`, k.ID)
	}
	return k
}

// at is how many jobs are at work for a film, how many bindings of it warn, and how
// many adds are open.
func (w *listsWorld) at(film core.RatingKey) (active, warns, open int) {
	w.t.Helper()
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT (SELECT COUNT(*) FROM keep_jobs j JOIN keep_titles t ON t.id=j.keep_id WHERE j.status IN ('queued','running','waiting') AND t.title_key=?),
 (SELECT COUNT(*) FROM keep_bindings WHERE title_key=? AND job_need<>''),(SELECT COUNT(*) FROM keep_dispatches)`, film, film).Scan(&active, &warns, &open))
	return active, warns, open
}

// Every way the last wish for a title goes and one comes again, with every kind of
// work under way for it.
func TestWantedComesAndGoes(t *testing.T) {
	ctx := t.Context()
	film := core.MovieKey(1)
	two := actor(2, "sources.manage")
	request := Reason{ReasonRequest, "8"}
	type way struct{ before, leave func(w *listsWorld) }
	none := func(*listsWorld) {}
	goes := map[string]way{
		"the list has it no more": {none, func(w *listsWorld) { w.read() }},
		"the list goes off":       {none, func(w *listsWorld) { check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID)); w.feed() }},
		"a person unkeeps it, after the list": {func(w *listsWorld) { w.read(); must(w.svc.Keep(ctx, two, film)) },
			func(w *listsWorld) { must(w.svc.UnkeepTitle(ctx, two, film)) }},
		"a request ends, after the list": {func(w *listsWorld) {
			w.read()
			must(w.s.Add(ctx, Keep{TitleKey: film, Profile: "HD"}, request))
			k, _ := w.keep(film)
			must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
		}, func(w *listsWorld) { k, _ := w.keep(film); must(w.s.RemoveReason(ctx, k.ID, request)) }},
	}
	comes := map[string]func(w *listsWorld){
		"the list has it again": func(w *listsWorld) {
			must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
			w.read(film)
		},
		"a person presses": func(w *listsWorld) { must(w.svc.Keep(ctx, two, film)) },
	}
	for way, go_ := range goes {
		for kind, busy := range workOfFilm {
			for _, copies := range []string{"held", "lost", "never"} {
				if copies == "never" && strings.HasSuffix(way, "after the list") {
					continue // it had ended with the list
				}
				for back, come := range comes {
					t.Run(way+"/"+kind+"/"+copies+"/"+back, func(t *testing.T) {
						w := newListsWorld(t, ListChoice{}, film)
						w.feed()
						k := w.filmAt(film, copies)
						go_.before(w)
						w.exec(`UPDATE keep_jobs SET binding_revision=(SELECT b.revision FROM keep_bindings b WHERE b.keep_id=keep_jobs.keep_id)`)
						busy(w, k)
						go_.leave(w)
						now, kept := w.keep(film)
						if kept != (copies != "never") {
							t.Fatal("kept:", kept)
						}
						active, warns, open := w.at(film)
						if active != 0 || warns != 0 || kept && must(w.s.wanted(ctx, now.ID)) || kind != "an add is open" && open != 0 {
							t.Fatalf("at rest: %d jobs, %d warnings, %d adds", active, warns, open)
						}
						w.agree()
						come(w)
						now, _ = w.keep(film)
						_, warns, _ = w.at(film)
						jobs := activeJobs(t, w.s, now)
						switch {
						case !must(w.s.wanted(ctx, now.ID)) || warns != 0:
							t.Error("not wanted, or it warns")
						case copies == "held":
							if len(jobs) != 0 {
								t.Error("it is held, and a job was made:", jobs)
							}
						case len(jobs) != 1 || jobs[0].Status != JobQueued || jobs[0].Adds != 0 || jobs[0].Tried != 0 || len(jobs[0].Attempts) != 0 || !jobs[0].WaitingSince.IsZero():
							t.Errorf("the work begins with %+v", jobs)
						default:
							if rank, due := w.s.rankNow(t, jobs[0]); !due || rank != map[bool]int{true: 1}[back == "the list has it again"] {
								t.Errorf("rank %d, due %v", rank, due)
							}
						}
					})
				}
			}
		}
	}
}

// Between the moment a list wants a title no more and the one in which that is seen
// to, the title and its work are as they were, whoever does something meanwhile.
func TestWhileLeaving(t *testing.T) {
	ctx := t.Context()
	film := core.MovieKey(1)
	two := actor(2, "sources.manage")
	marks := map[string]func(w *listsWorld){
		"off": func(w *listsWorld) { check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID)) },
		"gone from it": func(w *listsWorld) {
			w.overdue()
			must(w.s.ReadList(ctx, w.now(), own(other)))
		},
	}
	again := func(w *listsWorld) {
		if !w.now().On {
			must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
		}
		must(w.s.ReadList(ctx, w.now(), own(film, other)))
	}
	type end struct {
		state  ListState // of the list; of one that is held, if another
		held   ListState
		same   bool // its work goes on as it was
		people bool // it is a person's
		gone   bool // unless it is held
	}
	for name, c := range map[string]struct {
		do  func(w *listsWorld)
		end end
	}{
		"nothing":   {func(*listsWorld) {}, end{state: "", held: ListLeft, gone: true}},
		"a restart": {func(w *listsWorld) { l := *w.feeder; w.feeder = &l }, end{state: "", held: ListLeft, gone: true}},
		"a press":   {func(w *listsWorld) { must(w.svc.Keep(ctx, two, film)) }, end{same: true, people: true}},
		"a press and an unkeep": {func(w *listsWorld) {
			must(w.svc.Keep(ctx, two, film))
			must(w.svc.UnkeepTitle(ctx, two, film))
		}, end{state: "", held: ListLeft, gone: true}},
		"a stop":         {func(w *listsWorld) { must(w.svc.Stop(ctx, keeper, film)) }, end{state: ListStopped, held: ListStopped, gone: true}},
		"it is on again": {again, end{state: ListKept, held: ListKept, same: true}},
		"a second list": {func(w *listsWorld) {
			w.second = []core.RatingKey{film}
			must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "b:1"}))
			l := must(w.svc.Lists(ctx, keeper))[1]
			must(w.s.ReadList(ctx, l, own(w.second...)))
			must(w.s.db.ExecContext(ctx, `UPDATE keep_list_titles SET after_at=? WHERE state='leaving'`, ms(testEpoch.Add(time.Minute))))
			w.feed() // it keeps it first
			must(w.s.db.ExecContext(ctx, `UPDATE keep_list_titles SET after_at=0 WHERE state='leaving'`))
		}, end{same: true}},
	} {
		for how, mark := range marks {
			for kind, busy := range workOfFilm {
				for _, copies := range []string{"held", "never"} {
					t.Run(name+"/"+how+"/"+kind+"/"+copies, func(t *testing.T) {
						w := newListsWorld(t, ListChoice{}, film, other)
						w.feed()
						k := w.filmAt(film, copies)
						busy(w, k)
						look := func() string {
							var out string
							check(t, w.s.each(ctx, `SELECT id,status,outcome,adds,tried FROM keep_jobs WHERE keep_id=? ORDER BY id`, func(r *sql.Rows) error {
								var id, adds, tried int
								var status, outcome string
								err := r.Scan(&id, &status, &outcome, &adds, &tried)
								out += fmt.Sprintln(id, status, outcome, adds, tried)
								return err
							}, k.ID))
							return out
						}
						before := look()
						mark(w)
						w.agree()
						if !must(w.s.Departures(ctx)) || look() != before {
							t.Fatal("the title was seen to already")
						}
						if name == "a press" {
							switch kind {
							case "waiting for days":
								before = "" // hurried, as by a press on any list's title
							case "running": // taken from its step, which began for a list
								before = strings.Replace(before, "running", "queued", 1)
							}
						}
						c.do(w)
						w.feed()
						w.agree()
						want, held := c.end.state, copies == "held"
						if held {
							want = c.end.held
						}
						if got := w.states()[film]; got != want {
							t.Errorf("it is %q, want %q", got, want)
						}
						now, kept := w.keep(film)
						if want := !c.end.gone || held && want != ListStopped; kept != want {
							t.Fatal("kept:", kept)
						}
						if active, warns, _ := w.at(film); !c.end.same && (active != 0 || warns != 0) {
							t.Errorf("%d jobs, %d warnings", active, warns)
						}
						if c.end.same && before != "" && look() != before {
							t.Errorf("its work was\n%sand is\n%s", before, look())
						}
						if c.end.people {
							var of int
							check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE status IN ('queued','running','waiting') AND rank<>0 AND keep_id=?`, k.ID).Scan(&of))
							if of != 0 {
								t.Error("its job is not that person's")
							}
						}
						if kept && must(w.s.wanted(ctx, now.ID)) != c.end.same {
							t.Error("wanted:", !c.end.same)
						}
						if kept && slices.Contains(must(w.s.Reasons(ctx, now.ID)), two.reason()) != c.end.people {
							t.Error("whose it is")
						}
					})
				}
			}
		}
	}
}

// 5,000 films and 250 shows leave at once. Nothing begins for a list until all were
// seen to, and what a person presses meanwhile does.
func TestManyLeave(t *testing.T) {
	ctx := t.Context()
	const filmsLeft, showsLeft, episodes = 5000, 250, 12
	w := newListsWorld(t, ListChoice{}, films(1, 1)...)
	w.feed()
	source := strconv.FormatInt(w.list.ID, 10)
	id := int64(1000)
	h := must(w.s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashA}))
	insert := func(query string, columns int, rows [][]any) {
		for part := range slices.Chunk(rows, 500) {
			w.exec(query+values(len(part), columns), slices.Concat(part...)...)
		}
	}
	var titles, reasons, bindings, jobs, listed [][]any
	title := func(key core.RatingKey, scope Scope, reason Reason, held bool) int64 {
		id++
		titles = append(titles, []any{id, key, scope, "HD", 1, 1})
		reasons = append(reasons, []any{id, reason.Reason, reason.Source, 1})
		if scope == ScopeShow {
			return id
		}
		var hold any
		if held {
			hold = h.ID
		}
		bindings = append(bindings, []any{id, key, hold, store.BoolInt(held), 1})
		jobs = append(jobs, []any{id, key, 1, 1, "add", "waiting", "no-release", ms(testEpoch), 1, 1, 1})
		return id
	}
	for i, key := range films(1000, filmsLeft) {
		title(key, ScopeTitle, Reason{ReasonList, source}, i%2 == 0)
		listed = append(listed, []any{w.list.ID, key, i, ListKept})
	}
	for i := range showsLeft {
		key := core.ShowKey(int64(5000 + i))
		show := title(key, ScopeShow, Reason{ReasonList, source}, false)
		listed = append(listed, []any{w.list.ID, key, filmsLeft + i, ListKept})
		for e := range episodes {
			title(core.EpisodeKey(int64(5000+i), 1, e+1), ScopeTitle, showReason(show), e%2 == 0)
		}
	}
	insert(`INSERT INTO keep_titles(id,title_key,scope,profile,created_at,updated_at) VALUES `, 6, titles)
	insert(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES `, 4, reasons)
	insert(`INSERT INTO keep_bindings(keep_id,title_key,hold_id,ever_held,revision) VALUES `, 5, bindings)
	insert(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,due_at,rank,created_at,updated_at) VALUES `, 11, jobs)
	insert(`INSERT INTO keep_list_titles(list_id,title_key,place,state) VALUES `, 4, listed)

	begun := time.Now()
	check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	marked := time.Since(begun)
	visit := func() (got []int64) {
		must(w.s.WalkDueJobs(ctx, 64, Between{}, func(j Job) (bool, error) {
			got = append(got, j.KeepID)
			_, err := w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL WHERE id=?`, j.ID)
			return true, err
		}))
		return got
	}
	var longest time.Duration
	n := 0
	for ; ; n++ {
		if n%1000 == 500 {
			if got := visit(); len(got) != 0 {
				t.Fatalf("after %d: jobs of lists began: %v", n, got)
			}
			if n == 1500 {
				k := must(w.svc.Keep(ctx, actor(2, "sources.manage"), core.MovieKey(900)))
				if got := visit(); !slices.Equal(got, []int64{k.ID}) {
					t.Fatal("after a press:", got)
				}
			}
		}
		at := time.Now()
		did, _, err := w.feeder.Depart(ctx)
		check(t, err)
		if longest = max(longest, time.Since(at)); !did {
			break
		}
	}
	all := time.Since(begun)
	t.Logf("%d films and %d shows of %d episodes: marked in %v, seen to in %v, the longest one %v", filmsLeft, showsLeft, episodes, marked.Round(time.Millisecond), all.Round(time.Millisecond), longest.Round(time.Millisecond))
	var left, active, wrong int
	check(t, w.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM keep_list_titles WHERE state='left'),(SELECT COUNT(*) FROM keep_jobs WHERE status IN ('queued','running','waiting')),
 (SELECT COUNT(*) FROM keep_reasons WHERE reason='list')`).Scan(&left, &active, &wrong))
	if n != filmsLeft+showsLeft+1 || left != filmsLeft/2+showsLeft || active != 0 || wrong != 0 {
		t.Errorf("%d seen to, %d left, %d jobs at work, %d still wanted", n, left, active, wrong)
	}
	w.agree()
}

// The reasons of lists are the lists' own.
func TestListReasonsHaveOneWriter(t *testing.T) {
	ctx := t.Context()
	film := core.MovieKey(1)
	w := newListsWorld(t, ListChoice{}, film)
	w.feed()
	k, _ := w.keep(film)
	for _, r := range []Reason{w.list.reason(), w.list.left()} {
		if _, err := w.s.Add(ctx, k, r); !errors.Is(err, errListsOwn) {
			t.Error("added:", err)
		}
		if _, err := w.s.RemoveReason(ctx, k.ID, r); !errors.Is(err, errListsOwn) {
			t.Error("removed:", err)
		}
	}
	w.agree()
}

// What a list let go of wants nothing: once its copy went it is not held, and that is
// nobody's problem, for a film and in what a show adds up. A loss that was open before
// is looked at when it begins to rest.
func TestLeftAsksNothing(t *testing.T) {
	ctx := t.Context()
	film, show := core.MovieKey(1), core.ShowKey(showNumber)
	use := map[string]string{"p": "a"}
	for name, c := range map[string]struct {
		times int
		why   string
	}{
		"no loss is known": {}, "again and again": {RepeatedLosses, lossDaily}, "given up": {1, lossGivenUp},
		"a pick waits": {1, lossPick}, "another release": {1, lossAnother}, "its turn": {1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{}, film, show)
			w.feed()
			w.finish()
			w.feed()
			w.show, _ = w.keep(show)
			w.exec(`UPDATE keep_titles SET look_at=0 WHERE id=?`, w.show.ID)
			w.pass(20)
			var keeps []Keep
			for _, key := range []core.RatingKey{film, sxe(1, 1)} {
				w.hold(key)
				k, _ := w.keep(key)
				check(t, w.s.PutRoute(ctx, Route{HoldID: must(w.s.Bindings(ctx, k.ID))[0].HoldID, ProviderID: "p", AccountFP: "a", ItemID: "T", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
				w.exec(`UPDATE keep_routes SET status='gone'`)
				if c.times > 0 {
					w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,due,why) SELECT keep_id,hold_id,'a','gone',1,?,?,? FROM keep_bindings WHERE keep_id=?`, c.times, ms(w.clock.db.AddDate(1, 0, 0)), c.why, k.ID)
				}
				check(t, w.s.refreshNeeds(ctx, oneBinding, k.ID, int64(key)))
				keeps = append(keeps, k)
			}
			w.read()
			w.pass(20)
			for _, k := range keeps {
				rows, _, err := w.s.readRows(ctx, Evidence{Accounts: use}, ` WHERE b.keep_id=?`, k.ID)
				check(t, err)
				if r := rows[0]; r.State.String() != "not-held/left" || r.Status() != StatusWaiting || r.Warning != "" || r.Loss != nil {
					t.Errorf("%s: %s, %s, warns %q, loss %+v", k.TitleKey, r.State, r.Status(), r.Warning, r.Loss)
				}
				var later int
				check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_losses WHERE keep_id=? AND ended IS NULL AND due>?`, k.ID, ms(w.clock.db)).Scan(&later))
				if later != 0 {
					t.Errorf("the loss of %s is not looked at", k.TitleKey)
				}
			}
			all := must(w.s.showProgress(ctx, w.show.ID, use))
			if sum := all.sum(); sum.Status != StatusWaiting || all.warns != 0 {
				t.Errorf("the show: %+v, %d warn", sum, all.warns)
			}
		})
	}
}

// Whoever switches off an episode with an open loss waits for its hold before the loss is
// locked, as the owner's confirmation and a reading take them.
func TestSwitchOffLocksLossLast(t *testing.T) {
	ctx := t.Context()
	show, two := core.ShowKey(showNumber), actor(2, "sources.manage")
	w := newListsWorld(t, ListChoice{}, show)
	w.feed()
	w.show, _ = w.keep(show)
	w.pass(20)
	must(w.svc.ChooseEpisode(ctx, two, show, sxe(1, 1), "", true))
	w.hold(sxe(1, 1))
	k, _ := w.keep(sxe(1, 1))
	hold := must(w.s.Bindings(ctx, k.ID))[0].HoldID
	w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,due) VALUES(?,?,'a','gone',1,1,0)`, k.ID, hold)
	off := func(ctx context.Context, s *Store) error {
		_, err := s.chooseEpisode(ctx, two, show, sxe(1, 1), "", false, nil)
		return err
	}
	if store.DialectOf(w.db) == store.Postgres {
		blocker, done := blockedWriter(t, w.db, `SELECT id FROM keep_holds WHERE id=? FOR UPDATE`, hold, func(ctx context.Context, tx *sql.Tx) error { return off(ctx, w.s.WithTx(tx)) })
		var id int64
		if err := blocker.QueryRowContext(ctx, `SELECT id FROM keep_losses WHERE keep_id=? FOR UPDATE SKIP LOCKED`, k.ID).Scan(&id); err != nil {
			t.Error("the loss was locked before the hold:", err)
		}
		check(t, blocker.Rollback())
		check(t, <-done)
	} else {
		check(t, off(ctx, w.s))
	}
	if r := must(w.s.Reasons(ctx, k.ID)); slices.Contains(r, two.reason()) {
		t.Error("still kept for that person:", r)
	}
}

// With room for another title nobody waits for the accounts, also while none takes an add and
// Usenet goes on; without it that says when to look again.
func TestRoomFrom(t *testing.T) {
	now := time.UnixMilli(1_900_000_000_000)
	for _, tc := range []struct {
		usenet bool
		work   int
		room   bool
		from   time.Time
	}{{true, 0, true, time.Time{}}, {true, listAhead, false, now.Add(time.Minute)}, {false, 0, false, now.Add(time.Minute)}} {
		var f filling
		room, from, err := roomFor(t.Context(), nil, func(context.Context, time.Time) (time.Time, bool, error) { return now.Add(time.Minute), tc.usenet, nil }, &f,
			func(context.Context, bool, time.Time) (int, error) { return tc.work, nil }, now)
		if err != nil || room != tc.room || !from.Equal(tc.from) {
			t.Errorf("%+v: %t from %s, %v", tc, room, from, err)
		}
	}
}

// The places of lists are for titles: each has one, in however many versions it is, and also
// if one version is due while another waits for an account.
func TestListRoomIsForTitles(t *testing.T) {
	const search, wait, line, rest = `status='queued',due_at=0`,
		`status='waiting',outcome='waiting',wait_provider_id='p',wait_account_fp='a',wait_need='download',due_at=9000000000000`,
		`status='waiting',outcome='waiting',wait_provider_id='p',wait_account_fp='a',wait_need='add',due_at=9000000000000`,
		`status='waiting',outcome='no-release',due_at=9000000000000`
	world := func(n int) *listsWorld {
		w := newListsWorld(t, ListChoice{}, films(1, n)...)
		w.svc.Further = furtherOf
		w.feeder.InVersions = func(ctx context.Context, k Keep) Keep { return w.svc.InVersions(ctx, k) }
		w.feed()
		return w
	}
	for _, tc := range []struct {
		name        string
		auto, uhd   string
		takes, none int // titles at work of 4, while an account takes one, and while none does
	}{
		{"all are searched for", search, search, 4, 4},
		{"one is, the other waits for an account", search, wait, 4, 4},
		{"one is, the other is in line for an add", search, line, 4, 4},
		{"both wait for an account", wait, wait, 0, 4},
		{"both are in line for an add", line, line, 4, 4},
		{"one is in line, the other rests", line, rest, 4, 4},
		{"both rest", rest, rest, 0, 0},
	} {
		w := world(4)
		w.exec(`UPDATE keep_jobs SET ` + tc.auto + ` WHERE keep_id IN (SELECT id FROM keep_titles WHERE version_of IS NULL)`)
		w.exec(`UPDATE keep_jobs SET ` + tc.uhd + ` WHERE keep_id IN (SELECT id FROM keep_titles WHERE version_of IS NOT NULL)`)
		for takes, want := range map[bool]int{true: tc.takes, false: tc.none} {
			if n := must(w.s.listWork(t.Context(), takes, w.clock.db)); n != want {
				t.Errorf("%s, an account takes one: %v: %d at work, want %d", tc.name, takes, n, want)
			}
		}
	}

	w := world(100)
	kept := func() (n int) {
		check(t, w.db.QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT title_key) FROM keep_titles`).Scan(&n))
		return n
	}
	if n := kept(); n != listAhead {
		t.Errorf("%d titles are kept at first, want %d", n, listAhead)
	}
	w.exec(`UPDATE keep_jobs SET due_at=? WHERE keep_id IN (SELECT id FROM keep_titles WHERE version_of IS NULL)`, ms(w.clock.db.Add(48*time.Hour)))
	w.feed()
	if n := kept(); n != listAhead {
		t.Errorf("%d titles are kept while versions of the first ones wait", n)
	}
}

// Whose show an episode is that TMDB has no number of is in the catalogue: it takes the place
// of that show, for lists and for imports.
func TestListRoomOfEpisodesWithoutNumber(t *testing.T) {
	alloc := func(n int64) core.RatingKey {
		key, _ := core.AllocatedKey(core.KindEpisode, n)
		return key
	}
	one, two := core.ShowKey(7001), core.ShowKey(7002)
	for _, tc := range []struct {
		name  string
		shows map[core.RatingKey]core.RatingKey // of episodes with a job, 0 for one the catalogue does not know
		want  int
	}{
		{"two shows", map[core.RatingKey]core.RatingKey{alloc(1): one, alloc(2): two}, 2},
		{"two of one show", map[core.RatingKey]core.RatingKey{alloc(1): one, alloc(2): one}, 1},
		{"beside one with a number", map[core.RatingKey]core.RatingKey{alloc(1): one, core.EpisodeKey(7001, 1, 1): one}, 1},
		{"beside the seasons of its show", map[core.RatingKey]core.RatingKey{alloc(1): core.ShowKey(7000)}, 1},
		{"beside the seasons of another", map[core.RatingKey]core.RatingKey{alloc(1): one}, 2},
		{"two that nobody knows", map[core.RatingKey]core.RatingKey{alloc(1): 0, alloc(2): 0}, 2},
	} {
		w := newListsWorld(t, ListChoice{})
		nameTables(t, w.db)
		w.exec(`DELETE FROM catalog_titles`)
		if strings.HasPrefix(tc.name, "beside the") {
			w.seasons(core.ShowKey(7000), w.list.reason(), 3, SeasonWaitsSearch, nil)
		}
		for key, show := range tc.shows {
			if show != 0 {
				w.exec(`INSERT INTO catalog_titles(key,type,show_key) VALUES(?,'episode',?)`, key, show)
			}
			k := must(w.s.add(t.Context(), Keep{TitleKey: key, Profile: "HD"}, w.list.reason(), "a list"))
			w.exec(`DELETE FROM keep_jobs WHERE keep_id=?`, k.ID)
			w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,due_at,rank,created_at,updated_at) VALUES(?,?,1,1,'add','queued',0,1,1,1)`, k.ID, key)
		}
		if list, all := must(w.s.listWork(t.Context(), true, w.clock.db)), must(w.s.allWork(t.Context(), true, w.clock.db)); list != tc.want || all != tc.want {
			t.Errorf("%s: %d places for lists and %d for all, want %d", tc.name, list, all, tc.want)
		}
	}
}

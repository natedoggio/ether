package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Whoever asked hears once that a film is there, that something of a show is, or that the
// answer was no; not that somebody said yes, and nothing twice, also when it failed.
func TestAskersAreToldOnce(t *testing.T) {
	w := newAsksWorld(t)
	ctx := t.Context()
	var fails error
	var told []string
	hears := func(what string, want ...string) {
		t.Helper()
		told = nil
		if err := w.s.TellAskers(ctx, func(_ context.Context, viewer int64, q OwnRequest) error {
			told = append(told, fmt.Sprintf("%d: %d %s %v %s", viewer, q.Title.TMDB(), q.State, q.Here, q.Word))
			return fails
		}); !errors.Is(err, fails) {
			t.Errorf("%s: %v", what, err)
		}
		if !slices.Equal(told, want) {
			t.Errorf("%s: told %q, want %q", what, told, want)
		}
	}
	ready := func(key core.RatingKey) {
		t.Helper()
		k := must(w.s.Find(ctx, key, ScopeTitle, AutoSlot))
		must(w.db.ExecContext(ctx, `INSERT INTO keep_list(keep_id,status) VALUES(?,?) ON CONFLICT(keep_id) DO UPDATE SET status=excluded.status`, k.ID, int(StatusReady)))
	}
	no := core.MovieKey(502)
	w.ask(film, child, parent)
	w.ask(series, child)
	w.ask(no, parent)
	hears("nobody answered")
	check(t, w.answer(film, RequestAnswer{Yes: true}))
	check(t, w.answer(series, RequestAnswer{Yes: true}))
	hears("approved, and not there yet")
	check(t, w.answer(no, RequestAnswer{Word: "too long"}))
	fails = errors.New("no way there")
	hears("a no that does not get there", "12: 502 declined false too long")
	fails = nil
	hears("and is over")
	ready(film)
	hears("the film", "11: 501 approved true ", "12: 501 approved true ")
	show := must(w.s.Find(ctx, series, ScopeShow, AutoSlot))
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 1), Profile: "HD"}, showReason(show.ID)))
	says := func(state string, status ListStatus) {
		t.Helper()
		must(w.db.ExecContext(ctx, `INSERT INTO keep_list(keep_id,status,state) VALUES(?,?,?) ON CONFLICT(keep_id) DO UPDATE SET status=excluded.status,state=excluded.state`, show.ID, int(status), state))
	}
	says("show 0/10 0", StatusLooking)
	hears("an episode that is looked for")
	says("show 1/10 0", StatusLooking)
	hears("the first episode", "11: 9 approved true ")
	says("show 2/10 0", StatusLooking)
	hears("the second")
	says("show 10/10 0", StatusReady)
	hears("all told")

	var own []string
	for _, q := range must(w.s.OwnRequests(ctx, child, 10)) {
		own = append(own, fmt.Sprint(q.Title.TMDB(), " ", q.State, " ", q.Here))
	}
	if want := []string{"9 approved true", "501 approved true"}; !slices.Equal(own, want) {
		t.Errorf("their own %q, want %q", own, want)
	}
	if got := must(w.s.OwnRequests(ctx, parent, 1)); len(got) != 1 || got[0].Title != no || got[0].Word != "too long" {
		t.Errorf("another's %+v", got)
	}
	// Asked again after a no that was taken back, the next answer is told too.
	for _, q := range w.answered() {
		if q.Title == no {
			check(t, w.svc.AllowRequest(ctx, keeper, q.ID))
		}
	}
	w.ask(no, parent)
	check(t, w.answer(no, RequestAnswer{}))
	hears("another no", "12: 502 declined false ")
}

// partWorld is a show that people ask for parts of, and hears says who is told and what each
// sees of their own requests.
type partWorld struct {
	*asksWorld
	list *readyWorld
	n    int
}

func newPartWorld(t *testing.T) *partWorld {
	list, _ := newListWorld(t)
	return &partWorld{asksWorld: newAsksWorldOn(t, list.s, list.db, list.clock), list: list}
}

func (w *partWorld) asks(viewer int64, p Policy, a RequestAnswer) {
	w.Helper()
	check(w.T, w.svc.Ask(w.Context(), viewer, series, Asked{Via: "person", Shows: &p}))
	a.Yes = true
	check(w.T, w.answer(series, a))
}

func (w *partWorld) hears(what, want string) {
	w.Helper()
	var told, here []string
	check(w.T, w.s.TellAskers(w.Context(), func(_ context.Context, viewer int64, q OwnRequest) error {
		told = append(told, fmt.Sprint(viewer))
		return nil
	}))
	for _, viewer := range []int64{child, parent} {
		for _, q := range must(w.s.OwnRequests(w.Context(), viewer, 9)) {
			here = append(here, fmt.Sprint(viewer, " ", q.Here))
		}
	}
	if got := fmt.Sprint(told, " ", here); got != want {
		w.Errorf("%s: %s, want %s", what, got, want)
	}
}

// copyOf is an episode that the show keeps, with a copy that can be played.
func (w *partWorld) copyOf(season, episode int, airs time.Time) Keep {
	w.Helper()
	ctx, key := w.Context(), sxe(season, episode)
	show := must(w.s.Find(ctx, series, ScopeShow, AutoSlot))
	w.n++
	k, _ := w.list.readyTitle(key, w.n, "p", "a")
	must(w.db.ExecContext(ctx, `UPDATE keep_reasons SET reason='monitor',source=? WHERE keep_id=?`, fmt.Sprint(show.ID), k.ID))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_members(show_id,title_key,season,episode,airs_at,out) VALUES(?,?,?,?,?,0)`, show.ID, int64(key), season, episode, ms(airs)))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_list(keep_id,status,state) VALUES(?,?,'show 1/9 0') ON CONFLICT(keep_id) DO UPDATE SET status=excluded.status,state=excluded.state`, show.ID, int(StatusLooking)))
	return k
}

// Who asks for a part of a show hears of that, and not of what was there before. What they
// see of their requests says the same.
func TestAskersOfAPartOfAShow(t *testing.T) {
	w := newPartWorld(t)
	w.asks(child, Policy{Seasons: []int{1}}, RequestAnswer{})
	w.hears("nothing is there", "[] [11 false]")
	w.copyOf(1, 1, testEpoch.AddDate(-1, 0, 0))
	w.hears("the first season", "[11] [11 true]")
	w.asks(child, Policy{Seasons: []int{2}}, RequestAnswer{})
	w.asks(parent, Policy{Future: true}, RequestAnswer{})
	w.hears("the second season, and what is new", "[] [11 false 12 false]")
	w.copyOf(2, 1, testEpoch.AddDate(0, -1, 0))
	w.hears("an episode of the second", "[11] [11 true 12 false]")
	w.copyOf(1, 9, w.clock.db.AddDate(0, 0, 9))
	w.hears("a new one", "[12] [11 true 12 true]")
	w.hears("all told", "[] [11 true 12 true]")
}

// A copy that cannot be played is not there for whoever waits for it, as in the calendar.
func TestAskersWaitForWhatPlays(t *testing.T) {
	w := newPartWorld(t)
	w.asks(child, Policy{Seasons: []int{1}}, RequestAnswer{})
	w.copyOf(1, 1, testEpoch)
	w.hears("the first season", "[11] [11 true]")
	w.asks(child, Policy{Seasons: []int{2}}, RequestAnswer{})
	k := w.copyOf(2, 1, testEpoch)
	h := must(w.s.Bindings(w.Context(), k.ID))[0].HoldID
	do := func(q string, args ...any) {
		t.Helper()
		must(w.db.ExecContext(w.Context(), q, args...))
	}
	for _, tc := range []struct{ name, gone, back string }{
		{"lost", `UPDATE keep_routes SET status='gone' WHERE hold_id=?`, `UPDATE keep_routes SET status='present' WHERE hold_id=?`},
		{"on another account", `UPDATE keep_routes SET account_fp='before' WHERE hold_id=?`, `UPDATE keep_routes SET account_fp='a' WHERE hold_id=?`},
		{"dead in the vault", `UPDATE vault_releases SET dead=1 WHERE key=(SELECT vault_key FROM keep_holds WHERE id=?)`, `UPDATE vault_releases SET dead=0 WHERE key=(SELECT vault_key FROM keep_holds WHERE id=?)`},
		{"of another episode by now", `UPDATE keep_bindings SET renumbered_at=1,renumbered_revision=revision WHERE hold_id=?`, `UPDATE keep_bindings SET renumbered_at=NULL,renumbered_revision=NULL WHERE hold_id=?`},
		{"refused", `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,why) SELECT keep_id,hold_id,'refused','refused',1,1,'' FROM keep_bindings WHERE hold_id=?`, `DELETE FROM keep_losses WHERE hold_id=?`},
	} {
		do(tc.gone, h)
		w.hears(tc.name, "[] [11 false]")
		do(tc.back, h)
	}
	w.hears("there", "[11] [11 true]")
}

// With other seasons than they asked for people wait for what they got.
func TestAskersWaitForWhatTheyGot(t *testing.T) {
	w := newPartWorld(t)
	w.asks(child, Policy{Seasons: []int{1}}, RequestAnswer{Shows: &Policy{Seasons: []int{2}}})
	w.copyOf(1, 1, testEpoch)
	w.hears("what they asked for", "[] [11 false]")
	w.copyOf(2, 1, testEpoch)
	w.hears("what they got", "[11] [11 true]")

	// So with a yes that comes from their own list.
	w = newPartWorld(t)
	check(t, w.svc.Ask(t.Context(), child, series, Asked{Via: "watchlist", Shows: &Policy{Seasons: []int{1}}}))
	check(t, w.s.tx(t.Context(), func(tx *sql.Tx) error {
		return w.s.WithTx(tx).approveListed(t.Context(), child, List{By: 1, Shows: Policy{Seasons: []int{2}}}, series)
	}))
	must(w.s.Add(t.Context(), Keep{TitleKey: series, Scope: ScopeShow, Profile: "HD", Monitor: must(json.Marshal(ShowPolicy{Policy: Policy{Seasons: []int{2}}}))}, owner))
	w.copyOf(1, 1, testEpoch)
	w.hears("what they asked for", "[] [11 false]")
	w.copyOf(2, 1, testEpoch)
	w.hears("what the list keeps", "[11] [11 true]")
}

// However many wait for what is not there yet, each call looks at so many of them, asks once
// for what several wait for, and comes to all others in turn.
func TestAskersInTurn(t *testing.T) {
	w := newPartWorld(t)
	ctx := t.Context()
	w.asks(child, Policy{Seasons: []int{2}}, RequestAnswer{})
	w.copyOf(1, 1, testEpoch)
	must(w.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<250)
 INSERT INTO keep_request_people(request_id,viewer_id,via,wish,state,asked_at,answered_at) SELECT p.request_id,1000+n.i,p.via,p.wish,p.state,p.asked_at,p.answered_at FROM keep_request_people p CROSS JOIN n`))
	w.clock.db = w.clock.db.Add(time.Hour)
	w.ask(film, parent)
	check(t, w.answer(film, RequestAnswer{Word: "no"}))
	var told []int
	for range 6 {
		counted, stats := store.WithQueryStats(ctx)
		n := 0
		check(t, w.s.TellAskers(counted, func(context.Context, int64, OwnRequest) error { n++; return nil }))
		if told = append(told, n); stats.Queries() > 8 {
			t.Errorf("%d statements", stats.Queries())
		}
	}
	if want := []int{0, 0, 1, 0, 0, 0}; !slices.Equal(told, want) {
		t.Errorf("told %v, want %v", told, want)
	}
	w.copyOf(2, 1, testEpoch)
	n := 0
	for range 4 {
		check(t, w.s.TellAskers(ctx, func(context.Context, int64, OwnRequest) error { n++; return nil }))
	}
	if n != 251 {
		t.Errorf("%d are told, want 251", n)
	}
}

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

// listed is keep for a show that only a list wants.
func (h *household) listed(show int64, seasons ...int) Keep {
	h.t.Helper()
	for i, n := range seasons {
		for e := 1; e <= n; e++ {
			h.airs(show, i+1, e, day(1).AddDate(i, 0, e))
		}
	}
	k := h.wish(show)
	h.pass(k)
	return k
}

// wish has the list want the show.
func (h *household) wish(show int64) (k Keep) {
	h.t.Helper()
	check(h.t, h.s.tx(h.t.Context(), func(tx *sql.Tx) (err error) {
		k, err = h.s.WithTx(tx).keepShow(h.t.Context(), Keep{TitleKey: core.ShowKey(show), Scope: ScopeShow, Slot: AutoSlot, Profile: "HD"}, ShowPolicy{Policy: Policy{All: true}, Auto: true}, byList, nil)
		return err
	}))
	return k
}

// departs has a title wait to be let go of, from then on (0: now).
func (h *household) departs(after int64) {
	h.t.Helper()
	must(h.db.ExecContext(h.t.Context(), `INSERT INTO keep_lists(id,source,policy,created_at) VALUES(1,'a:1','{}',1) ON CONFLICT(id) DO NOTHING`))
	must(h.db.ExecContext(h.t.Context(), `INSERT INTO keep_list_titles(list_id,title_key,place,state,after_at) VALUES(1,?,0,'leaving',?) ON CONFLICT(list_id,title_key) DO UPDATE SET after_at=excluded.after_at`, core.MovieKey(1), after))
}

// The seasons of shows that people want come first in both lines, however new those
// of lists are.
func TestSeasonsPeopleFirst(t *testing.T) {
	h := newHousehold(t)
	h.listed(1, 1, 1)
	h.airs(1, 2, 2, h.clock.db.Add(-time.Hour))
	h.pass(must(h.s.Find(t.Context(), core.ShowKey(1), ScopeShow, AutoSlot)))
	h.keep(2, 1, 1)
	for h.missing() > 0 {
		if wait := h.work(); h.missing() > 0 {
			if wait <= 0 {
				t.Fatalf("nothing to wait for with %d missing", h.missing())
			}
			h.clock.db = h.clock.db.Add(wait)
		}
	}
	if want := []string{"2/2", "2/1", "1/2", "1/1"}; !slices.Equal(h.searches, want) {
		t.Errorf("searched %v, want %v", h.searches, want)
	}
	for _, line := range []string{SeasonWaitsLead, SeasonWaitsSearch} {
		must(h.db.ExecContext(t.Context(), `UPDATE keep_seasons SET waits=?,look_at=NULL`, line))
		first := must(h.seasons.inLine(t.Context(), map[string]string{SeasonWaitsLead: leadLineSQL, SeasonWaitsSearch: searchLineSQL}[line], h.clock.db, false, func(seasonKey, bool) bool { return true }, nil))
		if first == nil || first.show != core.ShowKey(2) {
			t.Errorf("%s: first %v", line, first)
		}
	}
}

// The season of an episode that came out after its show was imported comes before all others of
// imports and lists, however many there are and however new those of lists are; so do the offers
// for its show. An old episode without a date, which counts as out since the show brought it, does
// not have its season there.
func TestSeasonOfAnEpisodeAfterItsImport(t *testing.T) {
	h := newHousehold(t)
	ctx, at := t.Context(), h.clock.db
	for n := range 50 {
		h.airs(1, n+1, 1, at.AddDate(0, 0, -400+n))
	}
	h.airs(2, 1, 1, at.AddDate(0, 0, -300))
	h.airs(2, 1, 2, at.AddDate(0, 0, 2))
	h.airs(2, 2, 1, at.AddDate(0, 0, -200))
	h.airs(4, 1, 1, at.AddDate(0, 0, -300))
	h.airs(4, 1, 2, time.Time{})
	h.airs(4, 1, 3, at.AddDate(0, 0, -290))
	var shows []Keep
	for _, n := range []int64{1, 2, 4} {
		k := must(wishes(h.s).KeepShow(ctx, keeper, core.ShowKey(n), nil))
		must(h.db.ExecContext(ctx, `UPDATE keep_reasons SET imported=? WHERE keep_id=?`, ms(h.clock.t), k.ID))
		shows = append(shows, k)
	}
	for _, k := range shows {
		h.pass(k)
	}
	h.clock.t, h.clock.db = h.clock.t.AddDate(0, 0, 3), at.AddDate(0, 0, 3)
	h.airs(3, 1, 1, h.clock.db.Add(-time.Hour))
	h.pass(h.wish(3))
	h.pass(shows[1])
	for range 200 {
		if did, _, err := h.seasons.Next(ctx); err != nil || len(h.searches) > 0 || !did {
			check(t, err)
			break
		}
	}
	if len(h.searches) == 0 || h.searches[0] != "2/1" {
		t.Errorf("searched %v, want 2/1 first", h.searches)
	}
	check(t, h.s.each(ctx, `SELECT show_key,season,`+seasonRankSQL+` FROM keep_seasons`, func(rows *sql.Rows) error {
		var show core.RatingKey
		var season, rank int
		err := rows.Scan(&show, &season, &rank)
		if front := show == core.ShowKey(2) && season == 1; front != (rank == 0) {
			t.Errorf("show %d, season %d: rank %d", show.TMDB(), season, rank)
		}
		h.seasons.hints.hint(seasonKey{show, season}, h.clock.db)
		return err
	}))
	h.seasons.hints.ranks = nil
	lists := must(h.seasons.ofLists(ctx, nil, h.clock.db))
	for n, want := range map[int64]bool{1: true, 2: false, 3: true, 4: true} {
		if lists[core.ShowKey(n)] != want {
			t.Errorf("offers for show %d are a list's %t", n, !want)
		}
	}
}

// Only a lead that waits for an account to take its release has one of the five places.
// One that downloads has none, however long that lasts, so any number of them holds up no
// other season; nor has one whose job is over while its add is still open.
func TestSeasonsDownloadsTakeNoPlace(t *testing.T) {
	for _, tc := range []struct {
		name, set string
		next      bool // the next season gets its lead
	}{
		{"not begun", `status='queued'`, false},
		{"at work", `status='running'`, false},
		{"refused for a moment", `status='waiting',outcome='waiting'`, false},
		{"waits for an account", `status='waiting',outcome='waiting',wait_account_fp='a'`, false},
		{"downloads", `status='waiting',outcome='downloading'`, true},
		{"its download is read", `status='running',outcome='downloading'`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			later := ms(h.clock.db.Add(time.Hour))
			turns := func() {
				for range 200 {
					if did, _, err := h.seasons.Next(t.Context()); err != nil || !did {
						check(t, err)
						return
					}
				}
				t.Fatal("no end")
			}
			for n := range int64(3 * seasonLeads) {
				h.keep(n+1, 1)
			}
			leads := func() (n int) {
				check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs WHERE kind='season'`).Scan(&n))
				return n
			}
			turns()
			if n := leads(); n != seasonLeads {
				t.Fatalf("%d leads at first", n)
			}
			want := seasonLeads
			for range 2 {
				must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET `+tc.set+`,due_at=?`, later))
				if turns(); tc.next {
					want += seasonLeads
				}
				if n := leads(); n != want {
					t.Fatalf("%d leads, want %d", n, want)
				}
			}
			// None begins while every account is full, whatever became of those before.
			h.keep(100, 1)
			must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',outcome='downloading',due_at=?`, later))
			must(h.db.ExecContext(t.Context(), `INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, later))
			if turns(); leads() != want || h.waits(100, 1) != SeasonWaitsAccount {
				t.Errorf("%d leads with full accounts, want %d; the last waits for %q", leads(), want, h.waits(100, 1))
			}
		})
	}
}

// Of the five leads that wait for an account those of lists are four at the most: a season
// of a person's show gets the last place at once.
func TestSeasonsKeepAPlaceForPeople(t *testing.T) {
	h := newHousehold(t)
	turn := func() (of map[core.RatingKey]bool) {
		for range 200 {
			did, wait, err := h.seasons.Next(t.Context())
			check(t, err)
			if !did && wait <= 0 {
				break
			}
			if !did {
				h.clock.db = h.clock.db.Add(wait)
			}
			if wait > 4*time.Minute {
				break
			}
		}
		of = map[core.RatingKey]bool{}
		for _, j := range must(h.s.DueJobs(t.Context(), 20)) {
			of[j.TitleKey.Parent().Parent()] = true
		}
		return of
	}
	for n := int64(1); n <= 7; n++ {
		h.listed(n, 1)
	}
	if of := turn(); len(of) != seasonListLeads {
		t.Fatalf("lists have leads for %v", of)
	}
	h.keep(8, 1)
	if of := turn(); len(of) != seasonLeads || !of[core.ShowKey(8)] {
		t.Errorf("leads for %v", of)
	}
	h.keep(9, 1)
	if of := turn(); len(of) != seasonLeads || h.waits(9, 1) != SeasonWaitsLead {
		t.Errorf("leads for %v, the next waits for %q", of, h.waits(9, 1))
	}
}

// The line is read whole at each look, and the rank of each season by indexes alone.
func TestSeasonLineOfManyShows(t *testing.T) {
	h := newHousehold(t)
	tx := must(h.db.BeginTx(t.Context(), nil))
	exec := func(query string, args ...any) { must(tx.ExecContext(t.Context(), query, args...)) }
	for n := range int64(600) {
		show := core.ShowKey(n + 1)
		exec(`INSERT INTO keep_titles(id,title_key,scope,created_at,updated_at) VALUES(?,?,'show',1,1)`, n+1, show)
		exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,'1',1)`, n+1, []string{ReasonList, ReasonOwner}[n/599])
		for season := range 5 {
			exec(`INSERT INTO keep_seasons(show_key,season,waits,newest_at) VALUES(?,?,?,1)`, show, season+1, SeasonWaitsSearch)
		}
	}
	check(t, tx.Commit())
	for _, table := range []string{"keep_titles", "keep_reasons", "keep_seasons"} {
		must(h.db.ExecContext(t.Context(), `ANALYZE `+table))
	}
	plan := explain(t, h.db, searchLineSQL, nil)
	if strings.Contains(plan, "hashed SubPlan") {
		// PostgreSQL reads the reasons once for the whole line, not once a season.
		plan = strings.ReplaceAll(plan, "Seq Scan on keep_reasons v", "")
	}
	for _, scan := range []string{"SCAN s", "SCAN w", "SCAN v", "Seq Scan on keep_titles", "Seq Scan on keep_reasons"} {
		if strings.Contains(plan, scan) {
			t.Errorf("%s:\n%s", scan, plan)
		}
	}
	began := time.Now()
	first := must(h.seasons.inLine(t.Context(), searchLineSQL, h.clock.db, false, func(seasonKey, bool) bool { return true }, nil))
	t.Logf("3000 seasons in line: %s", time.Since(began))
	if first == nil || first.show != core.ShowKey(600) {
		t.Errorf("first %v", first)
	}
}

// Wherever a season of a list's show has come to, nothing is done for it while a
// title is to be let go of, and nobody is kept awake by that. A person's show goes on,
// and so does the list's afterwards.
func TestSeasonsWhileTitlesLeave(t *testing.T) {
	seen := map[string]bool{}
	for steps := range 12 {
		h := newHousehold(t)
		h.files = func(_ string, e core.ListedEpisode) bool { return e.Episode < 3 }
		h.listed(1, 3)
		over := false
		for range steps {
			did, _, err := h.seasons.Next(t.Context())
			check(t, err)
			if over = !did && h.jobs() > 0; !did && !over {
				break
			}
		}
		h.departs(0)
		season := seasonKey{core.ShowKey(1), 1}
		before, searches, sent, reads := must(h.s.readSeason(t.Context(), season)), len(h.searches), len(h.sent), len(h.reads)
		seen[before.waits], seen["a lead is over"] = true, seen["a lead is over"] || over && len(before.leads) > 0
		for range 3 {
			if did, wait, err := h.seasons.Next(t.Context()); did || wait != 0 && wait < time.Second || err != nil {
				t.Errorf("after %d: did %t, waits %s, %v", steps, did, wait, err)
			}
		}
		// The pass over the jobs leaves those of lists alone, too.
		const later = 1 << 40
		must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET due_at=due_at+?,retry_at=retry_at+? WHERE rank=1`, later, later))
		h.keep(2, 1)
		h.clock.db = h.clock.db.Add(time.Minute)
		h.seasons.Next(t.Context()) // counts what the list's lead is at
		h.work()
		if after := must(h.s.readSeason(t.Context(), season)); after.marks != before.marks || after.waits != before.waits || !after.lookAt.Equal(before.lookAt) || len(after.leads) != len(before.leads) ||
			slices.Contains(h.searches[searches:], "1/1") || slices.Contains(h.sent[sent:], "p1.1") || slices.Contains(h.reads[reads:], "p1.1") {
			t.Errorf("after %d: %+v, was %+v; searched %v, sent %v, read %v", steps, after, before, h.searches[searches:], h.sent[sent:], h.reads[reads:])
		}
		if h.waits(2, 1) != "" || !slices.Contains(h.sent, "p2.1") {
			t.Errorf("after %d: the person's show waits for %q, sent %v", steps, h.waits(2, 1), h.sent)
		}
		must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET due_at=due_at-?,retry_at=retry_at-? WHERE rank=1`, later, later))
		h.departs(ms(h.clock.db.Add(time.Hour))) // it could not be let go of just now
		h.clock.db = h.clock.db.Add(time.Minute)
		h.work()
		if n := h.missing(); n != 1 {
			t.Errorf("after %d: %d missing at the end", steps, n)
		}
	}
	for _, at := range []string{"", SeasonWaitsSearch, SeasonWaitsLead, "a lead is over"} {
		if !seen[at] {
			t.Errorf("never at %q", at)
		}
	}
}

// A lead that was decided on before a list let titles go is not begun after it.
func TestLeadWhileTitlesLeave(t *testing.T) {
	for _, lists := range []bool{true, false} {
		h := newHousehold(t)
		if lists {
			h.listed(1, 2)
		} else {
			h.keep(1, 2)
		}
		for range 9 {
			if _, _, err := h.seasons.Next(t.Context()); err != nil {
				t.Fatal(err)
			}
			if h.waits(1, 1) == SeasonWaitsLead {
				break
			}
		}
		st, f, show, err := h.s.lookAtSeason(t.Context(), seasonKey{core.ShowKey(1), 1}, seasonMeans{adds: true})
		check(t, err)
		step := nextStep(f)
		if step.do != stepLead {
			t.Fatalf("no lead: %+v", step)
		}
		h.departs(0)
		if err := h.s.startLead(t.Context(), show.id, st, step); errors.Is(err, ErrStale) != lists || err != nil && !lists {
			t.Errorf("lists %t: %v", lists, err)
		}
		if n := len(must(h.s.DueJobs(t.Context(), 9))); (n == 0) != lists {
			t.Errorf("lists %t: %d jobs", lists, n)
		}
	}
}

// A show that has left its lists gets nothing, nor has its seasons looked at again
// and again, and says so. When it is wanted again they begin anew.
func TestSeasonsOfLeftShow(t *testing.T) {
	h := newHousehold(t)
	ctx, season := t.Context(), seasonKey{core.ShowKey(1), 1}
	h.offers = func(core.ListedEpisode) string { return "p1.1:2*" }
	h.files = func(_ string, e core.ListedEpisode) bool { return e.Episode < 3 }
	k := h.listed(1, 4)
	h.work()
	h.want("wanted", 1, []string{"p1.1"}, 1, 2)
	check(t, h.s.tx(ctx, func(tx *sql.Tx) error { return h.s.WithTx(tx).leave(ctx, k, byList) }))
	if p := must(h.s.seasonProgress(ctx, k.TitleKey, h.inUse()))[1]; p.State != SeasonOff {
		t.Errorf("left: %+v", p)
	}
	h.work()
	h.want("left", 1, []string{"p1.1"}, 1, 2)
	before := must(h.s.readSeason(ctx, season))
	if !before.lookAt.IsZero() || before.waits != "" {
		t.Errorf("does not rest: %+v", before)
	}
	// Without a list from the catalogue the missing ones cannot be let go of yet.
	if _, done, err := h.s.ReconcileShow(ctx, k.ID, func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}, 50); err != nil || !done {
		t.Fatal(done, err)
	}
	if after := must(h.s.readSeason(ctx, season)); after.marks != before.marks || !after.lookAt.IsZero() || h.missing() != 2 {
		t.Errorf("a pass has it looked at: %+v", after)
	}
	// Nor is it the show's to get an episode that a person wants too.
	must(wishes(h.s).Keep(ctx, owner2, core.EpisodeKey(1, 1, 3)))
	must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled',due_at=NULL`))
	h.offers = func(core.ListedEpisode) string { return "other:2" }
	must(h.db.ExecContext(ctx, `UPDATE keep_seasons SET look_at=0,marks=marks+1`))
	h.clock.db = h.clock.db.Add(9 * 24 * time.Hour)
	h.work()
	h.want("a person's", 1, []string{"p1.1"}, 1, 2)
	h.days(10, k)
	h.want("ten days later", 1, []string{"p1.1"}, 1, 1)
	if p := must(h.s.seasonProgress(ctx, k.TitleKey, h.inUse()))[1]; p != (SeasonProgress{Held: 2, Wanted: 2}) {
		t.Errorf("ten days later: %+v", p)
	}
	h.wish(1)
	h.pass(k)
	h.work()
	if len(h.searches) != 2 {
		t.Errorf("wanted again: searched %v", h.searches)
	}
}

// A copy that is lost of a title that has left its list is not put back, and warns
// nobody, also if its repair was under way. Once a list has the title again it is.
func TestLostCopyOfLeftTitle(t *testing.T) {
	ctx := t.Context()
	film, show := core.MovieKey(2), core.ShowKey(showNumber)
	for _, tc := range []struct {
		name        string
		listed, one core.RatingKey // what the list has, and what has lost its copy
	}{{"a film", film, film}, {"an episode", show, sxe(1, 1)}} {
		for _, begun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, begun %t", tc.name, begun), func(t *testing.T) {
				w := newListsWorld(t, ListChoice{}, tc.listed)
				nameTables(t, w.db)
				w.feed()
				w.finish()
				w.show, _ = w.keep(tc.listed)
				w.exec(`UPDATE keep_titles SET look_at=0 WHERE scope='show'`)
				if tc.listed == show {
					w.pass(20)
				}
				w.hold(tc.one)
				k, _ := w.keep(tc.one)
				hold := must(w.s.Bindings(ctx, k.ID))[0].HoldID
				w.exec(`UPDATE keep_bindings SET file_path='x' WHERE keep_id=?`, k.ID)
				w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE keep_id=?`, k.ID)
				check(t, w.s.PutRoute(ctx, Route{HoldID: hold, ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: OriginAdded, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
				w.exec(`UPDATE keep_routes SET status='gone',gone_at=1`)
				must2(w.s.FindLosses(ctx, 0))
				if begun {
					if got := repairs(t, w.s, w.db); !slices.Equal(got, []int64{k.ID}) {
						t.Fatalf("on the list: began %v, %s", got, losses(t, w.s))
					}
				}
				lost := fmt.Sprintf("%d gone ", k.ID)
				w.read()
				if got := repairs(t, w.s, w.db); len(got) != 0 || losses(t, w.s) != lost+"not-wanted" || len(activeJobs(t, w.s, k)) != 0 {
					t.Fatalf("left: began %v, %s, jobs %+v", got, losses(t, w.s), activeJobs(t, w.s, k))
				}
				if need := w.need(k.ID); need != "" {
					t.Errorf("left, but it warns: %s", need)
				}
				w.read(tc.listed)
				w.exec(`UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE keep_id=? AND kind<>'put-back'`, k.ID)
				if got := repairs(t, w.s, w.db); !slices.Equal(got, []int64{k.ID}) {
					t.Errorf("on the list again: began %v, %s", got, losses(t, w.s))
				}
			})
		}
	}
}

// A person switches an episode on that is kept twice: the first keep never had a
// copy, so its press takes the season's row, and the second has lost one. Whoever
// has that loss and wants the season's row next, as a page of bindings does, gets it:
// the press has asked for all losses before (locks.go).
func TestSwitchedOnBesideLosses(t *testing.T) {
	ctx := t.Context()
	show := core.ShowKey(showNumber)
	w := newListsWorld(t, ListChoice{}, show)
	nameTables(t, w.db)
	w.feed()
	w.show, _ = w.keep(show)
	w.pass(20)
	first, second := w.find(sxe(1, 1)), w.find(sxe(1, 3))
	if first.ID >= second.ID {
		t.Fatal("not in this order")
	}
	w.hold(sxe(1, 3))
	w.exec(`UPDATE keep_bindings SET file_path='x',story=(SELECT story FROM keep_bindings WHERE keep_id=?) WHERE keep_id=?`, first.ID, second.ID)
	check(t, w.s.PutRoute(ctx, Route{HoldID: must(w.s.Bindings(ctx, second.ID))[0].HoldID, ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: OriginAdded, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	w.exec(`UPDATE keep_routes SET status='gone',gone_at=1`)
	must2(w.s.FindLosses(ctx, 0))
	w.exec(`UPDATE keep_losses SET due=9,why='given-up'`)
	id := must(w.s.Bindings(ctx, first.ID))[0].Story.id()
	marks := must(w.s.readSeason(ctx, seasonKey{show, 1})).marks
	press := func(ctx context.Context) error {
		_, err := w.svc.ChooseEpisode(ctx, actor(2, "sources.manage"), show, sxe(1, 1), id, true)
		return err
	}
	after := func() {
		t.Helper()
		if now := must(w.s.readSeason(ctx, seasonKey{show, 1})).marks; now == marks || losses(t, w.s) != fmt.Sprintf("%d gone due", second.ID) {
			t.Errorf("the season's row %d, was %d; losses %s", now, marks, losses(t, w.s))
		}
	}
	if store.DialectOf(w.db) != store.Postgres { // they take turns, but the press does the same
		check(t, press(ctx))
		after()
		return
	}
	r := newRaceWorld(t, w.showWorld)
	page := r.begin(func(ctx context.Context, tx *sql.Tx) error {
		return w.s.WithTx(tx).lockLosses(ctx, []string{""}, second.ID)
	})
	pressed := r.start(press)
	check(t, w.s.WithTx(page).lockSeasons(r.ctx, `show_key=?`, show))
	check(t, page.Commit())
	check(t, <-pressed)
	after()
}

func (w *listsWorld) need(keep int64) (need string) {
	w.t.Helper()
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT job_need FROM keep_bindings WHERE keep_id=?`, keep).Scan(&need))
	return need
}

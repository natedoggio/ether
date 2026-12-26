package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (w *listsWorld) withProfile(name string) (n int) {
	w.t.Helper()
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT COUNT(*) FROM keep_titles WHERE profile=?`, name).Scan(&n))
	return n
}

// dump is every row of the tables that a move must leave alone.
func dump(t *testing.T, s *Store, queries ...string) (out []string) {
	t.Helper()
	for _, q := range queries {
		rows := must(s.pool.QueryContext(t.Context(), q))
		cols := must(rows.Columns())
		for rows.Next() {
			row, to := make([]any, len(cols)), make([]any, len(cols))
			for i := range row {
				to[i] = &row[i]
			}
			check(t, rows.Scan(to...))
			out = append(out, fmt.Sprint(row))
		}
		check(t, rows.Close())
	}
	return out
}

// A move gives films, episodes, shows and an import's titles the other name and does
// nothing else; what a list still wrote with the old one follows with the next.
func TestMoveProfiles(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, append(films(1, 3), core.ShowKey(showNumber))...)
	w.feed()
	w.svc.ProfileFor = func(context.Context, int64, core.RatingKey) (string, error) { return "4K", nil }
	must(w.svc.Keep(ctx, keeper, core.MovieKey(50)))
	for i, profile := range []string{"HD", "4K", ""} {
		w.exec(`INSERT INTO keep_imports(source,item,by_id,profile,detail,created_at) VALUES('a',?,1,?,'{}',0)`, i, profile)
	}
	rest := []string{`SELECT id,title_key,scope,slot,monitor,target_providers,revision,updated_at FROM keep_titles ORDER BY id`,
		`SELECT * FROM keep_jobs ORDER BY id`, `SELECT * FROM keep_bindings ORDER BY keep_id,title_key`, `SELECT * FROM keep_history ORDER BY id`}
	before, had := dump(t, w.s, rest...), w.withProfile("HD")
	if had < 4 {
		t.Fatal("too little to move:", had)
	}
	var heard []string
	changes := 0
	defer w.s.OnEvidence(func(_ context.Context, keys []string) { heard = append(heard, keys...) })()
	defer w.s.OnChange(func(context.Context) { changes++ })()

	move := []ProfileMove{{From: "Never there", To: "4K"}, {From: "HD", To: "Full HD", Renamed: true}}
	check(t, w.s.MoveProfiles(ctx, move))
	if w.withProfile("HD") != 0 || w.withProfile("Full HD") != had || w.withProfile("4K") != 1 {
		t.Errorf("%d of %d moved", w.withProfile("Full HD"), had)
	}
	if got := dump(t, w.s, `SELECT profile FROM keep_imports ORDER BY item`); !slices.Equal(got, []string{"[Full HD]", "[4K]", "[]"}) {
		t.Errorf("imports %v", got)
	}
	if after := dump(t, w.s, rest...); !slices.Equal(after, before) {
		t.Errorf("more changed than the name:\n%s\nwas\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
	if !slices.Equal(heard, []string{""}) || changes != 0 {
		t.Errorf("heard %q, %d changes", heard, changes)
	}
	check(t, w.s.MoveProfiles(ctx, move))
	if len(heard) != 1 {
		t.Error("a second time it wrote again")
	}

	// The list read the settings before the save and writes after the move.
	w.read(append(w.has, films(60, 2)...)...)
	if n := w.withProfile("HD"); n != 2 {
		t.Fatalf("%d with the old name", n)
	}
	if err := w.s.AsLeader("another", 7).MoveProfiles(ctx, move); !errors.Is(err, ErrNotLeader) || w.withProfile("HD") != 2 {
		t.Error("one that leads no more moved them:", err)
	}
	check(t, w.s.MoveProfiles(ctx, move))
	if w.withProfile("HD") != 0 || w.withProfile("Full HD") != had+2 {
		t.Error("what the list wrote late stays behind")
	}
}

// The list somebody looks at goes on counting after a rename. After a removal it is out
// of date, and a pick from it says so.
func TestMoveProfilesAndCandidates(t *testing.T) {
	for _, renamed := range []bool{true, false} {
		f := newReviewFixture(t)
		ctx := t.Context()
		f.review = func(context.Context) (core.KeepReview, error) {
			return core.KeepReview{Eligible: []core.Release{torrentRow(1, "Film.2029.2160p.WEB.H265-GRP")}}, nil
		}
		must(f.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done'`))
		token := must(f.svc.SearchCandidates(ctx, keeper, f.film.TitleKey)).Eligible[0].Token
		check(t, f.s.MoveProfiles(ctx, []ProfileMove{{From: f.film.Profile, To: "Other", Renamed: renamed}}))
		got := must(f.svc.Candidates(ctx, keeper, f.film.TitleKey))
		_, err := f.svc.Pick(ctx, keeper, f.film.TitleKey, token)
		if renamed && (got.State != CandidatesReady || got.Profile != "Other" || err != nil) {
			t.Errorf("renamed: %s with %s, %v", got.State, got.Profile, err)
		}
		if !renamed && (got.State != CandidatesStale || !errors.Is(err, ErrChoiceStale)) {
			t.Errorf("removed: %s, %v", got.State, err)
		}
	}
	for _, renamed := range []bool{true, false} {
		f := newSeasonFixture(t)
		f.keep(1)
		if got := f.press(1); got.State != CandidatesReady {
			t.Fatal(got.State)
		}
		k := must(f.s.Find(t.Context(), seasonEp(1), ScopeTitle, AutoSlot))
		check(t, f.s.MoveProfiles(t.Context(), []ProfileMove{{From: k.Profile, To: `The "Other" & more`, Renamed: renamed}}))
		if got := f.read(1); (got.State == CandidatesReady) != renamed {
			t.Errorf("a season's list, renamed %t: %s", renamed, got.State)
		}
	}
}

// Counting and the notice of a profile that is not there: one for a name, however many
// titles have it, and none for a name that leads to another.
func TestProfilesGone(t *testing.T) {
	o := newOwner(t)
	there := map[string]bool{"HD": true}
	o.s.SetProfiles(func(name string) bool { return there[name] })
	for i, profile := range []string{"HD", "Old", "Old", "Older"} {
		must(o.s.Add(o.Context(), Keep{TitleKey: core.MovieKey(int64(i + 1)), Profile: profile}, owner))
	}
	must(o.s.Add(o.Context(), Keep{TitleKey: core.ShowKey(5), Scope: ScopeShow, Profile: "Old"}, owner))
	o.exec(`INSERT INTO keep_imports(source,item,by_id,profile,detail,created_at) VALUES('a',1,1,'Old','{}',0)`)
	want := []ProfileUse{{Name: "HD", Titles: 1}, {Name: "Old", Titles: 2, Shows: 1, Imports: 1, Gone: true}, {Name: "Older", Titles: 1, Gone: true}}
	if got := must(o.s.ProfileUses(o.Context())); !slices.Equal(got, want) {
		t.Errorf("%+v", got)
	}
	o.hears("at once", 0)
	o.hears("after a while", 2*alertEvery, "profile 4", "profile 1")
	o.hears("no more of it", alertEvery)
	there["Old"] = true
	o.hears("one is there again", alertEvery)
	due := must(o.s.ProfilesGone(o.Context()))
	if len(due) != 1 || due[0].Name != "Older" {
		t.Errorf("%+v", due)
	}

	// Chosen before the message went out: there is nothing to tell any more.
	there["Older"], there["Old"] = true, true
	must(o.s.Add(o.Context(), Keep{TitleKey: core.MovieKey(9), Profile: "New"}, owner))
	o.due()
	o.clock.db = o.clock.db.Add(2 * alertEvery)
	alerts := o.due()
	if len(alerts) != 1 || alerts[0].Profile != "New" {
		t.Fatalf("%+v", alerts)
	}
	there["New"] = true
	if err := o.s.TellAlert(o.Context(), alerts[0], nil); !errors.Is(err, ErrStale) {
		t.Error(err)
	}
}

// Nothing is searched by hand for a title whose profile is gone, and it says why.
func TestProfileGoneRefusesSearch(t *testing.T) {
	f := newReviewFixture(t)
	f.svc.KnownProfile = func(string) bool { return false }
	_, act := f.svc.Act(t.Context(), keeper, f.film.TitleKey, ActionSearch)
	_, list := f.svc.SearchCandidates(t.Context(), keeper, f.film.TitleKey)
	if !errors.Is(act, ErrProfileGone) || !errors.Is(list, ErrProfileGone) || f.calls() != 0 {
		t.Errorf("%v, %v, %d calls", act, list, f.calls())
	}
}

func TestProfileGoneRefusesSeasonSearch(t *testing.T) {
	f := newSeasonFixture(t)
	f.keep(1)
	f.svc.KnownProfile = func(string) bool { return false }
	if _, err := f.svc.SearchSeason(t.Context(), f.manager, seasonEp(1)); !errors.Is(err, ErrProfileGone) {
		t.Error(err)
	}
}

// Twenty thousand titles are one statement, which reads the table once.
func TestMoveProfilesAtScale(t *testing.T) {
	const n = 20_000
	s, db, _ := newTestStore(t)
	must(db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO keep_titles(title_key,profile,created_at,updated_at) SELECT CAST(? AS BIGINT)+i,'HD',0,0 FROM n`, n, int64(core.MovieKey(0))))
	for name, read := range map[string]func() error{
		"what is kept with each": func() error { _, err := s.ProfileUses(t.Context()); return err },
		"a turn with nothing to do": func() error {
			return s.MoveProfiles(t.Context(), []ProfileMove{{From: "Old", To: "HD"}, {From: "Older", To: "HD"}})
		},
	} {
		began := time.Now()
		for range 10 {
			check(t, read())
		}
		t.Logf("%s: %v", name, time.Since(began)/10)
	}
	ctx, stats := store.WithQueryStats(t.Context())
	check(t, s.MoveProfiles(ctx, []ProfileMove{{From: "HD", To: "Full HD", Renamed: true}}))
	if uses := must(s.ProfileUses(t.Context())); len(uses) != 1 || uses[0].Titles != n || uses[0].Name != "Full HD" {
		t.Errorf("%+v", uses)
	}
	if ran := len(stats.Statements()); ran > 20 {
		t.Errorf("%d statements", ran)
	}
	// Shows among them, whose seasons wait for a source, get another profile in as few.
	must(db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<400) INSERT INTO keep_titles(title_key,scope,profile,created_at,updated_at) SELECT CAST(? AS BIGINT)+i*CAST(? AS BIGINT),'show',CASE WHEN i<=200 THEN 'Full HD' ELSE 'Other' END,0,0 FROM n`, int64(core.ShowKey(0)), int64(core.ShowKey(1)-core.ShowKey(0))))
	must(db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5) INSERT INTO keep_seasons(show_key,season,waits) SELECT k.title_key,n.i,'source' FROM keep_titles k CROSS JOIN n WHERE k.scope='show'`))
	ctx, stats = store.WithQueryStats(t.Context())
	began := time.Now()
	check(t, s.MoveProfiles(ctx, []ProfileMove{{From: "Full HD", To: "Other"}}))
	var asked int
	check(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_seasons WHERE waits=''`).Scan(&asked))
	t.Logf("another profile for %d titles and 200 shows: %d statements, %v", n, len(stats.Statements()), time.Since(began))
	if ran := len(stats.Statements()); asked != 1000 || ran > 40 {
		t.Errorf("%d seasons asked in %d statements", asked, ran)
	}
	d := store.DialectOf(db)
	for _, q := range []planRow{
		{"titles", "", moveTitlesSQL(d, false), []any{"B", "A"}},
		{"what looks at once", "keep_jobs_active", movedWaitsSQL + ` ORDER BY id` + store.ForUpdate(d), []any{"A"}},
		{"imports", "", moveImportsSQL, []any{"B", "A", "a"}},
		{"the names in use", "", profilesUsedSQL(2, true), []any{"A", "B", "A", "B"}},
		{"the numbers", "", profileUsesSQL(true), nil},
	} {
		plan := explain(t, db, q.query, q.args)
		t.Logf("%s:\n%s", q.name, plan)
		if strings.Contains(plan, "CORRELATED") || strings.Contains(plan, "Nested Loop") && strings.Count(plan, "Seq Scan") > 1 {
			t.Errorf("%s reads the table more than once a name:\n%s", q.name, plan)
		}
		if d != store.Postgres && !strings.Contains(plan, q.index) {
			t.Errorf("%s goes without %s:\n%s", q.name, q.index, plan)
		}
	}
}

// A rename in the middle of an import: the title gets the name that the row has by then.
// Without a name of its own the row is not renamed, and the leader has to look again.
func TestImportUnderRename(t *testing.T) {
	for _, chosen := range []bool{true, false} {
		s, _, _ := newTestStore(t)
		ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
		confirm := ImportConfirm{}
		if chosen {
			confirm.Profiles = map[int]string{4: "Best"}
		} else {
			turn.Profile = func(context.Context, int64, core.RatingKey) (string, error) { return "Best", nil }
		}
		check(t, svc.BeginImport(ctx, keeper, "one", "", []ImportItem{importFilm(1)}))
		turnImports(t, turn)
		check(t, svc.ConfirmImport(ctx, keeper, "one", confirm))
		move, woken := []ProfileMove{{From: "Best", To: "Better", Renamed: true}}, 0
		defer s.OnChange(func(context.Context) { woken++ })()
		r, _, err := s.nextImport(ctx, must(s.DatabaseTime(ctx)), true, true)
		check(t, err)
		check(t, s.MoveProfiles(ctx, move))
		check(t, turn.bring(ctx, r, must(s.DatabaseTime(ctx)), true))
		k := must(s.Find(ctx, core.MovieKey(1), ScopeTitle, AutoSlot))
		if chosen && k.Profile != "Better" || !chosen && (k.Profile != "Best" || woken == 0) {
			t.Errorf("chosen %t: kept with %s, woken %d times", chosen, k.Profile, woken)
		}
	}
}

// A pass of a show that read it before a rename writes nothing with the old name.
func TestShowPassUnderRename(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3)
	w.pass(20)
	sh := w.read()
	check(t, w.s.MoveProfiles(t.Context(), []ProfileMove{{From: sh.profile, To: "Other", Renamed: true}}))
	wrote := false
	if err := w.s.showTx(t.Context(), sh, func(*Store) error { wrote = true; return nil }); !errors.Is(err, ErrStale) || wrote {
		t.Error(err, wrote)
	}
}

// The search of a season that nobody asked for leaves out the episodes whose profile is
// gone: it does not begin for them, and nothing is counted or written down.
func TestSeasonSearchWithoutProfile(t *testing.T) {
	f := newAutoFixture(t)
	f.keep(1)
	f.keep(2)
	gone := map[string]bool{}
	f.s.SetProfiles(func(name string) bool { return !gone[name] })
	f.profile(2, "Old")
	gone["Old"] = true
	ran := f.auto(2)
	if ran.Started || len(f.few) != 0 || f.wait(2) != (SeasonWait{}) {
		t.Errorf("%+v, asked %d times, %+v", ran, len(f.few), f.wait(2))
	}
	var said int
	check(t, f.s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_history WHERE event=?`, EventSeasonSearched).Scan(&said))
	if said != 0 {
		t.Errorf("%d in the history", said)
	}
	if ran := f.auto(1, 2); !ran.Started || !slices.Equal(ran.Ranked, seasonEps(1)) || f.wait(2).Tries+f.wait(2).Searches != 0 {
		t.Errorf("beside another: %+v, %+v", ran, f.wait(2))
	}
}

// The turn of such a season passes, and it goes on by itself once a person chose.
func TestSeasonTurnWithoutProfile(t *testing.T) {
	h := newHousehold(t)
	gone := true
	h.s.SetProfiles(func(string) bool { return !gone })
	h.keep(5, 2)
	h.work()
	if len(h.searches) != 0 {
		t.Fatalf("searched %v", h.searches)
	}
	gone = false
	h.clock.db = h.clock.db.Add(2 * seasonRetry)
	h.work()
	if len(h.searches) != 1 {
		t.Errorf("searched %v", h.searches)
	}
}

// A name that leads to another profile is no profile's any more: before the titles have the
// other one nothing is searched for them, and no try counts.
func TestSeasonTurnBeforeAProfileMoves(t *testing.T) {
	h := newHousehold(t)
	h.s.SetSeasonSources(func(as core.KeepAsker) (bool, bool) { return true, as.Profile != "Old" })
	h.answersOf = map[string]core.SourceAnswer{"Old": core.SourceFailed} // it is refused
	h.keep(5, 2)
	h.set(5, 0, "Old")
	h.work()
	w := h.searched(5, 1)
	if len(h.searches) != 0 || w.Tries != 0 {
		t.Errorf("searched %v, %+v", h.searches, w)
	}
	check(t, h.s.MoveProfiles(t.Context(), []ProfileMove{{From: "Old", To: "New", Renamed: true}}))
	h.clock.db = h.clock.db.Add(2 * seasonRetry)
	h.clock.t = h.clock.db
	h.work()
	if len(h.searches) != 1 || h.missing() != 0 {
		t.Errorf("then searched %v, %d missing", h.searches, h.missing())
	}
}

// A season that rests because its profile had no source to ask is looked at when it gets
// another profile, by a person or because its own was deleted, for that one has sources of
// its own. A rename changes nothing of who may be asked, and begins nothing.
func TestSeasonGetsAnotherProfile(t *testing.T) {
	move := func(renamed bool) func(*household, Keep) {
		return func(h *household, k Keep) {
			if renamed {
				h.without["New"], h.answersOf["New"] = h.without["Old"], h.answersOf["Old"]
			}
			check(h.t, h.s.MoveProfiles(h.t.Context(), []ProfileMove{{From: "Old", To: "New", Renamed: renamed}}))
		}
	}
	for _, tc := range []struct {
		name  string
		does  func(*household, Keep)
		again bool
	}{
		{"deleted", move(false), true},
		{"a person's choice", func(h *household, k Keep) {
			svc := wishes(h.s)
			svc.Episodes = func(_ context.Context, show core.RatingKey) (core.EpisodeList, error) { return h.list(show), nil }
			must(svc.PressShow(h.t.Context(), keeper, k.TitleKey, &ShowPress{KeepID: k.ID, Revision: must(h.s.Get(h.t.Context(), k.ID)).Revision, Profile: new("New")}))
			h.pass(must(h.s.Get(h.t.Context(), k.ID)))
		}, true},
		{"renamed", move(true), false},
	} {
		for _, none := range []bool{true, false} { // the settings leave it none, or none of its own knows the show
			t.Run(fmt.Sprintf("%s, %v", tc.name, none), func(t *testing.T) {
				h := newHousehold(t)
				h.without = map[string]bool{"Old": none}
				k := h.keep(5, 2)
				h.under(5, 0, "Old", core.SourceUnused)
				h.days(2, k)
				n := len(h.searches)
				if want := store.BoolInt(!none); n != want || h.waits(5, 1) != SeasonWaitsNoSource {
					t.Fatalf("searched %v, waits for %q", h.searches, h.waits(5, 1))
				}
				tc.does(h, k)
				if h.work(); len(h.searches)-n != store.BoolInt(tc.again) || (h.missing() == 0) != tc.again {
					t.Errorf("then searched %v, waits for %q", h.searches, h.waits(5, 1))
				}
			})
		}
	}
}

// Another profile is told to the seasons that it can help, and to no other: those of the
// shows that had the old one, if the new one has a source. Who changed any wakes the leader,
// on this server and by the notice to the others.
func TestMovedProfileAsksItsOwnSeasons(t *testing.T) {
	for _, tc := range []struct {
		name          string
		from          string
		renamed, none bool // whether the new one has no source
		asked         string
	}{
		{"a show's", "Old", false, false, "2/1"},
		{"a show's, for one without a source", "Old", false, true, ""},
		{"a show's, renamed", "Old", true, false, ""},
		{"a film's alone", "Films", false, false, ""},
		{"a further version's", "UHD", false, false, "1/1"},
		{"that of two versions", "Both", false, false, "3/1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			h.without = map[string]bool{"tv": true, "Old": true, "UHD": true, "Both": true}
			one := h.keep(1, 1)
			two := h.keep(2, 1)
			h.set(2, 0, "Old")
			h.pass(two)
			must(h.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(9), Profile: "Films"}, owner))
			h.versions(one, Version{AutoSlot, "tv"}, Version{"uhd", "UHD"})
			h.versions(h.keep(3, 1), Version{AutoSlot, "Both"}, Version{"uhd", "Both"})
			h.work()
			if h.waits(1, 1) != SeasonWaitsNoSource || h.waits(2, 1) != SeasonWaitsNoSource {
				t.Fatalf("they wait for %q and %q", h.waits(1, 1), h.waits(2, 1))
			}
			h.without = map[string]bool{"tv": tc.none}
			before := h.marks()
			woken, told := 0, 0
			defer h.s.OnChange(func(context.Context) { woken++ })()
			defer h.s.OnChangeTx(func(context.Context, *sql.Tx) error { told++; return nil })()
			check(t, h.s.MoveProfiles(t.Context(), []ProfileMove{{From: tc.from, To: "tv", Renamed: tc.renamed}}))
			asked := []string{}
			for season, marks := range h.marks() {
				if marks != before[season] {
					asked = append(asked, season)
				}
			}
			if strings.Join(asked, " ") != tc.asked || min(woken, 1) != len(asked) || min(told, 1) != len(asked) {
				t.Errorf("asked %q, woken %d times, told %d times", asked, woken, told)
			}
		})
	}
}

// marks are the versions of all seasons, by show and season.
func (h *household) marks() map[string]int64 {
	h.t.Helper()
	out := map[string]int64{}
	check(h.t, h.s.each(h.t.Context(), `SELECT show_key,season,marks FROM keep_seasons`, func(rows *sql.Rows) error {
		var show core.RatingKey
		var season, marks int64
		err := rows.Scan(&show, &season, &marks)
		out[fmt.Sprint(show.TMDB(), "/", season)] = marks
		return err
	}))
	return out
}

// A title that has a profile in two versions is one title, kept with it as long as any
// version has it, and one that stands for no version with its first row is not.
func TestProfileUsesCountTitles(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx, film := t.Context(), core.MovieKey(1)
	must(s.Add(ctx, Keep{TitleKey: film, Profile: "HD"}, owner))
	must(s.Add(ctx, Keep{TitleKey: core.MovieKey(2), Profile: "HD"}, owner))
	keptShow(t, s, 5)
	show := must(s.Find(ctx, core.ShowKey(5), ScopeShow, AutoSlot)).Profile
	for _, tc := range []struct {
		name     string
		versions []Version
		want     map[string]int
	}{
		{"twice", []Version{{AutoSlot, "HD"}, {"uhd", "HD"}, {"small", "SD"}}, map[string]int{"HD": 2, "SD": 1}},
		{"in a further one alone", []Version{{AutoSlot, "4K"}, {"uhd", "HD"}}, map[string]int{"HD": 2, "4K": 1}},
		{"in none", []Version{{"uhd", "SD"}}, map[string]int{"HD": 1, "SD": 1}},
	} {
		keptIn(t, s, film, tc.versions)
		got := map[string]int{}
		for _, u := range must(s.ProfileUses(ctx)) {
			if u.Titles > 0 {
				got[u.Name] = u.Titles
			}
			if (u.Shows == 1) != (u.Name == show) {
				t.Errorf("%s: %+v, and the show has %q", tc.name, u, show)
			}
		}
		if !maps.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A rename takes every version that has the name, also a first row that stands for none,
// and leaves whose choice they are and what else there is of them.
func TestMoveProfilesOfVersions(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx, film, other := t.Context(), core.MovieKey(1), core.MovieKey(2)
	for _, key := range []core.RatingKey{film, other} {
		must(s.Add(ctx, Keep{TitleKey: key, Profile: "HD"}, owner))
	}
	keptIn(t, s, film, []Version{{AutoSlot, "HD"}, {"uhd", "HD"}, {"small", "SD"}})
	keptIn(t, s, other, []Version{{"uhd", "HD"}})
	rest := []string{`SELECT id,title_key,slot,version_of,has_version,versions_set,revision,updated_at FROM keep_titles ORDER BY id`, `SELECT * FROM keep_bindings ORDER BY keep_id,title_key`, `SELECT * FROM keep_history ORDER BY id`}
	before := dump(t, s, rest...)
	check(t, s.MoveProfiles(ctx, []ProfileMove{{From: "HD", To: "Full HD", Renamed: true}}))
	if got := versionsOf(t, s, film) + "; " + versionsOf(t, s, other); got != "auto Full HD, small SD, uhd Full HD; auto none, uhd Full HD" {
		t.Error(got)
	}
	var left, chosen int
	check(t, db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN profile='HD' THEN 1 ELSE 0 END),0),SUM(versions_set) FROM keep_titles`).Scan(&left, &chosen))
	if after := dump(t, s, rest...); left != 0 || chosen != 2 || !slices.Equal(after, before) {
		t.Errorf("%d left, %d chosen:\n%s\nwas\n%s", left, chosen, strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
}

// All who lock several rows of titles do it in one order: the first rows, of shows before
// the others, and then the further ones.
func TestRowsOfTitlesHaveOneOrder(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	early := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, owner))
	keptIn(t, s, early.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "HD"}})
	late := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(2), Profile: "HD"}, owner))
	show := keptShow(t, s, 5)
	keptIn(t, s, show.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "HD"}})
	want := []int64{show.ID, early.ID, late.ID, versionRow(t, s, early.TitleKey, "uhd").ID, versionRow(t, s, show.TitleKey, "uhd").ID}
	if got := must(s.readIDs(ctx, `SELECT id FROM keep_titles WHERE profile=?`+rowOrder, "HD")); !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	if !strings.Contains(moveTitlesSQL(store.Postgres, false), rowOrder+` FOR UPDATE`) {
		t.Error("a rename has another order")
	}
}

// A pass that read a show before a rename of one of its further versions is out of date.
func TestShowPassUnderRenameOfAVersion(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3)
	keptIn(t, w.s, w.show.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	sh := w.read()
	check(t, w.s.readVersions(t.Context(), &sh, nil))
	nothing := func(*Store) error { return nil }
	check(t, w.s.showTx(t.Context(), sh, nothing))
	check(t, w.s.MoveProfiles(t.Context(), []ProfileMove{{From: "4K", To: "UHD", Renamed: true}}))
	if err := w.s.showTx(t.Context(), sh, nothing); !errors.Is(err, ErrStale) {
		t.Error(err)
	}
}

// A yes in the moment of a rename: its profile was worked out before, so it writes the
// old name. It wakes the leader, whose next turn follows.
func TestYesUnderRename(t *testing.T) {
	w := newAsksWorld(t)
	w.ask(film, parent)
	ctx, move := t.Context(), []ProfileMove{{From: "large", To: "Large", Renamed: true}}
	of := w.svc.ProfileFor
	w.svc.ProfileFor = func(ctx context.Context, viewer int64, key core.RatingKey) (string, error) {
		name, err := of(ctx, viewer, key)
		check(t, w.s.MoveProfiles(ctx, move))
		return name, err
	}
	woken := 0
	defer w.s.OnChange(func(context.Context) { woken++ })()
	check(t, w.answer(film, RequestAnswer{Yes: true}))
	profile := func() string { return must(w.s.Find(ctx, film, ScopeTitle, AutoSlot)).Profile }
	if profile() != "large" || woken == 0 {
		t.Fatalf("kept with %s, woken %d times", profile(), woken)
	}
	check(t, w.s.MoveProfiles(ctx, move))
	if profile() != "Large" {
		t.Error(profile())
	}
}

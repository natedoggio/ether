package keep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Which episode here one there is: by its TVDB id, else by its number and the day it came
// out, both. Nothing is guessed, and no episode here is two there.
func TestImportedEpisodes(t *testing.T) {
	out := func(s string) time.Time { return must(time.Parse(time.DateOnly, s)) }
	list := []core.ListedEpisode{
		{Season: 1, Episode: 1, IDs: core.IDs{TVDB: 101}, AirDate: out("2020-01-01")},
		{Season: 1, Episode: 2, IDs: core.IDs{TVDB: 102}, AirDate: out("2020-01-08")},
		{Season: 1, Episode: 3, AirDate: out("2020-01-15")},
		{Season: 0, Episode: 1, IDs: core.IDs{TVDB: 11}, AirDate: out("2019-12-01")},
		{Season: 2, Episode: 1},
		{Season: 2, Episode: 2, AirDate: out("2020-01-16")},
	}
	for _, tc := range []struct {
		name string
		from []ImportEpisode
		want []int
	}{
		{"by its id", []ImportEpisode{{TVDB: 101, Season: 1, Episode: 1}}, []int{0}},
		{"by its id under another number", []ImportEpisode{{TVDB: 102, Season: 5, Episode: 9}}, []int{1}},
		{"a special", []ImportEpisode{{TVDB: 11, Season: 0, Episode: 1}}, []int{3}},
		{"another id at the number", []ImportEpisode{{TVDB: 999, Season: 1, Episode: 1, Aired: "2020-01-01"}}, []int{-1}},
		{"no id there", []ImportEpisode{{Season: 1, Episode: 2, Aired: "2020-01-08"}}, []int{1}},
		{"no id here", []ImportEpisode{{TVDB: 103, Season: 1, Episode: 3, Aired: "2020-01-15"}}, []int{2}},
		{"no id, a day later", []ImportEpisode{{Season: 1, Episode: 2, Aired: "2020-01-09"}}, []int{1}},
		{"no id, a day earlier", []ImportEpisode{{TVDB: 103, Season: 1, Episode: 3, Aired: "2020-01-14"}}, []int{2}},
		{"no id, two days off", []ImportEpisode{{Season: 1, Episode: 2, Aired: "2020-01-10"}}, []int{-1}},
		{"no id, a day off, and another is of that day", []ImportEpisode{{Season: 2, Episode: 2, Aired: "2020-01-15"}}, []int{-1}},
		{"no id, not a day", []ImportEpisode{{Season: 1, Episode: 2, Aired: "soon"}}, []int{-1}},
		{"no id, another number", []ImportEpisode{{Season: 1, Episode: 4, Aired: "2020-01-08"}}, []int{-1}},
		{"no id, no day there", []ImportEpisode{{Season: 1, Episode: 2}}, []int{-1}},
		{"no id, no day here", []ImportEpisode{{Season: 2, Episode: 1, Aired: "2021-01-01"}}, []int{-1}},
		{"two for one", []ImportEpisode{{TVDB: 101, Season: 1, Episode: 1}, {Season: 1, Episode: 1, Aired: "2020-01-01"}}, []int{0, -1}},
	} {
		if got := importedEpisodes(tc.from, list); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		// Of a show that is not loaded yet there is no list.
		if got := importedEpisodes(tc.from, nil); slices.ContainsFunc(got, func(at int) bool { return at != -1 }) {
			t.Errorf("%s, and nothing is loaded: %v", tc.name, got)
		}
	}
}

func importFilm(item int) ImportItem {
	return ImportItem{Item: item, ArrProfile: 4, ImportTitle: ImportTitle{Name: "A Film", IDs: core.IDs{TMDB: int64(item)}, Wanted: true}}
}

// importsOf is a turn for films that are on no account.
func importsOf(s *Store) *Imports {
	return &Imports{Store: s, Forget: func() {}, Prepare: func(context.Context) {}, Profile: wishes(s).ProfileFor,
		Resolve: func(_ context.Context, _ bool, ids core.IDs) (core.RatingKey, error) {
			return core.MovieKey(ids.TMDB), nil
		},
		Read: func(_ context.Context, _ string, _ int, t ImportTitle) (ImportTitle, error) { return t, nil }}
}

func turnImports(t *testing.T, i *Imports) (wait time.Duration) {
	t.Helper()
	for did := true; did; {
		var err error
		did, wait, err = i.Next(t.Context())
		check(t, err)
	}
	return wait
}

// Who may do what with an import, and when.
func TestImportSteps(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
	known := false
	svc.ImportKnown = func(context.Context) (bool, error) { return known, nil }
	svc.KnownProfile = func(name string) bool { return name == "Best" }
	is := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) || want == nil && err != nil {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	summary := func() ImportSummary { t.Helper(); return must(svc.Import(ctx, keeper, "one")) }
	items := []ImportItem{importFilm(1), importFilm(2)}

	is(svc.BeginImport(ctx, keeper, "one", items), ErrPending)
	known = true
	is(svc.BeginImport(ctx, Principal{ID: 3, Role: admins.Role{Permissions: []string{"sources.view"}}}, "one", items), ErrForbidden)
	_, err := svc.Import(ctx, keeper, "one")
	is(err, ErrNotFound)
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}), ErrNotFound)

	is(svc.BeginImport(ctx, keeper, "one", items), nil)
	if sum := summary(); sum.Titles != 2 || sum.Read != 0 || sum.Ready || sum.Running {
		t.Fatalf("begun: %+v", sum)
	}
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}), ErrImportUnread)
	turnImports(t, turn)
	if sum := summary(); sum.Read != 2 || !sum.Ready || sum.Films != 2 || sum.Profiles[4] != 2 {
		t.Fatalf("read: %+v", sum)
	}
	// Read again what was not confirmed: the server has one more by now.
	is(svc.BeginImport(ctx, keeper, "one", append(items, importFilm(3))), nil)
	turnImports(t, turn)
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Profiles: map[int]string{4: "None"}}), ErrImportProfile)
	if len(must(s.List(ctx))) != 0 {
		t.Fatal("kept before the confirmation")
	}
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Profiles: map[int]string{4: "Best"}}), nil)
	if sum := summary(); !sum.Running || sum.Ready || sum.Titles != 3 {
		t.Fatalf("confirmed: %+v", sum)
	}
	is(svc.BeginImport(ctx, keeper, "one", items), ErrImporting)
	is(svc.BeginImport(ctx, keeper, "two", items), nil) // another server's own
	is(svc.StopImport(ctx, keeper, "two"), nil)
	// One piece, and then it is stopped: that title stays.
	if did, _, err := turn.Next(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	is(svc.StopImport(ctx, keeper, "one"), nil)
	turnImports(t, turn)
	kept := must(s.List(ctx))
	if len(kept) != 1 || kept[0].TitleKey != core.MovieKey(1) || kept[0].Profile != "Best" {
		t.Fatalf("kept %+v", kept)
	}

	// Never confirmed, it is forgotten after a week.
	is(svc.BeginImport(ctx, keeper, "one", items), nil)
	turnImports(t, turn)
	clock.db = clock.db.Add(importForget - time.Hour)
	turnImports(t, turn)
	if !summary().Ready {
		t.Fatal("forgotten too soon")
	}
	if under, err := s.Importing(ctx); err != nil || len(under) != 1 {
		t.Fatalf("a clean-up does not wait for it: %v %v", under, err)
	}
	// It is over for everybody at once, also while nobody forgets it.
	clock.db = clock.db.Add(2 * time.Hour)
	for _, forgotten := range []bool{false, true} {
		if forgotten {
			turnImports(t, turn)
		}
		var rows int
		check(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_imports`).Scan(&rows))
		if (rows == 0) != forgotten {
			t.Fatalf("%d rows, forgotten %t", rows, forgotten)
		}
		_, err = svc.Import(ctx, keeper, "one")
		is(err, ErrNotFound)
		is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}), ErrNotFound)
		if under, err := s.Importing(ctx); err != nil || len(under) != 0 {
			t.Fatalf("a clean-up waits for it: %v %v", under, err)
		}
	}
}

// A title nobody here can tell is left out and named: at once if there is none by its
// ids, and after three tries if nobody answers.
func TestImportUnknownTitle(t *testing.T) {
	for _, tc := range []struct {
		err   error
		why   ImportProblem
		asked int
	}{{core.ErrNotFound, ImportUnknown, 1}, {core.ErrSourceUnavailable, ImportUnread, importTries}} {
		s, _, clock := newTestStore(t)
		ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
		asked := 0
		turn.Resolve = func(context.Context, bool, core.IDs) (core.RatingKey, error) { asked++; return 0, tc.err }
		check(t, svc.BeginImport(ctx, keeper, "one", []ImportItem{importFilm(1)}))
		var sum ImportSummary
		for range 20 {
			if sum = must(svc.Import(ctx, keeper, "one")); sum.Ready {
				break
			}
			_, wait, _ := turn.Next(ctx)
			clock.db = clock.db.Add(wait)
		}
		if !sum.Ready || len(sum.Unknown) != 1 || sum.Unknown[0].Name != "A Film" || sum.Unknown[0].Why != tc.why || sum.Films != 0 {
			t.Fatalf("%v: %+v", tc.err, sum)
		}
		check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}))
		if _, err := svc.Import(ctx, keeper, "one"); !errors.Is(err, ErrNotFound) || asked != tc.asked {
			t.Error(err, asked)
		}
	}
}

// Beside a server that does not know imports yet the leader does nothing of one.
func TestImportOlderServer(t *testing.T) {
	s, _, _ := newTestStore(t)
	svc, turn, known := wishes(s), importsOf(s), false
	turn.Known = func(context.Context) (bool, error) { return known, nil }
	check(t, svc.BeginImport(t.Context(), keeper, "one", []ImportItem{importFilm(1)}))
	if did, wait, err := turn.Next(t.Context()); did || wait != importWait || err != nil {
		t.Fatal(did, wait, err)
	}
	if sum := must(svc.Import(t.Context(), keeper, "one")); sum.Read != 0 {
		t.Fatalf("%+v", sum)
	}
	known = true
	turnImports(t, turn)
	if !must(svc.Import(t.Context(), keeper, "one")).Ready {
		t.Error("it does not go on")
	}
}

// Films that are on no account are kept while there is little to do, not all at once,
// and what a person presses is found before them.
func TestImportGivesMissingTitlesTime(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
	var items []ImportItem
	for n := range 50 {
		items = append(items, importFilm(n+1))
	}
	check(t, svc.BeginImport(ctx, keeper, "one", items))
	turnImports(t, turn)
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}))
	told := 0
	defer s.OnChange(func(context.Context) { told++ })()
	if wait := turnImports(t, turn); wait <= 0 {
		t.Error("it does not come back by itself")
	}
	if told < listAhead { // each job is due at once
		t.Errorf("the jobs were woken %d times", told)
	}
	if n := len(must(s.List(ctx))); n != listAhead {
		t.Fatalf("%d kept at once", n)
	}
	clock.db = clock.db.Add(time.Second)
	pressed := must(svc.Keep(ctx, keeper, core.MovieKey(1000)))
	if due := must(s.DueJobs(ctx, 5)); len(due) == 0 || due[0].KeepID != pressed.ID {
		t.Errorf("%+v, not %d first", due, pressed.ID)
	} else if due[0].Imported() || !due[1].Imported() {
		t.Errorf("of an import: %t and %t", due[0].Imported(), due[1].Imported())
	} else {
		ours := due[1]
		if rank, _ := s.rankNow(t, ours); rank != 1 || !must(s.Unattended(ctx, ours)) {
			t.Errorf("one of an import has rank %d", rank)
		}
		must(svc.Keep(ctx, keeper, ours.TitleKey))
		now := must(s.Job(ctx, ours.ID))
		if rank, _ := s.rankNow(t, now); rank != 0 || must(s.Unattended(ctx, now)) || now.Imported() {
			t.Errorf("pressed for, it has rank %d: %+v", rank, now)
		}
	}
	for range 10 {
		must(turn.Store.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL WHERE status<>'done'`))
		turnImports(t, turn)
	}
	if n := len(must(s.List(ctx))); n != 51 {
		t.Errorf("%d kept in the end", n)
	}
}

// Nothing is searched for a show that an import has just kept, until its copies are bound:
// not for what is missing, in line or due, and other shows go on.
func TestSeasonsPassOverAnImport(t *testing.T) {
	h := newHousehold(t)
	h.keep(1, 2, 2)
	h.keep(2, 2)
	must(h.db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,title_key,by_id,step,detail,created_at) VALUES('one',1,?,1,?,'{}',0)`, core.ShowKey(1), ImportKept))
	run := func() {
		for range 200 {
			did, wait, err := h.seasons.Next(t.Context())
			check(t, err)
			if !did && h.jobs() == 0 {
				if wait <= 0 || wait > time.Hour {
					return
				}
				at := h.clock.db.Add(wait)
				h.clock.db, h.clock.t = at, at
			}
		}
	}
	run()
	if !slices.Equal(h.searches, []string{"2/1"}) {
		t.Fatalf("searched %v", h.searches)
	}
	must(h.db.ExecContext(t.Context(), `DELETE FROM keep_imports`))
	run()
	if len(h.searches) != 3 || h.missing() != 0 {
		t.Errorf("then %v, %d missing", h.searches, h.missing())
	}
}

// importing has an import bring in a show, until end.
func (w *copyHousehold) importing(show int64) (end func()) {
	w.exec(`INSERT INTO keep_imports(source,item,title_key,by_id,step,detail,created_at) VALUES('one',1,?,1,?,'{}',0)`, int64(core.ShowKey(show)), ImportKept)
	return func() { w.exec(`DELETE FROM keep_imports`) }
}

// The hint of a show that an import brings in holds up no other, however old it is: a
// season and a film that miss their copies have their turns, and until then no copy is
// bettered. The show has its own after that.
func TestImportHoldsUpNoHint(t *testing.T) {
	w := newCopyHousehold(t)
	w.keep(4, 1)
	w.keep(2, 1)
	w.settles()
	waits := w.waiting(core.MovieKey(3), nil)
	w.has(core.MovieKey(1), filmIn(1080))
	end := w.importing(4)
	w.brings("e4", "one", "Series.Number4.S01E01.1080p.WEB.H264-GRP", 1)
	w.later(time.Second)
	w.brings("x", "one", filmIn(2160), 1)
	w.brings("e2", "one", "Series.Number2.S01E01.1080p.WEB.H264-GRP", 1)
	w.brings("f", "one", filmName(3), 1)
	w.seasons.FeedsRead()
	var order []string
	for range 200 {
		did, _, err := w.seasons.Next(t.Context())
		check(t, err)
		if _, ok := must(w.s.Job(t.Context(), waits.ID)).Fed(); ok && !slices.Contains(order, "film") {
			order = append(order, "film")
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE id=?`, waits.ID)
		}
		if w.waits(2, 1) == SeasonWaitsLead && !slices.Contains(order, "episode") {
			order = append(order, "episode")
		}
		if jobs, _ := w.upgrades(); len(jobs) > 0 && !slices.Contains(order, "copy") {
			order = append(order, "copy")
		}
		if w.later(time.Second); !did && len(order) == 3 {
			break
		}
	}
	if !slices.Equal(order, []string{"episode", "film", "copy"}) || w.waits(4, 1) == SeasonWaitsLead {
		t.Errorf("begun in the order %v, and the show %q", order, w.waits(4, 1))
	}
	end()
	if w.work(); !slices.Contains(w.sent, "e4") && w.waits(4, 1) != SeasonWaitsLead {
		t.Errorf("after the import: %q, sent %v", w.waits(4, 1), w.sent)
	}
}

// Nor is anything better taken for its first copies, from a feed or from a pack that is
// new, before the rest is bound. Meanwhile nothing asks again and again.
func TestImportBeforeBetterCopies(t *testing.T) {
	w := newCopyHousehold(t)
	w.keep(1, 3)
	for e := 1; e <= 3; e++ {
		w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
	}
	asked := w.packs(nil)
	w.settles()
	w.later(packsFrom)
	end := w.importing(1)
	w.ties(core.EpisodeKey(1, 1, 2), "p", fourK)
	w.brings("e", "one", fmt.Sprintf(seriesIn, 1, 2160), 1)
	if wait := w.told(); wait != 0 && wait < time.Second {
		t.Errorf("asked again after %s", wait)
	}
	if w.wants("meanwhile"); len(*asked) != 0 {
		t.Errorf("meanwhile asked %q", *asked)
	}
	end()
	if w.work(); !slices.Equal(*asked, []string{"p: 1 3"}) {
		t.Errorf("then asked %q", *asked)
	}
	w.wants("then", "e")
}

// Where many titles wait, for an account or for room, the next one is found by the index
// of the steps.
func TestImportPlans(t *testing.T) {
	s, db, _ := newTestStore(t)
	must(db.ExecContext(t.Context(), `WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<5000)
 INSERT INTO keep_imports(source,item,by_id,step,after_at,detail,created_at) SELECT 'one',n,1,n%6,n%7,'{}',0 FROM n`))
	must(db.ExecContext(t.Context(), `ANALYZE keep_imports`))
	args := []any{ImportMissing, 3}
	plans := []string{explain(t, db, importNextSQL, args)}
	if store.DialectOf(db) == store.Postgres {
		plans = append(plans, genericPlan(t, db, importNextSQL))
	}
	for _, plan := range plans {
		if !strings.Contains(plan, "keep_imports_step") || strings.Contains(plan, "SCAN keep_imports") || strings.Contains(plan, "Seq Scan") {
			t.Errorf("the next one of a step:\n%s", plan)
		}
	}
	for _, room := range []bool{true, false} {
		must(db.ExecContext(t.Context(), `UPDATE keep_imports SET after_at=100000+id`))
		must(db.ExecContext(t.Context(), `UPDATE keep_imports SET after_at=50 WHERE step=?`, ImportReady))
		must(db.ExecContext(t.Context(), `UPDATE keep_imports SET after_at=200 WHERE item=4`))
		if r, next, err := s.nextImport(t.Context(), fromMS(10), room); r != nil || err != nil || ms(next) != 200 {
			t.Errorf("room %v: %+v at %d, %v", room, r, ms(next), err)
		}
	}
}

// What comes after a failure of a title that was confirmed.
func TestImportAfterAFailure(t *testing.T) {
	account := fmt.Errorf("a show: %w", &AccountsUnread{Providers: []string{"one"}, Err: errors.New("down")})
	for _, tc := range []struct {
		why   error
		step  int
		tries int // before this one
		want  importTurn
	}{
		{ErrStale, ImportConfirmed, 0, tryAgain},
		{ErrStale, ImportConfirmed, 8, tryAgain},
		{ErrStale, ImportConfirmed, 9, lookNoMore},
		{ErrStale, ImportConfirmed, 10, letGo},
		{core.ErrNotFound, ImportConfirmed, 9, lookNoMore},
		{core.ErrNotFound, ImportMissing, 9, lookNoMore},
		{core.ErrNotFound, ImportMissing, 10, letGo},
		{errors.New("down"), ImportKept, 8, tryAgain},
		{errors.New("down"), ImportKept, 9, letGo},
		{account, ImportConfirmed, 0, tryAgain},
		{account, ImportConfirmed, 9, tryAgain},
		{account, ImportKept, 9, tryAgain},
	} {
		if got := (importRow{step: tc.step, tries: tc.tries}).after(tc.why); got != tc.want {
			t.Errorf("%v at step %d after %d: %d, want %d", tc.why, tc.step, tc.tries, got, tc.want)
		}
	}
}

// A title waits longer each time for an account that cannot be read, up to six hours, and says
// for which. It is looked for at once when somebody edits the accounts.
func TestImportWaitsForAnAccount(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
	looks, forgot, down := 0, 0, error(&AccountsUnread{Providers: []string{"rd"}, Err: errors.New("refused")})
	turn.Forget = func() { forgot++ }
	turn.Find = func(context.Context, []ImportWant) (ImportFound, error) {
		if looks++; down != nil {
			return nil, down
		}
		return nothingFound{}, nil
	}
	film := importFilm(1)
	film.Copies = []ImportCopy{{File: 1, Hash: strings.Repeat("a", 40), Size: 1}}
	turn.Came = func(context.Context, string, map[int]bool) (map[int]ImportCopy, bool, error) {
		return map[int]ImportCopy{1: film.Copies[0]}, true, nil
	}
	check(t, svc.BeginImport(ctx, keeper, "one", []ImportItem{film}))
	turnImports(t, turn)
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}))
	next := func() (wait time.Duration) {
		t.Helper()
		before := looks
		for did, failed := true, false; did; {
			var err error
			did, wait, err = turn.Next(ctx)
			var unread *AccountsUnread
			if failed = failed || err != nil; err != nil && !errors.As(err, &unread) {
				t.Fatal(err)
			}
		}
		if looks != before+1 {
			t.Fatalf("%d looks", looks-before)
		}
		if sum := must(svc.Import(ctx, keeper, "one")); !sum.Running || sum.Waits != 1 || !slices.Equal(sum.WaitsFor, []string{"rd"}) {
			t.Fatalf("says %+v", sum)
		}
		return wait
	}
	minutes := []int{10, 20, 40, 80, 160, 320, 360, 360, 360, 360, 360, 360}
	for i, want := range minutes {
		wait := next()
		if wait != time.Duration(want)*time.Minute {
			t.Fatalf("look %d: waits %v, want %d minutes", i+1, wait, want)
		}
		if did, _, err := turn.Next(ctx); did || err != nil || looks != i+1 {
			t.Fatal("asked before its time", did, err)
		}
		clock.db = clock.db.Add(wait)
	}
	next()
	clock.db = clock.db.Add(time.Minute)
	check(t, turn.AccountsEdited(ctx))
	if forgot == 0 {
		t.Error("goes by what was read before")
	}
	if wait := next(); wait != importWaitMost {
		t.Errorf("after the accounts were edited it waits %v", wait)
	}
	// Once it answers the title goes on.
	check(t, turn.AccountsEdited(ctx))
	down = nil
	turnImports(t, turn)
	if n := len(must(s.List(ctx))); n != 1 {
		t.Errorf("%d kept", n)
	}
	if _, err := svc.Import(ctx, keeper, "one"); !errors.Is(err, ErrNotFound) {
		t.Error("the import is not over:", err)
	}
}

// A row that a person stopped has one look and no more.
func TestImportStoppedWaitsForNothing(t *testing.T) {
	r := importRow{step: ImportKept, ImportTitle: ImportTitle{Stopped: true}}
	if got := r.after(&AccountsUnread{Providers: []string{"one"}, Err: errors.New("down")}); got != letGo {
		t.Error(got)
	}
}

// Of the episodes that nobody can tell a title names the first and counts them all, and it
// loses none of the others.
func TestImportNamesTheFirstLost(t *testing.T) {
	var title ImportTitle
	for n := 1; n <= 2*importLost+10; n++ {
		title.Episodes = append(title.Episodes, ImportEpisode{Season: 1, Episode: n, File: n, Lost: n > 10})
		title.Copies = append(title.Copies, ImportCopy{File: n})
	}
	title.cutLost()
	if len(title.Episodes) != importLost+10 || len(title.Copies) != importLost+10 || title.Episodes[importLost+9].Episode != importLost+10 {
		t.Errorf("%d episodes, %d files", len(title.Episodes), len(title.Copies))
	}
}

// What an import waits for is the work of everybody: also a person's show that no pass has
// seen yet, or whose season is in line, which are none of a list's.
func TestAllWorkIsEverybodys(t *testing.T) {
	for _, tc := range []struct {
		name, set   string
		list, whole int
	}{
		{"nothing to do", ``, 0, 0},
		{"a show to be looked at", `UPDATE keep_titles SET look_at=0 WHERE scope='show'`, 0, 1},
		{"a season to be looked at", `UPDATE keep_seasons SET look_at=1,waits=''`, 0, 1},
		{"a season with a release", `UPDATE keep_seasons SET look_at=NULL,waits='lead'`, 0, 1},
		{"a season to be searched", `UPDATE keep_seasons SET look_at=NULL,waits='search'`, 0, 1},
		{"a list's", `UPDATE keep_reasons SET reason='list',source='1' WHERE reason='owner'`, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			h.keep(1, 1)
			must(h.db.ExecContext(t.Context(), `UPDATE keep_titles SET look_at=NULL`))
			must(h.db.ExecContext(t.Context(), `UPDATE keep_seasons SET look_at=NULL,waits='release'`))
			if tc.set != "" {
				must(h.db.ExecContext(t.Context(), tc.set))
			}
			if tc.list > 0 {
				must(h.db.ExecContext(t.Context(), `UPDATE keep_titles SET look_at=0 WHERE scope='show'`))
			}
			list, whole := must(h.s.listWork(t.Context(), true, h.clock.db)), must(h.s.allWork(t.Context(), true, h.clock.db))
			if list != tc.list || whole != tc.whole {
				t.Errorf("a list's %d, all %d, want %d and %d", list, whole, tc.list, tc.whole)
			}
		})
	}
}

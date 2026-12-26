package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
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
	summary := func() ImportSummary { t.Helper(); return must(svc.Import(ctx, keeper, "one", ImportConfirm{})) }
	items := []ImportItem{importFilm(1), importFilm(2)}

	is(svc.BeginImport(ctx, keeper, "one", "", items), ErrOlderServer)
	known = true
	is(svc.BeginImport(ctx, Principal{ID: 3, Role: admins.Role{Permissions: []string{"sources.view"}}}, "one", "", items), ErrForbidden)
	_, err := svc.Import(ctx, keeper, "one", ImportConfirm{})
	is(err, ErrNotFound)
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}), ErrNotFound)

	is(svc.BeginImport(ctx, keeper, "one", "", items), nil)
	if sum := summary(); sum.Titles != 2 || sum.Read != 0 || sum.Ready || sum.Running {
		t.Fatalf("begun: %+v", sum)
	}
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}), ErrImportUnread)
	turnImports(t, turn)
	if sum := summary(); sum.Read != 2 || !sum.Ready || sum.Films != 2 || sum.Profiles[4] != 2 {
		t.Fatalf("read: %+v", sum)
	}
	// Read again what was not confirmed: the server has one more by now.
	is(svc.BeginImport(ctx, keeper, "one", "", append(items, importFilm(3))), nil)
	turnImports(t, turn)
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Profiles: map[int]string{4: "None"}}), ErrImportProfile)
	if len(must(s.List(ctx))) != 0 {
		t.Fatal("kept before the confirmation")
	}
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Profiles: map[int]string{4: "Best"}}), nil)
	if sum := summary(); !sum.Running || sum.Ready || sum.Titles != 3 {
		t.Fatalf("confirmed: %+v", sum)
	}
	is(svc.BeginImport(ctx, keeper, "one", "", items), ErrImporting)
	is(svc.BeginImport(ctx, keeper, "two", "", items), nil) // another server's own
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
	is(svc.BeginImport(ctx, keeper, "one", "", items), nil)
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
		_, err = svc.Import(ctx, keeper, "one", ImportConfirm{})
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
		check(t, svc.BeginImport(ctx, keeper, "one", "", []ImportItem{importFilm(1)}))
		var sum ImportSummary
		for range 20 {
			if sum = must(svc.Import(ctx, keeper, "one", ImportConfirm{})); sum.Ready {
				break
			}
			_, wait, _ := turn.Next(ctx)
			clock.db = clock.db.Add(wait)
		}
		if !sum.Ready || len(sum.Unknown) != 1 || sum.Unknown[0].Name != "A Film" || sum.Unknown[0].Why != tc.why || sum.Films != 0 {
			t.Fatalf("%v: %+v", tc.err, sum)
		}
		check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}))
		if _, err := svc.Import(ctx, keeper, "one", ImportConfirm{}); !errors.Is(err, ErrNotFound) || asked != tc.asked {
			t.Error(err, asked)
		}
	}
}

// Beside a server that does not know imports yet the leader does nothing of one.
func TestImportOlderServer(t *testing.T) {
	s, _, _ := newTestStore(t)
	svc, turn, known := wishes(s), importsOf(s), false
	turn.Known = func(context.Context) (bool, error) { return known, nil }
	check(t, svc.BeginImport(t.Context(), keeper, "one", "", []ImportItem{importFilm(1)}))
	if did, wait, err := turn.Next(t.Context()); did || wait != importWait || err != nil {
		t.Fatal(did, wait, err)
	}
	if sum := must(svc.Import(t.Context(), keeper, "one", ImportConfirm{})); sum.Read != 0 {
		t.Fatalf("%+v", sum)
	}
	known = true
	turnImports(t, turn)
	if !must(svc.Import(t.Context(), keeper, "one", ImportConfirm{})).Ready {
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
	check(t, svc.BeginImport(ctx, keeper, "one", "", items))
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
	// Nor by a list of titles that are searched for; a person can search for one alone.
	key := core.EpisodeKey(1, 1, 1)
	ask := must(h.svc.askSearch(t.Context(), key))
	for list, want := range map[bool]error{true: ErrBusy, false: nil} {
		ask.list, ask.missing = list, list
		err := h.s.personTx(t.Context(), func(tx *sql.Tx) error {
			_, err := h.svc.actIn(t.Context(), tx, key, ActionSearch, ask, 1)
			return cmp.Or(err, errRolledBack)
		})
		if want == nil {
			want = errRolledBack
		}
		if !errors.Is(err, want) {
			t.Errorf("by a list %t: %v", list, err)
		}
	}
	must(h.db.ExecContext(t.Context(), `DELETE FROM keep_imports`))
	run()
	if len(h.searches) != 3 || h.missing() != 0 {
		t.Errorf("then %v, %d missing", h.searches, h.missing())
	}
}

var errRolledBack = errors.New("rolled back")

// A choice that an import wrote is a person's as soon as a person says anything, also the same, and
// stays the import's if only the episode's id changes. Nothing else writes choices.
func TestWhoseAChoiceIs(t *testing.T) {
	ctx, h := t.Context(), newHousehold(t)
	h.keep(1, 2)
	k := must(h.s.Find(ctx, core.ShowKey(1), ScopeShow, AutoSlot))
	by := func(who string) int64 {
		said := map[string]saying{}
		check(t, h.s.readChoices(ctx, said, k.ID, ``))
		return said[who].by
	}
	for _, choice := range []string{choiceOn, choiceOff} {
		check(t, h.s.sayImported(ctx, k.ID, map[string]string{"tmdb:77": choiceOn}, 5))
		if got := by("tmdb:77"); got != 5 {
			t.Fatalf("the import's: %d", got)
		}
		if check(t, h.s.say(ctx, k.ID, "tmdb:77", choice)); by("tmdb:77") != 0 {
			t.Errorf("%s: by %d", choice, by("tmdb:77"))
		}
	}
	// One of two that are of one episode holds: the later one, but a person's before an import's.
	for _, tc := range []struct {
		one, other saying
		over       bool
	}{
		{saying{choiceOn, 5, 0}, saying{}, true},
		{saying{choiceOn, 5, 0}, saying{choiceOff, 4, 0}, true},
		{saying{choiceOn, 4, 0}, saying{choiceOff, 5, 0}, false},
		{saying{choiceOn, 4, 0}, saying{choiceOff, 5, 7}, true},
		{saying{choiceOn, 5, 7}, saying{choiceOff, 0, 0}, false},
		{saying{choiceOn, 5, 7}, saying{choiceOff, 4, 7}, true},
	} {
		if got := tc.one.over(tc.other); got != tc.over {
			t.Errorf("%+v over %+v: %t", tc.one, tc.other, got)
		}
	}
	files, err := filepath.Glob("*.go")
	check(t, err)
	writes := regexp.MustCompile(`(INSERT INTO|UPDATE) keep_show_choices[^` + "`" + `]*`)
	var got []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		for _, w := range writes.FindAllString(string(must(os.ReadFile(file))), -1) {
			got = append(got, file+" "+strings.Join(strings.Fields(w)[:3], " "))
		}
	}
	// Before the steps that have when it was said and whose it is, and after them.
	if want := []string{"showepisodes.go INSERT INTO keep_show_choices(show_id,episode,choice)", "showepisodes.go INSERT INTO keep_show_choices(show_id,episode,choice,said_at,import_id)"}; !slices.Equal(got, want) {
		t.Errorf("written by %q: a new writer has to go by say", got)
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
	// Whether titles are kept is asked for each, and reads none of the others.
	must(db.ExecContext(t.Context(), `WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<5000)
 INSERT INTO keep_titles(title_key,scope,slot,profile,created_at,updated_at) SELECT n,'title','auto','HD',0,0 FROM n`))
	must(db.ExecContext(t.Context(), `ANALYZE keep_titles`))
	plan := explain(t, db, `SELECT `+importKeptSQL+` FROM (SELECT CAST(? AS BIGINT) AS title_key,CAST(? AS TEXT) AS version) i`, []any{7, "v_1"})
	if !strings.Contains(plan, "keep_titles") || regexp.MustCompile(`SCAN (keep_titles|k|q|r|v\w*)\b|Seq Scan on keep_titles`).MatchString(plan) {
		t.Errorf("whether a title is kept:\n%s", plan)
	}
	// The versions that imports bring titles into are read of the imports alone.
	must(db.ExecContext(t.Context(), `UPDATE keep_imports SET version='v_1' WHERE item<10`))
	if plan := explain(t, db, importsIntoSQL, []any{ImportReady, AutoSlot}); strings.Contains(plan, "keep_titles") {
		t.Errorf("the versions of imports:\n%s", plan)
	}
	for _, room := range []bool{true, false} {
		must(db.ExecContext(t.Context(), `UPDATE keep_imports SET after_at=100000+id`))
		must(db.ExecContext(t.Context(), `UPDATE keep_imports SET after_at=50 WHERE step=?`, ImportReady))
		must(db.ExecContext(t.Context(), `UPDATE keep_imports SET after_at=200 WHERE item=4`))
		if r, next, err := s.nextImport(t.Context(), fromMS(10), room, true); r != nil || err != nil || ms(next) != 200 {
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
		{ErrOlderServer, ImportConfirmed, 9, tryAgain},
	} {
		if got := (importRow{step: tc.step, tries: tc.tries}).after(tc.why, testEpoch); got != tc.want {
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
	check(t, svc.BeginImport(ctx, keeper, "one", AutoSlot, []ImportItem{film}))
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
		if sum := must(svc.Import(ctx, keeper, "one", ImportConfirm{})); !sum.Running || sum.Waits != 1 || !slices.Equal(sum.WaitsFor, []string{"rd"}) {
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
	if _, err := svc.Import(ctx, keeper, "one", ImportConfirm{}); !errors.Is(err, ErrNotFound) {
		t.Error("the import is not over:", err)
	}
}

// A row that a person stopped has one look and no more.
func TestImportStoppedWaitsForNothing(t *testing.T) {
	r := importRow{step: ImportKept, ImportTitle: ImportTitle{Stopped: true}}
	if got := r.after(&AccountsUnread{Providers: []string{"one"}, Err: errors.New("down")}, testEpoch); got != letGo {
		t.Error(got)
	}
}

// Nothing is searched for a show while its import has its copies to bind, so that ends after a day at
// the latest: a wait for an account goes no further.
func TestImportOfAKeptShowIsOverInADay(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx, why := t.Context(), &AccountsUnread{Providers: []string{"one"}, Err: errors.New("down")}
	for _, tc := range []struct{ since, wait time.Duration }{{time.Hour, importWaitMost}, {23 * time.Hour, time.Hour}, {importWaits - time.Second, importSoon}, {importWaits, 0}} {
		must(s.db.ExecContext(ctx, `DELETE FROM keep_imports`))
		detail := must(json.Marshal(ImportTitle{Show: true, Kept: ms(clock.db.Add(-tc.since)), Waited: 9}))
		must(s.db.ExecContext(ctx, `INSERT INTO keep_imports(source,item,title_key,by_id,step,detail,created_at) VALUES('one',1,?,1,?,?,?)`, int64(core.ShowKey(1)), ImportKept, string(detail), ms(clock.db)))
		must(s.putOffImport(ctx, must(scanImport(s.db.QueryRowContext(ctx, `SELECT `+importColumns+` FROM keep_imports`))), clock.db, why))
		got := must(s.readIDs(ctx, `SELECT after_at FROM keep_imports`))
		if want := ms(clock.db.Add(tc.wait)); tc.wait == 0 && len(got) != 0 || tc.wait != 0 && (len(got) != 1 || got[0] != want) {
			t.Errorf("kept for %v: %v, want in %v", tc.since, got, tc.wait)
		}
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

// The collections that a server follows are a step of its import: they wait for the same
// confirmation, are no titles, and are tried for a day.
func TestImportFollowsCollections(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
	missing := []ListNeed{ListNeedFeed}
	svc.ListNeeds = func(context.Context) ([]ListNeed, error) { return missing, nil }
	var fails error
	var asked []string
	during := func() {}
	// The third and the fourth are not out yet, the fifth has no date.
	soon := clock.db.AddDate(0, 6, 0)
	whole := ListReading{Titles: films(1, 2), Later: films(3, 3), Stamp: ListStamp{"tmdb": "1"}, Settled: true, Out: map[core.RatingKey]time.Time{
		core.MovieKey(1): clock.db.AddDate(-2, 0, 0), core.MovieKey(2): clock.db, core.MovieKey(3): soon, core.MovieKey(4): soon}}
	reads := []ListReading{whole}
	still := []bool{true}
	turn.Follow = func(_ context.Context, name string, c ImportCollection) (ImportList, error) {
		asked = append(asked, fmt.Sprint(name, c.TMDB))
		during()
		out := ImportList{Source: fmt.Sprint("c:", c.TMDB), Reading: reads[0], Still: func(context.Context, *sql.Tx) (bool, error) {
			is := still[0]
			still = still[min(1, len(still)-1):]
			return is, nil
		}}
		reads = reads[min(1, len(reads)-1):]
		if l, err := s.ListAt(ctx, out.Source); err == nil && l.ID != 0 {
			out = ImportList{Source: out.Source, There: true}
		}
		return out, fails
	}
	two := func(n int64) ImportItem {
		return ImportItem{Item: CollectionItem(n), ImportTitle: ImportTitle{Name: "Harbour", Collection: &ImportCollection{TMDB: n, Excluded: films(4, 1)}}}
	}
	begin := func(items ...ImportItem) ImportSummary {
		t.Helper()
		if len(items) > 0 && items[0].Item != ImportUnreadItem {
			items = append(items, ImportItem{Item: ImportLibraryItem, ImportTitle: ImportTitle{Library: []int64{2, 3, 77, 78}}})
		}
		check(t, svc.BeginImport(ctx, keeper, "one", "", items))
		turnImports(t, turn)
		return must(svc.Import(ctx, keeper, "one", ImportConfirm{}))
	}
	over := func(what string) {
		t.Helper()
		if _, err := svc.Import(ctx, keeper, "one", ImportConfirm{}); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", what, err)
		}
	}
	confirm := func(as ImportConfirm) {
		t.Helper()
		check(t, svc.ConfirmImport(ctx, keeper, "one", as))
		turnImports(t, turn)
	}
	list := func(n int64) List {
		l, err := s.ListAt(ctx, fmt.Sprint("c:", n))
		if !errors.Is(err, ErrNotFound) {
			check(t, err)
		}
		return l
	}
	if sum := begin(importFilm(1), two(5), two(6)); !sum.Ready || sum.Titles != 1 || sum.Films != 1 || sum.LeftOut != 0 || len(sum.Collections) != 2 || sum.Unread {
		t.Fatalf("%+v", sum)
	}
	// Without what lists need, or without a yes, the film comes alone.
	confirm(ImportConfirm{Collections: true})
	over("lists are not ready")
	missing = nil
	if sum := begin(two(5)); !sum.Ready || len(sum.Collections) != 1 {
		t.Fatalf("only a collection: %+v", sum)
	}
	confirm(ImportConfirm{})
	over("nobody said yes")
	if sum := begin(ImportItem{Item: ImportUnreadItem, ImportTitle: ImportTitle{Unread: true, Server: "3.2.2.5080"}}, importFilm(2)); !sum.Unread || sum.Server != "3.2.2.5080" || sum.Titles != 1 {
		t.Fatalf("unread: %+v", sum)
	}
	confirm(ImportConfirm{Collections: true})
	over("not read")
	if len(asked) != 0 {
		t.Fatalf("asked for %v", asked)
	}

	// It is on with its first reading: that leaves alone what is out, what the server has and what
	// it excludes, and notes nothing of films that the collection does not have.
	begin(two(5), two(6))
	confirm(ImportConfirm{Collections: true})
	if over("done"); !slices.Equal(asked, []string{"Harbour5", "Harbour6"}) {
		t.Errorf("asked for %v", asked)
	}
	if l := list(5); !l.On || !l.Now || l.By != keeper.ID || !l.Releases.Equal(clock.db) {
		t.Errorf("%+v", l)
	}
	states := func(n int64) map[core.RatingKey]ListState {
		t.Helper()
		out := map[core.RatingKey]ListState{}
		check(t, s.each(ctx, `SELECT title_key,state FROM keep_list_titles WHERE list_id=?`, func(rows *sql.Rows) error {
			var key core.RatingKey
			var state ListState
			err := rows.Scan(&key, &state)
			out[key] = state
			return err
		}, list(n).ID))
		return out
	}
	alone := map[core.RatingKey]ListState{core.MovieKey(1): ListBefore, core.MovieKey(2): ListBefore, core.MovieKey(3): ListBefore, core.MovieKey(4): ListBefore}
	if got := states(5); !maps.Equal(got, alone) {
		t.Errorf("left alone %v", got)
	}
	// Another import leaves a list as a person has it, on or off.
	check(t, svc.SwitchOffList(ctx, keeper, list(5).ID))
	was := list(5)
	begin(two(5))
	confirm(ImportConfirm{Collections: true})
	if now := list(5); now.On || now.Revision != was.Revision {
		t.Errorf("switched on again: %+v", now)
	}

	// A reading that is empty or has a gap is none, and a collection that is another one by the time
	// it is switched on is looked for again.
	gap, cut, open, bare := whole, whole, whole, whole
	gap.Gaps, cut.Longer, open.Settled = true, true, false
	bare.Titles, bare.Later = nil, nil
	reads, asked = []ListReading{bare, gap, cut, open, whole}, nil
	still = []bool{true, true, true, true, false, true}
	begin(two(10))
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Collections: true}))
	for n := range 4 {
		if _, _, err := turn.Next(ctx); !errors.Is(err, ErrListUnread) || list(10).ID != 0 {
			t.Errorf("reading %d: %v, %+v", n, err, list(10))
		}
		clock.db = clock.db.Add(importWait)
	}
	turnImports(t, turn)
	if over("read at last"); len(asked) != 6 || !maps.Equal(states(10), alone) {
		t.Errorf("asked %d times, %v", len(asked), states(10))
	}

	// A person stops the import while the collection is made: nothing is switched on.
	during = func() { check(t, svc.StopImport(ctx, keeper, "one")) }
	begin(two(7))
	confirm(ImportConfirm{Collections: true})
	if during = func() {}; list(7).ID != 0 {
		t.Error("switched on after the import was stopped")
	}

	fails, asked = errors.New("away"), nil
	begin(two(8))
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Collections: true}))
	from := clock.db
	for range 2 * int(importLasts/importWait) {
		if _, _, err := turn.Next(ctx); err == nil {
			break
		}
		if sum, err := svc.Import(ctx, keeper, "one", ImportConfirm{}); err == nil && len(sum.GivenUp) == 0 && (!sum.Running || sum.Collecting != 1) {
			t.Fatalf("%+v", sum)
		}
		clock.db = clock.db.Add(importWait)
	}
	// A day in vain: it waits for a person, and holds up no other import and no clean-up.
	library := func() (n int) {
		t.Helper()
		check(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_imports WHERE item=?`, ImportLibraryItem).Scan(&n))
		return n
	}
	sum := must(svc.Import(ctx, keeper, "one", ImportConfirm{}))
	if library() != 1 {
		t.Error("what the server has is gone, and it can be tried again")
	}
	if !slices.Equal(sum.GivenUp, []string{"Harbour"}) || sum.Running || sum.Ready || sum.Titles != 0 {
		t.Fatalf("given up: %+v", sum)
	}
	if did, wait, err := turn.Next(ctx); did || wait != 0 || err != nil {
		t.Errorf("something is still to do: %t, %v, %v", did, wait, err)
	}
	if under := must(s.Importing(ctx)); len(under) != 0 {
		t.Errorf("under way: %+v", under)
	}
	if lasted := clock.db.Sub(from); lasted < importLasts || lasted > importLasts+time.Hour {
		t.Errorf("tried for %v", lasted)
	}
	// One person tries again, also twice, and another one who still sees the old page dismisses:
	// that ends nothing that is under way.
	check(t, svc.RetryImport(ctx, keeper, "one"))
	check(t, svc.RetryImport(ctx, keeper, "one"))
	check(t, svc.DismissImport(ctx, keeper, "one"))
	if sum := must(svc.Import(ctx, keeper, "one", ImportConfirm{})); !sum.Running || sum.Collecting != 1 {
		t.Errorf("dismissed what is tried again: %+v", sum)
	}
	if _, _, err := turn.Next(ctx); err == nil {
		t.Error("it did not fail")
	}
	if sum := must(svc.Import(ctx, keeper, "one", ImportConfirm{})); !sum.Running {
		t.Errorf("the day does not begin anew: %+v", sum)
	}
	clock.db, fails = clock.db.Add(importWait), nil
	turnImports(t, turn)
	if over("tried again"); !list(8).On {
		t.Error("not switched on")
	}
	begin(two(9))
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Collections: true}))
	check(t, svc.StopImport(ctx, keeper, "one"))
	if over("stopped"); library() != 0 {
		t.Error("what the server has is left")
	}
}

// What the server has is one row that is no work: it counts nowhere, is read once for all
// collections and goes with the last one of them, or with the import that nobody confirms.
func TestImportLibraryCountsNowhere(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
	svc.ListNeeds = nothingMissing
	turn.Follow = func(_ context.Context, _ string, c ImportCollection) (ImportList, error) {
		return ImportList{Source: fmt.Sprint("c:", c.TMDB), Reading: ListReading{Titles: films(1, 1), Stamp: ListStamp{"tmdb": "1"}, Settled: true}}, nil
	}
	has := ImportItem{Item: ImportLibraryItem, ImportTitle: ImportTitle{Library: []int64{1}}}
	followed := func(n int64) ImportItem {
		return ImportItem{Item: CollectionItem(n), ImportTitle: ImportTitle{Name: "Harbour", Collection: &ImportCollection{TMDB: n}}}
	}
	left := func() (n int) {
		t.Helper()
		check(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_imports`).Scan(&n))
		return n
	}
	most := make([]ImportItem, 0, importMost+1)
	for n := range importMost {
		most = append(most, importFilm(n+1))
	}
	check(t, svc.BeginImport(ctx, keeper, "most", "", append(most, has)))
	check(t, svc.StopImport(ctx, keeper, "most"))

	begin := func(items ...ImportItem) ImportSummary {
		t.Helper()
		check(t, svc.BeginImport(ctx, keeper, "one", "", append(items, has)))
		turnImports(t, turn)
		return must(svc.Import(ctx, keeper, "one", ImportConfirm{}))
	}
	if sum := begin(importFilm(1), followed(5), followed(6)); !sum.Ready || sum.Titles != 1 || sum.Read != 1 || sum.LeftOut != 0 || len(sum.Collections) != 2 {
		t.Fatalf("%+v", sum)
	}
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Collections: true}))
	if sum := must(svc.Import(ctx, keeper, "one", ImportConfirm{})); sum.Titles != 1 || sum.Collecting != 2 || sum.Waits != 0 {
		t.Errorf("%+v", sum)
	}
	queries, stats := store.WithQueryStats(ctx)
	r := must(scanImport(s.db.QueryRowContext(ctx, `SELECT `+importColumns+` FROM keep_imports WHERE step=? ORDER BY id LIMIT 1`, ImportCollecting)))
	if first := must(turn.has(queries, r.source)); !first[core.MovieKey(1)] || stats.Queries() != 2 {
		t.Errorf("%v by %d statements", first, stats.Queries())
	}
	if must(turn.has(queries, r.source)); stats.Queries() != 3 {
		t.Errorf("read again by %d statements", stats.Queries()-2)
	}
	turnImports(t, turn)
	if n := left(); n != 0 {
		t.Errorf("%d rows are left", n)
	}
	// Alone it is nothing under way: nothing is read or searched for, and no clean-up waits.
	must(s.db.ExecContext(ctx, `INSERT INTO keep_imports(source,item,by_id,step,detail,created_at) VALUES('one',?,1,?,'{"library":[1]}',?)`, ImportLibraryItem, ImportLibrary, ms(clock.db)))
	did, wait, err := turn.Next(ctx)
	_, none := svc.Import(ctx, keeper, "one", ImportConfirm{})
	if did || wait != 0 || err != nil || !errors.Is(none, ErrNotFound) || len(must(s.Importing(ctx))) != 0 {
		t.Errorf("%t, %v, %v, %v", did, wait, err, none)
	}
	begin(followed(7))
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}))
	if turnImports(t, turn); left() != 0 {
		t.Error("it is left without the collections")
	}
	begin(followed(8))
	clock.db = clock.db.Add(importForget + time.Hour)
	turn.forgotten = time.Time{}
	if turnImports(t, turn); left() != 0 {
		t.Error("it is left of an import that nobody confirmed")
	}
}

// A yes is for the import whose numbers the person saw, and for no other of that server.
func TestImportConfirmsWhatWasSeen(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
	begin := func(film int) int64 {
		t.Helper()
		check(t, svc.BeginImport(ctx, keeper, "one", "", []ImportItem{importFilm(film)}))
		turnImports(t, turn)
		return must(svc.Import(ctx, keeper, "one", ImportConfirm{})).Which
	}
	old, now := begin(1), begin(2)
	if err := svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Which: old}); old == now || !errors.Is(err, ErrImportChanged) {
		t.Errorf("%d and %d: %v", old, now, err)
	}
	if turnImports(t, turn); len(must(s.List(ctx))) != 0 {
		t.Error("kept without a yes")
	}
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Which: now}))
	if turnImports(t, turn); len(must(s.List(ctx))) != 1 {
		t.Error("not kept")
	}
}

// A person gives a film the version of an import, with a profile of their own, while the import
// is about to: that stays.
func TestImportLeavesAVersionGivenMeanwhile(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("writers of SQLite are one after the other")
	}
	ctx, svc := t.Context(), wishes(s)
	k := must(svc.Keep(ctx, keeper, core.MovieKey(1)))
	must(db.ExecContext(ctx, `UPDATE keep_titles SET has_version=0 WHERE id=?`, k.ID))
	check(t, svc.BeginImport(ctx, keeper, "one", AutoSlot, []ImportItem{importFilm(1)}))
	must(db.ExecContext(ctx, `UPDATE keep_imports SET step=?,title_key=?,profile='Theirs'`, ImportConfirmed, core.MovieKey(1)))
	r := must(scanImport(db.QueryRowContext(ctx, `SELECT `+importColumns+` FROM keep_imports`)))
	person := must(db.BeginTx(ctx, nil))
	defer person.Rollback()
	must(person.ExecContext(ctx, `UPDATE keep_titles SET has_version=1,profile='Mine' WHERE id=?`, k.ID))
	var pid int
	check(t, person.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	done := make(chan error, 1)
	go func() {
		done <- s.importTx(ctx, &r, func(st *Store) error { _, err := st.keepImportedFilm(ctx, r, nil); return err })
	}()
	waitFor(t, "the import", func() bool {
		var waiting int
		check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting))
		return waiting > 0
	})
	check(t, person.Commit())
	if err := <-done; !errors.Is(err, ErrImportMoved) {
		t.Errorf("the import: %v", err)
	}
	if got := must(s.Get(ctx, k.ID)); got.Profile != "Mine" {
		t.Errorf("the profile is %q", got.Profile)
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

// A title that a person stopped here does not come back by an import, whenever that was before it
// would have been kept. One that is allowed again, or that somebody keeps since, comes as any other.
func TestImportLeavesOutWhatWasStopped(t *testing.T) {
	has := films(1, 6)
	w := newListsWorld(t, ListChoice{}, has...)
	ctx, svc, turn := t.Context(), w.svc, importsOf(w.s)
	turn.Profile = w.svc.ProfileFor
	w.addsOn = false // the list has them, and nothing of it is kept yet
	w.feed()
	stop := func(n int64) { t.Helper(); must(svc.Stop(ctx, keeper, core.MovieKey(n))) }
	for _, n := range []int64{1, 4, 6} {
		stop(n)
	}
	must(svc.Keep(ctx, keeper, core.MovieKey(6)))
	films := []ImportItem{importFilm(1), importFilm(2), importFilm(3), importFilm(4), importFilm(5), importFilm(6)}
	films[0].Copies = []ImportCopy{{File: 1}} // of Usenet, and nobody is asked for its NZB
	turn.Came = func(context.Context, string, map[int]bool) (map[int]ImportCopy, bool, error) {
		return map[int]ImportCopy{1: {File: 1, Other: true}}, true, nil
	}
	begin := func() {
		t.Helper()
		check(t, svc.BeginImport(ctx, keeper, "one", "", films))
		turnImports(t, turn)
		if sum := must(svc.Import(ctx, keeper, "one", ImportConfirm{})); sum.Stopped != 2 || sum.Films != 3 || sum.Kept != 1 || sum.Unstored != 0 {
			t.Fatalf("%+v", sum)
		}
	}
	begin()
	if lacks := must(svc.UnstoredCopies(ctx, keeper, "one")); len(lacks) != 0 {
		t.Errorf("asks for %+v", lacks)
	}
	films[0].Copies = nil
	begin()
	check(t, svc.AllowAgain(ctx, keeper, w.list.ID, core.MovieKey(4)))
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}))
	stop(2)
	profile, asked := turn.Profile, false
	turn.Profile = func(ctx context.Context, by int64, key core.RatingKey) (string, error) {
		if key == core.MovieKey(5) && !asked { // it is being brought in already
			asked = true
			stop(5)
		}
		return profile(ctx, by, key)
	}
	turnImports(t, turn)
	var kept []core.RatingKey
	for _, k := range must(w.s.List(ctx)) {
		kept = append(kept, k.TitleKey)
	}
	if slices.Sort(kept); !asked || !slices.Equal(kept, []core.RatingKey{core.MovieKey(3), core.MovieKey(4), core.MovieKey(6)}) {
		t.Errorf("kept %v", kept)
	}
	if _, err := svc.Import(ctx, keeper, "one", ImportConfirm{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("not over: %v", err)
	}
}

// Whoever stops a title and an import that keeps it are one after the other: the import holds
// the lists that have the title from before it asks whether that is stopped until it is kept.
func TestImportHoldsTheListsOfItsTitle(t *testing.T) {
	if store.DialectOf(newListsWorld(t, ListChoice{}).db) != store.Postgres {
		t.Skip("writers of SQLite are one after the other")
	}
	for _, step := range []int{ImportConfirmed, ImportMissing, ImportKept} {
		w := newListsWorld(t, ListChoice{}, core.MovieKey(1))
		ctx := t.Context()
		w.addsOn = false
		w.feed()
		check(t, w.svc.BeginImport(ctx, keeper, "one", "", []ImportItem{importFilm(1)}))
		must(w.db.ExecContext(ctx, `UPDATE keep_imports SET step=?,title_key=?`, step, core.MovieKey(1)))
		r := must(scanImport(w.db.QueryRowContext(ctx, `SELECT `+importColumns+` FROM keep_imports`)))
		var free bool
		check(t, w.s.importTx(ctx, &r, func(*Store) error {
			var id int64
			err := w.db.QueryRowContext(ctx, `SELECT id FROM keep_lists WHERE id=? FOR UPDATE SKIP LOCKED`, w.list.ID).Scan(&id)
			if free = err == nil; errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}))
		if free != (step == ImportKept) { // it is kept by then, and a stop ends that as ever
			t.Errorf("at step %d the list is free: %t", step, free)
		}
	}
}

// A person who stops a title while an import writes: both end, and the title is not kept.
func TestImportBesideAStopAtOnce(t *testing.T) {
	if store.DialectOf(newListsWorld(t, ListChoice{}).db) != store.Postgres {
		t.Skip("writers of SQLite are one after the other")
	}
	film := core.MovieKey(1)
	for _, tc := range []struct {
		name  string
		waits bool // the stop waits for the import
		do    func(context.Context, *Store, importRow) error
	}{
		{"keeps the film", true, func(ctx context.Context, st *Store, r importRow) error {
			_, err := st.keepImportedFilm(ctx, r, nil)
			return err
		}},
		{"switches a collection on", false, func(ctx context.Context, st *Store, r importRow) error {
			return st.follow(ctx, r.by, "c:5", own(film), func(core.RatingKey) bool { return true })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{}, film)
			ctx := t.Context()
			w.addsOn = false
			w.feed()
			check(t, w.svc.BeginImport(ctx, keeper, "one", "", []ImportItem{importFilm(1)}))
			step, key := ImportConfirmed, film
			if !tc.waits {
				step, key = ImportCollecting, 0
			}
			must(w.db.ExecContext(ctx, `UPDATE keep_imports SET step=?,title_key=?,profile='HD'`, step, key))
			r := must(scanImport(w.db.QueryRowContext(ctx, `SELECT `+importColumns+` FROM keep_imports`)))
			done := make(chan error, 1)
			check(t, w.s.importTx(ctx, &r, func(st *Store) error {
				if err := tc.do(ctx, st, r); err != nil {
					return err
				}
				var pid int
				if err := st.db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					return err
				}
				go func() { _, err := w.svc.Stop(ctx, keeper, film); done <- err }()
				waitFor(t, "the stop", func() bool {
					var waiting int
					check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting))
					if tc.waits && len(done) > 0 {
						t.Fatal("the stop did not wait")
					}
					return waiting > 0 || len(done) > 0
				})
				return st.endImport(ctx, r)
			}))
			check(t, <-done)
			w.feed()
			if state := w.states()[film]; state != ListStopped {
				t.Errorf("the list has it as %q", state)
			}
			if kept := must(w.s.List(ctx)); len(kept) != 0 {
				t.Errorf("kept: %+v", kept)
			}
		})
	}
}

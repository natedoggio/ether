package keep

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// beside notes what the leader has versions of a title choose among: "x y for auto uhd small".
// says is what becomes of each with the last one of these, nil for nothing that is new to it.
func (w *copyHousehold) beside(says func(content string, version Keep) Filled) *[]string {
	asked := &[]string{}
	w.seasons.BindBeside = func(ctx context.Context, title core.RatingKey, contents []string, keeps []int64, _ func(Filled) bool) (map[int64]Filled, error) {
		out, of, what := map[int64]Filled{}, []string{}, []string{}
		for _, content := range contents {
			what = append(what, w.names[content])
		}
		for _, id := range keeps {
			k := must(w.s.Get(ctx, id))
			if k.TitleKey != title {
				w.t.Errorf("%d is of %s", id, k.TitleKey)
			}
			of = append(of, k.Slot)
			if out[id] = FilledSkipped; says != nil {
				out[id] = says(contents[len(contents)-1], k)
			}
		}
		*asked = append(*asked, strings.Join(what, " ")+" for "+strings.Join(of, " "))
		return out, nil
	}
	return asked
}

// inThree is a household with a film in three versions, none of which has a copy or a job.
func inThree(t *testing.T) (w *copyHousehold, film core.RatingKey, gets func(version, what string)) {
	w, film = newCopyHousehold(t), core.MovieKey(1)
	must(w.s.Add(t.Context(), Keep{TitleKey: film, Profile: "HD"}, owner))
	w.inVersions(film, threeOf, nil)
	return w, film, func(version, what string) {
		t.Helper()
		w.holds(versionRow(t, w.s, film, version), filmIn(1080))
		w.names[hashOf(w.copies)] = what
	}
}

// due are the titles whose versions are to look, each with its rows for which that is noted.
func (w *copyHousehold) due() (out []string) {
	w.t.Helper()
	check(w.t, w.s.each(w.t.Context(), `SELECT k.title_key,k.slot FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id WHERE b.beside_at>0 ORDER BY k.title_key,k.id`, func(rows *sql.Rows) error {
		var title core.RatingKey
		var slot string
		err := rows.Scan(&title, &slot)
		out = append(out, fmt.Sprint(title.TMDB(), "/", slot))
		return err
	}))
	return out
}

// When a version of a title is bound to a torrent the others are to look, but for those that have the
// same one. Whether that is noted is one thing with the binding, so it does not count which
// leader there is, nor when. All versions of the title choose among all that they have.
func TestVersionsLookAtWhatAnotherGot(t *testing.T) {
	for _, anew := range []bool{false, true} {
		w, film, gets := inThree(t)
		must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(2), Profile: "HD"}, owner))
		asked := w.beside(nil)
		is := func(what string, due []string, want ...string) {
			t.Helper()
			if got := w.due(); !slices.Equal(got, due) {
				t.Errorf("a new leader %t, %s: %q are to look, want %q", anew, what, got, due)
			}
			if anew {
				by := w.seasons.BindBeside
				w.later(10 * 24 * time.Hour)
				w.term()
				w.seasons.BindBeside = by
			}
			if w.work(); !slices.Equal(*asked, want) || len(w.due()) != 0 {
				t.Errorf("a new leader %t, %s: asked %q, want %q; then %q are to look", anew, what, *asked, want, w.due())
			}
			*asked = nil
		}
		is("nothing was bound", nil)
		w.has(core.MovieKey(2), filmIn(1080)) // that is kept in one version
		is("a film in one version", nil)
		gets("uhd", "x")
		is("one was bound", []string{"1/auto", "1/small"}, "x for auto small uhd")
		is("nothing is new", nil)
		gets("small", "y")
		is("another one was", []string{"1/auto", "1/uhd"}, "y x for auto small uhd")
		w.ready.bind(versionRow(t, w.s, film, AutoSlot), must(w.s.torrentHold(t.Context(), hashOf(w.copies))), true)
		is("two have the same", []string{"1/uhd"}, "y x for auto small uhd")
		w.ready.bind(versionRow(t, w.s, film, "uhd"), must(w.s.torrentHold(t.Context(), hashOf(w.copies))), true)
		is("all have it", nil)
		b := must(w.s.Bindings(t.Context(), versionRow(t, w.s, film, "uhd").ID))[0]
		check(t, w.s.Unbind(t.Context(), b))
		is("one has lost it", nil)
		w.exec(`UPDATE keep_titles SET has_version=0 WHERE slot='auto' AND title_key=?`, int64(film))
		gets("uhd", "z")
		is("the first row stands for none", []string{"1/small"}, "y z for small uhd")
	}
}

// A version that is switched on again with the copy that it had is one that was bound.
func TestVersionThatIsBackIsLookedAt(t *testing.T) {
	w, film, gets := inThree(t)
	asked := w.beside(nil)
	gets(AutoSlot, "x")
	w.work()
	further := []Version{{ID: "small", Profile: "SD"}, {ID: "uhd", Profile: "4K"}}
	keptIn(t, w.s, film, further)
	gets("small", "y")
	w.work()
	*asked = nil
	keptIn(t, w.s, film, append([]Version{{ID: AutoSlot, Profile: "HD"}}, further...))
	if due := w.due(); !slices.Equal(due, []string{"1/small", "1/uhd"}) {
		t.Errorf("%q are to look", due)
	}
	if w.work(); !slices.Equal(*asked, []string{"x y for auto small uhd"}) {
		t.Errorf("asked %q", *asked)
	}
}

// What is bound while the versions of a title look, for that title or for another, is looked at
// after that, however long the look takes.
func TestBoundDuringALook(t *testing.T) {
	w, film, gets := inThree(t)
	other := core.MovieKey(2)
	must(w.s.Add(t.Context(), Keep{TitleKey: other, Profile: "HD"}, owner))
	w.inVersions(other, threeOf, nil)
	looks, late := 0, false
	asked := w.beside(func(_ string, k Keep) Filled {
		if looks++; !late {
			late = true
			w.holds(versionRow(t, w.s, other, "uhd"), filmIn(1080))
			w.names[hashOf(w.copies)] = "late"
			w.holds(versionRow(t, w.s, film, "small"), filmIn(720))
			w.names[hashOf(w.copies)] = "y"
			w.later(6 * time.Minute)
		}
		return FilledSkipped
	})
	gets("uhd", "x")
	w.work()
	if want := []string{"x for auto small uhd", "y x for auto small uhd", "late for auto small uhd"}; !slices.Equal(*asked, want) || len(w.due()) != 0 {
		t.Errorf("asked %q, want %q; %q are to look", *asked, want, w.due())
	}
}

// If the episode gets another number during a look, its rows and their marks go to that title. The
// look at the old one ends none of them.
func TestRenumberedDuringALook(t *testing.T) {
	ctx := t.Context()
	w := newTellWorld(t)
	w.season(1, 2, 1, 2, 3, 4, 50)
	k := w.ready(ep(5), 5, tale(50, 2, 5))
	keptIn(t, w.s, k.TitleKey, []Version{{AutoSlot, "4K"}, {"small", "SD"}})
	small := versionRow(t, w.s, k.TitleKey, "small")
	fails(t, w.s, small)
	w.check()
	check(t, w.s.markBeside(ctx, []int64{k.ID}))
	marked := func() int { return w.count(`SELECT count(*) FROM keep_bindings WHERE beside_at>0`) }
	seasons := &Seasons{Store: w.s, BindBeside: func(_ context.Context, title core.RatingKey, _ []string, keeps []int64, _ func(Filled) bool) (map[int64]Filled, error) {
		if title != ep(5) || len(keeps) != 2 {
			t.Fatalf("%v of %s look", keeps, title)
		}
		w.season(1, 2, 1, 2, 3, 4, 99, 50)
		w.check()
		if is := must(w.s.Get(ctx, small.ID)).TitleKey; is != ep(6) || marked() != 1 {
			t.Fatalf("it is %s now, and %d are marked", is, marked())
		}
		return map[int64]Filled{small.ID: FilledSkipped}, nil
	}}
	if did, err := seasons.takeBeside(ctx, k.TitleKey, w.clock.db); err != nil || !did || marked() != 1 {
		t.Errorf("a look %t, %v, and %d are marked", did, err, marked())
	}
}

// Of thousands of titles in several versions none is read when nothing is to look, and one after
// the other when all are: a season that is due waits for one of them at most.
func TestCostOfWhatAnotherGot(t *testing.T) {
	const films, first = 5000, 100_001 // beyond the ids that the database gives
	w := newCopyHousehold(t)
	w.many(first, films)
	for i, slot := range []string{"small", "uhd"} {
		offset := (i + 1) * films
		w.exec(`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at,slot,version_of) SELECT id+?,title_key,profile,0,0,?,id FROM keep_titles WHERE slot='auto'`, offset, slot)
		w.exec(`INSERT INTO keep_bindings(keep_id,title_key,hold_id,bound_by,file_path,ever_held) SELECT keep_id+?,title_key,hold_id,'match','f',1 FROM keep_bindings WHERE keep_id<?`, offset, first+films)
	}
	for _, table := range []string{"keep_titles", "keep_bindings"} {
		w.exec(`ANALYZE ` + table)
	}
	looks := 0
	w.seasons.BindBeside = func(context.Context, core.RatingKey, []string, []int64, func(Filled) bool) (map[int64]Filled, error) {
		looks++
		return nil, nil
	}
	turn := func() (did bool, queries int) {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		did, _, err := w.seasons.Next(ctx)
		check(t, err)
		return did, int(stats.Queries())
	}
	for range 3 {
		turn()
	}
	with := w.seasons.BindBeside
	_, all := turn()
	w.seasons.BindBeside = nil
	_, without := turn()
	w.seasons.BindBeside = with
	if all > without+1 || looks != 0 {
		t.Errorf("with nothing to look at a turn has %d statements, %d without that, and %d titles looked", all, without, looks)
	}
	w.exec(`UPDATE keep_bindings SET beside_at=1,beside_from=1 WHERE keep_id<?`, first+films)
	w.keep(88, 3)
	turns := 0
	for ; len(w.searches) == 0 && turns < 20; turns++ {
		turn()
	}
	if len(w.searches) == 0 || looks == 0 || looks > turns/2+1 {
		t.Errorf("the season had %d searches after %d turns, in which %d titles looked", len(w.searches), turns, looks)
	}
	if _, queries := turn(); queries > all+25 {
		t.Errorf("a turn with one of %d titles has %d statements", films, queries)
	}
}

// A version that takes the copy of another was bound as well, so its title has one more look. That
// finds nothing, and writes nothing.
func TestLookAtWhatAnotherGotEnds(t *testing.T) {
	w, film, gets := inThree(t)
	writes := func() (out string) {
		check(t, w.s.each(t.Context(), `SELECT k.slot,k.revision,b.revision,COALESCE(b.hold_id,0),(SELECT COUNT(*) FROM keep_jobs) FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id ORDER BY k.id`, func(rows *sql.Rows) error {
			var slot string
			var keep, binding, hold, jobs int64
			err := rows.Scan(&slot, &keep, &binding, &hold, &jobs)
			out += fmt.Sprintln(slot, keep, binding, hold, jobs)
			return err
		}))
		return out
	}
	was := ""
	asked := w.beside(func(content string, k Keep) Filled {
		if k.Slot != AutoSlot || was != "" {
			return FilledSkipped
		}
		w.ready.bind(k, must(w.s.torrentHold(t.Context(), content)), true)
		was = writes()
		return FilledBound
	})
	gets("uhd", "x")
	w.work()
	if want := []string{"x for auto small uhd", "x for auto small uhd"}; !slices.Equal(*asked, want) || writes() != was {
		t.Errorf("asked %q, want %q; it was\n%sand is\n%s", *asked, want, was, writes())
	}
	if h := must(w.s.Bindings(t.Context(), versionRow(t, w.s, film, AutoSlot).ID))[0].HoldID; h == 0 {
		t.Error("the first version has no copy")
	}
	for range 5 {
		w.later(time.Hour)
		w.work()
	}
	if len(*asked) != 2 {
		t.Errorf("then asked %q", *asked)
	}
}

// Whoever cannot tell yet, or can have nothing yet, looks again each hour, and not for ever.
func TestLookAtWhatAnotherGotAgain(t *testing.T) {
	for says, hours := range map[Filled]int{FilledUnclear: int(packGives / time.Hour), FilledWaits: int(packsFrom / time.Hour), FilledSkipped: 0, FilledAbsent: 0, FilledUseless: 0} {
		w, _, gets := inThree(t)
		asked := w.beside(func(_ string, k Keep) Filled {
			if k.Slot == "small" {
				return says
			}
			return FilledSkipped
		})
		gets("uhd", "x")
		for range 100 {
			w.work()
			w.later(time.Hour)
		}
		if len(*asked) != 1+hours {
			t.Errorf("%s: %d looks, want %d", says, len(*asked), 1+hours)
		}
	}
}

// A version whose own job waits for its next search or for an account has the copy by that job,
// which looks now. One that does something, follows an add, or waits for a person's own choice
// does not. The place in line and the tries of the job stay as they are.
func TestJobLooksAtWhatAnotherGot(t *testing.T) {
	for _, tc := range []struct {
		name, set string
		job, busy bool
	}{
		{"for its next search", `status='waiting',outcome='no-release'`, true, false},
		{"after its last try", `status='waiting',outcome='no-release',adds=10,tried=12`, true, false},
		{"with nothing left to try", `status='waiting',outcome='exhausted'`, true, false},
		{"for its film", `status='waiting',outcome='unreleased'`, true, false},
		{"for an account", `status='waiting',outcome='waiting',wait_account_fp='a',wait_need='any'`, true, false},
		{"for a moment", `status='waiting',outcome='waiting'`, false, true},
		{"for a download", `status='waiting',outcome='downloading'`, false, true},
		{"queued", `status='queued'`, false, true},
		{"at work", `status='running',owner_node='n'`, false, true},
		{"for what a person picked", `status='waiting',outcome='no-release',reason='picked'`, false, true},
		{"it failed", `status='failed',outcome='exhausted',adds=10,due_at=NULL`, false, false},
	} {
		w, film, gets := inThree(t)
		k := versionRow(t, w.s, film, AutoSlot)
		j := must(w.s.AddJob(t.Context(), Job{KeepID: k.ID, Kind: JobAdd}))
		at := ms(w.clock.db.Add(20 * time.Hour))
		w.exec(`UPDATE keep_jobs SET wait_until=?,due_at=?,waiting_since=5 WHERE id=?`, at, at, j.ID)
		w.exec(`UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, j.ID)
		was := must(w.s.Job(t.Context(), j.ID))
		missing := must(w.s.MissingCopies(t.Context(), []int64{k.ID}))
		if len(missing) != 1 || missing[0].Job != 0 != tc.job || missing[0].Busy != tc.busy {
			t.Errorf("%s: %+v", tc.name, missing)
			continue
		}
		if vacant := must(w.s.Vacancies(t.Context(), []int64{k.ID})); !tc.job && !tc.busy && vacant[k.ID] != missing[0].Vacancy {
			t.Errorf("%s: %+v, and %+v by the rule for all", tc.name, missing[0].Vacancy, vacant)
		}
		w.beside(func(_ string, k Keep) Filled {
			if k.Slot == AutoSlot {
				return FilledByJob
			}
			return FilledSkipped
		})
		gets("uhd", "x")
		w.work()
		is := must(w.s.Job(t.Context(), j.ID))
		if due := is.Due(w.clock.db) && !was.Due(w.clock.db); due != tc.job {
			t.Errorf("%s: due %t, want %t: %+v", tc.name, due, tc.job, is)
		}
		if is.Adds != was.Adds || is.Tried != was.Tried || !is.WaitingSince.Equal(was.WaitingSince) || is.Outcome != was.Outcome || is.WaitAccountFP != was.WaitAccountFP {
			t.Errorf("%s: it was %+v and is %+v", tc.name, was, is)
		}
	}
}

// Every read of it is by an index.
func TestPlansOfWhatAnotherGot(t *testing.T) {
	w := newCopyHousehold(t)
	w.many(1, 5000)
	for _, table := range []string{"jobs", "holds", "bindings", "titles"} {
		w.exec(`ANALYZE keep_` + table)
	}
	marked := planRow{"whether a title is to look", "keep_bindings_beside", `SELECT EXISTS(` + besideAnySQL + `)`, nil}
	goByIndexes(t, w.db, []planRow{marked}) // nothing is, as at most times
	w.exec(`UPDATE keep_bindings SET beside_at=1000*keep_id WHERE keep_id<=20`)
	w.exec(`ANALYZE keep_bindings`)
	goByIndexes(t, w.db, []planRow{
		marked,
		{"which one is the next", "keep_bindings_beside", besideDueSQL + besideFirstSQL, nil},
		{"what the versions have", "keep_titles_title_key|sqlite_autoindex_keep_titles", besideRowsSQL, []any{int64(core.MovieKey(77))}},
		{"who is to look after a binding", "keep_titles_pkey|INTEGER PRIMARY KEY", markBesideSQL + ` IN (?,?))`, []any{1, 5, 7}},
		{"which of them miss a copy", "keep_titles_pkey|INTEGER PRIMARY KEY", missingCopiesSQL + `?,?) AND ` + missesSQL + steadySQL, []any{5, 7}},
		{"their jobs", "keep_jobs_", jobBesideSQL + ` IN (?,?)`, []any{1, 5, 7}},
	})
}

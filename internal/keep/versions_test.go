package keep

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The versions of the tests: the first one, and two of a household's.
var (
	onlyFirst = []Version{{AutoSlot, "HD"}}
	threeOf   = []Version{{AutoSlot, "HD"}, {"uhd", "4K"}, {"small", "SD"}}
	notFirst  = []Version{{"uhd", "4K"}}
)

// keptIn has a title be kept in versions, as a person says.
func keptIn(t *testing.T, s *Store, key core.RatingKey, versions []Version) {
	t.Helper()
	check(t, Service{Store: s}.SetVersions(t.Context(), keeper, key, versions, nil))
}

// fails ends the search that a version began with, without a copy.
func fails(t *testing.T, s *Store, k Keep) {
	t.Helper()
	j := activeJobs(t, s, k)[0]
	j.Status, j.Outcome = JobFailed, JobExhausted
	must(s.UpdateJob(t.Context(), j))
}

// versionRow is the row of a title for one of its versions.
func versionRow(t *testing.T, s *Store, key core.RatingKey, version string) Keep {
	t.Helper()
	return must(s.Find(t.Context(), key, scopeOf(key), version))
}

// versionsOf are the versions that the rows of a title say, as "auto HD", and "none"
// for a first row that stands for none.
func versionsOf(t *testing.T, s *Store, key core.RatingKey) string {
	t.Helper()
	var out []string
	check(t, s.each(t.Context(), `SELECT k.slot,k.profile,k.has_version,COALESCE((SELECT f.slot FROM keep_titles f WHERE f.id=k.version_of AND f.title_key=k.title_key AND f.scope=k.scope),'')
 FROM keep_titles k WHERE k.title_key=? ORDER BY k.version_of IS NOT NULL,k.slot`, func(rows *sql.Rows) error {
		var slot, profile, of string
		var stands bool
		err := rows.Scan(&slot, &profile, &stands, &of)
		if of == "" != (slot == AutoSlot) {
			t.Errorf("%s of %d is a version of %q", slot, key, of)
		}
		if !stands {
			profile = "none"
		}
		out = append(out, slot+" "+profile)
		return err
	}, key))
	return strings.Join(out, ", ")
}

// Whoever keeps a title keeps it in all its versions: each row gives the same answer to
// every question about who wants it, for each kind of reason.
func TestVersionsHaveTheTitlesReasons(t *testing.T) {
	show := func(s *Store) Reason { return showReason(keptShow(t, s, 1).ID) }
	for _, tc := range []struct {
		name    string
		reasons func(*Store) []Reason
		want    string // any own show listed rests, listedSQL, restsSQL, rankSQL
	}{
		{"a person", func(*Store) []Reason { return []Reason{owner} }, "true true false true false, 1 0 0"},
		{"a request", func(*Store) []Reason { return []Reason{{ReasonRequest, "7"}} }, "true true false true false, 1 0 0"},
		{"a list", func(*Store) []Reason { return []Reason{{ReasonList, "1"}} }, "true true false true false, 1 0 1"},
		{"a show", func(s *Store) []Reason { return []Reason{show(s)} }, "true false true false false, 0 0 0"},
		{"a show and a person", func(s *Store) []Reason { return []Reason{show(s), owner} }, "true true true true false, 1 0 0"},
		{"what a list left", func(*Store) []Reason { return []Reason{{ReasonLeft, "1"}} }, "true false false true true, 1 1 0"},
		{"what a list left, of a show", func(s *Store) []Reason { return []Reason{{ReasonLeft, "1"}, show(s)} }, "true false true true false, 1 0 0"},
	} {
		s, db, _ := newTestStore(t)
		ctx := t.Context()
		k := must(s.Add(ctx, Keep{TitleKey: core.EpisodeKey(1, 1, 1), Profile: "HD", Versions: threeOf}, owner))
		must(db.ExecContext(ctx, `DELETE FROM keep_reasons WHERE keep_id=?`, k.ID))
		for _, r := range tc.reasons(s) {
			must(db.ExecContext(ctx, `INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,0)`, k.ID, r.Reason, r.Source))
		}
		reasons := must(s.Reasons(ctx, k.ID))
		var wanted []bool
		for _, version := range []string{AutoSlot, "uhd", "small"} {
			row := versionRow(t, s, k.TitleKey, version)
			is := must(s.standing(ctx, row.ID))
			var listed, rests, rank int
			check(t, db.QueryRowContext(ctx, `SELECT CASE WHEN `+listedSQL("k.id")+` THEN 1 ELSE 0 END,CASE WHEN `+restsSQL("k.id")+` THEN 1 ELSE 0 END,`+rankSQL("k.id")+` FROM keep_titles k WHERE k.id=?`, row.ID).
				Scan(&listed, &rests, &rank))
			if got := fmt.Sprintf("%t %t %t %t %t, %d %d %d", is.any, is.own, is.show, is.listed, is.rests, listed, rests, rank); got != tc.want || !is.stands {
				t.Errorf("%s, %s: %s, want %s", tc.name, version, got, tc.want)
			}
			if got := must(s.Reasons(ctx, row.ID)); !slices.Equal(got, reasons) {
				t.Errorf("%s, %s: reasons %v, want %v", tc.name, version, got, reasons)
			}
			wanted = append(wanted, must(s.wanted(ctx, row.ID)))
		}
		if wanted[1] != wanted[0] || wanted[2] != wanted[0] {
			t.Errorf("%s: wanted %v", tc.name, wanted)
		}
	}
}

// Every way to a further row is setVersions, and leaves the same rows: a title kept
// anew, one that is edited, one that its show attaches or gives its own, and the show.
func TestVersionsAreWrittenInOnePlace(t *testing.T) {
	const all, one = "auto HD, small SD, uhd 4K", "auto HD"
	w := newShowWorld(t, Policy{All: true}, 3)
	ctx, svc := t.Context(), Service{Store: w.s, KnownProfile: func(name string) bool { return name != "gone" }}
	film := core.MovieKey(1)
	is := func(name string, key core.RatingKey, want string) {
		t.Helper()
		if got := versionsOf(t, w.s, key); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	must(w.s.Add(ctx, Keep{TitleKey: film, Profile: "HD", Versions: threeOf}, owner))
	is("kept anew", film, all)
	first := versionRow(t, w.s, film, AutoSlot)
	must(w.s.Add(ctx, Keep{TitleKey: film, Profile: "HD", Versions: onlyFirst}, Reason{ReasonRequest, "2"}))
	is("kept by another as well", film, all)
	for _, bad := range [][]Version{nil, {{"new", ""}}, {{"uhd", "gone"}}, {{"uhd", "4K"}, {"uhd", "HD"}}, {{AutoSlot, "HD"}, {AutoSlot, "HD"}}, {{"a b", "HD"}}} {
		if err := svc.SetVersions(ctx, keeper, film, bad, nil); err == nil {
			t.Errorf("%v is taken", bad)
		}
	}
	if err := svc.SetVersions(ctx, actor(3, "keep.use"), film, onlyFirst, nil); !errors.Is(err, ErrForbidden) {
		t.Error("anyone may:", err)
	}
	keptIn(t, w.s, film, onlyFirst)
	is("one again", film, one)
	uhd := []Version{{"uhd", "HD"}, {AutoSlot, "HD"}}
	keptIn(t, w.s, film, uhd)
	is("two with one profile", film, "auto HD, uhd HD")
	row := versionRow(t, w.s, film, "uhd")
	keptIn(t, w.s, film, threeOf)
	is("edited", film, all)
	if now := versionRow(t, w.s, film, "uhd"); now.ID != row.ID || now.Profile != "4K" || now.Revision != row.Revision+1 {
		t.Errorf("an edited version is %+v, was %+v", now, row)
	}
	keptIn(t, w.s, film, notFirst)
	is("only another", film, "auto none, uhd 4K")
	if now := versionRow(t, w.s, film, AutoSlot); now.ID != first.ID {
		t.Errorf("the title's row is %d, was %d", now.ID, first.ID)
	}

	keptIn(t, w.s, w.show.TitleKey, threeOf)
	is("a show", w.show.TitleKey, all)
	w.pass(20)
	for n := 1; n <= 3; n++ {
		is("attached", sxe(1, n), all)
	}
	must(svc.ChooseEpisode(ctx, keeper, w.show.TitleKey, sxe(1, 3), "", true)) // one of a person's own
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 3), Profile: "HD"}, owner))
	if err := svc.SetVersions(ctx, keeper, sxe(1, 1), notFirst, nil); !errors.Is(err, ErrNotEligible) {
		t.Error("one that only its show keeps:", err)
	}
	keptIn(t, w.s, w.show.TitleKey, notFirst)
	w.pass(20)
	is("the show gives its own", sxe(1, 1), "auto none, uhd 4K")
	is("not to one a person keeps", sxe(1, 3), all)
	w.list.Episodes = append(w.list.Episodes, core.ListedEpisode{Key: sxe(1, 4), Season: 1, Episode: 4, IDs: core.IDs{TMDB: 1004}, AirDate: day(4)})
	w.list.Seasons[0].Count = 4
	check(t, w.s.LookAt(ctx, w.show.TitleKey))
	w.pass(20)
	is("a new episode", sxe(1, 4), "auto none, uhd 4K")
	keptIn(t, w.s, w.show.TitleKey, onlyFirst)
	w.pass(20)
	is("the show in one again", sxe(1, 1), one)
	before := w.all()
	w.pass(20)
	if after := w.all(); after != before {
		t.Errorf("a pass without a change writes\n%s\nwas\n%s", after, before)
	}
	w.stop()
	w.pass(20)
	is("a show nobody keeps", sxe(1, 1), "")
	is("of it stays what a person keeps", sxe(1, 3), all)

	// What a person said goes with the title.
	k := versionRow(t, w.s, film, AutoSlot)
	for _, r := range must(w.s.Reasons(ctx, k.ID)) {
		must(w.s.RemoveReason(ctx, k.ID, r))
	}
	is("ended", film, "")
	must(w.s.Add(ctx, Keep{TitleKey: film, Profile: "HD"}, owner))
	is("kept again", film, one)
}

// Only the profiles that a person changes are judged. A version whose own is gone keeps
// nobody from switching off another, and is itself switched off like any other. One that
// gets another profile stays what it is: its row, its copy and its history.
func TestVersionProfiles(t *testing.T) {
	for _, key := range []core.RatingKey{core.MovieKey(1), core.ShowKey(1)} {
		w, _ := newListWorld(t)
		ctx, gone := t.Context(), ""
		svc := Service{Store: w.s, KnownProfile: func(name string) bool { return name != gone }}
		must(w.s.Add(ctx, Keep{TitleKey: key, Scope: scopeOf(key), Profile: "HD", Versions: threeOf}, owner))
		uhd := versionRow(t, w.s, key, "uhd")
		var h Hold
		if uhd.Scope == ScopeTitle {
			h = must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: w.descriptor(1, 5)}))
			w.bind(uhd, h, true)
		}
		events := len(historyOf(t, w.s, key))
		gone = "4K"
		for _, step := range []struct {
			name string
			set  []Version
			err  error
			want string
		}{
			{"another off", threeOf[:2], nil, "auto HD, uhd 4K"},
			{"another profile for another", []Version{{AutoSlot, "SD"}, {"uhd", "4K"}}, nil, "auto SD, uhd 4K"},
			{"a new one with it", []Version{{AutoSlot, "SD"}, {"uhd", "4K"}, {"small", "4K"}}, ErrNoProfile, "auto SD, uhd 4K"},
			{"it for another one", []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}, ErrNoProfile, "auto SD, uhd 4K"},
			{"one that is there instead", []Version{{AutoSlot, "SD"}, {"uhd", "HD"}}, nil, "auto SD, uhd HD"},
		} {
			if err := svc.SetVersions(ctx, keeper, key, step.set, nil); !errors.Is(err, step.err) {
				t.Errorf("%s of %d: %v, want %v", step.name, key, err, step.err)
			}
			if got := versionsOf(t, w.s, key); got != step.want {
				t.Errorf("%s of %d: %s, want %s", step.name, key, got, step.want)
			}
		}
		now := versionRow(t, w.s, key, "uhd")
		if now.ID != uhd.ID || now.Profile != "HD" || now.Revision != uhd.Revision+1 {
			t.Errorf("the version is %+v, was %+v", now, uhd)
		}
		if uhd.Scope == ScopeTitle {
			if b := must(w.s.Bindings(ctx, uhd.ID))[0]; b.HoldID != h.ID || b.FilePath != "movie" {
				t.Errorf("its copy is %+v", b)
			}
		}
		if got := historyOf(t, w.s, key); len(got) != events+1 || got[0].Event != EventVersionOff || got[0].Version != "small" {
			t.Errorf("told %+v", got)
		}
		gone = "HD"
		check(t, svc.SetVersions(ctx, keeper, key, []Version{{AutoSlot, "SD"}}, nil))
		if got := versionsOf(t, w.s, key); got != "auto SD" {
			t.Errorf("itself off: %s", got)
		}
	}
}

// A database that has not come to the columns yet has no list, and says that it waits.
func TestListBeforeVersions(t *testing.T) {
	ctx := t.Context()
	db := must(store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"keep": versionStep - 1})))
	t.Cleanup(func() { db.Close() })
	must(db.ExecContext(ctx, `UPDATE keep_list_reads SET asked=1,done=1`))
	if err := NewStore(db, nil).readList(ctx, &KeptList{}, ListQuery{}, 1, 10, Evidence{}); !errors.Is(err, ErrPending) {
		t.Errorf("the list: %v", err)
	}
}

// Before every server knows the step, and before its index is there, no title gets a
// further version.
func TestVersionsWaitForOlderServers(t *testing.T) {
	db := must(store.OpenMemory(store.WithMigrationCeiling(t.Context(), map[string]int{"keep": versionIndexStep - 1})))
	t.Cleanup(func() { db.Close() })
	check(t, addNeed(t.Context(), db))
	s := fixedStore(db)
	ctx, film := t.Context(), core.MovieKey(1)
	must(s.Add(ctx, Keep{TitleKey: film, Profile: "HD"}, owner))
	svc := Service{Store: s, VersionsKnown: func(context.Context) (bool, error) { return false, nil }}
	if err := svc.SetVersions(ctx, keeper, film, threeOf, nil); !errors.Is(err, ErrOlderServer) {
		t.Error("with an older server:", err)
	}
	svc.VersionsKnown = nil
	one := svc
	one.VersionsKnown = func(context.Context) (bool, error) { t.Error("asked for one version"); return false, nil }
	if err := one.SetVersions(ctx, keeper, film, []Version{{AutoSlot, "HD"}}, nil); !errors.Is(err, ErrPending) {
		t.Error("one version, without the index:", err)
	}
	if err := svc.SetVersions(ctx, keeper, film, threeOf, nil); !errors.Is(err, ErrPending) {
		t.Error("without the index:", err)
	}
	if _, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(2), Profile: "HD", Versions: threeOf}, owner); !errors.Is(err, ErrPending) {
		t.Error("kept anew:", err)
	}
	if got := versionsOf(t, s, film); got != "auto HD" {
		t.Error(got)
	}
	if chosen(t, s, film) {
		t.Error("what was refused is written down as a person's choice")
	}
	// Between the two everything reads and is kept as ever.
	page, err := s.Page(ctx, 0, 10, Evidence{})
	if err != nil || len(page.Keeps) != 1 || len(page.Keeps[0].Rows) != 1 {
		t.Errorf("the Kept page before the index: %+v, %v", page.Keeps, err)
	}
	if _, err := s.AttentionPage(ctx, 0, 0, 10, Evidence{}); err != nil {
		t.Error("what warns, before the index:", err)
	}
	if got := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(3), Profile: "HD"}, owner)); !must(s.RemoveReason(ctx, got.ID, owner)) {
		t.Error("a title does not end before the index")
	}
	show := keptShow(t, s, 1)
	episode := byShow(t, s, show, 1)
	sh := must(s.readShow(ctx, show.ID))
	sh.profile = "another"
	check(t, s.tx(ctx, func(tx *sql.Tx) error { return s.WithTx(tx).takeProfile(ctx, sh, []int64{episode.ID}) }))
	if got := versionsOf(t, s, episode.TitleKey); got != "auto another" {
		t.Error("an episode of a show with another profile, before the index:", got)
	}
	check(t, migrateKeep(t, db, 0))
	check(t, svc.SetVersions(ctx, keeper, film, threeOf, nil))
	// Before a server listens the columns are written, and nothing that grows.
	for _, m := range store.MigrationScripts(nil) {
		if m.Component != "keep" || m.Version < versionStep || m.Version > versionIndexStep {
			continue
		}
		later := m.Version == versionIndexStep
		if m.IndexOnly != later || later != (len(m.Postgres) == 0) {
			t.Errorf("keep/%d: %v on SQLite, before listening %v on PostgreSQL", m.Version, m.Statements, m.Postgres)
		}
	}
}

// chosen is whether a person chose a title's versions, which its first row alone says.
func chosen(t *testing.T, s *Store, key core.RatingKey) (yes bool) {
	t.Helper()
	check(t, s.each(t.Context(), `SELECT versions_set,version_of IS NOT NULL FROM keep_titles WHERE title_key=?`, func(rows *sql.Rows) error {
		var set, further bool
		err := rows.Scan(&set, &further)
		if set && further {
			t.Errorf("a further row of %d says it", key)
		}
		yes = yes || set
		return err
	}, key))
	return yes
}

// Only a person's SetVersions says that somebody chose a title's versions, also where it
// changes nothing, and it holds until nobody keeps the title any more. Nobody else
// switches the first version on again either.
func TestWhoChoseTheVersions(t *testing.T) {
	film, other, own := core.MovieKey(1), core.MovieKey(2), sxe(1, 1)
	type world struct {
		*listsWorld
		show core.RatingKey
	}
	add := func(w world, k Keep, r Reason) { must(w.s.Add(t.Context(), k, r)) }
	imported := func(w world) {
		svc, turn := wishes(w.s), importsOf(w.s)
		turn.Known, svc.ProfileFor = nil, w.svc.ProfileFor
		turn.Profile = w.svc.ProfileFor
		check(t, svc.BeginImport(t.Context(), keeper, "one", "", []ImportItem{importFilm(1)}))
		turnImports(t, turn)
		check(t, svc.ConfirmImport(t.Context(), keeper, "one", ImportConfirm{}))
		turnImports(t, turn)
	}
	chose := func(key core.RatingKey, versions []Version) func(world) {
		return func(w world) { keptIn(t, w.s, key, versions) }
	}
	kept := func(key core.RatingKey, versions []Version) func(world) {
		return func(w world) {
			add(w, Keep{TitleKey: key, Scope: scopeOf(key), Profile: "HD", Versions: versions}, owner)
		}
	}
	pass := func(w world) {
		check(t, w.s.LookAt(t.Context(), w.show))
		w.showWorld.show = must(w.s.Find(t.Context(), w.show, ScopeShow, AutoSlot))
		w.pass(20)
	}
	for _, tc := range []struct {
		name string
		key  core.RatingKey
		do   []func(world)
		want bool
		none bool // and it is not kept in the first
	}{
		{"kept", film, []func(world){kept(film, nil)}, false, false},
		{"kept in the household's versions", film, []func(world){kept(film, threeOf)}, false, false},
		{"kept in another one only", film, []func(world){kept(film, notFirst)}, false, true},
		{"chosen", film, []func(world){kept(film, nil), chose(film, threeOf)}, true, false},
		{"chosen as it was", film, []func(world){kept(film, threeOf), chose(film, threeOf)}, true, false},
		{"chosen as it was, in one", film, []func(world){kept(film, nil), chose(film, onlyFirst)}, true, false},
		{"chosen without the first", film, []func(world){kept(film, nil), chose(film, notFirst)}, true, true},
		{"another one is chosen", film, []func(world){kept(film, nil), kept(other, nil), chose(other, threeOf)}, false, false},
		{"kept by others after", film, []func(world){kept(film, nil), chose(film, notFirst), func(w world) { add(w, Keep{TitleKey: film, Profile: "HD"}, Reason{ReasonRequest, "7"}) }}, true, true},
		{"a list", film, []func(world){func(w world) { w.read(film) }}, false, false},
		{"a list after the choice", film, []func(world){kept(film, nil), chose(film, threeOf), func(w world) { w.read(film) }, func(w world) { w.read() }}, true, false},
		{"an import", film, []func(world){imported}, false, false},
		{"an import after the choice", film, []func(world){kept(film, nil), chose(film, notFirst), imported}, true, true},
		{"nobody keeps it, and somebody again", film, []func(world){kept(film, nil), chose(film, threeOf), func(w world) {
			must(w.s.RemoveReason(t.Context(), versionRow(t, w.s, film, AutoSlot).ID, owner))
		}, kept(film, nil)}, false, false},
		{"a show", core.ShowKey(showNumber), []func(world){kept(core.ShowKey(showNumber), threeOf), pass}, false, false},
		{"a show, chosen", core.ShowKey(showNumber), []func(world){kept(core.ShowKey(showNumber), nil), chose(core.ShowKey(showNumber), threeOf), pass}, true, false},
		{"a show, chosen as it was", core.ShowKey(showNumber), []func(world){kept(core.ShowKey(showNumber), nil), chose(core.ShowKey(showNumber), onlyFirst), pass}, true, false},
		{"a show that nobody kept", core.ShowKey(showNumber), []func(world){kept(core.ShowKey(showNumber), nil), chose(core.ShowKey(showNumber), threeOf), pass, func(w world) {
			must(w.s.RemoveReason(t.Context(), versionRow(t, w.s, w.show, AutoSlot).ID, owner))
		}, kept(core.ShowKey(showNumber), nil)}, false, false},
		{"an episode that its show alone keeps", own, []func(world){kept(core.ShowKey(showNumber), nil), pass, chose(core.ShowKey(showNumber), threeOf), pass}, false, false},
		{"a list lets go of it, and only its show is left", own, []func(world){kept(core.ShowKey(showNumber), nil), pass,
			func(w world) {
				w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,'9',0)`, versionRow(t, w.s, own, AutoSlot).ID, ReasonList)
				w.showWorld.hold(own)
			}, chose(own, threeOf), func(w world) {
				w.exec(`UPDATE keep_reasons SET reason=? WHERE source='9'`, ReasonLeft)
				_, _, err := w.s.removeReason(t.Context(), versionRow(t, w.s, own, AutoSlot).ID, Reason{ReasonLeft, "9"})
				check(t, err)
			}, pass}, false, false},
		{"left to its show again", own, []func(world){kept(core.ShowKey(showNumber), nil), pass, kept(own, nil), chose(own, notFirst), func(w world) {
			must(w.s.RemoveReason(t.Context(), versionRow(t, w.s, own, AutoSlot).ID, owner))
		}, pass}, false, false},
		{"one of a person's own", own, []func(world){kept(core.ShowKey(showNumber), nil), pass, kept(own, nil), chose(own, notFirst), chose(core.ShowKey(showNumber), threeOf), pass}, true, true},
	} {
		w := world{newListsWorld(t, ListChoice{}, core.MovieKey(50)), core.ShowKey(showNumber)}
		for _, do := range tc.do {
			do(w)
		}
		got, in := chosen(t, w.s, tc.key), versionsOf(t, w.s, tc.key)
		if got != tc.want || in == "" || strings.HasPrefix(in, "auto none") != tc.none {
			t.Errorf("%s: chosen %t, want %t, kept in %q", tc.name, got, tc.want, in)
		}
	}
}

// The calendar and a request say of a title how it stands in all its versions, also when
// the first is not one of them.
func TestVersionsForTheCalendarAndRequests(t *testing.T) {
	w := newReadyWorld(t)
	asks := newAsksWorldOn(t, w.s, w.db, w.clock)
	asks.ask(film, child)
	w.account("rd", "cred", "fp")
	_, h := w.readyFilm(501, "rd", "fp")
	svc := Service{Store: w.s, Configured: w.configured}
	// The title is as far as its worst version, and can be played with the first copy.
	is := func(name string, word CalendarWord, status ListStatus, profile string) {
		t.Helper()
		if got := must(svc.CalendarWords(t.Context(), keeper, []CalendarEntry{{Key: film}})); got[film] != word {
			t.Errorf("%s: %q on the calendar, want %q", name, got[film], word)
		}
		q := must(asks.svc.Requests(t.Context(), keeper, true, RequestsAt{}, 9, w.evidence()))
		if len(q) != 1 || q[0].Kept != status || q[0].Profile != profile {
			t.Errorf("%s: requests %+v, want %d with %s", name, q, status, profile)
		}
	}
	is("one", CalendarHere, StatusReady, "4K")
	keptIn(t, w.s, film, []Version{{AutoSlot, "4K"}, {"small", "SD"}})
	is("the second is searched for", CalendarHere, StatusLooking, "4K")
	fails(t, w.s, versionRow(t, w.s, film, "small"))
	is("the second has no copy", CalendarHere, StatusWaiting, "4K")
	w.bind(versionRow(t, w.s, film, "small"), h, true)
	is("both have one", CalendarHere, StatusReady, "4K")
	keptIn(t, w.s, film, []Version{{"small", "SD"}})
	is("only the second", CalendarHere, StatusReady, "SD")
	check(t, asks.answer(film, RequestAnswer{Yes: true}))
	if got := versionsOf(t, w.s, film); !strings.HasPrefix(got, "auto none") || asks.reasons(film) != "owner,request 11" {
		t.Errorf("after a yes: %s for %s", got, asks.reasons(film))
	}
}

// Whoever asked for a title hears of it once, when it can be played in one version, however
// long the others take.
func TestAskersHearOfTheFirstVersion(t *testing.T) {
	w, _ := newListWorld(t)
	asks := newAsksWorldOn(t, w.s, w.db, w.clock)
	asks.ask(film, child)
	_, h := w.readyFilm(501, "p", "a")
	keptIn(t, w.s, film, []Version{{AutoSlot, "4K"}, {"small", "SD"}})
	check(t, asks.answer(film, RequestAnswer{Yes: true}))
	told := 0
	hears := func(when string, want int) {
		t.Helper()
		check(t, w.s.TellAskers(t.Context(), func(_ context.Context, _ int64, q OwnRequest) error {
			told++
			return nil
		}))
		if own := must(w.s.OwnRequests(t.Context(), child, 9)); told != want || len(own) != 1 || !own[0].Here {
			t.Errorf("%s: told %d times, their own %+v", when, told, own)
		}
	}
	hears("the second is searched for", 1)
	w.bind(versionRow(t, w.s, film, "small"), h, true)
	hears("both have one", 1)
}

// Nobody keeps a further version by its slot: the reasons are the title's.
func TestVersionTakesNoReason(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx, film := t.Context(), core.MovieKey(1)
	k := must(s.Add(ctx, Keep{TitleKey: film, Profile: "HD", Versions: threeOf}, owner))
	uhd := versionRow(t, s, film, "uhd")
	if _, err := s.Add(ctx, Keep{TitleKey: film, Slot: "uhd", Profile: uhd.Profile}, Reason{ReasonRequest, "7"}); !errors.Is(err, ErrAlreadyKept) {
		t.Errorf("kept by its slot: %v", err)
	}
	if got := must(s.Reasons(ctx, k.ID)); !slices.Equal(got, []Reason{owner}) {
		t.Errorf("the title has %+v", got)
	}
	must(s.Add(ctx, Keep{TitleKey: film, Slot: "other", Profile: "HD"}, owner)) // a keep of its own
}

// firstOff is a film with a copy on an account whose first version a person switches off.
func firstOff(t *testing.T) (w *readyWorld, film Keep, h Hold) {
	w, _ = newListWorld(t)
	film, h = w.readyFilm(1, "p", "a")
	keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
	keptIn(t, w.s, film.TitleKey, notFirst)
	return w, film, h
}

// A first version that is switched off is no more missing, searched for or shown, and
// what was held stays on the account and in the vault.
func TestFirstVersionOff(t *testing.T) {
	w, film, h := firstOff(t)
	ctx := t.Context()
	if r := must(w.s.AllRoutes(ctx, h.ID)); len(r) != 1 || r[0].Status != RoutePresent {
		t.Fatalf("copies %+v", r)
	}
	var live int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM vault_releases WHERE key=? AND dead=0`, h.VaultKey).Scan(&live))
	if live != 1 {
		t.Error("it is gone from the vault")
	}
	entry := must(w.s.Page(ctx, 0, 10, w.evidence())).Keeps[0]
	if len(entry.Rows) != 1 || entry.Rows[0].Version != "uhd" || entry.ID != film.ID {
		t.Errorf("the page has %+v", entry.Rows)
	}
	if must(w.s.wanted(ctx, film.ID)) || must(w.s.standing(ctx, film.ID)).stands {
		t.Error("work for it goes on")
	}
	if v := must(w.s.Vacancies(ctx, []int64{film.ID})); len(v) != 0 {
		t.Errorf("a copy is bound to it: %+v", v)
	}
	// Nothing but a person's word on its versions switches it on again.
	must(w.s.Add(ctx, Keep{TitleKey: film.TitleKey, Profile: "4K"}, Reason{ReasonRequest, "9"}))
	if got := versionsOf(t, w.s, film.TitleKey); got != "auto none, uhd 4K" {
		t.Error("kept by others:", got)
	}
	if jobs := activeJobs(t, w.s, film); len(jobs) != 0 {
		t.Errorf("jobs %+v", jobs)
	}
	w.exact("switched off")
}

// Switched on again it has the copy that is still there, without a search or an add.
func TestFirstVersionOnAgain(t *testing.T) {
	w, film, h := firstOff(t)
	ctx := t.Context()
	keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
	b := must(w.s.Bindings(ctx, film.ID))[0]
	if b.HoldID != h.ID || b.FilePath != "movie" || b.BoundBy != BoundByMatch {
		t.Errorf("bound %+v", b)
	}
	if jobs := activeJobs(t, w.s, film); len(jobs) != 0 {
		t.Errorf("it is looked for: %+v", jobs)
	}
	var adds int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_dispatches`).Scan(&adds))
	if adds != 0 {
		t.Errorf("%d adds", adds)
	}
	entry := must(w.s.Page(ctx, 0, 10, w.evidence())).Keeps[0]
	if len(entry.Rows) != 2 || entry.Rows[0].Version != "" || entry.Rows[0].State.Kind != Ready {
		t.Errorf("the page has %+v", entry.Rows)
	}
	w.exact("switched on")
}

// Nobody looked meanwhile whether the copy is still there. A removal that is known of takes
// it before it is given back. For any other its account is read at once, and as for every
// copy a second reading has to agree that it is gone.
func TestFirstVersionOnAfterARemoval(t *testing.T) {
	both := []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}
	for name, tc := range map[string]struct {
		begun bool
		back  bool
	}{
		"none":  {back: true},
		"begun": {begun: true},
	} {
		t.Run(name, func(t *testing.T) {
			w, film, h := firstOff(t)
			ctx, asked := t.Context(), []string{}
			w.s.SetRepairs(RepairEnv{RemovalStarted: func(ctx context.Context, credential, item, hash string) (bool, error) {
				asked = append(asked, fmt.Sprint(credential, " ", item, " ", hash == h.ContentKey))
				must(w.db.ExecContext(ctx, `UPDATE keep_titles SET updated_at=updated_at`)) // no transaction is open
				return tc.begun, nil
			}})
			w.clock.db = w.clock.db.Add(time.Hour)
			keptIn(t, w.s, film.TitleKey, both)
			b, jobs := must(w.s.Bindings(ctx, film.ID))[0], activeJobs(t, w.s, film)
			if !slices.Equal(asked, []string{"cred item1 true"}) || (b.HoldID == h.ID) != tc.back || (len(jobs) == 0) != tc.back {
				t.Fatalf("asked for %v, bound %+v, jobs %+v", asked, b, jobs)
			}
			keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
			if len(asked) != 1 {
				t.Errorf("asked again for a version that stands: %v", asked)
			}
			if !tc.back {
				return
			}
			if at, provider, fp, _, err := w.s.NextAccountRead(ctx); err != nil || at.After(w.clock.db) || at.IsZero() || provider != "p" || fp != "a" {
				t.Fatalf("the next reading is of %s %s at %v, now %v: %v", provider, fp, at, w.clock.db, err)
			}
			w.clock.db = w.clock.db.Add(time.Second)
			check(t, w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), whole(nil)))
			w.clock.db = w.clock.db.Add(accountInterval)
			check(t, w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), whole(nil)))
			if entry := must(w.s.Page(ctx, 0, 10, w.evidence())).Keeps[0]; entry.Rows[0].Version != "" || entry.Rows[0].State.Kind == Ready {
				t.Errorf("after two readings the page has %+v", entry.Rows)
			}
		})
	}
}

// What cannot be read is no answer: nothing changes, and the caller hears of it. Here the copy
// is on one account that two logins are of. Each stands for its own route: one that is gone,
// or was changed in the settings, counts for nothing, whatever it says. An item that one of
// them removes is gone for both.
func TestFirstVersionOnAskedOfItsLogins(t *testing.T) {
	both := []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}
	of := []string{"gone", "changed", "no", "error", "begun"}
	want := map[string][]string{ // the first login by row, the other one as in of
		"gone":    {"search", "search", "back", "error", "search"},
		"changed": {"search", "search", "back", "error", "search"},
		"no":      {"back", "back", "back", "error", "search"},
		"error":   {"error", "error", "error", "error", "search"},
		"begun":   {"search", "search", "search", "search", "search"},
	}
	w, _ := newListWorld(t)
	ctx, bad := t.Context(), errors.New("no answer")
	var says [2]string
	w.s.SetRepairs(RepairEnv{RemovalStarted: func(_ context.Context, login, _, _ string) (bool, error) {
		is := says[0]
		if login == "cred-q" {
			is = says[1]
		}
		if is == "error" || is == "changed" {
			return true, bad
		}
		return is == "begun", nil
	}})
	n := 0
	for _, one := range of {
		for i, other := range of {
			says = [2]string{"no", "no"}
			w.account("p", "cred", "a")
			w.account("q", "cred-q", "a")
			n++
			film, h := w.readyFilm(n, "p", "a")
			check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "q", AccountFP: "a", ItemID: fmt.Sprint("item", n), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
			keptIn(t, w.s, film.TitleKey, both)
			keptIn(t, w.s, film.TitleKey, notFirst)
			says = [2]string{one, other}
			for at, provider := range []string{"p", "q"} {
				switch says[at] {
				case "gone":
					must(w.db.ExecContext(ctx, `DELETE FROM keep_identities WHERE provider_id=?`, provider))
				case "changed":
					w.creds[provider] = "new"
				}
			}
			err := Service{Store: w.s}.SetVersions(ctx, keeper, film.TitleKey, both, nil)
			got := "back"
			if errors.Is(err, bad) && versionsOf(t, w.s, film.TitleKey) == "auto none, uhd 4K" {
				got, err = "error", nil
			} else if b := must(w.s.Bindings(ctx, film.ID))[0]; b.HoldID != h.ID && len(activeJobs(t, w.s, film)) == 1 {
				got = "search"
			}
			if got != want[one][i] || err != nil {
				t.Errorf("one login %s, the other %s: %s, want %s: %v", one, other, got, want[one][i], err)
			}
		}
	}
}

// Only what was asked about is taken back. A copy that nobody asked about, for its version was
// switched off, or its login came, between the question and the transaction, is asked about
// once more, and is left as it is if that is not enough.
func TestFirstVersionOnAskedInBetween(t *testing.T) {
	both := []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}
	for name, tc := range map[string]struct {
		begun, always bool
		want          string
	}{
		"it stays":        {want: "bound"},
		"it goes":         {begun: true, want: "a job"},
		"again and again": {always: true, want: "off"},
	} {
		t.Run(name, func(t *testing.T) {
			w, film, h := firstOff(t)
			ctx, questions := t.Context(), 0
			// The first question is about another item: the copy got this one after it.
			item := func(id string) {
				must(w.db.ExecContext(ctx, `UPDATE keep_routes SET item_id=? WHERE hold_id=?`, id, h.ID))
			}
			item("before")
			w.s.SetRepairs(RepairEnv{RemovalStarted: func(_ context.Context, _, was, _ string) (bool, error) {
				if questions++; questions == 1 || tc.always {
					item(fmt.Sprint("after", questions))
				}
				return tc.begun && was == "after1", nil
			}})
			err := Service{Store: w.s}.SetVersions(ctx, keeper, film.TitleKey, both, nil)
			got := "off"
			if b, jobs := must(w.s.Bindings(ctx, film.ID))[0], activeJobs(t, w.s, film); b.HoldID == h.ID {
				got = "bound"
			} else if len(jobs) == 1 {
				got = "a job"
			}
			if got != tc.want || questions != 2 || errors.Is(err, ErrStale) != tc.always || !tc.always && err != nil {
				t.Errorf("%s after %d questions, want %s: %v", got, questions, tc.want, err)
			}
		})
	}
	// Nobody could be asked, and by the time of the transaction somebody can: his login came
	// with the question about another one. While nobody knows the accounts in use, a copy whose
	// login is gone for good is none, or its title could never be switched on again.
	for _, known := range []bool{true, false} {
		w, film, h := firstOff(t)
		ctx := t.Context()
		must(w.db.ExecContext(ctx, `DELETE FROM keep_identities WHERE provider_id='p'`))
		check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "q", AccountFP: "b", ItemID: "other", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{}, SeenAt: testEpoch}))
		var asked []string
		w.s.SetRepairs(RepairEnv{RemovalStarted: func(_ context.Context, login, _, _ string) (bool, error) {
			if asked = append(asked, login); known {
				w.account("p", "cred", "a")
			}
			return login == "cred", nil
		}})
		if !known {
			w.s.changes.accounts = nil
		}
		check(t, Service{Store: w.s}.SetVersions(ctx, keeper, film.TitleKey, both, nil))
		if b := must(w.s.Bindings(ctx, film.ID))[0]; b.HoldID != 0 || slices.Contains(asked, "cred") != known {
			t.Errorf("accounts known %t: asked %v, bound %+v", known, asked, b)
		}
	}
	// The pass of a show leaves it to its next one, which is due at once.
	w, film, _ := firstOff(t)
	w.s.SetRepairs(RepairEnv{RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil }})
	if err := w.s.tx(t.Context(), func(tx *sql.Tx) error {
		_, err := w.s.WithTx(tx).setVersions(t.Context(), []int64{film.ID}, both)
		return err
	}); !errors.Is(err, ErrStale) {
		t.Errorf("without a question: %v", err)
	}
}

// So with the episodes of a show, whose first versions stand again with its pass. A show
// that is kept in one version, or whose first one always stood, asks nothing.
func TestFirstVersionOfAShowOnAfterARemoval(t *testing.T) {
	sw := newShowWorld(t, Policy{All: true}, 2)
	ctx, key := t.Context(), sw.show.TitleKey
	must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: sw.db}))
	w := &readyWorld{t: t, db: sw.db, s: sw.s, clock: sw.clock, creds: map[string]string{}}
	w.account("p", "cred", "a")
	asked := []string{}
	w.s.SetRepairs(RepairEnv{RemovalStarted: func(_ context.Context, _, item, _ string) (bool, error) {
		asked = append(asked, item)
		return item == "item2", nil
	}})
	sw.pass(20)
	for n := 1; n <= 2; n++ {
		h := must(w.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("rel", n), Protocol: core.ProtocolTorrent, ContentKey: hashOf(n), VaultKey: w.descriptor(n, int64(n))}))
		check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("item", n), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
		w.bind(versionRow(t, w.s, sxe(1, n), AutoSlot), h, true)
	}
	keptIn(t, w.s, key, []Version{{AutoSlot, "4K"}})
	sw.pass(20)
	keptIn(t, w.s, key, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
	sw.pass(20)
	keptIn(t, w.s, key, notFirst)
	sw.pass(20)
	if len(asked) != 0 {
		t.Errorf("asked for %v while the first version stood", asked)
	}
	keptIn(t, w.s, key, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
	sw.pass(20)
	slices.Sort(asked)
	one, two := must(w.s.Bindings(ctx, versionRow(t, w.s, sxe(1, 1), AutoSlot).ID))[0], must(w.s.Bindings(ctx, versionRow(t, w.s, sxe(1, 2), AutoSlot).ID))[0]
	if !slices.Equal(asked, []string{"item1", "item2"}) || one.HoldID == 0 || two.HoldID != 0 {
		t.Errorf("asked for %v, bound %+v and %+v", asked, one, two)
	}
}

// Not with one that a person blocked meanwhile: that is looked for as if it was gone.
func TestFirstVersionOnWithARefusedCopy(t *testing.T) {
	w, film, h := firstOff(t)
	b := blocks{blockOf(0, h.ContentKey): w.clock.db}
	compared(t, w.s, b.env())
	keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
	if b := must(w.s.Bindings(t.Context(), film.ID))[0]; b.HoldID != 0 {
		t.Errorf("bound %+v", b)
	}
	if jobs := activeJobs(t, w.s, film); len(jobs) != 1 {
		t.Errorf("jobs %+v", jobs)
	}
}

// Nor with one that a strict pin on another release, or what Ether found of it, keeps from the
// title now. What a person picked is theirs to choose, as it is of every job.
func TestFirstVersionOnUnderAPin(t *testing.T) {
	for _, key := range []core.RatingKey{core.MovieKey(7), core.EpisodeKey(9, 1, 1)} {
		for _, tc := range []struct {
			name   string
			pin    string // the torrent that a strict pin has the title take
			picked bool
			back   bool
		}{
			{"no pin", "", false, true},
			{"a pin on it", hashOf(1), false, true},
			{"a pin on another", hashOf(2), false, false},
			{"picked, and a pin on another", hashOf(2), true, true},
		} {
			w, _ := newListWorld(t)
			ctx := t.Context()
			both := []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}
			k := must(w.s.Add(ctx, Keep{TitleKey: key, Profile: "4K"}, owner))
			h := must(w.s.PutHold(ctx, Hold{ReleaseID: "rel", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: w.descriptor(1, 1)}))
			check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "item", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
			w.bind(k, h, true)
			if tc.picked {
				must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET bound_by=?,chosen_hold=hold_id,chosen_at=? WHERE keep_id=?`, BoundByPick, ms(w.clock.db), k.ID))
			}
			keptIn(t, w.s, key, both)
			keptIn(t, w.s, key, notFirst)
			w.s.SetRepairs(RepairEnv{Bars: func(of core.RatingKey, r core.Release) bool {
				return of == key && tc.pin != "" && r.TorrentInfoHash() != tc.pin
			}})
			keptIn(t, w.s, key, both)
			b, jobs := must(w.s.Bindings(ctx, k.ID))[0], activeJobs(t, w.s, k)
			if (b.HoldID == h.ID) != tc.back || (len(jobs) == 0) != tc.back {
				t.Errorf("%s, %s: bound %+v, jobs %+v", key, tc.name, b, jobs)
			}
		}
	}
}

// An add that is under way goes on when the version is switched off, tied to nothing, and
// is the title's again when it is switched on: no second one leaves beside it.
func TestFirstVersionOnBesideAnOpenAdd(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx, film := t.Context(), core.MovieKey(1)
	j, d := openAdd(t, s, clock, 1)
	open := func(name string) {
		t.Helper()
		if got := must(s.TitleDispatches(ctx, j.KeepID, film)); len(got) != 1 || got[0].ID != d.ID {
			t.Errorf("%s: open adds %+v", name, got)
		}
	}
	keptIn(t, s, film, notFirst)
	open("off")
	if jobs := activeJobs(t, s, must(s.Get(ctx, j.KeepID))); len(jobs) != 0 || must(s.wanted(ctx, j.KeepID)) {
		t.Errorf("off, and still looked for: %+v", jobs)
	}
	keptIn(t, s, film, threeOf)
	open("on")
	jobs := activeJobs(t, s, must(s.Get(ctx, j.KeepID)))
	if len(jobs) != 1 || jobs[0].Kind != JobAdd {
		t.Fatalf("on: jobs %+v", jobs)
	}
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='running',owner_node='a',lease_until=? WHERE id=?`, ms(clock.db.Add(90*time.Second)), jobs[0].ID))
	if _, err := s.BeginDispatch(ctx, dispatchFor(must(s.Job(ctx, jobs[0].ID)), "acct-1", hashB)); !errors.Is(err, ErrTitleAddOpen) {
		t.Errorf("a second add: %v", err)
	}
}

// Another profile of a show asks again after the copies its episodes have lost, in each
// version that gets it, as another profile of a film does.
func TestProfileAsksAfterLosses(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	w.pass(20)
	keptIn(t, w.s, w.show.TitleKey, threeOf)
	w.pass(20)
	due := func() (n int) {
		check(t, w.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_losses WHERE due=0`).Scan(&n))
		return n
	}
	for _, version := range []string{AutoSlot, "uhd"} {
		k := versionRow(t, w.s, sxe(1, 1), version)
		h := must(w.s.PutHold(t.Context(), Hold{Protocol: "torrent", ContentKey: hashOf(int(k.ID))}))
		w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,due,why) VALUES(?,?,'a','gone',1,1,?,'no-release')`, k.ID, h.ID, ms(w.clock.db.Add(time.Hour)))
	}
	w.pass(20)
	if n := due(); n != 0 {
		t.Fatalf("%d are asked after without a reason", n)
	}
	keptIn(t, w.s, w.show.TitleKey, []Version{{AutoSlot, "SD"}, {"uhd", "4K"}, {"small", "SD"}})
	w.pass(20)
	if n := due(); n != 1 {
		t.Errorf("%d are asked after, want that of the version with another profile", n)
	}
}

// With the copy gone meanwhile it is looked for, as any title without one.
func TestFirstVersionOnWithoutCopy(t *testing.T) {
	for name, gone := range map[string]string{
		"gone from the account": `UPDATE keep_routes SET status='gone' WHERE hold_id=?`,
		"on another account":    `UPDATE keep_routes SET account_fp='elsewhere' WHERE hold_id=?`,
		"forgotten":             `DELETE FROM keep_routes WHERE hold_id=?`,
		// Without what plays it a copy that is there is none.
		"gone from the vault":  `DELETE FROM vault_releases WHERE key=(SELECT vault_key FROM keep_holds WHERE id=?)`,
		"dead in the vault":    `UPDATE vault_releases SET dead=1 WHERE key=(SELECT vault_key FROM keep_holds WHERE id=?)`,
		"another in the vault": `UPDATE vault_releases SET crc=crc+1 WHERE key=(SELECT vault_key FROM keep_holds WHERE id=?)`,
		"dead by its health":   fmt.Sprintf(`UPDATE vault_releases SET health=%d WHERE key=(SELECT vault_key FROM keep_holds WHERE id=?)`, vault.HealthDead),
	} {
		w, film, h := firstOff(t)
		ctx := t.Context()
		must(w.db.ExecContext(ctx, gone, h.ID))
		keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
		if b := must(w.s.Bindings(ctx, film.ID))[0]; b.HoldID != 0 || b.FilePath != "" || b.BoundBy != "" {
			t.Errorf("%s: bound %+v", name, b)
		}
		if jobs := activeJobs(t, w.s, film); len(jobs) != 1 || jobs[0].Kind != JobAdd {
			t.Errorf("%s: jobs %+v", name, jobs)
		}
		if got := versionsOf(t, w.s, film.TitleKey); got != "auto HD, uhd 4K" {
			t.Errorf("%s: %s", name, got)
		}
		w.exact(name)
	}
}

// So with an NZB: its record names each file with what proves it.
func TestFirstVersionOnWithAnNZB(t *testing.T) {
	for name, tc := range map[string]struct {
		gone string
		back bool
	}{
		"there":                 {``, true},
		"dead in the vault":     {`UPDATE vault_releases SET dead=1`, false},
		"gone from the vault":   {`DELETE FROM vault_releases`, false},
		"another in its place":  {`UPDATE vault_members SET file_sum=file_sum+1`, false},
		"its file not proven":   {`UPDATE vault_members SET file_sum=NULL`, false},
		"its file is not there": {`DELETE FROM vault_members`, false},
	} {
		p := newPosts(t)
		ctx := t.Context()
		_, films := p.keep("set", "a.mkv")
		film := films[0]
		both := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}
		keptIn(t, p.s, film.TitleKey, both)
		keptIn(t, p.s, film.TitleKey, notFirst)
		if tc.gone != "" {
			must(p.db.ExecContext(ctx, tc.gone))
		}
		keptIn(t, p.s, film.TitleKey, both)
		b, jobs := must(p.s.Bindings(ctx, film.ID))[0], activeJobs(t, p.s, film)
		if (b.HoldID != 0) != tc.back || (len(jobs) == 0) != tc.back {
			t.Errorf("%s: bound %+v, jobs %+v", name, b, jobs)
		}
	}
}

// The episodes of a page have their first versions again with what is asked once for all, and
// what a torrent needs done once for each: ten more of one torrent cost nothing. So does a
// page of which each episode has something else: a copy that a person picked after its
// torrent was blocked for it, one that is blocked, none to take back, and one whose title
// nobody wants any more.
func TestStatementsOfFirstVersionsOn(t *testing.T) {
	costs := func(episodes, torrents int, mixed bool) int {
		t.Helper()
		w, _ := newListWorld(t)
		ctx := t.Context()
		both := []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}
		var titles []int64
		for n := range episodes {
			of := n%torrents + 1
			k := must(w.s.Add(ctx, Keep{TitleKey: core.EpisodeKey(9, 1, n+1), Profile: "4K"}, owner))
			h := must(w.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("rel", of), Protocol: core.ProtocolTorrent, ContentKey: hashOf(of), VaultKey: w.descriptor(of, int64(of))}))
			check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("item", of), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
			w.bind(k, h, true)
			keptIn(t, w.s, k.TitleKey, both)
			keptIn(t, w.s, k.TitleKey, notFirst)
			titles = append(titles, k.ID)
		}
		var without []int64
		blocked := blocks{}
		for n, id := range titles {
			if !mixed {
				break
			}
			switch key := core.EpisodeKey(9, 1, n+1); n % 4 {
			case 0:
				must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET bound_by=?,chosen_hold=named_hold,chosen_at=? WHERE keep_id=?`, BoundByPick, ms(w.clock.db), id))
				blocked[blockOf(key, hashOf(1))] = w.clock.db.Add(-time.Hour)
			case 1:
				blocked[blockOf(key, hashOf(1))] = w.clock.db.Add(-time.Hour)
				without = append(without, id)
			case 2:
				must(w.db.ExecContext(ctx, forgetSQL+` WHERE keep_id=?`, id))
				without = append(without, id)
			case 3:
				must(w.db.ExecContext(ctx, `UPDATE keep_reasons SET reason=?,source='1' WHERE keep_id=?`, ReasonLeft, id))
			}
		}
		if mixed {
			w.s.SetRepairs(blocked.env())
		}
		counted, stats := store.WithQueryStats(ctx)
		check(t, w.s.tx(ctx, func(tx *sql.Tx) error {
			did, err := w.s.WithTx(tx).setVersions(counted, titles, both)
			if slices.Sort(did.missing); err == nil && !slices.Equal(did.missing, without) {
				err = fmt.Errorf("without a copy: %v, want %v", did.missing, without)
			}
			return err
		}))
		return int(stats.Queries())
	}
	few, more, others := costs(2, 1, false), costs(12, 1, false), costs(12, 11, false)
	t.Logf("2 of a torrent %d, 12 of a torrent %d, 12 of 11 torrents %d", few, more, others)
	if more != few || others > few+10*3 {
		t.Errorf("2 of a torrent take %d statements, 12 of it %d, 12 of 11 torrents %d", few, more, others)
	}
	if few, more := costs(4, 1, true), costs(16, 1, true); more != few {
		t.Errorf("one of each kind takes %d statements, four of each %d", few, more)
	}
}

// Many first versions that are switched on again end losses of others with their torrents:
// those are locked in one order before the first is written.
func TestFirstVersionsOnLockLossesInOrder(t *testing.T) {
	w := newReadyWorld(t)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	w.account("p", "cred", "a")
	var films []int64
	var of [2]Keep
	for n := range of {
		k, h := w.readyFilm(n+1, "p", "a")
		keptIn(t, w.s, k.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
		keptIn(t, w.s, k.TitleKey, notFirst)
		films = append(films, k.ID)
		of[n], _ = w.readyFilm(n+11, "p", "a")
		w.bind(of[n], h, true)
	}
	var losses []int64 // the first film's torrent has the later one
	for _, k := range []Keep{of[1], of[0]} {
		var id int64
		check(t, w.db.QueryRowContext(ctx, `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,due,why) SELECT keep_id,hold_id,'a','gone',1,1,0,'no-release' FROM keep_bindings WHERE keep_id=? RETURNING id`, k.ID).Scan(&id))
		losses = append(losses, id)
	}
	blocker, on := blockedWriter(t, w.db, `SELECT id FROM keep_losses WHERE id=? FOR UPDATE`, losses[0], func(ctx context.Context, tx *sql.Tx) error {
		_, err := w.s.WithTx(tx).setVersions(ctx, films, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
		return err
	})
	var id int64
	if err := blocker.QueryRowContext(ctx, `SELECT id FROM keep_losses WHERE id=? FOR UPDATE SKIP LOCKED`, losses[1]).Scan(&id); err != nil {
		t.Errorf("the later loss is held while the earlier one is waited for: %v", err)
	}
	check(t, blocker.Rollback())
	check(t, <-on)
	for _, id := range films {
		if b := must(w.s.Bindings(ctx, id))[0]; b.HoldID == 0 {
			t.Errorf("film %d has no copy", id)
		}
	}
}

// A title kept in another version only, as the first server of an import can say, has the
// first one once a person or a second server adds it.
func TestAnotherVersionFirst(t *testing.T) {
	w, _ := newListWorld(t)
	ctx, film := t.Context(), core.MovieKey(1)
	k := must(w.s.Add(ctx, Keep{TitleKey: film, Profile: "HD", Versions: notFirst}, owner))
	if got := versionsOf(t, w.s, film); got != "auto none, uhd 4K" || k.Slot != AutoSlot {
		t.Fatal(got, k.Slot)
	}
	if must(w.s.wanted(ctx, k.ID)) || len(activeJobs(t, w.s, k)) != 0 {
		t.Error("the first version is looked for")
	}
	l := w.query("", "", "", "", 1, 10)
	if l.Total != 1 || len(l.Keeps[0].Rows) != 1 || l.Keeps[0].Rows[0].Version != "uhd" {
		t.Errorf("the list has %+v", l)
	}
	uhd := versionRow(t, w.s, film, "uhd")
	keptIn(t, w.s, film, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	if got := versionsOf(t, w.s, film); got != "auto HD, uhd 4K" {
		t.Error(got)
	}
	if versionRow(t, w.s, film, AutoSlot).ID != k.ID || versionRow(t, w.s, film, "uhd").ID != uhd.ID {
		t.Error("a row has another id")
	}
	if jobs := activeJobs(t, w.s, k); len(jobs) != 1 {
		t.Errorf("jobs %+v", jobs)
	}
	w.exact("both")
}

// A title counts once, in however many versions it is kept, and is as far as the worst
// of them. A further version there never was a copy of is neither a problem nor a
// warning; one that lost its copy is.
func TestVersionTotals(t *testing.T) {
	totals := func(versions []Version) string {
		w, _ := newListWorld(t)
		ctx := t.Context()
		for n := 1; n <= 3; n++ {
			w.readyFilm(n, "p", "a")
		}
		bare := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(4), Profile: "4K"}, owner))
		must(w.s.AddJob(ctx, Job{KeepID: bare.ID, Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
		for n := 1; n <= 4; n++ {
			keptIn(t, w.s, core.MovieKey(int64(n)), versions)
		}
		for n, v := range versions[1:] {
			for film := 1; film <= 3; film++ {
				h := must(w.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("rel", n, film), Protocol: core.ProtocolTorrent, ContentKey: hashOf(100*(n+1) + film), VaultKey: w.descriptor(100*(n+1)+film, 5)}))
				check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint(n, film), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
				w.bind(versionRow(t, w.s, core.MovieKey(int64(film)), v.ID), h, true)
			}
		}
		w.exact("written")
		w.rebuild(w.mirror())
		w.exact("rebuilt")
		l := w.query("", "", "", "", 1, 10)
		page := must(w.s.Page(ctx, 0, 10, w.evidence()))
		_, warned, err := w.s.Attention(ctx)
		check(t, err)
		return fmt.Sprintf("%d titles, %v, %d warnings; %d of them, %v; %v warn", l.Total, l.Statuses, l.Warnings, len(page.Keeps), page.Counts, warned)
	}
	first := []Version{{AutoSlot, "4K"}}
	if one, three := totals(first), totals(append(first, threeOf[1:]...)); one != three {
		t.Errorf("in three versions %s\nin one %s", three, one)
	}

	w, _ := newListWorld(t)
	ctx := t.Context()
	film, _ := w.readyFilm(1, "p", "a")
	keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
	uhd := versionRow(t, w.s, film.TitleKey, "uhd")
	state := func(name, status string, warnings int, rows ...string) {
		t.Helper()
		l := w.query("", "", "", "", 1, 10)
		var got []string
		for _, r := range l.Keeps[0].Rows {
			got = append(got, strings.TrimSpace(r.Version+" "+r.State.String()+" "+r.Warning))
		}
		places := must(w.s.AttentionPage(ctx, 0, 0, 10, w.evidence()))
		if !slices.Equal(got, rows) || fmt.Sprint(l.Statuses) != "map["+status+":1]" || l.Warnings != warnings || len(places) != warnings {
			t.Errorf("%s: %q, %v, %d warnings, %d places; want %q, %s, %d", name, got, l.Statuses, l.Warnings, len(places), rows, status, warnings)
		}
		if len(places) == 1 && places[0].Keep != film.ID {
			t.Errorf("%s: the place is of %d", name, places[0].Keep)
		}
		w.exact(name)
	}
	state("nothing yet", "looking", 0, "ready", "uhd not-held/looking")
	fails(t, w.s, uhd)
	state("nothing found", "waiting", 0, "ready", "uhd needs-you/nothing-added")
	h := must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(50), VaultKey: w.descriptor(50, 5)}))
	check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "50", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	w.bind(uhd, h, true)
	state("both there", "ready", 0, "ready", "uhd ready")
	check(t, w.s.Unbind(ctx, must(w.s.Bindings(ctx, uhd.ID))[0]))
	must(w.s.AddJob(ctx, Job{KeepID: uhd.ID, Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
	state("one lost", "problem", 1, "ready", "uhd needs-you/nothing-added nothing-added")
}

// Whether a title goes or stays once nothing wants it is asked of all its versions: here
// only the second one has a copy.
func TestEndingsAskAllVersions(t *testing.T) {
	second := func(s *Store, key core.RatingKey) {
		uhd := versionRow(t, s, key, "uhd")
		h := must(s.PutHold(t.Context(), Hold{Protocol: "torrent", ContentKey: hashOf(int(key % 1e9))}))
		check(t, s.Bind(t.Context(), Binding{KeepID: uhd.ID, KeepRevision: uhd.Revision, TitleKey: key, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f"}))
	}
	two := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}

	t.Run("not on the show's list any more", func(t *testing.T) {
		w := newShowWorld(t, Policy{All: true}, 3)
		keptIn(t, w.s, w.show.TitleKey, two)
		w.pass(20)
		second(w.s, sxe(1, 2))
		w.list.Episodes = w.list.Episodes[:1]
		w.list.Seasons[0].Count = 1
		check(t, w.s.LookAt(t.Context(), w.show.TitleKey))
		w.pass(20)
		w.wants("gone from the list", "s1e1 s1e2")
		if got := versionsOf(t, w.s, sxe(1, 2)); got != "auto HD, uhd 4K" {
			t.Error("the one with a copy:", got)
		}
		if got := versionsOf(t, w.s, sxe(1, 3)); got != "" {
			t.Error("the one without:", got)
		}
	})
	t.Run("a copy that came meanwhile", func(t *testing.T) {
		w := newShowWorld(t, Policy{All: true}, 3)
		keptIn(t, w.s, w.show.TitleKey, two)
		w.pass(20)
		second(w.s, sxe(1, 2))
		sh := must(w.s.readShow(t.Context(), w.show.ID))
		ids := []int64{w.find(sxe(1, 2)).ID, w.find(sxe(1, 3)).ID}
		check(t, w.s.tx(t.Context(), func(tx *sql.Tx) error { return w.s.WithTx(tx).letGo(t.Context(), sh, ids, true) }))
		w.wants("let go", "s1e1 s1e2")
		if got := versionsOf(t, w.s, sxe(1, 3)); got != "" {
			t.Error("the one without:", got)
		}
	})
	t.Run("a list", func(t *testing.T) {
		films := []core.RatingKey{core.MovieKey(1), core.MovieKey(2)}
		w := newListsWorld(t, ListChoice{}, films...)
		w.feed()
		for _, film := range films {
			keptIn(t, w.s, film, two)
		}
		second(w.s, films[1])
		w.read()
		w.is("off the list", map[core.RatingKey]ListState{films[1]: ListLeft})
		if got := versionsOf(t, w.s, films[1]); got != "auto HD, uhd 4K" {
			t.Error("the one with a copy:", got)
		}
		if got := versionsOf(t, w.s, films[0]); got != "" {
			t.Error("the one without:", got)
		}
		uhd := versionRow(t, w.s, films[1], "uhd")
		if must(w.s.wanted(t.Context(), uhd.ID)) || !must(w.s.standing(t.Context(), uhd.ID)).rests {
			t.Error("a version of a title that rests is worked for")
		}
	})
}

// The further rows of many titles come in one order, whichever part of them is read first.
func TestAllRowsInOrder(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	var titles []int64
	for n := range 300 {
		titles = append(titles, int64(1000+n))
		must(db.ExecContext(ctx, `INSERT INTO keep_titles(id,title_key,created_at,updated_at) VALUES(?,?,0,0)`, 1000+n, 1000+n))
		must(db.ExecContext(ctx, `INSERT INTO keep_titles(id,title_key,slot,version_of,created_at,updated_at) VALUES(?,?,'uhd',?,0,0)`, 900-n, 1000+n, 1000+n))
	}
	all := must(s.allRows(ctx, titles))
	if len(all) != 600 || !slices.Equal(all[:300], titles) || !slices.IsSorted(all[300:]) {
		t.Errorf("%d rows: %v", len(all), all)
	}
}

// The end of a title ends all its versions, their jobs and losses. What they held stays
// on the account, and no copy there is removed while one version holds it.
func TestVersionsEndTogether(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	film := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD", Versions: threeOf}, owner))
	uhd := versionRow(t, w.s, film.TitleKey, "uhd")
	h := must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: w.descriptor(1, 5)}))
	check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	w.bind(uhd, h, true)
	ref := ItemRef{ProviderID: "p", CredentialFP: "cred", InfoHash: hashOf(1), ItemID: "1"}
	if !must(w.s.ItemProtected(ctx, ref)) {
		t.Error("the copy of a further version is not protected")
	}
	for _, version := range []string{AutoSlot, "small"} {
		must(w.s.AddJob(ctx, Job{KeepID: versionRow(t, w.s, film.TitleKey, version).ID, Kind: JobAdd}))
	}
	must(w.s.RemoveReason(ctx, film.ID, owner))
	var left int
	check(t, w.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM keep_titles)+(SELECT COUNT(*) FROM keep_bindings)+(SELECT COUNT(*) FROM keep_jobs WHERE status IN `+activeStatus+`)+(SELECT COUNT(*) FROM keep_list)`).Scan(&left))
	if left != 0 {
		t.Errorf("%d rows are left", left)
	}
	if r := must(w.s.AllRoutes(ctx, h.ID)); len(r) != 1 || r[0].Status != RoutePresent {
		t.Errorf("the copy: %+v", r)
	}
	if got := said(historyOf(t, w.s, film.TitleKey)); !slices.Equal(got, []string{"kept owner", "stopped"}) {
		t.Errorf("told %q", got)
	}
	w.exact("ended")
}

// The history names the version. That a copy came or is lost is told of each version by
// itself, and a search of one is not counted on another's.
func TestVersionHistory(t *testing.T) {
	w := newCopyWorld(t)
	ctx, film := t.Context(), core.MovieKey(1)
	must(w.s.Add(ctx, Keep{TitleKey: film, Profile: "HD", Versions: threeOf}, owner))
	for n, version := range []string{AutoSlot, "uhd"} {
		k := versionRow(t, w.s, film, version)
		check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, TitleKey: film, HoldID: w.hold(n + 1), KeepRevision: k.Revision, Revision: 1, BoundBy: BoundByMatch, FilePath: "f", FileSize: 1}))
		w.put(n+1, "p", RoutePresent, "f")
	}
	told := func() (out []string) {
		for _, e := range historyOf(t, w.s, film) {
			out = append(out, strings.TrimSpace(e.Version+" "+said([]HistoryEvent{e})[0]))
		}
		slices.Reverse(out)
		return out
	}
	before := len(told())
	w.lose("p", 2)
	w.put(2, "p", RoutePresent, "f")
	w.read("p", 1)
	w.lose("p", 1)
	if got, want := told()[before:], []string{"uhd lost", "uhd found-again", "lost"}; !slices.Equal(got, want) {
		t.Errorf("told %q, want %q", got, want)
	}
	before = len(told())
	for _, version := range []string{AutoSlot, "uhd", AutoSlot, "uhd", "uhd"} {
		k := versionRow(t, w.s, film, version)
		check(t, w.s.tx(ctx, func(tx *sql.Tx) error {
			st, e := w.s.WithTx(tx), HistoryEvent{Title: film, Keep: k.ID, Event: EventSearched, Result: "no-release"}
			if again, err := st.repeatSearch(ctx, w.clock.db, e); err != nil || again {
				return err
			}
			return st.record(ctx, w.clock.db, e)
		}))
	}
	if got, want := told()[before:], []string{"searched no-release", "uhd searched no-release"}; !slices.Equal(got, want) {
		t.Errorf("told %q, want %q", got, want)
	}
	before = len(told())
	keptIn(t, w.s, film, notFirst)
	if got, want := told()[before:], []string{"version-off", "small version-off"}; !slices.Equal(got, want) {
		t.Errorf("told %q, want %q", got, want)
	}
}

// One notification tells of a title, with the version it is about.
func TestVersionAlerts(t *testing.T) {
	o := newOwner(t)
	film := o.film(1)
	keptIn(t, o.s, film.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	uhd := versionRow(t, o.s, film.TitleKey, "uhd")
	due := func(name string, d time.Duration, want ...string) {
		t.Helper()
		o.clock.db = o.clock.db.Add(d)
		var got []string
		for _, a := range o.due() {
			check(t, o.s.TellAlert(t.Context(), a, func(context.Context, *sql.Tx) error { return nil }))
			for _, title := range a.First {
				got = append(got, fmt.Sprintf("%d of %q", a.Count, title.Version))
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: told %q, want %q", name, got, want)
		}
	}
	o.ends(JobExhausted, uhd)
	due("a version there never was a copy of", 0)
	due("and later", 2*alertEvery)
	o.ends(JobNone, uhd)
	o.exec(`UPDATE keep_bindings SET ever_held=1 WHERE keep_id=?`, uhd.ID)
	o.ends(JobExhausted, uhd)
	due("one that had a copy", 0)
	due("and later", 2*alertEvery, `1 of "uhd"`)
	o.ends(JobExhausted, film)
	due("the first one too, which is the same title", 2*alertEvery)
	o.ends(JobNone, uhd, film)
	due("over", alertQuiet)
	due("for long", alertQuiet)
	o.ends(JobExhausted, film, uhd)
	due("both", 0)
	due("and later", 2*alertEvery, `1 of ""`)

	// The first version waits for an account that refuses the second.
	o = newOwner(t)
	film = o.film(1)
	keptIn(t, o.s, film.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	j := activeJobs(t, o.s, versionRow(t, o.s, film.TitleKey, "uhd"))[0]
	j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", o.clock.db.Add(90*time.Second)
	j = must(o.s.UpdateJob(t.Context(), j))
	must(o.s.BeginDispatch(t.Context(), dispatchFor(j, "acct", hashA)))
	j = must(o.s.Job(t.Context(), j.ID))
	j.SetSelectionStop(StopPermission)
	must(o.s.UpdateJob(t.Context(), j))
	o.waits("acct", film)
	o.due()
	o.clock.db = o.clock.db.Add(2 * alertEvery)
	if got := o.due(); len(got) != 1 || got[0].Kind != AlertAccount || got[0].Count != 1 || got[0].Refused != 1 {
		t.Errorf("one title, and it is refused: %+v", got)
	}
}

// The rows of a title take another number together, or none does.
func TestVersionsAreRenumberedTogether(t *testing.T) {
	const now = int64(1_900_000_000_000)
	row := func(title, keep int64, slot string, at, to int) step {
		return step{keptRow: keptRow{keep: keep, title: title, slot: slot, key: ep(at), hold: 1, seen: 1 - now}, to: ep(to), at: 1 - now, marks: true}
	}
	runs := func(m step) step { m.running = true; return m }
	for name, tc := range map[string]struct {
		steps []step
		want  string
	}{
		"both go":                      {[]step{row(1, 1, "auto", 1, 2), row(1, 2, "uhd", 1, 2)}, "2 2"},
		"a ring":                       {[]step{row(1, 1, "auto", 1, 2), row(1, 2, "uhd", 1, 2), row(3, 3, "auto", 2, 1), row(3, 4, "uhd", 2, 1)}, "2 2 1 1"},
		"one has a job that runs":      {[]step{row(1, 1, "auto", 1, 2), runs(row(1, 2, "uhd", 1, 2))}, "1 1"},
		"they are for two episodes":    {[]step{row(1, 1, "auto", 1, 2), row(1, 2, "uhd", 1, 3)}, "1 1"},
		"one's place is taken":         {[]step{row(1, 1, "auto", 1, 2), row(1, 2, "uhd", 1, 2), row(3, 3, "uhd", 2, 2)}, "1 1 2"},
		"what follows one that stays":  {[]step{row(5, 5, "auto", 4, 1), row(1, 1, "auto", 1, 2), runs(row(1, 2, "uhd", 1, 2))}, "4 1 1"},
		"one of other versions beside": {[]step{row(1, 1, "auto", 1, 2), row(1, 2, "uhd", 1, 2), row(3, 3, "auto", 2, 3)}, "2 2 3"},
		"a ring one of whom cannot go": {[]step{row(1, 1, "auto", 1, 2), row(1, 2, "uhd", 1, 2), row(3, 3, "auto", 2, 1), row(4, 4, "uhd", 2, 2)}, "1 1 2 2"},
		"two want one seat":            {[]step{row(1, 1, "auto", 1, 3), row(1, 2, "uhd", 1, 3), row(3, 3, "uhd", 2, 3), row(3, 5, "auto", 2, 3)}, "3 3 2 2"},
	} {
		arrange(tc.steps, now)
		var got []string
		for _, m := range tc.steps {
			got = append(got, fmt.Sprint(m.to-ep(0)))
		}
		if text := strings.Join(got, " "); text != tc.want {
			t.Errorf("%s: %q, want %q", name, text, tc.want)
		}
	}

	// Whatever they want, a title is in one place, no seat has two, and nobody is held up
	// without a reason: by a job, or marked with who is in the way.
	random := rand.New(rand.NewPCG(1, 2))
	for range 20_000 {
		var steps []step
		at := random.Perm(5)
		for title := range 1 + random.IntN(5) {
			to := random.IntN(6)
			for i, slot := range []string{AutoSlot, "uhd", "small"} {
				if i == 0 || random.IntN(2) == 0 {
					m := row(int64(title), int64(10*title+i), slot, at[title], to)
					m.running = random.IntN(12) == 0
					steps = append(steps, m)
				}
			}
		}
		arrange(steps, now)
		place, seats := map[int64]core.RatingKey{}, map[seat]bool{}
		for _, m := range steps {
			if to, met := place[m.title]; met && to != m.to || seats[seat{m.to, m.slot}] {
				t.Fatalf("a title is in two places, or two are in one: %+v", steps)
			}
			place[m.title], seats[seat{m.to, m.slot}] = m.to, true
		}
	}

	w := newTellWorld(t)
	two := []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}
	for n := 1; n <= 2; n++ {
		w.ready(ep(n), n, tale(int64(100+n), 2, n))
		keptIn(t, w.s, ep(n), two)
	}
	rows := func() (out []int64) {
		for n := 1; n <= 2; n++ {
			for _, version := range []string{AutoSlot, "uhd"} {
				out = append(out, versionRow(t, w.s, ep(n), version).ID)
			}
		}
		return out
	}
	before := rows()
	w.season(1, 2, 102, 101) // they change places
	w.twice()
	if got, want := rows(), []int64{before[2], before[3], before[0], before[1]}; !slices.Equal(got, want) {
		t.Errorf("rows %v, want %v", got, want)
	}
	for n := 1; n <= 2; n++ {
		if got := versionsOf(t, w.s, ep(n)); got != "auto 4K, uhd 4K" {
			t.Errorf("episode %d: %s", n, got)
		}
		if got := w.renumberings(ep(n)); len(got) != 1 {
			t.Errorf("episode %d: told %q", n, got)
		}
	}
	w.exact("renumbered")
}

// The rows of a title are for one episode. One that does not know which learns it of the
// others, not of a key that is another's by now, and an owner's search anew is for all.
// A version that has a copy of the one before stays marked, and the title where it is.
func TestVersionsAreForOneEpisode(t *testing.T) {
	ctx, two := t.Context(), []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}
	about := func(w *tellWorld, key core.RatingKey) string {
		out := ""
		for _, version := range []string{AutoSlot, "uhd"} {
			is, marked, err := w.s.About(ctx, versionRow(t, w.s, key, version).ID, key)
			check(t, err)
			out += fmt.Sprintf("%s %t ", is.id(), marked)
		}
		return out
	}

	w := newTellWorld(t)
	w.ready(ep(1), 1, Story{}) // as from before keep/30
	keptIn(t, w.s, ep(1), two)
	first := versionRow(t, w.s, ep(1), AutoSlot).ID
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:10' WHERE keep_id=?`, first)) // its copy says so
	w.season(1, 2, 99, 10)
	w.check()
	if got := versionRow(t, w.s, ep(2), AutoSlot).ID; got != first {
		t.Errorf("at the new number is %d, want %d", got, first)
	}
	if got := about(w, ep(2)); got != "tmdb:10 false tmdb:10 false " {
		t.Errorf("one that knew nothing: %s", got)
	}

	w = newTellWorld(t)
	w.ready(ep(1), 1, Story{})
	keptIn(t, w.s, ep(1), two)
	first = versionRow(t, w.s, ep(1), AutoSlot).ID
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:10' WHERE keep_id=?`, first))
	w.season(1, 2, 0, 10) // nothing is at the old number any more
	delete(w.shows[core.ShowKey(1)], ep(1))
	w.check()
	if got := about(w, ep(2)); got != "tmdb:10 false tmdb:10 false " {
		t.Errorf("one that knew nothing, and nothing is there: %s", got)
	}

	for _, held := range []bool{false, true} { // the second version has a copy
		w := newTellWorld(t)
		service, _ := w.service()
		w.season(1, 2, 10)
		must(service.Keep(ctx, keeper, ep(1)))
		keptIn(t, w.s, ep(1), two)
		uhd := versionRow(t, w.s, ep(1), "uhd")
		if held {
			h := must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(4)}))
			check(t, w.s.Bind(ctx, Binding{KeepID: uhd.ID, KeepRevision: uhd.Revision, TitleKey: ep(1), Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f", Story: tale(10, 2, 1)}))
		}
		w.season(1, 2, 99)
		w.twice()
		if got := about(w, ep(1)); got != "tmdb:10 true tmdb:10 true " {
			t.Fatalf("gone: %s", got)
		}
		must(service.Act(ctx, keeper, ep(1), ActionSearch))
		want := "tmdb:99 false tmdb:99 false "
		if held {
			want = "tmdb:99 false tmdb:10 true "
		}
		if got := about(w, ep(1)); got != want {
			t.Errorf("searched anew, a copy %t: %s", held, got)
		}
		w.season(1, 2, 99, 10) // the one before is elsewhere now
		w.twice()
		if got := about(w, ep(1)); got != want {
			t.Errorf("and it is elsewhere, a copy %t: %s", held, got)
		}
		w.exact("for one episode")
	}
}

// An episode of a show counts once, and is there once each of its versions is.
func TestSeasonProgressOfVersions(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3)
	keptIn(t, w.s, w.show.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	w.pass(20)
	at := func(n int, version string) {
		k := versionRow(t, w.s, sxe(1, n), version)
		h := must(w.s.PutHold(t.Context(), Hold{Protocol: "torrent", ContentKey: hashOf(int(k.ID))}))
		check(t, w.s.PutRoute(t.Context(), Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint(k.ID), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
		check(t, w.s.Bind(t.Context(), Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f"}))
	}
	is := func(name string, held int, here bool) {
		t.Helper()
		if p := must(w.s.showProgress(t.Context(), w.show.ID, map[string]string{"p": "a"})); p.here != here {
			t.Errorf("%s: a copy of an episode is here %t, want %t", name, p.here, here)
		}
		if p := must(w.s.seasonProgress(t.Context(), w.show.TitleKey, map[string]string{"p": "a"}))[1]; p.Wanted != 3 || p.Held != held {
			t.Errorf("%s: %d of %d, want %d of 3", name, p.Held, p.Wanted, held)
		}
	}
	each := func(want map[string]SeasonProgress) {
		t.Helper()
		if got := must(w.s.showProgress(t.Context(), w.show.ID, map[string]string{"p": "a"})).versions; !maps.Equal(got, want) {
			t.Errorf("by version %+v, want %+v", got, want)
		}
	}
	is("nothing", 0, false)
	at(1, AutoSlot)
	is("one of two versions", 0, true)
	at(1, "uhd")
	is("both", 1, true)
	at(2, "uhd")
	each(map[string]SeasonProgress{AutoSlot: {Held: 1, Wanted: 3}, "uhd": {Held: 2, Wanted: 3}})
	keptIn(t, w.s, w.show.TitleKey, notFirst)
	w.pass(20)
	is("only the second", 2, true)
	each(map[string]SeasonProgress{"uhd": {Held: 2, Wanted: 3}})
	keptIn(t, w.s, w.show.TitleKey, onlyFirst)
	w.pass(20)
	each(nil)
}

// What gained the rows of a title finds them by its keys, also with statistics from a
// time when little was kept, and a warning from the index of those.
func TestVersionPlans(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx, d := t.Context(), store.DialectOf(db)
	k := deepHistory(t, s)
	keptIn(t, s, k.TitleKey, threeOf)
	for n := 1; n <= 40; n++ {
		keptShow(t, s, int64(n))
	}
	must(db.ExecContext(ctx, `ANALYZE keep_titles`))
	const keys = "keep_titles_title_key_scope_slot_key|sqlite_autoindex_keep_titles_1"
	checkPlans(t, s, []planRow{
		{"rows of a title", keys, rowsSQL(`?`), []any{k.ID}},
		{"a copy of any version", keys, `SELECT ` + titleHeldSQL(`?`), []any{k.ID}},
		{"rows of a show", "keep_reasons_show&" + keys, showRowsSQL, []any{"7"}},
		{"further rows", "keep_titles_version", `SELECT id FROM keep_titles WHERE version_of IN (?,?) ORDER BY id`, []any{k.ID, k.ID + 1}},
		{"further versions that warn", "keep_bindings_attention", attentionVersions(d, 10), []any{0}},
	})
	if d != store.SQLite {
		return
	}
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	for n := 1; n <= 10; n++ { // with one known SQLite reads them all, whatever is asked
		w.readyFilm(n, "p", "a")
	}
	keptShow(t, w.s, 1)
	must(w.db.ExecContext(ctx, `ANALYZE`))
	seen := &statements{querier: w.db, sent: map[string][]any{}}
	of := *w.s
	of.db = seen
	must(of.formerAllowed(ctx, nil, []int64{1, 2}))
	if len(seen.sent) == 0 {
		t.Error("nothing is asked of the copies that first rows had")
	}
	plans := map[string]string{"rows of a title": rowsSQL(`?`), "rows of a show": showRowsSQL, "described copies": formerDescribedSQL(2), "items of copies": formerItemsSQL(2), "copies of a show": wishedSQL}
	for q := range seen.sent {
		plans["refused copies"] = q
	}
	for name, q := range plans {
		if plan := explain(t, w.db, q, slices.Repeat([]any{1}, strings.Count(q, "?"))); strings.Count(plan, "SCAN") != strings.Count(plan, "SCAN CONSTANT ROW")+strings.Count(plan, "SCAN va")+strings.Count(plan, "SCAN i ") { // i: the accounts
			t.Errorf("%s, with old statistics:\n%s", name, plan)
		}
	}
}

// A dump has a title's first row before the others, also when that was written to after
// them and the import reads far more than it inserts at a time.
func TestVersionsInADump(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	for n := 1; n <= 300; n++ {
		must(s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(n)), Profile: "HD", Versions: threeOf}, owner))
	}
	must(db.ExecContext(ctx, `UPDATE keep_titles SET updated_at=updated_at+1 WHERE version_of IS NULL`))
	var dump bytes.Buffer
	check(t, store.ExportLogical(ctx, db, &dump))
	back := store.OpenTest(t)
	check(t, store.ImportLogical(ctx, back, &dump))
	was, is := snapshot(t, db), snapshot(t, back)
	if was != is || strings.Count(is, "keep_titles ") != 900 {
		t.Errorf("%d rows are back, or others", strings.Count(is, "keep_titles "))
	}
}

// statements are those that a store sends which ask for the rows of a title.
type statements struct {
	querier
	sent map[string][]any
}

func (r *statements) note(query string, args []any) {
	if strings.Contains(query, "keep_titles vt") || strings.Contains(query, "keep_titles vu") || strings.Contains(query, "keep_titles k CROSS") || strings.Contains(query, "b.named_hold") {
		r.sent[query] = args
	}
}

func (r *statements) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.note(query, args)
	return r.querier.QueryContext(ctx, query, args...)
}

func (r *statements) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	r.note(query, args)
	return r.querier.ExecContext(ctx, query, args...)
}

func (r *statements) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r.note(query, args)
	return r.querier.QueryRowContext(ctx, query, args...)
}

// What asks for a title's rows goes to them by its key, for the few titles that it is
// about: here the statements as they are sent, with thousands of kept copies beside them,
// and on SQLite also with statistics of a time when next to nothing was kept.
func TestVersionStatements(t *testing.T) {
	for _, old := range []bool{false, true} {
		s, db, _ := newTestStore(t)
		must(vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: db}))
		if old && store.DialectOf(db) == store.Postgres {
			return // it keeps its statistics itself
		}
		checkVersionStatements(t, s, db, old)
	}
}

func checkVersionStatements(t *testing.T, s *Store, db *sql.DB, old bool) {
	ctx, pg := t.Context(), store.DialectOf(db) == store.Postgres
	show := keptShow(t, s, 1)
	w := fmt.Sprint(show.ID)
	byShow(t, s, show, 1)
	fill := func(from, to int) {
		series := fmt.Sprintf("WITH RECURSIVE n(i) AS (VALUES(%d) UNION ALL SELECT i+1 FROM n WHERE i<%d) ", from, to)
		for _, q := range []string{
			`INSERT INTO keep_titles(id,title_key,created_at,updated_at) SELECT i,i,0,0 FROM n`,
			`INSERT INTO keep_bindings(keep_id,title_key,ever_held) SELECT i,i,1 FROM n`,
			`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT i,CASE WHEN i<1200 THEN 'monitor' ELSE 'owner' END,CASE WHEN i<1200 THEN '` + w + `' ELSE '' END,0 FROM n`,
			`INSERT INTO keep_members(show_id,title_key,season,episode,out) SELECT ` + w + `,i,1,i,1 FROM n WHERE i<1200`,
		} {
			must(db.ExecContext(ctx, series+q))
		}
	}
	// With no more than one copy known SQLite reads them all, whatever is asked.
	analyzed := 1009
	if !old {
		analyzed = 21000
	}
	fill(1000, analyzed)
	must(db.ExecContext(ctx, `ANALYZE`))
	if old {
		fill(analyzed+1, 21000)
	}
	some := make([]int64, 64)
	for i := range some {
		some[i] = int64(1010 + i)
	}
	film := must(s.Get(ctx, 5000))
	sh := must(s.readShow(ctx, show.ID))
	for name, do := range map[string]func(st *Store) error{
		"what a show lets go": func(st *Store) error { _, err := st.titlesHeld(ctx, some); return err },
		"what a show holds":   func(st *Store) error { _, err := st.holdsOn(ctx, show); return err },
		"what a film has":     func(st *Store) error { _, err := st.holdsOn(ctx, film); return err },
		"kept among": func(st *Store) error {
			_, err := st.keptAmong(ctx, []core.RatingKey{film.TitleKey, 6000, 6001})
			return err
		},
		"unwanted":           func(st *Store) error { _, _, err := st.unwantedNow(ctx, some); return err },
		"startable":          func(st *Store) error { _, err := st.startable(ctx, some); return err },
		"why it is kept":     func(st *Store) error { _, err := st.Reasons(ctx, film.ID); return err },
		"its versions":       func(st *Store) error { _, err := st.versions(ctx, film.ID); return err },
		"versions of a show": func(st *Store) error { of := sh; return st.readVersions(ctx, &of, nil) },
		"what a show keeps":  func(st *Store) error { _, err := st.showKeeps(ctx, showKeepsSQL, w); return err },
		"ranks of a show":    func(st *Store) error { _, err := st.rerank(ctx, `keep_id IN (`+showRowsSQL+`)`, w); return err },
		"ranks of a title":   func(st *Store) error { _, err := st.rerankKeep(ctx, film.ID, ScopeTitle); return err },
		"jobs of a show": func(st *Store) error {
			_, err := st.endJobs(ctx, `keep_id IN (`+showRowsSQL+`) AND `+restsSQL("keep_jobs.keep_id"), w)
			return err
		},
		"losses of a show": func(st *Store) error { return st.askShowLosses(ctx, show.ID) },
		"needs of a show": func(st *Store) error {
			return st.refreshNeeds(ctx, ` WHERE b.job_need<>'' AND b.keep_id IN (`+showRowsSQL+`)`, w)
		},
		"what warns":       func(st *Store) error { _, err := st.AttentionPage(ctx, 0, 0, 20, Evidence{}); return err },
		"titles of a show": func(st *Store) error { _, err := st.rowsOf(ctx, show.TitleKey, Layout{}); return err },
		"progress": func(st *Store) error {
			_, err := st.seasonProgress(ctx, show.TitleKey, map[string]string{"p": "a"})
			return err
		},
		"a title":            func(st *Store) error { _, err := st.Get(ctx, film.ID); return err },
		"a title by its key": func(st *Store) error { _, err := st.Find(ctx, film.TitleKey, ScopeTitle, AutoSlot); return err },
		"what first rows had": func(st *Store) error {
			for q, args := range map[string][]any{formerItemsSQL(len(some)): anys(some), formerDescribedSQL(len(some)): append(anys(some), vault.HealthDead)} {
				if err := st.each(ctx, q, func(*sql.Rows) error { return nil }, args...); err != nil {
					return err
				}
			}
			_, err := st.formerAllowed(ctx, nil, some)
			return err
		},
		"copies of what was asked for": func(st *Store) error {
			return st.each(ctx, wishedSQL, func(*sql.Rows) error { return nil }, show.TitleKey)
		},
		"those that stand": func(st *Store) error { _, err := st.pressedRows(ctx, film.TitleKey, ""); return err },
		"who else searches": func(st *Store) error {
			_, err := st.Searching(ctx, Job{TitleKey: film.TitleKey, KeepID: film.ID})
			return err
		},
		"seasons of titles": func(st *Store) error { _, err := st.seasonsOf(ctx, some); return err },
		"packs of a show":   func(st *Store) error { _, _, err := st.heldPacks(ctx, seasonKey{show.TitleKey, 1}, sh); return err },
		"shows of a pack": func(st *Store) error {
			return st.each(ctx, packShowsSQL+` (?,?)`, func(*sql.Rows) error { return nil }, 1, 2)
		},
		"a season never asked for": func(st *Store) error {
			return st.each(ctx, `SELECT show_key FROM keep_seasons WHERE show_key=? AND `+neverAskedSQL, func(*sql.Rows) error { return nil }, int64(show.TitleKey), 1)
		},
		"whose torrent": func(st *Store) error { err := st.seenAgain(ctx, show.ID, 1, nil); return err },
	} {
		seen := &statements{querier: s.db, sent: map[string][]any{}}
		st := *s
		st.db = seen
		if err := do(&st); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(seen.sent) == 0 {
			t.Errorf("%s asks for no rows of a title", name)
		}
		for q, args := range seen.sent {
			plans := []string{explain(t, db, q, args)}
			if pg {
				plans = append(plans, genericPlan(t, db, q))
			}
			for _, plan := range plans {
				bad := readsAll.FindString(plan)
				if pg {
					// It may well read all titles once for the 200 of a show, but not
					// for each: that comes to millions.
					if cost := planCost.FindStringSubmatch(plan); cost == nil || must(strconv.ParseFloat(cost[1], 64)) > 10_000 {
						bad = "too much"
					} else {
						bad = ""
					}
				}
				if t.Logf("%s: %.60s", name, plan); bad != "" {
					t.Errorf("%s, old statistics %t: %s\n%s\n%s", name, old, bad, q, plan)
				}
			}
		}
	}
}

// planCost is PostgreSQL's estimate for a whole plan. readsAll finds in one of SQLite that
// all titles are read for each of those it is about, or all copies there are.
var (
	planCost = regexp.MustCompile(`cost=[0-9.]+\.\.([0-9.]+)`)
	readsAll = regexp.MustCompile(`SCAN (vf|vu|vt|b|h|r|v)\b( USING .*sqlite_autoindex.*)?(\n|$)`)
)

// A list that brings back a title it left, and one that only a further version is kept
// of, changes nothing about the versions.
func TestListsLeaveVersions(t *testing.T) {
	film := core.MovieKey(1)
	w := newListsWorld(t, ListChoice{}, film)
	w.feed()
	keptIn(t, w.s, film, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	uhd := versionRow(t, w.s, film, "uhd")
	h := must(w.s.PutHold(t.Context(), Hold{Protocol: "torrent", ContentKey: hashOf(9)}))
	check(t, w.s.Bind(t.Context(), Binding{KeepID: uhd.ID, KeepRevision: uhd.Revision, TitleKey: film, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f"}))
	keptIn(t, w.s, film, notFirst)
	for _, step := range []struct {
		name string
		has  []core.RatingKey
		want ListState
	}{{"left", nil, ListLeft}, {"back", []core.RatingKey{film}, ListKept}} {
		w.read(step.has...)
		w.clock.db = w.clock.db.Add(time.Hour)
		w.is(step.name, map[core.RatingKey]ListState{film: step.want})
		if got := versionsOf(t, w.s, film); got != "auto none, uhd 4K" {
			t.Errorf("%s: %s", step.name, got)
		}
		if jobs := activeJobs(t, w.s, versionRow(t, w.s, film, AutoSlot)); len(jobs) != 0 {
			t.Errorf("%s: jobs %+v", step.name, jobs)
		}
	}
}

// A title in one version costs a copy, a page of copies and a comparison what it cost before
// there could be others. Whoever needs another statement for something else counts it here.
// Whether a person refuses it takes a copy and a settlement 3, and a season of nine 17.
func TestStatementsOfOneVersion(t *testing.T) {
	w := newTellWorld(t)
	of := 0
	if store.DialectOf(w.db) == store.Postgres {
		of = 1
	}
	costs := func(name string, do func(context.Context), most [2]int) {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		do(ctx)
		if got := int(stats.Queries()); got > most[of] {
			t.Errorf("%s: %d statements, at most %d", name, got, most[of])
		}
	}
	k := must(w.s.Add(t.Context(), Keep{TitleKey: ep(1), Profile: "HD"}, owner))
	h := must(w.s.PutHold(t.Context(), Hold{ReleaseID: "rel", Protocol: core.ProtocolTorrent, ContentKey: hashA}))
	b := Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: ep(1), Revision: must(w.s.Bindings(t.Context(), k.ID))[0].Revision, HoldID: h.ID, FilePath: "e", BoundBy: BoundByAdd, Story: tale(10, 2, 1)}
	costs("a copy", func(ctx context.Context) { check(t, w.s.Bind(ctx, b)) }, [2]int{36, 38})
	b.Revision++
	costs("a copy goes", func(ctx context.Context) { check(t, w.s.Unbind(ctx, b)) }, [2]int{30, 32})
	w.season(1, 2, 0, 10)
	costs("another number", func(ctx context.Context) { must(w.follower().Look(ctx, []core.RatingKey{ep(1)})) }, [2]int{44, 45})
	w.exec(`UPDATE keep_bindings SET story='',story_number=''`)
	costs("a title learns its episode", func(ctx context.Context) { must(w.follower().Look(ctx, []core.RatingKey{ep(2)})) }, [2]int{24, 25})

	show, fills := heldShow(t, 9)
	costs("copies for a season", func(ctx context.Context) {
		must(show.s.BindHeld(ctx, show.show.ID, SeasonSeen{}, hashOf(1), fills, fine))
	}, [2]int{64, 68})

	s, _, clock := newTestStore(t)
	j, d := openAdd(t, s, clock, 7)
	costs("a settlement", func(ctx context.Context) {
		must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}, park))
	}, [2]int{33, 38})
}

// And so do the presses on titles in one version, and what a show does with its episodes:
// what is locked for all versions of a title is for a title that has some.
func TestStatementsOfPressesOnOneVersion(t *testing.T) {
	w := newTellWorld(t)
	ctx, of := t.Context(), 0
	if store.DialectOf(w.db) == store.Postgres {
		of = 1
	}
	service, _ := w.service()
	w.season(1, 2, 10, 11, 12)
	show := must(w.s.Add(ctx, Keep{TitleKey: core.ShowKey(1), Scope: ScopeShow, Profile: "HD", Monitor: must(json.Marshal(ShowPolicy{Policy: Policy{All: true}}))}, owner))
	var ids []int64
	for n := 1; n <= 3; n++ {
		k, h := w.readyTitle(ep(n), n, "p", "a")
		ids = append(ids, k.ID)
		w.exec(`INSERT INTO keep_members(show_id,title_key,external_id,season,episode,out) VALUES(?,?,?,2,?,1)`, show.ID, int64(ep(n)), fmt.Sprint("tmdb:", 9+n), n)
		w.exec(`INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile) VALUES(?,?,?,2,1,1,'HD') ON CONFLICT DO NOTHING`, k.ID, k.TitleKey, show.TitleKey)
		w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,due,why) VALUES(?,?,'a','gone',1,1,1,'no-release')`, k.ID, h.ID)
	}
	w.exec(`INSERT INTO keep_seasons(show_key,season) VALUES(?,2) ON CONFLICT DO NOTHING`, show.TitleKey)
	w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT id,'monitor',?,0 FROM keep_titles WHERE scope='title'`, fmt.Sprint(show.ID))
	w.exec(`UPDATE keep_bindings SET story=(SELECT external_id FROM keep_members m WHERE m.title_key=keep_bindings.title_key)`)
	const missing = `UPDATE keep_bindings SET hold_id=NULL,ever_held=0`
	ofShow := `DELETE FROM keep_reasons WHERE reason='owner' AND keep_id<>` + fmt.Sprint(show.ID)
	switches := func(on bool) func(context.Context, Service) error {
		return func(ctx context.Context, s Service) error {
			_, err := s.Store.chooseEpisode(ctx, keeper, show.TitleKey, ep(1), "tmdb:10", on, nil)
			return err
		}
	}
	for _, tc := range []struct {
		name   string
		before []string
		most   [2]int
		do     func(context.Context, Service) error
	}{
		{"another profile for a page", nil, [2]int{11, 15}, func(ctx context.Context, s Service) error {
			_, err := s.Store.setVersions(ctx, ids, []Version{{AutoSlot, "SD"}})
			return err
		}},
		{"an episode is switched off", nil, [2]int{26, 36}, switches(false)},
		{"an episode is switched on", nil, [2]int{15, 19}, switches(true)},
		{"an episode of a list's show", []string{ofShow, `UPDATE keep_reasons SET reason='list' WHERE reason='owner'`, missing}, [2]int{34, 38}, switches(true)},
		{"a wish", []string{ofShow, missing}, [2]int{26, 28}, func(ctx context.Context, s Service) error {
			_, err := s.Store.addExisting(ctx, Keep{TitleKey: ep(1), Scope: ScopeTitle, Slot: AutoSlot, Profile: "4K"}, owner)
			return err
		}},
		{"a wish goes", nil, [2]int{10, 10}, func(ctx context.Context, s Service) error {
			_, err := s.Store.RemoveReason(ctx, ids[0], owner)
			return err
		}},
		{"the last wish goes", []string{`DELETE FROM keep_reasons WHERE reason='monitor'`}, [2]int{16, 21}, func(ctx context.Context, s Service) error {
			_, err := s.Store.RemoveReason(ctx, ids[0], owner)
			return err
		}},
		{"a show lets go", []string{ofShow}, [2]int{21, 27}, func(ctx context.Context, s Service) error {
			sh, err := s.Store.readShow(ctx, show.ID)
			if err == nil {
				err = s.Store.letGo(ctx, sh, ids, false)
			}
			return err
		}},
		{"a search for a better copy", []string{`DELETE FROM keep_losses`, `UPDATE keep_jobs SET status='done',due_at=NULL`}, [2]int{41, 41}, func(ctx context.Context, s Service) error {
			s.StoredTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) { return &core.Title{Key: key}, nil }
			s.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
				return core.KeepTarget{State: core.KeepTargetBelow}, nil
			}
			_, err := s.Act(ctx, keeper, ep(1), ActionSearch)
			return err
		}},
		{"a search", []string{missing}, [2]int{22, 24}, func(ctx context.Context, s Service) error {
			_, err := s.Act(ctx, keeper, ep(1), ActionSearch)
			return err
		}},
	} {
		got := 0
		for range 2 { // the first one also asks which steps of the database are there
			tx := must(w.db.BeginTx(ctx, nil)) // rolled back: each begins with the same
			for _, q := range tc.before {
				must(tx.ExecContext(ctx, q))
			}
			counted, stats := store.WithQueryStats(ctx)
			s := service
			s.Store = w.s.WithTx(tx)
			if err := tc.do(counted, s); err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			got = int(stats.Queries())
			check(t, tx.Rollback())
		}
		if t.Logf("%s: %d", tc.name, got); got > tc.most[of] {
			t.Errorf("%s: %d statements, at most %d", tc.name, got, tc.most[of])
		}
	}
}

// Nor does a season in one version, or a press on an episode of it, cost more than it did
// before a version had a count, a list and a press of its own.
func TestSeasonStatementsOfOneVersion(t *testing.T) {
	f := newAutoFixture(t)
	of := 0
	if store.DialectOf(f.db) == store.Postgres {
		of = 1
	}
	costs := func(name string, do func(context.Context), most [2]int) {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		do(ctx)
		if got := int(stats.Queries()); got > most[of] {
			t.Errorf("%s: %d statements, at most %d", name, got, most[of])
		}
	}
	rest := func() {
		f.clock.db = f.clock.db.AddDate(0, 0, 3)
		must(f.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',outcome='no-release' WHERE status='queued'`))
		must(f.db.ExecContext(t.Context(), `UPDATE keep_season_candidates SET searches=0`))
	}
	rest()
	seen, missing := seenNow(t.Context(), f.s, 1), rowsOf(t.Context(), f.s, missingEps(1, 2))
	costs("a season's search in the background", func(ctx context.Context) {
		must(f.svc.SearchSeasonAuto(ctx, core.ShowKey(5), 1, seen, missing))
	}, [2]int{46, 47})
	rest()
	seen = seenNow(t.Context(), f.s, 1)
	costs("another", func(ctx context.Context) {
		must(f.svc.SearchSeasonAuto(ctx, core.ShowKey(5), 1, seen, missing))
	}, [2]int{44, 45})
	costs("a person's", func(ctx context.Context) {
		check(t, f.svc.searchSeason(ctx, seasonKey{core.ShowKey(5), 1}, f.titles[seasonEp(1)]))
	}, [2]int{39, 40})
	token := f.read(1).Eligible[0].Token
	costs("its list", func(ctx context.Context) { must(f.svc.SeasonCandidates(ctx, f.manager, seasonEp(1))) }, [2]int{3, 3})
	costs("a pick", func(ctx context.Context) { must(f.svc.Pick(ctx, f.manager, seasonEp(1), token)) }, [2]int{23, 23})
	rest()
	costs("the end of it", func(ctx context.Context) { check(t, f.svc.ClearPick(ctx, f.manager, seasonEp(1))) }, [2]int{24, 24})
	rest()
	costs("a search", func(ctx context.Context) { must(f.svc.Act(ctx, f.manager, seasonEp(1), ActionSearch)) }, [2]int{24, 24})

	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "a:3* b:3* good:2*" }
	h.keep(1, 6)
	costs("the turns of a season", func(ctx context.Context) {
		for did := true; did; {
			var err error
			did, _, err = h.seasons.Next(ctx)
			check(t, err)
		}
	}, [2]int{271, 275})
}

// A person can say of a title that it is kept as the household has it again: that brings
// what is missing and searches for it, takes what the household does not have for such a
// title, and is no choice of theirs any more. A version that the household gives no new
// title stays where it is.
func TestAsTheHousehold(t *testing.T) {
	film, show, own := core.MovieKey(1), core.ShowKey(showNumber), sxe(1, 1)
	household := func(has func(string) bool) []Version {
		out := []Version{{"uhd", "4K"}}
		if has("none") {
			out = append(out, Version{"none", "SD"})
		}
		return out
	}
	for _, tc := range []struct {
		name string
		set  []Version
		want string
	}{
		{"fewer", onlyFirst, "auto HD, uhd 4K"},
		{"others", []Version{{"small", "SD"}}, "auto HD, uhd 4K"},
		{"one that no new title gets", []Version{{AutoSlot, "HD"}, {"none", "SD"}, {"small", "SD"}}, "auto HD, none SD, uhd 4K"},
		{"the same", []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}, "auto HD, uhd 4K"},
	} {
		for _, key := range []core.RatingKey{film, show, own} {
			s := fixedStore(store.OpenTest(t))
			ctx, svc := t.Context(), Service{Store: s}
			must(s.Add(ctx, Keep{TitleKey: key, Scope: scopeOf(key), Profile: "HD"}, owner))
			keptIn(t, s, key, tc.set)
			if is := must(svc.VersionsOf(ctx, keeper, key)); !is.Chosen || is.ByShow || !sameVersions(is.Now, tc.set) {
				t.Errorf("%s, %d: chosen %+v", tc.name, key, is)
			}
			svc.VersionsKnown = func(context.Context) (bool, error) { return false, nil }
			if err, want := svc.AsHousehold(ctx, keeper, key, household, nil), hasVersion(tc.set, "uhd"); errors.Is(err, ErrOlderServer) == want || (err == nil) != want {
				t.Errorf("%s, %d, with an older server: %v", tc.name, key, err)
			}
			svc.VersionsKnown = nil
			check(t, svc.AsHousehold(ctx, keeper, key, household, nil))
			if got := versionsOf(t, s, key); got != tc.want || chosen(t, s, key) {
				t.Errorf("%s, %d: %s, chosen %t", tc.name, key, got, chosen(t, s, key))
			}
			for _, v := range must(svc.VersionsOf(ctx, keeper, key)).Now {
				if n := len(activeJobs(t, s, versionRow(t, s, key, v.ID))); key != show && n != 1 && !(v.ID == AutoSlot && hasVersion(tc.set, AutoSlot)) {
					t.Errorf("%s, %d: %d searches for %s", tc.name, key, n, v.ID)
				}
			}
		}
	}
	s := fixedStore(store.OpenTest(t))
	svc := Service{Store: s}
	must(s.Add(t.Context(), Keep{TitleKey: film, Profile: "HD"}, owner))
	if err := svc.AsHousehold(t.Context(), actor(3, "keep.use"), film, household, nil); !errors.Is(err, ErrForbidden) {
		t.Error("anybody can:", err)
	}
	if err := svc.AsHousehold(t.Context(), keeper, core.MovieKey(2), household, nil); !errors.Is(err, ErrNotFound) {
		t.Error("not kept:", err)
	}
	// A version that it has keeps its profile without being asked for it, and only what comes
	// is asked of older servers and profiles.
	keptIn(t, s, film, threeOf)
	svc.VersionsKnown, svc.KnownProfile = func(context.Context) (bool, error) { return false, nil }, func(string) bool { return false }
	check(t, svc.SetVersions(t.Context(), keeper, film, []Version{{ID: AutoSlot}, {ID: "small"}}, nil))
	if got := versionsOf(t, s, film); got != "auto HD, small SD" {
		t.Error("without profiles:", got)
	}
	svc.VersionsKnown = nil
	if err := svc.SetVersions(t.Context(), keeper, film, []Version{{ID: AutoSlot}, {ID: "uhd"}}, nil); !errors.Is(err, ErrNoProfile) {
		t.Error("a new one without a profile:", err)
	}
	if err := svc.SetVersions(t.Context(), keeper, film, nil, nil); !errors.Is(err, ErrNoVersion) {
		t.Error("in none:", err)
	}
}

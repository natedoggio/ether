package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// householdOf gives the world a household that has further versions: films get "uhd" and what is
// of a show "small". A list can name both, and "old" and "older" while they are there.
func (w *listsWorld) householdOf(old *bool) {
	w.svc.Further = furtherOf
	w.svc.VersionToGive = func(id string) (Version, bool) {
		profile := map[string]string{"uhd": "4K", "small": "SD"}[id]
		if strings.HasPrefix(id, "old") && *old {
			profile = "8K"
		}
		return Version{id, profile}, profile != ""
	}
	w.feeder.InVersions = func(ctx context.Context, k Keep, l List) Keep { return w.svc.InVersions(ctx, k, l) }
	w.feeder.Waits = func(ctx context.Context) ([]int64, error) { return w.svc.ListsWait(ctx) }
}

// named are versions as a list names them.
func named(ids ...string) (out []ListVersion) {
	for _, id := range ids {
		out = append(out, ListVersion{ID: id, Name: "called " + id})
	}
	return out
}

// titles is how many titles are kept, each once.
func (w *listsWorld) titles() (n int) {
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT COUNT(DISTINCT title_key) FROM keep_titles`).Scan(&n))
	return n
}

// A list keeps what it brings in just the versions that it names, films and shows alike, and as
// the household has it while it names none, or none that is left. The others count if one is gone. Each version is searched for.
// Another choice counts for what comes from then on. What is kept already, by a person or by the
// list, stays in its own versions, and the choice itself begins no search.
func TestListNamesItsVersions(t *testing.T) {
	const filmAs, showAs = "auto HD, uhd 4K", "auto HD, small SD"
	for _, tc := range []struct {
		name       string
		versions   []string
		film, show string
		jobs       int // of a film
		chosen     bool
		gone       string
	}{
		{"it names none", nil, filmAs, showAs, 2, false, ""},
		{"the first one", []string{AutoSlot}, "auto HD", "auto HD", 1, true, ""},
		{"a further one alone", []string{"uhd"}, "auto none, uhd 4K", "auto none, uhd 4K", 1, true, ""},
		{"all", []string{"small", AutoSlot, "uhd"}, "auto HD, small SD, uhd 4K", "auto HD, small SD, uhd 4K", 3, true, ""},
		{"one of two is gone", []string{"uhd", "old"}, "auto none, uhd 4K", "auto none, uhd 4K", 1, true, "old"},
		{"the first that it names is gone", []string{"old", AutoSlot}, "auto HD", "auto HD", 1, true, "old"},
		{"the only one is gone", []string{"old"}, filmAs, showAs, 2, false, "old"},
		{"both are gone", []string{"old", "older"}, filmAs, showAs, 2, false, "old older"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, there := t.Context(), true
			all := append(films(1, 3), core.ShowKey(showNumber))
			mine, first, later, show := all[0], all[1], all[2], all[3]
			w := newListsWorld(t, ListChoice{}, mine)
			w.householdOf(&there)
			must(w.svc.Keep(ctx, keeper, mine))
			before := versionsOf(t, w.s, mine)
			w.read(mine, first)
			w.list = w.now()
			jobs := func() (out []string) {
				check(t, w.s.each(ctx, `SELECT id,keep_id,status,due_at,updated_at,revision,keep_revision,binding_revision FROM keep_jobs ORDER BY id`, func(rows *sql.Rows) error {
					var id, keep, updated, own, revision, binding int64
					var status string
					var due sql.NullInt64
					err := rows.Scan(&id, &keep, &status, &due, &updated, &own, &revision, &binding)
					out = append(out, fmt.Sprint(id, keep, status, due, updated, own, revision, binding))
					return err
				}))
				return out
			}
			count := func(query string, args ...any) (n int) {
				check(t, w.db.QueryRowContext(ctx, query, args...).Scan(&n))
				return n
			}
			had := jobs()
			w.clock.db = w.clock.db.Add(time.Minute)
			w.list = must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Versions: named(tc.versions...), Revision: &w.list.Revision}))
			if !slices.Equal(w.list.Versions, named(tc.versions...)) || !slices.Equal(w.now().Versions, w.list.Versions) {
				t.Errorf("it names %q, want %q", w.list.Versions, tc.versions)
			}
			w.feed()
			if now := jobs(); !slices.Equal(now, had) {
				t.Errorf("the choice changed the searches:\n%q\n%q", had, now)
			}
			there = false
			gone, none := w.svc.VersionsGone(w.list.Versions)
			if !slices.Equal(gone, named(strings.Fields(tc.gone)...)) || none != (tc.gone != "" && !tc.chosen) {
				t.Errorf("gone are %v, all %v, want %s", gone, none, tc.gone)
			}
			w.read(mine, first, later, show)
			for key, want := range map[core.RatingKey]string{mine: before, first: filmAs, later: tc.film, show: tc.show} {
				if got := versionsOf(t, w.s, key); got != want {
					t.Errorf("%d is kept in %s, want %s", key, got, want)
				}
				if is := chosen(t, w.s, key); is != (tc.chosen && (key == later || key == show)) {
					t.Errorf("%d: somebody chose its versions: %v", key, is)
				}
			}
			if n := count(`SELECT COUNT(DISTINCT keep_id) FROM keep_jobs WHERE status='queued' AND title_key=?`, later); n != tc.jobs {
				t.Errorf("%d versions are searched for, want %d", n, tc.jobs)
			}
			w.showWorld.show, _ = w.keep(show)
			w.pass(1)
			if got := versionsOf(t, w.s, sxe(1, 1)); got != tc.show {
				t.Errorf("an episode is kept in %s, want %s", got, tc.show)
			}
			// Episodes that come later are as their show, also once the household has another version.
			more := must(w.svc.GiveVersion(ctx, keeper, Version{"new", "HD"}, func(core.RatingKey) bool { return true }))
			for more {
				more = must(w.svc.GiveVersion(ctx, keeper, Version{"new", "HD"}, func(core.RatingKey) bool { return true }))
			}
			if tc.chosen {
				w.list2(t)
				w.pass(1)
				for key, want := range map[core.RatingKey]string{later: tc.film, show: tc.show, sxe(1, 1): tc.show, sxe(1, 4): tc.show} {
					if got := versionsOf(t, w.s, key); got != want {
						t.Errorf("after a change for the household %d is kept in %s, want %s", key, got, want)
					}
				}
			}
			if got := versionsOf(t, w.s, first); !strings.Contains(got, "new HD") {
				t.Errorf("a title of the household is kept in %s", got)
			}
			// One that comes back counts again.
			there = true
			w.read(mine, first, later, show, core.MovieKey(4))
			back := map[string]string{"one of two is gone": "auto none, old 8K, uhd 4K", "the first that it names is gone": "auto HD, old 8K", "the only one is gone": "auto none, old 8K", "both are gone": "auto none, old 8K, older 8K"}[tc.name]
			if got := versionsOf(t, w.s, core.MovieKey(4)); got != cmp.Or(back, tc.film) {
				t.Errorf("with all of them there a film is kept in %s, want %s", got, cmp.Or(back, tc.film))
			}
			// Off and on again it has what is chosen then.
			check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
			if l := must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"})); len(l.Versions) != 0 {
				t.Errorf("switched on again it names %q", l.Versions)
			}
		})
	}
}

// Who may name what: a choice, and its preview, is refused for a version that no title is
// given, and while a server is there that would not see what the list names. What a list has
// named stays while something else is changed, and can always be taken back.
func TestListVersionsRefused(t *testing.T) {
	there, older := true, false
	for _, tc := range []struct {
		name     string
		was, now []string
		older    bool
		want     error
	}{
		{"none", nil, nil, true, nil},
		{"one", nil, []string{"uhd"}, false, nil},
		{"one beside an older server", nil, []string{"uhd"}, true, ErrOlderServer},
		{"the first one beside an older server", nil, []string{AutoSlot}, true, ErrOlderServer},
		{"the same beside an older server", []string{"uhd"}, []string{"uhd"}, true, nil},
		{"none any more beside an older server", []string{"uhd"}, nil, true, nil},
		{"one that nobody knows", nil, []string{AutoSlot, "new"}, false, ErrListVersion},
		{"one that is gone", nil, []string{"old"}, false, ErrListVersion},
		{"the same, which is gone", []string{"old"}, []string{"old"}, false, nil},
		{"another beside one that is gone", []string{"old"}, []string{"old", "uhd"}, false, nil},
		{"one less beside an older server", []string{"old", "uhd"}, []string{"uhd"}, true, nil},
		{"another beside an older server", []string{"uhd"}, []string{AutoSlot, "uhd"}, true, ErrOlderServer},
		{"one twice", nil, []string{"uhd", "uhd"}, false, ErrListQuery},
		{"what is no name", nil, []string{"u h d"}, false, ErrListQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{}, films(1, 1)...)
			there, older = true, false
			w.householdOf(&there)
			w.svc.ListVersionsKnown = func(context.Context) (bool, error) { return !older, nil }
			w.svc.Episodes, w.svc.ReadSource = w.episodes, w.feeder.Read
			ctx := t.Context()
			must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Versions: named(tc.was...)}))
			there, older = false, tc.older
			c := ListChoice{Source: "a:1", First: 3}
			for _, id := range tc.now { // of what it has named already the name is known
				c.Versions = append(c.Versions, ListVersion{ID: id, Name: map[bool]string{false: "called " + id}[slices.Contains(tc.was, id)]})
			}
			if _, err := w.svc.PreviewList(ctx, keeper, c); !errors.Is(err, tc.want) {
				t.Errorf("its preview: %v, want %v", err, tc.want)
			}
			if _, err := w.svc.SwitchOnList(ctx, keeper, c); !errors.Is(err, tc.want) {
				t.Errorf("the choice: %v, want %v", err, tc.want)
			}
			want := tc.now
			if tc.want != nil {
				want = tc.was
			}
			if got := w.now(); !slices.Equal(got.Versions, named(want...)) || got.First != 3 && tc.want == nil {
				t.Errorf("it names %q, want %q", got.Versions, want)
			}
		})
	}
}

// While a further version cannot be made yet a list that needs one waits as a whole, however long
// it is and whether it names the version or goes by the household, and the others go on. No title
// is put off for that, so all goes on at once when the server is gone or the choice is taken back.
func TestListVersionsBesideAnOlderServer(t *testing.T) {
	const long = 300
	for _, tc := range []struct {
		name  string
		names []string // the long list's
		waits bool
		ends  func(w *listsWorld, known *bool)
	}{
		{"it names a further one, and the server goes", []string{"uhd"}, true, func(_ *listsWorld, known *bool) { *known = true }},
		{"one beside the first", []string{AutoSlot, "uhd"}, true, func(_ *listsWorld, known *bool) { *known = true }},
		{"it goes by the household", nil, true, func(_ *listsWorld, known *bool) { *known = true }},
		{"the choice is taken back", []string{"uhd"}, true, func(w *listsWorld, _ *bool) {
			w.svc.Further = nil
			must(w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "a:1"}))
		}},
		{"it names the first alone", []string{AutoSlot}, false, func(*listsWorld, *bool) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			w := newListsWorld(t, ListChoice{}, films(1, long)...)
			w.second = films(1000, 30)
			there, known, asked := true, false, 0
			w.householdOf(&there)
			w.svc.VersionsKnown = func(context.Context) (bool, error) { asked++; return known, nil }
			must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Versions: named(tc.names...)}))
			must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "b:1", Versions: named(AutoSlot)}))
			of := func(id int64) (kept int) {
				check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_list_titles WHERE state='kept' AND list_id=?`, id).Scan(&kept))
				return kept
			}
			turns := w.feed() + 1
			first, second := of(w.list.ID), w.titles()
			if tc.waits && (first != 0 || second != listAhead) || !tc.waits && first == 0 {
				t.Errorf("%d titles of the long list are kept, %d of both", first, second)
			}
			if asked > turns {
				t.Errorf("asked %d times in %d turns", asked, turns)
			}
			if _, wait, err := w.feeder.Next(ctx); err != nil || tc.waits && (wait <= 0 || wait > listWaitsRetry) {
				t.Errorf("the next turn is in %v, %v", wait, err)
			}
			var off int
			check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_list_titles WHERE after_at>0`).Scan(&off))
			if off != 0 {
				t.Errorf("%d titles are put off", off)
			}
			tc.ends(w, &known)
			w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',due_at=?`, ms(w.clock.db.Add(48*time.Hour)))
			w.feed()
			if n := of(w.list.ID); n == first {
				t.Errorf("still %d of the long list", n)
			}
		})
	}
}

// An older server that comes while a title is about to be kept puts off neither it nor its list:
// the next turn leaves the list out.
func TestOlderServerComesMeanwhile(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 2)...)
	there, asked := true, 0
	w.householdOf(&there)
	w.svc.VersionsKnown = func(context.Context) (bool, error) { asked++; return asked == 1, nil }
	w.feed()
	var off int
	check(t, w.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_list_titles WHERE after_at>0`).Scan(&off))
	if n := w.titles(); n != 0 || off != 0 || asked != 2 {
		t.Errorf("%d kept, %d put off, asked %d times", n, off, asked)
	}
}

// The places of lists are for titles: each has one, in however many versions it is, and also
// if one version is due while another waits for an account.
func TestListRoomIsForTitles(t *testing.T) {
	const search, wait, line, rest = `status='queued',due_at=0`,
		`status='waiting',outcome='waiting',wait_provider_id='p',wait_account_fp='a',wait_need='download',due_at=9000000000000`,
		`status='waiting',outcome='waiting',wait_provider_id='p',wait_account_fp='a',wait_need='add',due_at=9000000000000`,
		`status='waiting',outcome='no-release',due_at=9000000000000`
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
		w := newListsWorld(t, ListChoice{}, films(1, 4)...)
		there := true
		w.householdOf(&there)
		w.feed()
		w.exec(`UPDATE keep_jobs SET ` + tc.auto + ` WHERE keep_id IN (SELECT id FROM keep_titles WHERE version_of IS NULL)`)
		w.exec(`UPDATE keep_jobs SET ` + tc.uhd + ` WHERE keep_id IN (SELECT id FROM keep_titles WHERE version_of IS NOT NULL)`)
		for takes, want := range map[bool]int{true: tc.takes, false: tc.none} {
			if n := must(w.s.listWork(t.Context(), takes, w.clock.db)); n != want {
				t.Errorf("%s, an account takes one: %v: %d at work, want %d", tc.name, takes, n, want)
			}
		}
	}

	w := newListsWorld(t, ListChoice{}, films(1, 100)...)
	there := true
	w.householdOf(&there)
	must(w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "a:1", Versions: named(AutoSlot, "small", "uhd")}))
	w.feed()
	if n := w.titles(); n != listAhead {
		t.Errorf("%d titles are kept at first, want %d", n, listAhead)
	}
	w.exec(`UPDATE keep_jobs SET due_at=? WHERE keep_id IN (SELECT id FROM keep_titles WHERE version_of IS NULL)`, ms(w.clock.db.Add(48*time.Hour)))
	w.feed()
	if n := w.titles(); n != listAhead {
		t.Errorf("%d titles are kept while versions of the first ones wait", n)
	}
}

// A title has as many jobs as versions, and is one title still: however many versions there are,
// a list has twenty titles at work.
func TestListRoomInManyVersions(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 30)...)
	there := true
	w.householdOf(&there)
	ids := []string{AutoSlot}
	for n := range 8 {
		ids = append(ids, fmt.Sprint("old", n))
	}
	must(w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "a:1", Versions: named(ids...)}))
	w.feed()
	jobs := 0
	check(t, w.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs`).Scan(&jobs))
	if n := w.titles(); n != listAhead || jobs != 9*listAhead {
		t.Errorf("%d titles are kept at first, with %d jobs, want %d in nine versions", n, jobs, listAhead)
	}
	w.exec(`DELETE FROM keep_jobs WHERE title_key IN (?,?)`, core.MovieKey(1), core.MovieKey(2))
	for _, takes := range []bool{true, false} {
		if n := must(w.s.listWork(t.Context(), takes, w.clock.db)); n != 18 {
			t.Errorf("an account takes one: %v: %d titles at work, want 18", takes, n)
		}
	}
}

// The preview counts the titles that are kept already and lack a version that the choice names.
func TestListPreviewWithout(t *testing.T) {
	ctx, show := t.Context(), core.ShowKey(9)
	w := newListsWorld(t, ListChoice{}, append(films(1, 4), show)...)
	there := true
	w.householdOf(&there)
	w.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	w.svc.ReadSource = func(context.Context, string) (ListReading, error) {
		return ListReading{Titles: append(films(1, 4), show)}, nil
	}
	first, uhd, small := Version{AutoSlot, "HD"}, Version{"uhd", "4K"}, Version{"small", "SD"}
	for n, of := range map[int64][]Version{1: {first, uhd}, 2: {first}, 4: {uhd}} { // nobody keeps the third
		must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(n), Profile: "HD"}, owner))
		keptIn(t, w.s, core.MovieKey(n), of)
	}
	must(w.s.Add(ctx, Keep{TitleKey: show, Scope: ScopeShow, Profile: "HD"}, owner))
	keptIn(t, w.s, show, []Version{first, small})
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Versions: named(AutoSlot, "old")}))
	there = false
	for _, tc := range []struct {
		versions []string
		first    int
		want     int
	}{
		{nil, 0, 0},
		{[]string{AutoSlot}, 0, 1},
		{[]string{"uhd"}, 0, 2},
		{[]string{AutoSlot, "uhd"}, 0, 3},
		{[]string{"small"}, 0, 3},
		{[]string{AutoSlot, "small", "uhd"}, 0, 4},
		{[]string{"uhd"}, 1, 0},
		{[]string{AutoSlot, "old"}, 0, 1}, // the other one is gone
		{[]string{"old"}, 0, 0},
	} {
		got := must(w.svc.PreviewList(ctx, keeper, ListChoice{Source: "a:1", First: tc.first, Versions: named(tc.versions...)}))
		if got.Without != tc.want {
			t.Errorf("%v, the first %d: %d are without one, want %d", tc.versions, tc.first, got.Without, tc.want)
		}
	}
}

// What a list that is off named before is no choice: switched on with it again it is refused as
// one that never named it.
func TestListVersionsOnAgain(t *testing.T) {
	for name, want := range map[string]error{"there": nil, "gone": ErrListVersion, "older": ErrOlderServer} {
		w := newListsWorld(t, ListChoice{}, films(1, 1)...)
		w.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
			return core.EpisodeList{}, core.ErrNotFound
		}
		w.svc.ReadSource = func(context.Context, string) (ListReading, error) { return own(films(1, 1)...), nil }
		there, older := true, false
		w.householdOf(&there)
		w.svc.ListVersionsKnown = func(context.Context) (bool, error) { return !older, nil }
		c := ListChoice{Source: "a:1", Versions: named("old")}
		l := must(w.svc.SwitchOnList(t.Context(), keeper, c))
		there, older = name != "gone", name == "older"
		must(w.svc.SwitchOnList(t.Context(), keeper, c)) // while it is on it goes on
		check(t, w.svc.SwitchOffList(t.Context(), keeper, l.ID))
		if _, err := w.svc.PreviewList(t.Context(), keeper, c); !errors.Is(err, want) {
			t.Errorf("%s: a preview: %v, want %v", name, err, want)
		}
		if _, err := w.svc.SwitchOnList(t.Context(), keeper, c); !errors.Is(err, want) || w.now().On != (want == nil) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
}

// A list that names versions already comes to titles that are kept: by a person, by another
// list, or for their copies since they left it. They stay in what they have.
func TestListVersionsComeToWhatIsKept(t *testing.T) {
	ctx, show := t.Context(), core.ShowKey(showNumber)
	w := newListsWorld(t, ListChoice{}, show)
	w.second = []core.RatingKey{core.MovieKey(2)}
	there := true
	w.householdOf(&there)
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Versions: named("small")}))
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "b:1", Versions: named(AutoSlot, "small")}))
	w.feed()
	w.showWorld.show, _ = w.keep(show)
	w.pass(20)
	w.hold(sxe(1, 1))
	w.read()
	w.pass(20)
	if got := w.states()[show]; got != ListLeft {
		t.Fatalf("the show is %s", got)
	}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Versions: named("uhd")}))
	must(w.svc.Keep(ctx, keeper, core.MovieKey(1)))
	w.read(core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), show)
	for key, want := range map[core.RatingKey]string{core.MovieKey(1): "auto HD, uhd 4K", core.MovieKey(2): "auto HD, small SD", core.MovieKey(3): "auto none, uhd 4K", show: "auto none, small SD"} {
		if got := versionsOf(t, w.s, key); got != want || w.states()[key] != ListKept {
			t.Errorf("%d is kept in %s, want %s, and %s", key, got, want, w.states()[key])
		}
	}
}

// A show has one place, also while a job of an episode runs beside its seasons.
func TestListRoomOfAShow(t *testing.T) {
	w := newListsWorld(t, ListChoice{})
	show := core.ShowKey(7000)
	w.seasons(show, w.list.reason(), 3, SeasonWaitsSearch, nil)
	w.exec(`INSERT INTO keep_bindings(keep_id,title_key) SELECT id,? FROM keep_titles WHERE title_key=?`, core.EpisodeKey(7000, 1, 1), show)
	w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,due_at,rank,created_at,updated_at) SELECT id,?,1,1,'add','queued',0,1,1,1 FROM keep_titles WHERE title_key=?`, core.EpisodeKey(7000, 1, 1), show)
	w.exec(`UPDATE keep_titles SET look_at=? WHERE title_key=?`, ms(w.clock.db), show)
	if n := must(w.s.listWork(t.Context(), true, w.clock.db)); n != 1 {
		t.Errorf("one show has %d places", n)
	}
}

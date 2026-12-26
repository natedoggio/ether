package keep

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Every state has a word, or is known to have none.
func TestCalendarWordOfEveryState(t *testing.T) {
	want := map[string]CalendarWord{
		"ready": "here", "not-held/looking": "coming", "not-held/looking-another": "coming", "not-held/downloading": "coming",
		"not-held/waiting": "coming", "not-held/unconfirmed": "coming", "not-held/not-released": "unreleased",
		"not-held/no-release": "missing", "not-held/adds-off": "missing", "not-held/refused": "missing", "not-held/left": "",
	}
	for _, n := range needNames[1:] {
		want["needs-you/"+n] = "missing"
	}
	states := []State{{Kind: Ready}}
	for d := range detailNames[1:] {
		states = append(states, State{Kind: NotHeld, Detail: Detail(d + 1)})
	}
	for n := range needNames[1:] {
		states = append(states, State{Kind: NeedsYou, Need: Need(n + 1)})
	}
	if len(states) != len(want) {
		t.Errorf("%d states, %d words", len(states), len(want))
	}
	for _, state := range states {
		for _, idle := range []bool{false, true} {
			word, there := want[state.String()]
			if idle && state.Detail == Looking {
				word = "missing" // nothing moves it
			}
			if got, known := calendarWord(state, idle); !there || !known || got != word {
				t.Errorf("%s, idle %v: %q, known %v; want %q", state, idle, got, known, word)
			}
		}
	}
	if got, known := calendarWord(State{Kind: NotHeld, Detail: Detail(len(detailNames))}, false); known || got != "" {
		t.Errorf("a detail nobody knows is %q, known %v", got, known)
	}
}

// calendarShowWorld is a showWorld with the tables that a title's state is read from.
func calendarShowWorld(t *testing.T, p Policy, seasons ...int) *showWorld {
	t.Helper()
	w := newShowWorld(t, p, seasons...)
	nameTables(t, w.db)
	must(vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: w.db}))
	return w
}

// words are those of the entries, "" for none.
func (w *showWorld) words(entries ...CalendarEntry) map[core.RatingKey]CalendarWord {
	w.t.Helper()
	return must(Service{Store: w.s}.CalendarWords(w.t.Context(), actor(2, "sources.view"), entries))
}

func (w *showWorld) expect(name string, want map[core.RatingKey]CalendarWord) {
	w.t.Helper()
	var entries []CalendarEntry
	for key := range want {
		entries = append(entries, CalendarEntry{Key: key, Show: w.show.TitleKey})
	}
	got := w.words(entries...)
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if got[key] != want[key] {
			w.t.Errorf("%s: s%de%d is %q, want %q", name, key.Season(), key.Episode(), got[key], want[key])
		}
	}
}

// An episode has a word if its show wants it now or somebody keeps it by itself, and
// none otherwise, whatever is held of it. Reading it writes nothing.
func TestCalendarWordsOfAShow(t *testing.T) {
	w := calendarShowWorld(t, Policy{Seasons: []int{2}}, 2, 5)
	now := w.clock.db
	w.at(sxe(2, 4)).AirDate = now.AddDate(0, 0, 7)
	w.at(sxe(2, 5)).AirDate = now.AddDate(0, 0, 14)
	w.pass(8)
	before := w.all()
	w.expect("looking, and to come", map[core.RatingKey]CalendarWord{
		sxe(1, 1): "", sxe(2, 1): "coming", sxe(2, 3): "coming", sxe(2, 4): "unreleased", sxe(2, 5): "unreleased", sxe(2, 9): ""})
	if w.all() != before {
		t.Error("a look at the calendar wrote something")
	}
	w.clock.db = now.AddDate(0, 0, 8)
	w.expect("aired, before the pass that keeps it", map[core.RatingKey]CalendarWord{sxe(2, 4): "coming", sxe(2, 5): "unreleased"})
	w.choose(sxe(2, 5), choiceOff)
	w.choose(sxe(1, 2), choiceOn)
	w.expect("said of single ones", map[core.RatingKey]CalendarWord{sxe(2, 5): "", sxe(1, 1): "", sxe(1, 2): "coming"})

	// Somebody keeps one by itself that the show does not want: as it stands for them.
	must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, 1), Profile: "HD"}, owner))
	w.expect("kept by itself", map[core.RatingKey]CalendarWord{sxe(1, 1): "missing"}) // with no job
	k := w.find(sxe(1, 1))
	must(w.s.AddJob(t.Context(), Job{KeepID: k.ID, Kind: JobAdd}))
	w.expect("with a job", map[core.RatingKey]CalendarWord{sxe(1, 1): "coming"})

	seasons := []CalendarEntry{{Key: core.SeasonKey(showNumber, 2), Show: w.show.TitleKey, Season: 2}, {Key: core.SeasonKey(showNumber, 3), Show: w.show.TitleKey, Season: 3}}
	if got := w.words(seasons...); got[seasons[0].Key] != CalendarUnreleased || got[seasons[1].Key] != "" {
		t.Errorf("announced seasons: %v", got)
	}

	// It left its lists: what is held stays, and nobody wants it.
	w.exec(`UPDATE keep_reasons SET reason='left' WHERE keep_id=?`, w.show.ID)
	w.expect("left", map[core.RatingKey]CalendarWord{sxe(2, 1): "", sxe(2, 5): "", sxe(1, 1): "coming"})
	if got := w.words(seasons...); len(got) != 0 {
		t.Errorf("announced seasons of one that left: %v", got)
	}
	w.stop()
	w.expect("stopped", map[core.RatingKey]CalendarWord{sxe(2, 1): "", sxe(2, 5): ""})

	if _, err := (Service{Store: w.s}).CalendarWords(t.Context(), actor(2, "library.view"), seasons); err != ErrForbidden {
		t.Error("without the permission:", err)
	}
}

// An episode that only its show keeps and that nothing works on has the word of what
// its season waits for. The constants are read from the source, so that a new one
// without a word fails.
func TestCalendarWordOfEverySeason(t *testing.T) {
	want := map[string]CalendarWord{
		"": "coming", "lead": "coming", "search": "coming", "add": "coming", "due": "coming", "person": "coming", "held": "coming",
		"account": "coming", "indexer": "coming", "source": "coming", "sends": "coming", "retry": "coming",
		"release": "missing", "no-search": "missing", "adds-off": "missing", "pin": "missing",
	}
	source := must(os.ReadFile("seasonnext.go"))
	all := []string{""}
	for _, m := range regexp.MustCompile(`(?m)^\tSeasonWaits\w+ += "([^"]+)"`).FindAllSubmatch(source, -1) {
		all = append(all, string(m[1]))
	}
	if len(all) != len(want) || len(all) != len(seasonStands) {
		t.Fatalf("%d in the source, %d here, %d with a rule", len(all), len(want), len(seasonStands))
	}
	w := calendarShowWorld(t, Policy{All: true, Specials: true}, 2)
	w.pass(8)
	w.exec(`UPDATE keep_jobs SET status='done'`)
	ep := sxe(1, 1)
	for _, waits := range all {
		if _, ok := seasonStands[waits]; !ok {
			t.Errorf("%q has no rule", waits)
		}
		w.exec(`INSERT INTO keep_seasons(show_key,season,waits) VALUES(?,1,?) ON CONFLICT(show_key,season) DO UPDATE SET waits=excluded.waits`, w.show.TitleKey, waits)
		w.expect("waits "+waits, map[core.RatingKey]CalendarWord{ep: want[waits]})
	}
	must(w.s.AddJob(t.Context(), Job{KeepID: w.find(ep).ID, Kind: JobAdd}))
	w.exec(`UPDATE keep_seasons SET waits='release'`)
	w.expect("a job is at work", map[core.RatingKey]CalendarWord{ep: "coming", sxe(1, 2): "missing"})
	w.exec(`UPDATE keep_jobs SET status='done'`)
	w.exec(`UPDATE keep_seasons SET waits='due'`)
	w.expect("tried again", map[core.RatingKey]CalendarWord{ep: "coming"})
	policy := string(must(json.Marshal(ShowPolicy{Policy: Policy{All: true}, Feeds: true})))
	w.exec(`UPDATE keep_titles SET monitor=? WHERE id=?`, policy, w.show.ID)
	w.expect("nothing starts by itself", map[core.RatingKey]CalendarWord{ep: "missing"})
}

// The word is that of the episode the keep is for, wherever it is numbered now.
func TestCalendarWordFollowsTheEpisode(t *testing.T) {
	w := calendarShowWorld(t, Policy{All: true}, 3)
	w.pass(8)
	w.exec(`UPDATE keep_jobs SET status='done'`)
	w.expect("before", map[core.RatingKey]CalendarWord{sxe(1, 1): "coming", sxe(1, 2): "coming"})
	// The first is somebody's now, without a job; its number is the second's.
	must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, 1), Profile: "HD"}, owner))
	w.exec(`UPDATE keep_jobs SET status='done'`)
	w.expect("kept by a person", map[core.RatingKey]CalendarWord{sxe(1, 1): "missing", sxe(1, 2): "coming"})
	a, b := w.at(sxe(1, 1)), w.at(sxe(1, 2))
	a.IDs, b.IDs = b.IDs, a.IDs
	check(t, w.s.LookAt(t.Context(), w.show.TitleKey))
	w.pass(8)
	w.expect("renumbered", map[core.RatingKey]CalendarWord{sxe(1, 1): "coming", sxe(1, 2): "missing"})
}

// A keep that waits at its number because that is another episode's now gives this one
// no word, also where who the episode is is not known.
func TestCalendarWordOfARenumberedKeep(t *testing.T) {
	w := calendarShowWorld(t, Policy{Seasons: []int{2}}, 2)
	w.pass(8)
	k := must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, 1), Profile: "HD"}, owner))
	w.expect("before", map[core.RatingKey]CalendarWord{sxe(1, 1): "missing"})
	w.exec(`UPDATE keep_bindings SET story='tvdb:9001' WHERE keep_id=?`, k.ID)
	w.expect("of another provider's order", map[core.RatingKey]CalendarWord{sxe(1, 1): ""})
	w.exec(`UPDATE keep_bindings SET story='tmdb:1001' WHERE keep_id=?`, k.ID)
	w.expect("before, by its id", map[core.RatingKey]CalendarWord{sxe(1, 1): "missing"})
	w.exec(`UPDATE keep_bindings SET story='' WHERE keep_id=?`, k.ID)
	w.exec(`UPDATE keep_bindings SET renumbered_at=1,renumbered_revision=revision WHERE keep_id=?`, k.ID)
	w.expect("renumbered", map[core.RatingKey]CalendarWord{sxe(1, 1): ""})
}

// An episode kept by itself, of a show that is not kept, after its provider gave it
// another number: the word goes with who the episode is, and to nobody if that cannot
// be told. The same with a key given by Ether, under a show that is kept.
func TestCalendarWordOfAMovedEpisode(t *testing.T) {
	w := calendarShowWorld(t, Policy{Seasons: []int{9}}, 2)
	other := core.EpisodeKey(77, 1, 1)
	k := must(w.s.Add(t.Context(), Keep{TitleKey: other, Profile: "HD"}, owner))
	w.exec(`UPDATE keep_bindings SET story='tmdb:501' WHERE keep_id=?`, k.ID)
	at := func(key core.RatingKey, id int64) CalendarEntry {
		return CalendarEntry{Key: key, Show: core.ShowKey(77), Story: Story{By: core.MetadataTMDB, ID: id}}
	}
	second := core.EpisodeKey(77, 1, 2)
	for name, tc := range map[string]struct {
		ask  []CalendarEntry
		want map[core.RatingKey]CalendarWord
	}{
		"where it was":     {[]CalendarEntry{at(other, 501), at(second, 502)}, map[core.RatingKey]CalendarWord{other: "missing"}},
		"changed places":   {[]CalendarEntry{at(other, 502), at(second, 501)}, map[core.RatingKey]CalendarWord{second: "missing"}},
		"not told":         {[]CalendarEntry{at(other, 0)}, map[core.RatingKey]CalendarWord{}},
		"in another order": {[]CalendarEntry{{Key: other, Show: core.ShowKey(77), Story: Story{By: core.MetadataTVDB, ID: 501}}}, map[core.RatingKey]CalendarWord{}},
		"of another show":  {[]CalendarEntry{{Key: core.EpisodeKey(78, 1, 1), Show: core.ShowKey(78), Story: Story{By: core.MetadataTMDB, ID: 501}}}, map[core.RatingKey]CalendarWord{}},
	} {
		if got := w.words(tc.ask...); !maps.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}

	w.pass(8)
	first, given := core.RatingKey(core.AllocatedEpisodeBase+1), core.RatingKey(core.AllocatedEpisodeBase+2)
	if !first.Allocated() || !given.Allocated() {
		t.Fatal("not keys given by Ether")
	}
	k = must(w.s.Add(t.Context(), Keep{TitleKey: first, Profile: "HD"}, owner))
	w.exec(`UPDATE keep_bindings SET story='tmdb:900' WHERE keep_id=?`, k.ID)
	for key, id := range map[core.RatingKey]string{first: "tmdb:901", given: "tmdb:900"} {
		w.exec(`INSERT INTO keep_members(show_id,title_key,external_id,season,episode) VALUES(?,?,?,1,5)`, w.show.ID, key, id)
	}
	w.expect("a key given by Ether", map[core.RatingKey]CalendarWord{given: "missing", first: ""})
	if got := w.words(CalendarEntry{Key: given, Show: w.show.TitleKey}); got[given] != "missing" {
		t.Errorf("without the other on the page: %v", got)
	}
}

func TestCalendarWordsOfFilms(t *testing.T) {
	w := newReadyWorld(t)
	ctx := t.Context()
	w.account("rd", "cred", "fp")
	ready, _ := w.readyFilm(1, "rd", "fp")
	job := func(n int64, j Job) core.RatingKey {
		k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(n), Profile: "HD"}, owner))
		if j.Kind != "" {
			j.KeepID = k.ID
			must(w.s.AddJob(ctx, j))
		}
		return k.TitleKey
	}
	want := map[core.RatingKey]CalendarWord{
		ready.TitleKey:            CalendarHere,
		job(2, Job{Kind: JobAdd}): CalendarComing,
		job(3, Job{Kind: JobAdd, Status: JobParked, Outcome: JobUnreleased, WaitUntil: w.clock.db.Add(time.Hour)}): CalendarUnreleased,
		job(4, Job{Kind: JobAdd, Status: JobParked, Outcome: JobNoRelease, WaitUntil: w.clock.db.Add(time.Hour)}):  CalendarMissing,
		core.MovieKey(5): "",
	}
	left := job(6, Job{})
	w.exec(`UPDATE keep_reasons SET reason='left' WHERE keep_id=(SELECT id FROM keep_titles WHERE title_key=?)`, left)
	want[left] = ""
	entries := []CalendarEntry{}
	for key := range want {
		entries = append(entries, CalendarEntry{Key: key})
	}
	s := Service{Store: w.s, Configured: w.configured}
	got := must(s.CalendarWords(ctx, Principal{Owner: true}, entries))
	for key, word := range want {
		if got[key] != word {
			t.Errorf("film %d is %q, want %q", key, got[key], word)
		}
	}
}

// A copy on Usenet is here also while the other providers that are set up now were not asked
// for it yet: Play goes on with it.
func TestCalendarWordAfterOtherProviders(t *testing.T) {
	p := newPosts(t)
	nameTables(t, p.db)
	_, films := p.keep("s", "a.mkv")
	for set, want := range map[string]CalendarWord{"s": CalendarHere, "o": CalendarHere, "": CalendarMissing} {
		s := Service{Store: p.s, Configured: func() map[string]string {
			if set == "" {
				return map[string]string{}
			}
			return map[string]string{UsenetProvider: set}
		}}
		if got := must(s.CalendarWords(t.Context(), Principal{Owner: true}, []CalendarEntry{{Key: films[0].TitleKey}})); got[films[0].TitleKey] != want {
			t.Errorf("on %q it is %q, want %q", set, got[films[0].TitleKey], want)
		}
	}
}

// The shows of a window and the rows of a page are looked up by an index, also with
// statistics from before anything was kept. The questions that begin at the
// catalogue's dates are held to theirs in internal/calendar.
func TestCalendarPlans(t *testing.T) {
	s, db, _ := newTestStore(t)
	exec := func(q string, args ...any) { t.Helper(); must(db.ExecContext(t.Context(), q, args...)) }
	const series = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000) "
	exec(`ANALYZE`)
	// 500 shows of 40 episodes, one episode a second, among 19,500 other titles.
	exec(series + `INSERT INTO keep_titles(id,title_key,scope,created_at,updated_at) SELECT i,i,CASE WHEN i<=500 THEN 'show' ELSE 'title' END,0,0 FROM n`)
	exec(`INSERT INTO keep_reasons(keep_id,reason,created_at) SELECT id,'owner',0 FROM keep_titles`)
	exec(series + `INSERT INTO keep_members(show_id,title_key,season,episode,airs_at,dated) SELECT 1+i%500,i,1,1+i/500,i*1000,1 FROM n`)
	plans := []planRow{
		{"shows of a window", "keep_members_airs", calendarShowsSQL, []any{100000, 200000}},
		{"rows of a page", map[bool]string{true: "keep_members_pkey", false: "sqlite_autoindex_keep_members_1"}[store.DialectOf(db) == store.Postgres], calendarMembersSQL(2), []any{2, 1, 3, 2}},
	}
	if store.DialectOf(db) == store.SQLite {
		checkPlans(t, s, plans)
	}
	exec(`ANALYZE`)
	checkPlans(t, s, plans)
}

// Before the index is built the calendar knows nothing of Keep.
func TestCalendarBeforeTheUpgrade(t *testing.T) {
	w := calendarShowWorld(t, Policy{All: true}, 1)
	w.pass(8)
	w.exec(`DELETE FROM schema_migrations WHERE component='keep' AND version=?`, calendarStep)
	appliedSteps.Clear()
	t.Cleanup(appliedSteps.Clear)
	if got := must(w.s.CalendarTitles(context.Background(), time.Unix(0, 0), testEpoch.AddDate(9, 0, 0))); got.Any {
		t.Error("titles before the step")
	}
	w.expect("before the step", map[core.RatingKey]CalendarWord{sxe(1, 1): ""})
}

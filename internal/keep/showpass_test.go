package keep

import (
	"context"
	"database/sql"
	"encoding/json"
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

// showWorld is a kept show and the catalogue's list of its episodes.
type showWorld struct {
	t     *testing.T
	s     *Store
	db    *sql.DB
	clock *testClock
	show  Keep
	list  core.EpisodeList
	// reading runs while the catalogue is read, once.
	reading func()
	// layout changes what the comparison reads of the catalogue.
	layout func(*Layout)
	// failing is the catalogue's answer instead of the list.
	failing error
	// unproven are the episodes, by their TMDB ids, whose id at the other provider
	// nobody can tell.
	unproven map[int64]bool
	// compared counts how often the show was compared with the catalogue.
	compared int
}

const showNumber = 9

// keeper is the person who keeps a showWorld's show.
var keeper = Principal{ID: 1, Owner: true}

func sxe(season, n int) core.RatingKey { return core.EpisodeKey(showNumber, season, n) }

// newShowWorld keeps a show whose seasons have so many episodes, all out for
// long, with ids of their own.
func newShowWorld(t *testing.T, p Policy, seasons ...int) *showWorld {
	t.Helper()
	s, db, clock := newTestStore(t)
	w := &showWorld{t: t, s: s, db: db, clock: clock}
	w.list = core.EpisodeList{Show: core.ShowKey(showNumber), Listed: true}
	for i, n := range seasons {
		for e := 1; e <= n; e++ {
			w.list.Episodes = append(w.list.Episodes, core.ListedEpisode{Key: sxe(i+1, e), Season: i + 1, Episode: e,
				IDs: core.IDs{TMDB: int64(1000*(i+1) + e)}, AirDate: day(1).AddDate(i, 0, e)})
		}
		w.list.Seasons = append(w.list.Seasons, core.ListedSeason{Season: i + 1, Count: n, Whole: true})
	}
	w.show = must(s.Add(t.Context(), Keep{TitleKey: w.list.Show, Scope: ScopeShow, Profile: "HD",
		Monitor: must(json.Marshal(ShowPolicy{Policy: p, Feeds: true, Auto: true}))}, keeper.reason()))
	check(t, s.LookAt(t.Context(), w.list.Show))
	return w
}

func (w *showWorld) episodes(_ context.Context, key core.RatingKey) (core.EpisodeList, error) {
	if key != w.show.TitleKey {
		w.t.Errorf("asked for show %d", key)
	}
	if f := w.reading; f != nil {
		w.reading = nil
		f()
	}
	l := w.list
	l.Episodes, l.Same = slices.Clone(l.Episodes), w.same()
	return l, w.failing
}

// same are the episodes of the other provider's order that are some of today's: one
// has 8000 more for its id at TVDB than at TMDB, if it does not say both. One that is
// in today's list twice is not told.
func (w *showWorld) same() (out []core.SameEpisode) {
	at := map[Story]core.SameEpisode{}
	for _, e := range w.list.Episodes {
		tmdb, tvdb := e.IDs.TMDB, e.IDs.TVDB
		if tmdb == 0 && tvdb != 0 {
			tmdb = tvdb - 8000
		} else if tvdb == 0 && tmdb != 0 {
			tvdb = tmdb + 8000
		}
		if tmdb == 0 || w.unproven[tmdb] {
			continue
		}
		for _, who := range []Story{{By: core.MetadataTMDB, ID: tmdb}, {By: core.MetadataTVDB, ID: tvdb}} {
			if who.By == w.list.Order.Normalized().Source {
				continue
			}
			is := core.SameEpisode{By: who.By, ID: who.ID, Is: tmdb, Key: e.Key}
			if who.By == core.MetadataTMDB {
				is.Is = tvdb
			}
			if _, twice := at[who]; twice {
				is.Key = 0
			}
			at[who] = is
		}
	}
	for _, is := range at {
		if is.Key != 0 {
			out = append(out, is)
		}
	}
	return out
}

// pass makes passes of the given size until one is done.
func (w *showWorld) pass(pages int) {
	w.t.Helper()
	plain := func(ctx context.Context, key core.RatingKey) (core.EpisodeList, error) {
		l, err := w.episodes(ctx, key)
		l.Same = nil // as the runner's list: only the comparison says it
		return l, err
	}
	for range 200 {
		_, done, err := w.follower().ReconcileShow(w.t.Context(), w.show.ID, plain, pages)
		if err != nil {
			w.t.Fatal(err)
		}
		if done {
			return
		}
	}
	w.t.Fatal("the pass does not end")
}

func (w *showWorld) exec(query string, args ...any) {
	w.t.Helper()
	must(w.db.ExecContext(w.t.Context(), query, args...))
}

// edit changes the policy, as a person does.
func (w *showWorld) edit(p Policy, narrowed string) {
	w.t.Helper()
	w.exec(`UPDATE keep_titles SET monitor=?,narrowed=CASE WHEN narrowed='' THEN ? ELSE narrowed END,revision=revision+1,looks=looks+1,look_at=0 WHERE id=?`,
		string(must(json.Marshal(ShowPolicy{Policy: p}))), narrowed, w.show.ID)
}

// choose says for the episode at key now that it is on or off, as a person does.
func (w *showWorld) choose(key core.RatingKey, choice string) {
	w.t.Helper()
	must(Service{Store: w.s}.ChooseEpisode(w.t.Context(), actor(2, "sources.manage"), w.show.TitleKey, key, "", choice == choiceOn))
}

// stop takes the last person's reason off the show.
func (w *showWorld) stop() {
	w.t.Helper()
	w.exec(`DELETE FROM keep_reasons WHERE keep_id=?`, w.show.ID)
	w.exec(`UPDATE keep_titles SET revision=revision+1,looks=looks+1,look_at=0 WHERE id=?`, w.show.ID)
}

// at is the listed episode with a key.
func (w *showWorld) at(key core.RatingKey) *core.ListedEpisode {
	w.t.Helper()
	for i := range w.list.Episodes {
		if w.list.Episodes[i].Key == key {
			return &w.list.Episodes[i]
		}
	}
	w.t.Fatal("no episode", key)
	return nil
}

func (w *showWorld) find(key core.RatingKey) Keep {
	w.t.Helper()
	return must(w.s.Find(w.t.Context(), key, ScopeTitle, AutoSlot))
}

func (w *showWorld) members() map[core.RatingKey]memberRow {
	w.t.Helper()
	out := map[core.RatingKey]memberRow{}
	check(w.t, w.s.readMembers(w.t.Context(), out, w.show.ID, ``))
	return out
}

// hold binds a copy to a kept episode.
func (w *showWorld) hold(keys ...core.RatingKey) {
	w.t.Helper()
	for _, key := range keys {
		k := w.find(key)
		h := must(w.s.PutHold(w.t.Context(), Hold{Protocol: "torrent", ContentKey: hashOf(int(key % 1e9))}))
		check(w.t, w.s.Bind(w.t.Context(), Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: key, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f"}))
	}
}

// byTheShow are the episodes that have the show as a reason, in key order, as
// "s1e2".
func (w *showWorld) byTheShow() string {
	w.t.Helper()
	var out []string
	check(w.t, w.s.each(w.t.Context(), `SELECT title_key FROM keep_titles WHERE id IN (`+showEpisodesSQL+`) ORDER BY title_key`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		out = append(out, fmt.Sprintf("s%de%d", key.Season(), key.Episode()))
		return err
	}, fmt.Sprint(w.show.ID)))
	return strings.Join(out, " ")
}

func (w *showWorld) wants(name, want string) {
	w.t.Helper()
	if got := w.byTheShow(); got != want {
		w.t.Errorf("%s: kept for the show\n%s, want\n%s", name, got, want)
	}
}

func (w *showWorld) lookAt() (at int64, narrowed string) {
	w.t.Helper()
	var due sql.NullInt64
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT look_at,narrowed FROM keep_titles WHERE id=?`, w.show.ID).Scan(&due, &narrowed))
	return due.Int64, narrowed
}

// all is every row a pass can write, but for the time of the next look.
func (w *showWorld) all() string {
	w.t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT title_key,scope,slot,profile,monitor,narrowed,order_by,revision FROM keep_titles ORDER BY scope,title_key`,
		`SELECT k.title_key,r.reason,r.source FROM keep_reasons r JOIN keep_titles k ON k.id=r.keep_id ORDER BY 1,2,3`,
		`SELECT b.title_key,b.story,COALESCE(h.content_key,''),b.revision,b.job_need FROM keep_bindings b LEFT JOIN keep_holds h ON h.id=b.hold_id ORDER BY 1`,
		`SELECT title_key,status,revision FROM keep_jobs ORDER BY id`,
		`SELECT content_key FROM keep_holds ORDER BY 1`,
		`SELECT ` + memberColumns + ` FROM keep_members ORDER BY 1`,
		`SELECT episode,choice FROM keep_show_choices ORDER BY 1`,
		`SELECT title_key,event,result,COUNT(*) FROM keep_history GROUP BY 1,2,3 ORDER BY 1,2,3`,
	} {
		check(w.t, w.s.each(w.t.Context(), q, func(rows *sql.Rows) error {
			cols, err := rows.Columns()
			if err != nil {
				return err
			}
			v, p := make([]any, len(cols)), make([]any, len(cols))
			for i := range v {
				p[i] = &v[i]
			}
			err = rows.Scan(p...)
			fmt.Fprintln(&b, v...)
			return err
		}))
	}
	return b.String()
}

// A first pass writes every episode down and keeps those that are out, without
// a job; the show is looked at again when the next one airs, at the latest a
// day later. A pass that finds nothing to do writes nothing.
func TestReconcileNewShow(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3, 4)
	ctx := t.Context()
	w.at(sxe(2, 3)).AirDate = w.clock.db.Add(5 * time.Hour)
	w.at(sxe(2, 4)).AirDate = w.clock.db.Add(40 * time.Hour)
	w.list.Episodes = append([]core.ListedEpisode{{Key: sxe(0, 1), Season: 0, Episode: 1, AirDate: day(1)}}, w.list.Episodes...)
	w.pass(20)
	w.wants("first", "s1e1 s1e2 s1e3 s2e1 s2e2")
	if at, _ := w.lookAt(); at != ms(w.clock.db.Add(5*time.Hour)) {
		t.Errorf("looks again at %v", fromMS(at))
	}
	members := w.members()
	if last := members[sxe(2, 4)]; len(members) != 8 || last.id != "tmdb:2004" || !last.dated || last.season != 2 || last.episode != 4 {
		t.Errorf("members %+v", members)
	}
	k := w.find(sxe(1, 1))
	if k.Profile != "HD" || len(must(w.s.Jobs(ctx, k.ID))) != 0 || len(must(w.s.Bindings(ctx, k.ID))) != 1 {
		t.Errorf("kept as %+v", k)
	}
	wantSaid(t, w.s, sxe(1, 1), "kept monitor")

	before := w.all()
	w.pass(20)
	if after := w.all(); after != before {
		t.Errorf("a second pass wrote\n%s\nover\n%s", after, before)
	}
	w.clock.db = w.clock.db.Add(5 * time.Hour)
	if due := must(w.s.DueShows(ctx, 5)); !slices.Equal(due, []int64{w.show.ID}) {
		t.Fatalf("due %v", due)
	}
	w.pass(20)
	w.wants("aired", "s1e1 s1e2 s1e3 s2e1 s2e2 s2e3")
	if at, _ := w.lookAt(); at != ms(w.clock.db.Add(24*time.Hour)) || len(must(w.s.DueShows(ctx, 5))) != 0 || !must(w.s.NextShowLook(ctx)).Equal(fromMS(at)) {
		t.Errorf("looks again at %v", fromMS(at))
	}
}

// Wherever a pass is cut, before a page's commit or right after it, the next
// one finishes it: the same is left as by a pass that was not cut. So it is
// for a new show, an edit with every kind of change, and a stop.
func TestReconcileCutAnywhere(t *testing.T) {
	cut := errors.New("cut")
	stages := []struct {
		name   string
		change func(*showWorld)
	}{
		{"a new show", func(*showWorld) {}},
		{"an edit", func(w *showWorld) {
			ctx := w.t.Context()
			w.hold(sxe(1, 1), sxe(2, 1), sxe(2, 2), sxe(3, 1))
			must(w.s.Add(ctx, Keep{TitleKey: sxe(2, 3), Profile: "HD"}, owner))
			must(w.s.AddJob(ctx, Job{KeepID: w.find(sxe(3, 1)).ID, Kind: JobAdd}))
			// Season 3 goes; 3x01, held, by what the show wanted before.
			w.edit(Policy{Seasons: []int{1, 2}}, `{"seasons":"all","future":false}`)
			w.choose(sxe(1, 1), choiceOff)
			w.exec(`UPDATE keep_titles SET profile='4K' WHERE id=?`, w.show.ID)
			w.list.Episodes = slices.DeleteFunc(w.list.Episodes, func(e core.ListedEpisode) bool { return e.Key == sxe(2, 70) })
			a, b := w.at(sxe(2, 68)), w.at(sxe(2, 69))
			a.IDs, b.IDs = b.IDs, a.IDs
			w.choose(sxe(2, 69), choiceOff)
		}},
		{"another order", func(w *showWorld) {
			w.list.Order.Source = core.MetadataTVDB
			for i := range w.list.Episodes {
				w.list.Episodes[i].IDs.TVDB = 50000 + w.list.Episodes[i].IDs.TMDB
			}
			check(w.t, w.s.LookAt(w.t.Context(), w.show.TitleKey))
		}},
		{"a stop", func(w *showWorld) { w.stop() }},
	}
	run := func(cutAt int, after bool) (left []string, commits int) {
		w := newShowWorld(t, Policy{All: true}, 2, 70, 70)
		must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, 2), Profile: "SD"}, owner))
		for _, stage := range stages {
			stage.change(w)
			w.s.commit = func(tx *sql.Tx) error {
				commits++
				if commits != cutAt {
					return tx.Commit()
				}
				if after {
					check(t, tx.Commit())
				} else {
					check(t, tx.Rollback())
				}
				return cut
			}
			for done := false; !done; {
				var err error
				_, done, err = w.s.ReconcileShow(t.Context(), w.show.ID, w.episodes, 2)
				if err != nil && !errors.Is(err, cut) {
					t.Fatalf("cut %d: %v", cutAt, err)
				}
				done = done && err == nil // else it was put off
				if err != nil && must(w.s.readShow(t.Context(), w.show.ID)).gone {
					break // the last commit of the stop was made
				}
			}
			w.s.commit = nil
			left = append(left, w.all())
		}
		return left, commits
	}
	want, commits := run(0, false)
	if !strings.Contains(want[1], "4K") || !strings.Contains(want[2], "tvdb:52069") || strings.Count(want[3], "\n") < 5 {
		t.Fatalf("the stages leave\n%s", strings.Join(want, "\n---\n"))
	}
	if commits < 12 {
		t.Fatalf("only %d commits to cut at", commits)
	}
	for at := 1; at <= commits; at++ {
		for _, after := range []bool{false, true} {
			got, _ := run(at, after)
			for i := range stages {
				if got[i] != want[i] {
					t.Errorf("cut at commit %d (after it: %t), %s leaves\n%s\nwant\n%s", at, after, stages[i].name, got[i], want[i])
				}
			}
		}
	}
}

// A stop ends what only the show kept. An episode a person keeps as well goes
// on as it is, and so does its history.
func TestReconcileStop(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3)
	ctx := t.Context()
	own := must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 2), Profile: "4K"}, owner))
	w.pass(20)
	if k := w.find(sxe(1, 2)); k.ID != own.ID || k.Profile != "4K" || len(must(w.s.Reasons(ctx, k.ID))) != 2 {
		t.Fatalf("the person's own %+v", k)
	}
	w.hold(sxe(1, 1), sxe(1, 2))
	w.stop()
	w.pass(20)
	w.wants("stopped", "")
	if left := must(w.s.List(ctx)); len(left) != 1 || left[0].ID != own.ID || must(w.s.Bindings(ctx, own.ID))[0].HoldID == 0 {
		t.Fatalf("left %+v", left)
	}
	wantSaid(t, w.s, sxe(1, 1), "kept monitor", "stopped")
	wantSaid(t, w.s, sxe(1, 2), "kept owner", "kept monitor", "stopped still-kept")
	if n := len(w.members()); n != 0 {
		t.Errorf("%d members left", n)
	}
	// A pass for a show that is gone has nothing to do.
	w.pass(20)
}

// What was held leaves only by a person. A correction in the catalogue, and an
// edit that has nothing to do with the episode, leave it where it is; its own
// off, or an edit that takes away what the policy before it wanted, do not.
func TestReconcileKeepsWhatWasHeld(t *testing.T) {
	since := day(10).AddDate(1, 0, 0)
	p := Policy{Seasons: []int{2}, Future: true, Since: since}
	w := newShowWorld(t, p, 3, 3)
	for n := 1; n <= 3; n++ {
		w.at(sxe(1, n)).AirDate = since.AddDate(0, 0, n)
	}
	w.pass(20)
	w.wants("at first", "s1e1 s1e2 s1e3 s2e1 s2e2 s2e3")
	w.hold(sxe(1, 1), sxe(1, 3), sxe(2, 1), sxe(2, 2))
	for n := 1; n <= 3; n++ {
		w.at(sxe(1, n)).AirDate = since.AddDate(0, 0, -30) // it was an old season after all
	}
	check(t, w.s.LookAt(t.Context(), w.show.TitleKey))
	w.pass(20)
	w.wants("a corrected date", "s1e1 s1e3 s2e1 s2e2 s2e3") // 1x02 never had a copy
	w.edit(Policy{Seasons: []int{2, 3}, Future: true, Since: since}, "")
	w.pass(20)
	w.wants("widened", "s1e1 s1e3 s2e1 s2e2 s2e3")
	before := string(must(json.Marshal(ShowPolicy{Policy: Policy{Seasons: []int{2, 3}, Future: true, Since: since}})))
	w.edit(Policy{Seasons: []int{3}, Future: true, Since: since}, before)
	w.choose(sxe(2, 2), choiceOn)
	w.pass(20)
	w.wants("season 2 taken out", "s1e1 s1e3 s2e2")
	if _, narrowed := w.lookAt(); narrowed != "" {
		t.Errorf("%s is still in force", narrowed)
	}
	w.edit(Policy{Seasons: []int{3}, Future: true, Since: since.AddDate(1, 0, 0)}, before)
	w.pass(20)
	w.wants("new from later on", "s1e1 s1e3 s2e2")
	w.choose(sxe(1, 3), choiceOff)
	w.pass(20)
	w.wants("its own off", "s1e1 s2e2")
}

// Whoever wants only what is to come gets no episode that is out already, of which the
// catalogue has no date, also once a release of one is found. In a show that goes on
// nothing says that they are out before.
func TestReconcileNewOnlyWithoutDates(t *testing.T) {
	for ended, want := range map[bool]string{true: "", false: "s1e2 s2e1"} {
		w := newShowWorld(t, Policy{Future: true, Since: day(10).AddDate(1, 0, 0)}, 2, 1)
		w.list.Ended = ended
		w.at(sxe(1, 2)).AirDate, w.at(sxe(2, 1)).AirDate = time.Time{}, time.Time{}
		w.at(sxe(2, 1)).PlayableAt = day(20).AddDate(1, 0, 0)
		w.clock.db = day(25).AddDate(1, 0, 0)
		check(t, w.s.LookAt(t.Context(), w.show.TitleKey))
		w.pass(20)
		w.wants(fmt.Sprint("ended ", ended), want)
	}
}

// A narrowing does not wait for keeps that have not followed their episodes yet:
// it is asked of the episodes, wherever they are, and is in force no longer
// than for one pass.
func TestReconcileNarrowingWithMoves(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2, 2)
	w.pass(20)
	w.hold(sxe(1, 1), sxe(1, 2), sxe(2, 1))
	first := *w.at(sxe(1, 1))
	first.IDs.TMDB = 7777
	for n := 2; n > 0; n-- {
		e := w.at(sxe(1, n))
		e.Key, e.Episode = sxe(1, n+1), n+1
	}
	w.list.Episodes = append([]core.ListedEpisode{first}, w.list.Episodes...)
	w.list.Seasons[0].Count = 3
	check(t, w.s.LookAt(t.Context(), w.show.TitleKey))
	w.pass(20)
	w.wants("moved", "s1e1 s1e2 s2e1 s2e2")
	w.edit(Policy{Seasons: []int{2}}, `{"seasons":"all","future":false}`)
	w.pass(20)
	w.wants("season 1 taken out", "s2e1 s2e2")
	if at, narrowed := w.lookAt(); narrowed != "" || at != ms(w.clock.db.Add(showLookEvery)) {
		t.Fatalf("narrowed %q, looks again at %v", narrowed, fromMS(at))
	}
}

// An episode held but not wanted gets no more work: a job of it that is parked
// for good, and so never asks, ends too, unless a person keeps it as well.
func TestReconcileEndsWork(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2, 2)
	ctx := t.Context()
	w.pass(20)
	w.hold(sxe(1, 1), sxe(1, 2))
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 2), Profile: "HD"}, owner))
	var jobs []Job
	for n := 1; n <= 2; n++ {
		jobs = append(jobs, must(w.s.AddJob(ctx, Job{KeepID: w.find(sxe(1, n)).ID, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: ParkPermanent})))
	}
	w.edit(Policy{Seasons: []int{2}}, "") // as if the date had moved: no narrowing
	w.pass(20)
	w.wants("not wanted", "s1e1 s1e2 s2e1 s2e2")
	if a, b := must(w.s.Job(ctx, jobs[0].ID)), must(w.s.Job(ctx, jobs[1].ID)); a.Status != JobCancelled || b.Status != JobParked {
		t.Errorf("the show's alone %s, the person's %s", a.Status, b.Status)
	}
}

// Without the list of this very show only a stop takes effect. An edit waits
// for the list, and then takes away what it was to take away.
func TestReconcileWithoutTheList(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(*showWorld)
		again  time.Duration // for what is kept by the ids of the order before, sooner
	}{
		{"not in the catalogue", func(w *showWorld) { w.failing = core.ErrNotFound }, showLookEvery},
		{"nothing loaded in the order it is in now", func(w *showWorld) {
			w.list = core.EpisodeList{Show: w.show.TitleKey, Order: core.EpisodeOrder{Source: core.MetadataTVDB}}
		}, SecondLook},
		{"another show there", func(w *showWorld) {
			w.list = core.EpisodeList{Show: core.ShowKey(77), Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: 1, Whole: true}}, Episodes: []core.ListedEpisode{{Key: core.EpisodeKey(77, 1, 1), Season: 1, Episode: 1, AirDate: day(1)}}}
		}, showLookEvery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{All: true}, 2, 1)
			w.pass(20)
			w.hold(sxe(1, 1), sxe(2, 1))
			listed := w.list
			tc.break_(w)
			before := w.all()
			check(t, w.s.LookAt(t.Context(), w.show.TitleKey))
			w.pass(20)
			if at, _ := w.lookAt(); w.all() != before || at != ms(w.clock.db.Add(tc.again)) {
				t.Errorf("looks again at %v, left\n%s\nwant\n%s", fromMS(at), w.all(), before)
			}
			w.edit(Policy{Seasons: []int{2}}, `{"seasons":"all","future":false}`)
			w.pass(20)
			w.wants("edited", "s1e1 s1e2 s2e1")
			gone, failing := w.list, w.failing
			w.list, w.failing = listed, nil
			check(t, w.s.LookAt(t.Context(), w.show.TitleKey))
			w.pass(20)
			w.wants("the list is back", "s2e1")
			if _, narrowed := w.lookAt(); narrowed != "" {
				t.Errorf("%s is still in force", narrowed)
			}
			w.list, w.failing = gone, failing
			w.stop()
			w.pass(20)
			w.wants("stopped", "")
			if left := must(w.s.List(t.Context())); len(left) != 0 {
				t.Errorf("left %+v", left)
			}
		})
	}
	// Any other failure says nothing at all, and is tried again before long.
	w := newShowWorld(t, Policy{All: true}, 2)
	w.failing = errors.New("no answer")
	if used, done, err := w.s.ReconcileShow(t.Context(), w.show.ID, w.episodes, 20); used != 0 || !done || !errors.Is(err, w.failing) {
		t.Fatalf("%d pages, done %t, %v", used, done, err)
	}
	if at, _ := w.lookAt(); at != ms(w.clock.db.Add(ShowRetry)) || w.byTheShow() != "" {
		t.Errorf("looks again at %v", fromMS(at))
	}
	// But an edit made meanwhile is not put off.
	w.reading = func() { w.edit(Policy{Seasons: []int{1}}, "") }
	if _, done, err := w.s.ReconcileShow(t.Context(), w.show.ID, w.episodes, 20); done || !errors.Is(err, w.failing) {
		t.Fatalf("done %t, %v", done, err)
	}
	if at, _ := w.lookAt(); at != 0 {
		t.Errorf("looks again at %v", fromMS(at))
	}
}

// Whatever happens while the catalogue is read is not lost: an edit stops the
// pass before its first page, a look asked for leaves the show due, a copy
// that arrives stays, and a server that lost the lead writes nothing.
func TestReconcileWhileThingsChange(t *testing.T) {
	due := func(w *showWorld) bool {
		at, _ := w.lookAt()
		return at <= ms(w.clock.db)
	}
	once := func(w *showWorld) error {
		_, _, err := w.s.ReconcileShow(t.Context(), w.show.ID, w.episodes, 20)
		return err
	}
	w := newShowWorld(t, Policy{All: true}, 2, 2)
	w.reading = func() { w.edit(Policy{Seasons: []int{2}}, "") }
	if err := once(w); !errors.Is(err, ErrStale) || w.byTheShow() != "" || !due(w) {
		t.Errorf("an edit: %v, kept %q, due %t", err, w.byTheShow(), due(w))
	}
	w.pass(20)
	w.wants("after the edit", "s2e1 s2e2")

	w.reading = func() { check(t, w.s.LookAt(t.Context(), w.show.TitleKey)) }
	if err := once(w); !errors.Is(err, ErrStale) || !due(w) {
		t.Errorf("a look: %v, due %t", err, due(w))
	}
	w.pass(20)

	w.at(sxe(2, 1)).AirDate = time.Time{}
	w.edit(Policy{Future: true, Since: day(1).AddDate(20, 0, 0)}, "")
	// By an add that was settled before the edit.
	w.reading = func() { w.exec(`UPDATE keep_bindings SET ever_held=1 WHERE title_key=?`, sxe(2, 1)) }
	check(t, once(w))
	w.wants("a copy arrived", "s2e1")

	w.stop()
	w.reading = nil
	led := w.s
	w.s = led.AsLeader("gone", 7)
	if err := once(w); !errors.Is(err, ErrNotLeader) {
		t.Errorf("not the leader: %v", err)
	}
	w.s = led
	w.wants("not the leader", "s2e1")
}

// A person keeps the show again while its end is under way: the revision tells
// the pass, and what had gone already is kept anew.
func TestReconcileStopThenKeep(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, showPage+10)
	w.pass(20)
	w.stop()
	if _, done, err := w.s.ReconcileShow(t.Context(), w.show.ID, w.episodes, 1); err != nil || done {
		t.Fatalf("done %t, %v", done, err)
	}
	if n := len(must(w.s.readShowKeeps(t.Context(), w.show.ID))); n != 10 {
		t.Fatalf("%d left after one page", n)
	}
	w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,0)`, w.show.ID, owner.Reason, owner.Source)
	w.exec(`UPDATE keep_titles SET revision=revision+1,looks=looks+1,look_at=0 WHERE id=?`, w.show.ID)
	w.pass(20)
	if n := len(must(w.s.readShowKeeps(t.Context(), w.show.ID))); n != showPage+10 {
		t.Fatalf("%d kept again", n)
	}
}

// The show's profile goes to the episodes it alone keeps.
func TestReconcileProfile(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3)
	ctx := t.Context()
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 2), Profile: "SD"}, owner))
	w.pass(20)
	j := must(w.s.AddJob(ctx, Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
	w.exec(`UPDATE keep_titles SET profile='4K',revision=revision+1,looks=looks+1,look_at=0 WHERE id=?`, w.show.ID)
	w.pass(20)
	for n, want := range []string{"4K", "SD", "4K"} {
		if k := w.find(sxe(1, n+1)); k.Profile != want || (k.Revision == 2) != (want == "4K") {
			t.Errorf("episode %d %+v", n+1, k)
		}
	}
	released(t, w.s, "the profile", must(w.s.Job(ctx, j.ID)))

	// One a person takes up after the pass has read it stays as it is.
	own := w.find(sxe(1, 2))
	parked := must(w.s.AddJob(ctx, Job{KeepID: own.ID, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
	sh := w.read()
	ids := slices.Sorted(slices.Values([]int64{own.ID, w.find(sxe(1, 1)).ID}))
	check(t, w.s.showTx(ctx, sh, func(st *Store) error { return st.takeProfile(ctx, sh, ids) }))
	if k, got := w.find(sxe(1, 2)), must(w.s.Job(ctx, parked.ID)); k.Profile != "SD" || k.Revision != own.Revision || got.Park != ParkPermanent {
		t.Errorf("a person's own %+v, its job %+v", k, got)
	}
}

// The episodes of a show an older server ended are let go by their reason.
func TestReconcileLostShow(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3)
	ctx := t.Context()
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 2), Profile: "HD"}, owner))
	w.pass(20)
	if lost := must(w.s.LostShows(ctx)); len(lost) != 0 {
		t.Fatalf("lost %v", lost)
	}
	w.exec(`DELETE FROM keep_titles WHERE id=?`, w.show.ID)
	if lost := must(w.s.LostShows(ctx)); !slices.Equal(lost, []int64{w.show.ID}) {
		t.Fatalf("lost %v", lost)
	}
	w.pass(1)
	w.wants("let go", "")
	if left := must(w.s.List(ctx)); len(left) != 1 || left[0].TitleKey != sxe(1, 2) || len(must(w.s.LostShows(ctx))) != 0 {
		t.Fatalf("left %+v", left)
	}
}

// planned names what a plan does, for the tables below.
func planned(p showPlan) string {
	var out []string
	add := func(what string, keys ...core.RatingKey) {
		for _, k := range keys {
			out = append(out, fmt.Sprintf("%s s%de%d", what, k.Season(), k.Episode()))
		}
	}
	ids := func(what string, ids []int64) {
		for _, id := range ids {
			out = append(out, fmt.Sprintf("%s %d", what, id))
		}
	}
	for _, r := range p.rows {
		add("write", r.key)
	}
	add("drop", p.drops...)
	for _, from := range slices.Sorted(maps.Keys(p.renamed)) {
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s is %s %s", from, p.renamed[from], p.said[from].choice)))
	}
	for _, r := range p.attach {
		add("keep", r.key)
	}
	ids("end", p.end)
	ids("end-unheld", p.endUnheld)
	ids("profile", p.profile)
	return strings.Join(out, "; ")
}

// Each keep is judged by the episode it is about, each episode by whether a keep
// is about it, and a choice goes with its episode.
func TestPlanShowEpisodes(t *testing.T) {
	now := day(28)
	listed := func(n int, tmdb int64) core.ListedEpisode {
		return core.ListedEpisode{Key: sxe(1, n), Season: 1, Episode: n, IDs: core.IDs{TMDB: tmdb}, AirDate: day(1)}
	}
	// tvdb is an episode as the other provider numbers it.
	tvdb := func(n int, id int64) core.ListedEpisode {
		e := listed(n, 100+int64(n))
		e.IDs.TVDB = id
		return e
	}
	list := func(episodes ...core.ListedEpisode) []core.ListedEpisode { return episodes }
	row := func(n int, id string) memberRow {
		return memberRow{key: sxe(1, n), id: id, season: 1, episode: n, airsAt: ms(day(1)), dated: true}
	}
	rows := func(ids ...int64) (out []memberRow) {
		for i, id := range ids {
			out = append(out, row(i+1, fmt.Sprintf("tmdb:%d", id)))
		}
		return out
	}
	empty := func(id int64, n int, about string) showKeep {
		return showKeep{id: id, key: sxe(1, n), profile: "HD", about: parseStory(about, "")}
	}
	held := func(id int64, n int, about string) showKeep {
		k := empty(id, n, about)
		k.held = true
		return k
	}
	was := func(rows []memberRow, more ...memberRow) []memberRow { return append(rows, more...) }
	off := func(who ...string) map[string]saying {
		out := map[string]saying{}
		for _, one := range who {
			out[one] = saying{choice: choiceOff}
		}
		return out
	}
	number := func(n int) string { return keyed(sxe(1, n)) }
	narrow := func(before Policy) func(*showRow, *core.EpisodeList) {
		return func(sh *showRow, _ *core.EpisodeList) { sh.policy.Policy, sh.narrowed = Policy{}, &before }
	}
	whole, half := []core.ListedSeason{{Season: 1, Count: 2, Whole: true}}, []core.ListedSeason{{Season: 1, Count: 9}}
	type said = map[string]saying
	type keeps = []showKeep
	first := Policy{Seasons: []int{1}}
	unproven := func(_ *showRow, l *core.EpisodeList) { l.Same = []core.SameEpisode{} }
	for _, tc := range []struct {
		name     string
		episodes []core.ListedEpisode
		seasons  []core.ListedSeason
		stored   []memberRow
		said     said
		keeps    keeps
		want     string
		change   func(*showRow, *core.EpisodeList)
	}{
		{"gone, held", list(listed(1, 101)), whole, rows(101, 102), nil, keeps{held(11, 1, "tmdb:101"), held(12, 2, "tmdb:102")}, "drop s1e2", nil},
		{"gone, never held", list(listed(1, 101)), whole, rows(101, 102), nil, keeps{held(11, 1, "tmdb:101"), empty(12, 2, "tmdb:102")}, "drop s1e2; end-unheld 12", nil},
		{"gone, held and off", list(listed(1, 101)), whole, rows(101, 102), off("tmdb:102"), keeps{held(12, 2, "tmdb:102")}, "drop s1e2; keep s1e1", nil},
		{"missing from a season that is not all there", list(listed(1, 101)), half, rows(101, 102), nil, keeps{held(11, 1, "tmdb:101"), empty(12, 2, "tmdb:102")}, "", nil},
		{"at another number of a season that is not all there", list(listed(1, 101), listed(3, 102)), half, rows(101, 102), nil, nil, "write s1e3; drop s1e2; keep s1e1; keep s1e3", nil},
		{"its season gone from the list", nil, nil, rows(101), nil, keeps{held(11, 1, "tmdb:101")}, "drop s1e1", nil},
		{"its season gone, the list not all there", nil, nil, rows(101), nil, keeps{empty(11, 1, "tmdb:101")}, "", func(_ *showRow, l *core.EpisodeList) { l.Listed = false }},
		{"back again", list(listed(1, 101), listed(2, 102)), whole, rows(101), off("tmdb:102"), keeps{held(11, 1, "tmdb:101")}, "write s1e2", nil},

		{"two change places, one off, none kept", list(listed(1, 102), listed(2, 101)), whole, rows(101, 102), off("tmdb:101"), nil, "write s1e1; write s1e2; keep s1e1", nil},
		{"two change places, one off, the other's keep behind", list(listed(1, 102), listed(2, 101)), whole, rows(101, 102), off("tmdb:102"), keeps{held(11, 1, "tmdb:101")}, "write s1e1; write s1e2", nil},
		{"and its keep has followed", list(listed(1, 102), listed(2, 101)), whole, rows(101, 102), off("tmdb:102"), keeps{held(11, 2, "tmdb:101")}, "write s1e1; write s1e2", nil},
		{"two change places, both keeps behind", list(listed(1, 102), listed(2, 101)), whole, rows(101, 102), nil, keeps{held(11, 1, "tmdb:101"), held(12, 2, "tmdb:102")}, "write s1e1; write s1e2", nil},
		{"a new one in front of keeps that are behind", list(listed(1, 100), listed(2, 101), listed(3, 102)), whole, rows(101, 102), nil, keeps{held(11, 1, "tmdb:101"), held(12, 2, "tmdb:102")}, "write s1e1; write s1e2; write s1e3", nil},
		{"and they have followed", list(listed(1, 100), listed(2, 101), listed(3, 102)), whole, rows(101, 102), nil, keeps{held(11, 2, "tmdb:101"), held(12, 3, "tmdb:102")}, "write s1e1; write s1e2; write s1e3; keep s1e1", nil},
		{"a new one in front, the last one gone", list(listed(1, 100), listed(2, 101)), whole, rows(101, 102), nil, keeps{held(11, 1, "tmdb:101"), empty(12, 2, "tmdb:102")}, "write s1e1; write s1e2; end-unheld 12", nil},
		{"another one at its number", list(listed(1, 999)), whole, rows(101), off("tmdb:101"), nil, "write s1e1; keep s1e1", nil},
		{"another one at its number, never held", list(listed(1, 999)), whole, rows(101), nil, keeps{empty(11, 1, "tmdb:101")}, "write s1e1; keep s1e1; end-unheld 11", nil},
		{"twice in the list", list(listed(1, 101), listed(2, 101)), whole, nil, nil, nil, "write s1e1; write s1e2; keep s1e1", nil},
		{"twice, kept at the second place", list(listed(1, 101), listed(2, 101)), whole, nil, nil, keeps{held(11, 2, "tmdb:101")}, "write s1e1; write s1e2", nil},

		{"its id not known this time", list(listed(1, 0)), whole, rows(101), off("tmdb:101"), nil, "", nil},
		{"its id known at last", list(listed(1, 101)), whole, was(nil, row(1, "")), off(number(1)), nil, "write s1e1; #n1 is tmdb:101 off", nil},
		{"nobody knows an id", list(listed(1, 0), listed(2, 0)), whole, was(nil, row(1, ""), row(2, "")), off(number(1)), keeps{held(11, 1, ""), empty(12, 2, "")}, "", nil},
		{"nobody knows an id, never held", list(listed(1, 0), listed(2, 0)), whole, was(nil, row(1, ""), row(2, "")), off(number(1)), keeps{empty(11, 1, ""), held(12, 2, "")}, "end-unheld 11", nil},
		{"nobody knows an id, its season taken out", list(listed(1, 0)), whole, was(nil, row(1, "")), nil, keeps{held(11, 1, "")}, "", narrow(first)},
		{"kept under the number of one without an id that is off", list(listed(1, 101), listed(2, 0)), whole, was(rows(101), row(2, "")), off(number(2)), keeps{held(11, 2, "tmdb:101")}, "", nil},

		{"no story, the one there off", list(listed(1, 101)), whole, rows(101), off("tmdb:101"), keeps{held(11, 1, ""), empty(12, 1, "")}, "end-unheld 12", nil},
		{"no story, its season taken out", list(listed(1, 101)), whole, rows(101), nil, keeps{held(11, 1, "")}, "", narrow(first)},
		{"its season taken out", list(listed(1, 101)), whole, rows(101), nil, keeps{held(11, 1, "tmdb:101")}, "end 11", narrow(first)},
		{"twice, its season taken out", list(listed(1, 101), listed(2, 101)), whole, rows(101), nil, keeps{held(11, 1, "tmdb:101")}, "write s1e2", narrow(first)},
		{"of the former order, its season taken out", list(listed(1, 101)), whole, rows(101), nil, keeps{held(11, 1, "tvdb:21")}, "", narrow(first)},
		{"of the former order, off", list(listed(1, 101)), whole, rows(101), off("tvdb:21"), keeps{held(11, 1, "tvdb:21")}, "", nil},
		{"no story, stopped before", list(listed(1, 101)), whole, rows(101), nil, keeps{held(11, 1, "")}, "end 11", func(sh *showRow, _ *core.EpisodeList) { sh.policy.Policy, sh.anew = Policy{}, true }},

		{"another order, off", list(tvdb(1, 21)), whole, rows(101), off("tmdb:101"), nil, "write s1e1; tmdb:101 is tvdb:21 off", nil},
		{"another order, kept", list(tvdb(1, 21)), whole, rows(101), nil, keeps{held(11, 1, "tmdb:101")}, "write s1e1; tmdb:101 is tvdb:21", nil},
		{"another order, moved before", list(tvdb(1, 21), tvdb(2, 22)), whole, rows(102, 101), off("tmdb:102"), keeps{held(11, 1, "tmdb:101")}, "write s1e1; write s1e2; tmdb:101 is tvdb:21; tmdb:102 is tvdb:22 off", nil},
		{"another order, a part of it", list(tvdb(1, 21)), half, rows(101, 102), nil, keeps{held(11, 1, "tmdb:101"), empty(12, 2, "tmdb:102")}, "write s1e1; tmdb:101 is tvdb:21", nil},
		{"and the rest", list(tvdb(1, 21), tvdb(2, 22)), whole, was(nil, row(1, "tvdb:21"), row(2, "tmdb:102")), off("tmdb:102"), keeps{held(11, 1, "tvdb:21"), held(12, 2, "tmdb:102")}, "write s1e2; tmdb:101 is tvdb:21; tmdb:102 is tvdb:22 off", nil},
		{"another order, all of it without one", list(tvdb(1, 21)), whole, rows(101, 102), nil, keeps{held(11, 1, "tmdb:101"), empty(12, 2, "tmdb:102")}, "write s1e1; drop s1e2; tmdb:101 is tvdb:21; end-unheld 12", nil},
		{"another order, a former row without an id", list(tvdb(1, 21)), half, was(rows(101), row(2, "")), nil, nil, "write s1e1; drop s1e2; tmdb:101 is tvdb:21; keep s1e1", nil},
		{"another order, a former special", list(tvdb(1, 21)), whole, was(rows(101), memberRow{key: sxe(0, 1), id: "tmdb:5"}), nil, nil, "write s1e1; tmdb:101 is tvdb:21; keep s1e1", nil},
		{"an order without ids", list(listed(1, 101), listed(2, 102)), whole, rows(101, 102), off("tmdb:102"), keeps{held(11, 1, "tmdb:101"), held(12, 2, "tmdb:102")}, "write s1e1; write s1e2",
			func(_ *showRow, l *core.EpisodeList) { l.Order.Source = "plugin" }},
		// The key alone is no proof: what was said and is kept stays with who it was for.
		{"another order, off, unproven", list(tvdb(1, 21)), whole, rows(101), off("tmdb:101"), nil, "write s1e1; keep s1e1", unproven},
		{"another order, held, unproven", list(tvdb(1, 21)), whole, rows(101), nil, keeps{held(11, 1, "tmdb:101")}, "write s1e1", unproven},
		{"another order, never held, unproven", list(tvdb(1, 21)), whole, rows(101), nil, keeps{empty(11, 1, "tmdb:101")}, "write s1e1; keep s1e1; end-unheld 11", unproven},
		{"another order, never held, unproven as yet", list(tvdb(1, 21)), half, rows(101), nil, keeps{empty(11, 1, "tmdb:101")}, "write s1e1", unproven},
		{"another order, proven after a pass", list(tvdb(1, 21)), whole, was(nil, row(1, "tvdb:21")), off("tmdb:101"), keeps{held(11, 1, "tmdb:101")}, "tmdb:101 is tvdb:21 off", nil},
	} {
		sh := showRow{id: 1, profile: "HD", kept: true, by: core.MetadataTMDB, policy: ShowPolicy{Policy: Policy{All: true}}}
		today := &core.EpisodeList{Listed: true, Seasons: tc.seasons, Episodes: tc.episodes}
		if slices.ContainsFunc(tc.episodes, func(e core.ListedEpisode) bool { return e.IDs.TVDB != 0 }) {
			today.Order.Source = core.MetadataTVDB
		}
		if tc.change != nil {
			tc.change(&sh, today)
		}
		if order := today.Order.Normalized().Source; order != core.MetadataTMDB && today.Same == nil {
			for _, e := range tc.episodes {
				today.Same = append(today.Same, core.SameEpisode{By: core.MetadataTMDB, ID: e.IDs.TMDB, Is: e.IDs.TVDB, Key: e.Key})
			}
		}
		stored := map[core.RatingKey]memberRow{}
		for _, r := range tc.stored {
			stored[r.key] = r
		}
		got := planned(planShow(sh, today, stored, tc.said, tc.keeps, now))
		if got = strings.NewReplacer(number(1), "#n1", number(2), "#n2").Replace(got); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
}

// Finding the next look and what is due reads the index of the looks alone.
func TestShowLookPlans(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	deepHistory(t, s)
	for n := 1; n <= 40; n++ {
		keptShow(t, s, int64(n))
	}
	must(db.ExecContext(ctx, `UPDATE keep_titles SET look_at=id WHERE scope='show'`))
	must(db.ExecContext(ctx, `ANALYZE keep_titles`))
	checkPlans(t, s, []planRow{
		{"next look in order", "keep_titles_look", nextLookSQL, nil},
		{"due shows", "keep_titles_look", dueShowsSQL + limit(20), []any{20}},
		{"every kept show", "keep_titles_look", keptShowsSQL, nil},
		{"a show's keeps", "keep_reasons_show", showKeepsSQL, []any{"7"}},
		{"one episode of a show", "keep_members_id", `SELECT ` + memberColumns + ` FROM keep_members WHERE show_id=? AND external_id IN (?)`, []any{7, "tmdb:101"}},
	})
	for _, m := range store.MigrationScripts(map[string]int{"keep": showPassStep - 1}) {
		if m.Component == "keep" && m.Version == showPassStep && (len(m.Statements) != 8 || len(m.Postgres) != 8) {
			t.Errorf("before listening %d and %d statements", len(m.Statements), len(m.Postgres))
		}
	}
}

// What a show keeps is found from its list, and the keep of a binding by its id, also
// with statistics that were made before anything was kept for a show.
func TestShowKeepsPlanWithOldStatistics(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("PostgreSQL keeps its statistics itself")
	}
	keptShow(t, s, 1)
	must(db.ExecContext(t.Context(), `INSERT INTO keep_members(show_id,title_key,season,episode) SELECT id,1,1,1 FROM keep_titles`))
	must(db.ExecContext(t.Context(), `ANALYZE`))
	for _, q := range []struct {
		tables, query string
		args          []any
	}{
		{"m k r b", `SELECT vu.id` + ofRowsSQL + inRowsWhere, []any{AutoSlot, ReasonMonitor, "1", 1}},
		{"m k r vu b", `SELECT vu.id` + ofRowsSQL + inRowsWhere, []any{AutoSlot, ReasonMonitor, "1", 1}},
		{"b k", `SELECT b.keep_id` + ofBindingsSQL + ` AND b.title_key IN (?,?)`, []any{AutoSlot, 1, 2}},
		{"b k", `SELECT b.keep_id` + ofBindingsSQL + ` AND b.story<>'' AND b.story IN (?,?)`, []any{AutoSlot, "tmdb:1", "tmdb:2"}},
	} {
		plan, at := explain(t, db, q.query, q.args), 0
		for table := range strings.FieldsSeq(q.tables) {
			next := strings.Index(plan, "SEARCH "+table+" ")
			if next < at {
				t.Fatalf("%q is not looked up in its turn:\n%s", table, plan)
			}
			at = next
		}
	}
}

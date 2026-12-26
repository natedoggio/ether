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

func TestAlertRow(t *testing.T) {
	at := time.UnixMilli(alertEvery.Milliseconds() * 1000)
	soon, past := ms(at)+1, ms(at)-1
	due := func(v int64) *alertRow { return &alertRow{due: v} }
	told := func(v int64) *alertRow { return &alertRow{told: true, due: v} }
	for _, tc := range []struct {
		name        string
		row         *alertRow
		there, held bool
		want        *alertRow
	}{
		{"nothing", nil, false, false, nil},
		{"new", nil, true, false, due(ms(at.Add(alertEvery)))},
		{"new, held back", nil, true, true, nil},
		{"stands", due(soon), true, false, due(soon)},
		{"due", due(past), true, false, due(past)},
		{"held back before it was told", due(past), true, true, nil},
		{"gone before it was told", due(soon), false, false, nil},
		{"told, stands", told(0), true, false, told(0)},
		{"told, held back", told(0), true, true, told(0)},
		{"told, goes", told(0), false, false, told(ms(at.Add(alertQuiet)))},
		{"told, still gone", told(soon), false, false, told(soon)},
		{"told, back in time", told(soon), true, false, told(0)},
		{"told, gone for good", told(past), false, false, nil},
		{"told, back too late", told(past), true, false, due(ms(at.Add(alertEvery)))},
	} {
		got := tc.row.after(tc.there, tc.held, at)
		if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
	for _, after := range []time.Duration{time.Millisecond, time.Minute, alertEvery - time.Millisecond} {
		if got := (*alertRow)(nil).after(true, false, at.Add(after)); got.due != ms(at.Add(2*alertEvery)) {
			t.Errorf("%v after a mark: due %v", after, fromMS(got.due))
		}
	}
}

// ownerOf is a household whose leader tells its owner what is due.
type ownerOf struct {
	*testing.T
	s          *Store
	clock      *testClock
	configured map[string]string
}

func newOwner(t *testing.T) *ownerOf {
	s, _, clock := newTestStore(t)
	clock.db = clock.db.Truncate(alertEvery).Add(time.Minute)
	return &ownerOf{t, s, clock, map[string]string{"p": "key"}}
}

func (o *ownerOf) due() []Alert {
	o.Helper()
	return must(o.s.DueAlerts(o.Context(), o.clock.db, o.configured))
}

func line(a Alert) string {
	out := fmt.Sprintf("%s%s%s %d", a.Kind, a.Provider, a.List, a.Count)
	if a.Refused > 0 {
		out += fmt.Sprintf(" refused %d", a.Refused)
	}
	for _, t := range a.First {
		out += fmt.Sprintf(" %s:%s+%d", t.Key, t.Need, t.More)
	}
	return out
}

// hears compares what the owner is told now, after d.
func (o *ownerOf) hears(what string, d time.Duration, want ...string) {
	o.Helper()
	o.clock.db = o.clock.db.Add(d)
	var got []string
	for _, a := range o.due() {
		check(o.T, o.s.TellAlert(o.Context(), a, func(context.Context, *sql.Tx) error { return nil }))
		got = append(got, line(a))
	}
	if !slices.Equal(got, want) {
		o.Errorf("%s: told %q, want %q", what, got, want)
	}
	if next := must(o.s.NextAlert(o.Context())); !next.IsZero() && !next.After(o.clock.db) {
		o.Errorf("%s: still due at %v", what, next)
	}
}

func (o *ownerOf) film(n int64) Keep {
	return must(o.s.Add(o.Context(), Keep{TitleKey: core.MovieKey(n)}, owner))
}

// ends has the title's job, a new one if it has none, end or wait with out.
func (o *ownerOf) ends(out JobOutcome, keeps ...Keep) {
	o.Helper()
	for _, k := range keeps {
		jobs := activeJobs(o.T, o.s, k)
		if len(jobs) == 0 {
			jobs = []Job{must(o.s.AddJob(o.Context(), Job{KeepID: k.ID, Kind: JobRetry}))}
		}
		j := jobs[0]
		j.Status, j.Outcome, j.WaitUntil = JobParked, out, o.clock.db.Add(48*time.Hour)
		j.SetAccountWait("", "", "", o.clock.db, time.Time{})
		if out == JobNone {
			j.Status, j.WaitUntil = JobDone, time.Time{}
		}
		must(o.s.UpdateJob(o.Context(), j))
	}
}

// waits has the titles wait for account fp until that is too long.
func (o *ownerOf) waits(fp string, keeps ...Keep) {
	o.Helper()
	for _, k := range keeps {
		o.ends(JobWaiting, k)
		j := activeJobs(o.T, o.s, k)[0]
		j.WaitingSince = o.clock.db.Add(-48 * time.Hour)
		j.SetAccountWait("p", fp, NeedAdd, o.clock.db, time.Time{})
		must(o.s.UpdateJob(o.Context(), j))
	}
}

func (o *ownerOf) exec(query string, args ...any) {
	o.Helper()
	must(o.s.pool.ExecContext(o.Context(), query, args...))
}

func (o *ownerOf) freeze(fp string) {
	o.Helper()
	o.exec(`INSERT INTO keep_account_freezes(account_fp,frozen_at,again_at) VALUES(?,?,?)`, fp, ms(o.clock.db), ms(o.clock.db))
}

func exhausted(keeps ...Keep) string {
	out := fmt.Sprintf("title %d", len(keeps))
	for _, k := range keeps[:min(len(keeps), alertNames)] {
		out += " " + k.TitleKey.String() + ":exhausted+0"
	}
	return out
}

// A title is told once, whoever leads and whatever its job tries in between,
// and again only a day after that was over.
func TestAlertOnce(t *testing.T) {
	o := newOwner(t)
	o.hears("nothing kept", 0)
	k := o.film(1)
	o.ends(JobExhausted, k)
	o.hears("just now", 0)
	o.hears("nine minutes", 9*time.Minute)
	o.ends(JobWaiting, k)
	o.hears("went by itself", time.Hour)
	o.ends(JobExhausted, k)
	o.hears("back", 0)
	o.hears("stands", 2*alertEvery, exhausted(k))
	o.hears("told already", time.Hour)
	o.s = o.clock.store(o.s.pool)
	o.hears("another leader", time.Hour)
	o.ends(JobWaiting, k)
	o.hears("gone", time.Hour)
	o.ends(JobSelectionStopped, k)
	o.hears("back as another need", time.Hour)
	o.ends(JobNone, k)
	o.hears("over", time.Hour)
	o.ends(JobExhausted, k)
	o.hears("a Retry fails within a day", alertQuiet-time.Hour)
	o.ends(JobNone, k)
	o.hears("over again", time.Hour)
	o.hears("a day later", alertQuiet)
	o.ends(JobExhausted, k)
	o.hears("new", 0)
	o.hears("told again", 2*alertEvery, exhausted(k))
}

// What comes in between two marks is one message; only what stood long enough is
// in it.
func TestAlertBurst(t *testing.T) {
	o := newOwner(t)
	var films []Keep
	for n := range int64(9) {
		films = append(films, o.film(n+1))
		o.ends(JobExhausted, films[n])
		o.hears("coming in", time.Minute)
	}
	late := o.film(20)
	o.hears("a mark, none stood long enough", 30*time.Second)
	o.ends(JobExhausted, late)
	o.hears("one more", 0)
	o.hears("a second before the next", alertEvery-31*time.Second)
	o.hears("the next mark", time.Second, exhausted(films...))
	o.hears("the one after", alertEvery, exhausted(late))
	o.hears("later", time.Hour)
}

// A show is one thing while any of its episodes warns, whichever.
func TestAlertShow(t *testing.T) {
	o := newOwner(t)
	show := keptShow(t, o.s, 7)
	one, two, three := byShow(t, o.s, show, 1), byShow(t, o.s, show, 2), byShow(t, o.s, show, 3)
	mine := keptEpisode(t, o.s, 7, 4)
	o.ends(JobExhausted, one, two, mine)
	o.hears("just now", 0)
	o.hears("two episodes and one", 2*alertEvery, fmt.Sprintf("title 2 %s:exhausted+1 %s:exhausted+0", one.TitleKey, mine.TitleKey))
	o.ends(JobExhausted, three)
	o.hears("a third", time.Minute)
	o.ends(JobNone, one, two)
	o.hears("only the third left", time.Hour)
	o.ends(JobExhausted, one)
	o.ends(JobNone, three)
	o.hears("the first again", time.Hour)
	o.ends(JobNone, one)
	o.hears("all well", time.Hour)
	o.hears("a day later", alertQuiet)
	o.ends(JobExhausted, two)
	o.hears("new", 0)

	// The show ends before it is told: its episodes are still there.
	alerts := func() []Alert { o.clock.db = o.clock.db.Add(2 * alertEvery); return o.due() }()
	if len(alerts) != 1 {
		t.Fatalf("%d alerts", len(alerts))
	}
	must(o.s.RemoveReason(t.Context(), show.ID, owner))
	if err := o.s.TellAlert(t.Context(), alerts[0], func(context.Context, *sql.Tx) error { return errors.New("queued") }); !errors.Is(err, ErrStale) {
		t.Fatalf("a show that ended: %v", err)
	}
	o.hears("ended", time.Hour)
}

// Titles that wait for one account, or that it refuses, are one thing: the
// account. A title that comes to wait for it belongs to it, told before or not.
func TestAlertAccount(t *testing.T) {
	o := newOwner(t)
	a, b, c, film := o.film(1), o.film(2), o.film(3), o.film(4)
	o.ends(JobExhausted, a)
	o.hears("one title", 0)
	o.hears("one title", 2*alertEvery, exhausted(a))
	o.waits("acct", a, b)
	o.ends(JobExhausted, film)
	o.hears("two wait", 0)
	o.hears("two wait", 2*alertEvery, "accountp 2", exhausted(film))
	o.waits("acct", c)
	o.ends(JobNone, a, b)
	o.hears("another one waits", time.Hour)

	j, _ := openAdd(t, o.s, o.clock, 401)
	j.SetSelectionStop(StopPermission)
	must(o.s.UpdateJob(t.Context(), j))
	o.hears("refused", 0)
	o.clock.db = o.clock.db.Add(2 * alertEvery)
	got := o.due()
	if len(got) != 1 || got[0].Kind != AlertAccount || got[0].Provider == "" || got[0].Count != 1 || got[0].Refused != 1 {
		t.Fatalf("refused: %+v", got)
	}
}

// While an account is frozen, that is told, and not the titles that wait for it.
// Those are told if they still wait once it is not.
func TestAlertFrozen(t *testing.T) {
	o := newOwner(t)
	o.exec(`INSERT INTO keep_identities(provider_id,credential_fp,account_fp) VALUES('p','key','cold'),('gone','key','removed')`)
	k := o.film(1)
	o.waits("cold", k)
	o.hears("waits", 0)
	o.freeze("cold")
	o.freeze("removed")
	o.hears("just frozen", time.Minute)
	alerts := func() []Alert { o.clock.db = o.clock.db.Add(2 * alertEvery); return o.due() }()
	if len(alerts) != 1 || alerts[0].Kind != AlertFrozen {
		t.Fatalf("%+v", alerts)
	}
	// Its message fails and the account thaws: nothing was told of either.
	full := errors.New("full")
	if err := o.s.TellAlert(t.Context(), alerts[0], func(context.Context, *sql.Tx) error { return full }); !errors.Is(err, full) {
		t.Fatal(err)
	}
	o.exec(`DELETE FROM keep_account_freezes`)
	o.hears("thawed", 0)
	o.hears("still waits", 2*alertEvery, "accountp 1")

	// A key that changed a moment ago hides the freeze. It settles nothing: the
	// freeze is told once the key is known, and nobody hears of who waits.
	other := o.film(2)
	o.exec(`DELETE FROM keep_alerts`)
	o.waits("cold", other)
	o.freeze("cold")
	o.configured["p"] = "new"
	o.hears("another key", 0)
	o.hears("another key", 2*alertEvery)
	seen := o.s.Told()
	check(t, o.s.RememberAccount(t.Context(), "p", "new", "cold", func() bool { return true }))
	if o.s.Told() == seen {
		t.Fatal("the leader does not compare again")
	}
	o.hears("known", 0)
	o.hears("frozen", 2*alertEvery, "frozenp 0")
	o.configured["p"] = "newer"
	o.hears("told, and another key again", alertQuiet)
	o.hears("a day later", alertQuiet)
	o.configured["p"] = "new"
	o.hears("known again", alertQuiet)
	// The owner confirms the loss, on whatever server: the leader hears of it.
	woken := 0
	defer o.s.OnChange(func(context.Context) { woken++ })()
	check(t, Service{Store: o.s}.ConfirmAccountLoss(t.Context(), Principal{Owner: true}, "cold", setOf(t, o.s, "cold")))
	if woken != 1 {
		t.Fatalf("%d wakes", woken)
	}
	o.hears("confirmed", 0)
	o.hears("they still wait", 2*alertEvery, "accountp 2")
}

// A freeze is on the page at once. The owner is sent word of it when nothing has
// ended it for six hours, whether the readings meanwhile answer or not, once,
// however long it then lasts.
func TestAlertFrozenAgain(t *testing.T) {
	// A reading that lists nothing for sure, and one that the provider refuses.
	const cut, away = -1, -2
	for _, tc := range []struct {
		name     string
		missing  []int // of six copies, at each reading
		told     int   // at the second reading, if at all
		minutely bool  // another provider on the account is read right after the first
	}{
		{"an outage and a good reading", []int{3, 0}, 0, false},
		{"an outage twice", []int{3, 3}, 1, false},
		{"nothing listed twice", []int{6, 6}, 1, false},
		{"an outage for a day", []int{3, 4, 4, 3, 3}, 1, false},
		{"two outages, each over at the next reading", []int{3, 0, 3, 0}, 0, false},
		{"a second reading without an answer", []int{3, cut, 0}, 1, false},
		{"away from then on", []int{3, away, away, away, away, away}, 1, false},
		{"away once, and then a good reading", []int{3, away, 0}, 1, false},
		{"a third after one without an answer", []int{3, cut, 3}, 1, false},
		{"read again at once for another provider", []int{3, 0}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newFrozenWorld(t, 6)
			o := &ownerOf{t, w.s, w.clock, w.configured}
			told := 0
			finish := func(provider string) {
				check(t, w.s.FinishAccountRead(t.Context(), must(w.s.StartRead(t.Context(), provider, "a")), time.Time{}, false))
			}
			for i, missing := range tc.missing {
				if missing == away {
					w.clock.db = w.clock.db.Add(accountInterval)
				} else if missing == cut {
					w.clock.db = w.clock.db.Add(accountInterval)
					l := observed(nil)
					l.CanMiss = false
					check(t, w.s.CompleteRead(t.Context(), must(w.s.StartRead(t.Context(), "p", "a")), l))
				} else {
					w.read(missing)
				}
				finish("p")
				if _, frozen, err := w.s.AttentionFor(t.Context(), w.configured); err != nil || frozen != (missing != 0) {
					t.Errorf("reading %d: frozen %t, %v", i+1, frozen, err)
				}
				if tc.minutely {
					w.use("q", "other", "a")
					w.clock.db = w.clock.db.Add(time.Minute - accountInterval)
					w.read(missing)
					finish("q")
				}
				for _, after := range []time.Duration{0, 2 * alertEvery} {
					w.clock.db = w.clock.db.Add(after)
					for _, a := range o.due() {
						if a.Kind != AlertFrozen || a.Provider != "p" {
							t.Errorf("reading %d: told %+v", i+1, a)
						}
						if told++; i != 1 {
							t.Errorf("told at reading %d", i+1)
						}
						check(t, w.s.TellAlert(t.Context(), a, func(context.Context, *sql.Tx) error { return nil }))
					}
				}
			}
			if told != tc.told {
				t.Errorf("told %d times, want %d", told, tc.told)
			}
		})
	}
}

// A title or show that is given up and kept again within a day is no news.
func TestAlertKeptAgain(t *testing.T) {
	o := newOwner(t)
	k, show := o.film(1), keptShow(t, o.s, 7)
	episode := byShow(t, o.s, show, 1)
	o.ends(JobExhausted, k, episode)
	o.hears("just now", 0)
	o.hears("both", 2*alertEvery, fmt.Sprintf("title 2 %s:exhausted+0 %s:exhausted+0", k.TitleKey, episode.TitleKey))
	o.exec(`DELETE FROM keep_bindings`)
	o.exec(`DELETE FROM keep_titles`)
	o.hears("given up", 0)
	again, back := o.film(1), keptShow(t, o.s, 7)
	if again.ID == k.ID || back.ID == show.ID {
		t.Fatal("the same keeps")
	}
	o.ends(JobExhausted, again, byShow(t, o.s, back, 1))
	o.hears("kept again", time.Hour)
	o.hears("later", time.Hour)
}

// Marks and message are one: a message that cannot be queued, a leadership that
// is lost, a title that recovered and one another leader told leave no trace.
func TestAlertIsAtomic(t *testing.T) {
	o := newOwner(t)
	ctx := t.Context()
	a, b := o.film(1), o.film(2)
	o.ends(JobExhausted, a, b)
	o.hears("just now", 0)
	o.exec(`CREATE TABLE sent(n INTEGER)`)
	queue := func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sent(n) VALUES(1)`)
		return err
	}
	sent := func(want int) {
		t.Helper()
		var n int
		check(t, o.s.pool.QueryRowContext(ctx, `SELECT COUNT(*) FROM sent`).Scan(&n))
		if n != want {
			t.Fatalf("%d messages, want %d", n, want)
		}
	}
	o.clock.db = o.clock.db.Add(2 * alertEvery)
	alert := o.due()[0]
	full := errors.New("full")
	if err := o.s.TellAlert(ctx, alert, func(ctx context.Context, tx *sql.Tx) error { return errors.Join(queue(ctx, tx), full) }); !errors.Is(err, full) {
		t.Fatal(err)
	}
	if err := o.s.AsLeader("old", 3).TellAlert(ctx, alert, queue); !errors.Is(err, ErrNotLeader) {
		t.Fatal(err)
	}
	o.ends(JobNone, b)
	if err := o.s.TellAlert(ctx, alert, queue); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	sent(0)
	alert = o.due()[0]
	check(t, o.s.TellAlert(ctx, alert, queue))
	if err := o.s.TellAlert(ctx, alert, queue); !errors.Is(err, ErrStale) {
		t.Fatalf("a second leader: %v", err)
	}
	sent(1)
}

// A database that has a later step of Keep's gets this one all the same.
func TestAlertStepAfterLaterOne(t *testing.T) {
	o := newOwner(t)
	o.ends(JobExhausted, o.film(1))
	o.exec(`DROP TABLE keep_alerts`)
	o.exec(`ALTER TABLE keep_account_freezes DROP COLUMN again_at`)
	o.exec(`DELETE FROM schema_migrations WHERE component='keep' AND version=?`, alertStep)
	var later int
	check(t, o.s.pool.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM schema_migrations WHERE component='keep' AND version>?`, alertStep).Scan(&later))
	if later == 0 {
		t.Fatal("no later step")
	}
	check(t, migrateKeep(t, o.s.pool, 0))
	o.hears("just now", 0)
	o.hears("told", 2*alertEvery, exhausted(must(o.s.Find(t.Context(), core.MovieKey(1), ScopeTitle, AutoSlot))))
}

// The page after the first is read too, and the rows go with what they are of.
func TestAlertPages(t *testing.T) {
	o := newOwner(t)
	var films []Keep
	for n := range int64(alertPage + 3) {
		films = append(films, o.film(n+1))
	}
	o.exec(`UPDATE keep_bindings SET job_need='exhausted'`)
	o.hears("just now", 0)
	o.hears("all", 2*alertEvery, exhausted(films...))
	o.exec(`UPDATE keep_bindings SET job_need=''`)
	o.hears("over", 0)
	o.hears("a day later", alertQuiet)
	var n int
	check(t, o.s.pool.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_alerts`).Scan(&n))
	if n != 0 {
		t.Fatalf("%d rows left", n)
	}
	if plan := explain(t, o.s.pool, `SELECT MIN(due_at) FROM keep_alerts WHERE due_at IS NOT NULL`, nil); store.DialectOf(o.s.pool) == store.SQLite && !strings.Contains(plan, "keep_alerts_due") {
		t.Errorf("deadline:\n%s", plan)
	}
}

// A list that grew suddenly asks once. More titles that come to wait are of the same
// question; one after an answer is another, however soon.
func TestAlertList(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 10)...)
	w.clock.db = w.clock.db.Truncate(alertEvery).Add(alertEvery + time.Minute)
	w.feed()
	o := &ownerOf{t, w.s, w.clock, map[string]string{"p": "key"}}
	o.hears("nothing new", time.Hour)
	w.read(films(1, 40)...)
	o.hears("just now", 0)
	o.hears("it grew", 30*time.Minute, "lista:1 30")
	w.read(films(1, 80)...)
	o.hears("and grew again", time.Hour)
	answer := func(yes bool) {
		t.Helper()
		check(t, w.svc.AnswerList(t.Context(), keeper, w.list.ID, w.now().Revision, yes))
		w.feed()
	}
	answer(false)
	o.hears("answered", time.Hour)
	w.read(films(1, 120)...)
	o.hears("just now", 0)
	o.hears("the next question", 30*time.Minute, "lista:1 40")
	// One that is answered before it is told is not told.
	answer(true)
	w.read(films(1, 220)...)
	o.hears("just now", 0)
	answer(true)
	o.hears("answered in time", 30*time.Minute)
	// One that is answered while the message is made is not told either.
	w.read(films(1, 420)...)
	o.hears("just now", 0)
	o.clock.db = o.clock.db.Add(30 * time.Minute)
	due := o.due()
	if len(due) != 1 {
		t.Fatalf("due: %v", due)
	}
	answer(true)
	if err := w.s.TellAlert(t.Context(), due[0], func(context.Context, *sql.Tx) error { return nil }); !errors.Is(err, ErrStale) {
		t.Errorf("told of a question that is answered: %v", err)
	}
}

package keep

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// listedShow is a show on an indexed list, with the worker that reads its row
// again where a write to one of its episodes asked for that.
type listedShow struct {
	*showWorld
	worker *listWorker
	inUse  map[string]string
}

func newListedShow(t *testing.T, p Policy, seasons ...int) *listedShow {
	t.Helper()
	s, db, clock := newTestStore(t)
	nameTables(t, db)
	l := &listedShow{inUse: map[string]string{"p": "cred"}, worker: newListWorker()}
	s.IndexList(func() ListAccounts { return ListAccounts{Configured: l.inUse} })
	check(t, s.RememberAccount(t.Context(), "p", "cred", "a", func() bool { return true }))
	must(db.ExecContext(t.Context(), `INSERT INTO catalog_titles(key,type,title,year) VALUES(?,'show','Harbour Lane',2025)`, core.ShowKey(showNumber)))
	s.onListShows(func(ids []int64) { l.worker.hear(false, ids...) })
	l.showWorld = &showWorld{t: t, s: s, db: db, clock: clock, list: core.EpisodeList{Show: core.ShowKey(showNumber), Listed: true}}
	for i, n := range seasons {
		for e := 1; e <= n; e++ {
			l.list.Episodes = append(l.list.Episodes, core.ListedEpisode{Key: sxe(i+1, e), Season: i + 1, Episode: e, IDs: core.IDs{TMDB: int64(1000*(i+1) + e)}, AirDate: day(1).AddDate(i, 0, e)})
		}
		l.list.Seasons = append(l.list.Seasons, core.ListedSeason{Season: i + 1, Count: n, Whole: true})
	}
	check(t, l.worker.read(t.Context(), s)) // the first full read
	l.show = must(wishes(s).KeepShow(t.Context(), keeper, l.list.Show, &p))
	return l
}

// told is what the list says of the show, whose stored row has to say the same.
func (l *listedShow) told(when, want string) {
	l.t.Helper()
	ctx := l.t.Context()
	check(l.t, l.worker.read(ctx, l.s))
	page := must(Service{Store: l.s}.Query(ctx, Principal{Owner: true}, must(NewListQuery("harbour lane", "", "", "", false)), 1, 10, Evidence{Configured: l.inUse}))
	got := "not listed"
	if len(page.Keeps) > 0 {
		k := page.Keeps[0]
		if k.Sum == nil || len(k.Rows) != 0 || !Listed(k.Reasons) {
			l.t.Fatalf("%s: %+v", when, k)
		}
		got = fmt.Sprintf("%s %d/%d", k.Sum.Status, k.Sum.Held, k.Sum.Wanted)
		if k.Warnings > 0 {
			got += fmt.Sprintf(", %d warn", k.Warnings)
		}
		if page.Statuses[k.Sum.Status] == 0 || page.Total != 1 || (page.Warnings > 0) != (k.Warnings > 0) {
			l.t.Errorf("%s: counted %v, %d in all, %d warn", when, page.Statuses, page.Total, page.Warnings)
		}
	}
	if got != want {
		l.t.Errorf("%s: %s, want %s", when, got, want)
	}
	accounts, _ := l.s.listAccounts()
	var all Page
	check(l.t, l.s.readKeeps(ctx, &all, []int64{l.show.ID}, Evidence{Configured: l.inUse}))
	if stale := must(l.s.staleList(ctx, []int64{l.show.ID}, all.Keeps, accounts)); len(stale) != 0 {
		l.t.Errorf("%s: the stored row is another", when)
	}
	if gone := must(l.s.listOrphans(ctx)); len(gone) != 0 {
		l.t.Errorf("%s: rows %v of nobody", when, gone)
	}
}

func (l *listedShow) copied(status RouteStatus, keys ...core.RatingKey) {
	l.t.Helper()
	l.hold(keys...)
	for _, key := range keys {
		b := must(l.s.Bindings(l.t.Context(), l.find(key).ID))[0]
		check(l.t, l.s.PutRoute(l.t.Context(), Route{HoldID: b.HoldID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint(b.HoldID), Origin: OriginMatched, Status: status, Selection: Selection{All: true}, SeenAt: testEpoch}))
	}
}

// A kept show has one row on the list, which says what its episodes come to and
// follows them. Its episodes have none, but for those somebody keeps besides.
func TestListedShow(t *testing.T) {
	l := newListedShow(t, Policy{All: true}, 2, 1)
	ctx := t.Context()
	l.told("just kept", "waiting 0/0")
	l.pass(20)
	l.told("its seasons have their turn", "looking 0/3")
	off, on := false, true
	edit := func(e ShowEdit) {
		must(wishes(l.s).EditShow(ctx, keeper, l.show.ID, l.read().revision, e))
	}
	edit(ShowEdit{Auto: &off})
	l.pass(20)
	l.told("it gets nothing by itself", "waiting 0/3")
	edit(ShowEdit{Auto: &on})
	l.pass(20)
	l.exec(`UPDATE keep_seasons SET look_at=NULL,waits=?`, SeasonWaitsRelease)
	st, _, _, err := l.s.lookAtSeason(ctx, seasonKey{l.show.TitleKey, 1}, seasonMeans{adds: true})
	check(t, err)
	st.waits = SeasonWaitsRelease
	check(t, l.s.tx(ctx, func(tx *sql.Tx) error { _, err := l.s.WithTx(tx).writeSeason(ctx, st); return err }))
	l.told("nothing was found", "waiting 0/3")
	seasons, first := &Seasons{Store: l.s}, seasonKey{l.show.TitleKey, 1}
	for _, step := range []struct {
		name, want string
		do         func() error
	}{
		{"it is asked for again", "looking 0/3", func() error { _, err := l.s.askSeason(ctx, first, l.clock.db); return err }},
		{"it could not be looked at", "waiting 0/3", func() error { return seasons.putOff(ctx, first) }},
		{"a source is there again", "looking 0/3", func() error {
			_, err := l.s.askWhere(ctx, l.clock.db, `show_key=? AND season=1`, first.show)
			return err
		}},
		{"nor this time", "waiting 0/3", func() error { return seasons.putOff(ctx, first) }},
	} {
		check(t, l.s.tx(ctx, func(tx *sql.Tx) error {
			s := l.s
			defer func() { l.s, seasons.Store = s, s }()
			l.s = s.WithTx(tx)
			seasons.Store = l.s
			return step.do()
		}))
		l.told(step.name, step.want)
	}
	job := must(l.s.AddJob(ctx, Job{KeepID: l.find(sxe(1, 1)).ID, Kind: JobAdd, Status: JobParked, Outcome: JobDownloading, WaitUntil: l.clock.db}))
	l.told("one is on its way", "downloading 0/3")
	l.exec(`UPDATE keep_jobs SET status='cancelled' WHERE id=?`, job.ID)
	l.copied(RoutePresent, sxe(1, 1), sxe(1, 2))
	l.told("a season is there", "waiting 2/3")
	l.copied(RoutePending, sxe(2, 1))
	l.told("the last one is on its way", "downloading 2/3")
	b := must(l.s.Bindings(ctx, l.find(sxe(2, 1)).ID))[0]
	for _, step := range []struct {
		status RouteStatus
		want   string
	}{{RoutePresent, "ready 3/3"}, {RouteGone, "problem 2/3"}, {RouteCached, "ready 3/3"}} {
		l.exec(`UPDATE keep_routes SET status=? WHERE hold_id=?`, step.status, b.HoldID)
		check(t, l.s.tx(ctx, func(tx *sql.Tx) error { return l.s.evidence(ctx, tx, EvidenceHold(b.HoldID)) }))
		l.told(string(step.status), step.want)
	}
	// A copy that went is no problem while something puts it back.
	l.exec(`UPDATE keep_routes SET status='gone' WHERE hold_id=?`, b.HoldID)
	l.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times) VALUES(?,?,'a','gone',1,1)`, b.KeepID, b.HoldID)
	loss := func(due any, why, want string) {
		t.Helper()
		l.exec(`UPDATE keep_losses SET due=?,why=?`, due, why)
		check(t, l.s.RefreshList(ctx, []int64{b.KeepID}))
		l.told("lost: "+why, want)
	}
	later := ms(l.clock.db.AddDate(0, 0, 1))
	loss(0, "", "looking 2/3")
	loss(nil, "", "looking 2/3")
	loss(later, lossDaily, "waiting 2/3")
	loss(later, lossPick, "problem 2/3")
	loss(later, lossGivenUp, "problem 2/3")
	l.exec(`UPDATE keep_seasons SET waits='' WHERE season=2`)
	loss(later, lossAnother, "looking 2/3")
	l.exec(`UPDATE keep_seasons SET waits=? WHERE season=2`, SeasonWaitsRelease)
	loss(later, lossAnother, "waiting 2/3")
	l.exec(`DELETE FROM keep_losses`)
	l.exec(`UPDATE keep_routes SET status='present' WHERE hold_id=?`, b.HoldID)
	check(t, l.s.RefreshList(ctx, []int64{b.KeepID}))
	l.inUse = map[string]string{"p": "another"}
	l.worker.hear(true)
	l.told("its account is not in use", "problem 0/3")
	l.inUse = map[string]string{"p": "cred"}
	l.worker.hear(true)
	l.exec(`UPDATE keep_bindings SET job_need='exhausted' WHERE keep_id=?`, l.find(sxe(1, 2)).ID)
	check(t, l.s.RefreshList(ctx, []int64{l.find(sxe(1, 2)).ID}))
	l.told("one warns", "problem 3/3, 1 warn")
	must(wishes(l.s).Keep(ctx, keeper, sxe(1, 2)))
	l.told("somebody keeps that one besides", "ready 3/3")
	must(wishes(l.s).UnkeepShow(ctx, keeper, l.show.TitleKey))
	l.told("stopped", "not listed")
}

// The full read finds the shows as well: those whose row is missing or old, and
// rows of shows that nobody keeps.
func TestListedShowFullRead(t *testing.T) {
	l := newListedShow(t, Policy{All: true}, 2)
	l.pass(20)
	l.told("kept", "looking 0/2")
	l.exec(`DELETE FROM keep_list`)
	l.worker.hear(true)
	l.told("without a row", "looking 0/2")
	l.exec(`UPDATE keep_list SET status=5,state=''`)
	l.worker.hear(true)
	l.told("with an old one", "looking 0/2")
	l.exec(`DELETE FROM keep_reasons WHERE keep_id=?`, l.show.ID)
	l.worker.hear(true)
	l.told("nobody keeps it", "not listed")
}

// Shows and titles are searched, filtered and sorted together.
func TestListShowsBesideTitles(t *testing.T) {
	l := newListedShow(t, Policy{All: true}, 1)
	ctx := t.Context()
	must(l.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,title,year) VALUES(?,'Grey Harbour',2020)`, core.MovieKey(5)))
	film := must(l.s.Add(ctx, Keep{TitleKey: core.MovieKey(5)}, owner))
	check(t, l.worker.read(ctx, l.s))
	for _, tc := range []struct {
		text, status, sort string
		want               []int64
	}{
		{"harbour", "", "title", []int64{film.ID, l.show.ID}},
		{"harbour", "", "kept", []int64{l.show.ID, film.ID}},
		{"lane", "", "", []int64{l.show.ID}},
		{"2025", "", "", []int64{l.show.ID}},
		{"", "waiting", "", []int64{l.show.ID}},
		{"", "", "size", []int64{l.show.ID, film.ID}},
	} {
		page := must(Service{Store: l.s}.Query(ctx, Principal{Owner: true}, must(NewListQuery(tc.text, tc.status, tc.sort, "", false)), 1, 10, Evidence{Configured: l.inUse}))
		if got := listed(page); !slices.Equal(got, tc.want) {
			t.Errorf("%q, status %q by %q: %v, want %v", tc.text, tc.status, tc.sort, got, tc.want)
		}
	}
}

// Episodes from one posting count file by file. One that is still to be found on
// the providers makes no problem of its show, and does not count as there.
func TestListedShowFromUsenet(t *testing.T) {
	l := newListedShow(t, Policy{All: true}, 2)
	ctx := t.Context()
	l.pass(20)
	l.exec(`UPDATE keep_seasons SET look_at=NULL,waits=?`, SeasonWaitsRelease)
	l.inUse = map[string]string{UsenetProvider: "set"}
	h := must(l.s.PutHold(ctx, Hold{Protocol: core.ProtocolUsenet, ContentKey: "nzb:" + hash(1)}))
	for i, key := range []core.RatingKey{sxe(1, 1), sxe(1, 2)} {
		k, file := l.find(key), fmt.Sprintf("e%d.mkv", i+1)
		check(t, l.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: key, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: file}))
		check(t, l.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: UsenetProvider, AccountFP: "set", ItemID: NZBItem(file), Origin: OriginServed, Status: RoutePresent, Selection: Selection{Paths: []string{file}}, SeenAt: testEpoch}))
	}
	for _, step := range []struct{ name, set, change, want string }{
		{"both there", "set", `checked_set='set'`, "ready 2/2"},
		{"other providers", "other", `checked_set='set'`, "waiting 0/2"},
		{"one of them asked", "other", `account_fp='other',checked_set='other'`, "waiting 1/2"},
		{"it misses an article there", "other", `first_miss_at=1`, "waiting 0/2"},
		{"the articles are gone", "other", `status='gone'`, "problem 0/2"},
	} {
		l.inUse[UsenetProvider] = step.set
		l.exec(`UPDATE keep_routes SET `+step.change+` WHERE item_id=?`, NZBItem("e2.mkv"))
		l.worker.hear(true)
		l.told(step.name, step.want)
	}
}

package keep

import (
	"bytes"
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

var needOf = map[JobOutcome]Need{JobExhausted: NeedNothingAdded, JobWaitedTooLong: NeedAccountFullPaused, JobSelectionStopped: NeedSelectFiles}

// wantNeed recomputes a binding's warning from all of its keep's jobs
// (oldest first) without the selection query: the one active job, else the
// newest, which warns nobody if it is a season's; then the binding's revision;
// then the warning outcomes.
func wantNeed(jobs []Job, title core.RatingKey, revision int64) JobOutcome {
	var pick *Job
	for i := range jobs {
		if jobs[i].TitleKey != title {
			continue
		}
		pick = &jobs[i]
		if s := pick.Status; s == JobQueued || s == JobRunning || s == JobParked {
			break
		}
	}
	if pick == nil || pick.Kind == JobSeason || pick.BindingRevision != revision || needOf[pick.Outcome] == NoNeed {
		return JobNone
	}
	if s := pick.Status; s == JobQueued || s == JobRunning || s == JobParked || s == JobFailed {
		return pick.Outcome
	}
	return JobNone
}

// checkNeeds compares every stored job_need with wantNeed, with what the
// film and episode cards show (Evidence{} makes nothing Ready) and with the
// attention reads.
func checkNeeds(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	type key struct {
		keep  int64
		title core.RatingKey
	}
	want := map[key]JobOutcome{}
	// Every binding stores its warning; only film and episode keeps list.
	rows := must(s.db.QueryContext(ctx, `SELECT keep_id,b.title_key,b.revision,job_need,t.scope FROM keep_bindings b JOIN keep_titles t ON t.id=b.keep_id ORDER BY keep_id,b.title_key`))
	type binding struct {
		key
		revision int64
		need     JobOutcome
		scope    Scope
	}
	var all []binding
	for rows.Next() {
		var b binding
		check(t, rows.Scan(&b.keep, &b.title, &b.revision, &b.need, &b.scope))
		all = append(all, b)
	}
	check(t, rows.Err())
	rows.Close()
	for _, b := range all {
		w := wantNeed(must(s.Jobs(ctx, b.keep)), b.title, b.revision)
		if b.need != w {
			t.Fatalf("binding %d/%d stores %q, recomputed %q", b.keep, b.title, b.need, w)
		}
		if w != JobNone && b.scope == ScopeTitle {
			want[b.key] = w
		}
	}
	card := func(r TitleRow) {
		t.Helper()
		w := want[key{r.KeepID, r.TitleKey}]
		if got := r.State.Need; w != JobNone && (r.State.Kind != NeedsYou || got != needOf[w]) || w == JobNone && (got == NeedNothingAdded || got == NeedAccountFullPaused || got == NeedSelectFiles) {
			t.Fatalf("card %d/%d shows %v, warning %q", r.KeepID, r.TitleKey, r.State, w)
		}
	}
	for _, e := range must(s.Page(ctx, 0, 1000, Evidence{})).Keeps {
		for _, r := range e.Rows {
			card(r)
		}
	}
	flagged := must(s.AttentionPage(ctx, 0, 0, 1000, Evidence{}))
	for _, r := range flagged {
		card(r.TitleRow)
	}
	jobs, frozen, err := s.Attention(ctx)
	check(t, err)
	var freezes int
	check(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_account_freezes`).Scan(&freezes))
	if len(flagged) != len(want) || jobs != (len(want) > 0) || frozen != (freezes > 0) {
		t.Fatalf("attention lists %d titles (any %t, frozen %t), want %d (%d freezes)", len(flagged), jobs, frozen, len(want), freezes)
	}
}

func TestNeedTransitions(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	var k, ep, five Keep
	var j, old, fj Job
	var pack, other Hold
	var d Dispatch
	update := func(status JobStatus) { j.Status = status; j = must(s.UpdateJob(ctx, j)) }
	claim := func() { j.OwnerNode, j.LeaseUntil = "a", clock.db.Add(time.Hour); update(JobRunning) }
	wait := func() {
		j = must(s.Advance(ctx, j, "a", 0, func(_ *Store, j Job, now time.Time, _ bool) (Job, error) {
			j.Status, j.Outcome, j.WaitUntil = JobParked, JobWaiting, now.Add(48*time.Hour)
			j.SetAccountWait("p", "acct", NeedAdd, now, now)
			return j, nil
		}))
	}
	flag := func() {
		clock.db = j.FlagAt
		if must(s.FlagAccountWaits(ctx, clock.db)) != 1 {
			t.Fatal("no flag")
		}
		j = must(s.Job(ctx, j.ID))
	}
	for _, step := range []struct {
		name  string
		apply func()
	}{
		{"empty", func() {}},
		{"press", func() {
			k = must(s.add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner, "press"))
			j = must(s.Jobs(ctx, k.ID))[0]
		}},
		{"newer exhausted row", func() {
			must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,created_at,updated_at)
 VALUES(?,?,1,1,'add','failed','exhausted',0,0)`, k.ID, k.TitleKey))
		}},
		{"active ends empty", func() { update(JobDone) }},
		{"retry", func() { j = must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry})) }},
		{"claim", claim},
		{"wait", wait},
		{"flag", flag},
		{"claim warning", claim},
		{"lease recovery", func() { must(s.Requeue(ctx, "a")); j = must(s.Job(ctx, j.ID)) }},
		{"wait again, still flagged", func() { claim(); wait() }},
		{"account swap", func() {
			check(t, s.RememberAccount(ctx, "p", "key", "other", func() bool { return true }))
			j = must(s.Job(ctx, j.ID))
		}},
		{"selection stop", func() { j.SetSelectionStop("permission denied"); j = must(s.UpdateJob(ctx, j)) }},
		{"bind", func() {
			pack = must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:film"}))
			check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: pack.ID, BoundBy: BoundByMatch, FilePath: "f"}))
		}},
		{"unbind", func() { check(t, s.Unbind(ctx, must(s.Bindings(ctx, k.ID))[0])) }},
		{"supersession", func() { old = j; j = must(s.SupersedeJob(ctx, j, JobRetry)) }},
		{"stale writer", func() {
			if _, err := s.UpdateJob(ctx, old); !errors.Is(err, ErrStale) {
				t.Fatal(err)
			}
		}},
		{"stop again", func() { j.SetSelectionStop("permission denied"); j = must(s.UpdateJob(ctx, j)) }},
		{"cancel", func() { j.Park, j.WaitUntil = "", time.Time{}; update(JobCancelled) }},
		{"failure", func() {
			j = must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry}))
			j.Outcome = JobExhausted
			update(JobFailed)
		}},
		{"rollback", func() {
			tx := must(db.BeginTx(ctx, nil))
			defer tx.Rollback()
			st := s.WithTx(tx)
			must(st.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry}))
			var need string
			check(t, tx.QueryRowContext(ctx, `SELECT job_need FROM keep_bindings WHERE keep_id=?`, k.ID).Scan(&need))
			if need != "" {
				t.Fatalf("inside the transaction: %q", need)
			}
			check(t, tx.Rollback())
		}},
		{"close invalid", func() {
			j = must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry}))
			if !must(s.CloseInvalid(ctx, j.ID, j.Revision)) {
				t.Fatal("not closed")
			}
		}},
		{"park exhausted", func() {
			five = must(s.Add(ctx, Keep{TitleKey: core.MovieKey(5)}, owner))
			fj = must(s.AddJob(ctx, Job{KeepID: five.ID, Kind: JobAdd}))
			fj.Status, fj.Outcome, fj.WaitUntil, fj.Park = JobParked, JobExhausted, Passive, ParkPermanent
			fj = must(s.UpdateJob(ctx, fj))
		}},
		{"publish provisional on the park", func() {
			check(t, s.Publish(ctx, fj, Hold{Protocol: "usenet", ContentKey: "pre:five"}, Route{ProviderID: "p", AccountFP: "a", Origin: OriginAdded, Status: RoutePending}, Binding{BoundBy: BoundByAdd, FilePath: "f"}))
		}},
		{"rekey keeping the bindings", func() {
			must(s.RekeyUsenet(ctx, must(s.Bindings(ctx, five.ID))[0].HoldID, "nzb:five"))
			if must(s.Job(ctx, fj.ID)).BindingRevision != must(s.Bindings(ctx, five.ID))[0].Revision {
				t.Fatal("the release did not make the park current")
			}
		}},
		{"publish while parking", func() {
			pack = must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:film"}))
			j = must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry}))
			claim()
			j = must(s.Advance(ctx, j, "a", 0, func(st *Store, j Job, _ time.Time, _ bool) (Job, error) {
				b := must(st.Bindings(ctx, k.ID))[0]
				b.HoldID, b.BoundBy, b.FilePath = pack.ID, BoundByMatch, "f"
				if err := st.Bind(ctx, b); err != nil {
					return j, err
				}
				j.Status, j.Outcome, j.WaitUntil, j.Park = JobParked, JobExhausted, Passive, ParkPermanent
				return j, nil
			}))
		}},
		{"pack", func() {
			pack = must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:pack"}))
			for n := 1; n <= 2; n++ {
				ep = keptEpisode(t, s, 3, n)
				check(t, s.Bind(ctx, Binding{KeepID: ep.ID, KeepRevision: ep.Revision, TitleKey: ep.TitleKey, Revision: 1, HoldID: pack.ID, BoundBy: BoundByMatch}))
			}
		}},
		{"permanent park", func() {
			episodeJob(t, s, 3, 1, Job{Status: JobParked, Outcome: JobExhausted, WaitUntil: Passive, Park: ParkPermanent})
			episodeJob(t, s, 3, 2, Job{Status: JobFailed, Outcome: JobExhausted})
		}},
		{"rekey onto known content", func() {
			other = must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "nzb:known"}))
			must(s.RekeyUsenet(ctx, pack.ID, other.ContentKey))
		}},
		{"release park", func() { must(s.RequeueParked(ctx)) }},
		{"dispatch", func() { j, d = openAdd(t, s, clock, 401) }},
		{"settle pending", func() {
			must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, park))
		}},
		{"last Unkeep", func() { must(s.RemoveReason(ctx, k.ID, owner)) }},
		{"frozen account", func() {
			must(db.ExecContext(ctx, `INSERT INTO keep_identities(provider_id,credential_fp,account_fp) VALUES('frozen','cred','acct')`))
			must(db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('acct',0)`))
		}},
	} {
		t.Log(step.name)
		step.apply()
		checkNeeds(t, s)
	}
	// A wrong stored warning, as a dump could carry, is not believed.
	must(db.ExecContext(ctx, `UPDATE keep_bindings SET job_need='exhausted' WHERE keep_id=?`, ep.ID))
	var dump bytes.Buffer
	check(t, store.ExportLogical(ctx, db, &dump))
	dst := store.OpenTest(t)
	check(t, store.ImportLogical(ctx, dst, &dump))
	checkNeeds(t, fixedStore(dst))
}

// An upgrade from keep/17 seeds the warnings of the jobs it finds, and a
// dump from before the column restores with them.
func TestNeedUpgrade(t *testing.T) {
	ctx := t.Context()
	db := must(openOlder(ctx, 17))
	defer db.Close()
	s := fixedStore(db)
	// Jobs as keep/17 stored them: the job reads need later columns.
	job := func(k Keep, title core.RatingKey, status, outcome, park string, until int64) {
		must(db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?) ON CONFLICT(keep_id,title_key) DO NOTHING`, k.ID, title))
		must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,park,wait_until,created_at,updated_at)
 VALUES(?,?,1,1,'add',?,?,?,?,0,0)`, k.ID, title, status, outcome, park, until))
	}
	a := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	job(a, a.TitleKey, "failed", "exhausted", "", 0)
	b := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(2)}, owner))
	job(b, b.TitleKey, "queued", "", "", 0)
	job(b, b.TitleKey, "failed", "exhausted", "", 0)
	must(db.ExecContext(ctx, `INSERT INTO keep_titles(title_key,scope,created_at,updated_at) VALUES(?,'show',0,0)`, core.ShowKey(2)))
	show := must(s.Find(ctx, core.ShowKey(2), ScopeShow, AutoSlot))
	job(show, core.EpisodeKey(2, 1, 1), "waiting", "waited-too-long", "evidence", Passive.UnixMilli())
	var legacy bytes.Buffer
	check(t, store.ExportLogical(ctx, db, &legacy))
	if store.DialectOf(db) == store.Postgres {
		// Drop the dump's prepared SELECT * before the column changes.
		db.SetMaxIdleConns(0)
		db.SetMaxIdleConns(2)
	}
	check(t, store.Migrate(ctx, db))
	checkNeeds(t, s)
	// checkNeeds saw the show's episode stored; only the film lists.
	if len(must(s.AttentionPage(ctx, 0, 0, 10, Evidence{}))) != 1 {
		t.Fatal("seed missed a warning")
	}
	dst := store.OpenTest(t)
	check(t, store.ImportLogical(ctx, dst, &legacy))
	checkNeeds(t, fixedStore(dst))
}

// Before keep/18 and keep/19 writes leave job_need alone and the seed fills
// it later; before keep/20 and the seed the attention reads refuse.
func TestNeedPending(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	hide := func(component string, version int, hidden bool) {
		from, to := component, "pending"
		if !hidden {
			from, to = to, from
		}
		must(db.ExecContext(ctx, `UPDATE schema_migrations SET component=? WHERE component=? AND version=?`, to, from, version))
	}
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	hide("keep", 18, true)
	must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
	var need string
	check(t, db.QueryRowContext(ctx, `SELECT job_need FROM keep_bindings WHERE keep_id=?`, k.ID).Scan(&need))
	if need != "" {
		t.Fatalf("written before the job index: %q", need)
	}
	hide("keep", 18, false)
	for _, step := range []struct {
		component string
		version   int
	}{{"keep", 20}, {needSeed, 1}} {
		hide(step.component, step.version, true)
		if _, _, err := s.Attention(ctx); !errors.Is(err, ErrPending) {
			t.Errorf("attention before %s/%d: %v", step.component, step.version, err)
		}
		if _, err := s.AttentionPage(ctx, 0, 0, 1, Evidence{}); !errors.Is(err, ErrPending) {
			t.Errorf("attention page before %s/%d: %v", step.component, step.version, err)
		}
		hide(step.component, step.version, false)
	}
	tx := must(db.BeginTx(ctx, nil))
	defer tx.Rollback()
	seed := seedNeeds(store.DialectOf(db))
	for cursor, done := "", false; !done; {
		cursor, done = must3(seed(ctx, tx, cursor))
	}
	check(t, tx.Commit())
	checkNeeds(t, s)
}

// A server of an earlier version writes jobs without their warnings. During a
// rolling upgrade it can do so behind the seed's cursor, ahead of it, and
// after the seed ended; a job it changed may have gained a warning or lost
// one. The seed writes the right value over any it meets, and the check a
// new leader makes corrects the rest.
func TestNeedAfterAnEarlierServer(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	var keeps []int64
	for i := range 600 {
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(i + 1))}, owner))
		must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobFailed, Outcome: []JobOutcome{JobExhausted, JobNoRelease}[i%2]}))
		keeps = append(keeps, k.ID)
	}
	checkNeeds(t, s)
	// swap changes the jobs of titles i and i+1 as the earlier server does:
	// one loses its warning, the other gains one.
	swap := func(i int) {
		must(db.ExecContext(ctx, `UPDATE keep_jobs SET outcome=CASE outcome WHEN 'exhausted' THEN 'no-release' ELSE 'exhausted' END WHERE keep_id IN (?,?)`, keeps[i], keeps[i+1]))
	}
	seed := seedNeeds(store.DialectOf(db))
	chunk := func(cursor string) (string, bool) {
		tx := must(db.BeginTx(ctx, nil))
		defer tx.Rollback()
		next, done := must3(seed(ctx, tx, cursor))
		check(t, tx.Commit())
		return next, done
	}
	next, _ := chunk("")
	next, _ = chunk(next)
	swap(10)  // behind the cursor
	swap(500) // ahead of it
	for done := false; !done; {
		next, done = chunk(next)
	}
	swap(200)
	wrong := func() (n int) {
		for i, id := range keeps {
			var need, outcome JobOutcome
			check(t, db.QueryRowContext(ctx, `SELECT b.job_need,j.outcome FROM keep_bindings b JOIN keep_jobs j ON j.keep_id=b.keep_id WHERE b.keep_id=?`, id).Scan(&need, &outcome))
			if (need == JobExhausted) != (outcome == JobExhausted) {
				n++
				if i >= 256 {
					t.Errorf("the seed left title %d wrong", i)
				}
			}
		}
		return n
	}
	if n := wrong(); n != 4 {
		t.Fatalf("%d wrong warnings before the check, want the 4 behind the seed", n)
	}
	// A server that lost the lead corrects nothing.
	if _, _, err := s.AsLeader("gone", 7).CheckNeeds(ctx, ""); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("not the leader: %v", err)
	}
	if n := wrong(); n != 4 {
		t.Fatalf("%d wrong warnings after a refused check", n)
	}
	chunks := 0
	for cursor, done := "", false; !done; chunks++ {
		cursor, done = must3(s.CheckNeeds(ctx, cursor))
	}
	if chunks != 4 { // the first reads nothing
		t.Errorf("%d chunks for 600 titles", chunks)
	}
	checkNeeds(t, s)
}

func TestNeedIndex(t *testing.T) { checkIndexAfterListening(t, 20, "keep_bindings_attention") }

func TestNeedPlans(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	k := deepHistory(t, s)
	d := store.DialectOf(db)
	// The seed reaches every binding in bounded chunks.
	seedAll := func(flagged string, want int) {
		must(db.ExecContext(ctx, `UPDATE keep_jobs SET outcome='selection-stopped' WHERE status='waiting' AND `+flagged))
		tx := must(db.BeginTx(ctx, nil))
		defer tx.Rollback()
		chunks, seed := 0, seedNeeds(d)
		for cursor, done := "", false; !done; chunks++ {
			cursor, done = must3(seed(ctx, tx, cursor))
		}
		check(t, tx.Commit())
		if chunks < 10001/256 {
			t.Errorf("%d chunks", chunks)
		}
		must(db.ExecContext(ctx, "ANALYZE keep_bindings"))
		if got := len(must(s.AttentionPage(ctx, 0, 0, 10001, Evidence{}))); got != want {
			t.Fatalf("seed flagged %d, want %d", got, want)
		}
	}
	exists := []planRow{{"any warning", "keep_bindings_attention", attentionSQL(d), nil}}
	// Statistics from a time when most titles warned do not turn the
	// existence check into a walk over healthy bindings.
	seedAll(`keep_id>2000`, 8001)
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET outcome='waiting' WHERE outcome='selection-stopped'`))
	must(db.ExecContext(ctx, `UPDATE keep_bindings SET job_need='' WHERE job_need<>''`))
	if jobs, _ := must3(s.Attention(ctx)); jobs {
		t.Fatal("warnings left")
	}
	checkPlans(t, s, exists)
	seedAll(`keep_id IN (12,5001,9001)`, 3)
	checkPlans(t, s, exists)
	// Pages stay within their keys with a tenth of the titles flagged.
	seedAll(`keep_id BETWEEN 2000 AND 2999`, 1003)
	var page []any // the 100 warnings after keep 2100
	for id := 2101; id <= 2200; id++ {
		page = append(page, id)
	}
	for _, q := range []string{latestJobsSQL(d, jobColumns, attentionRows(100)), bindingQuery + attentionRows(100)} {
		checkBounded(t, db, q, page, 100)
	}
	// Without a show nothing counts the warnings.
	st := *s
	st.db = noQuery{s.db, attentionShows(d), t}
	if got := must(st.attentionPlaces(ctx, 2100, 0, 100)); len(got) != 100 {
		t.Fatalf("%d places", len(got))
	}
	if got := must(s.AttentionPage(ctx, 2100, 0, 100, Evidence{})); len(got) != 100 || got[99].KeepID != 2199 {
		t.Fatalf("page of %d", len(got))
	}
	const bindingsByKeep = "keep_bindings_attention|keep_bindings_pkey|sqlite_autoindex_keep_bindings_1"
	const lockSQL = `SELECT keep_id,title_key,revision,job_need,` + pickOpenFailed + ` FROM keep_bindings b`
	const seedRange = ` WHERE (b.keep_id,b.title_key)>(?,?) AND (b.keep_id,b.title_key)<=(?,?)`
	plans := []planRow{
		{"warning page in order", "keep_bindings_attention", attentionKeys(100), []any{12, 11}},
		{"any show", "keep_reasons_show", anyShowEpisodeSQL, nil},
		{"warnings of shows", "keep_bindings_attention", attentionShows(d), nil},
		{"warning jobs", "keep_jobs_active&keep_jobs_latest", latestJobsSQL(d, jobColumns, attentionRows(100)), page},
		{"warning bindings", bindingsByKeep, bindingQuery + attentionRows(100), page},
		{"warning notes", bindingsByKeep, openFailedSQL + attentionRows(100) + ` AND ` + currentOpenFailed, page},
		{"a show's episodes", "keep_reasons_show", showEpisodesSQL, []any{"10002"}},
		{"listed page in order", "keep_reasons_listed", listedPageSQL(d, true), []any{12, 100}},
		{"seed chunk end in order", "keep_bindings", `SELECT keep_id,title_key FROM keep_bindings WHERE (keep_id,title_key)>(?,?) ORDER BY keep_id,title_key LIMIT 1 OFFSET 255`, []any{k.ID, 0}},
		{"seed chunk jobs", "keep_jobs_active&keep_jobs_latest", latestJobsSQL(d, needColumns, seedRange), []any{5000, 0, 5256, 0}},
		{"job bindings", "keep_jobs_pkey|INTEGER PRIMARY KEY", `SELECT keep_id,title_key FROM keep_jobs WHERE id IN (?,?)`, []any{5, 6}},
		{"lock one binding", "keep_bindings_pkey|keep_bindings_title|sqlite_autoindex_keep_bindings_1", lockSQL + oneBinding + ` ORDER BY keep_id,title_key` + store.ForUpdate(d), []any{12, 11}},
		{"lock seed chunk", "keep_bindings_pkey|sqlite_autoindex_keep_bindings_1", lockSQL + seedRange + ` ORDER BY keep_id,title_key` + store.ForUpdate(d), []any{5000, 0, 5256, 0}},
	}
	if d == store.Postgres {
		// It counts so many warnings from the table; few of them below, from the index.
		plans = slices.DeleteFunc(plans, func(p planRow) bool { return p.query == attentionShows(d) })
	}
	checkPlans(t, s, plans)
	// The same with half of the titles kept by a show alone, a third of the
	// warnings among them. PostgreSQL then finds the first of so many episodes
	// in the table as soon as in the index.
	show := keptShow(t, s, 9)
	must(db.ExecContext(ctx, `UPDATE keep_reasons SET reason='monitor',source=? WHERE keep_id BETWEEN 2667 AND 7666`, monitorOf(show).Source))
	must(db.ExecContext(ctx, "ANALYZE keep_reasons"))
	if d == store.Postgres {
		plans = slices.DeleteFunc(plans, func(p planRow) bool { return p.query == anyShowEpisodeSQL })
	}
	checkPlans(t, s, plans)
	if got := must(s.AttentionPage(ctx, 2600, 0, 1000, Evidence{})); len(got) != 68+1 || got[68].Keep != show.ID || got[68].Warnings != 334 {
		t.Fatalf("%d places, the last %+v", len(got), got[len(got)-1])
	}
	// With few warnings it starts from those, however many episodes there are.
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET outcome='waiting' WHERE outcome='selection-stopped'`))
	seedAll(`keep_id IN (12,2700,5001,7000)`, 2) // a film's and the show's
	checkPlans(t, s, []planRow{{"few warnings of shows", "keep_bindings_attention", attentionShows(d), nil}})
}

// noQuery fails the test if query is run.
type noQuery struct {
	querier
	query string
	t     *testing.T
}

func (q noQuery) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if query == q.query {
		q.t.Error("ran", query)
	}
	return q.querier.QueryContext(ctx, query, args...)
}

// checkBounded fails a read that touches more than max bindings: on PostgreSQL
// by the rows each node over them returned (custom and generic plan), on
// SQLite unless it seeks each by its keep.
func checkBounded(t *testing.T, db *sql.DB, query string, args []any, max int) {
	t.Helper()
	ctx := t.Context()
	if store.DialectOf(db) != store.Postgres {
		plan := explain(t, db, query, args)
		bounded := strings.Contains(plan, "SEARCH b USING") && strings.Contains(plan, "(keep_id=?")
		if !bounded || strings.Contains(plan, "SCAN ") {
			t.Errorf("unbounded read of the bindings:\n%s", plan)
		}
		return
	}
	bound, n := store.Rebind(query)
	values := make([]string, n)
	for i := range values {
		values[i] = fmt.Sprint(args[i])
	}
	conn := must(db.Conn(ctx))
	defer conn.Close()
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		must(conn.ExecContext(ctx, `SET plan_cache_mode = `+mode))
		must(conn.ExecContext(ctx, `PREPARE keep_bounded AS `+bound))
		rows := must(conn.QueryContext(ctx, `EXPLAIN (ANALYZE, TIMING OFF) EXECUTE keep_bounded(`+strings.Join(values, ",")+`)`))
		var plan []string
		for rows.Next() {
			var line string
			check(t, rows.Scan(&line))
			plan = append(plan, line)
		}
		check(t, rows.Err())
		rows.Close()
		must(conn.ExecContext(ctx, `DEALLOCATE keep_bounded`))
		touched := false
		for _, line := range plan {
			if !strings.Contains(line, "keep_bindings") || !strings.Contains(line, "rows=") {
				continue
			}
			touched = true
			var got, loops int
			if _, err := fmt.Sscanf(line[strings.LastIndex(line, "rows="):], "rows=%d loops=%d", &got, &loops); err != nil || got*loops > max {
				t.Errorf("%s reads %d x %d bindings:\n%s", mode, got, loops, strings.Join(plan, "\n"))
			}
		}
		if !touched {
			t.Errorf("%s does not read keep_bindings:\n%s", mode, strings.Join(plan, "\n"))
		}
	}
	must(conn.ExecContext(ctx, `RESET plan_cache_mode`))
}

// lockOrder records the bindings each binding lock asks for.
type lockOrder struct {
	querier
	keys *[][]any
}

func (q lockOrder) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(query, `SELECT keep_id,title_key,revision,job_need,`) && strings.Contains(query, ` FROM keep_bindings b`) {
		*q.keys = append(*q.keys, args)
	}
	return q.querier.QueryContext(ctx, query, args...)
}

// Bindings are locked in key order across a whole bulk refresh, also when
// its jobs span chunks in the opposite order, and an account reset that
// removes two providers rewrites both waits first.
func TestNeedResetLockOrder(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	var jobs []Job
	for i, provider := range []string{"pb", "pa"} {
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(i + 1))}, owner))
		j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
		j.OwnerNode, j.LeaseUntil, j.Status = "a", clock.db.Add(time.Hour), JobRunning
		j = must(s.UpdateJob(ctx, j))
		j = must(s.Advance(ctx, j, "a", 0, func(_ *Store, j Job, now time.Time, _ bool) (Job, error) {
			j.Status, j.Outcome, j.WaitUntil = JobParked, JobWaiting, now.Add(48*time.Hour)
			j.SetAccountWait(provider, "acct", NeedAdd, now, time.Time{})
			j.SetAccountWait(provider, "acct", NeedAdd, j.FlagAt, time.Time{})
			return j, nil
		}))
		jobs = append(jobs, j)
	}
	checkNeeds(t, s)
	var keys [][]any
	st := *s
	st.db = lockOrder{s.db, &keys}
	ids := []int64{jobs[1].ID}
	for range 256 {
		ids = append(ids, jobs[1].ID)
	}
	check(t, st.refreshJobs(ctx, append(ids, jobs[0].ID)))
	if len(keys) != 2 || keys[0][0].(int64) > keys[1][0].(int64) {
		t.Fatalf("binding locks %v", keys)
	}
	check(t, s.PrepareAccountReads(ctx, map[string]string{}))
	for _, j := range jobs {
		if must(s.Job(ctx, j.ID)).WaitProviderID != "" {
			t.Fatal("wait kept")
		}
	}
	checkNeeds(t, s)
}

// flagsMove changes the warnings from another connection right after the
// attention keys were read, as a commit between two read-committed
// statements would.
type flagsMove struct {
	querier
	move func()
}

func (q flagsMove) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := q.querier.QueryContext(ctx, query, args...)
	if strings.HasPrefix(query, attentionKeys(2)) {
		q.move()
	}
	return rows, err
}

// The attention page is the keys it read, as far as they still hydrate,
// in a caller's read-committed transaction.
func TestNeedAttentionReadCommitted(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("one connection")
	}
	ctx := t.Context()
	var ids []int64
	for i := int64(1); i <= 3; i++ {
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(i)}, owner))
		job := Job{KeepID: k.ID, Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}
		if i == 2 {
			job.Status, job.Outcome = JobDone, JobNone
		}
		must(s.AddJob(ctx, job))
		ids = append(ids, k.ID)
	}
	for _, tc := range []struct {
		name, move string
		want       []int64
	}{
		{"flagged between", `UPDATE keep_bindings SET job_need='exhausted' WHERE keep_id=?`, []int64{ids[0], ids[2]}},
		{"cleared between", `UPDATE keep_bindings SET job_need='' WHERE keep_id=?`, []int64{ids[0]}},
	} {
		target := ids[1]
		if tc.name == "cleared between" {
			target = ids[2]
		}
		tx := must(db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}))
		st := s.WithTx(tx)
		st.db = flagsMove{tx, func() { must(db.ExecContext(ctx, tc.move, target)) }}
		rows := must(st.AttentionPage(ctx, 0, 0, 2, Evidence{}))
		check(t, tx.Rollback())
		var got []int64
		for _, r := range rows {
			got = append(got, r.KeepID)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: page %v, want %v", tc.name, got, tc.want)
		}
		must(db.ExecContext(ctx, `UPDATE keep_bindings SET job_need='' WHERE keep_id=?`, ids[1]))
		must(db.ExecContext(ctx, `UPDATE keep_bindings SET job_need='exhausted' WHERE keep_id=?`, ids[2]))
	}
}

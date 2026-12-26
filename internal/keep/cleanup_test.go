package keep

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Every table of Keep is one from which an account clean-up learns of a torrent that a
// title has, is to have or may go back to, or one that keeps no torrent by itself. A new
// one needs its place here.
func TestTorrentsOfEveryRecord(t *testing.T) {
	where := map[string][]string{
		"by the item (ItemsProtected)":                           {"keep_holds", "keep_routes", "keep_bindings", "keep_dispatches", "keep_jobs"},
		"by the hash (WantedTorrents)":                           {"keep_jobs"},
		"by the torrents of an import (LookedFor)":               {"keep_imports"},
		"by the hash (LeftTorrents)":                             {"keep_holds", "keep_replaced"},
		"none meanwhile (Importing)":                             {"keep_imports"},
		"by the name (LookedFor)":                                {"keep_bindings", "keep_titles", "keep_list_titles", "keep_imports"},
		"what was found or brought, and nothing is taken of yet": {"keep_candidates", "keep_season_candidates", "keep_season_searches", "keep_seasons"},
		"what was tried, or is not to be added":                  {"keep_exclusions", "keep_history", "keep_alerts"},
		"about a torrent that a title holds":                     {"keep_losses", "keep_repairs", "keep_copy_turns"},
		"no torrent": {"keep_titles", "keep_reasons", "keep_members", "keep_show_choices", "keep_lists", "keep_list_titles", "keep_list", "keep_list_reads",
			"keep_account_reads", "keep_account_freezes", "keep_account_full", "keep_identities", "keep_grabs",
			"keep_requests", "keep_request_people", "keep_ask_lists", "keep_ask_titles", "keep_walks", "keep_walk_titles", "keep_import_nzbs"},
	}
	_, db, _ := newTestStore(t)
	left := map[string]bool{}
	for _, tables := range where {
		for _, table := range tables {
			left[table] = true
		}
	}
	query := `SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'keep\_%' ESCAPE '\'`
	if store.DialectOf(db) == store.Postgres {
		query = `SELECT tablename FROM pg_tables WHERE schemaname=current_schema() AND tablename LIKE 'keep\_%' ESCAPE '\'`
	}
	rows := must(db.QueryContext(t.Context(), query))
	defer rows.Close()
	for rows.Next() {
		var table string
		check(t, rows.Scan(&table))
		if !left[table] {
			t.Errorf("%s: how does a clean-up learn of the torrents it names?", table)
		}
		delete(left, table)
	}
	check(t, rows.Err())
	if len(left) > 0 {
		t.Errorf("not there: %v", left)
	}
}

func TestWantedAndLeftTorrents(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	n := int64(0)
	hash := func(i int) string { return fmt.Sprintf("%040x", 0xc0de00+i) }
	pick := func(i int) Pick { return Pick{Version: 1, Source: "s", Release: "r", Content: hash(i)} }
	title := func() Keep {
		n++
		return must(s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))
	}
	job := func(status JobStatus, kind JobKind, record string) {
		k := title()
		must(db.ExecContext(ctx, `DELETE FROM keep_jobs WHERE keep_id=?`, k.ID))
		must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,resume_release,created_at,updated_at) VALUES(?,?,1,1,?,?,?,0,0)`, k.ID, int64(k.TitleKey), kind, status, record))
	}
	hold := func(i int) int64 {
		h := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hash(i)}))
		check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint(i), Origin: OriginMatched, Status: RoutePresent}))
		return h.ID
	}
	answer := func(record string, picks ...Pick) string { return WithAnswer(record, picks, false) }
	repair, season := pick(4), pick(5)
	repair.By, repair.Account = BoundByMatch, "a"
	season.Season, season.Sent = true, true

	job(JobQueued, JobRetry, pick(1).Encode())
	job(JobRunning, JobRetry, pick(2).Encode())
	job(JobParked, JobRetry, pick(3).Encode())
	job(JobParked, JobPutBack, repair.Encode())
	job(JobQueued, JobSeason, season.Encode())
	job(JobParked, JobAdd, answer("", pick(6), pick(7)))
	job(JobParked, JobAdd, answer(`{"v":1,"source":"s","release":"r"}`, pick(8)))
	job(JobQueued, JobUpgrade, answer("", pick(9)))
	job(JobQueued, JobAdd, must(fedOffer{Picks: []Pick{pick(10)}, Was: answer(pick(11).Encode(), pick(12))}.encode()))
	job(JobParked, JobAdd, `{"unknown":["`+hash(13)+`"`) // cut
	mixed := []byte(hash(16))
	for i := range mixed[:38] {
		if i%2 == 0 {
			mixed[i] = strings.ToUpper(string(mixed[i]))[0]
		}
	}
	job(JobQueued, JobAdd, `{"v":1,"source":"s","release":"r","content":"`+string(mixed)+`","waits":"`+hash(90)+` `+hash(17)+`"}`)
	// The notes of a job count beside its record, the last of each. Any that it does not wait
	// for was only seen, whatever became of it.
	noted := func(record string, notes ...Attempt) {
		job(JobParked, JobAdd, record)
		must(db.ExecContext(ctx, `UPDATE keep_jobs SET attempts=? WHERE keep_id=?`, string(must(json.Marshal(notes))), n))
	}
	note := func(i int, outcome string) Attempt {
		return Attempt{ReleaseID: fmt.Sprint(i), Outcome: outcome, Content: hash(i)}
	}
	noted("", note(18, "pending"), note(35, "pending"), note(36, "not-held"), note(35, "not-held"), note(37, "refused"))
	noted(`{"v":1,"source":"s","release":"r"}`, note(19, "unreadable"))
	noted(`{"v":1,"source":"s","release":"r","next":3,"prefix":"x"}`, note(25, "not-held"), note(38, WrongFile))
	noted(`{"v":1,"source":"s","release":"r","waits":"`+hash(26)+`"}`, note(39, "pending"), note(26, "not-held"), note(27, "not-held"), note(28, "unreadable"), note(29, "missing"), Attempt{Outcome: "pending"})
	job(JobFailed, JobRetry, pick(20).Encode())
	job(JobDone, JobRetry, pick(21).Encode())
	job(JobCancelled, JobRetry, pick(22).Encode())
	// A pick that failed is the title's until a person clears it or another job follows.
	job(JobFailed, JobRetry, pick(14).Encode())
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET reason=? WHERE keep_id=?`, ReasonPicked, n))
	job(JobFailed, JobRetry, pick(23).Encode())
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET reason=? WHERE keep_id=?`, ReasonPicked, n))
	must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at) SELECT keep_id,title_key,1,1,kind,'cancelled',0,0 FROM keep_jobs WHERE keep_id=?`, n))

	// A further version is a row of its own: what its jobs name counts as that of the first.
	version := func(i int, slot string, status JobStatus, reason, record string, notes ...Attempt) {
		of := title()
		first := must(s.Bindings(ctx, of.ID))[0]
		first.HoldID, first.BoundBy = hold(i), BoundByMatch
		check(t, s.Bind(ctx, first))
		must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='done' WHERE keep_id=?`, of.ID))
		var id int64
		check(t, db.QueryRowContext(ctx, `INSERT INTO keep_titles(title_key,slot,version_of,created_at,updated_at) VALUES(?,?,?,0,0) RETURNING id`, int64(of.TitleKey), slot, of.ID).Scan(&id))
		must(db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?)`, id, int64(of.TitleKey)))
		must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,reason,resume_release,attempts,created_at,updated_at) VALUES(?,?,1,1,'retry',?,?,?,?,0,0)`,
			id, int64(of.TitleKey), status, reason, record, string(must(json.Marshal(notes)))))
	}
	version(60, "uhd", JobParked, "", `{"v":1,"source":"s","release":"r","waits":"`+hash(40)+`"}`, note(41, "refused"), note(42, "pending"))
	version(61, "uhd", JobQueued, ReasonPicked, pick(43).Encode())
	version(62, "uhd", JobFailed, ReasonPicked, pick(44).Encode())
	version(63, "uhd", JobFailed, "", pick(45).Encode())

	bound := title()
	b := must(s.Bindings(ctx, bound.ID))[0]
	b.HoldID, b.BoundBy = hold(30), BoundByMatch
	check(t, s.Bind(ctx, b))
	hold(31) // no title has it now
	replaced := func(i int, protocol string) {
		must(db.ExecContext(ctx, `INSERT INTO keep_replaced(keep_id,protocol,content_key,why,at) VALUES(?,?,?,'resolution',1)`, bound.ID, protocol, hash(i)))
	}
	replaced(33, "torrent")
	replaced(34, "usenet")

	var asked []string
	for i := range 46 {
		asked = append(asked, hash(i))
	}
	named := func(ids ...int) (out []string) {
		for _, i := range ids {
			out = append(out, hash(i))
		}
		return out
	}
	wanted := func(hashes []string) (map[string]bool, error) {
		got, _, err := s.WantedTorrents(ctx, hashes)
		return got, err
	}
	seen := func(hashes []string) (map[string]bool, error) {
		_, got, err := s.WantedTorrents(ctx, hashes)
		return got, err
	}
	for _, tc := range []struct {
		name string
		read func() (map[string]bool, error)
		want []string
	}{
		{"wanted", func() (map[string]bool, error) { return wanted(asked) }, named(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 16, 17, 18, 19, 26, 28, 29, 39, 40, 42, 43, 44)},
		{"wanted, of one", func() (map[string]bool, error) { return wanted(named(12)) }, named(12)},
		{"wanted, of one in both", func() (map[string]bool, error) { return wanted(named(16)) }, named(16)},
		{"wanted, of one in the notes", func() (map[string]bool, error) { return wanted(named(18)) }, named(18)},
		{"wanted, not the one in the notes", func() (map[string]bool, error) { return wanted(named(37)) }, nil},
		{"wanted, asked in capitals", func() (map[string]bool, error) { return wanted([]string{strings.ToUpper(hash(16))}) }, named(16)},
		{"wanted, of no hash", func() (map[string]bool, error) { return wanted([]string{""}) }, nil},
		{"wanted, not the one", func() (map[string]bool, error) { return wanted(named(20)) }, nil},
		{"left", func() (map[string]bool, error) { return s.LeftTorrents(ctx, asked) }, named(31, 33)},
		{"left, of none", func() (map[string]bool, error) { return s.LeftTorrents(ctx, nil) }, nil},
		{"seen", func() (map[string]bool, error) { return seen(asked) }, named(25, 27, 35, 36, 37, 38, 41)},
		{"seen, of one", func() (map[string]bool, error) { return seen(named(27)) }, named(27)},
		{"seen, but it is wanted", func() (map[string]bool, error) { return seen(named(18)) }, nil},
		{"seen, and refused", func() (map[string]bool, error) { return seen(named(37)) }, named(37)},
	} {
		got, err := tc.read()
		if err != nil || !slices.Equal(slices.Sorted(maps.Keys(got)), tc.want) {
			t.Errorf("%s: %v %v, want %v", tc.name, got, err, tc.want)
		}
	}
	// More than one statement asks for.
	many := make([]string, 450)
	for i := range many {
		many[i] = hash(1000 + i)
	}
	if got, err := s.LeftTorrents(ctx, append(many, hash(31))); err != nil || len(got) != 1 {
		t.Errorf("of many: %v %v", got, err)
	}
}

// The questions about one torrent go by the indexes that were made for them, however many
// records there are.
func TestCleanupIndexes(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	many := `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5000) `
	must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,reason,created_at,updated_at) `+many+`SELECT ?,?,1,1,'add','done','',0,0 FROM n`, k.ID, int64(k.TitleKey)))
	must(db.ExecContext(ctx, `INSERT INTO keep_replaced(keep_id,protocol,content_key,why,at) `+many+`SELECT ?,CASE WHEN i%2=0 THEN 'torrent' ELSE 'usenet' END,'key ' || i,'resolution',1 FROM n`, k.ID))
	must(db.ExecContext(ctx, `ANALYZE keep_jobs`))
	must(db.ExecContext(ctx, `ANALYZE keep_replaced`))
	plan := explain(t, db, wantedSQL, nil)
	for _, index := range []string{"keep_jobs_active", "keep_jobs_failed_pick"} {
		if !strings.Contains(plan, index) {
			t.Errorf("%s not used:\n%s", index, plan)
		}
	}
	plan = explain(t, db, leftSQL(1), []any{"key 2", "key 2"})
	if !strings.Contains(plan, "keep_replaced_content") {
		t.Errorf("keep_replaced_content not used:\n%s", plan)
	}
}

// An import that is not done with a title may take its copy from a torrent by its hash, or from
// any that has a file of the very size, whatever it is called. One that is done takes nothing.
func TestImportNamesWhatItCouldTake(t *testing.T) {
	s, db, _ := newTestStore(t)
	film := ImportTitle{Name: "Film", Wanted: true, Copies: []ImportCopy{{File: 1, Size: 43, Name: "Old"}}}
	byHash := ImportTitle{Name: "Film", Wanted: true, Copies: []ImportCopy{{File: 1, Hash: strings.ToUpper(hashOf(10))}}}
	show := ImportTitle{Name: "Show", Show: true, Copies: []ImportCopy{{File: 1, Size: 11}, {File: 2, Size: 43}}, Episodes: []ImportEpisode{{Season: 1, Episode: 1, File: 1}, {Season: 1, Episode: 2, File: 2}}}
	sizeless := ImportTitle{Name: "Film", Wanted: true, Copies: []ImportCopy{{File: 1, Name: "Old"}}}
	for _, tc := range []struct {
		name  string
		title ImportTitle
		files []int64
		want  bool
	}{
		{"a film by its torrent", byHash, []int64{7}, true},
		{"a film by its size", film, []int64{43}, true},
		{"a film by the size of a pack's second file", film, []int64{7, 43}, true},
		{"an episode by its size", show, []int64{43}, true},
		{"neither", film, []int64{4, 3, 430}, false},
		{"neither, a show", show, []int64{12}, false},
		{"a size that nobody knows", sizeless, []int64{43, 0}, false},
		{"a name that reads like a size", ImportTitle{Name: `{"size":43}`, Copies: []ImportCopy{{File: 1, Name: `"size":43`}}}, []int64{43}, false},
		{"files that nobody knows", film, nil, true},
		{"no copy at all", ImportTitle{Name: "Film", Wanted: true}, nil, false},
	} {
		for _, step := range []int{ImportRead, ImportHistory, ImportReady, ImportConfirmed, ImportMissing, ImportGivenUp, ImportKept} {
			must(db.ExecContext(t.Context(), `DELETE FROM keep_imports`))
			must(db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,by_id,step,detail,created_at) VALUES('s',1,1,?,?,1),('s',2,1,?,'{"name":"Another","copies":[{"name":"x"}]}',1)`, step, string(must(json.Marshal(tc.title))), step))
			if got := must(s.ImportNames(t.Context(), hashOf(10), tc.files)); got != (tc.want && step != ImportKept) {
				t.Errorf("%s, step %d: %t", tc.name, step, got)
			}
		}
	}
}

// Until an import is done any item can be the copy of one of its titles. One of a title
// that nothing was there for has its name (LookedFor).
func TestImporting(t *testing.T) {
	s, db, _ := newTestStore(t)
	now := ms(must(s.DatabaseTime(t.Context())))
	if got, err := s.Importing(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("none: %v %v", got, err)
	}
	for step, want := range map[int]ImportState{ImportRead: ImportIsRead, ImportHistory: ImportIsRead, ImportReady: ImportIsReady, ImportConfirmed: ImportRuns, ImportMissing: "", ImportKept: ImportRuns} {
		must(db.ExecContext(t.Context(), `DELETE FROM keep_imports`))
		must(db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,by_id,step,detail,created_at) VALUES('s',1,1,?,'{}',?)`, step, now))
		got, err := s.Importing(t.Context())
		if err != nil || (len(got) == 1) != (want != "") || want != "" && got[0] != (ImportUnderWay{"s", want}) {
			t.Errorf("step %d: %v %v, want %q", step, got, err, want)
		}
	}
	// One that is weeks old and was never confirmed is over, and no other.
	for step, want := range map[int]int{ImportRead: 0, ImportHistory: 0, ImportReady: 0, ImportConfirmed: 1, ImportKept: 1} {
		must(db.ExecContext(t.Context(), `UPDATE keep_imports SET step=?,created_at=?`, step, now-ms(time.UnixMilli(0).Add(importForget+time.Hour))))
		if got, err := s.Importing(t.Context()); err != nil || len(got) != want {
			t.Errorf("old, step %d: %v %v", step, got, err)
		}
	}
	// One that was stopped has only shows left that are kept. Others go by themselves.
	stopped := must(json.Marshal(ImportTitle{Stopped: true}))
	for i, detail := range []string{string(stopped), `{"title":"\"stopped\":true"}`} {
		must(db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,by_id,step,detail,created_at) VALUES(?,1,1,?,?,0),(?,2,1,?,?,0)`, fmt.Sprint(i), ImportKept, detail, fmt.Sprint(i), ImportKept, detail))
	}
	if got, err := s.Importing(t.Context()); err != nil || !slices.Contains(got, ImportUnderWay{"0", ImportEnds}) || !slices.Contains(got, ImportUnderWay{"1", ImportRuns}) {
		t.Errorf("stopped: %v %v", got, err)
	}
	// Every step there is has a word about it above.
	if ImportKept != 5 {
		t.Error("a new step: does it name a copy on an account?")
	}
}

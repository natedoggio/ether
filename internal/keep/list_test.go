package keep

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// nameTables makes the parts the list reads of the catalogue's titles and of
// the resolver's pins, whose packages these tests do not load.
func nameTables(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS catalog_titles(key BIGINT PRIMARY KEY, type TEXT NOT NULL DEFAULT 'movie', title TEXT NOT NULL DEFAULT '', year INTEGER NOT NULL DEFAULT 0,
 show_title TEXT NOT NULL DEFAULT '', season INTEGER NOT NULL DEFAULT 0, episode INTEGER NOT NULL DEFAULT 0, show_key BIGINT NOT NULL DEFAULT 0)`,
		`CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`,
	} {
		must(db.ExecContext(t.Context(), q))
	}
}

// newListWorld is a readyWorld whose store indexes the list, with accounts
// p (Alpha) and q (Beta) and its first full read done.
func newListWorld(t *testing.T) (*readyWorld, *Mirror) {
	t.Helper()
	w := newReadyWorld(t)
	nameTables(t, w.db)
	w.s.IndexList(func() ListAccounts {
		return ListAccounts{Configured: w.configured(), Services: []ListService{{"p", "Alpha"}, {"q", "Beta"}}}
	})
	w.account("p", "cred", "a")
	w.account("q", "cred-q", "b")
	m := w.mirror()
	w.rebuild(m)
	return w, m
}

func (w *readyWorld) rebuild(m *Mirror) {
	w.t.Helper()
	m.needFull.Store(true)
	reloadOnce(w.t, m, w.s)
	check(w.t, m.list.read(w.t.Context(), w.s))
}

// follow has the record read what it heard of, and the list after it.
func (w *readyWorld) follow(m *Mirror) {
	w.t.Helper()
	settle(w.t, m, w.s)
	check(w.t, m.list.read(w.t.Context(), w.s))
}

func (w *readyWorld) named(key core.RatingKey, title string, year int) {
	w.t.Helper()
	must(w.db.ExecContext(w.t.Context(), `INSERT INTO catalog_titles(key,title,year) VALUES(?,?,?)`, key, title, year))
}

func (w *readyWorld) evidence() Evidence { return Evidence{Configured: w.configured()} }

func (w *readyWorld) query(text, status, sort, dir string, page, limit int) KeptList {
	w.t.Helper()
	return must(Service{Store: w.s}.Query(w.t.Context(), Principal{Owner: true}, must(NewListQuery(text, status, sort, dir, false)), page, limit, w.evidence()))
}

func listed(l KeptList) (out []int64) {
	for _, k := range l.Keeps {
		out = append(out, k.ID)
	}
	return out
}

// exact fails unless every keep's stored row says what the page reads of it.
func (w *readyWorld) exact(name string) {
	w.t.Helper()
	ctx := w.t.Context()
	page := must(w.s.Page(ctx, 0, 1000, w.evidence()))
	var ids []int64
	for _, k := range page.Keeps {
		ids = append(ids, k.ID)
	}
	stored := must(w.s.storedList(ctx, ids, ""))
	for _, k := range page.Keeps {
		if !Listed(k.Reasons) {
			continue // staleList finds a row it should not have
		}
		// In several versions a title has the status of the worst (TestVersionTotals), the
		// state of each, whether any has a copy if the worst has none, and a warning if one has.
		got, row := stored[k.ID], k.Lead()
		var states []string
		warns := false
		for _, r := range k.Rows {
			states = append(states, strings.TrimPrefix(r.Version+" "+r.State.String(), " "))
			warns = warns || r.Warning != ""
		}
		state := strings.Join(states, "\n")
		if row.Status() != StatusReady && slices.ContainsFunc(k.Rows, TitleRow.Plays) {
			state += stateHere
		}
		if got.state != state || got.status != row.Status() || got.warning != store.BoolInt(warns) {
			w.t.Errorf("%s: keep %d is stored as %s/%d/%d, reads %s/%s/%q", name, k.ID, got.state, got.status, got.warning, row.State, row.Status(), row.Warning)
		}
	}
	accounts, _ := w.s.listAccounts()
	if stale := must(w.s.staleList(ctx, nil, page.Keeps, accounts)); len(stale) != 0 {
		w.t.Errorf("%s: rows %v differ", name, stale)
	}
	if gone := must(w.s.listOrphans(ctx)); len(gone) != 0 {
		w.t.Errorf("%s: rows %v have no keep", name, gone)
	}
}

// Every state that has a name has the status the list documents, with and
// without a job at work. A new detail or need fails here until it is given
// one.
func TestListStatusOfEveryState(t *testing.T) {
	want := map[string]string{ // with a job at work
		"ready": "ready", "not-held/looking": "looking", "not-held/looking-another": "looking", "not-held/downloading": "downloading",
		"not-held/waiting": "waiting", "not-held/not-released": "waiting", "not-held/no-release": "waiting", "not-held/adds-off": "waiting", "not-held/left": "waiting", "not-held/unconfirmed": "waiting", "not-held/refused": "waiting",
		"needs-you/nothing-added": "problem", "needs-you/gone-from-account": "problem", "needs-you/account-full-or-paused": "problem",
		"needs-you/pin-unavailable": "problem", "needs-you/removed-repeatedly": "problem", "needs-you/select-files": "problem", "needs-you/failed-on-account": "problem",
		"needs-you/renumbered": "problem",
	}
	states := []State{{Kind: Ready}}
	for d := range detailNames[1:] {
		states = append(states, State{Kind: NotHeld, Detail: Detail(d + 1)})
	}
	for n := range needNames[1:] {
		states = append(states, State{Kind: NeedsYou, Need: Need(n + 1)})
	}
	if len(kindNames) != 4 || len(states) != len(want) {
		t.Errorf("%d kinds and %d states, want 4 and %d", len(kindNames), len(states), len(want))
	}
	for _, state := range states {
		for _, working := range []bool{true, false} {
			status := want[state.String()]
			if state.Detail == Looking && !working {
				status = "problem"
			}
			if got, known := listStatus(state, working); status == "" || !known || got.String() != status {
				t.Errorf("%s, working %v: %s, known %v; want %q", state, working, got, known, status)
			}
		}
	}
	// One without a rule is still listed.
	if got, known := listStatus(State{Kind: NotHeld, Detail: Detail(len(detailNames))}, true); known || got != StatusProblem {
		t.Errorf("a detail nobody knows is %s, known %v", got, known)
	}
}

// The stored row is right after every write that can change it: each job
// outcome, a binding, a loss, a pick's failed open, settings and the Unkeep.
func TestListFollowsWrites(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, owner))
	w.exact("kept")
	j := must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	w.exact("job")
	statuses := map[string]bool{}
	for _, status := range []JobStatus{JobQueued, JobParked} {
		for _, outcome := range jobOutcomes {
			j.Status, j.Outcome, j.Park, j.WaitUntil = status, outcome, "", time.Time{}
			if status == JobParked {
				j.Park, j.WaitUntil = ParkEvidence, Passive
			}
			j = must(w.s.UpdateJob(ctx, j))
			w.exact(fmt.Sprint(status, " ", outcome))
			statuses[w.query("", "", "", "", 1, 1).Keeps[0].Rows[0].Status().String()] = true
		}
	}
	for _, outcome := range []JobOutcome{JobExhausted, JobSelectionStopped, JobWaitedTooLong} {
		next := must(w.s.SupersedeJob(ctx, j, JobRetry))
		w.exact("superseded")
		next.Status, next.Outcome = JobFailed, outcome
		must(w.s.UpdateJob(ctx, next))
		w.exact(fmt.Sprint("failed ", outcome))
		j = must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
		w.exact("again")
	}
	if fmt.Sprint(statuses) != "map[downloading:true looking:true problem:true waiting:true]" {
		t.Errorf("the job outcomes gave %v", statuses)
	}

	film, h := w.readyFilm(2, "p", "a")
	w.exact("ready")
	if l := w.query("", "ready", "", "", 1, 10); !slices.Equal(listed(l), []int64{film.ID}) {
		t.Fatalf("ready lists %v", listed(l))
	}
	h.Name, h.Size = "Film.Two.2001.2160p.WEB-DL.H265", 700
	must(w.s.PutHold(ctx, h))
	w.exact("named release")
	if l := w.query("2160p", "", "", "", 1, 10); !slices.Equal(listed(l), []int64{film.ID}) {
		t.Fatalf("the release name finds %v", listed(l))
	}
	route := Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "item2", Origin: OriginMatched, Status: RoutePending, Selection: Selection{All: true}, SeenAt: testEpoch}
	check(t, w.s.PutRoute(ctx, route))
	w.exact("pending copy")
	if l := w.query("", "ready", "", "", 1, 10); l.Total != 0 {
		t.Fatalf("ready lists %v without a present copy", listed(l))
	}
	route.Status = RoutePresent
	check(t, w.s.PutRoute(ctx, route))
	w.exact("present copy")
	if gone := must(w.s.RemoveReason(ctx, film.ID, owner)); !gone {
		t.Fatal("still kept")
	}
	w.exact("unkept")
	if l := w.query("", "", "", "", 1, 10); l.Total != 1 {
		t.Fatalf("%d titles after an Unkeep", l.Total)
	}
}

// What changes without a write of Keep's is found by the Ready record's
// reads: at once for a pin, a vault record or the accounts, of a title that
// is Ready or not, and by the full read for a name and for what a server of
// an older version wrote or removed.
func TestListFollowsEvidence(t *testing.T) {
	w, m := newListWorld(t)
	ctx := t.Context()
	film, _ := w.readyFilm(1, "p", "a")
	other, _ := w.readyFilm(2, "p", "a")
	m.MarkAll() // nothing listens to the store here
	w.follow(m)
	w.exact("start")
	status := func(id int64) string {
		t.Helper()
		return must(w.s.storedList(ctx, []int64{id}, ""))[id].status.String()
	}
	pin := func(q string, args ...any) {
		t.Helper()
		must(w.db.ExecContext(ctx, q, args...))
		m.MarkTitle(film.TitleKey)
		w.follow(m)
		w.exact(q)
	}
	before := status(film.ID)
	pin(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'elsewhere','{}',1)`, film.TitleKey)
	if before != "ready" || status(film.ID) == "ready" {
		t.Fatalf("%s, and %s with an unavailable pin", before, status(film.ID))
	}
	// The title is not Ready now, and is still heard.
	pin(`DELETE FROM resolver_pins WHERE rating_key=?`, film.TitleKey)
	if status(film.ID) != "ready" {
		t.Fatalf("%s without the pin", status(film.ID))
	}
	key := w.descriptor(2, 1)
	for _, crc := range []int64{1, 102} {
		w.descriptor(2, crc)
		m.MarkVault(key)
		w.follow(m)
		w.exact(fmt.Sprint("vault ", crc))
		if got := status(other.ID); (got == "ready") != (crc == 102) {
			t.Fatalf("%s with descriptor %d", got, crc)
		}
	}
	w.creds["p"] = "rotated"
	m.MarkAll()
	w.follow(m)
	w.exact("credential")
	if status(film.ID) == "ready" {
		t.Fatal("ready on an account that is not configured")
	}

	// A keep an older server ended is heard as evidence of it.
	third, _ := w.readyFilm(3, "p", "a")
	must(w.db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=?`, third.ID))
	m.Mark(EvidenceKeep(third.ID))
	w.follow(m)
	w.exact("ended elsewhere")

	w.named(film.TitleKey, "Late Name", 1999)
	must(w.db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=?`, other.ID))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) VALUES(900,?,'HD',0,0)`, core.MovieKey(9)))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(900,?)`, core.MovieKey(9)))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_reasons(keep_id,reason,created_at) VALUES(900,'owner',0)`))
	w.rebuild(m)
	w.exact("full read")
	if l := w.query("late 1999", "", "", "", 1, 10); !slices.Equal(listed(l), []int64{film.ID}) {
		t.Fatalf("%v", listed(l))
	}
	// Without a list, as after a restore of an older backup, it is built again.
	must(w.db.ExecContext(ctx, `DELETE FROM keep_list`))
	w.rebuild(m)
	w.exact("rebuilt")
}

// Until the first full read the list says it is being built; before its
// table is recorded, writes go on without it.
func TestListPending(t *testing.T) {
	w := newReadyWorld(t)
	nameTables(t, w.db)
	ctx := t.Context()
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.configured()} })
	must(w.db.ExecContext(ctx, `UPDATE schema_migrations SET version=925 WHERE component='keep' AND version=25`))
	must(w.db.ExecContext(ctx, `ALTER TABLE keep_list RENAME TO later`))
	w.account("p", "cred", "a")
	w.readyFilm(1, "p", "a")
	pending := func(when string) {
		t.Helper()
		if _, err := (Service{Store: w.s}).Query(ctx, Principal{Owner: true}, must(NewListQuery("", "", "", "", false)), 1, 10, w.evidence()); !errors.Is(err, ErrPending) {
			t.Fatalf("%s: %v", when, err)
		}
	}
	pending("before the upgrade")
	m := w.mirror()
	m.needFull.Store(true)
	reloadOnce(t, m, w.s) // Play's record does not wait for the list
	if err := m.list.read(ctx, w.s); !errors.Is(err, ErrPending) || m.Len() != 1 || !m.list.full {
		t.Fatalf("a read before the upgrade: %v, %d Ready, reads again %v", err, m.Len(), m.list.full)
	}
	must(w.db.ExecContext(ctx, `ALTER TABLE later RENAME TO keep_list`))
	must(w.db.ExecContext(ctx, `UPDATE schema_migrations SET version=25 WHERE component='keep' AND version=925`))
	pending("before the first read")
	check(t, m.list.read(ctx, w.s))
	w.exact("built")
	if l := w.query("", "", "", "", 1, 10); l.Total != 1 {
		t.Fatalf("%+v", l)
	}
}

// After an upgrade, and after a restore of a backup from before the list or
// with it, the first full read makes every row right; until then the list
// says that it is being built.
func TestListUpgradeAndRestore(t *testing.T) {
	ctx := t.Context()
	accounts := func() ListAccounts { return ListAccounts{Configured: map[string]string{"p": "cred"}} }
	open := func(db *sql.DB) *readyWorld {
		w := &readyWorld{t: t, db: db, s: fixedStore(db), creds: accounts().Configured}
		must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
		nameTables(t, db)
		w.s.IndexList(accounts)
		return w
	}
	read := func(w *readyWorld) (KeptList, error) {
		return Service{Store: w.s}.Query(ctx, Principal{Owner: true}, ListQuery{}, 1, 10, w.evidence())
	}
	complete := func(name string, w *readyWorld) {
		t.Helper()
		w.rebuild(w.mirror())
		w.exact(name)
		if l := must(read(w)); l.Total != 2 || l.Statuses[StatusProblem] != 1 || l.Statuses[StatusLooking] != 1 {
			t.Fatalf("%s: %+v", name, l)
		}
	}
	old := must(openOlder(ctx, 23))
	defer old.Close()
	w := open(old)
	for n, job := range []Job{{Status: JobFailed, Outcome: JobExhausted}, {}} {
		job.KeepID, job.Kind = must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(n + 1))}, owner)).ID, JobAdd
		must(w.s.AddJob(ctx, job))
	}
	export := func(db *sql.DB) *bytes.Buffer {
		var buf bytes.Buffer
		check(t, store.ExportLogical(ctx, db, &buf))
		return &buf
	}
	restore := func(name string, backup *bytes.Buffer) {
		t.Helper()
		db := store.OpenTest(t)
		must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
		nameTables(t, db)
		check(t, store.ImportLogical(ctx, db, backup))
		to := open(db)
		if _, err := read(to); !errors.Is(err, ErrPending) {
			t.Fatalf("%s, before the first read: %v", name, err)
		}
		complete(name, to)
	}
	restore("older backup", export(old))
	if store.DialectOf(old) == store.Postgres {
		old.SetMaxIdleConns(0) // drop the dump's prepared SELECT *
		old.SetMaxIdleConns(2)
	}
	check(t, store.Migrate(ctx, old))
	w = open(old)
	if _, err := read(w); !errors.Is(err, ErrPending) {
		t.Fatalf("upgraded, before the first read: %v", err)
	}
	complete("upgraded", w)
	restore("backup with the list", export(old))
}

// Every sort both ways, on both engines alike: unknown values are last
// whichever way, equal ones stay in the order they were kept (newest first is
// that order reversed), and pages of
// any size join into the whole list.
func TestListSort(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	add := func(n int, title, name string, size int64, provider, fp string) int64 {
		key := core.MovieKey(int64(n))
		if title != "" {
			w.named(key, title, 2001)
		}
		k := must(w.s.Add(ctx, Keep{TitleKey: key}, owner))
		if name != "" {
			h := must(w.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("rel", n), Protocol: core.ProtocolTorrent, ContentKey: hashOf(n), VaultKey: w.descriptor(n, 7), Name: name, Size: size}))
			if provider != "" {
				check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: provider, AccountFP: fp, ItemID: fmt.Sprint(n), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
			}
			w.bind(k, h, true)
		}
		return k.ID
	}
	a := add(1, "The Birch", "Film.One.2001.1080p.WEB-DL.H264", 500, "q", "b")
	b := add(2, "", "", 0, "", "")
	c := add(3, "Cedar 10", "Film.Three.2001.2160p.BluRay.HDR10.H265", 100, "p", "a")
	d := add(4, "cedar 2", "Film.Four.2001.1080p.BluRay.H264", 900, "p", "a")
	e := add(5, "Zebra", "words only", 0, "", "")
	f := add(6, "The Birch", "Film.Six.2001.2160p.BluRay.DV.HDR10.H265", 500, "q", "b")
	w.exact("seeded")
	for _, tc := range []struct {
		sort      string
		asc, desc []int64
	}{
		{"", []int64{a, b, c, d, e, f}, []int64{f, e, d, c, b, a}}, // all kept in one moment
		{"title", []int64{a, f, d, c, e, b}, []int64{e, c, d, a, f, b}},
		{"quality", []int64{a, d, c, f, b, e}, []int64{f, c, d, a, b, e}},
		{"size", []int64{c, a, f, d, b, e}, []int64{d, a, f, c, b, e}},
		{"account", []int64{c, d, a, f, b, e}, []int64{a, f, c, d, b, e}},
		{"status", []int64{b, e, a, c, d, f}, []int64{a, c, d, f, b, e}},
	} {
		for dir, want := range map[string][]int64{"asc": tc.asc, "desc": tc.desc} {
			for _, limit := range []int{1, 4, 10} {
				var got []int64
				for page := 1; page <= 6/limit+1; page++ {
					l := w.query("", "", tc.sort, dir, page, limit)
					if l.Total != 6 {
						t.Fatalf("total %d", l.Total)
					}
					got = append(got, listed(l)...)
				}
				if !slices.Equal(got, want) {
					t.Errorf("%q %s by %d: %v, want %v", tc.sort, dir, limit, got, want)
				}
			}
		}
	}
	must(w.db.ExecContext(ctx, `UPDATE keep_titles SET created_at=created_at-? WHERE id=?`, 5, c))
	w.rebuild(w.mirror())
	if got := listed(w.query("", "", "kept", "desc", 1, 10)); !slices.Equal(got, []int64{f, e, d, b, a, c}) {
		t.Errorf("newest first: %v", got)
	}
}

// Episodes are under their show, by number.
func TestListEpisodes(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	var want []int64
	for _, e := range [][2]int{{2, 1}, {1, 10}, {1, 2}} {
		key := core.EpisodeKey(9, e[0], e[1])
		must(w.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,title,show_title,season,episode) VALUES(?,?,'The Bay',?,?)`, key, fmt.Sprint("Part ", e[1]), e[0], e[1]))
		want = append([]int64{must(w.s.Add(ctx, Keep{TitleKey: key}, owner)).ID}, want...)
	}
	w.named(core.MovieKey(1), "Bay Leaf", 2001)
	want = append(want, must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner)).ID)
	if got := listed(w.query("", "", "title", "", 1, 10)); !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	for text, n := range map[string]int{"bay": 4, "part 10": 1, "part": 3} {
		if l := w.query(text, "", "", "", 1, 10); l.Total != n {
			t.Errorf("%q finds %d, want %d", text, l.Total, n)
		}
	}
}

// The search reads names, years and shown release names, ignoring case,
// accents and punctuation. A hidden name is in no answer, no total and no
// count, whichever part of it is asked for.
func TestListSearch(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	secret := "https://tracker.example/dl/9f8e7d?passkey=quokka"
	for n, film := range []struct{ title, release string }{{"Café Noir", "Cafe.Noir.2001.1080p.WEB-DL.H264-GRP"}, {"100% Harbour_Lights", secret}, {"Плащ", ""}, {"The Ocean’s Edge", ""}} {
		k, h := w.readyFilm(n+1, "p", "a")
		w.named(k.TitleKey, film.title, 2001+n)
		must(w.db.ExecContext(ctx, `UPDATE keep_holds SET name=? WHERE id=?`, film.release, h.ID))
	}
	w.rebuild(w.mirror())
	for text, want := range map[string]int{
		"": 4, "  ": 4, "cafe": 1, "CAFÉ noir": 1, "noir café": 1, "2001": 1, "200": 4, "web dl": 1, "grp 1080p": 1, "ПЛАЩ": 1,
		"harbour": 1, "oceans": 1, "ocean's": 1, "OCEAN’S": 1, "ocean s": 1, "noir noir": 1, "100%": 1, "harbour_lights": 1, "%": 0, "_": 0, `\`: 0, "' OR 1=1 --": 0, "\x00": 0,
		"quokka": 0, "tracker": 0, "passkey": 0, "9f8e7d": 0, "hidden": 0,
	} {
		l := w.query(text, "", "", "", 1, 10)
		n := 0
		for _, c := range l.Statuses {
			n += c
		}
		if l.Total != want || len(l.Keeps) != want || n != want {
			t.Errorf("%q: %d titles, total %d, counts %v; want %d", text, len(l.Keeps), l.Total, l.Statuses, want)
		}
	}
	if q := must(NewListQuery("noir Noir", "", "", "", false)); len(q.words) != 1 {
		t.Errorf("looked for twice: %v", q.words)
	}
	var stored int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_list WHERE search LIKE '%quokka%' OR search LIKE '%tracker%'`).Scan(&stored))
	if stored != 0 {
		t.Error("a hidden name is stored for the search")
	}
	for _, q := range [][4]string{{strings.Repeat("a", 101)}, {"\xff"}, {"", "held"}, {"", "", "added"}, {"", "", "title", "up"}} {
		if _, err := NewListQuery(q[0], q[1], q[2], q[3], false); !errors.Is(err, ErrListQuery) {
			t.Errorf("%q: %v", q, err)
		}
	}
}

// The counts are of the search alone, the total of the search, the status
// and the warning, and a Ready title can carry a warning.
func TestListCounts(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	var films []int64
	for n := 1; n <= 3; n++ {
		k, _ := w.readyFilm(n, "p", "a")
		w.named(k.TitleKey, fmt.Sprint("Lamp ", n), 0)
		films = append(films, k.ID)
	}
	must(w.s.AddJob(ctx, Job{KeepID: films[0], Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
	bare := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(4)}, owner))
	must(w.s.AddJob(ctx, Job{KeepID: bare.ID, Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
	w.rebuild(w.mirror()) // the names came later
	w.exact("seeded")
	for _, tc := range []struct {
		text, status string
		warning      bool
		total        int
		counts       string
		warnings     int
	}{
		{"", "", false, 4, "map[problem:1 ready:3]", 2},
		{"", "ready", false, 3, "map[problem:1 ready:3]", 2},
		{"", "ready", true, 1, "map[problem:1 ready:3]", 2},
		{"", "", true, 2, "map[problem:1 ready:3]", 2},
		{"lamp", "problem", false, 0, "map[ready:3]", 1},
		{"lamp 2", "", false, 1, "map[ready:1]", 0},
	} {
		l := must(Service{Store: w.s}.Query(ctx, Principal{Owner: true}, must(NewListQuery(tc.text, tc.status, "", "", tc.warning)), 1, 10, w.evidence()))
		if l.Total != tc.total || len(l.Keeps) != tc.total || fmt.Sprint(l.Statuses) != tc.counts || l.Warnings != tc.warnings {
			t.Errorf("%+v: %d of %d, %v, %d warnings", tc, len(l.Keeps), l.Total, l.Statuses, l.Warnings)
		}
	}
	row := w.query("lamp 1", "", "", "", 1, 1).Keeps[0].Rows[0]
	if row.State.Kind != Ready || row.Warning != "nothing-added" || !row.WarningAt.Equal(testEpoch) {
		t.Errorf("%s with warning %q at %v", row.State, row.Warning, row.WarningAt)
	}
	if l := w.query("", "", "", "", 9, 10); l.Total != 4 || len(l.Keeps) != 0 {
		t.Errorf("past the end: %+v", l)
	}
	if _, err := (Service{Store: w.s}).Query(ctx, Principal{}, ListQuery{}, 1, 1, Evidence{}); !errors.Is(err, ErrForbidden) {
		t.Errorf("anyone may read the list: %v", err)
	}
}

// A frozen account is named while its provider is configured with the
// credential it was read with.
func TestListFrozen(t *testing.T) {
	w, _ := newListWorld(t)
	must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('b',?),('unknown',1)`, ms(testEpoch)))
	if l := w.query("", "", "", "", 1, 10); len(l.Frozen) != 1 || l.Frozen[0].ProviderID != "q" || !l.Frozen[0].At.Equal(testEpoch) {
		t.Fatalf("%+v", l.Frozen)
	}
	w.creds["q"] = "other"
	if l := w.query("", "", "", "", 1, 10); len(l.Frozen) != 0 {
		t.Fatalf("%+v", l.Frozen)
	}
}

// A write that changes a title's row, who keeps it or an account's freeze is
// told once, after its commit; one that changes neither is not, and neither
// is a read that finds every row right. One that touches very many keeps
// leaves them to a full read.
func TestListChange(t *testing.T) {
	w, m := newListWorld(t)
	ctx := t.Context()
	heard := 0
	defer w.s.OnListChange(func() { heard++ })()
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	if heard != 2 {
		t.Fatalf("%d changes for a keep and its job", heard)
	}
	j.Tried++ // progress the list does not order or filter by
	must(w.s.UpdateJob(ctx, j))
	w.rebuild(m)
	if heard != 2 {
		t.Fatalf("%d changes after writes that change no row", heard)
	}
	must(w.s.RemoveReason(ctx, k.ID, owner))
	if heard != 3 {
		t.Fatalf("%d changes after an Unkeep", heard)
	}
	_, h := w.readyFilm(2, "p", "a")
	heard = 0
	second := Route{HoldID: h.ID, ProviderID: "q", AccountFP: "b", ItemID: "other", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}
	for range 2 {
		check(t, w.s.PutRoute(ctx, second))
	}
	if heard != 0 {
		t.Fatalf("%d changes for a second copy, which moves no title", heard)
	}
	other := Reason{Reason: "owner", Source: "2"}
	film := must(w.s.Find(ctx, core.MovieKey(2), ScopeTitle, AutoSlot))
	for range 2 {
		must(w.s.Add(ctx, Keep{TitleKey: film.TitleKey, Profile: "4K"}, other))
	}
	if heard != 1 {
		t.Fatalf("%d changes for a second person who keeps the title twice", heard)
	}
	for range 2 {
		must(w.s.RemoveReason(ctx, film.ID, other))
	}
	if heard != 2 {
		t.Fatalf("%d changes after that person left", heard)
	}
	must(w.db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('b',?)`, ms(testEpoch)))
	check(t, Service{Store: w.s}.ConfirmAccountLoss(ctx, Principal{Owner: true}, "b", setOf(t, w.s, "b")))
	if heard != 3 {
		t.Fatalf("%d changes after a freeze was confirmed", heard)
	}
	must(w.db.ExecContext(ctx, `DELETE FROM keep_titles`))
	w.rebuild(m)

	var ids []int64
	for n := range listInline + 1 {
		ids = append(ids, must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(n + 10))}, owner)).ID)
	}
	left := 0
	defer w.s.onListLeft(func() { left++ })()
	must(w.db.ExecContext(ctx, `DELETE FROM keep_list`))
	touch := func(ids []int64) {
		check(t, w.s.tx(ctx, func(tx *sql.Tx) error {
			for _, id := range ids {
				w.s.WithTx(tx).touchKeep(id)
			}
			return nil
		}))
	}
	touch(ids[:listInline])
	touch(ids)
	if l := w.query("", "", "", "", 1, 1); left != 1 || l.Total != listInline {
		t.Fatalf("left %d times, %d rows", left, l.Total)
	}
	w.rebuild(m)
	w.exact("full read")
}

// Two writers change one title at once: the second to commit reads what the
// first wrote, so the row is right whichever order they end in.
func TestListConcurrentWriters(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("SQLite runs one writer at a time")
	}
	w, _ := newListWorld(t)
	k, h := w.readyFilm(1, "p", "a")
	for i := range 20 {
		status := []RouteStatus{RoutePending, RoutePresent}[i%2]
		if i%4 > 1 {
			must(w.db.ExecContext(t.Context(), `DELETE FROM keep_list`)) // no row to lock yet
		}
		done := make(chan error, 2)
		go func() {
			done <- w.s.PutRoute(context.WithoutCancel(t.Context()), Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "item1", Origin: OriginMatched, Status: status, Selection: Selection{All: true}, SeenAt: testEpoch})
		}()
		go func() {
			_, err := w.s.AddJob(context.WithoutCancel(t.Context()), Job{KeepID: k.ID, Kind: JobAdd, Status: JobFailed, Outcome: jobOutcomes[i%len(jobOutcomes)]})
			done <- err
		}()
		check(t, <-done)
		check(t, <-done)
		w.exact(fmt.Sprint("round ", i))
	}
}

// A page of a library of 20,000 titles reads each table by the keeps it
// shows; only the counts and the order read the whole index, and only it.
func TestListPlans(t *testing.T) {
	db := store.OpenTest(t)
	s := seedLibrary(t, db, 20_000)
	m := libraryMirror()
	m.needFull.Store(true)
	reloadOnce(t, m, s)
	check(t, m.list.read(t.Context(), s))
	libraryAnalyzed(t, db)
	var ids []int64
	for i := range int64(50) {
		ids = append(ids, 1+i*397)
	}
	d, args := store.DialectOf(db), anys(ids)
	in := ` IN (` + marks(len(ids)) + `)`
	where := ` WHERE b.keep_id` + in
	held := ` IN (SELECT hold_id FROM keep_bindings b` + where + `)`
	names := make([]any, len(ids))
	for i, id := range ids {
		names[i] = core.MovieKey(id)
	}
	checkPlans(t, s, []planRow{
		{"list keeps", "keep_titles_pkey|INTEGER PRIMARY KEY", `SELECT ` + keepColumns + ` FROM keep_titles WHERE id` + in + ` AND scope='title'`, args},
		{"list reasons", "keep_reasons_pkey|sqlite_autoindex_keep_reasons_1", `SELECT keep_id,reason,source FROM keep_reasons WHERE keep_id` + in + ` ORDER BY keep_id,reason,source`, args},
		{"list bindings", "keep_bindings_pkey|sqlite_autoindex_keep_bindings_1", bindingQuery + where + ` ORDER BY b.keep_id,b.title_key`, args},
		{"list jobs", "keep_jobs_active&keep_jobs_latest", latestJobsSQL(d, jobColumns, where), args},
		{"list holds", "keep_holds_pkey|INTEGER PRIMARY KEY", `SELECT ` + holdColumns + ` FROM keep_holds WHERE id` + held, args},
		{"stored rows", "keep_list_pkey|INTEGER PRIMARY KEY", `SELECT keep_id,state FROM keep_list WHERE keep_id` + in, args},
	})
	plan := explain(t, db, `SELECT key,title FROM catalog_titles WHERE key`+in, names)
	if strings.Contains(plan, "SCAN catalog_titles") || strings.Contains(plan, "Seq Scan on catalog_titles") {
		t.Errorf("names scan the catalogue:\n%s", plan)
	}
	q := must(NewListQuery("copper", "ready", "title", "desc", true))
	counts, countArgs := q.countsSQL()
	page, pageArgs := q.pageSQL(d, 3, 50)
	for _, plan := range []string{explain(t, db, counts, countArgs), explain(t, db, page, pageArgs)} {
		for _, table := range []string{"keep_titles", "keep_bindings", "keep_jobs", "keep_holds", "keep_routes", "catalog_titles", "vault_releases"} {
			if strings.Contains(plan, table) {
				t.Errorf("the index is read with %s:\n%s", table, plan)
			}
		}
	}
}

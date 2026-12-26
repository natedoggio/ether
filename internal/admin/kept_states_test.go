package admin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// keptSeed is one seeded title and what the list must say about it.
type keptSeed struct {
	key                          core.RatingKey
	state                        string
	working, found, unverified   bool
	nextAt, mine, others, hidden bool
}

// seedKeptStates keeps one title in every state and sub-state the kept list
// answers with, plus the cases around them: kept by someone else, kept by two
// people, a hidden release name, no catalogue name, an episode, a busy title
// that is not working, two working titles in one batch, and enough films for
// more than one page. Times follow the store's clock, so waits lie ahead.
func seedKeptStates(t testing.TB, ctx context.Context, f *keptFixture) []keptSeed {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now, err := f.st.DatabaseTime(ctx)
	must(err)
	mine := keep.Reason{Reason: "owner", Source: "44"}
	other := keep.Reason{Reason: "owner", Source: "77"}
	if f.names == nil {
		f.names = map[core.RatingKey]*core.Title{}
	}
	n := int64(100)
	add := func(name string, reasons ...keep.Reason) keep.Keep {
		n++
		key := core.MovieKey(n)
		if name != "" {
			f.names[key] = &core.Title{Key: key, Title: name, Year: 1990 + int(n%30)}
		}
		var k keep.Keep
		for _, r := range reasons {
			k, err = f.st.Add(ctx, keep.Keep{TitleKey: key}, r)
			must(err)
		}
		return k
	}
	// bind gives the title a release with one route per provider.
	bind := func(k keep.Keep, release string, payload bool, status keep.RouteStatus, providers ...string) {
		hash := fmt.Sprintf("%040x", k.ID)
		h := keep.Hold{ReleaseID: "rel-" + hash[32:], Name: release, Size: 4 << 30, Protocol: "torrent", ContentKey: hash}
		if payload {
			h.VaultKey = string(vault.TorrentKey(hash))
			_, err := f.db.ExecContext(ctx, `INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info)
 VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,0,'','',0,0,0,'','{}')`, h.VaultKey)
			must(err)
		}
		hold, err := f.st.PutHold(ctx, h)
		must(err)
		bs, err := f.st.Bindings(ctx, k.ID)
		must(err)
		b := bs[0]
		b.HoldID, b.BoundBy, b.FilePath, b.FileSize, b.ReleaseID, b.BoundAt = hold.ID, keep.BoundByAdd, "f.mkv", 9, h.ReleaseID, now.Add(-48*time.Hour)
		must(f.st.Bind(ctx, b))
		if payload {
			// A verified file check stores the payload's checksum; the fixture writes it.
			_, err = f.db.ExecContext(ctx, `UPDATE keep_bindings SET payload_crc=0 WHERE keep_id=?`, k.ID)
			must(err)
		}
		// Only whole account reads mark a route gone or failed; the fixture writes it.
		put := status
		if status == keep.RouteGone || status == keep.RouteFailed {
			put = keep.RoutePresent
		}
		for i, p := range providers {
			fp := map[string]string{"deb-1": "acct-fp-1", "deb-2": "acct-fp-2"}[p]
			must(f.st.PutRoute(ctx, keep.Route{HoldID: hold.ID, ProviderID: p, AccountFP: fp, ItemID: fmt.Sprintf("item-%d-%d", k.ID, i),
				Origin: keep.OriginAdded, Status: put, SeenAt: now.Add(-2 * time.Hour), Selection: keep.Selection{Paths: []string{"f.mkv"}}}))
		}
		if put != status {
			_, err = f.db.ExecContext(ctx, `UPDATE keep_routes SET status=? WHERE hold_id=?`, status, hold.ID)
			must(err)
		}
	}
	// job starts the title's job and moves it to the given step.
	job := func(k keep.Keep, batch string, change func(*keep.Job)) {
		j, err := f.st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: batch})
		must(err)
		change(&j)
		_, err = f.st.UpdateJob(ctx, j)
		must(err)
	}
	parked := func(outcome keep.JobOutcome, wait time.Duration) func(*keep.Job) {
		return func(j *keep.Job) {
			j.Status, j.Outcome, j.WaitUntil, j.WaitingSince = keep.JobParked, outcome, now.Add(wait), now.Add(-3*time.Hour)
		}
	}
	running := func(outcome keep.JobOutcome) func(*keep.Job) {
		return func(j *keep.Job) {
			j.Status, j.Outcome, j.OwnerNode, j.LeaseUntil = keep.JobRunning, outcome, "fixture", now.Add(24*time.Hour)
		}
	}
	var out []keptSeed
	seed := func(k keep.Keep, s keptSeed) {
		s.key = k.TitleKey
		if !s.others {
			s.mine = true
		}
		out = append(out, s)
	}

	// Ready, on one service and on two.
	k := add("Harbour Lights", mine)
	bind(k, "Harbour.Lights.1080p.WEB", true, keep.RoutePresent, "deb-1")
	seed(k, keptSeed{state: "ready"})
	k = add("The Long Field", mine)
	bind(k, "The.Long.Field.2160p.REMUX.HDR.DV.Atmos.Multi.Subs.Extended.Edition.Group", true, keep.RoutePresent, "deb-1", "deb-2")
	seed(k, keptSeed{state: "ready"})
	// Ready with a release name that could carry a link.
	k = add("Quiet Orbit", mine)
	bind(k, "Quiet.Orbit magnet:?xt=urn:btih:"+fmt.Sprintf("%040x", 7), true, keep.RoutePresent, "deb-1")
	seed(k, keptSeed{state: "ready", hidden: true})
	// Not held yet.
	k = add("Northern Rail", mine)
	job(k, "fixture-two", running(keep.JobLooking))
	seed(k, keptSeed{state: "not-held/looking", working: true})
	k = add("Paper Moonrise", mine)
	job(k, "fixture-two", func(j *keep.Job) {})
	seed(k, keptSeed{state: "not-held/looking", working: true})
	k = add("Glass Valley", mine)
	bind(k, "Glass.Valley.1080p", false, keep.RoutePresent, "deb-1")
	seed(k, keptSeed{state: "not-held/looking", unverified: true})
	k = add("Idle Shore", mine)
	seed(k, keptSeed{state: "not-held/looking"})
	k = add("Second Draft", mine)
	job(k, "", running(keep.JobLookingAnother))
	seed(k, keptSeed{state: "not-held/looking-another", working: true})
	k = add("Slow Tide", mine)
	bind(k, "Slow.Tide.720p", true, keep.RoutePending, "deb-1")
	seed(k, keptSeed{state: "not-held/downloading"})
	k = add("Found Footing", mine)
	job(k, "", func(j *keep.Job) {
		parked(keep.JobWaiting, 3*time.Minute)(j)
		j.Reason, j.Found = keep.ReasonAwaitingAdd, true
	})
	seed(k, keptSeed{state: "not-held/waiting", found: true, nextAt: true})
	k = add("Full House Blues", mine)
	job(k, "", parked(keep.JobWaiting, 2*time.Hour))
	seed(k, keptSeed{state: "not-held/waiting", nextAt: true})
	k = add("Evidence Room", mine)
	job(k, "", func(j *keep.Job) {
		j.Status, j.Outcome, j.WaitUntil, j.Park = keep.JobParked, keep.JobWaiting, keep.Passive, keep.ParkEvidence
	})
	seed(k, keptSeed{state: "not-held/waiting"})
	k = add("Next Spring", mine)
	job(k, "", parked(keep.JobUnreleased, 72*time.Hour))
	seed(k, keptSeed{state: "not-held/not-released", nextAt: true})
	k = add("Empty Shelves", mine)
	job(k, "", parked(keep.JobNoRelease, 6*time.Hour))
	seed(k, keptSeed{state: "not-held/no-release"})
	k = add("Closed Gate", mine)
	job(k, "", parked(keep.JobAddsOff, 6*time.Hour))
	seed(k, keptSeed{state: "not-held/adds-off"})
	// Busy without working: an add still being confirmed.
	k = add("Pending Answer", mine)
	job(k, "", parked(keep.JobWaiting, time.Hour))
	jobs, err := f.st.Jobs(ctx, k.ID)
	must(err)
	at := now.UnixMilli()
	_, err = f.db.ExecContext(ctx, `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 VALUES('fixture-dispatch','deb-1','realdebrid','acct-fp-1','cred-fp','`+fmt.Sprintf("%040x", 9)+`','keep-new',?,?,?,'fixture-claim','fixture-install','fixture','sent',?,?,?)`,
		jobs[0].ID, k.ID, k.TitleKey, at, at+3_600_000, at)
	must(err)
	seed(k, keptSeed{state: "not-held/waiting", nextAt: true})
	// Needs you.
	k = add("Every Door", mine)
	job(k, "", func(j *keep.Job) { j.Status, j.Outcome = keep.JobFailed, keep.JobExhausted })
	seed(k, keptSeed{state: "needs-you/nothing-added"})
	k = add("Vanished Reel", mine)
	bind(k, "Vanished.Reel.1080p", true, keep.RouteGone, "deb-1")
	seed(k, keptSeed{state: "needs-you/gone-from-account"})
	k = add("Broken Projector", mine)
	bind(k, "Broken.Projector.1080p", true, keep.RouteFailed, "deb-1")
	seed(k, keptSeed{state: "needs-you/failed-on-account"})
	k = add("Crowded Locker", mine)
	job(k, "", parked(keep.JobWaitedTooLong, time.Hour))
	seed(k, keptSeed{state: "needs-you/account-full-or-paused", nextAt: true})
	k = add("Second in Line", mine) // for an account: nobody knows when
	job(k, "", func(j *keep.Job) {
		parked(keep.JobWaitedTooLong, time.Hour)(j)
		j.WaitProviderID, j.WaitAccountFP, j.WaitNeed = "deb-1", "deb-1", keep.NeedAdd
	})
	seed(k, keptSeed{state: "needs-you/account-full-or-paused"})
	k = add("Fixed Point", mine)
	_, err = f.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at,last_status) VALUES(?,?,?,?,?)`,
		k.TitleKey, "rel-pinned", `{"id":"rel-pinned","title":"Fixed.Point.1080p"}`, at, "unavailable")
	must(err)
	seed(k, keptSeed{state: "needs-you/pin-unavailable"})
	k = add("Again and Again", mine)
	bind(k, "Again.and.Again.1080p", true, keep.RouteGone, "deb-1")
	bs, err := f.st.Bindings(ctx, k.ID)
	must(err)
	_, err = f.db.ExecContext(ctx, `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,due) VALUES(?,?,'deb-1','gone',?,3,0)`, k.ID, bs[0].HoldID, now.AddDate(0, 0, -1).UnixMilli())
	must(err)
	for cursor, done := "", false; !done; { // as the leader does once a term
		cursor, done, err = f.st.CheckNeeds(ctx, cursor)
		must(err)
	}
	seed(k, keptSeed{state: "needs-you/removed-repeatedly"})
	k = add("Stuck Selection", mine)
	job(k, "", func(j *keep.Job) { j.SetSelectionStop("the provider kept the files unselected") })
	seed(k, keptSeed{state: "needs-you/select-files"})
	k = add("Moved Number", mine)
	_, err = f.db.ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=?,renumbered_by=?,job_need='renumbered' WHERE keep_id=?`, at, int64(core.EpisodeKey(7, 2, 5)), k.ID)
	must(err)
	// A person had picked a release for it, which ended with that.
	pick := keep.Pick{Version: 1, Source: "s", Release: "r", Name: "Another.Release.2020.1080p-GRP"}
	ended, err := f.st.AddJob(ctx, keep.Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: pick.Encode()})
	must(err)
	_, err = f.db.ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled',outcome='renumbered' WHERE id=?`, ended.ID)
	must(err)
	_, err = f.db.ExecContext(ctx, `UPDATE keep_bindings SET job_need='renumbered' WHERE keep_id=?`, k.ID)
	must(err)
	seed(k, keptSeed{state: "needs-you/renumbered"})
	// Who keeps it, and names.
	k = add("Someone Else's Pick", other)
	bind(k, "Someone.Elses.Pick.1080p", true, keep.RoutePresent, "deb-2")
	seed(k, keptSeed{state: "ready", others: true})
	k = add("Shared Evening", mine, other)
	bind(k, "Shared.Evening.1080p", true, keep.RoutePresent, "deb-1")
	seed(k, keptSeed{state: "ready", mine: true, others: true})
	k = add("", mine)
	f.names[k.TitleKey] = nil
	seed(k, keptSeed{state: "not-held/looking"})
	ep := core.EpisodeKey(3101, 2, 5)
	f.names[ep] = &core.Title{Key: ep, Type: core.TypeEpisode, Title: "The Keeper's Lamp", ShowTitle: "Coastline", Season: 2, Episode: 5}
	k, err = f.st.Add(ctx, keep.Keep{TitleKey: ep}, mine)
	must(err)
	bind(k, "Coastline.S02E05.1080p", true, keep.RoutePresent, "deb-1")
	seed(k, keptSeed{state: "ready"})
	// Enough for a second page at limit=25.
	for i := range 30 {
		k = add(fmt.Sprintf("Filler Film %02d", i+1), mine)
		bind(k, fmt.Sprintf("Filler.Film.%02d.1080p", i+1), true, keep.RoutePresent, "deb-1")
		seed(k, keptSeed{state: "ready"})
	}
	return out
}

// Every seeded title reads back with the state and flags it was seeded for,
// so the answers cover each state and action.
func TestKeptFixtureStates(t *testing.T) {
	f := newKeptFixture(t)
	ctx := t.Context()
	seeds := seedKeptStates(t, ctx, f)
	states := map[string]bool{}
	for _, s := range seeds {
		row := f.call("owner", "GET", "/"+s.key.String(), 200)["keeps"].([]any)[0].(map[string]any)
		title := row["titles"].([]any)[0].(map[string]any)
		_, next := title["nextAt"]
		got := keptSeed{key: s.key, state: title["state"].(string), working: title["working"] == true, found: title["found"] == true,
			unverified: title["unverified"] == true, nextAt: next, mine: row["mine"] == true, others: row["keptByOthers"] == true}
		if r, ok := title["release"].(map[string]any); ok {
			got.hidden = r["name"] == keep.HiddenName
		}
		if got != s {
			t.Errorf("%s: got %+v, want %+v", s.key, got, s)
		}
		states[s.state] = true
	}
	for _, want := range []string{"ready", "not-held/looking", "not-held/looking-another", "not-held/downloading", "not-held/waiting",
		"not-held/not-released", "not-held/no-release", "not-held/adds-off", "needs-you/nothing-added", "needs-you/gone-from-account", "needs-you/failed-on-account",
		"needs-you/account-full-or-paused", "needs-you/pin-unavailable", "needs-you/removed-repeatedly", "needs-you/select-files", "needs-you/renumbered"} {
		if !states[want] {
			t.Errorf("no title seeded in %s", want)
		}
	}
	// The busy title is not working, yet both actions answer busy.
	busy := core.MovieKey(116)
	for _, action := range []string{"search", "retry"} {
		if got := f.call(f.manage, "POST", "/"+busy.String()+"/"+action, 409); keptCode(got) != "busy" {
			t.Fatalf("%s: %v", action, got)
		}
	}
	// The list pages past 25 and signals that something needs the owner.
	page := f.call("owner", "GET", "?limit=25", 200)
	if page["next"] == nil || page["attention"] != true {
		t.Fatalf("page next %v attention %v", page["next"], page["attention"])
	}
}

// A title that waits for what another version of it downloads says so, for a Search is taken
// then: also one that has its copy and waits for a better one. One that has an add itself does
// not.
func TestKeptFollows(t *testing.T) {
	f := newKeptFixture(t)
	for n, tc := range []struct {
		kind  keep.JobKind
		until time.Duration
		want  bool
	}{{keep.JobAdd, 0, false}, {keep.JobAdd, time.Hour, true}, {keep.JobAdd, -time.Hour, false}, {keep.JobUpgrade, time.Hour, true}, {keep.JobUpgrade, 0, false}} {
		key := core.MovieKey(int64(9100 + n))
		k, err := f.st.Add(t.Context(), keep.Keep{TitleKey: key}, keep.Reason{Reason: "owner", Source: "44"})
		if err != nil {
			t.Fatal(err)
		}
		j, err := f.st.AddJob(t.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "press"})
		if err != nil {
			t.Fatal(err)
		}
		j.Status, j.Outcome, j.WaitUntil = keep.JobParked, keep.JobDownloading, time.Now().Add(time.Hour)
		if tc.until != 0 {
			j.OthersUntil = time.Now().Add(tc.until)
		}
		if _, err = f.st.UpdateJob(t.Context(), j); err != nil {
			t.Fatal(err)
		}
		if _, err = f.db.ExecContext(t.Context(), `UPDATE keep_jobs SET kind=? WHERE id=?`, tc.kind, j.ID); err != nil {
			t.Fatal(err)
		}
		row := f.call("owner", "GET", "/"+key.String(), 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
		if (row["follows"] == true) != tc.want {
			t.Errorf("%+v: %v", tc, row)
		}
	}
}

// What the page is told of a title of which one version loads a release and another one waits
// for that, with copies to replace (better) and without. The page's own test reads the same
// file (title-versions.test.tsx).
func TestKeptFollowsForThePage(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
		return core.KeepTarget{State: core.KeepTargetBelow, Why: core.KeepWhyQuality}, nil
	}
	got := map[string]any{}
	for name, key := range map[string]core.RatingKey{"better": f.film, "missing": f.waiting} {
		versions := []keep.Version{{ID: keep.AutoSlot, Profile: "HD"}, {ID: "v_1", Profile: "SD"}}
		if err := f.svc.SetVersions(t.Context(), keep.Principal{ID: 44, Owner: true}, key, versions, nil); err != nil {
			t.Fatal(err)
		}
		kind := keep.JobAdd
		if name == "better" {
			kind = keep.JobUpgrade
		}
		f.exec(`DELETE FROM keep_jobs WHERE title_key=?`, int64(key))
		for _, slot := range []string{keep.AutoSlot, "v_1"} {
			k, err := f.st.Find(t.Context(), key, keep.ScopeTitle, slot)
			if err != nil {
				t.Fatal(err)
			}
			if name == "better" {
				bs, err := f.st.Bindings(t.Context(), k.ID)
				if err != nil {
					t.Fatal(err)
				}
				b := bs[0]
				b.KeepRevision, b.BoundBy, b.FilePath, b.FileSize, b.ReleaseID, b.ChosenAt = k.Revision, keep.BoundByMatch, "f.mkv", 9, "rel-film", time.Time{}
				if err := f.db.QueryRowContext(t.Context(), `SELECT id FROM keep_holds`).Scan(&b.HoldID); err != nil {
					t.Fatal(err)
				}
				if err := f.st.Bind(t.Context(), b); err != nil {
					t.Fatal(err)
				}
			}
			j, err := f.st.AddJob(t.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Batch: "press"})
			if err != nil {
				t.Fatal(err)
			}
			j.Status, j.Outcome, j.WaitUntil = keep.JobParked, keep.JobDownloading, time.Now().Add(time.Hour)
			if slot != keep.AutoSlot {
				j.OthersUntil = time.Now().Add(keep.OthersWait)
			}
			if j, err = f.st.UpdateJob(t.Context(), j); err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE keep_jobs SET kind=? WHERE id=?`, kind, j.ID)
			if slot == keep.AutoSlot {
				f.exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 VALUES(?,'deb-1','realdebrid','a','c',?,'new',?,?,?,?,'local','node','pending',1,1,1)`, "open "+name, name, j.ID, k.ID, int64(key), "claim "+name)
			}
		}
		if name == "better" { // its torrent is stored too: it is ready
			f.exec(`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info)
 VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,1,'','',0,0,0,'','{}')`, "bt:"+keptHash)
			f.exec(`UPDATE keep_holds SET vault_key=?`, "bt:"+keptHash)
			f.exec(`UPDATE keep_bindings SET payload_crc=1 WHERE hold_id IS NOT NULL`)
		}
		var titles []any
		for _, title := range f.call("owner", "GET", "/"+key.String(), 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any) {
			row := map[string]any{}
			for _, field := range []string{"key", "version", "state", "status", "working", "follows", "upgrade"} {
				if v, ok := title.(map[string]any)[field]; ok {
					row[field] = v
				}
			}
			titles = append(titles, row)
		}
		got[name] = titles
	}
	want, err := os.ReadFile("testdata/kept-follows.json")
	if err != nil {
		t.Fatal(err)
	}
	if is, _ := json.MarshalIndent(got, "", "  "); string(is)+"\n" != string(want) {
		t.Errorf("the server says\n%s", is)
	}
}

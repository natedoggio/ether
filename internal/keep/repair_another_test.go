package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Why a film goes on with another release, whether its torrent is left out on the
// account from then on, and what its own job then is.
func TestGoesOn(t *testing.T) {
	refused := func(outcome string) func(*readyWorld) {
		return func(w *readyWorld) {
			if got := w.repairs(RepairEnv{}); len(got) != 1 {
				t.Fatalf("began %v", got)
			}
			w.ended(1, JobFailed, outcome)
		}
	}
	for _, tc := range []struct {
		name, reading string
		env           RepairEnv
		set           func(w *readyWorld)
		out           bool // left out there
		spent         bool // for its job
	}{
		{"failed", "1! 4+", RepairEnv{}, nil, true, false},
		{"refused", "1- 4+", RepairEnv{}, refused("refused"), true, false},
		{"nothing in it", "1- 4+", RepairEnv{}, refused(AttemptUnfit), false, true},
		{"blocked", "1- 4+", RepairEnv{Bars: func(core.RatingKey, core.Release) bool { return true }}, nil, false, false},
		{"another account now", "1- 4+", RepairEnv{}, func(w *readyWorld) { w.account("p", "cred", "c") }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, hashes := lossWorld(t, 5)
			ctx := t.Context()
			for range 2 {
				w.outageReading(tc.reading, hashes)
			}
			if tc.set != nil {
				tc.set(w)
			}
			if got := w.repairs(tc.env); len(got) != 0 {
				t.Fatalf("puts back %v", got)
			}
			j := atWork(t, w.s, 1)
			if _, repairs := j.Repairs(); j.Kind != JobPutBack || repairs || Spent(j.Attempts, "rel1", hashes[0]) != tc.spent || !must(w.s.RepairClaimed(ctx, j, false)) {
				t.Fatalf("job %+v", j)
			}
			if until := must(w.s.deadUntil(ctx, "a", hashes[0], w.clock.db)); until.IsZero() == tc.out {
				t.Errorf("left out until %v", until)
			}
			row := w.shown(1)
			state := "not-held/looking-another"
			if tc.name == "another account now" {
				state = "not-held/looking" // it has no copy on an account in use
			}
			if n := w.said(EventRepairAnother); n != 1 || row.State.String() != state || row.Loss.Waits != lossAnother || row.Warning != "" {
				t.Errorf("told %d times, shows %s, warns of %q, %+v", n, row.State, row.Warning, row.Loss)
			}
		})
	}
}

// A strict pin of another release chooses that in place of the lost one, unless a
// person had picked the lost one. One of the lost torrent has that put back, and one
// of a torrent that nobody knows has the title rest.
func TestLostAndPinned(t *testing.T) {
	for _, tc := range []struct {
		name, pin string // the release_json, with the lost hash for %s
		picked    bool
		want      string // put back, another or what it rests for
	}{
		{"another torrent", `{"id":"n","protocol":"torrent","infoHash":"` + hashOf(77) + `"}`, false, "another"},
		{"an NZB", `{"id":"n"}`, false, "another"},
		{"the lost one", `{"id":"n","protocol":"torrent","infoHash":"%s"}`, false, "put back"},
		{"a torrent that nobody knows", `{"id":"n","protocol":"torrent"}`, false, lossBlocked},
		{"nothing that can be read", `{}`, false, "put back"},
		{"another torrent, and picked", `{"id":"n","protocol":"torrent","infoHash":"` + hashOf(77) + `"}`, true, lossBlocked},
	} {
		w, hashes := lossWorld(t, 5)
		ctx := t.Context()
		for range 2 {
			w.outageReading("1- 4+", hashes)
		}
		must(w.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p',?,1)`, core.MovieKey(1), strings.ReplaceAll(tc.pin, "%s", hashes[0])))
		if tc.picked {
			must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=1`))
		}
		var pin core.Release
		check(t, json.Unmarshal([]byte(strings.ReplaceAll(tc.pin, "%s", hashes[0])), &pin))
		// As the resolver does, which knows no pin that it cannot read.
		w.repairs(RepairEnv{Bars: func(_ core.RatingKey, r core.Release) bool {
			return pin.ID != "" && pin.TorrentInfoHash() != r.TorrentInfoHash()
		}})
		got := ""
		if jobs := must(w.s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=1 AND status='queued'`)); len(jobs) == 1 {
			got = "another"
			if _, repairs := jobs[0].Repairs(); repairs {
				got = "put back"
			}
			if !must(w.s.RepairClaimed(ctx, jobs[0], false)) {
				t.Errorf("%s: its job may not run", tc.name)
			}
		} else {
			check(t, w.db.QueryRowContext(ctx, `SELECT why FROM keep_losses WHERE keep_id=1`).Scan(&got))
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// An account that takes no adds, has no room, cannot be read or is frozen has a day
// from the loss to take the torrent back. Then the title goes on, if another account
// can take a release: one with any of these reasons is none. A pick stays with it.
func TestGoesOnElsewhere(t *testing.T) {
	why := map[string]string{"off": "adds-off", "full": "account-wait", "unread": "account-wait", "frozen": "frozen"}
	try := func(own, other string, pick, dated bool) {
		t.Helper()
		name := fmt.Sprintf("its account %s, the other one %q, a pick %t, dated %t", own, other, pick, dated)
		w, hashes := lossWorld(t, 5)
		ctx := t.Context()
		w.account("q", "other", "b")
		for range 2 {
			w.outageReading("1- 4+", hashes)
		}
		is := map[string]string{"p": own, "q": other}
		env := RepairEnv{TakesAdds: func(provider string) bool { return is[provider] != "off" }, Takers: func() (out []string) {
			for provider, why := range is {
				if why != "off" && why != "unread" {
					out = append(out, w.creds[provider])
				}
			}
			return out
		}}
		for provider, account := range map[string]string{"p": "a", "q": "b"} {
			switch is[provider] {
			case "full":
				must(w.db.ExecContext(ctx, `INSERT INTO keep_account_full(credential_fp,until) VALUES(?,?)`, w.creds[provider], ms(w.clock.db.Add(5*24*time.Hour))))
			case "frozen":
				must(w.db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES(?,1)`, account))
			}
		}
		if pick {
			must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET bound_by='pick'`))
		}
		if !dated {
			must(w.db.ExecContext(ctx, `UPDATE keep_losses SET at=0`))
		}
		goes := other == "" && !pick
		for day, want := range []string{why[own], why[own]} {
			if day == 1 && goes {
				want = "work"
			} else if day == 1 && want == "account-wait" {
				want = "account-wait-long"
			}
			if got := w.repairs(env); len(got) != 0 {
				t.Fatalf("%s: puts back %v", name, got)
			}
			wantLosses(t, w.s, name, "1 gone "+want)
			if day == 0 {
				w.clock.db = w.clock.db.Add(lossRest)
			}
		}
		if goes {
			j := atWork(t, w.s, 1)
			if _, repairs := j.Repairs(); repairs || !must(w.s.RepairClaimed(ctx, j, false)) {
				t.Errorf("%s: %+v may not run", name, j)
			}
			j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "n", w.clock.db.Add(time.Hour)
			j = must(w.s.UpdateJob(ctx, j))
			send := func(provider, account string) error {
				_, err := w.s.BeginDispatch(ctx, Dispatch{ProviderID: provider, ProviderKind: "realdebrid", AccountFP: account, CredentialFP: w.creds[provider], ContentKey: hashOf(99), ReleaseID: "x", Purpose: "keep-new", ClaimID: "c", InstallID: "i", JobID: j.ID, KeepID: 1, TitleKey: j.TitleKey, Node: "n"})
				return err
			}
			if not := new(ExcludedError); own == "frozen" && !errors.As(send("p", "a"), &not) {
				t.Errorf("%s: sent to the frozen account", name)
			}
			check(t, send("q", "b"))
		}
		if n := w.said(EventRepairAnother); (n == 1) != goes {
			t.Errorf("%s: told %d times", name, n)
		}
		if until := must(w.s.deadUntil(ctx, "a", hashes[0], w.clock.db)); !until.IsZero() {
			t.Errorf("%s: the torrent is left out there, and it is good", name)
		}
		before := must(w.s.RepairGround(ctx))
		if is["p"] = ""; own != "full" && own != "frozen" && must(w.s.RepairGround(ctx)) == before {
			t.Errorf("%s: nobody is told that this is over", name)
		}
	}
	for own := range why {
		for _, other := range []string{"", "off", "full", "unread", "frozen"} {
			for _, pick := range []bool{false, true} {
				try(own, other, pick, true)
			}
		}
		try(own, "", false, false)
	}
}

// A job of its own that used up its adds in vain is followed by the next a week later.
// That goes on where the last one stopped, also when a freeze came in between. Until then the title says that nothing could be
// added.
func TestOwnJobGoesOnWhereItStopped(t *testing.T) {
	for _, frozen := range []bool{false, true} {
		t.Run(fmt.Sprintf("frozen %t", frozen), func(t *testing.T) {
			w, hashes := lossWorld(t, 5)
			ctx := t.Context()
			for range 2 {
				w.outageReading("1! 4+", hashes)
			}
			refused := 0
			for week := 1; week <= 3; week++ {
				w.repairs(RepairEnv{})
				j := atWork(t, w.s, 1)
				if len(j.Attempts) != refused {
					t.Fatalf("week %d: begins with %+v", week, j.Attempts)
				}
				for range FirstTries {
					refused++
					j.Attempts = append(j.Attempts, Attempt{ReleaseID: fmt.Sprint("x", refused), Content: hashOf(1000 + refused), Outcome: "refused"})
				}
				j.Status, j.Outcome, j.Adds = JobFailed, JobExhausted, FirstTries
				must(w.s.UpdateJob(ctx, j))
				w.repairs(RepairEnv{})
				w.exact("used up")
				if row, at := w.shown(1), must(w.s.NextLoss(ctx)); at.Sub(w.clock.db) != missesRest || row.State.String() != "needs-you/nothing-added" || row.Warning != "nothing-added" {
					t.Fatalf("week %d: looked at again in %v, shows %s, warns of %q", week, at.Sub(w.clock.db), row.State, row.Warning)
				}
				if frozen {
					w.freezeAccount(true)
					w.repairs(RepairEnv{})
					w.freezeAccount(false)
					w.repairs(RepairEnv{})
					if at := must(w.s.NextLoss(ctx)); at.Sub(w.clock.db) != missesRest {
						t.Fatalf("week %d, thawed: looked at again in %v", week, at.Sub(w.clock.db))
					}
				}
				w.clock.db = w.clock.db.Add(missesRest)
			}
		})
	}
}

// A loss that was found without its date is of the copy the title has now: the jobs
// that ran before that was bound, and the one that got it, are none since the loss.
func TestLossWithoutDateBeginsAnew(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	ctx := t.Context()
	job := func(j Job) {
		t.Helper()
		b := must(w.s.Bindings(ctx, 1))[0]
		must(w.db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,kind,status,outcome,adds,attempts,binding_revision,updated_at,keep_revision,created_at) VALUES(1,?,'add',?,?,?,?,?,?,1,0)`,
			b.TitleKey, j.Status, j.Outcome, j.Adds, `[{"release_id":"old","outcome":"refused"}]`, b.Revision+j.BindingRevision, ms(w.clock.db)))
	}
	job(Job{Status: JobFailed, Outcome: JobExhausted, Adds: FirstTries, BindingRevision: -1})
	job(Job{Status: JobDone, BindingRevision: 0})
	for range 2 {
		w.outageReading("1! 4+", hashes)
	}
	must(w.db.ExecContext(ctx, `UPDATE keep_losses SET at=0`))
	for refused := range 2 {
		w.repairs(RepairEnv{})
		j := atWork(t, w.s, 1)
		if len(j.Attempts) != refused {
			t.Fatalf("begins with %+v", j.Attempts)
		}
		j.Attempts = append(j.Attempts, Attempt{ReleaseID: fmt.Sprint("x", refused), Outcome: "refused"})
		j.Status, j.Outcome, j.Adds = JobFailed, JobExhausted, FirstTries
		must(w.s.UpdateJob(ctx, j))
		w.repairs(RepairEnv{})
		if at := must(w.s.NextLoss(ctx)); at.Sub(w.clock.db) != missesRest {
			t.Fatalf("looked at again in %v", at.Sub(w.clock.db))
		}
		w.clock.db = w.clock.db.Add(missesRest)
	}
}

// freeze has account a freeze, or thaw, as a reading does.
func (w *readyWorld) freezeAccount(on bool) {
	w.t.Helper()
	freezeAccount(w.t, w.s, w.db, w.clock.db, on)
}

func freezeAccount(t *testing.T, s *Store, db *sql.DB, now time.Time, on bool) {
	t.Helper()
	ctx := t.Context()
	if on {
		must(db.ExecContext(ctx, `INSERT INTO keep_identities(provider_id,credential_fp,account_fp) VALUES('p','cred','a') ON CONFLICT DO NOTHING`))
		must(db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',?)`, ms(now)))
	} else {
		must(db.ExecContext(ctx, `DELETE FROM keep_account_freezes`))
		must(s.fenced(ctx, func(st *Store) (int64, error) {
			return 0, st.changeLosses(ctx, lossChange{where: thawed, args: []any{"a"}})
		}))
	}
	check(t, s.RepairGroundChanged(ctx))
}

// A household whose debrid account is gone has Usenet for a title with a job of its
// own, if its profile may take an NZB. Without that nothing takes an add, and the title says so.
func TestGoesOnWithUsenet(t *testing.T) {
	for name, usenet := range map[string]bool{"set up": true, "not set up": false, "not for its profile": false} {
		t.Run(name, func(t *testing.T) {
			w, hashes := lossWorld(t, 5)
			for range 2 {
				w.outageReading("1- 4+", hashes)
			}
			delete(w.creds, "p")
			if name != "not set up" {
				w.creds[UsenetProvider] = "set"
			}
			w.s.SetUsenetSources(func(core.KeepAsker) bool { return usenet })
			w.creds["q"] = "other" // takes no adds
			w.repairs(noAdds)
			want, state := "1 gone adds-off", "not-held/adds-off"
			if usenet {
				want, state = "1 gone work", "not-held/looking"
			}
			wantLosses(t, w.s, "without the account", want)
			if got := w.shown(1).State.String(); got != state {
				t.Errorf("shows %s, want %s", got, state)
			}
		})
	}
}

// A title that has gone on stops at once when its account freezes, at the claim of
// its job and at the send, and goes on after that. A person's Search takes the place
// of its job whether that runs or not.
func TestGoingOnStops(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	ctx := t.Context()
	for range 2 {
		w.outageReading("1! 4+", hashes)
	}
	w.repairs(RepairEnv{})
	j := atWork(t, w.s, 1)
	run := func(j Job) Job {
		j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "n", w.clock.db.Add(time.Hour)
		return must(w.s.UpdateJob(ctx, j))
	}
	send := func(j Job) error {
		_, err := w.s.BeginDispatch(ctx, Dispatch{ProviderID: "p", ProviderKind: "realdebrid", AccountFP: "a", CredentialFP: "cred", ContentKey: hashOf(99), ReleaseID: "x", Purpose: "keep-new", ClaimID: "c", InstallID: "i", JobID: j.ID, KeepID: 1, TitleKey: j.TitleKey, Node: "n"})
		return err
	}
	w.freezeAccount(true)
	if must(w.s.RepairClaimed(ctx, j, false)) {
		t.Error("it may run while the account is frozen")
	}
	j = run(j)
	if err := send(j); !errors.Is(err, ErrStale) {
		t.Errorf("sent while the account is frozen: %v", err)
	}
	w.ended(1, JobCancelled, "")
	w.repairs(RepairEnv{})
	wantLosses(t, w.s, "frozen", "1 failed frozen")
	w.freezeAccount(false)
	w.repairs(RepairEnv{})
	wantLosses(t, w.s, "thawed", "1 failed work")
	j = run(atWork(t, w.s, 1))
	if _, err := (Service{Store: w.s}).Act(ctx, Principal{ID: 1, Owner: true}, core.MovieKey(1), ActionSearch); err != nil {
		t.Fatal("a search beside it:", err)
	}
	if err := send(j); !errors.Is(err, ErrStale) {
		t.Errorf("sent after the search took its place: %v", err)
	}
	if j := atWork(t, w.s, 1); j.Kind != JobRetry {
		t.Fatalf("job %+v", j)
	}
	if p := must(w.s.LostRelease(ctx, 1)); p.Content != hashes[0] || p.Release != "rel1" {
		t.Errorf("its search tries %+v first", p)
	}
	if !must(w.s.HasNoCopy(ctx, 1, core.MovieKey(1))) || must(w.s.HasNoCopy(ctx, 2, core.MovieKey(2))) {
		t.Error("a lost copy counts as one, or a good one as none")
	}
}

// packLost gives the household's season 1 of show 1 a pack of n, of which the first
// keeps files are still there and the others are gone.
func (h *household) packLost(n, keeps int) Keep {
	h.t.Helper()
	ctx := h.t.Context()
	k := h.keep(1, n)
	h.work()
	var paths []string
	for e := 1; e <= n; e++ {
		path := fmt.Sprintf("e%d", e)
		must(h.db.ExecContext(ctx, `UPDATE keep_bindings SET file_path=?,file_size=1 WHERE title_key=?`, path, core.EpisodeKey(1, 1, e)))
		if e <= keeps {
			paths = append(paths, path)
		}
	}
	h.clock.db = h.clock.db.Add(30 * 24 * time.Hour)
	h.clock.t = h.clock.db
	must(h.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone',gone_at=?,selection='{"all":true}'`, ms(h.clock.db)))
	if keeps > 0 {
		must(h.db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at)
 SELECT hold_id,provider_id,account_fp,?,'part',origin,'present',0,0,seen_at,updated_at FROM keep_routes`, string(must(json.Marshal(Selection{Paths: paths})))))
	}
	h.lost()
	return k
}

// lost has the losses written down that the stored copies show, as a reading does.
func (h *household) lost() {
	h.t.Helper()
	ctx := h.t.Context()
	holds := must(h.s.readIDs(ctx, `SELECT DISTINCT hold_id FROM keep_routes WHERE status='gone' ORDER BY hold_id`))
	must(h.s.fenced(ctx, func(st *Store) (int64, error) {
		return 0, st.changeLosses(ctx, lossChange{holds: holds, at: h.clock.db})
	}))
}

// lead lets the season work until it waits, and is the job it queued.
func (h *household) lead() Job {
	h.t.Helper()
	ctx := h.t.Context()
	for did := true; did; {
		did = turned(h.seasons.Next(ctx))
	}
	jobs := must(h.s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE kind='season' AND status='queued'`))
	if len(jobs) != 1 {
		h.t.Fatalf("%d leads, waits for %q", len(jobs), h.waits(1, 1))
	}
	return jobs[0]
}

// send claims the queued job j of a season and asks for its add.
func (h *household) send(j Job) error {
	h.t.Helper()
	ctx := h.t.Context()
	j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "n", h.clock.db.Add(time.Hour)
	j = must(h.s.UpdateJob(ctx, j))
	p, _ := ParsePick(j.ResumeRelease)
	_, err := h.s.BeginDispatch(ctx, Dispatch{ProviderID: "rd", ProviderKind: "realdebrid", AccountFP: "b", CredentialFP: "cred", ContentKey: p.Content, ReleaseID: p.Release, Purpose: "keep-new", ClaimID: "c", InstallID: "i", JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: "n"})
	return err
}

// A season gets the episodes that went on another release as it gets those that
// never had a copy: what is held first, then one search and one add for all.
// While the lost torrent is put back the season leaves them
// alone, also for the pick of a person that is in it.
func TestSeasonGetsAnother(t *testing.T) {
	t.Run("the pack has four of 24 left", func(t *testing.T) {
		h := newHousehold(t)
		h.packLost(24, 4)
		h.files = func(release string, e core.ListedEpisode) bool { return release == "q" || e.Episode <= 4 }
		h.offers = func(core.ListedEpisode) string { return "p1.1:3* q:2*" }
		searches, sent := len(h.searches), len(h.sent)
		if n := strings.Count(losses(t, h.s), "gone due"); n != 20 {
			t.Fatalf("%d lost: %s", n, losses(t, h.s))
		}
		if got := repairs(t, h.s, h.db); len(got) != 0 || strings.Count(losses(t, h.s), "gone another") != 20 || h.jobs() != 0 {
			t.Fatalf("began %v: %s", got, losses(t, h.s))
		}
		h.work()
		if got := h.sent[sent:]; len(h.searches) != searches+1 || !slices.Equal(got, []string{"q"}) {
			t.Fatalf("%d searches, sent %v, waits for %q", len(h.searches)-searches, got, h.waits(1, 1))
		}
		repairs(t, h.s, h.db)
		if got := losses(t, h.s); strings.Count(got, "ended:") != 20 {
			t.Error(got)
		}
	})
	t.Run("the account freezes before the add", func(t *testing.T) {
		h := newHousehold(t)
		ctx := t.Context()
		k := h.packLost(3, 1)
		h.files = func(release string, e core.ListedEpisode) bool { return release == "q" || e.Episode == 1 }
		h.offers = func(core.ListedEpisode) string { return "q:2*" }
		repairs(t, h.s, h.db)
		j := h.lead()
		if !must(h.s.RepairClaimed(ctx, j, false)) {
			t.Fatal("its lead may not run")
		}
		freezeAccount(t, h.s, h.db, h.clock.db, true)
		repairs(t, h.s, h.db)
		if must(h.s.RepairClaimed(ctx, j, false)) || !must(h.s.RepairClaimed(ctx, j, true)) {
			t.Error("its lead may run while the account is frozen, or does not follow its add")
		}
		if err := h.send(j); !errors.Is(err, ErrStale) {
			t.Errorf("sent while the account is frozen: %v", err)
		}
		j = must(h.s.Job(ctx, j.ID))
		j.Status = JobCancelled
		must(h.s.UpdateJob(ctx, j))
		repairs(t, h.s, h.db)
		// An episode that never had a copy goes on.
		h.airs(1, 1, 4, h.clock.db.Add(-48*time.Hour))
		h.pass(k)
		h.clock.db = h.clock.db.Add(time.Hour) // after the pace of the searches
		h.clock.t = h.clock.db
		if j = h.lead(); j.TitleKey.Episode() != 4 {
			t.Fatalf("a lead for %v while the account is frozen", j.TitleKey)
		}
		if err := h.send(j); err != nil {
			t.Errorf("not sent: %v", err)
		}
	})
	t.Run("one of them gets a pin after it went on", func(t *testing.T) {
		h := newHousehold(t)
		ctx := t.Context()
		h.packLost(4, 0)
		h.offers = func(core.ListedEpisode) string { return "q:2*" }
		first := repairs(t, h.s, h.db)
		if len(first) != 1 {
			t.Fatalf("%v lead", first)
		}
		j := atWork(t, h.s, first[0])
		p, _ := j.Repairs()
		j.Status, j.Outcome, j.Attempts = JobFailed, JobExhausted, []Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: "refused"}}
		must(h.s.UpdateJob(ctx, j))
		repairs(t, h.s, h.db)
		season := h.lead() // it is queued all the time
		if !must(h.s.RepairClaimed(ctx, season, false)) {
			t.Fatal("its lead may not run")
		}
		pinned := h.of(1, 1, 1).ID
		if season.KeepID == pinned {
			pinned = h.of(1, 1, 2).ID
		}
		must(h.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) SELECT title_key,'p','{}',1 FROM keep_bindings WHERE keep_id=?`, pinned))
		h.clock.db = h.clock.db.Add(ExcludedFor)
		h.clock.t = h.clock.db
		// repairs fails if the torrent is due again while its job is at work.
		if lead := repairs(t, h.s, h.db); !slices.Equal(lead, []int64{pinned}) {
			t.Fatalf("%v lead: %s", lead, losses(t, h.s))
		}
		if must(h.s.RepairClaimed(ctx, season, false)) {
			t.Error("the season's lead may run beside it")
		}
		if err := h.send(season); !errors.Is(err, ErrStale) {
			t.Errorf("the season sent beside it: %v", err)
		}
		back := atWork(t, h.s, pinned)
		if p, _ := back.Repairs(); p.Content != j.Attempts[0].Content || !must(h.s.RepairClaimed(ctx, back, false)) {
			t.Errorf("the torrent may not be put back: %+v", back)
		}
	})
	t.Run("one of them has a pin of another release", func(t *testing.T) {
		h := newHousehold(t)
		h.packLost(3, 0)
		pinned := h.of(1, 1, 2).ID
		must(h.db.ExecContext(t.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) SELECT title_key,'p',?,1 FROM keep_bindings WHERE keep_id=?`, `{"infoHash":"`+hashOf(77)+`"}`, pinned))
		lead := repairs(t, h.s, h.db)
		if len(lead) != 1 || lead[0] == pinned {
			t.Fatalf("%v lead", lead)
		}
		j := atWork(t, h.s, lead[0])
		p, _ := j.Repairs()
		j.Status, j.Outcome, j.Attempts = JobFailed, JobExhausted, []Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: "refused"}}
		must(h.s.UpdateJob(t.Context(), j))
		repairs(t, h.s, h.db)
		if j := atWork(t, h.s, pinned); j.Kind != JobPutBack || j.ResumeRelease != "" {
			t.Errorf("it has no job of its own: %+v", j)
		}
	})
	t.Run("a person picked one of them", func(t *testing.T) {
		h := newHousehold(t)
		ctx := t.Context()
		h.packLost(4, 0)
		pick := h.of(1, 1, 1).ID
		must(h.db.ExecContext(ctx, `UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=?`, pick))
		h.offers = func(core.ListedEpisode) string { return "" }
		refuse := func(lead []int64) {
			t.Helper()
			if len(lead) != 1 {
				t.Fatalf("%v lead: %s", lead, losses(t, h.s))
			}
			j := atWork(t, h.s, lead[0])
			p, _ := j.Repairs()
			j.Status, j.Outcome, j.Attempts = JobFailed, JobExhausted, []Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: "refused"}}
			must(h.s.UpdateJob(ctx, j))
		}
		others := []int64{h.of(1, 1, 2).ID, h.of(1, 1, 3).ID, h.of(1, 1, 4).ID}
		refuse(repairs(t, h.s, h.db))
		repairs(t, h.s, h.db)
		if n := len(must(h.s.Vacancies(ctx, others))); n != 3 {
			t.Fatalf("%d of 3 went on: %s", n, losses(t, h.s))
		}
		h.work()
		h.clock.db = h.clock.db.Add(ExcludedFor)
		h.clock.t = h.clock.db
		lead := repairs(t, h.s, h.db)
		if !slices.Equal(lead, []int64{pick}) || len(must(h.s.Vacancies(ctx, others))) != 0 || strings.Count(losses(t, h.s), "gone work") != 4 {
			t.Fatalf("%v lead, and beside it: %s", lead, losses(t, h.s))
		}
		refuse(lead)
		repairs(t, h.s, h.db)
		if n := len(must(h.s.Vacancies(ctx, others))); n != 3 || h.waits(1, 1) != "" {
			t.Errorf("%d of 3 go on after it, the season waits for %q", n, h.waits(1, 1))
		}
	})
	t.Run("its torrent is refused", func(t *testing.T) {
		h := newHousehold(t)
		h.packLost(24, 0)
		h.offers = func(core.ListedEpisode) string { return "q:2*" }
		searches := len(h.searches)
		lead := repairs(t, h.s, h.db)
		if h.work(); len(lead) != 1 || len(h.searches) != searches {
			t.Fatalf("%v lead, %d searches while it is put back", lead, len(h.searches)-searches)
		}
		j := atWork(t, h.s, lead[0])
		p, _ := j.Repairs()
		j.Status, j.Outcome, j.Attempts = JobFailed, JobExhausted, []Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: "refused"}}
		must(h.s.UpdateJob(t.Context(), j))
		repairs(t, h.s, h.db)
		h.work()
		repairs(t, h.s, h.db)
		if got := losses(t, h.s); len(h.searches) != searches+1 || strings.Count(got, "ended:") != 24 {
			t.Fatalf("%d searches: %s", len(h.searches)-searches, got)
		}
	})
	t.Run("automatic goes off", func(t *testing.T) {
		h := newHousehold(t)
		k := h.packLost(3, 1)
		repairs(t, h.s, h.db)
		off := false
		must(wishes(h.s).EditShow(t.Context(), keeper, k.ID, must(h.s.readShow(t.Context(), k.ID)).revision, ShowEdit{Auto: &off}))
		repairs(t, h.s, h.db)
		searches := len(h.searches)
		if h.work(); strings.Count(losses(t, h.s), "gone auto-off") != 2 || len(h.searches) != searches {
			t.Errorf("%s, %d searches", losses(t, h.s), len(h.searches)-searches)
		}
	})
	t.Run("the season cannot be searched", func(t *testing.T) {
		h := newHousehold(t)
		h.packLost(3, 1)
		h.files = func(_ string, e core.ListedEpisode) bool { return e.Episode == 1 }
		h.seasons.Searchable = func(context.Context, core.RatingKey) (bool, error) { return false, nil }
		repairs(t, h.s, h.db)
		h.work()
		h.clock.db = h.clock.db.Add(lossRest)
		h.clock.t = h.clock.db
		repairs(t, h.s, h.db)
		for e := 2; e <= 3; e++ {
			if j := atWork(t, h.s, h.of(1, 1, e).ID); j.Kind != JobPutBack {
				t.Errorf("job %+v", j)
			}
		}
	})
}

// A page binds lost episodes to a torrent that is held: their losses end, and what
// they had is followed no more once nobody has it. Nothing is warned of any more at once.
func TestBindHeldEndsLosses(t *testing.T) {
	w, fills := heldShow(t, 5)
	ctx := t.Context()
	nameTables(t, w.db)
	season := seasonKey{w.show.TitleKey, 1}
	old := must(w.s.PutHold(ctx, Hold{ReleaseID: "old", Protocol: core.ProtocolTorrent, ContentKey: hashOf(50), Name: "Show.S01.OLD", Size: 1}))
	check(t, w.s.PutRoute(ctx, Route{HoldID: old.ID, ProviderID: "p", AccountFP: "a", ItemID: "old", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: w.clock.db}))
	var ids []int64
	for _, f := range fills {
		k := must(w.s.Get(ctx, f.KeepID))
		check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: must(w.s.Bindings(ctx, k.ID))[0].Revision, HoldID: old.ID, ReleaseID: "old", BoundBy: BoundByMatch, FilePath: "old", FileSize: 1}))
		ids = append(ids, k.ID)
	}
	if n := len(must(w.s.Vacancies(ctx, ids))); n != 0 {
		t.Fatalf("%d with a copy are vacant", n)
	}
	must(w.db.ExecContext(ctx, `UPDATE keep_routes SET status='failed',failed_at=1 WHERE hold_id=?`, old.ID))
	must2(w.s.FindLosses(ctx, 0))
	if n := len(must(w.s.Vacancies(ctx, ids))); n != 0 {
		t.Fatalf("%d are vacant before they go on", n)
	}
	repairs(t, w.s, w.db)
	vacant := must(w.s.Vacancies(ctx, ids))
	if len(vacant) != len(ids) {
		t.Fatalf("%d of %d are vacant: %s", len(vacant), len(ids), losses(t, w.s))
	}
	for i := range fills {
		fills[i].Vacancy = vacant[fills[i].KeepID]
	}
	must(w.db.ExecContext(ctx, `UPDATE keep_losses SET cause='gone',times=3`))
	check(t, w.s.refreshNeeds(ctx, ` WHERE b.keep_id IN (`+strings.Repeat("?,", len(ids)-1)+`?)`, anys(ids)...))
	warned := func() (n int) {
		check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_bindings WHERE job_need='removed-repeatedly'`).Scan(&n))
		return n
	}
	if n := warned(); n != len(ids) {
		t.Fatalf("%d of %d are warned of", n, len(ids))
	}
	marks := func() int64 { return must(w.s.readSeason(ctx, season)).marks }
	for part, page := range [][]Fill{fills[:2], fills[2:]} {
		if bound := must(w.s.BindHeld(ctx, w.show.ID, SeasonSeen{1, marks()}, hashOf(1), page, fine)); len(bound) != len(page) {
			t.Fatalf("part %d: bound %v", part, bound)
		}
	}
	if n := warned(); n != 0 {
		t.Errorf("%d are warned of still", n)
	}
	repairs(t, w.s, w.db)
	if got := losses(t, w.s); strings.Count(got, "ended:") != len(ids) {
		t.Error(got)
	}
	var tracked int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_routes WHERE hold_id=? AND next_due IS NOT NULL`, old.ID).Scan(&tracked))
	if tracked != 0 {
		t.Error("the old copy is followed still")
	}
}

// A household loses 300 films, of whose torrents 100 cannot be had any more, and 20
// of the 24 episodes of a pack. In the middle the account freezes for a day, and the
// server restarts every nine hours. Everything is back in the time that the account's adds
// allow, ten in three hours here: 200 films with their own torrent, the others with
// another one, and the episodes with one search and one add.
func TestHouseholdRepairs(t *testing.T) {
	const films = 300
	h := newHousehold(t)
	ctx := t.Context()
	h.packLost(24, 4)
	h.files = func(release string, e core.ListedEpisode) bool { return release == "q" || e.Episode <= 4 }
	h.offers = func(core.ListedEpisode) string { return "q:2*" }
	searches, sent := len(h.searches), len(h.sent)
	put := func(n int, item string) Hold {
		hold := must(h.s.PutHold(ctx, Hold{ReleaseID: fmt.Sprint("r", n), Protocol: core.ProtocolTorrent, ContentKey: hashOf(n), Name: fmt.Sprint("Film ", n), Size: 1}))
		check(t, h.s.PutRoute(ctx, Route{HoldID: hold.ID, ProviderID: "rd", AccountFP: "a", ItemID: item, Origin: OriginAdded, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: h.clock.db}))
		return hold
	}
	tie := func(keep int64, hold Hold) {
		k := must(h.s.Get(ctx, keep))
		check(t, h.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: must(h.s.Bindings(ctx, k.ID))[0].Revision, HoldID: hold.ID, ReleaseID: hold.ReleaseID, BoundBy: BoundByMatch, FilePath: "f", FileSize: 1}))
	}
	of := map[int64]int{}
	for n := 1; n <= films; n++ {
		k := must(h.s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(n)), Profile: "p"}, owner))
		of[k.ID] = n
		tie(k.ID, put(n, fmt.Sprint("item", n)))
	}
	must(h.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone',gone_at=? WHERE hold_id IN (SELECT id FROM keep_holds WHERE name LIKE 'Film %')`, ms(h.clock.db)))
	h.lost()

	const step, atOnce = 3 * time.Hour, 10
	again, other, adds, now := 0, 0, 0, 0
	// films works off the jobs of the films, as far as they may be claimed.
	work := func() {
		for _, j := range must(h.s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE kind='put-back' AND status='queued' ORDER BY id`)) {
			if !must(h.s.RepairClaimed(ctx, j, false)) {
				j.Status = JobCancelled
				must(h.s.UpdateJob(ctx, j))
				continue
			}
			if now == atOnce { // the account takes no more for now
				continue
			}
			now++
			n := of[j.KeepID]
			p, repairs := j.Repairs()
			j.Status, j.Outcome, j.Adds = JobDone, JobNone, 1
			adds++
			switch {
			case repairs && n%3 == 0:
				j.Status, j.Outcome, j.Attempts = JobFailed, JobExhausted, []Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: "refused"}}
			case repairs:
				put(n, fmt.Sprint("new", n))
				again++
			}
			must(h.s.UpdateJob(ctx, j))
			if !repairs {
				if p := must(h.s.LostRelease(ctx, j.KeepID)); p.Content != hashOf(n) || must(h.s.deadUntil(ctx, "a", p.Content, h.clock.db)).IsZero() {
					t.Errorf("film %d: tries %+v first", n, p)
				}
				tie(j.KeepID, put(1000+n, fmt.Sprint("other", n)))
				other++
			}
		}
	}
	steps := 0
	for ; steps < 100; steps++ {
		if steps%3 == 2 {
			h.s = h.clock.store(h.db)
			h.term()
		}
		switch steps {
		case 20:
			freezeAccount(t, h.s, h.db, h.clock.db, true)
		case 28:
			freezeAccount(t, h.s, h.db, h.clock.db, false)
		}
		before := again + other
		now = 0
		for range 3 { // what is refused goes on in the same hour
			repairs(t, h.s, h.db)
			work()
			h.work()
		}
		if steps >= 20 && steps < 28 && again+other != before {
			t.Fatalf("step %d: %d copies while the account is frozen", steps, again+other-before)
		}
		if must(h.s.AnyLost(ctx)) {
			h.clock.db = h.clock.db.Add(step)
			h.clock.t = h.clock.db
			continue
		}
		break
	}
	if again != 200 || other != 100 || adds != films+100 || len(h.searches) != searches+1 || !slices.Equal(h.sent[sent:], []string{"q"}) {
		t.Errorf("%d and %d films with %d adds, %d searches, sent %v; %s", again, other, adds, len(h.searches)-searches, h.sent[sent:], h.waits(1, 1))
	}
	// 400 adds are 40 full steps, eight were lost, and what goes on begins a step later.
	if steps > 40+8+2 {
		t.Errorf("took %d steps", steps)
	}
	if n := h.s; must(n.AnyLost(ctx)) {
		t.Error(losses(t, n))
	}
}

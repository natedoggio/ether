package keep

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"
)

var offered = Pick{Version: 1, Source: "ix", Release: "pack", Content: hashA, Name: "Show.S01.1080p", Size: 9}

// season gives the first episode a season's job.
func (w *showWorld) season(j Job) Job {
	w.t.Helper()
	j.KeepID, j.Kind, j.ResumeRelease = w.find(sxe(1, 1)).ID, JobSeason, offered.Encode()
	if j.Status == JobRunning {
		j.OwnerNode, j.LeaseUntil = "a", w.clock.db.Add(90*time.Second)
	}
	return must(w.s.addJob(w.t.Context(), j))
}

func (w *showWorld) person() {
	w.t.Helper()
	w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,0)`, w.find(sxe(1, 1)).ID, owner.Reason, owner.Source)
}

func (w *showWorld) change(e ShowEdit) {
	w.t.Helper()
	must(Service{Store: w.s}.EditShow(w.t.Context(), keeper, w.show.ID, w.read().revision, e))
}

// A season's job goes on only while the show gets its episodes by itself, at
// every place that asks whether anything may be done. A person who keeps the
// episode too makes no difference.
func TestSeasonJobPermission(t *testing.T) {
	off, other := false, "4K"
	stop := func(w *showWorld) {
		must(Service{Store: w.s}.UnkeepShow(w.t.Context(), keeper, w.show.TitleKey))
	}
	for _, cause := range []struct {
		name    string
		change  func(*showWorld)
		allowed bool
	}{
		{"wanted", func(*showWorld) {}, true},
		{"wanted, and a person's", (*showWorld).person, true},
		{"does nothing by itself", func(w *showWorld) { w.change(ShowEdit{Auto: &off}) }, false},
		{"does nothing by itself, and a person's", func(w *showWorld) { w.person(); w.change(ShowEdit{Auto: &off}) }, false},
		{"another profile", func(w *showWorld) { w.change(ShowEdit{Profile: &other}) }, false},
		{"stopped", stop, false},
		{"stopped, and a person's", func(w *showWorld) { w.person(); stop(w) }, false},
		{"its season taken out", func(w *showWorld) { w.change(ShowEdit{Policy: &Policy{Seasons: []int{2}}}) }, false},
		{"its season taken out, and a person's", func(w *showWorld) { w.person(); w.change(ShowEdit{Policy: &Policy{Seasons: []int{2}}}) }, false},
		{"itself off, and a person's", func(w *showWorld) { w.person(); w.choose(sxe(1, 1), choiceOff) }, false},
		{"only a person's", func(w *showWorld) {
			w.person()
			w.exec(`DELETE FROM keep_reasons WHERE reason='monitor'`)
		}, false},
	} {
		for _, door := range []struct {
			name   string
			before func(*showWorld) func() error
		}{
			{"claim", func(w *showWorld) func() error {
				j := w.season(Job{})
				return func() error {
					_, err := w.s.Advance(w.t.Context(), j, "a", 0, func(_ *Store, j Job, now time.Time, valid bool) (Job, error) {
						if !valid {
							return j, ErrStale
						}
						j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", now.Add(time.Minute)
						return j, nil
					})
					return err
				}
			}},
			{"at work", func(w *showWorld) func() error {
				j := w.season(Job{Status: JobRunning})
				return func() error { return w.s.CheckLease(w.t.Context(), j) }
			}},
			{"add", func(w *showWorld) func() error {
				j := w.season(Job{Status: JobRunning})
				return func() error { _, err := w.s.BeginDispatch(w.t.Context(), dispatchFor(j, "acct", hashA)); return err }
			}},
			{"file selection", func(w *showWorld) func() error {
				d := must(w.s.BeginDispatch(w.t.Context(), dispatchFor(w.season(Job{Status: JobRunning}), "acct", hashA)))
				return func() error { _, err := w.s.BindSelection(w.t.Context(), d.ID, "T1", []string{"1"}); return err }
			}},
			{"copy of its own add", func(w *showWorld) func() error {
				j := w.season(Job{Status: JobRunning})
				d := must(w.s.BeginDispatch(w.t.Context(), dispatchFor(j, "acct", hashA)))
				return func() error {
					out, err := w.s.SettleDispatch(w.t.Context(), inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}, park)
					if err == nil && !out.Bound {
						err = ErrStale
					}
					return err
				}
			}},
			{"a copy found", func(w *showWorld) func() error {
				j := w.season(Job{Status: JobRunning})
				return func() error {
					return w.s.Publish(w.t.Context(), j, Hold{Protocol: "torrent", ContentKey: hashB}, Route{ProviderID: "rd-1", AccountFP: "acct", ItemID: "T1", Origin: OriginMatched, Status: RoutePresent}, Binding{BoundBy: BoundByMatch, FilePath: "f"})
				}
			}},
		} {
			t.Run(cause.name+", "+door.name, func(t *testing.T) {
				w := newShowWorld(t, Policy{All: true}, 1, 1)
				w.pass(20)
				try := door.before(w)
				cause.change(w)
				if err := try(); cause.allowed && err != nil || !cause.allowed && !errors.Is(err, ErrStale) {
					t.Fatalf("%v, allowed %t", err, cause.allowed)
				}
			})
		}
	}
}

// A press makes the season's job the person's own, with an open add of it; a
// Search and a pick replace it in any state, but wait for an open add. The last
// person's leaving ends none.
func TestSeasonJobTakenOver(t *testing.T) {
	hour := testEpoch.Add(time.Hour)
	for _, tc := range []struct {
		name   string
		job    Job
		open   bool
		queued bool // after the press it starts at once
	}{
		{"queued", Job{}, false, true},
		{"running", Job{Status: JobRunning}, false, true},
		{"waiting", Job{Status: JobParked, Outcome: JobWaiting, Reason: ReasonAccountUnreadable, WaitUntil: hour, WaitProviderID: "rd-1", WaitAccountFP: "acct", FlagAt: hour}, false, true},
		{"running, its add sent", Job{Status: JobRunning}, true, false},
		{"downloading", Job{Status: JobRunning}, true, false},
	} {
		start := func(t *testing.T) (*showWorld, Job) {
			w := newShowWorld(t, Policy{All: true}, 1)
			must(w.db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
			w.pass(20)
			j := w.season(tc.job)
			if tc.open {
				d := must(w.s.BeginDispatch(t.Context(), dispatchFor(j, "acct", hashA)))
				if tc.name == "downloading" {
					j.Status, j.Outcome, j.WaitUntil = JobParked, JobDownloading, hour
					j = must(w.s.UpdateJob(t.Context(), j))
					w.exec(`UPDATE keep_dispatches SET state=?,item_id='T1',charged=1 WHERE dispatch_id=?`, DispatchPending, d.ID)
				}
			}
			if n := w.s.AddStatus().Presses; n != 0 {
				t.Fatalf("%d presses before one", n)
			}
			return w, must(w.s.Job(t.Context(), j.ID))
		}
		t.Run("press, "+tc.name, func(t *testing.T) {
			w, j := start(t)
			ctx := t.Context()
			must(wishes(w.s).Keep(ctx, actor(1, "sources.manage"), j.TitleKey))
			got := must(w.s.Job(ctx, j.ID))
			if got.Kind != JobAdd || got.Batch == j.Batch || got.ResumeRelease != "" || got.Revision == j.Revision || len(activeJobs(t, w.s, w.find(j.TitleKey))) != 1 {
				t.Fatalf("job %+v", got)
			}
			until := j.WaitUntil
			if j.Status == JobRunning && tc.open { // its answer is lost: the reading of the add comes first
				until = must(w.s.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0].ReadAt
			}
			if tc.queued != (got.Status == JobQueued) || got.OwnerNode != "" || tc.queued && !got.WaitUntil.IsZero() || !tc.queued && (got.Status != JobParked || got.Outcome != JobDownloading || !got.WaitUntil.Equal(until)) {
				t.Fatalf("job %+v, until %s", got, until)
			}
			if !tc.open && (got.Outcome != "" || got.Reason != "" || got.WaitAccountFP != "") {
				t.Fatalf("it still waits: %+v", got)
			}
			if n := w.s.AddStatus().Presses; n != 1 {
				t.Errorf("%d presses", n)
			}
			checkDue(t, w.db, tc.name)
			checkNeeds(t, w.s)
			if _, err := w.s.UpdateJob(ctx, j); !errors.Is(err, ErrStale) {
				t.Errorf("its worker goes on: %v", err)
			}
			// The show stops, the person stays: so does the job.
			w.stop()
			if ok := must(w.s.permitted(ctx, got)); !ok {
				t.Error("not permitted for the person")
			}
		})
		t.Run("press of somebody else, "+tc.name, func(t *testing.T) {
			w, j := start(t)
			ctx := t.Context()
			w.person()
			woken := 0
			defer w.s.OnChange(func(context.Context) { woken++ })()
			must(wishes(w.s).Keep(ctx, actor(1, "sources.manage"), j.TitleKey))
			if got := must(w.s.Job(ctx, j.ID)); got.Kind != JobAdd || woken == 0 || len(must(w.s.Reasons(ctx, j.KeepID))) != 3 {
				t.Fatalf("job %+v, woken %d", got, woken)
			}
			// It is theirs now: one more has nothing to take over.
			before := must(w.s.Job(ctx, j.ID)).Revision
			must(wishes(w.s).Keep(ctx, actor(3, "sources.manage"), j.TitleKey))
			if got := must(w.s.Job(ctx, j.ID)); got.Revision != before {
				t.Errorf("taken over again: %+v", got)
			}
		})
		for _, door := range []string{"search", "pick"} {
			t.Run(door+", "+tc.name, func(t *testing.T) {
				w, j := start(t)
				ctx := t.Context()
				var err error
				if door == "search" {
					_, err = Service{Store: w.s}.Act(ctx, actor(2, "sources.manage"), j.TitleKey, ActionSearch)
				} else {
					err = Service{Store: w.s}.pickTx(ctx, j.TitleKey, false, func(st *Store, _ *sql.Tx, k Keep, _ []Keep, cur *Job) error {
						_, err := st.supersede(ctx, *cur, Job{Kind: JobRetry, Batch: "pick", Reason: ReasonPicked, ResumeRelease: offered.Encode()})
						return err
					})
				}
				if tc.open {
					if !errors.Is(err, ErrBusy) {
						t.Fatal(err)
					}
					return
				}
				check(t, err)
				if got := must(w.s.Job(ctx, j.ID)); got.Status != JobCancelled {
					t.Errorf("job %+v", got)
				}
				if now := activeJobs(t, w.s, w.find(j.TitleKey)); len(now) != 1 || now[0].Kind != JobRetry {
					t.Errorf("jobs %+v", now)
				}
			})
		}
		t.Run("the last person leaves, "+tc.name, func(t *testing.T) {
			w, j := start(t)
			w.person()
			if row := must(w.s.Page(t.Context(), 0, 9, Evidence{})).Keeps; !slices.ContainsFunc(row, func(e Entry) bool { return e.ID == j.KeepID && e.Rows[0].Pick == nil }) {
				t.Errorf("shown as a pick: %+v", row)
			}
			must(w.s.RemoveReason(t.Context(), j.KeepID, owner))
			if got := must(w.s.Job(t.Context(), j.ID)); got.Status != j.Status || got.Revision != j.Revision {
				t.Errorf("job %+v", got)
			}
		})
	}
}

// Somebody keeps the episode already, and one more person presses. What the season does for
// it is that person's from then on, for whichever version it is, and nothing else begins.
func TestSeasonJobOfAVersionTakenOver(t *testing.T) {
	two := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}
	for _, tc := range []struct {
		name     string
		versions []Version
		season   []string // the versions that the season has a job for
		want     string
	}{
		{"none", two, nil, ""},
		{"of the first", two, []string{AutoSlot}, "auto add"},
		{"of the second", two, []string{"uhd"}, "uhd add"},
		{"of both", two, []string{AutoSlot, "uhd"}, "auto add, uhd add"},
		{"of the second, the first is off", two[1:], []string{"uhd"}, "uhd add"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{All: true}, 1)
			w.pass(20)
			w.person()
			episode := sxe(1, 1)
			keptIn(t, w.s, episode, tc.versions)
			w.exec(`UPDATE keep_jobs SET status='cancelled'`)
			for _, v := range tc.season {
				must(w.s.addJob(t.Context(), Job{KeepID: versionRow(t, w.s, episode, v).ID, Kind: JobSeason, ResumeRelease: offered.Encode()}))
			}
			must(wishes(w.s).Keep(t.Context(), actor(1, "sources.manage"), episode))
			if got := began(t, w.s, episode, 0); got != tc.want {
				t.Errorf("at work: %q, want %q", got, tc.want)
			}
		})
	}
}

// What an end is about, by what became of the release, and that no end and no
// wait of such a job warns anybody.
func TestSeasonJobEnds(t *testing.T) {
	at := testEpoch
	week, hours := at.Add(ExcludedFor), at.Add(HeldFor)
	for _, tc := range []struct {
		name  string
		last  Attempt
		stop  string
		want  SeasonEnd
		until time.Time
	}{
		{name: "refused", last: Attempt{Outcome: "refused"}, want: EndRelease},
		{name: "never arrived", last: Attempt{Outcome: "not-arrived"}, want: EndRelease},
		{name: "not seen, which proves nothing", last: Attempt{Outcome: "not-arrived"}, stop: endUnproven, want: EndAccount, until: hours},
		{name: "failed", last: Attempt{Outcome: "failed"}, want: EndRelease},
		{name: "failed on an account", last: Attempt{Outcome: "failed", Account: "acct"}, want: EndAccount, until: week},
		{name: "too large for an account", last: Attempt{Outcome: "failed", Account: "acct", No: NoTooLarge}, stop: NoTooLarge, want: EndAccount, until: at},
		{name: "refused by an account while another was not asked", last: Attempt{Outcome: "failed", Account: "acct", No: NoDeclined}, stop: NoDeclined, want: EndAccount, until: at},
		{name: "stood still on an account", last: Attempt{Outcome: "stalled", Account: "acct"}, want: EndAccount, until: week},
		{name: "its files refused", last: Attempt{Outcome: "failed"}, stop: StopBlocked, want: EndRelease},
		{name: "every selection used", last: Attempt{Outcome: "failed"}, stop: StopSelectionsSpent, want: EndRelease},
		{name: "downloads are off", last: Attempt{Outcome: "failed"}, stop: StopDownloadOff, want: EndAccount, until: hours},
		{name: "another installation's", last: Attempt{Outcome: "failed"}, stop: StopInstallation, want: EndAccount, until: hours},
		{name: "a trial nobody can repeat", last: Attempt{Outcome: "unselected"}, want: EndAccount, until: hours},
		{name: "the answer lost", last: Attempt{Outcome: "unconfirmed-miss"}, want: EndAccount, until: hours},
		{name: "the account full", last: Attempt{Outcome: "account-full"}, want: EndAccount, until: hours},
		{name: "the account gone", last: Attempt{Outcome: "no-account"}, want: EndAccount, until: hours},
		{name: "passed over", last: HeldNote("pack", hashA, at.Add(time.Hour)), want: EndAccount, until: at.Add(time.Hour)},
		{name: "nothing known", want: EndAccount, until: hours},
		{name: "does not fit", last: Attempt{Outcome: AttemptUnfit}, want: EndEpisode},
		{name: "the wrong file", last: Attempt{Outcome: WrongFile}, want: EndEpisode},
		{name: "no file for it", last: Attempt{Outcome: AttemptNoFile}, want: EndEpisode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, until := EndOf(tc.last, tc.stop, at); got != tc.want || !until.Equal(tc.until) {
				t.Errorf("%q until %s", got, until)
			}
		})
	}

	w := newShowWorld(t, Policy{All: true}, 1)
	ctx := t.Context()
	w.pass(20)
	quiet := func(what string) {
		t.Helper()
		if warned, _ := must3(w.s.Attention(ctx)); warned {
			t.Errorf("%s: it warns", what)
		}
		checkNeeds(t, w.s)
	}
	says := func(j Job, want SeasonEnd, until time.Time) {
		t.Helper()
		if got, at := j.SeasonEnd(); got != want || !at.Equal(until) {
			t.Errorf("%q until %s, want %q", got, at, want)
		}
	}
	j := w.season(Job{})
	for _, outcome := range []JobOutcome{JobWaiting, JobWaitedTooLong, JobSelectionStopped, JobAddsOff, JobExhausted} {
		j.Status, j.Outcome, j.WaitUntil = JobParked, outcome, at.Add(time.Hour)
		j = must(w.s.UpdateJob(ctx, j))
		quiet(string(outcome))
	}
	says(j, EndNothing, time.Time{})
	j.EndSeason(EndAccount, hours)
	j = must(w.s.UpdateJob(ctx, j))
	quiet("ended")
	says(j, EndAccount, hours)
	if j.Status != JobFailed || !SamePick(j.ResumeRelease, offered.Encode()) {
		t.Errorf("%+v", j)
	}

	// An older server closes one, and stores the warning by its own rule; the
	// next leader corrects it.
	j = w.season(Job{})
	if closed := must(w.s.CloseInvalid(ctx, j.ID, j.Revision)); !closed {
		t.Fatal("not closed")
	}
	w.exec(`UPDATE keep_bindings SET job_need='exhausted' WHERE keep_id=?`, j.KeepID)
	for cursor, done := "", false; !done; {
		var err error
		cursor, done, err = w.s.CheckNeeds(ctx, cursor)
		check(t, err)
	}
	quiet("closed by an older server")
	says(must(w.s.Job(ctx, j.ID)), EndNothing, time.Time{})
}

// start makes the season's job that gets p for v.
func (w *showWorld) start(v Vacancy, p Pick) (j Job, err error) {
	err = w.s.WithLeaderTx(w.t.Context(), func(tx *sql.Tx) (err error) {
		j, err = w.s.WithTx(tx).startSeasonJob(w.t.Context(), tx, w.show.ID, v, p)
		return err
	})
	return j, err
}

// A season's job is made for the vacancy its season saw, and for nothing that
// came after it.
func TestStartSeasonJob(t *testing.T) {
	off := false
	for _, tc := range []struct {
		name    string
		change  func(w *showWorld)
		started bool
	}{
		{"nothing", func(*showWorld) {}, true},
		{"a search that found nothing", func(w *showWorld) {
			must(w.s.AddJob(w.t.Context(), Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
		}, true},
		{"a copy", func(w *showWorld) { w.hold(sxe(1, 1)) }, false},
		{"a job", func(w *showWorld) { must(w.s.AddJob(w.t.Context(), Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobAdd})) }, false},
		{"a pick that failed", func(w *showWorld) {
			must(w.s.AddJob(w.t.Context(), Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobRetry, Status: JobFailed, Reason: ReasonPicked, ResumeRelease: offered.Encode()}))
		}, false},
		{"a copy that went again", func(w *showWorld) {
			w.hold(sxe(1, 1))
			w.exec(`UPDATE keep_bindings SET hold_id=NULL,ever_held=0,revision=revision+1 WHERE title_key=?`, sxe(1, 1))
		}, false},
		{"other settings", func(w *showWorld) { must(w.s.Update(w.t.Context(), w.find(sxe(1, 1)))) }, false},
		{"let go", func(w *showWorld) {
			must(w.s.RemoveReason(w.t.Context(), w.find(sxe(1, 1)).ID, showReason(w.show.ID)))
		}, false},
		{"the show does nothing by itself", func(w *showWorld) { w.change(ShowEdit{Auto: &off}) }, false},
		{"the show stopped", (*showWorld).stop, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{All: true}, 1)
			w.pass(20)
			id := w.find(sxe(1, 1)).ID
			v := must(w.s.Vacancies(t.Context(), []int64{id}))[id]
			tc.change(w)
			j, err := w.start(v, offered)
			if tc.started {
				if check(t, err); j.Kind != JobSeason || j.Status != JobQueued || w.s.AddStatus().Presses != 0 && tc.name == "nothing" {
					t.Errorf("job %+v", j)
				}
				if _, err := w.start(v, offered); !errors.Is(err, ErrStale) {
					t.Errorf("a second one: %v", err)
				}
			} else if !errors.Is(err, ErrStale) {
				t.Errorf("%+v, %v", j, err)
			}
		})
	}
	w := newShowWorld(t, Policy{All: true}, 1)
	w.pass(20)
	id := w.find(sxe(1, 1)).ID
	v := must(w.s.Vacancies(t.Context(), []int64{id}))[id]
	for _, p := range []Pick{{}, {Version: 1, Source: "ix", Release: "pack"}} {
		if _, err := w.start(v, p); !errors.Is(err, ErrInvalidJob) {
			t.Errorf("%+v: %v", p, err)
		}
	}
	// What another job's record says of its own way is not taken over.
	used := offered
	used.Sent, used.End, used.EndUntil = true, EndAccount, 7
	if j := must(w.start(v, used)); j.ResumeRelease != offered.Encode() {
		t.Errorf("record %s", j.ResumeRelease)
	}
	if _, err := w.s.AddJob(t.Context(), Job{KeepID: id, Kind: JobSeason, ResumeRelease: offered.Encode()}); !errors.Is(err, ErrInvalidJob) {
		t.Errorf("made without its vacancy: %v", err)
	}
}

// It sends once, whatever became of that, and its files are selected only while
// it is at work.
func TestSeasonJobSendsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		job  Job
		open bool
		err  error
	}{
		{"sent before", Job{Status: JobRunning, Adds: 1}, false, ErrSendsSpent},
		{"being sent elsewhere", Job{Status: JobRunning}, true, ErrSendsSpent},
	} {
		w := newShowWorld(t, Policy{All: true}, 1)
		w.pass(20)
		j := w.season(tc.job)
		if tc.open {
			must(w.s.BeginDispatch(t.Context(), dispatchFor(j, "acct", hashA)))
		}
		if _, err := w.s.BeginDispatch(t.Context(), dispatchFor(j, "other", hashA)); !errors.Is(err, tc.err) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// An add that was begun and then not charged, as when the login is refused,
	// was the one all the same; the job's worker goes on with the job it has.
	w := newShowWorld(t, Policy{All: true}, 1)
	w.pass(20)
	j := w.season(Job{Status: JobRunning})
	d := must(w.s.BeginDispatch(t.Context(), dispatchFor(j, "acct", hashA)))
	check(t, w.s.CheckLease(t.Context(), j))
	out := must(w.s.SettleDispatch(t.Context(), inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptUnsent}}, func(j Job, _ Settled, _ time.Time) (Job, error) {
		if !j.Sent() || j.Adds != 0 {
			t.Errorf("job %+v", j)
		}
		j.Status, j.OwnerNode, j.LeaseUntil = JobQueued, "", time.Time{}
		return j, nil
	}))
	if j = must(w.s.Job(t.Context(), j.ID)); out.Decision.Action != DispatchRelease || !j.Sent() || !SamePick(j.ResumeRelease, offered.Encode()) || !(Job{ResumeRelease: NextPick(j.ResumeRelease, offered.Encode(), false)}).Sent() {
		t.Errorf("%v, job %+v", out.Decision, j)
	}
	for _, change := range []string{`UPDATE keep_jobs SET status='cancelled',due_at=NULL`, `DELETE FROM keep_jobs`} {
		w := newShowWorld(t, Policy{All: true}, 1)
		w.pass(20)
		d := must(w.s.BeginDispatch(t.Context(), dispatchFor(w.season(Job{Status: JobRunning}), "acct", hashA)))
		w.exec(change)
		if _, err := w.s.BindJobSelection(t.Context(), JobSeason, d.ID, "T1", []string{"1"}); !errors.Is(err, ErrStale) {
			t.Errorf("%s: %v", change, err)
		}
	}
}

// An add nobody finds: only an account that can prove it is not there says that
// the release did not arrive.
func TestSeasonJobNotFound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		seen   bool // its item was there once
		proven bool
		want   SeasonEnd
	}{
		{"never seen, no proof", false, false, EndAccount},
		{"never seen", false, true, EndAccount},
		{"seen before, no proof", true, false, EndAccount},
		{"seen before", true, true, EndRelease},
	} {
		w := newShowWorld(t, Policy{All: true}, 1)
		ctx := t.Context()
		w.pass(20)
		j := w.season(Job{Status: JobRunning})
		d := must(w.s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
		if tc.seen {
			w.exec(`UPDATE keep_dispatches SET state=?,item_id='T1',charged=1 WHERE dispatch_id=?`, DispatchPending, d.ID)
		}
		j = must(w.s.Job(ctx, j.ID))
		j.Status, j.Outcome, j.WaitUntil = JobParked, JobDownloading, d.ReadAt
		j = must(w.s.UpdateJob(ctx, j))
		w.clock.db = w.clock.db.Add(3 * time.Hour)
		var ended Job
		out, err := w.s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: Reading{State: ReadComplete, At: w.clock.db, Item: ItemAbsent, Proven: tc.proven}}, func(j Job, out Settled, at time.Time) (Job, error) {
			last, _ := j.LastAttempt()
			j.EndSeason(EndOf(last, out.EndedBy, at))
			ended = j
			return j, nil
		})
		if end, _ := ended.SeasonEnd(); err != nil || out.Decision.Action != DispatchClose || end != tc.want {
			t.Errorf("%s: about %q, %+v, %v", tc.name, end, out, err)
		}
	}
}

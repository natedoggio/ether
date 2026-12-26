package keep

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// pickFixture is a kept film with a ready candidate list: a film row, the
// same release ID from a second indexer with other content, and an episode
// of a pack (its file target), each with a token.
type pickFixture struct {
	*reviewFixture
	manager Principal
	rows    []core.Release
}

func newPickFixture(t *testing.T) *pickFixture {
	t.Helper()
	f := &pickFixture{reviewFixture: newReviewFixture(t), manager: actor(2, "sources.manage")}
	twin := torrentRow(7, "Film.2029.1080p.WEB.H264-OTHER")
	twin.ID, twin.IndexerID = "rel-1", "idx-b"
	episode := torrentRow(3, "Show.S01.1080p.WEB.H264-GRP")
	episode.Target = &core.ReleaseTarget{Season: 1, Episode: 2, PackID: "pack-3", MovieTitles: []string{"Film"}}
	f.rows = []core.Release{torrentRow(1, "Film.2029.2160p.WEB.H265-GRP"), twin, episode}
	f.review = func(context.Context) (core.KeepReview, error) { return core.KeepReview{Eligible: f.rows}, nil }
	f.press(t)
	return f
}

// press runs a review and returns the list.
func (f *pickFixture) press(t *testing.T) Candidates {
	t.Helper()
	return must(f.svc.SearchCandidates(t.Context(), f.manager, f.film.TitleKey))
}

// token is the token of eligible row i on the stored list.
func (f *pickFixture) token(t *testing.T, i int) string {
	t.Helper()
	got := must(f.svc.Candidates(t.Context(), f.manager, f.film.TitleKey))
	if got.State != CandidatesReady || got.Eligible[i].Token == "" {
		t.Fatalf("no token on row %d: %+v", i, got)
	}
	return got.Eligible[i].Token
}

// job is the title's latest job.
func (f *pickFixture) job(t *testing.T) Job {
	t.Helper()
	jobs := must(f.s.Jobs(t.Context(), f.film.ID))
	return jobs[len(jobs)-1]
}

// setJob moves the title's latest job to status (and outcome).
func (f *pickFixture) setJob(t *testing.T, status JobStatus, outcome JobOutcome) Job {
	t.Helper()
	j := f.job(t)
	j.Status, j.Outcome = status, outcome
	switch status {
	case JobParked:
		j.WaitUntil = f.clock.db.Add(time.Hour)
	case JobRunning:
		j.OwnerNode, j.LeaseUntil = "node", f.clock.db.Add(time.Minute)
	}
	return must(f.s.UpdateJob(t.Context(), j))
}

// bind binds the film to a held release, as a match would.
func (f *pickFixture) bind(t *testing.T) Binding {
	t.Helper()
	ctx := t.Context()
	h := must(f.s.PutHold(ctx, Hold{ReleaseID: "old", Protocol: core.ProtocolTorrent, ContentKey: hash(40)}))
	b := must(f.s.Bindings(ctx, f.film.ID))[0]
	b.HoldID, b.ReleaseID, b.BoundBy, b.FilePath = h.ID, "old", BoundByMatch, "f.mkv"
	check(t, f.s.Bind(ctx, b))
	return must(f.s.Bindings(ctx, f.film.ID))[0]
}

func (f *pickFixture) choices(t *testing.T) string {
	t.Helper()
	var raw string
	check(t, f.db.QueryRowContext(t.Context(), `SELECT choices FROM keep_candidates WHERE keep_id=? AND title_key=?`, f.film.ID, f.film.TitleKey).Scan(&raw))
	return raw
}

// wantPick checks that j is the pick of row r.
func wantPick(t *testing.T, j Job, r core.Release) Pick {
	t.Helper()
	p, ok := ParsePick(j.ResumeRelease)
	var target string
	if r.Target != nil {
		target = string(must(json.Marshal(r.Target)))
	}
	if !ok || j.Reason != ReasonPicked || j.Kind != JobRetry || j.Status != JobQueued || p.Source != r.IndexerID || p.Release != r.ID ||
		p.Content != r.TorrentInfoHash() || p.Target != target || p.Name != r.Name || p.Size != r.Size {
		t.Fatalf("job %+v, pick %+v, want %s/%s", j, p, r.IndexerID, r.ID)
	}
	return p
}

// A pick takes over the title's work in every state that admits one:
// it supersedes a parked job and follows a finished one, never touches
// a queued or running job or an open add, and names exactly the row its
// token stands for (here the twin with the same release ID from another
// indexer, and an episode of a pack with its file target).
func TestPickStates(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  JobStatus
		outcome JobOutcome
		row     int
		bound   bool
		err     error
	}{
		{"parked", JobParked, JobNoRelease, 1, false, nil},
		{"parked pick", JobParked, JobWaiting, 2, false, nil},
		{"downloading for another version", JobParked, JobDownloading, 1, false, nil},
		{"done", JobDone, JobNone, 0, false, nil},
		{"failed", JobFailed, JobExhausted, 1, false, nil},
		{"cancelled", JobCancelled, JobNone, 2, false, nil},
		{"ready", JobDone, JobNone, 1, true, nil},
		{"ready parked", JobParked, JobWaiting, 0, true, nil},
		{"queued", JobQueued, JobNone, 0, false, ErrBusy},
		{"running", JobRunning, JobNone, 0, false, ErrBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPickFixture(t)
			ctx := t.Context()
			var before Binding
			if tc.bound {
				before = f.bind(t)
				f.press(t) // the bind made the first list stale
			}
			if tc.name == "parked pick" {
				// A waiting pick is replaced by the next one.
				f.setJob(t, JobDone, JobNone)
				must(f.svc.Pick(ctx, f.manager, f.film.TitleKey, f.token(t, 0)))
				f.press(t)
			}
			old := f.setJob(t, tc.status, tc.outcome)
			token := f.token(t, tc.row)
			batch, err := f.svc.Pick(ctx, f.manager, f.film.TitleKey, token)
			if !errors.Is(err, tc.err) {
				t.Fatalf("pick: %v, want %v", err, tc.err)
			}
			if tc.err != nil {
				if f.job(t).ID != old.ID || f.choices(t) == "[]" {
					t.Fatal("a refused pick changed the job or the list")
				}
				return
			}
			j := f.job(t)
			wantPick(t, j, f.rows[tc.row])
			if j.Batch != batch || j.ID == old.ID {
				t.Fatalf("batch %q job %+v", batch, j)
			}
			if prev := must(f.s.Job(ctx, old.ID)); tc.status == JobParked && prev.Status != JobCancelled || tc.status != JobParked && prev.Status != tc.status {
				t.Fatalf("previous job %+v", prev)
			}
			// Every token is revoked; the rows stay readable.
			if f.choices(t) != "[]" {
				t.Fatal("tokens not revoked")
			}
			list := must(f.svc.Candidates(ctx, f.manager, f.film.TitleKey))
			if len(list.Eligible) != len(f.rows) || list.Eligible[0].Token != "" || list.Eligible[1].Token != "" {
				t.Fatalf("list after the pick %+v", list)
			}
			// A bound title stays bound: the binding moves only when the
			// picked release is published.
			if b := must(f.s.Bindings(ctx, f.film.ID))[0]; tc.bound && (b.Revision != before.Revision || b.HoldID != before.HoldID || j.BindingRevision != b.Revision) {
				t.Fatalf("binding %+v, before %+v, job revision %d", b, before, j.BindingRevision)
			}
			row := must(f.s.Page(ctx, 0, 1, Evidence{})).Keeps[0].Rows[0]
			if row.Pick == nil || row.Pick.Status != PickQueued || row.Pick.Name != f.rows[tc.row].Name || row.Pick.Size != f.rows[tc.row].Size {
				t.Fatalf("summary %+v", row.Pick)
			}
		})
	}
}

// A pick is refused, changing nothing, when its token is not current: an
// expired or stale list, a token another pick revoked (two managers on one
// list), an unknown or empty token; under a strict pin set after the
// review; for a viewer; and once the server shuts down.
func TestPickRefusals(t *testing.T) {
	type setup func(t *testing.T, f *pickFixture) (Principal, string)
	pinned := func(fallback int) setup {
		return func(t *testing.T, f *pickFixture) (Principal, string) {
			must(f.db.ExecContext(t.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at,fallback) VALUES(?,?,'{}',1,?)`, f.film.TitleKey, "rel-9", fallback))
			return f.manager, f.token(t, 0)
		}
	}
	for _, tc := range []struct {
		name  string
		setup setup
		err   error
	}{
		{"expired", func(t *testing.T, f *pickFixture) (Principal, string) {
			token := f.token(t, 0)
			f.clock.db = f.clock.db.Add(candidateWindow)
			return f.manager, token
		}, ErrChoiceStale},
		{"just in time", func(t *testing.T, f *pickFixture) (Principal, string) {
			token := f.token(t, 0)
			f.clock.db = f.clock.db.Add(candidateWindow - time.Millisecond)
			return f.manager, token
		}, nil},
		{"clock behind", func(t *testing.T, f *pickFixture) (Principal, string) {
			token := f.token(t, 0)
			f.clock.db = f.clock.db.Add(-time.Second)
			return f.manager, token
		}, ErrChoiceStale},
		{"binding changed", func(t *testing.T, f *pickFixture) (Principal, string) {
			token := f.token(t, 0)
			f.bind(t)
			return f.manager, token
		}, ErrChoiceStale},
		{"profile changed", func(t *testing.T, f *pickFixture) (Principal, string) {
			token := f.token(t, 0)
			must(f.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='other' WHERE id=?`, f.film.ID))
			return f.manager, token
		}, ErrChoiceStale},
		{"revoked by another manager", func(t *testing.T, f *pickFixture) (Principal, string) {
			old := f.token(t, 1)
			must(f.svc.Pick(t.Context(), Principal{Owner: true, ID: 1}, f.film.TitleKey, f.token(t, 0)))
			f.setJob(t, JobParked, JobWaiting)
			return f.manager, old
		}, ErrChoiceStale},
		{"busy with the other pick", func(t *testing.T, f *pickFixture) (Principal, string) {
			old := f.token(t, 1)
			must(f.svc.Pick(t.Context(), Principal{Owner: true, ID: 1}, f.film.TitleKey, f.token(t, 0)))
			return f.manager, old
		}, ErrBusy},
		{"unknown", func(t *testing.T, f *pickFixture) (Principal, string) { return f.manager, "nope" }, ErrChoiceStale},
		{"empty", func(t *testing.T, f *pickFixture) (Principal, string) { return f.manager, "" }, ErrChoiceStale},
		{"strict pin after review", pinned(0), ErrPinned},
		{"fallback pin", pinned(1), nil},
		{"open add", func(t *testing.T, f *pickFixture) (Principal, string) {
			token := f.token(t, 0)
			f.openAdd(t)
			return f.manager, token
		}, ErrBusy},
		{"viewer", func(t *testing.T, f *pickFixture) (Principal, string) { return actor(3, "sources.view"), f.token(t, 0) }, ErrForbidden},
		{"nobody", func(t *testing.T, f *pickFixture) (Principal, string) { return Principal{}, f.token(t, 0) }, ErrForbidden},
		{"closing", func(t *testing.T, f *pickFixture) (Principal, string) {
			token := f.token(t, 0)
			f.svc.Work = func(context.Context) (context.Context, func(), bool) { return nil, nil, false }
			return f.manager, token
		}, ErrClosing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPickFixture(t)
			f.setJob(t, JobDone, JobNone)
			p, token := tc.setup(t, f)
			before, choices := f.job(t), f.choices(t)
			_, err := f.svc.Pick(t.Context(), p, f.film.TitleKey, token)
			if !errors.Is(err, tc.err) {
				t.Fatalf("pick: %v, want %v", err, tc.err)
			}
			if tc.err == nil {
				wantPick(t, f.job(t), f.rows[0])
				return
			}
			if after := f.job(t); after.ID != before.ID || after.Revision != before.Revision || f.choices(t) != choices {
				t.Fatalf("a refused pick changed the job %+v or the list", after)
			}
		})
	}
}

// openAdd records an open add of the title's latest job and parks the job
// on a timed wait, as an add still being confirmed leaves it.
func (f *pickFixture) openAdd(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	j := f.job(t)
	must(f.db.ExecContext(ctx, `UPDATE keep_jobs SET status='running',owner_node='a',lease_until=? WHERE id=?`, ms(f.clock.db.Add(time.Minute)), j.ID))
	must(f.s.BeginDispatch(ctx, dispatchFor(j, "acct", hash(1))))
	must(f.db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting',outcome='downloading',owner_node='',lease_until=0,wait_until=? WHERE id=?`, ms(f.clock.db.Add(time.Hour)), j.ID))
}

// ClearPick drops a waiting or failed pick. An unbound title gets an
// automatic job; a bound one keeps its binding and gets none. The failed
// pick's warning and summary go with it.
func TestClearPick(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bound  bool
		failed bool
	}{
		{"unbound waiting", false, false},
		{"unbound failed", false, true},
		{"bound waiting", true, false},
		{"bound failed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPickFixture(t)
			ctx := t.Context()
			var b Binding
			if tc.bound {
				b = f.bind(t)
				f.press(t)
			}
			f.setJob(t, JobDone, JobNone)
			must(f.svc.Pick(ctx, f.manager, f.film.TitleKey, f.token(t, 0)))
			picked := f.setJob(t, JobParked, JobWaiting)
			if tc.failed {
				picked = f.setJob(t, JobFailed, JobExhausted)
				if need := f.need(t); need != string(JobExhausted) {
					t.Fatalf("failed pick need %q", need)
				}
			}
			f.press(t)
			if err := f.svc.ClearPick(ctx, actor(3, "sources.view"), f.film.TitleKey); !errors.Is(err, ErrForbidden) {
				t.Fatal(err)
			}
			check(t, f.svc.ClearPick(ctx, f.manager, f.film.TitleKey))
			if got := must(f.s.Job(ctx, picked.ID)); got.Status != JobCancelled {
				t.Fatalf("pick after clear %+v", got)
			}
			last := f.job(t)
			if tc.bound && last.ID != picked.ID || !tc.bound && (last.ID == picked.ID || last.Status != JobQueued || last.Reason != "" || last.ResumeRelease != "") {
				t.Fatalf("job after clear %+v", last)
			}
			if tc.bound {
				if after := must(f.s.Bindings(ctx, f.film.ID))[0]; after.Revision != b.Revision || after.HoldID != b.HoldID {
					t.Fatal("clear moved the binding")
				}
			}
			row := must(f.s.Page(ctx, 0, 1, Evidence{})).Keeps[0].Rows[0]
			if row.Pick != nil || f.need(t) != "" || f.choices(t) != "[]" {
				t.Fatalf("after clear: summary %+v, need %q, choices %s", row.Pick, f.need(t), f.choices(t))
			}
			if err := f.svc.ClearPick(ctx, f.manager, f.film.TitleKey); !errors.Is(err, ErrNoPick) && !errors.Is(err, ErrBusy) {
				t.Fatalf("second clear: %v", err)
			}
		})
	}
	t.Run("only a show's, and not wanted", func(t *testing.T) {
		f := newPickFixture(t)
		f.setJob(t, JobDone, JobNone)
		must(f.svc.Pick(t.Context(), f.manager, f.film.TitleKey, f.token(t, 0)))
		picked := f.setJob(t, JobParked, JobWaiting)
		must(f.db.ExecContext(t.Context(), `UPDATE keep_reasons SET reason='monitor',source='77' WHERE keep_id=?`, f.film.ID))
		check(t, f.svc.ClearPick(t.Context(), f.manager, f.film.TitleKey))
		if last := f.job(t); last.ID != picked.ID || last.Status != JobCancelled {
			t.Fatalf("job after clear %+v", last)
		}
	})
	t.Run("no pick", func(t *testing.T) {
		f := newPickFixture(t)
		f.setJob(t, JobParked, JobNoRelease)
		if err := f.svc.ClearPick(t.Context(), f.manager, f.film.TitleKey); !errors.Is(err, ErrNoPick) {
			t.Fatal(err)
		}
	})
	t.Run("busy", func(t *testing.T) {
		f := newPickFixture(t)
		f.setJob(t, JobDone, JobNone)
		must(f.svc.Pick(t.Context(), f.manager, f.film.TitleKey, f.token(t, 0)))
		if err := f.svc.ClearPick(t.Context(), f.manager, f.film.TitleKey); !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}
	})
}

func (f *pickFixture) need(t *testing.T) string {
	t.Helper()
	var need string
	check(t, f.db.QueryRowContext(t.Context(), `SELECT job_need FROM keep_bindings WHERE keep_id=? AND title_key=?`, f.film.ID, f.film.TitleKey).Scan(&need))
	return need
}

// Retry keeps a waiting pick's exact release and drops its cursor; Search
// never drops a pick, waiting or failed; Retry of a failed pick has nothing
// to retry.
func TestActOnPick(t *testing.T) {
	f := newPickFixture(t)
	ctx := t.Context()
	f.setJob(t, JobDone, JobNone)
	must(f.svc.Pick(ctx, f.manager, f.film.TitleKey, f.token(t, 2)))
	j := f.setJob(t, JobParked, JobWaiting)
	var withCursor map[string]any
	check(t, json.Unmarshal([]byte(j.ResumeRelease), &withCursor))
	withCursor["next"], withCursor["prefix"] = 3, "abc"
	j.ResumeRelease = string(must(json.Marshal(withCursor)))
	j = must(f.s.UpdateJob(ctx, j))
	if _, err := f.svc.Act(ctx, f.manager, f.film.TitleKey, ActionSearch); !errors.Is(err, ErrPicked) {
		t.Fatalf("search on a waiting pick: %v", err)
	}
	must(f.svc.Act(ctx, f.manager, f.film.TitleKey, ActionRetry))
	next := f.job(t)
	p := wantPick(t, next, f.rows[2])
	if next.ID == j.ID || p.Encode() != next.ResumeRelease {
		t.Fatalf("retry kept the cursor or lost the pick: %s", next.ResumeRelease)
	}
	f.setJob(t, JobFailed, JobExhausted)
	if _, err := f.svc.Act(ctx, f.manager, f.film.TitleKey, ActionSearch); !errors.Is(err, ErrPicked) {
		t.Fatalf("search on a failed pick: %v", err)
	}
	if _, err := f.svc.Act(ctx, f.manager, f.film.TitleKey, ActionRetry); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("retry of a failed pick: %v", err)
	}
	// Once cleared, Search is automatic again.
	check(t, f.svc.ClearPick(ctx, f.manager, f.film.TitleKey))
	f.setJob(t, JobParked, JobNoRelease)
	must(f.svc.Act(ctx, f.manager, f.film.TitleKey, ActionSearch))
	if last := f.job(t); last.Reason != "" || last.ResumeRelease != "" {
		t.Fatalf("search after clear %+v", last)
	}
}

// The pick summary is the binding's latest picked job of its current
// revision, active or failed, read from the job row alone.
func TestPickSummary(t *testing.T) {
	pick := Pick{Version: 1, Source: "idx", Release: "rel", Content: hash(1), Name: "Film.2029.1080p", Size: 9}.Encode()
	seen, held, miss := Attempt{ReleaseID: "rel", Outcome: "not-held"}, HeldNote("rel", "", testEpoch), Attempt{ReleaseID: "rel", Outcome: "unconfirmed-miss"}
	on := func(outcome, account string) Attempt {
		return Attempt{ReleaseID: "rel", Outcome: outcome, Account: account}
	}
	ended := func(attempts ...Attempt) Job {
		return Job{Status: JobFailed, Outcome: JobExhausted, Attempts: attempts}
	}
	told := func(outcome string) *PickSummary {
		return &PickSummary{PickFailed, outcome, "Film.2029.1080p", 9, false, "", ""}
	}
	hidden := Pick{Version: 1, Source: "idx", Release: "rel", Content: hash(1), Name: "magnet:?xt=urn:btih:" + hash(1)}.Encode()
	for _, tc := range []struct {
		name string
		job  Job
		want *PickSummary
	}{
		{"queued", Job{Status: JobQueued}, &PickSummary{PickQueued, "", "Film.2029.1080p", 9, false, "", ""}},
		{"running", Job{Status: JobRunning}, &PickSummary{PickQueued, "", "Film.2029.1080p", 9, false, "", ""}},
		{"downloading", Job{Status: JobParked, Outcome: JobDownloading}, &PickSummary{PickPending, "downloading", "Film.2029.1080p", 9, false, "", ""}},
		{"adds off", Job{Status: JobParked, Outcome: JobAddsOff}, &PickSummary{PickWaiting, "adds-off", "Film.2029.1080p", 9, false, "", ""}},
		{"account full", Job{Status: JobParked, Outcome: JobWaitedTooLong}, &PickSummary{PickWaiting, "waited-too-long", "Film.2029.1080p", 9, false, "", ""}},
		{"refused", Job{Status: JobFailed, Outcome: JobExhausted, Attempts: []Attempt{{ReleaseID: "rel", Outcome: "not-held"}, {ReleaseID: "rel", Outcome: "refused"}}}, &PickSummary{PickFailed, "refused", "Film.2029.1080p", 9, false, "", ""}},
		{"gone", Job{Status: JobFailed, Outcome: JobExhausted, Attempts: []Attempt{{ReleaseID: "rel", Outcome: "gone"}}}, &PickSummary{PickFailed, "gone", "Film.2029.1080p", 9, false, "", ""}},
		{"the marked file", Job{Status: JobFailed, Outcome: JobExhausted, Attempts: []Attempt{{ReleaseID: "rel", Outcome: "wrong-file"}}}, &PickSummary{PickFailed, "wrong-file", "Film.2029.1080p", 9, false, "", ""}},
		{"sends spent", Job{Status: JobFailed, Outcome: JobExhausted, Adds: FirstTries, Attempts: []Attempt{{ReleaseID: "rel", Outcome: "unconfirmed-miss"}}}, &PickSummary{PickFailed, "sends-spent", "Film.2029.1080p", 9, false, "", ""}},
		{"spent on the last send", Job{Status: JobFailed, Outcome: JobExhausted, Adds: FirstTries, Attempts: []Attempt{{ReleaseID: "rel", Outcome: "failed"}}}, &PickSummary{PickFailed, "failed", "Film.2029.1080p", 9, false, "", ""}},
		{"no account", Job{Status: JobFailed, Outcome: JobExhausted, Attempts: []Attempt{{ReleaseID: "rel", Outcome: "no-account"}}}, &PickSummary{PickFailed, "no-account", "Film.2029.1080p", 9, false, "", ""}},
		{"not arrived", Job{Status: JobFailed, Outcome: JobExhausted, Attempts: []Attempt{{ReleaseID: "rel", Outcome: "not-arrived"}, {ReleaseID: "other", Outcome: "refused"}}}, &PickSummary{PickFailed, "not-arrived", "Film.2029.1080p", 9, false, "", ""}},
		{"repeated clean miss", Job{Status: JobFailed, Outcome: JobExhausted, Attempts: []Attempt{{ReleaseID: "rel", Outcome: "unconfirmed-miss"}}}, &PickSummary{PickFailed, "not-arrived", "Film.2029.1080p", 9, false, "", ""}},
		{"send cap after a wait", Job{Status: JobFailed, Outcome: JobExhausted, Adds: 3, Attempts: []Attempt{{ReleaseID: "rel", Outcome: "not-held"}, {ReleaseID: "rel", Outcome: "account-full"}}}, &PickSummary{PickFailed, "sends-spent", "Film.2029.1080p", 9, false, "", ""}},
		{"failed there, seen after", ended(on("failed", "a"), seen), told("failed")},
		{"stalled there, seen after", ended(on("stalled", "a"), seen), told("stalled")},
		{"stalled there, passed over, seen after", ended(on("stalled", "a"), held, seen), told("stalled")},
		{"failed on one, stalled on the other", ended(on("failed", "a"), on("stalled", "b"), seen), told("stalled")},
		{"passed over, then gone", ended(held, Attempt{ReleaseID: "rel", Outcome: "gone"}), told("gone")},
		{"failed there, then gone", ended(on("failed", "a"), Attempt{ReleaseID: "rel", Outcome: "gone"}), told("gone")},
		{"passed over, then refused", ended(held, Attempt{ReleaseID: "rel", Outcome: "refused"}), told("refused")},
		{"of no use anywhere", ended(on("failed", "a"), on("failed", "")), told("failed")},
		{"only passed over", ended(held, seen), told("sends-spent")},
		{"failed there, then an add nobody saw end", ended(on("failed", "a"), Attempt{ReleaseID: "rel", Outcome: "sent"}), told("sends-spent")},
		{"one miss, seen after", ended(Attempt{ReleaseID: "rel", Outcome: "unconfirmed-miss"}, seen), told("sends-spent")},
		{"spent by misses, passed over", ended(miss, miss, miss, held), told("not-arrived")},
		{"another release failed", ended(Attempt{ReleaseID: "other", Outcome: "failed", Account: "a"}, seen), told("sends-spent")},
		{"no attempts", Job{Status: JobFailed, Outcome: JobExhausted}, &PickSummary{PickFailed, "sends-spent", "Film.2029.1080p", 9, false, "", ""}},
		{"hidden name", Job{Status: JobQueued, ResumeRelease: hidden}, &PickSummary{PickQueued, "", HiddenName, 0, true, "", ""}},
		{"done", Job{Status: JobDone}, nil},
		{"cancelled", Job{Status: JobCancelled}, nil},
		{"automatic", Job{Status: JobQueued, Reason: "-"}, nil},
		{"older binding", Job{Status: JobQueued, BindingRevision: 1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := tc.job
			if j.Reason == "" {
				j.Reason = ReasonPicked
			} else {
				j.Reason = ""
			}
			if j.ResumeRelease == "" {
				j.ResumeRelease = pick
			}
			if j.BindingRevision == 0 {
				j.BindingRevision = 2
			}
			got := pickSummary(&j, 2)
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	// List reads never read the candidate list: a corrupt one changes
	// nothing.
	f := newPickFixture(t)
	f.setJob(t, JobDone, JobNone)
	must(f.svc.Pick(t.Context(), f.manager, f.film.TitleKey, f.token(t, 0)))
	must(f.db.ExecContext(t.Context(), `UPDATE keep_candidates SET candidates='{',choices='{'`))
	if row := must(f.s.Page(t.Context(), 0, 1, Evidence{})).Keeps[0].Rows[0]; row.Pick == nil || row.Pick.Name != f.rows[0].Name {
		t.Fatalf("summary %+v", row.Pick)
	}
	if rows := must(f.s.AttentionPage(t.Context(), 0, 0, 10, Evidence{})); len(rows) != 0 {
		t.Fatal("a queued pick asked for attention")
	}
	f.setJob(t, JobFailed, JobExhausted)
	if rows := must(f.s.AttentionPage(t.Context(), 0, 0, 10, Evidence{})); len(rows) != 1 || rows[0].Pick == nil || rows[0].Pick.Status != PickFailed {
		t.Fatalf("failed pick in attention %+v", rows)
	}
}

// Two managers pick from one list at once: one pick wins, the other is
// refused as busy or stale, and the title has one picked job.
func TestPickConcurrent(t *testing.T) {
	f := newPickFixture(t)
	f.setJob(t, JobDone, JobNone)
	tokens := []string{f.token(t, 0), f.token(t, 1)}
	people := []Principal{{Owner: true, ID: 1}, f.manager}
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() { _, errs[i] = f.svc.Pick(t.Context(), people[i], f.film.TitleKey, tokens[i]) })
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrBusy) && !errors.Is(err, ErrChoiceStale):
			t.Fatal(err)
		}
	}
	var picked int
	check(t, f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs WHERE keep_id=? AND reason=?`, f.film.ID, ReasonPicked).Scan(&picked))
	if won != 1 || picked != 1 || f.choices(t) != "[]" {
		t.Fatalf("%d won, %d picked jobs, errors %v", won, picked, errs)
	}
}

// The review's private flag travels with the choice into the pick.
func TestPickKeepsPrivacy(t *testing.T) {
	f := newPickFixture(t)
	f.rows[0].Private = true
	f.press(t)
	f.setJob(t, JobDone, JobNone)
	must(f.svc.Pick(t.Context(), f.manager, f.film.TitleKey, f.token(t, 0)))
	var got struct {
		Private bool `json:"private"`
	}
	check(t, json.Unmarshal([]byte(f.job(t).ResumeRelease), &got))
	if !got.Private {
		t.Fatalf("pick %s", f.job(t).ResumeRelease)
	}
}

// Writes act on the locked row and the current binding: ClearPick works
// under a strict pin (only Pick is refused); Retry and Search carry a pick
// only for the current binding (Retry only), never an obsolete one; a
// write that shutdown cancels does nothing.
func TestPickWritesOnCurrentState(t *testing.T) {
	t.Run("clear under a strict pin", func(t *testing.T) {
		f := newPickFixture(t)
		f.setJob(t, JobDone, JobNone)
		must(f.svc.Pick(t.Context(), f.manager, f.film.TitleKey, f.token(t, 0)))
		f.setJob(t, JobFailed, JobExhausted)
		must(f.db.ExecContext(t.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at,fallback) VALUES(?,?,'{}',1,0)`, f.film.TitleKey, "rel-9"))
		check(t, f.svc.ClearPick(t.Context(), f.manager, f.film.TitleKey))
		if f.need(t) != "" {
			t.Fatal("warning stays")
		}
	})
	for _, action := range []Action{ActionRetry, ActionSearch} {
		t.Run("obsolete pick, "+string(action), func(t *testing.T) {
			f := newPickFixture(t)
			ctx := t.Context()
			f.setJob(t, JobDone, JobNone)
			must(f.svc.Pick(ctx, f.manager, f.film.TitleKey, f.token(t, 0)))
			j := f.setJob(t, JobParked, JobNoRelease)
			j.WaitUntil = f.clock.db
			must(f.s.UpdateJob(ctx, j))
			f.bind(t) // the binding moves elsewhere while the pick waits
			if _, err := f.svc.Act(ctx, f.manager, f.film.TitleKey, action); err != nil && !errors.Is(err, ErrNotEligible) {
				t.Fatal(err)
			}
			if last := f.job(t); last.ID != j.ID && (last.Reason == ReasonPicked || last.ResumeRelease != "") {
				t.Fatalf("%s resurrected the old pick: %+v", action, last)
			}
		})
	}
	for _, write := range []string{"pick", "clear"} {
		t.Run("cancelled by shutdown, "+write, func(t *testing.T) {
			f := newPickFixture(t)
			ctx := t.Context()
			f.setJob(t, JobDone, JobNone)
			token := f.token(t, 1)
			if write == "clear" {
				must(f.svc.Pick(ctx, f.manager, f.film.TitleKey, token))
				f.setJob(t, JobParked, JobWaiting)
			}
			before := f.job(t)
			f.svc.Work = func(parent context.Context) (context.Context, func(), bool) {
				c, cancel := context.WithCancel(parent)
				cancel() // shutdown has begun
				return c, func() {}, true
			}
			var err error
			if write == "pick" {
				_, err = f.svc.Pick(ctx, f.manager, f.film.TitleKey, token)
			} else {
				err = f.svc.ClearPick(ctx, f.manager, f.film.TitleKey)
			}
			if !errors.Is(err, context.Canceled) || f.job(t).Revision != before.Revision {
				t.Fatalf("%s: %v", write, err)
			}
		})
	}
}

// PostgreSQL: a settings change committed while a pick waits for the
// keep's lock is the keep the pick is judged by, never the row read
// before the lock.
func TestPickJudgedByLockedKeep(t *testing.T) {
	f := newPickFixture(t)
	if store.DialectOf(f.db) != store.Postgres {
		t.Skip("READ COMMITTED reads before the lock only on PostgreSQL")
	}
	ctx := t.Context()
	f.setJob(t, JobDone, JobNone)
	token := f.token(t, 0)
	tx := must(f.db.BeginTx(ctx, nil))
	defer tx.Rollback()
	must(tx.ExecContext(ctx, `UPDATE keep_titles SET profile='other' WHERE id=?`, f.film.ID))
	var pid int
	check(t, tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.Pick(ctx, f.manager, f.film.TitleKey, token)
		done <- err
	}()
	// Commit once the pick waits for the lock.
	deadline := time.Now().Add(30 * time.Second)
	for waiting := 0; waiting == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			check(t, tx.Rollback()) // frees the pick, which must not outlive the database
			t.Fatalf("the pick never waited: %v", <-done)
		}
		select {
		case err := <-done:
			t.Fatalf("the pick did not wait for the lock: %v", err)
		default:
		}
		check(t, f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting))
	}
	check(t, tx.Commit())
	if err := <-done; !errors.Is(err, ErrChoiceStale) {
		t.Fatalf("pick judged by the old keep: %v", err)
	}
}

// A hidden name is flagged beside the literal text, from one function, on
// the candidate rows and the pick summary alike; an ordinary name is not.
func TestNameHidden(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hidden bool
	}{
		{"Film.2029.1080p.WEB", false},
		{"magnet:?xt=urn:btih:abc&dn=Film", true},
		{HiddenName, true}, // a stored row, already replaced
		{"", true},         // a pick without a name
	} {
		if tc.name != "" {
			c := safeCandidate(Candidate{Name: tc.name})
			if c.NameHidden != tc.hidden || tc.hidden && c.Name != HiddenName {
				t.Errorf("candidate %q: %+v", tc.name, c)
			}
		}
		j := Job{Reason: ReasonPicked, Status: JobParked, BindingRevision: 1,
			ResumeRelease: Pick{Version: 1, Source: "a", Release: "r", Content: "abababababababababababababababababababab", Name: tc.name}.Encode()}
		if s := pickSummary(&j, 1); s == nil || s.NameHidden != tc.hidden || tc.hidden && s.Name != HiddenName {
			t.Errorf("pick %q: %+v", tc.name, s)
		}
	}
}

// The mark of a pick from a season's list stays with the pick through every
// record a pass leaves, one that does not know it included.
func TestPickKeepsSeason(t *testing.T) {
	pick := Pick{Version: 1, Source: "idx", Release: "rel", Content: hash(1), Season: true}
	plain, other := pick, pick
	plain.Season = false
	other.Release, other.Season = "rel-2", false
	for _, tc := range []struct {
		name, old, next string
		seen, want      bool
	}{
		{"nothing left", pick.Encode(), "", false, true},
		{"same", pick.Encode(), pick.Encode(), false, true},
		{"left out", pick.Encode(), plain.Encode(), false, true},
		{"left out and private", pick.Encode(), plain.Encode(), true, true},
		{"another pick", pick.Encode(), other.Encode(), false, true},
		{"never had it", plain.Encode(), plain.Encode(), true, false},
	} {
		got, ok := ParsePick(NextPick(tc.old, tc.next, tc.seen))
		if !ok || got.Season != tc.want || got.Private != tc.seen || !got.Same(pick) {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

// The NZBs of a season's job stay with it, each with how it is asked for, whoever writes its
// record: a pass that names one of them or none, and the job's end.
func TestSeasonJobKeepsItsNZBs(t *testing.T) {
	nzb := func(id string) Pick {
		return Pick{Version: 1, Protocol: UsenetProtocol, Source: "news", Release: id, GUID: "guid " + id, Link: "https://news.invalid/" + id, Audio: "ja"}
	}
	first := nzb("a")
	first.More = []Pick{nzb("b"), nzb("c")}
	plain := nzb("a")
	plain.GUID, plain.Link = "", "" // one that a pass writes without all that it had
	torrent := Pick{Version: 1, Source: "idx", Release: "a", Content: hash(1)}
	want := []Pick{nzb("a"), nzb("b"), nzb("c")}
	job := func(record string) Job { return Job{Kind: JobSeason, Status: JobRunning, ResumeRelease: record} }
	ended := job(first.Encode())
	ended.EndSeason(EndAccount, testEpoch)
	for name, j := range map[string]Job{
		"as made":            job(first.Encode()),
		"a pass says none":   job(NextPick(first.Encode(), "", false)),
		"a pass names it":    job(NextPick(first.Encode(), nzb("a").Encode(), false)),
		"a pass names less":  job(NextPick(first.Encode(), `{"v":1,"source":"news","release":"a"}`, true)),
		"a pass names other": job(NextPick(first.Encode(), nzb("c").Encode(), false)),
		"ended":              ended,
	} {
		got := j.NZBs()
		for i := range got {
			got[i].Private = false
		}
		if !reflect.DeepEqual(got, want) || !j.carries() {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := job(NextPick(first.Encode(), plain.Encode(), false)).NZBs(); len(got) != 3 || got[0].GUID == "" {
		t.Errorf("a pass without the GUID: %+v", got)
	}
	if j := job(torrent.Encode()); len(j.NZBs()) != 0 || !j.carries() {
		t.Error("a torrent counts as an NZB")
	}
	many, mixed := first, first
	many.More = slices.Repeat([]Pick{nzb("b")}, SeasonNZBs)
	mixed.More = []Pick{torrent}
	torrent.More = []Pick{nzb("b")}
	for name, p := range map[string]Pick{"too many": many, "a torrent among them": mixed, "NZBs beside a torrent": torrent} {
		if job(p.Encode()).carries() {
			t.Errorf("%s: a job is made of it", name)
		}
	}
	if j := (Job{Kind: JobAdd, ResumeRelease: first.Encode()}); len(j.NZBs()) != 0 {
		t.Error("another job tries them")
	}
}

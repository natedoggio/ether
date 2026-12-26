package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

func TestTransitionSweep(t *testing.T) {
	data := must(os.ReadFile("testdata/transitions.golden"))
	table := map[string][]string{}
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		table[fields[0]] = fields[1:]
	}
	now := time.Unix(10000, 0)
	events := []event{{action: claim}, {action: renew}, {action: cancel}, {action: recoverExpired}, {action: restart}}
	finishEvent := func(v Verdict) event {
		return event{action: finish, result: Result{Verdict: v, ResumeRelease: "choice", Attempts: []keep.Attempt{{ReleaseID: "old", Outcome: "again"}, {ReleaseID: "new", Outcome: "seen"}}}}
	}
	for _, v := range []Verdict{Matched, Retry, Downloading, Unreleased, AwaitingAdd, AccountUnreadable, Picked, Retry} {
		events = append(events, finishEvent(v))
	}
	events[len(events)-1].result.Err = core.ErrWaitingForSlot
	empty := finishEvent(AwaitingAdd)
	empty.result.ResumeRelease = ""
	events = append(events, empty, finishEvent(Unverified))
	for _, status := range []keep.JobStatus{keep.JobQueued, keep.JobParked, keep.JobRunning, keep.JobDone, keep.JobFailed, keep.JobCancelled} {
		leases, deadlines := []string{"-"}, []string{"-"}
		switch status {
		case keep.JobRunning:
			leases = []string{"ours", "other", "expired", "boundary"}
		case keep.JobQueued, keep.JobParked:
			deadlines = []string{"due", "later"}
		}
		for _, l := range leases {
			for _, rev := range []string{"ok", "stale"} {
				for _, due := range deadlines {
					key := fmt.Sprintf("%s/%s/%s/%s", status, l, rev, due)
					want := table[key]
					if len(want) != len(events) {
						t.Fatal(key, want)
					}
					delete(table, key)
					sweepRow(t, key, status, l, rev, due, events, want, now)
				}
			}
		}
	}
	if len(table) != 0 {
		t.Fatal("unused golden rows", table)
	}
}

func sweepRow(t *testing.T, key string, status keep.JobStatus, l, rev, due string, events []event, want []string, now time.Time) {
	for _, outcome := range []keep.JobOutcome{keep.JobNone, keep.JobLooking, keep.JobLookingAnother, keep.JobDownloading, keep.JobWaiting, keep.JobWaitedTooLong, keep.JobExhausted, keep.JobUnreleased} {
		j := keep.Job{ID: 1, KeepID: 2, TitleKey: core.MovieKey(1), Status: status, Outcome: outcome, ResumeRelease: "previous", Tried: 1, Attempts: []keep.Attempt{{ReleaseID: "old", Outcome: "seen"}}}
		if l != "-" {
			j.OwnerNode = "a"
			j.LeaseUntil = now.Add(time.Minute)
		}
		switch l {
		case "other":
			j.OwnerNode = "b"
		case "expired":
			j.LeaseUntil = now.Add(-time.Millisecond)
		case "boundary":
			j.LeaseUntil = now
		}
		if due == "later" {
			if status == keep.JobQueued {
				j.RetryAt = now.Add(time.Minute)
			} else {
				j.WaitUntil = now.Add(time.Minute)
			}
		}
		for i, e := range events {
			e.now, e.node, e.current = now, "a", rev == "ok"
			next, ok := transition(j, e)
			got := symbol(next, ok)
			if next.ResumeRelease == "" {
				got += "-"
			}
			if got != want[i] {
				t.Fatalf("%s outcome=%s column=%d got %s want %s: %+v", key, outcome, i, got, want[i], next)
			}
			checkTransition(t, j, e, next, ok)
		}
	}
}

func checkTransition(t *testing.T, j keep.Job, e event, next keep.Job, ok bool) {
	if !ok && !reflect.DeepEqual(j, next) {
		t.Fatal("ignored event mutated job")
	}
	if next.ID != j.ID || next.KeepID != j.KeepID || next.TitleKey != j.TitleKey || next.Adds != 0 || next.Tried < j.Tried || len(next.Attempts) < len(j.Attempts) || !slices.Equal(next.Attempts[:len(j.Attempts)], j.Attempts) {
		t.Fatal("identity or history", next)
	}
	if !ok {
		return
	}
	if j.Status == keep.JobDone || j.Status == keep.JobFailed || j.Status == keep.JobCancelled {
		t.Fatal("resurrection")
	}
	if next.Status == keep.JobRunning {
		if next.OwnerNode != "a" || !next.LeaseUntil.Equal(e.now.Add(90*time.Second)) {
			t.Fatal("lease", next)
		}
	} else if next.OwnerNode != "" || !next.LeaseUntil.IsZero() {
		t.Fatal("retained lease")
	}
	if e.action == finish && next.Status != keep.JobCancelled {
		if next.Tried != 2 || len(next.Attempts) != 3 || next.ResumeRelease != "" && next.ResumeRelease != "choice" {
			t.Fatal("lost progress", next)
		}
		if next.Status == keep.JobParked && !next.WaitUntil.After(e.now) {
			t.Fatal("busy retry")
		}
		if j.Outcome == keep.JobUnreleased || e.result.Verdict == Unreleased {
			if keep.StateOf(keep.Input{Job: next.Outcome}).Kind == keep.NeedsYou {
				t.Fatal("unreleased timed out")
			}
		}
	}
}

func symbol(j keep.Job, ok bool) string {
	if !ok {
		return "."
	}
	switch j.Status {
	case keep.JobRunning:
		return "L"
	case keep.JobCancelled:
		return "X"
	case keep.JobQueued:
		return "Q"
	case keep.JobDone:
		if j.Outcome == keep.JobNone {
			return "D"
		}
	case keep.JobParked:
		switch j.Outcome {
		case keep.JobDownloading:
			return "B"
		case keep.JobUnreleased:
			return "U"
		case keep.JobWaiting:
			return map[string]string{"": "W", keep.ReasonUnverified: "V", keep.ReasonAwaitingAdd: "A", keep.ReasonPicked: "P", keep.ReasonAccountUnreadable: "I", keep.ReasonWaitingForSlot: "S"}[j.Reason]
		}
	}
	return "?"
}

func TestDelays(t *testing.T) {
	for _, elapsed := range []time.Duration{0, time.Minute, time.Hour, 24 * time.Hour} {
		a, b := keep.Backoff(elapsed, 0), keep.Backoff(elapsed, 0.99)
		if a < 30*time.Second || b > 30*time.Minute || a >= b {
			t.Fatal(elapsed, a, b)
		}
	}
	now := time.Unix(10000, 0)
	for _, tc := range []struct {
		r    Result
		want time.Duration
	}{
		{Result{Verdict: AwaitingAdd}, 6 * time.Hour},
		{Result{Verdict: Unreleased}, 7 * 24 * time.Hour},
		{Result{Verdict: Unreleased, ReleaseDate: now.Add(7 * 24 * time.Hour)}, 24 * time.Hour},
		{Result{Err: &core.SourceCooldownError{Until: now.Add(4 * time.Hour)}}, 4 * time.Hour},
		{Result{Verdict: AccountUnreadable, Err: &core.SourceCooldownError{Until: now.Add(4 * time.Hour)}}, 4 * time.Hour},
		{Result{Err: core.ErrWaitingForSlot}, 15 * time.Second},                                                           // another request has it
		{Result{Err: &core.SourceCooldownError{Until: now.Add(time.Minute), Cause: core.ErrWaitingForSlot}}, time.Minute}, // an allowance
	} {
		got := resolve(keep.Job{}, event{now: now, result: tc.r})
		if errors.Is(tc.r.Err, core.ErrWaitingForSlot) {
			got = resolve(keep.Job{Reason: got.Reason, WaitingSince: now.Add(-time.Hour)}, event{now: now, jitter: 1, result: tc.r})
		}
		if got.WaitUntil.Sub(now) != tc.want || (got.Reason == keep.ReasonAccountUnreadable) != (tc.r.Verdict == AccountUnreadable) {
			t.Fatal(got)
		}
	}
}

func TestPickBackoff(t *testing.T) {
	now := time.Unix(1e6, 0)
	j := keep.Job{Reason: keep.ReasonPicked, WaitingSince: now.Add(-time.Hour)}
	got := resolve(j, event{now: now, result: Result{Verdict: AccountUnreadable}})
	if got.WaitingSince != j.WaitingSince || got.WaitUntil.Sub(now) < 20*time.Minute {
		t.Fatal(got)
	}
}

func TestResumeAfterRematch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result Result
		want   string
	}{
		{"unreleased", Result{Verdict: Unreleased}, ""},
		{"none", Result{Verdict: AwaitingAdd}, ""},
		{"replacement", Result{Verdict: AwaitingAdd, ResumeRelease: "new"}, "new"},
		{"unreadable", Result{Verdict: AccountUnreadable}, "old"},
		{"retry", Result{Verdict: Retry}, "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reason := range []string{keep.ReasonAwaitingAdd, keep.ReasonPicked} {
				j := keep.Job{ResumeRelease: "old", Reason: reason}
				got := resolve(j, event{result: tc.result})
				want := tc.want
				if reason == keep.ReasonPicked {
					want = "old"
				}
				if got.ResumeRelease != want {
					t.Errorf("%s resumed %q, want %q", reason, got.ResumeRelease, want)
				}
			}
		})
	}
}

func TestResumePickedProgress(t *testing.T) {
	j := keep.Job{Reason: keep.ReasonPicked, ResumeRelease: `{"v":1,"source":"a","release":"pick","content":"abababababababababababababababababababab"}`}
	for _, resume := range []string{`{"v":1,"source":"a","release":"pick","content":"abababababababababababababababababababab","next":16,"prefix":"x"}`, `{"v":1,"source":"b","release":"pick","content":"abababababababababababababababababababab"}`, `{"v":1,"source":"a","release":"other","content":"abababababababababababababababababababab"}`,
		`{"v":1,"source":"a","release":"pick","content":"cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"}`, `{"v":1,"source":"a","release":"pick","content":"abababababababababababababababababababab","target":"{\"season\":2}"}`} {
		got := resolve(j, event{result: Result{Verdict: Retry, ResumeRelease: resume}})
		want := j.ResumeRelease
		if strings.Contains(resume, "next") {
			want = resume
		}
		if got.ResumeRelease != want || got.Reason != keep.ReasonPicked {
			t.Errorf("got %s, want %s", got.ResumeRelease, want)
		}
	}
}

// A pick that is refused, spent or gone fails and keeps its reason; it
// never parks to try again. Any other wait keeps the pick; an automatic
// job is unchanged.
func TestPickedFailure(t *testing.T) {
	pick := `{"v":1,"source":"a","release":"pick","content":"abababababababababababababababababababab"}`
	for _, tc := range []struct {
		verdict Verdict
		picked  bool
		want    string
		spent   string // the picked release's last attempt note before the event
	}{
		{Retry, true, "failed exhausted picked", "not-arrived"}, // a definite miss settled by reconciliation
		{Retry, true, "failed exhausted picked", "refused"},     // a charged refusal
		{Downloading, true, "failed exhausted picked", "failed"},
		{Matched, true, "done", "refused"},
		{Retry, true, "waiting waiting picked", "account-full"},
		{Retry, false, "waiting waiting", "refused"},
		{Refused, true, "failed exhausted picked", ""},
		{Exhausted, true, "failed exhausted picked", ""},
		{NoRelease, true, "failed exhausted picked", ""},
		{AddsOff, true, "waiting adds-off picked", ""},
		{Downloading, true, "waiting downloading picked", ""},
		{NoRelease, false, "waiting no-release", ""},
		{Refused, false, "waiting waiting", ""},
	} {
		j := keep.Job{Status: keep.JobRunning, ResumeRelease: pick}
		if tc.spent != "" {
			j.Attempts = []keep.Attempt{{ReleaseID: "pick", Outcome: tc.spent}}
		}
		if tc.picked {
			j.Reason = keep.ReasonPicked
		}
		got := resolve(j, event{now: time.Unix(1000, 0), result: Result{Verdict: tc.verdict, ResumeRelease: pick}})
		if s := strings.TrimSpace(fmt.Sprint(got.Status, " ", got.Outcome, " ", got.Reason)); s != tc.want {
			t.Errorf("%v picked %v: %s, want %s", tc.verdict, tc.picked, s, tc.want)
		}
		if got.Status == keep.JobFailed && (!got.WaitUntil.IsZero() || !got.RetryAt.IsZero() || got.Park != "") {
			t.Errorf("%v: a failed pick waits: %+v", tc.verdict, got)
		}
	}
}

func TestKeepPassiveWait(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, picked := range []bool{false, true} {
		for _, v := range []Verdict{Retry, Downloading, AccountUnreadable, AwaitingAdd, Unverified} {
			j := keep.Job{Status: keep.JobRunning}
			if picked {
				j.Reason = keep.ReasonPicked
				j.ResumeRelease = "choice"
			}
			a := keep.Attempt{ReleaseID: "id", Outcome: "health-unverified"}
			b := keep.Attempt{ReleaseID: "id", Outcome: "changed"}
			e := event{now: now, result: Result{Verdict: v, Attempts: []keep.Attempt{a, a, b, b}}}
			j = resolve(j, e)
			e.result.Attempts = []keep.Attempt{b}
			j = resolve(j, e)
			if !slices.Equal(j.Attempts, []keep.Attempt{a, b}) || j.Tried != 1 {
				t.Errorf("verdict %v history %v", v, j.Attempts)
			}
			if v == Unverified {
				_, due := transition(j, event{action: claim, current: true, node: "n", now: now.AddDate(100, 0, 0)})
				if due || j.Status != keep.JobParked || picked && j.Reason != keep.ReasonPicked {
					t.Errorf("passive job became due %+v", j)
				}
			}
		}
	}
}

func TestKeepObservationLimit(t *testing.T) {
	for _, mode := range []string{"alternating", "new releases"} {
		t.Run(mode, func(t *testing.T) {
			receipt := keep.Attempt{ReleaseID: "receipt", Outcome: "added"}
			j := keep.Job{Attempts: []keep.Attempt{receipt}, Adds: 1, Tried: 1}
			for i := range 260 {
				id := "item"
				if mode == "new releases" {
					id = fmt.Sprint(i)
				}
				j = resolve(j, event{result: Result{Verdict: Retry, Attempts: []keep.Attempt{{ReleaseID: id, Outcome: fmt.Sprint(i % 2)}}}})
			}
			if len(j.Attempts) != 256 || j.Attempts[0] != receipt || j.Tried > 256 {
				t.Fatal(len(j.Attempts), j.Tried)
			}
		})
	}
}

// Refusals have a bound of their own: search notes never keep one out, and
// a refusal past the bound, which cannot spend its release, makes the title
// wait a day instead of asking again at once.
func TestRefusalLimit(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	var j keep.Job
	for i := range 300 {
		j = resolve(j, event{now: now, result: Result{Verdict: Retry, Attempts: []keep.Attempt{{ReleaseID: fmt.Sprint("note", i), Outcome: "not-held"}}}})
	}
	for i := range 300 {
		a := keep.Attempt{ReleaseID: fmt.Sprint("r", i), Outcome: "refused", Content: fmt.Sprintf("%040x", i)}
		j = resolve(j, event{now: now, result: Result{Verdict: Refused, Attempts: []keep.Attempt{a}, Found: a.ReleaseID, FoundContent: a.Content}})
		recorded := i < 256
		if spent := keep.Spent(j.Attempts, a.ReleaseID, a.Content); spent != recorded {
			t.Fatalf("refusal %d: spent %v", i, spent)
		}
		if want := now.Add(24 * time.Hour); recorded != j.WaitUntil.Equal(now) || !recorded && !j.WaitUntil.Equal(want) {
			t.Fatalf("refusal %d: waits until %v", i, j.WaitUntil)
		}
	}
	if len(j.Attempts) != 512 {
		t.Fatalf("%d attempts", len(j.Attempts))
	}
}

func TestKeepMissingRankWaits(t *testing.T) {
	// A missing ranking input is retryable for as long as the source
	// stays down. It consumes no add attempt and needs no owner action.
	for _, picked := range []bool{false, true} {
		j := keep.Job{}
		if picked {
			j.Reason = keep.ReasonPicked
			j.ResumeRelease = "choice"
		}
		for day := range 31 {
			now := time.Unix(1800000000, 0).AddDate(0, 0, day)
			j = resolve(j, event{now: now, result: Result{Verdict: Retry, Err: core.ErrSourceUnavailable}})
			state := keep.StateOf(keep.Input{Job: j.Outcome})
			if j.Adds != 0 || j.Status != keep.JobParked || state.Kind != keep.NotHeld || state.Detail != keep.Waiting {
				t.Fatal(day, j, state)
			}
		}
	}
}

// A verdict records the coverage its search had; a retry keeps the last one,
// since an incomplete search says nothing about it.
func TestCoverageFollowsVerdicts(t *testing.T) {
	for _, tc := range []struct {
		result Result
		want   string
	}{
		{Result{Verdict: Matched, Coverage: "signed-out"}, "signed-out"},
		{Result{Verdict: AwaitingAdd, Coverage: "tunnel"}, "tunnel"},
		{Result{Verdict: AwaitingAdd}, ""},
		{Result{Verdict: Unverified}, ""},
		{Result{Verdict: Downloading, Coverage: "source-limit"}, "source-limit"},
		{Result{Verdict: Unreleased}, ""},
		{Result{Verdict: Retry, Coverage: "tunnel"}, "old"},
		{Result{Verdict: AccountUnreadable}, "old"},
		{Result{Err: core.ErrSourceUnavailable}, "old"},
	} {
		got := resolve(keep.Job{Coverage: "old"}, event{result: tc.result})
		if got.Coverage != tc.want {
			t.Errorf("%v: coverage %q, want %q", tc.result.Verdict, got.Coverage, tc.want)
		}
	}
}

// No step result is written already due: every job left waiting either
// waits passively or is due strictly after the time it was written, so the
// loop never re-runs a job in a busy loop.
func TestNoResultIsDueWhenWritten(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	past := now.Add(-time.Minute)
	for _, tc := range []struct {
		name string
		r    Result
	}{
		{"retry", Result{Verdict: Retry}},
		{"downloading", Result{Verdict: Downloading}},
		{"awaiting add", Result{Verdict: AwaitingAdd}},
		{"picked", Result{Verdict: Picked}},
		{"unreleased, no date", Result{Verdict: Unreleased}},
		{"unreleased, date passed", Result{Verdict: Unreleased, ReleaseDate: past}},
		{"unreleased, date now", Result{Verdict: Unreleased, ReleaseDate: now}},
		{"account unreadable", Result{Verdict: AccountUnreadable}},
		{"unverified", Result{Verdict: Unverified}},
		{"slot wait", Result{Err: core.ErrWaitingForSlot}},
		{"cooldown already over", Result{Err: &core.SourceCooldownError{Until: past, Cause: core.ErrSourceUnavailable}}},
		{"cooldown ending now", Result{Err: &core.SourceCooldownError{Until: now, Cause: core.ErrSourceUnavailable}}},
		{"plain error", Result{Err: errors.New("timeout")}},
		{"permanent error", Result{Err: Permanent(core.ErrNotFound)}},
	} {
		for _, reason := range []string{"", keep.ReasonPicked} {
			for _, jitter := range []float64{0, 0.999} {
				j := keep.Job{ID: 1, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), Reason: reason, WaitingSince: now.Add(-48 * time.Hour)}
				next, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: tc.r, jitter: jitter})
				if !ok {
					t.Fatalf("%s: not applied", tc.name)
				}
				switch {
				case next.Status == keep.JobDone:
				case next.Status == keep.JobParked && next.WaitUntil.Equal(keep.Passive):
				case next.Status == keep.JobParked && next.WaitUntil.After(now) && !next.RetryAt.After(next.WaitUntil):
				default:
					t.Errorf("%s (reason %q): written %s, retry %v, wait %v at %v", tc.name, reason, next.Status, next.RetryAt, next.WaitUntil, now)
				}
			}
		}
	}
}

func TestExhausted(t *testing.T) {
	now := time.Unix(2000000000, 0)
	for _, adds := range []int{1, keep.FirstTries} {
		j := resolve(keep.Job{Adds: adds}, event{now: now, result: Result{Verdict: Exhausted}})
		if j.Outcome != keep.JobExhausted || adds == keep.FirstTries && j.Status != keep.JobFailed || adds < keep.FirstTries && (j.Status != keep.JobParked || !j.WaitUntil.Equal(now.Add(24*time.Hour))) {
			t.Error(adds, j)
		}
		// A history that is full says so, unless the tries are used as well.
		j = resolve(keep.Job{Adds: adds}, event{now: now, result: Result{Verdict: Exhausted, Full: true, Goes: true}})
		if full := j.Reason == keep.ReasonFull; j.Outcome != keep.JobExhausted || j.Status != keep.JobFailed || full != (adds < keep.FirstTries) {
			t.Error(adds, j)
		}
	}
}

// With no try left a job stands in no line, whatever a step says of an account.
func TestNoTryNoLine(t *testing.T) {
	now := time.Unix(2000000000, 0)
	for _, adds := range []int{keep.FirstTries - 1, keep.FirstTries} {
		for _, rests := range []bool{false, true} {
			r := Result{Verdict: Retry, Rests: rests, WaitAccountFP: "a", WaitProviderID: "p", WaitNeed: keep.NeedAdd, Err: &core.SourceCooldownError{Until: now.Add(time.Hour), Cause: core.ErrDownloadLimit}}
			if j := resolve(keep.Job{Kind: keep.JobAdd, Status: keep.JobRunning, Adds: adds}, event{now: now, result: r}); j.InLine() != (adds < keep.FirstTries) {
				t.Errorf("after %d adds, rests %t: %+v", adds, rests, j)
			}
		}
	}
}

func TestDownloadStreak(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, elapsed := range []time.Duration{0, 10 * time.Minute, time.Hour} {
		j := keep.Job{Outcome: keep.JobDownloading, WaitingSince: now.Add(-elapsed)}
		got := resolve(j, event{now: now, result: Result{Verdict: Downloading}})
		if got.WaitingSince != j.WaitingSince || got.WaitUntil.Sub(now) != keep.FollowDelay(elapsed, 0, false) {
			t.Fatal(elapsed, got)
		}
	}
}

// An NZB is tried while an account cannot be read: the title goes on waiting
// for the account since when it did.
func TestUnreadAccountStaysWaitedFor(t *testing.T) {
	now := time.Unix(2000000000, 0)
	j := keep.Job{Reason: keep.ReasonAccountUnreadable, WaitingSince: now.Add(-2 * time.Hour)}
	for _, v := range []Verdict{Refused, Retry} {
		if got := resolve(j, event{now: now, result: Result{Verdict: v, Unread: true}}); got.Reason != j.Reason || !got.WaitingSince.Equal(j.WaitingSince) {
			t.Errorf("%v: %+v", v, got)
		}
	}
}

// A title waits longer after every search in a row that finds no release, up to a day,
// and to three days if only lists want it. Nothing else is changed by it.
func TestNoReleaseWaits(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	run := func(j keep.Job, v Verdict, lists bool, at time.Time) keep.Job {
		t.Helper()
		j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "n", at.Add(time.Minute)
		next, ok := transition(j, event{action: finish, node: "n", now: at, current: true, listOnly: lists, result: Result{Verdict: v}})
		if !ok {
			t.Fatal("not taken")
		}
		return next
	}
	at, listed, person := now, keep.Job{Kind: keep.JobAdd}, keep.Job{Kind: keep.JobAdd}
	for i, want := range []int{24, 48, 72, 72} {
		listed = run(listed, NoRelease, true, at)
		if got := listed.WaitUntil.Sub(at); got != time.Duration(want)*time.Hour {
			t.Errorf("search %d waits %v, want %d hours", i+1, got, want)
		}
		at = listed.WaitUntil.Add(time.Second)
	}
	at = now
	person = keep.Job{Kind: keep.JobAdd}
	for i, want := range []int{24, 24, 24} {
		person = run(person, NoRelease, false, at)
		if got := person.WaitUntil.Sub(at); got != time.Duration(want)*time.Hour {
			t.Errorf("a person's: search %d waits %v, want %d hours", i+1, got, want)
		}
		at = person.WaitUntil.Add(time.Second)
	}
	// What was looked for before its date begins its count with it.
	early := run(person, Unreleased, false, at)
	at = early.WaitUntil
	if out := run(early, NoRelease, false, at); out.WaitUntil.Sub(at) != 24*time.Hour {
		t.Errorf("out now: %+v", out)
	}
	at = listed.WaitUntil.Add(time.Second)
	// Another end begins anew, with its own count.
	failed := run(listed, Retry, true, at)
	if fresh := run(keep.Job{Kind: keep.JobAdd}, Retry, true, at); !failed.WaitUntil.Equal(fresh.WaitUntil) || !failed.WaitingSince.Equal(at) {
		t.Errorf("a failure after it: %+v", failed)
	}
	if again := run(failed, NoRelease, true, at); again.WaitUntil.Sub(at) != 24*time.Hour {
		t.Errorf("and a search after that: %+v", again)
	}
	if off := run(listed, AddsOff, true, at); off.WaitUntil.Sub(at) != 6*time.Hour {
		t.Errorf("adds off: %+v", off)
	}
}

// Without any answer a title waits as long as without a release, longer each time, and
// begins anew with the first answer after that. It is never searched for more than once a
// day, beside the one look for a source that was missing.
func TestNobodyAnswersWaits(t *testing.T) {
	const h = time.Hour
	start := time.Unix(1_900_000_000, 0)
	for _, tc := range []struct {
		name  string
		lists bool
		waits []int // hours; the last two after an answer
	}{{"a person's", false, []int{24, 24, 24, 24, 24, 24}}, {"a list's", true, []int{24, 48, 72, 72, 24, 48}}} {
		for _, look := range []bool{false, true} {
			j, at := keep.Job{Kind: keep.JobAdd}, start
			search := func(nobody, look bool) {
				r := Result{Verdict: NoRelease, Nobody: nobody}
				if look {
					r.Source = at.Add(30 * time.Minute)
				}
				j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "n", at.Add(time.Minute)
				j, _ = transition(j, event{action: finish, node: "n", now: at, current: true, listOnly: tc.lists, result: r})
			}
			for i, want := range tc.waits {
				nobody := i < len(tc.waits)-2
				if look && nobody {
					if search(true, true); !j.LooksAgain() {
						t.Fatalf("%s: search %d has no look more: %+v", tc.name, i+1, j)
					}
					at = j.WaitUntil
				}
				search(nobody, look && nobody)
				if got := j.WaitUntil.Sub(at); got != time.Duration(want)*h || j.LooksAgain() {
					t.Errorf("%s, a look %v: search %d waits %v, want %d hours", tc.name, look, i+1, got, want)
				}
				at = j.WaitUntil.Add(time.Second)
			}
		}
	}
}

// A title that found nothing to go on with looks once more when a source can be asked that
// its search went without, if that is before its own time. The next wait is its own.
func TestLooksAgain(t *testing.T) {
	const h = time.Hour
	now := time.Unix(1_900_000_000, 0)
	run := func(j keep.Job, r Result, at time.Time) keep.Job {
		t.Helper()
		j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "n", at.Add(time.Minute)
		next, ok := transition(j, event{action: finish, node: "n", now: at, current: true, result: r})
		if !ok {
			t.Fatal("not taken")
		}
		return next
	}
	due := func(j keep.Job) time.Time { return later(j.RetryAt, j.WaitUntil) }
	add, record := keep.Job{Kind: keep.JobAdd}, `{"v":1,"source":"s","release":"r"}`
	upgrade := keep.Job{Kind: keep.JobUpgrade, CreatedAt: now}
	cooldown := &core.SourceCooldownError{Until: now.Add(5 * h), Cause: core.ErrDownloadLimit}
	for _, tc := range []struct {
		name   string
		job    keep.Job
		result Result
		source time.Duration
		again  bool
	}{
		{"no release", add, Result{Verdict: NoRelease}, h, true},
		{"no release, the source is later", add, Result{Verdict: NoRelease}, 25 * h, false},
		{"all of it spent", add, Result{Verdict: Exhausted}, 20 * h, true},
		{"adds are off", add, Result{Verdict: AddsOff}, h, true},
		{"held", add, Result{Verdict: Unverified, SelectionStop: keep.StopHeld, StopUntil: now.Add(5 * h)}, h, true},
		{"held until a change", add, Result{Verdict: Unverified}, h, false},
		{"no room", add, Result{Err: cooldown, WaitAccountFP: "a", WaitProviderID: "p", ResumeRelease: record}, h, true},
		{"no room, for less", add, Result{Err: cooldown, WaitAccountFP: "a", WaitProviderID: "p"}, 6 * h, false},
		{"not out yet", add, Result{Verdict: Unreleased}, h, true},
		{"its adds are spent", keep.Job{Kind: keep.JobAdd, Adds: keep.FirstTries}, Result{Verdict: Exhausted}, h, false},
		{"a download", add, Result{Verdict: Downloading}, time.Second, false},
		{"a pick", keep.Job{Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: record}, Result{Verdict: AddsOff}, h, false},
		{"nothing better", upgrade, Result{Verdict: NoRelease}, 20 * h, true},
		{"nothing better, too late", upgrade, Result{Verdict: NoRelease}, 25 * h, false},
	} {
		whole := run(tc.job, tc.result, now)
		tc.result.Source = now.Add(tc.source)
		j := run(tc.job, tc.result, now)
		if j.LooksAgain() != tc.again || tc.again && (!due(j).Equal(now.Add(tc.source)) || j.Status != keep.JobParked) || !tc.again && !due(j).Equal(due(whole)) {
			t.Errorf("%s: again %v at %v, else %v, %+v", tc.name, tc.again, due(j).Sub(now), due(whole).Sub(now), j)
		}
		if !tc.again {
			continue
		}
		if tc.job.Kind != keep.JobUpgrade && (j.Outcome != whole.Outcome || j.Reason != whole.Reason || j.SelectionStop != whole.SelectionStop || j.WaitAccountFP != whole.WaitAccountFP) {
			t.Errorf("%s: %+v, after a whole search %+v", tc.name, j, whole)
		}
		at := due(j)
		tc.result.Source = at.Add(time.Minute)
		if next := run(j, tc.result, at); keep.AgainAt(next.ResumeRelease).After(at) || next.Status == keep.JobParked && due(next).Equal(tc.result.Source) || tc.job.Kind == keep.JobUpgrade && next.Status != keep.JobFailed {
			t.Errorf("%s: a second look, %+v", tc.name, next)
		}
	}
}

// A question that no source answered is asked again by the job itself only once the turn of its
// list is over for the others (keep.Unheard). In that turn the job waits as ever, but for an upgrade,
// which would end; after it, each silence is followed by the next question. That ends with an
// answer, and an upgrade with its day.
func TestAsksAgainAfterASilence(t *testing.T) {
	const h = time.Hour
	now := time.Unix(1_900_000_000, 0)
	upgrade := keep.Job{Kind: keep.JobUpgrade, CreatedAt: now}
	late := keep.Job{Kind: keep.JobUpgrade, CreatedAt: now.Add(-20 * h)}
	asked := keep.Unheard{At: now, Silent: 1}
	for _, tc := range []struct {
		name  string
		job   keep.Job
		asked bool // by itself, before
		in    time.Duration
		at    time.Duration // when it is due; zero: as without a silence
		ends  bool
	}{
		{"in the turn", keep.Job{Kind: keep.JobAdd}, false, h, 0, false},
		{"by itself", keep.Job{Kind: keep.JobAdd}, true, h, h, false},
		{"answered", keep.Job{Kind: keep.JobAdd}, true, 0, 0, false},
		{"a better copy, in the turn", upgrade, false, 6 * h, 6 * h, false},
		{"a better copy, by itself", upgrade, true, 6 * h, 6 * h, false},
		{"a better copy, answered", upgrade, true, 0, 0, true},
		{"a better copy, after its day", late, true, 6 * h, 0, true},
	} {
		j := tc.job
		j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "n", now.Add(time.Minute)
		plain, _ := transition(j, event{action: finish, node: "n", now: now, current: true, result: Result{Verdict: NoRelease}})
		if tc.asked {
			j.ResumeRelease = keep.WithUnheard("", asked)
		}
		r := Result{Verdict: NoRelease}
		if tc.in > 0 {
			r.Unheard = keep.Unheard{At: now.Add(tc.in), Silent: 2}
		}
		got, ok := transition(j, event{action: finish, node: "n", now: now, current: true, result: r})
		want := later(plain.RetryAt, plain.WaitUntil)
		if tc.at > 0 {
			want = now.Add(tc.at)
		}
		if ends := got.Status == keep.JobFailed; !ok || ends != tc.ends || !ends && !later(got.RetryAt, got.WaitUntil).Equal(want) {
			t.Errorf("%s: due at %v, want %v, ended %t: %+v", tc.name, later(got.RetryAt, got.WaitUntil).Sub(now), want.Sub(now), ends, got)
		}
		if u := got.Unheard(); !tc.ends && (u.At.IsZero() != (tc.in == 0) || tc.in > 0 && u.Silent != 2) {
			t.Errorf("%s: it keeps %+v", tc.name, u)
		}
	}
}

// The look belongs to a round: it is remembered while the job goes on, which does not wait
// for it any more, with nothing else of its record changed, and forgotten with the next wait.
func TestLookedAgainEndsWithTheRound(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	cooldown := &core.SourceCooldownError{Until: now.Add(time.Hour), Cause: core.ErrDownloadLimit}
	for _, tc := range []struct {
		name   string
		result Result
		stays  bool
	}{
		{"refused, and on to the next", Result{Verdict: Refused, Found: "r"}, true},
		{"a download", Result{Verdict: Downloading}, true},
		{"it goes on where it stopped", Result{ResumeRelease: `{"v":1,"offset":2}`}, true},
		{"a failure", Result{Err: core.ErrSourceUnavailable}, true},
		{"no release", Result{Verdict: NoRelease}, false},
		{"all of it spent", Result{Verdict: Exhausted}, false},
		{"adds are off", Result{Verdict: AddsOff}, true}, // it can be woken before its time
		{"adds are off, with a choice", Result{Verdict: AwaitingAdd, ResumeRelease: `{"v":1}`}, false},
		{"held", Result{Verdict: Unverified, SelectionStop: keep.StopHeld, StopUntil: now.Add(time.Hour)}, false},
		{"no room", Result{Err: cooldown, WaitAccountFP: "a", WaitProviderID: "p"}, true},
		{"not out yet", Result{Verdict: Unreleased}, false},
	} {
		j := keep.Job{Kind: keep.JobAdd, Status: keep.JobRunning, OwnerNode: "n", LeaseUntil: now.Add(time.Minute), ResumeRelease: keep.WithAgainAt(`{"v":1,"release":"r"}`, now)}
		without := j
		without.ResumeRelease = `{"v":1,"release":"r"}`
		e := event{action: finish, node: "n", now: now, current: true, result: tc.result}
		got, _ := transition(j, e)
		plain, _ := transition(without, e)
		if keep.AgainAt(got.ResumeRelease).IsZero() == tc.stays || got.LooksAgain() || !sameRecord(keep.WithAgainAt(got.ResumeRelease, time.Time{}), plain.ResumeRelease) {
			t.Errorf("%s: %s, without the look %s", tc.name, got.ResumeRelease, plain.ResumeRelease)
		}
	}
}

// A source that asks for a new pause at every look is waited for once in a round: the next
// search is at the title's own time, whatever wakes the job before that. A person who
// presses begins a new round.
func TestOneLookInARound(t *testing.T) {
	const h = time.Hour
	start := time.Unix(1_900_000_000, 0)
	room := func(at time.Time) Result {
		return Result{Err: &core.SourceCooldownError{Until: at.Add(5 * h), Cause: core.ErrDownloadLimit}, WaitAccountFP: "a", WaitProviderID: "p"}
	}
	verdict := func(v Verdict) func(time.Time) Result { return func(time.Time) Result { return Result{Verdict: v} } }
	for _, tc := range []struct {
		name  string
		ends  func(time.Time) Result
		woken bool // by a restart or an account
	}{
		{"no release", verdict(NoRelease), false},
		{"all of it spent", verdict(Exhausted), false},
		{"not out yet", verdict(Unreleased), false},
		{"nothing to add", verdict(AwaitingAdd), false},
		{"adds are off", verdict(AddsOff), true},
		{"no room", room, true},
	} {
		for _, trouble := range []bool{false, true} { // an account that cannot be read, in between
			j, at := keep.Job{Kind: keep.JobAdd}, start
			step := func(r Result, away time.Duration) {
				if away != 0 {
					r.Source = at.Add(away) // it asks for another pause
				}
				j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "n", at.Add(time.Minute)
				j, _ = transition(j, event{action: finish, node: "n", now: at, current: true, result: r, jitter: 0.5})
			}
			looks := func(want bool, when string) {
				t.Helper()
				if j.LooksAgain() != want || j.Status != keep.JobParked {
					t.Fatalf("%s, trouble %v, %s: looks again %v, %+v", tc.name, trouble, when, !want, j)
				}
			}
			unread := func() {
				for range 3 {
					if !trouble {
						return
					}
					step(Result{Verdict: AccountUnreadable, Err: core.ErrSourceUnavailable}, time.Minute)
					looks(false, "an account that cannot be read")
					at = j.WaitUntil
				}
			}
			for round := range 3 {
				unread() // that neither has the look nor uses it
				step(tc.ends(at), 2*time.Minute)
				if tc.woken && round > 0 { // the round goes on until the title has another end
					looks(false, "still the same round")
				} else {
					looks(true, "the search")
					if d := j.WaitUntil.Sub(at); d < 2*time.Minute || d > 3*time.Minute {
						t.Fatalf("%s: the look is after %v", tc.name, d)
					}
				}
				at = j.WaitUntil
				unread()
				step(tc.ends(at), 2*time.Minute)
				looks(false, "the look")
				// A try of what the feeds bring comes to nothing.
				was, offer := j, map[string]any{"was": j.ResumeRelease, "wait": j.WaitUntil.UnixMilli(), "outcome": j.Outcome,
					"picks": []map[string]any{{"v": 1, "source": "f", "release": "r", "content": "0000000000000000000000000000000000000001"}}}
				b, _ := json.Marshal(map[string]any{"fed": offer})
				if j.ResumeRelease = string(b); !tc.woken {
					step(Result{Verdict: NoRelease}, 0)
					if j.WaitUntil.UnixMilli() != was.WaitUntil.UnixMilli() || keep.AgainAt(j.ResumeRelease) != keep.AgainAt(was.ResumeRelease) {
						t.Fatalf("%s: after a try %+v, before %+v", tc.name, j, was)
					}
				}
				j = was
				for range 3 * map[bool]int{true: 1}[tc.woken] {
					at, j.WaitUntil, j.RetryAt = at.Add(10*time.Minute), time.Time{}, time.Time{}
					step(tc.ends(at), 2*time.Minute)
					looks(false, "woken")
				}
				if at = later(j.RetryAt, j.WaitUntil); at.Sub(start) < 5*h {
					t.Fatalf("%s: its own time is after %v", tc.name, at.Sub(start))
				}
			}
			if tc.name == "no release" { // as keep.hurrySQL does it
				step(tc.ends(at), 2*time.Minute)
				at, j.WaitUntil, j.WaitingSince = at.Add(time.Minute), time.Time{}, time.Time{}
				step(tc.ends(at), 30*time.Minute)
				looks(true, "pressed before the look")
				at = j.WaitUntil
				step(tc.ends(at), 2*time.Minute)
				looks(false, "the look after that")
				at, j.WaitUntil, j.WaitingSince = at.Add(time.Minute), time.Time{}, time.Time{}
				step(tc.ends(at), 2*time.Minute)
				looks(true, "pressed after the look")
			}
		}
	}
}

// A search that holds off waits for the turn of the source, once, and what else can go
// wrong with it does not count as that.
func TestHoldsOffOnce(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	turn := &core.KeepGapError{Until: now.Add(30 * time.Second), Near: true, Err: core.ErrSourceUnavailable}
	for _, holds := range []bool{true, false} {
		j := keep.Job{Kind: keep.JobAdd, Status: keep.JobRunning, OwnerNode: "n", LeaseUntil: now.Add(time.Minute)}
		r := Result{Source: turn.Until, Holds: holds, Err: core.ErrSourceUnavailable}
		if holds {
			r.Err = turn
		}
		next, _ := transition(j, event{action: finish, node: "n", now: now, current: true, result: r, jitter: 0.5})
		if d := next.WaitUntil.Sub(now); next.LooksAgain() != holds || next.Outcome != keep.JobWaiting || holds && (d < 30*time.Second || d > 32*time.Second) {
			t.Errorf("holds off %v: %+v", holds, next)
		}
	}
}

func sameRecord(a, b string) bool {
	var x, y map[string]any
	_, _ = json.Unmarshal([]byte(a), &x), json.Unmarshal([]byte(b), &y)
	return len(x) == len(y) && (len(x) == 0 || reflect.DeepEqual(x, y))
}

// The count of the searches that found no release goes on across the look for a source
// that was missing. Any other end between them begins it anew, a wait for room too, and
// what became of NZBs changes nothing of it.
func TestCountOfNoRelease(t *testing.T) {
	const h = time.Hour
	none := Result{Verdict: NoRelease}
	many := make([]keep.Attempt, 12)
	for i := range many {
		many[i] = keep.Attempt{ReleaseID: string(rune('a' + i)), Outcome: "no-nzb"}
	}
	for _, tc := range []struct {
		name     string
		attempts []keep.Attempt
		between  func(at time.Time) Result
		want     []time.Duration // the waits of the searches without a release
	}{
		{"nothing", nil, nil, []time.Duration{24 * h, 48 * h, 72 * h, 72 * h}},
		{"after many NZBs", many, nil, []time.Duration{24 * h, 48 * h, 72 * h, 72 * h}},
		{"a wait for room", nil, func(at time.Time) Result {
			return Result{Err: &core.SourceCooldownError{Until: at.Add(18 * h), Cause: core.ErrDownloadLimit}, WaitAccountFP: "a", WaitProviderID: "p"}
		}, []time.Duration{24 * h, 24 * h, 24 * h}},
		{"nobody answers", nil, func(time.Time) Result { return Result{Verdict: NoRelease, Nobody: true} }, []time.Duration{24 * h, 24 * h, 24 * h}},
		{"an account that cannot be read", nil, func(time.Time) Result { return Result{Verdict: AccountUnreadable, Err: core.ErrSourceUnavailable} }, []time.Duration{24 * h, 24 * h, 24 * h}},
	} {
		for _, missing := range []bool{false, true} {
			j, at := keep.Job{Kind: keep.JobAdd, Attempts: tc.attempts}, time.Unix(1_900_000_000, 0)
			step := func(r Result) {
				j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "n", at.Add(time.Minute)
				j, _ = transition(j, event{action: finish, node: "n", now: at, current: true, listOnly: true, result: r})
				at = later(j.RetryAt, j.WaitUntil).Add(time.Second)
			}
			for i, want := range tc.want {
				if missing {
					r := none
					r.Source = at.Add(time.Minute)
					if step(r); !j.LooksAgain() || j.Outcome != keep.JobNoRelease {
						t.Fatalf("%s: no look more: %+v", tc.name, j)
					}
				}
				began := at
				if step(none); j.WaitUntil.Sub(began) != want {
					t.Errorf("%s, a source missing %v: search %d waits %v, want %v", tc.name, missing, i+1, j.WaitUntil.Sub(began), want)
				}
				if tc.between != nil {
					step(tc.between(at))
				}
			}
		}
	}
}

// A job that tries what the feeds brought goes on with that only for a copy, for an
// add of its own, and for the next release after a refusal. After anything else it
// waits as it did before, whatever the step says.
func TestTransitionFed(t *testing.T) {
	now := time.Unix(100000, 0)
	const was = `{"v":1,"source":"s","offset":40,"share_waits":3}`
	const record = `{"fed":{"picks":[{"v":1,"source":"f","release":"r","content":"0000000000000000000000000000000000000001"}],"was":"{\"v\":1,\"source\":\"s\",\"offset\":40,\"share_waits\":3}","wait":200000000,"since":90000000,"outcome":"no-release","found":true}}`
	refused := []keep.Attempt{{ReleaseID: "r", Outcome: "refused"}}
	settled := &keep.Settlement{}
	const on, over, ends, done = "on", "waits as before", "failed", "done"
	for name, tc := range map[string]struct {
		e    event
		adds int
		want string
		said bool
	}{
		"a copy":                    {e: event{action: finish, result: Result{Verdict: Matched}}, want: done},
		"no release":                {e: event{action: finish, result: Result{Verdict: NoRelease, ResumeRelease: "x"}}, want: over, said: true},
		"no release, of a list":     {e: event{action: finish, listOnly: true, result: Result{Verdict: NoRelease}}, want: over, said: true},
		"exhausted":                 {e: event{action: finish, result: Result{Verdict: Exhausted}}, want: over, said: true},
		"no account":                {e: event{action: finish, result: Result{Verdict: AddsOff}}, want: over},
		"not out any more":          {e: event{action: finish, result: Result{Verdict: Unreleased}}, want: over},
		"an unreadable account":     {e: event{action: finish, result: Result{Verdict: AccountUnreadable, WaitAccountFP: "a"}}, want: over},
		"a selection that stopped":  {e: event{action: finish, result: Result{Verdict: Unverified, SelectionStop: keep.StopHeld, StopUntil: now.Add(time.Hour)}}, want: over},
		"for good":                  {e: event{action: finish, result: Result{Err: Permanent(core.ErrNotFound)}}, want: over},
		"cut off":                   {e: event{action: finish, result: Result{Err: context.DeadlineExceeded}}, want: over},
		"somebody else's download":  {e: event{action: finish, result: Result{Verdict: Downloading}}, want: over},
		"refused":                   {e: event{action: finish, result: Result{Verdict: Refused, Attempts: refused, Found: "r", ResumeRelease: "x"}}, want: on},
		"a refusal without a note":  {e: event{action: finish, result: Result{Verdict: Refused, Found: "r"}}, want: over},
		"its add is on its way":     {e: event{action: finish, adding: true, result: Result{Verdict: Downloading, ResumeRelease: "x"}}, want: on},
		"its add cannot be read":    {e: event{action: finish, adding: true, result: Result{Verdict: AccountUnreadable}}, want: on},
		"an add in vain":            {e: event{action: settle, result: Result{Verdict: Retry, Settle: settled}}, want: on},
		"no room anywhere":          {e: event{action: settle, full: true, result: Result{Verdict: Retry, Settle: settled}}, want: over},
		"an add put back":           {e: event{action: settle, unsent: true, result: Result{Verdict: AddsOff, Settle: settled}}, want: over},
		"a reading saw its add end": {e: event{action: settle, result: Result{Verdict: Retry}}, want: over},
		"the tenth, too":            {e: event{action: settle, result: Result{Verdict: Retry}}, adds: keep.FirstTries, want: on},
		"nothing after the tenth":   {e: event{action: finish, result: Result{Verdict: Retry}}, adds: keep.FirstTries, want: ends},
		"nor is there an NZB":       {e: event{action: finish, result: Result{Verdict: Exhausted, Goes: true}}, adds: keep.FirstTries, want: ends},
		"a restart":                 {e: event{action: restart}, want: on},
	} {
		j := keep.Job{ID: 1, KeepID: 2, TitleKey: core.MovieKey(1), Kind: keep.JobAdd, Status: keep.JobRunning, Outcome: keep.JobNoRelease, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), ResumeRelease: record}
		j.Adds = tc.adds
		tc.e.node, tc.e.now, tc.e.current = "a", now, true
		next, ok := transition(j, tc.e)
		_, fed := next.Fed()
		got := over
		switch {
		case !ok:
			got = "refused"
		case next.Status == keep.JobDone:
			got = done
		case next.Status == keep.JobFailed:
			got = ends
		case fed && next.ResumeRelease == record:
			got = on
		case next.Status != keep.JobParked || next.Outcome != keep.JobNoRelease || next.Reason != "" || !next.WaitUntil.Equal(time.UnixMilli(200000000)) || !next.RetryAt.IsZero() ||
			!next.WaitingSince.Equal(time.UnixMilli(90000000)) || !next.Found || next.Park != "" || next.SelectionStop != "" || next.WaitAccountFP != "" || next.ResumeRelease != was:
			got = "waits otherwise"
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s: %+v", name, got, tc.want, next)
		}
		// Only a step that went through the offer says something of what is left of it.
		if said := slices.ContainsFunc(next.Attempts, func(a keep.Attempt) bool { return a.Outcome == keep.AttemptUnfit && a.ReleaseID == "r" }); said != tc.said {
			t.Errorf("%s: that it takes none is noted: %t", name, said)
		}
	}
}

// A title without a release starts its next search anew, but stays named for the torrents
// that an account has for it.
func TestNoReleaseKeepsWhatWaits(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	for _, verdict := range []Verdict{NoRelease, Unreleased} {
		for _, record := range []string{"", "waits"} {
			j := keep.Job{Kind: keep.JobAdd, Status: keep.JobRunning, OwnerNode: "n", LeaseUntil: now.Add(time.Minute), ResumeRelease: "before"}
			next, ok := transition(j, event{action: finish, node: "n", now: now, current: true, result: Result{Verdict: verdict, ResumeRelease: record}})
			if !ok || next.ResumeRelease != record {
				t.Errorf("%v: %q, want %q", verdict, next.ResumeRelease, record)
			}
		}
	}
}

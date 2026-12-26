package match

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// Once a job's history can take no more notes, a release that is refused or
// passed over is gone past in the same step: the next one has its turn. A
// restart in between changes nothing, and when none is left the job says so.
func TestGoesPastUnnotedReleases(t *testing.T) {
	refusal := fmt.Errorf("one: %w", core.ErrNotCached)
	for _, tc := range []struct {
		name string
		full string // the outcome the history is full of
		bad  int    // the first releases, refused before a send
		want runner.Verdict
		sent string
	}{
		{"refusals full, one refused", "refused", 1, runner.Retry, "r001"},
		{"refusals full, many refused", "refused", 5, runner.Retry, "r005"},
		{"refusals full, all refused", "refused", 6, runner.Exhausted, ""},
		{"room for a refusal", "not-held", 1, runner.Refused, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(6), nil }
			for i := range 256 {
				j.Attempts = append(j.Attempts, keep.Attempt{ReleaseID: fmt.Sprint("old", i), Outcome: tc.full, Content: fmt.Sprintf("%040x", 1000+i)})
			}
			j = must(s.Store.UpdateJob(ctx, j))
			for range 2 { // the second run is after a restart
				var asked []string
				sent := ""
				s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					asked = append(asked, q.Release.ID)
					if len(asked) <= tc.bad {
						return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, refusal
					}
					sent = q.Release.ID
					return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrWaitingForSlot
				}
				r := s.NewPass().Run(ctx, j)
				if r.Verdict != tc.want || sent != tc.sent || len(slices.Compact(slices.Clone(asked))) != len(asked) {
					t.Fatalf("asked %v, sent %q: %+v", asked, sent, r)
				}
			}
		})
	}
}

// siblings are n episodes of one season, each kept, and releases that all
// of them can take a file from.
func siblings(t *testing.T, s *Sources, first keep.Job, n int) []keep.Job {
	ctx := t.Context()
	titles := map[core.RatingKey]*core.Title{episode.Key: &episode}
	jobs := []keep.Job{first}
	for i := 1; i < n; i++ {
		e := episode
		e.Key, e.Episode = core.EpisodeKey(2, 1, 2+i), 2+i
		titles[e.Key] = &e
		k := must(s.Store.Add(ctx, keep.Keep{TitleKey: e.Key, Profile: "HD"}, keep.Reason{Reason: "owner"}))
		jobs = append(jobs, must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})))
	}
	s.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) { return titles[key], nil }
	s.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
		rows := rankedRows(2)
		for i := range rows {
			rows[i].Target = &core.ReleaseTarget{Season: 1, Episode: title.Episode, PackID: "parent"}
		}
		return rows, nil
	}
	return jobs
}

// A release whose add for another title stopped at its file selection is
// not asked for on that account: another account may take it, else the next
// release goes. That is no refusal and no try: nothing is noted. While the
// other add is only unanswered the title waits, and follows its item once it
// shows, so a season whose pack add got no answer sends one add in all.
func TestReleaseOpenForAnotherTitle(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stopped  bool
		accounts int
		releases int
		picked   bool
		want     string // the release and account the other titles ask for
	}{
		{"stopped at its selection", true, 1, 2, false, "r001 one"},
		{"stopped, a second account", true, 2, 2, false, "r000 two"},
		{"stopped, no other release", true, 1, 1, false, ""},
		{"stopped, picked", true, 1, 2, true, ""},
		{"unanswered", false, 1, 2, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, first := execution(t)
			jobs := siblings(t, &s, first, 10)
			search := s.Search
			s.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
				rows, err := search(ctx, title, as)
				return rows[:tc.releases], err
			}
			one := s.Inventories(ctx)[0]
			two := one
			two.ProviderID, two.Fingerprint = "two", "second"
			accounts := []debrid.KeepInventory{one, two}[:tc.accounts]
			s.Inventories = func(context.Context) []debrid.KeepInventory { return slices.Clone(accounts) }
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				if !tc.stopped {
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepUncertain}, errors.New("connection lost")
				}
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "77", Origin: "created", Proof: "strong", ClaimID: "claim", SelectionStop: "permission denied"}, debrid.ErrAuth
			}
			settle(t, s, first, s.NewPass().Run(ctx, first))

			var asked []string
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if err := authorize(ctx, id, q); err != nil {
					return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
				}
				asked = append(asked, q.Release.ID+" "+id)
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepUncertain}, errors.New("connection lost")
			}
			added := 0
			add := s.Add
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				added++
				return add(ctx, id, q)
			}
			pass := s.NewPass()
			for i, j := range jobs[1:] {
				if tc.picked {
					row := rankedRows(1)[0]
					row.Target = &core.ReleaseTarget{Season: 1, Episode: 3 + i, PackID: "parent"}
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(row).encode()
				}
				j = leaseJob(t, s, j)
				r := pass.Run(ctx, j)
				if tc.want == "" || i > 0 && tc.want != "" && !tc.stopped {
					if r.Verdict != runner.Retry || !errors.Is(r.Err, keep.ErrDispatchOpen) {
						t.Fatalf("title %d: %+v", i, r)
					}
					if until := core.SourceRetryAt(r.Err); tc.stopped && !tc.picked && !until.Equal(executionTime.Add(keep.HeldFor)) {
						t.Fatalf("title %d tries again at %v", i, until)
					}
				}
				j = finish(t, s, j, r)
				for _, a := range j.Attempts {
					if a.ReleaseID == "r000" && a.Outcome != "not-held" && a.Outcome != "sent" {
						t.Fatalf("title %d noted %+v", i, a)
					}
				}
				if j.Status == keep.JobFailed || tc.want == "" && j.Adds != 0 {
					t.Fatalf("title %d: %+v", i, j)
				}
				jobs[i+1] = j
				if tc.want != "" {
					break // its own add is the next open one
				}
			}
			var got string
			if len(asked) > 0 {
				got = asked[0]
			}
			if got != tc.want || len(asked) > 1 {
				t.Fatalf("asked for %v, want %q", asked, tc.want)
			}
			if tc.stopped && added != len(asked) {
				t.Fatalf("%d requests reached the account layer for %v", added, asked)
			}
			if tc.stopped {
				return
			}
			// The pack shows up on the account: every title follows it.
			hash := rankedHash(0)
			accounts[0].Items = map[string][]debrid.KeepItem{hash: {{ID: "77", State: debrid.ObservedTransfer}}}
			for i, j := range jobs[1:] {
				j = leaseJob(t, s, j)
				if r := s.NewPass().Run(ctx, j); r.Verdict != runner.Downloading || r.Err != nil {
					t.Fatalf("title %d does not follow: %+v", i, r)
				}
			}
			if len(asked) != 0 {
				t.Fatalf("more adds: %v", asked)
			}
		})
	}
}

// The same for a release an account already has under another item, in a job
// whose history is full: the note takes the place of the oldest one that only
// says what a search saw, and the next release goes.
func TestGoesPastHeldReleaseWithFullHistory(t *testing.T) {
	account := &ownAccount{answer: "held", stranger: "waiting_files_selection"}
	o := newOwnRun(t, account, 2)
	for i := range 256 {
		o.j.Attempts = append(o.j.Attempts, keep.Attempt{ReleaseID: fmt.Sprint("old", i), Outcome: "not-held", Content: fmt.Sprintf("%040x", 1000+i)})
	}
	o.drive(t, time.Hour)
	if len(account.sends) != 2 || account.sends[0] == account.sends[1] || o.j.Status != keep.JobDone {
		t.Fatalf("sent %v, job %s %s, waits until %v", account.sends, o.j.Status, o.j.Outcome, o.j.WaitUntil.Sub(executionTime))
	}
}

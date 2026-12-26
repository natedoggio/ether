package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Whatever an account answers before an add is sent, it is one account's word. One
// account has said no to the release, the second one gives any error that there is, and
// the third one is free: that one gets the add in the same step, in every order. Only
// what is this server's own ends the step (debrid.KeepPreSendAbort, KeepPreSendSpent),
// and then the job looks again later or is over.
func TestAnyAnswerBeforeASend(t *testing.T) {
	base, first := execution(t)
	base.Usenet = nil
	base.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
	answers := append(debrid.KeepPreSendErrors(), errors.New("nobody has named this"))
	for i, err := range answers {
		for _, timed := range []bool{false, true} {
			for _, pick := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d %v, time %t, pick %t", i, err, timed, pick), func(t *testing.T) {
					for _, order := range orders {
						s, j := base, first
						if j.Reason, j.ResumeRelease = "", ""; pick {
							j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
						}
						ids := []string{"no", "answers", "free"}
						h := newHousehold(t, &s, ids...)
						h.order = []string{ids[order[0]], ids[order[1]], ids[order[2]]}
						h.answer["no"] = says(true, core.ErrNotCached)
						h.stands("answers", lapsedOne)
						h.stands("free", lapsedOne)
						if j, _ = turn(t, s, h.anew(j)); !slices.Equal(h.sent, []string{"no"}) {
							t.Fatalf("sent %v: %+v", h.sent, j)
						}
						h.left = nil
						said := err
						if timed {
							said = until(h.now.Add(time.Minute), err)
						}
						h.answer["answers"] = says(false, said)
						h.now = h.now.Add(time.Second)
						j, _ = turn(t, s, j)
						class := debrid.KeepPreSendOf(err)
						ends := class == debrid.KeepPreSendAbort || class == debrid.KeepPreSendSpent
						if ends && slices.Index(h.order, "answers") < slices.Index(h.order, "free") {
							if len(h.sent) != 1 || j.Status == keep.JobParked && !j.WaitUntil.After(h.now) {
								t.Errorf("%v: sent %v: %+v", h.order, h.sent, j)
							}
							continue
						}
						if !slices.Equal(h.sent, []string{"no", "free"}) {
							t.Errorf("%v: sent %v: %+v", h.order, h.sent, j)
							continue
						}
						h.took(j, "free")
					}
				})
			}
		}
	}
}

// An account whose own allowance is used up says so for a minute at a time, for hours.
// It is looked at again after a minute first, and after ten in the end.
// While nobody has said no a title waits for it as ever, and its NZBs go on. After a no
// the title waits for it six hours at most, and a season goes on with its next release.
func TestPacedAccount(t *testing.T) {
	paced := func(h *household) func() (bool, error) {
		return func() (bool, error) {
			return false, until(h.now.Add(time.Minute), fmt.Errorf("fifteen are active: %w", core.ErrWaitingForSlot))
		}
	}
	for _, order := range [][]string{{"one", "two"}, {"two", "one"}} {
		s, j := execution(t)
		s.Usenet = nil
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(2), nil }
		h := newHousehold(t, &s, order...)
		h.answer["one"], h.answer["two"] = says(true, core.ErrNotCached), paced(h)
		h.stands("two", lapsedOne)
		start := h.now
		j, _ = turn(t, s, j)
		h.left = nil
		looks := 0
		for ; looks < 1000 && j.Status == keep.JobParked && j.Outcome != keep.JobExhausted; looks++ {
			if at := goesAt(t, s, j); at.After(h.now) {
				h.now = at.Add(time.Second)
			}
			j, _ = turn(t, s, j)
		}
		if at := h.now.Sub(start); at < keep.HeldFor || at > keep.HeldFor+2*time.Minute || !slices.Equal(h.sent, []string{"one", "one"}) || looks < 36 || looks > 80 {
			t.Errorf("%v: after %s and %d looks sent %v: %+v", order, at, looks, h.sent, j)
		}
	}
	t.Run("an NZB", func(t *testing.T) {
		s, j := execution(t)
		usenet(t, &s, map[string]upload{"a": {verdict: core.CopyMissing}})
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return append(rankedRows(1), nzbRow("a", 720)), nil
		}
		h := newHousehold(t, &s, "two")
		h.answer["two"] = paced(h)
		j = follow(t, s, j)
		if keep.NZBsTried(j.Attempts) != 1 || len(h.sent) != 0 || !goesAt(t, s, j).Equal(h.now.Add(2*time.Minute)) || j.WaitAccountFP != "two user" {
			t.Errorf("sent %v: %+v", h.sent, j)
		}
	})
}

// A job from before that has used its ten adds, and waits for another account that may still
// have one of the releases: it ends at its next look, whatever that account can do, and asks
// nobody for anything.
func TestTenAddsInVain(t *testing.T) {
	base, first := execution(t)
	base.Usenet = nil
	first.Reason, first.ResumeRelease = "", ""
	searches := 0
	base.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		searches++
		return rankedRows(1), nil
	}
	for _, outcome := range []string{"stalled", "unconfirmed-miss", "unselected"} {
		for _, other := range kinds(t) {
			t.Run(outcome+", "+other.name, func(t *testing.T) {
				s, j := base, first
				h := newHousehold(t, &s, "one", "two")
				j = h.anew(j)
				var tried []keep.Attempt
				for i := range keep.FirstTries {
					tried = append(tried, keep.Attempt{ReleaseID: fmt.Sprintf("r%03d", i), Outcome: outcome, Content: rankedHash(i), Account: "one user", Counted: true, Until: h.now.Add(keep.HeldFor).UnixMilli()})
				}
				must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',outcome='waiting',wait_account_fp='two user',wait_need='add',adds=?,attempts=? WHERE id=?`, keep.FirstTries, string(must(json.Marshal(tried))), j.ID))
				other.set(h, "two", h.now.Add(other.until))
				searches = 0
				if j, _ = turn(t, s, must(s.Store.Job(t.Context(), j.ID))); j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || len(h.asked) != 0 || searches != 0 {
					t.Errorf("%d searches, asked %v: %+v", searches, h.asked, j)
				}
			})
		}
	}
}

// The time a job waits is the time of what ends first, also if that is not the account
// that is paused.
func TestWaitsForWhatEndsFirst(t *testing.T) {
	const days = 60 * time.Hour
	for _, pick := range []bool{true, false} {
		for _, third := range []string{"kept out", "stopped", "unfinished", "paused"} {
			if pick && (third == "unfinished" || third == "kept out") {
				continue // what other jobs were told a pick passes
			}
			t.Run(fmt.Sprintf("%s, pick %t", third, pick), func(t *testing.T) {
				s, j := execution(t)
				s.Usenet = nil
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
				if pick {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
				}
				h := newHousehold(t, &s, "one", "two", "three")
				h.answer["one"] = says(true, core.ErrNotCached)
				h.stands("two", lapsedOne)
				h.stands("three", lapsedOne)
				j, _ = turn(t, s, h.anew(j))
				h.left = nil
				h.answer["two"] = says(false, until(h.now.Add(days), core.ErrDownloadPaused))
				want := h.now.Add(keep.HeldFor)
				for _, k := range kinds(t) {
					if k.name == third {
						if k.set(h, "three", h.now.Add(k.until)); k.until > 0 {
							want = h.now.Add(k.until)
						}
					}
				}
				if j, _ = turn(t, s, j); !goesAt(t, s, j).Equal(want) {
					t.Errorf("it waits %s, want %s: %+v", goesAt(t, s, j).Sub(h.now), want.Sub(h.now), j)
				}
			})
		}
	}
}

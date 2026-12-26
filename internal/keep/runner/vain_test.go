package runner

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// saying is a step that has something to do in each turn, or that rests once it may make no
// search.
type saying struct {
	run  func(keep.Job) Result
	free bool // what it does takes no search
}

func (s saying) Run(_ context.Context, j keep.Job) Result            { return s.run(j) }
func (s saying) Join(_ context.Context, j keep.Job, _ *Round) Result { return s.run(j) }
func (s saying) Rest(_ context.Context, j keep.Job, until time.Time) Result {
	if s.free {
		return s.run(j)
	}
	return LooksAt(j, until)
}

// A title is searched for in vain twice in any hour at most, whatever its steps end with. What
// it has without a search is not held up, nor counted.
func TestVain(t *testing.T) {
	start := time.UnixMilli(1_900_000_000_000)
	with := func(change func(*Result)) func() Result {
		return func() Result {
			r := Result{WaitAccountFP: "a", WaitProviderID: "one", WaitNeed: keep.NeedAdd, Round: &Round{}}
			change(&r)
			return r
		}
	}
	waits := with(func(*Result) {})
	title := core.MovieKey(7)
	j := keep.Job{ID: 7, TitleKey: title, Outcome: keep.JobWaiting, WaitAccountFP: "a", WaitProviderID: "one"}
	receipt := func(outcome keep.ReceiptOutcome) func(*Result) {
		return func(r *Result) { r.Settle = &keep.Settlement{Receipt: keep.Receipt{Outcome: outcome}} }
	}
	turn := func(v *Vain, s Step, j keep.Job, at time.Time) Result {
		r := v.Run(t.Context(), s, j, j.PressedAt(j.OfList()), at)
		v.Over(r.Round)
		return r
	}
	for _, tc := range []struct {
		name     string
		job      keep.Job
		says     func() Result
		free     bool
		searches int // of a turn a minute, for three hours
	}{
		{"in vain", j, waits, false, 6},
		{"nothing left once it may be sent", j, with(receipt(keep.ReceiptUnsent)), false, 6},
		{"sent", j, with(receipt(keep.ReceiptRejected)), false, 180},
		{"it has its copy", j, with(func(r *Result) { r.Verdict = Matched }), false, 180},
		{"it goes on at once with what is left", j, with(func(r *Result) { r.Verdict = Refused }), false, 180},
		{"it has tried an NZB", j, with(func(r *Result) { r.Tried = true }), false, 180},
		{"it goes by an answer that is there", j, with(func(r *Result) { r.Round = nil }), true, 180},
		{"that is there, then none", j, with(func(r *Result) { r.Round = nil }), false, 180},
		{"no search, for the accounts take nothing", j, with(func(r *Result) { r.Rests, r.Round = true, nil }), false, 180},
		{"of a list of titles", keep.Job{ID: 7, TitleKey: title, Kind: keep.JobRetry, Batch: "list-b", CreatedAt: start.Add(24 * time.Hour), Outcome: keep.JobWaiting, WaitAccountFP: "a", WaitProviderID: "one"}, waits, false, 6},
		{"it waits for no account", j, with(func(r *Result) { r.WaitAccountFP = "" }), false, 180},
		{"it has just begun", keep.Job{ID: 7, TitleKey: title, Kind: keep.JobAdd}, waits, false, 6},
		{"a pick that waits for its source", keep.Job{ID: 7, TitleKey: title, Kind: keep.JobRetry, Reason: keep.ReasonPicked}, waits, false, 6},
		{"a pick that waits for an account", keep.Job{ID: 7, TitleKey: title, Kind: keep.JobRetry, Reason: keep.ReasonPicked, Outcome: keep.JobWaiting, WaitAccountFP: "a", WaitProviderID: "one"}, waits, false, 6},
	} {
		v, searches := &Vain{}, 0
		step := saying{func(keep.Job) Result { searches++; return tc.says() }, tc.free}
		for minute := range 180 {
			at := start.Add(time.Duration(minute) * time.Minute)
			before := searches
			if r := turn(v, step, tc.job, at); searches == before && (!r.Rests || r.WaitAccountFP != tc.job.WaitAccountFP || r.WaitProviderID != tc.job.WaitProviderID || r.WaitNeed != "") {
				t.Errorf("%s: %+v", tc.name, r)
			}
		}
		if searches != tc.searches {
			t.Errorf("%s: %d searches, want %d", tc.name, searches, tc.searches)
		}
	}

	// What was counted before a send counts on once the add is refused. So a title whose
	// searches end with a send and in vain by turns has two in vain in an hour, and no more
	// sends than there are searches between them.
	v, n, sends := &Vain{}, 0, 0
	step := saying{run: func(keep.Job) Result {
		if n++; n%2 == 0 {
			sends++
			return with(receipt(keep.ReceiptRejected))()
		}
		return waits()
	}}
	for minute := range 60 {
		turn(v, step, j, start.Add(time.Duration(minute)*time.Minute))
	}
	if n != 3 || sends != 1 {
		t.Errorf("%d searches with %d sends in an hour", n, sends)
	}

	// Two versions of a title have two rounds an hour between them, and each version its turn in
	// both, whoever begins them and whichever has something to wait for. A version that sent
	// something keeps the round from counting, before or after the other's turn.
	uhd := j
	uhd.ID = 8
	gone := func() Result { return Result{Verdict: NoRelease, Round: &Round{}} }
	fails := with(receipt(keep.ReceiptRejected))
	for _, tc := range []struct {
		name     string
		of       map[int64]func() Result
		searches map[int64]int // the turns with an answer in three hours, of both
		rounds   int
	}{
		{"both wait", map[int64]func() Result{7: waits, 8: waits}, map[int64]int{7: 6, 8: 6}, 6},
		{"the first waits", map[int64]func() Result{7: waits, 8: gone}, map[int64]int{7: 6, 8: 6}, 6},
		{"the second waits", map[int64]func() Result{7: gone, 8: waits}, map[int64]int{7: 6, 8: 6}, 6},
		{"the first sends", map[int64]func() Result{7: fails, 8: waits}, map[int64]int{7: 180, 8: 180}, 180},
		{"the second sends", map[int64]func() Result{7: waits, 8: fails}, map[int64]int{7: 180, 8: 180}, 180},
	} {
		v, turns, rounds := &Vain{}, map[int64]int{}, 0
		step := saying{run: func(j keep.Job) Result { turns[j.ID]++; return tc.of[j.ID]() }}
		for minute := range 180 {
			at := start.Add(time.Duration(minute) * time.Minute)
			order := []keep.Job{j, uhd}
			if minute%3 == 0 { // the other is the first then
				order = []keep.Job{uhd, j}
			}
			if r := v.Run(t.Context(), step, order[0], time.Time{}, at); r.Round != nil {
				rounds++
				r.Round.Join(t.Context(), step, order[1])
				v.Over(r.Round)
			}
		}
		if !maps.Equal(turns, tc.searches) || rounds != tc.rounds {
			t.Errorf("%s: %d rounds with the turns %v", tc.name, rounds, turns)
		}
	}

	// What somebody presses begins it anew, and nothing else that is made.
	at := func(first, second time.Time) *Vain {
		return &Vain{last: map[core.RatingKey]vainRounds{title: {at: [2]time.Time{first, second}}}, swept: start}
	}
	for _, tc := range []struct {
		name  string
		batch string
		after time.Duration // it was made so long after the second search
		runs  bool
	}{{"pressed since", "b", time.Second, true}, {"pressed at that moment", "b", 0, true}, {"pressed before", "b", -time.Second, false}, {"made by itself since", "", time.Second, false}, {"of a list since", "list-b", time.Second, false}} {
		v, searches := at(start, start.Add(time.Minute)), 0
		pressed := j
		pressed.Batch, pressed.CreatedAt = tc.batch, start.Add(time.Minute+tc.after)
		if turn(v, saying{run: func(keep.Job) Result { searches++; return waits() }}, pressed, start.Add(2*time.Minute)); searches == 1 != tc.runs {
			t.Errorf("%s: %d searches", tc.name, searches)
		}
	}
	v = at(start, start.Add(time.Minute))
	if v.forget(start.Add(vainFor)); len(v.last) != 1 {
		t.Error("the later one still counts")
	}
	if v.forget(start.Add(vainFor + time.Minute - time.Second)); len(v.last) != 1 {
		t.Error("it looks once a minute")
	}
	if v.forget(start.Add(vainFor + time.Minute)); len(v.last) != 0 {
		t.Errorf("%v", v.last)
	}
}

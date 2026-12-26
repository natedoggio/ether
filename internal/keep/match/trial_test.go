package match

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// trialAccount refuses the first selections as told. Items from cold on are
// not cached: their files start a download.
type trialAccount struct {
	ownAccount
	held    bool   // a second add of a torrent whose item waits is refused
	refuse  string // throttled, unavailable, lost, blocked, denied
	refuses int    // how many selections
	asked   []string
	cold    string // the one item that is not cached
	down    bool   // every request fails
}

func (a *trialAccount) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(code int, body string, h http.Header) (*http.Response, error) {
		return &http.Response{Request: r, StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if a.down {
		return reply(503, `{"error":"service_unavailable","error_code":25}`, http.Header{})
	}
	a.cut = false
	if a.held && r.URL.Path == "/torrents/addMagnet" && len(a.sends) > 0 && a.statuses[0] == "waiting_files_selection" {
		_ = r.ParseForm()
		if _, hash, _ := strings.Cut(r.Form.Get("magnet"), "btih:"); hash[:40] == a.hashes[0] {
			a.sends = append(a.sends, hash[:40])
			return reply(409, `{"error":"torrent_already_active","error_code":33}`, http.Header{})
		}
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/torrents/selectFiles/"); ok {
		a.asked = append(a.asked, id)
		a.after = ""
		if id == a.cold {
			a.after = "downloading"
		}
		if len(a.asked) <= a.refuses {
			switch a.refuse {
			case "throttled":
				return reply(429, `{"error":"too_many_requests","error_code":34}`, http.Header{"Retry-After": {"300"}})
			case "unavailable":
				return reply(503, `{"error":"service_unavailable","error_code":25}`, http.Header{})
			case "blocked":
				return reply(451, `{"error":"infringing_file","error_code":35}`, http.Header{})
			case "denied":
				return reply(403, `{"error":"permission_denied","error_code":9}`, http.Header{})
			case "lost", "restart":
				a.cut = true
			}
		}
	}
	return a.ownAccount.RoundTrip(r)
}

// On a server that starts no download, an add is a trial: its item is
// selected, and removed again when it is not cached. A trial whose selection
// did not get through is over, for its item could not be removed any more.
// The same release is then tried again with an add of its own, whatever
// interrupted the first, and the item left behind is never touched. A server
// that starts downloads sends the selection again instead.
func TestCachedOnlyTrial(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		refuse  string
		refuses int
		spends  bool // the refusal is the release's own
	}{
		{refuse: "throttled", refuses: 1},
		{refuse: "unavailable", refuses: 1},
		{refuse: "lost", refuses: 1},
		{refuse: "restart", refuses: 1},
		{refuse: "not sent"},
		{refuse: "unavailable", refuses: keep.UnconfirmedMisses, spends: true},
		{refuse: "blocked", refuses: 1, spends: true},
		{refuse: "no files", spends: true},
		{refuse: "denied", refuses: 1},
	} {
		for _, picked := range []bool{false, true} {
			for _, then := range []string{"cached", "not cached", "downloads on"} {
				if then != "cached" && (tc.spends || tc.refuse == "denied") {
					continue
				}
				t.Run(fmt.Sprintf("%s %d times, picked %v, %s", tc.refuse, tc.refuses, picked, then), func(t *testing.T) {
					t.Parallel()
					ctx := t.Context()
					account := &trialAccount{ownAccount: ownAccount{answer: "normal"}, refuse: tc.refuse, refuses: tc.refuses}
					if then == "not cached" {
						account.cold = "78"
					}
					o := newOwnRunOn(t, &account.ownAccount, account, 2)
					o.removal = true
					o.restart(t)
					downloads := false
					o.s.Download = func() bool { return downloads }
					if tc.refuse == "no files" {
						account.files[rankedHash(0)] = nil
					}
					if picked {
						o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					}
					if tc.refuse == "not sent" {
						add := o.s.Add
						o.s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
							if len(account.sends) == 0 {
								q.AuthorizeSelect = func(context.Context, debrid.KeepSelection) error { return errors.New("not now") }
							}
							return add(ctx, id, q)
						}
					}
					start := o.now()
					o.step(t, tc.refuse == "restart")
					downloads = then == "downloads on"
					if tc.refuse == "denied" {
						o.drive(t, 5*day)
						if len(account.sends) != 1 || o.j.SelectionStop != keep.StopPermission {
							t.Fatalf("sent %v, job %+v", account.sends, o.j)
						}
						o.setNow(start.Add(5 * day))
						must(keep.Service{Store: o.s.Store}.Act(ctx, keep.Principal{ID: 1, Role: admins.Role{Permissions: []string{"sources.manage"}}}, o.j.TitleKey, keep.ActionRetry))
						o.j = must(o.s.Store.Job(ctx, o.j.ID))
					}
					for len(account.sends) == 1 && o.j.Status != keep.JobDone && o.j.Status != keep.JobFailed && o.now().Before(start.Add(6*day)) {
						o.advance(t)
					}
					if tc.refuse == "throttled" && o.now().Before(start.Add(5*time.Minute)) {
						t.Errorf("went on at %v, before the account allowed it", o.now().Sub(start))
					}
					if tc.refuse != "denied" && o.now().After(start.Add(time.Hour)) {
						t.Errorf("went on only at %v", o.now().Sub(start))
					}
					o.drive(t, 4*time.Hour)

					first := 1 // sends of the first release
					var removed []string
					bound := "78"
					switch {
					case tc.spends:
						first = max(tc.refuses, 1)
						bound = fmt.Sprint(77 + first)
					case then == "downloads on":
						bound = "77"
					case then == "not cached":
						first, removed, bound = 2, []string{"78"}, "79"
					default:
						first = 2
					}
					sends := slices.Repeat([]string{rankedHash(0)}, first)
					failed := picked && (tc.spends || then == "not cached")
					if !failed && (tc.spends || then == "not cached") {
						sends = append(sends, rankedHash(1))
					}
					if !slices.Equal(account.sends, sends) || !slices.Equal(account.removed, removed) || o.j.Adds != len(sends) || len(o.open(t)) != 0 {
						t.Fatalf("sent %v, want %v; removed %v; job %+v", account.sends, sends, account.removed, o.j)
					}
					if failed {
						if o.j.Status != keep.JobFailed || tc.spends && o.j.SelectionStop == "" {
							t.Fatalf("the pick did not fail with its reason: %+v", o.j)
						}
						return
					}
					b := must(o.s.Store.Bindings(ctx, o.j.KeepID))
					if o.j.Status != keep.JobDone || len(b) != 1 || b[0].HoldID == 0 {
						t.Fatalf("nothing bound: %+v", o.j)
					}
					if r := must(o.s.Store.AllRoutes(ctx, b[0].HoldID))[0]; r.ItemID != bound || r.Origin != keep.OriginAdded {
						t.Fatalf("bound %s as %s, want %s", r.ItemID, r.Origin, bound)
					}
				})
			}
		}
	}
}

// The account may refuse the second trial because the first one's item still
// waits there. That is one more send at most: the next release goes, and a
// pick waits and asks the provider no more.
func TestSecondTrialRefusedAsHeld(t *testing.T) {
	for _, picked := range []bool{false, true} {
		t.Run(fmt.Sprintf("picked %v", picked), func(t *testing.T) {
			account := &trialAccount{ownAccount: ownAccount{answer: "normal"}, refuse: "unavailable", refuses: 1, held: true}
			o := newOwnRunOn(t, &account.ownAccount, account, 2)
			o.removal = true
			o.restart(t)
			o.s.Download = func() bool { return false }
			sends := []string{rankedHash(0), rankedHash(0), rankedHash(1)}
			if picked {
				o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
				sends = sends[:2]
			}
			o.drive(t, 3*24*time.Hour)
			if !slices.Equal(account.sends, sends) || len(account.removed) != 0 || len(o.open(t)) != 0 {
				t.Fatalf("sent %v, removed %v, job %+v", account.sends, account.removed, o.j)
			}
			if picked {
				if o.j.Status != keep.JobParked || o.j.SelectionStop != keep.StopHeld || o.j.Park != "" {
					t.Fatalf("the pick does not wait: %+v", o.j)
				}
				return
			}
			b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
			if o.j.Status != keep.JobDone || len(b) != 1 || b[0].ReleaseID != "r001" {
				t.Fatalf("the next release is not bound: %+v", o.j)
			}
		})
	}
}

// A crash between the answer "already there" and Keep's own memory of it
// leads to no second send: the title's history says for how long the release
// is passed over.
func TestHeldAnswerOutlivesACrash(t *testing.T) {
	account := &ownAccount{answer: "held", stranger: "waiting_files_selection"}
	o := newOwnRun(t, account, 1)
	o.step(t, false)
	if until := keep.HeldUntil(o.j.Attempts, "r000", rankedHash(0), o.now()); !until.Equal(executionTime.Add(keep.HeldFor)) {
		t.Fatalf("passed over until %v: %+v", until, o.j)
	}
	must(o.sql.ExecContext(t.Context(), `DELETE FROM debrid_keep_admission`))
	o.restart(t)
	o.drive(t, 5*time.Hour)
	if len(account.sends) != 1 || o.j.SelectionStop != keep.StopHeld {
		t.Fatalf("sent %v, job %+v", account.sends, o.j)
	}
}

// A selection sent again asks for the profile's size and quality limits as
// they are now: a release they no longer allow ends its add, and the next
// one goes.
func TestResumeAsksLimits(t *testing.T) {
	for _, within := range []bool{true, false} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprintf("within %v, picked %v", within, picked), func(t *testing.T) {
				account := &trialAccount{ownAccount: ownAccount{answer: "normal"}, refuse: "lost", refuses: 1}
				o := newOwnRunOn(t, &account.ownAccount, account, 2)
				if picked {
					o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
				}
				asked := 0
				o.s.WithinLimits = func(title *core.Title, as core.KeepAsker, rel core.Release) (bool, error) {
					want := rankedRows(1)[0]
					if title.Key != episode.Key || as.Profile != "HD" || rel.Name != want.Name || rel.Size != want.Size {
						t.Errorf("asked for %v %q %+v", title.Key, as, rel)
					}
					asked++
					return within, nil
				}
				o.drive(t, 6*time.Hour)
				if asked != 1 || keep.Spent(o.j.Attempts, "r000", rankedHash(0)) == within {
					t.Fatalf("%d questions, job %+v", asked, o.j)
				}
				if picked && !within {
					// The search would no longer offer it either.
					if o.j.Status != keep.JobFailed {
						t.Fatalf("job %+v", o.j)
					}
					return
				}
				b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
				want := map[bool]string{true: "r000", false: "r001"}[within]
				if o.j.Status != keep.JobDone || b[0].ReleaseID != want {
					t.Fatalf("bound %+v, job %+v", b, o.j)
				}
			})
		}
	}
}

// No add waits for its file selection without an end. What stopped it is
// named for what it is. When that comes back in time the same item is used,
// else the add ends a day after its send, at a reading that shows the item
// still waiting, and the next release has its turn; the item stays. An
// account that cannot be read shows nothing, so nothing ends, and the item
// has one more turn when it can be read again.
func TestSelectionWaitHasAnEnd(t *testing.T) {
	const day = 24 * time.Hour
	install := func(id string) func(*testing.T, *ownRun, *trialAccount) {
		return func(t *testing.T, o *ownRun, _ *trialAccount) { o.install = id; o.restart(t) }
	}
	adds := func(on bool) func(*testing.T, *ownRun, *trialAccount) {
		return func(t *testing.T, o *ownRun, _ *trialAccount) {
			check(t, o.svc.SetKeepAdds(on, config.DebridRealDebrid))
		}
	}
	down := func(down bool) func(*testing.T, *ownRun, *trialAccount) {
		return func(_ *testing.T, _ *ownRun, a *trialAccount) { a.down = down }
	}
	sql := func(queries ...string) func(*testing.T, *ownRun, *trialAccount) {
		return func(t *testing.T, o *ownRun, _ *trialAccount) {
			for _, q := range queries {
				must(o.sql.ExecContext(t.Context(), q))
			}
		}
	}
	for _, tc := range []struct {
		name, stop string
		off, on    func(*testing.T, *ownRun, *trialAccount)
		goesOn     bool // the next release can be sent while it is off
	}{
		{name: "adds off", stop: keep.StopAddsOff, off: adds(false), on: adds(true)},
		{name: "another installation", stop: keep.StopInstallation, off: install("next"), on: install("local")},
		{name: "claim lost", stop: keep.StopNotOurs, goesOn: true, on: sql(`INSERT INTO debrid_claims SELECT * FROM kept_claims`),
			off: sql(`CREATE TABLE kept_claims AS SELECT * FROM debrid_claims`, `DELETE FROM debrid_claims`)},
		{name: "seen private", stop: keep.StopPrivate, goesOn: true, off: func(_ *testing.T, o *ownRun, _ *trialAccount) { o.private = true }},
		{name: "account unreadable", off: down(true), on: down(false)},
	} {
		for _, back := range []time.Duration{2 * time.Hour, 30 * time.Hour, 0} {
			for _, picked := range []bool{false, true} {
				if tc.on == nil && back != 0 {
					continue
				}
				t.Run(fmt.Sprintf("%s, back after %v, picked %v", tc.name, back, picked), func(t *testing.T) {
					if tc.stop == keep.StopPrivate {
						// What is noted as private is the process's.
						t.Cleanup(core.ForgetPrivateHashes)
					} else {
						t.Parallel()
					}
					account := &trialAccount{ownAccount: ownAccount{answer: "normal"}, refuse: "lost", refuses: 1}
					o := newOwnRunOn(t, &account.ownAccount, account, 2)
					if picked {
						o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					}
					o.step(t, false)
					if len(o.open(t)) != 1 {
						t.Fatal("no open add")
					}
					tc.off(t, o, account)
					// run goes on until the first add is over or for so long
					// after its send, and reports whether it is still open.
					var stops []string
					run := func(until time.Duration) bool {
						for end := executionTime.Add(until); ; o.advance(t) {
							if s := o.j.SelectionStop; s != "" {
								stops = append(stops, s)
							}
							if open := o.open(t); len(open) == 0 || open[0].ReleaseID != "r000" {
								return false
							}
							if o.due(t).After(end) {
								o.setNow(end)
								return true
							}
						}
					}
					bound, on := "77", back != 0
					if back != 0 && back < day {
						if !run(back) {
							t.Fatalf("over after %v: %+v", o.now().Sub(executionTime), o.j)
						}
					} else {
						if !run(day - time.Minute) {
							t.Fatalf("over after %v: %+v", o.now().Sub(executionTime), o.j)
						}
						if open := run(day + time.Hour); open != (tc.stop == "") {
							t.Fatalf("a day after the send the add is open: %v, job %+v", open, o.j)
						}
						if tc.stop != "" {
							bound = "78"
						} else if !run(max(back, 3*day-back)) {
							t.Fatalf("an account nobody could read ended the add: %+v", o.j)
						}
					}
					if tc.stop != "" && !slices.Contains(stops, tc.stop) {
						t.Errorf("stopped for %q, want %q", stops, tc.stop)
					}
					if on {
						o.setNow(executionTime.Add(max(back, o.now().Sub(executionTime))))
						tc.on(t, o, account)
					}
					if picked && bound == "78" {
						if o.j.Status != keep.JobFailed || o.j.SelectionStop != tc.stop || len(account.sends) != 1 {
							t.Fatalf("the pick did not fail with its reason: %+v", o.j)
						}
						return
					}
					if !on && !tc.goesOn {
						return
					}
					o.drive(t, 8*time.Hour)
					b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
					if o.j.Status != keep.JobDone || len(account.sends) != map[string]int{"77": 1, "78": 2}[bound] || len(b) != 1 || b[0].HoldID == 0 || len(account.removed) != 0 {
						t.Fatalf("sent %v, removed %v, job %+v", account.sends, account.removed, o.j)
					}
					if r := must(o.s.Store.AllRoutes(t.Context(), b[0].HoldID))[0]; r.ItemID != bound || r.Origin != keep.OriginAdded {
						t.Fatalf("bound %s as %s, want %s", r.ItemID, r.Origin, bound)
					}
				})
			}
		}
	}
}

// The owner may still choose the files of an item whose add has ended. The
// finished item is then a match like any other on the account, not the
// add's.
func TestEndedItemFinishesLater(t *testing.T) {
	t.Cleanup(core.ForgetPrivateHashes)
	account := &trialAccount{ownAccount: ownAccount{answer: "normal"}, refuse: "lost", refuses: 1}
	o := newOwnRunOn(t, &account.ownAccount, account, 1)
	o.step(t, false)
	o.private = true
	o.drive(t, 26*time.Hour)
	if len(o.open(t)) != 0 || !keep.Spent(o.j.Attempts, "r000", rankedHash(0)) {
		t.Fatalf("the add did not end: %+v", o.j)
	}
	account.statuses[0] = "downloaded"
	o.drive(t, 30*time.Hour)
	b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
	if o.j.Status != keep.JobDone || len(b) != 1 || b[0].HoldID == 0 || len(account.sends) != 1 {
		t.Fatalf("sent %v, job %+v", account.sends, o.j)
	}
	if r := must(o.s.Store.AllRoutes(t.Context(), b[0].HoldID))[0]; r.ItemID != "77" || r.Origin != keep.OriginMatched {
		t.Fatalf("bound %s as %s", r.ItemID, r.Origin)
	}
}

// Past the day a selection that can be sent has one turn, not one at every
// reading. A job that a restart, or the time until the server reads the
// account again, keeps from it loses nothing for six hours.
func TestLateSelectionHasOneTurn(t *testing.T) {
	for _, late := range []time.Duration{0, 5 * time.Hour, 6 * time.Hour} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprintf("the job runs after %v, picked %v", late, picked), func(t *testing.T) {
				account := &trialAccount{ownAccount: ownAccount{answer: "normal"}, refuse: "lost", refuses: 1}
				o := newOwnRunOn(t, &account.ownAccount, account, 1)
				if picked {
					o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
				}
				o.step(t, false)
				o.setNow(executionTime.Add(48 * time.Hour))
				for end := o.now().Add(late); ; o.setNow(o.now().Add(time.Hour)) {
					if rows := o.open(t); len(rows) > 0 {
						o.reconcile(t, rows[0])
					}
					o.restart(t)
					if !o.now().Before(end) {
						break
					}
				}
				if late == keep.StopRepeat {
					if len(o.open(t)) != 0 || !keep.Spent(o.j.Attempts, "r000", rankedHash(0)) {
						t.Fatalf("the add did not end: %+v", o.j)
					}
					return
				}
				o.drive(t, 5*time.Hour)
				if b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID)); o.j.Status != keep.JobDone || len(account.sends) != 1 || b[0].HoldID == 0 {
					t.Fatalf("the turn was lost: sent %v, job %+v", account.sends, o.j)
				}
			})
		}
	}
}

// A stop no reading disproves ends the add after a day, also when a reading
// would send the selection: the mark of a private torrent was only in memory
// and is gone after a restart, or the stored file target cannot be read.
func TestStopsNoReadingDisproves(t *testing.T) {
	for _, tc := range []struct{ name, stop string }{{"private mark lost", keep.StopPrivate}, {"invalid target", keep.StopTarget}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(core.ForgetPrivateHashes)
			account := &trialAccount{ownAccount: ownAccount{answer: "normal"}, refuse: "lost", refuses: 1}
			o := newOwnRunOn(t, &account.ownAccount, account, 2)
			o.step(t, false)
			o.private = tc.stop == keep.StopPrivate
			if !o.private {
				must(o.sql.ExecContext(t.Context(), `UPDATE keep_dispatches SET target='['`))
			}
			o.drive(t, 3*time.Hour)
			if o.j.SelectionStop != tc.stop {
				t.Fatalf("stopped for %q", o.j.SelectionStop)
			}
			o.private = false
			core.ForgetPrivateHashes()
			o.restart(t)
			for o.due(t).Before(executionTime.Add(25*time.Hour)) && len(o.open(t)) > 0 {
				o.advance(t)
			}
			if !keep.Spent(o.j.Attempts, "r000", rankedHash(0)) || o.now().Before(executionTime.Add(24*time.Hour)) || len(account.asked) != 1 {
				t.Fatalf("at %v: asked %v, job %+v", o.now().Sub(executionTime), account.asked, o.j)
			}
			o.drive(t, time.Hour)
			if o.j.Status != keep.JobDone || len(account.sends) != 2 {
				t.Fatalf("the next release did not go: sent %v, job %+v", account.sends, o.j)
			}
		})
	}
}

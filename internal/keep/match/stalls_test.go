package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// outWorld is a title whose releases some of the accounts did not get done.
type outWorld struct {
	t        *testing.T
	s        Sources
	j        keep.Job
	now      time.Time
	rows     []core.Release
	accounts []debrid.KeepInventory
	// does is what an account ("a"), or an account with a release
	// ("a r000"), answers to an add; free by default.
	does  map[string]string
	held  error
	asked []string // the adds that reached an account
	sent  []string
	last  runner.Result
}

func newOutWorld(t *testing.T, releases int) *outWorld {
	s, j := execution(t)
	must(s.Store.Requeue(t.Context(), j.OwnerNode)) // a row may move the clock past its lease
	j = must(s.Store.Job(t.Context(), j.ID))
	w := &outWorld{t: t, s: s, j: j, now: executionTime, rows: rankedRows(releases), does: map[string]string{}}
	w.s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
	w.s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return slices.Clone(w.rows), nil
	}
	w.s.Inventories = func(context.Context) []debrid.KeepInventory { return slices.Clone(w.accounts) }
	w.s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		add := id + " " + q.Release.ID
		w.asked = append(w.asked, add)
		does, ok := w.does[add]
		if !ok {
			does = w.does[id]
		}
		unsent := debrid.KeepReceipt{Outcome: debrid.KeepUnsent}
		switch does {
		case "off":
			return unsent, debrid.ErrKeepAddsOff
		case "refuses":
			return unsent, core.ErrNotCached
		case "refuses the login":
			return unsent, debrid.ErrAuth
		case "held":
			return unsent, w.held
		case "has it":
			return debrid.KeepReceipt{Outcome: debrid.KeepPending, ItemID: "5"}, core.ErrNotCached
		case "fails meanwhile":
			w.exclude(id, q.Release.InfoHash, "failed")
		}
		if err := authorize(ctx, id, q); err != nil {
			return unsent, fmt.Errorf("%s: %w", id, err)
		}
		w.sent = append(w.sent, add)
		if does == "refuses its login" {
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, debrid.ErrAuth
		}
		if does == "has it after all" {
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, w.held
		}
		if does == "fails" || does == "is of no use" {
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepFailed, ItemID: "77", Origin: "created", Proof: "strong", ClaimID: "claim", ItemFailed: does == "fails"}, errors.New("no")
		}
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "77", Origin: "created", Proof: "strong", ClaimID: "claim"}, core.ErrNotCached
	}
	return w
}

// exclude is a torrent that another title's add did not get from the account.
func (w *outWorld) exclude(account, hash, why string) {
	w.t.Helper()
	must(dbOf(w.s.Store).ExecContext(w.t.Context(), `INSERT INTO keep_exclusions(account_fp,content_key,reason,stalled_at,until) VALUES(?,?,?,?,?)`,
		account, hash, why, sql.NullInt64{Int64: w.now.UnixMilli(), Valid: why == "stalled"}, w.now.Add(keep.ExcludedFor).UnixMilli()))
}

func (w *outWorld) excluded(account, hash string) bool {
	x, ok := must(w.s.Store.Exclusions(w.t.Context(), keep.Job{}, []string{account}, []string{hash}, w.now))[keep.OpenContent{ContentKey: hash, AccountFP: account}]
	return ok && !x.Over
}

// step runs the job once, in a pass of its own.
func (w *outWorld) step() {
	w.t.Helper()
	w.j = leaseJob(w.t, w.s, w.j)
	w.last = w.s.NewPass().Run(w.t.Context(), w.j)
	if w.last.Settle != nil {
		w.j = settle(w.t, w.s, w.j, w.last)
		return
	}
	if w.last.Release != nil {
		defer w.last.Release()
	}
	if w.last.Publish != nil {
		check(w.t, w.last.Publish(w.t.Context(), w.s.Store, w.j))
	}
	got := must(runner.Continuation(w.last)(w.j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, w.now))
	got.OwnerNode = w.j.OwnerNode
	w.j = must(w.s.Store.UpdateJob(w.t.Context(), got))
}

func (w *outWorld) waits() time.Duration {
	at := w.j.WaitUntil
	if w.j.RetryAt.After(at) {
		at = w.j.RetryAt
	}
	return at.Sub(w.now)
}

func (w *outWorld) open() []keep.Dispatch {
	return must(w.s.Store.TitleDispatches(w.t.Context(), w.j.KeepID, w.j.TitleKey))
}

// until steps while the job has something to do now and no add is open.
func (w *outWorld) until() {
	w.t.Helper()
	for range 10 {
		w.step()
		if w.j.Status == keep.JobFailed || w.j.Status == keep.JobDone || len(w.open()) > 0 || w.waits() > 0 {
			return
		}
	}
	w.t.Fatalf("no end: %+v", w.j)
}

// told is why the title's pick ended, as the owner reads it.
func (w *outWorld) told() string {
	w.t.Helper()
	page := must(keep.Service{Store: w.s.Store}.List(w.t.Context(), keep.Principal{ID: 1, Owner: true}, 0, 10, keep.Evidence{}))
	for _, k := range page.Keeps {
		for _, row := range k.Rows {
			if row.Pick != nil {
				return row.Pick.Status + " " + row.Pick.Outcome
			}
		}
	}
	return ""
}

func (w *outWorld) pick() {
	w.j.Reason, w.j.ResumeRelease = keep.ReasonPicked, pickOf(w.rows[0]).encode()
}

// heldError is the answer of an account that has the torrent already.
func heldError(t *testing.T) error {
	o := newOwnRun(t, &ownAccount{answer: "held", stranger: "waiting_files_selection"}, 1)
	var add debrid.KeepAdd
	o.s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		add = q
		return o.svc.AcquireForKeep(ctx, id, q)
	}
	o.step(t, false)
	if _, err := o.svc.AcquireForKeep(t.Context(), "one", add); debrid.KeepHeld(err) {
		return err
	} else {
		t.Fatal(err)
		return nil
	}
}

// TestExcludedAccounts: where a release goes that an account did not get
// done, and what the title's history says of it.
func TestExcludedAccounts(t *testing.T) {
	const six, spread = keep.HeldFor, 5 * time.Minute
	held := heldError(t)
	for _, tc := range []struct {
		name     string
		accounts string // each with what it does with the first release; "out" is excluded
		releases int
		set      func(*outWorld)
		sent     string
		asked    int
		noted    time.Duration // until when the first release is passed over
		waits    time.Duration // the job, up to the spread later
		ends     bool
		told     string // of a pick that ended
	}{
		{name: "another account is free", accounts: "a=out b", releases: 2, sent: "b r000", asked: 1},
		{name: "excluded everywhere", accounts: "a=out b=out", releases: 2, sent: "a r001", asked: 1},
		{name: "the other takes no adds", accounts: "a=out b=off", releases: 2, sent: "a r001", asked: 2},
		{name: "the other refuses it", accounts: "a=out b=refuses", releases: 2, sent: "a r001", asked: 2, noted: six},
		{name: "the other refuses it, asked first", accounts: "b=refuses a=out", releases: 2, sent: "b r001", asked: 2, noted: six},
		{name: "the other refuses it, and the exclusion ends soon", accounts: "a=out b=refuses", releases: 2, sent: "a r001", asked: 2, noted: 2 * time.Hour,
			set: func(w *outWorld) { w.now = w.now.Add(keep.ExcludedFor - 2*time.Hour) }},
		{name: "the other has it", accounts: "a=out b=held", releases: 2, sent: "a r001", asked: 2, noted: six},
		{name: "the other cannot be read", accounts: "a=out b=left", releases: 2, sent: "a r001", asked: 1},
		{name: "it fails while it is asked for", accounts: "a=fails_meanwhile b", releases: 2, sent: "b r000", asked: 2},
		{name: "the same on the only account", accounts: "a=fails_meanwhile", releases: 2, sent: "a r001", asked: 2},
		{name: "it takes no adds any more", accounts: "a=out b=refuses", releases: 1, asked: 2, ends: true,
			set: func(w *outWorld) { w.accounts[0].NoAdds, w.does["a"] = true, "off" }},
		{name: "none is left", accounts: "a=out", releases: 1, waits: six},
		{name: "none is left, fails while it is asked for", accounts: "a=fails_meanwhile", releases: 1, asked: 1, waits: six},
		{name: "none is left, and the exclusion ends soon", accounts: "a=out", releases: 1, waits: 2 * time.Hour,
			set: func(w *outWorld) { w.now = w.now.Add(keep.ExcludedFor - 2*time.Hour) }},
		{name: "none is left, one passed over", accounts: "a=out", releases: 2, waits: time.Hour, set: func(w *outWorld) {
			w.j.Attempts = append(w.j.Attempts, keep.HeldNote("r001", rankedHash(1), w.now.Add(time.Hour)))
		}},
		{name: "none is left, an account cannot be read", accounts: "a=out b=left", releases: 1},
		{name: "the other refuses the login", accounts: "a=out b=refuses_the_login", releases: 2, sent: "a r001", asked: 2},
		{name: "none is left, the other refuses the login", accounts: "a=out b=refuses_the_login", releases: 1, asked: 1},
		{name: "none is left, the other refuses the login of the add", accounts: "a=out b=refuses_its_login", releases: 1, sent: "b r000", asked: 1},
		{name: "a pick, an account has the item still, the other one refuses the login", accounts: "a=out b=refuses_the_login", releases: 2, asked: 2, set: func(w *outWorld) {
			w.pick()
			w.does["a r000"] = "has it"
		}},
		{name: "all sends used", accounts: "a=out", releases: 2, set: func(w *outWorld) { w.j.Adds = keep.FirstTries }, ends: true},
		{name: "the exclusion has ended", accounts: "a=out", releases: 2, sent: "a r000", asked: 1,
			set: func(w *outWorld) { w.now = w.now.Add(keep.ExcludedFor) }},
		{name: "the release has another torrent", accounts: "a=out", releases: 2, sent: "a r000", asked: 1,
			set: func(w *outWorld) { w.rows[0].InfoHash = strings.Repeat("c", 40) }},
		{name: "another release has the torrent", accounts: "a=out", releases: 2, sent: "a r001", asked: 1,
			set: func(w *outWorld) {
				again := w.rows[0]
				again.ID = "again"
				w.rows = []core.Release{w.rows[0], again, w.rows[1]}
			}},
		{name: "a pick, met by other titles", accounts: "a=out", releases: 2, set: (*outWorld).pick, sent: "a r000", asked: 1},
		{name: "a pick, an account has the item still", accounts: "a=out b", releases: 2, sent: "b r000", asked: 2, set: func(w *outWorld) {
			w.pick()
			w.does["a r000"] = "has it"
		}},
		{name: "a pick, both have the item still", accounts: "a=out b=out", releases: 2, asked: 2, ends: true, told: "failed failed", set: func(w *outWorld) {
			w.pick()
			w.does["a"], w.does["b"] = "has it", "has it"
		}},
		{name: "a pick, an account has the item still, the other one fails", accounts: "a=out b=fails", releases: 2, sent: "b r000", asked: 2, ends: true, told: "failed failed", set: func(w *outWorld) {
			w.pick()
			w.does["a r000"] = "has it"
		}},
		{name: "a pick, an account has the item still, the other one refuses", accounts: "a=out b=refuses", releases: 2, asked: 2, ends: true, told: "failed refused", set: func(w *outWorld) {
			w.pick()
			w.does["a r000"] = "has it"
		}},
		{name: "a pick, stalled on one, the other one fails", accounts: "a=stalled b=fails", releases: 2, sent: "b r000", asked: 2, ends: true, told: "failed failed", set: func(w *outWorld) {
			w.pick()
			w.does["a r000"] = "has it"
		}},
		{name: "a pick, stalled on one, the other one has it after all", accounts: "a=stalled b=has_it_after_all", releases: 2, sent: "b r000", asked: 2, noted: six, set: func(w *outWorld) {
			w.pick()
			w.does["a r000"] = "has it"
		}},
		{name: "a pick, its own failure on one", accounts: "a=out b", releases: 2, sent: "b r000", asked: 1, set: func(w *outWorld) {
			w.pick()
			w.j.Attempts = []keep.Attempt{{ReleaseID: "r000", Outcome: "failed", Content: rankedHash(0), Account: "a"}}
		}},
		{name: "a pick, its own failures on all", accounts: "a=out b=out", releases: 2, ends: true, told: "failed stalled", set: func(w *outWorld) {
			w.pick()
			w.j.Attempts = []keep.Attempt{{ReleaseID: "r000", Outcome: "failed", Content: rankedHash(0), Account: "a"}, {ReleaseID: "r000", Outcome: "stalled", Content: rankedHash(0), Account: "b"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newOutWorld(t, tc.releases)
			for _, f := range strings.Fields(tc.accounts) {
				id, does, _ := strings.Cut(f, "=")
				a := newAccount(id)
				switch does {
				case "out":
					w.exclude(id, rankedHash(0), "failed")
				case "stalled":
					w.exclude(id, rankedHash(0), "stalled")
				case "left":
					a.Err, a.Left = errors.New("no answer"), true
				default:
					w.does[id+" r000"] = strings.ReplaceAll(does, "_", " ")
					if does == "off" {
						w.does[id] = does
					}
				}
				w.accounts = append(w.accounts, a)
			}
			w.held = held
			if tc.set != nil {
				tc.set(w)
			}
			notes := len(w.j.Attempts)
			w.until()
			if got := strings.Join(w.sent, ", "); got != tc.sent || len(w.asked) != tc.asked {
				t.Fatalf("sent %q, asked %v, want %q: %+v, job %+v", got, w.asked, tc.sent, w.last, w.j)
			}
			until := keep.HeldUntil(w.j.Attempts, "r000", rankedHash(0), w.now)
			if want := w.now.Add(tc.noted); tc.noted == 0 && !until.IsZero() || tc.noted != 0 && !until.Equal(want) {
				t.Errorf("passed over until %v, want %v: %+v", until, want, w.j.Attempts)
			}
			for _, a := range w.j.Attempts[min(notes, len(w.j.Attempts)):] {
				if a.ReleaseID != "r001" && a.Outcome == "refused" && !tc.ends {
					t.Errorf("noted %+v", a)
				}
			}
			if got := w.told(); tc.told != "" && got != tc.told {
				t.Errorf("the owner reads %q, want %q: %+v", got, tc.told, w.j.Attempts)
			}
			if tc.waits > 0 && (w.waits() < tc.waits || w.waits() > tc.waits+spread) {
				t.Errorf("waits %v, want %v", w.waits(), tc.waits)
			}
			if (w.j.Status == keep.JobFailed || w.j.Outcome == keep.JobExhausted) != tc.ends {
				t.Errorf("job %+v", w.j)
			}
			if strings.Contains(tc.name, "the login") && tc.releases == 1 || tc.name == "none is left, an account cannot be read" {
				if w.last.Verdict != runner.AccountUnreadable || w.waits() <= 0 || w.j.Adds != 0 || keep.Spent(w.j.Attempts, "r000", rankedHash(0)) || !w.excluded("a", rankedHash(0)) {
					t.Errorf("%+v, job %+v", w.last, w.j)
				}
			}
			if tc.waits > 0 && tc.name != "none is left, one passed over" {
				// It goes there once the exclusion has ended.
				w.now, w.does = executionTime.Add(keep.ExcludedFor), map[string]string{}
				w.until()
				if len(w.sent) != 1 || w.sent[0] != "a r000" {
					t.Errorf("afterwards sent %v", w.sent)
				}
			}
		})
	}
}

func newAccount(id string) debrid.KeepInventory {
	return debrid.KeepInventory{ProviderID: id, Kind: "realdebrid", Fingerprint: id, CredentialFP: "cred", Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return []debrid.KeepFile{file(member)}, nil
	}}
}

// TestRefusalBesideExclusion: an account that refused a release while another
// one is excluded for it is asked again after six hours, not before, however
// the job comes back to that release.
func TestRefusalBesideExclusion(t *testing.T) {
	for _, tc := range []struct {
		name string
		back func(*outWorld)
	}{
		{"the next release fails", func(*outWorld) {}},
		{"another list", func(w *outWorld) {
			w.rows = append([]core.Release{rankedRows(4)[3]}, w.rows...)
			w.does["a r003"], w.does["b r003"] = "refuses", "refuses"
		}},
		{"another account", func(w *outWorld) { w.accounts = append(w.accounts, newAccount("c")) }},
		{"a full history", func(w *outWorld) {
			for i := range 256 {
				w.j.Attempts = append(w.j.Attempts, keep.Attempt{ReleaseID: fmt.Sprint("old", i), Outcome: "not-held"})
			}
		}},
		{"woken", func(w *outWorld) { w.j.WaitUntil, w.j.RetryAt = time.Time{}, time.Time{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newOutWorld(t, 3)
			w.accounts = []debrid.KeepInventory{newAccount("a"), newAccount("b")}
			w.exclude("a", rankedHash(0), "failed")
			w.does["b r000"] = "refuses"
			if tc.name == "a full history" { // before the refusal
				tc.back(w)
			}
			asked := func() (n int) {
				for _, a := range w.asked {
					if a == "b r000" {
						n++
					}
				}
				return n
			}
			for i, want := range []string{"a r001", "a r002"} {
				w.until()
				if len(w.sent) != i+1 || w.sent[i] != want || asked() != 1 {
					t.Fatalf("sent %v, asked %v", w.sent, w.asked)
				}
				// Its item is of no use, ten minutes later.
				w.now = w.now.Add(10 * time.Minute)
				d := w.open()[0]
				must(w.s.Store.SettleDispatch(t.Context(), keep.Settler{Node: "leader"}, keep.Settlement{DispatchID: d.ID,
					Reading: keep.Reading{State: keep.ReadLookup, At: w.now, Item: keep.ItemUnusable, ItemID: d.ItemID}}, runner.Continuation(runner.Result{})))
				w.j = must(w.s.Store.Job(t.Context(), w.j.ID))
				if i == 0 && tc.name != "a full history" {
					tc.back(w)
				}
			}
			w.until()
			if asked() != 1 || w.j.Status == keep.JobFailed {
				t.Fatalf("asked %v, job %+v", w.asked, w.j)
			}
			w.now = executionTime.Add(keep.HeldFor)
			w.does["c"] = "off"
			w.until()
			if asked() != 2 {
				t.Errorf("asked %v after six hours", w.asked)
			}
			// Once the exclusion has ended the release is the account's again.
			w.now = executionTime.Add(keep.ExcludedFor)
			w.until()
			if got := w.sent[len(w.sent)-1]; got != "a r000" {
				t.Errorf("sent %v", w.sent)
			}
		})
	}
}

// TestHoldWithoutRoom: a history full of refusals has no room for the note that
// a release is passed over. The job waits until then instead.
func TestHoldWithoutRoom(t *testing.T) {
	w := newOutWorld(t, 3)
	w.accounts = []debrid.KeepInventory{newAccount("a"), newAccount("b")}
	w.exclude("a", rankedHash(0), "failed")
	w.does["b r000"] = "refuses"
	for i := range 256 {
		w.j.Attempts = append(w.j.Attempts, keep.Attempt{ReleaseID: fmt.Sprint("old", i), Outcome: "refused"})
	}
	for i, at := range []time.Duration{0, keep.HeldFor} {
		w.now = executionTime.Add(at)
		w.until()
		if len(w.sent) != 0 || len(w.asked) != i+1 || w.waits() != keep.HeldFor {
			t.Fatalf("after %v: sent %v, asked %v, waits %v", at, w.sent, w.asked, w.waits())
		}
	}
	w.now = executionTime.Add(keep.ExcludedFor)
	w.until()
	if !slices.Equal(w.sent, []string{"a r000"}) {
		t.Errorf("sent %v", w.sent)
	}
}

// TestExclusionEndsDuringTheStep: the hold beside it has ended by the time the
// step is stored. The release is tried again at once.
func TestExclusionEndsDuringTheStep(t *testing.T) {
	w := newOutWorld(t, 1)
	w.accounts = []debrid.KeepInventory{newAccount("a"), newAccount("b")}
	w.exclude("a", rankedHash(0), "failed")
	w.now = w.now.Add(keep.ExcludedFor - 2*time.Second)
	w.does["b r000"] = "refuses"
	add := w.s.Add
	w.s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		defer func() { w.now = w.now.Add(3 * time.Second) }()
		return add(ctx, id, q)
	}
	w.step()
	if w.waits() > 0 {
		t.Fatalf("waits %v: %+v", w.waits(), w.j.Attempts)
	}
	w.until()
	if !slices.Equal(w.sent, []string{"a r000"}) {
		t.Errorf("sent %v", w.sent)
	}
}

// TestReleaseOpenAndExcluded: one account did not get the torrent done, on
// the other its add for another title is stopped at the file selection.
func TestReleaseOpenAndExcluded(t *testing.T) {
	ctx := t.Context()
	w := newOutWorld(t, 2)
	jobs := siblings(t, &w.s, w.j, 2)
	w.accounts = []debrid.KeepInventory{newAccount("b")}
	add := w.s.Add
	w.s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "77", Origin: "created", Proof: "strong", ClaimID: "claim", SelectionStop: "permission denied"}, debrid.ErrAuth
	}
	first := leaseJob(t, w.s, jobs[0])
	settle(t, w.s, first, w.s.NewPass().Run(ctx, first))
	w.s.Add, w.j = add, jobs[1]
	w.accounts = append([]debrid.KeepInventory{newAccount("a")}, w.accounts...)
	w.exclude("a", rankedHash(0), "failed")
	w.until()
	if !slices.Equal(w.asked, []string{"a r001"}) || !keep.HeldUntil(w.j.Attempts, "r000", rankedHash(0), w.now).IsZero() || keep.Spent(w.j.Attempts, "r000", rankedHash(0)) {
		t.Fatalf("asked %v, job %+v", w.asked, w.j)
	}
}

// TestReceiptFailsThere: only an account that says its item failed is left
// out from then on. Another one gets the torrent, a pick never another one.
func TestReceiptFailsThere(t *testing.T) {
	for _, tc := range []struct {
		does   string
		picked bool
		sent   string
		ends   bool
		told   string
	}{
		{"fails", false, "a r000, b r000, a r001, b r001", true, ""},
		{"is of no use", false, "a r000, a r001", true, ""},
		{"fails", true, "a r000, b r000", true, "failed failed"},
		{"is of no use", true, "a r000", true, "failed failed"},
	} {
		t.Run(fmt.Sprintf("%s, picked %v", tc.does, tc.picked), func(t *testing.T) {
			w := newOutWorld(t, 2)
			w.accounts = []debrid.KeepInventory{newAccount("a"), newAccount("b")}
			w.does["a"], w.does["b"] = tc.does, tc.does
			if tc.picked {
				w.pick()
			}
			w.until()
			if got := strings.Join(w.sent, ", "); got != tc.sent || (w.j.Status == keep.JobFailed || w.j.Outcome == keep.JobExhausted) != tc.ends {
				t.Errorf("sent %s, job %+v", got, w.j)
			}
			if got := w.told(); got != tc.told {
				t.Errorf("the owner reads %q, want %q: %+v", got, tc.told, w.j.Attempts)
			}
			if w.excluded("a", rankedHash(0)) != (tc.does == "fails") {
				t.Error("remembered wrongly")
			}
		})
	}
}

// TestItemOfOthers: a title waits for an unfinished item that somebody else
// added, however long that stands still, and leaves no account out for it.
func TestItemOfOthers(t *testing.T) {
	hash := rankedHash(0)
	for _, tc := range []struct {
		name string
		then debrid.ObservedState // on the third day
		sent string
	}{
		{"it stands still", debrid.ObservedTransfer, ""},
		{"it fails", debrid.ObservedFailed, "a r000"},
		{"it is too large", debrid.ObservedTooLarge, "a r000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newOutWorld(t, 2)
			w.accounts = []debrid.KeepInventory{newAccount("a"), newAccount("b")}
			state := debrid.ObservedTransfer
			w.accounts[0].Items = map[string][]debrid.KeepItem{hash: {{ID: "5", State: state}}}
			w.accounts[0].State = func(context.Context, string, string) debrid.KeepLookup {
				return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: hash, State: state, Phase: debrid.KeepPhaseTransfer, Progress: 12, At: w.now}
			}
			for range 12 {
				w.step()
				if len(w.sent) != 0 || w.last.Verdict != runner.Downloading {
					t.Fatalf("sent %v: %+v", w.sent, w.last)
				}
				w.now = w.now.Add(6 * time.Hour)
			}
			state = tc.then
			w.step()
			if got := strings.Join(w.sent, ", "); got != tc.sent || w.excluded("a", hash) {
				t.Errorf("sent %q, left out %v", got, w.excluded("a", hash))
			}
		})
	}
}

// TestStillThereAfterTheTime: the item that stood still is on the account
// still when it may get the torrent again, whether its list shows it or only
// the add finds it. No title waits for it: the next release goes, and with
// none left the job looks again every six hours.
func TestStillThereAfterTheTime(t *testing.T) {
	hash := rankedHash(0)
	for _, listed := range []bool{true, false} {
		first := "a r000, " // what reaches the add layer
		if listed {
			first = ""
		}
		world := func(t *testing.T, releases int) *outWorld {
			w := newOutWorld(t, releases)
			a := newAccount("a")
			if listed {
				a.Items = map[string][]debrid.KeepItem{hash: {{ID: "5", State: debrid.ObservedTransfer}}}
			}
			w.accounts = []debrid.KeepInventory{a}
			w.exclude("a", hash, "stalled")
			w.now, w.does["a r000"] = w.now.Add(keep.ExcludedFor), "has it"
			return w
		}
		name := func(s string) string { return fmt.Sprintf("%s, listed %v", s, listed) }
		t.Run(name("another release"), func(t *testing.T) {
			w := world(t, 2)
			w.until()
			if got := strings.Join(w.asked, ", "); got != first+"a r001" || len(w.sent) != 1 {
				t.Errorf("asked %v, sent %v", got, w.sent)
			}
		})
		t.Run(name("a pick"), func(t *testing.T) {
			w := world(t, 2)
			w.pick()
			w.until()
			if got := w.told(); (len(w.asked) == 0) != listed || len(w.sent) != 0 || got != "failed stalled" || w.j.Status != keep.JobFailed {
				t.Errorf("asked %v, sent %v, the owner reads %q: %+v", w.asked, w.sent, got, w.j)
			}
		})
		for _, end := range []string{"it is gone", "it has finished"} {
			t.Run(name("the only release, "+end), func(t *testing.T) {
				w := world(t, 1)
				start, steps := w.now, 0
				for ; w.now.Sub(start) < 3*24*time.Hour; steps++ {
					w.step()
					if len(w.sent) != 0 || w.waits() < keep.HeldFor || w.waits() > keep.HeldFor+5*time.Minute {
						t.Fatalf("sent %v, waits %v: %+v", w.sent, w.waits(), w.last)
					}
					w.now = w.now.Add(w.waits())
				}
				asked := steps
				if listed {
					asked = 0
				}
				if steps < 11 || steps > 12 || len(w.asked) != asked {
					t.Errorf("%d steps in three days, asked %v", steps, w.asked)
				}
				if end == "it is gone" {
					w.accounts[0].Items, w.does["a r000"] = nil, ""
				} else {
					w.accounts[0].Items = map[string][]debrid.KeepItem{hash: {{ID: "5", State: debrid.ObservedFinished}}}
				}
				w.until()
				if end == "it is gone" && len(w.sent) != 1 || end != "it is gone" && (len(w.sent) != 0 || w.j.Status != keep.JobDone) {
					t.Errorf("sent %v, job %+v", w.sent, w.j)
				}
			})
		}
	}
	t.Run("a new add there", func(t *testing.T) {
		w := newOutWorld(t, 1)
		w.accounts = []debrid.KeepInventory{newAccount("a")}
		w.exclude("a", hash, "stalled")
		w.now = w.now.Add(keep.ExcludedFor)
		w.until()
		// Another title sees the item of that add, and waits for it.
		if x := must(w.s.Store.Exclusions(t.Context(), keep.Job{}, []string{"a"}, []string{hash}, w.now)); len(w.sent) != 1 || len(x) != 0 {
			t.Errorf("sent %v, left out %v", w.sent, x)
		}
	})
}

// tbQueue is a TorBox account with a queue entry of the first release's
// torrent. A second one is a duplicate to it.
type tbQueue struct {
	tbItems
	hidden bool // the queue shows it only after an add of it
}

func (a *tbQueue) RoundTrip(r *http.Request) (*http.Response, error) {
	hash := rankedHash(0)
	switch {
	case r.URL.Path == "/queued/getqueued" && (!a.hidden || slices.Contains(a.asked, hash)):
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"success":true,"data":[{"id":555,"hash":"%s","type":"torrent"}]}`, hash)))}, nil
	case r.URL.Path == "/torrents/createtorrent":
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		if strings.Contains(r.FormValue("magnet"), hash) {
			a.asked = append(a.asked, hash)
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(`{"success":false,"error":"DUPLICATE_ITEM","detail":"Download already queued.","data":null}`))}, nil
		}
	}
	return a.tbItems.RoundTrip(r)
}

// TestQueueEntryStillThere: the add stalled as a queue entry, which has no
// torrent id. No second add goes to it, and no title waits for it, also when
// the account shows it only after it refused one.
func TestQueueEntryStillThere(t *testing.T) {
	hash := rankedHash(0)
	for _, tc := range []struct {
		name     string
		releases int
		picked   bool
		after    time.Duration // since it stalled
		hidden   bool
		adds     int // of the first release
	}{
		{"a search, another release", 2, false, keep.ExcludedFor, false, 0},
		{"a search, the only release", 1, false, keep.ExcludedFor, false, 0},
		{"a pick, another release", 2, true, keep.ExcludedFor, false, 0},
		{"a pick, the only release", 1, true, keep.ExcludedFor, false, 0},
		{"a pick within the seven days", 1, true, time.Hour, false, 0},
		{"a search, not shown before", 2, false, keep.ExcludedFor, true, 1},
		{"a search, not shown before, the only release", 1, false, keep.ExcludedFor, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core.ForgetPrivateHashes()
			account := &tbQueue{hidden: tc.hidden}
			account.files = map[string][]string{rankedHash(1): {member}}
			o := newOwnRunOn(t, &ownAccount{}, account, tc.releases)
			account.now = func() time.Time { return o.now() }
			o.kind = config.DebridTorBox
			o.restart(t)
			fp := o.svc.KeepInventories(t.Context())[0].Refresh(t.Context()).Fingerprint
			w := &outWorld{t: t, s: o.s, now: o.now()}
			w.exclude(fp, hash, "stalled")
			o.setNow(o.now().Add(tc.after))
			must(o.s.Store.Requeue(t.Context(), o.j.OwnerNode)) // the clock has passed its lease
			o.j = must(o.s.Store.Job(t.Context(), o.j.ID))
			if tc.picked {
				o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
			}
			start := o.now()
			for range 20 {
				if o.advance(t); o.j.Status == keep.JobDone || o.j.Status == keep.JobFailed || o.now().Sub(start) > 24*time.Hour {
					break
				}
				if o.j.Outcome == keep.JobDownloading && len(o.open(t)) == 0 {
					t.Fatalf("waits for the entry: %+v", o.j)
				}
			}
			adds := 0
			for _, h := range account.asked {
				if h == hash {
					adds++
				}
			}
			next := tc.releases > 1 && !tc.picked
			if adds != tc.adds || slices.Contains(account.asked, rankedHash(1)) != next {
				t.Errorf("sent %v: %+v", account.asked, o.j)
			}
			if (o.j.Status == keep.JobFailed) != tc.picked || (o.j.Status == keep.JobDone) != next {
				t.Errorf("job %+v", o.j)
			}
			if o.j.Adds != len(account.asked) { // "already there" is one of them
				t.Errorf("%d sends counted of %v", o.j.Adds, account.asked)
			}
			if x := must(o.s.Store.Exclusions(t.Context(), keep.Job{}, []string{fp}, []string{hash}, o.now())); x[keep.OpenContent{ContentKey: hash, AccountFP: fp}].Reason != "stalled" {
				t.Errorf("known of the entry: %v", x)
			}
		})
	}
}

// TestLeftOutOnceNamed: the reading of an account can be the first to tell
// whose it is. What that account did not get done counts at once.
func TestLeftOutOnceNamed(t *testing.T) {
	w := newOutWorld(t, 2)
	for _, id := range []string{"a", "b"} {
		a := newAccount(id)
		if id == "a" {
			a.Items = map[string][]debrid.KeepItem{rankedHash(0): {{ID: "5", State: debrid.ObservedTransfer}}}
		}
		unnamed := a
		unnamed.Fingerprint, unnamed.Items, unnamed.Due = "", nil, true
		unnamed.Refresh = func(context.Context) debrid.KeepInventory { return a }
		w.accounts = append(w.accounts, unnamed)
	}
	w.exclude("a", rankedHash(0), "stalled")
	w.step()
	if got := strings.Join(w.sent, ", "); got != "b r000" {
		t.Errorf("sent %q: %+v", got, w.last)
	}
}

// TestPickGone: a pick that was passed over and is no longer listed says that
// it is gone, in its summary and in the title's history.
func TestPickGone(t *testing.T) {
	w := newOutWorld(t, 2)
	w.accounts = []debrid.KeepInventory{newAccount("a")}
	w.pick()
	w.j.Attempts = []keep.Attempt{keep.HeldNote("r000", rankedHash(0), w.now.Add(time.Hour))}
	w.rows = w.rows[1:]
	before := w.j
	w.until()
	if got := w.told(); got != "failed gone" {
		t.Errorf("the owner reads %q: %+v", got, w.j.Attempts)
	}
	if last := w.j.Attempts[len(w.j.Attempts)-1]; len(w.j.Attempts) != len(before.Attempts)+1 || last.Outcome != "gone" {
		t.Errorf("attempts %+v", w.j.Attempts)
	}
}

// TestFinishedAfterAll: a torrent that an account did finish is used, on every
// account that has it, and is no longer left out there.
func TestFinishedAfterAll(t *testing.T) {
	hash := rankedHash(0)
	w := newOutWorld(t, 2)
	for _, id := range []string{"a", "b", "c"} {
		a := newAccount(id)
		if id != "c" {
			a.Items = map[string][]debrid.KeepItem{hash: {{ID: "item", State: debrid.ObservedFinished}}}
		}
		w.accounts = append(w.accounts, a)
		w.exclude(id, hash, "failed")
	}
	w.until()
	if w.j.Status != keep.JobDone || len(w.asked) != 0 {
		t.Fatalf("asked %v, job %+v", w.asked, w.j)
	}
	if w.excluded("a", hash) || w.excluded("b", hash) || !w.excluded("c", hash) {
		t.Errorf("left out: a %v, b %v, c %v", w.excluded("a", hash), w.excluded("b", hash), w.excluded("c", hash))
	}
}

// TestExclusionAtTheAccount: the account layer hands the refusal of an add's
// start back as it is, nothing is sent, and what it says of an item that
// failed reaches the title's history.
func TestExclusionAtTheAccount(t *testing.T) {
	core.ForgetPrivateHashes()
	t.Run("at the start of an add", func(t *testing.T) {
		account := &ownAccount{answer: "normal"}
		o := newOwnRun(t, account, 2)
		account.after = "downloading"
		w := &outWorld{t: t, s: o.s, now: o.now()}
		o.s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			if q.Release.ID == "r000" {
				w.exclude(o.svc.KeepInventories(ctx)[0].Refresh(ctx).Fingerprint, q.Release.InfoHash, "failed")
			}
			return o.svc.AcquireForKeep(ctx, id, q)
		}
		o.step(t, false)
		if !slices.Equal(account.sends, []string{rankedHash(1)}) || !keep.HeldUntil(o.j.Attempts, "r000", rankedHash(0), o.now()).IsZero() {
			t.Fatalf("sent %v, job %+v", account.sends, o.j)
		}
	})
	t.Run("a pick beside an item that stands still", func(t *testing.T) {
		// The account layer adds nothing beside an item in transfer.
		account := &ownAccount{answer: "normal", stranger: "downloading"}
		o := newOwnRun(t, account, 2)
		o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
		(&outWorld{t: t, s: o.s, now: o.now()}).exclude(o.svc.KeepInventories(t.Context())[0].Refresh(t.Context()).Fingerprint, rankedHash(0), "failed")
		o.drive(t, 5*time.Hour)
		if last := o.j.Attempts[len(o.j.Attempts)-1]; len(account.sends) != 0 || o.j.Status != keep.JobFailed || last.Outcome != "failed" || last.Account == "" {
			t.Fatalf("sent %v, job %+v", account.sends, o.j)
		}
	})
	for _, status := range []string{"error", "dead", "virus", "magnet_error"} {
		t.Run("an item that ends in "+status, func(t *testing.T) {
			account := &ownAccount{answer: "normal"}
			account.after = status
			o := newOwnRun(t, account, 2)
			o.drive(t, 5*time.Hour)
			if !slices.Equal(account.sends, []string{rankedHash(0), rankedHash(1)}) || o.j.Status == keep.JobFailed {
				t.Fatalf("sent %v, job %+v", account.sends, o.j)
			}
			n := 0
			for _, a := range o.j.Attempts {
				if a.Outcome == "failed" && a.Account != "" {
					n++
				}
			}
			if n != 2 {
				t.Errorf("attempts %+v", o.j.Attempts)
			}
		})
	}
}

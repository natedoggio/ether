package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// strangerID is the item another add made of the first release's torrent.
const strangerID = "900"

// ownAccount is a Real-Debrid account with rdItems' own items and one
// stranger, an item of the first release's torrent that another add made.
// The first add request is answered as answer says; every later one makes
// an item, unless a stranger of its hash waits for its selection.
type ownAccount struct {
	rdItems
	answer   string // of the first add: normal, arrived, dropped, held
	stranger string // the stranger's status, "" for none
	appears  bool   // the stranger appears with the first add request
	sends    []string
}

func (a *ownAccount) shown() bool { return a.stranger != "" && (!a.appears || len(a.sends) > 0) }

func (a *ownAccount) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(code int, body string, header http.Header) (*http.Response, error) {
		return &http.Response{Request: r, StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	hash := rankedHash(0)
	switch path := r.URL.Path; {
	case path == "/torrents/addMagnet":
		_ = r.ParseForm()
		_, sent, _ := strings.Cut(r.Form.Get("magnet"), "btih:")
		a.sends = append(a.sends, sent[:40])
		first := len(a.sends) == 1
		switch {
		case first && a.answer == "dropped":
			return nil, errors.New("connection lost")
		case first && a.answer == "held", sent[:40] == hash && a.stranger == "waiting_files_selection" && a.answer == "held":
			return reply(409, `{"error":"torrent_already_active","error_code":33}`, http.Header{})
		case first && a.answer == "arrived":
			_, _ = a.rdItems.RoundTrip(r)
			return nil, errors.New("connection lost")
		}
	case path == "/torrents" && a.shown():
		var rows []string
		for i, h := range a.hashes {
			rows = append(rows, fmt.Sprintf(`{"id":"%d","hash":"%s","status":"%s","bytes":1000000000,"progress":100}`, 77+i, h, a.statuses[i]))
		}
		// The stranger is the newer row: listed first.
		rows = append([]string{fmt.Sprintf(`{"id":"%s","hash":"%s","status":"%s","bytes":1000000000,"progress":100}`, strangerID, hash, a.stranger)}, rows...)
		return reply(200, "["+strings.Join(rows, ",")+"]", http.Header{"X-Total-Count": {fmt.Sprint(len(rows))}})
	case path == "/torrents/info/"+strangerID:
		selected, links := 0, ""
		if a.stranger == "downloaded" || a.stranger == "downloading" {
			selected, links = 1, `"https://rd.example/file"`
		}
		return reply(200, fmt.Sprintf(`{"id":"%s","hash":"%s","status":"%s","files":[{"id":1,"path":"/%s","bytes":1000000000,"selected":%d}],"links":[%s]}`, strangerID, hash, a.stranger, member, selected, links), http.Header{})
	case path == "/torrents/selectFiles/"+strangerID:
		a.selects = append(a.selects, strangerID)
		return reply(204, "", http.Header{})
	}
	return a.rdItems.RoundTrip(r)
}

// A claim the writer loses to its deadline makes the add's item a stranger.
// These tests are about claims that were written, on any machine.
func init() { debrid.RaiseClaimDeadlineForTests() }

// ownRun drives one job over a real debrid service until it ends or a day
// has passed: the job runs when it is due and reconciliation reads its open
// add when that is due.
type ownRun struct {
	s       Sources
	j       keep.Job
	account *ownAccount
	db      func() *debrid.Service
	sql     *sql.DB
	svc     *debrid.Service
	clock   atomic.Pointer[time.Time] // the service reads it in the background
	removal bool                      // uncached items of cached-only adds are removed
	key     string
	kind    string // the account's provider
	install string // the service's installation; the matcher's by default
	private bool   // the first release's content is recorded as private
	// followed is every item an open add ever recorded; readings counts the
	// reconciliations.
	followed []string
	stops    []string
}

func (o *ownRun) now() time.Time { return *o.clock.Load() }

func (o *ownRun) setNow(at time.Time) { o.clock.Store(&at) }

func newOwnRun(t *testing.T, account *ownAccount, releases int) *ownRun {
	t.Helper()
	return newOwnRunOn(t, account, account, releases)
}

// newOwnRunOn is newOwnRun with transport in front of the account.
func newOwnRunOn(t *testing.T, account *ownAccount, transport http.RoundTripper, releases int) *ownRun {
	t.Helper()
	s, j := execution(t)
	o := &ownRun{s: s, j: j, account: account, key: "test-key-123", kind: config.DebridRealDebrid, install: s.InstallID}
	o.setNow(executionTime)
	account.files = map[string][]string{}
	for i := range releases {
		account.files[rankedHash(i)] = []string{member}
	}
	o.s.Download = func() bool { return true }
	o.s.StoredPrivate = func(_ context.Context, hash, _ string) (bool, error) { return o.private && hash == rankedHash(0), nil }
	o.s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return o.now(), nil })
	o.s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return rankedRows(releases), nil
	}
	stored, _ := testDBs.Load(o.s.Store)
	db := stored.(*sql.DB) // one database, as a server has
	o.sql = db
	o.db = func() *debrid.Service {
		svc := debrid.NewService(config.Debrid{RemoveUncached: o.removal, Providers: []config.DebridProvider{{ID: "one", Kind: o.kind, Enabled: true, APIKey: o.key}}},
			debrid.Options{DB: db, InstallID: o.install, Now: func() time.Time { return o.now() },
				ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
		if err := svc.SetKeepAdds(true, o.kind); !errors.Is(err, debrid.ErrKeepUnmeasured) { // such an account takes no Keep adds
			check(t, err)
		}
		return svc
	}
	o.restart(t)
	return o
}

// restart replaces the service: only the database survives.
func (o *ownRun) restart(t *testing.T) {
	if o.svc != nil {
		o.svc.Close()
	}
	o.svc = o.db()
	t.Cleanup(o.svc.Close)
	o.s.Inventories, o.s.Add, o.s.Claim, o.s.ResumeSelection = o.svc.KeepInventories, o.svc.AcquireForKeep, o.svc.ReadKeepClaim, o.svc.ResumeKeepSelection
	o.s.AddIn = o.svc.KeepAddIn
}

func (o *ownRun) open(t *testing.T) []keep.Dispatch {
	rows := must(o.s.Store.TitleDispatches(t.Context(), o.j.KeepID, o.j.TitleKey))
	for _, d := range rows {
		if d.ItemID != "" && !slices.Contains(o.followed, d.ItemID) {
			claimed(t, o.svc, d)
			o.followed = append(o.followed, d.ItemID)
		}
	}
	return rows
}

// readings is the context of the leader's turn: its readings have a time.
func (o *ownRun) readings(t *testing.T) context.Context {
	return debrid.WithKeepReadings(t.Context(), o.s.Store.DatabaseTime, nil)
}

// step runs the job once and stores what it decided; a crash loses it.
func (o *ownRun) step(t *testing.T, crash bool) {
	t.Helper()
	ctx := o.readings(t)
	o.j = leaseJob(t, o.s, o.j)
	r := o.s.NewPass().Run(ctx, o.j)
	if crash {
		if r.Release != nil {
			r.Release()
		}
		o.restart(t)
		o.setNow(o.now().Add(time.Second))
		must(o.s.Store.Requeue(ctx, o.j.OwnerNode))
		o.j = must(o.s.Store.Job(ctx, o.j.ID))
		return
	}
	if r.Settle != nil {
		o.j = settle(t, o.s, o.j, r)
	} else {
		if r.Release != nil {
			defer r.Release()
		}
		if r.Publish != nil {
			check(t, r.Publish(ctx, o.s.Store, o.j))
		}
		got := must(runner.Continuation(r)(o.j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, o.now()))
		got.OwnerNode = o.j.OwnerNode
		o.j = must(o.s.Store.UpdateJob(ctx, got))
	}
	if o.j.SelectionStop != "" {
		o.stops = append(o.stops, o.j.SelectionStop)
	}
}

func (o *ownRun) reconcile(t *testing.T, d keep.Dispatch) {
	t.Helper()
	src := ReconcileSources{Configured: o.svc.KeepAccountConfigured, Observe: o.svc.ObserveKeepAccount, Last: o.svc.LastKeepReading, Lookup: o.svc.LookupKeepItem, Claim: o.svc.ReadKeepClaim,
		Clock: o.s.Store.DatabaseTime, Content: Content(o.s.Vault, o.s.StoredPrivate), Download: o.s.Download, ResumeStop: func(c debrid.KeepClaim, item, hash string, known debrid.KeepContent) string {
			return o.svc.KeepResumeStop(c, item, hash, known, o.s.Download())
		}}
	in, _ := src.Pass()(o.readings(t), d)
	must(o.s.Store.SettleDispatch(t.Context(), keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
	o.j = must(o.s.Store.Job(t.Context(), o.j.ID))
}

// next is when the job runs or its open add is read, whichever is due first.
// Of what is due by then the add is read before the job runs, as in a turn
// of the runner.
func (o *ownRun) next(t *testing.T) (due time.Time, read []keep.Dispatch) {
	t.Helper()
	rows := o.open(t)
	due = goesAt(t, o.s, o.j)
	if len(rows) > 0 && (!rows[0].ReadAt.After(due) || !rows[0].ReadAt.After(o.now()) || o.j.Park != "") {
		return rows[0].ReadAt, rows[:1]
	}
	return due, nil
}

func (o *ownRun) due(t *testing.T) time.Time {
	due, _ := o.next(t)
	return due
}

// advance does what is due next, at its time.
func (o *ownRun) advance(t *testing.T) {
	t.Helper()
	due, read := o.next(t)
	if due.After(o.now()) {
		o.setNow(due)
	}
	o.setNow(o.now().Add(time.Millisecond))
	if read != nil {
		o.reconcile(t, read[0])
	} else {
		o.step(t, false)
	}
	// A selection is handed back to its job only when the job may take it.
	stopped := o.j.SelectionStop != "" && (o.j.Park != "" || o.j.WaitUntil.After(o.now()))
	if rows := o.open(t); stopped && len(rows) > 0 && rows[0].State == keep.DispatchResumeReady {
		t.Fatalf("stopped for %q until %v, and its selection was handed back", o.j.SelectionStop, o.j.WaitUntil.Sub(executionTime))
	}
}

// drive goes on until the job is done, failed or passive, or for a while.
func (o *ownRun) drive(t *testing.T, for_ time.Duration) {
	t.Helper()
	end := o.now().Add(for_)
	for range 2000 { // five days, with a look every four to eight minutes
		if o.open(t); o.j.Status == keep.JobDone || o.j.Status == keep.JobFailed || o.due(t).After(end) {
			return
		}
		o.advance(t)
	}
	t.Fatalf("no end after 2000 steps: %+v", o.j)
}

// Whose item it is: an item is the add's own only by the id the provider
// gave its request, or by its claim. Any other item of the hash is a
// stranger, whatever its state. The open add never records it. A finished
// one is bound as a match and a downloading one is followed, neither adds
// again; one that waits for its selection, or failed, is no progress and no
// proof that the add arrived. The add whose answer was lost waits its
// bounded time and closes; error 33 is an answer: nothing was added, and at
// most one send is spent on it.
func TestOwnItem(t *testing.T) {
	const waiting, downloading, finished, failed = "waiting_files_selection", "downloading", "downloaded", "error"
	// Every row runs all migrations for a schema of its own on PostgreSQL,
	// two at a time in the whole process: there each combination runs once,
	// for one kind of job in turn, not for all three. SQLite runs them all.
	onPostgres := os.Getenv(store.TestPostgresEnv) != ""
	for k, job := range []string{"automatic", "automatic, one release", "picked"} {
		row := -1
		for _, answer := range []string{"normal", "arrived", "dropped", "held"} {
			for _, stranger := range []string{"", waiting, downloading, finished, failed} {
				for _, appears := range []bool{false, true} {
					if stranger == "" && appears {
						continue
					}
					for _, crash := range []string{"", "before the send", "after the send"} {
						if row++; onPostgres && (row+row/3+row/27)%3 != k { // 3 restarts, 9 strangers, 4 answers
							continue
						}
						name := fmt.Sprintf("%s, %s, stranger %q appears with the add %v, restart %q", job, answer, stranger, appears, crash)
						t.Run(name, func(t *testing.T) {
							t.Parallel()
							ctx := t.Context()
							account := &ownAccount{answer: answer, stranger: stranger, appears: appears}
							releases := 2
							if job == "automatic, one release" {
								releases = 1
							}
							o := newOwnRun(t, account, releases)
							if job == "picked" {
								o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
							}
							if crash == "before the send" {
								// The add was recorded and never sent.
								o.s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
									record := q.Authorize
									q.Authorize = func(ctx context.Context, d debrid.KeepDispatch) error {
										check(t, record(ctx, d))
										return errors.New("stopped")
									}
									return o.svc.AcquireForKeep(ctx, id, q)
								}
							}
							o.step(t, crash != "")
							o.drive(t, 24*time.Hour)

							held := !appears && (stranger == downloading || stranger == finished)
							progress := stranger == downloading || stranger == finished
							// The sends of the first release's torrent.
							sends := 0
							for _, h := range account.sends {
								if h == rankedHash(0) {
									sends++
								}
							}
							most := 2 // a lost one, and one that made the item
							switch {
							case held:
								most = 0
							case answer == "held" && (stranger == waiting || job == "automatic"), answer == "normal" && crash != "after the send", progress && crash != "before the send":
								most = 1
							}
							if sends > most {
								t.Errorf("the torrent was sent %d times, want at most %d", sends, most)
							}
							if slices.Contains(o.followed, strangerID) {
								t.Errorf("the open add recorded the stranger's item: %v", o.followed)
							}
							if slices.Contains(account.selects, strangerID) {
								t.Errorf("files selected on the stranger's item")
							}
							// Nothing but the held release is left.
							stuck := answer == "held" && job != "automatic" && !held && !progress
							if n := len(o.stops); !stuck && n != 0 || stuck && (n == 0 || o.stops[0] != keep.StopHeld) {
								t.Errorf("the title stopped: %q", o.stops)
							}
							bound := ""
							if b := must(o.s.Store.Bindings(ctx, o.j.KeepID)); len(b) == 1 && b[0].HoldID != 0 {
								r := must(o.s.Store.AllRoutes(ctx, b[0].HoldID))[0]
								bound = r.ItemID
								if (r.ItemID == strangerID) != (r.Origin == keep.OriginMatched) {
									t.Errorf("item %s bound as %s", r.ItemID, r.Origin)
								}
							}
							switch {
							case stuck && stranger == waiting:
								// It says what it waits for, and tries again in time.
								if o.j.Status != keep.JobParked || o.j.SelectionStop != keep.StopHeld || o.j.Park != "" || !o.j.WaitUntil.After(o.now()) || o.j.WaitUntil.After(o.now().Add(24*time.Hour)) {
									t.Errorf("job %+v, want a stop with a time to try again", o.j)
								}
							case stranger == finished && (held || answer != "normal" || crash == "after the send"):
								// Our item, lost with the answer, still waits for its
								// selection: the finished copy serves the title.
								if bound != strangerID {
									t.Errorf("bound %q, want the finished stranger; job %+v", bound, o.j)
								}
							case stranger == downloading && (held || answer != "normal"):
								if bound != "" || o.j.Outcome != keep.JobDownloading || len(o.open(t)) != 0 {
									t.Errorf("bound %q, job %+v, open %+v; want the download followed", bound, o.j, o.open(t))
								}
							default:
								if bound == "" || bound == strangerID {
									t.Errorf("bound %q, want an item of its own; job %+v, sends %v", bound, o.j, account.sends)
								}
							}
						})
					}
				}
			}
		}
	}
}

// A title is there soon after its download has ended: a short one within two minutes of
// its add, and any other never more than ten minutes later. While it lasts the service is
// asked for that one item, and neither then nor at its end for the whole list.
func TestDownloadIsSeenSoon(t *testing.T) {
	const min = time.Minute
	for _, tc := range []struct{ lasts, late time.Duration }{
		{time.Second, 2 * min}, {50 * time.Second, min}, {4 * min, 5 * min}, {40 * min, 10 * min}, {5 * time.Hour, 10 * min},
	} {
		account := &ownAccount{answer: "normal"}
		account.after = "downloading"
		var asked, lists int
		o := newOwnRunOn(t, account, providerTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				if asked++; r.URL.Path == "/torrents" {
					lists++
				}
			}
			return account.RoundTrip(r)
		}), 1)
		at := func() time.Duration { return o.now().Sub(executionTime) }
		o.step(t, false)
		asked, lists = 0, 0
		for o.j.Status != keep.JobDone && at() < 24*time.Hour {
			if due := o.due(t); len(account.statuses) == 1 && !due.Before(executionTime.Add(tc.lasts)) {
				account.statuses[0] = "downloaded"
			}
			o.advance(t)
		}
		if late := at() - tc.lasts; o.j.Status != keep.JobDone || late > tc.late {
			t.Errorf("%s: seen %s later, %+v", tc.lasts, late, o.j)
		}
		if most := 8 + int(tc.lasts/(6*min)); lists != 0 || asked > most {
			t.Errorf("%s: %d requests, %d of them for the list; want %d and none", tc.lasts, asked, lists, most)
		}
	}
}

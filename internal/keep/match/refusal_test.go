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

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// A release Real-Debrid's own name list keeps from being added there is
// refused before anything is sent. The add moves on to the next account
// that takes Keep adds (TorBox), instead of retrying the same release on
// the same account for ever.
func TestExecuteNameSkipMovesOn(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	s.Download = func() bool { return false }
	adds := 0
	transport := scriptedProvider(t, s, j, config.DebridTorBox, "ready", &adds)
	cfg := config.Debrid{RealDebridSkipAddNames: []string{"Signal.S01"}}
	for i, kind := range []string{config.DebridRealDebrid, config.DebridTorBox} {
		cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: fmt.Sprintf("p%d", i), Kind: kind, Enabled: true, APIKey: "test-key-123"})
	}
	svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
	t.Cleanup(svc.Close)
	svc.SetKeepAdds(true, config.DebridRealDebrid, config.DebridTorBox)
	s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
	r := s.NewPass().Run(ctx, j)
	if r.Settle == nil {
		t.Fatalf("nothing settled: verdict %v, found %q, err %v, sent %d", r.Verdict, r.Found, r.Err, adds)
	}
	got := settle(t, s, j, r)
	if adds != 1 || got.Adds != 1 || got.Status != keep.JobDone {
		t.Fatalf("sent %d: %+v %v", adds, got, r.Err)
	}
}

// A private release Real-Debrid cannot check is not added there unattended
// and nothing is sent; TorBox, which has it cached, then takes it. The
// walk does not start on Real-Debrid again for ever.
func TestExecutePrivateUncachedMovesOn(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	s.Download = func() bool { return false }
	rows := rankedRows(3)
	rows[0].Private = true
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
	adds := 0
	scripted := scriptedProvider(t, s, j, config.DebridTorBox, "ready", &adds)
	transport := providerTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/torrents/checkcached" {
			body := fmt.Sprintf(`{"success":true,"data":{"%s":{"name":"Signal","size":1000000000,"hash":"%s"}}}`, rankedHash(0), rankedHash(0))
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		return scripted(r)
	})
	var cfg config.Debrid
	for i, kind := range []string{config.DebridRealDebrid, config.DebridTorBox} {
		cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: fmt.Sprintf("p%d", i), Kind: kind, Enabled: true, APIKey: "test-key-123"})
	}
	svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
	t.Cleanup(svc.Close)
	svc.SetKeepAdds(true, config.DebridRealDebrid, config.DebridTorBox)
	s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
	r := s.NewPass().Run(ctx, j)
	if r.Settle == nil {
		t.Fatalf("nothing settled: verdict %v, found %q, err %v, sent %d", r.Verdict, r.Found, r.Err, adds)
	}
	got := settle(t, s, j, r)
	if adds != 1 || got.Adds != 1 || got.Status != keep.JobDone {
		t.Fatalf("sent %d: %+v %v", adds, got, r.Err)
	}
}

// A refusal of the release on one account, before anything was sent and
// with no dispatch, lets the walk try the next account. A release every
// account refused or had off is excluded for the job and the next
// candidate is tried; an account that only has to wait never excludes it.
// Every pre-send refusal kind, in each account order.
func TestExecutePreSendRefusals(t *testing.T) {
	refusals := map[string]error{
		"name list":          fmt.Errorf("skipped by the name list: %w", debrid.ErrBlockedHash),
		"remembered block":   debrid.ErrBlockedHash,
		"keep mark":          fmt.Errorf("refused for Keep here recently: %w", debrid.ErrAddRefused),
		"too large":          debrid.ErrTooLarge,
		"invalid release":    fmt.Errorf("not its info hash: %w", errors.Join(debrid.ErrKeepInvalid, core.ErrReleaseRejected)),
		"not a torrent file": core.ErrReleaseRejected,
		"private, uncached":  core.ErrPrivateUncached,
		"not cached here":    fmt.Errorf("checked by another node: %w", core.ErrNotCached),
	}
	for name, refusal := range refusals {
		for _, order := range [][2]string{{"refuse", "send"}, {"refuse", "off"}, {"off", "refuse"}, {"refuse", "wait"}, {"refuse", "refuse"}, {"refuse", ""}, {"login", "send"}, {"refuse", "login"}, {"login", "refuse"}, {"login", "login"}, {"login", ""}} {
			t.Run(fmt.Sprintf("%s/%s,%s", name, order[0], order[1]), func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				ids := []string{"one", "two"}
				if order[1] == "" {
					ids = ids[:1]
				}
				base := s.Inventories
				s.Inventories = func(ctx context.Context) []debrid.KeepInventory {
					var out []debrid.KeepInventory
					for _, id := range ids {
						a := base(ctx)[0]
						a.ProviderID, a.Fingerprint = id, "fp-"+id
						out = append(out, a)
					}
					return out
				}
				var calls []string
				s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					calls = append(calls, id+":"+q.Release.ID)
					switch order[slices.Index(ids, id)] {
					case "refuse":
						return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, refusal
					case "off":
						return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepAddsOff
					case "login":
						return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, fmt.Errorf("listing: %w", debrid.ErrAuth)
					case "wait":
						return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrDownloadLimit
					}
					check(t, authorize(ctx, id, q))
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepUncertain}, debrid.ErrTransport
				}
				r := s.NewPass().Run(ctx, j)
				switch {
				case order[1] == "send":
					if r.Settle == nil || !slices.Equal(calls, []string{"one:r000", "two:r000"}) {
						t.Fatalf("not sent on the next account: calls %v, %+v", calls, r)
					}
					return
				case order[1] == "wait":
					if r.Verdict == runner.Refused || keep.Spent(r.Attempts, "r000", "") || r.WaitProviderID != "two" {
						t.Fatalf("a waiting account excluded the release: %+v", r)
					}
					return
				case slices.Contains(order[:], "login"):
					// Not every account was asked, so nothing is excluded, and the
					// title says why it waits. The next release has its turn where
					// one was.
					next := slices.ContainsFunc(calls, func(c string) bool { return strings.HasSuffix(c, ":r001") })
					if r.Verdict != runner.AccountUnreadable || !errors.Is(r.Err, debrid.ErrAuth) || keep.Spent(r.Attempts, "r000", "") || next != slices.Contains(order[:], "refuse") {
						t.Fatalf("calls %v, %+v", calls, r)
					}
					return
				}
				if r.Verdict != runner.Refused || !keep.Spent(r.Attempts, "r000", "") || r.Err != nil {
					t.Fatalf("not excluded: calls %v, %+v", calls, r)
				}
				// The next candidate is tried.
				finish(t, s, j, r)
				j = leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
				calls = nil
				s.NewPass().Run(ctx, j)
				if len(calls) == 0 || !strings.HasSuffix(calls[0], ":r001") {
					t.Fatalf("next candidate not tried: %v", calls)
				}
			})
		}
	}
}

// An item already downloading on the first account (nothing sent, the
// answer pending) is no refusal, whatever its error wraps: the job waits
// for it and the next account is not asked.
func TestExecuteUnsentPendingIsNoRefusal(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	base := s.Inventories
	s.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		var out []debrid.KeepInventory
		for _, id := range []string{"one", "two"} {
			a := base(ctx)[0]
			a.ProviderID, a.Fingerprint = id, "fp-"+id
			out = append(out, a)
		}
		return out
	}
	var calls []string
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		calls = append(calls, id)
		return debrid.KeepReceipt{Outcome: debrid.KeepPending, ItemID: "77"}, fmt.Errorf("real-debrid: torrent is downloading: %w", core.ErrNotCached)
	}
	r := s.NewPass().Run(ctx, j)
	if r.Verdict != runner.Downloading || !slices.Equal(calls, []string{"one"}) || keep.Spent(r.Attempts, "r000", "") {
		t.Fatalf("a pending item read as a refusal: calls %v, %+v", calls, r)
	}
}

// A hand pick every account refuses ends as other refused picks do, with
// its reason kept.
func TestExecutePreSendRefusalOfPick(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	rows, picked := pickRows()
	j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(picked).encode()
	j = must(s.Store.UpdateJob(ctx, j))
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
	sends := 0
	s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
		sends++
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrBlockedHash
	}
	j = finish(t, s, j, s.NewPass().Run(ctx, j)) // refused on the one account
	if sends != 1 || !keep.Spent(j.Attempts, picked.ID, "") || j.Reason != keep.ReasonPicked || j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted {
		t.Fatalf("pick after a refusal: sends %d, job %s %s %s", sends, j.Status, j.Outcome, j.Reason)
	}

}

// A refusal before any send is about the content on the accounts: an
// indexer that gives the same content a new id each search does not get it
// tried again, and the job's history does not grow with the ids.
func TestRefusalKeyedByContent(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	pass := 0
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		rows := rankedRows(1)
		rows[0].ID = fmt.Sprintf("guid-%d", pass)
		rows[0].InfoHash = strings.Repeat("ab", 20)
		if pass%2 == 1 {
			rows[0].InfoHash = strings.ToUpper(rows[0].InfoHash) // the key is the content, in any case
		}
		return rows, nil
	}
	sends := 0
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		sends++
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, fmt.Errorf("one: %w", core.ErrNotCached)
	}
	var verdicts []runner.Verdict
	for pass = 0; pass < 4; pass++ {
		j = leaseJob(t, s, j)
		r := s.NewPass().Run(ctx, j)
		verdicts = append(verdicts, r.Verdict)
		j = finish(t, s, j, r)
	}
	refused := 0
	for _, a := range j.Attempts {
		if a.Outcome == "refused" {
			refused++
		}
	}
	if sends != 1 || refused != 1 || verdicts[0] != runner.Refused || slices.Contains(verdicts[1:], runner.Refused) {
		t.Fatalf("asked %d times, %d refusals recorded, verdicts %v, attempts %+v", sends, refused, verdicts, j.Attempts)
	}
}

// A candidate whose own fields a dispatch cannot record (size -1 from an
// indexer) is refused before any account is asked and spent for the job;
// the next pass tries the next candidate.
func TestExecuteInvalidReleaseRefused(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	rows := rankedRows(3)
	rows[0].Size = -1
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
	var asked []string
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		asked = append(asked, q.Release.ID)
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepAddsOff
	}
	r := s.NewPass().Run(ctx, j)
	j = finish(t, s, j, r)
	if r.Verdict != runner.Refused || len(asked) != 0 || !keep.Spent(j.Attempts, "r000", "") {
		t.Fatalf("first pass: verdict %v, asked %v, attempts %+v, err %v", r.Verdict, asked, j.Attempts, r.Err)
	}
	j = leaseJob(t, s, j)
	s.NewPass().Run(ctx, j)
	if !slices.Equal(asked, []string{"r001"}) {
		t.Fatalf("next pass asked %v", asked)
	}
}

// Progress or backoff: a step that sends nothing either spends something
// (a refused candidate, the job's sends) or waits for a later time; it
// never comes straight back to the same choice. One case per pre-send
// class, every class named.
func TestPreSendProgressOrBackoff(t *testing.T) {
	examples := map[debrid.KeepPreSend]error{
		debrid.KeepPreSendUnnamed: errors.New("one: something new"),
		debrid.KeepPreSendLater:   fmt.Errorf("one: %w", debrid.ErrTransport),
		debrid.KeepPreSendAbort:   fmt.Errorf("one: %w", debrid.ErrKeepDenied),
		debrid.KeepPreSendWait:    fmt.Errorf("one: %w", core.ErrDownloadLimit),
		debrid.KeepPreSendOff:     fmt.Errorf("one: %w", debrid.ErrKeepAddsOff),
		debrid.KeepPreSendRefused: fmt.Errorf("one: %w", core.ErrNotCached),
		debrid.KeepPreSendSpent:   fmt.Errorf("one: %w", debrid.ErrKeepSendCap),
		debrid.KeepPreSendUnread:  fmt.Errorf("one: %w", debrid.ErrAuth),
	}
	for c := debrid.KeepPreSendUnnamed; c <= debrid.KeepPreSendUnread; c++ {
		if c == debrid.KeepPreSendHeld {
			continue // TestGoesPastUnnotedHeldRelease
		}
		err, ok := examples[c]
		if !ok {
			t.Fatalf("class %d has no case", c)
		}
		if got := debrid.KeepPreSendOf(err); got != c {
			t.Fatalf("class %d: example is class %d", c, got)
		}
		t.Run(fmt.Sprint("class ", c), func(t *testing.T) {
			s, j := execution(t)
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
			}
			r := s.NewPass().Run(t.Context(), j)
			next := must(runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, executionTime))
			spent := keep.Spent(next.Attempts, "r000", "") || next.Status == keep.JobFailed
			later := next.WaitUntil.After(executionTime) || next.Park != ""
			if !spent && !later {
				t.Fatalf("neither progress nor backoff: verdict %v, status %s %s, wait %v, park %q, attempts %+v", r.Verdict, next.Status, next.Outcome, next.WaitUntil, next.Park, next.Attempts)
			}
		})
	}
}

// What was sent is a content, not a listing: an attempt that spent a
// content spends every release of it, whatever id an indexer gives it, and
// one that leaves it open leaves it open under every id. An attempt recorded
// without its content still counts by its release id. Notes on a content
// already spent are not added.
func TestAttemptsKeyedByContent(t *testing.T) {
	at := func(outcome string) keep.Attempt {
		return keep.Attempt{ReleaseID: "earlier", Outcome: outcome, Content: rankedHash(0)}
	}
	miss := at("unconfirmed-miss")
	for _, tc := range []struct {
		name     string
		attempts []keep.Attempt
		spent    bool
	}{
		{"refused", []keep.Attempt{at("refused")}, true},
		{"failed", []keep.Attempt{at("failed")}, true},
		{"not arrived", []keep.Attempt{at("not-arrived")}, true},
		{"account gone", []keep.Attempt{at("no-account")}, true},
		{"three unconfirmed misses under three ids", []keep.Attempt{miss, {ReleaseID: "other", Outcome: miss.Outcome, Content: miss.Content}, {ReleaseID: "third", Outcome: miss.Outcome, Content: miss.Content}}, true},
		{"two unconfirmed misses", []keep.Attempt{miss, miss}, false},
		{"account full", []keep.Attempt{at("account-full")}, false},
		{"recorded without content, same id", []keep.Attempt{{ReleaseID: "r000", Outcome: "failed"}}, true},
		{"recorded without content, other id", []keep.Attempt{{ReleaseID: "earlier", Outcome: "failed"}}, false},
		{"same id, other content", []keep.Attempt{{ReleaseID: "r000", Outcome: "failed", Content: rankedHash(7)}}, false},
	} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, " picked ", picked), func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				rows := rankedRows(2)
				copied := rows[0]
				copied.ID, copied.IndexerID = "copy", "other" // a second listing of the first content
				rows = []core.Release{rows[0], copied, rows[1]}
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rows[0]).encode()
				}
				j.Attempts = tc.attempts
				j = must(s.Store.UpdateJob(ctx, j))
				var asked string
				s.Add = func(_ context.Context, _ string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					asked = q.Release.ID
					return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrTransport
				}
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				want := "r000"
				if tc.spent {
					want = "r001"
					if tc.attempts[0].Content == "" {
						want = "copy" // nothing says the two are one content
					}
					if picked {
						want = ""
					}
				}
				if asked != want || picked && tc.spent != (j.Status == keep.JobFailed) {
					t.Fatalf("asked %q, want %q; job %s, attempts %+v", asked, want, j.Status, j.Attempts)
				}
				for _, a := range j.Attempts[len(tc.attempts):] {
					if tc.spent && a.Content == rankedHash(0) && tc.attempts[0].Content != "" {
						t.Errorf("note on a spent content: %+v", a)
					}
				}
			})
		}
	}
}

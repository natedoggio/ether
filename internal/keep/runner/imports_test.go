package runner

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A title that waits for an account is looked for at once when the accounts are edited.
func TestImportLoopHearsOfTheAccounts(t *testing.T) {
	h := newHarness(t)
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	svc, person := keep.Service{Store: h.s, ProfileFor: profile}, keep.Principal{ID: 1, Owner: true}
	var turns atomic.Int64 // of the loop
	looks, file := make(chan struct{}, 8), keep.ImportCopy{File: 1, Size: 1, Hash: strings.Repeat("a", 40)}
	h.imports = &Imports{Term: func(leader *keep.Store) *keep.Imports {
		return &keep.Imports{Store: leader, Forget: func() {}, Prepare: func(context.Context) {}, Profile: profile,
			Known: func(context.Context) (bool, error) { turns.Add(1); return true, nil },
			Resolve: func(_ context.Context, _ bool, ids core.IDs) (core.RatingKey, error) {
				return core.MovieKey(ids.TMDB), nil
			},
			Read: func(_ context.Context, _ string, _ int, t keep.ImportTitle) (keep.ImportTitle, error) { return t, nil },
			Came: func(context.Context, string, map[int]bool) (map[int]keep.ImportCopy, bool, error) {
				return map[int]keep.ImportCopy{1: file}, true, nil
			},
			Find: func(context.Context, []keep.ImportWant) (keep.ImportFound, error) {
				looks <- struct{}{}
				return nil, &keep.AccountsUnread{Providers: []string{"rd"}, Err: errors.New("refused")}
			}}
	}}
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: NoRelease} }
	until := func(what string, done func(keep.ImportSummary) bool) {
		t.Helper()
		for end := time.Now().Add(hang); !done(must(svc.Import(t.Context(), person, "one", keep.ImportConfirm{}))); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("never " + what)
			}
		}
	}
	look := func(what string) {
		t.Helper()
		select {
		case <-looks:
		case <-time.After(hang):
			t.Fatal("not looked for " + what)
		}
		until("waits "+what, func(sum keep.ImportSummary) bool { return len(sum.WaitsFor) == 1 })
	}
	h.start()
	check(t, svc.BeginImport(t.Context(), person, "one", "", []keep.ImportItem{{Item: 1, ImportTitle: keep.ImportTitle{IDs: core.IDs{TMDB: 1}, Wanted: true,
		Copies: []keep.ImportCopy{file}}}}))
	until("read", func(sum keep.ImportSummary) bool { return sum.Ready })
	check(t, svc.ConfirmImport(t.Context(), person, "one", keep.ImportConfirm{}))
	look("once confirmed")
	for range 2 { // any other change: once the second turn begins the first is over
		before := turns.Load()
		h.s.Changed(t.Context())
		until("has its turn", func(keep.ImportSummary) bool { return turns.Load() > before })
	}
	if len(looks) != 0 {
		t.Error("looked for without a reason")
	}
	Runner{Store: h.s, Imports: h.imports}.AccountsChanged(t.Context())
	look("after the accounts were edited")
	Runner{Store: h.s, Imports: h.imports}.UsenetChanged(t.Context())
	look("after the Usenet providers were edited")
	h.stop()
}

// The leader reads and brings in an import beside the jobs, woken by the person alone,
// and the jobs of what it kept run at once. With Keep off nothing of it is done.
func TestImportLoop(t *testing.T) {
	h := newHarness(t)
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	svc, person := keep.Service{Store: h.s, ProfileFor: profile}, keep.Principal{ID: 1, Owner: true}
	h.imports = &Imports{Term: func(leader *keep.Store) *keep.Imports {
		return &keep.Imports{Store: leader, Forget: func() {}, Prepare: func(context.Context) {}, Profile: profile,
			Resolve: func(_ context.Context, _ bool, ids core.IDs) (core.RatingKey, error) {
				return core.MovieKey(ids.TMDB), nil
			},
			Read: func(_ context.Context, _ string, _ int, t keep.ImportTitle) (keep.ImportTitle, error) { return t, nil }}
	}}
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: NoRelease} }
	h.off.Store(true)
	h.start()
	h.idle()
	const films = 12
	var items []keep.ImportItem
	for n := range films {
		items = append(items, keep.ImportItem{Item: n + 1, ImportTitle: keep.ImportTitle{IDs: core.IDs{TMDB: int64(n + 1)}, Wanted: true}})
	}
	check(t, svc.BeginImport(t.Context(), person, "one", "", items))
	h.idle()
	if sum := must(svc.Import(t.Context(), person, "one", keep.ImportConfirm{})); sum.Read != 0 {
		t.Fatalf("read while off: %+v", sum)
	}
	h.off.Store(false)
	h.s.Changed(t.Context())
	until := func(what string, done func() bool) {
		t.Helper()
		for end := time.Now().Add(hang); !done(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("never " + what)
			}
		}
	}
	until("read", func() bool { return must(svc.Import(t.Context(), person, "one", keep.ImportConfirm{})).Ready })
	check(t, svc.ConfirmImport(t.Context(), person, "one", keep.ImportConfirm{}))
	until("brought in and searched for", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.visits) == films
	})
	h.stop()
	if n := h.keptOfScope("title"); n != films {
		t.Errorf("%d kept", n)
	}
}

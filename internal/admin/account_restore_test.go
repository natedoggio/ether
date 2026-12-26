package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

type restoreAnswer struct {
	outcome debrid.RestoreOutcome
	reason  error
	stop    error
}

// fakeRestore answers each hash as told, "added" by default.
type fakeRestore struct {
	answers map[string]restoreAnswer
	asked   []string
	adding  []bool // whether each may be added
	quiet   bool   // nothing is sent for a row
	sent    int
	closed  int
	agreed  []bool // of each run
	listing *debrid.RestoreListing
	started []*debrid.RestoreListing // what each run began with
}

func (f *fakeRestore) Restore(hash, _ string, add bool) (debrid.RestoreOutcome, error, error) {
	f.asked, f.adding = append(f.asked, hash), append(f.adding, add)
	if !f.quiet {
		f.sent++
	}
	a, ok := f.answers[hash]
	if !ok {
		a.outcome = debrid.RestoreAdded
	}
	return a.outcome, a.reason, a.stop
}

func (f *fakeRestore) Sent() int { return f.sent }

func (f *fakeRestore) Selected() int { return 0 }

func (f *fakeRestore) Asked() int { return 0 }

func (f *fakeRestore) Listing() *debrid.RestoreListing { return f.listing }

func (f *fakeRestore) Close() { f.closed++ }

func restoreFixture(t *testing.T, hashes ...string) (*AccountBackups, context.Context, *debrid.Observation, *time.Time, *fakeRestore, string) {
	t.Helper()
	b, ctx, o, now := backupFixture(t)
	f := &fakeRestore{answers: map[string]restoreAnswer{}}
	b.begin = func(_ context.Context, q debrid.RestoreStart) (accountRestorer, error) {
		if q.ProviderID != "account" || q.AccountFP != "owner" || q.CredentialFP != "private" {
			t.Errorf("began for %+v", q)
		}
		f.agreed, f.started = append(f.agreed, q.MayDownload), append(f.started, q.Listing)
		return f, nil
	}
	var rows []accountRow
	for _, h := range hashes {
		rows = append(rows, accountRow{Filename: "name", Hash: h})
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := b.Import(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	return b, ctx, o, now, f, id
}

func TestAccountRestorePlan(t *testing.T) {
	other := strings.Repeat("f", 40)
	b, ctx, o, now, f, id := restoreFixture(t, backupHash, other)
	o.Rows = []debrid.ObservedItem{{Hash: other, Kind: debrid.ObservedTorrent, ID: "2", State: debrid.ObservedFinished}}
	preview := func() AccountRestorePlan {
		t.Helper()
		plan, err := b.Plan(ctx, id, "account")
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	plan := preview()
	if plan.Rows[0].Action != "add" || plan.Rows[1].Action != "present" {
		t.Fatal(plan)
	}
	refused := func(what string, ctx context.Context, token string, chosen ...int) {
		t.Helper()
		if _, err := b.Apply(ctx, token, AccountRestoreChoice{Rows: chosen}); err == nil || len(f.asked) != 0 {
			t.Fatal(what, err, f.asked)
		}
	}
	refused("unowned", t.Context(), plan.Token, 0)
	refused("another owner", context.WithValue(t.Context(), accessKey{}, Access{Owner: true, OwnerID: 9}), plan.Token, 0)
	next := preview()
	refused("replaced plan", ctx, plan.Token, 0)
	*now = now.Add(5 * time.Minute)
	refused("expired", ctx, next.Token, 0)
	for _, chosen := range [][]int{{}, {-1}, {2}, {1}, {0, 0}} {
		refused("bad choice", ctx, preview().Token, chosen...)
	}
	plan = preview()
	got, err := b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0}})
	if err != nil || got.Rows[0].Outcome != "added" || got.Rows[1].Outcome != "" || got.Remaining != 0 || got.Sent != 1 || got.Token != "" || f.closed != 1 {
		t.Fatal(got, err, f)
	}
	f.asked = nil
	refused("used twice", ctx, plan.Token, 0)
	o.Coverage = debrid.CoveragePartial
	if plan, err := b.Plan(ctx, id, "account"); !errors.Is(err, debrid.ErrListIncomplete) || plan.Token != "" {
		t.Fatal(plan, err)
	}
}

// Real-Debrid counts the chosen files only, so an item that is smaller than
// the backup says is there with fewer of them. The plan shows it, and it
// cannot be chosen. Sizes that say something else, or nothing, decide
// nothing.
func TestAccountRestorePlanInPart(t *testing.T) {
	const pack = int64(24 * 1000)
	rd := func(size int64) accountRow {
		return accountRow{Filename: "name", Hash: backupHash, Provider: "realdebrid", Size: size}
	}
	row := func(id string, state debrid.ObservedState) debrid.ObservedItem {
		return debrid.ObservedItem{Hash: backupHash, Kind: debrid.ObservedTorrent, ID: id, State: state}
	}
	for _, tc := range []struct {
		name   string
		kind   string
		backup []accountRow
		state  debrid.ObservedState
		sizes  []int64 // of each copy
		want   string
	}{
		{"the same", "realdebrid", []accountRow{rd(pack)}, debrid.ObservedFinished, []int64{pack}, "present"},
		{"larger", "realdebrid", []accountRow{rd(pack)}, debrid.ObservedFinished, []int64{2 * pack}, "present"},
		{"without the nfo and the samples", "realdebrid", []accountRow{rd(pack)}, debrid.ObservedFinished, []int64{pack - pack/50}, "present"},
		{"an episode less", "realdebrid", []accountRow{rd(pack)}, debrid.ObservedFinished, []int64{pack - pack/24}, "partial"},
		{"one episode", "realdebrid", []accountRow{rd(pack)}, debrid.ObservedFinished, []int64{pack / 24}, "partial"},
		{"another copy has all", "realdebrid", []accountRow{rd(pack)}, debrid.ObservedFinished, []int64{pack / 24, pack}, "present"},
		{"the backup had two", "realdebrid", []accountRow{rd(pack / 24), rd(pack)}, debrid.ObservedFinished, []int64{pack / 24}, "partial"},
		{"not finished", "realdebrid", []accountRow{rd(pack)}, debrid.ObservedTransfer, []int64{pack / 24}, "downloading"},
		{"no size in the backup", "realdebrid", []accountRow{rd(0)}, debrid.ObservedFinished, []int64{pack / 24}, "present"},
		{"no size on the account", "realdebrid", []accountRow{rd(pack)}, debrid.ObservedFinished, []int64{0}, "present"},
		{"a backup of another provider", "realdebrid", []accountRow{{Filename: "name", Hash: backupHash, Provider: "torbox", Size: pack}}, debrid.ObservedFinished, []int64{pack / 24}, "present"},
		{"no provider in the backup", "realdebrid", []accountRow{{Filename: "name", Hash: backupHash, Size: pack}}, debrid.ObservedFinished, []int64{pack / 24}, "present"},
		{"a provider that holds whole torrents", "torbox", []accountRow{{Filename: "name", Hash: backupHash, Provider: "torbox", Size: pack}}, debrid.ObservedFinished, []int64{pack / 24}, "present"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, ctx, o, _ := backupFixture(t)
			data, err := json.Marshal(tc.backup)
			if err != nil {
				t.Fatal(err)
			}
			id, _, err := b.Import(ctx, data)
			if err != nil {
				t.Fatal(err)
			}
			o.Kind, o.Display = tc.kind, map[debrid.ObservedItem]debrid.ObservedDisplay{}
			for i, size := range tc.sizes {
				item := row(fmt.Sprint(i+1), tc.state)
				o.Rows, o.Display[item] = append(o.Rows, item), debrid.ObservedDisplay{Size: size}
			}
			plan, err := b.Plan(ctx, id, "account")
			if err != nil {
				t.Fatal(err)
			}
			if got := plan.Rows[0]; got.Action != tc.want || (got.Reason != "") != (tc.want == "partial") || got.canChoose() || plan.Token != "" {
				t.Errorf("%+v, want %s", got, tc.want)
			}
		})
	}
}

// A row's own outcome never ends the run; an error of the account does, and
// says which rows were not reached.
func TestAccountRestoreRows(t *testing.T) {
	hashes := make([]string, 7)
	for i := range hashes {
		hashes[i] = fmt.Sprintf("%040x", i+1)
	}
	b, ctx, _, _, f, id := restoreFixture(t, hashes...)
	want := []debrid.RestoreOutcome{debrid.RestoreRefused, debrid.RestoreUnfinished, debrid.RestoreUnavailable, debrid.RestoreUnclear, debrid.RestorePresent, debrid.RestoreUnclear, debrid.RestoreSkipped}
	for i := range 5 {
		f.answers[hashes[i]] = restoreAnswer{outcome: want[i], reason: core.ErrReleaseRejected}
	}
	f.answers[hashes[5]] = restoreAnswer{outcome: want[5], stop: debrid.ErrAuth}
	plan, err := b.Plan(ctx, id, "account")
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0, 1, 2, 3, 4, 5, 6}})
	if !errors.Is(err, debrid.ErrAuth) || len(f.asked) != 6 || f.closed != 1 || got.Remaining != 1 || got.Token == "" {
		t.Fatal(got, err, f)
	}
	for i, row := range got.Rows {
		if row.Outcome != string(want[i]) {
			t.Errorf("row %d %s, want %s", i, row.Outcome, want[i])
		}
	}
}

// The same torrent twice in a backup is one choice, private if either row
// says so, and a row keeps the reason the run gave.
func TestAccountRestoreDuplicates(t *testing.T) {
	other := strings.Repeat("f", 40)
	b, ctx, _, _, f, id := restoreFixture(t, backupHash, strings.ToUpper(backupHash), other)
	plan, err := b.Plan(ctx, id, "account")
	if err != nil || plan.Rows[0].Action != "add" || plan.Rows[1].Action != "duplicate" || plan.Rows[1].Reason != "same torrent as another row" || plan.Rows[2].Action != "add" {
		t.Fatal(plan, err)
	}
	if _, err := b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0, 1}}); !errors.Is(err, errRestorePlan) || len(f.asked) != 0 {
		t.Fatal(err, f.asked)
	}
	f.answers[other] = restoreAnswer{outcome: debrid.RestoreUnavailable, reason: core.ErrNotCached}
	if plan, err = b.Plan(ctx, id, "account"); err != nil {
		t.Fatal(err)
	}
	got, err := b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0, 2}})
	if err != nil || got.Sent != 2 || got.Remaining != 0 || got.Rows[2].Reason != core.ErrNotCached.Error() || got.Rows[0].Reason != "" {
		t.Fatal(got, err)
	}
	data, _ := json.Marshal([]accountRow{{Filename: "a", Hash: backupHash}, {Filename: "b", Hash: backupHash, Private: true}})
	if id, _, err = b.Import(ctx, data); err != nil {
		t.Fatal(err)
	}
	if plan, err = b.Plan(ctx, id, "account"); err != nil || plan.Rows[0].Action != "private" || plan.Rows[1].Action != "duplicate" || plan.Token != "" {
		t.Fatal(plan, err)
	}
}

// A row is added at most once, through all waits, and only when its plan said so.
func TestAccountRestoreAddsOnce(t *testing.T) {
	hash := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, action string
		first        debrid.RestoreOutcome
		quiet        bool   // nothing was sent
		want         []bool // whether it may be added, each time
	}{
		{"nothing was sent", "add", debrid.RestoreSkipped, true, []bool{true, true}},
		{"sent, and the account could not be read", "add", debrid.RestoreSkipped, false, []bool{true, false}},
		{"its files are still to be chosen", "add", debrid.RestoreChoosing, true, []bool{true, false}},
		{"not read yet", "add", debrid.RestoreUnread, true, []bool{true, false}},
		{"turned away by the account", "add", debrid.RestoreAsked, true, []bool{true, true}},
		{"an item that was shown", string(debrid.RestoreActSelect), debrid.RestoreSkipped, true, []bool{false, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, ctx, _, now, f, id := restoreFixture(t, hash)
			plan, err := b.Plan(ctx, id, "account")
			if err != nil {
				t.Fatal(err)
			}
			b.mu.Lock()
			for _, p := range b.plans {
				p.plan.Rows[0].Action = tc.action
			}
			b.mu.Unlock()
			f.answers[hash] = restoreAnswer{outcome: tc.first, stop: &core.SourceCooldownError{Account: "account", Until: now.Add(time.Minute), Cause: debrid.ErrRateLimited}}
			f.quiet = tc.quiet
			got, err := b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0}})
			if err != nil || got.Remaining != 1 {
				t.Fatalf("%+v %v", got, err)
			}
			if _, err = b.Apply(ctx, got.Token, AccountRestoreChoice{}); err != nil || !slices.Equal(f.adding, tc.want) {
				t.Errorf("may be added: %v, want %v (%v)", f.adding, tc.want, err)
			}
		})
	}
}

// A wait ends an Apply without an error. The answer says what was sent, what
// remains and when to go on, and the next Apply asks for the rest only.
func TestAccountRestoreGoesOn(t *testing.T) {
	hashes := make([]string, 5)
	for i := range hashes {
		hashes[i] = fmt.Sprintf("%040x", i+1)
	}
	b, ctx, _, now, f, id := restoreFixture(t, hashes...)
	plan, err := b.Plan(ctx, id, "account")
	if err != nil {
		t.Fatal(err)
	}
	at := now.Add(20 * time.Minute)
	wait := &core.SourceCooldownError{Account: "account", Until: at, Cause: debrid.ErrRateLimited}
	f.answers[hashes[2]] = restoreAnswer{outcome: debrid.RestoreSkipped, stop: wait}
	f.listing = &debrid.RestoreListing{}
	got, err := b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0, 2, 3, 4}})
	if err == nil {
		sent := got.Sent
		got, err = b.Apply(ctx, got.Token, AccountRestoreChoice{})
		got.Sent = min(got.Sent, sent)
	}
	if !slices.Equal(f.started, []*debrid.RestoreListing{nil, f.listing}) {
		t.Fatal("the next run did not go on with the listing")
	}
	if err != nil || got.Sent != 2 || got.Remaining != 3 || !got.GoesOn.Equal(at) || got.Token == "" || got.Token == plan.Token {
		t.Fatalf("%+v %v", got, err)
	}
	if got.Rows[0].Outcome != "added" || got.Rows[2].Outcome != "skipped" || got.Rows[1].Outcome != "" {
		t.Fatal(got.Rows)
	}
	// Still usable at the time it names, with no new choice.
	*now = at.Add(time.Minute)
	f.asked = nil
	delete(f.answers, hashes[2])
	f.answers[hashes[3]] = restoreAnswer{outcome: debrid.RestoreUnfinished, stop: wait} // sent, then a wait
	last := got.Token
	if got, err = b.Apply(ctx, last, AccountRestoreChoice{}); err != nil || !slices.Equal(f.asked, hashes[2:4]) || got.Remaining != 1 || !got.GoesOn.After(*now) {
		t.Fatalf("%+v %v, asked %v", got, err, f.asked)
	}
	f.asked = nil
	if _, err := b.Apply(ctx, last, AccountRestoreChoice{}); err == nil || len(f.asked) != 0 {
		t.Fatal("a used token went on")
	}
	if got, err = b.Apply(ctx, got.Token, AccountRestoreChoice{}); err != nil || !slices.Equal(f.asked, hashes[4:]) || got.Remaining != 0 || got.Token != "" || !got.GoesOn.IsZero() {
		t.Fatalf("%+v %v, asked %v", got, err, f.asked)
	}
	for i, want := range []string{"added", "", "added", "unfinished", "added"} {
		if got.Rows[i].Outcome != want {
			t.Errorf("row %d %q, want %q", i, got.Rows[i].Outcome, want)
		}
	}
	// A wait after the last row leaves nothing to wait for.
	if plan, err = b.Plan(ctx, id, "account"); err != nil {
		t.Fatal(err)
	}
	if got, err = b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{3}}); err != nil || got.Remaining != 0 || got.Token != "" || !got.GoesOn.IsZero() || got.Rows[3].Outcome != "unfinished" {
		t.Fatalf("%+v %v", got, err)
	}
	// Another account ends it for good, and so does a new choice.
	for _, tc := range []string{"account", "choice"} {
		f.asked = nil
		if plan, err = b.Plan(ctx, id, "account"); err != nil {
			t.Fatal(err)
		}
		f.answers[hashes[0]] = restoreAnswer{outcome: debrid.RestoreSkipped, stop: wait}
		if tc == "account" {
			f.answers[hashes[0]] = restoreAnswer{outcome: debrid.RestoreSkipped, stop: debrid.ErrRestoreAccount}
		}
		got, err = b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0, 1}})
		if tc == "account" {
			if !errors.Is(err, debrid.ErrRestoreAccount) || got.Token != "" || got.Remaining != 2 {
				t.Fatalf("%+v %v", got, err)
			}
			continue
		}
		f.asked = nil
		if _, err := b.Apply(ctx, got.Token, AccountRestoreChoice{Rows: []int{0}}); err == nil || len(f.asked) != 0 {
			t.Fatal("a new choice went on")
		}
	}
}

// Only a finished item is present. An item waiting for its files is chosen
// when this server's restore added it, and stays open until it is decided.
func TestAccountRestoreStates(t *testing.T) {
	actions := []debrid.RestoreAction{debrid.RestoreActPresent, debrid.RestoreActSelect, debrid.RestoreActWaiting, debrid.RestoreActDownloading, debrid.RestoreActFailed, debrid.RestoreActUnknown, debrid.RestoreActSelect}
	hashes := make([]string, len(actions))
	listed := map[string]debrid.RestoreAction{}
	for i, action := range actions {
		hashes[i] = fmt.Sprintf("%040x", i+1)
		listed[hashes[i]] = action
	}
	b, ctx, _, _, f, id := restoreFixture(t, hashes...)
	b.actions = func(context.Context, debrid.Observation) (map[string]debrid.RestoreAction, error) { return listed, nil }
	b.private = func(context.Context, []string) (map[string]bool, error) { return map[string]bool{hashes[6]: true}, nil }
	plan, err := b.Plan(ctx, id, "account")
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range plan.Rows {
		want := actions[i]
		if i == 6 { // private: nothing more is asked for it
			want = debrid.RestoreActWaiting
		}
		if row.Action != string(want) || row.canChoose() != (i == 1) {
			t.Errorf("%+v, want %s", row, want)
		}
	}
	f.answers[hashes[1]] = restoreAnswer{outcome: debrid.RestoreChoosing, stop: context.Canceled}
	got, err := b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{1}})
	if !errors.Is(err, context.Canceled) || got.Remaining != 1 || got.Token == "" || got.Rows[1].Outcome != string(debrid.RestoreChoosing) {
		t.Fatalf("%+v %v", got, err)
	}
	f.answers[hashes[1]] = restoreAnswer{outcome: debrid.RestoreWaiting} // decided
	if got, err = b.Apply(ctx, got.Token, AccountRestoreChoice{}); err != nil || got.Remaining != 0 || len(f.asked) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
}

// Rows whose item still needs something hold up no other: they come last,
// stay open without an error, and the answer says when to go on with them.
func TestAccountRestoreOpenRows(t *testing.T) {
	hashes := make([]string, 4)
	for i := range hashes {
		hashes[i] = fmt.Sprintf("%040x", i+1)
	}
	b, ctx, _, now, f, id := restoreFixture(t, hashes...)
	plan, err := b.Plan(ctx, id, "account")
	if err != nil {
		t.Fatal(err)
	}
	f.answers[hashes[0]] = restoreAnswer{outcome: debrid.RestoreChoosing}
	f.answers[hashes[1]] = restoreAnswer{outcome: debrid.RestoreUnread}
	got, err := b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0, 1, 2, 3}})
	if err != nil || !slices.Equal(f.asked, hashes) || got.Remaining != 2 || got.Token == "" || !got.GoesOn.Equal(now.Add(debrid.RestoreRetry)) {
		t.Fatalf("%+v %v, asked %v", got, err, f.asked)
	}
	*now = got.GoesOn
	// One that waits as well stays, after the rows not reached yet.
	f.asked = nil
	wait := &core.SourceCooldownError{Account: "account", Until: now.Add(time.Minute), Cause: debrid.ErrRateLimited}
	f.answers[hashes[0]] = restoreAnswer{outcome: debrid.RestoreUnread, stop: wait}
	if got, err = b.Apply(ctx, got.Token, AccountRestoreChoice{}); err != nil || !slices.Equal(f.asked, hashes[:1]) || got.Remaining != 2 || !got.GoesOn.Equal(wait.Until) {
		t.Fatalf("%+v %v, asked %v", got, err, f.asked)
	}
	*now = got.GoesOn
	f.asked = nil
	delete(f.answers, hashes[0])
	delete(f.answers, hashes[1])
	if got, err = b.Apply(ctx, got.Token, AccountRestoreChoice{}); err != nil || !slices.Equal(f.asked, []string{hashes[1], hashes[0]}) || got.Remaining != 0 || got.Token != "" {
		t.Fatalf("%+v %v, asked %v", got, err, f.asked)
	}
}

// A row that ends every run with an error holds up no other: it goes behind
// the rows left, and is the only one open in the end, with its reason.
func TestAccountRestoreLastingError(t *testing.T) {
	hashes := make([]string, 3)
	for i := range hashes {
		hashes[i] = fmt.Sprintf("%040x", i+1)
	}
	b, ctx, _, _, f, id := restoreFixture(t, hashes...)
	plan, err := b.Plan(ctx, id, "account")
	if err != nil {
		t.Fatal(err)
	}
	lasting := errors.New("not known here")
	f.answers[hashes[0]] = restoreAnswer{outcome: debrid.RestoreSkipped, reason: lasting, stop: lasting}
	choice, token := AccountRestoreChoice{Rows: []int{0, 1, 2}}, plan.Token
	for run, want := range []struct {
		asked []string
		left  int
	}{
		{hashes[:1], 3},
		{[]string{hashes[1], hashes[2], hashes[0]}, 1},
		{hashes[:1], 1},
	} {
		f.asked = nil
		got, err := b.Apply(ctx, token, choice)
		if !errors.Is(err, lasting) || !slices.Equal(f.asked, want.asked) || got.Remaining != want.left || got.Token == "" {
			t.Fatalf("run %d: %+v %v, asked %v", run, got, err, f.asked)
		}
		if row := got.Rows[0]; row.Outcome != string(debrid.RestoreSkipped) || row.Reason != lasting.Error() {
			t.Errorf("run %d: %+v", run, row)
		}
		if run > 0 && (got.Rows[1].Outcome != "added" || got.Rows[2].Outcome != "added") {
			t.Errorf("run %d: %+v", run, got.Rows)
		}
		choice, token = AccountRestoreChoice{}, got.Token
	}
}

// The agreement to downloads is the person's, given once per restore: it
// goes on with the token, and an Apply that was refused for want of it can
// be repeated with it.
func TestAccountRestoreAgreement(t *testing.T) {
	first, second := strings.Repeat("1", 40), strings.Repeat("2", 40)
	b, ctx, _, _, f, id := restoreFixture(t, first, second)
	b.mayDownload = func(provider string) bool { return provider == "account" }
	plan, err := b.Plan(ctx, id, "account")
	if err != nil || !plan.MayDownload {
		t.Fatal(plan, err)
	}
	wait := &core.SourceCooldownError{Until: b.now().Add(time.Second), Cause: debrid.ErrRateLimited}
	apply := func(choice AccountRestoreChoice, stop error, agreed bool) AccountRestoreResult {
		t.Helper()
		f.answers[first] = restoreAnswer{outcome: debrid.RestoreSkipped, stop: stop}
		f.answers[second] = f.answers[first] // the account's answer, whatever the row
		got, err := b.Apply(ctx, plan.Token, choice)
		if (stop == error(wait)) != (err == nil) || got.Token == "" || got.Remaining != 2 || f.agreed[len(f.agreed)-1] != agreed {
			t.Fatalf("%+v %v, agreed %v", got, err, f.agreed)
		}
		plan.Token = got.Token
		return got
	}
	apply(AccountRestoreChoice{Rows: []int{0, 1}}, debrid.ErrRestoreDownloads, false)
	apply(AccountRestoreChoice{}, debrid.ErrRestoreDownloads, false)
	apply(AccountRestoreChoice{MayDownload: true}, wait, true)
	apply(AccountRestoreChoice{}, wait, true)
	if plan, err = b.Plan(ctx, id, "account"); err != nil {
		t.Fatal(err)
	}
	apply(AccountRestoreChoice{Rows: []int{0, 1}}, wait, false)
}

// The private flag is kept in a backup, through a download and an upload,
// and a private row is shown and never chosen.
func TestAccountPrivate(t *testing.T) {
	b, ctx, o, _ := backupFixture(t)
	marked, later, plain := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	known := map[string]bool{marked: true}
	b.private = func(_ context.Context, hashes []string) (map[string]bool, error) {
		if len(hashes) != 3 {
			t.Errorf("asked about %v", hashes)
		}
		return known, nil
	}
	for i, h := range []string{marked, later, plain} {
		o.Rows = append(o.Rows, debrid.ObservedItem{Kind: debrid.ObservedTorrent, ID: fmt.Sprint(i), Hash: h, State: debrid.ObservedFinished})
	}
	id, _, err := b.Take(ctx, "account", "manual")
	if err != nil {
		t.Fatal(err)
	}
	data, err := b.Download(ctx, id)
	if err != nil || strings.Count(string(data), "private") != 1 || !strings.Contains(string(data), marked+`","provider":"realdebrid","private":true`) {
		t.Fatalf("%s %v", data, err)
	}
	if id, _, err = b.Import(ctx, data); err != nil {
		t.Fatal(err)
	}
	// Known now, not when the backup was taken; the flag stands alone.
	o.Rows, known = nil, map[string]bool{later: true}
	plan, err := b.Plan(ctx, id, "account")
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"private", "private", "add"} {
		if row := plan.Rows[i]; row.Action != want || (row.Reason != "") != (want == "private") {
			t.Errorf("row %d: %+v, want %s", i, row, want)
		}
	}
	if _, err := b.Apply(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0}}); err == nil {
		t.Error("a private row was accepted")
	}
	b.private = func(context.Context, []string) (map[string]bool, error) { return nil, errors.New("unreadable") }
	if _, err := b.Plan(ctx, id, "account"); err == nil {
		t.Error("planned without knowing")
	}
}

type accountTransport func(*http.Request) (int, string)

func (f accountTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := f(r)
	h := http.Header{}
	if strings.HasSuffix(r.URL.Path, "/torrents") {
		h.Set("X-Total-Count", fmt.Sprint(strings.Count(body, `"id"`)))
	}
	return &http.Response{Request: r, StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func accountService(t *testing.T, kind string, answer accountTransport) *debrid.Service {
	t.Helper()
	s := debrid.NewService(config.Debrid{RemoveUncached: true, Providers: []config.DebridProvider{{ID: "account", Kind: kind, APIKey: "key", BaseURL: "https://provider.invalid", Enabled: true}}},
		debrid.Options{DB: store.OpenTest(t), InstallID: "test", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), NewProvider: func(c config.DebridProvider, o debrid.ProviderOptions) (debrid.Provider, error) {
			o.HTTPClient, o.ReadyPolls, o.PollInterval = &http.Client{Transport: answer}, 1, time.Millisecond
			return debrid.NewProvider(c, o)
		}})
	t.Cleanup(s.Close)
	return s
}

// The real reading decides what counts as whole: a listing of everything
// does, a history or a cut answer does not, and neither allows a restore.
func TestAccountBackupCompleteness(t *testing.T) {
	const h = `"hash":"` + backupHash + `"`
	for _, tc := range []struct {
		kind, user, list string
		whole            bool
	}{
		{config.DebridRealDebrid, `{"id":1,"username":"owner","type":"premium"}`, `[{"id":"1",` + h + `,"status":"downloaded"}]`, true},
		{config.DebridAllDebrid, `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`, `{"status":"success","data":{"magnets":[{"id":1,` + h + `,"statusCode":4}]}}`, true},
		{config.DebridTorBox, `{"success":true,"data":{"email":"owner","plan":1}}`, `{"success":true,"data":[{"id":1,` + h + `,"download_state":"cached","download_present":true,"download_finished":true}]}`, true},
		{config.DebridDebridLink, `{"success":true,"value":{"username":"owner","accountType":1}}`, `{"success":true,"value":[{"id":"1","hashString":"` + backupHash + `","status":100,"downloadPercent":100}],"pagination":{"page":0,"pages":1,"next":-1}}`, true},
		{config.DebridTorrin, `{"email":"owner"}`, `[{"id":"1","info_hash":"` + backupHash + `","status":"complete"}]`, true},
		{config.DebridOffcloud, `{"user_id":"owner","is_premium":true}`, `[{"requestId":"1","status":"downloaded","originalLink":"magnet:?xt=urn:btih:` + backupHash + `"}]`, false},
		{config.DebridPremiumize, "", "", false},
		{config.DebridDebridge, "", "", false},
	} {
		for _, cut := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cut %t", tc.kind, cut), func(t *testing.T) {
				s := accountService(t, tc.kind, func(r *http.Request) (int, string) {
					if r.Method != http.MethodGet && tc.kind != config.DebridAllDebrid {
						t.Errorf("sent %s %s", r.Method, r.URL.Path)
					}
					switch p := r.URL.Path; {
					case strings.Contains(p, "user"), strings.Contains(p, "account"), strings.HasSuffix(p, "/me"):
						return 200, tc.user
					case strings.Contains(p, "getqueued"):
						return 200, `{"success":true,"data":[]}`
					}
					if n := r.URL.Query().Get("page"); n != "" && n != "0" && n != "1" || r.URL.Query().Get("offset") != "" && r.URL.Query().Get("offset") != "0" {
						return 200, `[]`
					}
					if cut {
						return 206, tc.list
					}
					return 200, tc.list
				})
				ctx := context.WithValue(t.Context(), accessKey{}, Access{Owner: true, OwnerID: 7})
				b := NewAccountBackups(t.TempDir(), s)
				id, _, err := b.Take(ctx, "account", "manual")
				if tc.list == "" {
					if !errors.Is(err, debrid.ErrUnsupported) {
						t.Fatal(err)
					}
					return
				}
				if err != nil {
					if cut && errors.Is(err, debrid.ErrListIncomplete) {
						return // nothing of the answer was used
					}
					t.Fatal(err)
				}
				data, err := b.Download(ctx, id)
				if err != nil || !strings.Contains(string(data), backupHash) {
					t.Fatalf("backup lost the row: %s %v", data, err)
				}
				list, err := b.List(ctx)
				whole := tc.whole && !cut
				if err != nil || len(list) != 1 || list[0].OK != whole {
					t.Errorf("list %+v err %v, want whole %v", list, err, whole)
				}
				id, _, err = b.Import(ctx, []byte(`[{"hash":"`+strings.Repeat("1", 40)+`"}]`))
				if err != nil {
					t.Fatal(err)
				}
				var refusal error // the provider's, whatever the reading
				switch tc.kind {
				case config.DebridTorrin, config.DebridDebridLink:
					refusal = debrid.ErrKeepUnmeasured
				case config.DebridOffcloud:
					refusal = debrid.ErrRestoreListing
				}
				if plan, err := b.Plan(ctx, id, "account"); (err == nil && plan.Token != "") != (whole && refusal == nil) || refusal != nil && !errors.Is(err, refusal) {
					t.Errorf("restore offered %t, %v", plan.Token != "", err)
				}
			})
		}
	}
}

// The live service behind a backup and a restore, with adds on: the add
// reaches the provider, an uncached item stays there and is reported, and
// nothing is ever deleted.
func TestAccountRestoreNeverDeletes(t *testing.T) {
	const missing, slow = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	var calls []string
	status := map[string]string{"A": "", "B": ""}
	hashOf := map[string]string{"A": missing, "B": slow}
	s := accountService(t, config.DebridTorBox, func(r *http.Request) (int, string) {
		p := r.URL.Path
		calls = append(calls, r.Method+" "+p)
		row := func(id string) string {
			n := map[string]string{"A": "11", "B": "12"}[id]
			done := id == "A"
			return fmt.Sprintf(`{"id":%s,"hash":"%s","name":"pack","size":43,"created_at":"2026-01-01T00:00:00Z","download_state":"%s","download_present":%t,"download_finished":%t,"files":[{"id":1,"name":"a.bin","size":43}]}`,
				n, hashOf[id], map[bool]string{true: "cached", false: "downloading"}[done], done, done)
		}
		switch {
		case strings.HasSuffix(p, "/me"):
			return 200, `{"success":true,"data":{"email":"owner","plan":1}}`
		case strings.HasSuffix(p, "/createtorrent"):
			body, _ := io.ReadAll(r.Body)
			for id, h := range hashOf {
				if strings.Contains(strings.ToLower(string(body)), h) {
					status[id] = "there"
					return 200, `{"success":true,"data":{"torrent_id":` + map[string]string{"A": "11", "B": "12"}[id] + `}}`
				}
			}
		case r.URL.Query().Get("id") == "11":
			return 200, `{"success":true,"data":` + row("A") + `}`
		case r.URL.Query().Get("id") == "12":
			return 200, `{"success":true,"data":` + row("B") + `}`
		case strings.HasSuffix(p, "/mylist"):
			rows := []string{`{"id":10,"hash":"` + backupHash + `","name":"pack","size":43,"created_at":"2026-01-01T00:00:00Z","download_state":"cached","download_present":true,"download_finished":true}`}
			for _, id := range []string{"A", "B"} {
				if status[id] != "" {
					rows = append(rows, row(id))
				}
			}
			return 200, `{"success":true,"data":[` + strings.Join(rows, ",") + `]}`
		}
		return 200, `{"success":true,"data":[]}`
	})
	ctx := context.WithValue(t.Context(), accessKey{}, Access{Owner: true, OwnerID: 7})
	b := NewAccountBackups(t.TempDir(), s)
	id, _, err := b.Take(ctx, "account", "manual")
	if err != nil {
		t.Fatal(err)
	}
	data, err := b.Download(ctx, id)
	if want := `[{"filename":"pack","hash":"` + backupHash + `","size":43,"added":"2026-01-01T00:00:00Z","provider":"torbox"}]`; err != nil || string(data) != want {
		t.Fatalf("backup %s, %v", data, err)
	}
	if _, _, err := b.Take(ctx, "unknown", "manual"); !errors.Is(err, debrid.ErrNoProvider) {
		t.Fatalf("unknown account: %v", err)
	}
	id, _, err = b.Import(ctx, []byte(`[{"filename":"pack","hash":"`+backupHash+`"},{"filename":"gone","hash":"`+missing+`"},{"filename":"slow","hash":"`+slow+`"}]`))
	if err != nil {
		t.Fatal(err)
	}
	plan := func() AccountRestorePlan {
		t.Helper()
		plan, err := b.Plan(ctx, id, "account")
		if err != nil || len(plan.Rows) != 3 || plan.Rows[0].Action != "present" || plan.Rows[1].Action != "add" {
			t.Fatal(plan, err)
		}
		return plan
	}
	// Adds for Keep are off until an owner switches them on.
	if got, err := b.Apply(ctx, plan().Token, AccountRestoreChoice{Rows: []int{1}}); !errors.Is(err, debrid.ErrKeepAddsOff) || got.Sent != 0 {
		t.Fatal(got, err)
	}
	for _, call := range calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("sent %s with adds off", call)
		}
	}
	if err := s.SetKeepAdds(true, config.DebridTorBox); err != nil {
		t.Fatal(err)
	}
	got, err := b.Apply(ctx, plan().Token, AccountRestoreChoice{Rows: []int{1, 2}})
	if err != nil || got.Rows[1].Outcome != "added" || got.Rows[2].Outcome != "unfinished" || got.Sent != 2 || got.Remaining != 0 {
		t.Fatal(got, err)
	}
	s.Close()
	if n := len(slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return !strings.HasSuffix(c, "/createtorrent") })); n != 2 {
		t.Errorf("%d adds, want 2", n)
	}
	for _, call := range calls {
		if strings.Contains(call, "DELETE") || strings.Contains(call, "controltorrent") {
			t.Errorf("sent %s", call)
		}
	}
}

// A token is spent when it is taken, and not by a refusal. A run tells of
// every row it asked for, and ends when it is told to.
func TestAccountRestoreTake(t *testing.T) {
	first, second := strings.Repeat("1", 40), strings.Repeat("2", 40)
	b, ctx, _, now, f, id := restoreFixture(t, first, second)
	plan, err := b.Plan(ctx, id, "account")
	if err != nil {
		t.Fatal(err)
	}
	for _, rows := range [][]int{nil, {}, {2}, {0, 0}, {0, 1, 0}} {
		if _, _, err := b.take(ctx, plan.Token, AccountRestoreChoice{Rows: rows}, nil); !errors.Is(err, errRestoreChoice) {
			t.Errorf("%v: %v", rows, err)
		}
	}
	if _, _, err := b.take(t.Context(), plan.Token, AccountRestoreChoice{Rows: []int{0}}, nil); err == nil {
		t.Error("taken by somebody else")
	}
	no := errors.New("no")
	if _, _, err := b.take(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0}}, func(*restorePreview) error { return no }); !errors.Is(err, no) {
		t.Error(err)
	}
	if at, good := b.expires(plan.Token); !good || !at.Equal(now.Add(providerImportTTL)) {
		t.Fatal("a refusal spent the token")
	}
	p, putBack, err := b.take(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0, 1}}, nil)
	if err != nil || !slices.Equal(p.open, []int{0, 1}) {
		t.Fatal(p, err)
	}
	if _, _, err := b.take(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0, 1}}, nil); !errors.Is(err, errRestorePlan) {
		t.Fatal("taken twice", err)
	}
	putBack()
	if p, putBack, err = b.take(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0, 1}}, nil); err != nil || !slices.Equal(p.open, []int{0, 1}) {
		t.Fatal("not put back", p, err)
	}
	f.answers[second] = restoreAnswer{outcome: debrid.RestoreChoosing, reason: errors.New("not yet")}
	var heard []string
	var fails error
	each := func(s restoreStep) error {
		heard = append(heard, fmt.Sprintf("%d %s %t %t", s.index, s.row.Outcome, s.sent, s.open))
		return fails
	}
	if _, err := b.work(ctx, &p, each); err != nil || !slices.Equal(p.open, []int{1}) {
		t.Fatal(p.open, err)
	}
	if want := []string{"0 added true false", "1 files still to be chosen true true"}; !slices.Equal(heard, want) {
		t.Errorf("heard %q", heard)
	}
	token, ok := b.goOn(p, *now)
	if _, _, err := b.take(ctx, token, AccountRestoreChoice{Rows: []int{1}}, nil); !ok || !errors.Is(err, errRestoreChoice) {
		t.Errorf("going on with rows: %v", err)
	}
	if _, ok := b.goOn(p, *now); ok {
		t.Error("offered beside a newer plan")
	}
	if putBack(); b.plans[id].plan.Token != token {
		t.Error("put back over a newer plan")
	}
	if p, _, err = b.take(ctx, token, AccountRestoreChoice{Rows: []int{}}, nil); err != nil || !slices.Equal(p.open, []int{1}) {
		t.Fatal(p.open, err)
	}

	if plan, err = b.Plan(ctx, id, "account"); err != nil {
		t.Fatal(err)
	}
	if p, _, err = b.take(ctx, plan.Token, AccountRestoreChoice{Rows: []int{1, 0}}, nil); err != nil {
		t.Fatal(err)
	}
	fails, f.asked = no, nil
	if _, err := b.work(ctx, &p, each); !errors.Is(err, no) || len(f.asked) != 1 || !slices.Equal(p.open, []int{0, 1}) {
		t.Errorf("told to end: %v, asked %v, left %v", err, f.asked, p.open)
	}
	if plan, err = b.Plan(ctx, id, "account"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(providerImportTTL)
	if _, _, err := b.take(ctx, plan.Token, AccountRestoreChoice{Rows: []int{0}}, nil); !errors.Is(err, errRestorePlan) || errors.Is(err, errRestoreChoice) {
		t.Errorf("expired: %v", err)
	}
}

// A list that is too long for a plan is not stored either.
func TestAccountBackupRows(t *testing.T) {
	b, ctx, o, _ := backupFixture(t)
	var rows []accountRow
	for i := range maxAccountRows + 1 {
		hash := fmt.Sprintf("%040x", i)
		rows = append(rows, accountRow{Filename: "name", Hash: hash})
		o.Rows = append(o.Rows, debrid.ObservedItem{Kind: debrid.ObservedTorrent, ID: fmt.Sprint(i + 1), Hash: hash})
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Take(ctx, "account", "manual"); !errors.Is(err, errAccountRows) {
		t.Error(err)
	}
	if _, _, err := b.Import(ctx, data); !errors.Is(err, errAccountRows) {
		t.Error(err)
	}
	if list, err := b.List(ctx); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	o.Rows = o.Rows[1:]
	if _, items, err := b.Take(ctx, "account", "manual"); err != nil || items != maxAccountRows {
		t.Error(items, err)
	}
}

// A backup that is not there, one that is no backup and a folder that cannot
// be read are three things.
func TestAccountBackupMissing(t *testing.T) {
	b, ctx, _, _ := backupFixture(t)
	id, _, err := b.Import(ctx, []byte("[]"))
	if err != nil {
		t.Fatal(err)
	}
	path, dir := filepath.Join(b.dir, id+".json"), b.dir
	read := func(what, id string, want error) {
		t.Helper()
		if _, err := b.Download(ctx, id); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", what, err, want)
		}
	}
	read("there", id, nil)
	read("no id", "../x", errNoBackup)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	read("removed", id, errNoBackup)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	read("a folder in its place", id, errAccountFile)
	b.dir = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(b.dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, b.dir = range []string{b.dir, ""} {
		read("no folder", id, errBackupDir)
		if _, err := b.List(ctx); !errors.Is(err, errBackupDir) {
			t.Error(err)
		}
	}
	b.dir = dir
}

// Every account in use is named by the id it answers to. Two that answer to
// one id are refused, and a name does not repeat the key.
func TestAccountsById(t *testing.T) {
	account := func(id, name, key string, on bool) config.DebridProvider {
		return config.DebridProvider{ID: id, Name: name, Kind: config.DebridTorBox, APIKey: key, Enabled: on}
	}
	s := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{account("", "First", "key-one", true), account("torbox-0", "Second", "key-two", true),
		account("own", "with key-three in it", "key-three", true), account("off", "Off", "key-four", false)}},
		debrid.Options{DB: store.OpenTest(t), InstallID: "test", Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(s.Close)
	var got []string
	for _, a := range s.Accounts() {
		got = append(got, a.ID+" "+a.Name)
	}
	if want := []string{"torbox-0 First", "torbox-0 Second", "own TorBox"}; !slices.Equal(got, want) {
		t.Errorf("accounts %q", got)
	}
	for id, want := range map[string]error{"torbox-0": debrid.ErrAccountAmbiguous, "own": nil, "": debrid.ErrNoProvider, "off": debrid.ErrNoProvider} {
		if err := s.CanList(id); !errors.Is(err, want) {
			t.Errorf("%q: backup %v", id, err)
		}
		if err := s.CanRestore(id); !errors.Is(err, want) {
			t.Errorf("%q: restore %v", id, err)
		}
		if id == "own" {
			continue // the next two would ask the service
		}
		if o := s.ObserveForBackup(t.Context(), id, nil); !errors.Is(o.Err, want) || o.Coverage != debrid.CoverageUnsupported {
			t.Errorf("%q: read as %v %v", id, o.Coverage, o.Err)
		}
		if errors.Is(want, debrid.ErrNoProvider) {
			want = debrid.ErrRestoreAccount // the plan's account is gone
		}
		if _, err := s.BeginRestore(t.Context(), debrid.RestoreStart{ProviderID: id, AccountFP: "x"}); !errors.Is(err, want) {
			t.Errorf("%q: begun with %v", id, err)
		}
	}
}

// What a page is told before it asks for a backup or a restore.
func TestAccountReadiness(t *testing.T) {
	quiet := accountTransport(func(r *http.Request) (int, string) { t.Errorf("sent %s", r.URL.Path); return 500, "" })
	seen := map[string]bool{}
	for _, tc := range []struct {
		kind          string
		list, restore error
		mayDownload   bool
	}{
		{config.DebridRealDebrid, nil, debrid.ErrKeepAddsOff, true},
		{config.DebridAllDebrid, nil, debrid.ErrKeepAddsOff, true},
		{config.DebridTorBox, nil, debrid.ErrKeepAddsOff, false},
		{config.DebridTorrin, nil, debrid.ErrKeepUnmeasured, true},
		{config.DebridOffcloud, nil, debrid.ErrRestoreListing, true},
		{config.DebridPremiumize, debrid.ErrUnsupported, debrid.ErrRestoreListing, true},
		{config.DebridDebridLink, nil, debrid.ErrKeepUnmeasured, true},
		{config.DebridDebridge, debrid.ErrUnsupported, debrid.ErrRestoreListing, true},
		{config.DebridEasyDebrid, debrid.ErrUnsupported, debrid.ErrRestoreListing, true},
		{config.DebridDebrider, debrid.ErrUnsupported, debrid.ErrRestoreListing, true},
	} {
		seen[tc.kind] = true
		s := accountService(t, tc.kind, quiet)
		if err := s.CanList("account"); !errors.Is(err, tc.list) {
			t.Errorf("%s: backup %v", tc.kind, err)
		}
		if err := s.RestoreReady("account"); !errors.Is(err, tc.restore) {
			t.Errorf("%s: restore %v", tc.kind, err)
		}
		if errors.Is(tc.restore, debrid.ErrKeepAddsOff) {
			if err := s.SetKeepAdds(true, tc.kind); err != nil {
				t.Fatal(err)
			}
			if err := s.RestoreReady("account"); err != nil {
				t.Errorf("%s with adds on: %v", tc.kind, err)
			}
		}
		for _, cachedOnly := range []bool{true, false} {
			cfg := s.Config()
			cfg.CachedOnly = cachedOnly
			s.UpdateConfig(cfg)
			if got := s.RestoreNeedsAgreement("account"); got != (tc.mayDownload && cachedOnly) {
				t.Errorf("%s, cached only %t: needs an agreement %t", tc.kind, cachedOnly, got)
			}
		}
		if s.CanList("other") == nil || s.RestoreReady("other") == nil {
			t.Errorf("%s: an account that is not there", tc.kind)
		}
		s.SetCluster(clusterbus.NewHub().Node("a"))
		if err := s.RestoreReady("account"); !errors.Is(err, debrid.ErrRestoreCluster) {
			t.Errorf("%s in a cluster: %v", tc.kind, err)
		}
		s.SetCluster(nil)
	}
	for _, kind := range config.DebridKinds {
		if !seen[kind] {
			t.Errorf("%s is not in this test", kind)
		}
	}
}

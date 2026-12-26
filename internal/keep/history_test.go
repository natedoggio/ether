package keep

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func historyOf(t *testing.T, s *Store, key core.RatingKey) []HistoryEvent {
	t.Helper()
	return must(s.readTitleEvents(t.Context(), key, true))
}

// said is each event as "kind result" or "kind reason", oldest first.
func said(events []HistoryEvent) []string {
	out := []string{}
	for _, e := range slices.Backward(events) {
		out = append(out, strings.TrimSpace(e.Event+" "+e.Result+e.Detail.Reason))
	}
	return out
}

func wantSaid(t *testing.T, s *Store, key core.RatingKey, want ...string) []HistoryEvent {
	t.Helper()
	got := historyOf(t, s, key)
	if !slices.Equal(said(got), want) {
		t.Fatalf("history %q, want %q", said(got), want)
	}
	return got
}

// recordNow records events in a transaction of their own.
func recordNow(t *testing.T, s *Store, at time.Time, events ...HistoryEvent) {
	t.Helper()
	check(t, s.tx(t.Context(), func(tx *sql.Tx) error { return s.WithTx(tx).record(t.Context(), at, events...) }))
}

func TestHistoryKeepAndStop(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	film := core.MovieKey(1)
	seven, eight := Reason{Reason: "owner", Source: "7"}, Reason{Reason: "owner", Source: "8"}
	k := must(s.Add(ctx, Keep{TitleKey: film}, seven))
	must(s.Add(ctx, Keep{TitleKey: film}, seven)) // no change, no event
	must(s.addExisting(ctx, Keep{TitleKey: film, Scope: ScopeTitle, Slot: AutoSlot}, eight))
	wantSaid(t, s, film, "kept owner", "kept owner")
	clock.db = clock.db.Add(time.Hour)
	must(s.RemoveReason(ctx, k.ID, seven))
	must(s.RemoveReason(ctx, k.ID, seven)) // not a reason any more
	must(s.RemoveReason(ctx, k.ID, eight))
	got := wantSaid(t, s, film, "kept owner", "kept owner", "stopped still-kept", "stopped")
	if got[0].Actor != 8 || got[3].Actor != 7 || !got[0].At.Equal(clock.db) {
		t.Fatalf("%+v", got)
	}

	// Kept again within the time, everything is still there, however long
	// it is kept.
	k = must(s.Add(ctx, Keep{TitleKey: film}, seven))
	clock.db = clock.db.Add(10 * historyAfter)
	pruneAll(t, s)
	wantSaid(t, s, film, "kept owner", "kept owner", "stopped still-kept", "stopped", "kept owner")
	must(s.RemoveReason(ctx, k.ID, seven))
	clock.db = clock.db.Add(historyAfter - time.Millisecond)
	pruneAll(t, s)
	if n := len(historyOf(t, s, film)); n != 6 {
		t.Fatalf("%d events a moment before the end", n)
	}
	clock.db = clock.db.Add(time.Millisecond)
	pruneAll(t, s)
	wantSaid(t, s, film)
}

// pruneAll walks the whole history and returns the number of steps.
func pruneAll(t *testing.T, s *Store) (steps int) {
	t.Helper()
	for after, more := core.RatingKey(-1), true; more; steps++ {
		var err error
		after, more, err = s.PruneHistory(t.Context(), after)
		check(t, err)
	}
	return steps
}

// The end of a show leaves alone an episode someone keeps by itself, and the
// history of the others goes in its time.
func TestHistoryStopShow(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	show := keptShow(t, s, 9)
	one, two := core.EpisodeKey(9, 1, 1), core.EpisodeKey(9, 1, 2)
	must(s.Add(ctx, Keep{TitleKey: one, Profile: "4K"}, owner))
	for n, e := range []core.RatingKey{one, two} {
		byShow(t, s, show, n+1)
		recordNow(t, s, clock.db, HistoryEvent{Title: e, Event: EventLost})
	}
	clock.db = clock.db.Add(historyAfter)
	pruneAll(t, s)
	wantSaid(t, s, two, "kept monitor", "lost") // the show keeps it
	wantSaid(t, s, show.TitleKey, "kept owner")
	// The person's keep ends first: the show still keeps it.
	k := must(s.Find(ctx, one, ScopeTitle, AutoSlot))
	must(s.RemoveReason(ctx, k.ID, owner))
	must(s.Add(ctx, Keep{TitleKey: one, Profile: "4K"}, owner))
	must(s.RemoveReason(ctx, show.ID, owner))
	none := func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	if _, done, err := s.ReconcileShow(ctx, show.ID, none, 9); err != nil || !done {
		t.Fatal(done, err)
	}
	pruneAll(t, s)
	said := []string{"kept owner", "kept monitor", "lost", "stopped still-kept", "kept owner", "stopped still-kept"}
	wantSaid(t, s, one, said...)
	wantSaid(t, s, two, "kept monitor", "lost", "stopped")
	clock.db = clock.db.Add(historyAfter)
	pruneAll(t, s)
	wantSaid(t, s, one, said...)
	wantSaid(t, s, two)
	wantSaid(t, s, show.TitleKey)
}

// Every way an add ends is told by what is known of it, in a word the API's
// text explains.
func TestHistoryAdds(t *testing.T) {
	doc := string(must(os.ReadFile(filepath.Join("..", "..", "docs", "admin-api.md"))))
	search := &HistorySearch{Found: 12, Name: "Film.2029.1080p", Size: 5, Why: ChoseNext, Coverage: "tunnel"}
	late := testEpoch.Add(DispatchSendBound + DispatchSendWindow + DispatchReadAfter)
	missed := complete(late, ItemAbsent, "")
	proven := missed
	proven.Proven = true
	receipt := func(r Receipt) func(Dispatch) Settlement {
		return func(Dispatch) Settlement { return Settlement{Receipt: r} }
	}
	reading := func(r Reading) func(Dispatch) Settlement {
		return func(Dispatch) Settlement { return Settlement{Reading: r} }
	}
	for _, tc := range []struct {
		name   string
		unkept bool // the keep ended meanwhile
		leader bool // reconciliation settles it
		settle func(d Dispatch) Settlement
		result string // of the attempt; empty: the add never left
	}{
		{"arrived", false, false, func(d Dispatch) Settlement {
			return Settlement{Receipt: Receipt{Outcome: ReceiptReady, ItemID: "i1", ClaimID: d.ClaimID, Origin: ClaimOriginCreated, Proof: ClaimProofStrong},
				Claim: strongClaim(d, "i1"), Reading: complete(late, ItemUsable, "i1"), Publication: pubFor(d, "i1")}
		}, "arrived"},
		{"refused", false, false, receipt(Receipt{Outcome: ReceiptRejected}), "refused"},
		{"account full", false, false, func(Dispatch) Settlement {
			return Settlement{Receipt: Receipt{Outcome: ReceiptRejected}, FullUntil: time.Now().Add(HeldFor)}
		}, "account-full"},
		{"failed", false, false, receipt(Receipt{Outcome: ReceiptFailed}), "failed"},
		{"missed", false, false, reading(missed), "not-arrived"},
		{"missed and never seen", false, false, reading(proven), "not-arrived"},
		{"unsent", false, false, receipt(Receipt{Outcome: ReceiptUnsent}), ""},
		{"account gone", false, true, reading(Reading{State: ReadLookup, At: late, Item: ItemNoAccount}), "no-account"},
		{"pending, not kept", true, true, receipt(Receipt{Outcome: ReceiptPending, ItemID: "i1"}), "left-on-account"},
		{"usable, not kept", true, true, func(d Dispatch) Settlement {
			return Settlement{Claim: strongClaim(d, "i1"), Reading: complete(late, ItemUsable, "i1")}
		}, "left-on-account"},
		{"not for the title", false, false, func(d Dispatch) Settlement {
			return Settlement{Claim: strongClaim(d, "i1"), Reading: complete(late, ItemUsable, "i1"), Unusable: AttemptUnfit}
		}, "unfit"},
		{"without the title's file", false, false, func(d Dispatch) Settlement {
			return Settlement{Claim: strongClaim(d, "i1"), Reading: complete(late, ItemUsable, "i1"), Unusable: AttemptNoFile}
		}, "left-on-account"},
		{"refused, not kept", true, true, receipt(Receipt{Outcome: ReceiptRejected}), "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, clock := newTestStore(t)
			ctx := t.Context()
			j := runningJob(t, s, clock, 1)
			d := dispatchFor(j, "acct-1", hashA)
			d.ReleaseName, d.ReleaseSize, d.Search = search.Name, search.Size, search
			d = must(s.BeginDispatch(ctx, d))
			got := historyOf(t, s, j.TitleKey)
			if a := HistoryAttempts(got); len(a) != 1 || a[0].Result != "pending" || a[0].Name != search.Name || a[0].Size != 5 || a[0].Account != d.ProviderID || a[0].Service != d.ProviderKind {
				t.Fatalf("open add %+v", a)
			}
			if e := got[1]; e.Event != EventSearched || e.Result != "adding" || e.Attempt != d.ID || e.Detail != (HistoryDetail{Found: 12, Why: ChoseNext, Coverage: "tunnel"}) {
				t.Fatalf("search %+v", e)
			}
			started := clock.db
			clock.db = late
			by := leader
			if tc.unkept {
				must(s.RemoveReason(ctx, j.KeepID, must(s.Reasons(ctx, j.KeepID))[0]))
			} else if tc.leader {
				must(s.db.ExecContext(ctx, `UPDATE keep_jobs SET status='parked',lease_until=0 WHERE id=?`, j.ID))
			} else {
				by = inline(renew(t, s, clock, j))
			}
			in := tc.settle(d)
			in.DispatchID = d.ID
			must(s.SettleDispatch(ctx, by, in, park))
			got = historyOf(t, s, j.TitleKey)
			a := HistoryAttempts(got)
			if tc.result == "" {
				if e := got[0]; len(a) != 0 || e.Event != EventSearched || e.Result != "not-sent" || e.Name != search.Name || e.Detail.Coverage != "tunnel" || !e.At.Equal(started) {
					t.Fatalf("an add that never left is told: %+v", got)
				}
				return
			}
			if len(a) != 1 || a[0].Result != tc.result || !a[0].At.Equal(started) || !a[0].EndAt.Equal(late) || a[0].Name != search.Name || a[0].Attempt != d.ID {
				t.Fatalf("%+v", a)
			}
			if !strings.Contains(doc, "`"+tc.result+"`") {
				t.Errorf("the API text says nothing of %q", tc.result)
			}
		})
	}
}

// An add that cannot leave, again and again, stays one row.
func TestHistoryUnsentRepeats(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 1)
	for range 3 {
		clock.db = clock.db.Add(time.Minute)
		j = renew(t, s, clock, must(s.Job(ctx, j.ID)))
		d := dispatchFor(j, "acct-1", hashA)
		d.Search = &HistorySearch{Found: 2, Name: "A", Why: ChoseBest}
		d = must(s.BeginDispatch(ctx, d))
		must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptUnsent}}, func(j Job, _ Settled, _ time.Time) (Job, error) { return j, nil }))
	}
	if e := wantSaid(t, s, j.TitleKey, "kept owner", "searched not-sent")[0]; e.Times != 3 || !e.At.Equal(clock.db) {
		t.Fatalf("%+v", e)
	}
}

// A settlement that fails leaves no event, and one after the keep ended
// leaves one too.
func TestHistoryFollowsItsChange(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	j, d := openAdd(t, s, clock, 1)
	before := historyOf(t, s, j.TitleKey)
	in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}
	_, err := s.SettleDispatch(ctx, inline(j), in, func(Job, Settled, time.Time) (Job, error) { return Job{}, ErrStale })
	if err == nil || len(historyOf(t, s, j.TitleKey)) != len(before) {
		t.Fatal("an event without its change", err)
	}
	k := must(s.Get(ctx, j.KeepID))
	for _, r := range must(s.Reasons(ctx, k.ID)) {
		must(s.RemoveReason(ctx, k.ID, r))
	}
	must(s.SettleDispatch(ctx, leader, in, park))
	got := historyOf(t, s, j.TitleKey)
	if got[0].Event != EventAddEnded {
		t.Fatalf("%q", said(got))
	}
}

func TestHistorySearches(t *testing.T) {
	s, _, clock := newTestStore(t)
	film := core.MovieKey(1)
	must(s.Add(t.Context(), Keep{TitleKey: film}, owner))
	step := func(outcome JobOutcome, h HistorySearch, attempts ...Attempt) {
		t.Helper()
		clock.db = clock.db.Add(6 * time.Hour)
		check(t, s.tx(t.Context(), func(tx *sql.Tx) error {
			return s.WithTx(tx).RecordStep(t.Context(), Job{TitleKey: film}, Job{TitleKey: film, Status: JobParked, Outcome: outcome, Attempts: attempts}, &h, clock.db)
		}))
	}
	for i := range 200 {
		step(JobNoRelease, HistorySearch{Found: i})
	}
	got := wantSaid(t, s, film, "kept owner", "searched no-release")
	if e := got[0]; e.Times != 200 || e.Detail.Found != 199 || !e.At.Equal(clock.db) || !e.FirstAt.Equal(testEpoch.Add(6*time.Hour)) {
		t.Fatalf("%+v", e)
	}
	// Another end, another choice or an event between makes a new row.
	step(JobAddsOff, HistorySearch{Found: 1})
	step(JobAddsOff, HistorySearch{Found: 1, Name: "A"})
	step(JobAddsOff, HistorySearch{Found: 1, Name: "A"}, Attempt{ReleaseID: "r", Outcome: "refused"}, Attempt{ReleaseID: "q", Outcome: "missing"})
	step(JobAddsOff, HistorySearch{Found: 1, Name: "A"})
	got = wantSaid(t, s, film, "kept owner", "searched no-release", "searched adds-off", "searched adds-off", "add-ended refused", "searched adds-off")
	if got[1].Name != "A" || got[2].Times != 2 {
		t.Fatalf("%+v", got[:3])
	}

	// A pick that ends because its file is the one the title was marked with
	// says so, with its name. A search that only passed over such a release does
	// not: what it names is the release it chose.
	pick := Job{TitleKey: film, Reason: ReasonPicked, ResumeRelease: Pick{Version: 1, Source: "i", Release: "r", Content: hashA, Target: "{}", Name: "B", Size: 7}.Encode()}
	ended := pick
	ended.Status, ended.Outcome, ended.Attempts = JobFailed, JobExhausted, []Attempt{{ReleaseID: "r", Outcome: WrongFile, Content: hashA}}
	check(t, s.tx(t.Context(), func(tx *sql.Tx) error {
		return s.WithTx(tx).RecordStep(t.Context(), pick, ended, &HistorySearch{Found: 1, Name: "B"}, clock.db)
	}))
	if a := HistoryAttempts(historyOf(t, s, film)); a[0].Result != WrongFile || a[0].Name != "B" || a[0].Size != 7 {
		t.Fatalf("%+v", a)
	}
	before := len(HistoryAttempts(historyOf(t, s, film)))
	step(JobAddsOff, HistorySearch{Found: 2, Name: "C"}, Attempt{ReleaseID: "r", Outcome: WrongFile, Content: hashA})
	if a := HistoryAttempts(historyOf(t, s, film)); len(a) != before {
		t.Fatalf("%+v", a)
	}

	// Neither does an automatic job whose record names such a release: that is
	// no pick, and what the title's history names is what the search chose.
	auto, waits := pick, ended
	auto.Reason, waits.Reason = "", ""
	waits.Status, waits.Outcome = JobParked, JobAddsOff
	check(t, s.tx(t.Context(), func(tx *sql.Tx) error {
		return s.WithTx(tx).RecordStep(t.Context(), auto, waits, &HistorySearch{Found: 2, Name: "D"}, clock.db)
	}))
	if h := historyOf(t, s, film); len(HistoryAttempts(h)) != before || h[0].Event != EventSearched || h[0].Name != "D" {
		t.Fatalf("%+v", h[0])
	}

	// So does another reason or coverage; and of two hidden names nobody
	// can say that they are one.
	for _, h := range []HistorySearch{{Name: "A", Why: ChoseBest}, {Name: "A", Why: ChoseNext}, {Name: "A", Why: ChoseNext, Coverage: "tunnel"},
		{}, {Name: "https://a.example/1"}, {Name: "https://a.example/2"}} {
		before := len(historyOf(t, s, film))
		step(JobAddsOff, h)
		if got := historyOf(t, s, film); len(got) != before+1 {
			t.Fatalf("%+v is counted on %+v", h, got[0])
		}
	}
}

func TestHistoryLimit(t *testing.T) {
	s, _, clock := newTestStore(t)
	var events []HistoryEvent
	for i := range historyRows + 30 {
		for n := range int64(3) {
			events = append(events, HistoryEvent{Title: core.MovieKey(1 + n), Event: EventLost, Size: int64(i)})
		}
	}
	recordNow(t, s, clock.db, HistoryEvent{Title: core.MovieKey(4), Event: EventLost})
	recordNow(t, s, clock.db, events...)
	if got := historyOf(t, s, core.MovieKey(1)); len(got) != historyRows || got[historyRows-1].Size != 30 {
		t.Fatalf("%d events shown", len(got))
	}
	pruneAll(t, s)
	for n := range int64(3) {
		var rows, oldest int64
		check(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*),MIN(size) FROM keep_history WHERE title_key=?`, int64(core.MovieKey(1+n))).Scan(&rows, &oldest))
		if rows != historyRows || oldest != 30 {
			t.Fatalf("title %d: %d events from %d", n, rows, oldest)
		}
	}
	wantSaid(t, s, core.MovieKey(4), "lost")
}

func TestHistoryPicks(t *testing.T) {
	f := newPickFixture(t)
	f.setJob(t, JobParked, JobNoRelease)
	must(f.svc.Pick(t.Context(), f.manager, f.film.TitleKey, f.token(t, 1)))
	f.setJob(t, JobParked, JobAddsOff)
	check(t, f.svc.ClearPick(t.Context(), f.manager, f.film.TitleKey))
	got := historyOf(t, f.s, f.film.TitleKey)
	for i, kind := range []string{EventPickCleared, EventPicked} {
		if e := got[i]; e.Event != kind || e.Actor != 2 || e.Name != "Film.2029.1080p.WEB.H264-OTHER" {
			t.Fatalf("%+v", e)
		}
	}
	// Who acted is for the owner alone, and the history for managers.
	for _, e := range must(f.svc.TitleHistory(t.Context(), f.manager, f.film.TitleKey)) {
		if e.Actor != 0 {
			t.Fatalf("a manager sees who acted: %+v", e)
		}
	}
	if _, err := f.svc.TitleHistory(t.Context(), actor(3, "sources.view"), f.film.TitleKey); err != ErrForbidden {
		t.Fatal(err)
	}
}

// heldFilms binds films 1..n to a copy each on account fp-a of provider p.
func heldFilms(t *testing.T, s *Store, n int) {
	t.Helper()
	ctx := t.Context()
	for i := 1; i <= n; i++ {
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(i))}, owner))
		h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hash(i), Name: fmt.Sprintf("Film.%d", i), Size: int64(i)}))
		check(t, s.Bind(ctx, Binding{KeepID: k.ID, TitleKey: k.TitleKey, HoldID: h.ID, KeepRevision: k.Revision, Revision: 1, BoundBy: BoundByMatch, FilePath: "f.mkv", FileSize: 1}))
		check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "fp-a", ItemID: fmt.Sprint(i), Status: RoutePresent, Origin: OriginMatched, Selection: Selection{Paths: []string{"f.mkv"}}}))
	}
}

func readAccount(t *testing.T, s *Store, clock *testClock, present ...int) {
	t.Helper()
	items := map[string]ListedCopy{}
	for _, i := range present {
		items[fmt.Sprint(i)] = ListedCopy{Hash: hash(i), Status: RoutePresent}
	}
	clock.db = clock.db.Add(accountInterval)
	check(t, s.CompleteRead(t.Context(), must(s.StartRead(t.Context(), "p", "fp-a")), Listing{Items: items, CanMiss: true, Current: func() bool { return true }}))
}

func TestHistoryLosses(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	useAccounts(t, s, db, map[string]string{"p": "fp-a"})
	heldFilms(t, s, 5)
	all := []int{1, 2, 3, 4, 5}
	readAccount(t, s, clock, all...)
	readAccount(t, s, clock, all[1:]...) // a first miss is no loss
	wantSaid(t, s, core.MovieKey(1), "kept owner")
	readAccount(t, s, clock, all[1:]...)
	readAccount(t, s, clock, all[1:]...) // told once
	got := wantSaid(t, s, core.MovieKey(1), "kept owner", "lost")
	if e := got[0]; e.Name != "Film.1" || e.Account != "p" || e.Size != 1 {
		t.Fatalf("%+v", e)
	}
	// Many copies gone at once freeze the account instead.
	clock.db = clock.db.Add(48 * time.Hour)
	readAccount(t, s, clock, all[1:]...)
	readAccount(t, s, clock, 5)
	readAccount(t, s, clock, 5)
	readAccount(t, s, clock, 5)
	wantSaid(t, s, 0, "account-frozen")
	woken := 0
	stop := s.OnChange(func(context.Context) { woken++ })
	readAccount(t, s, clock, all[1:]...)
	stop()
	if woken == 0 {
		t.Error("nobody is told that the account is not frozen any more")
	}
	wantSaid(t, s, 0, "account-frozen", "account-released seen-again")
	readAccount(t, s, clock, 5)
	readAccount(t, s, clock, 5)
	check(t, Service{Store: s}.ConfirmAccountLoss(ctx, Principal{ID: 3, Owner: true}, "fp-a", setOf(t, s, "fp-a")))
	got = wantSaid(t, s, 0, "account-frozen", "account-released seen-again", "account-frozen", "account-released confirmed")
	if got[0].Actor != 3 || got[0].Account != "p" {
		t.Fatalf("%+v", got[0])
	}
	for _, i := range []int64{2, 3, 4} {
		wantSaid(t, s, core.MovieKey(i), "kept owner", "lost")
	}
	wantSaid(t, s, core.MovieKey(5), "kept owner")
}

// A title is told lost when its own file has no present copy left, and found
// again when it gets one back; a pack's other episodes are not named.
func TestHistoryLossIsTheTitles(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	useAccounts(t, s, db, map[string]string{"p": "fp-a", "q": "fp-b"})
	heldFilms(t, s, 9) // so one loss is no outage
	one, two := core.EpisodeKey(9, 1, 1), core.EpisodeKey(9, 1, 2)
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hash(50), Name: "Show.S01", Size: 9}))
	route := func(provider, fp, item, path string) {
		t.Helper()
		check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: provider, AccountFP: fp, ItemID: item, Status: RoutePresent, Origin: OriginMatched, Selection: Selection{Paths: []string{path}}}))
	}
	for i, e := range []core.RatingKey{one, two} {
		k := must(s.Add(ctx, Keep{TitleKey: e}, owner))
		path := fmt.Sprintf("e%d.mkv", i+1)
		check(t, s.Bind(ctx, Binding{KeepID: k.ID, TitleKey: e, HoldID: h.ID, KeepRevision: k.Revision, Revision: 1, BoundBy: BoundByMatch, FilePath: path, FileSize: 1}))
		route("p", "fp-a", fmt.Sprint(51+i), path)
	}
	route("q", "fp-b", "61", "e2.mkv") // the second episode has two copies
	read := func(provider, fp string, times int, packs ...int) {
		t.Helper()
		items := map[string]ListedCopy{"other": {Hash: hashB, Status: RoutePresent}} // an empty account loses nothing
		if fp == "fp-a" {
			for i := 1; i <= 9; i++ {
				items[fmt.Sprint(i)] = ListedCopy{Hash: hash(i), Status: RoutePresent}
			}
		}
		for _, i := range packs {
			items[fmt.Sprint(i)] = ListedCopy{Hash: hash(50), Status: RoutePresent}
		}
		for range times {
			clock.db = clock.db.Add(accountInterval)
			check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, provider, fp)), Listing{Items: items, CanMiss: true, Current: func() bool { return true }}))
		}
	}
	read("p", "fp-a", 1, 51, 52)
	read("q", "fp-b", 1, 61)
	read("p", "fp-a", 3, 52) // the first episode's item is gone
	if e := wantSaid(t, s, one, "kept owner", "lost")[0]; e.Account != "p" || e.Service != "torbox" || e.Name != "Show.S01" {
		t.Fatalf("%+v", e)
	}
	wantSaid(t, s, two, "kept owner")
	read("p", "fp-a", 3) // the second's too: it has the other account's copy
	wantSaid(t, s, two, "kept owner")
	read("q", "fp-b", 3)
	if e := wantSaid(t, s, two, "kept owner", "lost")[0]; e.Account != "q" {
		t.Fatalf("%+v", e)
	}
	read("p", "fp-a", 2, 51, 52)
	wantSaid(t, s, one, "kept owner", "lost", "found-again")
	wantSaid(t, s, two, "kept owner", "lost", "found-again")
	read("q", "fp-b", 2, 61) // one more copy of what is there
	wantSaid(t, s, two, "kept owner", "lost", "found-again")
}

// Nothing can bring a link, a tracker, a hash, a key or a provider's words
// into a column or out of one: not a writer, nor a row written by another
// version or brought by a backup.
func TestHistoryStoresNoSecrets(t *testing.T) {
	s, db, clock := newTestStore(t)
	names := []string{"magnet:?xt=urn:btih:" + hashA + "&dn=Film", "http://tracker.example/announce?passkey=abc123", "Film.2029.1080p " + hashA,
		"udp://tracker.example:80", "Film user:pass@host.example", "Film.passkey=abc123", "Film.2029.1080p-apikey=abc123", "Film.2029\nauthkey abc123"}
	words := append([]string{"Your account key ABC-123 is not valid!", strings.Repeat("a", 32), "abc123="}, names...)
	n := 0
	for _, x := range words {
		for _, name := range names {
			n++
			title := core.MovieKey(int64(n))
			recordNow(t, s, clock.db, HistoryEvent{Title: title, Event: x, Result: x, Attempt: x, Name: name, Account: x, Service: x, Detail: HistoryDetail{Why: x, Coverage: "tunnel," + x}})
			must(db.ExecContext(t.Context(), `INSERT INTO keep_history(title_key,event,at,first_at,result,attempt,name,account,service,detail) VALUES(?,?,5,5,?,?,?,?,?,?)`,
				int64(title), x, x, x, name, x, x, string(must(json.Marshal(HistoryDetail{Why: x, Coverage: x})))))
		}
	}
	safe := func(what string, fields ...string) {
		t.Helper()
		all := strings.ToLower(strings.Join(fields, "|"))
		for _, x := range []string{"tracker", "passkey", "apikey", "authkey", "example", "://", "btih", hashA, "account key", "abc"} {
			if strings.Contains(all, x) {
				t.Errorf("%s: %q has %q", what, all, x)
			}
		}
	}
	rows := 0
	check(t, s.each(t.Context(), `SELECT event,result,attempt,name,account,service,detail FROM keep_history WHERE at<>5`, func(r *sql.Rows) error {
		var c [7]string
		rows++
		err := r.Scan(&c[0], &c[1], &c[2], &c[3], &c[4], &c[5], &c[6])
		safe("stored", c[:]...)
		return err
	}))
	for i := range n {
		got := historyOf(t, s, core.MovieKey(int64(i+1)))
		if len(got) != 2 {
			t.Fatalf("%+v", got)
		}
		for _, e := range got {
			if safe("shown", e.Event, e.Result, e.Attempt, e.Name, e.Account, e.Service, e.Detail.Why, e.Detail.Coverage); !e.NameHidden || e.Name != HiddenName {
				t.Errorf("the name %q is shown", e.Name)
			}
		}
	}
	if rows != n {
		t.Fatalf("%d of %d", rows, n)
	}
	// Account events are nobody's title.
	recordNow(t, s, clock.db, HistoryEvent{Event: EventAccountFrozen, Account: "p"})
	if got := must(Service{Store: s}.TitleHistory(t.Context(), Principal{ID: 1, Owner: true}, 0)); len(got) != 0 || len(historyOf(t, s, 0)) != 1 {
		t.Fatalf("%+v", got)
	}
}

// Only people read the history. Its table is named in history.go alone,
// and what reads it is called from the title's details in the console and
// nowhere else. A change that breaks this breaks a rule of Keep.
func TestHistoryDecidesNothing(t *testing.T) {
	table := map[string]bool{"internal/keep/history.go": true, "internal/keep/locks.go": true, "internal/catalog/tier_sources.go": true,
		"internal/store/postgres_transfer_objects.go": true}
	readers := map[string]map[string]bool{
		"readTitleEvents": {"internal/keep/history.go": true},
		"TitleHistory":    {"internal/keep/history.go": true, "internal/admin/kept.go": true},
		"HistoryAttempts": {"internal/keep/history.go": true, "internal/admin/kept.go": true},
	}
	seen := map[string]int{}
	root := filepath.Join("..", "..")
	check(t, filepath.WalkDir(filepath.Join(root, "internal"), func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if n.Kind == token.STRING && strings.Contains(n.Value, "keep_history") {
					seen["table"]++
					if !table[rel] {
						t.Errorf("%s names keep_history", rel)
					}
				}
			case *ast.Ident:
				if files := readers[n.Name]; files != nil {
					seen[n.Name]++
					if !files[rel] {
						t.Errorf("%s uses %s", rel, n.Name)
					}
				}
			}
			return true
		})
		return nil
	}))
	if len(seen) != 4 {
		t.Fatalf("the scan found %v", seen)
	}
	// In history.go too only these read the table, for a row of its own or for people.
	reads := map[string]bool{"versionSQL": true, "repeatSearch": true, "unsent": true, "readTitleEvents": true}
	file, err := parser.ParseFile(token.NewFileSet(), "history.go", nil, parser.SkipObjectResolution)
	check(t, err)
	for _, d := range file.Decls {
		f, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && strings.Contains(lit.Value, "FROM keep_history") && strings.Contains(lit.Value, "SELECT") && !reads[f.Name.Name] {
				t.Errorf("%s reads keep_history", f.Name.Name)
			}
			return true
		})
	}
}

// With the table gone, any statement on it fails. Play's record, a healthy
// account reading, the kept-open note, the list and the attention signal
// make none.
func TestHistoryCostsReadersNothing(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	useAccounts(t, s, db, map[string]string{"p": "fp-a"})
	heldFilms(t, s, 3)
	must(s.applied(ctx, "keep", 26))
	must(db.ExecContext(ctx, `DROP TABLE keep_history`))
	for range 3 {
		readAccount(t, s, clock, 1, 2, 3)
	}
	readAccount(t, s, clock, 2, 3) // a first miss
	readAccount(t, s, clock, 1, 2, 3)
	b := must(s.Bindings(ctx, 1))[0]
	for range 2 {
		for _, reason := range []string{"gone", ""} {
			if changed, err := s.RecordOpen(ctx, b.KeepID, b.TitleKey, b.Revision, laterOpen(), reason); err != nil || !changed {
				t.Fatalf("the note %q: %v, %v", reason, changed, err)
			}
		}
	}
	must(s.Page(ctx, 0, 10, Evidence{}))
	must2(s.Attention(ctx))
	// The check itself: a loss does write.
	clock.db = clock.db.Add(48 * time.Hour)
	readAccount(t, s, clock, 1, 2, 3)
	readAccount(t, s, clock, 2, 3)
	clock.db = clock.db.Add(accountInterval)
	if err := s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "fp-a")), Listing{CanMiss: true, Current: func() bool { return true },
		Items: map[string]ListedCopy{"2": {Hash: hash(2), Status: RoutePresent}, "3": {Hash: hash(3), Status: RoutePresent}}}); err == nil {
		t.Fatal("a loss was not recorded")
	}
}

// Before its step an upgrading server works and records nothing.
func TestHistoryBeforeMigration(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	must(db.ExecContext(ctx, `ALTER TABLE keep_history RENAME TO keep_later`))
	must(db.ExecContext(ctx, `UPDATE schema_migrations SET version=926 WHERE component='keep' AND version=26`))
	clock := &testClock{t: testEpoch, db: testEpoch}
	s := clock.store(db)
	j, d := openAdd(t, s, clock, 1)
	must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptUnsent}}, park))
	heldFilms(t, s, 2)
	readAccount(t, s, clock, 2)
	readAccount(t, s, clock, 2)
	pruneAll(t, s)
	if got := historyOf(t, s, j.TitleKey); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	must(s.RemoveReason(ctx, j.KeepID, must(s.Reasons(ctx, j.KeepID))[0]))
	must(db.ExecContext(ctx, `ALTER TABLE keep_later RENAME TO keep_history`))
	must(db.ExecContext(ctx, `UPDATE schema_migrations SET version=26 WHERE component='keep' AND version=926`))
	must(s.Add(ctx, Keep{TitleKey: core.MovieKey(9)}, owner))
	wantSaid(t, s, core.MovieKey(9), "kept owner")
}

// A server of the version before ends a keep and says nothing; a backup
// brings events without their keep. Their history goes all the same, and
// that of kept titles stays.
func TestHistoryOrphans(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	gone, kept := core.MovieKey(1), core.MovieKey(2)
	k := must(s.Add(ctx, Keep{TitleKey: gone}, owner))
	must(s.Add(ctx, Keep{TitleKey: kept}, owner))
	must(db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=?`, k.ID))
	clock.db = clock.db.Add(historyAfter)
	pruneAll(t, s)
	wantSaid(t, s, gone)
	wantSaid(t, s, kept, "kept owner")
}

// A step of the walk is written only by the current leader.
func TestHistoryPruneIsFenced(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	recordNow(t, s, clock.db, HistoryEvent{Title: core.MovieKey(1), Event: EventLost})
	clock.db = clock.db.Add(historyAfter)
	must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,4,'b',0)`))
	if _, _, err := s.AsLeader("a", 3).PruneHistory(ctx, -1); err != ErrNotLeader {
		t.Fatal(err)
	}
	wantSaid(t, s, core.MovieKey(1), "lost")
	pruneAll(t, s.AsLeader("b", 4))
	wantSaid(t, s, core.MovieKey(1))
}

// While two versions run, the older one settles an add the newer one
// started and says nothing: the add is not pending for ever. One the older
// began has its end alone.
func TestHistoryBesideOlderServer(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j, d := openAdd(t, s, clock, 1)
	if a := HistoryAttempts(historyOf(t, s, j.TitleKey)); len(a) != 1 || a[0].Result != "pending" {
		t.Fatalf("%+v", a)
	}
	version := func(from, to int) {
		must(db.ExecContext(ctx, `UPDATE schema_migrations SET version=? WHERE component='keep' AND version=?`, to, from))
	}
	version(26, 926)
	appliedSteps.Delete(appliedStep{weak.Make(db), "keep", 26}) // the older server knows no such step
	must(clock.store(db).SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}, park))
	version(926, 26)
	wantSaid(t, s, j.TitleKey, "kept owner", "add-started")
	if a := HistoryAttempts(historyOf(t, s, j.TitleKey)); len(a) != 1 || a[0].Result != "unknown" {
		t.Fatalf("%+v", a)
	}
	j, d = openAdd(t, s, clock, 2)
	must(db.ExecContext(ctx, `DELETE FROM keep_history WHERE title_key=?`, int64(j.TitleKey)))
	must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}, park))
	if a := HistoryAttempts(historyOf(t, s, j.TitleKey)); len(a) != 1 || a[0].Result != "refused" {
		t.Fatalf("%+v", a)
	}
}

// A backup carries the history to either database, and what is written
// after the restore is newer than what came with it.
func TestHistoryRestore(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	film := core.MovieKey(1)
	k := must(s.Add(ctx, Keep{TitleKey: film}, owner))
	must(db.ExecContext(ctx, `INSERT INTO keep_history(id,title_key,event,at,first_at,detail) VALUES(500,?,'lost',5,5,'{"found":2}')`, int64(film)))
	var dump bytes.Buffer
	check(t, store.ExportLogical(ctx, db, &dump))
	lite := must(store.Open(ctx, t.TempDir()))
	defer lite.Close()
	for _, target := range []*sql.DB{lite, store.OpenTest(t)} {
		check(t, store.ImportLogical(ctx, target, bytes.NewReader(dump.Bytes())))
		restored := (&testClock{t: testEpoch, db: testEpoch}).store(target)
		if got := wantSaid(t, restored, film, "kept owner", "lost"); got[0].Detail.Found != 2 {
			t.Fatalf("%+v", got)
		}
		pruneAll(t, restored)
		must(restored.RemoveReason(ctx, k.ID, owner))
		wantSaid(t, restored, film, "kept owner", "lost", "stopped")
	}
}

// A kind, a result and a detail from a later version are passed on.
func TestHistoryLaterVersion(t *testing.T) {
	s, db, _ := newTestStore(t)
	film := core.MovieKey(1)
	must(db.ExecContext(t.Context(), `INSERT INTO keep_history(title_key,event,at,first_at,result,detail) VALUES(?,'repaired',5,5,'half','{"parts":[1],"found":3,"repairedBy":"swap","note":"Not a code!"}'),(?,'replaced',6,6,'','[1]')`, int64(film), int64(film)))
	got := wantSaid(t, s, film, "repaired half", "replaced")
	if got[1].Detail.Found != 3 || !maps.Equal(got[1].Later, map[string]string{"repairedBy": "swap"}) || len(HistoryAttempts(got)) != 0 {
		t.Fatalf("%+v", got)
	}
}

// The walk goes on by title, a step bounded in what it looks at and what it
// removes, and a title larger than a step is finished before the next.
func TestHistoryPruneSteps(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	insertHistory(t, db, 3*historyPrune/10, 10) // unkept and old: all go
	insertHistory(t, db, 2, 2*historyPrune+7)
	last := int64(-1)
	for after, more := core.RatingKey(-1), true; more; {
		var before, left int
		count := func(n *int) {
			check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_history`).Scan(n))
		}
		count(&before)
		var err error
		after, more, err = s.PruneHistory(ctx, after)
		check(t, err)
		if count(&left); before-left > historyPrune || int64(after) < last {
			t.Fatalf("a step removed %d, after %d then %d", before-left, last, after)
		}
		if last = int64(after); !more && left != 0 {
			t.Fatalf("%d are left", left)
		}
	}
}

// A candidate review goes with the walk 14 days after it was made, for a
// title with a history or without, and the title is then one that was never
// reviewed.
func TestHistoryPrunesReviews(t *testing.T) {
	ctx := t.Context()
	f := newReviewFixture(t)
	owns := Principal{Owner: true, ID: 1}
	key := f.film.TitleKey
	review := func() {
		t.Helper()
		must(f.svc.SearchCandidates(ctx, owns, key))
	}
	state := func(when, want string) {
		t.Helper()
		pruneAll(t, f.s)
		got := must(f.s.candidates(ctx, key, ""))
		at := must(f.s.reviewedAt(ctx, ""))
		if got.State != want || (len(at) == 0) != (want == CandidatesNone) || got.SearchedAt.IsZero() != (want == CandidatesNone) {
			t.Fatalf("%s: %+v, reviewed %v", when, got, at)
		}
	}
	review()
	start := f.clock.db
	f.clock.db = start.Add(reviewAfter - time.Millisecond)
	state("a moment before", CandidatesExpired)
	f.clock.db = start.Add(reviewAfter)
	state("after 14 days", CandidatesNone)
	review()
	state("reviewed again", CandidatesReady)

	// Many old ones go in steps; none of the titles has a history.
	const old = 2*reviewPrune + 7
	must(f.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO keep_titles(id,title_key,created_at,updated_at) SELECT i+1000,i+CAST(? AS BIGINT),0,0 FROM n`, old, int64(core.MovieKey(5000))))
	must(f.db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) SELECT id,title_key FROM keep_titles WHERE id>1000`))
	must(f.db.ExecContext(ctx, `INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates) SELECT id,title_key,1,1,'',1,'{}' FROM keep_titles WHERE id>1000`))
	steps, left := 0, old+1
	for after, more := core.RatingKey(-1), true; more; steps++ {
		var err error
		after, more, err = f.s.PruneHistory(ctx, after)
		check(t, err)
		before := left
		check(t, f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_candidates`).Scan(&left))
		if before-left > reviewPrune {
			t.Fatalf("a step removed %d", before-left)
		}
	}
	if left != 1 || steps != 3 {
		t.Errorf("%d reviews left after %d steps", left, steps)
	}
	state("the new one stays", CandidatesReady)
}

// insertHistory writes per rows for each of titles titles in one statement.
func insertHistory(t *testing.T, db *sql.DB, titles, per int) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `WITH RECURSIVE a(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM a WHERE n<?),b(m) AS (SELECT 1 UNION ALL SELECT m+1 FROM b WHERE m<?)
 INSERT INTO keep_history(title_key,event,at,first_at,name) SELECT n+CAST(? AS BIGINT),'searched',m,m,'Some.Film.2029.1080p.WEB.H264-GROUP' FROM b,a`,
		titles, per, int64(core.MovieKey(1))-1)
	check(t, err)
}

// At 20,000 titles with ten events each, every statement that runs with a
// change, with a title's page or in the walk is found by an index.
func TestHistoryPlans(t *testing.T) {
	_, db, _ := newTestStore(t)
	insertHistory(t, db, 20_000, 10)
	historyPlans(t, db)
}

func historyPlans(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	if store.DialectOf(db) == store.Postgres {
		must(db.ExecContext(ctx, `VACUUM (ANALYZE, PARALLEL 0) keep_history`))
	} else {
		must(db.ExecContext(ctx, `ANALYZE keep_history`))
	}
	key := int64(core.MovieKey(77))
	for _, q := range []struct {
		name, query string
		args        []any
	}{
		{"newest", `SELECT id FROM keep_history WHERE title_key=? ORDER BY id DESC LIMIT 1`, []any{key}},
		{"unsent", `DELETE FROM keep_history WHERE title_key=? AND attempt=? AND event=?`, []any{key, "a", "b"}},
		{"prune's end", pruneEndSQL, []any{key, historyPrune - 1}},
		{"prune", pruneSQL, []any{key, key + 500, historyRows, int64(5), historyPrune}},
		{"prune one", pruneSQL, []any{key, key + 1, historyRows, int64(5), historyPrune}},
	} {
		plan := explain(t, db, q.query, q.args)
		// Reading a small table once to delete thousands of IDs is right;
		// asking the rules again for each row is not.
		scans := !strings.HasPrefix(q.name, "prune") && strings.Contains(plan, "Seq Scan on keep_history")
		if !strings.Contains(plan, "keep_history_title") || scans || strings.Contains(plan, "Nested Loop Semi Join") || strings.Contains(plan, "SCAN keep_history\n") {
			t.Errorf("%s: %s", q.name, plan)
		}
	}
}

// Two transactions that record for the same titles in opposite order
// never wait for each other's history rows.
func TestHistoryWaitsForNoLock(t *testing.T) {
	s, db, clock := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("SQLite has one writer")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	insertHistory(t, db, 2, historyRows)
	one, two := HistoryEvent{Title: core.MovieKey(1), Event: EventLost}, HistoryEvent{Title: core.MovieKey(2), Event: EventLost}
	a, b := must(db.BeginTx(ctx, nil)), must(db.BeginTx(ctx, nil))
	defer a.Rollback()
	defer b.Rollback()
	check(t, s.WithTx(a).record(ctx, clock.db, one))
	check(t, s.WithTx(b).record(ctx, clock.db, two))
	check(t, s.WithTx(a).record(ctx, clock.db, two))
	check(t, s.WithTx(b).record(ctx, clock.db, one))
	check(t, a.Commit())
	check(t, b.Commit())
}

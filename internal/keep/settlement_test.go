package keep

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Backoff starts at 30 s and doubles at each step until 30 min; each step
// waits between three and five quarters of its base, never outside 30 s and
// 30 min, and jitter picks the point between them.
func TestBackoffTable(t *testing.T) {
	s := time.Second
	for _, tc := range []struct {
		elapsed   time.Duration
		low, high time.Duration
	}{
		{0, 30 * s, 37500 * time.Millisecond},
		{29999 * time.Millisecond, 30 * s, 37500 * time.Millisecond},
		{30 * s, 45 * s, 75 * s},
		{89999 * time.Millisecond, 45 * s, 75 * s},
		{90 * s, 90 * s, 150 * s},
		{210 * s, 180 * s, 300 * s},
		{450 * s, 360 * s, 600 * s},
		{930 * s, 720 * s, 1200 * s},
		{1889 * s, 720 * s, 1200 * s},
		{1890 * s, 1440 * s, 1800 * s},
		{3 * time.Hour, 1440 * s, 1800 * s},
	} {
		if got := Backoff(tc.elapsed, 0); got != tc.low {
			t.Errorf("Backoff(%v, 0) = %v, want %v", tc.elapsed, got, tc.low)
		}
		if got := Backoff(tc.elapsed, 1); got != tc.high {
			t.Errorf("Backoff(%v, 1) = %v, want %v", tc.elapsed, got, tc.high)
		}
	}
	if DownloadRecheck != 5*time.Minute {
		t.Fatal(DownloadRecheck)
	}
	// A download is looked at soon and never forgotten, but nothing asks for a whole list
	// before five minutes, whatever began it and however long ago.
	for _, tc := range []struct {
		elapsed   time.Duration
		low, high time.Duration // asked for by its id
		list      time.Duration // the lowest of any other look
	}{
		{0, 30 * s, 37500 * time.Millisecond, 300 * s},
		{40 * s, 45 * s, 75 * s, 300 * s},
		{2 * time.Minute, 90 * s, 150 * s, 300 * s},
		{5 * time.Minute, 180 * s, 300 * s, 300 * s},
		{8 * time.Minute, 360 * s, 600 * s, 360 * s},
		{30 * time.Hour, 360 * s, 600 * s, 360 * s},
	} {
		if low, high, list := FollowDelay(tc.elapsed, 0, true), FollowDelay(tc.elapsed, 1, true), FollowDelay(tc.elapsed, 0, false); low != tc.low || high != tc.high || list != tc.list {
			t.Errorf("FollowDelay(%v) from %v to %v, %v with a list; want %v, %v and %v", tc.elapsed, low, high, list, tc.low, tc.high, tc.list)
		}
	}
	// Whoever waits for a slot asks again within seconds, however long that goes on.
	for _, tc := range []struct{ elapsed, low, high time.Duration }{
		{0, 3 * s, 4 * s}, {8 * s, 6 * s, 8 * s}, {15 * s, 11250 * time.Millisecond, 15 * s}, {3 * time.Hour, 11250 * time.Millisecond, 15 * s},
	} {
		if low, high := SlotWait(tc.elapsed, 0), SlotWait(tc.elapsed, 1); low != tc.low || high != tc.high {
			t.Errorf("SlotWait(%v) from %v to %v, want %v and %v", tc.elapsed, low, high, tc.low, tc.high)
		}
	}
}

// A legacy publication of an add (Publish with OriginAdded) charges the
// job once: adds and tried up by one, an "added" attempt, and exactly one
// new revision. Settlement must leave this path as it is.
func TestLegacyPublishUnchanged(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	check(t, s.Publish(ctx, j, Hold{Protocol: "torrent", ContentKey: hashA, ReleaseID: "rel"},
		Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Status: RoutePresent, Origin: OriginAdded}, Binding{BoundBy: BoundByAdd}))
	got := must(s.Job(ctx, j.ID))
	if got.Revision != j.Revision+1 || got.Adds != 1 || got.Tried != 1 || len(got.Attempts) != 1 || got.Attempts[0] != (Attempt{ReleaseID: "rel", Outcome: "added", Content: hashA}) {
		t.Fatalf("job %+v", got)
	}
	if b := must(s.Bindings(ctx, k.ID))[0]; b.HoldID == 0 || b.BoundBy != BoundByAdd {
		t.Fatalf("binding %+v", b)
	}
}

// A release is spent for a job by the provider's answer (refused, failed),
// by a miss of an add that was seen on the account (not-arrived), by its
// account leaving the configuration (no-account), or by its third
// unconfirmed miss, however many search notes come between them. Other
// releases' records never count.
func TestSpentReleases(t *testing.T) {
	miss := Attempt{ReleaseID: "r", Outcome: "unconfirmed-miss"}
	note := Attempt{ReleaseID: "r", Outcome: "not held"}
	other := Attempt{ReleaseID: "o", Outcome: "unconfirmed-miss"}
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		spent    bool
	}{
		{"none", nil, false},
		{"sent", []Attempt{{ReleaseID: "r", Outcome: "sent"}}, false},
		{"one unconfirmed miss", []Attempt{miss}, false},
		{"two unconfirmed misses", []Attempt{miss, note, miss}, false},
		{"three unconfirmed misses", []Attempt{miss, miss, miss}, true},
		{"three unconfirmed misses between notes", []Attempt{miss, note, miss, note, miss, note}, true},
		{"other releases' misses", []Attempt{other, other, other, miss, miss}, false},
		{"not arrived", []Attempt{{ReleaseID: "r", Outcome: "not-arrived"}}, true},
		{"no account", []Attempt{{ReleaseID: "r", Outcome: "no-account"}}, true},
		{"refused", []Attempt{{ReleaseID: "r", Outcome: "refused"}}, true},
		{"failed after a miss", []Attempt{miss, {ReleaseID: "r", Outcome: "failed"}}, true},
		{"account full", []Attempt{{ReleaseID: "r", Outcome: "account-full"}}, false},
		{"the content under another id", []Attempt{{ReleaseID: "o", Outcome: "failed", Content: hashA}}, true},
		{"its id with another content", []Attempt{{ReleaseID: "r", Outcome: "failed", Content: hashB}}, false},
		{"misses of the content under other ids", []Attempt{miss, {ReleaseID: "o", Outcome: miss.Outcome, Content: hashA}, {ReleaseID: "p", Outcome: miss.Outcome, Content: hashA}}, true},
	} {
		if got := Spent(tc.attempts, "r", hashA); got != tc.spent {
			t.Errorf("%s: spent %v, want %v", tc.name, got, tc.spent)
		}
	}
}

// The resend gate is the latest the request can have left plus the send
// window and DispatchReadAfter: inline SentBy when known; otherwise (after a
// restart, which loses SentBy) authorization plus DispatchSendBound. An add
// authorized at 0 and sent at +45 s: a proven miss read at +240 s waits
// whether or not SentBy is known; one read at +285 s qualifies.
func TestResendGate(t *testing.T) {
	at0 := time.UnixMilli(1_900_000_000_000)
	d := Dispatch{State: DispatchAuthorized, AuthorizedAt: at0, ReadAt: at0.Add(DispatchReadAfter)}
	s := time.Second
	for _, tc := range []struct {
		name   string
		sentBy time.Duration // 0: not known
		read   time.Duration
		closes bool
	}{
		{"inline, sent at +45 s, read at +240 s", 45 * s, 240 * s, false},
		{"inline, sent at +45 s, read at +285 s", 45 * s, 285 * s, true},
		{"inline, sent at +5 s, read at +245 s", 5 * s, 245 * s, true},
		{"inline, SentBy 10 s before authorization, read at +230 s", -10 * s, 230 * s, false},
		{"inline, SentBy 10 s before authorization, read at +240 s", -10 * s, 240 * s, true},
		{"restart, read at +240 s", 0, 240 * s, false},
		{"restart, read at +284.999 s", 0, 285*s - time.Millisecond, false},
		{"restart, read at +285 s", 0, 285 * s, true},
	} {
		in := Settlement{Reading: Reading{State: ReadLookup, At: at0.Add(tc.read), Item: ItemAbsent, Proven: true}}
		if tc.sentBy != 0 {
			in.SentBy = at0.Add(tc.sentBy)
		}
		dec, _ := settleRules(d, in, at0.Add(tc.read), tc.sentBy == 0, true)
		if got := dec.Action == DispatchClose; got != tc.closes {
			t.Errorf("%s: %+v, want close %v", tc.name, dec, tc.closes)
		}
		if !tc.closes && dec.Action == DispatchWait && !dec.ReadAt.Equal(fromMS(resendGate(d, in))) {
			t.Errorf("%s: waits until %v, want the gate %v", tc.name, dec.ReadAt, fromMS(resendGate(d, in)))
		}
	}
}

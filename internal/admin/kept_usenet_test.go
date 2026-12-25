package admin

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// A copy from Usenet that is asked for again says why and when, and is no copy
// until then. One that is Ready has only its place.
func TestKeptRowOfAnUnconfirmedCopy(t *testing.T) {
	seen := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	next := seen.Add(time.Hour)
	row := keep.TitleRow{Binding: keep.Binding{HoldID: 1, FilePath: "f.mkv"}, Hold: keep.Hold{Name: "Harbour.1080p", Protocol: keep.UsenetProtocol},
		Routes: []keep.Route{{ProviderID: keep.UsenetProvider, Status: keep.RoutePresent, Origin: keep.OriginServed, SeenAt: seen, Selection: keep.Selection{Paths: []string{"f.mkv"}}}},
		NZB:    &keep.NZBCopy{CheckedAt: seen, Next: next, Why: keep.NZBWhyMissing}}
	accounts := map[string][2]string{keep.UsenetProvider: {"", "Usenet"}}
	for _, tc := range []struct {
		state  keep.State
		places int
		waits  bool
	}{{keep.State{Kind: keep.Ready}, 1, false}, {keep.State{Kind: keep.NotHeld, Detail: keep.Unconfirmed}, 0, true}} {
		row.State = tc.state
		out := keptRow(row, true, accounts)
		check, waits := out["check"].(map[string]any)
		if len(out["places"].([]any)) != tc.places || waits != tc.waits || (out["nextAt"] == next) != tc.waits || waits && (check["reason"] != "articles-missing" || check["at"] != seen) || out["confirmedAt"] != seen {
			t.Errorf("%s: %v", tc.state, out)
		}
	}
	row.NZB = &keep.NZBCopy{CheckedAt: seen, Why: keep.NZBWhyProviders}
	if out := keptRow(row, false, accounts); out["nextAt"] != nil || out["check"].(map[string]any)["reason"] != "providers-changed" {
		t.Errorf("other providers: %v", out)
	}
	// One that nobody could prove is Ready on its providers, and says so.
	row.State, row.NZB = keep.State{Kind: keep.Ready}, &keep.NZBCopy{CheckedAt: seen, Next: next, Why: keep.NZBWhyUnproven}
	out := keptRow(row, false, accounts)
	if check, _ := out["check"].(map[string]any); check["reason"] != "unproven" || check["at"] != seen || out["nextAt"] != nil || len(out["places"].([]any)) != 1 {
		t.Errorf("not proven: %v", out)
	}
}

// A title that looks once more for a source that was missing says so, and when.
func TestKeptRowOfALookForASource(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	had := keep.WithAgainAt("", at.Add(-time.Hour)) // a download after it is no look for a source
	for _, tc := range []struct {
		record  string
		outcome keep.JobOutcome
		again   bool
	}{{"", keep.JobNoRelease, false}, {keep.WithAgainAt("", at), keep.JobNoRelease, true}, {had, keep.JobDownloading, false}, {had, keep.JobNoRelease, false}} {
		j, again := &keep.Job{Status: keep.JobParked, Outcome: tc.outcome, WaitUntil: at, ResumeRelease: tc.record}, tc.again
		row := keep.TitleRow{State: keep.State{Kind: keep.NotHeld, Detail: keep.Looking}, Active: j}
		out := keptRow(row, true, nil)
		if job := out["job"].(map[string]any); (out["nextAt"] == at) != (again || tc.outcome == keep.JobDownloading) || (job["sourceMissing"] == true) != again {
			t.Errorf("%+v: %v", tc, out)
		}
	}
}

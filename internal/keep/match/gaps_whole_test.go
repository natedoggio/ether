package match

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// walkOnce runs one runner walk over j, due whatever it waited for, and returns the
// stored job. A second title ends the walk.
func walkOnce(t *testing.T, s *Sources, j keep.Job) keep.Job {
	t.Helper()
	ctx := t.Context()
	got := must(s.Store.Job(ctx, j.ID))
	got.RetryAt, got.WaitUntil = time.Time{}, time.Time{}
	check(t, func() error { _, err := s.Store.UpdateJob(ctx, got); return err }())
	walk, stop := context.WithCancel(ctx)
	defer stop()
	s.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		if key != episode.Key {
			stop()
			return nil, context.Canceled
		}
		return &episode, nil
	}
	c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
	runner.Runner{Store: s.Store, Cluster: c, Enabled: func() bool { return true }, NewPass: s.LeaderPass}.Run(walk)
	return must(s.Store.Job(ctx, j.ID))
}

// A pass that found something to try leaves its job as after a whole search, whatever
// source is missing: the same state, cursor, pick and history of attempts. Only the next
// look can be a source's, once.
func TestGoesOnAsAfterAWholeSearch(t *testing.T) {
	many := make([]core.Release, maxCandidates+2)
	for i := range many {
		r := pack
		r.ID = fmt.Sprint(i)
		r.InfoHash = fmt.Sprintf("%040x", i+1)
		many[i] = r
	}
	one := []core.Release{pack}
	for _, tc := range []struct {
		name    string
		rows    []core.Release
		picked  bool
		missing bool // the vault cannot read back a matched copy
		held    bool
		failing bool // the candidate past the cursor is held but unreadable
		unread  bool // the account list cannot be read
		reread  bool // the vault loses the matched copy after the match
		details bool // every candidate is held with other files, past the detail budget
		changes bool // the second search has a release less, before the cursor
	}{
		{name: "cursor", rows: many},
		{name: "changed cursor", rows: many, changes: true},
		{name: "failed read", rows: many, failing: true},
		{name: "unreadable account", rows: one, unread: true},
		{name: "picked, unreadable account", rows: one, picked: true, unread: true},
		{name: "missing payload", rows: one, held: true, missing: true},
		{name: "readback missing", rows: one, held: true, reread: true},
		{name: "detail budget", rows: many, details: true},
		{name: "nothing held", rows: one},
		{name: "picked, not held", rows: one, picked: true},
		{name: "held", rows: one, held: true},
	} {
		run := func(t *testing.T, gap error) (told []string) {
			s, j := fixture(t)
			must(s.Store.AddJob(t.Context(), keep.Job{KeepID: must(s.Store.Add(t.Context(), keep.Keep{TitleKey: core.EpisodeKey(2, 1, 3), Profile: "HD"}, keep.Reason{Reason: "owner"})).ID, Kind: keep.JobAdd}))
			if tc.held {
				s.Inventories = func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "a", State: debrid.ObservedFinished}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return []debrid.KeepFile{file(member)}, nil
					}}}
				}
			}
			if tc.failing {
				s.Inventories = func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{many[maxCandidates].InfoHash: {{ID: "a", State: debrid.ObservedFinished}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return nil, core.ErrSourceUnavailable
					}}}
				}
			}
			if tc.unread {
				s.Inventories = func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "p", Err: debrid.ErrListIncomplete}}
				}
			}
			if tc.missing {
				s.Vault = missingPayload{s.Vault}
			}
			if tc.reread {
				s.Vault = readbackMissing{s.Vault.(vault.ReplicaStore)}
			}
			if tc.details {
				items := map[string][]debrid.KeepItem{}
				for i, r := range many[:maxDetails+4] {
					items[r.InfoHash] = []debrid.KeepItem{{ID: fmt.Sprint("x", i), State: debrid.ObservedFinished}}
				}
				s.Inventories = func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: items, Files: func(ctx context.Context, _, _ string) ([]debrid.KeepFile, error) {
						if err := debrid.SpendKeepRequest(ctx); err != nil {
							return nil, err
						}
						return []debrid.KeepFile{file("Other.S05E05.mkv")}, nil
					}}}
				}
			}
			if tc.picked {
				got := must(s.Store.Job(t.Context(), j.ID))
				got.Reason, got.Status, got.ResumeRelease = keep.ReasonPicked, keep.JobParked, pickOf(pack).encode()
				j = must(s.Store.UpdateJob(t.Context(), got))
			}
			for pass := range 4 {
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					if tc.changes && pass > 0 {
						return tc.rows[1:], gap
					}
					return tc.rows, gap
				}
				got := walkOnce(t, &s, j)
				var outcomes []string
				for _, a := range got.Attempts {
					outcomes = append(outcomes, a.ReleaseID+" "+a.Outcome)
				}
				var m map[string]any
				if got.ResumeRelease != "" {
					check(t, json.Unmarshal([]byte(got.ResumeRelease), &m))
					delete(m, "again")
					delete(m, "searched") // a time, too
				}
				told = append(told, fmt.Sprintf("%s %s %q %v %q", got.Status, got.Outcome, got.Reason, m, outcomes))
				if got.Status == keep.JobDone {
					break
				}
			}
			return told
		}
		t.Run(tc.name, func(t *testing.T) {
			whole := run(t, nil)
			for name, gap := range map[string]error{
				"share": &core.KeepGapError{Until: time.Now().Add(20 * time.Hour), Err: core.ErrSourceUnavailable},
				"pause": &core.KeepGapError{Until: time.Now().Add(time.Hour), Err: core.ErrSourceUnavailable},
				"error": core.ErrSourceUnavailable,
			} {
				if got := run(t, gap); !slices.Equal(got, whole) {
					t.Errorf("%s:\n%q\nafter a whole search:\n%q", name, got, whole)
				}
			}
		})
	}
}

// readbackMissing serves the vault inside the match and loses the copy
// when the decision is read back for publication.
type readbackMissing struct{ vault.ReplicaStore }

func (readbackMissing) ReadFrame(context.Context, vault.Key) ([]byte, error) {
	return nil, vault.ErrPayloadMissing
}

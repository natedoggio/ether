package match

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// Every search that answered says what it found and which release it chose
// and why, whatever the pass then does; a search that failed says nothing.
func TestSearchIsTold(t *testing.T) {
	named := func(n int) []core.Release {
		rows := rankedRows(n)
		for i := range rows {
			rows[i].Name, rows[i].Size = fmt.Sprintf("Release.%d", i), int64(100+i)
		}
		return rows
	}
	for _, tc := range []struct {
		name  string
		setup func(s *Sources, j *keep.Job)
		want  *keep.HistorySearch
	}{
		{"adds off", func(*Sources, *keep.Job) {}, &keep.HistorySearch{Found: 3, Name: "Release.0", Size: 100, Why: keep.ChoseBest}},
		{"the first was refused", func(_ *Sources, j *keep.Job) {
			j.Attempts = []keep.Attempt{{ReleaseID: "r000", Outcome: "refused"}}
		}, &keep.HistorySearch{Found: 3, Name: "Release.1", Size: 101, Why: keep.ChoseNext}},
		{"held", func(s *Sources, _ *keep.Job) { heldItems(s, rankedHash(2)) }, &keep.HistorySearch{Found: 3, Name: "Release.2", Size: 102, Why: keep.ChoseHeld}},
		{"picked", func(_ *Sources, j *keep.Job) {
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(named(3)[1]).encode()
		}, &keep.HistorySearch{Found: 3, Name: "Release.1", Size: 101, Why: keep.ChosePicked}},
		{"some not asked", func(s *Sources, _ *keep.Job) {
			s.Search = func(ctx context.Context, _ *core.Title, _ core.KeepAsker) ([]core.Release, error) {
				core.NoteKeepPolicy(ctx, core.KeepCoverageTunnel)
				return named(3), nil
			}
		}, &keep.HistorySearch{Found: 3, Name: "Release.0", Size: 100, Why: keep.ChoseBest, Coverage: "tunnel"}},
		{"nothing found", func(s *Sources, _ *keep.Job) {
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return nil, nil }
		}, &keep.HistorySearch{}},
		{"some did not answer", func(s *Sources, _ *keep.Job) {
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return named(1), core.ErrSourceUnavailable
			}
		}, &keep.HistorySearch{Found: 1, Name: "Release.0", Size: 100, Why: keep.ChoseBest, Missing: true}},
		{"some were not asked yet", func(s *Sources, _ *keep.Job) {
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return named(1), &core.KeepGapError{Until: executionTime.Add(time.Second), Near: true, Err: core.ErrSourceUnavailable}
			}
		}, nil},
		{"some were not asked yet, but an account has one", func(s *Sources, _ *keep.Job) {
			heldItems(s, rankedHash(0))
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return named(1), &core.KeepGapError{Until: executionTime.Add(time.Second), Near: true, Err: core.ErrSourceUnavailable}
			}
		}, &keep.HistorySearch{Found: 1, Name: "Release.0", Size: 100, Why: keep.ChoseHeld, Missing: true}},
		{"all of it refused", func(s *Sources, j *keep.Job) {
			j.Attempts = []keep.Attempt{{ReleaseID: "r000", Outcome: "refused"}}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return named(1), core.ErrSourceUnavailable
			}
		}, &keep.HistorySearch{Found: 1, Missing: true}},
		{"some did not answer, and the others have nothing", func(s *Sources, _ *keep.Job) {
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return nil, core.ErrSourceUnavailable
			}
		}, &keep.HistorySearch{Missing: true}},
		{"failed", func(s *Sources, _ *keep.Job) {
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return named(1), errors.New("store")
			}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return named(3), nil }
			s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
			}
			tc.setup(&s, &j)
			r := s.NewPass().Run(t.Context(), j)
			if r.Release != nil {
				defer r.Release()
			}
			if (r.Search == nil) != (tc.want == nil) || r.Search != nil && *r.Search != *tc.want {
				t.Fatalf("told %+v, want %+v", r.Search, tc.want)
			}
		})
	}
}

// An add tells the search that chose it once, with the add's start.
func TestAddTellsItsSearch(t *testing.T) {
	s, j := execution(t)
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, nil
	}
	r := s.NewPass().Run(t.Context(), j)
	if r.Search != nil {
		t.Fatal("the search would be told twice")
	}
	settle(t, s, j, r)
	events := must(keep.Service{Store: s.Store}.TitleHistory(t.Context(), keep.Principal{ID: 1, Owner: true}, j.TitleKey))
	want := []string{keep.EventAddEnded, keep.EventAddStarted, keep.EventSearched, keep.EventKept}
	if len(events) != len(want) {
		t.Fatalf("%+v", events)
	}
	for i, e := range events {
		if e.Event != want[i] {
			t.Fatalf("%d: %+v", i, e)
		}
	}
	if events[0].Result != "refused" || events[1].Detail.Why != keep.ChoseBest || events[2].Detail.Found != 3 {
		t.Fatalf("%+v", events)
	}
}

// The API's text has the results a search can end with, and no other: each
// is reached by the runner with the matcher's own step.
func TestSearchResultsAreExplained(t *testing.T) {
	doc := string(must(os.ReadFile(filepath.Join("..", "..", "..", "docs", "admin-api.md"))))
	_, doc, _ = strings.Cut(doc, "The `result` of a search:")
	doc, _, _ = strings.Cut(doc, "`search` is there once")
	explained := map[string]bool{}
	for line := range strings.Lines(doc) {
		words, _, _ := strings.Cut(strings.TrimPrefix(line, "|"), "|")
		for _, m := range regexp.MustCompile("`([a-z-]+)`").FindAllStringSubmatch(words, -1) {
			explained[m[1]] = m[1] != "result"
		}
	}
	delete(explained, "result")
	if !explained[keep.NoneBetter] {
		t.Error("the text does not have what an upgrade's search ends with")
	}
	delete(explained, keep.NoneBetter) // TestUpgradeTries has it

	answer := func(authorized bool, r debrid.KeepReceipt, err error) func(*testing.T, *Sources, *keep.Job) {
		return func(_ *testing.T, s *Sources, _ *keep.Job) {
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if authorized {
					if err := authorize(ctx, id, q); err != nil {
						return debrid.KeepReceipt{}, err // the test has its answer and stopped the runner
					}
				}
				return r, err
			}
		}
	}
	item := func(i debrid.KeepItem, err error) func(*testing.T, *Sources, *keep.Job) {
		return func(_ *testing.T, s *Sources, _ *keep.Job) {
			a := s.Inventories(context.Background())[0]
			a.Items = map[string][]debrid.KeepItem{rankedHash(0): {i}}
			if err != nil {
				a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, err }
			}
			a.Refresh = func(context.Context) debrid.KeepInventory { return a }
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
		}
	}
	cases := map[string]func(*testing.T, *Sources, *keep.Job){
		"matched":  item(debrid.KeepItem{ID: "item", State: debrid.ObservedFinished}, nil),
		"adding":   answer(true, debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, nil),
		"not-sent": answer(true, debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepDenied),
		"no-release": func(_ *testing.T, s *Sources, _ *keep.Job) {
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return nil, nil }
		},
		"exhausted": func(_ *testing.T, _ *Sources, j *keep.Job) {
			for _, r := range rankedRows(3) {
				j.Attempts = append(j.Attempts, keep.Attempt{ReleaseID: r.ID, Outcome: "refused"})
			}
		},
		"adds-off":     answer(false, debrid.KeepReceipt{}, debrid.ErrKeepAddsOff),
		"awaiting-add": func(_ *testing.T, s *Sources, _ *keep.Job) { s.Add = nil },
		"downloading":  item(debrid.KeepItem{ID: "queued", State: debrid.ObservedTransfer}, nil),
		"waiting":      answer(false, debrid.KeepReceipt{}, core.ErrDownloadLimit),
		"waited-too-long": func(t *testing.T, s *Sources, j *keep.Job) {
			answer(false, debrid.KeepReceipt{}, core.ErrDownloadLimit)(t, s, j)
			j.Outcome, j.WaitProviderID, j.WaitAccountFP, j.FlagAt = keep.JobWaiting, "one", "account", executionTime.Add(-time.Hour)
		},
		"account-unreadable": item(debrid.KeepItem{ID: "item", State: debrid.ObservedFinished}, errors.New("detail unavailable")),
		// The one release is passed over for now.
		"selection-stopped": func(_ *testing.T, s *Sources, j *keep.Job) {
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
			j.Attempts = []keep.Attempt{keep.HeldNote("r000", rankedHash(0), executionTime.Add(time.Hour))}
		},
	}
	if want, got := slices.Sorted(maps.Keys(explained)), slices.Sorted(maps.Keys(cases)); !slices.Equal(got, want) {
		t.Fatalf("reached %q, explained %q", got, want)
	}
	for want, setup := range cases {
		t.Run(want, func(t *testing.T) {
			s, j := execution(t)
			answer(false, debrid.KeepReceipt{}, debrid.ErrKeepAddsOff)(t, &s, &j)
			setup(t, &s, &j)
			j.Status, j.LeaseUntil = keep.JobQueued, time.Time{}
			j = must(s.Store.UpdateJob(t.Context(), j))
			ctx, stop := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
				runner.Runner{Store: s.Store, Cluster: c, Enabled: func() bool { return true }, NewPass: s.LeaderPass}.Run(ctx)
			}()
			defer func() { stop(); <-done }()
			for {
				var first keep.HistoryEvent // the newest event comes first, and the runner may be past this search
				for _, e := range must(keep.Service{Store: s.Store}.TitleHistory(ctx, keep.Principal{ID: 1, Owner: true}, j.TitleKey)) {
					if e.Event == keep.EventSearched {
						first = e
					}
				}
				if first.Result == want {
					return
				}
				// An add that never left turns its search from adding.
				if first.Result != "" && first.Result != "adding" {
					t.Fatalf("%+v", first)
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}

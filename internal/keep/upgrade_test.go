package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A copy goes by the name its title chose it by, whatever others call the same
// content since. Only a choice writes it.
func TestBoundCopyKeepsItsName(t *testing.T) {
	w := newCopyWorld(t)
	ctx := t.Context()
	film, other := core.MovieKey(1), core.MovieKey(2)
	k, second := must(w.s.Add(ctx, Keep{TitleKey: film}, owner)), must(w.s.Add(ctx, Keep{TitleKey: other}, owner))
	put := func(k Keep, n int, name string) {
		t.Helper()
		b, h := must(w.s.Bindings(ctx, k.ID))[0], must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hash(n), Name: name, Size: 9}))
		check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, TitleKey: k.TitleKey, KeepRevision: k.Revision, Revision: b.Revision, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f.mkv", FileSize: 7}))
	}
	want := func(step string, k Keep, name string) {
		t.Helper()
		got, err := w.s.BoundCopy(ctx, k.ID, k.TitleKey)
		if name == "" {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: %+v %v", step, got, err)
			}
			return
		}
		if check(t, err); got.Copy() != (core.KeepCopy{Name: name, File: "f.mkv", Size: 7}) || got.BoundBy != BoundByMatch || got.Revision != must(w.s.Bindings(ctx, k.ID))[0].Revision {
			t.Errorf("%s: %+v, want %s", step, got, name)
		}
	}
	want("nothing yet", k, "")
	put(k, 1, "Film.1080p-ONE")
	want("chosen", k, "Film.1080p-ONE")
	put(second, 1, "Film.2160p-TWO")
	want("another title calls it so", k, "Film.1080p-ONE")
	want("that one", second, "Film.2160p-TWO")
	put(k, 1, "Film.1080p-THREE")
	want("chosen again", k, "Film.1080p-THREE")
	// A server that does not know the column changes the choice and leaves it.
	h := must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hash(3), Name: "Film.720p-OLD", Size: 9}))
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET hold_id=?,revision=revision+1 WHERE keep_id=?`, h.ID, k.ID))
	want("an older server's choice", k, "Film.720p-OLD")
	// One from before the column goes by its hold too.
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET release_name='',named_hold=0 WHERE keep_id=?`, second.ID))
	want("from before", second, "Film.1080p-THREE")
	b := must(w.s.Bindings(ctx, k.ID))[0]
	check(t, w.s.Unbind(ctx, b))
	want("let go", k, "")
	var left string
	check(t, w.db.QueryRowContext(ctx, `SELECT release_name FROM keep_bindings WHERE keep_id=?`, k.ID).Scan(&left))
	if left != "" {
		t.Error(fmt.Sprint("still called ", left))
	}
}

// upgrades is the API's service for titles whose profile replaces copies.
func (w *readyWorld) upgrades() Service {
	return Service{Store: w.s, StoredTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) { return &core.Title{Key: key}, nil },
		Target: func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
			return core.KeepTarget{State: core.KeepTargetReached}, nil
		}}
}

func (w *readyWorld) exec(q string, args ...any) {
	w.t.Helper()
	must(w.db.ExecContext(w.t.Context(), q, args...))
}

// upgrade presses Search for film n, which has its copy.
func (w *readyWorld) upgrade(n int) Job {
	w.t.Helper()
	k := must(w.s.Find(w.t.Context(), core.MovieKey(int64(n)), ScopeTitle, AutoSlot))
	must(w.upgrades().Act(w.t.Context(), Principal{ID: 1, Owner: true}, k.TitleKey, ActionSearch))
	jobs := must(w.s.Jobs(w.t.Context(), k.ID))
	j := jobs[len(jobs)-1]
	if j.Kind != JobUpgrade || j.Status != JobQueued {
		w.t.Fatalf("made %+v", j)
	}
	return j
}

// offered is an upgrade of film n that nobody pressed for, as the leader begins it for
// what a feed brought.
func (w *readyWorld) offered(n int) Job {
	w.t.Helper()
	k := must(w.s.Find(w.t.Context(), core.MovieKey(int64(n)), ScopeTitle, AutoSlot))
	j := must(w.s.addJob(w.t.Context(), Job{KeepID: k.ID, Kind: JobUpgrade, RetryAt: w.clock.db, ResumeRelease: fmt.Sprintf(`{"answer":[{"v":1,"source":"s","release":"r","content":"%s"}]}`, hashB)}))
	if !j.Automatic() || j.Status != JobQueued {
		w.t.Fatalf("made %+v", j)
	}
	return j
}

// begins are both ways that an upgrade of a film begins, by who asked for it.
var begins = map[string]func(*readyWorld, int) Job{"a person": (*readyWorld).upgrade, "nobody": (*readyWorld).offered}

// at has the job at work, as a runner's claim does.
func (w *readyWorld) at(j Job) Job {
	w.t.Helper()
	w.exec(`UPDATE keep_jobs SET status='running',owner_node='a',lease_until=? WHERE id=?`, ms(w.clock.db.Add(time.Hour)), j.ID)
	return must(w.s.Job(w.t.Context(), j.ID))
}

func (w *readyWorld) lose(n int) {
	w.t.Helper()
	w.exec(`UPDATE keep_routes SET status='gone',gone_at=? WHERE item_id=?`, ms(w.clock.db), fmt.Sprint("item", n))
	if _, more, err := w.s.FindLosses(w.t.Context(), 0); err != nil || more {
		w.t.Fatal(more, err)
	}
}

// Search for a title that its row calls Ready looks for a better copy, or says why not
// and changes nothing. For any other title it is what it was.
func TestSearchOfATitleWithItsCopy(t *testing.T) {
	says := func(state core.KeepTargetState, why core.KeepWhy) func(*readyWorld, *Service) {
		return func(_ *readyWorld, s *Service) {
			s.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
				return core.KeepTarget{State: state, Why: why}, nil
			}
		}
	}
	sql := func(q string, args ...any) func(*readyWorld, *Service) {
		return func(w *readyWorld, _ *Service) { w.exec(q, args...) }
	}
	film := core.MovieKey(1)
	for _, tc := range []struct {
		name  string
		setup func(w *readyWorld, s *Service)
		err   error
		kind  JobKind
	}{
		{"below its target", says(core.KeepTargetBelow, core.KeepWhyQuality), nil, JobUpgrade},
		{"at its target", says(core.KeepTargetReached, ""), nil, JobUpgrade},
		{"without a target", says(core.KeepTargetNone, ""), nil, JobUpgrade},
		{"upgrades off", says(core.KeepTargetOff, ""), ErrUpgradesOff, ""},
		{"a target nobody can read", says(core.KeepTargetUnknown, core.KeepWhyUnknownTarget), ErrUnknownTarget, ""},
		{"a profile that is gone", says(core.KeepTargetUnknown, core.KeepWhyUnknownProfile), ErrUnknownTarget, ""},
		{"a copy nobody can place", says(core.KeepTargetUnknown, core.KeepWhyUnknownCopy), ErrUnknownCopy, ""},
		{"a name that is hidden", sql(`UPDATE keep_bindings SET release_name='https://x.test/?key=1'`), ErrUnknownCopy, ""},
		{"chosen by a person", sql(`UPDATE keep_bindings SET bound_by='pick'`), ErrPicked, ""},
		{"a strict pin that chose it", sql(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'rel1','{}',1)`, film), ErrPicked, ""},
		{"a strict pin on another release", sql(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, film), nil, JobRetry},
		{"a strict pin that cannot be had", sql(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at,last_status) VALUES(?,'rel1','{}',1,'unavailable')`, film), nil, JobRetry},
		{"chosen by a person, and its record is dead", func(w *readyWorld, _ *Service) {
			w.exec(`UPDATE keep_bindings SET bound_by='pick'`)
			w.exec(`UPDATE vault_releases SET dead=1`)
		}, nil, JobRetry},
		{"its record is dead", sql(`UPDATE vault_releases SET dead=1`), nil, JobRetry},
		{"its record is not healthy", sql(`UPDATE vault_releases SET health=?`, vault.HealthDead), nil, JobRetry},
		{"its record is missing", sql(`DELETE FROM vault_releases`), nil, JobRetry},
		{"its record is another now", sql(`UPDATE vault_releases SET crc=crc+1`), nil, JobRetry},
		{"a pin that may fall back", sql(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at,fallback) VALUES(?,'p','{}',1,1)`, film), nil, JobUpgrade},
		{"its account is not believed", sql(`INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`), ErrAccountFrozen, ""},
		{"an older server", func(_ *readyWorld, s *Service) {
			s.UpgradesKnown = func(context.Context) (bool, error) { return false, nil }
		}, ErrOlderServer, ""},
		{"only lists want it", sql(`UPDATE keep_reasons SET reason='list',source='l'`), nil, JobUpgrade},
		{"looked for already", func(w *readyWorld, _ *Service) { w.upgrade(1) }, ErrBusy, ""},
		{"an earlier one waits", func(w *readyWorld, _ *Service) {
			w.exec(`UPDATE keep_jobs SET status='waiting',outcome='waiting',wait_until=?,due_at=? WHERE id=?`, ms(w.clock.db.Add(time.Hour)), ms(w.clock.db.Add(time.Hour)), w.upgrade(1).ID)
		}, nil, JobUpgrade},
		{"with an add open", func(w *readyWorld, _ *Service) {
			j := w.at(w.upgrade(1))
			must(w.s.BeginDispatch(w.t.Context(), dispatchFor(j, "d", hashA)))
			w.exec(`UPDATE keep_jobs SET status='waiting' WHERE id=?`, j.ID)
		}, ErrBusy, ""},
		{"its copy is lost", func(w *readyWorld, _ *Service) { w.lose(1) }, nil, JobRetry},
		{"chosen by a person, and lost", func(w *readyWorld, _ *Service) { w.exec(`UPDATE keep_bindings SET bound_by='pick'`); w.lose(1) }, nil, JobRetry},
		{"its copy is gone, and nobody wrote it down yet", sql(`UPDATE keep_routes SET status='gone'`), nil, JobRetry},
		{"its account is not used any more", sql(`UPDATE keep_identities SET account_fp='b'`), nil, JobRetry},
		{"no copy", sql(`UPDATE keep_bindings SET hold_id=NULL`), nil, JobRetry},
		{"kept for another episode", sql(`UPDATE keep_bindings SET renumbered_at=1,renumbered_revision=revision`), nil, JobRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := lossWorld(t, 1)
			svc := w.upgrades()
			tc.setup(w, &svc)
			before, had := must(w.s.Jobs(t.Context(), 1)), must(w.s.Bindings(t.Context(), 1))[0]
			if row := w.shown(1); (row.State.Kind == Ready) != (tc.kind != JobRetry) {
				t.Fatalf("its row says %v", row.State)
			}
			batch, err := svc.Act(t.Context(), Principal{ID: 1, Owner: true}, film, ActionSearch)
			jobs, b := must(w.s.Jobs(t.Context(), 1)), must(w.s.Bindings(t.Context(), 1))[0]
			if !errors.Is(err, tc.err) || b.HoldID != had.HoldID || b.Revision != had.Revision {
				t.Fatalf("err %v, want %v; bound %+v", err, tc.err, b)
			}
			if tc.err != nil {
				if len(jobs) != len(before) || len(jobs) > 0 && jobs[len(jobs)-1].Revision != before[len(before)-1].Revision {
					t.Errorf("it changed the jobs to %+v", jobs)
				}
				return
			}
			var rank int
			j := jobs[len(jobs)-1]
			check(t, w.db.QueryRowContext(t.Context(), `SELECT rank FROM keep_jobs WHERE id=?`, j.ID).Scan(&rank))
			if len(jobs) != len(before)+1 || j.Kind != tc.kind || j.Batch != batch || j.Status != JobQueued || rank != 0 {
				t.Errorf("made %+v, rank %d", j, rank)
			}
		})
	}
}

// Whether a title may have a better copy is asked when its job is claimed, before a
// send and when a copy is bound, by one rule. An add of the job that is open is
// followed whatever became of the copy, but never past what a person chose.
func TestUpgradeIsPermitted(t *testing.T) {
	for _, tc := range []struct {
		name          string
		change        func(w *readyWorld)
		without, with bool // an add open
	}{
		{"its copy is there", func(*readyWorld) {}, true, true},
		{"its copy is lost, and the leader has not looked", func(w *readyWorld) { w.lose(1) }, false, true},
		{"its account is not believed", func(w *readyWorld) { w.exec(`INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`) }, false, true},
		{"its record is dead", func(w *readyWorld) { w.exec(`UPDATE vault_releases SET dead=1`) }, false, true},
		{"chosen by a person", func(w *readyWorld) { w.exec(`UPDATE keep_bindings SET bound_by='pick'`) }, false, false},
		{"pinned", func(w *readyWorld) {
			w.exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'rel1','{}',1)`, core.MovieKey(1))
		}, false, false},
		{"another one is pinned", func(w *readyWorld) {
			w.exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, core.MovieKey(1))
		}, false, false},
		{"kept for another episode", func(w *readyWorld) { w.exec(`UPDATE keep_bindings SET renumbered_at=1,renumbered_revision=revision`) }, false, false},
		{"at its first look", func(w *readyWorld) { w.exec(`UPDATE keep_bindings SET renumbered_at=-1,renumbered_revision=revision`) }, false, false},
		{"let go", func(w *readyWorld) { w.exec(`UPDATE keep_bindings SET hold_id=NULL`) }, false, false},
		{"its list wants it no more", func(w *readyWorld) { w.exec(`UPDATE keep_reasons SET reason='left',source='1'`) }, false, false},
		{"unkept", func(w *readyWorld) {
			must(w.s.RemoveReason(w.t.Context(), 1, owner))
		}, false, false},
	} {
		for _, act := range []struct {
			name   string
			adding bool // beside an open add
			do     func(w *readyWorld, j Job, d Dispatch) error
		}{
			{"at work", false, func(w *readyWorld, j Job, _ Dispatch) error { return w.s.CheckLease(w.t.Context(), j) }},
			{"at work", true, func(w *readyWorld, j Job, _ Dispatch) error { return w.s.CheckLease(w.t.Context(), j) }},
			{"sent", false, func(w *readyWorld, j Job, _ Dispatch) error {
				_, err := w.s.BeginDispatch(w.t.Context(), dispatchFor(j, "e", hashB))
				return err
			}},
			{"selected", true, func(w *readyWorld, j Job, d Dispatch) error {
				_, err := w.s.BindJobSelection(w.t.Context(), j.Kind, d.ID, "item", []string{"1"})
				return err
			}},
			{"bound", false, func(w *readyWorld, j Job, _ Dispatch) error {
				return w.s.Publish(w.t.Context(), j, Hold{ReleaseID: "better", Name: "Better", Protocol: core.ProtocolTorrent, ContentKey: hashB, Size: 2},
					Route{ProviderID: "p", AccountFP: "a", ItemID: "better", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: w.clock.db},
					Binding{BoundBy: BoundByMatch, FilePath: "f", FileSize: 2, Better: core.KeepWhyQuality, Beside: j.BindingRevision})
			}},
		} {
			for who, begin := range begins {
				t.Run(fmt.Sprintf("%s/%s, add open %v, for %s", tc.name, act.name, act.adding, who), func(t *testing.T) {
					w, _ := lossWorld(t, 1)
					j := w.at(begin(w, 1))
					var d Dispatch
					want := tc.without
					if act.adding {
						d, want = must(w.s.BeginDispatch(t.Context(), dispatchFor(j, "d", hashA))), tc.with
					}
					tc.change(w)
					if err := act.do(w, j, d); (err == nil) != want || err != nil && !errors.Is(err, ErrStale) {
						t.Errorf("%v, want %v", err, want)
					}
				})
			}
		}
	}
}

// Whatever becomes of an upgrade, its title is Ready and asks nobody for anything.
func TestUpgradeIsSilent(t *testing.T) {
	for who, begin := range begins {
		t.Run(who, func(t *testing.T) { upgradeIsSilent(t, begin) })
	}
}

func upgradeIsSilent(t *testing.T, begin func(*readyWorld, int) Job) {
	w, _ := lossWorld(t, 1)
	ctx := t.Context()
	j := begin(w, 1)
	if h := must(w.s.Hold(ctx, 1)); h.ID == 0 {
		t.Fatal("no copy")
	}
	for _, status := range []JobStatus{JobQueued, JobRunning, JobParked, JobDone, JobFailed, JobCancelled} {
		for _, outcome := range jobOutcomes {
			for _, adding := range []bool{false, true} {
				w.exec(`DELETE FROM keep_dispatches`)
				if adding {
					w.at(j)
					must(w.s.BeginDispatch(ctx, dispatchFor(must(w.s.Job(ctx, j.ID)), "d", hashA)))
				}
				stop := ""
				if outcome == JobSelectionStopped {
					stop = StopBlocked
				}
				w.exec(`UPDATE keep_jobs SET status=?,outcome=?,selection_stop=? WHERE id=?`, status, outcome, stop, j.ID)
				check(t, w.s.refreshNeeds(ctx, oneBinding, 1, core.MovieKey(1)))
				page := must(w.s.Page(ctx, 0, 1, Evidence{Configured: w.configured()}))
				row := page.Keeps[0].Rows[0]
				if len(page.Batches) != 0 {
					t.Errorf("%s %s, add open %v: told of %v", status, outcome, adding, page.Batches)
				}
				if _, err := w.upgrades().Act(ctx, Principal{ID: 1, Owner: true}, core.MovieKey(1), ActionRetry); !errors.Is(err, ErrNotEligible) && !(errors.Is(err, ErrBusy) && adding && !must(w.s.Job(ctx, j.ID)).active()) {
					t.Errorf("%s %s, add open %v: retry %v", status, outcome, adding, err)
				}
				var need string
				check(t, w.db.QueryRowContext(ctx, `SELECT job_need FROM keep_bindings WHERE keep_id=1`).Scan(&need))
				if row.State != (State{Kind: Ready}) || row.Status() != StatusReady || row.Active != nil || row.Warning != "" || need != "" {
					t.Errorf("%s %s, add open %v: %v, at work %+v, warns %q, needs %q", status, outcome, adding, row.State, row.Active, row.Warning, need)
				}
			}
		}
	}
	if alerts := must(w.s.DueAlerts(ctx, w.clock.db.Add(1000*time.Hour), w.configured())); len(alerts) != 0 {
		t.Errorf("told of %+v", alerts)
	}
}

// Other work of the title takes the place of an upgrade that has no add open: a lost
// copy, a search for a lost one, a person's pick. A Retry finds nothing to try again.
func TestUpgradeGivesWay(t *testing.T) {
	for i := range 4 {
		adding, who := i%2 == 1, "a person"
		if i > 1 {
			who = "nobody"
		}
		t.Run(fmt.Sprintf("a loss, add open %v, for %s", adding, who), func(t *testing.T) {
			w, _ := lossWorld(t, 1)
			ctx := t.Context()
			j := w.at(begins[who](w, 1))
			if adding {
				must(w.s.BeginDispatch(ctx, dispatchFor(j, "d", hashA)))
			}
			w.lose(1)
			began := w.repairs(RepairEnv{})
			got := must(w.s.Job(ctx, j.ID))
			if adding {
				if got.Status != JobRunning || len(began) != 0 {
					t.Fatalf("began %v beside %+v", began, got)
				}
				wantLosses(t, w.s, "with an add", "1 gone work")
				return
			}
			if got.Status != JobCancelled || !slices.Equal(began, []int64{1}) {
				t.Fatalf("began %v, %+v", began, got)
			}
		})
	}
	t.Run("its end is no search for what was lost since", func(t *testing.T) {
		lost := lostTitle{loss: openLoss{at: ms(testEpoch)}}
		for kind, want := range map[JobKind]bool{JobRetry: true, JobAdd: true, JobSeason: false, JobUpgrade: false} {
			if got := lost.searchedSince(Job{Kind: kind, Status: JobFailed, CreatedAt: testEpoch.Add(time.Hour), UpdatedAt: testEpoch.Add(2 * time.Hour)}); got != want {
				t.Errorf("%s: %v", kind, got)
			}
		}
	})
	t.Run("retry", func(t *testing.T) {
		w, _ := lossWorld(t, 1)
		j := w.upgrade(1)
		w.exec(`UPDATE keep_jobs SET status='waiting',outcome='waiting',wait_until=?,due_at=? WHERE id=?`, ms(w.clock.db.Add(time.Hour)), ms(w.clock.db.Add(time.Hour)), j.ID)
		if _, err := w.upgrades().Act(t.Context(), Principal{ID: 1, Owner: true}, core.MovieKey(1), ActionRetry); !errors.Is(err, ErrNotEligible) {
			t.Error(err)
		}
	})
	t.Run("a person's Search", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			change func(w *readyWorld, j Job)
			kind   JobKind
			err    error
		}{
			{"while it is due", func(*readyWorld, Job) {}, JobUpgrade, nil},
			{"while it is at work", func(w *readyWorld, j Job) { w.at(j) }, JobUpgrade, nil},
			{"while it is at work, for a title that was lost", func(w *readyWorld, j Job) { w.at(j); w.lose(1) }, JobRetry, nil},
			{"while its add is open", func(w *readyWorld, j Job) {
				must(w.s.BeginDispatch(w.t.Context(), dispatchFor(w.at(j), "d", hashA)))
			}, "", ErrBusy},
		} {
			w, _ := lossWorld(t, 1)
			old := w.offered(1)
			tc.change(w, old)
			batch, err := w.upgrades().Act(t.Context(), Principal{ID: 1, Owner: true}, core.MovieKey(1), ActionSearch)
			jobs := must(w.s.Jobs(t.Context(), 1))
			j, was := jobs[len(jobs)-1], jobs[0]
			if !errors.Is(err, tc.err) {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if err == nil && (len(jobs) != 2 || was.Status != JobCancelled || j.Kind != tc.kind || j.Automatic() || j.Batch != batch || j.Status != JobQueued) || err != nil && (len(jobs) != 1 || !was.active()) {
				t.Errorf("%s: %+v", tc.name, jobs)
			}
		}
	})
	t.Run("another job", func(t *testing.T) {
		w, _ := lossWorld(t, 1)
		old := w.upgrade(1)
		j := must(w.s.AddJob(t.Context(), Job{KeepID: 1, Kind: JobAdd}))
		if got := must(w.s.Job(t.Context(), old.ID)); j.Kind != JobAdd || j.ID == old.ID || got.Status != JobCancelled {
			t.Errorf("made %+v beside %+v", j, got)
		}
	})
}

// A copy from Usenet is Ready while its file is known to be whole on the providers there
// are now.
func TestSearchOfATitleFromUsenet(t *testing.T) {
	for _, tc := range []struct {
		name, set, change string
		kind              JobKind
	}{
		{"whole", "s", ``, JobUpgrade},
		{"the providers are others", "t", ``, JobRetry},
		{"an article was missing once", "s", `UPDATE keep_routes SET first_miss_at=1,checked_set='s'`, JobRetry},
		{"no providers", "", ``, JobRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, p := t.Context(), newPosts(t)
			nameTables(t, p.db)
			_, films := p.keep("s", "a.mkv")
			configured := map[string]string{}
			if tc.set != "" {
				configured[UsenetProvider] = tc.set
			}
			p.s.IndexList(func() ListAccounts { return ListAccounts{Configured: configured} })
			if tc.change != "" {
				must(p.db.ExecContext(ctx, tc.change))
			}
			must((&readyWorld{s: p.s}).upgrades().Act(ctx, Principal{ID: 1, Owner: true}, films[0].TitleKey, ActionSearch))
			jobs := must(p.s.Jobs(ctx, films[0].ID))
			if j := jobs[len(jobs)-1]; j.Kind != tc.kind || j.Status != JobQueued {
				t.Errorf("made %+v for a title that is %s", j, p.row(films[0], tc.set).State)
			}
		})
	}
}

// However the file selection of an upgrade's add stops, the add is over StopLimit after
// its send, or StopRepeat later where the selection is tried once more, and Search is
// free again.
func TestUpgradeStopsEnd(t *testing.T) {
	for reason, rule := range stopRules {
		if rule == StopTimed { // no open add
			continue
		}
		for _, can := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, can resume %v", reason, can), func(t *testing.T) {
				w, _ := lossWorld(t, 1)
				ctx := t.Context()
				j := w.at(w.upgrade(1))
				d := must(w.s.BeginDispatch(ctx, dispatchFor(j, "d", hashA)))
				d = must(w.s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
				var until time.Time
				if reason == StopBlocked {
					until = d.AuthorizedAt.Add(7 * 24 * time.Hour)
				}
				due, over := d.Stopped(reason, until, false, w.clock.db)
				j = asJob(t, w.s, must(w.s.Job(ctx, j.ID)), JobParked, d.ReadAt)
				j.StopSelection(reason, due)
				j = must(w.s.UpdateJob(ctx, j))
				if ends := StopEndsBy(j, d.AuthorizedAt); !ends.Equal(d.AuthorizedAt.Add(StopLimit)) {
					t.Errorf("said to end at %v", ends)
				}
				for range 500 {
					row, open := openRow(t, w.db, d.ID)
					if !open {
						break
					}
					if w.clock.db = row.ReadAt; w.clock.db.After(d.AuthorizedAt.Add(StopLimit + 2*StopRepeat)) {
						break
					}
					must(w.s.SettleDispatch(ctx, leader, Settlement{CanResume: can, DispatchID: d.ID, Reading: complete(w.clock.db, ItemSelect, "T1"), Claim: strongClaim(d, "T1")}, park))
				}
				if row, open := openRow(t, w.db, d.ID); open || !over && w.clock.db.Before(d.AuthorizedAt.Add(StopLimit)) && rule != StopEnds {
					t.Fatalf("at %v open %v: %+v", w.clock.db.Sub(d.AuthorizedAt), open, row)
				}
				if _, err := w.upgrades().Act(ctx, Principal{ID: 1, Owner: true}, core.MovieKey(1), ActionSearch); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

// What a title's copy was chosen as goes with it: when its torrent is put back, and when
// the content of its NZB is known at last.
func TestChosenNameStays(t *testing.T) {
	t.Run("put back", func(t *testing.T) {
		w, _ := lossWorld(t, 1)
		ctx := t.Context()
		w.exec(`UPDATE keep_bindings SET release_name='Chosen.1080p'`)
		w.exec(`UPDATE keep_holds SET name='Other.2160p'`)
		w.lose(1)
		if began := w.repairs(RepairEnv{}); len(began) != 1 {
			t.Fatal(began)
		}
		jobs := must(w.s.Jobs(ctx, 1))
		if p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease); !ok || p.Name != "Chosen.1080p" {
			t.Errorf("%+v", p)
		}
	})
	for _, known := range []bool{false, true} {
		t.Run(fmt.Sprintf("its content is known, and kept already %v", known), func(t *testing.T) {
			s, db, _ := newTestStore(t)
			ctx := t.Context()
			k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
			h := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolUsenet, ContentKey: "pre:a", Name: "Chosen.1080p"}))
			check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f"}))
			if known {
				must(s.PutHold(ctx, Hold{Protocol: core.ProtocolUsenet, ContentKey: "nzb:a", Name: "Other.2160p"}))
			}
			must(db.ExecContext(ctx, `UPDATE keep_holds SET name='Third.720p' WHERE content_key='pre:a'`))
			must(s.RekeyUsenet(ctx, h.ID, "nzb:a"))
			if c := must(s.BoundCopy(ctx, k.ID, k.TitleKey)); c.Name != "Chosen.1080p" || c.Hold.ContentKey != "nzb:a" {
				t.Errorf("%+v", c)
			}
		})
	}
}

// A settlement that replaces a copy takes the routes of the old one, and of the new one
// if there are any, before the losses, the add and the leadership: a reading that has a
// route locked goes on to those.
func TestSettleLocksTheRoutesItReplaces(t *testing.T) {
	for _, block := range []string{"of its old copy", "of its new copy"} {
		t.Run(block, func(t *testing.T) {
			w, _ := lossWorld(t, 2)
			if store.DialectOf(w.db) != store.Postgres {
				t.Skip("row lock probe")
			}
			ctx := t.Context()
			j := w.at(w.upgrade(1))
			// The torrent is kept already, for the second film.
			d := dispatchFor(j, "b", hashOf(2))
			d.ProviderID = "q"
			d = must(w.s.BeginDispatch(ctx, d))
			w.exec(`INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,3,'a',0)`)
			w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,why) VALUES(2,2,'a','gone',1,1,'')`)
			pub := pubFor(d, "T1")
			pub.Binding.FilePath, pub.Binding.FileSize, pub.Binding.Better, pub.Binding.Beside = "f", 2, core.KeepWhyQuality, j.BindingRevision
			pub.Route.Selection = Selection{All: true}
			hold := int64(1)
			if block == "of its new copy" {
				hold = 2
			}
			j = must(w.s.Job(ctx, j.ID))
			blocker, done := blockedWriter(t, w.db, `SELECT 1 FROM keep_routes WHERE hold_id=? FOR UPDATE`, hold, func(ctx context.Context, tx *sql.Tx) error {
				_, err := w.s.WithTx(tx).SettleDispatch(ctx, Settler{Node: "a", Epoch: 3, Owner: j}, Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pub}, park)
				return err
			})
			// What a reading takes after its routes is free.
			for _, table := range []string{"keep_losses", "keep_dispatches", "cluster_leader"} {
				rows := 0
				check(t, w.s.WithTx(blocker).each(ctx, `SELECT 1 FROM `+table+` FOR UPDATE SKIP LOCKED`, func(*sql.Rows) error { rows++; return nil }))
				if rows != 1 {
					t.Errorf("%d rows of %s are free, want 1", rows, table)
				}
			}
			check(t, blocker.Rollback())
			check(t, <-done)
			if b := must(w.s.Bindings(ctx, 1))[0]; b.HoldID != 2 {
				t.Errorf("bound to %+v", b)
			}
		})
	}
}

// An upgrade that nobody pressed for is behind the jobs of lists, whatever its title's
// rank is and becomes. It is no press, no work for a list, and invalid without an
// answer, for it never searches.
func TestUpgradeNobodyPressedFor(t *testing.T) {
	w, _ := lossWorld(t, 2)
	ctx := t.Context()
	presses, work := w.s.AddStatus().Presses, must(w.s.listWork(ctx, true, w.clock.db))
	j := w.offered(1)
	rank := func() (rank int) {
		check(t, w.db.QueryRowContext(ctx, `SELECT rank FROM keep_jobs WHERE id=?`, j.ID).Scan(&rank))
		return rank
	}
	if n := w.s.AddStatus().Presses; rank() != 1 || n != presses {
		t.Errorf("rank %d, %d presses", rank(), n-presses)
	}
	must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, Reason{Reason: ReasonRequest, Source: "7"}))
	if rank() != 1 {
		t.Error("before the lists once its title is requested")
	}
	if n := must(w.s.listWork(ctx, true, w.clock.db)); n != work {
		t.Errorf("work of a list: %d, before %d", n, work)
	}
	if got := w.upgrade(2); got.Automatic() {
		t.Error("a press is not told from it")
	}
	for _, record := range []string{``, `{"answer":[]}`, `{"offset":1}`} {
		if _, err := w.s.addJob(ctx, Job{KeepID: 2, Kind: JobUpgrade, ResumeRelease: record}); !errors.Is(err, ErrInvalidJob) {
			t.Errorf("with the record %q: %v", record, err)
		}
	}
}

// Upgrades that nobody pressed for are done by a pass that did nothing else, and not
// while titles are to be let go that have left their lists. A leader that knows upgrades
// but not these does them as jobs of lists, so that no job is due that nobody visits.
func TestUpgradesNobodyPressedForComeLast(t *testing.T) {
	w, _ := lossWorld(t, 2)
	ctx := t.Context()
	svc := wishes(w.s)
	last := w.offered(1).ID
	list := must(w.s.add(ctx, Keep{TitleKey: core.MovieKey(10), Profile: "4K"}, byList, "b"))
	must(svc.Keep(ctx, actor(1, "sources.manage"), core.MovieKey(11)))
	pass := func(claims bool) (got []int64) {
		must(w.s.WalkDueJobs(ctx, 8, Between{}, func(j Job) (bool, error) {
			if got = append(got, j.ID); claims {
				w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE id=?`, j.ID)
			}
			return claims, nil
		}))
		return got
	}
	listed, pressed := must(w.s.Jobs(ctx, list.ID))[0].ID, last+2
	for _, step := range []struct {
		name   string
		claims bool
		want   []int64
	}{
		{"nothing could be claimed", false, []int64{pressed, listed, last}},
		{"others were", true, []int64{pressed, listed}},
		{"nothing else is due", true, []int64{last}},
	} {
		if got := pass(step.claims); !slices.Equal(got, step.want) {
			t.Errorf("%s: visited %v, want %v", step.name, got, step.want)
		}
	}
	w.exec(`UPDATE keep_jobs SET status='queued',due_at=0 WHERE id=?`, last)
	w.exec(`INSERT INTO keep_lists(id,source,policy,created_at) VALUES(1,'a:1','{}',1)`)
	w.exec(`INSERT INTO keep_list_titles(list_id,title_key,place,state,after_at) VALUES(1,5,0,'leaving',0)`)
	if got := pass(true); len(got) != 0 {
		t.Errorf("visited %v while titles leave their lists", got)
	}
	w.exec(`DELETE FROM keep_list_titles`)
	var before []int64
	check(t, w.s.walkDue(ctx, `rank=1 AND `, w.clock.db, last+9, 8, func(j Job) error { before = append(before, j.ID); return nil }))
	if !slices.Equal(before, []int64{last}) {
		t.Errorf("a leader from before visits %v", before)
	}
}

// Between any two of them a pass looks for what comes before: what a person pressed for, and
// titles that leave their lists.
func TestUpgradesNobodyPressedForGiveWay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		comes func(t *testing.T, w *readyWorld)
		want  []int64 // in this pass, of three upgrades and 11, the press
	}{
		{"nothing comes", func(*testing.T, *readyWorld) {}, []int64{1, 2, 3}},
		{"a person presses", func(t *testing.T, w *readyWorld) {
			must(wishes(w.s).Keep(t.Context(), actor(1, "sources.manage"), core.MovieKey(11)))
		}, []int64{1, 11, 2, 3}},
		{"a title leaves its list", func(t *testing.T, w *readyWorld) {
			w.exec(`INSERT INTO keep_lists(id,source,policy,created_at) VALUES(1,'a:1','{}',1)`)
			w.exec(`INSERT INTO keep_list_titles(list_id,title_key,place,state,after_at) VALUES(1,5,0,'leaving',0)`)
		}, []int64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := lossWorld(t, 3)
			for n := 1; n <= 3; n++ {
				w.offered(n)
			}
			var got []int64
			must(w.s.WalkDueJobs(t.Context(), 8, Between{}, func(j Job) (bool, error) {
				if got = append(got, must(w.s.Job(t.Context(), j.ID)).TitleKey.TMDB()); len(got) == 1 {
					tc.comes(t, w)
				}
				w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE id=?`, j.ID)
				return true, nil
			}))
			if !slices.Equal(got, tc.want) {
				t.Errorf("visited %v, want %v", got, tc.want)
			}
		})
	}
}

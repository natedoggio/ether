package match

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// A followed add whose item turns out to hold only other content (a pack
// without the wanted episode) ends as the same proof ends an add at its
// answer: a charged miss, the release excluded, the item left on the
// account. It never loops between adoption and the open dispatch, and the
// next candidate gets its turn.
func TestFollowedAddUnusableContent(t *testing.T) {
	for _, tc := range []struct {
		kind string
		gone bool // the release has left the search by the time the item finishes
	}{{config.DebridTorBox, false}, {config.DebridRealDebrid, false}, {config.DebridTorBox, true}, {config.DebridRealDebrid, true}} {
		kind := tc.kind
		t.Run(fmt.Sprint(kind, " gone ", tc.gone), func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			download := kind == config.DebridRealDebrid // Real-Debrid: an uncached add left downloading
			s.Download = func() bool { return download }
			adds, deletes := 0, 0
			var promoted atomic.Bool
			hash := rankedHash(0)
			other := `{"id":1,"name":"Signal.S01E05.mkv","size":1000000000}`
			scripted := scriptedProvider(t, s, j, kind, "pending", &adds)
			transport := providerTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodDelete || strings.Contains(r.URL.Path, "controltorrent") || strings.Contains(r.URL.Path, "/delete") {
					deletes++
				}
				body, header := "", http.Header{}
				if promoted.Load() {
					switch {
					case r.URL.Path == "/torrents/mylist" && r.URL.Query().Get("id") == "":
						body = fmt.Sprintf(`{"success":true,"data":[{"id":77,"hash":"%s","download_present":true,"download_finished":true,"download_state":"completed","files":[%s]}]}`, hash, other)
					case r.URL.Path == "/torrents/mylist":
						body = fmt.Sprintf(`{"success":true,"data":{"id":77,"hash":"%s","download_present":true,"download_finished":true,"download_state":"completed","files":[%s]}}`, hash, other)
					case r.URL.Path == "/torrents" && r.URL.Query().Get("offset") == "" && r.URL.Query().Get("page") == "" || r.URL.Path == "/torrents" && r.URL.Query().Get("page") == "1":
						body = fmt.Sprintf(`[{"id":"77","hash":"%s","status":"downloaded","bytes":1000000000,"progress":100}]`, hash)
						header.Set("X-Total-Count", "1")
					case r.URL.Path == "/torrents/info/77":
						body = fmt.Sprintf(`{"id":"77","hash":"%s","status":"downloaded","files":[{"id":1,"path":"/Signal.S01E05.mkv","bytes":1000000000,"selected":1}],"links":["https://rd.example/file"]}`, hash)
					}
				}
				if body == "" {
					return scripted(r)
				}
				return &http.Response{Request: r, StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			var clock atomic.Int64
			clock.Store(executionTime.UnixNano())
			cfg := config.Debrid{CachedOnly: !download, Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}}}
			svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, Now: func() time.Time { return time.Unix(0, clock.Load()).UTC() },
				ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
			t.Cleanup(svc.Close)
			svc.SetKeepAdds(true, kind)
			s.Inventories, s.Add, s.Claim = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim
			r := s.NewPass().Run(ctx, j)
			if r.Settle != nil {
				j = settle(t, s, j, r)
			}
			open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			if adds != 1 || len(open) != 1 || open[0].State != keep.DispatchPending {
				t.Fatalf("followed add: sent %d, open %+v", adds, open)
			}
			if open[0].ItemID != "" {
				claimed(t, svc, open[0])
			}
			promoted.Store(true)
			if tc.gone {
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					return rankedRows(3)[1:], nil
				}
			}
			now := open[0].ReadAt
			for range 4 {
				now = now.Add(time.Hour)
				clock.Store(now.UnixNano())
				s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
				src := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime}
				if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) == 1 {
					in, _ := src.Pass()(ctx, open[0])
					must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
				}
				j = leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				if len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) == 0 {
					break
				}
			}
			if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) != 0 || !keep.Spent(j.Attempts, "r000", "") || j.Adds != 1 || deletes != 0 {
				t.Fatalf("unusable content still followed: open %+v, job %s %s adds %d deletes %d attempts %+v", open, j.Status, j.Outcome, j.Adds, deletes, j.Attempts)
			}
			// The next candidate gets its turn.
			j = leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
			s.NewPass().Run(ctx, j)
			if adds != 2 {
				t.Fatalf("next candidate not sent: %d adds", adds)
			}
		})
	}
}

// The same proof at the add's answer, on every provider Keep can add to: an
// item whose files Keep's choice refuses closes the add as failed, charged,
// the release spent, the item left on the account (the removal gate keeps a
// failed trial). Real-Debrid lists the files before any is selected, so
// nothing is selected there either.
func TestUnusableAtAnswer(t *testing.T) {
	for _, kind := range []string{config.DebridTorBox, config.DebridRealDebrid, config.DebridAllDebrid, config.DebridOffcloud} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprint(kind, " picked ", picked), func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					j = must(s.Store.UpdateJob(ctx, j))
				}
				s.Download = func() bool { return true }
				adds, deletes, selects := 0, 0, 0
				scripted := scriptedProvider(t, s, j, kind, "ready", &adds)
				transport := providerTransport(func(r *http.Request) (*http.Response, error) {
					if removal(r) {
						deletes++
					}
					if strings.HasPrefix(r.URL.Path, "/torrents/selectFiles/") {
						selects++
					}
					body := ""
					if adds > 0 {
						body, _ = finishedItem(kind, r, "Signal.S01E05.mkv", true, false)
						if r.URL.Path == "/torrents/info/77" {
							body = waitingItem("Signal.S01E05.mkv")
						}
					}
					if body == "" {
						return scripted(r)
					}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}}}
				svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
				t.Cleanup(svc.Close)
				check(t, svc.SetKeepAdds(true, kind))
				s.Inventories, s.Add, s.Claim = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				if adds != 1 || len(open) != 0 || !keep.Spent(j.Attempts, "r000", "") || j.Adds != 1 || deletes != 0 || selects != 0 || j.SelectionStop != "" || picked != (j.Status == keep.JobFailed) {
					t.Fatalf("at the answer: sent %d, open %+v, adds %d, deletes %d, selections %d, attempts %+v, job %s %s stop %q", adds, open, j.Adds, deletes, selects, j.Attempts, j.Status, j.Outcome, j.SelectionStop)
				}
			})
		}
	}
}

// waitingItem is Real-Debrid's item 77 waiting for its file selection.
func waitingItem(name string) string {
	return fmt.Sprintf(`{"id":"77","hash":"%s","status":"waiting_files_selection","files":[{"id":1,"path":"/%s","bytes":1000000000,"selected":0}],"links":[]}`, rankedHash(0), name)
}

// removal reports a request that would delete at a provider.
func removal(r *http.Request) bool {
	return r.Method == http.MethodDelete || strings.Contains(r.URL.Path, "control") || strings.Contains(r.URL.Path, "/delete") || strings.Contains(r.URL.Path, "/remove")
}

// And at a selection resumed later (Real-Debrid): files Keep's choice
// refuses end the add as failed, charged once, its release spent, and so
// does a block of the file by the provider on the last selection. A
// permission the account lacks and an empty list prove nothing about the
// content: the add stays open and the job waits with its reason.
func TestUnusableOnResume(t *testing.T) {
	for _, tc := range []struct {
		name, info, state, stop string
		ended                   bool // a pick then says stop, any other job nothing
	}{
		{"files are not the title", waitingItem("Signal.S01E05.mkv"), "permission", "", true},
		{"the provider blocks the file", waitingItem("Signal.S01E02.mkv"), "selection-denied", keep.StopBlocked, true},
		{"the provider denies permission", waitingItem("Signal.S01E02.mkv"), "permission", "permission denied", false},
		{"no file listed", fmt.Sprintf(`{"id":"77","hash":"%s","status":"waiting_files_selection","files":[],"links":[]}`, rankedHash(0)), "permission", "no selectable file", false},
	} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, " picked ", picked), func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					j = must(s.Store.UpdateJob(ctx, j))
				}
				s.Download = func() bool { return true }
				adds, deletes, resumed := 0, 0, false
				scripted := scriptedProvider(t, s, j, config.DebridRealDebrid, tc.state, &adds)
				transport := providerTransport(func(r *http.Request) (*http.Response, error) {
					if removal(r) {
						deletes++
					}
					if !resumed && r.URL.Path == "/torrents/selectFiles/77" {
						return nil, errors.New("connection lost")
					}
					if resumed && r.URL.Path == "/torrents/info/77" {
						return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.info))}, nil
					}
					return scripted(r)
				})
				cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}}}
				svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
				t.Cleanup(svc.Close)
				check(t, svc.SetKeepAdds(true, config.DebridRealDebrid))
				s.Inventories, s.Add, s.Claim = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				if len(rows) != 1 || rows[0].State != keep.DispatchSelecting {
					t.Fatalf("first selection: %+v, job %+v", rows, j)
				}
				claimed(t, svc, rows[0])
				j = proveSelectionNeeded(t, s, j)
				s.ResumeSelection, resumed = svc.ResumeKeepSelection, true
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				ended, stop := tc.ended, tc.stop
				if ended && !picked {
					stop = ""
				}
				if adds != 1 || deletes != 0 || j.Adds != 1 || ended != (len(open) == 0) || ended != keep.Spent(j.Attempts, "r000", "") || j.SelectionStop != stop || (ended && picked) != (j.Status == keep.JobFailed) {
					t.Fatalf("resumed: sent %d, deletes %d, open %+v, job %+v", adds, deletes, open, j)
				}
			})
		}
	}
}

// claimed waits until the claim of the add o names its item: claims are
// written behind the add.
func claimed(t *testing.T, svc *debrid.Service, o keep.Dispatch) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		c, found, err := svc.ReadKeepClaim(t.Context(), o.ClaimID, o.InstallID, o.ProviderID, o.CredentialFP, o.ContentKey)
		if err == nil && found && c.ItemID != "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("claim %+v, found %v, %v", c, found, err)
		}
	}
}

// A selection stopped at its last check because this server's own setting
// forbade it (downloads off, Keep adds off) runs once a reading finds the
// setting back, however soon: before any reading saw it off, or after. So
// does one whose account was gone from the settings for a moment. A
// provider's refusal of the same selection stays parked, also when a setting
// goes off and on again meanwhile.
func TestPermissionStopWakes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		off    string // the setting that stops the resumed selection
		cycle  string // a setting that goes off and on after the stop
		seen   bool   // a reading happens while it is off
		reason string
		wakes  bool
	}{
		{"downloads off, back before a reading", "downloads", "", false, "download permission unavailable", true},
		{"downloads off, back after a reading", "downloads", "", true, "download permission unavailable", true},
		{"adds off, back before a reading", "adds", "", false, "adds disabled", true},
		{"adds off, back after a reading", "adds", "", true, "adds disabled", true},
		{"the provider denies permission", "", "", false, "permission denied", false},
		{"account gone, back before a reading", "account", "", false, "account unavailable", true},
		{"the provider blocks the file, downloads off and on", "", "downloads", false, keep.StopBlocked, false},
		{"the provider blocks the file, adds off and on", "", "adds", false, keep.StopBlocked, false},
		{"the provider denies permission, downloads off and on", "", "downloads", false, "permission denied", false},
		{"the provider denies permission, adds off and on", "", "adds", false, "permission denied", false},
	} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, " picked ", picked), func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					j = must(s.Store.UpdateJob(ctx, j))
				}
				deny := "selection-denied"
				if tc.reason == "permission denied" {
					deny = "permission"
				}
				downloads := true
				s.Download = func() bool { return downloads }
				// A stop that a cycle follows is the add's own first selection:
				// a second one is still allowed.
				adds, resumed, selects := 0, tc.cycle != "", 0
				scripted := scriptedProvider(t, s, j, config.DebridRealDebrid, deny, &adds)
				transport := providerTransport(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/torrents/selectFiles/77":
						if !resumed {
							return nil, errors.New("connection lost")
						}
						if selects++; tc.off != "" {
							return &http.Response{Request: r, StatusCode: 204, Header: http.Header{}, Body: http.NoBody}, nil
						}
					case "/torrents/info/77":
						return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(waitingItem("Signal.S01E02.mkv")))}, nil
					}
					return scripted(r)
				})
				var clock atomic.Int64
				clock.Store(executionTime.UnixNano())
				cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}}}
				svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, Now: func() time.Time { return time.Unix(0, clock.Load()).UTC() },
					ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
				t.Cleanup(svc.Close)
				check(t, svc.SetKeepAdds(true, config.DebridRealDebrid))
				s.Inventories, s.Add, s.Claim, s.ResumeSelection = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim, svc.ResumeKeepSelection
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				claimed(t, svc, must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0])
				src := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime,
					Content: Content(s.Vault, nil), ResumeStop: func(c debrid.KeepClaim, item, hash string, known debrid.KeepContent) string {
						return svc.KeepResumeStop(c, item, hash, known, downloads)
					}}
				read := func() {
					t.Helper()
					row := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0]
					now := row.ReadAt.Add(time.Minute)
					clock.Store(now.UnixNano())
					s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
					in, err := src.Pass()(ctx, row)
					check(t, err)
					must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
					j = must(s.Store.Job(ctx, j.ID))
				}
				set := func(name string, on bool) {
					switch name {
					case "downloads":
						downloads = on
					case "adds":
						check(t, svc.SetKeepAdds(on, config.DebridRealDebrid))
					case "account":
						now := cfg
						if !on {
							now.Providers = nil
						}
						svc.UpdateConfig(now)
					}
				}
				allow := func(on bool) { set(tc.off, on) }
				if tc.cycle == "" {
					read()
					if row := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0]; row.State != keep.DispatchResumeReady {
						t.Fatalf("not handed off: %+v", row)
					}
					resumed = true
					allow(false)
					j = leaseJob(t, s, j)
					j = finish(t, s, j, s.NewPass().Run(ctx, j))
				}
				// A blocked file waits for the end of the block.
				timed := tc.reason == keep.StopBlocked
				if j.SelectionStop != tc.reason || timed != (j.Park == "") || timed && j.WaitUntil.Before(executionTime.Add(6*24*time.Hour)) {
					t.Fatalf("not stopped: %+v", j)
				}
				before := selects
				if tc.cycle != "" {
					set(tc.cycle, false)
					read()
					set(tc.cycle, true)
				}
				if tc.seen {
					read()
					if j.SelectionStop == "" || j.Park != keep.ParkEvidence {
						t.Fatalf("woken while the setting is off: %+v", j)
					}
				}
				allow(true)
				read()
				if awake := j.Park == "" && j.SelectionStop == ""; awake != tc.wakes || awake && j.WaitUntil.After(must(s.Store.DatabaseTime(ctx))) {
					t.Fatalf("after the setting returned: awake %v, want %v: %+v", awake, tc.wakes, j)
				}
				if tc.wakes {
					j = leaseJob(t, s, j)
					s.NewPass().Run(ctx, j)
					if selects != before+1 {
						t.Fatalf("selection sent %d times", selects-before)
					}
				}
			})
		}
	}
}

// Two episode adds on one pack item: the decision is the dispatch's own,
// for its title and its recorded target. The pack holding only E05 ends
// the E02 add and leaves the E05 add to bind.
func TestUnusableIsPerDispatch(t *testing.T) {
	s, _ := execution(t)
	p := s.newPass()
	p.loaded, p.readAt = true, executionTime
	hash := fixtureHash
	p.accounts = []debrid.KeepInventory{{ProviderID: "one", Fingerprint: "account", CredentialFP: "cred",
		Items: map[string][]debrid.KeepItem{hash: {{ID: "77", State: debrid.ObservedFinished}}}}}
	p.details[itemKey{"one", "account", hash, "77"}] = []debrid.KeepFile{file("Signal.S01E05.mkv")}
	e5 := episode
	e5.Key, e5.Episode = core.EpisodeKey(2, 1, 5), 5
	add := func(ep int) keep.Dispatch {
		return keep.Dispatch{ID: fmt.Sprint("d", ep), JobID: 1, State: keep.DispatchPending, Charged: true, ItemID: "77", ProviderID: "one", AccountFP: "account", CredentialFP: "cred",
			ContentKey: hash, ReleaseID: "pack", ReleaseName: pack.Name, Target: string(must(json.Marshal(core.ReleaseTarget{Season: 1, Episode: ep, PackID: "parent"})))}
	}
	decide := func(title *core.Title, o keep.Dispatch) (decision, bool) {
		p.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return title, nil }
		return p.ownAdd(t.Context(), keep.Job{ID: 1, TitleKey: title.Key}, o, Resume{}, false, executionTime)
	}
	if d, ok := decide(&episode, add(2)); !ok || d.result.Settle == nil || d.result.Settle.Reading.Item != keep.ItemUnusable || d.result.Settle.DispatchID != "d2" {
		t.Fatalf("the E02 add on an E05 pack: %v %+v", ok, d.result)
	}
	if d, ok := decide(&e5, add(5)); !ok || d.result.Settle != nil || d.result.Verdict != runner.Matched || len(d.routes) != 1 || d.routes[0].ItemID != "77" {
		t.Fatalf("the E05 add on its own pack: %v %+v", ok, d)
	}
	// Its item still downloading, or not the dispatch's item: no decision.
	p.accounts[0].Items[hash] = []debrid.KeepItem{{ID: "77", State: debrid.ObservedTransfer}}
	if d, ok := decide(&episode, add(2)); ok {
		t.Fatalf("decided on an unfinished item: %+v", d.result)
	}
}

// Each condition of a followed add's own decision, one at a time: only the
// job's own pending, charged add decides, from the files read by id of its
// finished item on its own account. Everything else is left to
// reconciliation; a claim that cannot be read is an error.
func TestOwnAddConditions(t *testing.T) {
	e05 := []debrid.KeepFile{file("Signal.S01E05.mkv")}
	key := itemKey{"one", "account", fixtureHash, "77"}
	const waits, ends, binds, fails = "waits", "ends", "binds", "fails"
	pick := Resume{Version: 1, Source: "idx", Release: "pack", Content: fixtureHash, Target: string(must(json.Marshal(pack.Target)))}
	for _, tc := range []struct {
		name string
		edit func(p *pass, o *keep.Dispatch)
		want string
	}{
		{"unusable", func(*pass, *keep.Dispatch) {}, ends},
		{"files read from the account", func(p *pass, _ *keep.Dispatch) {
			delete(p.details, key)
			p.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return e05, nil }
		}, ends},
		{"usable files", func(p *pass, _ *keep.Dispatch) { p.details[key] = []debrid.KeepFile{file(member)} }, binds},
		{"the wanted file present but not selected", func(p *pass, _ *keep.Dispatch) {
			f := file(member)
			f.Selected = false
			p.details[key] = []debrid.KeepFile{f, file("Signal.S01E05.mkv")}
		}, ends},
		{"a malformed list (a repeated path)", func(p *pass, _ *keep.Dispatch) { p.details[key] = []debrid.KeepFile{file(member), file(member)} }, ends},
		{"no files", func(p *pass, _ *keep.Dispatch) { p.details[key] = []debrid.KeepFile{} }, waits},
		{"files not readable", func(p *pass, _ *keep.Dispatch) {
			delete(p.details, key)
			p.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, errors.New("down") }
		}, waits},
		{"no file reader", func(p *pass, _ *keep.Dispatch) { delete(p.details, key); p.accounts[0].Files = nil }, waits},
		{"another job's", func(_ *pass, o *keep.Dispatch) { o.JobID = 2 }, waits},
		{"selecting", func(_ *pass, o *keep.Dispatch) { o.State = keep.DispatchSelecting }, waits},
		{"ready for its selection", func(_ *pass, o *keep.Dispatch) { o.State = keep.DispatchResumeReady }, waits},
		{"not charged", func(_ *pass, o *keep.Dispatch) { o.Charged = false }, waits},
		{"no item", func(_ *pass, o *keep.Dispatch) { o.ItemID = "" }, waits},
		{"no claim reader", func(p *pass, _ *keep.Dispatch) { p.Claim = nil }, waits},
		{"target not readable", func(_ *pass, o *keep.Dispatch) { o.Target = "{" }, waits},
		{"no target recorded: the title decides", func(_ *pass, o *keep.Dispatch) { o.Target = "" }, ends},
		{"title not readable", func(p *pass, _ *keep.Dispatch) {
			p.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return nil, errors.New("down") }
		}, waits},
		{"title not released", func(p *pass, _ *keep.Dispatch) {
			future := episode
			future.Released = executionTime.AddDate(1, 0, 0)
			p.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &future, nil }
		}, waits},
		{"another provider", func(p *pass, _ *keep.Dispatch) { p.accounts[0].ProviderID = "two" }, waits},
		{"another account", func(p *pass, _ *keep.Dispatch) { p.accounts[0].Fingerprint = "other" }, waits},
		{"another credential", func(p *pass, _ *keep.Dispatch) { p.accounts[0].CredentialFP = "other" }, waits},
		{"account retired since it was read", func(p *pass, _ *keep.Dispatch) { p.accounts[0].Current = func() bool { return false } }, waits},
		{"accounts read before the add", func(_ *pass, o *keep.Dispatch) { o.AuthorizedAt = executionTime.Add(time.Second) }, waits},
		{"item missing from the listing", func(p *pass, _ *keep.Dispatch) { p.accounts[0].Items[fixtureHash] = nil }, ends},
		{"a partial listing", func(p *pass, _ *keep.Dispatch) {
			p.accounts[0].Items[fixtureHash], p.accounts[0].Err = nil, debrid.ErrListIncomplete
		}, ends},
		{"still downloading", func(p *pass, _ *keep.Dispatch) {
			p.accounts[0].Items[fixtureHash] = []debrid.KeepItem{{ID: "77", State: debrid.ObservedTransfer}}
		}, waits},
		{"claim not readable", func(p *pass, _ *keep.Dispatch) {
			p.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
				return debrid.KeepClaim{}, false, errors.New("store down")
			}
		}, fails},
	} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, " picked ", picked), func(t *testing.T) {
				s, _ := execution(t)
				p := s.newPass()
				p.loaded, p.readAt = true, executionTime
				p.accounts = []debrid.KeepInventory{{ProviderID: "one", Fingerprint: "account", CredentialFP: "cred",
					Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "77", State: debrid.ObservedFinished}}}}}
				p.details[key] = e05
				o := keep.Dispatch{ID: "d", JobID: 1, State: keep.DispatchPending, Charged: true, ItemID: "77", ProviderID: "one", AccountFP: "account", CredentialFP: "cred",
					ContentKey: fixtureHash, ReleaseID: "pack", ReleaseName: pack.Name, Target: string(must(json.Marshal(pack.Target)))}
				tc.edit(p, &o)
				prior := pick
				if o.Target == "" {
					prior.Target = ""
				}
				j := keep.Job{ID: 1, TitleKey: episode.Key, Coverage: "c"}
				d, decided := p.ownAdd(t.Context(), j, o, prior, picked, executionTime)
				got := waits
				switch r := d.result; {
				case !decided:
				case r.Err != nil:
					got = fails
				case r.Settle != nil && r.Settle.Reading.Item == keep.ItemUnusable && r.Settle.DispatchID == "d" && r.Settle.Reading.ItemID == "77" && r.Coverage == "c":
					got = ends
				case r.Verdict == runner.Matched && len(d.routes) == 1 && d.routes[0].ItemID == "77" && (d.binding.BoundBy == keep.BoundByPick) == picked && d.uncached:
					got = binds
				}
				if got != tc.want {
					t.Fatalf("%s, want %s: %+v", got, tc.want, d)
				}
				if picked {
					// An add that is not the pick's never decides for it.
					prior.Release = "other"
					if d, decided := p.ownAdd(t.Context(), j, o, prior, true, executionTime); decided {
						t.Fatalf("another release decided the pick: %+v", d)
					}
				}
			})
		}
	}
}

// rdItems is a Real-Debrid account on which every add makes a new item that
// waits for its file selection and is finished once it is made.
type rdItems struct {
	hashes, statuses []string // by item: 77, 78, ...
	files            map[string][]string
	selects          []string
	cut              bool // selections get no answer
	added            func(n int)
	after            string // an item's status once its files are selected; downloaded by default
	removed          []string
}

func (a *rdItems) RoundTrip(r *http.Request) (*http.Response, error) {
	_ = r.ParseForm()
	code, body, header := 200, "", http.Header{}
	n := -1
	if _, id, ok := strings.Cut(r.URL.Path, "s/info/"); ok {
		_, _ = fmt.Sscan(id, &n)
	} else if _, id, ok := strings.Cut(r.URL.Path, "/delete/"); ok {
		_, _ = fmt.Sscan(id, &n)
		a.removed, a.hashes[n-77] = append(a.removed, id), ""
		code, n = 204, -1
	} else if _, id, ok := strings.Cut(r.URL.Path, "/selectFiles/"); ok {
		_, _ = fmt.Sscan(id, &n)
	}
	switch n -= 77; {
	case code == 204:
	case n >= 0 && a.hashes[n] == "":
		code, body = 404, `{"error":"unknown_ressource","error_code":7}`
	case r.URL.Path == "/user":
		body = `{"username":"owner","type":"premium"}`
	case r.URL.Path == "/torrents":
		var rows []string
		for i, h := range a.hashes {
			if h == "" {
				continue
			}
			rows = append(rows, fmt.Sprintf(`{"id":"%d","hash":"%s","status":"%s","bytes":1000000000,"progress":100}`, 77+i, h, a.statuses[i]))
		}
		header.Set("X-Total-Count", fmt.Sprint(len(rows)))
		body = "[" + strings.Join(rows, ",") + "]"
	case r.URL.Path == "/torrents/addMagnet":
		_, hash, _ := strings.Cut(r.Form.Get("magnet"), "btih:")
		a.hashes, a.statuses = append(a.hashes, strings.ToLower(hash[:40])), append(a.statuses, "waiting_files_selection")
		if a.added != nil {
			a.added(len(a.hashes))
		}
		code, body = 201, fmt.Sprintf(`{"id":"%d"}`, 76+len(a.hashes))
	case strings.HasPrefix(r.URL.Path, "/torrents/selectFiles/"):
		if a.cut {
			return nil, errors.New("connection lost")
		}
		a.selects, a.statuses[n] = append(a.selects, r.URL.Path[len("/torrents/selectFiles/"):]), cmp.Or(a.after, "downloaded")
		code = 204
	case n >= 0:
		var files, links []string
		for i, name := range a.files[a.hashes[n]] {
			selected := 0
			if a.statuses[n] == "downloaded" {
				selected, links = 1, append(links, fmt.Sprintf(`"https://rd.example/file%d"`, len(links))) // no two files share one
			}
			files = append(files, fmt.Sprintf(`{"id":%d,"path":"/%s","bytes":1000000000,"selected":%d}`, i+1, name, selected))
		}
		body = fmt.Sprintf(`{"id":"%d","hash":"%s","status":"%s","files":[%s],"links":[%s]}`, 77+n, a.hashes[n], a.statuses[n], strings.Join(files, ","), strings.Join(links, ","))
	case r.URL.Path == "/unrestrict/link":
		body = `{"download":"https://cdn.example/file","filesize":1000000000}`
	default:
		return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL)
	}
	return &http.Response{Request: r, StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// An item left waiting for its file selection is progress only for the open
// add that owns it. For anyone else it is neither held nor downloading: the
// title whose add ended on it tries its next release, and another title that
// wants a file of the same torrent adds it for itself, once no add of that
// torrent is open. Nobody selects on an item another add made.
func TestLeftoverSelection(t *testing.T) {
	for _, tc := range []struct {
		name            string
		sibling, cut    bool // another title runs; the first add stays open
		picked          bool
		adds            int
		selects, status string // the items selected; the second run's title
	}{
		{"the title itself", false, false, false, 2, "78", "bound"},
		{"another title of the torrent", true, false, false, 2, "78", "bound"},
		{"another title, picked", true, false, true, 2, "78", "bound"},
		{"another title while the add is open", true, true, false, 1, "", "waiting"},
		{"the title itself while its add is open", false, true, false, 1, "", "downloading"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			s.Download = func() bool { return true }
			now := executionTime
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			sibling := episode
			sibling.Key, sibling.Episode = core.EpisodeKey(2, 1, 5), 5
			s.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
				if key == sibling.Key {
					return &sibling, nil
				}
				return &episode, nil
			}
			s.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
				rows := rankedRows(2)
				for i := range rows {
					rows[i].Target = &core.ReleaseTarget{Season: 1, Episode: title.Episode, PackID: "parent"}
				}
				return rows, nil
			}
			// The first torrent has only the sibling's file.
			account := &rdItems{cut: tc.cut, files: map[string][]string{rankedHash(0): {"Signal.S01E05.mkv"}, rankedHash(1): {member}}}
			if tc.cut {
				account.files[rankedHash(0)] = []string{member, "Signal.S01E05.mkv"}
			}
			svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}}},
				debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, Now: func() time.Time { return now },
					ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: account}, ReadyPolls: 1, PollInterval: time.Millisecond}})
			t.Cleanup(svc.Close)
			check(t, svc.SetKeepAdds(true, config.DebridRealDebrid))
			s.Inventories, s.Add, s.Claim = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim
			j = finish(t, s, j, s.NewPass().Run(ctx, j))
			if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(account.hashes) != 1 || account.statuses[0] != "waiting_files_selection" || tc.cut != (len(open) == 1) {
				t.Fatalf("first add: %+v, open %+v", account, open)
			}
			next := j
			if tc.sibling {
				k := must(s.Store.Add(ctx, keep.Keep{TitleKey: sibling.Key, Profile: "HD"}, keep.Reason{Reason: "owner"}))
				next = must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
				if tc.picked {
					row := must(s.Search(ctx, &sibling, core.KeepAsker{Profile: ""}))[0]
					next.Reason, next.ResumeRelease = keep.ReasonPicked, pickOf(row).encode()
				}
			}
			now = now.Add(time.Hour)
			next = leaseJob(t, s, next)
			r := s.NewPass().Run(ctx, next)
			next = finish(t, s, next, r)
			got := "waiting"
			if b := must(s.Store.Bindings(ctx, next.KeepID)); len(b) == 1 && b[0].HoldID != 0 {
				got = "bound"
			} else if r.Verdict == runner.Downloading {
				got = "downloading"
			}
			if got != tc.status || len(account.hashes) != tc.adds || strings.Join(account.selects, " ") != tc.selects {
				t.Errorf("%s, %d adds, selected %q; want %s, %d, %q (%v, %+v)", got, len(account.hashes), account.selects, tc.status, tc.adds, tc.selects, r.Err, next)
			}
		})
	}
}

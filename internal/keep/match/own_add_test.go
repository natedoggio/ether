package match

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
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
	"github.com/braedonsaunders/ether/internal/vault"
)

// zipped is the name of the one file of an item TorBox serves as an archive.
const zipped = "Signal.S01E02.1080p.zip"

// finishedItem answers kind's listing and detail reads with item 77, the
// finished item of content rankedHash(0) holding only file name. listed
// false leaves it out of the listing; a rival is item 88, finished content
// rankedHash(1) with the wanted file.
func finishedItem(kind string, r *http.Request, name string, listed, rival bool) (string, http.Header) {
	h, q, id := http.Header{}, r.URL.Query(), "77"
	hash, wanted := rankedHash(0), name
	if q.Get("id") == "88" || strings.HasSuffix(r.URL.Path, "/88") || strings.Contains(r.URL.Path, "/88/") {
		id, hash, wanted = "88", rankedHash(1), "Signal.S01E02.mkv"
	}
	rows := func(format string) string {
		var out []string
		if listed {
			out = append(out, fmt.Sprintf(format, "77", rankedHash(0)))
		}
		if rival {
			out = append(out, fmt.Sprintf(format, "88", rankedHash(1)))
		}
		return strings.Join(out, ",")
	}
	switch kind {
	case config.DebridTorBox:
		const row = `{"id":%s,"hash":"%s","download_present":true,"download_finished":true,"download_state":"completed"`
		if r.URL.Path == "/torrents/mylist" && q.Get("id") == "" {
			return `{"success":true,"data":[` + rows(row+`}`) + `]}`, h
		} else if r.URL.Path == "/torrents/mylist" {
			return fmt.Sprintf(`{"success":true,"data":`+row+`,"files":[{"id":1,"name":"%s","size":1000000000,"zipped":%t}]}}`, id, hash, wanted, wanted == zipped), h
		}
	case config.DebridRealDebrid:
		if r.URL.Path == "/torrents" && (q.Get("page") == "" || q.Get("page") == "1") {
			list := rows(`{"id":"%s","hash":"%s","status":"downloaded","bytes":1000000000,"progress":100}`)
			h.Set("X-Total-Count", fmt.Sprint(strings.Count(list, "hash")))
			return "[" + list + "]", h
		} else if strings.HasPrefix(r.URL.Path, "/torrents/info/") {
			return fmt.Sprintf(`{"id":"%s","hash":"%s","status":"downloaded","files":[{"id":1,"path":"/%s","bytes":1000000000,"selected":1}],"links":["https://rd.example/file"]}`, id, hash, wanted), h
		}
	case config.DebridAllDebrid:
		const row = `{"id":%s,"hash":"%s","statusCode":4}`
		if r.URL.Path == "/v4.1/magnet/status" {
			_ = r.ParseForm()
			if want := r.Form.Get("id"); want != "" {
				if want == "88" {
					hash = rankedHash(1)
				}
				return fmt.Sprintf(`{"status":"success","data":{"magnets":[`+row+`]}}`, want, hash), h
			}
			return `{"status":"success","data":{"magnets":[` + rows(row) + `]}}`, h
		} else if r.URL.Path == "/v4/magnet/files" {
			if b, _ := io.ReadAll(r.Body); strings.Contains(string(b)+r.URL.RawQuery, "88") {
				id, wanted = "88", "Signal.S01E02.mkv"
			}
			return fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":"%s","files":[{"n":"%s","s":1000000000,"l":"https://alldebrid.com/f/file"}]}]}}`, id, wanted), h
		}
	case config.DebridOffcloud:
		switch {
		case r.URL.Path == "/cloud/history":
			return "[" + rows(`{"requestId":"%s","status":"downloaded","originalLink":"magnet:?xt=urn:btih:%s"}`) + "]", h
		case r.URL.Path == "/cloud/status":
			return `{"status":"downloaded"}`, h
		case strings.HasPrefix(r.URL.Path, "/cloud/explore/"):
			return fmt.Sprintf(`[{"id":"1","path":"%s","size":1000000000,"url":"https://cdn.example/file"}]`, wanted), h
		}
	}
	return "", h
}

// A finished add decides itself, whatever the search shows by then: usable
// content binds as this job's add, content Keep cannot use, or whose record
// is dead by then, ends the add as failed and spends its release, and the
// item stays on the account. The same for an automatic job and a pick, on every provider Keep can add to.
func TestFinishedAddDecidesItself(t *testing.T) {
	type row struct {
		name          string
		rows          []core.Release // the search once the item has finished
		rival, hidden bool           // another finished copy listed; the item missing from the listing
	}
	cases := []row{
		{"still in the search", rankedRows(3), false, false},
		{"search empty", nil, false, false},
		{"another candidate left", rankedRows(3)[1:], false, false},
		{"another release on the account", rankedRows(3)[1:], true, false},
		{"not in the listing", nil, false, true},
	}
	for _, kind := range []string{config.DebridTorBox, config.DebridRealDebrid, config.DebridAllDebrid, config.DebridOffcloud} {
		for _, picked := range []bool{false, true} {
			for _, content := range []string{"usable", "unusable", "dead", "zipped"} {
				if content == "zipped" && kind != config.DebridTorBox {
					continue
				}
				for _, tc := range cases {
					if tc.hidden && kind == config.DebridTorBox {
						continue // it learns the item of a queue entry from the listing
					}
					t.Run(fmt.Sprintf("%s/picked %v/%s/%s", kind, picked, content, tc.name), func(t *testing.T) {
						finishedAdd(t, kind, picked, content, tc.rows, tc.rival, tc.hidden)
					})
				}
			}
		}
	}
}

// markDead records content hash as dead, as a Play that failed on it does.
func markDead(t *testing.T, s Sources, hash string) {
	t.Helper()
	rel := pack
	rel.InfoHash = hash
	key := must(s.Vault.Put(core.WithExplicitPlay(t.Context()), vault.TorrentRecord(rel, []vault.TorrentFile{{Path: member, Size: 1 << 30}}, nil)))
	check(t, s.Vault.MarkHealth(t.Context(), key, vault.HealthDead))
}

// Content whose record is dead is never added: it is refused before the
// send. A record that dies while its add is out ends the add as unusable: no
// selection is sent for it, a finished item is not bound, and the release is
// spent. Either way the next release has its turn; a pick ends.
func TestDeadContent(t *testing.T) {
	for _, when := range []string{"before the send", "during the add", "before a resumed selection"} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprint(when, " picked ", picked), func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					j = must(s.Store.UpdateJob(ctx, j))
				}
				s.Download = func() bool { return true }
				now := executionTime
				s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
				resumed := when == "before a resumed selection"
				account := &rdItems{cut: resumed, files: map[string][]string{rankedHash(0): {member}, rankedHash(1): {member}}}
				account.added = func(n int) {
					if n == 1 && when == "during the add" {
						markDead(t, s, rankedHash(0))
					}
				}
				svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}}},
					debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, Now: func() time.Time { return now },
						ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: account}, ReadyPolls: 1, PollInterval: time.Millisecond}})
				t.Cleanup(svc.Close)
				check(t, svc.SetKeepAdds(true, config.DebridRealDebrid))
				s.Inventories, s.Add, s.Claim, s.ResumeSelection = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim, svc.ResumeKeepSelection
				src := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime, Content: Content(s.Vault, nil), ResumeStop: func(c debrid.KeepClaim, item, hash string, known debrid.KeepContent) string {
					return svc.KeepResumeStop(c, item, hash, known, true)
				}}
				if when == "before the send" {
					markDead(t, s, rankedHash(0))
				}
				for pass := 0; pass < 4 && !keep.Spent(j.Attempts, "r000", rankedHash(0)); pass++ {
					j = leaseJob(t, s, j)
					j = finish(t, s, j, s.NewPass().Run(ctx, j))
					if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) == 1 {
						claimed(t, svc, open[0])
						now = open[0].ReadAt.Add(time.Minute)
						in, err := src.Pass()(ctx, open[0])
						check(t, err)
						must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
						j = must(s.Store.Job(ctx, j.ID))
						if resumed && pass == 0 {
							markDead(t, s, rankedHash(0))
							account.cut = false
						}
					}
				}
				adds := 1
				if when == "before the send" {
					adds = 0
				}
				if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) != 0 || len(account.hashes) != adds || len(account.selects) != 0 || !keep.Spent(j.Attempts, "r000", rankedHash(0)) || picked != (j.Status == keep.JobFailed) {
					t.Fatalf("sent %d, selected %v, open %+v, job %+v", len(account.hashes), account.selects, open, j)
				}
				if picked {
					return
				}
				now = now.Add(time.Minute) // past the account's spacing of Keep adds
				j = leaseJob(t, s, j)
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				if b := must(s.Store.Bindings(ctx, j.KeepID))[0]; b.ReleaseID != "r001" {
					t.Fatalf("the next release: binding %+v, job %+v", b, j)
				}
			})
		}
	}
}

// Content known as private only from the descriptor of an earlier Play, of
// this release and before a restart, is not added for a download, and the
// files of its item are not selected, whoever asks: the add, the selection
// that follows, or the leader before it hands the selection back.
func TestStoredPrivateContent(t *testing.T) {
	for _, when := range []string{"before the send", "during the add", "before the hand-back", "after the hand-back"} {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprint(when, " picked ", picked), func(t *testing.T) {
				t.Cleanup(core.ForgetPrivateHashes)
				ctx := t.Context()
				s, j := execution(t)
				if picked {
					j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					j = must(s.Store.UpdateJob(ctx, j))
				}
				s.Download = func() bool { return true }
				now := executionTime
				s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
				db := store.OpenTest(t)
				store := func() {
					p := debrid.Payload{Key: "r000|s1e5|lang:[]:xx", ReleaseID: "r000", InfoHash: rankedHash(0), Size: 1, Private: true}
					must(db.ExecContext(context.Background(), `INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,1)`, p.Key, string(p.Encode())))
				}
				resumed := strings.HasSuffix(when, "the hand-back")
				account := &rdItems{cut: resumed, files: map[string][]string{rankedHash(0): {member}, rankedHash(1): {member}}}
				account.added = func(n int) {
					if n == 1 && when == "during the add" {
						store()
					}
				}
				svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}}},
					debrid.Options{DB: db, InstallID: s.InstallID, Now: func() time.Time { return now },
						ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: account}, ReadyPolls: 1, PollInterval: time.Millisecond}})
				t.Cleanup(svc.Close)
				check(t, svc.SetKeepAdds(true, config.DebridRealDebrid))
				s.Inventories, s.Add, s.Claim, s.ResumeSelection, s.StoredPrivate = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim, svc.ResumeKeepSelection, svc.StoredPrivate
				if when == "before the send" {
					store()
				}
				j = leaseJob(t, s, j)
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
				open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				if when == "before the send" {
					if len(open) != 0 || slices.Contains(account.hashes, rankedHash(0)) || len(account.selects) != len(account.hashes) || !keep.Spent(j.Attempts, "r000", rankedHash(0)) || picked != (j.Status == keep.JobFailed) {
						t.Fatalf("sent %v, selected %v, open %+v, job %+v", account.hashes, account.selects, open, j)
					}
					return
				}
				if len(open) != 1 {
					t.Fatalf("open %+v, job %+v", open, j)
				}
				if when == "before the hand-back" {
					store()
				}
				account.cut = false
				core.ForgetPrivateHashes()
				claimed(t, svc, open[0])
				now = open[0].ReadAt.Add(time.Minute)
				src := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime, Content: Content(s.Vault, svc.StoredPrivate), ResumeStop: func(c debrid.KeepClaim, item, hash string, known debrid.KeepContent) string {
					return svc.KeepResumeStop(c, item, hash, known, true)
				}}
				in, err := src.Pass()(ctx, open[0])
				check(t, err)
				must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
				open = must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				if when == "after the hand-back" {
					if len(open) != 1 || open[0].State != keep.DispatchResumeReady {
						t.Fatalf("not handed back: %+v", open)
					}
					store()
					j = leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
					j = finish(t, s, j, s.NewPass().Run(ctx, j))
					open = must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
					if j.SelectionStop != "a private item on the account waits for a file selection" {
						t.Fatalf("job %+v", j)
					}
				} else if len(open) == 1 && open[0].State == keep.DispatchResumeReady {
					t.Fatalf("handed back: %+v", open)
				}
				if len(open) != 1 || len(account.hashes) != 1 || len(account.selects) != 0 {
					t.Fatalf("sent %v, selected %v, open %+v", account.hashes, account.selects, open)
				}
			})
		}
	}
}

// The descriptors stored for playback are read whole once in a leader's
// term, before anything is added, selected or bound. While that fails
// nothing is, and it is tried again. So a torrent known as private from
// playing another release of it is not sent, and a finished copy of it is
// recorded as private.
func TestPrivateNoteOfATerm(t *testing.T) {
	for _, bound := range []bool{false, true} {
		t.Run(fmt.Sprint("finished copy ", bound), func(t *testing.T) {
			t.Cleanup(core.ForgetPrivateHashes)
			ctx := t.Context()
			account := &ownAccount{answer: "normal"}
			if bound {
				account.stranger = "downloaded"
			}
			o := newOwnRun(t, account, 1)
			reads, failing := 0, true
			o.s.StoredPrivate = o.svc.StoredPrivate
			o.s.StoredPrivates = &TermNote{Note: func(ctx context.Context) error {
				reads++
				if failing {
					return errBusy
				}
				return o.svc.NoteStoredPrivate(ctx)
			}}
			p := debrid.Payload{Key: "another release|s1e3", InfoHash: rankedHash(0), Size: 1, Private: true}
			must(o.sql.ExecContext(ctx, `INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,1)`, p.Key, string(p.Encode())))
			o.step(t, false)
			if b := must(o.s.Store.Bindings(ctx, o.j.KeepID))[0]; reads == 0 || len(account.sends) != 0 || b.HoldID != 0 || len(o.j.Attempts) != 0 && keep.Spent(o.j.Attempts, "r000", rankedHash(0)) {
				t.Fatalf("while the read fails: %d reads, sent %v, binding %+v, job %+v", reads, account.sends, b, o.j)
			}
			failing, reads = false, 0
			o.drive(t, time.Hour)
			b := must(o.s.Store.Bindings(ctx, o.j.KeepID))[0]
			if reads != 1 || len(account.sends) != 0 || bound != (b.HoldID != 0) {
				t.Fatalf("%d reads, sent %v, binding %+v, job %+v", reads, account.sends, b, o.j)
			}
			if bound && !must(o.s.Vault.Entry(core.WithExplicitPlay(ctx), vault.TorrentKey(rankedHash(0)))).Private {
				t.Fatal("bound as public")
			}
			check(t, o.s.StoredPrivates.once(ctx, o.s.Store.AsLeader("node", 2)))
			if reads != 2 {
				t.Fatalf("%d reads after another term began", reads)
			}
		})
	}
}

func finishedAdd(t *testing.T, kind string, picked bool, content string, rows []core.Release, rival, hidden bool) {
	ctx := t.Context()
	s, j := execution(t)
	if picked {
		j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
		j = must(s.Store.UpdateJob(ctx, j))
	}
	s.Download = func() bool { return true }
	adds, deletes := 0, 0
	var finished atomic.Bool
	scripted := scriptedProvider(t, s, j, kind, "pending", &adds)
	name := "Signal.S01E05.mkv"
	if content == "zipped" {
		name = zipped
	} else if content != "unusable" {
		name = "Signal.S01E02.mkv"
	}
	transport := providerTransport(func(r *http.Request) (*http.Response, error) {
		if removal(r) {
			deletes++
		}
		if finished.Load() {
			if body, h := finishedItem(kind, r, name, !hidden, rival); body != "" {
				return &http.Response{Request: r, StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
		}
		return scripted(r)
	})
	var clock atomic.Int64
	clock.Store(executionTime.UnixNano())
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}}}
	svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, Now: func() time.Time { return time.Unix(0, clock.Load()).UTC() },
		ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
	t.Cleanup(svc.Close)
	check(t, svc.SetKeepAdds(true, kind))
	s.Inventories, s.Add, s.Claim = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim
	j = finish(t, s, j, s.NewPass().Run(ctx, j))
	open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
	if adds != 1 || len(open) != 1 || open[0].State != keep.DispatchPending {
		t.Fatalf("followed add: sent %d, open %+v, job %+v", adds, open, j)
	}
	if open[0].ItemID != "" {
		claimed(t, svc, open[0])
	}
	finished.Store(true)
	if content == "dead" {
		markDead(t, s, rankedHash(0))
	}
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return slices.Clone(rows), nil
	}
	now := open[0].ReadAt
	for range 4 {
		now = now.Add(time.Hour)
		clock.Store(now.UnixNano())
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
		src := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime}
		in, _ := src.Pass()(ctx, open[0])
		must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
		j = leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
		j = finish(t, s, j, s.NewPass().Run(ctx, j))
		if open = must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) == 0 {
			break
		}
	}
	if len(open) != 0 || adds != 1 || j.Adds != 1 || deletes != 0 {
		t.Fatalf("open %+v, sent %d, deletes %d, job %s %s, adds %d, attempts %+v", open, adds, deletes, j.Status, j.Outcome, j.Adds, j.Attempts)
	}
	b := must(s.Store.Bindings(ctx, j.KeepID))[0]
	if content != "usable" {
		if b.HoldID != 0 || !keep.Spent(j.Attempts, "r000", "") || picked != (j.Status == keep.JobFailed) {
			t.Fatalf("not ended: binding %+v, job %+v", b, j)
		}
		return
	}
	by := keep.BoundByMatch
	if picked {
		by = keep.BoundByPick
	}
	if j.Status != keep.JobDone || b.ReleaseID != "r000" || b.BoundBy != by || must(s.Store.Hold(ctx, b.HoldID)).ContentKey != rankedHash(0) || must(s.Store.AllRoutes(ctx, b.HoldID))[0].ItemID != "77" {
		t.Fatalf("usable: job %+v, binding %+v", j, b)
	}
}

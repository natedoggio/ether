package match

import (
	"context"
	"errors"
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
)

// packShow is a show whose first season is one torrent on the account. The
// lead episode finds it by its search; every other search finds nothing.
type packShow struct {
	*testing.T
	Sources
	lead     int
	account  debrid.KeepInventory
	more     []debrid.KeepInventory
	files    []debrid.KeepFile
	episodes []core.RatingKey
	searched []int
	lists    int            // readings of an account
	asked    map[string]int // files and states, by account
}

func epFile(ep int) string { return fmt.Sprintf("Signal.S01E%02d.mkv", ep) }

func epTitle(key core.RatingKey) *core.Title {
	return &core.Title{Key: key, Type: core.TypeEpisode, ShowKey: core.ShowKey(2), Season: 1, Episode: int(key - core.EpisodeKey(2, 1, 0))}
}

func newPackShow(t *testing.T, episodes, files int) *packShow {
	core.ForgetPrivateHashes()
	t.Cleanup(core.ForgetPrivateHashes)
	s, _ := fixture(t)
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime, nil })
	w := &packShow{T: t, Sources: s, lead: 2, asked: map[string]int{}}
	for ep := 1; ep <= episodes; ep++ {
		w.episodes = append(w.episodes, core.EpisodeKey(2, 1, ep))
	}
	for ep := 1; ep <= files; ep++ {
		w.files = append(w.files, file(epFile(ep)))
	}
	w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
	w.account.Items = map[string][]debrid.KeepItem{fixtureHash: {{ID: "item", State: debrid.ObservedFinished}}}
	w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) { return epTitle(key), nil }
	w.Episodes = func(_ context.Context, show core.RatingKey) ([]core.RatingKey, error) {
		if show != core.ShowKey(2) {
			t.Errorf("episodes of %d", show)
		}
		return w.episodes, nil
	}
	w.Inventories = func(context.Context) []debrid.KeepInventory {
		return append([]debrid.KeepInventory{w.account}, w.more...)
	}
	w.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
		w.searched = append(w.searched, title.Episode)
		if title.Episode != w.lead {
			return nil, nil
		}
		return []core.Release{pack}, nil
	}
	w.RankHeld = func(_ context.Context, title *core.Title, _ core.KeepAsker, held []core.Release) ([]core.Release, error) {
		var rows []core.Release
		for _, r := range held {
			r.ID, r.Target = "parent", &core.ReleaseTarget{Season: 1, Episode: title.Episode, PackID: "parent"}
			r.ID = core.TargetReleaseID(r.ID, *r.Target)
			rows = append(rows, r)
		}
		return rows, nil
	}
	return w
}

// packFor is the pack as a search for ep returns it.
func packFor(ep int, hash string) core.Release {
	r := pack
	r.InfoHash, r.Target = hash, &core.ReleaseTarget{Season: 1, Episode: ep, PackID: "parent"}
	return r
}

// has is an account whose files are read by files. Every request is counted.
func (w *packShow) has(id string, files func(context.Context) ([]debrid.KeepFile, error)) debrid.KeepInventory {
	a := debrid.KeepInventory{ProviderID: id, Kind: config.DebridRealDebrid, Fingerprint: id + " user", CredentialFP: id + " cred",
		Files: func(ctx context.Context, _, _ string) ([]debrid.KeepFile, error) {
			w.asked[id]++
			return files(ctx)
		},
		State: func(context.Context, string, string) debrid.KeepLookup {
			w.asked[id]++
			return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: fixtureHash, State: debrid.ObservedFinished}
		}}
	a.Refresh = func(context.Context) debrid.KeepInventory { w.lists++; return a }
	return a
}

// job keeps an episode and gives it its job.
func (w *packShow) job(ep int) keep.Job {
	w.Helper()
	k := must(w.Store.Add(w.Context(), keep.Keep{TitleKey: core.EpisodeKey(2, 1, ep), Profile: "HD"}, keep.Reason{Reason: "owner", Source: "2"}))
	if jobs := must(w.Store.Jobs(w.Context(), k.ID)); len(jobs) != 0 {
		return jobs[len(jobs)-1]
	}
	return must(w.Store.AddJob(w.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
}

func (w *packShow) run(step runner.Step, j keep.Job) keep.Job {
	w.Helper()
	j = leaseJob(w.T, w.Sources, j)
	return finish(w.T, w.Sources, j, step.Run(w.Context(), j))
}

func (w *packShow) binding(j keep.Job) keep.Binding {
	w.Helper()
	return must(w.Store.Bindings(w.Context(), j.KeepID))[0]
}

// held records the pack for the lead and forgets what that took.
func (w *packShow) held() keep.Binding {
	w.Helper()
	j := w.run(w.NewPass(), w.job(w.lead))
	if j.Status != keep.JobDone {
		w.Fatalf("lead: %+v", j)
	}
	w.searched, w.lists = nil, 0
	clear(w.asked)
	return w.binding(j)
}

// ready counts the episodes whose stored evidence says Ready.
func (w *packShow) ready() (n int) {
	evidence := keep.Evidence{Configured: map[string]string{}}
	for _, a := range w.Inventories(w.Context()) {
		check(w.T, w.Store.RememberAccount(w.Context(), a.ProviderID, a.CredentialFP, a.Fingerprint, func() bool { return true }))
		evidence.Configured[a.ProviderID] = a.CredentialFP
	}
	for _, k := range must(w.Store.Page(w.Context(), 0, 1000, evidence)).Keeps {
		for _, r := range k.Rows {
			if r.State.Kind == keep.Ready {
				n++
			}
		}
	}
	return n
}

// An episode's job takes the pack another episode holds, with its own file and
// without a search. Whatever speaks against that or is not known leaves it to
// the search.
func TestDueEpisodeTakesTheHeldPack(t *testing.T) {
	files := func(answer []debrid.KeepFile, err error) func(w *packShow) {
		return func(w *packShow) {
			w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return answer, err })
		}
	}
	ranked := func(rows []core.Release, err error) func(w *packShow) {
		return func(w *packShow) {
			w.RankHeld = func(context.Context, *core.Title, core.KeepAsker, []core.Release) ([]core.Release, error) {
				return rows, err
			}
		}
	}
	off := file(epFile(4))
	off.Selected = false
	for _, tc := range []struct {
		name  string
		setup func(w *packShow)
		job   func(j *keep.Job)
		found bool
		asked int
	}{
		{name: "held", found: true, asked: 1},
		{name: "after a refused add", job: func(j *keep.Job) { j.Adds = 1 }, found: true, asked: 1},
		{name: "refused by its profile, pin or blocks", setup: ranked(nil, nil)},
		{name: "facts not stored", setup: ranked(nil, core.ErrSourceUnavailable)},
		{name: "a show that cannot be read", setup: func(w *packShow) {
			w.Episodes = func(context.Context, core.RatingKey) ([]core.RatingKey, error) { return nil, errors.New("catalogue") }
		}},
		{name: "gone when the account was read last", setup: func(w *packShow) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_routes SET status='gone'`))
		}},
		{name: "gone from the account", setup: files(nil, debrid.ErrGone), asked: 1},
		{name: "the account does not answer", setup: files(nil, core.ErrWaitingForSlot), asked: 1},
		{name: "its file not selected", setup: files([]debrid.KeepFile{file(epFile(2)), off}, nil), asked: 1},
		{name: "its file not in the pack", setup: files([]debrid.KeepFile{file(epFile(2)), file(epFile(3))}, nil), asked: 1},
		{name: "a file whose name does not say it", setup: files([]debrid.KeepFile{file("Season 1/04. Fourth.mkv")}, nil), asked: 1},
		{name: "another show's file", setup: files([]debrid.KeepFile{file(epFile(2)), file("Harbour.Lights.S01E04.mkv")}, nil), asked: 1},
		{name: "a file of two others, counted 4", setup: files([]debrid.KeepFile{file("04 - Signal.S01E03E05.mkv")}, nil), asked: 1},
		{name: "being removed", setup: func(w *packShow) {
			w.RemovalStarted = func(context.Context, string, string, string) (bool, error) { return true, nil }
		}, asked: 1},
		{name: "the one that a strict pin chooses", setup: func(w *packShow) {
			w.Bars = func(_ core.RatingKey, r core.Release) bool { return r.TorrentInfoHash() != fixtureHash }
		}, found: true, asked: 1},
		{name: "a hand pick", job: func(j *keep.Job) {
			r := pack
			r.ID, r.InfoHash = "picked", rankedHash(4)
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(r).encode()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPackShow(t, 8, 6)
			lead := w.held()
			if tc.setup != nil {
				tc.setup(w)
			}
			j := w.job(4)
			if tc.job != nil {
				tc.job(&j)
				j = must(w.Store.UpdateJob(t.Context(), j))
			}
			j = w.run(w.NewPass(), j)
			b := w.binding(j)
			if (b.HoldID != 0) != tc.found || (len(w.searched) == 0) != tc.found || (j.Status == keep.JobDone) != tc.found || w.asked["one"] != tc.asked {
				t.Fatalf("binding %+v, searched for %v, asked %v, job %+v", b, w.searched, w.asked, j)
			}
			if tc.found && (b.FilePath != epFile(4) || b.HoldID != lead.HoldID || w.ready() != 2) {
				t.Fatalf("binding %+v, %d ready", b, w.ready())
			}
		})
	}
}

// A title that has a copy, or an add of its own under way, is not looked up.
func TestNoLookForATitleWithItsOwnCopy(t *testing.T) {
	w := newPackShow(t, 8, 6)
	w.held()
	rank := w.RankHeld
	w.RankHeld = nil
	w.InstallID, w.lead = "local", 4
	w.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{}, false, nil
	}
	w.Download = func() bool { return true }
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: "one cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "own", Origin: "created", Proof: "strong", ClaimID: "claim"}, nil
	}
	w.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
		return []core.Release{packFor(title.Episode, rankedHash(5))}, nil
	}
	sent := w.run(w.NewPass(), w.job(4))
	w.account.Items[rankedHash(5)] = []debrid.KeepItem{{ID: "own", State: debrid.ObservedTransfer}}
	w.account.State = func(context.Context, string, string) debrid.KeepLookup {
		return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: rankedHash(5), State: debrid.ObservedTransfer}
	}
	if sent.Outcome != keep.JobDownloading || len(must(w.Store.TitleDispatches(t.Context(), sent.KeepID, sent.TitleKey))) != 1 {
		t.Fatalf("no add under way: %+v", sent)
	}
	w.RankHeld = func(ctx context.Context, title *core.Title, as core.KeepAsker, held []core.Release) ([]core.Release, error) {
		t.Errorf("looked for episode %d", title.Episode)
		return rank(ctx, title, as, held)
	}
	if sent = w.run(w.NewPass(), sent); sent.Outcome != keep.JobDownloading {
		t.Fatalf("its add is not followed: %+v", sent)
	}
	bound := w.job(2)
	w.run(w.NewPass(), must(w.Store.AddJob(t.Context(), keep.Job{KeepID: bound.KeepID, Kind: keep.JobAdd})))
}

// Many episodes due together ask for the held pack's files once, search for
// nothing and add nothing. For one that found it by an add of its own, the
// add reads the files too.
func TestDueEpisodesAskOnce(t *testing.T) {
	const episodes = 101
	for _, added := range []bool{false, true} {
		t.Run(fmt.Sprintf("added=%v", added), func(t *testing.T) {
			w := newPackShow(t, episodes, episodes)
			asked, searched, adds := 1, 0, 0
			if added {
				asked, searched = 2, 1
				w.InstallID, w.account.Items = "local", nil
				w.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
					return debrid.KeepClaim{}, false, nil
				}
				w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					adds++
					check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: "one cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}))
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", Origin: "created", Proof: "strong", ClaimID: "claim"}, nil
				}
				w.job(w.lead) // the first one due
			} else {
				w.held()
			}
			for ep := 1; ep <= episodes; ep++ {
				w.job(ep)
			}
			ctx, stop := context.WithTimeout(t.Context(), 2*time.Minute)
			defer stop()
			defer w.Store.OnEvidence(func(context.Context, []string) {
				if w.ready() == episodes {
					stop()
				}
			})()
			c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
			runner.Runner{Store: w.Store, Enabled: func() bool { return true }, Cluster: c, NewPass: w.LeaderPass}.Run(ctx)
			if n := w.ready(); n != episodes || w.asked["one"] != asked || len(w.searched) != searched || adds != searched {
				t.Fatalf("%d of %d ready, %d requests, searched for %v, %d adds", n, episodes, w.asked["one"], w.searched, adds)
			}
		})
	}
}

// The accounts that have the pack are asked one after the other, and only
// until one serves. The other one's place in the record stays as it is.
func TestHeldPackOnTwoAccounts(t *testing.T) {
	without := []debrid.KeepFile{file(epFile(2)), file(epFile(3))}
	for _, tc := range []struct {
		name          string
		files         []debrid.KeepFile
		err           error
		first, second int
		bound         string
	}{
		{name: "the first has it", first: 1, bound: "one"},
		{name: "gone from the first", err: debrid.ErrGone, first: 1, second: 1, bound: "two"},
		{name: "the first cannot be read", err: core.ErrWaitingForSlot, first: 1, second: 1, bound: "two"},
		{name: "the first lacks the file", files: without, first: 1, second: 1, bound: "two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPackShow(t, 8, 6)
			second := w.has("two", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
			second.Items = w.account.Items
			w.more = []debrid.KeepInventory{second}
			lead := w.held()
			before := must(w.Store.AllRoutes(t.Context(), lead.HoldID))
			if tc.err != nil || tc.files != nil {
				w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return tc.files, tc.err })
			}
			j := w.run(w.NewPass(), w.job(4))
			if b := w.binding(j); b.HoldID != lead.HoldID || b.FilePath != epFile(4) || w.asked["one"] != tc.first || w.asked["two"] != tc.second || len(w.searched) != 0 {
				t.Fatalf("binding %+v, asked %v, searched for %v", b, w.asked, w.searched)
			}
			after := must(w.Store.AllRoutes(t.Context(), lead.HoldID))
			if len(before) != 2 || len(after) != 2 || w.ready() != 2 {
				t.Fatalf("routes %+v, then %+v; %d ready", before, after, w.ready())
			}
			for i, r := range after {
				if r.Status != keep.RoutePresent || !r.Selection.Covers(epFile(2)) || r.ProviderID != before[i].ProviderID {
					t.Errorf("route %+v", r)
				}
			}
		})
	}
}

// A look that finds nothing leaves the search as it was: a time of its own, the
// accounts as they are, and no file list to ask for again.
func TestSearchAfterALook(t *testing.T) {
	type looking struct{}
	timed := lookContext
	defer func() { lookContext = timed }()
	lookContext = func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithCancel(context.WithValue(ctx, looking{}, true))
	}
	w := newPackShow(t, 8, 6)
	w.held()
	var step context.Context
	title := w.Title
	w.Title = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		step = ctx
		return title(ctx, key)
	}
	w.Search = func(ctx context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
		if _, limited := ctx.Deadline(); step.Err() == nil || ctx.Err() != nil || !limited {
			t.Errorf("the search goes on in the time of the look: %v, %v", step.Err(), ctx.Err())
		}
		return []core.Release{packFor(title.Episode, fixtureHash)}, nil
	}
	inventories := w.Inventories
	w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		if ctx.Value(looking{}) != nil {
			t.Error("the pass loads its accounts in the time of the look")
		}
		if ctx.Err() != nil { // as debrid.Service.KeepInventories
			return []debrid.KeepInventory{{Err: debrid.ErrListIncomplete}}
		}
		return inventories(ctx)
	}
	// The look does not go by this name; the search does.
	w.files = []debrid.KeepFile{file("Signal.S01E04v2.mkv")}
	j := w.run(w.NewPass(), w.job(4))
	if b := w.binding(j); b.FilePath != w.files[0].Path || w.asked["one"] != 1 {
		t.Fatalf("binding %+v, asked %v", b, w.asked)
	}
	// The time of the look ends while an account is asked, and before that.
	w.files = []debrid.KeepFile{file(epFile(5)), file(epFile(6))}
	files := w.account.Files
	for ep, asks := range map[int]bool{5: true, 6: false} {
		var end context.CancelFunc
		lookContext = func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, end = context.WithCancel(ctx)
			if !asks {
				end()
			}
			return ctx, end
		}
		w.account.Files = func(ctx context.Context, hash, id string) ([]debrid.KeepFile, error) {
			if asks {
				asks = false
				end()
				return nil, ctx.Err()
			}
			return files(ctx, hash, id)
		}
		if b := w.binding(w.run(w.NewPass(), w.job(ep))); b.FilePath != epFile(ep) {
			t.Fatalf("binding %+v", b)
		}
	}
}

// Accounts read in a time that has ended are not those of the pass.
func TestLoadCutShort(t *testing.T) {
	w := newPackShow(t, 8, 6)
	step := w.newPass()
	ctx, stop := context.WithCancel(t.Context())
	w.account.Err = debrid.ErrListIncomplete
	stop()
	if err := step.load(ctx, executionTime); !errors.Is(err, context.Canceled) || step.loaded {
		t.Fatalf("loaded %v, %v", step.loaded, err)
	}
	w.account.Err = nil
	if err := step.load(t.Context(), executionTime); err != nil || !step.loaded || step.accounts[0].Err != nil {
		t.Fatalf("accounts %+v, %v", step.accounts, err)
	}
}

// A look makes a few requests at most. Without any left it says nothing of the
// packs it did not get to.
func TestLookIsBounded(t *testing.T) {
	for _, without := range []int{lookRequests - 1, lookRequests} {
		t.Run(fmt.Sprint(without), func(t *testing.T) {
			w := newPackShow(t, 8, 8)
			rank, search := w.RankHeld, w.Search
			w.RankHeld = nil
			w.account.Files = func(ctx context.Context, hash, _ string) ([]debrid.KeepFile, error) {
				if err := debrid.SpendKeepRequest(ctx); err != nil {
					return nil, err
				}
				w.asked["one"]++
				if hash == fixtureHash {
					return w.files, nil
				}
				return w.files[:7], nil // without episode 8
			}
			for ep := 1; ep <= without+1; ep++ {
				hash := rankedHash(10 + ep)
				if ep > without {
					hash = fixtureHash
				}
				w.account.Items[hash] = []debrid.KeepItem{{ID: "item " + hash[36:], State: debrid.ObservedFinished}}
				w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					return []core.Release{packFor(ep, hash)}, nil
				}
				if j := w.run(w.NewPass(), w.job(ep)); j.Status != keep.JobDone {
					t.Fatalf("episode %d: %+v", ep, j)
				}
			}
			clear(w.asked)
			w.RankHeld, w.Search = rank, search
			b := w.binding(w.run(w.NewPass(), w.job(8)))
			if found := without < lookRequests; w.asked["one"] != lookRequests || (b.HoldID != 0) != found || (len(w.searched) == 0) != found {
				t.Fatalf("asked %v, searched for %v, binding %+v", w.asked, w.searched, b)
			}
		})
	}
}

// The look never reads an account, also one that an add has changed since.
func TestLookReadsNoList(t *testing.T) {
	w := newPackShow(t, 8, 6)
	w.held()
	step := w.newPass()
	check(t, step.load(t.Context(), executionTime))
	step.changed("one user", rankedHash(3))
	j := w.run(step, w.job(4))
	if b := w.binding(j); b.FilePath != epFile(4) || w.lists != 0 || len(w.searched) != 0 {
		t.Fatalf("binding %+v, %d lists read, searched for %v", b, w.lists, w.searched)
	}
	// Another torrent's add keeps the pack's files; its own does not.
	step.changed("one user", rankedHash(3))
	w.run(step, w.job(5))
	if w.asked["one"] != 1 {
		t.Errorf("asked %v", w.asked)
	}
	step.changed("one user", fixtureHash)
	w.run(step, w.job(6))
	if w.asked["one"] != 2 || w.lists != 0 {
		t.Errorf("asked %v, %d lists read", w.asked, w.lists)
	}
}

// Of two held packs an episode takes the better one. If that one cannot be
// read, the search decides, not the lesser one.
func TestTwoHeldPacks(t *testing.T) {
	better := rankedHash(7)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "both there", want: better},
		{name: "the better one gone", err: debrid.ErrGone, want: fixtureHash},
		{name: "the better one not readable", err: core.ErrWaitingForSlot},
		{name: "no request left for the better one", err: debrid.ErrKeepRequestsSpent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPackShow(t, 8, 6)
			search := w.Search
			w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
				rows, err := search(ctx, title, as)
				if title.Episode == 1 {
					rows = []core.Release{packFor(1, better)}
				}
				return rows, err
			}
			var gone error
			w.account.Items[better] = []debrid.KeepItem{{ID: "better", State: debrid.ObservedFinished}}
			w.account.Files = func(_ context.Context, hash, _ string) ([]debrid.KeepFile, error) {
				if hash == better && gone != nil {
					return nil, gone
				}
				return w.files, nil
			}
			rank := w.RankHeld
			w.RankHeld = nil // episode 1 finds its own
			w.run(w.NewPass(), w.job(1))
			w.held()
			w.RankHeld = func(ctx context.Context, title *core.Title, as core.KeepAsker, held []core.Release) ([]core.Release, error) {
				rows, err := rank(ctx, title, as, held)
				slices.SortFunc(rows, func(a, _ core.Release) int {
					if a.InfoHash == better {
						return -1
					}
					return 1
				})
				return rows, err
			}
			gone = tc.err
			j := w.run(w.NewPass(), w.job(4))
			got := ""
			if b := w.binding(j); b.HoldID != 0 {
				got = must(w.Store.Hold(t.Context(), b.HoldID)).ContentKey
			}
			if got != tc.want || (len(w.searched) == 0) != (tc.want != "") {
				t.Fatalf("took %q, want %q; searched for %v", got, tc.want, w.searched)
			}
		})
	}
}

// A torrent somebody picked by hand for one episode is not offered to the
// others, until it is another one's ordinary match as well.
func TestHandPickedPackIsNotOffered(t *testing.T) {
	w := newPackShow(t, 8, 6)
	j := w.job(w.lead)
	j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(pack).encode()
	if j = w.run(w.NewPass(), must(w.Store.UpdateJob(t.Context(), j))); w.binding(j).BoundBy != keep.BoundByPick {
		t.Fatalf("lead %+v", w.binding(j))
	}
	if b := w.binding(w.run(w.NewPass(), w.job(4))); b.HoldID != 0 {
		t.Fatalf("took the pick: %+v", b)
	}
	search := w.Search
	w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
		if title.Episode != 5 {
			return search(ctx, title, as)
		}
		return []core.Release{packFor(5, fixtureHash)}, nil
	}
	w.run(w.NewPass(), w.job(5))
	if b := w.binding(w.run(w.NewPass(), w.job(6))); b.FilePath != epFile(6) {
		t.Fatalf("episode 6 %+v", b)
	}
}

// Whether a name leaves room for more episodes.
func TestSeveralEpisodes(t *testing.T) {
	for name, want := range map[string]bool{
		"Signal.S01.1080p": true, "Signal.S01E01-E03.1080p": true, "Signal.S01E02.1080p": false,
		"[Sub] Signal - 07 [1080p]": false, "[Sub] Signal - 1071 [1080p]": false, "[Sub] Signal (01-12) [1080p]": true, "Signal.Complete.1080p": true,
	} {
		if keep.SeveralEpisodes(name) != want {
			t.Errorf("%s: %v", name, !want)
		}
	}
}

// Which names prove S01E03 of the show Signal to a copy nobody searched for. Keep's ordinary
// choice takes the same file for each that does.
func TestNamesEpisode(t *testing.T) {
	for name, want := range map[string]bool{
		"Signal.S01E03.1080p.mkv":                   true,
		"signal.s01e03.1080p.mkv":                   true,
		"S01E03.mkv":                                true,
		"Signal S01E03 - Third [1080p].mkv":         true,
		"Signal_S01E03_1080p.mkv":                   true,
		"Signal.S01E02-E04/Signal.S01E03.mkv":       true,
		"Signal.S01E03-E04.mkv":                     true,
		"Signal.S01E02E03.mkv":                      true,
		"Signal.S01E02-E04.mkv":                     false, // 3 is not in the name
		"Signal.S01E02E04.mkv":                      false,
		"03 - Signal.S01E02E04.1080p.mkv":           false,
		"Signal.S01E01E03.mkv":                      true,
		"Signal.S01E01-E03.mkv":                     true,
		"02 - Signal.S01E03.1080p.mkv":              false,
		"Harbour.Lights.S01E03.1080p.mkv":           false, // another show in the pack
		"Signal.Lights.S01E03.mkv":                  false,
		"[Sub] Signal S01E03.mkv":                   false,
		"Signal.2020.S01E03.mkv":                    true,
		"SIGNAL (2020) - S01E03.mkv":                true,
		"Signal.S01E02.1080p.mkv":                   false,
		"Signal.S02E03.1080p.mkv":                   false,
		"Signal.S01E04-E05.mkv":                     false,
		"Signal.S01E03.5.1080p.mkv":                 false, // episode 3.5
		"Signal S01E03 5 [1080p].mkv":               false,
		"Signal.S01E035.1080p.mkv":                  false,
		"Signal.S01E03v2.mkv":                       false,
		"Signal.S01E03.S01E04.mkv":                  false,
		"Signal.S01E03-E04E05.mkv":                  false,
		"Signal.S01E03.E04.mkv":                     false,
		"Signal.S02.S01E03.mkv":                     false,
		"SignalS02E05.S01E03.mkv":                   false,
		"Signal.1x04.S01E03.mkv":                    false,
		"Signal Episode 4 (S01E03).mkv":             false,
		"Season 1/Signal.E03.mkv":                   false,
		"Signal.E03.1080p.mkv":                      false,
		"Signal.1x03.mkv":                           false,
		"Season 1/03 - Third.mkv":                   false,
		"Season 1/03. Third.mkv":                    false,
		"Season 1/03.Third.mkv":                     false,
		"Season 1/07.Ghost.1080p.mkv":               false,
		"Season 4 Part 2/Signal.E03.1080p.mkv":      false,
		"[Sub] Signal - 03 [1080p].mkv":             false,
		"12 - Signal - 03 [1080p].mkv":              false,
		"Part 3 - Signal - 03 [1080p].mkv":          false,
		"[Sub] Signal S01 Part 2 - 03 [1080p].mkv":  false,
		"Signal.S01.Cour.2.E03.1080p.mkv":           false,
		"Signal.2020.01.07.1080p.mkv":               false,
		"Signal.S01E03/signal.mkv":                  false,
		"Signal.S01/Pilot.mkv":                      false,
		"Signal.S01E03.2020.1080p.10bit.DDP5.1.mkv": true, // a year is no date
		"Signal.S01E03.1080p.H.264.mkv":             true,
		// A full date, whatever it says.
		"Signal.S01E03.2020.01.07.1080p.mkv":            false,
		"Signal.S01E03.2020.01.07.2020.01.05.1080p.mkv": false,
		"2020.01.05.Signal.S01E03.1080p.mkv":            false,
		"2020-01-05 Signal S01E03.mkv":                  false,
		"Signal.S01E03.05.01.2020.mkv":                  false,
		"Signal.S01E03.20200105.mkv":                    false,
		"Signal.S01E03.200105.mkv":                      false,
		"Signal.S01E03.5.Jan.2020.mkv":                  false,
		"Signal S01E03 (January 5, 2020).mkv":           false,
	} {
		if got := namesEpisode(name, "Signal.S01.1080p", 1, 3); got != want {
			t.Errorf("%s: %v", name, got)
		}
		if !want {
			continue
		}
		list := []debrid.KeepFile{file("Signal.S01E01.mkv"), file(name), file("Signal.S01E06.mkv")}
		if got, _, ok := choose(&core.Title{Type: core.TypeEpisode, Season: 1, Episode: 3}, core.Release{Name: "Signal.S01.1080p", Target: &core.ReleaseTarget{Season: 1, Episode: 3}}, list, false); !ok || got.Path != name {
			t.Errorf("%s: Keep chooses %q, %v", name, got.Path, ok)
		}
	}
	for _, tc := range []struct {
		file, release string
		episode       int
		want          bool
	}{
		{"Signal.S01E12.1080p.mkv", "Signal.S01.1080p", 12, true},
		{"Signal.S01E12.5.1080p.mkv", "Signal.S01.1080p", 12, false},
		{"Signal.S01E02E04.mkv", "Signal.S01.1080p", 2, true},
		{"Signal.S01E02E04.mkv", "Signal.S01.1080p", 4, true},
		{"Signal.S01E02-E04.mkv", "Signal.S01.1080p", 4, true},
		{"The Signal S01E03.mkv", "The.Signal.2020.S01-S03.1080p", 3, true},
		{"The Signal S01E03.mkv", "The Signal (2020) Season 1 [1080p]", 3, true},
		{"[Sub] Signal - S01E03.mkv", "[Sub] Signal S01 [1080p]", 3, true},
		{"2012.S01E03.mkv", "2012.S01.1080p", 3, true},
		{"2010.S01E03.mkv", "2012.S01.1080p", 3, false},
		{"Signal.S01E03.mkv", "Signal.Complete.1080p", 3, false},
		{"S01E03.mkv", "Signal.Complete.1080p", 3, true},
	} {
		if got := namesEpisode(tc.file, tc.release, 1, tc.episode); got != tc.want {
			t.Errorf("episode %d by %s in %s: %v", tc.episode, tc.file, tc.release, got)
		}
	}
}

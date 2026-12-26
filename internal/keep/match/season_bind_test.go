package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// holds has the second episode hold the pack, and forgets what that took.
func (w *seasonShow) holds() {
	w.Helper()
	if j := w.run(w.NewPass(), w.give(2, fixtureHash)); j.Status != keep.JobDone {
		w.Fatalf("lead %+v", j)
	}
	clear(w.asked)
	w.lists = 0
}

func (w *seasonShow) bindAll(episodes int) (map[int]keep.Filled, error) {
	w.Helper()
	return w.bind(fixtureHash, episodes)
}

func (w *seasonShow) bind(hash string, episodes int) (map[int]keep.Filled, error) {
	w.Helper()
	var ids []int64
	for ep := 1; ep <= episodes; ep++ {
		ids = append(ids, w.of(ep).ID)
	}
	got, err := w.BindEpisodes(w.Context(), w.show.ID, keep.SeasonSeen{}, hash, ids)
	out := map[int]keep.Filled{}
	for i, id := range ids {
		out[i+1] = got[id]
	}
	return out, err
}

func count(got map[int]keep.Filled, want keep.Filled) (n int) {
	for _, f := range got {
		if f == want {
			n++
		}
	}
	return n
}

// A pack fills every episode with its own file, and its files are read once.
func TestBindEpisodes(t *testing.T) {
	for _, episodes := range []int{24, keep.BindMost} {
		t.Run(fmt.Sprint(episodes), func(t *testing.T) {
			w := newSeasonShow(t, episodes, episodes)
			w.holds()
			got, err := w.bindAll(episodes)
			if err != nil || count(got, keep.FilledBound) != episodes-1 || got[2] != keep.FilledSkipped {
				t.Fatal(got, err)
			}
			if w.asked["one"] != 1 || w.lists != 0 {
				t.Errorf("%d requests, %d lists", w.asked["one"], w.lists)
			}
			for ep := 1; ep <= episodes; ep++ {
				if b := must(w.Store.Bindings(t.Context(), w.of(ep).ID))[0]; b.FilePath != epFile(ep) || b.HoldID == 0 {
					t.Fatalf("episode %d: %+v", ep, b)
				}
			}
			if n := w.ready(); n != episodes {
				t.Errorf("%d ready", n)
			}
		})
	}
}

// What an episode is told when it does not get a file, and why the others do.
func TestBindEpisodesEach(t *testing.T) {
	unread := func(err error) func(*seasonShow) {
		return func(w *seasonShow) {
			w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return nil, err })
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(w *seasonShow)
		want  map[int]keep.Filled // the rest is bound
		all   keep.Filled         // or nothing is, for this reason
	}{
		{name: "all"},
		{name: "one is not in it", setup: func(w *seasonShow) { w.files = slices.Delete(w.files, 3, 4) }, want: map[int]keep.Filled{4: keep.FilledAbsent}},
		{name: "one not selected", setup: func(w *seasonShow) { w.files[3].Selected = false }, want: map[int]keep.Filled{4: keep.FilledAbsent}},
		{name: "another show's in its place", setup: func(w *seasonShow) { w.files[3] = file("Harbour.Lights.S01E04.mkv") }, want: map[int]keep.Filled{4: keep.FilledAbsent}},
		{name: "two shows in it", setup: func(w *seasonShow) {
			for ep := 1; ep <= 6; ep++ {
				w.files = append(w.files, file(fmt.Sprintf("Harbour.Lights.S01E%02d.mkv", ep+6)))
			}
		}},
		{name: "a name that says the number alone", setup: func(w *seasonShow) { w.files[3] = file("04. Fourth.mkv") }, want: map[int]keep.Filled{}},
		{name: "blocked for one while the files are read", setup: func(w *seasonShow) {
			w.Bars = func(key core.RatingKey, _ core.Release) bool { return key == core.EpisodeKey(2, 1, 4) }
		}, want: map[int]keep.Filled{4: keep.FilledSkipped}},
		{name: "no torrents for one since the files were read", setup: func(w *seasonShow) {
			off := false
			w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { off = true; return w.files, nil })
			w.MayCome = func(key core.RatingKey, _ core.KeepAsker, _ core.Release) bool {
				return !off || key != core.EpisodeKey(2, 1, 4)
			}
		}, want: map[int]keep.Filled{4: keep.FilledSkipped}},
		{name: "Keep is switched off while the files are read", setup: func(w *seasonShow) {
			on := true
			w.On = func() bool { return on }
			w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { on = false; return w.files, nil })
		}, all: keep.FilledUnclear},
		{name: "refused for one by its rules", setup: func(w *seasonShow) {
			rank := w.RankHeld
			w.RankHeld = func(ctx context.Context, title *core.Title, as core.KeepAsker, held []core.Release) ([]core.Release, error) {
				if title.Episode == 4 {
					return nil, nil
				}
				return rank(ctx, title, as, held)
			}
		}, want: map[int]keep.Filled{4: keep.FilledSkipped}},
		{name: "a fact not stored for one", setup: func(w *seasonShow) {
			rank := w.RankHeld
			w.RankHeld = func(ctx context.Context, title *core.Title, as core.KeepAsker, held []core.Release) ([]core.Release, error) {
				if title.Episode == 4 {
					return nil, core.ErrSourceUnavailable
				}
				return rank(ctx, title, as, held)
			}
		}, want: map[int]keep.Filled{4: keep.FilledUnclear}},
		{name: "one has a job", setup: func(w *seasonShow) { w.give(4, rankedHash(3)) }, want: map[int]keep.Filled{4: keep.FilledSkipped}},
		{name: "one is picked while the files are read", setup: func(w *seasonShow) {
			w.account = w.has("one", func(ctx context.Context) ([]debrid.KeepFile, error) {
				must(w.Store.AddJob(ctx, keep.Job{KeepID: w.of(4).ID, Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: pickOf(packFor(4, rankedHash(3))).encode()}))
				return w.files, nil
			})
		}, want: map[int]keep.Filled{4: keep.FilledSkipped}},
		{name: "the account does not answer", setup: unread(core.ErrWaitingForSlot), all: keep.FilledUnclear},
		{name: "gone from the account", setup: unread(debrid.ErrGone), all: keep.FilledUnclear},
		{name: "being removed", setup: func(w *seasonShow) {
			w.RemovalStarted = func(context.Context, string, string, string) (bool, error) { return true, nil }
		}, all: keep.FilledUnclear},
		{name: "its files not known yet", setup: unread(debrid.ErrFilesIncomplete), all: keep.FilledUnclear},
		{name: "dead", setup: func(w *seasonShow) {
			check(w.T, w.Vault.MarkHealth(w.Context(), vault.TorrentKey(fixtureHash), vault.HealthDead))
		}, all: keep.FilledUseless},
		{name: "one episode by its name", setup: func(w *seasonShow) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_holds SET name='Signal.S01E02.1080p'`))
		}, all: keep.FilledUseless},
		{name: "picked by hand for its one title", setup: func(w *seasonShow) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_bindings SET bound_by='pick' WHERE hold_id IS NOT NULL`))
		}, all: keep.FilledSkipped},
		{name: "not held any more", setup: func(w *seasonShow) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_routes SET status='gone'`))
		}, all: keep.FilledUnclear},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSeasonShow(t, 6, 6)
			w.holds()
			if tc.setup != nil {
				tc.setup(w)
			}
			got, err := w.bindAll(6)
			if err != nil {
				t.Fatal(err)
			}
			for ep := 1; ep <= 6; ep++ {
				want := keep.FilledBound
				if f, ok := tc.want[ep]; ok {
					want = f
				}
				if tc.all != "" {
					want = tc.all
				}
				if ep == 2 {
					want = keep.FilledSkipped // it holds it
				}
				if got[ep] != want {
					t.Errorf("episode %d: %q, want %q", ep, got[ep], want)
				}
				if bound := must(w.Store.Bindings(t.Context(), w.of(ep).ID))[0].HoldID != 0; bound != (want == keep.FilledBound || ep == 2) {
					t.Errorf("episode %d: bound %t", ep, bound)
				}
			}
			if n := w.asked["one"]; n > 1 {
				t.Errorf("%d requests", n)
			}
		})
	}
}

// An episode the first account's item lacks is taken from the second's.
func TestBindEpisodesOnTwoAccounts(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	second := w.has("two", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
	second.Items = w.account.Items
	w.more = []debrid.KeepInventory{second}
	w.holds()
	w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return w.files[:4], nil })
	got, err := w.bindAll(6)
	if err != nil || count(got, keep.FilledBound) != 5 || w.asked["one"] != 1 || w.asked["two"] != 1 {
		t.Fatal(got, err, w.asked)
	}
	if n := w.ready(); n != 6 {
		t.Errorf("%d ready", n)
	}
}

// What one account's item lacks is not absent while nobody knows the files of
// another's, and the providers of one account are the same item.
func TestBindEpisodesPartly(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	second := w.has("two", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
	second.Items = w.account.Items
	w.more = []debrid.KeepInventory{second}
	w.holds()
	w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return w.files[:4], nil })
	w.more[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return nil, debrid.ErrFilesIncomplete
	}
	got, err := w.bindAll(6)
	if err != nil || count(got, keep.FilledBound) != 3 || got[5] != keep.FilledUnclear || got[6] != keep.FilledUnclear {
		t.Fatal(got, err)
	}

	// An item on an account whose user nobody knows at the moment.
	w = newSeasonShow(t, 6, 6)
	second = w.has("two", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
	second.Fingerprint, second.Items = "another user", w.account.Items
	w.more = []debrid.KeepInventory{second}
	w.holds()
	w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return w.files[:4], nil })
	w.more[0].Fingerprint, w.more[0].CredentialFP = "", "new cred"
	if got, err := w.bindAll(6); err != nil || count(got, keep.FilledBound) != 3 || got[5] != keep.FilledUnclear || got[6] != keep.FilledUnclear {
		t.Fatal("an account not identified:", got, err)
	}

	w = newSeasonShow(t, 6, 6)
	w.holds()
	alias := w.account
	alias.ProviderID = "alias"
	w.more, w.account = []debrid.KeepInventory{w.account}, alias
	if got, err := w.bindAll(6); err != nil || count(got, keep.FilledBound) != 5 {
		t.Fatal("under an alias:", got, err)
	}
}

func TestBindEpisodesTooMany(t *testing.T) {
	w := newSeasonShow(t, keep.BindMost+1, 2)
	w.holds()
	if got, err := w.bindAll(keep.BindMost + 1); err == nil || count(got, keep.FilledBound) != 0 || len(w.asked) != 0 {
		t.Fatal(got, err)
	}
}

// A failed commit binds nothing and says so; the next call binds all.
func TestBindEpisodesCut(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	w.holds()
	cut := errors.New("cut")
	remove := w.Store.OnEvidenceTx(func(context.Context, *sql.Tx, []string) error { return cut })
	got, err := w.bindAll(6)
	remove()
	if !errors.Is(err, cut) || count(got, keep.FilledUnclear) != 5 {
		t.Fatal(got, err)
	}
	if n := w.ready(); n != 1 {
		t.Fatalf("%d ready", n)
	}
	if got, err = w.bindAll(6); err != nil || count(got, keep.FilledBound) != 5 {
		t.Fatal(got, err)
	}
}

// betterShow is a show whose episodes all have a copy at 720p from one torrent, but for
// the second, which has the pack at 1080p since.
func betterShow(t *testing.T, episodes int) *seasonShow {
	const old = "00000000000000000000000000000000000000ff"
	w := newSeasonShow(t, episodes, episodes)
	ctx := t.Context()
	w.account.Items[old] = []debrid.KeepItem{{ID: "old", State: debrid.ObservedFinished}}
	exec := func(q string) { must(dbOf(w.Store).ExecContext(ctx, q)) }
	if j := w.run(w.NewPass(), w.give(1, old)); j.Status != keep.JobDone {
		t.Fatalf("the first %+v", j)
	}
	if got, err := w.bind(old, episodes); err != nil || count(got, keep.FilledBound) != episodes-1 {
		t.Fatal(got, err)
	}
	exec(`UPDATE keep_holds SET name='Signal.S01.720p.WEB-DL.H264-OLD'`)
	exec(`UPDATE keep_bindings SET release_name=''`)
	exec(`UPDATE keep_bindings SET hold_id=NULL,ever_held=0,revision=revision+1 WHERE title_key=` + fmt.Sprint(int64(core.EpisodeKey(2, 1, 2))))
	w.holds()
	exec(`UPDATE keep_holds SET name='Signal.S01.1080p.WEB-DL.H264-NEW' WHERE content_key='` + fixtureHash + `'`)
	exec(`UPDATE keep_bindings SET release_name='' WHERE title_key=` + fmt.Sprint(int64(core.EpisodeKey(2, 1, 2))))
	w.Store.IndexList(func() keep.ListAccounts { return keep.ListAccounts{Configured: map[string]string{"one": "one cred"}} })
	check(t, w.Store.RememberAccount(ctx, "one", "one cred", "one user", func() bool { return true }))
	w.Better = func(_ *core.Title, profile string, held, c core.KeepCopy) (core.KeepComparison, error) {
		if profile != "HD" || held.File == "" || held.Size == 0 {
			t.Errorf("compared with %+v for %q", held, profile)
		}
		if releaseparse.Parse(c.Name).Height <= releaseparse.Parse(held.Name).Height {
			return core.KeepComparison{Why: core.KeepWhySame}, nil
		}
		return core.KeepComparison{Better: true, Why: core.KeepWhyQuality}, nil
	}
	return w
}

func (w *seasonShow) improve(episodes int) (map[int]keep.Filled, error) {
	w.Helper()
	var ids []int64
	for ep := 1; ep <= episodes; ep++ {
		ids = append(ids, w.of(ep).ID)
	}
	got, err := w.BetterEpisodes(w.Context(), w.show.ID, fixtureHash, ids)
	out := map[int]keep.Filled{}
	for i, id := range ids {
		out[i+1] = got[id]
	}
	return out, err
}

// Once the episodes got the better pack, which takes a transaction for each few of them, the
// torrent that they had may leave its account: if they are all that ever had it.
func TestBetterEpisodesLeaveTheirPack(t *testing.T) {
	const episodes = 5
	w := betterShow(t, episodes)
	ctx := t.Context()
	db := dbOf(w.Store)
	goes := func(provider string) (bool, bool) { return provider == "one", true }
	must(db.ExecContext(ctx, `UPDATE keep_routes SET origin='added',claim_id='claim' WHERE item_id='old'`))
	if _, ok, _ := w.Store.NextReplaced(time.Now()); ok {
		t.Fatal("something was replaced before")
	}
	for _, half := range [][]int{{1, 3}, {4, 5}} {
		var ids []int64
		for _, ep := range half {
			ids = append(ids, w.of(ep).ID)
		}
		if got, err := w.BetterEpisodes(ctx, w.show.ID, fixtureHash, ids); err != nil || got[ids[0]] != keep.FilledBound || got[ids[1]] != keep.FilledBound {
			t.Fatal(got, err)
		}
		c, ok, _ := w.Store.NextReplaced(time.Now())
		_, why, waits, _, err := w.Store.AskReplaced(ctx, c, "", goes)
		if check(t, err); !ok || half[0] == 1 && (len(c.Titles) != 2 || why != keep.StaysUsed || !waits) {
			t.Errorf("after episodes %d: %d titles, %q", half, len(c.Titles), why)
		}
		if half[0] == 1 {
			continue
		}
		// The second episode had it too, and lost it in another way (betterShow).
		if len(c.Titles) != episodes-1 || why != keep.StaysElse || waits {
			t.Errorf("after all: %d titles, %q", len(c.Titles), why)
		}
		must(db.ExecContext(ctx, `UPDATE keep_holds SET attached=attached-1 WHERE id=?`, c.Old))
		ask, why, _, none, err := w.Store.AskReplaced(ctx, c, "", goes)
		if check(t, err); why != "" || none || ask.Old.ItemID != "old" || ask.NewHash != fixtureHash {
			t.Errorf("without that one: %+v, %q", ask, why)
		}
	}
}

// The episodes that have a copy get their own file of a pack that one of them was bound
// to, each if it is better for it by its name and by the file, and may take the place of
// what it has. Nothing is added, and the files are read once, or not at all if the name
// says that it is no better.
func TestBetterEpisodes(t *testing.T) {
	four := core.EpisodeKey(2, 1, 4)
	exec := func(q string, args ...any) func(*seasonShow) {
		return func(w *seasonShow) { must(dbOf(w.Store).ExecContext(w.Context(), q, args...)) }
	}
	// during has something happen while the files are read.
	during := func(do func(*seasonShow)) func(*seasonShow) {
		return func(w *seasonShow) {
			old := w.account.Items
			w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { do(w); return w.files, nil })
			w.account.Items = old
		}
	}
	compare := func(says func(t *core.Title, c core.KeepCopy) (core.KeepComparison, error)) func(*seasonShow) {
		return func(w *seasonShow) {
			better := w.Better
			w.Better = func(t *core.Title, profile string, held, c core.KeepCopy) (core.KeepComparison, error) {
				if is, err := says(t, c); err != nil || is.Why != "" {
					return is, err
				}
				return better(t, profile, held, c)
			}
		}
	}
	skipped := map[int]keep.Filled{4: keep.FilledSkipped}
	pinned := exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1) ON CONFLICT DO NOTHING`, int64(four))
	broken := errors.New("no such profile")
	for _, tc := range []struct {
		name  string
		setup func(*seasonShow)
		want  map[int]keep.Filled // the rest is bound
		all   keep.Filled         // or nothing is, for this reason
		asks  int                 // of the account
		err   error
	}{
		{name: "all", asks: 1},
		{name: "no better by its name", setup: exec(`UPDATE keep_holds SET name='Signal.S01.720p.WEB-DL.H264-NEW'`), all: keep.FilledSkipped},
		{name: "one has a better copy", setup: exec(`UPDATE keep_bindings SET release_name='Signal.S01E04.2160p.WEB-DL.H264-GRP',named_hold=hold_id WHERE title_key=?`, int64(four)), want: skipped, asks: 1},
		{name: "no better by the file of one", setup: compare(func(t *core.Title, c core.KeepCopy) (core.KeepComparison, error) {
			if t.Episode == 4 && c.Size > 0 {
				return core.KeepComparison{Why: core.KeepWhySize}, nil
			}
			return core.KeepComparison{}, nil
		}), want: skipped, asks: 1},
		{name: "the profile replaces nothing", setup: compare(func(*core.Title, core.KeepCopy) (core.KeepComparison, error) {
			return core.KeepComparison{Why: core.KeepWhyOff}, nil
		}), all: keep.FilledSkipped},
		{name: "nothing can be compared", setup: compare(func(*core.Title, core.KeepCopy) (core.KeepComparison, error) {
			return core.KeepComparison{}, broken
		}), all: keep.FilledSkipped, err: broken},
		{name: "one cannot be compared", setup: compare(func(t *core.Title, _ core.KeepCopy) (is core.KeepComparison, err error) {
			if t.Episode == 4 {
				err = broken
			}
			return is, err
		}), want: skipped, asks: 1, err: broken},
		{name: "one cannot be compared by its file", setup: compare(func(t *core.Title, c core.KeepCopy) (is core.KeepComparison, err error) {
			if t.Episode == 4 && c.Size > 0 {
				err = broken
			}
			return is, err
		}), want: skipped, asks: 1, err: broken},
		{name: "Keep is switched off", setup: compare(func(*core.Title, core.KeepCopy) (core.KeepComparison, error) {
			return core.KeepComparison{}, keep.ErrOff
		}), all: keep.FilledWaits},
		{name: "Keep is switched off while the files are read", setup: compare(func(_ *core.Title, c core.KeepCopy) (is core.KeepComparison, err error) {
			if c.Size > 0 {
				err = keep.ErrOff
			}
			return is, err
		}), all: keep.FilledWaits, asks: 1},
		{name: "one is not in it", setup: func(w *seasonShow) { w.files = slices.Delete(w.files, 3, 4) }, want: map[int]keep.Filled{4: keep.FilledAbsent}, asks: 1},
		{name: "another show's in its place", setup: func(w *seasonShow) { w.files[3] = file("Harbour.Lights.S01E04.mkv") }, want: map[int]keep.Filled{4: keep.FilledAbsent}, asks: 1},
		{name: "one let it go before", setup: func(w *seasonShow) {
			exec(`INSERT INTO keep_replaced(keep_id,protocol,content_key,name,why,at) VALUES(?,'torrent',?,'before','quality',0)`, w.of(4).ID, fixtureHash)(w)
		}, want: skipped, asks: 1},
		{name: "one is chosen by a person", setup: exec(`UPDATE keep_bindings SET bound_by='pick' WHERE title_key=?`, int64(four)), want: skipped, asks: 1},
		{name: "one is chosen while the files are read", setup: during(exec(`UPDATE keep_bindings SET bound_by='pick' WHERE title_key=?`, int64(four))), want: skipped, asks: 1},
		{name: "one is pinned while the files are read", setup: during(pinned), want: skipped, asks: 1},
		{name: "a person looks for one while the files are read", setup: during(func(w *seasonShow) {
			must(w.Store.AddJob(w.Context(), keep.Job{KeepID: w.of(4).ID, Kind: keep.JobAdd}))
		}), want: map[int]keep.Filled{4: keep.FilledWaits}, asks: 1},
		{name: "a job of one is at work", setup: func(w *seasonShow) {
			must(w.Store.AddJob(w.Context(), keep.Job{KeepID: w.of(4).ID, Kind: keep.JobAdd}))
		}, want: map[int]keep.Filled{4: keep.FilledWaits}, asks: 1},
		{name: "blocked for one", setup: func(w *seasonShow) {
			w.Bars = func(key core.RatingKey, _ core.Release) bool { return key == four }
		}, want: skipped, asks: 1},
		{name: "the show does nothing by itself", setup: exec(`UPDATE keep_titles SET monitor='{"seasons":"all","auto":false}' WHERE scope='show'`), all: keep.FilledSkipped, asks: 1},
		{name: "the show takes nothing from feeds", setup: exec(`UPDATE keep_titles SET monitor='{"seasons":"all","feeds":false}' WHERE scope='show'`), asks: 1},
		{name: "their account is not believed", setup: exec(`INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('one user',1)`), all: keep.FilledWaits},
		{name: "their account is not believed since the files were read", setup: during(exec(`INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('one user',1)`)), all: keep.FilledWaits, asks: 1},
		{name: "the account does not answer", setup: func(w *seasonShow) {
			old := w.account.Items
			w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return nil, core.ErrWaitingForSlot })
			w.account.Items = old
		}, all: keep.FilledUnclear, asks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := betterShow(t, 6)
			sent := w.answers("", nil)
			if tc.setup != nil {
				tc.setup(w)
			}
			was := map[int]keep.Binding{}
			for ep := 1; ep <= 6; ep++ {
				was[ep] = must(w.Store.Bindings(t.Context(), w.of(ep).ID))[0]
			}
			got, err := w.improve(6)
			if !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			for ep := 1; ep <= 6; ep++ {
				want := keep.FilledBound
				if f, ok := tc.want[ep]; ok {
					want = f
				}
				if tc.all != "" {
					want = tc.all
				}
				if ep == 2 {
					want = keep.FilledSkipped // it has it
				}
				if got[ep] != want {
					t.Errorf("episode %d: %q, want %q", ep, got[ep], want)
				}
				b := must(w.Store.Bindings(t.Context(), w.of(ep).ID))[0]
				var name, why string
				err := dbOf(w.Store).QueryRowContext(t.Context(), `SELECT name,why FROM keep_replaced WHERE keep_id=? AND at>0`, b.KeepID).Scan(&name, &why)
				if want == keep.FilledBound {
					if b.HoldID != was[2].HoldID || b.FilePath != epFile(ep) || b.BoundBy != keep.BoundByMatch || err != nil || name != "Signal.S01.720p.WEB-DL.H264-OLD" || why != string(core.KeepWhyQuality) {
						t.Errorf("episode %d is bound to %+v and let go %q for %q, %v", ep, b, name, why, err)
					}
				} else if b.HoldID != was[ep].HoldID || !errors.Is(err, sql.ErrNoRows) {
					t.Errorf("episode %d is bound to %+v and let go %q, %v", ep, b, name, err)
				}
			}
			if w.asked["one"] != tc.asks || len(*sent) != 0 || len(w.searched) != 0 {
				t.Errorf("%d requests, want %d; sent %v, searched %v", w.asked["one"], tc.asks, *sent, w.searched)
			}
			if again, err := w.improve(6); tc.setup == nil && (err != nil || count(again, keep.FilledSkipped) != 6 || w.asked["one"] != 1) {
				t.Errorf("then %v, %v", again, err)
			}
		})
	}
}

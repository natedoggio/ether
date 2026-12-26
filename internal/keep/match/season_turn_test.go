package match

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// turning is a seasonShow whose season has its turns, with the search, the job
// and the binding as they are, and the sources, the ranking and the account
// scripted. It counts what each of them is asked.
type turning struct {
	*seasonShow
	seasons  *keep.Seasons
	searches int
	sent     []string
	// found is what a search finds for an episode, with the steps of its quality.
	found func(ep int) ([]core.Release, []int)
	// answer is what the account says of an add.
	answer func(hash string) (debrid.KeepOutcome, error)
}

func newTurning(t *testing.T, episodes, files int) *turning {
	w := &turning{seasonShow: newSeasonShow(t, episodes, files)}
	must(dbOf(w.Store).ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	w.account.Items = nil
	w.found = func(ep int) ([]core.Release, []int) {
		r := packFor(ep, rankedHash(1))
		r.Info.FullSeason, r.Info.Seasons = true, []int{1}
		return []core.Release{r}, []int{1}
	}
	w.answer = func(string) (debrid.KeepOutcome, error) { return debrid.KeepReady, nil }
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}))
		w.sent = append(w.sent, q.Release.InfoHash)
		outcome, err := w.answer(q.Release.InfoHash)
		r := debrid.KeepReceipt{Sent: true, Outcome: outcome, ClaimID: "claim"}
		if outcome == debrid.KeepReady {
			r.ItemID, r.Origin, r.Proof = "item", "created", "strong"
			w.account.Items = map[string][]debrid.KeepItem{q.Release.InfoHash: {{ID: "item", State: debrid.ObservedFinished}}}
		}
		return r, err
	}
	service := keep.Service{Store: w.Store, Season: func(t *core.Title) (int, bool) { return t.Season, true }, CatalogTitle: func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		return epTitle(key), nil
	}, ReviewSeason: func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		w.searches++
		core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		for _, e := range of {
			rows, steps := w.found(e.Title.Episode)
			for i := range rows {
				rows[i].ID = fmt.Sprint(rows[i].ID, "/", e.Title.Episode)
			}
			if err := use(core.KeepSeasonReview{KeepReview: core.KeepReview{Eligible: rows, Steps: steps, Ranked: true}}); err != nil {
				return err
			}
		}
		return nil
	}}
	service.Later = func(r core.Release) (core.Release, bool) {
		r.NZBURL, _, _ = strings.Cut(r.NZBURL, "?") // the key
		return r, strings.HasPrefix(r.NZBURL, "https://news.invalid/")
	}
	w.seasons = &keep.Seasons{Store: w.Store, Search: service.SearchSeasonAuto, AddsOn: func() bool { return true },
		Bind: func(ctx context.Context, show int64, seen keep.SeasonSeen, content string, keeps []int64) (map[int64]keep.Filled, error) {
			return w.BindEpisodes(ctx, show, seen, content, keeps)
		},
		Searchable: func(context.Context, core.RatingKey) (bool, error) { return true, nil }}
	return w
}

// turns has everything done that can be without waiting: the seasons' work and
// their jobs. It returns how long the seasons wait then.
func (w *turning) turns() time.Duration {
	w.Helper()
	for range 500 {
		did, wait, err := w.seasons.Next(w.Context())
		check(w.T, err)
		if did {
			continue
		}
		jobs := must(w.Store.DueJobs(w.Context(), 10))
		if len(jobs) == 0 {
			return wait
		}
		for _, j := range jobs {
			w.run(w.NewPass(), j)
		}
	}
	w.Fatal("no end")
	return 0
}

func (w *turning) holding() (eps []int) {
	w.Helper()
	for i := range w.episodes {
		if must(w.Store.Bindings(w.Context(), w.of(i+1).ID))[0].HoldID != 0 {
			eps = append(eps, i+1)
		}
	}
	return eps
}

// A season without a copy and a good pack: one search, one add, and every
// episode has its file.
func TestSeasonTurnWholeSeason(t *testing.T) {
	w := newTurning(t, 24, 24)
	wait := w.turns()
	if got := w.holding(); len(got) != 24 || w.searches != 1 || !slices.Equal(w.sent, []string{rankedHash(1)}) || wait != 0 {
		t.Fatalf("holds %v after %d searches, sent %v, waits %s", got, w.searches, w.sent, wait)
	}
	// Its files are read for the job, and once for all the others.
	t.Logf("%d lists of the account, %d requests for the item", w.lists, w.asked["one"])
	if w.asked["one"] > 2 {
		t.Errorf("%d requests for the item", w.asked["one"])
	}
}

// A pack without the file of the episode whose job got it: another episode's job
// finds it on the account and sends nothing, the others follow, and the one gets
// its single.
func TestSeasonTurnPackLacksOne(t *testing.T) {
	w := newTurning(t, 6, 6)
	packed, single := rankedHash(1), rankedHash(2)
	files := map[string][]debrid.KeepFile{packed: w.files[1:], single: w.files[:1]}
	items := map[string][]debrid.KeepItem{}
	w.found = func(ep int) ([]core.Release, []int) {
		r := packFor(ep, packed)
		r.Info.FullSeason, r.Info.Seasons = true, []int{1}
		one := packFor(ep, single)
		one.ID, one.Name, one.Target = "single", "Signal.S01E01.1080p.WEB-DL.H264-GRP", &core.ReleaseTarget{Season: 1, Episode: ep}
		one.Info = core.ReleaseInfo{Seasons: []int{1}, Episodes: []int{1}}
		if ep == 1 {
			return []core.Release{r, one}, []int{1, 1}
		}
		return []core.Release{r}, []int{1}
	}
	w.Offered = func(_ context.Context, title *core.Title, _ core.KeepAsker, rel core.Release) ([]core.Release, error) {
		rel.Target = &core.ReleaseTarget{Season: 1, Episode: title.Episode}
		if rel.TorrentInfoHash() == packed {
			rel.Target.PackID = "parent"
		}
		return []core.Release{rel}, nil
	}
	w.answer = func(hash string) (debrid.KeepOutcome, error) {
		items[hash] = []debrid.KeepItem{{ID: "item " + hash, State: debrid.ObservedFinished}}
		if hash == packed {
			return debrid.KeepFailed, core.ErrWrongContent // it chose no file for the first
		}
		return debrid.KeepPending, nil
	}
	w.account.Files = func(_ context.Context, hash, _ string) ([]debrid.KeepFile, error) {
		w.asked["one"]++
		return files[hash], nil
	}
	w.account.State = func(_ context.Context, hash, _ string) debrid.KeepLookup {
		return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: hash, State: debrid.ObservedFinished}
	}
	w.account.Refresh = func(context.Context) debrid.KeepInventory { w.lists++; a := w.account; a.Items = items; return a }
	w.account.Items = items
	w.turns()
	if got := w.holding(); !slices.Equal(got, []int{2, 3, 4, 5, 6}) || w.searches != 1 || !slices.Equal(w.sent, []string{packed, single}) {
		t.Errorf("holds %v after %d searches, sent %v", got, w.searches, w.sent)
	}
}

// The block of an episode's copy is lifted while the pack that was sent for it is on its way.
// The pack arrives for nobody, and the other episodes, which miss a copy, get it at once with
// no other add.
func TestSeasonTurnAfterALiftedBlock(t *testing.T) {
	w := newTurning(t, 3, 3)
	ctx := t.Context()
	packed, single := rankedHash(1), rankedHash(2)
	pack := w.found
	w.found = func(ep int) ([]core.Release, []int) {
		if ep > 1 {
			return nil, nil
		}
		one := packFor(ep, single)
		one.ID, one.Name, one.Target = "single", "Signal.S01E01.1080p.WEB-DL.H264-GRP", &core.ReleaseTarget{Season: 1, Episode: ep}
		one.Info = core.ReleaseInfo{Seasons: []int{1}, Episodes: []int{1}}
		return []core.Release{one}, []int{1}
	}
	w.Offered = func(_ context.Context, title *core.Title, _ core.KeepAsker, rel core.Release) ([]core.Release, error) {
		if rel.Target = (&core.ReleaseTarget{Season: 1, Episode: title.Episode}); rel.TorrentInfoHash() == packed {
			rel.Target.PackID = "parent"
		}
		return []core.Release{rel}, nil
	}
	all := w.account.Files
	w.account.Files = func(ctx context.Context, hash, id string) ([]debrid.KeepFile, error) {
		if hash == single {
			return w.files[:1], nil
		}
		return all(ctx, hash, id)
	}
	w.turns()
	if got := w.holding(); !slices.Equal(got, []int{1}) {
		t.Fatalf("holds %v", got)
	}
	at := executionTime.AddDate(0, 1, 0)
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
	blocked := true
	w.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
		return blocked && r.TorrentInfoHash() == single
	}})
	compare := func() {
		t.Helper()
		if _, more, err := w.Store.CompareRefused(ctx, 0); err != nil || more {
			t.Fatal(more, err)
		}
	}
	compare()
	must(dbOf(w.Store).ExecContext(ctx, `UPDATE keep_losses SET why='another'`)) // its season is asked
	check(t, w.Store.AskShow(ctx, w.of(1).ID))
	w.found, w.sent = pack, nil
	w.answer = func(string) (debrid.KeepOutcome, error) { return debrid.KeepPending, nil }
	w.turns()
	jobs := must(w.Store.Jobs(ctx, w.of(1).ID))
	j := jobs[len(jobs)-1]
	if !slices.Equal(w.sent, []string{packed}) || j.Kind != keep.JobSeason {
		t.Fatalf("sent %v, for a job of the kind %q", w.sent, j.Kind)
	}
	blocked = false
	compare()
	at = at.Add(time.Hour)
	if j = w.arrivesAt(j, packed, at); j.Status != keep.JobCancelled {
		t.Fatalf("its job is %s", j.Status)
	}
	check(t, w.Store.AskShow(ctx, w.of(1).ID))
	w.turns()
	if got := w.holding(); !slices.Equal(got, []int{1, 2, 3}) || !slices.Equal(w.sent, []string{packed}) {
		t.Errorf("holds %v, sent %v", got, w.sent)
	}
}

// withFeeds gives the household feeds that list the pack for each episode, as a
// search would find it.
func (w *turning) withFeeds(hash string) {
	w.found = func(int) ([]core.Release, []int) { return nil, nil }
	row := packFor(1, hash)
	feeds := &keep.Feeds{
		Rows: func(context.Context, []string, *core.FeedPlace, int) ([]core.FedRelease, *core.FeedPlace, error) {
			return []core.FedRelease{{Release: row, First: executionTime}}, nil, nil
		},
		Since: func(context.Context, core.FeedMark, int) ([]core.FeedNews, error) { return nil, nil },
		Titles: func(_ context.Context, keys []core.RatingKey) ([]core.Title, error) {
			return []core.Title{{Key: keys[0], Type: core.TypeShow, Title: "Signal"}}, nil
		},
		Title: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			t := epTitle(key)
			t.ShowKey = key.Parent().Parent()
			return t, nil
		},
		Rank: func(_ context.Context, of []core.KeepSeasonEpisode, _ []core.Release, _ func() bool) (out []core.KeepSeasonReview) {
			for _, e := range of {
				r := packFor(e.Title.Episode, hash)
				r.ID = fmt.Sprint(r.ID, "/", e.Title.Episode)
				out = append(out, core.KeepSeasonReview{KeepReview: core.KeepReview{Eligible: []core.Release{r}, Steps: []int{1}, Ranked: true}})
			}
			return out
		},
	}
	w.seasons.Feeds = func() *keep.Feeds { return feeds }
}

// A pack that only a feed listed goes through the job as one that a search found:
// one add, its selection, and every episode has its file, without a search. Its
// job ends as it would also when the show takes nothing from feeds any more.
func TestSeasonTurnFromAFeed(t *testing.T) {
	for _, off := range []bool{false, true} {
		w := newTurning(t, 24, 24)
		w.withFeeds(rankedHash(1))
		if off {
			for len(must(w.Store.DueJobs(t.Context(), 10))) == 0 {
				if did, _, err := w.seasons.Next(t.Context()); err != nil || !did {
					t.Fatal("no job", err)
				}
			}
			no := false
			must(keep.Service{Store: w.Store}.EditShow(t.Context(), keep.Principal{ID: 9, Owner: true}, w.show.ID, must(w.Store.Get(t.Context(), w.show.ID)).Revision, keep.ShowEdit{Feeds: &no}))
		}
		w.turns()
		if got := w.holding(); len(got) != 24 || w.searches != 0 || !slices.Equal(w.sent, []string{rankedHash(1)}) {
			t.Errorf("switched off meanwhile %t: holds %v after %d searches, sent %v", off, got, w.searches, w.sent)
		}
	}
}

// While an account has no place free but the one that is left for people, a season's leads
// wait a day each and end. That is no try of the season's: with a place it goes on at once.
func TestSeasonTurnWithoutAPlace(t *testing.T) {
	w := newTurning(t, 30, 30)
	ctx, now, free := t.Context(), executionTime, false
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
	w.found = func(ep int) ([]core.Release, []int) {
		r := packFor(ep, rankedHash(ep))
		r.Name, r.Target = fmt.Sprintf("Signal.S01E%02d.1080p.WEB-DL.H264-GRP", ep), &core.ReleaseTarget{Season: 1, Episode: ep}
		r.Info = core.ReleaseInfo{Seasons: []int{1}, Episodes: []int{ep}}
		return []core.Release{r}, []int{1}
	}
	w.Offered = func(_ context.Context, title *core.Title, _ core.KeepAsker, rel core.Release) ([]core.Release, error) {
		rel.Target = &core.ReleaseTarget{Season: 1, Episode: title.Episode}
		return []core.Release{rel}, nil
	}
	files := map[string][]debrid.KeepFile{}
	for ep := range 30 {
		files[rankedHash(ep+1)] = w.files[ep : ep+1]
	}
	w.account.Files = func(_ context.Context, hash, _ string) ([]debrid.KeepFile, error) { return files[hash], nil }
	items, add := map[string][]debrid.KeepItem{}, w.Add
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if !free {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, until(now.Add(10*time.Minute), core.ErrWaitingForSlot)
		}
		r, err := add(ctx, id, q)
		r.ItemID = "item " + q.Release.InfoHash
		items[q.Release.InfoHash] = []debrid.KeepItem{{ID: r.ItemID, State: debrid.ObservedFinished}}
		w.account.Items = items
		return r, err
	}
	leads := func() (n int) {
		check(t, dbOf(w.Store).QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE kind=?`, keep.JobSeason).Scan(&n))
		return n
	}
	for now.Before(executionTime.Add(60 * time.Hour)) {
		w.turns()
		now = now.Add(time.Hour)
	}
	if n := leads(); n <= 10 || len(w.sent) != 0 {
		t.Fatalf("%d leads, sent %v", n, w.sent)
	}
	free = true
	w.turns()
	if got := w.holding(); len(got) != 30 || len(w.sent) != 30 || w.searches != 1 {
		t.Errorf("with a place holds %v after %d searches, sent %d", got, w.searches, len(w.sent))
	}
}

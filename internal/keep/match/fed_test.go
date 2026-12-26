package match

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// tryFed is execution with a job that was to search in six hours, and tries these
// rows of the feeds now. Whoever searches fails the test.
func tryFed(t *testing.T, rows ...core.Release) (Sources, keep.Job) {
	t.Helper()
	s, j := execution(t)
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		t.Error("searched")
		return nil, nil
	}
	s.Offered = func(_ context.Context, of *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
		if of.Key != episode.Key || r.Target == nil || r.Target.Episode != 2 {
			t.Errorf("%v is offered %+v", of.Key, r)
		}
		return []core.Release{r}, nil
	}
	was := j
	was.Outcome, was.WaitUntil = keep.JobNoRelease, executionTime.Add(6*time.Hour)
	j.ResumeRelease = fedRecord(was, rows...)
	return s, must(s.Store.UpdateJob(t.Context(), j))
}

// An episode that a person keeps gets what the feeds brought, also out of a pack,
// with the file that the row was judged for. The torrent is not cached: its files are
// selected later, by the job, which looks for a copy first. No source is asked in all
// of that.
func TestEpisodeFromTheFeeds(t *testing.T) {
	rows := rankedRows(2)
	s, j := tryFed(t, rows...)
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		check(t, q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "mine", FileIDs: []string{"1"}}))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepInterrupted, ItemID: "mine", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	j, _ = turn(t, s, j)
	open := must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))
	if len(open) != 1 || open[0].ReleaseID != rows[0].ID || !strings.Contains(open[0].Target, `"episode":2`) {
		t.Fatalf("open %+v", open)
	}
	j = proveSelectionNeeded(t, s, j)
	a := s.Inventories(t.Context())[0]
	state := debrid.ObservedAwaitSelection
	a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return []debrid.KeepFile{file(member)}, nil
	}
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		a.Items = map[string][]debrid.KeepItem{rows[0].InfoHash: {{ID: "mine", State: state}}}
		return []debrid.KeepInventory{a}
	}
	selected := 0
	s.ResumeSelection = func(ctx context.Context, _ string, q debrid.KeepResume) error {
		selected++
		return q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "mine", FileIDs: []string{"1"}})
	}
	if _, fed := j.Fed(); !fed {
		t.Error("with its add open it would search next")
	}
	if r := s.NewPass().Run(t.Context(), j); selected != 1 || r.Verdict != runner.Downloading || r.Err != nil {
		t.Fatalf("%d selections, %+v", selected, r)
	}
	// A reading saw the download, and it is there by now.
	must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_dispatches SET state=?`, keep.DispatchPending))
	state = debrid.ObservedFinished
	s.Claim = func(_ context.Context, id, install, _, _, _ string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{ClaimID: id, InstallID: install, ItemID: "mine", State: "acked", Lane: "keep-add", Origin: "created", Proof: "strong"}, true, nil
	}
	if j = settle(t, s, j, s.NewPass().Run(t.Context(), j)); j.Status != keep.JobDone || bound(t, s, j) != rows[0].ID {
		t.Errorf("once it is there: %+v", j)
	}
}

// A pack whose file for the episode is another show's, as an account has it already,
// is nothing for the title: it is sent to no other account either.
func TestFedPackWithAnothersFile(t *testing.T) {
	for name, bad := range map[string]bool{"Signal.S01E02.mkv": false, "Harbour.Lights.S01E02.mkv": true} {
		s, j := tryFed(t, rankedRows(1)...)
		h := newHousehold(t, &s, "one", "two")
		h.items = map[string]map[string][]debrid.KeepItem{"two": {rankedHash(0): {{ID: "item", State: debrid.ObservedFinished}}}}
		read := s.Inventories
		s.Inventories = func(ctx context.Context) []debrid.KeepInventory {
			accounts := read(ctx)
			accounts[1].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file("Signal.S01E01.mkv"), file(name)}, nil
			}
			return accounts
		}
		if j, _ = turn(t, s, j); (j.Status == keep.JobDone) == bad || len(h.sent) != 0 || bad && j.Attempts[0].Outcome != keep.WrongFile {
			t.Errorf("%s: %+v, sent to %v", name, j, h.sent)
		}
	}
}

// An offer of NZBs alone, as an indexer for them has it, is tried one after the other.
// Whatever ends that, without a copy the title waits as before: no source is asked for it,
// and only of what was tried something is said.
func TestFedNZBsAlone(t *testing.T) {
	bad := func(end core.KeepFetchEnd) upload { return upload{refuse: fetchError{sent: true, end: end}} }
	spent := upload{refuse: fetchError{end: core.KeepFetchDay, until: executionTime.Add(100 * day)}}
	locked := upload{why: errors.New("locked")}
	uploads := func(of map[string]upload) map[string]upload {
		out := map[string]upload{}
		for _, id := range []string{"a", "b"} {
			up := of[id]
			up.files = cmp.Or(up.files, "Paper.Harbour.2025.mkv")
			out[id] = up
		}
		return out
	}
	for name, tc := range map[string]struct {
		uploads       map[string]upload
		set           func(*news)
		fetched, said string
		bound         string
	}{
		"the best one":         {fetched: "a", bound: "a", said: "a matched"},
		"the second":           {uploads: map[string]upload{"a": {verdict: core.CopyMissing}}, fetched: "a b", bound: "b", said: "a articles-missing, b matched"},
		"none":                 {uploads: map[string]upload{"a": {verdict: core.CopyMissing}, "b": bad(core.KeepFetchRefused)}, fetched: "a b", said: "a articles-missing, b no-nzb"},
		"another film's file":  {uploads: map[string]upload{"a": {files: "Different.Film.1982.1080p.mkv"}}, fetched: "a b", bound: "b", said: "a wrong-file, b matched"},
		"the day is used up":   {uploads: map[string]upload{"a": spent, "b": spent}, fetched: "a"},
		"a provider is locked": {uploads: map[string]upload{"a": locked, "b": locked}, fetched: "a b", said: "a held, b held"},
		"somebody plays":       {set: func(n *news) { n.playing = true }, fetched: "a"}, // its check waits
	} {
		t.Run(name, func(t *testing.T) {
			w := newFilmRun(t)
			w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				*w.searches++
				return nil, nil
			}
			before := w.look(40 * day)
			n := usenet(t, &w.Sources, uploads(tc.uploads))
			if tc.set != nil {
				tc.set(n)
			}
			rows := []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}
			for i := range rows {
				rows[i].Name, rows[i].Target, rows[i].Info.Episodes = "Paper.Harbour.2025.1080p.WEB.H264-"+rows[i].ID, nil, nil
			}
			w.offers(rows...)
			j := w.look(time.Minute)
			if got := strings.Join(n.fetched, " "); got != tc.fetched || tried(j) != tc.said || *w.searches != 1 {
				t.Errorf("fetched %q, said %q, %d searches", got, tried(j), *w.searches)
			}
			if tc.bound != "" {
				if j.Status != keep.JobDone || bound(t, w.Sources, j) != tc.bound {
					t.Errorf("%+v", j)
				}
			} else if _, fed := j.Fed(); fed || j.Status != keep.JobParked || j.Outcome != before.Outcome || !j.WaitUntil.Equal(before.WaitUntil) || j.ResumeRelease != before.ResumeRelease {
				t.Errorf("%+v, before %+v", j, before)
			}
		})
	}
}

// A new post of the feeds that lacks an article holds nothing up: the job goes on with the rest of
// the offer, and without any it waits as before. A server that does not know such an offer can
// turn up before a download leaves: then none does.
func TestFedNewPost(t *testing.T) {
	for _, alone := range []bool{true, false} {
		w := newFilmRun(t)
		w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			*w.searches++
			return nil, nil
		}
		w.Offered = func(_ context.Context, _ *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
			r.Info = releaseparse.Parse(r.Name)
			return []core.Release{r}, nil
		}
		before := w.look(40 * day)
		n := usenet(t, &w.Sources, map[string]upload{"a": {verdict: core.CopyMissing, posted: w.now.Add(-44 * time.Minute), files: "Paper.Harbour.2025.mkv"}, "b": {files: "Paper.Harbour.2025.mkv"}})
		rows := []core.Release{nzbRow("a", 1080), nzbRow("b", 720)}
		for i := range rows {
			rows[i].Name, rows[i].Target = fmt.Sprintf("Paper.Harbour.2025.%dp.WEB.H264-%s", rows[i].Info.Height, rows[i].ID), nil
		}
		if alone {
			rows = rows[:1]
		}
		asked := 0
		w.Usenet.TitlesKnown = func(context.Context) (bool, error) { asked++; return asked == 1, nil }
		w.offers(rows...)
		if j := w.look(time.Minute); n.learned+n.checked != 0 || tried(j) != "" || !j.WaitUntil.Equal(before.WaitUntil) {
			t.Fatalf("an older server turned up: %+v", j)
		}
		w.Usenet.TitlesKnown, n.fetched = nil, nil
		w.offers(rows...)
		j := w.look(0)
		if _, fed := j.Fed(); alone && (fed || tried(j) != "a held" || strings.Join(n.fetched, " ") != "a" || !j.WaitUntil.Equal(before.WaitUntil)) {
			t.Errorf("alone: fetched %v, %+v", n.fetched, j)
		}
		if !alone && (j.Status != keep.JobDone || strings.Join(n.fetched, " ") != "a b") || *w.searches != 1 {
			t.Errorf("before a lesser one: fetched %v, %d searches, %+v", n.fetched, *w.searches, j)
		}
	}
}

// An NZB of the feeds that is no good is a try like any: a title with two left ends after two of
// these. One that does not fit is none, and the title waits as before without being offered it
// again. If nobody can try them, for a server that does not know them turned up or the last
// provider went, nothing is said of them.
func TestFedNZBsAreTries(t *testing.T) {
	for name, tc := range map[string]struct {
		set     func(*news)
		uploads map[string]upload
		said    string
		bound   string
		ends    bool
	}{
		"the second is good": {uploads: map[string]upload{"a": {verdict: core.CopyMissing}, "b": {files: "Paper.Harbour.2025.mkv"}}, said: "a articles-missing, b matched", bound: "b"},
		"none is":            {uploads: map[string]upload{"a": {verdict: core.CopyMissing}, "b": {verdict: core.CopyMissing}}, said: "a articles-missing, b articles-missing", ends: true},
		"none fits by now": {set: func(n *news) {
			n.s.Offered = func(context.Context, *core.Title, core.KeepAsker, core.Release) ([]core.Release, error) {
				return nil, nil
			}
		}, said: "a unfit, b unfit"},
		"an older server": {set: func(n *news) { n.s.Usenet.TitlesKnown = func(context.Context) (bool, error) { return false, nil } }},
		"no provider":     {set: func(n *news) { n.set = "" }},
	} {
		t.Run(name, func(t *testing.T) {
			w := newFilmRun(t)
			w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				*w.searches++
				return nil, nil
			}
			w.look(40 * day)
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET adds=? WHERE id=?`, keep.FirstTries-2, w.job().ID))
			before := w.job()
			for id, up := range tc.uploads {
				up.files = "Paper.Harbour.2025.mkv"
				tc.uploads[id] = up
			}
			n := usenet(t, &w.Sources, tc.uploads)
			if tc.set != nil {
				tc.set(n)
			}
			rows := []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}
			for i := range rows {
				rows[i].Name, rows[i].Target, rows[i].Info.Episodes = "Paper.Harbour.2025.1080p.WEB.H264-"+rows[i].ID, nil, nil
			}
			w.offers(rows...)
			j := w.look(time.Minute)
			if tried(j) != tc.said || *w.searches != 1 {
				t.Errorf("said %q after %d searches", tried(j), *w.searches)
			}
			if tc.bound != "" {
				if j.Status != keep.JobDone || bound(t, w.Sources, j) != tc.bound {
					t.Errorf("%+v", j)
				}
			} else if tc.ends {
				if j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted {
					t.Errorf("%+v", j)
				}
			} else if _, fed := j.Fed(); fed || j.Status != keep.JobParked || j.Outcome != before.Outcome || !j.WaitUntil.Equal(before.WaitUntil) {
				t.Errorf("%+v, before %+v", j, before)
			}
		})
	}
}

// With no room anywhere the title waits as before, and its own search gets it an
// NZB at its time. The tenth add ends the job, and no NZB is had after it.
func TestFedLeavesTheSearch(t *testing.T) {
	for _, adds := range []int{0, keep.FirstTries - 1} {
		s, j := tryFed(t, torrentRow(0, 1080))
		n := usenet(t, &s, nil)
		sent := 0
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			check(t, authorize(ctx, id, q))
			if sent++; adds > 0 {
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, nil
			}
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
		}
		j.Adds = adds
		j = follow(t, s, must(s.Store.UpdateJob(t.Context(), j)))
		if adds > 0 {
			if j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || sent != 1 || len(n.fetched) != 0 {
				t.Errorf("after the tenth: %+v, %d sent, fetched %v", j, sent, n.fetched)
			}
			continue
		}
		if _, fed := j.Fed(); fed || j.Outcome != keep.JobNoRelease || !j.WaitUntil.Equal(executionTime.Add(6*time.Hour)) || sent != 1 || len(n.fetched) != 0 {
			t.Fatalf("after %d adds: %+v, %d sent", adds, j, sent)
		}
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.Add(6 * time.Hour), nil })
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{torrentRow(0, 1080), nzbRow("a", 1080)}, nil
		}
		if j = follow(t, s, j); j.Status != keep.JobDone || bound(t, s, j) != "a" || !slices.Equal(n.fetched, []string{"a"}) {
			t.Errorf("after %d adds its search ends with %+v, fetched %v", adds, j, n.fetched)
		}
	}
}

// Without NZBs the tenth add ends the job, as any other's.
func TestFedTenthAdd(t *testing.T) {
	s, j := tryFed(t, rankedRows(2)...)
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, nil
	}
	j.Adds = keep.FirstTries - 1
	if j = follow(t, s, must(s.Store.UpdateJob(t.Context(), j))); j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || j.Adds != keep.FirstTries {
		t.Errorf("%+v", j)
	}
}

// What the feeds brought is taken from a service without items as what a search found is: with
// no add and no try, and without a search. What it does not have cached now leaves the title
// waiting as before, and is taken by the search that comes then.
func TestFedAtAServiceWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name  string
		v     serving
		bound string
	}{
		{"it has all", serving{yes: []int{0, 1}}, "r000"},
		{"it has the second", serving{yes: []int{1}, no: []int{0}}, "r001"},
		{"it has none", serving{no: []int{0, 1}}, ""},
		{"it says nothing", serving{}, ""},
		{"it fails", serving{err: debrid.ErrTransport}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := tryFed(t, rankedRows(2)...)
			v, adds := tc.v, j.Adds
			v.only(t, &s)
			if j = follow(t, s, j); j.Adds != adds {
				t.Errorf("%d tries, %d before", j.Adds, adds)
			}
			if tc.bound != "" {
				if j.Status != keep.JobDone || bound(t, s, j) != tc.bound {
					t.Errorf("%+v", j)
				}
				return
			}
			before := j
			if _, fed := j.Fed(); !fed && (j.Status != keep.JobParked || j.Outcome != keep.JobNoRelease || !j.WaitUntil.Equal(executionTime.Add(6*time.Hour))) {
				t.Fatalf("%+v", j)
			}
			v = serving{yes: []int{0, 1}}
			v.only(t, &s)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(2), nil }
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.Add(6 * time.Hour), nil })
			if j = follow(t, s, j); j.Status != keep.JobDone || bound(t, s, j) != "r000" || j.Adds != adds {
				t.Errorf("%+v, before %+v", j, before)
			}
		})
	}
}

// So does a refusal of the tenth beside an account that is full, though that may take it.
func TestFedTenthNoBesideAFullAccount(t *testing.T) {
	s, j := tryFed(t, rankedRows(1)...)
	h := newHousehold(t, &s, "one", "two")
	h.known("one", h.now.Add(fullFor))
	h.answer["two"] = says(true, debrid.ErrAddRefused)
	j.Adds = keep.FirstTries - 1
	j = follow(t, s, must(s.Store.UpdateJob(t.Context(), j)))
	if j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || j.Adds != keep.FirstTries || len(h.sent) != 1 {
		t.Errorf("%+v, sent %v", j, h.sent)
	}
}

// An add of the feeds that a reading of the account sees end later, or finds nothing
// of, ends the try: the title searches when it would have, not at once.
func TestFedAddEndsLater(t *testing.T) {
	for name, item := range map[string]keep.ItemState{"failed": keep.ItemFailed, "never there": keep.ItemAbsent} {
		s, j := tryFed(t, rankedRows(2)...)
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			check(t, authorize(ctx, id, q))
			return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
		}
		j, _ = turn(t, s, j)
		open := must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))
		if len(open) != 1 || j.Outcome != keep.JobDownloading {
			t.Fatalf("%s: %+v, open %+v", name, j, open)
		}
		at := executionTime.Add(keep.DispatchReadAfter + time.Hour)
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
		in := keep.Settlement{DispatchID: open[0].ID, Reading: keep.Reading{State: keep.ReadLookup, At: at, Item: item}}
		if item != keep.ItemAbsent {
			in.Reading.ItemID = open[0].ItemID
		}
		if out := must(s.Store.SettleDispatch(t.Context(), keep.Settler{Node: "node"}, in, runner.Continuation(runner.Result{}))); out.Decision.Action != keep.DispatchClose {
			t.Fatalf("%s: %+v", name, out)
		}
		j = must(s.Store.Job(t.Context(), j.ID))
		if _, fed := j.Fed(); fed || j.Status != keep.JobParked || j.Outcome != keep.JobNoRelease || !j.WaitUntil.Equal(executionTime.Add(6*time.Hour)) || !j.RetryAt.IsZero() {
			t.Errorf("%s: %+v", name, j)
		}
	}
}

// So is a film whose file says that it is from a cinema, whatever its torrent says.
// Its own add ends as one with a wrong file does, and the title waits on.
func TestFedFilmWithACinemasFile(t *testing.T) {
	for name, bad := range map[string]bool{"Paper.Harbour.2025.1080p.WEB-DL.mkv": false, "Paper.Harbour.2025.HDCAM.mkv": true, "paper harbour ts 1080p.mkv": true, "Paper.Harbour.2025.1080p.WEB-DL.ts": false} {
		w := newFilmRun(t)
		film := filmIn(executionTime.Add(-60*day), executionTime.Add(10*day))
		w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
		row := filmRows()[1]
		row.PubDate = executionTime
		w.Offered = func(_ context.Context, _ *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
			return []core.Release{r}, nil
		}
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
		}
		read := w.Inventories
		w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
			a := read(ctx)[0]
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file(name)}, nil
			}
			return []debrid.KeepInventory{a}
		}
		before := w.look(0)
		w.offers(row)
		w.look(time.Minute)
		j := w.look(10 * time.Minute) // it is there by now
		if len(w.sent) != 1 || (j.Status == keep.JobDone) == bad {
			t.Errorf("%s: sent %v, %+v", name, w.sent, j)
		}
		if bad && (!keep.Spent(j.Attempts, row.ID, row.InfoHash) || j.Outcome != keep.JobUnreleased || !j.WaitUntil.Equal(before.WaitUntil)) {
			t.Errorf("%s: then %+v", name, j)
		}
	}
}
